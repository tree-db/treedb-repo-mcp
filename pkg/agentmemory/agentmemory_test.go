package agentmemory_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	treedb "github.com/snissn/gomap/TreeDB"
	backenddb "github.com/snissn/gomap/TreeDB/db"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/store"
	"github.com/snissn/treedb-repo-mcp/pkg/agentmemory"
)

func TestEmbeddedAgentMemoryEngineAndMCPHandler(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "mem")

	eng, err := agentmemory.Open(agentmemory.Options{
		DataDir: dataDir,
		Embedding: agentmemory.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 64,
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !eng.HasVectors() {
		t.Fatalf("expected HasVectors()=true")
	}

	mv, err := eng.Retain(ctx, agentmemory.RetainInput{
		Namespace: "global",
		Kind:      "decision",
		Title:     "Zero-container embedded memory",
		Body:      "TreeDB embeds hybrid vector search and 2-hop graph traversal in a single Go binary.",
		Entities:  []string{"TreeDB", "Go"},
		Relations: []agentmemory.RelationInput{{Src: "TreeDB", Relation: "written_in", Dst: "Go"}},
	})
	if err != nil {
		t.Fatalf("Retain: %v", err)
	}

	promoted, err := eng.UpdateVerification(ctx, mv.ID, "owner_confirmed")
	if err != nil || promoted.VerificationStatus != "owner_confirmed" {
		t.Fatalf("UpdateVerification: %+v err=%v", promoted, err)
	}

	if _, err := eng.Handoff(ctx, agentmemory.HandoffInput{
		Branch:  "main",
		Summary: "Embedded pkg/agentmemory ready for callers.",
	}); err != nil {
		t.Fatalf("Handoff: %v", err)
	}

	pack, err := eng.Pack(ctx, agentmemory.PackOptions{
		Query:     "embedded hybrid vector graph",
		Branch:    "main",
		MaxTokens: 600,
	})
	if err != nil || pack.Handoff == nil || len(pack.Memories) == 0 || pack.EstimatedTokens > 600 {
		t.Fatalf("Pack: %+v err=%v", pack, err)
	}

	// Verify embeddable Streamable HTTP MCP handler
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	eng.MCPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("MCPHandler status=%d body=%s", rec.Code, rec.Body.String())
	}
	var env struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || len(env.Result.Tools) != 12 {
		t.Fatalf("expected 12 tools from MCPHandler, got %d err=%v", len(env.Result.Tools), err)
	}

	// Verify embedded coordination APIs (leases + messaging) persist across reopen
	acq, err := eng.AcquireLease(ctx, agentmemory.AcquireLeaseInput{
		Resource: "pr:3848",
		AgentID:  "agent-alpha",
		Summary:  "Working on PR 3848",
		TTLSec:   120,
	})
	if err != nil || !acq.Acquired || acq.Lease == nil || acq.Lease.FenceToken != 1 {
		t.Fatalf("AcquireLease: %+v err=%v", acq, err)
	}
	msg, err := eng.SendMessage(ctx, agentmemory.SendMessageInput{
		FromAgentID: "agent-alpha",
		ToAgentID:   "agent-beta",
		Subject:     "Heads up",
		Body:        "Claimed PR 3848",
	})
	if err != nil || msg.ID == "" {
		t.Fatalf("SendMessage: %+v err=%v", msg, err)
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify persistence
	eng2, err := agentmemory.Open(agentmemory.Options{
		DataDir: dataDir,
		Embedding: agentmemory.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 64,
		},
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer eng2.Close()

	g, err := eng2.QueryGraph(ctx, agentmemory.GraphQueryOptions{Entity: "TreeDB", Hops: 1})
	if err != nil || len(g.Edges) == 0 {
		t.Fatalf("QueryGraph after reopen: edges=%d err=%v", len(g.Edges), err)
	}
	leaseAfter, err := eng2.InspectLease(ctx, "pr:3848")
	if err != nil || leaseAfter == nil || leaseAfter.HolderAgentID != "agent-alpha" || leaseAfter.FenceToken != 1 {
		t.Fatalf("InspectLease after reopen: %+v err=%v", leaseAfter, err)
	}
	inboxAfter, err := eng2.Inbox(ctx, agentmemory.InboxOptions{AgentID: "agent-beta"})
	if err != nil || inboxAfter.UnreadCount != 1 {
		t.Fatalf("Inbox after reopen: %+v err=%v", inboxAfter, err)
	}
	if _, err := eng2.AckMessages(ctx, agentmemory.AckInput{AgentID: "agent-beta", MessageID: msg.ID}); err != nil {
		t.Fatalf("AckMessages: %v", err)
	}
}

func TestAgentMemoryDefaultCommandWALDurableAndLegacyNoWALReopen(t *testing.T) {
	ctx := context.Background()

	// 1. Fresh DB defaults to ProfileCommandWALDurable and persists across reopen.
	freshDir := filepath.Join(t.TempDir(), "fresh-wal")
	eng, err := agentmemory.Open(agentmemory.Options{
		DataDir: freshDir,
		Compat:  "server-memory",
	})
	if err != nil {
		t.Fatalf("Open fresh: %v", err)
	}
	mv, err := eng.Retain(ctx, agentmemory.RetainInput{
		Namespace: "global",
		Kind:      "fact",
		Title:     "WAL default",
		Body:      "Fresh agentmemory DBs use command_wal_durable by default.",
	})
	if err != nil {
		_ = eng.Close()
		t.Fatalf("Retain: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Close fresh: %v", err)
	}

	persisted, hasPersisted, err := backenddb.LoadPersistedDurabilityProfile((config.Config{DataDir: freshDir}).DBDir())
	if err != nil || !hasPersisted {
		t.Fatalf("LoadPersistedDurabilityProfile: persisted=%q has=%v err=%v", persisted, hasPersisted, err)
	}
	if string(persisted) != string(treedb.ProfileCommandWALDurable) {
		t.Fatalf("fresh DB persisted profile = %q, want %q", persisted, treedb.ProfileCommandWALDurable)
	}

	engReopen, err := agentmemory.Open(agentmemory.Options{DataDir: freshDir})
	if err != nil {
		t.Fatalf("Reopen fresh: %v", err)
	}
	recall, err := engReopen.Recall(ctx, agentmemory.RecallOptions{Query: "command_wal_durable"})
	if err != nil || len(recall.Memories) == 0 || recall.Memories[0].ID != mv.ID {
		_ = engReopen.Close()
		t.Fatalf("Recall after reopen: %+v err=%v", recall, err)
	}
	if err := engReopen.Close(); err != nil {
		t.Fatalf("Close reopen: %v", err)
	}

	// 2. Pre-existing no_wal_fast DB reopens cleanly via agentmemory.Open without failing closed.
	legacyDir := filepath.Join(t.TempDir(), "legacy-nowal")
	legacyStore, err := store.Open(config.Config{
		DataDir:           legacyDir,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileNoWALFast,
	}, false)
	if err != nil {
		t.Fatalf("store.Open legacy no_wal_fast: %v", err)
	}
	if err := legacyStore.SyncDurable(); err != nil {
		_ = legacyStore.Close()
		t.Fatalf("legacy SyncDurable: %v", err)
	}
	if err := legacyStore.Close(); err != nil {
		t.Fatalf("legacy Close: %v", err)
	}

	legacyEng, err := agentmemory.Open(agentmemory.Options{DataDir: legacyDir})
	if err != nil {
		t.Fatalf("agentmemory.Open legacy no_wal_fast failed: %v", err)
	}
	if _, err := legacyEng.Retain(ctx, agentmemory.RetainInput{
		Namespace: "global",
		Kind:      "fact",
		Title:     "Legacy DB still writable",
		Body:      "Reopened no_wal_fast store remains writable.",
	}); err != nil {
		_ = legacyEng.Close()
		t.Fatalf("Retain on legacy no_wal_fast: %v", err)
	}
	if err := legacyEng.Close(); err != nil {
		t.Fatalf("Close legacyEng: %v", err)
	}
}

func generateMemoryDebt(t *testing.T, ctx context.Context, eng *agentmemory.Engine) string {
	t.Helper()
	var keepID string
	for i := 0; i < 6; i++ {
		rec, err := eng.Retain(ctx, agentmemory.RetainInput{
			Namespace: "repo:snissn/gomap",
			Title:     fmt.Sprintf("Auto-compact invariant %d", i),
			Body:      fmt.Sprintf("Durable compaction and column-asset reachability invariant number %d", i),
			Kind:      "invariant",
		})
		if err != nil {
			t.Fatalf("Retain(%d): %v", i, err)
		}
		if i < 4 {
			if _, err := eng.Invalidate(ctx, agentmemory.InvalidateInput{
				ID:     rec.ID,
				Reason: "superseded in auto-compact test",
			}); err != nil {
				t.Fatalf("Invalidate(%d): %v", i, err)
			}
		} else if keepID == "" {
			keepID = rec.ID
		}
	}
	return keepID
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, desc)
}

func TestAgentMemoryAutoCompact_DebtGatedTriggersWhenIdle(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "auto-compact-trigger")

	eng, err := agentmemory.Open(agentmemory.Options{
		DataDir: dataDir,
		Embedding: agentmemory.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 16,
		},
		AutoCompactInterval: 20 * time.Millisecond,
		AutoCompactIdleMin:  -1,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer eng.Close()

	keepID := generateMemoryDebt(t, ctx, eng)

	waitForCondition(t, 10*time.Second, func() bool {
		return eng.AutoCompactRuns() >= 1
	}, "background debt-gated auto-compaction to complete")

	// Live memories remain recallable after compaction.
	res, err := eng.Recall(ctx, agentmemory.RecallOptions{
		Namespace: "repo:snissn/gomap",
		Query:     "Durable compaction reachability invariant",
	})
	if err != nil {
		t.Fatalf("Recall after auto-compact: %v", err)
	}
	found := false
	for _, m := range res.Memories {
		if m.ID == keepID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected live memory %q after auto-compact, got %+v", keepID, res.Memories)
	}

	// Debt should now be clean so an explicit MaintainIfNeeded is a no-op.
	stats, err := eng.MemoryService().MaintainIfNeeded(ctx)
	if err != nil {
		t.Fatalf("MaintainIfNeeded after auto-compact: %v", err)
	}
	if stats.Compacted {
		t.Fatalf("expected clean store after auto-compact, got %+v", stats)
	}
}

func TestAgentMemoryAutoCompact_DefersDuringIdleWindowAndMCPMutations(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "auto-compact-idle")

	// Seed debt with auto-compaction disabled so seeding under -race cannot
	// trigger background compaction before we measure the idle gate.
	seedEng, err := agentmemory.Open(agentmemory.Options{
		DataDir: dataDir,
		Embedding: agentmemory.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 16,
		},
		AutoCompactInterval: -1,
	})
	if err != nil {
		t.Fatalf("Open seed: %v", err)
	}
	generateMemoryDebt(t, ctx, seedEng)
	if err := seedEng.Close(); err != nil {
		t.Fatalf("Close seed: %v", err)
	}

	// Reopen with a 600ms idle gate and 25ms check interval.
	eng, err := agentmemory.Open(agentmemory.Options{
		DataDir: dataDir,
		Compat:  "server-memory",
		Embedding: agentmemory.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 16,
		},
		AutoCompactInterval: 25 * time.Millisecond,
		AutoCompactIdleMin:  600 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer eng.Close()

	// Wait partway through the 600ms quiet window, then issue a server-memory
	// compat MCP mutation; SetOnMutation must reset the quiet window so
	// compaction stays deferred past 600ms from Open.
	time.Sleep(350 * time.Millisecond)
	if runs := eng.AutoCompactRuns(); runs != 0 {
		t.Fatalf("expected auto-compact deferred before MCP mutation, got runs=%d", runs)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_entities","arguments":{"entities":[{"name":"IdleGateEntity","entityType":"test","observations":["keeps idle timer fresh"]}]}}}`))
	req.Header.Set("Content-Type", "application/json")
	eng.MCPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create_entities status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Sleep another 300ms (>600ms since Open, <600ms since create_entities).
	time.Sleep(300 * time.Millisecond)
	if runs := eng.AutoCompactRuns(); runs != 0 {
		t.Fatalf("expected auto-compact deferred during idle window after MCP mutation, got runs=%d", runs)
	}

	// Direct MemoryService() mutation (mirroring standalone dashboard writes)
	// must also reset the quiet window via the shared service boundary.
	if _, err := eng.MemoryService().Retain(ctx, agentmemory.RetainInput{
		Namespace: "global",
		Kind:      "fact",
		Title:     "Dashboard direct service write",
		Body:      "Direct MemoryService write resets idle compaction window.",
	}); err != nil {
		t.Fatalf("MemoryService().Retain: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if runs := eng.AutoCompactRuns(); runs != 0 {
		t.Fatalf("expected auto-compact deferred during idle window after direct MemoryService write, got runs=%d", runs)
	}

	// Once idle longer than AutoCompactIdleMin, auto-compaction triggers.
	waitForCondition(t, 10*time.Second, func() bool {
		return eng.AutoCompactRuns() >= 1
	}, "auto-compaction after idle window elapsed")
}

func TestAgentMemoryAutoCompact_ReadOnlyCoordPollingDoesNotDefer(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "auto-compact-ro-poll")

	seedEng, err := agentmemory.Open(agentmemory.Options{
		DataDir: dataDir,
		Embedding: agentmemory.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 16,
		},
		AutoCompactInterval: -1,
	})
	if err != nil {
		t.Fatalf("Open seed: %v", err)
	}
	generateMemoryDebt(t, ctx, seedEng)
	if err := seedEng.Close(); err != nil {
		t.Fatalf("Close seed: %v", err)
	}

	eng, err := agentmemory.Open(agentmemory.Options{
		DataDir: dataDir,
		Embedding: agentmemory.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 16,
		},
		AutoCompactInterval: 25 * time.Millisecond,
		AutoCompactIdleMin:  250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer eng.Close()

	// Continuously poll read-only coordination tools faster than AutoCompactIdleMin;
	// background auto-compaction must still trigger once the initial quiet window elapses.
	stopPoll := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopPoll:
				return
			case <-ticker.C:
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agent_message","arguments":{"action":"inbox","agent_id":"poller"}}}`))
				req.Header.Set("Content-Type", "application/json")
				eng.MCPHandler().ServeHTTP(rec, req)

				rec2 := httptest.NewRecorder()
				req2 := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"agent_lease","arguments":{"action":"list"}}}`))
				req2.Header.Set("Content-Type", "application/json")
				eng.MCPHandler().ServeHTTP(rec2, req2)
			}
		}
	}()

	waitForCondition(t, 10*time.Second, func() bool {
		return eng.AutoCompactRuns() >= 1
	}, "auto-compaction while read-only coord tools are polled")

	close(stopPoll)
	<-pollDone
}

func TestAgentMemoryAutoCompact_DisabledWhenNegative(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "auto-compact-disabled")

	eng, err := agentmemory.Open(agentmemory.Options{
		DataDir: dataDir,
		Embedding: agentmemory.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 16,
		},
		AutoCompactInterval: -1,
		AutoCompactIdleMin:  -1,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer eng.Close()

	generateMemoryDebt(t, ctx, eng)

	time.Sleep(120 * time.Millisecond)
	if runs := eng.AutoCompactRuns(); runs != 0 {
		t.Fatalf("expected zero auto-compact runs when disabled, got %d", runs)
	}

	// Debt should still be present until explicitly compacted.
	stats, err := eng.MemoryService().MaintainIfNeeded(ctx)
	if err != nil {
		t.Fatalf("MaintainIfNeeded: %v", err)
	}
	if !stats.Compacted {
		t.Fatalf("expected explicit MaintainIfNeeded to find debt when auto-compact is disabled, got %+v", stats)
	}
}

func TestAgentMemoryAutoCompact_CleanShutdownNoGoroutineLeak(t *testing.T) {
	ctx := context.Background()
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	for i := 0; i < 3; i++ {
		dataDir := filepath.Join(t.TempDir(), fmt.Sprintf("shutdown-%d", i))
		eng, err := agentmemory.Open(agentmemory.Options{
			DataDir: dataDir,
			Embedding: agentmemory.EmbeddingConfig{
				Provider:   "hashing",
				Model:      "hashing-test",
				Dimensions: 16,
			},
			AutoCompactInterval: 10 * time.Millisecond,
			AutoCompactIdleMin:  -1,
		})
		if err != nil {
			t.Fatalf("Open(%d): %v", i, err)
		}
		if _, err := eng.Retain(ctx, agentmemory.RetainInput{
			Namespace: "global",
			Kind:      "fact",
			Title:     fmt.Sprintf("Shutdown fact %d", i),
			Body:      "Verify clean cancellation and wait on Close under -race.",
		}); err != nil {
			_ = eng.Close()
			t.Fatalf("Retain(%d): %v", i, err)
		}
		time.Sleep(25 * time.Millisecond)
		if err := eng.Close(); err != nil {
			t.Fatalf("Close(%d): %v", i, err)
		}
		// Second Close must be a safe no-op.
		if err := eng.Close(); err != nil {
			t.Fatalf("second Close(%d): %v", i, err)
		}
	}

	waitForCondition(t, 5*time.Second, func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= baseGoroutines+2
	}, fmt.Sprintf("goroutines to return near baseline (%d, current=%d)", baseGoroutines, runtime.NumGoroutine()))
}
