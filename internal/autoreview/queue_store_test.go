package autoreview_test

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func testSHA(ch byte) string {
	return strings.Repeat(string(ch), 40)
}

func makeTestQueueItem(repo string, pr int, sha string, priority autoreview.ReviewPriority, seq uint64) autoreview.QueueItem {
	return autoreview.QueueItem{
		ID:         autoreview.ReviewRecordID(repo, pr, sha),
		Repo:       repo,
		PRNumber:   pr,
		HeadSHA:    sha,
		Priority:   priority,
		EnqueueSeq: seq,
		Source:     "poll",
	}
}

func TestQueueStore_MigrationFromPrePopulatedStore(t *testing.T) {
	controlDir := t.TempDir()
	wantWatermark := time.Date(2026, 12, 1, 12, 34, 56, 789000000, time.UTC)

	// Pre-populate a ControlStore with ONLY auto_reviews and auto_review_meta
	// (no auto_review_queue collection and no auto_review_queue_meta doc).
	cs, err := telemetry.OpenControlStore(controlDir)
	if err != nil {
		t.Fatalf("OpenControlStore initial: %v", err)
	}
	mgr := cs.CollectionManager()
	reviewsColMeta := &collections.CollectionMeta{
		Name: autoreview.ColAutoReviews,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
		Indexes: []collections.IndexDefinition{
			{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
			{Name: "status", Field: "status", ValueType: collections.IndexValueString},
			{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
		},
	}
	if _, err := mgr.CreateCollection(reviewsColMeta); err != nil {
		t.Fatalf("create auto_reviews: %v", err)
	}
	reviewsCol, err := mgr.OpenCollection(autoreview.ColAutoReviews)
	if err != nil {
		t.Fatalf("open auto_reviews: %v", err)
	}
	recID := autoreview.ReviewRecordID("tree-db/treedb", 42, testSHA('a'))
	rec := autoreview.ReviewRecord{
		ID:           recID,
		Repo:         "tree-db/treedb",
		PRNumber:     42,
		HeadSHA:      testSHA('a'),
		Status:       autoreview.StatusCompleted,
		Mode:         "comment",
		Runner:       "codex",
		Model:        "gpt-5",
		CreatedAt:    wantWatermark.Unix(),
		CreatedAtISO: wantWatermark.Format(time.RFC3339Nano),
		UpdatedAt:    wantWatermark.Unix(),
		UpdatedAtISO: wantWatermark.Format(time.RFC3339Nano),
	}
	recJSON, err := jsoncodec.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal review record: %v", err)
	}
	if _, err := doccodec.InsertJSON(reviewsCol, []byte(recID), recJSON); err != nil {
		t.Fatalf("insert review record: %v", err)
	}

	metaColMeta := &collections.CollectionMeta{
		Name: autoreview.ColAutoReviewMeta,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
	}
	if _, err := mgr.CreateCollection(metaColMeta); err != nil {
		t.Fatalf("create auto_review_meta: %v", err)
	}
	metaCol, err := mgr.OpenCollection(autoreview.ColAutoReviewMeta)
	if err != nil {
		t.Fatalf("open auto_review_meta: %v", err)
	}
	wmJSON, err := jsoncodec.Marshal(map[string]any{
		"id":                        "auto_review_meta",
		"skip_existing_before":      wantWatermark.Format(time.RFC3339Nano),
		"skip_existing_before_unix": wantWatermark.Unix(),
		"created_at":                wantWatermark.Unix(),
		"created_at_iso":            wantWatermark.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("marshal watermark: %v", err)
	}
	if _, err := doccodec.InsertJSON(metaCol, []byte("auto_review_meta"), wmJSON); err != nil {
		t.Fatalf("insert watermark: %v", err)
	}
	if err := cs.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable initial: %v", err)
	}
	if err := cs.Close(); err != nil {
		t.Fatalf("Close initial: %v", err)
	}

	// Reopen via autoreview.OpenOnManager — migration must create auto_review_queue
	// cleanly without modifying auto_reviews or auto_review_meta.
	cs1, err := telemetry.OpenControlStore(controlDir)
	if err != nil {
		t.Fatalf("OpenControlStore migrated: %v", err)
	}
	st1, err := autoreview.OpenOnManager(cs1.CollectionManager(), cs1.SyncDurable, cs1.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager migrated: %v", err)
	}

	// Verify auto_review_queue collection and its three TreeDB indexes exist.
	qCol, err := cs1.CollectionManager().OpenCollection(autoreview.ColAutoReviewQueue)
	if err != nil {
		t.Fatalf("open auto_review_queue: %v", err)
	}
	gotIndexes := make(map[string]collections.IndexValueType)
	for _, idx := range qCol.Meta().Indexes {
		gotIndexes[idx.Name] = idx.ValueType
	}
	wantIndexes := map[string]collections.IndexValueType{
		"repo":        collections.IndexValueString,
		"priority":    collections.IndexValueString,
		"enqueued_at": collections.IndexValueInt64,
	}
	if !reflect.DeepEqual(gotIndexes, wantIndexes) {
		t.Fatalf("auto_review_queue indexes = %#v, want %#v", gotIndexes, wantIndexes)
	}

	gotWM, err := st1.EnsureSkipBefore(wantWatermark.Add(48 * time.Hour))
	if err != nil {
		t.Fatalf("EnsureSkipBefore: %v", err)
	}
	if !gotWM.Equal(wantWatermark) {
		t.Fatalf("EnsureSkipBefore = %v, want %v", gotWM, wantWatermark)
	}
	paused, err := st1.QueuePaused()
	if err != nil {
		t.Fatalf("QueuePaused default: %v", err)
	}
	if paused {
		t.Fatalf("QueuePaused default = true, want false")
	}
	if err := st1.SetQueuePaused(true); err != nil {
		t.Fatalf("SetQueuePaused(true): %v", err)
	}
	seq1, err := st1.NextEnqueueSeq()
	if err != nil {
		t.Fatalf("NextEnqueueSeq 1: %v", err)
	}
	if seq1 != 1 {
		t.Fatalf("NextEnqueueSeq 1 = %d, want 1", seq1)
	}
	item := makeTestQueueItem("tree-db/treedb", 99, testSHA('b'), autoreview.ReviewPriorityHigh, seq1)
	if _, err := st1.UpsertQueueItem(item); err != nil {
		t.Fatalf("UpsertQueueItem: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("st1.Close: %v", err)
	}
	if err := cs1.Close(); err != nil {
		t.Fatalf("cs1.Close: %v", err)
	}

	// Reopen again and verify watermark, paused flag, monotonic seqs, queue item,
	// and auto_reviews rollups all remain intact.
	cs2, err := telemetry.OpenControlStore(controlDir)
	if err != nil {
		t.Fatalf("OpenControlStore reopen: %v", err)
	}
	defer cs2.Close()
	st2, err := autoreview.OpenOnManager(cs2.CollectionManager(), cs2.SyncDurable, cs2.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager reopen: %v", err)
	}
	defer st2.Close()

	gotWM2, err := st2.EnsureSkipBefore(wantWatermark.Add(96 * time.Hour))
	if err != nil {
		t.Fatalf("EnsureSkipBefore reopen: %v", err)
	}
	if !gotWM2.Equal(wantWatermark) {
		t.Fatalf("EnsureSkipBefore reopen = %v, want %v", gotWM2, wantWatermark)
	}
	paused2, err := st2.QueuePaused()
	if err != nil {
		t.Fatalf("QueuePaused reopen: %v", err)
	}
	if !paused2 {
		t.Fatalf("QueuePaused reopen = false, want true")
	}
	seq2, err := st2.NextEnqueueSeq()
	if err != nil {
		t.Fatalf("NextEnqueueSeq 2: %v", err)
	}
	if seq2 <= seq1 {
		t.Fatalf("NextEnqueueSeq 2 = %d, want > %d", seq2, seq1)
	}
	items, err := st2.ListQueueItems()
	if err != nil {
		t.Fatalf("ListQueueItems: %v", err)
	}
	if len(items) != 1 || items[0].ID != item.ID || items[0].EnqueueSeq != seq1 {
		t.Fatalf("ListQueueItems = %#v, want 1 item %q seq=%d", items, item.ID, seq1)
	}
	summary, err := st2.Summarize(autoreview.ListFilter{})
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if summary.Counts.Total != 1 || summary.Counts.Completed != 1 {
		t.Fatalf("Summarize = %+v, want Total=1 Completed=1", summary.Counts)
	}
	page, total, err := st2.ListPage(autoreview.ListFilter{})
	if err != nil {
		t.Fatalf("ListPage: %v", err)
	}
	if total != 1 || len(page) != 1 || page[0].ID != recID {
		t.Fatalf("ListPage = (%d, %#v), want 1 record %q", total, page, recID)
	}
	// Verify auto_review_meta doc was NOT polluted with queue metadata keys.
	metaCol2, err := cs2.CollectionManager().OpenCollection(autoreview.ColAutoReviewMeta)
	if err != nil {
		t.Fatalf("open auto_review_meta reopen: %v", err)
	}
	rawMeta, err := doccodec.GetJSON(metaCol2, []byte("auto_review_meta"))
	if err != nil {
		t.Fatalf("GetJSON auto_review_meta: %v", err)
	}
	metaMap, err := jsoncodec.DecodeMap(rawMeta)
	if err != nil {
		t.Fatalf("DecodeMap auto_review_meta: %v", err)
	}
	for _, forbidden := range []string{"paused", "enqueue_seq", "pin_seq"} {
		if _, exists := metaMap[forbidden]; exists {
			t.Fatalf("auto_review_meta doc unexpectedly contains queue field %q: %s", forbidden, string(rawMeta))
		}
	}
}

func TestQueueStore_SortQueueItems(t *testing.T) {
	items := []autoreview.QueueItem{
		{ID: "low-2", Priority: autoreview.ReviewPriorityLow, EnqueueSeq: 2},
		{ID: "normal-3", Priority: autoreview.ReviewPriorityNormal, EnqueueSeq: 3},
		{ID: "pin-older", Priority: autoreview.ReviewPriorityLow, PinnedTop: true, PinSeq: 5, EnqueueSeq: 10},
		{ID: "high-2b", Priority: autoreview.ReviewPriorityHigh, EnqueueSeq: 2},
		{ID: "high-2a", Priority: autoreview.ReviewPriorityHigh, EnqueueSeq: 2},
		{ID: "pin-newer", Priority: autoreview.ReviewPriorityLow, PinnedTop: true, PinSeq: 9, EnqueueSeq: 20},
		{ID: "normal-1", Priority: autoreview.ReviewPriorityNormal, EnqueueSeq: 1},
		{ID: "low-1", Priority: autoreview.ReviewPriorityLow, EnqueueSeq: 1},
		{ID: "high-1", Priority: autoreview.ReviewPriorityHigh, EnqueueSeq: 1},
		// Unpinned item with PinSeq > 0 must NOT jump ahead of normal/high.
		{ID: "unpinned-with-pinseq", Priority: autoreview.ReviewPriorityLow, PinnedTop: false, PinSeq: 99, EnqueueSeq: 0},
	}

	autoreview.SortQueueItems(items)

	got := make([]string, len(items))
	for i, it := range items {
		got[i] = it.ID
	}
	want := []string{
		"pin-newer",
		"pin-older",
		"high-1",
		"high-2a",
		"high-2b",
		"normal-1",
		"normal-3",
		"unpinned-with-pinseq",
		"low-1",
		"low-2",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SortQueueItems order:\n got: %v\nwant: %v", got, want)
	}
}

func TestQueueStore_CRUDControlsAndValidation(t *testing.T) {
	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Invalid input rejections.
	validSHA := testSHA('1')
	validID := autoreview.ReviewRecordID("tree-db/treedb", 1, validSHA)
	badItems := []struct {
		name string
		item autoreview.QueueItem
	}{
		{"empty id", autoreview.QueueItem{Repo: "tree-db/treedb", PRNumber: 1, HeadSHA: validSHA, Priority: autoreview.ReviewPriorityNormal}},
		{"mismatched id", autoreview.QueueItem{ID: "tree-db/treedb#2@" + validSHA, Repo: "tree-db/treedb", PRNumber: 1, HeadSHA: validSHA, Priority: autoreview.ReviewPriorityNormal}},
		{"empty repo", autoreview.QueueItem{ID: validID, Repo: " ", PRNumber: 1, HeadSHA: validSHA, Priority: autoreview.ReviewPriorityNormal}},
		{"pr zero", autoreview.QueueItem{ID: validID, Repo: "tree-db/treedb", PRNumber: 0, HeadSHA: validSHA, Priority: autoreview.ReviewPriorityNormal}},
		{"pr negative", autoreview.QueueItem{ID: validID, Repo: "tree-db/treedb", PRNumber: -3, HeadSHA: validSHA, Priority: autoreview.ReviewPriorityNormal}},
		{"short sha", autoreview.QueueItem{ID: validID, Repo: "tree-db/treedb", PRNumber: 1, HeadSHA: "deadbeef", Priority: autoreview.ReviewPriorityNormal}},
		{"bad base sha", autoreview.QueueItem{ID: validID, Repo: "tree-db/treedb", PRNumber: 1, HeadSHA: validSHA, BaseSHA: "not-a-sha", Priority: autoreview.ReviewPriorityNormal}},
		{"empty priority", autoreview.QueueItem{ID: validID, Repo: "tree-db/treedb", PRNumber: 1, HeadSHA: validSHA, Priority: ""}},
		{"invalid priority", autoreview.QueueItem{ID: validID, Repo: "tree-db/treedb", PRNumber: 1, HeadSHA: validSHA, Priority: "urgent"}},
		{"negative pre_claim_retries", autoreview.QueueItem{ID: validID, Repo: "tree-db/treedb", PRNumber: 1, HeadSHA: validSHA, Priority: autoreview.ReviewPriorityNormal, PreClaimRetries: -1}},
		{"negative enqueued_at", autoreview.QueueItem{ID: validID, Repo: "tree-db/treedb", PRNumber: 1, HeadSHA: validSHA, Priority: autoreview.ReviewPriorityNormal, EnqueuedAt: -1}},
		{"negative updated_at", autoreview.QueueItem{ID: validID, Repo: "tree-db/treedb", PRNumber: 1, HeadSHA: validSHA, Priority: autoreview.ReviewPriorityNormal, UpdatedAt: -1}},
		{"negative deferred_until", autoreview.QueueItem{ID: validID, Repo: "tree-db/treedb", PRNumber: 1, HeadSHA: validSHA, Priority: autoreview.ReviewPriorityNormal, DeferredUntil: -1}},
	}
	for _, tc := range badItems {
		if _, err := st.UpsertQueueItem(tc.item); err == nil {
			t.Fatalf("UpsertQueueItem(%s) succeeded, want error", tc.name)
		}
	}

	// Missing / empty ID semantics.
	if _, found, err := st.GetQueueItem(""); err != nil || found {
		t.Fatalf("GetQueueItem('') = (%v, %v), want (false, nil)", found, err)
	}
	if _, found, err := st.GetQueueItem("missing"); err != nil || found {
		t.Fatalf("GetQueueItem('missing') = (%v, %v), want (false, nil)", found, err)
	}
	if deleted, err := st.DeleteQueueItem(""); err != nil || deleted {
		t.Fatalf("DeleteQueueItem('') = (%v, %v), want (false, nil)", deleted, err)
	}
	if deleted, err := st.DeleteQueueItem("missing"); err != nil || deleted {
		t.Fatalf("DeleteQueueItem('missing') = (%v, %v), want (false, nil)", deleted, err)
	}
	if _, err := st.PromoteQueueItemTop("missing"); !errors.Is(err, autoreview.ErrQueueItemNotFound) {
		t.Fatalf("PromoteQueueItemTop('missing') err = %v, want ErrQueueItemNotFound", err)
	}
	if _, err := st.UpdateQueueItemPriority("missing", autoreview.ReviewPriorityHigh, true); !errors.Is(err, autoreview.ErrQueueItemNotFound) {
		t.Fatalf("UpdateQueueItemPriority('missing') err = %v, want ErrQueueItemNotFound", err)
	}
	if _, err := st.UpdateQueueItemPriority("missing", "bogus", false); err == nil || errors.Is(err, autoreview.ErrQueueItemNotFound) {
		t.Fatalf("UpdateQueueItemPriority invalid priority err = %v, want validation error", err)
	}
	if _, err := st.UpdateQueueItemDeferredUntil("missing", 123); !errors.Is(err, autoreview.ErrQueueItemNotFound) {
		t.Fatalf("UpdateQueueItemDeferredUntil('missing') err = %v, want ErrQueueItemNotFound", err)
	}
	if _, err := st.UpdateQueueItemDeferredUntil("missing", -5); err == nil || errors.Is(err, autoreview.ErrQueueItemNotFound) {
		t.Fatalf("UpdateQueueItemDeferredUntil negative err = %v, want validation error", err)
	}

	// Upsert defaults EnqueuedAt and UpdatedAt and normalizes repo/SHA/priority.
	seqA, err := st.NextEnqueueSeq()
	if err != nil {
		t.Fatalf("NextEnqueueSeq A: %v", err)
	}
	seqB, err := st.NextEnqueueSeq()
	if err != nil {
		t.Fatalf("NextEnqueueSeq B: %v", err)
	}
	itemA := autoreview.QueueItem{
		ID:         autoreview.ReviewRecordID("Tree-DB/TreeDB", 1, strings.ToUpper(testSHA('a'))),
		Repo:       "https://github.com/Tree-DB/TreeDB.git",
		PRNumber:   1,
		HeadSHA:    strings.ToUpper(testSHA('a')),
		BaseSHA:    strings.ToUpper(testSHA('f')),
		Priority:   autoreview.ReviewPriority(" LOW "),
		EnqueueSeq: seqA,
		Source:     " Webhook ",
		Mode:       " COMMENT ",
	}
	savedA, err := st.UpsertQueueItem(itemA)
	if err != nil {
		t.Fatalf("UpsertQueueItem A: %v", err)
	}
	if savedA.Repo != "tree-db/treedb" || savedA.HeadSHA != testSHA('a') || savedA.BaseSHA != testSHA('f') {
		t.Fatalf("normalization failed: %+v", savedA)
	}
	if savedA.Priority != autoreview.ReviewPriorityLow || savedA.Source != "webhook" || savedA.Mode != "comment" {
		t.Fatalf("field normalization failed: %+v", savedA)
	}
	if savedA.EnqueuedAt <= 0 || savedA.UpdatedAt <= 0 {
		t.Fatalf("expected defaulted timestamps, got enqueued=%d updated=%d", savedA.EnqueuedAt, savedA.UpdatedAt)
	}

	itemB := makeTestQueueItem("tree-db/treedb", 2, testSHA('b'), autoreview.ReviewPriorityHigh, seqB)
	savedB, err := st.UpsertQueueItem(itemB)
	if err != nil {
		t.Fatalf("UpsertQueueItem B: %v", err)
	}

	// Promote A (low) -> #1, then promote B -> #1 ahead of A (LIFO pin_seq).
	promA, err := st.PromoteQueueItemTop(savedA.ID)
	if err != nil {
		t.Fatalf("PromoteQueueItemTop A: %v", err)
	}
	if !promA.PinnedTop || promA.PinSeq == 0 {
		t.Fatalf("PromoteQueueItemTop A = %+v, want PinnedTop=true PinSeq>0", promA)
	}
	list, err := st.ListQueueItems()
	if err != nil {
		t.Fatalf("ListQueueItems after promote A: %v", err)
	}
	if list[0].ID != savedA.ID || list[1].ID != savedB.ID {
		t.Fatalf("order after promote A = [%s, %s], want [%s, %s]", list[0].ID, list[1].ID, savedA.ID, savedB.ID)
	}

	promB, err := st.PromoteQueueItemTop(savedB.ID)
	if err != nil {
		t.Fatalf("PromoteQueueItemTop B: %v", err)
	}
	if promB.PinSeq <= promA.PinSeq {
		t.Fatalf("PinSeq B (%d) must be > PinSeq A (%d)", promB.PinSeq, promA.PinSeq)
	}
	list, err = st.ListQueueItems()
	if err != nil {
		t.Fatalf("ListQueueItems after promote B: %v", err)
	}
	if list[0].ID != savedB.ID || list[1].ID != savedA.ID {
		t.Fatalf("order after promote B = [%s, %s], want [%s, %s]", list[0].ID, list[1].ID, savedB.ID, savedA.ID)
	}

	// Update priority and deferred_until.
	updA, err := st.UpdateQueueItemPriority(savedA.ID, autoreview.ReviewPriorityHigh, true)
	if err != nil {
		t.Fatalf("UpdateQueueItemPriority: %v", err)
	}
	if updA.Priority != autoreview.ReviewPriorityHigh || !updA.PriorityOverride || !updA.PinnedTop || updA.PinSeq != promA.PinSeq {
		t.Fatalf("UpdateQueueItemPriority = %+v", updA)
	}
	defAt := time.Now().Add(10 * time.Minute).Unix()
	updA, err = st.UpdateQueueItemDeferredUntil(savedA.ID, defAt)
	if err != nil {
		t.Fatalf("UpdateQueueItemDeferredUntil set: %v", err)
	}
	if updA.DeferredUntil != defAt {
		t.Fatalf("DeferredUntil = %d, want %d", updA.DeferredUntil, defAt)
	}
	updA, err = st.UpdateQueueItemDeferredUntil(savedA.ID, 0)
	if err != nil {
		t.Fatalf("UpdateQueueItemDeferredUntil clear: %v", err)
	}
	if updA.DeferredUntil != 0 {
		t.Fatalf("DeferredUntil clear = %d, want 0", updA.DeferredUntil)
	}

	// Idempotent delete.
	deleted, err := st.DeleteQueueItem(savedA.ID)
	if err != nil || !deleted {
		t.Fatalf("DeleteQueueItem first = (%v, %v), want (true, nil)", deleted, err)
	}
	deleted, err = st.DeleteQueueItem(savedA.ID)
	if err != nil || deleted {
		t.Fatalf("DeleteQueueItem second = (%v, %v), want (false, nil)", deleted, err)
	}
	if _, found, err := st.GetQueueItem(savedA.ID); err != nil || found {
		t.Fatalf("GetQueueItem after delete = (%v, %v), want (false, nil)", found, err)
	}
}

func TestQueueStore_PreservesCandidateFieldsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	st, err := autoreview.Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	head := testSHA('c')
	base := testSHA('d')
	created := time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC).Unix()
	updated := time.Date(2026, 12, 21, 4, 5, 6, 0, time.UTC).Unix()
	enqueued := time.Date(2026, 12, 22, 7, 8, 9, 0, time.UTC).Unix()
	deferred := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC).Unix()

	want := autoreview.QueueItem{
		ID:               autoreview.ReviewRecordID("tree-db/treedb-repo-mcp", 1079, head),
		Repo:             "tree-db/treedb-repo-mcp",
		PRNumber:         1079,
		HeadSHA:          head,
		BaseSHA:          base,
		PRTitle:          "autoreview: durable queue store",
		PRAuthor:         "michaelseiler",
		PRURL:            "https://github.com/tree-db/treedb-repo-mcp/pull/1079",
		IsDraft:          true,
		IsBot:            true,
		PRCreatedAt:      created,
		PRUpdatedAt:      updated,
		Mode:             "shadow",
		Force:            true,
		ForceRetryFailed: true,
		PreClaimRetries:  3,
		IsPersistedRetry: true,
		Priority:         autoreview.ReviewPriorityNormal,
		PriorityOverride: true,
		PinnedTop:        true,
		PinSeq:           17,
		EnqueueSeq:       42,
		Source:           "manual",
		EnqueuedAt:       enqueued,
		UpdatedAt:        enqueued + 5,
		DeferredUntil:    deferred,
	}
	if _, err := st.UpsertQueueItem(want); err != nil {
		t.Fatalf("UpsertQueueItem: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	st2, err := autoreview.Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()

	got, found, err := st2.GetQueueItem(want.ID)
	if err != nil || !found {
		t.Fatalf("GetQueueItem reopen = (%v, %v), want (true, nil)", found, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-trip mismatch:\n got: %+v\nwant: %+v", got, want)
	}

	// Ensure subsequent mutations preserve Force/ForceRetryFailed/IsDraft/IsBot/PR timestamps.
	if _, err := st2.UpdateQueueItemPriority(want.ID, autoreview.ReviewPriorityHigh, true); err != nil {
		t.Fatalf("UpdateQueueItemPriority: %v", err)
	}
	if _, err := st2.UpdateQueueItemDeferredUntil(want.ID, deferred+60); err != nil {
		t.Fatalf("UpdateQueueItemDeferredUntil: %v", err)
	}
	got2, found, err := st2.GetQueueItem(want.ID)
	if err != nil || !found {
		t.Fatalf("GetQueueItem after update = (%v, %v)", found, err)
	}
	if !got2.Force || !got2.ForceRetryFailed || !got2.IsDraft || !got2.IsBot ||
		got2.PRCreatedAt != created || got2.PRUpdatedAt != updated ||
		got2.PreClaimRetries != 3 || !got2.IsPersistedRetry ||
		got2.Priority != autoreview.ReviewPriorityHigh || got2.DeferredUntil != deferred+60 {
		t.Fatalf("fields lost after mutation: %+v", got2)
	}
}

func TestQueueStore_SeqReconciliationAndPausedAcrossRestart(t *testing.T) {
	controlDir := t.TempDir()
	cs, err := telemetry.OpenControlStore(controlDir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	st, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager: %v", err)
	}

	// Seed a high-seq queue item directly into auto_review_queue while
	// auto_review_queue_meta is still absent (simulating meta lagging behind items).
	qCol, err := cs.CollectionManager().OpenCollection(autoreview.ColAutoReviewQueue)
	if err != nil {
		t.Fatalf("open queue col: %v", err)
	}
	seed := makeTestQueueItem("tree-db/treedb", 7, testSHA('7'), autoreview.ReviewPriorityNormal, 50)
	seed.PinnedTop = true
	seed.PinSeq = 25
	seed.EnqueuedAt = 1700000000
	seed.UpdatedAt = 1700000000
	seedJSON, err := jsoncodec.Marshal(seed)
	if err != nil {
		t.Fatalf("marshal seed: %v", err)
	}
	if _, err := doccodec.InsertJSON(qCol, []byte(seed.ID), seedJSON); err != nil {
		t.Fatalf("insert seed: %v", err)
	}
	// Also write a lagging meta doc (enqueue_seq=10, pin_seq=3).
	metaCol, err := cs.CollectionManager().OpenCollection(autoreview.ColAutoReviewMeta)
	if err != nil {
		t.Fatalf("open meta col: %v", err)
	}
	lagMeta, err := jsoncodec.Marshal(autoreview.QueueMeta{
		ID:         "auto_review_queue_meta",
		Paused:     true,
		EnqueueSeq: 10,
		PinSeq:     3,
		UpdatedAt:  1700000000,
	})
	if err != nil {
		t.Fatalf("marshal lag meta: %v", err)
	}
	if _, err := doccodec.UpsertJSON(metaCol, []byte("auto_review_queue_meta"), lagMeta); err != nil {
		t.Fatalf("upsert lag meta: %v", err)
	}
	if err := cs.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable seed: %v", err)
	}
	_ = st.Close()
	_ = cs.Close()

	// Reopen: NextEnqueueSeq/NextPinSeq must reconcile against item max (50, 25).
	cs2, err := telemetry.OpenControlStore(controlDir)
	if err != nil {
		t.Fatalf("reopen cs2: %v", err)
	}
	st2, err := autoreview.OpenOnManager(cs2.CollectionManager(), cs2.SyncDurable, cs2.WriteMutex())
	if err != nil {
		t.Fatalf("reopen st2: %v", err)
	}
	paused, err := st2.QueuePaused()
	if err != nil || !paused {
		t.Fatalf("QueuePaused = (%v, %v), want (true, nil)", paused, err)
	}
	enqSeq, err := st2.NextEnqueueSeq()
	if err != nil {
		t.Fatalf("NextEnqueueSeq after reconcile: %v", err)
	}
	if enqSeq != 51 {
		t.Fatalf("NextEnqueueSeq = %d, want 51", enqSeq)
	}
	pinSeq, err := st2.NextPinSeq()
	if err != nil {
		t.Fatalf("NextPinSeq after reconcile: %v", err)
	}
	if pinSeq != 26 {
		t.Fatalf("NextPinSeq = %d, want 26", pinSeq)
	}

	// Upserting an explicit higher seq must bump high-water marks too.
	highItem := makeTestQueueItem("tree-db/treedb", 8, testSHA('8'), autoreview.ReviewPriorityHigh, 120)
	highItem.PinnedTop = true
	highItem.PinSeq = 90
	if _, err := st2.UpsertQueueItem(highItem); err != nil {
		t.Fatalf("UpsertQueueItem high seq: %v", err)
	}
	// Delete both items, toggle paused off, close & reopen; seqs must NOT regress.
	if _, err := st2.DeleteQueueItem(seed.ID); err != nil {
		t.Fatalf("delete seed: %v", err)
	}
	if _, err := st2.DeleteQueueItem(highItem.ID); err != nil {
		t.Fatalf("delete highItem: %v", err)
	}
	if err := st2.SetQueuePaused(false); err != nil {
		t.Fatalf("SetQueuePaused(false): %v", err)
	}
	_ = st2.Close()
	_ = cs2.Close()

	cs3, err := telemetry.OpenControlStore(controlDir)
	if err != nil {
		t.Fatalf("reopen cs3: %v", err)
	}
	defer cs3.Close()
	st3, err := autoreview.OpenOnManager(cs3.CollectionManager(), cs3.SyncDurable, cs3.WriteMutex())
	if err != nil {
		t.Fatalf("reopen st3: %v", err)
	}
	defer st3.Close()

	paused3, err := st3.QueuePaused()
	if err != nil || paused3 {
		t.Fatalf("QueuePaused after false = (%v, %v), want (false, nil)", paused3, err)
	}
	enqSeq3, err := st3.NextEnqueueSeq()
	if err != nil || enqSeq3 != 121 {
		t.Fatalf("NextEnqueueSeq after delete+reopen = (%d, %v), want (121, nil)", enqSeq3, err)
	}
	pinSeq3, err := st3.NextPinSeq()
	if err != nil || pinSeq3 != 91 {
		t.Fatalf("NextPinSeq after delete+reopen = (%d, %v), want (91, nil)", pinSeq3, err)
	}
}

func TestQueueStore_ConcurrentOperationsMultiHandleRace(t *testing.T) {
	cs, err := telemetry.OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()
	stA, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager A: %v", err)
	}
	defer stA.Close()
	stB, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager B: %v", err)
	}
	defer stB.Close()

	const workers = 6
	const opsPerWorker = 15

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		enqSeen  = make(map[uint64]bool)
		pinSeen  = make(map[uint64]bool)
		errCh    = make(chan error, workers*opsPerWorker*4)
		recordOK = func(m map[uint64]bool, v uint64, label string) {
			mu.Lock()
			defer mu.Unlock()
			if m[v] {
				errCh <- fmt.Errorf("duplicate %s %d", label, v)
				return
			}
			m[v] = true
		}
	)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			st := stA
			if workerID%2 == 1 {
				st = stB
			}
			for i := 0; i < opsPerWorker; i++ {
				seq, err := st.NextEnqueueSeq()
				if err != nil {
					errCh <- fmt.Errorf("NextEnqueueSeq: %w", err)
					return
				}
				recordOK(enqSeen, seq, "enqueue_seq")

				sha := fmt.Sprintf("%040x", workerID*1000+i+1)
				item := makeTestQueueItem("tree-db/treedb", workerID*100+i+1, sha, autoreview.ReviewPriorityNormal, seq)
				if _, err := st.UpsertQueueItem(item); err != nil {
					errCh <- fmt.Errorf("UpsertQueueItem: %w", err)
					return
				}
				if i%3 == 0 {
					prom, err := st.PromoteQueueItemTop(item.ID)
					if err != nil {
						errCh <- fmt.Errorf("PromoteQueueItemTop: %w", err)
						return
					}
					recordOK(pinSeen, prom.PinSeq, "pin_seq")
				}
				if i%2 == 0 {
					if _, err := st.UpdateQueueItemPriority(item.ID, autoreview.ReviewPriorityHigh, true); err != nil {
						errCh <- fmt.Errorf("UpdateQueueItemPriority: %w", err)
						return
					}
				}
				if i%4 == 0 {
					if _, err := st.UpdateQueueItemDeferredUntil(item.ID, int64(1700000000+i)); err != nil {
						errCh <- fmt.Errorf("UpdateQueueItemDeferredUntil: %w", err)
						return
					}
				}
				if _, err := st.ListQueueItems(); err != nil {
					errCh <- fmt.Errorf("ListQueueItems: %w", err)
					return
				}
				if i%5 == 0 {
					if _, err := st.DeleteQueueItem(item.ID); err != nil {
						errCh <- fmt.Errorf("DeleteQueueItem: %w", err)
						return
					}
				}
				if i%7 == 0 {
					if err := st.SetQueuePaused(workerID%2 == 0); err != nil {
						errCh <- fmt.Errorf("SetQueuePaused: %w", err)
						return
					}
					if _, err := st.QueuePaused(); err != nil {
						errCh <- fmt.Errorf("QueuePaused: %w", err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent race error: %v", err)
	}
	if len(enqSeen) != workers*opsPerWorker {
		t.Fatalf("unique enqueue_seq count = %d, want %d", len(enqSeen), workers*opsPerWorker)
	}
}

func TestQueueStore_SetQueuePausedRetriesFlushAfterFailure(t *testing.T) {
	t.Parallel()
	cs, err := telemetry.OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	var failFlush atomic.Bool
	var flushCalls atomic.Int32
	failFlush.Store(true)
	boom := errors.New("injected flush failure")
	st, err := autoreview.OpenOnManager(cs.CollectionManager(), func() error {
		flushCalls.Add(1)
		if failFlush.Load() {
			return boom
		}
		return cs.SyncDurable()
	}, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager: %v", err)
	}
	defer st.Close()

	if err := st.SetQueuePaused(true); !errors.Is(err, boom) {
		t.Fatalf("first SetQueuePaused(true) err = %v, want injected flush failure", err)
	}
	// Retry with same value while flush is still failing must NOT skip flush.
	if err := st.SetQueuePaused(true); !errors.Is(err, boom) {
		t.Fatalf("second SetQueuePaused(true) err = %v, want injected flush failure", err)
	}
	if got := flushCalls.Load(); got != 2 {
		t.Fatalf("flushCalls while failing = %d, want 2", got)
	}
	// Once flush succeeds, retry establishes durability across both the same
	// handle and any concurrent or reattached handle.
	failFlush.Store(false)
	if err := st.SetQueuePaused(true); err != nil {
		t.Fatalf("third SetQueuePaused(true) err = %v, want nil", err)
	}
	if got := flushCalls.Load(); got != 3 {
		t.Fatalf("flushCalls after recovery = %d, want 3", got)
	}
	// Concurrent second handle also retries flush when paused already matches.
	st2, err := autoreview.OpenOnManager(cs.CollectionManager(), func() error {
		flushCalls.Add(1)
		if failFlush.Load() {
			return boom
		}
		return cs.SyncDurable()
	}, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager st2: %v", err)
	}
	failFlush.Store(true)
	if err := st2.SetQueuePaused(true); !errors.Is(err, boom) {
		_ = st2.Close()
		t.Fatalf("st2 SetQueuePaused(true) err = %v, want injected flush failure", err)
	}
	_ = st2.Close()
	// Fresh reattached handle after st2 closes must still flush on matching value.
	st3, err := autoreview.OpenOnManager(cs.CollectionManager(), func() error {
		flushCalls.Add(1)
		if failFlush.Load() {
			return boom
		}
		return cs.SyncDurable()
	}, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager st3: %v", err)
	}
	defer st3.Close()
	failFlush.Store(false)
	if err := st3.SetQueuePaused(true); err != nil {
		t.Fatalf("st3 SetQueuePaused(true) err = %v, want nil", err)
	}
	if got := flushCalls.Load(); got != 5 {
		t.Fatalf("flushCalls after cross-handle/reattach recovery = %d, want 5", got)
	}
}

func TestQueueStore_DeleteQueueItemRetriesFlushAfterFailure(t *testing.T) {
	t.Parallel()
	cs, err := telemetry.OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	var failFlush atomic.Bool
	var flushCalls atomic.Int32
	boom := errors.New("injected delete flush failure")
	syncFn := func() error {
		flushCalls.Add(1)
		if failFlush.Load() {
			return boom
		}
		return cs.SyncDurable()
	}
	st, err := autoreview.OpenOnManager(cs.CollectionManager(), syncFn, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager: %v", err)
	}
	defer st.Close()

	item := makeTestQueueItem("tree-db/treedb", 1079, testSHA('d'), autoreview.ReviewPriorityNormal, 1)
	if _, err := st.UpsertQueueItem(item); err != nil {
		t.Fatalf("UpsertQueueItem: %v", err)
	}

	baseCalls := flushCalls.Load()
	failFlush.Store(true)
	if _, err := st.DeleteQueueItem(item.ID); !errors.Is(err, boom) {
		t.Fatalf("first DeleteQueueItem err = %v, want injected flush failure", err)
	}
	// Retry on now-absent item while flush is still failing must NOT report durable nil.
	if _, err := st.DeleteQueueItem(item.ID); !errors.Is(err, boom) {
		t.Fatalf("second DeleteQueueItem err = %v, want injected flush failure", err)
	}
	// Second concurrent handle must also retry flush on absent item.
	st2, err := autoreview.OpenOnManager(cs.CollectionManager(), syncFn, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager st2: %v", err)
	}
	if _, err := st2.DeleteQueueItem(item.ID); !errors.Is(err, boom) {
		_ = st2.Close()
		t.Fatalf("st2 DeleteQueueItem err = %v, want injected flush failure", err)
	}
	_ = st2.Close()
	if got := flushCalls.Load() - baseCalls; got != 3 {
		t.Fatalf("flushCalls while failing = %d, want 3", got)
	}
	failFlush.Store(false)
	deleted, err := st.DeleteQueueItem(item.ID)
	if err != nil {
		t.Fatalf("fourth DeleteQueueItem err = %v, want nil", err)
	}
	if deleted {
		t.Fatalf("fourth DeleteQueueItem deleted = true, want false (already absent in memtable)")
	}
	if got := flushCalls.Load() - baseCalls; got != 4 {
		t.Fatalf("flushCalls after recovery = %d, want 4", got)
	}
}

func TestQueueStore_PreservesUnreconciledSeqMaximaAndRejectsExhaustion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cs, err := telemetry.OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	st, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		_ = cs.Close()
		t.Fatalf("OpenOnManager: %v", err)
	}

	// Seed item with high sequences, then overwrite queue meta with lagging sequences.
	item := makeTestQueueItem("tree-db/treedb", 1079, testSHA('e'), autoreview.ReviewPriorityNormal, 50)
	item.PinnedTop = true
	item.PinSeq = 25
	if _, err := st.UpsertQueueItem(item); err != nil {
		t.Fatalf("UpsertQueueItem seed: %v", err)
	}
	metaCol, err := cs.CollectionManager().OpenCollection(autoreview.ColAutoReviewMeta)
	if err != nil {
		t.Fatalf("OpenCollection meta: %v", err)
	}
	lagRaw, err := jsoncodec.Marshal(autoreview.QueueMeta{
		ID:         "auto_review_queue_meta",
		EnqueueSeq: 10,
		PinSeq:     3,
	})
	if err != nil {
		t.Fatalf("Marshal lag meta: %v", err)
	}
	if _, err := doccodec.UpsertJSON(metaCol, []byte("auto_review_queue_meta"), lagRaw); err != nil {
		t.Fatalf("UpsertJSON lag meta: %v", err)
	}
	if err := cs.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable: %v", err)
	}
	_ = st.Close()
	_ = cs.Close()

	// Reopen with lagging meta and replace item with lower seqs BEFORE allocating.
	cs2, err := telemetry.OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore 2: %v", err)
	}
	defer cs2.Close()
	st2, err := autoreview.OpenOnManager(cs2.CollectionManager(), cs2.SyncDurable, cs2.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager 2: %v", err)
	}
	defer st2.Close()

	repl := item
	repl.EnqueueSeq = 20
	repl.PinSeq = 5
	if _, err := st2.UpsertQueueItem(repl); err != nil {
		t.Fatalf("UpsertQueueItem replace: %v", err)
	}
	// Delete sole item before allocating; maxima (50, 25) must still survive.
	if deleted, err := st2.DeleteQueueItem(repl.ID); err != nil || !deleted {
		t.Fatalf("DeleteQueueItem = (%v, %v), want (true, nil)", deleted, err)
	}
	enq, err := st2.NextEnqueueSeq()
	if err != nil || enq != 51 {
		t.Fatalf("NextEnqueueSeq = (%d, %v), want (51, nil)", enq, err)
	}
	pin, err := st2.NextPinSeq()
	if err != nil || pin != 26 {
		t.Fatalf("NextPinSeq = (%d, %v), want (26, nil)", pin, err)
	}

	// Exhaustion checks at math.MaxUint64 across NextEnqueueSeq, NextPinSeq, and PromoteQueueItemTop.
	maxItem := makeTestQueueItem("tree-db/treedb", 1079, testSHA('f'), autoreview.ReviewPriorityNormal, math.MaxUint64)
	maxItem.PinnedTop = true
	maxItem.PinSeq = math.MaxUint64
	if _, err := st2.UpsertQueueItem(maxItem); err != nil {
		t.Fatalf("UpsertQueueItem max: %v", err)
	}
	if _, err := st2.NextEnqueueSeq(); !errors.Is(err, autoreview.ErrQueueSeqExhausted) {
		t.Fatalf("NextEnqueueSeq at MaxUint64 err = %v, want ErrQueueSeqExhausted", err)
	}
	if _, err := st2.NextPinSeq(); !errors.Is(err, autoreview.ErrQueueSeqExhausted) {
		t.Fatalf("NextPinSeq at MaxUint64 err = %v, want ErrQueueSeqExhausted", err)
	}
	if _, err := st2.PromoteQueueItemTop(maxItem.ID); !errors.Is(err, autoreview.ErrQueueSeqExhausted) {
		t.Fatalf("PromoteQueueItemTop at MaxUint64 err = %v, want ErrQueueSeqExhausted", err)
	}
}

func TestQueueStore_ReconcileNotCachedBeforePersistedAfterExhaustionError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cs, err := telemetry.OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	st, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		_ = cs.Close()
		t.Fatalf("OpenOnManager: %v", err)
	}

	item := makeTestQueueItem("tree-db/treedb", 1079, testSHA('1'), autoreview.ReviewPriorityNormal, 50)
	item.PinnedTop = true
	item.PinSeq = math.MaxUint64
	if _, err := st.UpsertQueueItem(item); err != nil {
		t.Fatalf("UpsertQueueItem: %v", err)
	}
	metaCol, err := cs.CollectionManager().OpenCollection(autoreview.ColAutoReviewMeta)
	if err != nil {
		t.Fatalf("OpenCollection meta: %v", err)
	}
	lagRaw, err := jsoncodec.Marshal(autoreview.QueueMeta{
		ID:         "auto_review_queue_meta",
		EnqueueSeq: 10,
		PinSeq:     3,
	})
	if err != nil {
		t.Fatalf("Marshal lag meta: %v", err)
	}
	if _, err := doccodec.UpsertJSON(metaCol, []byte("auto_review_queue_meta"), lagRaw); err != nil {
		t.Fatalf("UpsertJSON lag meta: %v", err)
	}
	if err := cs.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable: %v", err)
	}
	_ = st.Close()
	_ = cs.Close()

	cs2, err := telemetry.OpenControlStore(dir)
	if err != nil {
		t.Fatalf("OpenControlStore 2: %v", err)
	}
	defer cs2.Close()
	st2, err := autoreview.OpenOnManager(cs2.CollectionManager(), cs2.SyncDurable, cs2.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager 2: %v", err)
	}
	defer st2.Close()

	// NextPinSeq fails before saving recovered meta; NextEnqueueSeq must still recover 50 -> 51.
	if _, err := st2.NextPinSeq(); !errors.Is(err, autoreview.ErrQueueSeqExhausted) {
		t.Fatalf("NextPinSeq err = %v, want ErrQueueSeqExhausted", err)
	}
	enq, err := st2.NextEnqueueSeq()
	if err != nil || enq != 51 {
		t.Fatalf("NextEnqueueSeq = (%d, %v), want (51, nil)", enq, err)
	}
}

func TestQueueStore_AtomicOwnershipAndInvalidCleanupAcrossHandles(t *testing.T) {
	cs, err := telemetry.OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()
	st1, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager 1: %v", err)
	}
	defer st1.Close()
	st2, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager 2: %v", err)
	}
	defer st2.Close()

	id := autoreview.ReviewRecordID("tree-db/treedb", 42, testSHA('a'))
	base := makeTestQueueItem("tree-db/treedb", 42, testSHA('a'), autoreview.ReviewPriorityNormal, 0)
	base.BaseSHA = testSHA('b')

	// 1. RequireAbsent + AllocateEnqueueSeq succeeds once, then rejects concurrent insert from handle 2.
	p1, written, err := st1.UpsertQueueItemWithOptions(base, autoreview.QueueUpsertOptions{
		AllocateEnqueueSeq: true,
		RequireAbsent:      true,
	})
	if err != nil || !written || p1.EnqueueSeq == 0 {
		t.Fatalf("initial RequireAbsent upsert = (%+v, %v, %v), want written with seq > 0", p1, written, err)
	}
	conflict := base
	conflict.Priority = autoreview.ReviewPriorityHigh
	if _, _, err := st2.UpsertQueueItemWithOptions(conflict, autoreview.QueueUpsertOptions{
		AllocateEnqueueSeq: true,
		RequireAbsent:      true,
	}); !errors.Is(err, autoreview.ErrQueueOwnershipMismatch) {
		t.Fatalf("second RequireAbsent err = %v, want ErrQueueOwnershipMismatch", err)
	}

	// 2. RequireExpectedSeq updates matching seq and rejects stale seq after handle 2 replaces it.
	repl := p1
	repl.Priority = autoreview.ReviewPriorityHigh
	repl.PriorityOverride = true
	repl.ForceRetryFailed = true
	p2, written, err := st2.UpsertQueueItemWithOptions(repl, autoreview.QueueUpsertOptions{
		AllocateEnqueueSeq: true,
		RequireExpectedSeq: true,
		ExpectedSeq:        p1.EnqueueSeq,
	})
	if err != nil || !written || p2.EnqueueSeq <= p1.EnqueueSeq {
		t.Fatalf("handle 2 seq replacement = (%+v, %v, %v), want newer seq", p2, written, err)
	}
	stale := p1
	stale.DeferredUntil = 999999
	stale.IsPersistedRetry = true
	if _, _, err := st1.UpsertQueueItemWithOptions(stale, autoreview.QueueUpsertOptions{
		RequireExpectedSeq: true,
		ExpectedSeq:        p1.EnqueueSeq,
	}); !errors.Is(err, autoreview.ErrQueueOwnershipMismatch) {
		t.Fatalf("stale RequireExpectedSeq err = %v, want ErrQueueOwnershipMismatch", err)
	}

	// 3. Owned disarm, fenced RecordCanceledIfAbsent, and exact delete reject stale seq and preserve p2.
	if _, err := st1.DisarmQueueItemForceRetryOwned(id, p1.EnqueueSeq); !errors.Is(err, autoreview.ErrQueueOwnershipMismatch) {
		t.Fatalf("DisarmQueueItemForceRetryOwned(stale) err = %v, want ErrQueueOwnershipMismatch", err)
	}
	if _, _, err := st1.RecordCanceledIfAbsent("tree-db/treedb", 42, testSHA('a'), autoreview.ClaimOptions{
		Mode:                 "shadow",
		RequireQueueItemSeq:  true,
		ExpectedQueueItemSeq: p1.EnqueueSeq,
	}); !errors.Is(err, autoreview.ErrQueueOwnershipMismatch) {
		t.Fatalf("RecordCanceledIfAbsent(stale) err = %v, want ErrQueueOwnershipMismatch", err)
	}
	if _, err := st1.DeleteQueueItemIfSeqExact(id, p1.EnqueueSeq); !errors.Is(err, autoreview.ErrQueueOwnershipMismatch) {
		t.Fatalf("DeleteQueueItemIfSeqExact(stale) err = %v, want ErrQueueOwnershipMismatch", err)
	}
	cur, ok, err := st2.GetQueueItem(id)
	if err != nil || !ok || cur.EnqueueSeq != p2.EnqueueSeq || !cur.ForceRetryFailed || cur.IsPersistedRetry {
		t.Fatalf("stale handle 1 calls mutated p2: ok=%v err=%v cur=%+v", ok, err, cur)
	}
	if _, okRec, err := st2.Get(id); err != nil || okRec {
		t.Fatalf("fenced RecordCanceledIfAbsent unexpectedly wrote tombstone: ok=%v err=%v", okRec, err)
	}

	// 4. DeleteQueueItemIfInvalid leaves valid replacement untouched, and deletes genuinely invalid row.
	if deleted, err := st1.DeleteQueueItemIfInvalid(id, func(it autoreview.QueueItem) bool {
		return it.BaseSHA == "bad"
	}); err != nil || deleted {
		t.Fatalf("DeleteQueueItemIfInvalid(valid replacement) = (%v, %v), want (false, nil)", deleted, err)
	}
	qCol, err := cs.CollectionManager().OpenCollection(autoreview.ColAutoReviewQueue)
	if err != nil {
		t.Fatalf("OpenCollection queue: %v", err)
	}
	badID := autoreview.ReviewRecordID("tree-db/treedb", 99, testSHA('c'))
	badRaw, err := jsoncodec.Marshal(autoreview.QueueItem{
		ID: badID, Repo: "tree-db/treedb", PRNumber: 99, HeadSHA: testSHA('c'), BaseSHA: "not-a-sha", Priority: autoreview.ReviewPriorityNormal,
	})
	if err != nil {
		t.Fatalf("Marshal bad item: %v", err)
	}
	if _, err := doccodec.UpsertJSON(qCol, []byte(badID), badRaw); err != nil {
		t.Fatalf("UpsertJSON bad item: %v", err)
	}
	if err := cs.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable bad item: %v", err)
	}
	if deleted, err := st1.DeleteQueueItemIfInvalid(badID, func(it autoreview.QueueItem) bool {
		return !autoreview.IsValidCommitSHA(it.BaseSHA)
	}); err != nil || !deleted {
		t.Fatalf("DeleteQueueItemIfInvalid(malformed) = (%v, %v), want (true, nil)", deleted, err)
	}
	if _, okBad, err := st2.GetQueueItem(badID); err != nil || okBad {
		t.Fatalf("malformed row survived DeleteQueueItemIfInvalid: ok=%v err=%v", okBad, err)
	}

	// 5. RequireUnchanged catches concurrent pin/priority mutations that keep EnqueueSeq identical.
	snapP2, ok, err := st1.GetQueueItem(id)
	if err != nil || !ok {
		t.Fatalf("GetQueueItem(id): ok=%v err=%v", ok, err)
	}
	promotedP2, err := st2.PromoteQueueItemTopIfSeq(id, snapP2.EnqueueSeq)
	if err != nil || !promotedP2.PinnedTop || promotedP2.PinSeq == 0 {
		t.Fatalf("PromoteQueueItemTopIfSeq: item=%+v err=%v", promotedP2, err)
	}
	staleOverwrite := snapP2
	staleOverwrite.Force = true
	if _, _, err := st1.UpsertQueueItemWithOptions(staleOverwrite, autoreview.QueueUpsertOptions{
		RequireExpectedSeq: true,
		ExpectedSeq:        snapP2.EnqueueSeq,
		RequireUnchanged:   &snapP2,
	}); !errors.Is(err, autoreview.ErrQueueOwnershipMismatch) {
		t.Fatalf("UpsertQueueItemWithOptions(RequireUnchanged after pin) err = %v, want ErrQueueOwnershipMismatch", err)
	}

	// 6. PromoteQueueItemTopIfSeq / UpdateQueueItemPriorityIfSeq reject stale seq.
	if _, err := st1.PromoteQueueItemTopIfSeq(id, p1.EnqueueSeq); !errors.Is(err, autoreview.ErrQueueOwnershipMismatch) {
		t.Fatalf("PromoteQueueItemTopIfSeq(stale) err = %v, want ErrQueueOwnershipMismatch", err)
	}
	if _, err := st1.UpdateQueueItemPriorityIfSeq(id, autoreview.ReviewPriorityLow, true, p1.EnqueueSeq); !errors.Is(err, autoreview.ErrQueueOwnershipMismatch) {
		t.Fatalf("UpdateQueueItemPriorityIfSeq(stale) err = %v, want ErrQueueOwnershipMismatch", err)
	}

	// 7. RequireQueueItemAbsent fences MarkResult/RecordCanceledIfAbsent against concurrent queue row.
	if _, _, err := st1.RecordCanceledIfAbsent("tree-db/treedb", 42, testSHA('a'), autoreview.ClaimOptions{
		Mode:                   "shadow",
		RequireQueueItemAbsent: true,
	}); !errors.Is(err, autoreview.ErrQueueOwnershipMismatch) {
		t.Fatalf("RecordCanceledIfAbsent(RequireQueueItemAbsent with existing row) err = %v, want ErrQueueOwnershipMismatch", err)
	}

	// 8. ListQueueItemsTolerant isolates undecodable JSON rows and sequence reconciliation still succeeds.
	corruptID := autoreview.ReviewRecordID("tree-db/treedb", 777, testSHA('d'))
	if _, err := doccodec.UpsertJSON(qCol, []byte(corruptID), []byte(`{"id":"bad","enqueue_seq":999,"pr_number":"not-an-int"}`)); err != nil {
		t.Fatalf("UpsertJSON corrupt row: %v", err)
	}
	if err := cs.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable corrupt row: %v", err)
	}
	healthy, corruptIDs, err := st1.ListQueueItemsTolerant()
	if err != nil {
		t.Fatalf("ListQueueItemsTolerant: %v", err)
	}
	if len(healthy) != 1 || healthy[0].ID != id {
		t.Fatalf("ListQueueItemsTolerant healthy = %+v, want only %s", healthy, id)
	}
	if len(corruptIDs) != 1 || corruptIDs[0] != corruptID {
		t.Fatalf("ListQueueItemsTolerant corruptIDs = %+v, want [%s]", corruptIDs, corruptID)
	}
	// Sequence reconciliation MUST survive the corrupt row and still honor its numeric enqueue_seq high-water mark.
	st3, err := autoreview.OpenOnManager(cs.CollectionManager(), cs.SyncDurable, cs.WriteMutex())
	if err != nil {
		t.Fatalf("OpenOnManager 3: %v", err)
	}
	defer st3.Close()
	nextSeq, err := st3.NextEnqueueSeq()
	if err != nil || nextSeq < 1000 {
		t.Fatalf("NextEnqueueSeq with corrupt row = (%d, %v), want >= 1000", nextSeq, err)
	}
	if deleted, err := st1.DeleteQueueItemIfInvalid(corruptID, func(autoreview.QueueItem) bool { return false }); err != nil || !deleted {
		t.Fatalf("DeleteQueueItemIfInvalid(undecodable) = (%v, %v), want (true, nil)", deleted, err)
	}
}
