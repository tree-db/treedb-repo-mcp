package traces

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestTraceStore_OwnerLockBlocksCompetingOpen(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-owner-lock")
	baseNs := time.Now().UTC().Add(-10 * time.Minute).UnixNano()

	ts1, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore #1: %v", err)
	}
	defer func() {
		if ts1 != nil {
			_ = ts1.Close()
		}
	}()
	if _, err := ts1.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs, DurationMs: 15, InputTokens: 50},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	competing, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err == nil {
		_ = competing.Close()
		t.Fatal("expected competing OpenTraceStore to fail while store is owned")
	}
	if !errors.Is(err, errTraceStoreLocked) {
		t.Fatalf("expected errTraceStoreLocked, got: %v", err)
	}

	if err := ts1.Close(); err != nil {
		t.Fatalf("Close #1: %v", err)
	}
	ts1 = nil

	ts2, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore #2: %v", err)
	}
	defer ts2.Close()

	got, ok, err := ts2.GetSpan(ctx, "t1", "s1")
	if err != nil || !ok || got.InputTokens != 50 {
		t.Fatalf("GetSpan after reopen: ok=%v got=%+v err=%v", ok, got, err)
	}
}

func TestTraceStore_CloseHoldsOwnerLockThroughBackendClose(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-close-lock")
	baseNs := time.Now().UTC().Add(-10 * time.Minute).UnixNano()

	ts, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs, DurationMs: 25, InputTokens: 80},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	paused := make(chan struct{})
	release := make(chan struct{})
	ts.closeAfterBackendHook = func() {
		close(paused)
		<-release
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- ts.Close()
	}()

	select {
	case <-paused:
	case <-time.After(15 * time.Second):
		close(release)
		t.Fatal("timed out waiting for Close to reach closeAfterBackendHook")
	}

	// Backend close has completed, but Close has not returned yet. The
	// per-directory ownership lock must still reject any competing opener.
	unlock, lockErr := tryLockTraceStoreDir(dir)
	if lockErr == nil {
		unlock()
		close(release)
		t.Fatal("expected ownership lock to remain held until Close finishes")
	}
	if !errors.Is(lockErr, errTraceStoreLocked) {
		close(release)
		t.Fatalf("expected errTraceStoreLocked, got: %v", lockErr)
	}

	competing, openErr := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if openErr == nil {
		_ = competing.Close()
		close(release)
		t.Fatal("expected competing OpenTraceStore to fail while Close is still in progress")
	}
	if !errors.Is(openErr, errTraceStoreLocked) {
		close(release)
		t.Fatalf("expected errTraceStoreLocked from competing OpenTraceStore, got: %v", openErr)
	}

	close(release)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Close to complete")
	}

	ts2, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore #2: %v", err)
	}
	defer ts2.Close()
}

func TestTraceStore_OwnerLockReleasedOnOpenFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-open-fail")
	// Force OpenBackendWithCachedLeafLog to fail after acquiring the ownership lock.
	if err := os.MkdirAll(filepath.Join(dir, "db", "index.db"), 0o755); err != nil {
		t.Fatalf("mkdir index.db dir: %v", err)
	}
	if ts, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true}); err == nil {
		_ = ts.Close()
		t.Fatal("expected OpenTraceStore to fail when db/index.db is a directory")
	}
	unlock, err := tryLockTraceStoreDir(dir)
	if err != nil {
		t.Fatalf("expected ownership lock to be released after OpenTraceStore failure, got: %v", err)
	}
	unlock()
}

func TestTraceStore_OwnerLockCrossProcess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-xproc")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}

	runProbe := func() error {
		cmd := exec.Command(os.Args[0], "-test.run=^TestTraceStore_OwnerLockCrossProcessHelper$")
		cmd.Env = append(os.Environ(), "TREEDB_TEST_OWNER_LOCK_DIR="+dir)
		return cmd.Run()
	}

	if err := runProbe(); err == nil {
		_ = ts.Close()
		t.Fatal("expected subprocess lock probe to fail while parent holds TraceStore")
	} else {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
			_ = ts.Close()
			t.Fatalf("expected subprocess exit code 42 (errTraceStoreLocked), got: %v", err)
		}
	}

	if err := ts.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := runProbe(); err != nil {
		t.Fatalf("expected subprocess lock probe to succeed after Close, got: %v", err)
	}
}

func TestTraceStore_OwnerLockCrossProcessHelper(t *testing.T) {
	dir := os.Getenv("TREEDB_TEST_OWNER_LOCK_DIR")
	if dir == "" {
		t.Skip("helper subprocess only")
	}
	unlock, err := tryLockTraceStoreDir(dir)
	if errors.Is(err, errTraceStoreLocked) {
		os.Exit(42)
	}
	if err != nil {
		t.Fatalf("unexpected lock error: %v", err)
	}
	unlock()
}
