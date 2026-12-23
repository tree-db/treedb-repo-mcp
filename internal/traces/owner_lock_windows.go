//go:build windows

package traces

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

// tryLockTraceStoreDir acquires a non-blocking exclusive OS LockFileEx lock on
// <dir>/.owner.lock. Callers hold it from before clean-close marker validation
// and backend open through backend close and clean-close marker publication.
func tryLockTraceStoreDir(dir string) (func(), error) {
	lockPath := filepath.Join(dir, ownerLockFile)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("traces: open store lock %q: %w", lockPath, err)
	}
	h := windows.Handle(f.Fd())
	var ol windows.Overlapped
	err = windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, fmt.Errorf("traces: open %q: %w", dir, errTraceStoreLocked)
		}
		return nil, fmt.Errorf("traces: lock store %q: %w", lockPath, err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			var uol windows.Overlapped
			_ = windows.UnlockFileEx(h, 0, 1, 0, &uol)
			_ = f.Close()
		})
	}, nil
}
