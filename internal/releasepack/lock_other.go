//go:build !unix && !windows

package releasepack

import (
	"context"
	"errors"
)

var errUnsupportedCrossProcessLock = errors.New("releasepack: OS-backed cross-process cache locking is unsupported on this platform")

// acquireTargetLock fails closed on platforms without OS-managed advisory file
// locks so shared-cache mutations cannot corrupt active generations or leave
// permanently abandoned lockfiles.
func acquireTargetLock(ctx context.Context, lockPath string) (func(), error) {
	_, _ = ctx, lockPath
	return nil, errUnsupportedCrossProcessLock
}

// PinGeneration fails closed on platforms without OS-managed file locks.
func PinGeneration(genDir string) (func(), error) {
	_ = genDir
	return nil, errUnsupportedCrossProcessLock
}

func isGenerationPinned(genDir string) bool {
	_ = genDir
	return true
}

func acquireDestDBLock(dbDir string) (func(), error) {
	_ = dbDir
	return nil, errUnsupportedCrossProcessLock
}
