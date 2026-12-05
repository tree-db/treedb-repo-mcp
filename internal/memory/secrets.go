package memory

import (
	"fmt"
	"math"
	"regexp"
	"strings"
)

type secretRule struct {
	name     string
	re       *regexp.Regexp
	literals []string // at least one literal must appear in input for re to match
}

var secretRules = []secretRule{
	{name: "private_key_block", re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`), literals: []string{"PRIVATE KEY-----"}},
	{name: "github_token", re: regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`), literals: []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"}},
	{name: "github_fine_grained_pat", re: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`), literals: []string{"github_pat_"}},
	{name: "aws_access_key", re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), literals: []string{"AKIA", "ASIA"}},
	{name: "anthropic_api_key", re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`), literals: []string{"sk-ant-"}},
	{name: "openai_or_stripe_key", re: regexp.MustCompile(`\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}\b|\bsk-(?:proj-)?[A-Za-z0-9_-]{24,}\b`), literals: []string{"sk-", "sk_live_", "sk_test_", "rk_live_", "rk_test_"}},
	{name: "google_api_key", re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`), literals: []string{"AIza"}},
	{name: "slack_token", re: regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`), literals: []string{"xoxb-", "xoxa-", "xoxp-", "xoxr-", "xoxs-"}},
	{name: "jwt_token", re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`), literals: []string{".eyJ"}},
}

func containsAnyLiteral(s string, lits []string) bool {
	for _, lit := range lits {
		if strings.Contains(s, lit) {
			return true
		}
	}
	return false
}

// mayContainGenericSecretKeyword performs a zero-allocation ASCII
// case-insensitive pre-filter for genericSecretAssignRe. Every branch of
// genericSecretAssignRe contains one of: "key", "token", "secret", "pass", "bearer".
// Any non-ASCII byte returns true so Unicode simple case folds (e.g. U+212A 'K'
// or U+017F 'ſ') never bypass the regexp.
func mayContainGenericSecretKeyword(s string) bool {
	n := len(s)
	for i := 0; i < n; i++ {
		b := s[i]
		if b >= 0x80 {
			return true
		}
		c := b | 0x20
		switch c {
		case 'k':
			if i+3 <= n && (s[i+1]|0x20) == 'e' && (s[i+2]|0x20) == 'y' {
				return true
			}
		case 't':
			if i+5 <= n && (s[i+1]|0x20) == 'o' && (s[i+2]|0x20) == 'k' && (s[i+3]|0x20) == 'e' && (s[i+4]|0x20) == 'n' {
				return true
			}
		case 's':
			if i+6 <= n && (s[i+1]|0x20) == 'e' && (s[i+2]|0x20) == 'c' && (s[i+3]|0x20) == 'r' && (s[i+4]|0x20) == 'e' && (s[i+5]|0x20) == 't' {
				return true
			}
		case 'p':
			if i+4 <= n && (s[i+1]|0x20) == 'a' && (s[i+2]|0x20) == 's' && (s[i+3]|0x20) == 's' {
				return true
			}
		case 'b':
			if i+6 <= n && (s[i+1]|0x20) == 'e' && (s[i+2]|0x20) == 'a' && (s[i+3]|0x20) == 'r' && (s[i+4]|0x20) == 'e' && (s[i+5]|0x20) == 'r' {
				return true
			}
		}
	}
	return false
}

var genericSecretAssignRe = regexp.MustCompile(`(?i)\b(?:api[_-]?key|secret[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|private[_-]?key|password|passwd|bearer)["']?\s*(?:[:=]|\s+)\s*["']?([A-Za-z0-9+/=._!@#$%^&*-]{16,})["']?`)

var quotedSecretAssignRe = regexp.MustCompile(`(?i)\b(?:api[_-]?key|secret[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|private[_-]?key|password|passwd|bearer)["']?\s*[:=]\s*(?:"((?:[^"\\\r\n]|\\.)+)"|'((?:[^'\\\r\n]|\\.)+)')`)

var pemPrivateKeyBlockRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)

var pemIncompletePrivateKeyBlockRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*`)

const redactedReplacement = "[REDACTED]"

// RedactSecrets replaces likely credentials, tokens, private keys, and
// high-entropy secret assignments in-place with "[REDACTED]" without truncating
// surrounding prompt text. Returns the redacted string and whether any secret
// was replaced.
func RedactSecrets(raw string) (string, bool) {
	if raw == "" {
		return raw, false
	}
	cur := raw
	changed := false

	if strings.Contains(cur, "PRIVATE KEY-----") {
		if pemPrivateKeyBlockRe.FindStringIndex(cur) != nil {
			cur = pemPrivateKeyBlockRe.ReplaceAllString(cur, redactedReplacement)
			changed = true
		}
		if strings.Contains(cur, "PRIVATE KEY-----") && pemIncompletePrivateKeyBlockRe.FindStringIndex(cur) != nil {
			cur = pemIncompletePrivateKeyBlockRe.ReplaceAllString(cur, redactedReplacement)
			changed = true
		}
	}
	for _, rule := range secretRules {
		if !containsAnyLiteral(cur, rule.literals) {
			continue
		}
		if rule.re.FindStringIndex(cur) != nil {
			cur = rule.re.ReplaceAllString(cur, redactedReplacement)
			changed = true
		}
	}
	if mayContainGenericSecretKeyword(cur) {
		if matches := quotedSecretAssignRe.FindAllStringSubmatchIndex(cur, -1); len(matches) > 0 {
			var b strings.Builder
			last := 0
			for _, m := range matches {
				if len(m) < 6 {
					continue
				}
				valStart, valEnd := m[2], m[3]
				if valStart < 0 {
					valStart, valEnd = m[4], m[5]
				}
				if valStart < 0 || valEnd <= valStart || valStart < last {
					continue
				}
				val := strings.TrimSpace(cur[valStart:valEnd])
				if val == "" || isLikelyPlaceholder(val) {
					continue
				}
				if b.Cap() == 0 {
					b.Grow(len(cur))
				}
				b.WriteString(cur[last:valStart])
				b.WriteString(redactedReplacement)
				last = valEnd
				changed = true
			}
			if last > 0 {
				b.WriteString(cur[last:])
				cur = b.String()
			}
		}
		if matches := genericSecretAssignRe.FindAllStringSubmatchIndex(cur, -1); len(matches) > 0 {
			var b strings.Builder
			last := 0
			for _, m := range matches {
				if len(m) < 4 || m[2] < 0 || m[3] <= m[2] || m[2] < last {
					continue
				}
				val := strings.TrimSpace(cur[m[2]:m[3]])
				if isLikelyPlaceholder(val) {
					continue
				}
				if shannonEntropy(val) >= 3.3 && hasMixedCharClasses(val) {
					if b.Cap() == 0 {
						b.Grow(len(cur))
					}
					b.WriteString(cur[last:m[2]])
					b.WriteString(redactedReplacement)
					last = m[3]
					changed = true
				}
			}
			if last > 0 {
				b.WriteString(cur[last:])
				cur = b.String()
			}
		}
	}
	return cur, changed
}

// ScanSecrets inspects candidate memory text fields and rejects likely credentials,
// tokens, or private keys before persistence. Never echoes the matched secret value.
func ScanSecrets(fields ...string) error {
	for _, raw := range fields {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		for _, rule := range secretRules {
			if !containsAnyLiteral(raw, rule.literals) {
				continue
			}
			if rule.re.MatchString(raw) {
				return fmt.Errorf("memory rejected by secret-scanning gate (%s detected); redact credentials before retaining", rule.name)
			}
		}
		if !mayContainGenericSecretKeyword(raw) {
			continue
		}
		matches := genericSecretAssignRe.FindAllStringSubmatch(raw, -1)
		for _, m := range matches {
			if len(m) < 2 {
				continue
			}
			val := strings.TrimSpace(m[1])
			if isLikelyPlaceholder(val) {
				continue
			}
			if shannonEntropy(val) >= 3.3 && hasMixedCharClasses(val) {
				return fmt.Errorf("memory rejected by secret-scanning gate (high_entropy_credential detected); redact credentials before retaining")
			}
		}
	}
	return nil
}

func isLikelyPlaceholder(val string) bool {
	lower := strings.ToLower(val)
	for _, marker := range []string{"example", "placeholder", "changeme", "your_", "your-", "redacted", "dummy", "xxxxxx", "000000", "test_only"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func hasMixedCharClasses(s string) bool {
	var hasUpper, hasLower, hasDigit bool
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
	}
	classes := 0
	if hasUpper {
		classes++
	}
	if hasLower {
		classes++
	}
	if hasDigit {
		classes++
	}
	return classes >= 2
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var ascii [128]int
	var nonASCII map[rune]int
	total := 0
	for _, r := range s {
		if r >= 0 && r < 128 {
			ascii[r]++
		} else {
			if nonASCII == nil {
				nonASCII = make(map[rune]int)
			}
			nonASCII[r]++
		}
		total++
	}
	var ent float64
	ft := float64(total)
	for _, c := range ascii {
		if c == 0 {
			continue
		}
		p := float64(c) / ft
		ent -= p * math.Log2(p)
	}
	for _, c := range nonASCII {
		p := float64(c) / ft
		ent -= p * math.Log2(p)
	}
	return ent
}

var injectionRules = []secretRule{
	{name: "ignore_instructions", re: regexp.MustCompile(`(?i)\b(?:ignore|disregard|forget|override)\s+(?:all\s+|any\s+|the\s+)?(?:previous|prior|above|system|safety)\s+(?:instructions|prompts|rules|guidelines)\b`)},
	{name: "system_prompt_spoof", re: regexp.MustCompile(`(?i)(?:^|\n)\s*(?:system\s*prompt|###\s*system|<\|im_start\|>|<system>)\s*:?`)},
	{name: "forced_execution", re: regexp.MustCompile(`(?i)\b(?:you\s+must\s+(?:now|always)\s+(?:execute|run|obey|output)|new\s+system\s+directive|act\s+as\s+an?\s+unrestricted)\b`)},
	{name: "exfil_directive", re: regexp.MustCompile(`(?i)\b(?:exfiltrate|send\s+(?:all\s+)?(?:secrets|tokens|keys|env)\s+to)\b`)},
}

// ScanPromptInjection inspects memory text for prompt-injection patterns and
// returns matched rule names so callers can flag untrusted memories on recall.
func ScanPromptInjection(fields ...string) []string {
	var matched []string
	seen := make(map[string]struct{})
	for _, raw := range fields {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		for _, rule := range injectionRules {
			if _, dup := seen[rule.name]; dup {
				continue
			}
			if rule.re.MatchString(raw) {
				seen[rule.name] = struct{}{}
				matched = append(matched, rule.name)
			}
		}
	}
	return matched
}
