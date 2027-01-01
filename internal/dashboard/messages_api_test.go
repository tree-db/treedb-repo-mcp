package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type testMessagesListResponse struct {
	Messages []coord.MessageRecord `json:"messages"`
	Summary  messageSummary        `json:"summary"`
	Total    int                   `json:"total"`
	Offset   int                   `json:"offset"`
	Limit    int                   `json:"limit"`
	HasMore  bool                  `json:"has_more"`
}

func TestMessagesAPI_NilCoordServiceReturnsZeroPagination(t *testing.T) {
	h := NewStandalone(nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/messages?limit=50&offset=5", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/messages (nil coord) status=%d body=%s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw response: %v", err)
	}
	msgs, ok := raw["messages"].([]any)
	if !ok || len(msgs) != 0 {
		t.Fatalf("expected empty JSON array messages, got %#v", raw["messages"])
	}
	for _, k := range []string{"total", "offset", "limit"} {
		if raw[k] != float64(0) {
			t.Fatalf("%s=%v, want 0", k, raw[k])
		}
	}
	if raw["has_more"] != false {
		t.Fatalf("has_more=%v, want false", raw["has_more"])
	}
}

func TestMessagesAPI_PaginationFiltersAndClamping(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	ctx := context.Background()
	svc := h.coordService()
	now := time.Now().UTC().Truncate(time.Second)

	// Old message 45 days ago (> 30d MaxMessageTTLSec).
	svc.SetNowFunc(func() time.Time { return now.Add(-45 * 24 * time.Hour) })
	oldMsg, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Repo:        "tree-db/alpha",
		Subject:     "ArchivedNote",
		Body:        "Deep archive needle-45d",
		TTLSec:      7 * 86400,
	})
	if err != nil {
		t.Fatalf("SendMessage oldMsg: %v", err)
	}

	// Recent messages.
	svc.SetNowFunc(func() time.Time { return now.Add(-3 * time.Minute) })
	m1, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "Alice",
		ToAgentID:   "Bob",
		Repo:        "tree-db/alpha",
		Priority:    "high",
		Subject:     "SubjOne",
		Body:        "BodyTwo details",
	})
	if err != nil {
		t.Fatalf("SendMessage m1: %v", err)
	}

	svc.SetNowFunc(func() time.Time { return now.Add(-2 * time.Minute) })
	m2, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "Bob",
		ToAgentID:   "Carol",
		Repo:        "tree-db/alpha",
		Priority:    "normal",
		Subject:     "Relay",
		Body:        "Bob to Carol",
	})
	if err != nil {
		t.Fatalf("SendMessage m2: %v", err)
	}

	svc.SetNowFunc(func() time.Time { return now.Add(-1 * time.Minute) })
	m3, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "Carol",
		ToAgentID:   "*",
		Repo:        "tree-db/beta",
		Priority:    "urgent",
		Subject:     "Fleet broadcast",
		Body:        "All hands",
	})
	if err != nil {
		t.Fatalf("SendMessage m3: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return now })

	get := func(path string) (testMessagesListResponse, map[string]any) {
		t.Helper()
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		if !strings.Contains(path, "include_total=") {
			path += sep + "include_total=true"
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var resp testMessagesListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode raw %s: %v", path, err)
		}
		return resp, raw
	}

	// Default limit=100, offset=0, active messages only (3).
	p0, _ := get("/api/messages")
	if p0.Total != 3 || p0.Offset != 0 || p0.Limit != 100 || p0.HasMore || len(p0.Messages) != 3 {
		t.Fatalf("default /api/messages = %+v", p0)
	}
	if p0.Messages[0].ID != m3.ID || p0.Messages[1].ID != m2.ID || p0.Messages[2].ID != m1.ID {
		t.Fatalf("unexpected order: %s, %s, %s", p0.Messages[0].ID, p0.Messages[1].ID, p0.Messages[2].ID)
	}

	// Limit clamping: >200 clamps to 200; <=0 or malformed defaults to 100.
	pClampHigh, _ := get("/api/messages?limit=999")
	if pClampHigh.Limit != 200 {
		t.Fatalf("limit=999 returned limit=%d, want 200", pClampHigh.Limit)
	}
	pClamp250, _ := get("/api/messages?limit=250")
	if pClamp250.Limit != 200 {
		t.Fatalf("limit=250 returned limit=%d, want 200", pClamp250.Limit)
	}
	for _, bad := range []string{"0", "-5", "abc"} {
		pBad, _ := get("/api/messages?limit=" + bad)
		if pBad.Limit != 100 {
			t.Fatalf("limit=%s returned limit=%d, want 100", bad, pBad.Limit)
		}
	}

	// Offset clamping & pagination past total never emits JSON null for messages.
	pNegOff, _ := get("/api/messages?offset=-7&limit=2")
	if pNegOff.Offset != 0 || pNegOff.Limit != 2 || pNegOff.Total != 3 || !pNegOff.HasMore || len(pNegOff.Messages) != 2 {
		t.Fatalf("offset=-7&limit=2 = %+v", pNegOff)
	}
	pPage2, _ := get("/api/messages?offset=2&limit=2")
	if pPage2.Offset != 2 || pPage2.Limit != 2 || pPage2.Total != 3 || pPage2.HasMore || len(pPage2.Messages) != 1 || pPage2.Messages[0].ID != m1.ID {
		t.Fatalf("offset=2&limit=2 = %+v", pPage2)
	}
	pPast, rawPast := get("/api/messages?offset=99&limit=2")
	if pPast.Total != 3 || pPast.Offset != 99 || pPast.Limit != 2 || pPast.HasMore || len(pPast.Messages) != 0 {
		t.Fatalf("offset=99 = %+v", pPast)
	}
	if arr, ok := rawPast["messages"].([]any); !ok || len(arr) != 0 {
		t.Fatalf("offset>=total must encode messages as JSON [], got %#v", rawPast["messages"])
	}

	// Sender filter.
	pSender, _ := get("/api/messages?sender=%20alice%20")
	if pSender.Total != 1 || len(pSender.Messages) != 1 || pSender.Messages[0].ID != m1.ID {
		t.Fatalf("sender=alice got %+v, want [%s]", pSender, m1.ID)
	}

	// Participant filter excludes unrelated broadcasts (m3).
	pPart, _ := get("/api/messages?participant=%20BOB%20")
	if pPart.Total != 2 || len(pPart.Messages) != 2 || pPart.Messages[0].ID != m2.ID || pPart.Messages[1].ID != m1.ID {
		t.Fatalf("participant=BOB got %+v, want [%s, %s]", pPart, m2.ID, m1.ID)
	}

	// Broadcast filter accepts trimmed case-insensitive "true" or "1".
	for _, val := range []string{"true", "TRUE", "1", "%201%20"} {
		pBcast, _ := get("/api/messages?broadcast=" + val)
		if pBcast.Total != 1 || len(pBcast.Messages) != 1 || pBcast.Messages[0].ID != m3.ID {
			t.Fatalf("broadcast=%s got %+v, want [%s]", val, pBcast, m3.ID)
		}
	}
	for _, val := range []string{"false", "0", "yes"} {
		pNoBcast, _ := get("/api/messages?broadcast=" + val)
		if pNoBcast.Total != 3 {
			t.Fatalf("broadcast=%s expected unfiltered total=3, got %d", val, pNoBcast.Total)
		}
	}

	// Full-history search beyond 30d when include_expired=true.
	pOld, _ := get("/api/messages?include_expired=true&q=needle-45d")
	if pOld.Total != 1 || len(pOld.Messages) != 1 || pOld.Messages[0].ID != oldMsg.ID {
		t.Fatalf("include_expired=true&q=needle-45d got %+v, want [%s]", pOld, oldMsg.ID)
	}
	// window=all with include_expired=true returns all 4 messages (including 45d-old);
	// window=24h with include_expired=true stays bounded to the 3 recent messages.
	pAllWin, _ := get("/api/messages?include_expired=true&window=all")
	if pAllWin.Total != 4 || len(pAllWin.Messages) != 4 {
		t.Fatalf("include_expired=true&window=all got total=%d len=%d, want 4", pAllWin.Total, len(pAllWin.Messages))
	}
	p24hWin, _ := get("/api/messages?include_expired=true&window=24h")
	if p24hWin.Total != 3 || len(p24hWin.Messages) != 3 {
		t.Fatalf("include_expired=true&window=24h got total=%d len=%d, want 3", p24hWin.Total, len(p24hWin.Messages))
	}

	// Per-field query rejects cross-field concatenation.
	pCross, _ := get("/api/messages?q=SubjOne+BodyTwo")
	if pCross.Total != 0 || len(pCross.Messages) != 0 {
		t.Fatalf("expected cross-field q not to match, got %+v", pCross)
	}
}

func TestMessagesAPI_PreserveRootOptInAndInboxBranchUntouched(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	ctx := context.Background()
	svc := h.coordService()

	root, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "worker-x",
		Subject:     "Root subject",
		Body:        "Original root",
	})
	if err != nil {
		t.Fatalf("SendMessage root: %v", err)
	}
	for i := 0; i < 6; i++ {
		if _, err := svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "worker-x",
			ToAgentID:   "owner",
			ThreadID:    root.ID,
			Body:        fmt.Sprintf("reply %d", i),
		}); err != nil {
			t.Fatalf("SendMessage reply %d: %v", i, err)
		}
	}

	hasRoot := func(msgs []coord.MessageRecord) bool {
		for _, m := range msgs {
			if m.ID == root.ID {
				return true
			}
		}
		return false
	}

	// When thread_id is set and preserve_root is omitted -> preserves root by default
	// for backward compatibility with existing API clients.
	recDef := httptest.NewRecorder()
	h.ServeHTTP(recDef, httptest.NewRequest(http.MethodGet, "/api/messages?thread_id="+root.ID+"&limit=3&include_total=true", nil))
	if recDef.Code != http.StatusOK {
		t.Fatalf("GET default thread status=%d body=%s", recDef.Code, recDef.Body.String())
	}
	var defPres testMessagesListResponse
	if err := json.Unmarshal(recDef.Body.Bytes(), &defPres); err != nil {
		t.Fatalf("decode default thread: %v", err)
	}
	if defPres.Total != 7 || len(defPres.Messages) != 3 || !defPres.HasMore || defPres.Messages[0].ID != root.ID {
		t.Fatalf("default thread_id without preserve_root should preserve root at index 0: %+v", defPres)
	}

	// Explicit preserve_root=false / 0 opts into strict newest-first ordering (displacing root past limit=3).
	for _, flag := range []string{"false", "0", "%20FALSE%20"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/messages?thread_id="+root.ID+"&limit=3&include_total=true&preserve_root="+flag, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET preserve_root=%s status=%d body=%s", flag, rec.Code, rec.Body.String())
		}
		var noPres testMessagesListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &noPres); err != nil {
			t.Fatalf("decode preserve_root=%s: %v", flag, err)
		}
		if noPres.Total != 7 || len(noPres.Messages) != 3 || !noPres.HasMore || hasRoot(noPres.Messages) {
			t.Fatalf("preserve_root=%s should displace root: %+v", flag, noPres)
		}
	}

	// With preserve_root=true (and =1) at offset=0 -> root is promoted to index 0,
	// and walking all pages via offset recovers every message with zero drops and zero duplicates.
	for _, flag := range []string{"true", "1", "%20TRUE%20"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/messages?thread_id="+root.ID+"&limit=3&include_total=true&preserve_root="+flag, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET preserve_root=%s status=%d", flag, rec.Code)
		}
		var pres testMessagesListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pres); err != nil {
			t.Fatalf("decode preserve_root=%s: %v", flag, err)
		}
		if pres.Total != 7 || len(pres.Messages) != 3 || !pres.HasMore || pres.Messages[0].ID != root.ID {
			t.Fatalf("preserve_root=%s should promote root to index 0: %+v", flag, pres)
		}
	}

	// Walk full thread pagination with preserve_root=true&limit=2 (4 pages covering 7 unique messages).
	seen := make(map[string]struct{}, 7)
	for offset := 0; ; {
		recPage := httptest.NewRecorder()
		h.ServeHTTP(recPage, httptest.NewRequest(http.MethodGet,
			fmt.Sprintf("/api/messages?thread_id=%s&limit=2&offset=%d&include_total=true&preserve_root=true", root.ID, offset), nil))
		if recPage.Code != http.StatusOK {
			t.Fatalf("GET preserve_root page offset=%d status=%d", offset, recPage.Code)
		}
		var pg testMessagesListResponse
		if err := json.Unmarshal(recPage.Body.Bytes(), &pg); err != nil {
			t.Fatalf("decode preserve_root page offset=%d: %v", offset, err)
		}
		if pg.Total != 7 || pg.Offset != offset || pg.Limit != 2 {
			t.Fatalf("unexpected page metadata at offset=%d: %+v", offset, pg)
		}
		if offset == 0 && (len(pg.Messages) == 0 || pg.Messages[0].ID != root.ID) {
			t.Fatalf("expected root at page 0 index 0, got %+v", pg.Messages)
		}
		if offset > 0 && hasRoot(pg.Messages) {
			t.Fatalf("expected root NOT to be duplicated at offset=%d, got %+v", offset, pg.Messages)
		}
		for _, m := range pg.Messages {
			if _, dup := seen[m.ID]; dup {
				t.Fatalf("duplicate message %s across preserve_root pages", m.ID)
			}
			seen[m.ID] = struct{}{}
		}
		if !pg.HasMore {
			break
		}
		offset += len(pg.Messages)
	}
	if len(seen) != 7 {
		t.Fatalf("expected all 7 unique thread messages via preserve_root pagination, got %d", len(seen))
	}

	// With preserve_root=true and offset>0 -> root is NOT duplicated into the offset slice.
	recOff := httptest.NewRecorder()
	h.ServeHTTP(recOff, httptest.NewRequest(http.MethodGet, "/api/messages?thread_id="+root.ID+"&limit=3&offset=1&include_total=true&preserve_root=true", nil))
	if recOff.Code != http.StatusOK {
		t.Fatalf("GET offset>0 status=%d", recOff.Code)
	}
	var offResp testMessagesListResponse
	if err := json.Unmarshal(recOff.Body.Bytes(), &offResp); err != nil {
		t.Fatalf("decode offset>0: %v", err)
	}
	if offResp.Total != 7 || offResp.Offset != 1 || len(offResp.Messages) != 3 || !offResp.HasMore || hasRoot(offResp.Messages) {
		t.Fatalf("preserve_root=true with offset=1 must not include root: %+v", offResp)
	}

	// inbox=true branch remains untouched (supports limit<=500 and returns agent_id/unread_count/messages/summary).
	recInbox := httptest.NewRecorder()
	h.ServeHTTP(recInbox, httptest.NewRequest(http.MethodGet, "/api/messages?agent_id=worker-x&inbox=true&limit=500", nil))
	if recInbox.Code != http.StatusOK {
		t.Fatalf("GET inbox=true status=%d body=%s", recInbox.Code, recInbox.Body.String())
	}
	var rawInbox map[string]any
	if err := json.Unmarshal(recInbox.Body.Bytes(), &rawInbox); err != nil {
		t.Fatalf("decode inbox=true: %v", err)
	}
	if rawInbox["agent_id"] != "worker-x" || rawInbox["unread_count"] != float64(1) {
		t.Fatalf("unexpected inbox response: %#v", rawInbox)
	}
	if _, hasTotal := rawInbox["total"]; hasTotal {
		t.Fatalf("expected inbox=true response contract untouched (no total field), got %#v", rawInbox)
	}
	if !strings.Contains(recInbox.Body.String(), root.ID) {
		t.Fatalf("expected inbox=true to include root message %s, body=%s", root.ID, recInbox.Body.String())
	}
}

func TestMessagesAPI_ContextCancellationAndStorageErrors(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	// 1. Canceled request context -> HTTP 408 Request Timeout (never 200).
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	recCanceled := httptest.NewRecorder()
	h.ServeHTTP(recCanceled, httptest.NewRequest(http.MethodGet, "/api/messages?include_expired=true", nil).WithContext(canceledCtx))
	if recCanceled.Code != http.StatusRequestTimeout {
		t.Fatalf("canceled GET /api/messages status=%d body=%s, want 408", recCanceled.Code, recCanceled.Body.String())
	}

	// 2. Deadline-exceeded request context -> HTTP 504 Gateway Timeout (never 200).
	deadlineCtx, expireCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expireCancel()
	recDeadline := httptest.NewRecorder()
	h.ServeHTTP(recDeadline, httptest.NewRequest(http.MethodGet, "/api/messages?include_expired=true", nil).WithContext(deadlineCtx))
	if recDeadline.Code != http.StatusGatewayTimeout {
		t.Fatalf("deadline GET /api/messages status=%d body=%s, want 504", recDeadline.Code, recDeadline.Body.String())
	}

	// 3. Storage failure on closed underlying store while coordSvc remains open -> HTTP 500 (never 200).
	st, err := store.Open(config.Config{DataDir: filepath.Join(t.TempDir(), "mem")}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		_ = st.Close()
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	hErr := NewStandalone(nil, coordSvc)
	// Close underlying store directly to induce a storage error during ListMessagesPage.
	_ = st.Close()
	recErr := httptest.NewRecorder()
	hErr.ServeHTTP(recErr, httptest.NewRequest(http.MethodGet, "/api/messages?include_expired=true", nil))
	if recErr.Code != http.StatusInternalServerError {
		t.Fatalf("storage-error GET /api/messages status=%d body=%s, want 500", recErr.Code, recErr.Body.String())
	}
}

func TestMessagesAPI_NoRepoFilterAppliedBeforePaginationAndRejectsConflict(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	ctx := context.Background()
	svc := h.coordService()
	base := time.Now().UTC().Truncate(time.Second)

	svc.SetNowFunc(func() time.Time { return base.Add(-10 * time.Second) })
	emptyRoot, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "*",
		ThreadID:    "shared-release",
		Subject:     "Fleet release",
		Body:        "Repositoryless message",
	})
	if err != nil {
		t.Fatalf("SendMessage emptyRoot: %v", err)
	}
	for i := 0; i < 4; i++ {
		ts := base.Add(time.Duration(-5+i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		if _, err := svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "worker",
			ToAgentID:   "owner",
			Repo:        "tree-db/alpha",
			ThreadID:    "shared-release",
			Subject:     fmt.Sprintf("Alpha release %d", i),
			Body:        "Scoped message",
		}); err != nil {
			t.Fatalf("SendMessage alpha %d: %v", i, err)
		}
	}
	svc.SetNowFunc(func() time.Time { return base })

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/messages?thread_id=shared-release&no_repo=true&include_expired=true&include_total=true&limit=2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET no_repo=true status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp testMessagesListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Total != 1 || resp.HasMore || len(resp.Messages) != 1 || resp.Messages[0].ID != emptyRoot.ID {
		t.Fatalf("no_repo=true page = %+v, want [%s] total=1", resp, emptyRoot.ID)
	}

	// Conflicting repo + no_repo=true -> HTTP 400.
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/api/messages?repo=tree-db/alpha&no_repo=true", nil))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("GET repo+no_repo=true status=%d body=%s, want 400", recBad.Code, recBad.Body.String())
	}

	// Inbox mode rejects both no_repo=true and conflicting repo+no_repo=true instead of silently ignoring them.
	recInboxNoRepo := httptest.NewRecorder()
	h.ServeHTTP(recInboxNoRepo, httptest.NewRequest(http.MethodGet, "/api/messages?agent_id=bob&inbox=true&no_repo=true", nil))
	if recInboxNoRepo.Code != http.StatusBadRequest {
		t.Fatalf("GET inbox+no_repo=true status=%d body=%s, want 400", recInboxNoRepo.Code, recInboxNoRepo.Body.String())
	}
	recInboxConflict := httptest.NewRecorder()
	h.ServeHTTP(recInboxConflict, httptest.NewRequest(http.MethodGet, "/api/messages?agent_id=bob&inbox=true&repo=tree-db/alpha&no_repo=true", nil))
	if recInboxConflict.Code != http.StatusBadRequest {
		t.Fatalf("GET inbox+repo+no_repo=true status=%d body=%s, want 400", recInboxConflict.Code, recInboxConflict.Body.String())
	}
}

func TestMessagesAPI_IncludeTotalFalseBestEffortFeedAndArchiveCorruption(t *testing.T) {
	st, err := store.Open(config.Config{DataDir: filepath.Join(t.TempDir(), "mem")}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Insert an unreadable/corrupt old row (45d ago) directly into ColAgentMessages.
	msgCol, err := st.Manager().OpenCollection(coord.ColAgentMessages)
	if err != nil {
		t.Fatalf("OpenCollection: %v", err)
	}
	oldBadTS := now.Add(-45 * 24 * time.Hour).Unix()
	if _, err := doccodec.InsertJSON(msgCol, []byte("corrupt-old-row"), []byte(fmt.Sprintf(`{"id":"corrupt-old-row","created_at":%d,"ack_count":"not-an-int"}`, oldBadTS))); err != nil {
		t.Fatalf("InsertJSON corrupt-old-row: %v", err)
	}

	// Send 3 fresh readable messages.
	var sent []coord.MessageRecord
	for i := 0; i < 3; i++ {
		ts := now.Add(-time.Duration(10-i) * time.Minute)
		coordSvc.SetNowFunc(func() time.Time { return ts })
		rec, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/feed",
			Subject:     fmt.Sprintf("fresh-%d", i),
			Body:        "readable",
		})
		if err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		sent = append(sent, rec)
	}
	coordSvc.SetNowFunc(func() time.Time { return now })
	h := NewStandalone(nil, coordSvc)

	// 1. Feed request (include_total=false, limit=2) MUST return HTTP 200 with 2 newest
	// readable rows, has_more=true, and omit total — unaffected by corrupt-old-row!
	recFeed := httptest.NewRecorder()
	h.ServeHTTP(recFeed, httptest.NewRequest(http.MethodGet, "/api/messages?limit=2&include_total=false", nil))
	if recFeed.Code != http.StatusOK {
		t.Fatalf("GET include_total=false&limit=2 status=%d body=%s, want 200", recFeed.Code, recFeed.Body.String())
	}
	var rawFeed map[string]any
	if err := json.Unmarshal(recFeed.Body.Bytes(), &rawFeed); err != nil {
		t.Fatalf("decode rawFeed: %v", err)
	}
	if _, hasTotal := rawFeed["total"]; hasTotal {
		t.Fatalf("include_total=false must omit total, got %#v", rawFeed["total"])
	}
	var feedResp testMessagesListResponse
	if err := json.Unmarshal(recFeed.Body.Bytes(), &feedResp); err != nil {
		t.Fatalf("decode feedResp: %v", err)
	}
	if !feedResp.HasMore || len(feedResp.Messages) != 2 || feedResp.Messages[0].ID != sent[2].ID || feedResp.Messages[1].ID != sent[1].ID {
		t.Fatalf("feed limit=2 = %+v, want [%s %s] has_more=true", feedResp, sent[2].ID, sent[1].ID)
	}

	// 2. Feed request scanning across the corrupt row (limit=10, include_total=false) STILL
	// returns HTTP 200 with all 3 readable messages and has_more=false!
	recFeedAll := httptest.NewRecorder()
	h.ServeHTTP(recFeedAll, httptest.NewRequest(http.MethodGet, "/api/messages?limit=10&include_total=false", nil))
	if recFeedAll.Code != http.StatusOK {
		t.Fatalf("GET include_total=false&limit=10 status=%d body=%s, want 200", recFeedAll.Code, recFeedAll.Body.String())
	}
	var feedAll testMessagesListResponse
	if err := json.Unmarshal(recFeedAll.Body.Bytes(), &feedAll); err != nil {
		t.Fatalf("decode feedAll: %v", err)
	}
	if feedAll.HasMore || len(feedAll.Messages) != 3 {
		t.Fatalf("feed limit=10 = %+v, want 3 readable messages has_more=false", feedAll)
	}

	// 3. Explicit strict exact pagination request (include_total=true) reports HTTP 500 on corrupt-old-row,
	// while omitted include_total stays backward-compatible best-effort.
	recOmitted := httptest.NewRecorder()
	h.ServeHTTP(recOmitted, httptest.NewRequest(http.MethodGet, "/api/messages?limit=10", nil))
	if recOmitted.Code != http.StatusOK {
		t.Fatalf("omitted include_total GET /api/messages with corrupt row status=%d body=%s, want 200", recOmitted.Code, recOmitted.Body.String())
	}
	recStrict := httptest.NewRecorder()
	h.ServeHTTP(recStrict, httptest.NewRequest(http.MethodGet, "/api/messages?limit=10&include_total=true", nil))
	if recStrict.Code != http.StatusInternalServerError {
		t.Fatalf("strict GET /api/messages?include_total=true with corrupt row status=%d body=%s, want 500", recStrict.Code, recStrict.Body.String())
	}

	// 4. Indexed scan error MUST reach the dashboard handler as HTTP 500 even when
	// the collection is open and a full scan would succeed (never fall back to full scan).
	coordSvc.SetIndexPostingErrorHookForTest(func(index string, visits int) error {
		if index == "created_at" && visits == 1 {
			return fmt.Errorf("simulated index scan failure")
		}
		return nil
	})
	recIdxErr := httptest.NewRecorder()
	h.ServeHTTP(recIdxErr, httptest.NewRequest(http.MethodGet, "/api/messages?limit=2&include_total=false", nil))
	coordSvc.SetIndexPostingErrorHookForTest(nil)
	if recIdxErr.Code != http.StatusInternalServerError {
		t.Fatalf("indexed scan error GET include_total=false status=%d body=%s, want 500", recIdxErr.Code, recIdxErr.Body.String())
	}

	// 5. Isolated document read error is skipped best-effort by include_total=false
	// (returning readable rows sent[1], sent[0]), while strict include_total=true fails with 500.
	coordSvc.SetMessageReadErrorHookForTest(func(id []byte) error {
		if string(id) == sent[2].ID {
			return fmt.Errorf("simulated document read failure")
		}
		return nil
	})
	recDocErr := httptest.NewRecorder()
	h.ServeHTTP(recDocErr, httptest.NewRequest(http.MethodGet, "/api/messages?limit=2&include_total=false", nil))
	if recDocErr.Code != http.StatusOK {
		coordSvc.SetMessageReadErrorHookForTest(nil)
		t.Fatalf("isolated doc read error GET include_total=false status=%d body=%s, want 200", recDocErr.Code, recDocErr.Body.String())
	}
	var docSkipResp testMessagesListResponse
	if err := json.Unmarshal(recDocErr.Body.Bytes(), &docSkipResp); err != nil {
		coordSvc.SetMessageReadErrorHookForTest(nil)
		t.Fatalf("decode docSkipResp: %v", err)
	}
	if docSkipResp.HasMore || len(docSkipResp.Messages) != 2 || docSkipResp.Messages[0].ID != sent[1].ID || docSkipResp.Messages[1].ID != sent[0].ID {
		coordSvc.SetMessageReadErrorHookForTest(nil)
		t.Fatalf("isolated doc read error GET include_total=false = %+v, want [%s, %s] has_more=false", docSkipResp, sent[1].ID, sent[0].ID)
	}
	recDocStrict := httptest.NewRecorder()
	h.ServeHTTP(recDocStrict, httptest.NewRequest(http.MethodGet, "/api/messages?limit=2&include_total=true", nil))
	coordSvc.SetMessageReadErrorHookForTest(nil)
	if recDocStrict.Code != http.StatusInternalServerError {
		t.Fatalf("isolated doc read error GET include_total=true status=%d body=%s, want 500", recDocStrict.Code, recDocStrict.Body.String())
	}

	// 6. Store-level failure (closed underlying store) STILL returns HTTP 500 even with include_total=false.
	_ = st.Close()
	recClosed := httptest.NewRecorder()
	h.ServeHTTP(recClosed, httptest.NewRequest(http.MethodGet, "/api/messages?limit=10&include_total=false", nil))
	if recClosed.Code != http.StatusInternalServerError {
		t.Fatalf("closed store GET include_total=false status=%d body=%s, want 500", recClosed.Code, recClosed.Body.String())
	}
}

func TestMessagesAPI_DiscoverReposSingleRequestAndValidation(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	ctx := context.Background()
	svc := h.coordService()
	base := time.Now().UTC().Truncate(time.Second)

	svc.SetNowFunc(func() time.Time { return base.Add(-120 * time.Second) })
	oldB, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "worker-b",
		ToAgentID:   "owner",
		Repo:        "org/beta",
		ThreadID:    "api-disc-th",
		Subject:     "Old beta",
		Body:        "older repo B",
	})
	if err != nil {
		t.Fatalf("SendMessage beta: %v", err)
	}
	for i := 0; i < 4; i++ {
		ts := base.Add(time.Duration(-40+i*5) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		if _, err := svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "worker-a",
			ToAgentID:   "owner",
			Repo:        "org/alpha",
			ThreadID:    "api-disc-th",
			Subject:     "Alpha",
			Body:        fmt.Sprintf("alpha-%d", i),
		}); err != nil {
			t.Fatalf("SendMessage alpha %d: %v", i, err)
		}
	}
	svc.SetNowFunc(func() time.Time { return base })

	// 1. Single request with limit=2 still surfaces older org/beta in repo_samples with repo_discovery_complete=true and omits total.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/messages?thread_id=api-disc-th&discover_repos=true&include_total=false&include_expired=true&preserve_root=true&limit=2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET discover_repos status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Messages              []coord.MessageRecord `json:"messages"`
		HasMore               bool                  `json:"has_more"`
		Total                 *int                  `json:"total"`
		RepoSamples           []coord.MessageRecord `json:"repo_samples"`
		RepoDiscoveryComplete *bool                 `json:"repo_discovery_complete"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode discover response: %v", err)
	}
	if payload.Total != nil {
		t.Fatalf("discover_repos+include_total=false must omit total, got %d", *payload.Total)
	}
	if payload.RepoDiscoveryComplete == nil || !*payload.RepoDiscoveryComplete || !payload.HasMore || len(payload.Messages) != 2 {
		t.Fatalf("unexpected discovery payload: %+v", payload)
	}
	foundBeta := false
	for _, s := range payload.RepoSamples {
		if s.ID == oldB.ID && s.Repo == "org/beta" {
			foundBeta = true
		}
	}
	if len(payload.RepoSamples) != 2 || !foundBeta {
		t.Fatalf("expected 2 repo_samples including org/beta (%s), got %+v", oldB.ID, payload.RepoSamples)
	}

	// 2. Cap hit returns repo_discovery_complete=false and omits total even when include_total is omitted.
	svc.SetThreadDiscoveryCapsForTest(2, 64)
	recCap := httptest.NewRecorder()
	h.ServeHTTP(recCap, httptest.NewRequest(http.MethodGet, "/api/messages?thread_id=api-disc-th&discover_repos=true&include_expired=true&limit=2", nil))
	svc.SetThreadDiscoveryCapsForTest(0, 0)
	if recCap.Code != http.StatusOK {
		t.Fatalf("GET discover_repos cap status=%d body=%s", recCap.Code, recCap.Body.String())
	}
	var capPayload struct {
		Total                 *int  `json:"total"`
		RepoDiscoveryComplete *bool `json:"repo_discovery_complete"`
	}
	if err := json.Unmarshal(recCap.Body.Bytes(), &capPayload); err != nil {
		t.Fatalf("decode capPayload: %v", err)
	}
	if capPayload.RepoDiscoveryComplete == nil || *capPayload.RepoDiscoveryComplete || capPayload.Total != nil {
		t.Fatalf("expected repo_discovery_complete=false and omitted total, got %+v", capPayload)
	}

	// 3. Invalid parameter combinations (including unsupported message filters) return HTTP 400.
	badURLs := []string{
		"/api/messages?discover_repos=true",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&repo=org/alpha",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&no_repo=true",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&offset=1",
		"/api/messages?agent_id=bob&inbox=true&thread_id=api-disc-th&discover_repos=true",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&agent_id=bob",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&sender=worker-a",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&participant=worker-a",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&broadcast=true",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&task_ref=pr:1",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&priority=urgent",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&q=alpha",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&before_created_at=100",
		"/api/messages?before_created_at=notanint",
		"/api/messages?before_created_at=0",
		"/api/messages?before_id=msg-1",
		"/api/messages?agent_id=bob&inbox=true&before_created_at=100",
		"/api/messages?exclude_root=true",
		"/api/messages?thread_id=api-disc-th&discover_repos=true&exclude_root=true",
		"/api/messages?agent_id=bob&inbox=true&thread_id=api-disc-th&exclude_root=true",
	}
	for _, u := range badURLs {
		rBad := httptest.NewRecorder()
		h.ServeHTTP(rBad, httptest.NewRequest(http.MethodGet, u, nil))
		if rBad.Code != http.StatusBadRequest {
			t.Fatalf("GET %s status=%d body=%s, want 400", u, rBad.Code, rBad.Body.String())
		}
	}

	// 4. Filter-preserving keyset continuation cursor (next_before_created_at / next_before_id)
	// walks every page of a filtered query at offset=0 without losing rows or duplicating.
	var seenIDs []string
	nextURL := "/api/messages?repo=org/alpha&include_expired=true&limit=2"
	for pageNum := 0; pageNum < 5; pageNum++ {
		recPg := httptest.NewRecorder()
		h.ServeHTTP(recPg, httptest.NewRequest(http.MethodGet, nextURL, nil))
		if recPg.Code != http.StatusOK {
			t.Fatalf("cursor page %d (%s) status=%d body=%s", pageNum, nextURL, recPg.Code, recPg.Body.String())
		}
		var pg struct {
			Messages            []coord.MessageRecord `json:"messages"`
			HasMore             bool                  `json:"has_more"`
			NextBeforeCreatedAt int64                 `json:"next_before_created_at"`
			NextBeforeID        string                `json:"next_before_id"`
		}
		if err := json.Unmarshal(recPg.Body.Bytes(), &pg); err != nil {
			t.Fatalf("decode cursor page %d: %v", pageNum, err)
		}
		for _, m := range pg.Messages {
			seenIDs = append(seenIDs, m.ID)
		}
		if !pg.HasMore {
			if pg.NextBeforeCreatedAt != 0 || pg.NextBeforeID != "" {
				t.Fatalf("final page should omit next_before_* cursor, got (%d, %q)", pg.NextBeforeCreatedAt, pg.NextBeforeID)
			}
			break
		}
		if pg.NextBeforeCreatedAt <= 0 || pg.NextBeforeID == "" {
			t.Fatalf("has_more=true page %d missing next_before_* cursor: %+v", pageNum, pg)
		}
		nextURL = fmt.Sprintf("/api/messages?repo=org/alpha&include_expired=true&limit=2&before_created_at=%d&before_id=%s", pg.NextBeforeCreatedAt, pg.NextBeforeID)
	}
	if len(seenIDs) != 4 {
		t.Fatalf("keyset cursor walked %d org/alpha messages (%v), want 4", len(seenIDs), seenIDs)
	}

	// 5. Root-preserving thread keyset cursor pagination (preserve_root=true) where the root is
	// OLDER than all replies: both limit=1 (root-only page 0 -> next_exclude_root=true without a
	// timestamp cutoff) and limit=2 walk the entire thread with zero duplicates and zero gaps.
	svc.SetNowFunc(func() time.Time { return base.Add(-100 * time.Second) })
	rootMsg, err := svc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "worker-a", ToAgentID: "owner", Repo: "org/cursor-th", Subject: "Root", Body: "root-body",
	})
	if err != nil {
		t.Fatalf("SendMessage rootMsg: %v", err)
	}
	var replyIDs []string
	for i := 0; i < 3; i++ {
		svc.SetNowFunc(func() time.Time { return base.Add(time.Duration(-50+i*15) * time.Second) })
		rep, err := svc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "worker-b", ToAgentID: "worker-a", Repo: "org/cursor-th", ThreadID: rootMsg.ID, Body: fmt.Sprintf("rep-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage rep %d: %v", i, err)
		}
		replyIDs = append(replyIDs, rep.ID)
	}
	svc.SetNowFunc(func() time.Time { return base })
	wantThreadOrder := []string{rootMsg.ID, replyIDs[2], replyIDs[1], replyIDs[0]}

	// 5a. limit=1: page 0 is root-only and emits next_exclude_root=true with no timestamp cutoff.
	var walkedLimit1 []string
	u1 := fmt.Sprintf("/api/messages?thread_id=%s&preserve_root=true&include_expired=true&limit=1", rootMsg.ID)
	for step := 0; step < 6; step++ {
		recStep := httptest.NewRecorder()
		h.ServeHTTP(recStep, httptest.NewRequest(http.MethodGet, u1, nil))
		if recStep.Code != http.StatusOK {
			t.Fatalf("limit=1 step %d (%s) status=%d body=%s", step, u1, recStep.Code, recStep.Body.String())
		}
		var pg struct {
			Messages            []coord.MessageRecord `json:"messages"`
			HasMore             bool                  `json:"has_more"`
			NextBeforeCreatedAt int64                 `json:"next_before_created_at"`
			NextBeforeID        string                `json:"next_before_id"`
			NextExcludeRoot     bool                  `json:"next_exclude_root"`
		}
		if err := json.Unmarshal(recStep.Body.Bytes(), &pg); err != nil {
			t.Fatalf("decode limit=1 step %d: %v", step, err)
		}
		for _, m := range pg.Messages {
			walkedLimit1 = append(walkedLimit1, m.ID)
		}
		if step == 0 {
			if !pg.HasMore || !pg.NextExcludeRoot || pg.NextBeforeCreatedAt != 0 || pg.NextBeforeID != "" {
				t.Fatalf("root-only page 0 must emit next_exclude_root=true without timestamp cutoff, got %+v", pg)
			}
		}
		if !pg.HasMore {
			break
		}
		u1 = fmt.Sprintf("/api/messages?thread_id=%s&preserve_root=true&include_expired=true&limit=1", rootMsg.ID)
		if pg.NextExcludeRoot {
			u1 += "&exclude_root=true"
		}
		if pg.NextBeforeCreatedAt > 0 {
			u1 += fmt.Sprintf("&before_created_at=%d&before_id=%s", pg.NextBeforeCreatedAt, pg.NextBeforeID)
		}
	}
	if !reflect.DeepEqual(walkedLimit1, wantThreadOrder) {
		t.Fatalf("limit=1 root-preserving cursor walked %v, want %v", walkedLimit1, wantThreadOrder)
	}

	// 5b. limit=2: page 0 returns [root, reply2] with next_before_* + next_exclude_root=true;
	// even if caller omits exclude_root=true on page 1 while keeping preserve_root=true, root is never duplicated.
	recP0 := httptest.NewRecorder()
	h.ServeHTTP(recP0, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/messages?thread_id=%s&preserve_root=true&include_expired=true&limit=2", rootMsg.ID), nil))
	if recP0.Code != http.StatusOK {
		t.Fatalf("limit=2 p0 status=%d body=%s", recP0.Code, recP0.Body.String())
	}
	var p0 struct {
		Messages            []coord.MessageRecord `json:"messages"`
		HasMore             bool                  `json:"has_more"`
		NextBeforeCreatedAt int64                 `json:"next_before_created_at"`
		NextBeforeID        string                `json:"next_before_id"`
		NextExcludeRoot     bool                  `json:"next_exclude_root"`
	}
	if err := json.Unmarshal(recP0.Body.Bytes(), &p0); err != nil {
		t.Fatalf("decode p0: %v", err)
	}
	if !p0.HasMore || !p0.NextExcludeRoot || p0.NextBeforeCreatedAt <= 0 || p0.NextBeforeID != replyIDs[2] {
		t.Fatalf("limit=2 p0 cursor = %+v, want next_exclude_root=true + reply2 (%s)", p0, replyIDs[2])
	}
	recP1 := httptest.NewRecorder()
	h.ServeHTTP(recP1, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/messages?thread_id=%s&preserve_root=true&include_expired=true&limit=2&before_created_at=%d&before_id=%s", rootMsg.ID, p0.NextBeforeCreatedAt, p0.NextBeforeID), nil))
	if recP1.Code != http.StatusOK {
		t.Fatalf("limit=2 p1 status=%d body=%s", recP1.Code, recP1.Body.String())
	}
	var p1 struct {
		Messages []coord.MessageRecord `json:"messages"`
		HasMore  bool                  `json:"has_more"`
	}
	if err := json.Unmarshal(recP1.Body.Bytes(), &p1); err != nil {
		t.Fatalf("decode p1: %v", err)
	}
	var walkedLimit2 []string
	for _, m := range p0.Messages {
		walkedLimit2 = append(walkedLimit2, m.ID)
	}
	for _, m := range p1.Messages {
		walkedLimit2 = append(walkedLimit2, m.ID)
	}
	if p1.HasMore || !reflect.DeepEqual(walkedLimit2, wantThreadOrder) {
		t.Fatalf("limit=2 root-preserving cursor walked %v (p1.HasMore=%v), want %v (false)", walkedLimit2, p1.HasMore, wantThreadOrder)
	}

	// 5c. Timestamp-only cutoff (before_created_at without before_id) keeps an eligible
	// root matching the cutoff instead of assuming it was already returned.
	recTSOnly := httptest.NewRecorder()
	h.ServeHTTP(recTSOnly, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/messages?thread_id=%s&preserve_root=true&include_expired=true&before_created_at=%d&limit=10", rootMsg.ID, base.Add(60*time.Second).Unix()), nil))
	if recTSOnly.Code != http.StatusOK {
		t.Fatalf("timestamp-only before_created_at status=%d body=%s", recTSOnly.Code, recTSOnly.Body.String())
	}
	var tsOnly struct {
		Messages []coord.MessageRecord `json:"messages"`
	}
	if err := json.Unmarshal(recTSOnly.Body.Bytes(), &tsOnly); err != nil {
		t.Fatalf("decode tsOnly: %v", err)
	}
	if len(tsOnly.Messages) == 0 || tsOnly.Messages[0].ID != rootMsg.ID {
		t.Fatalf("timestamp-only cutoff dropped eligible root: got %+v, want root %s at index 0", tsOnly.Messages, rootMsg.ID)
	}
}

func TestMessagesAPI_OmittedIncludeTotalIsBestEffortWhileExplicitTrueIsStrict(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	ctx := context.Background()
	coordSvc := h.coordService()
	now := time.Date(2026, 12, 29, 23, 0, 0, 0, time.UTC)
	coordSvc.SetNowFunc(func() time.Time { return now })
	good, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "alice", ToAgentID: "bob", Repo: "org/compat", Body: "good message",
	})
	if err != nil {
		t.Fatalf("SendMessage good: %v", err)
	}
	coordSvc.SetCorruptTemplatePayloadForTest(func(id []byte) bool {
		return string(id) != good.ID
	})
	defer coordSvc.SetCorruptTemplatePayloadForTest(nil)
	if _, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "alice", ToAgentID: "bob", Repo: "org/compat", Body: "corrupt message",
	}); err != nil {
		t.Fatalf("SendMessage corrupt: %v", err)
	}

	// 1. Omitted include_total uses the fast bounded feed path: returns 200 with readable
	// message and omits total (no full-archive count scan).
	recDefault := httptest.NewRecorder()
	h.ServeHTTP(recDefault, httptest.NewRequest(http.MethodGet, "/api/messages?repo=org/compat&include_expired=true&limit=10", nil))
	if recDefault.Code != http.StatusOK {
		t.Fatalf("omitted include_total status=%d body=%s, want 200", recDefault.Code, recDefault.Body.String())
	}
	var rawDefault map[string]any
	if err := json.Unmarshal(recDefault.Body.Bytes(), &rawDefault); err != nil {
		t.Fatalf("decode rawDefault: %v", err)
	}
	if _, hasTotal := rawDefault["total"]; hasTotal {
		t.Fatalf("omitted include_total must omit total, got %#v", rawDefault["total"])
	}
	var defBody testMessagesListResponse
	if err := json.Unmarshal(recDefault.Body.Bytes(), &defBody); err != nil {
		t.Fatalf("decode default body: %v", err)
	}
	if defBody.HasMore || len(defBody.Messages) != 1 || defBody.Messages[0].ID != good.ID {
		t.Fatalf("omitted include_total body=%+v, want [%s] has_more=false", defBody, good.ID)
	}

	// 1b. Unfiltered omitted-include_total first page (limit=1) stays on the bounded
	// recent-window path and never reads older historical archive rows.
	oldTime := now.Add(-45 * 24 * time.Hour)
	coordSvc.SetCorruptTemplatePayloadForTest(nil)
	coordSvc.SetNowFunc(func() time.Time { return oldTime })
	var archiveIDs = make(map[string]bool)
	for i := 0; i < 6; i++ {
		m, mErr := coordSvc.SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: "alice", ToAgentID: "bob", Body: fmt.Sprintf("old-%d", i),
		})
		if mErr != nil {
			t.Fatalf("SendMessage old %d: %v", i, mErr)
		}
		archiveIDs[m.ID] = true
	}
	coordSvc.SetNowFunc(func() time.Time { return now })
	archiveReads := 0
	coordSvc.SetMessageReadErrorHookForTest(func(id []byte) error {
		if archiveIDs[string(id)] {
			archiveReads++
		}
		return nil
	})
	recFirst := httptest.NewRecorder()
	h.ServeHTTP(recFirst, httptest.NewRequest(http.MethodGet, "/api/messages?limit=1", nil))
	coordSvc.SetMessageReadErrorHookForTest(nil)
	if recFirst.Code != http.StatusOK {
		t.Fatalf("omitted include_total limit=1 status=%d body=%s", recFirst.Code, recFirst.Body.String())
	}
	if archiveReads != 0 {
		t.Fatalf("omitted include_total limit=1 read %d 45d-old archive rows, want 0", archiveReads)
	}
	coordSvc.SetCorruptTemplatePayloadForTest(func(id []byte) bool {
		return string(id) != good.ID
	})

	// 2. Explicit include_total=true is strict and surfaces the corrupt record error (HTTP 500).
	recStrict := httptest.NewRecorder()
	h.ServeHTTP(recStrict, httptest.NewRequest(http.MethodGet, "/api/messages?repo=org/compat&include_expired=true&include_total=true&limit=10", nil))
	if recStrict.Code != http.StatusInternalServerError {
		t.Fatalf("explicit include_total=true status=%d body=%s, want 500", recStrict.Code, recStrict.Body.String())
	}
}

func TestHandleSendMessage_CanonicalRepoMismatch409(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	svc := h.coordService()
	svc.SetRepoCanonicalizer(func(repo string) string {
		if repo == "org/old" {
			return "org/new"
		}
		return repo
	})

	req := httptest.NewRequest(
		http.MethodPost,
		"/api/messages",
		strings.NewReader(`{"from_agent_id":"owner","to_agent_id":"bob","body":"reply","repo":"org/old","expected_canonical_repo":"org/old"}`),
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST /api/messages mismatch status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode 409 body: %v", err)
	}
	if body["code"] != "canonical_repo_mismatch" || body["expected_canonical_repo"] != "org/old" || body["actual_canonical_repo"] != "org/new" {
		t.Fatalf("unexpected 409 payload: %+v", body)
	}
}
