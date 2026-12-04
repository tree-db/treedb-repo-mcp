//go:build !facts_sqlite

package facts

import (
	"context"
	"errors"
)

// ErrSQLiteBuildTagRequired is returned when binary .db/.sqlite ingestion is
// attempted in the default pure-Go zero-dep build.
var ErrSQLiteBuildTagRequired = errors.New("binary SQLite .db/.sqlite facts ingestion requires building with -tags facts_sqlite; export via .sql/.csv/.jsonl or rebuild with -tags facts_sqlite")

func readSQLite(_ context.Context, _ string, _, _ string, _ func(Row) error) error {
	return ErrSQLiteBuildTagRequired
}
