//go:build unix

package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAdoptAutoStartLockFD_SetsCloseOnExec(t *testing.T) {
	p := filepath.Join(t.TempDir(), "daemon.lock")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fd := int(f.Fd())
	if fd < 3 {
		t.Fatalf("expected fd >= 3, got %d", fd)
	}

	// Clear FD_CLOEXEC to simulate an fd inherited via cmd.ExtraFiles.
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
		t.Fatalf("clear FD_CLOEXEC: %v", err)
	}
	t.Setenv(AutoStartLockFDEnv, strconv.Itoa(fd))
	t.Cleanup(func() {
		autoStartLockMu.Lock()
		adoptedLockFD = -1
		autoStartLockMu.Unlock()
	})

	AdoptAutoStartLockFD()

	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		t.Fatalf("fd should remain open after AdoptAutoStartLockFD: %v", err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("expected FD_CLOEXEC to be set on adopted fd %d (flags=%#x)", fd, flags)
	}
}
