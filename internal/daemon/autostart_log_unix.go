//go:build unix

package daemon

import (
	"os"

	"golang.org/x/sys/unix"
)

func detachStartupLogOutput() {
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer devNull.Close()
	nullFD := int(devNull.Fd())
	_ = unix.Dup2(nullFD, int(os.Stdout.Fd()))
	_ = unix.Dup2(nullFD, int(os.Stderr.Fd()))
}

func setCloseOnExec(fd int) {
	unix.CloseOnExec(fd)
}

func releaseInheritedLockFD(fd int) {
	_ = unix.Flock(fd, unix.LOCK_UN)
	_ = unix.Close(fd)
}
