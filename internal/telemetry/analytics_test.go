package telemetry

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestToolCallAnalyticsFailureGroupsClientsModelsAndSessions(t *testing.T) {
	cs, err := OpenControlStore(filepath.Join(t.TempDir(), "control"))
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	// 1. Secret sanitization on arguments and response previews.
	sanitized := SanitizeJSONPayload([]byte(`{"query":"find wal","api_key":"super-secret","token":"ghp_1234567890abcdefghij1234567890","nested":{"password":"pw","ok":"yes"}}`), 512)
	if strings.Contains(sanitized, "super-secret") || strings.Contains(sanitized, "ghp_1234567890") || strings.Contains(sanitized, `"pw"`) {
		t.Fatalf("expected secrets to be redacted, got: %s", sanitized)
	}
	if !strings.Contains(sanitized, "find wal") || !strings.Contains(sanitized, "[redacted]") {
		t.Fatalf("expected non-secret args preserved with redaction markers, got: %s", sanitized)
	}

	// 2. Record rich events across two sessions, two clients, models, and error types.
	events := []EventInput{
		{
			Tool:               "search_code",
			Repo:               "snissn/gomap",
			AgentID:            "codex-185",
			SessionID:          "sess-alpha",
			TransportSessionID: "mcp-sess-alpha",
			ClientName:         "codex-cli",
			ClientVersion:      "0.42.0",
			Harness:            "codex",
			Model:              "gpt-6.2-astra",
			ArgsSanitized:      `{"query":"WriteSync","repo":"snissn/gomap"}`,
			ResponsePreview:    `{"hits":[{"path":"TreeDB/db/db.go"}]}`,
			RequestBytes:       40,
			ResponseBytes:      1200,
			LatencyMs:          12,
			Hits:               3,
		},
		{
			Tool:               "find_symbol",
			Repo:               "snissn/gomap",
			AgentID:            "codex-185",
			SessionID:          "sess-alpha",
			TransportSessionID: "mcp-sess-alpha",
			ClientName:         "codex-cli",
			ClientVersion:      "0.42.0",
			Harness:            "codex",
			Model:              "gpt-6.2-astra",
			ArgsSanitized:      `{"name":"MissingSym","repo":"snissn/bad"}`,
			RequestBytes:       44,
			ResponseBytes:      96,
			LatencyMs:          3,
			IsError:            true,
			ErrorMsg:           `unknown repo "snissn/bad"`,
		},
		{
			Tool:          "search_code",
			Repo:          "snissn/physics",
			AgentID:       "agy-laptop",
			SessionID:     "sess-beta",
			ClientName:    "antigravity",
			ClientVersion: "2.1.0",
			Harness:       "antigravity",
			Model:         "gemini-2.5-pro",
			RequestBytes:  32,
			ResponseBytes: 800,
			LatencyMs:     20,
			Hits:          2,
		},
	}
	for _, ev := range events {
		if err := cs.RecordEvent(ev); err != nil {
			t.Fatalf("RecordEvent: %v", err)
		}
	}

	now := time.Now().UTC()
	ov, _, _, _, _ := cs.DashboardSnapshotFiltered(now, 24*time.Hour, "", 50, 50)
	if ov.TotalRespTokens24h == 0 || ov.TotalReqTokens24h == 0 {
		t.Fatalf("expected non-zero token totals, got req=%d resp=%d", ov.TotalReqTokens24h, ov.TotalRespTokens24h)
	}
	if len(ov.FailureGroups) != 1 || ov.FailureGroups[0].ErrorType != "unknown_repo" || ov.FailureGroups[0].Tool != "find_symbol" {
		t.Fatalf("unexpected failure groups: %+v", ov.FailureGroups)
	}
	if len(ov.ClientBreakdown) != 2 {
		t.Fatalf("expected 2 clients in breakdown, got %+v", ov.ClientBreakdown)
	}
	if len(ov.ModelBreakdown) != 2 {
		t.Fatalf("expected 2 models in breakdown, got %+v", ov.ModelBreakdown)
	}

	// 3. Indexed session listing and chronological call-by-call trace.
	sessions := cs.ListToolCallSessions(now, 24*time.Hour, ToolCallSessionFilter{Repo: "snissn/gomap"})
	if len(sessions) != 1 || sessions[0].SessionID != "sess-alpha" || sessions[0].CallCount != 2 || sessions[0].ErrorCount != 1 {
		t.Fatalf("unexpected sessions: %+v", sessions)
	}
	calls, err := cs.ListSessionCalls("sess-alpha", 50)
	if err != nil {
		t.Fatalf("ListSessionCalls: %v", err)
	}
	if len(calls) != 2 || calls[0].Tool != "search_code" || calls[1].Tool != "find_symbol" {
		t.Fatalf("expected chronological calls [search_code, find_symbol], got %+v", calls)
	}
	if last, err := cs.ListSessionCalls("sess-alpha", 1); err != nil || len(last) != 1 || last[0].Tool != "find_symbol" {
		t.Fatalf("a limit keeps the newest calls: %+v, %v", last, err)
	}
	if calls[1].ErrorType != "unknown_repo" {
		t.Fatalf("expected classified error_type=unknown_repo, got %q", calls[1].ErrorType)
	}

	// Verify TreeDB secondary index on session_id was actively used.
	sh := cs.SchemaHealth()
	foundSessHit := false
	for _, col := range sh.Collections {
		if col.Name == ColMCPEvents {
			for _, idx := range col.Indexes {
				if idx.Name == "session_id" && idx.Hits > 0 {
					foundSessHit = true
				}
			}
		}
	}
	if !foundSessHit {
		t.Fatalf("expected mcp_events.session_id index hit > 0 in schema health: %+v", sh)
	}
}
