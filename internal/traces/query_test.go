package traces

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

func openTestTraceStore(t *testing.T) *TraceStore {
	t.Helper()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	t.Cleanup(func() { _ = ts.Close() })
	return ts
}

func TestTraceQuery_FiltersTreeRollupsAndScope(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	spans := []SpanRecord{
		// Trace 1 (tenant-a, repo-a, acl team-alpha): root + child + error tool span
		{
			TraceID:           "tr-1",
			SpanID:            "sp-1-root",
			SessionID:         "sess-1",
			AgentID:           "agent-alpha",
			Client:            "agy",
			Host:              "host-1",
			Repo:              "snissn/repo-a",
			OpName:            "agent.turn",
			Provider:          "anthropic",
			Model:             "claude-sonnet-4-6",
			Status:            "ok",
			StartNs:           base.Add(-10 * time.Minute).UnixNano(),
			DurationMs:        120,
			InputTokens:       1000,
			OutputTokens:      250,
			ReasoningTokens:   50,
			CacheReadTokens:   500,
			CacheCreateTokens: 100,
			CostUSD:           0.015,
			TenantID:          "tenant-a",
			ACLGroups:         []string{"team-alpha"},
			InputText:         "prompt alpha secret-needle",
			OutputText:        "response alpha",
			AttributesJSON:    `{"env":"prod"}`,
		},
		{
			TraceID:        "tr-1",
			SpanID:         "sp-1-tool",
			ParentSpanID:   "sp-1-root",
			SessionID:      "sess-1",
			AgentID:        "agent-alpha",
			Client:         "agy",
			Repo:           "snissn/repo-a",
			OpName:         "tool.call",
			ToolName:       "search_code",
			Status:         "error",
			ErrorType:      "timeout",
			ErrorMessage:   "deadline exceeded",
			StartNs:        base.Add(-9 * time.Minute).UnixNano(),
			DurationMs:     400,
			TenantID:       "tenant-a",
			ACLGroups:      []string{"team-alpha"},
			ToolArgsJSON:   `{"query":"needle"}`,
			ToolResultText: "timeout error",
		},
		// Trace 2 (tenant-a, repo-b, acl team-beta): newer than tr-1
		{
			TraceID:         "tr-2",
			SpanID:          "sp-2-root",
			SessionID:       "sess-2",
			AgentID:         "agent-beta",
			Client:          "codex",
			Repo:            "snissn/repo-b",
			OpName:          "llm.chat",
			Provider:        "openai",
			Model:           "gpt-5",
			Status:          "ok",
			StartNs:         base.Add(-5 * time.Minute).UnixNano(),
			DurationMs:      80,
			InputTokens:     400,
			OutputTokens:    100,
			CacheReadTokens: 200,
			CostUSD:         0.008,
			TenantID:        "tenant-a",
			ACLGroups:       []string{"team-beta"},
			InputText:       "prompt beta",
			OutputText:      "response beta",
		},
		// Trace 3 (tenant-b, repo-a, acl team-alpha): cross-tenant isolation test
		{
			TraceID:         "tr-3",
			SpanID:          "sp-3-root",
			SessionID:       "sess-3",
			AgentID:         "agent-gamma",
			Client:          "agy",
			Repo:            "snissn/repo-a",
			OpName:          "llm.chat",
			Model:           "claude-sonnet-4-6",
			Status:          "error",
			ErrorType:       "rate_limit",
			ErrorMessage:    "429 too many requests",
			StartNs:         base.Add(-2 * time.Minute).UnixNano(),
			DurationMs:      900,
			InputTokens:     9999,
			OutputTokens:    9999,
			CacheReadTokens: 9999,
			CostUSD:         9.99,
			TenantID:        "tenant-b",
			ACLGroups:       []string{"team-alpha"},
			InputText:       "tenant-b confidential",
		},
	}

	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	// 1. Unscoped ListTraces returns all 3 traces ordered by latest start_ns descending.
	res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces unscoped: %v", err)
	}
	if len(res.Traces) != 3 {
		t.Fatalf("expected 3 traces, got %d (%+v)", len(res.Traces), res.Traces)
	}
	if res.Traces[0].TraceID != "tr-3" || res.Traces[1].TraceID != "tr-2" || res.Traces[2].TraceID != "tr-1" {
		t.Fatalf("unexpected trace order: %+v", res.Traces)
	}
	if res.Truncated {
		t.Fatalf("expected truncated=false")
	}

	// 2. Multi-filter ListTraces (repo + tool + status + q).
	filtered, err := ts.ListTraces(ctx, ListTracesQuery{
		Repo:     "snissn/repo-a",
		ToolName: "search_code",
		Status:   "error",
		Query:    "deadline",
	})
	if err != nil {
		t.Fatalf("ListTraces filtered: %v", err)
	}
	if len(filtered.Traces) != 1 || filtered.Traces[0].TraceID != "tr-1" {
		t.Fatalf("expected only tr-1, got %+v", filtered.Traces)
	}

	// 3. Scope tenant + AllowedRepos + ACLGroups isolation.
	scopeA := &SecurityContext{
		TenantID:     "tenant-a",
		AllowedRepos: []string{"snissn/repo-a"},
		ACLGroups:    []string{"team-alpha"},
	}
	scopedList, err := ts.ListTraces(ctx, ListTracesQuery{Scope: scopeA})
	if err != nil {
		t.Fatalf("ListTraces scoped: %v", err)
	}
	if len(scopedList.Traces) != 1 || scopedList.Traces[0].TraceID != "tr-1" {
		t.Fatalf("expected only tr-1 under scopeA, got %+v", scopedList.Traces)
	}

	// Cross-tenant trace is invisible in GetTraceTree.
	if _, found, err := ts.GetTraceTree(ctx, "tr-3", scopeA); err != nil || found {
		t.Fatalf("expected tr-3 hidden under scopeA, found=%v err=%v", found, err)
	}
	// Wrong ACL group hides tr-2.
	if _, found, err := ts.GetTraceTree(ctx, "tr-2", scopeA); err != nil || found {
		t.Fatalf("expected tr-2 hidden under scopeA, found=%v err=%v", found, err)
	}

	// 4. RedactPayloads strips raw payload fields on GetTraceTree and prevents q oracle probing.
	scopeRedact := &SecurityContext{
		TenantID:       "tenant-a",
		RedactPayloads: true,
	}
	tree, found, err := ts.GetTraceTree(ctx, "tr-1", scopeRedact)
	if err != nil || !found {
		t.Fatalf("GetTraceTree tr-1 redacted: found=%v err=%v", found, err)
	}
	if tree.SpanCount != 2 || len(tree.Roots) != 1 || len(tree.Roots[0].Children) != 1 {
		t.Fatalf("unexpected tree structure: %+v", tree)
	}
	root := tree.Roots[0].Span
	child := tree.Roots[0].Children[0].Span
	if root.InputText != "" || root.OutputText != "" || root.AttributesJSON != "" || !root.PayloadStripped {
		t.Fatalf("expected root payloads stripped, got %+v", root)
	}
	if child.ToolArgsJSON != "" || child.ToolResultText != "" || !child.PayloadStripped {
		t.Fatalf("expected child payloads stripped, got %+v", child)
	}
	// Searching for a payload-only string with RedactPayloads must NOT match.
	probe, err := ts.ListTraces(ctx, ListTracesQuery{Query: "secret-needle", Scope: scopeRedact})
	if err != nil {
		t.Fatalf("ListTraces probe: %v", err)
	}
	if len(probe.Traces) != 0 {
		t.Fatalf("expected payload-only query not to match when RedactPayloads=true, got %+v", probe.Traces)
	}

	// 5. ComputeRollups under Scope: zero cross-tenant leakage into counts/tokens/cost/errors.
	roll, err := ts.ComputeRollups(ctx, RollupQuery{
		SinceNs: base.Add(-1 * time.Hour).UnixNano(),
		UntilNs: base.Add(1 * time.Minute).UnixNano(),
		Scope:   &SecurityContext{TenantID: "tenant-a"},
	})
	if err != nil {
		t.Fatalf("ComputeRollups tenant-a: %v", err)
	}
	if roll.TotalSpans != 3 || roll.TotalTraces != 2 {
		t.Fatalf("expected 3 spans / 2 traces for tenant-a, got %+v", roll)
	}
	if roll.InputTokens != 1400 || roll.OutputTokens != 350 || roll.ReasoningTokens != 50 || roll.CacheReadTokens != 700 || roll.CacheCreateTokens != 100 {
		t.Fatalf("unexpected token rollups: %+v", roll)
	}
	if roll.CostUSD < 0.022 || roll.CostUSD > 0.024 {
		t.Fatalf("expected cost ~0.023 (no tenant-b 9.99 leak), got %v", roll.CostUSD)
	}
	if roll.CacheHitPct <= 0 || roll.CacheHitPct > 100 {
		t.Fatalf("unexpected cache hit pct: %v", roll.CacheHitPct)
	}
	// Durations for tenant-a: [80, 120, 400] -> p50=120, p95=400.
	if roll.P50LatencyMs != 120 || roll.P95LatencyMs != 400 {
		t.Fatalf("expected p50=120 p95=400, got p50=%v p95=%v", roll.P50LatencyMs, roll.P95LatencyMs)
	}
	if len(roll.TopErrors) != 1 || roll.TopErrors[0].ErrorType != "timeout" || roll.TopErrors[0].Count != 1 || roll.TopErrors[0].SampleTraceID != "tr-1" {
		t.Fatalf("unexpected top errors: %+v", roll.TopErrors)
	}
}

func TestTraceQuery_BoundedMaxScanSpansAndPagination(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	spans := make([]SpanRecord, 0, 25)
	for i := 0; i < 25; i++ {
		spans = append(spans, SpanRecord{
			TraceID:    fmt.Sprintf("tr-%02d", i),
			SpanID:     fmt.Sprintf("sp-%02d", i),
			Repo:       "snissn/repo-a",
			Status:     "ok",
			StartNs:    base.Add(time.Duration(i) * time.Second).UnixNano(),
			DurationMs: int64(10 + i),
		})
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	res, err := ts.ListTraces(ctx, ListTracesQuery{
		MaxScanSpans: 10,
		Limit:        3,
		Offset:       2,
	})
	if err != nil {
		t.Fatalf("ListTraces bounded: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("expected truncated=true when 25 spans exceed maxScanSpans=10")
	}
	if res.ScannedSpans != 10 {
		t.Fatalf("expected scanned_spans=10, got %d", res.ScannedSpans)
	}
	if res.TotalTraces != 10 {
		t.Fatalf("expected total_traces=10 within scan window, got %d", res.TotalTraces)
	}
	if len(res.Traces) != 3 {
		t.Fatalf("expected 3 traces for limit=3 offset=2, got %d", len(res.Traces))
	}
	// Newest 10 are tr-24..tr-15; offset 2 => tr-22, tr-21, tr-20.
	if res.Traces[0].TraceID != "tr-22" || res.Traces[1].TraceID != "tr-21" || res.Traces[2].TraceID != "tr-20" {
		t.Fatalf("unexpected paginated traces: %+v", res.Traces)
	}
}

func TestTraceQuery_CycleSafeAndOrphanTreeReconstruction(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	spans := []SpanRecord{
		// Out-of-order arrival: child arrives before parent
		{TraceID: "tr-cyc", SpanID: "child", ParentSpanID: "root", StartNs: base.Add(2 * time.Millisecond).UnixNano(), DurationMs: 5},
		{TraceID: "tr-cyc", SpanID: "root", StartNs: base.Add(1 * time.Millisecond).UnixNano(), DurationMs: 20},
		// Orphan pointing to missing parent
		{TraceID: "tr-cyc", SpanID: "orphan", ParentSpanID: "missing-parent", StartNs: base.Add(3 * time.Millisecond).UnixNano(), DurationMs: 4},
		// Self-cycle
		{TraceID: "tr-cyc", SpanID: "self", ParentSpanID: "self", StartNs: base.Add(4 * time.Millisecond).UnixNano(), DurationMs: 2},
		// Mutual 2-cycle: cyc-a <-> cyc-b
		{TraceID: "tr-cyc", SpanID: "cyc-a", ParentSpanID: "cyc-b", StartNs: base.Add(5 * time.Millisecond).UnixNano(), DurationMs: 3},
		{TraceID: "tr-cyc", SpanID: "cyc-b", ParentSpanID: "cyc-a", StartNs: base.Add(6 * time.Millisecond).UnixNano(), DurationMs: 3},
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	tree, found, err := ts.GetTraceTree(ctx, "tr-cyc", nil)
	if err != nil || !found {
		t.Fatalf("GetTraceTree: found=%v err=%v", found, err)
	}
	if !tree.HasCycles {
		t.Fatalf("expected HasCycles=true")
	}
	if tree.SpanCount != len(spans) {
		t.Fatalf("expected SpanCount=%d, got %d", len(spans), tree.SpanCount)
	}

	// Verify every span appears exactly once in a finite DFS traversal.
	seen := make(map[string]int)
	var walk func(nodes []*SpanNode, depth int)
	walk = func(nodes []*SpanNode, depth int) {
		if depth > 20 {
			t.Fatalf("cycle not broken: depth exceeded 20")
		}
		for _, n := range nodes {
			seen[n.Span.SpanID]++
			walk(n.Children, depth+1)
		}
	}
	walk(tree.Roots, 0)
	for _, sp := range spans {
		if seen[sp.SpanID] != 1 {
			t.Fatalf("span %q appeared %d times in tree (want 1)", sp.SpanID, seen[sp.SpanID])
		}
	}
	// Verify root -> child relationship was reconstructed despite out-of-order arrival.
	var foundRootChild bool
	for _, r := range tree.Roots {
		if r.Span.SpanID == "root" && len(r.Children) == 1 && r.Children[0].Span.SpanID == "child" {
			foundRootChild = true
		}
	}
	if !foundRootChild {
		t.Fatalf("expected root -> child link to be reconstructed")
	}
}

func TestTraceQuery_RedactPayloadsIncludesErrorMessage(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	const secretErr = "private-customer-ssn-12345 in upstream response"
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{
			TraceID:        "tr-err-redact",
			SpanID:         "sp-err-1",
			Repo:           "snissn/repo-a",
			OpName:         "tool.call",
			ToolName:       "fetch_secret",
			Status:         "error",
			ErrorType:      "upstream_500",
			ErrorMessage:   secretErr,
			StartNs:        base.UnixNano(),
			DurationMs:     150,
			TenantID:       "tenant-a",
			InputText:      "prompt text",
			OutputText:     "output text",
			ToolArgsJSON:   `{"k":"v"}`,
			ToolResultText: "raw result",
			AttributesJSON: `{"a":1}`,
		},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	// 1. Unredacted queries see ErrorMessage, SampleMessage, and can search ErrorMessage.
	unredactedScope := &SecurityContext{TenantID: "tenant-a", RedactPayloads: false}
	treePlain, found, err := ts.GetTraceTree(ctx, "tr-err-redact", unredactedScope)
	if err != nil || !found || treePlain.Roots[0].Span.ErrorMessage != secretErr {
		t.Fatalf("expected unredacted ErrorMessage, found=%v err=%v", found, err)
	}
	rollPlain, err := ts.ComputeRollups(ctx, RollupQuery{
		SinceNs: base.Add(-time.Minute).UnixNano(),
		UntilNs: base.Add(time.Minute).UnixNano(),
		Scope:   unredactedScope,
	})
	if err != nil || len(rollPlain.TopErrors) != 1 || rollPlain.TopErrors[0].SampleMessage != secretErr {
		t.Fatalf("expected unredacted SampleMessage, got %+v err=%v", rollPlain.TopErrors, err)
	}
	listPlain, err := ts.ListTraces(ctx, ListTracesQuery{
		Query: "private-customer-ssn-12345",
		Scope: unredactedScope,
	})
	if err != nil || len(listPlain.Traces) != 1 {
		t.Fatalf("expected unredacted q= search to match ErrorMessage, got %+v err=%v", listPlain.Traces, err)
	}

	// 2. RedactPayloads=true strips ErrorMessage from GetTraceTree, clears SampleMessage
	// in ComputeRollups (while preserving ErrorType/Count/SampleTraceID), and excludes
	// ErrorMessage from q= search matching.
	redactedScope := &SecurityContext{TenantID: "tenant-a", RedactPayloads: true}
	treeRedacted, found, err := ts.GetTraceTree(ctx, "tr-err-redact", redactedScope)
	if err != nil || !found {
		t.Fatalf("GetTraceTree redacted: found=%v err=%v", found, err)
	}
	sp := treeRedacted.Roots[0].Span
	if sp.ErrorMessage != "" || sp.InputText != "" || sp.OutputText != "" ||
		sp.ToolArgsJSON != "" || sp.ToolResultText != "" || sp.AttributesJSON != "" || !sp.PayloadStripped {
		t.Fatalf("expected ErrorMessage and all payload fields stripped under RedactPayloads=true, got %+v", sp)
	}

	rollRedacted, err := ts.ComputeRollups(ctx, RollupQuery{
		SinceNs: base.Add(-time.Minute).UnixNano(),
		UntilNs: base.Add(time.Minute).UnixNano(),
		Scope:   redactedScope,
	})
	if err != nil {
		t.Fatalf("ComputeRollups redacted: %v", err)
	}
	if len(rollRedacted.TopErrors) != 1 {
		t.Fatalf("expected 1 error group, got %+v", rollRedacted.TopErrors)
	}
	eg := rollRedacted.TopErrors[0]
	if eg.ErrorType != "upstream_500" || eg.Count != 1 || eg.SampleTraceID != "tr-err-redact" || eg.SampleMessage != "" {
		t.Fatalf("expected redacted ErrorGroup with empty SampleMessage and preserved metadata, got %+v", eg)
	}

	probe, err := ts.ListTraces(ctx, ListTracesQuery{
		Query: "private-customer-ssn-12345",
		Scope: redactedScope,
	})
	if err != nil {
		t.Fatalf("ListTraces redacted probe: %v", err)
	}
	if len(probe.Traces) != 0 {
		t.Fatalf("expected redacted q= search NOT to match ErrorMessage, got %+v", probe.Traces)
	}
}

func TestTraceQuery_BoundedIndexScanNoFullEnumeration(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	const total = 300
	spans := make([]SpanRecord, 0, total)
	for i := 0; i < total; i++ {
		spans = append(spans, SpanRecord{
			TraceID:    fmt.Sprintf("tr-%04d", i),
			SpanID:     fmt.Sprintf("sp-%04d", i),
			Repo:       "snissn/repo-a",
			Client:     "agy",
			Status:     "ok",
			StartNs:    base.Add(time.Duration(i) * time.Second).UnixNano(),
			DurationMs: 10,
		})
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	// 1. High-cardinality equality filters exceeding MaxScanSpans fall back to
	// bounded newest-first start_ns_desc streaming and return the newest 8 traces.
	res, err := ts.ListTraces(ctx, ListTracesQuery{
		Repo:         "snissn/repo-a",
		Status:       "ok",
		MaxScanSpans: 8,
		Limit:        10,
	})
	if err != nil {
		t.Fatalf("ListTraces bounded equality fallback: %v", err)
	}
	if !res.Truncated || res.ScannedSpans != 8 || len(res.Traces) != 8 {
		t.Fatalf("expected truncated=true scanned=8 len=8, got truncated=%v scanned=%d len=%d", res.Truncated, res.ScannedSpans, len(res.Traces))
	}
	if res.Traces[0].TraceID != "tr-0299" || res.Traces[7].TraceID != "tr-0292" {
		t.Fatalf("expected newest 8 traces tr-0299..tr-0292, got first=%s last=%s", res.Traces[0].TraceID, res.Traces[7].TraceID)
	}

	// 2. Non-matching secondary filter with small MaxScanSpans hits the bounded
	// inspect cap (50 <= 300) and reports Truncated=true without scanning all 300 spans.
	noMatch, err := ts.ListTraces(ctx, ListTracesQuery{
		Client:       "nonexistent-client",
		MaxScanSpans: 5,
	})
	if err != nil {
		t.Fatalf("ListTraces bounded non-match: %v", err)
	}
	if !noMatch.Truncated || noMatch.ScannedSpans != 0 || len(noMatch.Traces) != 0 {
		t.Fatalf("expected truncated=true scanned=0 len=0, got %+v", noMatch)
	}

	// 3. Inverted time range short-circuits cleanly.
	inv, err := ts.ListTraces(ctx, ListTracesQuery{
		SinceNs: base.Add(100 * time.Second).UnixNano(),
		UntilNs: base.Add(10 * time.Second).UnixNano(),
	})
	if err != nil || len(inv.Traces) != 0 || inv.Truncated {
		t.Fatalf("expected empty non-truncated result for inverted window, got %+v err=%v", inv, err)
	}
}

func BenchmarkTraceQuery_ListAndRollups_10kSpans(b *testing.B) {
	ctx := context.Background()
	ts, err := OpenTraceStore(filepath.Join(b.TempDir(), "bench-traces"), TraceStoreOptions{})
	if err != nil {
		b.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	const totalSpans = 10000
	const batchSize = 500
	payload := strings.Repeat("prompt context data ", 40) // ~800B payload per span

	for off := 0; off < totalSpans; off += batchSize {
		batch := make([]SpanRecord, 0, batchSize)
		for i := off; i < off+batchSize; i++ {
			traceIdx := i / 4
			spanInTrace := i % 4
			parent := ""
			if spanInTrace > 0 {
				parent = fmt.Sprintf("sp-%d-0", traceIdx)
			}
			repo := fmt.Sprintf("snissn/repo-%d", traceIdx%5)
			status := "ok"
			errType := ""
			if i%50 == 0 {
				status = "error"
				errType = "timeout"
			}
			batch = append(batch, SpanRecord{
				TraceID:         fmt.Sprintf("tr-%05d", traceIdx),
				SpanID:          fmt.Sprintf("sp-%d-%d", traceIdx, spanInTrace),
				ParentSpanID:    parent,
				SessionID:       fmt.Sprintf("sess-%03d", traceIdx%20),
				AgentID:         fmt.Sprintf("agent-%02d", traceIdx%10),
				Client:          "agy",
				Repo:            repo,
				OpName:          "llm.chat",
				Model:           "claude-sonnet-4-6",
				Status:          status,
				ErrorType:       errType,
				StartNs:         base.Add(time.Duration(i) * time.Millisecond).UnixNano(),
				DurationMs:      int64(20 + (i % 300)),
				InputTokens:     500,
				OutputTokens:    120,
				CacheReadTokens: 300,
				CostUSD:         0.004,
				TenantID:        fmt.Sprintf("tenant-%d", traceIdx%2),
				InputText:       payload,
				OutputText:      payload,
			})
		}
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			b.Fatalf("WriteSpans: %v", err)
		}
	}
	if err := ts.SyncDurable(); err != nil {
		b.Fatalf("SyncDurable: %v", err)
	}

	b.Run("ListTraces_Filtered", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := ts.ListTraces(ctx, ListTracesQuery{
				Repo:  "snissn/repo-1",
				Limit: 50,
				Scope: &SecurityContext{TenantID: "tenant-1"},
			})
			if err != nil || len(res.Traces) == 0 {
				b.Fatalf("ListTraces failed: len=%d err=%v", len(res.Traces), err)
			}
		}
	})

	b.Run("GetTraceTree", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tree, found, err := ts.GetTraceTree(ctx, "tr-01250", nil)
			if err != nil || !found || tree.SpanCount != 4 {
				b.Fatalf("GetTraceTree failed: found=%v err=%v", found, err)
			}
		}
	})

	b.Run("ComputeRollups_10k", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			roll, err := ts.ComputeRollups(ctx, RollupQuery{
				SinceNs: base.Add(-1 * time.Hour).UnixNano(),
				UntilNs: base.Add(1 * time.Hour).UnixNano(),
				Scope:   &SecurityContext{TenantID: "tenant-0"},
			})
			if err != nil || roll.TotalSpans == 0 {
				b.Fatalf("ComputeRollups failed: spans=%d err=%v", roll.TotalSpans, err)
			}
		}
	})
}

func TestTraceQuery_BackfillsLegacyMissingStartNsDesc(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "legacy-traces-db")

	ts, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore initial: %v", err)
	}

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	t1 := base.Add(-10 * time.Minute).UnixNano()
	t2 := base.Add(-5 * time.Minute).UnixNano()

	// Insert raw legacy span JSON lacking "start_ns_desc" directly into spans.
	legacyDoc1 := fmt.Sprintf(
		`{"trace_id":"tr-legacy-1","span_id":"sp-legacy-1","agent_id":"agent-legacy","repo":"snissn/repo-a","op_name":"llm.chat","status":"ok","start_ns":%d,"duration_ms":110,"input_tokens":200,"output_tokens":50,"input_text":"legacy prompt 1"}`,
		t1,
	)
	legacyDoc2 := fmt.Sprintf(
		`{"trace_id":"tr-legacy-2","span_id":"sp-legacy-2","agent_id":"agent-legacy","repo":"snissn/repo-b","op_name":"tool.call","status":"error","error_type":"timeout","error_message":"legacy timeout","start_ns":%d,"duration_ms":250,"input_tokens":300,"output_tokens":75}`,
		t2,
	)
	if _, err := doccodec.InsertJSON(ts.spansCollection(), SpanKey("tr-legacy-1", "sp-legacy-1"), []byte(legacyDoc1)); err != nil {
		t.Fatalf("InsertJSON legacy 1: %v", err)
	}
	if _, err := doccodec.InsertJSON(ts.spansCollection(), SpanKey("tr-legacy-2", "sp-legacy-2"), []byte(legacyDoc2)); err != nil {
		t.Fatalf("InsertJSON legacy 2: %v", err)
	}
	if err := ts.Close(); err != nil {
		t.Fatalf("Close initial: %v", err)
	}

	// Reopen: OpenTraceStore must backfill start_ns_desc for pre-existing legacy docs.
	reopened, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore reopen: %v", err)
	}
	defer reopened.Close()

	listRes, err := reopened.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces after backfill: %v", err)
	}
	if len(listRes.Traces) != 2 {
		t.Fatalf("expected 2 backfilled traces in unfiltered ListTraces, got %d (%+v)", len(listRes.Traces), listRes.Traces)
	}
	if listRes.Traces[0].TraceID != "tr-legacy-2" || listRes.Traces[1].TraceID != "tr-legacy-1" {
		t.Fatalf("unexpected trace order after backfill: %+v", listRes.Traces)
	}

	rollRes, err := reopened.ComputeRollups(ctx, RollupQuery{
		SinceNs: base.Add(-1 * time.Hour).UnixNano(),
		UntilNs: base.Add(1 * time.Hour).UnixNano(),
	})
	if err != nil {
		t.Fatalf("ComputeRollups after backfill: %v", err)
	}
	if rollRes.TotalSpans != 2 || rollRes.TotalTraces != 2 || rollRes.ErrorSpans != 1 {
		t.Fatalf("unexpected rollups after backfill: %+v", rollRes)
	}
	if rollRes.InputTokens != 500 || rollRes.OutputTokens != 125 {
		t.Fatalf("unexpected rollup token totals after backfill: in=%d out=%d", rollRes.InputTokens, rollRes.OutputTokens)
	}

	// Verify full span payload was preserved untouched by backfill.
	got, found, err := reopened.GetSpan(ctx, "tr-legacy-1", "sp-legacy-1")
	if err != nil || !found {
		t.Fatalf("GetSpan tr-legacy-1: found=%v err=%v", found, err)
	}
	if got.InputText != "legacy prompt 1" || got.StartNsDesc != startNsDesc(t1) {
		t.Fatalf("unexpected backfilled span: input=%q start_ns_desc=%d want=%d", got.InputText, got.StartNsDesc, startNsDesc(t1))
	}

	// Reopen a second time to verify idempotency and marker fast-path.
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close reopened: %v", err)
	}
	reopened2, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore second reopen: %v", err)
	}
	defer reopened2.Close()

	listRes2, err := reopened2.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil || len(listRes2.Traces) != 2 {
		t.Fatalf("ListTraces on second reopen: len=%d err=%v", len(listRes2.Traces), err)
	}
}

type xorQueryTestCipher struct {
	key byte
}

func (c xorQueryTestCipher) Encrypt(_ context.Context, aad, plaintext []byte) ([]byte, error) {
	out := make([]byte, len(plaintext))
	mask := c.key
	for _, b := range aad {
		mask ^= b
	}
	for i, b := range plaintext {
		out[i] = b ^ mask ^ byte(i)
	}
	return out, nil
}

func (c xorQueryTestCipher) Decrypt(ctx context.Context, aad, ciphertext []byte) ([]byte, error) {
	return c.Encrypt(ctx, aad, ciphertext)
}

func TestTraceQuery_RollupsDecryptErrorSampleWithCipher(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "cipher-rollups-db")
	cipher := xorQueryTestCipher{key: 0x5a}

	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		PayloadCipher: cipher,
		PayloadEncAlg: "xor-test",
		PayloadKeyID:  "k1",
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	_, err = ts.WriteSpans(ctx, []SpanRecord{
		{
			TraceID:      "tr-enc-1",
			SpanID:       "sp-enc-1",
			AgentID:      "agent-enc",
			Status:       "error",
			ErrorType:    "timeout",
			ErrorMessage: "upstream deadline exceeded",
			StartNs:      base.Add(-5 * time.Minute).UnixNano(),
			DurationMs:   300,
			InputText:    "sensitive prompt",
		},
		{
			TraceID:      "tr-enc-2",
			SpanID:       "sp-enc-2",
			AgentID:      "agent-enc",
			Status:       "error",
			ErrorType:    "rate_limit",
			ErrorMessage: "429 retry after 30s",
			StartNs:      base.Add(-2 * time.Minute).UnixNano(),
			DurationMs:   120,
		},
	})
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	// RedactPayloads=false: SampleMessage must be decrypted plaintext.
	rollPlain, err := ts.ComputeRollups(ctx, RollupQuery{
		SinceNs: base.Add(-1 * time.Hour).UnixNano(),
		UntilNs: base.Add(1 * time.Hour).UnixNano(),
		Scope:   &SecurityContext{RedactPayloads: false},
	})
	if err != nil {
		t.Fatalf("ComputeRollups plaintext: %v", err)
	}
	if len(rollPlain.TopErrors) != 2 {
		t.Fatalf("expected 2 error groups, got %d (%+v)", len(rollPlain.TopErrors), rollPlain.TopErrors)
	}
	gotSamples := make(map[string]string, len(rollPlain.TopErrors))
	for _, eg := range rollPlain.TopErrors {
		gotSamples[eg.ErrorType] = eg.SampleMessage
	}
	if gotSamples["timeout"] != "upstream deadline exceeded" {
		t.Fatalf("expected decrypted timeout SampleMessage, got %q", gotSamples["timeout"])
	}
	if gotSamples["rate_limit"] != "429 retry after 30s" {
		t.Fatalf("expected decrypted rate_limit SampleMessage, got %q", gotSamples["rate_limit"])
	}

	// RedactPayloads=true: SampleMessage must be empty.
	rollRedacted, err := ts.ComputeRollups(ctx, RollupQuery{
		SinceNs: base.Add(-1 * time.Hour).UnixNano(),
		UntilNs: base.Add(1 * time.Hour).UnixNano(),
		Scope:   &SecurityContext{RedactPayloads: true},
	})
	if err != nil {
		t.Fatalf("ComputeRollups redacted: %v", err)
	}
	if len(rollRedacted.TopErrors) != 2 {
		t.Fatalf("expected 2 redacted error groups, got %d", len(rollRedacted.TopErrors))
	}
	for _, eg := range rollRedacted.TopErrors {
		if eg.SampleMessage != "" {
			t.Fatalf("expected empty SampleMessage when RedactPayloads=true for %q, got %q", eg.ErrorType, eg.SampleMessage)
		}
	}
}

func populateLargeTraceFixture(tb testing.TB, enableRLS bool, numTraces, spansPerTrace int) (*TraceStore, time.Time) {
	tb.Helper()
	ts, err := OpenTraceStore(filepath.Join(tb.TempDir(), "traces-large-db"), TraceStoreOptions{
		EnableEngineRLS: enableRLS,
	})
	if err != nil {
		tb.Fatalf("OpenTraceStore(rls=%v): %v", enableRLS, err)
	}
	tb.Cleanup(func() { _ = ts.Close() })

	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	batch := make([]SpanRecord, 0, 256)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			tb.Fatalf("WriteSpans: %v", err)
		}
		batch = batch[:0]
	}

	// Each trace i in [0, numTraces) has spansPerTrace spans:
	// - Root span at t0 = base + i*10s - 120s (deliberately older than newer traces' spans
	//   so naive early-stop without ListByTraceID completion would miss root metadata,
	//   duration, and earlier child spans).
	// - Child spans spread up to latestStart = base + i*10s + 9s.
	for i := 0; i < numTraces; i++ {
		tid := fmt.Sprintf("tr-%04d", i)
		tenant := "tenant-a"
		repo := "tree-db/treedb"
		if i%2 == 1 {
			tenant = "tenant-b"
			repo = "tree-db/treedb-repo-mcp"
		}
		latestBase := base.Add(time.Duration(i) * 10 * time.Second)
		rootStart := latestBase.Add(-120 * time.Second)
		rootID := fmt.Sprintf("sp-%04d-root", i)
		batch = append(batch, SpanRecord{
			TraceID:     tid,
			SpanID:      rootID,
			SessionID:   fmt.Sprintf("sess-%04d", i%16),
			AgentID:     fmt.Sprintf("agent-%02d", i%8),
			Client:      "agy",
			Repo:        repo,
			OpName:      "agent.turn",
			Provider:    "anthropic",
			Model:       "claude-sonnet-4-6",
			Status:      "ok",
			StartNs:     rootStart.UnixNano(),
			DurationMs:  500,
			InputTokens: 100,
			TenantID:    tenant,
			ACLGroups:   []string{"team-core"},
		})
		for sIdx := 1; sIdx < spansPerTrace; sIdx++ {
			st := "ok"
			errType := ""
			tool := "search_code"
			if sIdx == spansPerTrace-1 {
				tool = "find_symbol"
				if i%5 == 0 {
					st = "error"
					errType = "timeout"
				}
			}
			// Latest span is at latestBase + 9s; intermediate spans earlier.
			spanStart := latestBase.Add(time.Duration(sIdx) * 100 * time.Millisecond)
			if sIdx == spansPerTrace-1 {
				spanStart = latestBase.Add(9 * time.Second)
			}
			batch = append(batch, SpanRecord{
				TraceID:      tid,
				SpanID:       fmt.Sprintf("sp-%04d-%02d", i, sIdx),
				ParentSpanID: rootID,
				SessionID:    fmt.Sprintf("sess-%04d", i%16),
				AgentID:      fmt.Sprintf("agent-%02d", i%8),
				Client:       "agy",
				Repo:         repo,
				OpName:       "tool.call",
				ToolName:     tool,
				Status:       st,
				ErrorType:    errType,
				StartNs:      spanStart.UnixNano(),
				DurationMs:   50,
				InputTokens:  10,
				TenantID:     tenant,
				ACLGroups:    []string{"team-core"},
			})
			if len(batch) >= 256 {
				flush()
			}
		}
	}
	flush()
	return ts, base
}

func TestListTraces_EarlyStopPreservesNewestOrderAndRLS(t *testing.T) {
	ctx := context.Background()
	const (
		numTraces     = 260
		spansPerTrace = 20 // 5,200 spans total
		limit         = 20
	)
	for _, enableRLS := range []bool{false, true} {
		t.Run(fmt.Sprintf("EngineRLS=%v", enableRLS), func(t *testing.T) {
			ts, _ := populateLargeTraceFixture(t, enableRLS, numTraces, spansPerTrace)

			// 1. Default newest-first query (Limit=20, Offset=0, Query="", MaxScanSpans=0)
			// must early-stop well below DefaultMaxScanSpans while preserving exact
			// multi-span metadata via ListByTraceID completion.
			res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: limit})
			if err != nil {
				t.Fatalf("ListTraces: %v", err)
			}
			if len(res.Traces) != limit {
				t.Fatalf("expected %d traces, got %d", limit, len(res.Traces))
			}
			if res.Truncated {
				t.Fatalf("expected Truncated=false for normal page-limit early stop (not scan-budget exhaustion)")
			}
			if res.ScannedSpans >= 1000 {
				t.Fatalf("expected early-stop ScannedSpans << %d (want < 1000), got %d", DefaultMaxScanSpans, res.ScannedSpans)
			}
			for i, tr := range res.Traces {
				wantIdx := numTraces - 1 - i
				wantID := fmt.Sprintf("tr-%04d", wantIdx)
				if tr.TraceID != wantID {
					t.Fatalf("trace[%d]: got %q, want %q", i, tr.TraceID, wantID)
				}
				if tr.SpanCount != spansPerTrace {
					t.Fatalf("trace %s: got SpanCount=%d, want %d", tr.TraceID, tr.SpanCount, spansPerTrace)
				}
				if tr.RootOpName != "agent.turn" {
					t.Fatalf("trace %s: got RootOpName=%q, want agent.turn", tr.TraceID, tr.RootOpName)
				}
				// Duration spans from rootStart (latestBase-120s) to latest span end (latestBase+9s+50ms) = 129050ms.
				if tr.DurationMs != 129050 {
					t.Fatalf("trace %s: got DurationMs=%d, want 129050", tr.TraceID, tr.DurationMs)
				}
				wantInputTokens := int64(100 + (spansPerTrace-1)*10)
				if tr.InputTokens != wantInputTokens {
					t.Fatalf("trace %s: got InputTokens=%d, want %d", tr.TraceID, tr.InputTokens, wantInputTokens)
				}
				wantErr := 0
				if wantIdx%5 == 0 {
					wantErr = 1
				}
				if tr.ErrorCount != wantErr {
					t.Fatalf("trace %s: got ErrorCount=%d, want %d", tr.TraceID, tr.ErrorCount, wantErr)
				}
				if len(tr.Tools) != 2 || tr.Tools[0] != "find_symbol" || tr.Tools[1] != "search_code" {
					t.Fatalf("trace %s: unexpected Tools=%v", tr.TraceID, tr.Tools)
				}
			}

			// 2. Offset > 0 fallback still returns exact paginated slice.
			page2, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10, Offset: 5})
			if err != nil {
				t.Fatalf("ListTraces offset=5: %v", err)
			}
			if len(page2.Traces) != 10 {
				t.Fatalf("offset=5: got %d traces, want 10", len(page2.Traces))
			}
			for i, tr := range page2.Traces {
				wantID := fmt.Sprintf("tr-%04d", numTraces-1-5-i)
				if tr.TraceID != wantID {
					t.Fatalf("offset=5 trace[%d]: got %q, want %q", i, tr.TraceID, wantID)
				}
			}

			// 3. RLS tenant isolation: tenant-a must ONLY see even-numbered traces with exact counts.
			rlsRes, err := ts.ListTraces(ctx, ListTracesQuery{
				Limit: 10,
				Scope: &SecurityContext{TenantID: "tenant-a"},
			})
			if err != nil {
				t.Fatalf("ListTraces tenant-a: %v", err)
			}
			if len(rlsRes.Traces) != 10 {
				t.Fatalf("tenant-a: got %d traces, want 10", len(rlsRes.Traces))
			}
			for i, tr := range rlsRes.Traces {
				wantIdx := (numTraces - 2) - 2*i
				wantID := fmt.Sprintf("tr-%04d", wantIdx)
				if tr.TraceID != wantID {
					t.Fatalf("tenant-a trace[%d]: got %q, want %q", i, tr.TraceID, wantID)
				}
				if tr.SpanCount != spansPerTrace {
					t.Fatalf("tenant-a trace %s: got SpanCount=%d, want %d", tr.TraceID, tr.SpanCount, spansPerTrace)
				}
				if tr.Repo != "tree-db/treedb" {
					t.Fatalf("tenant-a trace %s leaked repo %q", tr.TraceID, tr.Repo)
				}
			}
		})
	}
}

func BenchmarkListTraces_LargeStore(b *testing.B) {
	ctx := context.Background()
	for _, enableRLS := range []bool{false, true} {
		b.Run(fmt.Sprintf("EngineRLS=%v", enableRLS), func(b *testing.B) {
			ts, _ := populateLargeTraceFixture(b, enableRLS, 260, 20) // 5,200 spans across 260 traces
			b.ReportAllocs()
			b.ResetTimer()
			var totalScanned int64
			for i := 0; i < b.N; i++ {
				res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 20})
				if err != nil {
					b.Fatalf("ListTraces: %v", err)
				}
				if len(res.Traces) != 20 {
					b.Fatalf("expected 20 traces, got %d", len(res.Traces))
				}
				totalScanned += int64(res.ScannedSpans)
			}
			b.ReportMetric(float64(totalScanned)/float64(b.N), "scanned_spans/op")
		})
	}
}

func TestListTraces_EarlyStopEncryptedMetadataOnlyAndDescFieldOrder(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-enc-order-db")
	cipher := xorQueryTestCipher{key: 0x3c}

	// Write encrypted multi-span traces: newest trace has older span with
	// Model="old-model" / Provider="old-provider" / ErrorType="old-error" and
	// newer span with Model="new-model" / Provider="new-provider" / ErrorType="new-error".
	writer, err := OpenTraceStore(dir, TraceStoreOptions{
		PayloadCipher:   cipher,
		PayloadEncAlg:   "xor-test",
		PayloadKeyID:    "k1",
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore writer: %v", err)
	}
	base := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	spans := []SpanRecord{
		// Older filler traces so Limit=1 triggers early stop.
		{
			TraceID:    "tr-older-1",
			SpanID:     "sp-older-1",
			OpName:     "llm.chat",
			Model:      "filler-model",
			Status:     "ok",
			StartNs:    base.Add(-30 * time.Minute).UnixNano(),
			DurationMs: 100,
			InputText:  "secret filler 1",
			TenantID:   "tenant-a",
		},
		{
			TraceID:    "tr-older-2",
			SpanID:     "sp-older-2",
			OpName:     "llm.chat",
			Model:      "filler-model",
			Status:     "ok",
			StartNs:    base.Add(-20 * time.Minute).UnixNano(),
			DurationMs: 100,
			InputText:  "secret filler 2",
			TenantID:   "tenant-a",
		},
		// Target newest multi-span trace: root span is older than filler-2!
		{
			TraceID:      "tr-newest",
			SpanID:       "sp-newest-root",
			OpName:       "agent.turn",
			SessionID:    "sess-old",
			Provider:     "old-provider",
			Model:        "old-model",
			Status:       "error",
			ErrorType:    "old-error",
			ErrorMessage: "encrypted old error",
			StartNs:      base.Add(-25 * time.Minute).UnixNano(),
			DurationMs:   100,
			InputText:    "encrypted root prompt",
			TenantID:     "tenant-a",
		},
		{
			TraceID:      "tr-newest",
			SpanID:       "sp-newest-child",
			ParentSpanID: "sp-newest-root",
			OpName:       "llm.chat",
			SessionID:    "sess-new",
			Provider:     "new-provider",
			Model:        "new-model",
			Status:       "error",
			ErrorType:    "new-error",
			ErrorMessage: "encrypted new error",
			StartNs:      base.Add(-1 * time.Minute).UnixNano(),
			DurationMs:   200,
			InputText:    "encrypted child prompt",
			TenantID:     "tenant-a",
		},
	}
	if _, err := writer.WriteSpans(ctx, spans); err != nil {
		_ = writer.Close()
		t.Fatalf("WriteSpans: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close writer: %v", err)
	}

	// Reopen WITHOUT PayloadCipher: ListTraces must succeed on early-stopped
	// encrypted multi-span traces without attempting payload decryption!
	readerNoCipher, err := OpenTraceStore(dir, TraceStoreOptions{
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore without cipher: %v", err)
	}
	defer readerNoCipher.Close()

	earlyRes, err := readerNoCipher.ListTraces(ctx, ListTracesQuery{
		Limit: 1,
		Scope: &SecurityContext{RedactPayloads: true},
	})
	if err != nil {
		t.Fatalf("ListTraces early-stop without cipher: %v", err)
	}
	fullRes, err := readerNoCipher.ListTraces(ctx, ListTracesQuery{
		Limit:        1,
		MaxScanSpans: 100,
		Scope:        &SecurityContext{RedactPayloads: true},
	})
	if err != nil {
		t.Fatalf("ListTraces full-scan without cipher: %v", err)
	}
	if len(earlyRes.Traces) != 1 || len(fullRes.Traces) != 1 {
		t.Fatalf("expected 1 trace in both results, got early=%d full=%d", len(earlyRes.Traces), len(fullRes.Traces))
	}
	got, want := earlyRes.Traces[0], fullRes.Traces[0]
	if got.TraceID != "tr-newest" || got.SpanCount != 2 || got.RootOpName != "agent.turn" {
		t.Fatalf("unexpected early-stop summary: %+v", got)
	}
	if got.Model != "new-model" || got.Provider != "new-provider" || got.SessionID != "sess-new" || got.ErrorType != "new-error" {
		t.Fatalf("expected newest-span fields (desc order), got Model=%q Provider=%q SessionID=%q ErrorType=%q", got.Model, got.Provider, got.SessionID, got.ErrorType)
	}
	if got.Model != want.Model || got.Provider != want.Provider || got.SessionID != want.SessionID || got.ErrorType != want.ErrorType || got.SpanCount != want.SpanCount || got.DurationMs != want.DurationMs || got.ErrorCount != want.ErrorCount {
		t.Fatalf("early-stop summary diverged from full-scan summary:\nearly=%+v\nfull =%+v", got, want)
	}
}

func TestListTraces_PageLimitNotTruncatedNegativeStartNsAndCompletionBudget(t *testing.T) {
	ctx := context.Background()

	t.Run("PageLimit50Of51NotTruncated", func(t *testing.T) {
		ts := openTestTraceStore(t)
		base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		spans := make([]SpanRecord, 51)
		for i := 0; i < 51; i++ {
			spans[i] = SpanRecord{
				TraceID:    fmt.Sprintf("tr-%03d", i),
				SpanID:     fmt.Sprintf("sp-%03d", i),
				OpName:     "llm.chat",
				Status:     "ok",
				StartNs:    base.Add(time.Duration(i) * time.Second).UnixNano(),
				DurationMs: 10,
			}
		}
		if _, err := ts.WriteSpans(ctx, spans); err != nil {
			t.Fatalf("WriteSpans: %v", err)
		}
		res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 50})
		if err != nil {
			t.Fatalf("ListTraces: %v", err)
		}
		if len(res.Traces) != 50 {
			t.Fatalf("expected 50 traces, got %d", len(res.Traces))
		}
		if res.Truncated {
			t.Fatalf("expected Truncated=false for normal 50-of-51 page limit, got true")
		}
		if !res.HasMore {
			t.Fatalf("expected HasMore=true for 50-of-51 early-stopped page")
		}
		if res.Traces[0].TraceID != "tr-050" || res.Traces[49].TraceID != "tr-001" {
			t.Fatalf("unexpected page order: first=%q last=%q", res.Traces[0].TraceID, res.Traces[49].TraceID)
		}
	})

	t.Run("NegativeStartNsCutoffUsesIndexKey", func(t *testing.T) {
		ts := openTestTraceStore(t)
		// Lexical trace ID order is tr-a (-3) -> tr-b (-5) -> tr-z (-1); all
		// map to the same startNsDesc key (math.MaxInt64), so Limit=1 must NOT
		// prematurely stop before visiting tr-z.
		spans := []SpanRecord{
			{TraceID: "tr-a", SpanID: "sp-a", OpName: "op", Status: "ok", StartNs: -3, DurationMs: 5},
			{TraceID: "tr-b", SpanID: "sp-b", OpName: "op", Status: "ok", StartNs: -5, DurationMs: 5},
			{TraceID: "tr-z", SpanID: "sp-z", OpName: "op", Status: "ok", StartNs: -1, DurationMs: 5},
		}
		if _, err := ts.WriteSpans(ctx, spans); err != nil {
			t.Fatalf("WriteSpans: %v", err)
		}
		res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 1})
		if err != nil {
			t.Fatalf("ListTraces negative StartNs: %v", err)
		}
		if len(res.Traces) != 1 {
			t.Fatalf("expected 1 trace, got %d", len(res.Traces))
		}
		if res.Traces[0].TraceID != "tr-z" {
			t.Fatalf("expected newest negative StartNs trace tr-z, got %q", res.Traces[0].TraceID)
		}
		if res.Truncated {
			t.Fatalf("expected Truncated=false for negative StartNs page")
		}
		if !res.HasMore {
			t.Fatalf("expected HasMore=true when 1 of 3 negative StartNs traces returned")
		}
	})

	t.Run("CompletionRespectsMaxScanBudget", func(t *testing.T) {
		ts := openTestTraceStore(t)
		base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		// Trace 2 (newest): 4 spans (1 newest error/model span + 3 older ok spans
		// whose SpanIDs sort lexically BEFORE sp-2-z-new so a truncated trace_id
		// index read would miss sp-2-z-new unless the discovered accumulator is
		// preserved!).
		// Trace 1 (middle): 4 spans (1 recent + 3 older)
		// Trace 0 (oldest): 1 span (triggers early stop after Limit=2)
		newestStart := base.Add(30 * time.Second).UnixNano()
		var spans []SpanRecord
		spans = append(spans,
			SpanRecord{
				TraceID:    "tr-2",
				SpanID:     "sp-2-z-new",
				OpName:     "tool",
				Model:      "newest-model",
				Status:     "error",
				ErrorType:  "newest-err",
				StartNs:    newestStart,
				DurationMs: 10,
			},
			SpanRecord{TraceID: "tr-1", SpanID: "sp-1-z-new", OpName: "tool", Model: "tr1-model", Status: "ok", StartNs: base.Add(20 * time.Second).UnixNano(), DurationMs: 10},
			SpanRecord{TraceID: "tr-0", SpanID: "sp-0-old", OpName: "tool", Status: "ok", StartNs: base.Add(10 * time.Second).UnixNano(), DurationMs: 10},
		)
		for i := 0; i < 3; i++ {
			spans = append(spans,
				SpanRecord{TraceID: "tr-2", SpanID: fmt.Sprintf("sp-2-a-old-%d", i), OpName: "op", Model: "old-model", Status: "ok", StartNs: base.Add(time.Duration(i) * time.Second).UnixNano(), DurationMs: 10},
				SpanRecord{TraceID: "tr-1", SpanID: fmt.Sprintf("sp-1-a-old-%d", i), OpName: "op", Model: "old-model", Status: "ok", StartNs: base.Add(time.Duration(i) * time.Second).UnixNano(), DurationMs: 10},
			)
		}
		if _, err := ts.WriteSpans(ctx, spans); err != nil {
			t.Fatalf("WriteSpans: %v", err)
		}

		// With MaxScanSpans=5 and Limit=2: initial scan reads 2 spans (tr-2, tr-1)
		// before stopping at tr-0; remaining budget is 3, which cannot complete all
		// 4+4=8 spans of tr-2 & tr-1 -> must stop at budget, account for completed
		// spans in ScannedSpans (5), set Truncated=true, AND preserve tr-2's
		// discovered newest span metadata (LatestStartNs, Model, Status, ErrorType).
		res, err := ts.listTracesWithEarlyStop(ctx, ListTracesQuery{Limit: 2, MaxScanSpans: 5}, true)
		if err != nil {
			t.Fatalf("listTracesWithEarlyStop: %v", err)
		}
		if len(res.Traces) != 2 {
			t.Fatalf("expected 2 traces, got %d", len(res.Traces))
		}
		if !res.Truncated {
			t.Fatalf("expected Truncated=true when completion exceeds remaining maxScan budget")
		}
		if res.ScannedSpans != 5 {
			t.Fatalf("expected ScannedSpans=5 (2 initial + 3 completion within budget), got %d", res.ScannedSpans)
		}
		if res.Traces[0].TraceID != "tr-2" {
			t.Fatalf("expected tr-2 first, got %q", res.Traces[0].TraceID)
		}
		if res.Traces[0].LatestStartNs != newestStart || res.Traces[0].Model != "newest-model" || res.Traces[0].Status != "error" || res.Traces[0].ErrorType != "newest-err" {
			t.Fatalf("truncated completion lost discovered newest span metadata: %+v", res.Traces[0])
		}
	})

	t.Run("SingleMultiSpanTraceLimit1HasMoreFalse", func(t *testing.T) {
		ts := openTestTraceStore(t)
		spans := []SpanRecord{
			{TraceID: "tr-only", SpanID: "sp-new", OpName: "tool", Status: "ok", StartNs: 100, DurationMs: 5},
			{TraceID: "tr-only", SpanID: "sp-old", OpName: "root", Status: "ok", StartNs: 90, DurationMs: 15},
		}
		if _, err := ts.WriteSpans(ctx, spans); err != nil {
			t.Fatalf("WriteSpans: %v", err)
		}
		res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 1})
		if err != nil {
			t.Fatalf("ListTraces: %v", err)
		}
		if len(res.Traces) != 1 || res.Traces[0].TraceID != "tr-only" || res.Traces[0].SpanCount != 2 {
			t.Fatalf("unexpected single-trace result: %+v", res.Traces)
		}
		if res.HasMore {
			t.Fatalf("expected HasMore=false when only 1 distinct trace exists (with 2 spans) and Limit=1")
		}
		if res.Truncated {
			t.Fatalf("expected Truncated=false for single 2-span trace")
		}
	})
}
