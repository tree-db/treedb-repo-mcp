//go:build unix

package traces

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// tryLockTraceStoreDir acquires a non-blocking exclusive OS advisory lock on
// <dir>/.owner.lock. Callers hold it from before clean-close marker validation
// and backend open through backend close and clean-close marker publication.
func tryLockTraceStoreDir(dir string) (func(), error) {
	lockPath := filepath.Join(dir, ownerLockFile)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("traces: open store lock %q: %w", lockPath, err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("traces: open %q: %w", dir, errTraceStoreLocked)
		}
		return nil, fmt.Errorf("traces: lock store %q: %w", lockPath, err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}, nil
}
