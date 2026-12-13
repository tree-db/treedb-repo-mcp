package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

type slowSyncControllerStub struct {
	delay time.Duration
}

func (s *slowSyncControllerStub) Status() daemon.StatusReport {
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	return daemon.StatusReport{}
}

func (s *slowSyncControllerStub) TriggerSync(_ context.Context, _, _, _ bool) (daemon.SyncResult, error) {
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	return daemon.SyncResult{}, nil
}

func TestSlowMCPLogging(t *testing.T) {
	var mu sync.Mutex
	var logs []string
	capture := func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	resetLogs := func() {
		mu.Lock()
		logs = nil
		mu.Unlock()
	}
	getLogs := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(logs))
		copy(out, logs)
		return out
	}

	ctrl := &slowSyncControllerStub{delay: 50 * time.Millisecond}
	srv := New(nil, ctrl)
	srv.slowLogf = capture
	srv.slowMCPThreshold = 25 * time.Millisecond
	srv.slowMCPThresholdSet = true

	// 1. Slow tool call logs [slow-mcp] with tool, repo, elapsed_ms, err (and no raw query/secret body).
	res := srv.dispatchTool(context.Background(), "status", jsoncodec.RawMessage(`{"query":"super-secret-query-body"}`))
	if res.IsError {
		t.Fatalf("status tool returned error: %+v", res)
	}
	got := getLogs()
	if len(got) != 1 {
		t.Fatalf("expected 1 [slow-mcp] log line, got %d: %v", len(got), got)
	}
	if !strings.Contains(got[0], "[slow-mcp]") ||
		!strings.Contains(got[0], "tool=status") ||
		!strings.Contains(got[0], "repo=-") ||
		!strings.Contains(got[0], "elapsed_ms=") ||
		!strings.Contains(got[0], "err=false") {
		t.Fatalf("unexpected [slow-mcp] log format: %q", got[0])
	}
	if strings.Contains(got[0], "super-secret-query-body") {
		t.Fatalf("[slow-mcp] log must not include raw query bodies: %q", got[0])
	}

	// 1b. Slow tool call with explicit repo and error result logs repo and err=true without leaking query.
	resetLogs()
	srv.maybeLogSlowMCP("search_code", jsoncodec.RawMessage(`{"repo":"org/slow-demo","query":"super-secret-query-body"}`), toolCallResult{IsError: true}, 50*time.Millisecond)
	got = getLogs()
	if len(got) != 1 ||
		!strings.Contains(got[0], "[slow-mcp]") ||
		!strings.Contains(got[0], "tool=search_code") ||
		!strings.Contains(got[0], "repo=org/slow-demo") ||
		!strings.Contains(got[0], "err=true") ||
		strings.Contains(got[0], "super-secret-query-body") {
		t.Fatalf("unexpected [slow-mcp] repo/err log: %v", got)
	}

	// 2. Fast tool call below threshold is silent.
	resetLogs()
	ctrl.delay = 0
	srv.slowMCPThreshold = 5 * time.Second
	srv.slowMCPThresholdSet = true
	res = srv.dispatchTool(context.Background(), "status", jsoncodec.RawMessage(`{}`))
	if res.IsError {
		t.Fatalf("fast status tool returned error: %+v", res)
	}
	if len(getLogs()) != 0 {
		t.Fatalf("expected fast tool to be silent, got %v", getLogs())
	}

	// 3. sync_now is intentionally long-blocking and must be skipped.
	resetLogs()
	ctrl.delay = 40 * time.Millisecond
	srv.slowMCPThreshold = 10 * time.Millisecond
	srv.slowMCPThresholdSet = true
	_ = srv.dispatchTool(context.Background(), "sync_now", jsoncodec.RawMessage(`{"target_repo":"org/slow-demo"}`))
	if len(getLogs()) != 0 {
		t.Fatalf("expected sync_now to be skipped from slow-mcp logging, got %v", getLogs())
	}

	// 4. agent_message with action=wait must be skipped.
	resetLogs()
	srv.maybeLogSlowMCP("agent_message", jsoncodec.RawMessage(`{"action":"wait","agent_id":"a1"}`), toolCallResult{}, 5*time.Second)
	if len(getLogs()) != 0 {
		t.Fatalf("expected agent_message action=wait to be skipped, got %v", getLogs())
	}

	// 5. Threshold <= 0 disables slow-mcp logging.
	resetLogs()
	srv.slowMCPThreshold = 0
	srv.slowMCPThresholdSet = true
	_ = srv.dispatchTool(context.Background(), "status", jsoncodec.RawMessage(`{"repo":"org/slow-demo"}`))
	if len(getLogs()) != 0 {
		t.Fatalf("expected threshold=0 to disable slow-mcp logging, got %v", getLogs())
	}
}
