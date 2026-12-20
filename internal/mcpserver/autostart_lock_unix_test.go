//go:build unix

package mcpserver

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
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
		ok, err := withAutoStartReadLock(lockPath, func() bool {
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
		if ok {
			t.Fatalf("expected false when lock was created and locked during probe")
		}
		if calls != 1 {
			t.Fatalf("expected 1 probe call, got %d", calls)
		}
	})

	t.Run("created_and_unlocked", func(t *testing.T) {
		lockPath := filepath.Join(t.TempDir(), "daemon.sock.autostart.lock")
		calls := 0
		ok, err := withAutoStartReadLock(lockPath, func() bool {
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
		if !ok {
			t.Fatalf("expected true when lock was created but unlocked")
		}
		if calls != 2 {
			t.Fatalf("expected revalidation probe under LOCK_SH (2 calls), got %d", calls)
		}
	})

	t.Run("stays_missing", func(t *testing.T) {
		lockPath := filepath.Join(t.TempDir(), "daemon.sock.autostart.lock")
		calls := 0
		ok, err := withAutoStartReadLock(lockPath, func() bool {
			calls++
			return true
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !ok || calls != 1 {
			t.Fatalf("got ok=%v calls=%d, want ok=true calls=1", ok, calls)
		}
	})
}
