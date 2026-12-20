//go:build unix

package mcpserver

import (
	"errors"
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

// withAutoStartReadLock invokes fn while holding a non-blocking shared flock
// on lockPath so concurrent readiness probes never contend with each other,
// while any exclusive startup LOCK_EX blocks readiness probes and returns false.
// Missing lock files or unsupported filesystems invoke fn directly so legacy
// or externally started daemons remain dialable immediately.
func withAutoStartReadLock(lockPath string, fn func() bool) bool {
	f, err := os.OpenFile(lockPath, os.O_RDONLY, 0)
	if err != nil {
		return fn()
	}
	defer f.Close()
	acquired, retryable, _ := tryFlockShared(f)
	if acquired {
		defer unlockFlock(f)
		return fn()
	}
	if retryable {
		return false
	}
	return fn()
}
