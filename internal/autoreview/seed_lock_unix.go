//go:build unix

package autoreview

import (
	"errors"
	"os"
	"syscall"
)

// tryLockSeedRecovery acquires a non-blocking exclusive advisory flock on
// lockPath so the kernel automatically releases the lock on process death.
// The lock file is intentionally NOT unlinked on unlock to preserve inode
// identity across concurrent recoverers.
func tryLockSeedRecovery(lockPath string) (unlock func(), acquired bool, err error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, true, nil
}
