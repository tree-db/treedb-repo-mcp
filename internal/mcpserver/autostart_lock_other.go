//go:build !unix

package mcpserver

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
)

var errFlockUnsupported = errors.New("flock not supported on this platform")

func openAutoStartLogFile(logPath string) (*os.File, error) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon auto-start log %s: %w", logPath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat daemon auto-start log %s: %w", logPath, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("open daemon auto-start log %s: not a regular file", logPath)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("chmod daemon auto-start log %s: %w", logPath, err)
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("truncate daemon auto-start log %s: %w", logPath, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("seek daemon auto-start log %s: %w", logPath, err)
	}
	return f, nil
}

func openAutoStartLockFile(lockPath string, create bool) (*os.File, error) {
	flag := os.O_RDONLY
	perm := os.FileMode(0)
	if create {
		flag = os.O_CREATE | os.O_RDWR
		perm = 0o600
	}
	f, err := os.OpenFile(lockPath, flag, perm)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("not a regular file")
	}
	return f, nil
}

func attachAutoStartLockFD(_ *exec.Cmd, _ *os.File) bool {
	return false
}

func tryFlockExclusive(_ *os.File) (acquired bool, retryable bool, err error) {
	return false, false, errFlockUnsupported
}

func unlockFlock(_ *os.File) {}

func withAutoStartReadLock(_ string, _ func() bool) (bool, bool, error) {
	return false, false, errFlockUnsupported
}
