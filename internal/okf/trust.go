package okf

import (
	"regexp"
	"strings"
	"time"
)

var (
	reRFC3339DateTime = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:\d{2})$`)
	reISOFullDate     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	reActor           = regexp.MustCompile(`^([^\s/:]+/\S+|[A-Za-z][A-Za-z0-9+.-]*:\S+)$`)
	reSPDX            = regexp.MustCompile(`^[A-Za-z0-9.+-]+(?: (?:AND|OR|WITH) [A-Za-z0-9.+-]+)*$`)
)

// ParseTimestamp parses an OKF v0.3 §5 timestamp:
//   - RFC 3339 date-time with explicit offset (Z or ±HH:MM), OR
//   - ISO 8601 full-date YYYY-MM-DD (interpreted as 00:00:00Z UTC).
//
// Offset-less date-times (e.g. "2026-06-30T14:00:00") are rejected per §5.
func ParseTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if reISOFullDate.MatchString(s) {
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			return time.Time{}, false
		}
		return t.UTC(), true
	}
	if !reRFC3339DateTime.MatchString(s) {
		return time.Time{}, false
	}
	// Normalize lowercase 't'/'z' for Go's time.RFC3339Nano parser.
	norm := strings.ToUpper(s)
	t, err := time.Parse(time.RFC3339Nano, norm)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// IsValidActor validates OKF v0.3 §7 actor strings:
// `<producer>/<version>` or `<scheme>:<id>`.
func IsValidActor(raw string) bool {
	s := strings.TrimSpace(raw)
	return s != "" && reActor.MatchString(s)
}

// IsHumanActor reports whether actor uses the §7 `human:<id>` scheme.
// Note: `team:<id>` is explicitly non-human under §7.
func IsHumanActor(actor string) bool {
	s := strings.TrimSpace(actor)
	if !strings.HasPrefix(s, "human:") {
		return false
	}
	return len(strings.TrimSpace(strings.TrimPrefix(s, "human:"))) > 0
}

// IsValidLicense checks whether raw is a valid SPDX expression or an in-bundle path (§8.1).
func IsValidLicense(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if reSPDX.MatchString(s) {
		return true
	}
	// Also allow relative or root-anchored path to a license file inside the bundle.
	if strings.Contains(s, "/") || strings.Contains(s, ".") {
		return !strings.ContainsAny(s, "\r\n\x00")
	}
	return false
}

// ComputeTrustTier calculates OKF v0.3 §5.3 trust tier strictly from current
// verification events (`verified.at >= generated.at`, or all valid events when
// `generated` is absent or has no `at`).
//
// If `generated` is present with a non-empty but unparseable `at`, no prior
// verification can be proven current (returns TrustUnverified).
// The second return value reports whether at least one valid verification event
// existed strictly before `generated.at` (superseded verification history).
func ComputeTrustTier(gen *ActorTimestamp, verified []ActorTimestamp) (TrustTier, bool) {
	hasGenAt := false
	var genUnix int64
	var genNsec int
	if gen != nil && strings.TrimSpace(gen.AtRaw) != "" {
		if !gen.HasValidAt {
			// Unparseable generated.at cannot prove any verification is current.
			return TrustUnverified, false
		}
		hasGenAt = true
		genUnix = gen.AtUnix
		genNsec = gen.AtNsec
	}

	tier := TrustUnverified
	hadPrior := false
	hasCurrent := false
	for _, v := range verified {
		if !IsValidActor(v.By) || !v.HasValidAt {
			continue
		}
		if hasGenAt && (v.AtUnix < genUnix || (v.AtUnix == genUnix && v.AtNsec < genNsec)) {
			hadPrior = true
			continue
		}
		hasCurrent = true
		if IsHumanActor(v.By) {
			return TrustHumanReviewed, false
		}
		if tier == TrustUnverified {
			tier = TrustMachineConfirmed
		}
	}
	return tier, !hasCurrent && hadPrior
}

// IsKnownStatus reports whether status is in OKF §5.4 vocabulary (draft|stable|deprecated).
func IsKnownStatus(status string) bool {
	switch status {
	case "draft", "stable", "deprecated":
		return true
	default:
		return false
	}
}

// IsCurrentKnowledge reports whether a concept status represents current knowledge
// under OKF §5.4 (absent or "stable"). Unknown status values return false.
func IsCurrentKnowledge(status string) bool {
	s := strings.TrimSpace(status)
	return s == "" || s == "stable"
}

// IsStale reports whether a concept is stale at `now` under OKF §5.5:
//   - Absent `stale_after` (staleAfterUnix == 0 && !malformed) -> false.
//   - Malformed `stale_after` -> true (MUST NOT be treated as fresh).
//   - Otherwise `now.Unix() >= staleAfterUnix`.
//
// Callers that track pre-epoch or 1970-01-01 timestamps should use IsStaleWithPresence.
func IsStale(staleAfterUnix int64, malformed bool, now time.Time) bool {
	return IsStaleWithPresence(staleAfterUnix, staleAfterUnix != 0, malformed, now)
}

// IsStaleWithPresence evaluates OKF §5.5 staleness with an explicit presence flag
// so valid pre-epoch (< 1970) and epoch-zero (1970-01-01T00:00:00Z) dates are
// never confused with absent freshness metadata.
func IsStaleWithPresence(staleAfterUnix int64, hasStaleAfter, malformed bool, now time.Time) bool {
	if malformed {
		return true
	}
	if !hasStaleAfter {
		return false
	}
	return now.Unix() >= staleAfterUnix
}

// IsStale reports whether d is stale at `now`.
func (d *ParsedDocument) IsStale(now time.Time) bool {
	if d == nil {
		return false
	}
	return IsStaleWithPresence(d.StaleAfterUnix, d.HasStaleAfter, d.MalformedStaleAfter, now)
}
