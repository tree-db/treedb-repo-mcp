package traces

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestTraceStore_OwnerLockBlocksCompetingOpenAndPreservesMarkers(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-nowal")
	baseNs := time.Now().UTC().Add(-10 * time.Minute).UnixNano()

	ts, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore #1: %v", err)
	}
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs, DurationMs: 15, InputTokens: 50},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	ts.StartSummaries()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		t.Fatalf("WaitSummariesReady: %v", err)
	}
	if err := ts.Close(); err != nil {
		t.Fatalf("Close #1: %v", err)
	}

	ts1, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore #2: %v", err)
	}
	defer func() {
		if ts1 != nil {
			_ = ts1.Close()
		}
	}()

	// Seed synthetic clean-close markers while ts1 owns the directory to verify
	// a competing opener fails before touching either marker.
	const sentinel = "sentinel-owner-lock\n"
	for _, file := range []string{cleanCloseFile, summariesCleanCloseFile} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(sentinel), 0o600); err != nil {
			t.Fatalf("write sentinel %s: %v", file, err)
		}
	}

	competing, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err == nil {
		_ = competing.Close()
		t.Fatal("expected competing OpenTraceStore to fail while store is owned")
	}
	if !errors.Is(err, errTraceStoreLocked) {
		t.Fatalf("expected errTraceStoreLocked, got: %v", err)
	}

	for _, file := range []string{cleanCloseFile, summariesCleanCloseFile} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatalf("expected sentinel %s to remain intact, read err=%v", file, err)
		}
		if string(got) != sentinel {
			t.Fatalf("expected sentinel %s=%q, got %q", file, sentinel, string(got))
		}
	}

	// Start summaries on ts1 before closing so Windows (where OpenTraceStore #2
	// rejects the clean marker because directory Sync is unsupported and drops
	// the collection) rebuilds and persists ready state before Close #2.
	ts1.StartSummaries()
	waitCtx1, cancel1 := context.WithTimeout(ctx, 10*time.Second)
	defer cancel1()
	if err := ts1.WaitSummariesReady(waitCtx1); err != nil {
		t.Fatalf("WaitSummariesReady #2: %v", err)
	}

	if err := ts1.Close(); err != nil {
		t.Fatalf("Close #2: %v", err)
	}
	ts1 = nil

	wantState, err := indexState(dir)
	if err != nil {
		t.Fatalf("indexState: %v", err)
	}
	for _, file := range []string{cleanCloseFile, summariesCleanCloseFile} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatalf("expected clean-close marker %s after Close #2, err=%v", file, err)
		}
		if string(got) != wantState {
			t.Fatalf("expected %s=%q, got %q", file, wantState, string(got))
		}
	}

	ts2, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore #3: %v", err)
	}
	defer ts2.Close()
	t.Run("reuses_clean_marker", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("takeCleanCloseFile requires directory Sync, which is unsupported on Windows")
		}
		if !ts2.summaries.keptClean.Load() {
			t.Fatal("expected clean reopen after Close #2 to keep trace_summaries")
		}
	})
}

func TestTraceStore_CloseHoldsOwnerLockThroughMarkerPublication(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-nowal-close-race")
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
	ts.StartSummaries()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		t.Fatalf("WaitSummariesReady: %v", err)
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

	// Backend close has completed, but clean-close markers have not been written yet.
	// The per-directory ownership lock must still reject any competing opener.
	unlock, lockErr := tryLockTraceStoreDir(dir)
	if lockErr == nil {
		unlock()
		close(release)
		t.Fatal("expected ownership lock to remain held after backend close until markers are published")
	}
	if !errors.Is(lockErr, errTraceStoreLocked) {
		close(release)
		t.Fatalf("expected errTraceStoreLocked, got: %v", lockErr)
	}

	competing, openErr := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if openErr == nil {
		_ = competing.Close()
		close(release)
		t.Fatal("expected competing OpenTraceStore to fail while Close is between backend close and marker publication")
	}
	if !errors.Is(openErr, errTraceStoreLocked) {
		close(release)
		t.Fatalf("expected errTraceStoreLocked from competing OpenTraceStore, got: %v", openErr)
	}

	// Markers must not exist yet because Close paused before publishing them.
	for _, file := range []string{cleanCloseFile, summariesCleanCloseFile} {
		if _, err := os.Stat(filepath.Join(dir, file)); !errors.Is(err, os.ErrNotExist) {
			close(release)
			t.Fatalf("expected %s not yet published while Close is paused, stat err=%v", file, err)
		}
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

	wantState, err := indexState(dir)
	if err != nil {
		t.Fatalf("indexState: %v", err)
	}
	for _, file := range []string{cleanCloseFile, summariesCleanCloseFile} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatalf("expected %s after Close returned, err=%v", file, err)
		}
		if string(got) != wantState {
			t.Fatalf("expected %s=%q, got %q", file, wantState, string(got))
		}
	}

	ts2, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore #2: %v", err)
	}
	defer ts2.Close()
	t.Run("reuses_clean_marker", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("takeCleanCloseFile requires directory Sync, which is unsupported on Windows")
		}
		if !ts2.summaries.keptClean.Load() {
			t.Fatal("expected reopen after serialized close to keep trace_summaries")
		}
	})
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
