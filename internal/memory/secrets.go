package memory

import (
	"fmt"
	"math"
	"regexp"
	"strings"
)

type secretRule struct {
	name string
	re   *regexp.Regexp
}

var secretRules = []secretRule{
	{name: "private_key_block", re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
	{name: "github_token", re: regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`)},
	{name: "github_fine_grained_pat", re: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`)},
	{name: "aws_access_key", re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{name: "anthropic_api_key", re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`)},
	{name: "openai_or_stripe_key", re: regexp.MustCompile(`\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}\b|\bsk-(?:proj-)?[A-Za-z0-9_-]{24,}\b`)},
	{name: "google_api_key", re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{name: "slack_token", re: regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`)},
	{name: "jwt_token", re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)},
}

var genericSecretAssignRe = regexp.MustCompile(`(?i)\b(?:api[_-]?key|secret[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|private[_-]?key|password|passwd|bearer)["']?\s*(?:[:=]|\s+)\s*["']?([A-Za-z0-9+/=._!@#$%^&*-]{16,})["']?`)

// ScanSecrets inspects candidate memory text fields and rejects likely credentials,
// tokens, or private keys before persistence. Never echoes the matched secret value.
func ScanSecrets(fields ...string) error {
	for _, raw := range fields {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		for _, rule := range secretRules {
			if rule.re.MatchString(raw) {
				return fmt.Errorf("memory rejected by secret-scanning gate (%s detected); redact credentials before retaining", rule.name)
			}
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
	for _, marker := range []string{"example", "placeholder", "changeme", "your_", "redacted", "dummy", "xxxxxx", "000000", "test_only"} {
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
	counts := make(map[rune]int)
	total := 0
	for _, r := range s {
		counts[r]++
		total++
	}
	var ent float64
	ft := float64(total)
	for _, c := range counts {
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
