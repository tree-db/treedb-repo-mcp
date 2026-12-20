package daemon

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestAutoStartStartupLogDetachHelper(t *testing.T) {
	if os.Getenv("TREEDB_MCP_442_DAEMON_HELPER") != "1" {
		return
	}
	sockPath := os.Getenv("TREEDB_MCP_442_DAEMON_SOCK")
	if sockPath == "" {
		fmt.Fprintln(os.Stderr, "missing socket path")
		os.Exit(2)
	}
	fmt.Fprintln(os.Stderr, "before-ready startup line")
	d := &Daemon{
		cfg:  config.Config{SocketPath: sockPath},
		logf: log.Printf,
	}
	ctx, cancel := context.WithCancel(context.Background())
	err := d.ServeWithReady(ctx, http.NotFoundHandler(), func() {
		for i := 0; i < 500; i++ {
			log.Printf("after-ready-runtime-noise-log %d", i)
			fmt.Fprintf(os.Stderr, "after-ready-runtime-noise-stderr %d\n", i)
			fmt.Fprintf(os.Stdout, "after-ready-runtime-noise-stdout %d\n", i)
		}
		cancel()
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve err: %v\n", err)
		os.Exit(3)
	}
	os.Exit(0)
}

func TestServeWithReady_DetachesAutoStartStartupLog(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442d-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "daemon.sock")
	logPath := filepath.Join(dir, "startup.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		_ = logFile.Close()
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestAutoStartStartupLogDetachHelper$")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(os.Environ(),
		"TREEDB_MCP_442_DAEMON_HELPER=1",
		"TREEDB_MCP_442_DAEMON_SOCK="+sockPath,
		AutoStartStartupLogEnv+"=1",
	)
	runErr := cmd.Run()
	_ = logFile.Close()
	if runErr != nil {
		b, _ := os.ReadFile(logPath)
		t.Fatalf("helper failed: %v (log: %s)", runErr, string(b))
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(logBytes)
	if !strings.Contains(content, "before-ready startup line") {
		t.Fatalf("expected startup log to contain pre-ready output, got: %q", content)
	}
	if strings.Contains(content, "after-ready-runtime-noise") {
		t.Fatalf("expected startup log to stop growing after readiness, got: %q", content)
	}
	if len(logBytes) >= 1024 {
		t.Fatalf("expected bounded startup log (<1024 bytes), got %d bytes", len(logBytes))
	}
}
