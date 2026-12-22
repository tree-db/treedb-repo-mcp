package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestMemoryListReportsStoreCap(t *testing.T) {
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(t.TempDir(), "mem-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	svc := memory.NewService(st)
	h := NewStandalone(svc, nil)

	add := func(from, to int) {
		t.Helper()
		for i := from; i < to; i++ {
			if _, err := svc.Retain(context.Background(), memory.RetainInput{
				Kind:  "architecture",
				Title: fmt.Sprintf("Example fact %d", i),
				Body:  fmt.Sprintf("Example engine setting %d has its own value.", i),
			}); err != nil {
				t.Fatalf("Retain %d: %v", i, err)
			}
		}
	}
	list := func(query string) memorySummary {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/memories?limit=200"+query, nil))
		var resp struct {
			Summary memorySummary `json:"summary"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("GET /api/memories: code=%d err=%v body=%s", rec.Code, err, rec.Body.String())
		}
		return resp.Summary
	}

	add(0, 5)
	if got := list("&q=engine"); got.Total != 5 || got.Truncated {
		t.Fatalf("5 text matches: %+v, want total 5 and not truncated", got)
	}
	if got := list(""); got.Total != 5 || got.Truncated {
		t.Fatalf("5 memories: %+v, want total 5 and not truncated", got)
	}
	add(5, memoryRecallPerStore+1)
	if got := list(""); got.Total != memoryRecallPerStore || !got.Truncated {
		t.Fatalf("over the cap: %+v, want total %d and truncated", got, memoryRecallPerStore)
	}

	// Every text match is unverified, so the filter leaves none. The search still
	// stopped at its candidate window, so the empty count is not exact.
	add(memoryRecallPerStore+1, 3*memoryRecallPerStore+1)
	if got := list("&q=engine&verification=pr_merged"); got.Total != 0 || !got.Truncated {
		t.Fatalf("filtered text search: %+v, want total 0 and truncated", got)
	}
}
