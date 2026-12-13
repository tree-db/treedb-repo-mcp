package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type cliTestPack struct {
	res      releasepack.PackResult
	manifest []byte
	archive  []byte
	checksum []byte
}

func buildCLITestPack(t *testing.T, repoSlug, tag, sha, sentinel, embedFP string) cliTestPack {
	t.Helper()
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	outDir := filepath.Join(t.TempDir(), "out")

	st, err := store.Open(config.Config{
		DataDir:           dataDir,
		GitHubRepo:        repoSlug,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	doc := fmt.Sprintf(`{"path":"pkg/cli.go","title":"cli.go","heading":"CLI","body":"package pkg\nfunc %s() string { return \"%s\" }\n","chunk_parent":"pkg/cli.go","meta":{"top_dir":"pkg","sub_dir":"pkg","ext":"go","lang":"go","updated_at":1700000000}}`, sentinel, sentinel)
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("pkg/cli.go#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion:    store.SchemaVersion,
		GitHubRepo:       repoSlug,
		HeadSHA:          sha,
		FilesIndexed:     1,
		ChunksIndexed:    1,
		EmbedFingerprint: embedFP,
		SyncedAt:         time.Date(2026, 4, 3, 2, 0, 0, 0, time.UTC),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	res, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:          dataDir,
		OutDir:           outDir,
		Repo:             repoSlug,
		Tag:              tag,
		IndexedSHA:       sha,
		FilesIndexed:     1,
		ChunksIndexed:    1,
		EmbedFingerprint: embedFP,
		BuiltAt:          time.Date(2026, 4, 3, 2, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}
	m, _ := os.ReadFile(res.ManifestPath)
	a, _ := os.ReadFile(res.ArchivePath)
	c, _ := os.ReadFile(res.ChecksumPath)
	return cliTestPack{res: res, manifest: m, archive: a, checksum: c}
}

type cliMockGH struct {
	mu          sync.RWMutex
	releases    map[string]cliTestPack
	etags       map[string]string
	archiveReqs atomic.Int64
	srv         *httptest.Server
}

func newCLIMockGH(t *testing.T) *cliMockGH {
	t.Helper()
	m := &cliMockGH{
		releases: make(map[string]cliTestPack),
		etags:    make(map[string]string),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/repos/") && strings.Contains(p, "/releases/tags/") {
			rest := strings.TrimPrefix(p, "/repos/")
			parts := strings.SplitN(rest, "/releases/tags/", 2)
			key := parts[0] + "@" + parts[1]
			m.mu.RLock()
			pk, ok := m.releases[key]
			m.mu.RUnlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": parts[1],
				"assets": []map[string]any{
					{"name": releasepack.ManifestFileName, "browser_download_url": m.srv.URL + "/dl/" + key + "/" + releasepack.ManifestFileName},
					{"name": pk.res.Manifest.ArchiveName, "browser_download_url": m.srv.URL + "/dl/" + key + "/" + pk.res.Manifest.ArchiveName},
					{"name": releasepack.ChecksumFileName, "browser_download_url": m.srv.URL + "/dl/" + key + "/" + releasepack.ChecksumFileName},
				},
			})
			return
		}
		if strings.HasPrefix(p, "/dl/") {
			rest := strings.TrimPrefix(p, "/dl/")
			idx := strings.LastIndex(rest, "/")
			key, name := rest[:idx], rest[idx+1:]
			m.mu.RLock()
			pk, ok := m.releases[key]
			etag := m.etags[key]
			m.mu.RUnlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			switch name {
			case releasepack.ManifestFileName:
				if etag != "" {
					w.Header().Set("ETag", etag)
					if r.Header.Get("If-None-Match") == etag {
						w.WriteHeader(http.StatusNotModified)
						return
					}
				}
				_, _ = w.Write(pk.manifest)
				return
			case releasepack.ChecksumFileName:
				_, _ = w.Write(pk.checksum)
				return
			case pk.res.Manifest.ArchiveName:
				m.archiveReqs.Add(1)
				_, _ = w.Write(pk.archive)
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *cliMockGH) set(repo, tag, etag string, pk cliTestPack) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := repo + "@" + tag
	m.releases[key] = pk
	m.etags[key] = etag
}

func postMCPJSON(t *testing.T, url string, payload string) map[string]any {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read POST %s body: %v", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s status %d: %s", url, resp.StatusCode, string(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal MCP response: %v\nraw: %s", err, string(raw))
	}
	return out
}

func TestCLIFetchCacheQueryStatusAndMCPPack(t *testing.T) {
	ctx := context.Background()

	// Move to an empty directory with NO .git directory and set ambient embedding
	// env vars to prove repo-less --pack ignores them by default.
	nonGitCWD := t.TempDir()
	t.Chdir(nonGitCWD)
	t.Setenv("TREEDB_MCP_EMBED_PROVIDER", "openai_compat")
	t.Setenv("TREEDB_MCP_EMBED_PRESET", "jina-code-v2")
	t.Setenv("TREEDB_MCP_EMBED_DIMS", "768")
	t.Setenv("TREEDB_MCP_EMBED_URL", "http://127.0.0.1:1/unreachable")

	cacheDir := filepath.Join(t.TempDir(), "pack-cache")
	gh := newCLIMockGH(t)

	pkV1 := buildCLITestPack(t, "snissn/cli-pack", releasepack.DefaultReleaseTag, "1111111111111111111111111111111111111111", "CLIPackSentinelV1", "")
	pkV2 := buildCLITestPack(t, "snissn/cli-pack", releasepack.DefaultReleaseTag, "2222222222222222222222222222222222222222", "CLIPackSentinelV2", "")
	pkV3 := buildCLITestPack(t, "snissn/cli-pack", releasepack.DefaultReleaseTag, "3333333333333333333333333333333333333333", "CLIPackSentinelV3", "")
	pkPinned := buildCLITestPack(t, "snissn/cli-pack", "v1.0.0", "4444444444444444444444444444444444444444", "CLIPackSentinelPinned", "")

	gh.set("snissn/cli-pack", releasepack.DefaultReleaseTag, `"latest-v1"`, pkV1)
	gh.set("snissn/cli-pack", "v1.0.0", `"v1"`, pkPinned)

	// 1. CLI `fetch` with positional arg BEFORE flags, plus --max-bytes guardrail and --yes override.
	var out, errBuf bytes.Buffer
	err := runFetchWithWriters(ctx, []string{
		"snissn/cli-pack@v1.0.0",
		"--cache-dir", cacheDir,
		"--api-base", gh.srv.URL,
		"--max-bytes", "32",
	}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "max-bytes") {
		t.Fatalf("expected max-bytes error from CLI fetch, got %v", err)
	}

	out.Reset()
	errBuf.Reset()
	err = runFetchWithWriters(ctx, []string{
		"snissn/cli-pack@v1.0.0",
		"--cache-dir", cacheDir,
		"--api-base", gh.srv.URL,
		"--max-bytes", "32",
		"--yes",
	}, &out, &errBuf)
	if err != nil {
		t.Fatalf("fetch --yes failed: %v\nstderr: %s", err, errBuf.String())
	}
	var fRes releasepack.FetchResult
	if err := json.Unmarshal(out.Bytes(), &fRes); err != nil {
		t.Fatalf("unmarshal fetch JSON: %v\n%s", err, out.String())
	}
	if fRes.Repo != "snissn/cli-pack" || fRes.Tag != "v1.0.0" || fRes.CacheHit {
		t.Fatalf("unexpected fetch result: %+v", fRes)
	}

	// 2. CLI `fetch --into <dir>` (CI cache-miss bootstrap path used by Node 3).
	intoDir := filepath.Join(t.TempDir(), "into-db")
	out.Reset()
	errBuf.Reset()
	if err := runFetchWithWriters(ctx, []string{
		"snissn/cli-pack",
		"--tag", "v1.0.0",
		"--into", intoDir,
		"--api-base", gh.srv.URL,
	}, &out, &errBuf); err != nil {
		t.Fatalf("fetch --into failed: %v\nstderr: %s", err, errBuf.String())
	}
	var intoRes releasepack.FetchResult
	if err := json.Unmarshal(out.Bytes(), &intoRes); err != nil {
		t.Fatalf("unmarshal fetch --into JSON: %v", err)
	}
	if intoRes.PackDir != intoDir {
		t.Fatalf("into PackDir = %q, want %q", intoRes.PackDir, intoDir)
	}

	// 3. CLI `cache ls --json` and `cache prune --json`.
	out.Reset()
	errBuf.Reset()
	if err := runCacheWithWriters(ctx, []string{"ls", "--cache-dir", cacheDir, "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("cache ls --json: %v", err)
	}
	var lsOut cacheListOutput
	if err := json.Unmarshal(out.Bytes(), &lsOut); err != nil {
		t.Fatalf("unmarshal cache ls: %v\n%s", err, out.String())
	}
	if lsOut.Count != 1 {
		t.Fatalf("expected 1 cached pack, got %d", lsOut.Count)
	}

	// 4. Mutual exclusion checks via fs.Visit (--pack with explicit --repo/--data-dir/--config).
	for _, tc := range []struct {
		name string
		fn   func() error
	}{
		{"query_pack_repo", func() error {
			return runQueryWithWriters(ctx, []string{"--pack", intoDir, "--repo", nonGitCWD, "CLIPackSentinelPinned"}, &bytes.Buffer{}, &bytes.Buffer{})
		}},
		{"status_pack_datadir", func() error {
			return runStatusWithWriters(ctx, []string{"--pack", intoDir, "--data-dir", intoDir}, &bytes.Buffer{}, &bytes.Buffer{})
		}},
		{"mcp_pack_config", func() error {
			return runMCPWithIO(ctx, []string{"--pack", intoDir, "--config", "repos.toml"}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, nil)
		}},
	} {
		if err := tc.fn(); err == nil || !strings.Contains(err.Error(), "--pack cannot be combined") {
			t.Fatalf("%s: expected mutual exclusion error, got %v", tc.name, err)
		}
	}

	// 5. Repo-less `query --pack` and `status --pack` succeed despite ambient TREEDB_MCP_EMBED_* and zero .git dir.
	out.Reset()
	errBuf.Reset()
	if err := runQueryWithWriters(ctx, []string{"--pack", intoDir, "--target", "code", "CLIPackSentinelPinned"}, &out, &errBuf); err != nil {
		t.Fatalf("query --pack local dir failed: %v\nstderr: %s", err, errBuf.String())
	}
	var qRes search.Response
	if err := json.Unmarshal(out.Bytes(), &qRes); err != nil {
		t.Fatalf("unmarshal query --pack JSON: %v\n%s", err, out.String())
	}
	if len(qRes.Hits) == 0 || qRes.Snapshot == nil || qRes.Snapshot.PackTag != "v1.0.0" {
		t.Fatalf("unexpected query --pack result: hits=%d snap=%+v", len(qRes.Hits), qRes.Snapshot)
	}

	// `query --pack --ref HEAD` fails closed.
	if err := runQueryWithWriters(ctx, []string{"--pack", intoDir, "--target", "code", "--ref", "HEAD", "CLIPackSentinelPinned"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatalf("expected query --pack --ref HEAD to fail closed")
	}

	// `status --pack` reports read_only=true, empty repo_dir, pack_tag, and indexed current_head_sha.
	out.Reset()
	errBuf.Reset()
	if err := runStatusWithWriters(ctx, []string{"--pack", intoDir}, &out, &errBuf); err != nil {
		t.Fatalf("status --pack failed: %v\nstderr: %s", err, errBuf.String())
	}
	var stRep daemon.StatusReport
	if err := json.Unmarshal(out.Bytes(), &stRep); err != nil {
		t.Fatalf("unmarshal status --pack JSON: %v\n%s", err, out.String())
	}
	if !stRep.ReadOnly || stRep.RepoDir != "" || stRep.PackTag != "v1.0.0" || stRep.CurrentHeadSHA != "4444444444444444444444444444444444444444" {
		t.Fatalf("unexpected status --pack report: %+v", stRep)
	}

	// 6. `mcp --pack <local-dir>` over stdio: search succeeds and sync_now returns clean read-only error.
	stdioIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"CLIPackSentinelPinned","mode":"lexical","top_k":5}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sync_now","arguments":{}}}`,
	}, "\n") + "\n"
	out.Reset()
	errBuf.Reset()
	if err := runMCPWithIO(ctx, []string{"--pack", intoDir}, strings.NewReader(stdioIn), &out, &errBuf, nil); err != nil {
		t.Fatalf("mcp --pack local stdio failed: %v\nstderr: %s", err, errBuf.String())
	}
	stdioLines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(stdioLines) != 3 {
		t.Fatalf("expected 3 JSON-RPC stdio responses, got %d:\n%s", len(stdioLines), out.String())
	}
	if !strings.Contains(stdioLines[1], "pkg/cli.go") {
		t.Fatalf("expected search_code hit in stdio response, got %s", stdioLines[1])
	}
	if !strings.Contains(stdioLines[2], `"isError":true`) || !strings.Contains(stdioLines[2], "read-only") {
		t.Fatalf("expected clean read-only error for static local sync_now, got %s", stdioLines[2])
	}

	// 7. `mcp --pack <owner/repo> --http 127.0.0.1:0 --refresh-interval 40ms`:
	//    serves V1 -> auto-refreshes to V2 -> sync_now hot-swaps to V3 -> graceful shutdown!
	httpCtx, httpCancel := context.WithCancel(ctx)
	addrCh := make(chan string, 1)
	mcpErrCh := make(chan error, 1)
	go func() {
		mcpErrCh <- runMCPWithIO(
			httpCtx,
			[]string{
				"--pack", "snissn/cli-pack",
				"--cache-dir", cacheDir,
				"--api-base", gh.srv.URL,
				"--http", "127.0.0.1:0",
				"--refresh-interval", "40ms",
			},
			strings.NewReader(""),
			&bytes.Buffer{},
			&bytes.Buffer{},
			func(addr string) { addrCh <- addr },
		)
	}()

	var listenAddr string
	select {
	case listenAddr = <-addrCh:
	case err := <-mcpErrCh:
		t.Fatalf("mcp --pack --http exited early: %v", err)
	case <-time.After(10 * time.Second):
		httpCancel()
		t.Fatalf("timed out waiting for mcp --pack --http listener")
	}

	baseURL := "http://" + listenAddr

	// Check /health
	hResp, err := http.Get(baseURL + "/health")
	if err != nil {
		httpCancel()
		t.Fatalf("GET /health: %v", err)
	}
	hBody, _ := io.ReadAll(hResp.Body)
	_ = hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK || !strings.Contains(string(hBody), `"pack-mcp"`) || !strings.Contains(string(hBody), "1111111111111111111111111111111111111111") {
		httpCancel()
		t.Fatalf("unexpected /health response (status=%d): %s", hResp.StatusCode, string(hBody))
	}

	// Verify V1 served via POST /mcp
	r1 := postMCPJSON(t, baseURL+"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"CLIPackSentinelV1","mode":"lexical","top_k":5}}}`)
	rawR1, _ := json.Marshal(r1)
	if !strings.Contains(string(rawR1), "pkg/cli.go") {
		httpCancel()
		t.Fatalf("expected CLIPackSentinelV1 hit on initial pack-mcp, got %s", string(rawR1))
	}

	// Publish V2 on mock GitHub and wait for --refresh-interval to hot-swap automatically.
	gh.set("snissn/cli-pack", releasepack.DefaultReleaseTag, `"latest-v2"`, pkV2)
	deadline := time.Now().Add(5 * time.Second)
	swappedToV2 := false
	for time.Now().Before(deadline) {
		r2 := postMCPJSON(t, baseURL+"/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"CLIPackSentinelV2","mode":"lexical","top_k":5}}}`)
		rawR2, _ := json.Marshal(r2)
		if strings.Contains(string(rawR2), "pkg/cli.go") {
			swappedToV2 = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !swappedToV2 {
		httpCancel()
		t.Fatalf("timed out waiting for --refresh-interval hot-swap to CLIPackSentinelV2")
	}

	// Publish V3 on mock GitHub and trigger immediate hot-swap via MCP `sync_now`.
	gh.set("snissn/cli-pack", releasepack.DefaultReleaseTag, `"latest-v3"`, pkV3)
	rSync := postMCPJSON(t, baseURL+"/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sync_now","arguments":{}}}`)
	rawSync, _ := json.Marshal(rSync)
	if strings.Contains(string(rawSync), `"isError":true`) || !strings.Contains(string(rawSync), "3333333333333333333333333333333333333333") {
		httpCancel()
		t.Fatalf("expected sync_now to hot-swap to V3 SHA, got %s", string(rawSync))
	}
	r3 := postMCPJSON(t, baseURL+"/mcp", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search_code","arguments":{"query":"CLIPackSentinelV3","mode":"lexical","top_k":5}}}`)
	rawR3, _ := json.Marshal(r3)
	if !strings.Contains(string(rawR3), "pkg/cli.go") {
		httpCancel()
		t.Fatalf("expected CLIPackSentinelV3 hit after sync_now, got %s", string(rawR3))
	}

	// Graceful shutdown.
	httpCancel()
	if err := <-mcpErrCh; err != nil {
		t.Fatalf("mcp --pack --http shutdown error: %v", err)
	}

	// 7b. `cache ls` and `cache prune` reject unexpected positional operands.
	if err := runCacheWithWriters(ctx, []string{"ls", "--cache-dir", cacheDir, "snissn/cli-pack"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatalf("expected cache ls with extra operand to fail")
	}
	if err := runCacheWithWriters(ctx, []string{"prune", "--cache-dir", cacheDir, "--budget-bytes", "0", "snissn/cli-pack"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatalf("expected cache prune with extra operand to fail")
	}

	// 8. `cache prune --budget-bytes 0 --json` reclaims all cached entries cleanly.
	out.Reset()
	errBuf.Reset()
	if err := runCacheWithWriters(ctx, []string{"prune", "--cache-dir", cacheDir, "--budget-bytes", "0", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("cache prune --json: %v", err)
	}
	var pRes releasepack.CachePruneResult
	if err := json.Unmarshal(out.Bytes(), &pRes); err != nil {
		t.Fatalf("unmarshal cache prune: %v\n%s", err, out.String())
	}
	if pRes.BytesAfter != 0 || len(pRes.Kept) != 0 || len(pRes.Removed) == 0 {
		t.Fatalf("expected cache prune --budget-bytes 0 to remove all entries, got %+v", pRes)
	}
}
