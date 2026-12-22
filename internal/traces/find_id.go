package traces

import (
	"bytes"
	"context"
	"errors"
	"strings"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

const (
	// minPeriodIDs is how many spans a filter must match before it pays off to
	// look up which of them are in the period, instead of reading them all.
	minPeriodIDs = 500
	// maxPeriodIDs limits the span IDs of one session or agent, and of the period.
	maxPeriodIDs = 400_000
	// minIDPrefix is the length from which the start of an ID is looked up.
	minIDPrefix = 8
)

// spansInPeriodLocked returns those of ids that start in the period, newest first.
// It reads no spans. ok is false when the period holds too many. The caller holds s.mu.
func (s *TraceStore) spansInPeriodLocked(ctx context.Context, col *collections.Collection, ids [][]byte, sinceNs, untilNs int64) (in [][]byte, ok bool, err error) {
	want := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		want[string(id)] = struct{}{}
	}
	opts := collections.IndexRangeOptions{
		Lower: collections.IndexRangeBound{Unbounded: true},
		Upper: collections.IndexRangeBound{Value: startNsDesc(sinceNs), Inclusive: true},
		Limit: maxPeriodIDs,
	}
	if untilNs > 0 {
		opts.Lower = collections.IndexRangeBound{Value: startNsDesc(untilNs), Inclusive: true}
	}
	more, err := col.ScanIndexRange("start_ns_desc", opts, func(id []byte) (bool, error) {
		if _, found := want[string(id)]; found {
			in = append(in, bytes.Clone(id))
		}
		return len(in) < len(want), ctx.Err()
	})
	if err != nil {
		return nil, false, err
	}
	return in, !more || len(in) == len(want), nil
}

// NamedID is what a piece of text identifies.
type NamedID struct {
	Field string // trace_id, session_id or agent_id
	Value string // as the spans store it
}

// FindID looks up text in fields, which are any of trace_id, session_id and
// agent_id, and returns the first that has it. The start of a trace or session ID
// is enough when it is at least 8 characters long and only one ID starts with it.
// The answer is not limited to what one caller may see.
func (s *TraceStore) FindID(ctx context.Context, text string, fields ...string) (id NamedID, ok bool, err error) {
	text = strings.TrimSpace(text)
	if s == nil || text == "" || strings.ContainsAny(text, " \t\r\n") {
		return id, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return id, false, errors.New("traces: store is closed")
	}
	rlsCtx := s.rlsScopeContext(ctx, nil)
	for _, field := range fields {
		found, _, err := s.findSpanIDsLocked(rlsCtx, col, field, text, 1)
		if err != nil {
			return id, false, err
		}
		if len(found) > 0 {
			return NamedID{field, text}, true, nil
		}
	}
	if len(text) < minIDPrefix || s.opts.EnableEngineRLS {
		return id, false, nil
	}
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return id, false, err
	}
	defer reader.Close()
	for _, field := range fields {
		if field == "agent_id" {
			continue // many agents share the start of their names
		}
		first, found, err := firstWithPrefix(ctx, col, reader, field, text, collections.IndexRangeBound{Value: text, Inclusive: true})
		if err != nil {
			return id, false, err
		}
		if !found {
			continue
		}
		_, second, err := firstWithPrefix(ctx, col, reader, field, text, collections.IndexRangeBound{Value: first})
		if err != nil {
			return id, false, err
		}
		if !second {
			return NamedID{field, first}, true, nil
		}
	}
	return id, false, nil
}

// firstWithPrefix returns the first value of an index from lower on, if it starts with prefix.
func firstWithPrefix(ctx context.Context, col *collections.Collection, reader *doccodec.Reader, field, prefix string, lower collections.IndexRangeBound) (value string, ok bool, err error) {
	var id []byte
	_, err = col.ScanIndexRange(field, collections.IndexRangeOptions{
		Lower: lower, Upper: collections.IndexRangeBound{Value: prefix + "\U0010FFFF", Inclusive: true}, Limit: 1,
	}, func(key []byte) (bool, error) {
		id = bytes.Clone(key)
		return false, ctx.Err()
	})
	if err != nil || id == nil {
		return "", false, err
	}
	doc, _, found, err := reader.GetIntoJSON(id, nil)
	if err != nil || !found {
		return "", false, err
	}
	var rec SpanRecord
	var scratch []byte
	if err := decodeSpanMetadataWithScratch(doc, &rec, &scratch); err != nil {
		return "", false, err
	}
	switch field {
	case "trace_id":
		value = rec.TraceID
	case "session_id":
		value = rec.SessionID
	}
	return value, strings.HasPrefix(value, prefix), nil
}
