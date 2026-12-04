package releasepack_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/mcpserver"
	"github.com/snissn/treedb-repo-mcp/internal/releasepack"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate go.mod walking up from %q", dir)
		}
		dir = parent
	}
}

func extractTopLevelYAMLBlock(content, key string) string {
	lines := strings.Split(content, "\n")
	start := -1
	prefix := key + ":"
	for i, line := range lines {
		if strings.HasPrefix(line, prefix) {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return ""
	}
	var out []string
	for i := start; i < len(lines); i++ {
		line := lines[i]
		if len(line) > 0 && line[0] != ' ' && line[0] != '\t' && line[0] != '#' {
			break
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func extractYAMLSubBlock(block, key string, indent int) string {
	lines := strings.Split(block, "\n")
	wantPrefix := strings.Repeat(" ", indent) + key + ":"
	start := -1
	for i, line := range lines {
		if strings.HasPrefix(line, wantPrefix) {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return ""
	}
	var out []string
	for i := start; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			out = append(out, line)
			continue
		}
		leading := len(line) - len(strings.TrimLeft(line, " "))
		if leading <= indent {
			break
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func assertYAMLInputDefault(t *testing.T, inputsBlock, name, wantDefault string) {
	t.Helper()
	sub := extractYAMLSubBlock(inputsBlock, name, 2)
	if sub == "" {
		t.Fatalf("action.yml missing input %q", name)
	}
	re := regexp.MustCompile(`(?m)^\s+default:\s*"?` + regexp.QuoteMeta(wantDefault) + `"?\s*$`)
	if !re.MatchString(sub) {
		t.Fatalf("action.yml input %q expected default %q, got block:\n%s", name, wantDefault, sub)
	}
}

func TestActionYMLPhysicalPackContract(t *testing.T) {
	repoRoot := findRepoRoot(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot, "action.yml"))
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	content := string(raw)

	inputsBlock := extractTopLevelYAMLBlock(content, "inputs")
	if inputsBlock == "" {
		t.Fatalf("action.yml missing top-level inputs block")
	}
	// Backward-compatible existing inputs.
	for _, existing := range []string{
		"embed-preset",
		"embed-dims",
		"embed-url",
		"embed-api-key-env",
		"release-tag",
		"include-github",
		"publish-release",
		"treedb-bin",
		"github-token",
	} {
		if extractYAMLSubBlock(inputsBlock, existing, 2) == "" {
			t.Errorf("action.yml missing backward-compatible input %q", existing)
		}
	}
	// Required defaults including new physical-pack inputs.
	assertYAMLInputDefault(t, inputsBlock, "embed-preset", "embeddinggemma-2")
	assertYAMLInputDefault(t, inputsBlock, "release-tag", "treedb-index-latest")
	assertYAMLInputDefault(t, inputsBlock, "pack-format", "physical")
	assertYAMLInputDefault(t, inputsBlock, "retain-assets", "3")
	assertYAMLInputDefault(t, inputsBlock, "bootstrap-from-release", "true")

	outputsBlock := extractTopLevelYAMLBlock(content, "outputs")
	if outputsBlock == "" {
		t.Fatalf("action.yml missing top-level outputs block")
	}
	for _, outName := range []string{
		"manifest-path",
		"archive-path",
		"checksum-path",
		"indexed-sha",
		"pack-format",
	} {
		if extractYAMLSubBlock(outputsBlock, outName, 2) == "" {
			t.Errorf("action.yml missing required output %q", outName)
		}
	}

	// Source-build step must pass GOWORK=off with static -trimpath build.
	const wantBuildCmd = `GOWORK=off CGO_ENABLED=0 go build -trimpath -o "$BIN" ./cmd/treedb-repo-mcp`
	if !strings.Contains(content, wantBuildCmd) {
		t.Errorf("action.yml source-build step must contain %q", wantBuildCmd)
	}

	// Cache-miss release bootstrap contract.
	for _, token := range []string{
		`inputs.pack-format == 'physical'`,
		`inputs.bootstrap-from-release == 'true'`,
		`$DATA_DIR/treedb/index.db`,
		`${GITHUB_REPOSITORY}@${TAG}`,
		`--into "$DATA_DIR"`,
		`--yes`,
		`--allow-fingerprint-mismatch=false`,
		`rm -rf "$DATA_DIR"`,
		`mkdir -p "$DATA_DIR"`,
	} {
		if !strings.Contains(content, token) {
			t.Errorf("action.yml missing cache-miss bootstrap requirement %q", token)
		}
	}

	// Physical pack command + fail-closed verify-pack gate.
	for _, token := range []string{
		`--sync`,
		`--repo "${GITHUB_WORKSPACE}"`,
		`--github-repo "${GITHUB_REPOSITORY}"`,
		`--data-dir "$DATA_DIR"`,
		`--out "$OUT_DIR"`,
		`--git-ref "${GITHUB_REF}"`,
		`--tag "$TAG"`,
		`--embed-preset`,
		`--archive-suffix "r${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT:-1}"`,
		`verify-pack --dir "$OUT_DIR"`,
	} {
		if !strings.Contains(content, token) {
			t.Errorf("action.yml missing physical pack/verify requirement %q", token)
		}
	}

	// Ordering invariant 1: verify-pack MUST precede any gh release upload.
	verifyIdx := strings.Index(content, `verify-pack --dir "$OUT_DIR"`)
	firstUploadIdx := strings.Index(content, `gh release upload`)
	if verifyIdx < 0 || firstUploadIdx < 0 {
		t.Fatalf("action.yml must contain both verify-pack (%d) and gh release upload (%d)", verifyIdx, firstUploadIdx)
	}
	if verifyIdx >= firstUploadIdx {
		t.Errorf("action.yml must run verify-pack (%d) BEFORE gh release upload (%d)", verifyIdx, firstUploadIdx)
	}

	// Ordering invariant 2: SHA-versioned archive + generation checksum MUST precede manifest pointer flip, which precedes convenience checksum update.
	archiveUploadCmd := `gh release upload "$TAG" "$ARCHIVE" "$ARCHIVE_CHECKSUM" --clobber`
	manifestUploadCmd := `gh release upload "$TAG" "$MANIFEST" --clobber`
	checksumUploadCmd := `gh release upload "$TAG" "$CHECKSUM" --clobber`
	archiveUploadIdx := strings.Index(content, archiveUploadCmd)
	manifestUploadIdx := strings.Index(content, manifestUploadCmd)
	checksumUploadIdx := strings.Index(content, checksumUploadCmd)
	if archiveUploadIdx < 0 {
		t.Fatalf("action.yml missing archive+checksum-first upload command %q", archiveUploadCmd)
	}
	if manifestUploadIdx < 0 {
		t.Fatalf("action.yml missing manifest upload command %q", manifestUploadCmd)
	}
	if checksumUploadIdx < 0 {
		t.Fatalf("action.yml missing shared checksum upload command %q", checksumUploadCmd)
	}
	if !(archiveUploadIdx < manifestUploadIdx && manifestUploadIdx < checksumUploadIdx) {
		t.Errorf("action.yml must upload archive+gen-checksum (%d) BEFORE manifest (%d) BEFORE shared checksum (%d)", archiveUploadIdx, manifestUploadIdx, checksumUploadIdx)
	}
	if !strings.Contains(content, `GH_REPO: ${{ github.repository }}`) {
		t.Errorf("action.yml publish step must pass GH_REPO via env")
	}

	// Release creation must not hijack GitHub /releases/latest.
	if !strings.Contains(content, `gh release create "$TAG" --latest=false`) {
		t.Errorf("action.yml should create rolling index release with --latest=false so it does not hijack /releases/latest")
	}

	// Retention clamping (>= 1), current-archive exemption, and delete-asset call.
	for _, token := range []string{
		`-lt 1`,
		`RETAIN=1`,
		`ARCHIVE_NAME=`,
		`!= current`,
		`treedb-index-`,
		`.tar.zst`,
		`gh release delete-asset "$TAG" "$NAME" -y`,
	} {
		if !strings.Contains(content, token) {
			t.Errorf("action.yml missing asset retention requirement %q", token)
		}
	}
	deleteAssetIdx := strings.Index(content, `gh release delete-asset "$TAG" "$NAME" -y`)
	if deleteAssetIdx <= manifestUploadIdx {
		t.Errorf("action.yml must prune old assets (%d) AFTER flipping manifest+checksum (%d)", deleteAssetIdx, manifestUploadIdx)
	}

	// Legacy fallback preserved cleanly.
	for _, token := range []string{
		`legacy)`,
		`snapshot`,
		`treedb-snapshot-manifest.json`,
		`treedb-index.tar.gz`,
		`gh release upload "$TAG" "$ARCHIVE" "$MANIFEST" --clobber`,
	} {
		if !strings.Contains(content, token) {
			t.Errorf("action.yml missing legacy pack-format fallback token %q", token)
		}
	}
}

func TestDogfoodWorkflowContract(t *testing.T) {
	repoRoot := findRepoRoot(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot, ".github", "workflows", "treedb-index.yml"))
	if err != nil {
		t.Fatalf("read .github/workflows/treedb-index.yml: %v", err)
	}
	content := string(raw)

	onBlock := extractTopLevelYAMLBlock(content, "on")
	if !strings.Contains(onBlock, "push:") || !strings.Contains(onBlock, "main") {
		t.Errorf("treedb-index.yml must trigger on push to main:\n%s", onBlock)
	}
	if !strings.Contains(onBlock, "workflow_dispatch:") {
		t.Errorf("treedb-index.yml must trigger on workflow_dispatch:\n%s", onBlock)
	}

	concurrencyBlock := extractTopLevelYAMLBlock(content, "concurrency")
	if !strings.Contains(concurrencyBlock, "group: treedb-index-main") {
		t.Errorf("treedb-index.yml concurrency group must be treedb-index-main:\n%s", concurrencyBlock)
	}
	if !strings.Contains(concurrencyBlock, "cancel-in-progress: false") {
		t.Errorf("treedb-index.yml concurrency must set cancel-in-progress: false:\n%s", concurrencyBlock)
	}

	permsBlock := extractTopLevelYAMLBlock(content, "permissions")
	if !strings.Contains(permsBlock, "contents: write") {
		t.Errorf("treedb-index.yml must declare permissions: contents: write:\n%s", permsBlock)
	}

	for _, want := range []string{
		`GONOSUMDB: github.com/snissn/gomap`,
		`GOWORK: off`,
		`actions/checkout@v4`,
		`fetch-depth: 0`,
		`actions/setup-go@v5`,
		`go-version: "1.26.3"`,
		`uses: ./`,
		`embed-preset: lexical`,
		`pack-format: physical`,
		`release-tag: treedb-index-latest`,
		`retain-assets: "3"`,
	} {
		if !strings.Contains(content, want) {
			t.Errorf("treedb-index.yml missing required directive %q", want)
		}
	}
}

type nonClobberingMockRelease struct {
	mu       sync.RWMutex
	assets   map[string][]byte // filename -> bytes (retains old .tar.zst alongside new .tar.zst)
	etag     string
	srv      *httptest.Server
	repoSlug string
	tag      string
}

func newNonClobberingMockRelease(t *testing.T, repoSlug, tag string) *nonClobberingMockRelease {
	t.Helper()
	m := &nonClobberingMockRelease{
		assets:   make(map[string][]byte),
		repoSlug: repoSlug,
		tag:      tag,
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *nonClobberingMockRelease) publishPack(t *testing.T, res releasepack.PackResult, etag string) {
	t.Helper()
	archBytes, err := os.ReadFile(res.ArchivePath)
	if err != nil {
		t.Fatalf("read archive %s: %v", res.ArchivePath, err)
	}
	manifestBytes, err := os.ReadFile(res.ManifestPath)
	if err != nil {
		t.Fatalf("read manifest %s: %v", res.ManifestPath, err)
	}
	checksumBytes, err := os.ReadFile(res.ChecksumPath)
	if err != nil {
		t.Fatalf("read checksum %s: %v", res.ChecksumPath, err)
	}

	// Simulate non-clobbering atomic upload order:
	// 1) Upload SHA-versioned archive first (retaining previous SHA archives).
	m.mu.Lock()
	m.assets[res.Manifest.ArchiveName] = archBytes
	m.mu.Unlock()

	// 2) Flip manifest + checksum pointer after archive is live.
	m.mu.Lock()
	m.assets[releasepack.ManifestFileName] = manifestBytes
	m.assets[releasepack.ChecksumFileName] = checksumBytes
	m.etag = etag
	m.mu.Unlock()
}

func (m *nonClobberingMockRelease) handle(w http.ResponseWriter, r *http.Request) {
	releasePath := "/repos/" + m.repoSlug + "/releases/tags/" + m.tag
	if r.URL.Path == releasePath {
		m.mu.RLock()
		assets := make([]map[string]any, 0, len(m.assets))
		for name := range m.assets {
			assets = append(assets, map[string]any{
				"name":                 name,
				"browser_download_url": m.srv.URL + "/dl/" + name,
			})
		}
		m.mu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": m.tag,
			"assets":   assets,
		})
		return
	}

	if strings.HasPrefix(r.URL.Path, "/dl/") {
		name := strings.TrimPrefix(r.URL.Path, "/dl/")
		m.mu.RLock()
		data, ok := m.assets[name]
		etag := m.etag
		m.mu.RUnlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if name == releasepack.ManifestFileName && etag != "" {
			w.Header().Set("ETag", etag)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		_, _ = w.Write(data)
		return
	}

	http.NotFound(w, r)
}

func runGitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=CI Bot",
		"GIT_AUTHOR_EMAIL=ci@example.com",
		"GIT_COMMITTER_NAME=CI Bot",
		"GIT_COMMITTER_EMAIL=ci@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func runCIPackCycle(t *testing.T, ctx context.Context, repoDir, ciDataDir, outDir, repoSlug, tag string) releasepack.PackResult {
	t.Helper()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = ciDataDir
	cfg.GitHubRepo = repoSlug
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.DurabilityProfile = config.DurabilityProfileCommandWALDurable

	st, err := store.OpenForSync(cfg)
	if err != nil {
		t.Fatalf("store.OpenForSync: %v", err)
	}
	repoStats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("ingest.SyncRepo: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	rec, _, err := st.GetSyncState("repo")
	if err != nil {
		_ = st.Close()
		t.Fatalf("GetSyncState: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	indexedSHA := strings.TrimSpace(rec.HeadSHA)
	if indexedSHA == "" {
		indexedSHA = strings.TrimSpace(repoStats.HeadSHA)
	}
	if indexedSHA == "" {
		t.Fatalf("expected non-empty indexed SHA after SyncRepo")
	}

	packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:              ciDataDir,
		OutDir:               outDir,
		SchemaVersion:        store.SchemaVersion,
		TreeDBRepoMCPVersion: mcpserver.ServerVersion,
		Repo:                 repoSlug,
		GitRef:               "refs/heads/main",
		Tag:                  tag,
		IndexedSHA:           indexedSHA,
		FilesIndexed:         rec.FilesIndexed,
		ChunksIndexed:        rec.ChunksIndexed,
		SymbolsIndexed:       rec.SymbolsIndexed,
		BuiltAt:              time.Now().UTC().Truncate(time.Second),
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}
	if _, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: outDir}); err != nil {
		t.Fatalf("VerifyPack: %v", err)
	}
	return packRes
}

func TestEndToEndCIReleaseToMCPRefresh(t *testing.T) {
	ctx := context.Background()
	const (
		repoSlug = "acme/widget"
		tag      = releasepack.DefaultReleaseTag
	)

	// 1. Initialize temporary git repository with commit #1.
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	commit1Src := `package pkg

// AlphaWidgetV1 computes the commit-one sentinel value.
func AlphaWidgetV1(x int) int {
	return x + 1
}
`
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "widget.go"), []byte(commit1Src), 0o644); err != nil {
		t.Fatalf("write commit 1 file: %v", err)
	}
	runGitFixture(t, repoDir, "init")
	runGitFixture(t, repoDir, "remote", "add", "origin", "https://github.com/"+repoSlug+".git")
	runGitFixture(t, repoDir, "add", ".")
	runGitFixture(t, repoDir, "-c", "commit.gpgsign=false", "commit", "-m", "commit 1: AlphaWidgetV1")
	sha1 := runGitFixture(t, repoDir, "rev-parse", "HEAD")

	// 2. CI commit #1: sync + PreparePortableSnapshot + PackPhysicalStore + VerifyPack.
	ciDataDir := filepath.Join(t.TempDir(), "ci-data")
	outDir1 := filepath.Join(t.TempDir(), "out-1")
	pack1 := runCIPackCycle(t, ctx, repoDir, ciDataDir, outDir1, repoSlug, tag)
	if pack1.Manifest.IndexedSHA != sha1 {
		t.Fatalf("pack1 indexed_sha = %q, want %q", pack1.Manifest.IndexedSHA, sha1)
	}
	wantArch1 := fmt.Sprintf("treedb-index-%s.tar.zst", sha1[:12])
	if pack1.Manifest.ArchiveName != wantArch1 {
		t.Fatalf("pack1 archive_name = %q, want %q", pack1.Manifest.ArchiveName, wantArch1)
	}

	// 3. Publish commit #1 to mock GitHub Release.
	ghMock := newNonClobberingMockRelease(t, repoSlug, tag)
	ghMock.publishPack(t, pack1, `"etag-commit-1"`)

	// 4. Consumer fetch + repo-less mcpserver.New query (completely isolated from repoDir).
	cacheDir := filepath.Join(t.TempDir(), "consumer-cache")
	fetch1, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       repoSlug + "@" + tag,
		CacheDir:   cacheDir,
		APIBaseURL: ghMock.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch commit 1: %v", err)
	}
	if fetch1.IndexedSHA != sha1 {
		t.Fatalf("fetch1 indexed_sha = %q, want %q", fetch1.IndexedSHA, sha1)
	}

	st1, err := store.Open(config.ReadOnlyPackConfig(fetch1.PackDir, fetch1.Repo, fetch1.Tag), true)
	if err != nil {
		t.Fatalf("open read-only pack 1: %v", err)
	}
	srv := mcpserver.New(st1, nil)
	defer func() {
		if active := srv.Store(); active != nil {
			_ = active.Close()
		}
	}()

	callTool := func(id int, name string, argsJSON string) string {
		t.Helper()
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, argsJSON)
		raw, err := srv.HandleMessage(ctx, []byte(req))
		if err != nil {
			t.Fatalf("HandleMessage %s: %v", name, err)
		}
		if strings.Contains(string(raw), `"isError":true`) {
			t.Fatalf("tool %s returned error: %s", name, string(raw))
		}
		return string(raw)
	}

	if got := callTool(1, "search_code", `{"query":"AlphaWidgetV1","mode":"lexical","top_k":5}`); !strings.Contains(got, "pkg/widget.go") {
		t.Fatalf("commit 1 search_code expected pkg/widget.go hit for AlphaWidgetV1, got: %s", got)
	}
	if got := callTool(2, "find_symbol", `{"name":"AlphaWidgetV1","defs_only":true,"top_k":5}`); !strings.Contains(got, "AlphaWidgetV1") {
		t.Fatalf("commit 1 find_symbol expected AlphaWidgetV1, got: %s", got)
	}
	if got := callTool(3, "search_code", `{"query":"BetaWidgetV2","mode":"lexical","top_k":5}`); !strings.Contains(got, `\"returned_hits\":0`) || strings.Contains(got, "pkg/widget_v2.go") {
		t.Fatalf("commit 1 should have 0 hits for BetaWidgetV2, got: %s", got)
	}

	// 5. Commit #2 incremental sync on the SAME ciDataDir + pack + verify.
	commit2Src := `package pkg

// BetaWidgetV2 computes the commit-two sentinel value.
func BetaWidgetV2(x int) int {
	return x * 2
}
`
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "widget_v2.go"), []byte(commit2Src), 0o644); err != nil {
		t.Fatalf("write commit 2 file: %v", err)
	}
	runGitFixture(t, repoDir, "add", ".")
	runGitFixture(t, repoDir, "-c", "commit.gpgsign=false", "commit", "-m", "commit 2: BetaWidgetV2")
	sha2 := runGitFixture(t, repoDir, "rev-parse", "HEAD")
	if sha2 == sha1 {
		t.Fatalf("expected commit 2 SHA to differ from commit 1 SHA")
	}

	outDir2 := filepath.Join(t.TempDir(), "out-2")
	pack2 := runCIPackCycle(t, ctx, repoDir, ciDataDir, outDir2, repoSlug, tag)
	if pack2.Manifest.IndexedSHA != sha2 {
		t.Fatalf("pack2 indexed_sha = %q, want %q", pack2.Manifest.IndexedSHA, sha2)
	}
	if pack2.Manifest.ArchiveName == pack1.Manifest.ArchiveName {
		t.Fatalf("expected SHA-versioned archive names to differ: %q vs %q", pack1.Manifest.ArchiveName, pack2.Manifest.ArchiveName)
	}

	// Remove the git checkout completely to prove zero .git clone dependency on the consumer side.
	if err := os.RemoveAll(repoDir); err != nil {
		t.Fatalf("remove repoDir: %v", err)
	}

	// 6. Non-clobbering release update: both old and new .tar.zst remain live while manifest flips.
	ghMock.publishPack(t, pack2, `"etag-commit-2"`)

	for _, archName := range []string{pack1.Manifest.ArchiveName, pack2.Manifest.ArchiveName} {
		resp, err := http.Get(ghMock.srv.URL + "/dl/" + archName)
		if err != nil {
			t.Fatalf("GET %s: %v", archName, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected both old and new archives to remain live (non-clobbering), GET %s status = %d", archName, resp.StatusCode)
		}
	}

	// 7. Consumer refresh Fetch + srv.SwapStore observes commit #2 with zero .git clone.
	fetch2, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       repoSlug + "@" + tag,
		CacheDir:   cacheDir,
		Refresh:    true,
		APIBaseURL: ghMock.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch commit 2 refresh: %v", err)
	}
	if fetch2.CacheHit {
		t.Fatalf("expected fresh download on commit 2 manifest flip, got CacheHit=true")
	}
	if fetch2.IndexedSHA != sha2 {
		t.Fatalf("fetch2 indexed_sha = %q, want %q", fetch2.IndexedSHA, sha2)
	}
	if fetch2.PackDir == fetch1.PackDir {
		t.Fatalf("expected new generation dir for commit 2, both were %q", fetch2.PackDir)
	}

	st2, err := store.Open(config.ReadOnlyPackConfig(fetch2.PackDir, fetch2.Repo, fetch2.Tag), true)
	if err != nil {
		t.Fatalf("open read-only pack 2: %v", err)
	}
	if err := srv.SwapStore(st2); err != nil {
		t.Fatalf("srv.SwapStore(st2): %v", err)
	}

	// Prune old generation after SwapStore closed st1.
	if err := releasepack.PruneTargetSuperseded(filepath.Dir(fetch2.PackDir), filepath.Base(fetch2.PackDir)); err != nil {
		t.Fatalf("PruneTargetSuperseded: %v", err)
	}

	if got := callTool(4, "search_code", `{"query":"BetaWidgetV2","mode":"lexical","top_k":5}`); !strings.Contains(got, "pkg/widget_v2.go") {
		t.Fatalf("commit 2 search_code expected pkg/widget_v2.go hit for BetaWidgetV2, got: %s", got)
	}
	if got := callTool(5, "find_symbol", `{"name":"BetaWidgetV2","defs_only":true,"top_k":5}`); !strings.Contains(got, "BetaWidgetV2") {
		t.Fatalf("commit 2 find_symbol expected BetaWidgetV2, got: %s", got)
	}
	if got := callTool(6, "status", `{}`); !strings.Contains(got, sha2) {
		t.Fatalf("commit 2 status expected indexed SHA %q, got: %s", sha2, got)
	}

	// 8. Verify generation-specific <archive>.sha256 takes precedence over a stale shared treedb-index.sha256.
	genCSBytes, err := os.ReadFile(pack2.ChecksumPath)
	if err != nil {
		t.Fatalf("read pack2 checksum: %v", err)
	}
	ghMock.mu.Lock()
	ghMock.assets[pack2.Manifest.ArchiveName+".sha256"] = genCSBytes
	ghMock.assets[releasepack.ChecksumFileName] = []byte(strings.Repeat("0", 64) + "  " + pack1.Manifest.ArchiveName + "\n")
	ghMock.mu.Unlock()
	freshCache := filepath.Join(t.TempDir(), "fresh-cache-gen-checksum")
	fetchGenCS, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       repoSlug + "@" + tag,
		CacheDir:   freshCache,
		APIBaseURL: ghMock.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch with generation-specific .sha256 and stale shared treedb-index.sha256 failed: %v", err)
	}
	if fetchGenCS.IndexedSHA != sha2 {
		t.Fatalf("fetchGenCS indexed_sha = %q, want %q", fetchGenCS.IndexedSHA, sha2)
	}
}

func extractActionStepRunScript(t *testing.T, actionYML, stepName string) string {
	t.Helper()
	lines := strings.Split(actionYML, "\n")
	foundStep := false
	runStart := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "- name: "+stepName {
			foundStep = true
			continue
		}
		if foundStep {
			if strings.HasPrefix(strings.TrimSpace(line), "- name: ") {
				break
			}
			if strings.TrimSpace(line) == "run: |" {
				runStart = i + 1
				break
			}
		}
	}
	if runStart < 0 {
		t.Fatalf("could not find run: | block for step %q in action.yml", stepName)
	}
	var body []string
	for i := runStart; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			body = append(body, "")
			continue
		}
		if !strings.HasPrefix(line, "        ") {
			break
		}
		body = append(body, strings.TrimPrefix(line, "        "))
	}
	return strings.Join(body, "\n") + "\n"
}

func extractActionStepBlock(t *testing.T, actionYML, stepName string) string {
	t.Helper()
	lines := strings.Split(actionYML, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "- name: "+stepName {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("could not find step %q in action.yml", stepName)
	}
	out := []string{lines[start]}
	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "- name: ") {
			break
		}
		out = append(out, lines[i])
	}
	return strings.Join(out, "\n")
}

func TestActionYMLCacheVersioningAndValidateStepContract(t *testing.T) {
	repoRoot := findRepoRoot(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot, "action.yml"))
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	content := string(raw)

	cacheStep := extractActionStepBlock(t, content, "Cache TreeDB index state (incremental diff)")
	const (
		wantCacheKey     = `key: treedb-index-v2-${{ inputs.embed-preset }}-${{ inputs.embed-dims }}-${{ github.sha }}`
		wantRestoreKey   = `treedb-index-v2-${{ inputs.embed-preset }}-${{ inputs.embed-dims }}-`
		legacyCacheKeyRe = `treedb-index-\$\{\{`
	)
	if !strings.Contains(cacheStep, wantCacheKey) {
		t.Errorf("cache step missing versioned key %q:\n%s", wantCacheKey, cacheStep)
	}
	wantRestoreRe := regexp.MustCompile(`(?m)^\s+restore-keys:\s*\|\s*\n\s+` + regexp.QuoteMeta(wantRestoreKey) + `\s*$`)
	if !wantRestoreRe.MatchString(cacheStep) {
		t.Errorf("cache step missing standalone versioned restore-key %q:\n%s", wantRestoreKey, cacheStep)
	}
	if regexp.MustCompile(legacyCacheKeyRe).MatchString(cacheStep) {
		t.Errorf("cache step still references unversioned treedb-index- key:\n%s", cacheStep)
	}

	validateStep := extractActionStepBlock(t, content, "Validate cached TreeDB index state")
	if regexp.MustCompile(`(?m)^\s+if:`).MatchString(validateStep) {
		t.Errorf("Validate cached TreeDB index state must run unconditionally for both physical/legacy pack-format and any bootstrap-from-release setting, found if: guard:\n%s", validateStep)
	}
	for _, wantEnv := range []string{
		`TREEDB_BIN: ${{ steps.resolve-bin.outputs.bin }}`,
		`EMBED_PRESET: ${{ inputs.embed-preset }}`,
		`EMBED_DIMS: ${{ inputs.embed-dims }}`,
		`EMBED_URL: ${{ inputs.embed-url }}`,
		`EMBED_API_KEY_ENV: ${{ inputs.embed-api-key-env }}`,
	} {
		if !strings.Contains(validateStep, wantEnv) {
			t.Errorf("Validate cached TreeDB index state step missing env binding %q:\n%s", wantEnv, validateStep)
		}
	}

	startEmbedIdx := strings.Index(content, "- name: Start CPU embedding server (when needed)")
	validateIdx := strings.Index(content, "- name: Validate cached TreeDB index state")
	bootstrapIdx := strings.Index(content, "- name: Bootstrap TreeDB index from release (cache miss)")
	if startEmbedIdx < 0 || validateIdx < 0 || bootstrapIdx < 0 {
		t.Fatalf("missing expected step markers: startEmbed=%d validate=%d bootstrap=%d", startEmbedIdx, validateIdx, bootstrapIdx)
	}
	if !(startEmbedIdx < validateIdx && validateIdx < bootstrapIdx) {
		t.Errorf("Validate cached TreeDB index state (%d) must run AFTER Start CPU embedding server (%d) and BEFORE Bootstrap TreeDB index from release (%d)", validateIdx, startEmbedIdx, bootstrapIdx)
	}
}

func TestActionYMLValidateCachedIndexScriptExecution(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	repoRoot := findRepoRoot(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot, "action.yml"))
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	script := extractActionStepRunScript(t, string(raw), "Validate cached TreeDB index state")

	writeStubBin := func(t *testing.T, dir string, exitCode int) (string, string) {
		t.Helper()
		binPath := filepath.Join(dir, "treedb-repo-mcp-stub")
		argsLog := filepath.Join(dir, "args.log")
		stub := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
printf '%%s\n' "$@" > "$STUB_ARGS_LOG"
exit %d
`, exitCode)
		if err := os.WriteFile(binPath, []byte(stub), 0o755); err != nil {
			t.Fatalf("write stub bin: %v", err)
		}
		return binPath, argsLog
	}

	readArgs := func(t *testing.T, path string) []string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read args log %s: %v", path, err)
		}
		trimmed := strings.TrimRight(string(b), "\n")
		if trimmed == "" {
			return nil
		}
		return strings.Split(trimmed, "\n")
	}

	assertSliceEqual := func(t *testing.T, got, want []string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("stub args mismatch:\n got: %q\nwant: %q", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("stub arg[%d] = %q, want %q\nfull got:  %q\nfull want: %q", i, got[i], want[i], got, want)
			}
		}
	}

	t.Run("failing_status_wipes_stale_cache_dir", func(t *testing.T) {
		tmp := t.TempDir()
		runnerTemp := filepath.Join(tmp, "runner-temp")
		workspace := filepath.Join(tmp, "workspace")
		dataDir := filepath.Join(runnerTemp, "treedb-ci-data")
		indexPath := filepath.Join(dataDir, "treedb", "index.db")
		staleFile := filepath.Join(dataDir, "treedb", "stale.log")
		if err := os.MkdirAll(filepath.Dir(indexPath), 0o755); err != nil {
			t.Fatalf("mkdir index dir: %v", err)
		}
		if err := os.MkdirAll(workspace, 0o755); err != nil {
			t.Fatalf("mkdir workspace: %v", err)
		}
		if err := os.WriteFile(indexPath, []byte("corrupt-db"), 0o644); err != nil {
			t.Fatalf("write index.db: %v", err)
		}
		if err := os.WriteFile(staleFile, []byte("stale"), 0o644); err != nil {
			t.Fatalf("write stale file: %v", err)
		}

		stubBin, argsLog := writeStubBin(t, tmp, 1)
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(),
			"RUNNER_TEMP="+runnerTemp,
			"GITHUB_WORKSPACE="+workspace,
			"TREEDB_BIN="+stubBin,
			"STUB_ARGS_LOG="+argsLog,
			"EMBED_PRESET=lexical",
			"EMBED_DIMS=",
			"EMBED_URL=",
			"EMBED_API_KEY_ENV=",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("validate script should exit 0 after wiping stale cache, got %v\noutput:\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "failed validation; wiping stale cache dir") {
			t.Errorf("expected wipe warning in output, got:\n%s", string(out))
		}
		if _, err := os.Stat(indexPath); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed after validation failure, stat err=%v", indexPath, err)
		}
		entries, err := os.ReadDir(dataDir)
		if err != nil {
			t.Fatalf("expected empty %s to exist after wipe: %v", dataDir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected %s to be empty after wipe, found %d entries", dataDir, len(entries))
		}
		assertSliceEqual(t, readArgs(t, argsLog), []string{
			"status",
			"--repo", workspace,
			"--data-dir", dataDir,
		})
	})

	t.Run("passing_status_preserves_cached_index", func(t *testing.T) {
		tmp := t.TempDir()
		runnerTemp := filepath.Join(tmp, "runner-temp")
		workspace := filepath.Join(tmp, "workspace")
		dataDir := filepath.Join(runnerTemp, "treedb-ci-data")
		indexPath := filepath.Join(dataDir, "treedb", "index.db")
		if err := os.MkdirAll(filepath.Dir(indexPath), 0o755); err != nil {
			t.Fatalf("mkdir index dir: %v", err)
		}
		if err := os.MkdirAll(workspace, 0o755); err != nil {
			t.Fatalf("mkdir workspace: %v", err)
		}
		const sentinel = "valid-treedb-index"
		if err := os.WriteFile(indexPath, []byte(sentinel), 0o644); err != nil {
			t.Fatalf("write index.db: %v", err)
		}

		stubBin, argsLog := writeStubBin(t, tmp, 0)
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(),
			"RUNNER_TEMP="+runnerTemp,
			"GITHUB_WORKSPACE="+workspace,
			"TREEDB_BIN="+stubBin,
			"STUB_ARGS_LOG="+argsLog,
			"EMBED_PRESET=lexical",
			"EMBED_DIMS=",
			"EMBED_URL=",
			"EMBED_API_KEY_ENV=",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("validate script failed on healthy cache: %v\noutput:\n%s", err, string(out))
		}
		gotBytes, err := os.ReadFile(indexPath)
		if err != nil {
			t.Fatalf("expected %s to be preserved: %v", indexPath, err)
		}
		if string(gotBytes) != sentinel {
			t.Fatalf("index.db contents = %q, want %q", string(gotBytes), sentinel)
		}
		assertSliceEqual(t, readArgs(t, argsLog), []string{
			"status",
			"--repo", workspace,
			"--data-dir", dataDir,
		})
	})

	t.Run("missing_index_skips_validation", func(t *testing.T) {
		tmp := t.TempDir()
		runnerTemp := filepath.Join(tmp, "runner-temp")
		workspace := filepath.Join(tmp, "workspace")
		if err := os.MkdirAll(runnerTemp, 0o755); err != nil {
			t.Fatalf("mkdir runnerTemp: %v", err)
		}
		if err := os.MkdirAll(workspace, 0o755); err != nil {
			t.Fatalf("mkdir workspace: %v", err)
		}

		stubBin, argsLog := writeStubBin(t, tmp, 1)
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(),
			"RUNNER_TEMP="+runnerTemp,
			"GITHUB_WORKSPACE="+workspace,
			"TREEDB_BIN="+stubBin,
			"STUB_ARGS_LOG="+argsLog,
			"EMBED_PRESET=lexical",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("validate script failed when index.db absent: %v\noutput:\n%s", err, string(out))
		}
		if _, err := os.Stat(argsLog); !os.IsNotExist(err) {
			t.Fatalf("expected stub not to be invoked when index.db is absent, stat err=%v", err)
		}
	})

	t.Run("non_lexical_preset_default_url_dims_and_api_key_env", func(t *testing.T) {
		tmp := t.TempDir()
		runnerTemp := filepath.Join(tmp, "runner-temp")
		workspace := filepath.Join(tmp, "workspace")
		dataDir := filepath.Join(runnerTemp, "treedb-ci-data")
		indexPath := filepath.Join(dataDir, "treedb", "index.db")
		if err := os.MkdirAll(filepath.Dir(indexPath), 0o755); err != nil {
			t.Fatalf("mkdir index dir: %v", err)
		}
		if err := os.MkdirAll(workspace, 0o755); err != nil {
			t.Fatalf("mkdir workspace: %v", err)
		}
		if err := os.WriteFile(indexPath, []byte("ok"), 0o644); err != nil {
			t.Fatalf("write index.db: %v", err)
		}

		stubBin, argsLog := writeStubBin(t, tmp, 0)
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(),
			"RUNNER_TEMP="+runnerTemp,
			"GITHUB_WORKSPACE="+workspace,
			"TREEDB_BIN="+stubBin,
			"STUB_ARGS_LOG="+argsLog,
			"EMBED_PRESET=embeddinggemma-2",
			"EMBED_DIMS=256",
			"EMBED_URL=",
			"EMBED_API_KEY_ENV=CUSTOM_EMBED_API_KEY",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("validate script failed for non-lexical preset: %v\noutput:\n%s", err, string(out))
		}
		assertSliceEqual(t, readArgs(t, argsLog), []string{
			"status",
			"--repo", workspace,
			"--data-dir", dataDir,
			"--embed-preset", "embeddinggemma-2",
			"--embed-dims", "256",
			"--embed-url", "http://127.0.0.1:8089/v1",
			"--embed-api-key-env", "CUSTOM_EMBED_API_KEY",
		})
	})

	t.Run("non_lexical_preset_custom_url_and_wipe_on_failure", func(t *testing.T) {
		tmp := t.TempDir()
		runnerTemp := filepath.Join(tmp, "runner-temp")
		workspace := filepath.Join(tmp, "workspace")
		dataDir := filepath.Join(runnerTemp, "treedb-ci-data")
		indexPath := filepath.Join(dataDir, "treedb", "index.db")
		if err := os.MkdirAll(filepath.Dir(indexPath), 0o755); err != nil {
			t.Fatalf("mkdir index dir: %v", err)
		}
		if err := os.MkdirAll(workspace, 0o755); err != nil {
			t.Fatalf("mkdir workspace: %v", err)
		}
		if err := os.WriteFile(indexPath, []byte("mismatch"), 0o644); err != nil {
			t.Fatalf("write index.db: %v", err)
		}

		stubBin, argsLog := writeStubBin(t, tmp, 1)
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(),
			"RUNNER_TEMP="+runnerTemp,
			"GITHUB_WORKSPACE="+workspace,
			"TREEDB_BIN="+stubBin,
			"STUB_ARGS_LOG="+argsLog,
			"EMBED_PRESET=jina-code-v2",
			"EMBED_DIMS=",
			"EMBED_URL=https://embed.example.com/v1",
			"EMBED_API_KEY_ENV=",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("validate script should exit 0 after wiping stale non-lexical cache: %v\noutput:\n%s", err, string(out))
		}
		assertSliceEqual(t, readArgs(t, argsLog), []string{
			"status",
			"--repo", workspace,
			"--data-dir", dataDir,
			"--embed-preset", "jina-code-v2",
			"--embed-url", "https://embed.example.com/v1",
		})
		if _, err := os.Stat(indexPath); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed on non-lexical failure, stat err=%v", indexPath, err)
		}
		entries, err := os.ReadDir(dataDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected empty %s after wipe, entries=%d err=%v", dataDir, len(entries), err)
		}
	})
}

func TestActionYMLPublishScriptExecutionWithMockGH(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	repoRoot := findRepoRoot(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot, "action.yml"))
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	script := extractActionStepRunScript(t, string(raw), "Publish pack / snapshot to GitHub Release")

	tmp := t.TempDir()
	outDir := filepath.Join(tmp, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir out: %v", err)
	}
	archivePath := filepath.Join(outDir, "treedb-index-cccccccccccc.tar.zst")
	manifestPath := filepath.Join(outDir, "treedb-index-manifest.json")
	checksumPath := filepath.Join(outDir, "treedb-index.sha256")
	for _, p := range []string{archivePath, manifestPath, checksumPath} {
		if err := os.WriteFile(p, []byte("test-data\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	logPath := filepath.Join(tmp, "gh.log")
	mockBinDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(mockBinDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	mockGH := `#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> "$MOCK_GH_LOG"
if [ "$1" = "release" ] && [ "$2" = "view" ]; then
  if [ "${4:-}" = "--json" ]; then
    cat <<'JSON'
{"assets":[
  {"name":"treedb-index-aaaaaaaaaaaa.tar.zst","updatedAt":"2026-04-01T00:00:00Z"},
  {"name":"treedb-index-aaaaaaaaaaaa.tar.zst.sha256","updatedAt":"2026-04-01T00:00:00Z"},
  {"name":"treedb-index-bbbbbbbbbbbb.tar.zst","updatedAt":"2026-04-02T00:00:00Z"},
  {"name":"treedb-index-bbbbbbbbbbbb.tar.zst.sha256","updatedAt":"2026-04-02T00:00:00Z"},
  {"name":"treedb-index-cccccccccccc.tar.zst","updatedAt":"2026-04-03T00:00:00Z"},
  {"name":"treedb-index-cccccccccccc.tar.zst.sha256","updatedAt":"2026-04-03T00:00:00Z"},
  {"name":"treedb-index-manifest.json","updatedAt":"2026-04-03T00:00:00Z"},
  {"name":"treedb-index.sha256","updatedAt":"2026-04-03T00:00:00Z"}
]}
JSON
  fi
  exit 0
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(mockBinDir, "gh"), []byte(mockGH), 0o755); err != nil {
		t.Fatalf("write mock gh: %v", err)
	}

	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(),
		"PATH="+mockBinDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"MOCK_GH_LOG="+logPath,
		"GH_TOKEN=dummy",
		"GH_REPO=snissn/treedb-repo-mcp",
		"TAG=treedb-index-latest",
		"PACK_FORMAT=physical",
		"EMBED_PRESET=lexical",
		"INPUT_RETAIN_ASSETS=2",
		"MANIFEST="+manifestPath,
		"ARCHIVE="+archivePath,
		"CHECKSUM="+checksumPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("publish script failed: %v\noutput:\n%s", err, string(out))
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock gh log: %v", err)
	}
	logText := string(logBytes)
	uploadArchIdx := strings.Index(logText, "release upload treedb-index-latest "+archivePath+" "+archivePath+".sha256 --clobber")
	uploadManIdx := strings.Index(logText, "release upload treedb-index-latest "+manifestPath+" --clobber")
	uploadCSIdx := strings.Index(logText, "release upload treedb-index-latest "+checksumPath+" --clobber")
	delOldArchIdx := strings.Index(logText, "release delete-asset treedb-index-latest treedb-index-aaaaaaaaaaaa.tar.zst -y")
	delOldCSIdx := strings.Index(logText, "release delete-asset treedb-index-latest treedb-index-aaaaaaaaaaaa.tar.zst.sha256 -y")
	if !(uploadArchIdx >= 0 && uploadArchIdx < uploadManIdx && uploadManIdx < uploadCSIdx && uploadCSIdx < delOldArchIdx && delOldCSIdx > uploadCSIdx) {
		t.Fatalf("unexpected gh publish/prune sequence:\n%s", logText)
	}
	if strings.Contains(logText, "delete-asset treedb-index-latest treedb-index-bbbbbbbbbbbb") ||
		strings.Contains(logText, "delete-asset treedb-index-latest treedb-index-cccccccccccc") {
		t.Fatalf("publish script unexpectedly deleted retained/current archive:\n%s", logText)
	}
}

func TestArchiveNameForSHAWithSuffix(t *testing.T) {
	sha := "abcdef0123456789abcdef0123456789abcdef01"
	plain, err := releasepack.ArchiveNameForSHAWithSuffix(sha, "")
	if err != nil || plain != "treedb-index-abcdef012345.tar.zst" {
		t.Fatalf("empty suffix = (%q, %v), want treedb-index-abcdef012345.tar.zst", plain, err)
	}
	r1, err := releasepack.ArchiveNameForSHAWithSuffix(sha, "r1001-1")
	if err != nil || r1 != "treedb-index-abcdef012345-r1001-1.tar.zst" {
		t.Fatalf("r1001-1 = (%q, %v)", r1, err)
	}
	r2, err := releasepack.ArchiveNameForSHAWithSuffix(sha, "r1002-1")
	if err != nil || r2 != "treedb-index-abcdef012345-r1002-1.tar.zst" {
		t.Fatalf("r1002-1 = (%q, %v)", r2, err)
	}
	if r1 == r2 {
		t.Fatalf("expected distinct generation archive names for same-SHA reruns: %q", r1)
	}
	for _, bad := range []string{"../evil", "a/b", ".hidden", "has space", strings.Repeat("a", 65)} {
		if _, err := releasepack.ArchiveNameForSHAWithSuffix(sha, bad); err == nil {
			t.Fatalf("expected ArchiveNameForSHAWithSuffix(%q) to fail", bad)
		}
	}
}
