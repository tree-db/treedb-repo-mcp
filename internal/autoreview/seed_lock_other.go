//go:build !unix

package autoreview

import "os"

func tryLockSeedRecovery(lockPath string) (unlock func(), acquired bool, err error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	_ = f.Close()
	return func() {
		_ = os.Remove(lockPath)
	}, true, nil
}
