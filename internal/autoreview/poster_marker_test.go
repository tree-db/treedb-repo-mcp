package autoreview

import (
	"encoding/json"
	"strings"
	"testing"
)

func extractMarkerJSON(t *testing.T, body string) map[string]any {
	t.Helper()
	idx := strings.Index(body, ReviewMarkerPrefix)
	if idx < 0 {
		t.Fatalf("missing review marker prefix in:\n%s", body)
	}
	rest := body[idx+len(ReviewMarkerPrefix):]
	end := strings.Index(rest, ReviewMarkerSuffix)
	if end < 0 {
		t.Fatalf("missing review marker suffix in:\n%s", body)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(rest[:end])), &payload); err != nil {
		t.Fatalf("invalid marker JSON %q: %v", rest[:end], err)
	}
	return payload
}

func TestFormatReviewMarkerWithFindingsSeverityBreakdown(t *testing.T) {
	head := strings.Repeat("a", 40)

	t.Run("zero_findings", func(t *testing.T) {
		body, inline, filtered := FormatReviewComment(PostRequest{
			Repo:    "tree-db/treedb",
			HeadSHA: head,
			Runner:  "pi",
			Model:   "gpt-6.2-sol",
		})
		if len(inline) != 0 || len(filtered) != 0 {
			t.Fatalf("expected 0 inline/filtered, got %d/%d", len(inline), len(filtered))
		}
		if !BodyHasReviewMarkerForSHA(body, head) {
			t.Fatalf("BodyHasReviewMarkerForSHA returned false")
		}
		m := extractMarkerJSON(t, body)
		if int(m["findings"].(float64)) != 0 || int(m["blocking_findings"].(float64)) != 0 {
			t.Fatalf("unexpected counts: %+v", m)
		}
		sc := m["severity_counts"].(map[string]any)
		for _, k := range []string{"critical", "high", "medium", "low"} {
			if int(sc[k].(float64)) != 0 {
				t.Fatalf("expected %s=0, got %+v", k, sc)
			}
		}
	})

	t.Run("mixed_blocking_and_nonblocking", func(t *testing.T) {
		findings := []ReviewFinding{
			{Path: "a.go", Line: 10, Severity: "critical", Title: "Crash", InDiffHunk: true},
			{Path: "b.go", Line: 20, Severity: "high", Title: "Race", InDiffHunk: true},
			{Path: "c.go", Line: 30, Severity: "medium", Title: "Alloc", InDiffHunk: false},
			{Path: "d.go", Line: 40, Severity: "low", Title: "Style", InDiffHunk: true},
		}
		body, inline, filtered := FormatReviewComment(PostRequest{
			Repo:        "tree-db/treedb",
			HeadSHA:     head,
			MinSeverity: "low",
			Runner:      "pi",
			Model:       "gpt-6.2-sol",
			Findings:    findings,
		})
		if len(filtered) != 4 || len(inline) != 3 {
			t.Fatalf("expected 4 filtered / 3 inline, got %d / %d", len(filtered), len(inline))
		}
		if !strings.Contains(body, "**2** blocking [CRITICAL/HIGH], **2** non-blocking [MEDIUM/LOW]") {
			t.Fatalf("expected blocking/non-blocking summary in body:\n%s", body)
		}
		m := extractMarkerJSON(t, body)
		if int(m["findings"].(float64)) != 4 || int(m["blocking_findings"].(float64)) != 2 {
			t.Fatalf("unexpected marker totals: %+v", m)
		}
		sc := m["severity_counts"].(map[string]any)
		if int(sc["critical"].(float64)) != 1 || int(sc["high"].(float64)) != 1 ||
			int(sc["medium"].(float64)) != 1 || int(sc["low"].(float64)) != 1 {
			t.Fatalf("unexpected severity_counts: %+v", sc)
		}
		if !BodyHasReviewMarkerForSHA(body, head) {
			t.Fatalf("BodyHasReviewMarkerForSHA returned false")
		}
	})

	t.Run("nonblocking_only_and_body_fallback", func(t *testing.T) {
		findings := []ReviewFinding{
			{Path: "c.go", Line: 30, Severity: "medium", Title: "Minor cleanup"},
			{Path: "d.go", Line: 40, Severity: "low", Title: "Doc phrasing"},
		}
		body := formatAllFindingsInBody(PostRequest{
			Repo:    "tree-db/treedb",
			HeadSHA: head,
			Runner:  "pi",
			Model:   "gpt-6.2-sol",
		}, findings)
		if !strings.Contains(body, "**0** blocking [CRITICAL/HIGH], **2** non-blocking [MEDIUM/LOW]") {
			t.Fatalf("expected 0 blocking / 2 non-blocking in fallback body:\n%s", body)
		}
		m := extractMarkerJSON(t, body)
		if int(m["findings"].(float64)) != 2 || int(m["blocking_findings"].(float64)) != 0 {
			t.Fatalf("unexpected marker totals: %+v", m)
		}
		sc := m["severity_counts"].(map[string]any)
		if int(sc["medium"].(float64)) != 1 || int(sc["low"].(float64)) != 1 {
			t.Fatalf("unexpected severity_counts: %+v", sc)
		}
	})

	t.Run("unknown_severity_fails_closed_as_blocking", func(t *testing.T) {
		blocking, counts := CountFindingsBySeverity([]ReviewFinding{
			{Path: "x.go", Line: 1, Severity: "bogus"},
		})
		if blocking != 1 || counts.High != 1 {
			t.Fatalf("expected unrecognized severity to fail closed as blocking high, got blocking=%d counts=%+v", blocking, counts)
		}
		// Verify the full FormatReviewComment path (through FilterFindingsBySeverity) retains
		// unrecognized severities at default and low thresholds and marks them blocking high.
		for _, minSev := range []string{"", "low", "medium"} {
			body, inline, filtered := FormatReviewComment(PostRequest{
				Repo:        "tree-db/treedb",
				HeadSHA:     head,
				MinSeverity: minSev,
				Runner:      "pi",
				Model:       "gpt-6.2-sol",
				Findings: []ReviewFinding{
					{Path: "x.go", Line: 12, Severity: "bogus", Title: "Unclassified bug", InDiffHunk: true},
				},
			})
			if len(filtered) != 1 || len(inline) != 1 || filtered[0].Severity != "high" {
				t.Fatalf("minSev=%q: expected 1 retained high finding, got filtered=%+v inline=%d", minSev, filtered, len(inline))
			}
			m := extractMarkerJSON(t, body)
			if int(m["findings"].(float64)) != 1 || int(m["blocking_findings"].(float64)) != 1 {
				t.Fatalf("minSev=%q: unexpected marker totals: %+v", minSev, m)
			}
			sc := m["severity_counts"].(map[string]any)
			if int(sc["high"].(float64)) != 1 {
				t.Fatalf("minSev=%q: expected high=1, got %+v", minSev, sc)
			}
		}
	})
}

func TestFormatReviewFailureMarker_ContentFilterRefusal(t *testing.T) {
	head := strings.Repeat("c", 40)
	marker := FormatReviewFailureMarker(head, ContentFilterRefusalCode, "pi", "gpt-6.2-sol")
	if !BodyHasReviewMarkerForSHA(marker, head) {
		t.Fatalf("expected marker to match head SHA: %s", marker)
	}
	m := extractMarkerJSON(t, marker)
	if m["status"] != StatusFailed {
		t.Fatalf("expected status=%q, got %+v", StatusFailed, m["status"])
	}
	if m["error_class"] != ContentFilterRefusalCode {
		t.Fatalf("expected error_class=%q, got %+v", ContentFilterRefusalCode, m["error_class"])
	}
	if int(m["findings"].(float64)) != 0 {
		t.Fatalf("expected findings=0, got %+v", m["findings"])
	}

	// Normal completed marker must continue to omit error_class.
	okMarker := FormatReviewMarker(head, StatusCompleted, 0, "pi", "gpt-6.2-sol")
	okMap := extractMarkerJSON(t, okMarker)
	if _, exists := okMap["error_class"]; exists {
		t.Fatalf("expected completed marker to omit error_class, got %+v", okMap)
	}
}
