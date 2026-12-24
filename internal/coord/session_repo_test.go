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
}
