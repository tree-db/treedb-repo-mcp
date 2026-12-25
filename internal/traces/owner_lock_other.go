//go:build !unix && !windows

package traces

import "errors"

var errUnsupportedTraceStoreLock = errors.New("traces: OS-backed cross-process store locking is unsupported on this platform")

// tryLockTraceStoreDir fails closed on platforms without OS-managed advisory
// file locks so competing processes cannot open the same store without
// exclusive directory ownership serialization.
func tryLockTraceStoreDir(_ string) (func(), error) {
	return nil, errUnsupportedTraceStoreLock
}
