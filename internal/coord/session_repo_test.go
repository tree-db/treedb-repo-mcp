package coord

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestService_SessionRepo(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(t.TempDir(), "coord-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	svc, err := OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("OpenOnManager: %v", err)
	}
	defer svc.Close()

	const sess = "11111111-aaaa-bbbb-cccc-000000000011"

	// Unknown or placeholder sessions return "".
	if got := svc.SessionRepo(sess, ""); got != "" {
		t.Fatalf("unregistered session: got %q, want empty", got)
	}
	if got := svc.SessionRepo("default", ""); got != "" {
		t.Fatalf("placeholder session: got %q, want empty", got)
	}

	// Register repo-a for the session.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "worker-1",
		SessionID: sess,
		Repo:      "org/repo-a",
	}); err != nil {
		t.Fatalf("TouchPresence: %v", err)
	}
	if got := svc.SessionRepo(strings.ToUpper(sess), ""); got != "org/repo-a" {
		t.Fatalf("case-insensitive session lookup: got %q, want org/repo-a", got)
	}

	// Moving the session to repo-b updates the returned repo immediately.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "worker-1",
		SessionID: sess,
		Repo:      "org/repo-b",
	}); err != nil {
		t.Fatalf("TouchPresence move: %v", err)
	}
	if got := svc.SessionRepo(sess, ""); got != "org/repo-b" {
		t.Fatalf("after move: got %q, want org/repo-b", got)
	}

	// Second agent in the same session with a different repo: matching agentID
	// wins when provided, otherwise newest agent wins.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "worker-2",
		SessionID: sess,
		Repo:      "org/repo-c",
	}); err != nil {
		t.Fatalf("TouchPresence worker-2: %v", err)
	}
	if got := svc.SessionRepo(sess, "WORKER-1"); got != "org/repo-b" {
		t.Fatalf("matching agentID: got %q, want org/repo-b", got)
	}
	if got := svc.SessionRepo(sess, "worker-2"); got != "org/repo-c" {
		t.Fatalf("matching worker-2: got %q, want org/repo-c", got)
	}

	// Cross-repo passive MCP tool call must NOT overwrite the registered repo.
	svc.TouchPresencePassive(TouchPresenceInput{
		AgentID:   "worker-1",
		SessionID: sess,
		Repo:      "org/other-cross-repo",
		LastTool:  "search_code",
		IncCalls:  true,
	})
	if got := svc.SessionRepo(sess, "worker-1"); got != "org/repo-b" {
		t.Fatalf("after passive cross-repo call: got %q, want org/repo-b", got)
	}

	// Passive-only session without explicit registration must NOT derive a repo.
	const passiveSess = "22222222-aaaa-bbbb-cccc-000000000022"
	svc.TouchPresencePassive(TouchPresenceInput{
		AgentID:   "passive-only-agent",
		SessionID: passiveSess,
		Repo:      "org/passive-only",
		LastTool:  "search_code",
		IncCalls:  true,
	})
	if got := svc.SessionRepo(passiveSess, "passive-only-agent"); got != "" {
		t.Fatalf("passive-only session: got %q, want empty", got)
	}

	// Explicit RecordTurn sets RegisteredRepo even though it updates presence passively.
	const turnSess = "33333333-aaaa-bbbb-cccc-000000000033"
	if _, err := svc.RecordTurn(ctx, TurnInput{
		AgentID:   "turn-worker",
		SessionID: turnSess,
		Repo:      "org/turn-repo",
		Status:    "working",
		Summary:   "registered via RecordTurn",
	}); err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}
	if got := svc.SessionRepo(turnSess, "turn-worker"); got != "org/turn-repo" {
		t.Fatalf("after RecordTurn: got %q, want org/turn-repo", got)
	}

	// Changing sessions clears any prior RegisteredRepo so passive presence in a
	// new session cannot inherit the previous session's registered repo.
	const newSess = "44444444-aaaa-bbbb-cccc-000000000044"
	svc.TouchPresencePassive(TouchPresenceInput{
		AgentID:   "turn-worker",
		SessionID: newSess,
		Repo:      "org/passive-in-new-session",
		LastTool:  "search_code",
		IncCalls:  true,
	})
	if got := svc.SessionRepo(newSess, "turn-worker"); got != "" {
		t.Fatalf("passive touch after session change: got %q, want empty", got)
	}
	// Explicit registration in the new session sets the new session's repo.
	if _, err := svc.RecordTurn(ctx, TurnInput{
		AgentID:   "turn-worker",
		SessionID: newSess,
		Repo:      "org/new-session-repo",
		Status:    "working",
		Summary:   "registered in new session",
	}); err != nil {
		t.Fatalf("RecordTurn(newSess): %v", err)
	}
	if got := svc.SessionRepo(newSess, "turn-worker"); got != "org/new-session-repo" {
		t.Fatalf("after RecordTurn in new session: got %q, want org/new-session-repo", got)
	}
}
