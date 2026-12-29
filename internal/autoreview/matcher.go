package autoreview

import (
	"path"
	"strings"
)

// NormalizeRepoPattern normalizes a repository slug or glob pattern by trimming
// whitespace, lowercasing, stripping optional URL/host/SSH prefixes (https://,
// http://, ssh://git@, git@github.com:, www.github.com/, github.com/), and
// stripping trailing "/" and ".git" suffixes.
func NormalizeRepoPattern(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "ssh://git@")
	s = strings.TrimPrefix(s, "git@github.com:")
	s = strings.TrimPrefix(s, "www.github.com/")
	s = strings.TrimPrefix(s, "github.com/")
	s = strings.TrimLeft(s, "/")
	for {
		prev := s
		s = strings.TrimRight(s, "/")
		s = strings.TrimSuffix(s, ".git")
		if s == prev {
			break
		}
	}
	return s
}

// MatchAllowlist reports whether repo is permitted by allowlist and not excluded
// by denylist using path.Match glob matching on normalized "owner/repo" patterns.
// Target must normalize to a valid two-segment "owner/repo" identifier.
// Denylist always overrides allowlist, and invalid or malformed nonblank
// denylist patterns fail closed.
func MatchAllowlist(repo string, allowlist, denylist []string) bool {
	target := NormalizeRepoPattern(repo)
	if !isTwoSegmentRepo(target) {
		return false
	}
	for _, pat := range denylist {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		norm := NormalizeRepoPattern(pat)
		if !isTwoSegmentRepo(norm) {
			return false
		}
		ok, err := path.Match(norm, target)
		if err != nil || ok {
			return false
		}
	}
	if len(allowlist) == 0 {
		return false
	}
	for _, pat := range allowlist {
		norm := NormalizeRepoPattern(pat)
		if !isTwoSegmentRepo(norm) {
			continue
		}
		ok, err := path.Match(norm, target)
		if err == nil && ok {
			return true
		}
	}
	return false
}

// ReviewPriority classifies repository scheduling priority for auto-review workers.
type ReviewPriority string

const (
	ReviewPriorityHigh   ReviewPriority = "high"
	ReviewPriorityNormal ReviewPriority = "normal"
	ReviewPriorityLow    ReviewPriority = "low"
)

// ResolveRepoPriority resolves repo against highPatterns and lowPatterns using
// normalized "owner/repo" glob matching. Exact repo patterns beat wildcard
// patterns; at equal specificity low beats high (matching denylist > allowlist
// semantics). Non-two-segment targets default to ReviewPriorityNormal, and
// malformed patterns in either list are ignored safely.
func ResolveRepoPriority(repo string, highPatterns, lowPatterns []string) ReviewPriority {
	target := NormalizeRepoPattern(repo)
	if !isTwoSegmentRepo(target) {
		return ReviewPriorityNormal
	}
	lowExact, lowGlob := matchPriorityPatterns(target, lowPatterns)
	highExact, highGlob := matchPriorityPatterns(target, highPatterns)
	switch {
	case lowExact:
		return ReviewPriorityLow
	case highExact:
		return ReviewPriorityHigh
	case lowGlob:
		return ReviewPriorityLow
	case highGlob:
		return ReviewPriorityHigh
	default:
		return ReviewPriorityNormal
	}
}

func matchPriorityPatterns(target string, patterns []string) (exactMatch, globMatch bool) {
	for _, pat := range patterns {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		norm := NormalizeRepoPattern(pat)
		if !isTwoSegmentRepo(norm) {
			continue
		}
		ok, err := path.Match(norm, target)
		if err != nil || !ok {
			continue
		}
		if hasUnescapedGlobMeta(norm) {
			globMatch = true
		} else {
			exactMatch = true
		}
	}
	return exactMatch, globMatch
}

func isTwoSegmentRepo(norm string) bool {
	owner, repo, ok := strings.Cut(norm, "/")
	return ok && owner != "" && repo != "" && !strings.Contains(repo, "/")
}

// ExtractAllowlistOrgs returns unique concrete organization prefixes for
// wildcard allowlist patterns (e.g., "github.com/tree-db/*" -> ["tree-db"]).
// Literal glob escapes in owner names (e.g., "tree\\-db/*") are unescaped before
// deduplication. Exact "owner/repo" entries and wildcard owners (e.g., "*/*")
// are skipped.
func ExtractAllowlistOrgs(allowlist []string) []string {
	if len(allowlist) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(allowlist))
	out := make([]string, 0, len(allowlist))
	for _, pat := range allowlist {
		norm := NormalizeRepoPattern(pat)
		ownerRaw, repo, ok := strings.Cut(norm, "/")
		if !ok || ownerRaw == "" || repo == "" || strings.Contains(repo, "/") {
			continue
		}
		owner, literal := unescapeLiteralGlobOwner(ownerRaw)
		if !literal || owner == "" {
			continue
		}
		if !hasUnescapedGlobMeta(repo) {
			continue
		}
		if _, dup := seen[owner]; dup {
			continue
		}
		seen[owner] = struct{}{}
		out = append(out, owner)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func unescapeLiteralGlobOwner(owner string) (string, bool) {
	if !strings.ContainsAny(owner, `\*?[`) {
		return owner, true
	}
	var b strings.Builder
	b.Grow(len(owner))
	for i := 0; i < len(owner); i++ {
		switch owner[i] {
		case '\\':
			if i+1 >= len(owner) {
				return "", false
			}
			i++
			b.WriteByte(owner[i])
		case '*', '?', '[':
			return "", false
		default:
			b.WriteByte(owner[i])
		}
	}
	return b.String(), true
}

func hasUnescapedGlobMeta(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 >= len(s) {
				return false
			}
			i++
		case '*', '?', '[':
			return true
		}
	}
	return false
}
