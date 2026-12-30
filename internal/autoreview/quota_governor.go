package autoreview

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/githubauth"
)

const (
	// QuotaThrottlePercent activates 2x adaptive poll backoff when remaining REST
	// core quota drops to or below 40% of the hourly limit.
	QuotaThrottlePercent = 40

	// QuotaReservePercent pauses background REST discovery when remaining REST
	// core quota drops to or below 15% of the hourly limit, preserving quota for
	// in-flight review posts and interactive user gh CLI calls.
	QuotaReservePercent = 15
)

// GitHubQuotaSnapshot is a JSON-serializable summary of observed GitHub REST
// quota and the active adaptive throttle state for /status telemetry.
type GitHubQuotaSnapshot struct {
	CoreLimit       int    `json:"core_limit,omitempty"`
	CoreRemaining   int    `json:"core_remaining,omitempty"`
	CoreResetAt     string `json:"core_reset_at,omitempty"`
	SearchLimit     int    `json:"search_limit,omitempty"`
	SearchRemaining int    `json:"search_remaining,omitempty"`
	SearchResetAt   string `json:"search_reset_at,omitempty"`
	BackoffUntil    string `json:"backoff_until,omitempty"`
	ThrottleState   string `json:"throttle_state"` // "normal" | "throttled_2x" | "reserve_paused" | "rate_limited"
}

type quotaBucket struct {
	observed  bool
	limit     int
	remaining int
	resetAt   time.Time
}

// GitHubQuotaGovernor is a concurrency-safe, process-wide adaptive rate-limit
// coordinator shared across autoreview posting and daemon discovery loops.
type GitHubQuotaGovernor struct {
	mu                 sync.Mutex
	core               quotaBucket
	search             quotaBucket
	backoffUntil       time.Time
	searchBackoffUntil time.Time
	nowFn              func() time.Time
}

// NewGitHubQuotaGovernor constructs a new adaptive GitHub REST quota governor.
func NewGitHubQuotaGovernor() *GitHubQuotaGovernor {
	return &GitHubQuotaGovernor{}
}

func (g *GitHubQuotaGovernor) now() time.Time {
	if g != nil && g.nowFn != nil {
		return g.nowFn()
	}
	return time.Now()
}

// Observe records GitHub REST rate-limit headers from any HTTP response (2xx or
// error) and activates hard backoff on 429 or rate-limit 403 responses.
func (g *GitHubQuotaGovernor) Observe(status int, hdr http.Header, errMsg string) {
	if g == nil {
		return
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()

	if hdr != nil {
		resource := strings.ToLower(strings.TrimSpace(hdr.Get("X-RateLimit-Resource")))
		if resource == "" {
			resource = "core"
		}
		limit, lErr := strconv.Atoi(strings.TrimSpace(hdr.Get("X-RateLimit-Limit")))
		rem, rErr := strconv.Atoi(strings.TrimSpace(hdr.Get("X-RateLimit-Remaining")))
		var resetAt time.Time
		if rs := strings.TrimSpace(hdr.Get("X-RateLimit-Reset")); rs != "" {
			if epoch, err := strconv.ParseInt(rs, 10, 64); err == nil && epoch > 0 {
				resetAt = time.Unix(epoch, 0).UTC()
			}
		}
		if lErr == nil && limit > 0 && rErr == nil && rem >= 0 {
			if resetAt.IsZero() {
				resetAt = now.Add(defaultRateLimitGap)
			}
			b := quotaBucket{
				observed:  true,
				limit:     limit,
				remaining: rem,
				resetAt:   resetAt,
			}
			var dst *quotaBucket
			if resource == "search" {
				dst = &g.search
			} else {
				dst = &g.core
			}
			// Guard against out-of-order concurrent responses within the same reset window.
			if dst.observed && dst.resetAt.Equal(b.resetAt) && b.remaining > dst.remaining {
				b.remaining = dst.remaining
			}
			*dst = b
			// Proactively back off using this exhausted bucket's own reset deadline,
			// scoped to its resource so search exhaustion never blocks core review posts.
			if b.remaining == 0 && now.Before(b.resetAt) {
				until := clampRateLimitUntil(now, b.resetAt.Add(2*time.Second))
				if resource == "search" {
					if until.After(g.searchBackoffUntil) {
						g.searchBackoffUntil = until
					}
				} else if until.After(g.backoffUntil) {
					g.backoffUntil = until
				}
			}
		}
	}

	if isRateLimitResponse(status, hdr, errMsg) {
		until := parseGitHubRateLimitReset(now, hdr)
		isSearch := hdr != nil && strings.EqualFold(strings.TrimSpace(hdr.Get("X-RateLimit-Resource")), "search")
		if isSearch {
			if until.After(g.searchBackoffUntil) {
				g.searchBackoffUntil = until
			}
		} else if until.After(g.backoffUntil) {
			g.backoffUntil = until
		}
	}
}

// BackoffUntil reports whether hard rate-limit backoff is currently active.
func (g *GitHubQuotaGovernor) BackoffUntil() (time.Time, bool) {
	if g == nil {
		return time.Time{}, false
	}
	now := g.now()
	g.mu.Lock()
	until := g.backoffUntil
	g.mu.Unlock()
	if !until.IsZero() && now.Before(until) {
		return until, true
	}
	return time.Time{}, false
}

// AllowBackgroundPoll reports whether background REST discovery should run on
// this tick, returning false during hard rate-limit backoff or when remaining
// core quota is at/below the 15% reserve floor.
func (g *GitHubQuotaGovernor) AllowBackgroundPoll() (bool, string) {
	if g == nil {
		return true, ""
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.backoffUntil.IsZero() && now.Before(g.backoffUntil) {
		return false, fmt.Sprintf("rate_limited until %s", g.backoffUntil.UTC().Format(time.RFC3339))
	}
	if !g.searchBackoffUntil.IsZero() && now.Before(g.searchBackoffUntil) {
		return false, fmt.Sprintf("search_rate_limited until %s", g.searchBackoffUntil.UTC().Format(time.RFC3339))
	}
	if g.core.observed && g.core.limit > 0 && (g.core.resetAt.IsZero() || now.Before(g.core.resetAt)) {
		if g.core.remaining*100 <= g.core.limit*QuotaReservePercent {
			return false, fmt.Sprintf("reserve_paused (core %d/%d <= %d%%)", g.core.remaining, g.core.limit, QuotaReservePercent)
		}
	}
	return true, ""
}

// EffectivePollInterval scales base by 2x when remaining core quota is at or
// below 40% (and not yet past resetAt).
func (g *GitHubQuotaGovernor) EffectivePollInterval(base time.Duration) time.Duration {
	if g == nil || base <= 0 {
		return base
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.core.observed && g.core.limit > 0 && (g.core.resetAt.IsZero() || now.Before(g.core.resetAt)) {
		if g.core.remaining*100 <= g.core.limit*QuotaThrottlePercent {
			return base * 2
		}
	}
	return base
}

// Snapshot returns the current quota snapshot and whether any GitHub headers
// have been observed yet.
func (g *GitHubQuotaGovernor) Snapshot() (GitHubQuotaSnapshot, bool) {
	if g == nil {
		return GitHubQuotaSnapshot{}, false
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.core.observed && !g.search.observed && g.backoffUntil.IsZero() {
		return GitHubQuotaSnapshot{}, false
	}
	snap := GitHubQuotaSnapshot{ThrottleState: "normal"}
	if g.core.observed {
		snap.CoreLimit = g.core.limit
		snap.CoreRemaining = g.core.remaining
		if !g.core.resetAt.IsZero() {
			snap.CoreResetAt = g.core.resetAt.UTC().Format(time.RFC3339)
		}
		if g.core.limit > 0 && (g.core.resetAt.IsZero() || now.Before(g.core.resetAt)) {
			if g.core.remaining*100 <= g.core.limit*QuotaReservePercent {
				snap.ThrottleState = "reserve_paused"
			} else if g.core.remaining*100 <= g.core.limit*QuotaThrottlePercent {
				snap.ThrottleState = "throttled_2x"
			}
		}
	}
	if g.search.observed {
		snap.SearchLimit = g.search.limit
		snap.SearchRemaining = g.search.remaining
		if !g.search.resetAt.IsZero() {
			snap.SearchResetAt = g.search.resetAt.UTC().Format(time.RFC3339)
		}
	}
	if !g.searchBackoffUntil.IsZero() && now.Before(g.searchBackoffUntil) {
		snap.BackoffUntil = g.searchBackoffUntil.UTC().Format(time.RFC3339)
		if snap.ThrottleState == "normal" {
			snap.ThrottleState = "search_rate_limited"
		}
	}
	if !g.backoffUntil.IsZero() && now.Before(g.backoffUntil) {
		snap.BackoffUntil = g.backoffUntil.UTC().Format(time.RFC3339)
		snap.ThrottleState = "rate_limited"
	}
	return snap, true
}

// ObserveTokenExchangeRateLimit inspects err for a rate-limited GitHub App
// *githubauth.TokenExchangeError (HTTP 429 or rate-limited 403), propagates its
// Retry-After / X-RateLimit-Reset metadata into gov (if non-nil), and returns
// the resulting backoff deadline and true when rate-limited.
func ObserveTokenExchangeRateLimit(gov *GitHubQuotaGovernor, err error) (time.Time, bool) {
	var texErr *githubauth.TokenExchangeError
	if !errors.As(err, &texErr) || texErr == nil {
		return time.Time{}, false
	}
	if !texErr.RateLimited && texErr.StatusCode != http.StatusTooManyRequests {
		return time.Time{}, false
	}
	hdr := tokenExchangeRateLimitHeader(texErr)
	var until time.Time
	now := time.Now()
	if gov != nil {
		now = gov.now()
		gov.Observe(texErr.StatusCode, hdr, texErr.Body)
		if govUntil, limited := gov.BackoffUntil(); limited {
			until = govUntil
		}
	}
	if parsed := parseGitHubRateLimitReset(now, hdr); parsed.After(until) {
		until = parsed
	}
	return until, true
}
