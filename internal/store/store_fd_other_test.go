//go:build !linux

package store_test

import "testing"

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

func inspectDBFDs(_ *testing.T, _ string) dbFDCensus {
	return dbFDCensus{Supported: false}
}
