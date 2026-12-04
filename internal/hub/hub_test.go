package hub

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func validUpstreamEntry() RegistryEntry {
	return RegistryEntry{
		RegistryFormatVersion: 1,
		Repo:                  "acme/widget",
		Title:                 "Acme Widget",
		Description:           "A sample widget library.",
		Homepage:              "https://github.com/acme/widget",
		LicenseSPDX:           "Apache-2.0",
		Topics:                []string{"go", "widget"},
		Packages: []PackageMapping{
			{Ecosystem: "go", Name: "github.com/acme/widget", TagTemplate: "v{version}"},
		},
		Provenance: Provenance{
			Mode:                ProvenanceModeUpstream,
			SourceRepo:          "acme/widget",
			AttestationRequired: false,
		},
	}
}

func TestValidateEntry(t *testing.T) {
	t.Run("valid upstream", func(t *testing.T) {
		if err := ValidateEntry(validUpstreamEntry()); err != nil {
			t.Fatalf("expected valid upstream entry, got: %v", err)
		}
	})

	t.Run("valid corpus on core repo", func(t *testing.T) {
		e := RegistryEntry{
			RegistryFormatVersion: 1,
			Repo:                  "snissn/treedb-pack-ietf-rfcs",
			LicenseSPDX:           "LicenseRef-IETF-RFC",
			SourceKind:            "corpus",
			PackTag:               "treedb-pack-ietf-rfcs",
			Provenance: Provenance{
				Mode:       ProvenanceModeUpstream,
				SourceRepo: CoreProjectRepo,
			},
		}
		if err := ValidateEntry(e); err != nil {
			t.Fatalf("expected valid corpus entry, got: %v", err)
		}
	})

	t.Run("valid community mirror", func(t *testing.T) {
		e := validUpstreamEntry()
		e.Provenance = Provenance{
			Mode:       ProvenanceModeCommunityMirror,
			SourceRepo: CommunityMirrorRepo,
		}
		if err := ValidateEntry(e); err != nil {
			t.Fatalf("expected valid community mirror entry, got: %v", err)
		}
	})

	t.Run("missing license_spdx rejected", func(t *testing.T) {
		e := validUpstreamEntry()
		e.LicenseSPDX = "   "
		if err := ValidateEntry(e); err == nil {
			t.Fatal("expected error for missing license_spdx")
		}
	})

	t.Run("http homepage rejected", func(t *testing.T) {
		e := validUpstreamEntry()
		e.Homepage = "http://example.com/widget"
		if err := ValidateEntry(e); err == nil {
			t.Fatal("expected error for http:// homepage")
		}
	})

	t.Run("javascript homepage rejected", func(t *testing.T) {
		e := validUpstreamEntry()
		e.Homepage = "javascript:alert(1)"
		if err := ValidateEntry(e); err == nil {
			t.Fatal("expected error for javascript: homepage")
		}
	})

	t.Run("community_mirror pointing to treedb-repo-mcp rejected", func(t *testing.T) {
		e := validUpstreamEntry()
		e.Provenance = Provenance{
			Mode:       ProvenanceModeCommunityMirror,
			SourceRepo: CoreProjectRepo,
		}
		err := ValidateEntry(e)
		if err == nil {
			t.Fatal("expected error for community_mirror pointing to snissn/treedb-repo-mcp")
		}
		if !strings.Contains(err.Error(), CommunityMirrorRepo) {
			t.Fatalf("expected error mentioning %s, got: %v", CommunityMirrorRepo, err)
		}
	})

	t.Run("community_mirror pointing to arbitrary repo rejected", func(t *testing.T) {
		e := validUpstreamEntry()
		e.Provenance = Provenance{
			Mode:       ProvenanceModeCommunityMirror,
			SourceRepo: "random/mirror",
		}
		if err := ValidateEntry(e); err == nil {
			t.Fatal("expected error for community_mirror pointing to random/mirror")
		}
	})

	t.Run("upstream_release mismatched source_repo without corpus rejected", func(t *testing.T) {
		e := validUpstreamEntry()
		e.Provenance = Provenance{
			Mode:       ProvenanceModeUpstream,
			SourceRepo: "other/repo",
		}
		if err := ValidateEntry(e); err == nil {
			t.Fatal("expected error for mismatched upstream source_repo")
		}
	})

	t.Run("unsupported version rejected", func(t *testing.T) {
		e := validUpstreamEntry()
		e.RegistryFormatVersion = 2
		if err := ValidateEntry(e); err == nil {
			t.Fatal("expected error for registry_format_version=2")
		}
	})

	t.Run("invalid ecosystem rejected", func(t *testing.T) {
		e := validUpstreamEntry()
		e.Packages = []PackageMapping{{Ecosystem: "ruby", Name: "rails"}}
		if err := ValidateEntry(e); err == nil {
			t.Fatal("expected error for unsupported ecosystem")
		}
	})
}

func TestBuildStaticSite_DeterminismAndXSSEscaping(t *testing.T) {
	regDir := t.TempDir()
	entryA := `{
  "registry_format_version": 1,
  "repo": "zeta/xss-demo",
  "title": "Zeta <script>alert(1)</script>",
  "description": "Untrusted <script>alert(1)</script> & \"quotes\"",
  "homepage": "https://example.com/zeta?a=1&b=2",
  "license_spdx": "MIT",
  "packages": [
    {"ecosystem": "npm", "name": "@zeta/demo", "tag_template": "v{version}"}
  ],
  "provenance": {
    "mode": "upstream_release",
    "source_repo": "zeta/xss-demo",
    "attestation_required": true
  }
}`
	entryB := `{
  "registry_format_version": 1,
  "repo": "alpha/core",
  "title": "Alpha Core",
  "description": "Core library",
  "license_spdx": "Apache-2.0",
  "packages": [
    {"ecosystem": "go", "name": "github.com/alpha/core", "tag_template": "v{version}"}
  ],
  "provenance": {
    "mode": "upstream_release",
    "source_repo": "alpha/core",
    "attestation_required": false
  }
}`
	if err := os.WriteFile(filepath.Join(regDir, "zeta--xss-demo.json"), []byte(entryA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regDir, "alpha--core.json"), []byte(entryB), 0o644); err != nil {
		t.Fatal(err)
	}

	out1 := filepath.Join(t.TempDir(), "site1")
	out2 := filepath.Join(t.TempDir(), "site2")

	cat1, err := BuildStaticSite(regDir, out1)
	if err != nil {
		t.Fatalf("BuildStaticSite(1): %v", err)
	}
	cat2, err := BuildStaticSite(regDir, out2)
	if err != nil {
		t.Fatalf("BuildStaticSite(2): %v", err)
	}
	if len(cat1.Entries) != 2 || len(cat2.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d and %d", len(cat1.Entries), len(cat2.Entries))
	}
	if cat1.Entries[0].Repo != "alpha/core" || cat1.Entries[1].Repo != "zeta/xss-demo" {
		t.Fatalf("entries not sorted deterministically: %+v", cat1.Entries)
	}

	for _, rel := range []string{"v1/registry.json", "v1/packages.json", "llms.txt", "index.html"} {
		b1, err := os.ReadFile(filepath.Join(out1, rel))
		if err != nil {
			t.Fatalf("read site1 %s: %v", rel, err)
		}
		b2, err := os.ReadFile(filepath.Join(out2, rel))
		if err != nil {
			t.Fatalf("read site2 %s: %v", rel, err)
		}
		if !bytes.Equal(b1, b2) {
			t.Fatalf("non-deterministic output for %s", rel)
		}
	}

	htmlBytes, err := os.ReadFile(filepath.Join(out1, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	htmlStr := string(htmlBytes)
	if strings.Contains(htmlStr, "<script>alert(1)</script>") {
		t.Fatalf("XSS payload was not escaped in index.html:\n%s", htmlStr)
	}
	if !strings.Contains(htmlStr, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("expected HTML-escaped script tag in index.html:\n%s", htmlStr)
	}
}

func TestClientFetchCatalog_ETagAndLocalFile(t *testing.T) {
	regDir := t.TempDir()
	siteDir := filepath.Join(t.TempDir(), "site")
	if err := os.WriteFile(filepath.Join(regDir, "acme--widget.json"), []byte(`{
  "registry_format_version": 1,
  "repo": "acme/widget",
  "license_spdx": "Apache-2.0",
  "packages": [{"ecosystem": "go", "name": "github.com/acme/widget", "tag_template": "v{version}"}],
  "provenance": {"mode": "upstream_release", "source_repo": "acme/widget", "attestation_required": false}
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildStaticSite(regDir, siteDir); err != nil {
		t.Fatalf("BuildStaticSite: %v", err)
	}
	regJSON, err := os.ReadFile(filepath.Join(siteDir, "v1", "registry.json"))
	if err != nil {
		t.Fatal(err)
	}

	const etagVal = `"v1-abc123"`
	var reqCount atomic.Int32
	var notModCount atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		if r.Header.Get("If-None-Match") == etagVal {
			notModCount.Add(1)
			w.Header().Set("ETag", etagVal)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etagVal)
		_, _ = w.Write(regJSON)
	}))
	t.Cleanup(ts.Close)

	cacheDir := filepath.Join(t.TempDir(), "hub-cache")
	client := &Client{HTTPClient: ts.Client()}

	// First fetch: 200 OK, populates cache.
	res1, err := client.FetchCatalog(context.Background(), ts.URL+"/v1/registry.json", cacheDir)
	if err != nil {
		t.Fatalf("first FetchCatalog: %v", err)
	}
	if res1.NotModified || res1.FromCache || res1.ETag != etagVal || len(res1.Catalog.Entries) != 1 {
		t.Fatalf("unexpected first FetchResult: %+v", res1)
	}

	// Second fetch: sends If-None-Match, gets 304 Not Modified, returns cached catalog.
	res2, err := client.FetchCatalog(context.Background(), ts.URL+"/v1/registry.json", cacheDir)
	if err != nil {
		t.Fatalf("second FetchCatalog: %v", err)
	}
	if !res2.NotModified || !res2.FromCache || res2.ETag != etagVal || len(res2.Catalog.Entries) != 1 {
		t.Fatalf("unexpected second FetchResult: %+v", res2)
	}
	if reqCount.Load() != 2 || notModCount.Load() != 1 {
		t.Fatalf("expected 2 requests and 1 304, got req=%d notMod=%d", reqCount.Load(), notModCount.Load())
	}

	// Local plain path and file:// URL support.
	localPath := filepath.Join(siteDir, "v1", "registry.json")
	resLocal, err := client.FetchCatalog(context.Background(), localPath, "")
	if err != nil {
		t.Fatalf("FetchCatalog(local path): %v", err)
	}
	if len(resLocal.Catalog.Entries) != 1 || resLocal.Catalog.Entries[0].Repo != "acme/widget" {
		t.Fatalf("unexpected local catalog: %+v", resLocal.Catalog)
	}

	resFileURL, err := client.FetchCatalog(context.Background(), "file://"+filepath.ToSlash(localPath), "")
	if err != nil {
		t.Fatalf("FetchCatalog(file://): %v", err)
	}
	if len(resFileURL.Catalog.Entries) != 1 {
		t.Fatalf("unexpected file:// catalog: %+v", resFileURL.Catalog)
	}
}

func TestResolvePackage_EcosystemsMirrorAndUpstreamOnly(t *testing.T) {
	cat := Catalog{
		RegistryFormatVersion: 1,
		Entries: []RegistryEntry{
			{
				RegistryFormatVersion: 1,
				Repo:                  "acme/go-lib",
				LicenseSPDX:           "Apache-2.0",
				Packages: []PackageMapping{
					{Ecosystem: "go", Name: "github.com/acme/go-lib", TagTemplate: "v{version}"},
				},
				Provenance: Provenance{Mode: ProvenanceModeUpstream, SourceRepo: "acme/go-lib"},
			},
			{
				RegistryFormatVersion: 1,
				Repo:                  "acme/js-kit",
				LicenseSPDX:           "MIT",
				Packages: []PackageMapping{
					{Ecosystem: "npm", Name: "@acme/js-kit", TagTemplate: "v{version}"},
				},
				Provenance: Provenance{Mode: ProvenanceModeUpstream, SourceRepo: "acme/js-kit"},
			},
			{
				RegistryFormatVersion: 1,
				Repo:                  "rust-org/fast-crate",
				LicenseSPDX:           "MIT",
				Packages: []PackageMapping{
					{Ecosystem: "cargo", Name: "fast-crate", TagTemplate: "v{version}"},
				},
				Provenance: Provenance{Mode: ProvenanceModeCommunityMirror, SourceRepo: CommunityMirrorRepo},
			},
			{
				RegistryFormatVersion: 1,
				Repo:                  "py-org/my-pkg",
				LicenseSPDX:           "BSD-3-Clause",
				Packages: []PackageMapping{
					{Ecosystem: "pypi", Name: "my-pkg", TagTemplate: "{version}"},
				},
				Provenance: Provenance{Mode: ProvenanceModeUpstream, SourceRepo: "py-org/my-pkg", AttestationRequired: true},
			},
		},
	}

	// Go (with leading v in version should not double-v)
	src, tag, prov, err := ResolvePackage(cat, "go", "github.com/acme/go-lib", "v1.4.2", true)
	if err != nil || src != "acme/go-lib" || tag != "v1.4.2" || prov.Mode != ProvenanceModeUpstream {
		t.Fatalf("go resolve = (%q, %q, %+v, %v)", src, tag, prov, err)
	}

	// npm
	src, tag, _, err = ResolvePackage(cat, "npm", "@acme/js-kit", "2.0.1", true)
	if err != nil || src != "acme/js-kit" || tag != "v2.0.1" {
		t.Fatalf("npm resolve = (%q, %q, %v)", src, tag, err)
	}

	// cargo community_mirror -> mapped to <owner>--<repo>--<tag>
	src, tag, prov, err = ResolvePackage(cat, "cargo", "fast-crate", "0.9.0", false)
	if err != nil || src != CommunityMirrorRepo || tag != "rust-org--fast-crate--v0.9.0" || prov.Mode != ProvenanceModeCommunityMirror {
		t.Fatalf("cargo mirror resolve = (%q, %q, %+v, %v)", src, tag, prov, err)
	}

	// cargo community_mirror rejected when upstreamOnly=true
	_, _, _, err = ResolvePackage(cat, "cargo", "fast-crate", "0.9.0", true)
	if !errors.Is(err, ErrMirrorDisallowed) {
		t.Fatalf("expected ErrMirrorDisallowed, got: %v", err)
	}

	// pypi with PEP-503 normalization (underscore -> dash)
	src, tag, prov, err = ResolvePackage(cat, "pypi", "My_Pkg", "3.1.0", true)
	if err != nil || src != "py-org/my-pkg" || tag != "3.1.0" || !prov.AttestationRequired {
		t.Fatalf("pypi resolve = (%q, %q, %+v, %v)", src, tag, prov, err)
	}

	// Unknown package -> ErrPackageNotFound
	_, _, _, err = ResolvePackage(cat, "go", "github.com/unknown/pkg", "v1.0.0", false)
	if !errors.Is(err, ErrPackageNotFound) {
		t.Fatalf("expected ErrPackageNotFound, got: %v", err)
	}
}

func TestGHAttestationVerifier_FailClosedAndAllowUnattested(t *testing.T) {
	req := AttestationRequest{
		ArtifactPath: "/tmp/treedb-index.tar.zst",
		Repo:         "acme/widget",
		Provenance: Provenance{
			Mode:                ProvenanceModeUpstream,
			SourceRepo:          "acme/widget",
			AttestationRequired: true,
		},
	}

	t.Run("missing gh binary fails closed", func(t *testing.T) {
		v := &GHAttestationVerifier{
			LookPath: func(string) (string, error) { return "", errors.New("executable file not found") },
		}
		err := v.Verify(context.Background(), req)
		if !errors.Is(err, ErrAttestationToolMissing) {
			t.Fatalf("expected ErrAttestationToolMissing, got: %v", err)
		}
	})

	t.Run("failed gh verify fails closed", func(t *testing.T) {
		v := &GHAttestationVerifier{
			LookPath: func(string) (string, error) { return "/usr/local/bin/gh", nil },
			RunCmd: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte("no attestations found"), errors.New("exit status 1")
			},
		}
		err := v.Verify(context.Background(), req)
		if !errors.Is(err, ErrAttestationFailed) {
			t.Fatalf("expected ErrAttestationFailed, got: %v", err)
		}
	})

	t.Run("allowUnattested bypasses failure", func(t *testing.T) {
		called := false
		v := &GHAttestationVerifier{
			LookPath: func(string) (string, error) {
				called = true
				return "", errors.New("missing")
			},
		}
		bypassReq := req
		bypassReq.AllowUnattested = true
		if err := v.Verify(context.Background(), bypassReq); err != nil {
			t.Fatalf("expected nil with AllowUnattested=true, got: %v", err)
		}
		if called {
			t.Fatal("LookPath should not be called when AllowUnattested=true")
		}
	})

	t.Run("attestation not required skips gh", func(t *testing.T) {
		called := false
		v := &GHAttestationVerifier{
			LookPath: func(string) (string, error) {
				called = true
				return "", errors.New("missing")
			},
		}
		noAttestReq := req
		noAttestReq.Provenance.AttestationRequired = false
		if err := v.Verify(context.Background(), noAttestReq); err != nil {
			t.Fatalf("expected nil when AttestationRequired=false, got: %v", err)
		}
		if called {
			t.Fatal("LookPath should not be called when AttestationRequired=false")
		}
	})

	t.Run("successful gh verify passes expected args", func(t *testing.T) {
		var gotBin string
		var gotArgs []string
		v := &GHAttestationVerifier{
			LookPath: func(string) (string, error) { return "/usr/bin/gh", nil },
			RunCmd: func(_ context.Context, bin string, args ...string) ([]byte, error) {
				gotBin = bin
				gotArgs = args
				return []byte("Verification succeeded!"), nil
			},
		}
		if err := v.Verify(context.Background(), req); err != nil {
			t.Fatalf("expected nil on success, got: %v", err)
		}
		if gotBin != "/usr/bin/gh" {
			t.Fatalf("bin = %q, want /usr/bin/gh", gotBin)
		}
		wantArgs := []string{"attestation", "verify", "/tmp/treedb-index.tar.zst", "--repo", "acme/widget"}
		if strings.Join(gotArgs, "|") != strings.Join(wantArgs, "|") {
			t.Fatalf("args = %v, want %v", gotArgs, wantArgs)
		}
	})
}
