//go:build unix

package mcpserver

import (
	"errors"
	"os"
	"syscall"
)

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
