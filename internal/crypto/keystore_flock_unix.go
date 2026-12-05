//go:build unix

package crypto

import (
	"fmt"
	"os"
	"syscall"
)

func lockKeyStoreFile(lockPath string) (func(), error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("crypto: open keystore lock %q: %w", lockPath, err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("crypto: flock keystore %q: %w", lockPath, err)
		}
		break
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
