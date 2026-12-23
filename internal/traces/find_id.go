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
	// maxPrefixIDs is how many IDs with the same start are checked for a caller
	// who may not see all of them.
	maxPrefixIDs = 100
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
// IDs for which visible is false do not count. Without visible, all do.
func (s *TraceStore) FindID(ctx context.Context, text string, visible func(NamedID) (bool, error), fields ...string) (id NamedID, ok bool, err error) {
	text = strings.TrimSpace(text)
	if s == nil || text == "" || strings.ContainsAny(text, " \t\r\n") {
		return id, false, nil
	}
	if visible == nil {
		visible = func(NamedID) (bool, error) { return true, nil }
	}
	if p, limited := collections.PrincipalFromContext(ctx); s.opts.EnableEngineRLS && limited && !p.AllowBypass {
		allowed := visible
		visible = func(id NamedID) (bool, error) {
			if ok, err := s.CanSeeID(ctx, id, nil); err != nil || !ok {
				return false, err
			}
			return allowed(id)
		}
	}
	for _, field := range fields {
		found, err := s.hasID(ctx, field, text)
		if found && err == nil {
			found, err = visible(NamedID{field, text})
		}
		if err != nil {
			return id, false, err
		}
		if found {
			return NamedID{field, text}, true, nil
		}
	}
	if len(text) < minIDPrefix {
		return id, false, nil
	}
	for _, field := range fields {
		if field == "agent_id" {
			continue // many agents share the start of their names
		}
		value, ok, err := s.onlyIDWithPrefix(ctx, field, text, visible)
		if err != nil {
			return id, false, err
		}
		if ok {
			return NamedID{field, value}, true, nil
		}
	}
	return id, false, nil
}

// CanSeeID reports whether scope may read any span with this ID. It stops at the first.
// It returns an error if there are too many spans to be sure that none is readable.
func (s *TraceStore) CanSeeID(ctx context.Context, id NamedID, scope *SecurityContext) (bool, error) {
	cs := compileScope(scope)
	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return false, errors.New("traces: store is closed")
	}
	rlsCtx := s.rlsScopeContext(ctx, cs)
	spanIDs, more, err := s.findSpanIDsLocked(rlsCtx, col, id.Field, id.Value, maxPeriodIDs)
	if err != nil || len(spanIDs) == 0 {
		return false, err
	}
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return false, err
	}
	defer reader.Close()
	var buf, scratch []byte
	for _, spanID := range spanIDs {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		doc, next, found, err := reader.GetIntoJSONContext(rlsCtx, spanID, buf)
		if err != nil {
			return false, err
		}
		buf = next
		if !found || len(doc) == 0 {
			continue
		}
		var rec SpanRecord
		if err := decodeSpanMetadataWithScratch(doc, &rec, &scratch); err != nil {
			return false, err
		}
		if cs.allows(&rec) {
			return true, nil
		}
	}
	if more {
		return false, errors.New("traces: too many spans have this ID")
	}
	return false, nil
}

func (s *TraceStore) hasID(ctx context.Context, field, value string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return false, errors.New("traces: store is closed")
	}
	found, _, err := s.findSpanIDsLocked(s.rlsScopeContext(ctx, nil), col, field, value, 1)
	return len(found) > 0, err
}

// onlyIDWithPrefix returns the visible ID that starts with prefix, if there is just one.
func (s *TraceStore) onlyIDWithPrefix(ctx context.Context, field, prefix string, visible func(NamedID) (bool, error)) (only string, ok bool, err error) {
	from := collections.IndexRangeBound{Value: prefix, Inclusive: true}
	for range maxPrefixIDs {
		value, found, err := s.nextIDWithPrefix(ctx, field, prefix, from)
		if err != nil || !found {
			return only, ok && err == nil, err
		}
		// visible reads the store, so the lock must not be held here.
		show, err := visible(NamedID{field, value})
		if err != nil || show && ok {
			return "", false, err
		}
		if show {
			only, ok = value, true
		}
		from = collections.IndexRangeBound{Value: value}
	}
	return "", false, nil
}

func (s *TraceStore) nextIDWithPrefix(ctx context.Context, field, prefix string, from collections.IndexRangeBound) (string, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return "", false, errors.New("traces: store is closed")
	}
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return "", false, err
	}
	defer reader.Close()
	// A tenant's view cannot be scanned by range, so this looks at the IDs of all.
	// FindID asks visible about each before the caller learns of it.
	if s.opts.EnableEngineRLS {
		ctx = collections.WithPrincipal(ctx, collections.Principal{AllowBypass: true})
	}
	return s.firstWithPrefix(ctx, col, reader, field, prefix, from)
}

// firstWithPrefix returns the first value of an index from lower on, if it starts with prefix.
func (s *TraceStore) firstWithPrefix(ctx context.Context, col *collections.Collection, reader *doccodec.Reader, field, prefix string, lower collections.IndexRangeBound) (value string, ok bool, err error) {
	var id []byte
	opts := collections.IndexRangeOptions{
		Lower: lower, Upper: collections.IndexRangeBound{Value: prefix + "\U0010FFFF", Inclusive: true}, Limit: 1,
	}
	visit := func(key []byte) (bool, error) {
		id = bytes.Clone(key)
		return false, ctx.Err()
	}
	if s.opts.EnableEngineRLS {
		view, viewErr := col.OpenCollectionReadViewContext(ctx)
		if viewErr != nil {
			return "", false, viewErr
		}
		defer view.Close()
		_, err = view.VisitIndexRangeIDs(field, opts, visit)
	} else {
		_, err = col.ScanIndexRange(field, opts, visit)
	}
	if err != nil || id == nil {
		return "", false, err
	}
	doc, _, found, err := reader.GetIntoJSONContext(ctx, id, nil)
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
