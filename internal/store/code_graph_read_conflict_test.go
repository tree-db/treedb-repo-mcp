package store

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"
)

type graphAcceptedPublicationForTest struct{ error }

func (x graphAcceptedPublicationForTest) Unwrap() error                 { return x.error }
func (graphAcceptedPublicationForTest) CommitPublicationAccepted() bool { return true }

func TestNativeGraphReadConflict(t *testing.T) {
	// db.finalizeCommitLocked may either wrap a private sentinel or format
	// "durable-root candidate base changed: base=X current=Y" directly.
	stale := fmt.Errorf("%w: base=47 current=48", errors.New("durable-root candidate base changed"))
	staleDirect := errors.New("durable-root candidate base changed: base=70 current=71")
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"stale root", stale, true},
		{"wrapped stale root", fmt.Errorf("open read cut: %w", stale), true},
		{"direct stale root", staleDirect, true},
		{"wrapped direct stale root", fmt.Errorf("scan native code graph reverse edges: %w", staleDirect), true},
		{"ordered group", errors.New("concurrent modification detected during ordered root group publish"), true},
		{"typed conflict", backenddb.ErrConcurrentModification, true},
		{"wrapped collection conflict", fmt.Errorf("scan: %w", collections.ErrConcurrentMutation), true},
		{"accepted stale flush", graphAcceptedPublicationForTest{stale}, false},
		{"accepted direct stale flush", graphAcceptedPublicationForTest{staleDirect}, false},
		{"ambiguous", errors.Join(collections.ErrCommitAmbiguous, stale), false},
		{"media failure", errors.Join(stale, io.ErrUnexpectedEOF), false},
		{"unrelated", errors.New("metadata read failed"), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientNativeScanErr(tc.err); got != tc.want {
				t.Errorf("retry = %v, want %v", got, tc.want)
			}
		})
	}
}
