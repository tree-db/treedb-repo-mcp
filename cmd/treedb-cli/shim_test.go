package treedbcli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func compileShim(t *testing.T) string {
	t.Helper()
	// Read main.c so Go's test cache tracks edits to the C source file.
	if _, err := os.ReadFile("main.c"); err != nil {
		t.Fatalf("read main.c: %v", err)
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skipf("cc not found in PATH: %v", err)
	}
	binPath := filepath.Join(t.TempDir(), "treedb-cli")
	cmd := exec.Command(cc, "-O2", "-Wall", "-Wextra", "-Werror", "-o", binPath, "main.c")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("compile main.c failed: %v\n%s", err, string(out))
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("expected zero compiler warnings, got:\n%s", string(out))
	}
	return binPath
}

func normalizeJSON(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("invalid JSON: %v\nraw:\n%s", err, string(raw))
	}
	// Strip timing fields that naturally vary between calls.
	if m, ok := v.(map[string]any); ok {
		delete(m, "elapsed_ms")
		delete(m, "duration_ms")
	}
	return v
}

func writeFakeFallbackScript(t *testing.T) string {
	t.Helper()
	scriptPath := filepath.Join(t.TempDir(), "fake-treedb-repo-mcp.sh")
	script := "#!/bin/sh\nprintf 'FALLBACK_ARGS:'\nfor a in \"$@\"; do printf '[%s]' \"$a\"; done\nprintf '\\n'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake fallback script: %v", err)
	}
	return scriptPath
}

func TestTreeDBCLIShim(t *testing.T) {
	shimBin := compileShim(t)

	repoDir := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("pkg/service.go", `package pkg

// Special chars test: quote "alpha" backslash \beta\ marker.
func LeafAction(x string) error {
	return nil
}

func MiddleStep(x string) error {
	return LeafAction(x)
}

func EntryHandler(x string) error {
	return MiddleStep(x)
}
`)
	writeFile("pkg/service_test.go", `package pkg

import "testing"

func TestLeafAction(t *testing.T) {
	_ = LeafAction("test")
}
`)

	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-q", "-m", "initial")

	// Keep socket path short for macOS 104-byte sun_path limit.
	sockPath := filepath.Join(os.TempDir(), fmt.Sprintf("tdcli-shim-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sockPath) })

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.SocketPath = sockPath
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.MaintainInterval = 0
	cfg.GitPollInterval = 0

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Commit a new caller WITHOUT re-syncing to verify --ref HEAD overlay through the C shim.
	writeFile("pkg/extra.go", `package pkg

func OverlayEntry(x string) error {
	return LeafAction(x)
}
`)
	runGit(t, repoDir, "add", "pkg/extra.go")
	runGit(t, repoDir, "commit", "-q", "-m", "add overlay caller")

	d, err := daemon.New(st, daemon.Options{Logf: t.Logf})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan struct{})
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- d.ServeWithReady(ctx, http.NotFoundHandler(), func() {
			close(readyCh)
		})
	}()
	defer func() {
		cancel()
		if err := <-serveErrCh; err != nil {
			t.Errorf("ServeWithReady: %v", err)
		}
	}()
	<-readyCh

	fallbackScript := writeFakeFallbackScript(t)
	runShim := func(args ...string) (string, string, error) {
		cmd := exec.Command(shimBin, args...)
		cmd.Env = append(os.Environ(), "TREEDB_REPO_MCP_BIN="+fallbackScript)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	// 1. query --socket <sock> --target symbol --defs-only LeafAction matches daemon.QueryOverUnix.
	t.Run("QuerySymbolDefsOnlyMatchesGoProxy", func(t *testing.T) {
		wantRaw, err := daemon.QueryOverUnix(ctx, sockPath, daemon.CLIQueryRequest{
			Target:     "symbol",
			Query:      "LeafAction",
			Mode:       "lexical",
			QueryMode:  "literal",
			TopK:       10,
			DefsOnly:   true,
			Scope:      "all",
			Collection: "repo",
		})
		if err != nil {
			t.Fatalf("daemon.QueryOverUnix: %v", err)
		}

		stdout, stderr, err := runShim("query", "--socket", sockPath, "--target", "symbol", "--defs-only", "LeafAction")
		if err != nil {
			t.Fatalf("treedb-cli query failed: %v\nstderr: %s", err, stderr)
		}
		if strings.Contains(stdout, "FALLBACK_ARGS:") {
			t.Fatalf("unexpected fallback on live daemon: %s", stdout)
		}
		got := normalizeJSON(t, []byte(stdout))
		want := normalizeJSON(t, wantRaw)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("query response mismatch\ngot:  %s\nwant: %s", stdout, string(wantRaw))
		}
	})

	// 2. graph --socket <sock> --mode callers --symbol LeafAction matches daemon.GraphOverUnix.
	t.Run("GraphCallersMatchesGoProxy", func(t *testing.T) {
		incTests := true
		wantRaw, err := daemon.GraphOverUnix(ctx, sockPath, search.CodeGraphOptions{
			Symbol:       "LeafAction",
			Mode:         "callers",
			IncludeTests: &incTests,
			TopK:         25,
		})
		if err != nil {
			t.Fatalf("daemon.GraphOverUnix: %v", err)
		}

		stdout, stderr, err := runShim("graph", "--socket", sockPath, "--mode", "callers", "--symbol", "LeafAction")
		if err != nil {
			t.Fatalf("treedb-cli graph failed: %v\nstderr: %s", err, stderr)
		}
		if strings.Contains(stdout, "FALLBACK_ARGS:") {
			t.Fatalf("unexpected fallback on live daemon: %s", stdout)
		}
		got := normalizeJSON(t, []byte(stdout))
		want := normalizeJSON(t, wantRaw)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("graph response mismatch\ngot:  %s\nwant: %s", stdout, string(wantRaw))
		}
	})

	// 3. graph --socket <sock> --mode callers --symbol LeafAction --ref HEAD returns drift: false and finds OverlayEntry.
	t.Run("GraphCallersRefHEADOverlay", func(t *testing.T) {
		stdout, stderr, err := runShim("graph", "--socket", sockPath, "--mode", "callers", "--symbol", "LeafAction", "--ref", "HEAD")
		if err != nil {
			t.Fatalf("treedb-cli graph --ref HEAD failed: %v\nstderr: %s", err, stderr)
		}
		var resp struct {
			Snapshot struct {
				Drift *bool `json:"drift"`
			} `json:"snapshot"`
			Callers []search.CodeGraphEdgeHit `json:"callers"`
		}
		if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
			t.Fatalf("unmarshal graph --ref HEAD response: %v\nraw:\n%s", err, stdout)
		}
		if resp.Snapshot.Drift == nil || *resp.Snapshot.Drift {
			t.Fatalf("expected snapshot.drift=false for --ref HEAD, got %v\nraw:\n%s", resp.Snapshot.Drift, stdout)
		}
		foundOverlay := false
		for _, c := range resp.Callers {
			if c.CallerName == "OverlayEntry" {
				foundOverlay = true
				break
			}
		}
		if !foundOverlay {
			t.Fatalf("expected unindexed OverlayEntry caller in --ref HEAD response, got: %s", stdout)
		}
	})

	// 4. JSON escaping with quotes, backslashes, and newlines in query string.
	t.Run("JSONEscapingQuotesBackslashesNewlines", func(t *testing.T) {
		tricky := "quote \"alpha\"\nbackslash \\beta\\\tLeafAction"
		stdout, stderr, err := runShim("query", "--socket", sockPath, "--target", "code", tricky)
		if err != nil {
			t.Fatalf("treedb-cli query with special chars failed: %v\nstderr: %s", err, stderr)
		}
		if strings.Contains(stdout, "FALLBACK_ARGS:") {
			t.Fatalf("unexpected fallback: %s", stdout)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
			t.Fatalf("invalid JSON response for escaped query: %v\nraw:\n%s", err, stdout)
		}
		if gotQ, _ := parsed["query"].(string); gotQ != tricky {
			t.Fatalf("escaped query round-trip mismatch:\ngot:  %q\nwant: %q", gotQ, tricky)
		}
	})

	// 5. --direct and missing-socket fallback execute $TREEDB_REPO_MCP_BIN cleanly.
	t.Run("FallbackOnDirectAndMissingSocket", func(t *testing.T) {
		stdout, stderr, err := runShim("query", "--direct", "--socket", sockPath, "LeafAction")
		if err != nil {
			t.Fatalf("expected fallback to succeed for --direct: %v\nstderr: %s", err, stderr)
		}
		wantDirect := "FALLBACK_ARGS:[query][--direct][--socket][" + sockPath + "][LeafAction]"
		if strings.TrimSpace(stdout) != wantDirect {
			t.Fatalf("unexpected --direct fallback output:\ngot:  %q\nwant: %q", strings.TrimSpace(stdout), wantDirect)
		}

		missingSock := filepath.Join(os.TempDir(), fmt.Sprintf("tdcli-missing-%d.sock", time.Now().UnixNano()))
		stdout, stderr, err = runShim("query", "--socket", missingSock, "LeafAction")
		if err != nil {
			t.Fatalf("expected fallback to succeed for missing socket: %v\nstderr: %s", err, stderr)
		}
		wantMissing := "FALLBACK_ARGS:[query][--socket][" + missingSock + "][LeafAction]"
		if strings.TrimSpace(stdout) != wantMissing {
			t.Fatalf("unexpected missing-socket fallback output:\ngot:  %q\nwant: %q", strings.TrimSpace(stdout), wantMissing)
		}
	})

	// 6. HTTP 4xx error from a live daemon exits non-zero WITHOUT falling back.
	t.Run("LiveDaemonHTTP4xxDoesNotFallback", func(t *testing.T) {
		stdout, stderr, err := runShim("query", "--socket", sockPath, "--target", "bogus_target", "LeafAction")
		if err == nil {
			t.Fatalf("expected non-zero exit for HTTP 400 from live daemon, got nil (stdout=%q)", stdout)
		}
		if strings.Contains(stdout, "FALLBACK_ARGS:") {
			t.Fatalf("must NOT fall back on HTTP 4xx from live daemon, got stdout: %s", stdout)
		}
		if !strings.Contains(stderr, "unsupported --target") {
			t.Fatalf("expected daemon error message on stderr, got: %q", stderr)
		}
	})

	// 7. Premature EOF after connect() must report a live-daemon error WITHOUT falling back.
	t.Run("PrematureDaemonEOFDoesNotFallback", func(t *testing.T) {
		eofSock := filepath.Join(os.TempDir(), fmt.Sprintf("tdcli-eof-%d.sock", time.Now().UnixNano()))
		t.Cleanup(func() { _ = os.Remove(eofSock) })

		ln, err := net.Listen("unix", eofSock)
		if err != nil {
			t.Fatalf("net.Listen unix: %v", err)
		}
		defer ln.Close()

		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			conn, err := ln.Accept()
			if err == nil {
				_ = conn.Close()
			}
		}()

		stdout, stderr, err := runShim("query", "--socket", eofSock, "LeafAction")
		<-doneCh
		if err == nil {
			t.Fatalf("expected non-zero exit on premature daemon EOF, got nil (stdout=%q)", stdout)
		}
		if strings.Contains(stdout, "FALLBACK_ARGS:") {
			t.Fatalf("must NOT fall back on premature daemon EOF, got stdout: %s", stdout)
		}
		if !strings.Contains(stderr, "error:") {
			t.Fatalf("expected error message on stderr, got: %q", stderr)
		}
	})
}
