package telemetry

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

// DefaultMaxRunCalls is how many of the newest calls ListRunCalls reads.
const DefaultMaxRunCalls = 20000

// RunCallsQuery asks for the MCP calls of a period, added up per client session.
type RunCallsQuery struct {
	SinceUnix, UntilUnix int64 // inclusive
	MaxCalls             int   // default DefaultMaxRunCalls
	// SessionKey returns the key a session ID is joined by, or "" when the ID does
	// not name one session.
	SessionKey func(sessionID string) string
	// AllowRepo limits the calls to those whose repos are all allowed. Nil allows
	// every call.
	AllowRepo func(repo string) bool
}

// RunCalls adds up the MCP calls of one session, or of one transport session when
// the calls name no other.
type RunCalls struct {
	SessionKey    string // empty for a transport session
	SessionID     string // as stored on the newest call, or the transport session ID
	Calls         int
	Errors        int
	LastErrorAt   int64
	LastErrorTool string // the tool of the newest failed call

	AgentIDs, Repos, Models, Clients []string // newest first

	// Calls that only report presence do not count as activity.
	FirstAt, LastAt int64
}

// RunCallsResult holds the totals per session and what the scan covered.
type RunCallsResult struct {
	Runs      []RunCalls
	Scanned   int
	NoSession int // calls without any session ID
	Truncated bool
	// CompleteSinceUnix is set when Truncated: older calls were not all read.
	CompleteSinceUnix int64
}

// ListRunCalls reads the newest calls of a period once and adds them up.
func (c *ControlStore) ListRunCalls(ctx context.Context, q RunCallsQuery) (RunCallsResult, error) {
	var res RunCallsResult
	if c == nil {
		return res, errors.New("telemetry: nil ControlStore")
	}
	limit := q.MaxCalls
	if limit <= 0 {
		limit = DefaultMaxRunCalls
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	c.eventsMu.RLock()
	defer c.eventsMu.RUnlock()
	if c.closed || c.eventsCol == nil {
		return res, errors.New("telemetry: control store is closed")
	}
	ids, more, err := c.newestEventIDsLocked(ctx, q.SinceUnix, q.UntilUnix, limit)
	if err != nil {
		return res, fmt.Errorf("telemetry: list calls: %w", err)
	}
	c.idxStats.recordIndexed(ColMCPEvents, "created_at")
	reader, err := doccodec.NewReader(c.eventsCol)
	if err != nil {
		return res, err
	}
	defer reader.Close()

	byKey := make(map[string]*RunCalls)
	var runs []*RunCalls
	var buf []byte
	oldest := q.UntilUnix
	for i, id := range ids {
		if i%256 == 0 {
			if err := ctx.Err(); err != nil {
				return res, err
			}
		}
		raw, next, found, err := reader.GetIntoJSON(id, buf)
		buf = next
		if err != nil {
			return res, fmt.Errorf("telemetry: read call: %w", err)
		}
		var e eventSessionDoc
		if !found || !unmarshalEventSessionFast(raw, &e) {
			continue
		}
		res.Scanned++
		oldest = min(oldest, e.CreatedAt)
		if q.AllowRepo != nil && !allowsCall(q.AllowRepo, e.Repo, e.Repos) {
			continue
		}
		key := q.SessionKey(e.SessionID)
		sessionID, mapKey := strings.TrimSpace(e.SessionID), "s:"+key
		if key == "" {
			if sessionID = strings.TrimSpace(e.TransportSessionID); sessionID == "" {
				res.NoSession++
				continue
			}
			mapKey = "t:" + sessionID
		}
		run := byKey[mapKey]
		if run == nil {
			run = &RunCalls{SessionKey: key, SessionID: sessionID}
			byKey[mapKey] = run
			runs = append(runs, run)
		}
		run.Calls++
		if e.IsError {
			run.Errors++
			if e.CreatedAt > run.LastErrorAt {
				run.LastErrorAt, run.LastErrorTool = e.CreatedAt, e.Tool
			}
		}
		run.AgentIDs = addName(run.AgentIDs, e.AgentID)
		run.Models = addName(run.Models, e.Model)
		run.Clients = addName(run.Clients, e.ClientName)
		run.Repos = addName(run.Repos, e.Repo)
		for _, repo := range e.Repos {
			run.Repos = addName(run.Repos, repo)
		}
		if !isPresenceCall(e.Tool, raw) {
			run.LastAt = max(run.LastAt, e.CreatedAt)
			run.FirstAt = e.CreatedAt // newest first
		}
	}
	if res.Truncated = more; more {
		res.CompleteSinceUnix = oldest + 1 // more calls can have the same second
	}
	res.Runs = make([]RunCalls, len(runs))
	for i, run := range runs {
		res.Runs[i] = *run
	}
	return res, nil
}

// newestEventIDsLocked returns at most limit event IDs, newest first, and whether
// there are more. The index can only be read from its old end, so this goes back
// step by step and does not load the IDs of a long period.
func (c *ControlStore) newestEventIDsLocked(ctx context.Context, since, until int64, limit int) ([][]byte, bool, error) {
	var out [][]byte
	step := int64(3600)
	for hi := until; hi >= since; {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		lo := max(since, hi-step+1)
		ids, more, err := c.eventsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: lo, Inclusive: true},
			Upper: collections.IndexRangeBound{Value: hi, Inclusive: true},
			Limit: 2 * limit,
		})
		if err != nil {
			return nil, false, err
		}
		if more && lo < hi {
			step = (hi - lo + 1) / 2
			continue
		}
		slices.Reverse(ids)
		out = append(out, ids...)
		if len(out) > limit || more {
			return out[:limit], true, nil
		}
		hi = lo - 1
		step *= 2
	}
	return out, false, nil
}

// The arguments are JSON inside a JSON string. The lease tools ignore the case and the
// space around an action.
var presenceActionRe = regexp.MustCompile(`(?i)\\"action\\"\s*:\s*\\"\s*(?:heartbeat|renew|affirm)\s*\\"`)

// isPresenceCall reports whether a call only tells that the agent is there: a
// registered turn or the heartbeat of a lease.
func isPresenceCall(tool string, doc []byte) bool {
	switch tool {
	case "register_turn":
		return true
	case "agent_lease", "compute_lease":
		return presenceActionRe.Match(doc)
	}
	return false
}

func allowsCall(allow func(string) bool, repo string, repos []string) bool {
	if repo == "" && len(repos) == 0 {
		return false
	}
	if repo != "" && !allow(repo) {
		return false
	}
	for _, r := range repos {
		if !allow(r) {
			return false
		}
	}
	return true
}

func addName(list []string, v string) []string {
	if v = strings.TrimSpace(v); v == "" {
		return list
	}
	for _, have := range list {
		if strings.EqualFold(have, v) {
			return list
		}
	}
	return append(list, v)
}
