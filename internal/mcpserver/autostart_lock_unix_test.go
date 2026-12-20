//go:build unix

package mcpserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func runBoundedErr(t *testing.T, fn func() error) error {
	t.Helper()
	ch := make(chan error, 1)
	go func() {
		ch <- fn()
	}()
	select {
	case err := <-ch:
		return err
	case <-time.After(1 * time.Second):
		t.Fatal("operation blocked longer than 1s (possible FIFO hang)")
		return nil
	}
}

func TestOpenDaemonAutoStartLog_RejectsSymlinkFIFOAndTightensPermissions(t *testing.T) {
	t.Run("symlink_rejected_target_untouched", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.txt")
		const sentinel = "do-not-truncate\n"
		if err := os.WriteFile(target, []byte(sentinel), 0o644); err != nil {
			t.Fatal(err)
		}
		logPath := filepath.Join(dir, "daemon.sock.autostart.log")
		if err := os.Symlink(target, logPath); err != nil {
			t.Fatal(err)
		}
		f, err := openDaemonAutoStartLog(logPath)
		if f != nil {
			_ = f.Close()
		}
		if err == nil || !strings.Contains(err.Error(), logPath) {
			t.Fatalf("expected symlink error mentioning %q, got: %v", logPath, err)
		}
		got, readErr := os.ReadFile(target)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(got) != sentinel {
			t.Fatalf("symlink target was modified: got %q, want %q", string(got), sentinel)
		}
	})

	t.Run("hard_linked_file_rejected_untouched", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.txt")
		const sentinel = "do-not-clobber\n"
		if err := os.WriteFile(target, []byte(sentinel), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o644); err != nil {
			t.Fatal(err)
		}
		logPath := filepath.Join(dir, "daemon.sock.autostart.log")
		if err := os.Link(target, logPath); err != nil {
			t.Fatal(err)
		}
		f, err := openDaemonAutoStartLog(logPath)
		if f != nil {
			_ = f.Close()
		}
		if err == nil || !strings.Contains(err.Error(), logPath) || !strings.Contains(err.Error(), "hard links") {
			t.Fatalf("expected hard-link error mentioning %q, got: %v", logPath, err)
		}
		got, readErr := os.ReadFile(target)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(got) != sentinel {
			t.Fatalf("hard-linked target was modified: got %q, want %q", string(got), sentinel)
		}
		info, statErr := os.Stat(target)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("hard-linked target mode changed: got %04o, want 0644", info.Mode().Perm())
		}
	})

	t.Run("regular_file_0644_tightened_to_0600_and_truncated", func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "daemon.sock.autostart.log")
		if err := os.WriteFile(logPath, []byte("old log contents\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(logPath, 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := openDaemonAutoStartLog(logPath)
		if err != nil {
			t.Fatalf("openDaemonAutoStartLog: %v", err)
		}
		_ = f.Close()
		info, err := os.Stat(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("expected mode 0600, got %04o", info.Mode().Perm())
		}
		if info.Size() != 0 {
			t.Fatalf("expected truncated log (0 bytes), got %d", info.Size())
		}
	})

	t.Run("fifo_rejected_without_blocking", func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "daemon.sock.autostart.log")
		if err := syscall.Mkfifo(logPath, 0o600); err != nil {
			t.Fatal(err)
		}
		err := runBoundedErr(t, func() error {
			f, openErr := openDaemonAutoStartLog(logPath)
			if f != nil {
				_ = f.Close()
			}
			return openErr
		})
		if err == nil || !strings.Contains(err.Error(), logPath) {
			t.Fatalf("expected FIFO error mentioning %q, got: %v", logPath, err)
		}
	})
}

func TestAutoStartLock_RejectsFIFOAndSymlinkWithoutBlocking(t *testing.T) {
	t.Run("fifo", func(t *testing.T) {
		dir := t.TempDir()
		lockPath := filepath.Join(dir, "daemon.sock.autostart.lock")
		if err := syscall.Mkfifo(lockPath, 0o600); err != nil {
			t.Fatal(err)
		}
		readErr := runBoundedErr(t, func() error {
			_, _, err := withAutoStartReadLock(lockPath, func() bool { return true })
			return err
		})
		if readErr == nil || !strings.Contains(readErr.Error(), lockPath) {
			t.Fatalf("expected read-lock FIFO error mentioning %q, got: %v", lockPath, readErr)
		}
		acqErr := runBoundedErr(t, func() error {
			f, _, err := acquireDaemonAutoStartLock(
				context.Background(),
				lockPath,
				filepath.Join(dir, "daemon.sock"),
				filepath.Join(dir, "daemon.sock.autostart.log"),
				time.Now().Add(time.Second),
			)
			if f != nil {
				releaseDaemonAutoStartLock(f)
			}
			return err
		})
		if acqErr == nil || !strings.Contains(acqErr.Error(), lockPath) {
			t.Fatalf("expected acquire-lock FIFO error mentioning %q, got: %v", lockPath, acqErr)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.lock")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(dir, "daemon.sock.autostart.lock")
		if err := os.Symlink(target, lockPath); err != nil {
			t.Fatal(err)
		}
		_, _, readErr := withAutoStartReadLock(lockPath, func() bool { return true })
		if readErr == nil || !strings.Contains(readErr.Error(), lockPath) {
			t.Fatalf("expected read-lock symlink error mentioning %q, got: %v", lockPath, readErr)
		}
		f, _, acqErr := acquireDaemonAutoStartLock(
			context.Background(),
			lockPath,
			filepath.Join(dir, "daemon.sock"),
			filepath.Join(dir, "daemon.sock.autostart.log"),
			time.Now().Add(time.Second),
		)
		if f != nil {
			releaseDaemonAutoStartLock(f)
		}
		if acqErr == nil || !strings.Contains(acqErr.Error(), lockPath) {
			t.Fatalf("expected acquire-lock symlink error mentioning %q, got: %v", lockPath, acqErr)
		}
	})
}

func TestAcquireDaemonAutoStartLock_UnsupportedFlockFailsClosedConcurrently(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "daemon.sock.autostart.lock")
	sockPath := filepath.Join(dir, "daemon.sock")
	logPath := filepath.Join(dir, "daemon.sock.autostart.log")
	const existing = "existing-log-must-not-be-truncated\n"
	if err := os.WriteFile(logPath, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	const callers = 2
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, alreadyReady, err := acquireDaemonAutoStartLockWithHooks(
				context.Background(),
				lockPath,
				sockPath,
				logPath,
				time.Now().Add(time.Second),
				func(_, _ string) (daemonReadinessProbe, error) {
					return daemonProbeNotReady, nil
				},
				func(_ *os.File) (bool, bool, error) {
					return false, false, syscall.EOPNOTSUPP
				},
			)
			if f != nil {
				releaseDaemonAutoStartLock(f)
			}
			if alreadyReady {
				t.Errorf("expected alreadyReady=false on unsupported flock")
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err == nil {
			t.Fatal("expected error when flock is unsupported, got nil")
		}
		if !errors.Is(err, syscall.EOPNOTSUPP) {
			t.Fatalf("expected EOPNOTSUPP error, got: %v", err)
		}
		if !strings.Contains(err.Error(), lockPath) {
			t.Fatalf("expected error to mention lock path %q, got: %v", lockPath, err)
		}
	}
	gotLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotLog) != existing {
		t.Fatalf("expected startup log untouched when flock is unsupported, got: %q", string(gotLog))
	}
}

func TestEnsureDaemonSocket_CanceledDuringReadinessRecheckSkipsSpawnAndTruncate(t *testing.T) {
	dir, err := os.MkdirTemp("", "tmcp442-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "daemon.sock")
	logPath := daemonAutoStartLogPath(sockPath)
	const existing = "keep-untouched\n"
	if err := os.WriteFile(logPath, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(dir, "spawned.txt")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Use a harmless non-existent exe check? Better: point to /bin/sh creating sentinel if invoked.
	err = ensureDaemonSocketWithHooks(
		ctx,
		sockPath,
		"/bin/sh",
		[]string{"-c", "echo spawned > " + sentinel},
		2*time.Second,
		func(string) bool {
			cancel()
			return false
		},
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	if strings.Contains(err.Error(), "keep-untouched") {
		t.Fatalf("expected pre-launch cancellation not to read stale log, got: %v", err)
	}
	if _, statErr := os.Stat(sentinel); !os.IsNotExist(statErr) {
		t.Fatalf("expected daemon not to be spawned after cancel during readiness recheck, stat err=%v", statErr)
	}
	gotLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotLog) != existing {
		t.Fatalf("expected startup log not to be truncated, got: %q", string(gotLog))
	}
}

func TestEnsureDaemonSocket_LogPathnameSwappedDuringStartupReadsRetainedFD(t *testing.T) {
	t.Run("replaced_with_fifo", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "tmcp442-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })

		sockPath := filepath.Join(dir, "daemon.sock")
		logPath := daemonAutoStartLogPath(sockPath)
		script := "echo real-child-diagnostic >&2; rm -f '" + logPath + "'; mkfifo '" + logPath + "'; exit 6"

		err = runBoundedErr(t, func() error {
			return ensureDaemonSocketWithTimeout(
				context.Background(),
				sockPath,
				"/bin/sh",
				[]string{"-c", script},
				2*time.Second,
			)
		})
		if err == nil {
			t.Fatal("expected child exit error, got nil")
		}
		msg := err.Error()
		for _, want := range []string{"exit status 6", "real-child-diagnostic"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("expected error to contain %q, got: %s", want, msg)
			}
		}
	})

	t.Run("replaced_with_decoy_file", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "tmcp442-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })

		sockPath := filepath.Join(dir, "daemon.sock")
		logPath := daemonAutoStartLogPath(sockPath)
		script := "echo real-child-diagnostic >&2; rm -f '" + logPath + "'; echo decoy-from-swapped-file > '" + logPath + "'; exit 6"

		err = ensureDaemonSocketWithTimeout(
			context.Background(),
			sockPath,
			"/bin/sh",
			[]string{"-c", script},
			2*time.Second,
		)
		if err == nil {
			t.Fatal("expected child exit error, got nil")
		}
		msg := err.Error()
		if !strings.Contains(msg, "real-child-diagnostic") {
			t.Fatalf("expected error to contain original fd diagnostic, got: %s", msg)
		}
		if strings.Contains(msg, "decoy-from-swapped-file") {
			t.Fatalf("expected error not to contain decoy file contents, got: %s", msg)
		}
	})
}

func TestDaemonAutoStartBasePath_HashesBasenameOnly(t *testing.T) {
	p1 := daemonAutoStartBasePath("/data/run/daemon.sock")
	p2 := daemonAutoStartBasePath("/mnt/run/daemon.sock")
	if filepath.Base(p1) != filepath.Base(p2) || filepath.Base(p1) != ".daemon.sock" {
		t.Fatalf("expected identical unhashed sibling basenames across bind-mount aliases: %q vs %q", filepath.Base(p1), filepath.Base(p2))
	}
	if filepath.Dir(p1) != "/data/run" || filepath.Dir(p2) != "/mnt/run" {
		t.Fatalf("expected sibling paths in each socket's canonical dir: %q, %q", p1, p2)
	}
	if daemonAutoStartLockPath("/data/run/daemon.sock") == daemonAutoStartLockPath("/data/run/daemon.alt") {
		t.Fatal("expected distinct lock paths for different socket basenames")
	}
	if filepath.Base(daemonAutoStartLockPath("/data/run/daemon.alpha")) == filepath.Base(daemonAutoStartLockPath("/data/run/daemon.beta")) {
		t.Fatal("expected distinct lock basenames for sockets sharing a stem")
	}

	// Long basenames (>239 bytes) fall back to a case-folded hash within NAME_MAX=255.
	longLower := "/data/run/" + strings.Repeat("a", 245) + ".sock"
	longUpper := "/data/run/" + strings.Repeat("A", 245) + ".sock"
	lockLower := daemonAutoStartLockPath(longLower)
	lockUpper := daemonAutoStartLockPath(longUpper)
	if lockLower != lockUpper {
		t.Fatalf("expected case-folded hash match for long basenames: %q vs %q", lockLower, lockUpper)
	}
	if len(filepath.Base(lockLower)) > 255 {
		t.Fatalf("expected lock basename <= 255 bytes, got %d", len(filepath.Base(lockLower)))
	}

	// On case-insensitive filesystems (e.g. default macOS APFS), daemon.sock and
	// DAEMON.sock must resolve to the exact same lock and log inode.
	dir := t.TempDir()
	probe := filepath.Join(dir, "caseprobe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "CASEPROBE")); err != nil {
		return // case-sensitive filesystem
	}
	lowerLock := daemonAutoStartLockPath(filepath.Join(dir, "daemon.sock"))
	upperLock := daemonAutoStartLockPath(filepath.Join(dir, "DAEMON.sock"))
	if err := os.WriteFile(lowerLock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fi1, err := os.Stat(lowerLock)
	if err != nil {
		t.Fatal(err)
	}
	fi2, err := os.Stat(upperLock)
	if err != nil {
		t.Fatalf("expected case-insensitive lock alias to exist: %v", err)
	}
	if !os.SameFile(fi1, fi2) {
		t.Fatalf("expected daemon.sock and DAEMON.sock locks to share inode (%q vs %q)", lowerLock, upperLock)
	}
}

func TestWaitNoAutoStartSocket_TransientBusyThenReady(t *testing.T) {
	t.Run("transient_busy_then_ready", func(t *testing.T) {
		calls := 0
		err := waitNoAutoStartSocket(
			context.Background(),
			"/tmp/daemon.sock",
			"/tmp/.daemon.sock.autostart.lock",
			500*time.Millisecond,
			func(_, _ string) (daemonReadinessProbe, error) {
				calls++
				if calls < 3 {
					return daemonProbeBusy, nil
				}
				return daemonProbeReady, nil
			},
		)
		if err != nil {
			t.Fatalf("expected nil after transient busy probes, got: %v", err)
		}
		if calls != 3 {
			t.Fatalf("expected 3 probe calls, got %d", calls)
		}
	})

	t.Run("not_ready_returns_immediately", func(t *testing.T) {
		calls := 0
		err := waitNoAutoStartSocket(
			context.Background(),
			"/tmp/daemon.sock",
			"/tmp/.daemon.sock.autostart.lock",
			500*time.Millisecond,
			func(_, _ string) (daemonReadinessProbe, error) {
				calls++
				return daemonProbeNotReady, nil
			},
		)
		if err == nil || !strings.Contains(err.Error(), "not listening") {
			t.Fatalf("expected not listening error, got: %v", err)
		}
		if calls != 1 {
			t.Fatalf("expected 1 probe call, got %d", calls)
		}
	})

	t.Run("persistent_busy_times_out_with_not_listening", func(t *testing.T) {
		err := waitNoAutoStartSocket(
			context.Background(),
			"/tmp/daemon.sock",
			"/tmp/.daemon.sock.autostart.lock",
			60*time.Millisecond,
			func(_, _ string) (daemonReadinessProbe, error) {
				return daemonProbeBusy, nil
			},
		)
		if err == nil || !strings.Contains(err.Error(), "not listening") {
			t.Fatalf("expected not listening error after busy timeout, got: %v", err)
		}
	})

	t.Run("canceled_while_busy", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		err := waitNoAutoStartSocket(
			ctx,
			"/tmp/daemon.sock",
			"/tmp/.daemon.sock.autostart.lock",
			500*time.Millisecond,
			func(_, _ string) (daemonReadinessProbe, error) {
				cancel()
				return daemonProbeBusy, nil
			},
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	})
}
