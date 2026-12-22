package traces

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/zeebo/xxh3"
)

// Claude Code sends log events with no parent, so a session is one flat list.
// GetTraceTurns groups those events at read time: one node per prompt, one per
// tool call, and one for the hooks of each prompt. Stored spans never change.

const (
	claudeClient       = "claude-code"
	viewSpanPrefix     = "view-"
	claudeEventPrefix  = "claude_code."
	claudeDecision     = "tool_decision"
	claudeResult       = "tool_result"
	claudeRequest      = "api_request"
	claudeHookStart    = "hook_execution_start"
	claudeHookComplete = "hook_execution_complete"
)

// claudeEvent holds what grouping needs from a span's attributes. It is read
// before redaction clears them, and never returned to a redacted caller.
type claudeEvent struct {
	name      string
	promptID  string
	toolUseID string
	hook      string
	decision  string
	pruned    bool // retention deleted the attributes, so nothing else is known
}

// GetTraceTurns is GetTraceTree with a flat Claude Code session grouped into
// turns. Every other trace is returned as GetTraceTree returns it.
func (s *TraceStore) GetTraceTurns(ctx context.Context, traceID string, scope *SecurityContext) (*TraceTree, bool, error) {
	return s.readTraceTree(ctx, traceID, scope, true)
}

// isFlatClaudeTrace reports whether every span is a parentless Claude log event.
func isFlatClaudeTrace(spans []SpanRecord) bool {
	for i := range spans {
		sp := &spans[i]
		if sp.Client != claudeClient || sp.ParentSpanID != "" || !strings.HasPrefix(sp.SpanID, "log-") {
			return false
		}
	}
	return len(spans) > 0
}

func readClaudeEvent(attributesJSON string) claudeEvent {
	raw := []byte(attributesJSON)
	get := func(key string) string {
		v, err := jsonparser.GetString(raw, key)
		if err != nil {
			return ""
		}
		return v
	}
	ev := claudeEvent{
		name:      strings.TrimPrefix(get("event.name"), claudeEventPrefix),
		promptID:  get("prompt.id"),
		toolUseID: get("tool_use_id"),
	}
	switch ev.name {
	case claudeDecision:
		ev.decision = get("decision")
	case claudeHookStart, claudeHookComplete:
		// The name already includes the event, as in "PreToolUse:Bash".
		if ev.hook = get("hook_name"); ev.hook == "" {
			ev.hook = get("hook_event")
		}
	}
	return ev
}

// groupClaudeTurns replaces the flat roots of tree. events[i] describes nodes[i],
// and nodes are in time order. redacted leaves out everything read from attributes.
func groupClaudeTurns(tree *TraceTree, nodes []*SpanNode, events []claudeEvent, redacted bool) {
	type turn struct {
		promptID string
		pruned   bool
		members  []int
	}
	type turnKey struct {
		promptID string
		pruned   bool
	}
	var turns []*turn
	byKey := make(map[turnKey]*turn)
	for i := range nodes {
		key := turnKey{events[i].promptID, events[i].pruned}
		t := byKey[key]
		if t == nil {
			t = &turn{promptID: key.promptID, pruned: key.pruned}
			byKey[key] = t
			turns = append(turns, t)
		}
		t.members = append(t.members, i)
	}

	tree.Roots = make([]*SpanNode, 0, len(turns))
	turnNo := 0
	for _, t := range turns {
		name, key := "Session events", "turn|"+t.promptID
		switch {
		case t.pruned:
			name, key = "Older events, details deleted", "pruned"
		case t.promptID != "":
			turnNo++
			name = fmt.Sprintf("Turn %d", turnNo)
		}
		children, hooks := mergeClaudePairs(nodes, events, t.members, redacted)
		if len(hooks) > 0 {
			children = append(children, claudeViewNode(tree.TraceID, "hooks|"+t.promptID, fmt.Sprintf("Hooks (%d)", len(hooks)), hooks))
			sortSpanNodes(children)
		}
		tree.Roots = append(tree.Roots, claudeViewNode(tree.TraceID, key, name, children))
	}
	sortSpanNodes(tree.Roots)
	// Bars were moved to when the work ran, so the trace covers that time.
	for i, r := range tree.Roots {
		end := r.Span.StartNs + r.Span.DurationMs*int64(time.Millisecond)
		if i == 0 {
			tree.StartNs, tree.EndNs = r.Span.StartNs, end
		}
		tree.StartNs, tree.EndNs = min(tree.StartNs, r.Span.StartNs), max(tree.EndNs, end)
	}
}

// mergeClaudePairs joins each tool approval with its result and each hook start
// with its completion. An event with no certain partner is kept as it is.
func mergeClaudePairs(nodes []*SpanNode, events []claudeEvent, members []int, redacted bool) (children, hooks []*SpanNode) {
	decisions := make(map[string][]int)
	hookStarts := make(map[string]*hookQueue)
	hookKey := func(ev *claudeEvent) string { return ev.hook + "|" + ev.toolUseID }
	for _, i := range members {
		switch ev := &events[i]; {
		case ev.name == claudeDecision && ev.toolUseID != "" && ev.decision != "reject": // a refused call has no result
			decisions[ev.toolUseID] = append(decisions[ev.toolUseID], i)
		case ev.name == claudeHookStart && ev.hook != "":
			q := hookStarts[hookKey(ev)]
			if q == nil {
				q = &hookQueue{}
				hookStarts[hookKey(ev)] = q
			}
			q.starts = append(q.starts, i)
		}
	}

	merged := make(map[int]bool)
	for _, i := range members {
		ev := &events[i]
		first := -1
		switch {
		case ev.name == claudeResult && ev.toolUseID != "":
			if queue := decisions[ev.toolUseID]; len(queue) > 0 && nodes[queue[0]].Span.StartNs <= nodes[i].Span.StartNs {
				first, decisions[ev.toolUseID] = queue[0], queue[1:]
			}
		case ev.name == claudeHookComplete && ev.hook != "":
			if q := hookStarts[hookKey(ev)]; q != nil {
				first = q.complete(nodes, nodes[i].Span.StartNs)
			}
		}
		if first < 0 {
			continue
		}
		merged[first] = true

		n := nodes[i]
		n.MergedSpanIDs = []string{nodes[first].Span.SpanID}
		if ev.name == claudeHookComplete {
			n.Span.DurationMs = ceilMs(n.Span.StartNs - nodes[first].Span.StartNs)
			n.Span.StartNs = nodes[first].Span.StartNs
		}
		if !redacted {
			n.Decision = events[first].decision
		}
	}

	for _, i := range members {
		if merged[i] {
			continue
		}
		ev, n := &events[i], nodes[i]
		if (ev.name == claudeResult || ev.name == claudeRequest) && n.Span.DurationMs > 0 {
			// Logged when the work ended, so it began that much earlier. The wait
			// between a tool's approval and its start is not part of its time.
			n.Span.StartNs -= n.Span.DurationMs * int64(time.Millisecond)
		}
		if ev.name == claudeDecision && !redacted {
			n.Decision = ev.decision // no result, as when the call was refused
		}
		isHook := ev.name == claudeHookStart || ev.name == claudeHookComplete
		if !redacted {
			switch {
			case isHook:
				n.Label = ev.hook
			case n.Span.ToolName == "":
				n.Label = ev.name
			}
		}
		if isHook {
			hooks = append(hooks, n)
		} else {
			children = append(children, n)
		}
	}
	sortSpanNodes(children)
	sortSpanNodes(hooks)
	return children, hooks
}

// hookQueue holds the starts of one hook in time order. Those before next are
// settled, and those from next to seen were running at the last completion.
type hookQueue struct {
	starts     []int
	next, seen int
	unclear    int // completions since next that could belong to several starts
}

// complete returns the start that a completion at endNs belongs to, or -1 when
// there is none or when hooks ran at the same time and nothing tells them apart.
// Calls must be in time order, so all of them together pass over starts once.
func (q *hookQueue) complete(nodes []*SpanNode, endNs int64) int {
	for q.seen < len(q.starts) && nodes[q.starts[q.seen]].Span.StartNs <= endNs {
		q.seen++
	}
	switch open := q.seen - q.next; open {
	case 0:
		return -1
	case 1:
		q.next = q.seen
		return q.starts[q.next-1]
	default:
		if q.unclear++; q.unclear == open {
			q.next, q.unclear = q.seen, 0
		}
		return -1
	}
}

// claudeViewNode builds a parent that exists only in this view. It carries no
// tokens or cost, so sums over the tree still count each stored span once.
func claudeViewNode(traceID, key, name string, children []*SpanNode) *SpanNode {
	sum := xxh3.HashString128(traceID + "|" + key).Bytes()
	n := &SpanNode{
		Span: SpanRecord{
			TraceID: traceID,
			SpanID:  viewSpanPrefix + hex.EncodeToString(sum[:8]),
			Client:  claudeClient,
			OpName:  name,
			Status:  "ok",
		},
		Children: children,
	}
	if len(children) == 0 {
		return n
	}
	start := children[0].Span.StartNs
	end := start
	for _, c := range children {
		start = min(start, c.Span.StartNs)
		end = max(end, c.Span.StartNs+c.Span.DurationMs*int64(time.Millisecond))
	}
	n.Span.StartNs = start
	n.Span.DurationMs = ceilMs(end - start)
	return n
}

// ceilMs rounds up, so that zooming to a parent shows its last child too.
func ceilMs(ns int64) int64 {
	return (ns + int64(time.Millisecond) - 1) / int64(time.Millisecond)
}
