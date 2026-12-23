//go:build !unix && !windows

package traces

import "errors"

var errUnsupportedTraceStoreLock = errors.New("traces: OS-backed cross-process store locking is unsupported on this platform")

// tryLockTraceStoreDir fails closed on platforms without OS-managed advisory
// file locks so clean-close markers cannot be published or consumed without
// store ownership serialization.
func tryLockTraceStoreDir(_ string) (func(), error) {
	return nil, errUnsupportedTraceStoreLock
}
