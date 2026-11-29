package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func installScriptPath(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to locate test file")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
	p := filepath.Join(root, "scripts", "install.sh")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("install.sh missing at %s: %v", p, err)
	}
	return p
}

func makeTestArchive(t *testing.T, binContent []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: "treedb-repo-mcp",
		Mode: 0o755,
		Size: int64(len(binContent)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binContent); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestInstallScript_SyntaxAndChecksummedInstall(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("POSIX installer test only runs on linux/darwin, got %s", runtime.GOOS)
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		if _, err2 := exec.LookPath("wget"); err2 != nil {
			t.Skip("neither curl nor wget available")
		}
	}

	script := installScriptPath(t)

	// 1. Validate POSIX sh syntax.
	if out, err := exec.Command("sh", "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("sh -n %s failed: %v\n%s", script, err, string(out))
	}

	// 2. End-to-end local HTTP install test with SHA-256 verification.
	tag := "v9.9.9-test"
	archiveName := fmt.Sprintf("treedb-repo-mcp_%s_%s_%s.tar.gz", tag, runtime.GOOS, runtime.GOARCH)
	fakeBin := []byte("#!/bin/sh\necho \"treedb-repo-mcp " + tag + "\"\n")
	archiveBytes := makeTestArchive(t, fakeBin)
	sum := sha256.Sum256(archiveBytes)
	goodSums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), archiveName)

	var corruptSum atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		case "/SHA256SUMS":
			if corruptSum.Load() {
				_, _ = fmt.Fprintf(w, "%s  %s\n", strings.Repeat("0", 64), archiveName)
				return
			}
			_, _ = w.Write([]byte(goodSums))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	installDir := t.TempDir()
	cmd := exec.Command("sh", script)
	cmd.Env = append(os.Environ(),
		"TREEDB_MCP_VERSION=9.9.9-test", // verify missing leading 'v' normalization
		"TREEDB_MCP_INSTALL_DIR="+installDir,
		"TREEDB_MCP_BASE_URL="+srv.URL,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "treedb-repo-mcp "+tag) {
		t.Fatalf("expected installed binary version output, got:\n%s", string(out))
	}
	installed := filepath.Join(installDir, "treedb-repo-mcp")
	info, err := os.Stat(installed)
	if err != nil {
		t.Fatalf("installed binary missing: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("installed binary not executable: mode=%v", info.Mode())
	}

	// 3. Fail-closed verification on SHA-256 mismatch.
	corruptSum.Store(true)
	badDir := t.TempDir()
	badCmd := exec.Command("sh", script)
	badCmd.Env = append(os.Environ(),
		"TREEDB_MCP_VERSION="+tag,
		"TREEDB_MCP_INSTALL_DIR="+badDir,
		"TREEDB_MCP_BASE_URL="+srv.URL,
	)
	badOut, badErr := badCmd.CombinedOutput()
	if badErr == nil {
		t.Fatalf("expected install.sh to fail on SHA-256 mismatch, succeeded:\n%s", string(badOut))
	}
	if !strings.Contains(string(badOut), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error message, got:\n%s", string(badOut))
	}
	if _, err := os.Stat(filepath.Join(badDir, "treedb-repo-mcp")); !os.IsNotExist(err) {
		t.Fatalf("corrupted binary should not have been installed")
	}
}
