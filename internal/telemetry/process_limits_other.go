//go:build !linux

package telemetry

// ReadProcessResourceLimits returns an unsupported ProcessResourceHealth on
// non-Linux platforms where /proc/self/maps and /proc/self/limits are unavailable.
func ReadProcessResourceLimits() ProcessResourceHealth {
	return ProcessResourceHealth{Supported: false}
}
