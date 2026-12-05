package coord

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPresenceRecord_IdentityFieldsAndRedaction(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	ctx := context.Background()

	// 1. Legacy JSON without the 4 new identity fields decodes cleanly.
	legacyJSON := `{"agent_id":"legacy-agent","agent_lower":"legacy-agent","repo":"snissn/gomap","status":"working","last_seen_at":1700000000}`
	var legacyRec AgentPresenceRecord
	if err := DecodeAgentPresenceRecord([]byte(legacyJSON), &legacyRec); err != nil {
		t.Fatalf("DecodeAgentPresenceRecord(legacy): %v", err)
	}
	if legacyRec.AgentID != "legacy-agent" || legacyRec.DisplayName != "" || legacyRec.LatestPromptPreview != "" || legacyRec.ActiveRepo != "" || legacyRec.ResumeCommand != "" {
		t.Fatalf("unexpected legacy decode: %+v", legacyRec)
	}

	// 2. DecodeTouchPresenceInput decodes the 4 new identity fields strictly.
	longPrompt := "Investigate token sk-1234567890abcdef1234567890abcdef and " + strings.Repeat("x", 300)
	inJSON := `{"agent_id":"agy-obs-worker","session_id":"sess-abc-123","repo":"snissn/gomap","active_repo":"snissn/treedb-repo-mcp","display_name":"Observability Trace Explorer","latest_prompt_preview":"` + longPrompt + `","resume_command":"agy --resume sess-abc-123","status":"working"}`
	var in TouchPresenceInput
	if err := DecodeTouchPresenceInput([]byte(inJSON), &in); err != nil {
		t.Fatalf("DecodeTouchPresenceInput: %v", err)
	}
	if in.DisplayName != "Observability Trace Explorer" || in.ActiveRepo != "snissn/treedb-repo-mcp" || in.ResumeCommand != "agy --resume sess-abc-123" {
		t.Fatalf("unexpected decoded input: %+v", in)
	}

	// 3. TouchPresence persists the 4 identity fields, redacts secrets, and caps latest_prompt_preview <= 240 runes.
	rec, err := svc.TouchPresence(ctx, in)
	if err != nil {
		t.Fatalf("TouchPresence: %v", err)
	}
	if rec.DisplayName != "Observability Trace Explorer" {
		t.Fatalf("expected display_name preserved, got %q", rec.DisplayName)
	}
	if rec.ActiveRepo != "snissn/treedb-repo-mcp" {
		t.Fatalf("expected active_repo preserved, got %q", rec.ActiveRepo)
	}
	if rec.ResumeCommand != "agy --resume sess-abc-123" {
		t.Fatalf("expected resume_command preserved, got %q", rec.ResumeCommand)
	}
	if strings.Contains(rec.LatestPromptPreview, "sk-1234567890abcdef1234567890abcdef") {
		t.Fatalf("expected secret redacted in latest_prompt_preview, got %q", rec.LatestPromptPreview)
	}
	if n := utf8.RuneCountInString(rec.LatestPromptPreview); n == 0 || n > 240 {
		t.Fatalf("expected 1..240 runes for latest_prompt_preview, got %d (%q)", n, rec.LatestPromptPreview)
	}

	// 4. ListActiveAgents surfaces all 4 identity fields on AgentSummary.
	agents, _ := svc.ListActiveAgents(ctx, ActiveAgentsOptions{})
	var found *AgentSummary
	for i := range agents {
		if agents[i].AgentID == "agy-obs-worker" {
			found = &agents[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected agy-obs-worker in ListActiveAgents, got %+v", agents)
	}
	if found.DisplayName != "Observability Trace Explorer" ||
		found.ActiveRepo != "snissn/treedb-repo-mcp" ||
		found.ResumeCommand != "agy --resume sess-abc-123" ||
		found.LatestPromptPreview == "" ||
		strings.Contains(found.LatestPromptPreview, "sk-1234567890abcdef1234567890abcdef") {
		t.Fatalf("unexpected AgentSummary identity fields: %+v", *found)
	}
}
