//go:build windows

package releasepack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

const generationPinFileName = ".pin.lock"

var (
	inProcLocksMu sync.Mutex
	inProcLocks   = make(map[string]chan struct{})

	genPinsMu    sync.Mutex
	genPinCounts = make(map[string]int)
)

func getInProcSem(key string) chan struct{} {
	inProcLocksMu.Lock()
	defer inProcLocksMu.Unlock()
	sem, ok := inProcLocks[key]
	if !ok {
		sem = make(chan struct{}, 1)
		inProcLocks[key] = sem
	}
	return sem
}

func acquireInProcSem(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sem := getInProcSem(key)
	select {
	case sem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-sem
			return nil, err
		}
		var once sync.Once
		return func() {
			once.Do(func() { <-sem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func isWindowsLockContention(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

// acquireTargetLock serializes concurrent fetches and prunes for the same cache
// target across goroutines (context-cancellable semaphore) and processes
// (OS-managed Windows LockFileEx, automatically released by the kernel on exit).
func acquireTargetLock(ctx context.Context, lockPath string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("releasepack: create lock dir: %w", err)
	}
	releaseSem, err := acquireInProcSem(ctx, filepath.Clean(lockPath))
	if err != nil {
		return nil, err
	}

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		releaseSem()
		return nil, fmt.Errorf("releasepack: open lockfile %q: %w", lockPath, err)
	}

	h := windows.Handle(f.Fd())
	backoff := 5 * time.Millisecond
	for {
		var ol windows.Overlapped
		err = windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
		if err == nil {
			break
		}
		if !isWindowsLockContention(err) {
			_ = f.Close()
			releaseSem()
			return nil, fmt.Errorf("releasepack: lock %q: %w", lockPath, err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			releaseSem()
			return nil, ctx.Err()
		case <-time.After(backoff):
			if backoff < 50*time.Millisecond {
				backoff *= 2
			}
		}
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			var ol windows.Overlapped
			_ = windows.UnlockFileEx(h, 0, 1, 0, &ol)
			_ = f.Close()
			releaseSem()
		})
	}, nil
}

// PinGeneration acquires an in-process refcount and a shared OS-managed Windows
// LockFileEx lease on <genDir>/.pin.lock so concurrent prunes skip the active
// generation until closed (and the kernel automatically releases the lock on crash).
func PinGeneration(genDir string) (func(), error) {
	clean := filepath.Clean(genDir)
	pinPath := filepath.Join(clean, generationPinFileName)
	f, err := os.OpenFile(pinPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("releasepack: open generation pin %q: %w", pinPath, err)
	}
	h := windows.Handle(f.Fd())
	var ol windows.Overlapped
	// Flags == 0 requests a blocking shared lock in LockFileEx.
	if err := windows.LockFileEx(h, 0, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("releasepack: lock generation pin %q: %w", pinPath, err)
	}

	genPinsMu.Lock()
	genPinCounts[clean]++
	genPinsMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			genPinsMu.Lock()
			if genPinCounts[clean] <= 1 {
				delete(genPinCounts, clean)
			} else {
				genPinCounts[clean]--
			}
			genPinsMu.Unlock()
			var uol windows.Overlapped
			_ = windows.UnlockFileEx(h, 0, 1, 0, &uol)
			_ = f.Close()
		})
	}, nil
}

func isGenerationPinned(genDir string) bool {
	clean := filepath.Clean(genDir)
	genPinsMu.Lock()
	inProc := genPinCounts[clean]
	genPinsMu.Unlock()
	if inProc > 0 {
		return true
	}

	pinPath := filepath.Join(clean, generationPinFileName)
	f, err := os.OpenFile(pinPath, os.O_RDWR, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return false
		}
		return true
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	var ol windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol); err != nil {
		return true
	}
	var uol windows.Overlapped
	_ = windows.UnlockFileEx(h, 0, 1, 0, &uol)
	return false
}

// acquireDestDBLock probes TreeDB's LOCK (and INIT.LOCK when present) with a
// non-blocking exclusive LockFileEx so FetchIntoDir rejects installing over an
// open database. Handles are closed before returning because Windows rejects
// renaming a directory with any open handle (which itself guards against a
// writer opening the directory during rename).
func acquireDestDBLock(dbDir string) (func(), error) {
	fi, err := os.Stat(dbDir)
	if err != nil {
		if os.IsNotExist(err) {
			return func() {}, nil
		}
		return nil, fmt.Errorf("releasepack: stat destination db %q: %w", dbDir, err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("releasepack: destination db path %q is not a directory", dbDir)
	}

	probe := func(path string) error {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			if isWindowsLockContention(err) {
				return fmt.Errorf("releasepack: destination database %q is currently open/locked", dbDir)
			}
			return fmt.Errorf("releasepack: open destination db lock %q: %w", path, err)
		}
		defer f.Close()
		h := windows.Handle(f.Fd())
		var ol windows.Overlapped
		if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol); err != nil {
			if isWindowsLockContention(err) {
				return fmt.Errorf("releasepack: destination database %q is currently open/locked", dbDir)
			}
			return fmt.Errorf("releasepack: lock destination db %q: %w", path, err)
		}
		var uol windows.Overlapped
		_ = windows.UnlockFileEx(h, 0, 1, 0, &uol)
		return nil
	}

	if err := probe(filepath.Join(dbDir, "LOCK")); err != nil {
		return nil, err
	}
	if err := probe(filepath.Join(dbDir, "INIT.LOCK")); err != nil {
		return nil, err
	}
	return func() {}, nil
}
