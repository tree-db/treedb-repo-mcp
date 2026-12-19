package store

import (
	"errors"
	"fmt"
	"io"
	"strings"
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

func TestScanReachIDsReadConflict(t *testing.T) {
	conflict := errors.New("concurrent modification detected during ordered root group publish")
	for _, tc := range []struct {
		name            string
		failure         error
		partial         bool
		failures, calls int
	}{
		{"retry before first record", conflict, false, 1, 2},
		{"exhausted", conflict, false, maxNativeReadRetryAttempts, maxNativeReadRetryAttempts},
		{"partial batch", conflict, true, 1, 1},
		{"accepted", graphAcceptedPublicationForTest{conflict}, false, 1, 1},
		{"joined", errors.Join(conflict, io.ErrUnexpectedEOF), false, 1, 1},
		{"ambiguous", collections.ErrCommitAmbiguous, false, 1, 1},
		{"recovery", collections.ErrRecoveryRequired, false, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			ids, err := scanReachIDs(func(after []byte, limit int, visit func(collections.DocumentRecord) (bool, error)) (bool, error) {
				calls++
				if string(after) != "x\x1e" || limit != 4096 {
					t.Fatalf("wrong reach range %q, limit %d", after, limit)
				}
				if calls <= tc.failures {
					if tc.partial {
						_, _ = visit(collections.DocumentRecord{ID: []byte("x\x1fstale")})
					}
					return false, tc.failure
				}
				id := []byte("x\x1fseed")
				if more, err := visit(collections.DocumentRecord{ID: id}); !more || err != nil {
					t.Fatalf("reach ID rejected: %v", err)
				}
				id[0] = 'y'
				if more, err := visit(collections.DocumentRecord{ID: id}); more || err != nil {
					t.Fatalf("scan continued outside reach prefix: %v", err)
				}
				return false, nil
			})
			if calls != tc.calls {
				t.Fatalf("scan calls = %d, want %d, err=%v", calls, tc.calls, err)
			}
			if tc.failures >= tc.calls {
				if !errors.Is(err, tc.failure) || ids != nil {
					t.Fatalf("invalid failed batch: ids=%q err=%v", ids, err)
				}
			} else if err != nil || len(ids) != 1 || string(ids[0]) != "x\x1fseed" {
				t.Fatalf("invalid recovered batch: ids=%q err=%v", ids, err)
			}
		})
	}
}

func TestReachRebuildFailsAtUnreadableMarker(t *testing.T) {
	// An unbound collection rejects both point reads and scans. The marker
	// error must stop the rebuild before it attempts a scan.
	s := &Store{CodeGraphAdj: &collections.Collection{}}
	if _, err := s.RebuildCodeGraphReachIndex(); err == nil || !strings.Contains(err.Error(), "check native reach readiness marker") {
		t.Fatalf("rebuild error = %v, want marker read failure", err)
	}
}
