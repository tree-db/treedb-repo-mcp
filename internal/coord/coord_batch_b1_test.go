package coord

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"treedb.dev/collections"
)

func TestVisitCreatedAtWindowIDs_StopsAtBeforeID(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	ctx := context.Background()
	ts := time.Unix(1_700_000_000, 0).UTC()
	svc.SetNowFunc(func() time.Time { return ts })

	ids := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/repo",
			Body:        fmt.Sprintf("msg-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		ids = append(ids, rec.ID)
	}
	slices.Sort(ids)

	visits := 0
	prevHook := testOnCreatedAtBoundaryVisit
	testOnCreatedAtBoundaryVisit = func() { visits++ }
	defer func() { testOnCreatedAtBoundaryVisit = prevHook }()

	svc.mu.RLock()
	view, err := svc.msgCol.OpenCollectionReadViewContext(ctx)
	svc.mu.RUnlock()
	if err != nil {
		t.Fatalf("OpenReadView: %v", err)
	}
	defer func() { _ = view.Close() }()

	var got []string
	lower := collections.IndexRangeBound{Value: ts.Unix(), Inclusive: true}
	upper := collections.IndexRangeBound{Value: ts.Unix(), Inclusive: true}
	if err := visitCreatedAtWindowIDs(ctx, view, lower, upper, ts.Unix(), ids[3], func(id []byte) (bool, error) {
		got = append(got, string(id))
		return true, nil
	}); err != nil {
		t.Fatalf("visitCreatedAtWindowIDs: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 IDs strictly before %s, got %d (%v)", ids[3], len(got), got)
	}
	// Must stop on the first ID >= beforeID (ids[3]) without visiting ids[4..9].
	if visits != 4 {
		t.Fatalf("expected 4 boundary posting visits (ids[0..3]), got %d", visits)
	}
}

func TestCreatedAtSecondVerifier_DoesNotReopenSameSecond(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	ctx := context.Background()
	ts := time.Unix(1_700_000_100, 0).UTC()
	svc.SetNowFunc(func() time.Time { return ts })

	ids := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/repo",
			Body:        fmt.Sprintf("same-sec-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		ids = append(ids, rec.ID)
	}
	slices.Sort(ids)

	svc.mu.RLock()
	view, err := svc.msgCol.OpenCollectionReadViewContext(ctx)
	svc.mu.RUnlock()
	if err != nil {
		t.Fatalf("OpenReadView: %v", err)
	}
	defer func() { _ = view.Close() }()

	// Count how many times the posting list cursor visits an entry.
	cursorVisits := 0
	verifier := &createdAtSecondVerifier{
		ctx:     ctx,
		view:    view,
		lower:   collections.IndexRangeBound{Value: ts.Unix(), Inclusive: true},
		upper:   collections.IndexRangeBound{Value: ts.Unix(), Inclusive: true},
		onVisit: func(index string) { cursorVisits++ },
	}
	defer verifier.close()

	inWin, resolved, err := verifier.check(ids[0])
	if err != nil || !resolved || !inWin {
		t.Fatalf("check(ids[0]) = (%v, %v, %v), want (true, true, nil)", inWin, resolved, err)
	}
	inWin, resolved, err = verifier.check(ids[2])
	if err != nil || !resolved || !inWin {
		t.Fatalf("check(ids[2]) = (%v, %v, %v), want (true, true, nil)", inWin, resolved, err)
	}
	visitsBefore := cursorVisits

	// Checking an earlier ID on the same second when cursor is already ahead must
	// NOT reopen the posting list and must return resolved=false.
	inWin, resolved, err = verifier.check(ids[1])
	if err != nil || resolved || inWin {
		t.Fatalf("check(ids[1]) = (%v, %v, %v), want (false, false, nil)", inWin, resolved, err)
	}
	if cursorVisits != visitsBefore {
		t.Fatalf("verifier reopened same-second posting list: visits %d -> %d", visitsBefore, cursorVisits)
	}
}

func TestSendMessage_ExpectedCanonicalRepoGuard(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	ctx := context.Background()

	svc.SetRepoCanonicalizer(func(repo string) string {
		if repo == "org/old" {
			return "org/new"
		}
		return repo
	})

	// 1. Strict decoder accepts expected_canonical_repo.
	var decoded SendMessageInput
	if err := DecodeSendMessageInput([]byte(`{"from_agent_id":"owner","to_agent_id":"bob","body":"hi","repo":"org/old","expected_canonical_repo":"org/old"}`), &decoded); err != nil {
		t.Fatalf("DecodeSendMessageInput: %v", err)
	}
	if decoded.ExpectedCanonicalRepo != "org/old" {
		t.Fatalf("ExpectedCanonicalRepo = %q, want org/old", decoded.ExpectedCanonicalRepo)
	}

	// 2. Mismatch rejects with CanonicalRepoMismatchError.
	_, err := svc.SendMessage(ctx, decoded)
	if !errors.Is(err, ErrCanonicalRepoMismatch) {
		t.Fatalf("expected ErrCanonicalRepoMismatch, got %v", err)
	}
	var mismatch *CanonicalRepoMismatchError
	if !errors.As(err, &mismatch) || mismatch.Expected != "org/old" || mismatch.Actual != "org/new" {
		t.Fatalf("unexpected mismatch error details: %#v", err)
	}

	// 3. Matching canonical repo succeeds.
	rec, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID:           "owner",
		ToAgentID:             "bob",
		Body:                  "confirmed",
		Repo:                  "org/old",
		ExpectedCanonicalRepo: "org/new",
	})
	if err != nil {
		t.Fatalf("matching expected_canonical_repo failed: %v", err)
	}
	if rec.Repo != "org/new" {
		t.Fatalf("rec.Repo = %q, want org/new", rec.Repo)
	}

	// 4. Empty ExpectedCanonicalRepo remains backward-compatible.
	if _, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "bob",
		Body:        "legacy",
		Repo:        "org/old",
	}); err != nil {
		t.Fatalf("omitted expected_canonical_repo failed: %v", err)
	}
}
