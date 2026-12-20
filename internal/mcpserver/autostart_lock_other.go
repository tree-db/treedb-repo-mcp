//go:build !unix

package mcpserver

import (
	"os"
	"os/exec"
)

func attachAutoStartLockFD(_ *exec.Cmd, _ *os.File) bool {
	return false
}

func tryFlockExclusive(_ *os.File) (acquired bool, retryable bool, err error) {
	return false, false, nil
}

func unlockFlock(_ *os.File) {}

func isFlockUnsupported(_ error) bool {
	return true
}

func withAutoStartReadLock(_ string, fn func() bool) (bool, bool, error) {
	return true, fn(), nil
}
