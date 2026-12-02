package telemetry

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestFastEventScannersMatchJSONUnmarshal(t *testing.T) {
	cases := []EventRecord{
		{
			ID:                 "evt_001",
			Tool:               "search_code",
			Repo:               "snissn/gomap",
			Repos:              []string{"snissn/gomap", "snissn/physics"},
			AgentID:            "agy-laptop",
			SessionID:          "sess-123",
			TransportSessionID: "mcp-456",
			Host:               "Michaels-Laptop-2",
			ClientName:         "antigravity",
			ClientVersion:      "2.0",
			Harness:            "antigravity",
			Model:              "gemini-4-neon-medium",
			QueryPreview:       `query with "quotes" and \backslash\ and unicode 🚀`,
			ArgsSanitized:      `{"query":"escaped \"nested\" json { [ ] }","path":"a\\b\\c"}`,
			ResponsePreview:    `{"hits":[{"snippet":"line1\nline2\t\"quoted\""}]}`,
			EstReqTokens:       123,
			EstRespTokens:      4567,
			LatencyMs:          42,
			ZeroHits:           true,
			FallbackNote:       "lexical fallback: \"embedder\" offline",
			IsError:            true,
			ErrorType:          "unknown_repo",
			ErrorMsg:           `repo "foo/bar" not found\nplease register`,
			CreatedAt:          1796240000,
			CreatedAtISO:       "2026-12-02T20:00:00Z",
		},
		{
			ID:           "evt_002",
			Tool:         "find_symbol",
			Repo:         "snissn/treedb-repo-mcp",
			LatencyMs:    0,
			CreatedAt:    1796240001,
			CreatedAtISO: "2026-12-02T20:00:01Z",
		},
	}

	for _, rec := range cases {
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}

		var wantOv, gotOv eventOverviewDoc
		if err := json.Unmarshal(raw, &wantOv); err != nil {
			t.Fatal(err)
		}
		if !unmarshalEventOverviewFast(raw, &gotOv) {
			t.Fatalf("unmarshalEventOverviewFast failed for %s", rec.ID)
		}
		if !reflect.DeepEqual(gotOv, wantOv) {
			t.Fatalf("overview mismatch for %s:\ngot:  %+v\nwant: %+v", rec.ID, gotOv, wantOv)
		}

		var wantSess, gotSess eventSessionDoc
		if err := json.Unmarshal(raw, &wantSess); err != nil {
			t.Fatal(err)
		}
		if !unmarshalEventSessionFast(raw, &gotSess) {
			t.Fatalf("unmarshalEventSessionFast failed for %s", rec.ID)
		}
		if !reflect.DeepEqual(gotSess, wantSess) {
			t.Fatalf("session mismatch for %s:\ngot:  %+v\nwant: %+v", rec.ID, gotSess, wantSess)
		}

		var wantTouch, gotTouch eventSessionTouchDoc
		if err := json.Unmarshal(raw, &wantTouch); err != nil {
			t.Fatal(err)
		}
		if !unmarshalEventTouchFast(raw, &gotTouch) {
			t.Fatalf("unmarshalEventTouchFast failed for %s", rec.ID)
		}
		if !reflect.DeepEqual(gotTouch, wantTouch) {
			t.Fatalf("touch mismatch for %s:\ngot:  %+v\nwant: %+v", rec.ID, gotTouch, wantTouch)
		}

		var wantRepo, gotRepo eventRepoOnlyDoc
		if err := json.Unmarshal(raw, &wantRepo); err != nil {
			t.Fatal(err)
		}
		if !unmarshalEventRepoOnlyFast(raw, &gotRepo) {
			t.Fatalf("unmarshalEventRepoOnlyFast failed for %s", rec.ID)
		}
		if !reflect.DeepEqual(gotRepo, wantRepo) {
			t.Fatalf("repoOnly mismatch for %s:\ngot:  %+v\nwant: %+v", rec.ID, gotRepo, wantRepo)
		}
	}

	// Verify zero-alloc touch updates session counters identically.
	sessions := map[string]*AgentSessionSummary{
		"agy-laptop::sess-123": {AgentID: "agy-laptop", SessionID: "sess-123", LastSeenAt: 1796239000},
	}
	raw, _ := json.Marshal(cases[0])
	var keyBuf []byte
	applyEventTouchZeroAlloc(raw, 1796230000, "snissn/physics", sessions, &keyBuf)
	got := sessions["agy-laptop::sess-123"]
	if got.MCPCallCount != 1 || got.LastSeenAt != 1796240000 || got.LastSeenISO != "2026-12-02T20:00:00Z" {
		t.Fatalf("unexpected zero-alloc touch result: %+v", got)
	}
}

func BenchmarkEventOverviewDecode800(b *testing.B) {
	sample := EventRecord{
		ID:              "evt_0017962400000000_abcd1234",
		Tool:            "search_code",
		Repo:            "snissn/repo-0",
		AgentID:         "agy-worker-01",
		SessionID:       "sess-01",
		Host:            "Michaels-Laptop-2",
		ClientName:      "antigravity",
		Harness:         "antigravity",
		Model:           "gemini-4-neon-medium",
		Mode:            "hybrid",
		QueryPreview:    "query sample 42",
		ArgsSanitized:   `{"query":"find_symbol ControlStore DashboardSnapshotFiltered","repo":"snissn/repo-0","top_k":12,"response_mode":"passage","include_context":true}`,
		ResponsePreview: `{"hits":[{"path":"internal/telemetry/control_store.go","score":12.4,"snippet":"func (c *ControlStore) DashboardSnapshotFiltered(now time.Time, window time.Duration, repo string, turnLimit, eventLimit int)"}]}`,
		RequestBytes:    150,
		ResponseBytes:   200,
		EstReqTokens:    38,
		EstRespTokens:   50,
		LatencyMs:       12,
		Hits:            5,
		CreatedAt:       1796240000,
		CreatedAtISO:    "2026-12-02T20:00:00Z",
	}
	raw, err := json.Marshal(sample)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("stdlib_encoding_json", func(b *testing.B) {
		b.ReportAllocs()
		var out eventOverviewDoc
		for i := 0; i < b.N; i++ {
			for j := 0; j < 800; j++ {
				_ = json.Unmarshal(raw, &out)
			}
		}
	})
	b.Run("buger_jsonparser", func(b *testing.B) {
		b.ReportAllocs()
		var out eventOverviewDoc
		for i := 0; i < b.N; i++ {
			for j := 0; j < 800; j++ {
				_ = unmarshalEventOverviewFast(raw, &out)
			}
		}
	})
}
