//go:build unix

package mcpserver

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
)

func attachAutoStartLockFD(cmd *exec.Cmd, f *os.File) bool {
	if cmd == nil || f == nil {
		return false
	}
	fd := 3 + len(cmd.ExtraFiles)
	cmd.ExtraFiles = append(cmd.ExtraFiles, f)
	cmd.Env = append(cmd.Env, daemon.AutoStartLockFDEnv+"="+strconv.Itoa(fd))
	return true
}

func tryFlockExclusive(f *os.File) (acquired bool, retryable bool, err error) {
	if f == nil {
		return false, false, nil
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return true, false, nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return false, true, err
	}
	return false, false, err
}

func unlockFlock(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

func tryFlockShared(f *os.File) (acquired bool, retryable bool, err error) {
	if f == nil {
		return false, false, nil
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err == nil {
		return true, false, nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return false, true, err
	}
	return false, false, err
}

func isFlockUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS)
}

// withAutoStartReadLock invokes fn while holding a non-blocking shared flock
// on lockPath so concurrent readiness probes never contend with each other,
// while any exclusive startup LOCK_EX blocks readiness probes and returns
// (false, false, nil). Missing lock files and filesystems that explicitly do
// not support flock invoke fn directly and report acquired=true so legacy or
// externally started daemons remain dialable.
func withAutoStartReadLock(lockPath string, fn func() bool) (acquired bool, ok bool, err error) {
	f, err := os.OpenFile(lockPath, os.O_RDONLY, 0)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return false, false, fmt.Errorf("open daemon auto-start lock %s: %w", lockPath, err)
		}
		if !fn() {
			return true, false, nil
		}
		// Revalidate if a concurrent starter created the lock file between the
		// initial ENOENT open and the socket probe.
		if _, statErr := os.Stat(lockPath); statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return true, true, nil
			}
			return false, false, fmt.Errorf("stat daemon auto-start lock %s: %w", lockPath, statErr)
		}
		f, err = os.OpenFile(lockPath, os.O_RDONLY, 0)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return true, true, nil
			}
			return false, false, fmt.Errorf("open daemon auto-start lock %s: %w", lockPath, err)
		}
	}
	defer f.Close()
	got, retryable, flockErr := tryFlockShared(f)
	if got {
		defer unlockFlock(f)
		return true, fn(), nil
	}
	if retryable {
		return false, false, nil
	}
	if isFlockUnsupported(flockErr) {
		return true, fn(), nil
	}
	return false, false, fmt.Errorf("lock daemon auto-start lock %s: %w", lockPath, flockErr)
}
