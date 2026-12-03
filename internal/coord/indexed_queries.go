package coord

import (
	"strings"
	"sync"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

// IndexTelemetrySnapshot reports live TreeDB secondary-index utilization.
type IndexTelemetrySnapshot struct {
	IndexedQueries    int64            `json:"indexed_queries"`
	FullScanQueries   int64            `json:"full_scan_queries"`
	PerIndexHits      map[string]int64 `json:"per_index_hits"`
	BackfilledIndexes []string         `json:"backfilled_indexes,omitempty"`
}

// CollectionIndexInfo summarizes one TreeDB collection's live schema & indexes.
type CollectionIndexInfo struct {
	Name           string                  `json:"name"`
	DocumentFormat string                  `json:"document_format"`
	DocumentCount  int                     `json:"document_count"`
	Indexes        []CollectionIndexDetail `json:"indexes"`
	TextIndexes    []string                `json:"text_indexes,omitempty"`
}

// CollectionIndexDetail describes one secondary index on a collection.
type CollectionIndexDetail struct {
	Name      string `json:"name"`
	Field     string `json:"field"`
	ValueType string `json:"value_type"`
	MultiKey  bool   `json:"multi_key,omitempty"`
	Unique    bool   `json:"unique,omitempty"`
	Hits      int64  `json:"hits"`
}

type indexStatsTracker struct {
	mu                sync.Mutex
	indexedQueries    int64
	fullScanQueries   int64
	perIndexHits      map[string]int64
	backfilledIndexes []string
}

func (t *indexStatsTracker) recordIndexed(colName string, indexes ...string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.indexedQueries++
	if t.perIndexHits == nil {
		t.perIndexHits = make(map[string]int64)
	}
	for _, idx := range indexes {
		if idx != "" {
			t.perIndexHits[colName+"."+idx]++
		}
	}
}

func (t *indexStatsTracker) recordFullScan() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.fullScanQueries++
}

func (t *indexStatsTracker) recordBackfilled(colName, idxName string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.backfilledIndexes = append(t.backfilledIndexes, colName+"."+idxName)
}

func (t *indexStatsTracker) snapshot() IndexTelemetrySnapshot {
	out := IndexTelemetrySnapshot{
		PerIndexHits: make(map[string]int64),
	}
	if t == nil {
		return out
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out.IndexedQueries = t.indexedQueries
	out.FullScanQueries = t.fullScanQueries
	for k, v := range t.perIndexHits {
		out.PerIndexHits[k] = v
	}
	if len(t.backfilledIndexes) > 0 {
		out.BackfilledIndexes = append([]string(nil), t.backfilledIndexes...)
	}
	return out
}

// ensureCollectionIndexes reconciles an already-opened TreeDB collection against
// want by running online CreateIndex backfill for any missing indexes.
func ensureCollectionIndexes(col *collections.Collection, colName string, want []collections.IndexDefinition, readOnly bool, tracker *indexStatsTracker) error {
	if col == nil || readOnly || len(want) == 0 {
		return nil
	}
	meta := col.Meta()
	have := make(map[string]bool, len(meta.Indexes))
	for _, idx := range meta.Indexes {
		have[idx.Name] = true
	}
	for _, def := range want {
		if have[def.Name] {
			continue
		}
		if _, err := col.CreateIndex(def); err != nil {
			return err
		}
		if tracker != nil {
			tracker.recordBackfilled(colName, def.Name)
		}
	}
	return nil
}

// intersectIDSets returns the intersection of non-nil ID slices, ordered by
// scanning the smallest set first.
func intersectIDSets(sets [][][]byte) [][]byte {
	if len(sets) == 0 {
		return nil
	}
	if len(sets) == 1 {
		return sets[0]
	}
	smallest := 0
	for i := 1; i < len(sets); i++ {
		if len(sets[i]) < len(sets[smallest]) {
			smallest = i
		}
	}
	if len(sets[smallest]) == 0 {
		return nil
	}
	cur := make(map[string][]byte, len(sets[smallest]))
	for _, id := range sets[smallest] {
		cur[string(id)] = id
	}
	for i, s := range sets {
		if i == smallest {
			continue
		}
		next := make(map[string][]byte, len(cur))
		for _, id := range s {
			if prev, ok := cur[string(id)]; ok {
				next[string(id)] = prev
			}
		}
		cur = next
		if len(cur) == 0 {
			return nil
		}
	}
	out := make([][]byte, 0, len(cur))
	for _, id := range cur {
		out = append(out, id)
	}
	return out
}

// unionIDSets returns deduplicated union of ID slices.
func unionIDSets(sets ...[][]byte) [][]byte {
	seen := make(map[string]struct{})
	var out [][]byte
	for _, s := range sets {
		for _, id := range s {
			k := string(id)
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				out = append(out, id)
			}
		}
	}
	return out
}

// IndexStats returns live TreeDB secondary-index utilization telemetry for coord.
func (s *Service) IndexStats() IndexTelemetrySnapshot {
	if s == nil {
		return IndexTelemetrySnapshot{PerIndexHits: map[string]int64{}}
	}
	return s.stats.snapshot()
}

// InspectCollections returns live schema, index, and document-count metadata
// for all TreeDB collections owned by this coord.Service.
func (s *Service) InspectCollections() []CollectionIndexInfo {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil
	}
	snap := s.stats.snapshot()
	type colEntry struct {
		col   *collections.Collection
		count int
	}
	cols := []colEntry{
		{s.msgCol, int(s.msgCount.Load())},
		{s.leaseCol, int(s.leaseCount.Load())},
		{s.turnCol, int(s.turnCount.Load())},
		{s.presenceCol, int(s.presenceCount.Load())},
	}
	var out []CollectionIndexInfo
	for _, entry := range cols {
		col := entry.col
		if col == nil {
			continue
		}
		meta := col.Meta()
		fmtStr := string(meta.Options.DocumentFormat)
		if fmtStr == "" {
			fmtStr = string(collections.DocumentFormatJSON)
		}
		count := entry.count
		if s.readOnly {
			count = 0
			_ = forEachDoc(col, func(_, _ []byte) error {
				count++
				return nil
			})
		} else if count < 0 {
			count = 0
		}
		info := CollectionIndexInfo{
			Name:           meta.Name,
			DocumentFormat: fmtStr,
			DocumentCount:  count,
			Indexes:        make([]CollectionIndexDetail, 0, len(meta.Indexes)),
		}
		for _, idx := range meta.Indexes {
			info.Indexes = append(info.Indexes, CollectionIndexDetail{
				Name:      idx.Name,
				Field:     idx.Field,
				ValueType: string(idx.ValueType),
				MultiKey:  idx.MultiKey,
				Unique:    idx.Unique,
				Hits:      snap.PerIndexHits[meta.Name+"."+idx.Name],
			})
		}
		for _, ti := range meta.TextIndexes {
			info.TextIndexes = append(info.TextIndexes, ti.Name)
		}
		out = append(out, info)
	}
	return out
}

func populateMessageLowerFields(rec *MessageRecord) bool {
	changed := false
	fl := strings.ToLower(strings.TrimSpace(rec.FromAgentID))
	tl := strings.ToLower(strings.TrimSpace(rec.ToAgentID))
	rl := strings.ToLower(strings.TrimSpace(rec.Repo))
	thl := strings.ToLower(strings.TrimSpace(rec.ThreadID))
	if rec.FromLower != fl {
		rec.FromLower = fl
		changed = true
	}
	if rec.ToLower != tl {
		rec.ToLower = tl
		changed = true
	}
	if rec.RepoLower != rl {
		rec.RepoLower = rl
		changed = true
	}
	if rec.ThreadLower != thl {
		rec.ThreadLower = thl
		changed = true
	}
	return changed
}

func populateLeaseLowerFields(rec *LeaseRecord) bool {
	changed := false
	rl := strings.ToLower(strings.TrimSpace(rec.Repo))
	hl := strings.ToLower(strings.TrimSpace(rec.HolderAgentID))
	if rec.RepoLower != rl {
		rec.RepoLower = rl
		changed = true
	}
	if rec.HolderLower != hl {
		rec.HolderLower = hl
		changed = true
	}
	return changed
}

// backfillNormalizedFieldsLocked upgrades legacy records on startup so exact
// TreeDB string indexes on *_lower fields preserve full case-insensitivity.
func (s *Service) backfillNormalizedFieldsLocked() error {
	changed := false
	if s.msgCol != nil {
		type upd struct {
			id  []byte
			raw []byte
		}
		var updates []upd
		_ = forEachDoc(s.msgCol, func(id, doc []byte) error {
			var rec MessageRecord
			if DecodeMessageRecord(doc, &rec) == nil && populateMessageLowerFields(&rec) {
				if raw, err := jsoncodec.Marshal(rec); err == nil {
					updates = append(updates, upd{id: append([]byte(nil), id...), raw: raw})
				}
			}
			return nil
		})
		for _, u := range updates {
			if err := s.putDoc(s.msgCol, u.id, u.raw); err != nil {
				return err
			}
			changed = true
		}
	}
	if s.leaseCol != nil {
		type upd struct {
			id  []byte
			raw []byte
		}
		var updates []upd
		_ = forEachDoc(s.leaseCol, func(id, doc []byte) error {
			var rec LeaseRecord
			if DecodeLeaseRecord(doc, &rec) == nil && populateLeaseLowerFields(&rec) {
				if raw, err := jsoncodec.Marshal(rec); err == nil {
					updates = append(updates, upd{id: append([]byte(nil), id...), raw: raw})
				}
			}
			return nil
		})
		for _, u := range updates {
			if err := s.putDoc(s.leaseCol, u.id, u.raw); err != nil {
				return err
			}
			changed = true
		}
	}
	if changed {
		return s.flushUnlocked()
	}
	return nil
}

func collectionHasIndex(col *collections.Collection, name string) bool {
	if col == nil {
		return false
	}
	for _, idx := range col.Meta().Indexes {
		if idx.Name == name {
			return true
		}
	}
	return false
}

// findMessageIDsForAgentLocked uses TreeDB's normalized to_lower + broadcast
// secondary indexes to fetch only messages addressed to agentID (any case) or
// broadcast (*). Falls back to scan on unmigrated read-only databases.
func (s *Service) findMessageIDsForAgentLocked(agentID string) ([][]byte, bool) {
	if s.msgCol == nil || strings.TrimSpace(agentID) == "" {
		return nil, false
	}
	if s.readOnly && (!collectionHasIndex(s.msgCol, "to_lower") || !collectionHasIndex(s.msgCol, "broadcast")) {
		return nil, false
	}
	low := strings.ToLower(strings.TrimSpace(agentID))
	direct, err1 := s.msgCol.FindByIndexValue("to_lower", low)
	if err1 != nil {
		return nil, false
	}
	bcast, err2 := s.msgCol.FindByIndexValue("broadcast", true)
	if err2 != nil {
		return nil, false
	}
	s.stats.recordIndexed(ColAgentMessages, "to_lower", "broadcast")
	return unionIDSets(direct, bcast), true
}

func (s *Service) loadMessagesByIDsLocked(ids [][]byte) []MessageRecord {
	if len(ids) == 0 || s.msgCol == nil {
		return nil
	}
	reader, err := doccodec.NewReader(s.msgCol)
	if err != nil {
		return nil
	}
	defer reader.Close()

	out := make([]MessageRecord, 0, len(ids))
	var buf []byte
	for _, id := range ids {
		raw, nextBuf, found, err := reader.GetIntoJSON(id, buf)
		buf = nextBuf
		if err != nil || !found || len(raw) == 0 {
			continue
		}
		var rec MessageRecord
		if DecodeMessageRecord(raw, &rec) == nil {
			out = append(out, rec)
		}
	}
	return out
}

func (s *Service) loadLeasesByIDsLocked(ids [][]byte) []LeaseRecord {
	if len(ids) == 0 || s.leaseCol == nil {
		return nil
	}
	reader, err := doccodec.NewReader(s.leaseCol)
	if err != nil {
		return nil
	}
	defer reader.Close()

	out := make([]LeaseRecord, 0, len(ids))
	var buf []byte
	for _, id := range ids {
		raw, nextBuf, found, err := reader.GetIntoJSON(id, buf)
		buf = nextBuf
		if err != nil || !found || len(raw) == 0 {
			continue
		}
		var rec LeaseRecord
		if DecodeLeaseRecord(raw, &rec) == nil {
			out = append(out, rec)
		}
	}
	return out
}
