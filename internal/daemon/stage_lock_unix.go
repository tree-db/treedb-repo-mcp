//go:build unix

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

const stageDirLockSupported = true

func acquireStageDirLock(dir string) (func(), error) {
	lockPath := filepath.Join(dir, snapshotStageLockFileName)
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}, nil
}

// tryLockExistingStageDirForSweep attempts a non-blocking exclusive flock on an
// existing <dir>/LOCK without creating it. Callers MUST keep release open until
// os.RemoveAll(dir) finishes so no concurrent owner can race mid-removal.
func tryLockExistingStageDirForSweep(dir string) (release func(), locked bool, missing bool, err error) {
	lockPath := filepath.Join(dir, snapshotStageLockFileName)
	f, err := os.OpenFile(lockPath, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, true, nil
		}
		return nil, false, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	fdInfo, fdErr := f.Stat()
	pathInfo, pathErr := os.Lstat(lockPath)
	if fdErr != nil || pathErr != nil || !fdInfo.Mode().IsRegular() || !pathInfo.Mode().IsRegular() || !os.SameFile(fdInfo, pathInfo) {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		if fdErr != nil {
			return nil, false, false, fdErr
		}
		if pathErr != nil {
			if errors.Is(pathErr, os.ErrNotExist) {
				return nil, false, true, nil
			}
			return nil, false, false, pathErr
		}
		return nil, false, false, errors.New("stage lock file changed during open")
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}, true, false, nil
}
