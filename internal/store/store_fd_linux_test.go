//go:build linux

package store_test

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type dbFDCensus struct {
	Supported            bool
	TotalProcFDs         int
	DBOpenFDs            int
	DBOpenVlogFDs        int
	DBOpenLeafVlogFDs    int
	DBDeletedFDs         int
	DBDeletedVlogFDs     int
	DBDeletedLeafVlogFDs int
	DeletedPaths         []string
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
	leafVlogSeg := string(filepath.Separator) + "leaf_vlog"

	census := dbFDCensus{
		Supported:    true,
		TotalProcFDs: len(entries),
	}
	for _, entry := range entries {
		fdPath := filepath.Join("/proc/self/fd", entry.Name())
		target, err := os.Readlink(fdPath)
		if err != nil {
			// Ephemeral FDs (like the ReadDir handle itself) may close mid-scan.
			continue
		}
		isDeleted := strings.HasSuffix(target, " (deleted)")
		if isDeleted {
			// Hard-linked temp files (e.g. leaf_vlog/manifest.stage.tmp.* linked to
			// manifest.durable.*.json and then unlinked from the temp name) appear as
			// "(deleted)" in /proc/self/fd readlink even though the inode is still live
			// (nlink > 0). Only treat nlink == 0 as a genuinely unlinked/deleted inode.
			if info, statErr := os.Stat(fdPath); statErr == nil {
				if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 0 {
					isDeleted = false
				}
			}
		}
		cleanTarget := strings.TrimSuffix(target, " (deleted)")
		if cleanTarget == cleanDir || strings.HasPrefix(cleanTarget, prefix) {
			census.DBOpenFDs++
			isVlog := strings.HasSuffix(cleanTarget, vlogSeg) || strings.Contains(cleanTarget, vlogSeg+string(filepath.Separator))
			isLeafVlog := strings.HasSuffix(cleanTarget, leafVlogSeg) || strings.Contains(cleanTarget, leafVlogSeg+string(filepath.Separator))
			if isVlog {
				census.DBOpenVlogFDs++
			}
			if isLeafVlog {
				census.DBOpenLeafVlogFDs++
			}
			if isDeleted {
				census.DBDeletedFDs++
				census.DeletedPaths = append(census.DeletedPaths, target)
				if isVlog {
					census.DBDeletedVlogFDs++
				}
				if isLeafVlog {
					census.DBDeletedLeafVlogFDs++
				}
			}
		}
	}
	return census
}
