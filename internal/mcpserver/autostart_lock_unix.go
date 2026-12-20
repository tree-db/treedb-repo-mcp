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

// autoStartLockUnlocked opens a distinct open file description for lockPath
// and reports whether no other OFD currently holds an exclusive flock on it.
// Missing lock files or unsupported filesystems are treated as unlocked so
// externally started or legacy daemons remain dialable immediately.
func autoStartLockUnlocked(lockPath string) bool {
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		return true
	}
	defer f.Close()
	acquired, retryable, _ := tryFlockExclusive(f)
	if acquired {
		unlockFlock(f)
		return true
	}
	return !retryable
}
