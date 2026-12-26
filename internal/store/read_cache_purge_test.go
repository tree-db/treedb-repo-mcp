package store_test

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestStorePurgeReadCaches_ReclaimsAndRewarms(t *testing.T) {
	var nilStore *store.Store
	if nilStore.HasRetainedReadCaches() {
		t.Fatalf("nil Store reported retained read caches")
	}
	nilStore.PurgeReadCaches()

	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:       filepath.Join(tmp, "repo-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}
	st, err := store.OpenForDaemon(cfg)
	if err != nil {
		t.Fatalf("OpenForDaemon: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = st.Close()
		}
	}()

	const docCount = 48
	docs := make([][]byte, docCount)
	ids := make([][]byte, docCount)
	payload := strings.Repeat("func exampleSymbolForReadCachePurgeTest() int { return 42 }\n", 32)
	for i := 0; i < docCount; i++ {
		id := []byte(fmt.Sprintf("chunk-%04d", i))
		raw := []byte(fmt.Sprintf(`{"id":%q,"path":"pkg/file_%02d.go","text":%q}`, string(id), i, payload))
		ids[i] = id
		docs[i] = raw
		if _, err := doccodec.InsertJSON(st.RepoChunks, id, raw); err != nil {
			t.Fatalf("InsertJSON(%s): %v", id, err)
		}
	}
	if err := st.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable: %v", err)
	}

	// Warm both outer-leaf and grouped-frame read caches via point reads.
	for i := 0; i < docCount; i++ {
		got, err := doccodec.GetJSON(st.RepoChunks, ids[i])
		if err != nil {
			t.Fatalf("GetJSON(%s): %v", ids[i], err)
		}
		if len(got) == 0 || !bytes.Contains(got, []byte("exampleSymbolForReadCachePurgeTest")) {
			t.Fatalf("unexpected GetJSON(%s) payload: %q", ids[i], string(got))
		}
	}
	if !st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == true after warming reads")
	}

	st.PurgeReadCaches()
	if st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == false immediately after PurgeReadCaches()")
	}

	// Second purge on an already-empty store is an idempotent O(1) no-op.
	st.PurgeReadCaches()
	if st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == false after second PurgeReadCaches()")
	}

	// Subsequent reads transparently re-warm caches and preserve exact data parity.
	for i := 0; i < docCount; i++ {
		got, err := doccodec.GetJSON(st.RepoChunks, ids[i])
		if err != nil {
			t.Fatalf("GetJSON after purge (%s): %v", ids[i], err)
		}
		if !bytes.Contains(got, []byte(fmt.Sprintf("pkg/file_%02d.go", i))) {
			t.Fatalf("GetJSON(%s) after purge missing path: %q", ids[i], string(got))
		}
	}
	if !st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == true after re-warming reads")
	}

	// Concurrent readers + PurgeReadCaches under -race.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for iter := 0; iter < 32; iter++ {
				idx := (worker*13 + iter) % docCount
				got, rErr := doccodec.GetJSON(st.RepoChunks, ids[idx])
				if rErr != nil {
					t.Errorf("concurrent GetJSON(%s): %v", ids[idx], rErr)
					return
				}
				if len(got) == 0 {
					t.Errorf("concurrent GetJSON(%s) returned empty payload", ids[idx])
					return
				}
			}
		}(g)
	}
	for p := 0; p < 16; p++ {
		_ = st.HasRetainedReadCaches()
		st.PurgeReadCaches()
	}
	wg.Wait()

	closed = true
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st.HasRetainedReadCaches() {
		t.Fatalf("closed Store reported retained read caches")
	}
	st.PurgeReadCaches()
}
