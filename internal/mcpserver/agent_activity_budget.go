package mcpserver

import (
	"bytes"
	"slices"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	defaultActivityLimit = 25
	maxActivityLimit     = 100
	// maxActivityBytes keeps agent_activity inline in Claude Code, which moves
	// MCP text results over 50,000 characters out of the conversation.
	maxActivityBytes = 40000
	// activityTextRunes bounds free text once dropping rows was not enough.
	activityTextRunes = 240
)

func activityLimit(requested int) int {
	if requested <= 0 {
		return defaultActivityLimit
	}
	return min(requested, maxActivityLimit)
}

// compactMessages drops per-recipient bookkeeping, which grows with the fleet
// and is only useful to the dashboard. The matching counts are kept.
func compactMessages(messages []coord.MessageRecord) []coord.MessageRecord {
	out := make([]coord.MessageRecord, len(messages))
	for i, m := range messages {
		m.RecipientIDKeys = nil
		m.AckBy = nil
		m.AckBySession = nil
		m.DeliveredBy = nil
		m.DeliveredBySession = nil
		m.PushedLiveTo = nil
		out[i] = m
	}
	return out
}

// trimAgentActivity adds agents, sessions and turns to resp. It lists agents
// with current work first, applies limit to each list, then removes other
// agents, sessions and turns, last row first, until resp fits maxActivityBytes.
// Agents with current work, leases and messages are never removed for size. If
// those are too large on their own, their free text is shortened instead.
//
// totalAgents counts matching agents, including any not in agents. Removed rows
// are counted in resp["omitted"]; turns beyond the queried window are not.
func trimAgentActivity[S, T any](resp map[string]any, agents []coord.AgentSummary, totalAgents int, sessions []S, turns []T, limit int) error {
	slices.SortStableFunc(agents, func(a, b coord.AgentSummary) int {
		return boolRank(hasCurrentWork(a)) - boolRank(hasCurrentWork(b))
	})
	totalWorking, totalSessions, totalTurns := workingAgentCount(agents), len(sessions), len(turns)
	agents = agents[:min(limit, len(agents))]
	sessions = sessions[:min(limit, len(sessions))]
	turns = turns[:min(limit, len(turns))]

	resp["active_agents"], resp["sessions"], resp["recent_turns"] = agents, sessions, turns
	size, err := encodedSize(resp)
	if err != nil {
		return err
	}
	// Leave room for the "omitted" field.
	excess := size + 128 - maxActivityBytes
	if agents, err = dropFromEnd(agents, workingAgentCount(agents), &excess); err != nil {
		return err
	}
	if sessions, err = dropFromEnd(sessions, 0, &excess); err != nil {
		return err
	}
	if turns, err = dropFromEnd(turns, 0, &excess); err != nil {
		return err
	}
	if excess > 0 {
		for i := range agents {
			a := &agents[i]
			a.Summary = clipRunes(a.Summary, activityTextRunes)
			a.WorkSummary = clipRunes(a.WorkSummary, activityTextRunes)
			a.LatestPromptPreview = clipRunes(a.LatestPromptPreview, activityTextRunes)
		}
		for _, key := range []string{"unread_messages", "recent_messages"} {
			messages, _ := resp[key].([]coord.MessageRecord)
			for i := range messages {
				m := &messages[i]
				if n := utf8.RuneCountInString(m.Body); n > activityTextRunes {
					m.Body = clipRunes(m.Body, activityTextRunes)
					m.Truncated = true
					m.OriginalRunes = max(m.OriginalRunes, n)
				}
			}
		}
	}
	resp["active_agents"], resp["sessions"], resp["recent_turns"] = agents, sessions, turns

	omitted := map[string]int{}
	for key, n := range map[string]int{
		"active_agents":         totalAgents - len(agents),
		"active_agents_working": totalWorking - workingAgentCount(agents),
		"sessions":              totalSessions - len(sessions),
		"recent_turns":          totalTurns - len(turns),
	} {
		if n > 0 {
			omitted[key] = n
		}
	}
	if len(omitted) > 0 {
		resp["omitted"] = omitted
	}
	return nil
}

// hasCurrentWork reports whether a peer should see this agent before others. An
// open message stream keeps a session active and sets its status to "online"
// even when nothing is running, so that combination does not count.
func hasCurrentWork(a coord.AgentSummary) bool {
	if a.ActiveLeaseCount > 0 {
		return true
	}
	if !a.IsActive || a.PushConnected && a.Status == "online" {
		return false
	}
	return a.ActivityState == "working" || a.ActivityState == "blocked"
}

func boolRank(first bool) int {
	if first {
		return 0
	}
	return 1
}

func workingAgentCount(agents []coord.AgentSummary) int {
	n := 0
	for _, a := range agents {
		if hasCurrentWork(a) {
			n++
		}
	}
	return n
}

// dropFromEnd removes rows after the first keep until excess is used up.
func dropFromEnd[T any](rows []T, keep int, excess *int) ([]T, error) {
	for len(rows) > keep && *excess > 0 {
		size, err := encodedSize(rows[len(rows)-1])
		if err != nil {
			return nil, err
		}
		*excess -= size
		rows = rows[:len(rows)-1]
	}
	return rows, nil
}

func encodedSize(v any) (int, error) {
	var buf bytes.Buffer
	enc := jsoncodec.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return 0, err
	}
	return buf.Len(), nil
}
