package autoreview

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestGitHubQuotaGovernor_AdaptiveStatesAndReserveFloor(t *testing.T) {
	now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	resetAt := now.Add(30 * time.Minute)
	gov := NewGitHubQuotaGovernor()
	gov.nowFn = func() time.Time { return now }

	if _, ok := gov.Snapshot(); ok {
		t.Fatal("expected no snapshot before any headers observed")
	}

	makeHdr := func(rem int) http.Header {
		h := make(http.Header)
		h.Set("X-RateLimit-Resource", "core")
		h.Set("X-RateLimit-Limit", "5000")
		h.Set("X-RateLimit-Remaining", strconv.Itoa(rem))
		h.Set("X-RateLimit-Reset", strconv.FormatInt(resetAt.Unix(), 10))
		return h
	}

	// Normal (>40%)
	gov.Observe(http.StatusOK, makeHdr(3500), "")
	if got := gov.EffectivePollInterval(time.Minute); got != time.Minute {
		t.Fatalf("normal interval = %v, want 1m", got)
	}
	if ok, _ := gov.AllowBackgroundPoll(); !ok {
		t.Fatal("expected background poll allowed at 70%")
	}
	snap, ok := gov.Snapshot()
	if !ok || snap.ThrottleState != "normal" || snap.CoreRemaining != 3500 {
		t.Fatalf("unexpected normal snapshot: %+v", snap)
	}

	// Throttled 2x (<=40%, >15%)
	gov.Observe(http.StatusOK, makeHdr(1800), "")
	if got := gov.EffectivePollInterval(time.Minute); got != 2*time.Minute {
		t.Fatalf("throttled interval = %v, want 2m", got)
	}
	if ok, _ := gov.AllowBackgroundPoll(); !ok {
		t.Fatal("expected background poll still allowed at 36%")
	}
	snap, _ = gov.Snapshot()
	if snap.ThrottleState != "throttled_2x" {
		t.Fatalf("expected throttled_2x, got %+v", snap)
	}

	// Reserve floor (<=15%) pauses background discovery cleanly
	gov.Observe(http.StatusOK, makeHdr(700), "")
	if ok, _ := gov.AllowBackgroundPoll(); ok {
		t.Fatal("expected background poll paused at 14% reserve floor")
	}
	snap, _ = gov.Snapshot()
	if snap.ThrottleState != "reserve_paused" {
		t.Fatalf("expected reserve_paused, got %+v", snap)
	}

	// Hard 403 rate limit activates backoff until reset
	gov.Observe(http.StatusForbidden, makeHdr(0), "API rate limit exceeded")
	if _, limited := gov.BackoffUntil(); !limited {
		t.Fatal("expected hard backoff active on 403")
	}
	snap, _ = gov.Snapshot()
	if snap.ThrottleState != "rate_limited" || snap.BackoffUntil == "" {
		t.Fatalf("expected rate_limited snapshot, got %+v", snap)
	}

	// After reset passes, resumes cleanly
	now = resetAt.Add(5 * time.Second)
	if ok, reason := gov.AllowBackgroundPoll(); !ok {
		t.Fatalf("expected background poll allowed after reset, got reason=%q", reason)
	}
	if _, limited := gov.BackoffUntil(); limited {
		t.Fatal("expected backoff cleared after reset")
	}
}

func TestGitHubQuotaGovernor_ZeroRemainingOn200ActivatesBackoff(t *testing.T) {
	now := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	resetAt := now.Add(10 * time.Minute)
	gov := NewGitHubQuotaGovernor()
	gov.nowFn = func() time.Time { return now }

	h := make(http.Header)
	h.Set("X-RateLimit-Resource", "core")
	h.Set("X-RateLimit-Limit", "5000")
	h.Set("X-RateLimit-Remaining", "0")
	h.Set("X-RateLimit-Reset", strconv.FormatInt(resetAt.Unix(), 10))
	gov.Observe(http.StatusOK, h, "")

	until, limited := gov.BackoffUntil()
	if !limited || !until.Equal(resetAt.Add(2*time.Second)) {
		t.Fatalf("expected proactive backoff on 200 remaining=0, got limited=%v until=%v", limited, until)
	}
}
