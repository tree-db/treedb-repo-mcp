package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/skills"
)

func TestResolveCommand_ListMapOverridesAndBundledSkill(t *testing.T) {
	// Verify bundled skill registration and managed marker.
	bundled := skills.BundledSkills()
	depSkill, ok := bundled["treedb-dependency-search"]
	if !ok {
		t.Fatalf("expected treedb-dependency-search in skills.BundledSkills()")
	}
	if !strings.Contains(depSkill, "<!-- treedb-managed-skill: treedb-dependency-search v1 -->") {
		t.Fatalf("missing expected managed skill marker in treedb-dependency-search SKILL.md")
	}

	projDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projDir, "go.mod"), []byte("module example.com/app\n\ngo 1.26.0\n\nrequire github.com/spf13/cobra v1.8.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "requirements.txt"), []byte("fastapi==0.111.0\nprivate-sdk==2.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cacheDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	err := runResolveWithWriters(context.Background(), []string{
		"--dir", projDir,
		"--cache-dir", cacheDir,
		"--map", "private-sdk=acme/private-sdk",
		"--map", "fastapi=custom/fastapi-fork",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runResolveWithWriters: %v (stderr=%s)", err, stderr.String())
	}

	var out resolveCLIOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON output: %v\nraw=%s", err, stdout.String())
	}
	if out.Count != 3 {
		t.Fatalf("Count = %d, want 3 (deps=%+v)", out.Count, out.Dependencies)
	}

	byName := make(map[string]resolveItemOutput, len(out.Dependencies))
	for _, d := range out.Dependencies {
		byName[d.Name] = d
	}
	if byName["github.com/spf13/cobra"].GitHubRepo != "spf13/cobra" {
		t.Fatalf("unexpected cobra entry: %+v", byName["github.com/spf13/cobra"])
	}
	if byName["private-sdk"].GitHubRepo != "acme/private-sdk" || byName["private-sdk"].ResolvedBy != "override" {
		t.Fatalf("unexpected private-sdk entry: %+v", byName["private-sdk"])
	}
	if byName["fastapi"].GitHubRepo != "custom/fastapi-fork" || byName["fastapi"].ResolvedBy != "override" {
		t.Fatalf("expected repeated --map to override fastapi, got %+v", byName["fastapi"])
	}
}

func TestResolveCommand_E2E_FetchRemoteRangeAndZeroCloneQuery(t *testing.T) {
	ctx := context.Background()
	repoSlug := "acme/widget"
	releaseTag := "v1.2.3"
	indexedSHA := "1234567890abcdef1234567890abcdef12345678"

	// 1. Build a real physical TreeDB release pack with remote-range layout.
	dataDir := filepath.Join(t.TempDir(), "src-data")
	outDir := filepath.Join(t.TempDir(), "pack-out")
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
	doc := `{"path":"widget/engine.go","title":"engine.go","heading":"Engine","body":"package widget\n// WidgetSentinelFn executes the zero-clone dependency lookup.\nfunc WidgetSentinelFn() int { return 42 }\n","chunk_parent":"widget/engine.go","meta":{"top_dir":"widget","sub_dir":"widget","ext":"go","lang":"go","updated_at":1700000000}}`
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("widget/engine.go#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    repoSlug,
		HeadSHA:       indexedSHA,
		FilesIndexed:  1,
		ChunksIndexed: 1,
		SyncedAt:      time.Date(2026, 4, 3, 1, 2, 3, 0, time.UTC),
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

	packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:          dataDir,
		OutDir:           outDir,
		Repo:             repoSlug,
		Tag:              releaseTag,
		IndexedSHA:       indexedSHA,
		FilesIndexed:     1,
		ChunksIndexed:    1,
		BuiltAt:          time.Date(2026, 4, 3, 1, 2, 3, 0, time.UTC),
		EmitRemoteLayout: true,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}

	// 2. Serve the release pack at tag v1.2.3 on httptest.Server (with HTTP Range support).
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/widget/releases/tags/v1.2.3":
			assets := []map[string]string{
				{"name": releasepack.ManifestFileName, "browser_download_url": ts.URL + "/assets/" + releasepack.ManifestFileName},
				{"name": packRes.Manifest.RemoteIndexArchiveName, "browser_download_url": ts.URL + "/assets/" + packRes.Manifest.RemoteIndexArchiveName},
			}
			for _, seg := range packRes.Manifest.RemoteSegments {
				assets = append(assets, map[string]string{
					"name":                 seg.AssetName,
					"browser_download_url": ts.URL + "/assets/" + seg.AssetName,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": releaseTag,
				"assets":   assets,
			})
		case strings.HasPrefix(r.URL.Path, "/assets/"):
			name := strings.TrimPrefix(r.URL.Path, "/assets/")
			full := filepath.Join(outDir, name)
			f, fErr := os.Open(full)
			if fErr != nil {
				http.NotFound(w, r)
				return
			}
			defer f.Close()
			fi, _ := f.Stat()
			http.ServeContent(w, r, name, fi.ModTime(), f)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	// 3. Create a project directory with package-lock.json pinning widget@1.2.3.
	projDir := t.TempDir()
	lockJSON := `{
  "name": "consumer",
  "lockfileVersion": 3,
  "packages": {
    "": { "dependencies": { "widget": "^1.2.3" } },
    "node_modules/widget": { "version": "1.2.3" }
  }
}`
	if err := os.WriteFile(filepath.Join(projDir, "package-lock.json"), []byte(lockJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	cacheDir := t.TempDir()

	// 4. Run `resolve --package widget --map widget=acme/widget --fetch --remote-range --json`.
	var stdout, stderr bytes.Buffer
	err = runResolveWithWriters(ctx, []string{
		"--dir", projDir,
		"--package", "widget",
		"--map", "widget=acme/widget",
		"--fetch",
		"--remote-range",
		"--cache-dir", cacheDir,
		"--api-base", ts.URL,
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("resolve --fetch --remote-range failed: %v (stderr=%s)", err, stderr.String())
	}

	var resOut resolveCLIOutput
	if err := json.Unmarshal(stdout.Bytes(), &resOut); err != nil {
		t.Fatalf("unmarshal resolve JSON: %v\nraw=%s", err, stdout.String())
	}
	if len(resOut.Dependencies) != 1 {
		t.Fatalf("expected 1 dependency, got %d", len(resOut.Dependencies))
	}
	dep := resOut.Dependencies[0]
	if !dep.Fetched || dep.ResolvedTag != "v1.2.3" || !dep.RemoteRange {
		t.Fatalf("unexpected fetched dependency: %+v", dep)
	}
	if !strings.Contains(dep.MCPCommand, "treedb-repo-mcp mcp --pack 'acme/widget@v1.2.3' --remote-range") {
		t.Fatalf("unexpected MCPCommand: %q", dep.MCPCommand)
	}
	if !strings.Contains(dep.QueryCommand, "treedb-repo-mcp query --pack 'acme/widget@v1.2.3' --remote-range") {
		t.Fatalf("unexpected QueryCommand: %q", dep.QueryCommand)
	}

	// 5. Re-run resolve WITHOUT --fetch and verify local cache-hit status is true.
	stdout.Reset()
	stderr.Reset()
	err = runResolveWithWriters(ctx, []string{
		"--dir", projDir,
		"--package", "widget",
		"--map", "widget=acme/widget",
		"--cache-dir", cacheDir,
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("resolve cache-hit check failed: %v", err)
	}
	var cachedOut resolveCLIOutput
	if err := json.Unmarshal(stdout.Bytes(), &cachedOut); err != nil {
		t.Fatalf("unmarshal cached resolve JSON: %v", err)
	}
	if len(cachedOut.Dependencies) != 1 || !cachedOut.Dependencies[0].Cached {
		t.Fatalf("expected Cached=true after fetch, got %+v", cachedOut.Dependencies)
	}

	// 6. Execute zero-clone query against the resolved remote-range pack!
	stdout.Reset()
	stderr.Reset()
	err = runQueryWithWriters(ctx, []string{
		"--pack", "acme/widget@" + dep.ResolvedTag,
		"--remote-range",
		"--cache-dir", cacheDir,
		"--api-base", ts.URL,
		"WidgetSentinelFn",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("zero-clone query --pack --remote-range failed: %v (stderr=%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "WidgetSentinelFn") {
		t.Fatalf("expected query output to contain WidgetSentinelFn, got:\n%s", stdout.String())
	}
}
