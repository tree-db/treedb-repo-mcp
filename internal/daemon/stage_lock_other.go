//go:build !unix

package daemon

import "errors"

const (
	stageDirLockSupported   = false
	stagingRootLockFileName = ".treedb-s3-staging.root.lock"
	stageOwnerMarker        = "treedb-repo-mcp-s3-stage-v1\n"
)

var errStageDirLockUnsupported = errors.New("stage directory flock is unsupported on this platform")

func acquireStagingRootLock(string, bool) (func(), bool, error) {
	return func() {}, true, nil
}

func acquireStageDirLock(string) (func(), error) {
	return func() {}, nil
}

func tryLockExistingStageDirForSweep(string) (func(), bool, error) {
	return nil, false, errStageDirLockUnsupported
}
