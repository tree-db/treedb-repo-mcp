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
	"sync/atomic"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/hub"
)

func repoHubRegistryDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	for {
		cand := filepath.Join(dir, "hub", "registry", "v1", "repos")
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate hub/registry/v1/repos walking up from %q", dir)
		}
		dir = parent
	}
}

func TestHubCommand_ValidateAndBuildRealSeededRegistry(t *testing.T) {
	regDir := repoHubRegistryDir(t)

	// 1. hub validate
	var stdout, stderr bytes.Buffer
	err := runHubWithWriters(context.Background(), []string{"validate", "--dir", regDir, "--json"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("hub validate failed: %v (stderr=%s)", err, stderr.String())
	}
	var valOut hubValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &valOut); err != nil {
		t.Fatalf("unmarshal validate JSON: %v\nraw=%s", err, stdout.String())
	}
	if !valOut.Valid || valOut.Entries != 5 {
		t.Fatalf("unexpected validate output: %+v (want Valid=true, Entries=5)", valOut)
	}

	// 2. hub build
	outDir := filepath.Join(t.TempDir(), "hub-site")
	stdout.Reset()
	stderr.Reset()
	err = runHubWithWriters(context.Background(), []string{"build", "--dir", regDir, "--out", outDir, "--json"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("hub build failed: %v (stderr=%s)", err, stderr.String())
	}
	var buildOut hubBuildOutput
	if err := json.Unmarshal(stdout.Bytes(), &buildOut); err != nil {
		t.Fatalf("unmarshal build JSON: %v\nraw=%s", err, stdout.String())
	}
	if buildOut.Entries != 5 || len(buildOut.Files) != 4 {
		t.Fatalf("unexpected build output: %+v", buildOut)
	}

	for _, rel := range []string{"v1/registry.json", "v1/packages.json", "llms.txt", "index.html"} {
		full := filepath.Join(outDir, rel)
		b, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("expected emitted file %s: %v", rel, err)
		}
		if len(b) == 0 {
			t.Fatalf("emitted file %s is empty", rel)
		}
	}

	rawReg, err := os.ReadFile(filepath.Join(outDir, "v1", "registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := hub.DecodeCatalog(rawReg)
	if err != nil {
		t.Fatalf("DecodeCatalog on built registry.json: %v", err)
	}
	if len(cat.Entries) != 5 {
		t.Fatalf("expected 5 catalog entries, got %d", len(cat.Entries))
	}
}

func TestResolveCommand_WithRegistryAndNoRegistryZeroHTTP(t *testing.T) {
	cat := hub.Catalog{
		RegistryFormatVersion: 1,
		Entries: []hub.RegistryEntry{
			{
				RegistryFormatVersion: 1,
				Repo:                  "acme/private-sdk",
				LicenseSPDX:           "Apache-2.0",
				Packages: []hub.PackageMapping{
					{Ecosystem: "pypi", Name: "private-sdk", TagTemplate: "v{version}"},
				},
				Provenance: hub.Provenance{
					Mode:                hub.ProvenanceModeUpstream,
					SourceRepo:          "acme/private-sdk",
					AttestationRequired: true,
				},
			},
			{
				RegistryFormatVersion: 1,
				Repo:                  "mirror-org/mirror-pkg",
				LicenseSPDX:           "MIT",
				Packages: []hub.PackageMapping{
					{Ecosystem: "pypi", Name: "mirror-pkg", TagTemplate: "v{version}"},
				},
				Provenance: hub.Provenance{
					Mode:       hub.ProvenanceModeCommunityMirror,
					SourceRepo: hub.CommunityMirrorRepo,
				},
			},
		},
	}
	catBytes, err := json.Marshal(cat)
	if err != nil {
		t.Fatal(err)
	}

	var reqCount atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"test-etag-1"`)
		_, _ = w.Write(catBytes)
	}))
	t.Cleanup(ts.Close)

	projDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projDir, "requirements.txt"), []byte("private-sdk==2.3.4\nmirror-pkg==1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()

	// 1. resolve --registry <httptest-server> enriches both packages from the catalog.
	var stdout, stderr bytes.Buffer
	err = runResolveWithWriters(context.Background(), []string{
		"--dir", projDir,
		"--cache-dir", cacheDir,
		"--registry", ts.URL + "/v1/registry.json",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("resolve --registry failed: %v (stderr=%s)", err, stderr.String())
	}
	if reqCount.Load() != 1 {
		t.Fatalf("expected 1 registry HTTP request, got %d", reqCount.Load())
	}

	var out resolveCLIOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal resolve JSON: %v\nraw=%s", err, stdout.String())
	}
	byName := make(map[string]resolveItemOutput, len(out.Dependencies))
	for _, d := range out.Dependencies {
		byName[d.Name] = d
	}

	priv := byName["private-sdk"]
	if priv.GitHubRepo != "acme/private-sdk" || priv.ResolvedBy != "registry" || !priv.AttestationRequired || priv.ProvenanceMode != hub.ProvenanceModeUpstream {
		t.Fatalf("unexpected registry-resolved private-sdk: %+v", priv)
	}
	if len(priv.CandidateTags) == 0 || priv.CandidateTags[0] != "v2.3.4" {
		t.Fatalf("expected v2.3.4 first candidate tag for private-sdk, got %v", priv.CandidateTags)
	}

	mir := byName["mirror-pkg"]
	if mir.GitHubRepo != hub.CommunityMirrorRepo || mir.ResolvedBy != "registry" || mir.ProvenanceMode != hub.ProvenanceModeCommunityMirror {
		t.Fatalf("unexpected mirror-pkg resolution: %+v", mir)
	}
	if len(mir.CandidateTags) == 0 || mir.CandidateTags[0] != "mirror-org--mirror-pkg--v1.0.0" {
		t.Fatalf("expected mapped mirror tag first, got %v", mir.CandidateTags)
	}

	// 2. resolve --registry <httptest-server> --upstream-only rejects mirror-pkg.
	stdout.Reset()
	stderr.Reset()
	err = runResolveWithWriters(context.Background(), []string{
		"--dir", projDir,
		"--cache-dir", cacheDir,
		"--registry", ts.URL + "/v1/registry.json",
		"--upstream-only",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("resolve --registry --upstream-only failed: %v (stderr=%s)", err, stderr.String())
	}
	var upOut resolveCLIOutput
	if err := json.Unmarshal(stdout.Bytes(), &upOut); err != nil {
		t.Fatalf("unmarshal upstream-only JSON: %v", err)
	}
	for _, d := range upOut.Dependencies {
		if d.Name == "mirror-pkg" && d.GitHubRepo != "" {
			t.Fatalf("expected mirror-pkg to remain unresolved under --upstream-only, got %+v", d)
		}
	}

	// 3. resolve --no-registry MUST make ZERO HTTP requests even when TREEDB_MCP_REGISTRY_URL is set.
	reqCount.Store(0)
	t.Setenv("TREEDB_MCP_REGISTRY_URL", ts.URL+"/v1/registry.json")
	stdout.Reset()
	stderr.Reset()
	err = runResolveWithWriters(context.Background(), []string{
		"--dir", projDir,
		"--cache-dir", cacheDir,
		"--no-registry",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("resolve --no-registry failed: %v (stderr=%s)", err, stderr.String())
	}
	if reqCount.Load() != 0 {
		t.Fatalf("expected ZERO HTTP requests when --no-registry is set, got %d", reqCount.Load())
	}
	if !strings.Contains(stdout.String(), `"private-sdk"`) {
		t.Fatalf("expected private-sdk in output, got:\n%s", stdout.String())
	}
}
