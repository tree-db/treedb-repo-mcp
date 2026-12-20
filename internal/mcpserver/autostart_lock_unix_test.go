//go:build unix

package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestWithAutoStartReadLock_RevalidatesLockCreatedDuringProbe(t *testing.T) {
	t.Run("created_and_locked_exclusively", func(t *testing.T) {
		lockPath := filepath.Join(t.TempDir(), "daemon.sock.autostart.lock")
		var held *os.File
		defer func() {
			if held != nil {
				_ = syscall.Flock(int(held.Fd()), syscall.LOCK_UN)
				_ = held.Close()
			}
		}()

		calls := 0
		acq, ok, err := withAutoStartReadLock(lockPath, func() bool {
			calls++
			if calls == 1 {
				f, openErr := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
				if openErr != nil {
					t.Fatalf("create lock: %v", openErr)
				}
				if flockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); flockErr != nil {
					_ = f.Close()
					t.Fatalf("flock exclusive: %v", flockErr)
				}
				held = f
			}
			return true
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if acq || ok {
			t.Fatalf("expected (false, false) when lock was created and locked during probe, got (%v, %v)", acq, ok)
		}
		if calls != 1 {
			t.Fatalf("expected 1 probe call, got %d", calls)
		}
	})

	t.Run("created_and_unlocked", func(t *testing.T) {
		lockPath := filepath.Join(t.TempDir(), "daemon.sock.autostart.lock")
		calls := 0
		acq, ok, err := withAutoStartReadLock(lockPath, func() bool {
			calls++
			if calls == 1 {
				if writeErr := os.WriteFile(lockPath, nil, 0o600); writeErr != nil {
					t.Fatalf("create lock: %v", writeErr)
				}
			}
			return true
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !acq || !ok {
			t.Fatalf("expected (true, true) when lock was created but unlocked, got (%v, %v)", acq, ok)
		}
		if calls != 2 {
			t.Fatalf("expected revalidation probe under LOCK_SH (2 calls), got %d", calls)
		}
	})

	t.Run("stays_missing", func(t *testing.T) {
		lockPath := filepath.Join(t.TempDir(), "daemon.sock.autostart.lock")
		calls := 0
		acq, ok, err := withAutoStartReadLock(lockPath, func() bool {
			calls++
			return true
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !acq || !ok || calls != 1 {
			t.Fatalf("got acq=%v ok=%v calls=%d, want true, true, 1", acq, ok, calls)
		}
	})
}

func TestAcquireDaemonAutoStartLock_BusyProbeSkipsExclusiveLockOnReady(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "daemon.sock.autostart.lock")
	sockPath := filepath.Join(dir, "daemon.sock")
	logPath := filepath.Join(dir, "daemon.sock.autostart.log")

	held, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = held.Close()
		t.Fatal(err)
	}
	defer func() {
		if held != nil {
			_ = syscall.Flock(int(held.Fd()), syscall.LOCK_UN)
			_ = held.Close()
		}
	}()

	probeCalls := 0
	probeFn := func(_, _ string) (daemonReadinessProbe, error) {
		probeCalls++
		if probeCalls == 1 {
			// Simulate the exact race where the booting daemon releases LOCK_EX
			// immediately after our shared-lock probe returned busy.
			_ = syscall.Flock(int(held.Fd()), syscall.LOCK_UN)
			_ = held.Close()
			held = nil
			return daemonProbeBusy, nil
		}
		// Before returning ready, verify no waiter took LOCK_EX in between.
		acq, _, readErr := withAutoStartReadLock(lockPath, func() bool { return true })
		if readErr != nil || !acq {
			t.Errorf("expected LOCK_SH to stay unblocked after daemon unlocked (acq=%v err=%v)", acq, readErr)
		}
		return daemonProbeReady, nil
	}

	lockFile, alreadyReady, err := acquireDaemonAutoStartLockWithProbe(
		context.Background(),
		lockPath,
		sockPath,
		logPath,
		time.Now().Add(2*time.Second),
		probeFn,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if lockFile != nil {
		_ = lockFile.Close()
		t.Fatalf("expected waiter not to acquire LOCK_EX after busy probe")
	}
	if !alreadyReady {
		t.Fatalf("expected alreadyReady=true")
	}
	if probeCalls != 2 {
		t.Fatalf("expected 2 probe calls (busy then ready), got %d", probeCalls)
	}

	// Cold start: unlocked non-ready probe acquires LOCK_EX immediately on first attempt.
	coldLockPath := filepath.Join(dir, "cold.sock.autostart.lock")
	coldCalls := 0
	coldFile, coldReady, err := acquireDaemonAutoStartLockWithProbe(
		context.Background(),
		coldLockPath,
		filepath.Join(dir, "cold.sock"),
		filepath.Join(dir, "cold.sock.autostart.log"),
		time.Now().Add(2*time.Second),
		func(_, _ string) (daemonReadinessProbe, error) {
			coldCalls++
			return daemonProbeNotReady, nil
		},
	)
	if err != nil {
		t.Fatalf("cold start unexpected error: %v", err)
	}
	if coldReady || coldFile == nil {
		t.Fatalf("expected cold start to acquire LOCK_EX, got lockFile=%v alreadyReady=%v", coldFile, coldReady)
	}
	if coldCalls != 1 {
		t.Fatalf("expected 1 probe call on cold start, got %d", coldCalls)
	}
	releaseDaemonAutoStartLock(coldFile)
}
