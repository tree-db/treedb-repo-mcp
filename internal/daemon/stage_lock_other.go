//go:build !unix

package daemon

import "errors"

const stageDirLockSupported = false

var errStageDirLockUnsupported = errors.New("stage directory flock is unsupported on this platform")

func acquireStageDirLock(string) (func(), error) {
	return func() {}, nil
}

func tryLockExistingStageDirForSweep(string) (func(), bool, bool, error) {
	return nil, false, false, errStageDirLockUnsupported
}
