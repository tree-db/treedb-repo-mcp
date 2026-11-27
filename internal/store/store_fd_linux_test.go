//go:build linux

package store_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type dbFDCensus struct {
	Supported        bool
	TotalProcFDs     int
	DBOpenFDs        int
	DBOpenVlogFDs    int
	DBDeletedFDs     int
	DBDeletedVlogFDs int
	DeletedPaths     []string
}

func inspectDBFDs(t *testing.T, dbDir string) dbFDCensus {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	cleanDir := filepath.Clean(dbDir)
	if resolved, err := filepath.EvalSymlinks(cleanDir); err == nil {
		cleanDir = filepath.Clean(resolved)
	}
	prefix := cleanDir + string(filepath.Separator)
	vlogSeg := string(filepath.Separator) + "value_vlog"

	census := dbFDCensus{
		Supported:    true,
		TotalProcFDs: len(entries),
	}
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err != nil {
			// Ephemeral FDs (like the ReadDir handle itself) may close mid-scan.
			continue
		}
		isDeleted := strings.HasSuffix(target, " (deleted)")
		cleanTarget := strings.TrimSuffix(target, " (deleted)")
		if cleanTarget == cleanDir || strings.HasPrefix(cleanTarget, prefix) {
			census.DBOpenFDs++
			isVlog := strings.HasSuffix(cleanTarget, vlogSeg) || strings.Contains(cleanTarget, vlogSeg+string(filepath.Separator))
			if isVlog {
				census.DBOpenVlogFDs++
			}
			if isDeleted {
				census.DBDeletedFDs++
				census.DeletedPaths = append(census.DeletedPaths, target)
				if isVlog {
					census.DBDeletedVlogFDs++
				}
			}
		}
	}
	return census
}
