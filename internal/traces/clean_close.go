package traces

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// A store without a durable log leaves these files when it was closed cleanly, so
// that the next open can keep trace_totals and trace_summaries.
const (
	cleanCloseFile          = ".totals_clean_v1"
	summariesCleanCloseFile = ".summaries_clean_v1"
	ownerLockFile           = ".owner.lock"
)

var errTraceStoreLocked = errors.New("store directory is locked by another owner")

// indexState describes the stored index. Every change of the database changes it,
// also one by a version that does not know these files.
func indexState(dir string) (string, error) {
	info, err := os.Stat(filepath.Join(dir, "db", "index.db"))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d %d\n", info.Size(), info.ModTime().UnixNano()), nil
}

// putCleanClose records that the closed database in dir is complete.
func putCleanClose(dir string) error {
	return putCleanCloseFile(dir, cleanCloseFile)
}

// putCleanCloseFile records that the closed database in dir is complete for the
// collection associated with file.
func putCleanCloseFile(dir, file string) error {
	state, err := indexState(dir)
	if err != nil {
		return err
	}
	f, err := os.Create(filepath.Join(dir, file))
	if err != nil {
		return err
	}
	_, err = f.WriteString(state)
	return errors.Join(err, f.Sync(), f.Close())
}

// takeCleanClose reports whether the database in dir is still as putCleanClose saw
// it. It must be called before the database is opened. The record is removed first,
// because it says nothing about a later crash.
func takeCleanClose(dir string) bool {
	return takeCleanCloseFile(dir, cleanCloseFile)
}

// takeCleanCloseFile reports whether the database in dir is still as
// putCleanCloseFile saw it for file. It must be called before the database is
// opened. The record is removed first, because it says nothing about a later crash.
func takeCleanCloseFile(dir, file string) bool {
	name := filepath.Join(dir, file)
	stored, err := os.ReadFile(name)
	if err != nil || os.Remove(name) != nil {
		return false
	}
	d, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer d.Close()
	if d.Sync() != nil {
		return false
	}
	state, err := indexState(dir)
	return err == nil && state == string(stored)
}
