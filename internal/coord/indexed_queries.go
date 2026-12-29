package coord

import (
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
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
	fsl := strings.ToLower(strings.TrimSpace(rec.FromSessionID))
	tl := strings.ToLower(strings.TrimSpace(rec.ToAgentID))
	tsl := strings.ToLower(strings.TrimSpace(rec.ToSessionID))
	rl := strings.ToLower(strings.TrimSpace(rec.Repo))
	thl := strings.ToLower(strings.TrimSpace(rec.ThreadID))
	if rec.FromLower != fl {
		rec.FromLower = fl
		changed = true
	}
	if rec.FromSessionLower != fsl {
		rec.FromSessionLower = fsl
		changed = true
	}
	if rec.ToLower != tl {
		rec.ToLower = tl
		changed = true
	}
	if rec.ToSessionLower != tsl {
		rec.ToSessionLower = tsl
		changed = true
	}
	if rec.RepoLower != rl {
		rec.RepoLower = rl
		changed = true
	}
	repoEmpty := rl == ""
	if rec.RepoEmpty != repoEmpty {
		rec.RepoEmpty = repoEmpty
		changed = true
	}
	if rec.ThreadLower != thl {
		rec.ThreadLower = thl
		changed = true
	}
	wantKeys := messageRecipientIDKeys(*rec)
	if !stringSlicesEqual(rec.RecipientIDKeys, wantKeys) {
		rec.RecipientIDKeys = wantKeys
		changed = true
	}
	return changed
}

func recipientIDKeyPrefix(kind, value string) string {
	if kind == "b" {
		return "b::"
	}
	return kind + ":" + hex.EncodeToString([]byte(value)) + ":"
}

func messageRecipientIDKeys(rec MessageRecord) []string {
	if rec.ID == "" {
		return nil
	}
	var keys []string
	if rec.ToLower != "" {
		keys = append(keys, recipientIDKeyPrefix("t", rec.ToLower)+rec.ID)
	}
	if rec.ToSessionLower != "" {
		keys = append(keys, recipientIDKeyPrefix("s", rec.ToSessionLower)+rec.ID)
	}
	if rec.Broadcast {
		keys = append(keys, recipientIDKeyPrefix("b", "")+rec.ID)
	}
	return keys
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

func populateTurnLowerFields(rec *TurnRecord) bool {
	rl := strings.ToLower(strings.TrimSpace(rec.Repo))
	if rec.RepoLower != rl {
		rec.RepoLower = rl
		return true
	}
	return false
}

// backfillNormalizedFieldsLocked upgrades legacy records on startup so exact
// TreeDB string indexes on *_lower fields preserve full case-insensitivity.
func (s *Service) backfillNormalizedFieldsLocked() error {
	changed := false
	type upd struct {
		id  []byte
		raw []byte
	}
	if s.msgCol != nil {
		const backfillBatchSize = 256
		reader, rErr := doccodec.NewReader(s.msgCol)
		if rErr != nil {
			s.recipientIDKeysBackfillIncomplete.Store(true)
			return fmt.Errorf("backfill %s reader: %w", ColAgentMessages, rErr)
		}
		incomplete := false
		var afterID []byte
		for {
			var updates []upd
			var lastID []byte
			more, err := s.msgCol.ScanDocumentsAfterFunc(afterID, backfillBatchSize, func(docRec collections.DocumentRecord) (bool, error) {
				lastID = append(lastID[:0], docRec.ID...)
				if len(docRec.Document) == 0 {
					return true, nil
				}
				doc, mErr := reader.JSON(docRec.Document)
				if mErr != nil {
					incomplete = true
					return true, nil
				}
				var rec MessageRecord
				if dErr := DecodeMessageRecord(doc, &rec); dErr != nil {
					incomplete = true
					return true, nil
				}
				if rec.ID == "" {
					rec.ID = string(docRec.ID)
				}
				if populateMessageLowerFields(&rec) {
					raw, eErr := jsoncodec.Marshal(rec)
					if eErr != nil {
						incomplete = true
						return true, nil
					}
					updates = append(updates, upd{id: append([]byte(nil), docRec.ID...), raw: raw})
				}
				return true, nil
			})
			if err != nil {
				_ = reader.Close()
				s.recipientIDKeysBackfillIncomplete.Store(true)
				return fmt.Errorf("backfill %s: %w", ColAgentMessages, err)
			}
			for _, u := range updates {
				if err := s.putDoc(s.msgCol, u.id, u.raw); err != nil {
					_ = reader.Close()
					s.recipientIDKeysBackfillIncomplete.Store(true)
					return err
				}
				changed = true
			}
			updates = nil
			if !more || len(lastID) == 0 || string(lastID) <= string(afterID) {
				break
			}
			afterID = append(afterID[:0], lastID...)
		}
		_ = reader.Close()
		s.recipientIDKeysBackfillIncomplete.Store(incomplete)
	}
	if s.leaseCol != nil {
		var updates []upd
		if err := forEachDoc(s.leaseCol, func(id, doc []byte) error {
			var rec LeaseRecord
			if DecodeLeaseRecord(doc, &rec) == nil && populateLeaseLowerFields(&rec) {
				if raw, err := jsoncodec.Marshal(rec); err == nil {
					updates = append(updates, upd{id: append([]byte(nil), id...), raw: raw})
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("backfill %s: %w", ColAgentLeases, err)
		}
		for _, u := range updates {
			if err := s.putDoc(s.leaseCol, u.id, u.raw); err != nil {
				return err
			}
			changed = true
		}
	}
	if s.turnCol != nil {
		var updates []upd
		if err := forEachDoc(s.turnCol, func(id, doc []byte) error {
			var rec TurnRecord
			if DecodeTurnRecord(doc, &rec) == nil && populateTurnLowerFields(&rec) {
				if raw, err := jsoncodec.Marshal(rec); err == nil {
					updates = append(updates, upd{id: append([]byte(nil), id...), raw: raw})
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("backfill %s: %w", ColCoordTurns, err)
		}
		for _, u := range updates {
			if err := s.putDoc(s.turnCol, u.id, u.raw); err != nil {
				return err
			}
			changed = true
		}
	}
	if s.presenceCol != nil {
		var updates []upd
		if err := forEachDoc(s.presenceCol, func(id, doc []byte) error {
			var rec AgentPresenceRecord
			if DecodeAgentPresenceRecord(doc, &rec) == nil && populatePresenceLowerFields(&rec) {
				if raw, err := jsoncodec.Marshal(rec); err == nil {
					updates = append(updates, upd{id: append([]byte(nil), id...), raw: raw})
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("backfill %s: %w", ColAgentPresence, err)
		}
		for _, u := range updates {
			if err := s.putDoc(s.presenceCol, u.id, u.raw); err != nil {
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

func findByRepoLowerKeys(col *collections.Collection, keys []string) ([][]byte, error) {
	if col == nil || len(keys) == 0 {
		return nil, nil
	}
	if len(keys) == 1 {
		return col.FindByIndexValue("repo_lower", keys[0])
	}
	sets := make([][][]byte, 0, len(keys))
	for _, k := range keys {
		ids, err := col.FindByIndexValue("repo_lower", k)
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			sets = append(sets, ids)
		}
	}
	return unionIDSets(sets...), nil
}

// findLeaseByIDLocked resolves a lease record by its unique lease_id via TreeDB's
// agent_leases.lease_id secondary index, falling back to scan only on unmigrated
// read-only databases lacking the index. Caller must hold s.mu.
func (s *Service) findLeaseByIDLocked(leaseID string) (key string, rec LeaseRecord, found bool, err error) {
	lid := strings.TrimSpace(leaseID)
	if lid == "" || s.leaseCol == nil {
		return "", LeaseRecord{}, false, nil
	}
	canUseIdx := !s.readOnly || collectionHasIndex(s.leaseCol, "lease_id")
	if canUseIdx {
		ids, idxErr := s.leaseCol.FindByIndexValue("lease_id", lid)
		if idxErr == nil {
			s.stats.recordIndexed(ColAgentLeases, "lease_id")
			for _, id := range ids {
				raw, gErr := doccodec.GetJSON(s.leaseCol, id)
				if gErr != nil {
					return "", LeaseRecord{}, false, fmt.Errorf("coord: read lease by id %q: %w", lid, gErr)
				}
				if len(raw) == 0 {
					continue
				}
				var candidate LeaseRecord
				if dErr := DecodeLeaseRecord(raw, &candidate); dErr != nil {
					return "", LeaseRecord{}, false, fmt.Errorf("coord: decode lease by id %q: %w", lid, dErr)
				}
				if candidate.LeaseID == lid {
					return string(id), candidate, true, nil
				}
			}
			return "", LeaseRecord{}, false, nil
		}
		if !s.readOnly {
			return "", LeaseRecord{}, false, fmt.Errorf("coord: lookup lease_id %q: %w", lid, idxErr)
		}
	}
	s.stats.recordFullScan()
	_ = forEachDoc(s.leaseCol, func(id, doc []byte) error {
		if found {
			return nil
		}
		var candidate LeaseRecord
		if DecodeLeaseRecord(doc, &candidate) == nil && candidate.LeaseID == lid {
			key = string(id)
			rec = candidate
			found = true
		}
		return nil
	})
	return key, rec, found, nil
}

// findMessageIDsForIdentityLocked uses TreeDB's normalized to_lower + broadcast
// secondary indexes to fetch messages addressed to any alias in aliasLowers,
// directly to canonSessionLower, or broadcast (*).
func (s *Service) findMessageIDsForIdentityLocked(aliasLowers map[string]struct{}, canonSessionLower string) ([][]byte, bool) {
	if s.msgCol == nil || (len(aliasLowers) == 0 && canonSessionLower == "") {
		return nil, false
	}
	if s.readOnly && (!collectionHasIndex(s.msgCol, "to_lower") || !collectionHasIndex(s.msgCol, "broadcast")) {
		return nil, false
	}
	sets := make([][][]byte, 0, len(aliasLowers)+2)
	for low := range aliasLowers {
		if low == "" {
			continue
		}
		ids, err := s.msgCol.FindByIndexValue("to_lower", low)
		if err != nil {
			return nil, false
		}
		if len(ids) > 0 {
			sets = append(sets, ids)
		}
	}
	if canonSessionLower != "" {
		if _, dup := aliasLowers[canonSessionLower]; !dup {
			ids, err := s.msgCol.FindByIndexValue("to_lower", canonSessionLower)
			if err != nil {
				return nil, false
			}
			if len(ids) > 0 {
				sets = append(sets, ids)
			}
		}
		if collectionHasIndex(s.msgCol, "to_session_lower") {
			ids, err := s.msgCol.FindByIndexValue("to_session_lower", canonSessionLower)
			if err != nil {
				return nil, false
			}
			if len(ids) > 0 {
				sets = append(sets, ids)
			}
		}
	}
	bcast, err := s.msgCol.FindByIndexValue("broadcast", true)
	if err != nil {
		return nil, false
	}
	if len(bcast) > 0 {
		sets = append(sets, bcast)
	}
	s.stats.recordIndexed(ColAgentMessages, "to_lower", "broadcast")
	return unionIDSets(sets...), true
}

// findMessageIDsForAgentLocked uses TreeDB's normalized to_lower + broadcast
// secondary indexes to fetch only messages addressed to agentID (any case) or
// broadcast (*). Falls back to scan on unmigrated read-only databases.
func (s *Service) findMessageIDsForAgentLocked(agentID string) ([][]byte, bool) {
	low := strings.ToLower(strings.TrimSpace(agentID))
	if low == "" {
		return nil, false
	}
	return s.findMessageIDsForIdentityLocked(map[string]struct{}{low: {}}, "")
}

type messageIndexStream struct {
	prefix        string
	lastScannedID string
	buf           []string
	pos           int
	eof           bool
}

func (s *Service) messageIndexStreamsLocked(aliasLowers map[string]struct{}, canonSessionLower, afterID string) []messageIndexStream {
	streams := make([]messageIndexStream, 0, len(aliasLowers)+2)
	for low := range aliasLowers {
		if low == "" {
			continue
		}
		streams = append(streams, messageIndexStream{prefix: recipientIDKeyPrefix("t", low), lastScannedID: afterID})
	}
	if canonSessionLower != "" {
		if _, dup := aliasLowers[canonSessionLower]; !dup {
			streams = append(streams, messageIndexStream{prefix: recipientIDKeyPrefix("t", canonSessionLower), lastScannedID: afterID})
		}
		streams = append(streams, messageIndexStream{prefix: recipientIDKeyPrefix("s", canonSessionLower), lastScannedID: afterID})
	}
	streams = append(streams, messageIndexStream{prefix: recipientIDKeyPrefix("b", ""), lastScannedID: afterID})
	return streams
}

func (s *Service) scanRecipientIDKeyChunkLocked(prefix, afterID string, chunkSize int) ([]string, bool, bool) {
	if s.msgCol == nil {
		return nil, false, false
	}
	lowerVal := prefix
	if afterID != "" {
		lowerVal = prefix + afterID
	}
	var out []string
	trunc, err := s.msgCol.ScanIndexRange("recipient_id_keys", collections.IndexRangeOptions{
		Lower:     collections.IndexRangeBound{Value: lowerVal, Inclusive: false},
		Upper:     collections.IndexRangeBound{Value: prefix + "~", Inclusive: false},
		Limit:     chunkSize,
		BorrowIDs: true,
	}, func(id []byte) (bool, error) {
		s.inboxIndexVisitedCount.Add(1)
		out = append(out, string(id))
		return true, nil
	})
	if err != nil {
		return nil, false, false
	}
	return out, trunc, true
}

func (s *Service) inboxOldestFirstBoundedLocked(
	agentID string,
	opts InboxOptions,
	explicitReqSess string,
	canonSessionLower string,
	aliasLowers map[string]struct{},
	repoKeys []string,
	taskLower, threadLower, prioLower string,
	unreadOnly bool,
	afterID string,
	nowUnix int64,
	limit int,
) (InboxResponse, bool, bool) {
	streams := s.messageIndexStreamsLocked(aliasLowers, canonSessionLower, afterID)
	if len(streams) == 0 {
		return InboxResponse{}, false, false
	}
	reader, rErr := doccodec.NewReader(s.msgCol)
	if rErr != nil {
		return InboxResponse{}, false, false
	}
	defer func() { _ = reader.Close() }()

	chunkSize := limit * 2
	if chunkSize < 16 {
		chunkSize = 16
	}
	if chunkSize > 256 {
		chunkSize = 256
	}

	var all []MessageRecord
	unreadTotal := 0
	complete := true
	var buf []byte
	lastYieldedID := ""
	recordedStats := false

	for len(all) < limit {
		for i := range streams {
			if streams[i].eof || streams[i].pos < len(streams[i].buf) {
				continue
			}
			ids, trunc, ok := s.scanRecipientIDKeyChunkLocked(streams[i].prefix, streams[i].lastScannedID, chunkSize)
			if !ok {
				return InboxResponse{}, false, false
			}
			streams[i].buf = ids
			streams[i].pos = 0
			if len(ids) > 0 {
				streams[i].lastScannedID = ids[len(ids)-1]
			}
			if !trunc || len(ids) == 0 {
				streams[i].eof = true
			}
		}
		if !recordedStats {
			s.stats.recordIndexed(ColAgentMessages, "recipient_id_keys")
			recordedStats = true
		}

		bestIdx := -1
		bestID := ""
		for i := range streams {
			if streams[i].pos >= len(streams[i].buf) {
				continue
			}
			cand := streams[i].buf[streams[i].pos]
			if bestIdx == -1 || cand < bestID {
				bestIdx = i
				bestID = cand
			}
		}
		if bestIdx == -1 {
			break
		}
		streams[bestIdx].pos++
		if streams[bestIdx].pos >= len(streams[bestIdx].buf) {
			streams[bestIdx].buf = nil
			streams[bestIdx].pos = 0
		}

		if lastYieldedID != "" && bestID == lastYieldedID {
			continue
		}
		lastYieldedID = bestID

		raw, nextBuf, found, gErr := reader.GetIntoJSON([]byte(bestID), buf)
		buf = nextBuf
		if gErr != nil {
			complete = false
			continue
		}
		if !found || len(raw) == 0 {
			continue
		}
		s.inboxDecodedCount.Add(1)
		var rec MessageRecord
		if DecodeMessageRecord(raw, &rec) != nil {
			complete = false
			continue
		}
		if !opts.IncludeExpired && rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
			continue
		}
		if !messageMatchesSessionRequest(rec, explicitReqSess, canonSessionLower, aliasLowers) {
			continue
		}
		if len(repoKeys) > 0 && !(opts.IncludeEmptyRepo && strings.TrimSpace(rec.Repo) == "") && !s.repoMatchesKeys(rec.Repo, repoKeys) {
			continue
		}
		if taskLower != "" && strings.ToLower(rec.TaskRef) != taskLower {
			continue
		}
		if threadLower != "" && strings.ToLower(rec.ThreadID) != threadLower {
			continue
		}
		if prioLower != "" && strings.ToLower(rec.Priority) != prioLower {
			continue
		}
		unread := isUnreadForIdentity(rec, canonSessionLower, aliasLowers)
		rec.Unread = unread
		if unread {
			unreadTotal++
		}
		if unreadOnly && !unread {
			continue
		}
		if afterID != "" && rec.ID <= afterID {
			continue
		}
		if opts.UndeliveredOnly {
			if isDeliveredForIdentity(rec, canonSessionLower, aliasLowers) {
				continue
			}
			if s.isPendingLiveDeliveredLocked(rec.ID, canonSessionLower, aliasLowers, nowUnix) || s.isInFlightClaimedLocked(rec.ID, canonSessionLower, aliasLowers) {
				continue
			}
		}
		all = append(all, rec)
	}

	sort.Slice(all, func(i, j int) bool {
		if all[i].CreatedAt != all[j].CreatedAt {
			return all[i].CreatedAt < all[j].CreatedAt
		}
		return all[i].ID < all[j].ID
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return InboxResponse{
		AgentID:     agentID,
		UnreadCount: unreadTotal,
		Messages:    all,
	}, true, complete
}

func (s *Service) loadMessagesByIDsLocked(ids [][]byte) ([]MessageRecord, bool) {
	if s.msgCol == nil {
		return nil, false
	}
	if len(ids) == 0 {
		return nil, true
	}
	reader, err := doccodec.NewReader(s.msgCol)
	if err != nil {
		return nil, false
	}
	defer reader.Close()

	out := make([]MessageRecord, 0, len(ids))
	complete := true
	var buf []byte
	for _, id := range ids {
		raw, nextBuf, found, err := reader.GetIntoJSON(id, buf)
		buf = nextBuf
		if err != nil {
			complete = false
			continue
		}
		if !found || len(raw) == 0 {
			continue
		}
		var rec MessageRecord
		if DecodeMessageRecord(raw, &rec) != nil {
			complete = false
			continue
		}
		out = append(out, rec)
	}
	return out, complete
}

func (s *Service) loadTurnsByIDsLocked(ids [][]byte) []TurnRecord {
	if len(ids) == 0 || s.turnCol == nil {
		return nil
	}
	reader, err := doccodec.NewReader(s.turnCol)
	if err != nil {
		return nil
	}
	defer reader.Close()

	out := make([]TurnRecord, 0, len(ids))
	var buf []byte
	for _, id := range ids {
		raw, nextBuf, found, err := reader.GetIntoJSON(id, buf)
		buf = nextBuf
		if err != nil || !found || len(raw) == 0 {
			continue
		}
		var rec TurnRecord
		if DecodeTurnRecord(raw, &rec) == nil {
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
