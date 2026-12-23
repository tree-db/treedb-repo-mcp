package mcpserver_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func callMCPToolJSON(t *testing.T, srv *mcpserver.Server, name string, args map[string]any) (string, bool) {
	t.Helper()
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
	rawReq, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	rawResp, err := srv.HandleMessage(context.Background(), rawReq)
	if err != nil {
		t.Fatalf("HandleMessage(%s): %v", name, err)
	}
	var parsed struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		t.Fatalf("unmarshal response for %s: %v (raw=%s)", name, err, string(rawResp))
	}
	if parsed.Error != nil {
		t.Fatalf("RPC error for %s: %+v", name, parsed.Error)
	}
	if len(parsed.Result.Content) == 0 {
		t.Fatalf("empty content for %s", name)
	}
	return parsed.Result.Content[0].Text, parsed.Result.IsError
}

func TestMCPServer_SearchTracesAndGetTrace(t *testing.T) {
	t.Parallel()

	// 1. Nil/disabled TraceStore returns clean structured fallback for both tools.
	srvDisabled := mcpserver.New(nil, nil)
	txt, isErr := callMCPToolJSON(t, srvDisabled, "search_traces", map[string]any{"limit": 10})
	if isErr {
		t.Fatalf("search_traces with nil TraceStore returned isError=true: %s", txt)
	}
	var disSearch struct {
		Enabled bool   `json:"enabled"`
		Message string `json:"message"`
		Traces  []any  `json:"traces"`
	}
	if err := json.Unmarshal([]byte(txt), &disSearch); err != nil {
		t.Fatalf("decode disabled search_traces: %v (%s)", err, txt)
	}
	if disSearch.Enabled || disSearch.Message == "" {
		t.Fatalf("expected enabled=false with message, got %+v", disSearch)
	}

	txt2, isErr2 := callMCPToolJSON(t, srvDisabled, "get_trace", map[string]any{"trace_id": "abc"})
	if isErr2 {
		t.Fatalf("get_trace with nil TraceStore returned isError=true: %s", txt2)
	}
	if !strings.Contains(txt2, `"enabled":false`) && !strings.Contains(txt2, `"enabled": false`) {
		t.Fatalf("expected enabled:false for disabled get_trace, got %s", txt2)
	}

	// 2. Populated TraceStore wired into Server.
	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	now := time.Now().UTC().UnixNano()
	longPrompt := strings.Repeat("PromptData ", 10)
	longOutput := strings.Repeat("OutputData ", 10)
	longToolArgs := `{"query":"` + strings.Repeat("arg", 30) + `"}`
	longToolRes := strings.Repeat("ToolResult ", 10)

	_, err = ts.WriteSpans(context.Background(), []traces.SpanRecord{
		{
			TraceID:         "trace-alpha-001",
			SpanID:          "span-root-1",
			SessionID:       "sess-alpha",
			AgentID:         "agy-alpha",
			Client:          "agy",
			Repo:            "snissn/treedb-repo-mcp",
			OpName:          "chat",
			Model:           "gemini-4-neon-high",
			Status:          "ok",
			StartNs:         now - int64(5*time.Second),
			DurationMs:      420,
			InputTokens:     1000,
			OutputTokens:    200,
			CacheReadTokens: 600,
			InputText:       longPrompt,
			OutputText:      longOutput,
		},
		{
			TraceID:        "trace-alpha-001",
			SpanID:         "span-child-2",
			ParentSpanID:   "span-root-1",
			SessionID:      "sess-alpha",
			AgentID:        "agy-alpha",
			Client:         "agy",
			Repo:           "snissn/treedb-repo-mcp",
			OpName:         "execute_tool",
			ToolName:       "search_code",
			Status:         "ok",
			StartNs:        now - int64(4*time.Second),
			DurationMs:     55,
			ToolArgsJSON:   longToolArgs,
			ToolResultText: longToolRes,
		},
		{
			TraceID:      "trace-beta-err",
			SpanID:       "span-err-1",
			SessionID:    "sess-beta",
			AgentID:      "codex-beta",
			Client:       "codex",
			Repo:         "snissn/gomap",
			OpName:       "chat",
			Model:        "gpt-5-codex",
			Status:       "error",
			ErrorType:    "timeout",
			ErrorMessage: "deadline exceeded",
			StartNs:      now - int64(2*time.Second),
			DurationMs:   3000,
		},
	})
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	srv := mcpserver.New(nil, nil)
	srv.SetTraceStore(ts)

	// 3. search_traces filters by client + tool_name and omits heavy raw payloads.
	searchTxt, searchIsErr := callMCPToolJSON(t, srv, "search_traces", map[string]any{
		"client":    "agy",
		"tool_name": "search_code",
		"since":     "1h",
		"limit":     10,
	})
	if searchIsErr {
		t.Fatalf("search_traces failed: %s", searchTxt)
	}
	if strings.Contains(searchTxt, "PromptData") || strings.Contains(searchTxt, "ToolResult") {
		t.Fatalf("search_traces leaked raw payload text into summary: %s", searchTxt)
	}
	var searchRes traces.ListTracesResult
	if err := json.Unmarshal([]byte(searchTxt), &searchRes); err != nil {
		t.Fatalf("unmarshal search_traces: %v (%s)", err, searchTxt)
	}
	if len(searchRes.Traces) != 1 || searchRes.Traces[0].TraceID != "trace-alpha-001" {
		t.Fatalf("unexpected search_traces result: %+v", searchRes.Traces)
	}

	// 4. search_traces status=error filter finds trace-beta-err.
	errSearchTxt, errSearchIsErr := callMCPToolJSON(t, srv, "search_traces", map[string]any{
		"status": "error",
	})
	if errSearchIsErr {
		t.Fatalf("search_traces(status=error) failed: %s", errSearchTxt)
	}
	var errSearchRes traces.ListTracesResult
	if err := json.Unmarshal([]byte(errSearchTxt), &errSearchRes); err != nil {
		t.Fatalf("unmarshal err search_traces: %v", err)
	}
	if len(errSearchRes.Traces) != 1 || errSearchRes.Traces[0].TraceID != "trace-beta-err" {
		t.Fatalf("expected trace-beta-err, got %+v", errSearchRes.Traces)
	}

	// 5. get_trace default (include_payloads=false) returns nested span tree with payloads stripped.
	treeTxt, treeIsErr := callMCPToolJSON(t, srv, "get_trace", map[string]any{
		"trace_id": "trace-alpha-001",
	})
	if treeIsErr {
		t.Fatalf("get_trace failed: %s", treeTxt)
	}
	var tree traces.TraceTree
	if err := json.Unmarshal([]byte(treeTxt), &tree); err != nil {
		t.Fatalf("unmarshal get_trace: %v (%s)", err, treeTxt)
	}
	if tree.SpanCount != 2 || len(tree.Roots) != 1 || len(tree.Roots[0].Children) != 1 {
		t.Fatalf("expected nested tree (1 root + 1 child), got span_count=%d roots=%d", tree.SpanCount, len(tree.Roots))
	}
	if tree.Roots[0].Span.InputText != "" || tree.Roots[0].Span.OutputText != "" || !tree.Roots[0].Span.PayloadStripped {
		t.Fatalf("expected root payloads stripped when include_payloads=false: %+v", tree.Roots[0].Span)
	}
	if tree.Roots[0].Children[0].Span.ToolArgsJSON != "" || tree.Roots[0].Children[0].Span.ToolResultText != "" {
		t.Fatalf("expected child tool payloads stripped when include_payloads=false")
	}

	// 6. get_trace with include_payloads=true and max_payload_runes=24 returns truncated payloads.
	treeFullTxt, treeFullIsErr := callMCPToolJSON(t, srv, "get_trace", map[string]any{
		"trace_id":          "trace-alpha-001",
		"include_payloads":  true,
		"max_payload_runes": 24,
	})
	if treeFullIsErr {
		t.Fatalf("get_trace(include_payloads=true) failed: %s", treeFullTxt)
	}
	var treeFull traces.TraceTree
	if err := json.Unmarshal([]byte(treeFullTxt), &treeFull); err != nil {
		t.Fatalf("unmarshal get_trace(full): %v", err)
	}
	gotIn := treeFull.Roots[0].Span.InputText
	if gotIn == "" {
		t.Fatalf("expected non-empty input_text when include_payloads=true")
	}
	if utf8.RuneCountInString(gotIn) > 24 {
		t.Fatalf("expected input_text capped at <= 24 runes, got %d (%q)", utf8.RuneCountInString(gotIn), gotIn)
	}

	// 7. get_trace for missing trace_id returns found:false cleanly.
	missTxt, missIsErr := callMCPToolJSON(t, srv, "get_trace", map[string]any{"trace_id": "does-not-exist"})
	if missIsErr {
		t.Fatalf("get_trace(missing) returned isError=true: %s", missTxt)
	}
	if !strings.Contains(missTxt, `"found":false`) && !strings.Contains(missTxt, `"found": false`) {
		t.Fatalf("expected found:false for missing trace, got %s", missTxt)
	}

	// 7b. search_traces accepts `query` as an alias for `q`.
	qAliasTxt, qAliasErr := callMCPToolJSON(t, srv, "search_traces", map[string]any{
		"query": "PromptData",
	})
	if qAliasErr {
		t.Fatalf("search_traces(query=...) failed: %s", qAliasTxt)
	}
	var qAliasRes traces.ListTracesResult
	if err := json.Unmarshal([]byte(qAliasTxt), &qAliasRes); err != nil {
		t.Fatalf("unmarshal search_traces(query=...): %v (%s)", err, qAliasTxt)
	}
	if len(qAliasRes.Traces) != 1 || qAliasRes.Traces[0].TraceID != "trace-alpha-001" {
		t.Fatalf("expected trace-alpha-001 via query alias, got %+v", qAliasRes.Traces)
	}

	// 7c. get_trace with op_name + tail returns compact hoisted-header spans with preview.
	compactTxt, compactErr := callMCPToolJSON(t, srv, "get_trace", map[string]any{
		"trace_id": "trace-alpha-001",
		"op_name":  "execute_tool",
		"tail":     1,
	})
	if compactErr {
		t.Fatalf("get_trace(op_name,tail) failed: %s", compactTxt)
	}
	var compactResp struct {
		TraceID       string `json:"trace_id"`
		TotalSpans    int    `json:"total_spans"`
		MatchedSpans  int    `json:"matched_spans"`
		ReturnedSpans int    `json:"returned_spans"`
		Spans         []struct {
			SpanID   string `json:"span_id"`
			OpName   string `json:"op_name"`
			ToolName string `json:"tool_name"`
			Preview  string `json:"preview"`
		} `json:"spans"`
	}
	if err := json.Unmarshal([]byte(compactTxt), &compactResp); err != nil {
		t.Fatalf("unmarshal compact get_trace: %v (%s)", err, compactTxt)
	}
	if compactResp.TotalSpans != 2 || compactResp.MatchedSpans != 1 || compactResp.ReturnedSpans != 1 || len(compactResp.Spans) != 1 {
		t.Fatalf("unexpected compact get_trace counts: %+v", compactResp)
	}
	if compactResp.Spans[0].ToolName != "search_code" || compactResp.Spans[0].Preview == "" {
		t.Fatalf("expected tool_name=search_code with non-empty preview, got %+v", compactResp.Spans[0])
	}

	// 7d. get_trace with q/query filters within the trace and includes matched payload.
	withinTxt, withinErr := callMCPToolJSON(t, srv, "get_trace", map[string]any{
		"trace_id": "trace-alpha-001",
		"query":    "ToolResult",
	})
	if withinErr {
		t.Fatalf("get_trace(query=...) failed: %s", withinTxt)
	}
	if !strings.Contains(withinTxt, "ToolResult") || !strings.Contains(withinTxt, `"matched_spans":1`) {
		t.Fatalf("expected 1 matched span containing ToolResult, got %s", withinTxt)
	}

	// 7c. The continuation in an answer works as input for the next page.
	var page struct {
		Traces []struct {
			TraceID string `json:"trace_id"`
		} `json:"traces"`
		Search struct {
			OlderUntil string `json:"older_until"`
			OlderAfter string `json:"older_after"`
		} `json:"search"`
	}
	next := map[string]any{"q": "span-", "limit": 1}
	var paged []string
	for len(paged) < 5 {
		pageTxt, pageErr := callMCPToolJSON(t, srv, "search_traces", next)
		page.Traces, page.Search.OlderUntil, page.Search.OlderAfter = nil, "", ""
		if err := json.Unmarshal([]byte(pageTxt), &page); pageErr || err != nil || len(page.Traces) != 1 {
			t.Fatalf("page %d: isErr=%v err=%v %s", len(paged), pageErr, err, pageTxt)
		}
		paged = append(paged, page.Traces[0].TraceID)
		if page.Search.OlderUntil == "" {
			break
		}
		next["until"], next["after"] = page.Search.OlderUntil, page.Search.OlderAfter
	}
	if len(paged) != 2 || paged[0] == paged[1] {
		t.Fatalf("pages returned %v, want two different traces", paged)
	}
	if txt, isErr := callMCPToolJSON(t, srv, "search_traces", map[string]any{"until": "soon"}); !isErr {
		t.Fatalf("a bad until must be refused: %s", txt)
	}

	// 8. Measure exact tools/list wire size and delta for search_traces + get_trace.
	rawList, err := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":9,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var listParsed struct {
		Result struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawList, &listParsed); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	traceToolsBytes := 0
	for _, rawTool := range listParsed.Result.Tools {
		var meta struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(rawTool, &meta); err == nil && (meta.Name == "search_traces" || meta.Name == "get_trace") {
			traceToolsBytes += len(rawTool) + 1 // +1 for JSON array comma
		}
	}
	t.Logf("tools/list wire budget: total=%d B (%d tools), search_traces+get_trace delta=+%d B (baseline=%d B)",
		len(rawList), len(listParsed.Result.Tools), traceToolsBytes, len(rawList)-traceToolsBytes)
}

func TestMCPServer_SearchTracesByRegisteredAgent(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{DataDir: filepath.Join(tmp, "mem-db"), DisableGitHub: true, DisableWatch: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ts, err := traces.OpenTraceStore(filepath.Join(tmp, "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	srv := mcpserver.New(st, nil)
	srv.SetTraceStore(ts)

	const session = "11111111-aaaa-bbbb-cccc-000000000001"
	if txt, isErr := callMCPToolJSON(t, srv, "register_turn", map[string]any{"agent_id": "search-worker", "session_id": session, "status": "working", "lane": "Search"}); isErr {
		t.Fatal(txt)
	}
	if _, err := ts.WriteSpans(context.Background(), []traces.SpanRecord{
		{TraceID: "mine", SpanID: "a", SessionID: session, AgentID: "auto-1", OpName: "chat", Status: "ok", StartNs: time.Now().UnixNano()},
		{TraceID: "other", SpanID: "b", SessionID: "another", OpName: "chat", Status: "ok", StartNs: time.Now().UnixNano()},
	}); err != nil {
		t.Fatal(err)
	}
	txt, isErr := callMCPToolJSON(t, srv, "search_traces", map[string]any{"agent_id": "search-worker", "since": "1h"})
	var res struct {
		Traces []traces.TraceSummary `json:"traces"`
	}
	if err := json.Unmarshal([]byte(txt), &res); isErr || err != nil || len(res.Traces) != 1 || res.Traces[0].TraceID != "mine" {
		t.Errorf("got %s (%v)", txt, err)
	}
}
