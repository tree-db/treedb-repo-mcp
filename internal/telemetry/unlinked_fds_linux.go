//go:build linux

package telemetry

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// CountUnlinkedProcFDs counts open file descriptors in /proc/self/fd that point
// to genuinely unlinked inodes (nlink == 0). Hard-linked temp files that show
// "(deleted)" in readlink but still have nlink > 0 are excluded.
func CountUnlinkedProcFDs() int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range entries {
		fdPath := filepath.Join("/proc/self/fd", entry.Name())
		target, err := os.Readlink(fdPath)
		if err != nil {
			continue
		}
		if !strings.HasSuffix(target, " (deleted)") {
			continue
		}
		if info, statErr := os.Stat(fdPath); statErr == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 0 {
				continue
			}
		}
		count++
	}
	return count
}
