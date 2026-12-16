//go:build linux

package telemetry

// ReadProcessResourceLimits inspects Linux /proc to report current process VMA
// mapping pressure and open file descriptor pressure.
func ReadProcessResourceLimits() ProcessResourceHealth {
	return readProcResourceLimits(
		"/proc/self/maps",
		"/proc/sys/vm/max_map_count",
		"/proc/self/fd",
		"/proc/self/limits",
		true,
	)
}
