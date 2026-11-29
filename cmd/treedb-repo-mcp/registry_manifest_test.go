package main

import (
	"encoding/json"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func repoRootFromTest(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to locate test file")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

type mcpServerManifest struct {
	Schema      string `json:"$schema"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Version     string `json:"version"`
	WebsiteURL  string `json:"websiteUrl"`
	Repository  *struct {
		URL    string `json:"url"`
		Source string `json:"source"`
		ID     string `json:"id"`
	} `json:"repository"`
	Remotes []struct {
		Type string `json:"type"`
		URL  string `json:"url"`
	} `json:"remotes"`
}

func TestServerJSON_MatchesOfficialMCPSchemaConstraints(t *testing.T) {
	root := repoRootFromTest(t)
	raw, err := os.ReadFile(filepath.Join(root, "server.json"))
	if err != nil {
		t.Fatalf("read server.json: %v", err)
	}

	var m mcpServerManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("parse server.json: %v", err)
	}

	if m.Schema != "https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json" {
		t.Fatalf("unexpected $schema: %q", m.Schema)
	}
	nameRe := regexp.MustCompile(`^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$`)
	if !nameRe.MatchString(m.Name) || len(m.Name) < 3 || len(m.Name) > 200 {
		t.Fatalf("invalid reverse-DNS name: %q", m.Name)
	}
	if n := utf8.RuneCountInString(m.Title); n < 1 || n > 100 {
		t.Fatalf("invalid title length: %d (%q)", n, m.Title)
	}
	if n := utf8.RuneCountInString(m.Description); n < 1 || n > 100 {
		t.Fatalf("description must be 1..100 runes per 2025-12-11 schema, got %d (%q)", n, m.Description)
	}
	semverRe := regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	if !semverRe.MatchString(m.Version) {
		t.Fatalf("version must be concrete semver (no ranges), got %q", m.Version)
	}
	if m.Repository == nil || m.Repository.Source != "github" || !strings.HasPrefix(m.Repository.URL, "https://github.com/") {
		t.Fatalf("invalid repository metadata: %+v", m.Repository)
	}
	licRaw, err := os.ReadFile(filepath.Join(root, "LICENSE"))
	if err != nil {
		t.Fatalf("read root LICENSE: %v", err)
	}
	if !strings.Contains(string(licRaw), "MIT License") {
		t.Fatalf("expected root LICENSE to contain MIT License header")
	}
	relWorkflow, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatalf("read release.yml: %v", err)
	}
	if !strings.Contains(string(relWorkflow), "cp README.md llms.txt LICENSE") {
		t.Fatalf("expected release.yml cp command to stage LICENSE alongside README.md and llms.txt")
	}
	if !strings.Contains(string(relWorkflow), "treedb-repo-mcp README.md llms.txt LICENSE") {
		t.Fatalf("expected release.yml tar command to archive LICENSE alongside binary, README.md, and llms.txt")
	}
	// If any remote endpoints are declared, Official MCP Registry requires public HTTPS URLs
	// (rejecting http://, localhost, loopback, and private IPs).
	for _, r := range m.Remotes {
		if r.Type != "streamable-http" && r.Type != "sse" {
			t.Fatalf("unexpected remote transport type %q", r.Type)
		}
		u, err := url.Parse(r.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" {
			t.Fatalf("remote URL must be valid https:// URL, got %q", r.URL)
		}
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || strings.HasSuffix(host, ".localhost") {
			t.Fatalf("remote URL must not point to localhost: %q", r.URL)
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			if addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() {
				t.Fatalf("remote URL must not point to loopback/private IP: %q", r.URL)
			}
		}
	}
}

func TestDemoScript_SyntaxAndEndToEnd(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("POSIX demo script test only runs on linux/darwin, got %s", runtime.GOOS)
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	root := repoRootFromTest(t)
	script := filepath.Join(root, "scripts", "demo.sh")

	// 1. Validate POSIX sh syntax.
	if out, err := exec.Command("sh", "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("sh -n %s failed: %v\n%s", script, err, string(out))
	}

	// 2. Build treedb-repo-mcp into a temp dir and run demo.sh end-to-end.
	binPath := filepath.Join(t.TempDir(), "treedb-repo-mcp")
	build := exec.Command("go", "build", "-o", binPath, "./cmd/treedb-repo-mcp")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	run := exec.Command("sh", script)
	run.Dir = root
	run.Env = append(os.Environ(), "TREEDB_MCP_BIN="+binPath)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("demo.sh failed: %v\n%s", err, string(out))
	}
	text := string(out)
	for _, want := range []string{
		"demo/alpha",
		"demo/beta",
		"OverlayTargetV2",
		`"overlay_files": 1`,
		`stale_code_warning`,
		`engine.go`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected demo.sh output to contain %q, got:\n%s", want, text)
		}
	}
}
