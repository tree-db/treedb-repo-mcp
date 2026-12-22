package traces

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// claudeLog builds one stored Claude Code log event, at second at.
func claudeLog(id string, at int, attrs map[string]string, edit func(*SpanRecord)) SpanRecord {
	raw, _ := json.Marshal(attrs)
	sp := SpanRecord{
		TraceID: "sess-1", SpanID: "log-" + id, SessionID: "sess-1", Client: "claude-code",
		TenantID: "tenant-a", OpName: "log_event", Status: "ok",
		StartNs: int64(at) * int64(time.Second), AttributesJSON: string(raw),
	}
	if edit != nil {
		edit(&sp)
	}
	return sp
}

func claudeFixture() []SpanRecord {
	at := func(event, prompt string, more ...string) map[string]string {
		m := map[string]string{"event.name": event}
		if prompt != "" {
			m["prompt.id"] = prompt
		}
		for i := 0; i+1 < len(more); i += 2 {
			m[more[i]] = more[i+1]
		}
		return m
	}
	tool := func(name string, ms int64, status string) func(*SpanRecord) {
		return func(sp *SpanRecord) {
			sp.OpName, sp.ToolName, sp.DurationMs, sp.Status = "execute_tool", name, ms, status
		}
	}
	return []SpanRecord{
		claudeLog("boot", 1, at("plugin_loaded", ""), nil),
		claudeLog("p1", 10, at("user_prompt", "secret-prompt-1"), func(sp *SpanRecord) { sp.InputText = "needle prompt" }),
		claudeLog("h1s", 11, at("hook_execution_start", "secret-prompt-1", "hook_name", "PreToolUse:Bash"), nil),
		claudeLog("h1e", 13, at("hook_execution_complete", "secret-prompt-1", "hook_name", "PreToolUse:Bash"), nil),
		claudeLog("api1", 14, at("claude_code.api_request", "secret-prompt-1"), func(sp *SpanRecord) {
			sp.OpName, sp.Model, sp.InputTokens, sp.OutputTokens, sp.CostUSD, sp.DurationMs = "chat", "model-x", 100, 20, 0.25, 1000
		}),
		claudeLog("t1d", 15, at("tool_decision", "secret-prompt-1", "tool_use_id", "secret-tool-1", "decision", "accept"), tool("Bash", 0, "ok")),
		claudeLog("t1r", 18, at("tool_result", "secret-prompt-1", "tool_use_id", "secret-tool-1"), tool("Bash", 2500, "error")),
		claudeLog("h2s", 19, at("hook_execution_start", "secret-prompt-1", "hook_name", "PostToolUse:Bash"), nil),
		claudeLog("h2e", 20, at("hook_execution_complete", "secret-prompt-1", "hook_name", "PostToolUse:Bash"), nil),
		claudeLog("p2", 30, at("user_prompt", "secret-prompt-2"), nil),
		claudeLog("t2d", 31, at("tool_decision", "secret-prompt-2", "tool_use_id", "secret-tool-2", "decision", "reject"), tool("Write", 0, "ok")),
		claudeLog("h3s", 32, at("hook_execution_start", "secret-prompt-2", "hook_name", "Stop"), nil),
		claudeLog("h3e", 33, at("hook_execution_complete", "secret-prompt-2", "hook_name", "Stop"), nil),
	}
}

// outline prints a tree as nested names, so a test can compare its whole shape.
func outline(nodes []*SpanNode) string {
	parts := make([]string, 0, len(nodes))
	for _, n := range nodes {
		name := strings.TrimPrefix(n.Span.SpanID, "log-")
		if strings.HasPrefix(n.Span.SpanID, viewSpanPrefix) {
			name = n.Span.OpName
		}
		if len(n.Children) > 0 {
			name += "[" + outline(n.Children) + "]"
		}
		parts = append(parts, name)
	}
	return strings.Join(parts, " ")
}

func walkSpanNodes(nodes []*SpanNode, visit func(*SpanNode)) {
	for _, n := range nodes {
		visit(n)
		walkSpanNodes(n.Children, visit)
	}
}

func mustTree(t testing.TB, tree *TraceTree, found bool, err error) *TraceTree {
	t.Helper()
	if err != nil || !found {
		t.Fatalf("read trace: found=%v err=%v", found, err)
	}
	return tree
}

const claudeFixtureShape = "Session events[boot] " +
	"Turn 1[p1 Hooks (2)[h1e h2e] api1 t1r] " +
	"Turn 2[p2 t2d Hooks (1)[h3e]]"

func TestGetTraceTurns_GroupsClaudeSession(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	fixture := claudeFixture()
	if _, err := ts.WriteSpans(ctx, fixture); err != nil {
		t.Fatal(err)
	}
	tree, found, err := ts.GetTraceTree(ctx, "sess-1", nil)
	flat := mustTree(t, tree, found, err)
	tree, found, err = ts.GetTraceTurns(ctx, "sess-1", nil)
	turns := mustTree(t, tree, found, err)

	if len(flat.Roots) != len(fixture) {
		t.Fatalf("GetTraceTree must stay flat, got %d roots", len(flat.Roots))
	}
	if got := outline(turns.Roots); got != claudeFixtureShape {
		t.Fatalf("shape\n got %s\nwant %s", got, claudeFixtureShape)
	}

	// Totals match the flat tree, and stored spans are counted once.
	a, b := *flat, *turns
	a.Roots, b.Roots = nil, nil
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Fatalf("totals changed\n flat %+v\nturns %+v", a, b)
	}
	var tokens int64
	var cost float64
	seen := map[string]int{}
	byID := map[string]*SpanNode{}
	walkSpanNodes(turns.Roots, func(n *SpanNode) {
		tokens += n.Span.InputTokens + n.Span.OutputTokens
		cost += n.Span.CostUSD
		seen[n.Span.SpanID]++
		byID[n.Span.SpanID] = n
		for _, id := range n.MergedSpanIDs {
			seen[id]++
		}
	})
	if tokens != 120 || cost != 0.25 {
		t.Fatalf("sum over nodes: tokens=%d cost=%v, want 120 and 0.25", tokens, cost)
	}
	for _, sp := range fixture {
		if seen[sp.SpanID] != 1 {
			t.Errorf("stored span %s appears %d times, want once", sp.SpanID, seen[sp.SpanID])
		}
	}

	call := byID["log-t1r"]
	if call.Decision != "accept" || !slices.Equal(call.MergedSpanIDs, []string{"log-t1d"}) ||
		call.Span.DurationMs != 2500 || call.Span.Status != "error" || call.Span.StartNs != 15_500*int64(time.Millisecond) {
		t.Fatalf("a merged tool call must end when its result was logged: %+v", call)
	}
	if api := byID["log-api1"].Span; api.StartNs != 13*int64(time.Second) {
		t.Fatalf("a model call must end when it was logged: %+v", api)
	}
	if got := byID["log-t2d"].Decision; got != "reject" {
		t.Fatalf("a refused call must show its decision, got %q", got)
	}
	hook := byID["log-h1e"]
	if hook.Label != "PreToolUse:Bash" || hook.Span.DurationMs != 2000 || hook.Span.StartNs != 11*int64(time.Second) {
		t.Fatalf("merged hook: %+v", hook)
	}
	if turn := turns.Roots[1].Span; turn.StartNs != 10*int64(time.Second) || turn.DurationMs != 10_000 {
		t.Fatalf("turn time: start=%d duration=%d, want 10s and 10000ms", turn.StartNs, turn.DurationMs)
	}

	// Synthetic IDs are stable, and cannot be read as spans.
	tree, found, err = ts.GetTraceTurns(ctx, "sess-1", nil)
	again := mustTree(t, tree, found, err)
	id := turns.Roots[1].Span.SpanID
	if !strings.HasPrefix(id, viewSpanPrefix) || again.Roots[1].Span.SpanID != id {
		t.Fatalf("synthetic id %q then %q", id, again.Roots[1].Span.SpanID)
	}
	if _, found, err := ts.GetSpanScoped(ctx, "sess-1", id, nil); err != nil || found {
		t.Fatalf("synthetic span must not be readable: found=%v err=%v", found, err)
	}
}

func TestGetTraceTurns_RedactedCallerGetsShapeOnly(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	if _, err := ts.WriteSpans(ctx, claudeFixture()); err != nil {
		t.Fatal(err)
	}
	tree, found, err := ts.GetTraceTurns(ctx, "sess-1", &SecurityContext{TenantID: "tenant-a", RedactPayloads: true})
	turns := mustTree(t, tree, found, err)
	if got := outline(turns.Roots); got != claudeFixtureShape {
		t.Fatalf("shape\n got %s\nwant %s", got, claudeFixtureShape)
	}
	raw, err := json.Marshal(turns)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"secret-", "needle", "PreToolUse", "accept", "reject", "user_prompt"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("redacted view contains %q", leak)
		}
	}
	if _, found, err := ts.GetTraceTurns(ctx, "sess-1", &SecurityContext{TenantID: "tenant-b"}); err != nil || found {
		t.Fatalf("other tenant: found=%v err=%v", found, err)
	}
}

// A session can be picked up after its first prompt, with a call already running.
func TestGetTraceTurns_CoversWorkBeforeTheFirstEvent(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		claudeLog("api", 10, map[string]string{"event.name": "api_request", "prompt.id": "p"}, func(sp *SpanRecord) { sp.DurationMs = 2000 }),
	}); err != nil {
		t.Fatal(err)
	}
	tree, found, err := ts.GetTraceTurns(ctx, "sess-1", nil)
	got := mustTree(t, tree, found, err)
	if got.StartNs != 8*int64(time.Second) || got.EndNs != 10*int64(time.Second) || got.DurationMs != 2000 {
		t.Fatalf("start=%d end=%d duration=%d, want 8s to 10s", got.StartNs, got.EndNs, got.DurationMs)
	}
}

func TestGetTraceTurns_KeepsUnnamedHooksApart(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		claudeLog("start", 1, map[string]string{"event.name": "hook_execution_start", "prompt.id": "p"}, nil),
		claudeLog("end", 9, map[string]string{"event.name": "hook_execution_complete", "prompt.id": "p"}, nil),
	}); err != nil {
		t.Fatal(err)
	}
	tree, found, err := ts.GetTraceTurns(ctx, "sess-1", nil)
	if got, want := outline(mustTree(t, tree, found, err).Roots), "Turn 1[Hooks (2)[start end]]"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// Retention deletes the prompt IDs of old events. They are not events without a prompt.
func TestGetTraceTurns_KeepsPrunedEventsApart(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	spans := claudeFixture()
	if _, err := ts.WriteSpans(ctx, append(spans, claudeLog("late", 40, map[string]string{"event.name": "plugin_loaded"}, nil))); err != nil {
		t.Fatal(err)
	}
	const pruned = "Older events, details deleted[boot p1 h1s h1e api1 t1d t1r h2s h2e]"
	for _, step := range []struct {
		cutoff int64 // second
		want   string
	}{
		{25, pruned + " Turn 1[p2 t2d Hooks (1)[h3e]] Session events[late]"},
		{100, strings.TrimSuffix(pruned, "]") + " p2 t2d h3s h3e late]"},
	} {
		if _, err := ts.Prune(ctx, time.Unix(step.cutoff, 0).Add(ts.opts.RawPayloadTTL)); err != nil {
			t.Fatal(err)
		}
		for _, scope := range []*SecurityContext{nil, {RedactPayloads: true}} {
			tree, found, err := ts.GetTraceTurns(ctx, "sess-1", scope)
			if got := outline(mustTree(t, tree, found, err).Roots); got != step.want {
				t.Fatalf("cutoff %d redacted=%v\n got %s\nwant %s", step.cutoff, scope != nil, got, step.want)
			}
		}
	}
}

func TestGetTraceTurns_KeepsUnusualPairs(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	decision := func(id string, at int) SpanRecord {
		return claudeLog(id, at, map[string]string{"event.name": "tool_decision", "prompt.id": "p", "tool_use_id": "same"}, nil)
	}
	result := func(id string, at int) SpanRecord {
		return claudeLog(id, at, map[string]string{"event.name": "tool_result", "prompt.id": "p", "tool_use_id": "same"}, nil)
	}
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		result("early", 1), decision("d1", 2), decision("d2", 3), decision("d3", 4), result("r1", 5), result("r2", 6),
		claudeLog("hook-end", 7, map[string]string{"event.name": "hook_execution_complete", "prompt.id": "p", "hook_name": "Stop"}, nil),
		claudeLog("broken", 8, nil, func(sp *SpanRecord) { sp.AttributesJSON = "{not json" }),
	}); err != nil {
		t.Fatal(err)
	}
	tree, found, err := ts.GetTraceTurns(ctx, "sess-1", nil)
	want := "Turn 1[early d3 r1 r2 Hooks (1)[hook-end]] Session events[broken]"
	if got := outline(mustTree(t, tree, found, err).Roots); got != want {
		t.Fatalf("shape\n got %s\nwant %s", got, want)
	}
}

func TestGetTraceTurns_PairsOnlyWhatIsCertain(t *testing.T) {
	log := func(id string, at int, event, hook, tool, decision string) SpanRecord {
		attrs := map[string]string{"event.name": event, "prompt.id": "p"}
		for k, v := range map[string]string{"hook_name": hook, "tool_use_id": tool, "decision": decision} {
			if v != "" {
				attrs[k] = v
			}
		}
		return claudeLog(id, at, attrs, nil)
	}
	const start, done = "hook_execution_start", "hook_execution_complete"
	for name, tc := range map[string]struct {
		spans []SpanRecord
		want  map[string]string // merged span -> its partner
	}{
		"a refusal is not the approval": {[]SpanRecord{
			log("no", 1, "tool_decision", "", "call", "reject"), log("yes", 2, "tool_decision", "", "call", "accept"), log("result", 3, "tool_result", "", "call", ""),
		}, map[string]string{"log-result": "log-yes"}},
		"hooks of two calls finish in the other order": {[]SpanRecord{
			log("a1", 1, start, "Pre", "a", ""), log("b1", 2, start, "Pre", "b", ""), log("b2", 3, done, "Pre", "b", ""), log("a2", 4, done, "Pre", "a", ""),
		}, map[string]string{"log-a2": "log-a1", "log-b2": "log-b1"}},
		"overlapping hooks without a call ID stay apart, later ones do not": {[]SpanRecord{
			log("a1", 1, start, "Pre", "", ""), log("b1", 2, start, "Pre", "", ""), log("x2", 3, done, "Pre", "", ""), log("y2", 4, done, "Pre", "", ""),
			log("c1", 5, start, "Pre", "", ""), log("c2", 6, done, "Pre", "", ""),
		}, map[string]string{"log-c2": "log-c1"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			ts := openTestTraceStore(t)
			if _, err := ts.WriteSpans(ctx, tc.spans); err != nil {
				t.Fatal(err)
			}
			tree, found, err := ts.GetTraceTurns(ctx, "sess-1", nil)
			got := map[string]string{}
			var walk func([]*SpanNode)
			walk = func(nodes []*SpanNode) {
				for _, n := range nodes {
					if len(n.MergedSpanIDs) > 0 {
						got[n.Span.SpanID] = n.MergedSpanIDs[0]
					}
					walk(n.Children)
				}
			}
			walk(mustTree(t, tree, found, err).Roots)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGetTraceTurns_KeepsLastEventInside(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	at := func(event string) map[string]string {
		return map[string]string{"event.name": event, "prompt.id": "p", "tool_use_id": "call"}
	}
	last := claudeLog("result", 12, at("tool_result"), func(sp *SpanRecord) { sp.StartNs += 1500 * int64(time.Microsecond) })
	if _, err := ts.WriteSpans(ctx, []SpanRecord{claudeLog("prompt", 10, at("user_prompt"), nil), claudeLog("decision", 11, at("tool_decision"), nil), last}); err != nil {
		t.Fatal(err)
	}
	tree, found, err := ts.GetTraceTurns(ctx, "sess-1", nil)
	turn := mustTree(t, tree, found, err).Roots[0]
	result := turn.Children[len(turn.Children)-1]
	if result.Span.StartNs != last.StartNs || len(result.MergedSpanIDs) != 1 {
		t.Errorf("a result without a duration must stay at its own time: %+v", result)
	}
	if end := turn.Span.StartNs + turn.Span.DurationMs*int64(time.Millisecond); end < last.StartNs || tree.EndNs < last.StartNs {
		t.Errorf("turn ends at %d, trace at %d, before the last event at %d", end, tree.EndNs, last.StartNs)
	}
}

func TestGetTraceTurns_LeavesOtherTracesAlone(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	child := claudeLog("child", 2, nil, func(sp *SpanRecord) { sp.TraceID, sp.ParentSpanID = "parented", "log-root" })
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		claudeLog("root", 1, nil, func(sp *SpanRecord) { sp.TraceID = "parented" }), child,
		claudeLog("x", 1, nil, func(sp *SpanRecord) { sp.TraceID, sp.Client = "codex", "codex" }),
		claudeLog("y", 2, nil, func(sp *SpanRecord) { sp.TraceID, sp.Client = "codex", "codex" }),
		claudeLog("a", 1, nil, func(sp *SpanRecord) { sp.TraceID = "mixed" }),
		{TraceID: "mixed", SpanID: "real", Client: "claude-code", OpName: "chat", Status: "ok", StartNs: 5},
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"parented", "codex", "mixed"} {
		tree, found, err := ts.GetTraceTree(ctx, id, nil)
		plain, _ := json.Marshal(mustTree(t, tree, found, err))
		tree, found, err = ts.GetTraceTurns(ctx, id, nil)
		if turns, _ := json.Marshal(mustTree(t, tree, found, err)); string(plain) != string(turns) {
			t.Errorf("%s changed\n plain %s\n turns %s", id, plain, turns)
		}
	}
}

func BenchmarkGetTraceTree10k(b *testing.B) {
	ctx := context.Background()
	for _, client := range []string{"claude-code", "codex"} {
		ts, err := OpenTraceStore(b.TempDir(), TraceStoreOptions{})
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = ts.Close() })
		base := claudeFixture()
		spans := make([]SpanRecord, 0, 10_000)
		for i := 0; len(spans) < 10_000; i++ {
			for _, sp := range base {
				sp.SpanID = fmt.Sprintf("%s-%d", sp.SpanID, i)
				sp.Client = client
				sp.StartNs += int64(i) * int64(time.Minute)
				sp.AttributesJSON = strings.ReplaceAll(sp.AttributesJSON, "secret-", fmt.Sprintf("id-%d-", i))
				spans = append(spans, sp)
			}
		}
		if _, err := ts.WriteSpans(ctx, spans[:10_000]); err != nil {
			b.Fatal(err)
		}
		for name, read := range map[string]func(context.Context, string, *SecurityContext) (*TraceTree, bool, error){
			"tree": ts.GetTraceTree, "turns": ts.GetTraceTurns,
		} {
			b.Run(client+"/"+name, func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if _, found, err := read(ctx, "sess-1", nil); err != nil || !found {
						b.Fatal(found, err)
					}
				}
			})
		}
	}
}
