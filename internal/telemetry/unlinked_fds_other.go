//go:build !linux

package telemetry

// CountUnlinkedProcFDs returns 0 on non-Linux platforms where /proc/self/fd is
// unavailable.
func CountUnlinkedProcFDs() int {
	return 0
}
