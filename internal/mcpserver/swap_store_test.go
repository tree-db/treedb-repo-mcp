package mcpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func buildSwapPackDir(t *testing.T, repoSlug, sha, sentinel string) string {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "pack-"+sentinel)
	st, err := store.Open(config.Config{
		DataDir:           dataDir,
		GitHubRepo:        repoSlug,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}, false)
	if err != nil {
		t.Fatalf("store.Open RW %s: %v", sentinel, err)
	}
	doc := fmt.Sprintf(`{"path":"pkg/swap.go","title":"swap.go","heading":"Swap","body":"package pkg\nfunc %s() int { return 1 }\n","chunk_parent":"pkg/swap.go","meta":{"top_dir":"pkg","sub_dir":"pkg","ext":"go","lang":"go","updated_at":1700000000}}`, sentinel)
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("pkg/swap.go#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    repoSlug,
		HeadSHA:       sha,
		FilesIndexed:  1,
		ChunksIndexed: 1,
		SyncedAt:      time.Now().UTC(),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close RW: %v", err)
	}
	return dataDir
}

type swapSyncCtrl struct {
	mu           sync.Mutex
	statusMu     sync.RWMutex
	cachedStatus daemon.StatusReport
	srv          *mcpserver.Server
	nextDir      string
	repo         string
	nextTag      string
}

func (c *swapSyncCtrl) Status() daemon.StatusReport {
	c.statusMu.RLock()
	defer c.statusMu.RUnlock()
	return c.cachedStatus
}

func (c *swapSyncCtrl) TriggerSync(ctx context.Context, doRepo, doGitHub, doMaintain bool) (daemon.SyncResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, err := store.Open(config.ReadOnlyPackConfig(c.nextDir, c.repo, c.nextTag), true)
	if err != nil {
		return daemon.SyncResult{}, err
	}
	rep := daemon.BuildStatusReport(st, nil)
	if err := c.srv.SwapStore(st); err != nil {
		return daemon.SyncResult{}, err
	}
	c.statusMu.Lock()
	c.cachedStatus = rep
	c.statusMu.Unlock()
	return daemon.SyncResult{}, nil
}

func TestServerSwapStoreDrainsInFlightQueriesRace(t *testing.T) {
	ctx := context.Background()
	dirA := buildSwapPackDir(t, "snissn/swap", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "SwapAlphaSentinel")
	dirB := buildSwapPackDir(t, "snissn/swap", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "SwapBetaSentinel")

	openRO := func(dir, tag string) *store.Store {
		t.Helper()
		st, err := store.Open(config.ReadOnlyPackConfig(dir, "snissn/swap", tag), true)
		if err != nil {
			t.Fatalf("store.Open RO %s: %v", dir, err)
		}
		return st
	}

	st0 := openRO(dirA, "v1")
	srv := mcpserver.New(st0, nil)
	defer func() {
		if st := srv.Store(); st != nil {
			_ = st.Close()
		}
	}()

	var stop atomic.Bool
	var queryCount atomic.Int64
	errCh := make(chan error, 64)

	var wg sync.WaitGroup
	// Spawn concurrent readers executing search_code, status, and tools/list while SwapStore swaps repeatedly.
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			reqs := [][]byte{
				[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"SwapAlphaSentinel SwapBetaSentinel","mode":"lexical","top_k":5}}}`),
				[]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"status","arguments":{}}}`),
				[]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list","arguments":{}}`),
			}
			for step := 0; !stop.Load(); step++ {
				raw, err := srv.HandleMessage(ctx, reqs[(id+step)%len(reqs)])
				if err != nil {
					errCh <- fmt.Errorf("worker %d HandleMessage error: %w", id, err)
					return
				}
				var envelope struct {
					Error  any `json:"error"`
					Result struct {
						IsError bool `json:"isError"`
					} `json:"result"`
				}
				if err := json.Unmarshal(raw, &envelope); err != nil {
					errCh <- fmt.Errorf("worker %d unmarshal: %w", id, err)
					return
				}
				if envelope.Error != nil || envelope.Result.IsError {
					errCh <- fmt.Errorf("worker %d tool error response: %s", id, string(raw))
					return
				}
				queryCount.Add(1)
			}
		}(i)
	}

	// Perform 8 consecutive live swaps back and forth while readers hammer the server.
	for i := 0; i < 8; i++ {
		dir := dirB
		tag := fmt.Sprintf("v2-%d", i)
		if i%2 == 1 {
			dir = dirA
			tag = fmt.Sprintf("v1-%d", i)
		}
		nextStore := openRO(dir, tag)
		if err := srv.SwapStore(nextStore); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("SwapStore #%d: %v", i, err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Final swap to dirB so we can verify post-swap search & status cleanly.
	if err := srv.SwapStore(openRO(dirB, "v-final")); err != nil {
		stop.Store(true)
		wg.Wait()
		t.Fatalf("final SwapStore: %v", err)
	}

	stop.Store(true)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if queryCount.Load() == 0 {
		t.Fatalf("expected concurrent queries to execute during swaps")
	}

	// Verify final active store serves SwapBetaSentinel and reports PackTag="v-final".
	rawSearch, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"SwapBetaSentinel","mode":"lexical","top_k":5}}}`))
	if err != nil {
		t.Fatalf("post-swap search_code: %v", err)
	}
	if !strings.Contains(string(rawSearch), "pkg/swap.go") {
		t.Fatalf("expected SwapBetaSentinel hit after swap, got %s", string(rawSearch))
	}

	rawStatus, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"status","arguments":{}}}`))
	if err != nil {
		t.Fatalf("post-swap status: %v", err)
	}
	if !strings.Contains(string(rawStatus), "v-final") {
		t.Fatalf("expected pack_tag v-final in status after swap, got %s", string(rawStatus))
	}

	// Close srv's store before reusing dirA/dirB in the sync_now non-deadlock test.
	if st := srv.Store(); st != nil {
		_ = st.Close()
	}

	// Verify sync_now calling SwapStore does NOT deadlock on runtimeMu.
	initStore := openRO(dirA, "v-init")
	ctrl := &swapSyncCtrl{
		cachedStatus: daemon.BuildStatusReport(initStore, nil),
		nextDir:      dirB,
		repo:         "snissn/swap",
		nextTag:      "v-synced",
	}
	srvSync := mcpserver.New(initStore, ctrl)
	ctrl.srv = srvSync
	defer func() {
		if st := srvSync.Store(); st != nil {
			_ = st.Close()
		}
	}()

	rawSync, err := srvSync.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"sync_now","arguments":{}}}`))
	if err != nil {
		t.Fatalf("sync_now SwapStore: %v", err)
	}
	if strings.Contains(string(rawSync), `"isError":true`) {
		t.Fatalf("unexpected sync_now error: %s", string(rawSync))
	}
	rawSearch2, err := srvSync.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"SwapBetaSentinel","mode":"lexical","top_k":5}}}`))
	if err != nil {
		t.Fatalf("post-sync_now search: %v", err)
	}
	if !strings.Contains(string(rawSearch2), "pkg/swap.go") {
		t.Fatalf("expected SwapBetaSentinel after sync_now swap, got %s", string(rawSearch2))
	}
}
