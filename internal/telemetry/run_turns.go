package telemetry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// SessionWork is one branch and task that a session registered for a repo.
type SessionWork struct {
	Repo, Branch, TaskRef string
	FirstAt, LastAt       int64 // of the turns that named it
}

// SessionWorkResult holds the work by lower-case session ID.
type SessionWorkResult struct {
	BySession map[string][]SessionWork
	// Unread are the sessions of which not every turn was read.
	Unread map[string]bool
}

// ListSessionWork returns what the turns of the sessions say about branches and
// tasks. It uses turns and not agent presence: presence is one record per agent, which
// keeps the branch of an earlier session or repo. At most maxTurns are read, for the
// sessions in the given order, and the newest ones of a session first.
func (c *ControlStore) ListSessionWork(ctx context.Context, sessionIDs []string, maxTurns int) (SessionWorkResult, error) {
	res := SessionWorkResult{BySession: make(map[string][]SessionWork), Unread: make(map[string]bool)}
	if c == nil {
		return res, errors.New("telemetry: nil ControlStore")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	c.turnsMu.RLock()
	defer c.turnsMu.RUnlock()
	if c.closed || c.turnsCol == nil {
		return res, errors.New("telemetry: control store is closed")
	}
	reader, err := doccodec.NewReader(c.turnsCol)
	if err != nil {
		return res, err
	}
	defer reader.Close()
	c.idxStats.recordIndexed(ColAgentTurns, "session_id")

	var buf []byte
	for i, sessionID := range sessionIDs {
		if i%64 == 0 {
			if err := ctx.Err(); err != nil {
				return res, err
			}
		}
		key := strings.ToLower(sessionID)
		ids, more, err := c.newestTurnIDsLocked(sessionID, maxTurns)
		if err != nil {
			return res, fmt.Errorf("telemetry: find turns: %w", err)
		}
		if more {
			res.Unread[key] = true
		}
		maxTurns -= len(ids)
		work := res.BySession[key]
		for _, id := range ids {
			raw, next, found, err := reader.GetIntoJSON(id, buf)
			buf = next
			if err != nil {
				return res, fmt.Errorf("telemetry: read turn: %w", err)
			}
			if !found {
				continue
			}
			w, err := decodeSessionWork(raw)
			if err != nil || w.Repo == "" || (w.Branch == "" && w.TaskRef == "") {
				continue
			}
			at := slices.IndexFunc(work, func(have SessionWork) bool {
				return have.Branch == w.Branch && have.TaskRef == w.TaskRef && strings.EqualFold(have.Repo, w.Repo)
			})
			if at < 0 {
				work = append(work, w)
				continue
			}
			work[at].FirstAt = min(work[at].FirstAt, w.FirstAt)
			work[at].LastAt = max(work[at].LastAt, w.LastAt)
		}
		if len(work) > 0 {
			res.BySession[key] = work
		}
	}
	return res, nil
}

// newestTurnIDsLocked returns at most limit turns of a session, and whether there are
// more. The IDs start with the time, so the index lists the oldest first. Only what
// fits is kept while it is read.
func (c *ControlStore) newestTurnIDsLocked(sessionID string, limit int) (ids [][]byte, more bool, err error) {
	session := collections.IndexRangeBound{Value: sessionID, Inclusive: true}
	_, err = c.turnsCol.ScanIndexRange("session_id", collections.IndexRangeOptions{Lower: session, Upper: session, BorrowIDs: true}, func(id []byte) (bool, error) {
		if limit <= 0 {
			more = true
			return false, nil
		}
		if len(ids) == limit {
			more = true
			ids[0] = nil
			ids = ids[1:]
		}
		ids = append(ids, bytes.Clone(id))
		return true, nil
	})
	return ids, more, err
}

func decodeSessionWork(data []byte) (w SessionWork, err error) {
	var scratch []byte
	err = jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			w.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			w.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			w.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "created_at":
			w.FirstAt, err = jsoncodec.Int64(val, dt)
			w.LastAt = w.FirstAt
		}
		return err
	})
	return w, err
}
