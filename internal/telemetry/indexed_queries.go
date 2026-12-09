package telemetry

import (
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/coord"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

// ToolMetrics summarizes per-tool call volume, reliability, latency, and estimated tokens.
type ToolMetrics struct {
	Tool            string  `json:"tool"`
	Count           int     `json:"count"`
	Errors          int     `json:"errors"`
	ErrorRatePct    float64 `json:"error_rate_pct"`
	ZeroHits        int     `json:"zero_hits"`
	P50Ms           int64   `json:"p50_ms"`
	P95Ms           int64   `json:"p95_ms"`
	TotalReqTokens  int64   `json:"total_req_tokens"`
	TotalRespTokens int64   `json:"total_resp_tokens"`
	AvgRespTokens   int64   `json:"avg_resp_tokens"`
}

// SchemaHealthReport exposes live TreeDB collection schemas, indexes, document
// counts, secondary-index hit telemetry, and storage hygiene for /api/schema-health.
type SchemaHealthReport struct {
	GeneratedAt       string                      `json:"generated_at"`
	IndexedQueries    int64                       `json:"indexed_queries"`
	FullScanQueries   int64                       `json:"full_scan_queries"`
	IndexHitRatePct   float64                     `json:"index_hit_rate_pct"`
	BackfilledIndexes []string                    `json:"backfilled_indexes,omitempty"`
	Collections       []coord.CollectionIndexInfo `json:"collections"`
	StorageWarnings   []StorageWarning            `json:"storage_warnings"`
	StorageHygiene    *StorageHygieneReport       `json:"storage_hygiene,omitempty"`
}

type telemetryIndexStats struct {
	mu         sync.Mutex
	indexed    int64
	fullScans  int64
	perIndex   map[string]int64
	backfilled []string
}

func (s *telemetryIndexStats) recordIndexed(colName string, indexes ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.indexed++
	if s.perIndex == nil {
		s.perIndex = make(map[string]int64)
	}
	for _, idx := range indexes {
		if idx != "" {
			s.perIndex[colName+"."+idx]++
		}
	}
}

func (s *telemetryIndexStats) recordFullScan() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fullScans++
}

func (s *telemetryIndexStats) recordBackfill(colName, idxName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.backfilled = append(s.backfilled, colName+"."+idxName)
}

func ensureControlIndexes(col *collections.Collection, colName string, want []collections.IndexDefinition, stats *telemetryIndexStats) error {
	if col == nil || len(want) == 0 {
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
		if stats != nil {
			stats.recordBackfill(colName, def.Name)
		}
	}
	return nil
}

func intersectBytes(sets [][][]byte) [][]byte {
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

func unionBytes(sets ...[][]byte) [][]byte {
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

// canonicalRepoLocked resolves a case-insensitive repo name or alias to its
// canonical name and stored casing using repo_usage metadata so exact TreeDB
// string indexes match mixed-case slugs such as "snissn/JSONBench".
func (c *ControlStore) canonicalRepoLocked(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	canon := c.canonicalizeRepo(trimmed)
	if c.usageCol == nil {
		return canon
	}
	key := strings.ToLower(canon)
	c.usageMu.RLock()
	doc, err := doccodec.GetJSON(c.usageCol, []byte(key))
	c.usageMu.RUnlock()
	if err == nil && len(doc) > 0 {
		var u RepoUsage
		if DecodeRepoUsage(doc, &u) == nil && strings.TrimSpace(u.Repo) != "" {
			return strings.TrimSpace(u.Repo)
		}
	}
	return canon
}

func (c *ControlStore) storedUsageCasingLocked(name string) string {
	if c == nil || c.usageCol == nil {
		return ""
	}
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return ""
	}
	c.usageMu.RLock()
	doc, err := doccodec.GetJSON(c.usageCol, []byte(key))
	c.usageMu.RUnlock()
	if err == nil && len(doc) > 0 {
		var u RepoUsage
		if DecodeRepoUsage(doc, &u) == nil {
			return strings.TrimSpace(u.Repo)
		}
	}
	return ""
}

func (c *ControlStore) lookupRepoIndexIDsLocked(col *collections.Collection, rawRepo string, includeReposArray bool) ([][]byte, []string, bool) {
	seen := make(map[string]struct{}, 6)
	candidates := make([]string, 0, 6)
	addCand := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		candidates = append(candidates, v)
	}
	canon := c.canonicalRepoLocked(rawRepo)
	addCand(canon)
	addCand(strings.ToLower(canon))
	addCand(rawRepo)
	addCand(strings.ToLower(strings.TrimSpace(rawRepo)))
	for _, alias := range c.repoAliases(rawRepo) {
		addCand(alias)
		addCand(strings.ToLower(alias))
		if stored := c.storedUsageCasingLocked(alias); stored != "" {
			addCand(stored)
		}
	}
	// Also probe any observed mixed-case legacy repo spellings persisted in
	// repo_usage (tiny collection: 1 doc per repo) that map to the same canonical
	// repo or match keys, ensuring exact-case TreeDB repo/repos indexes match
	// legacy rows such as "Team/Old".
	if c.usageCol != nil {
		matchKeys := c.repoMatchKeys(rawRepo)
		canonLow := strings.ToLower(strings.TrimSpace(canon))
		c.usageMu.RLock()
		_ = forEachDoc(c.usageCol, func(_, doc []byte) error {
			var u RepoUsage
			if DecodeRepoUsage(doc, &u) != nil {
				return nil
			}
			rawStored := strings.TrimSpace(u.Repo)
			if rawStored == "" {
				return nil
			}
			if (canonLow != "" && strings.EqualFold(c.canonicalizeRepo(rawStored), canonLow)) ||
				c.repoMatchesKeys(rawStored, matchKeys) {
				addCand(rawStored)
				addCand(strings.ToLower(rawStored))
			}
			return nil
		})
		c.usageMu.RUnlock()
	}
	if len(candidates) == 0 {
		return nil, nil, false
	}

	var idSets [][][]byte
	for _, cand := range candidates {
		cIDs, err := col.FindByIndexValue("repo", cand)
		if err != nil {
			return nil, nil, false
		}
		if len(cIDs) > 0 {
			idSets = append(idSets, cIDs)
		}
	}
	used := []string{"repo"}
	if includeReposArray {
		usedRepos := false
		for _, cand := range candidates {
			arrIDs, err := col.FindByIndexValue("repos", cand)
			if err != nil {
				continue
			}
			usedRepos = true
			if len(arrIDs) > 0 {
				idSets = append(idSets, arrIDs)
			}
		}
		if usedRepos {
			used = append(used, "repos")
		}
	}
	return unionBytes(idSets...), used, true
}

func (c *ControlStore) loadTurnsByIDsLocked(ids [][]byte) []TurnRecord {
	if len(ids) == 0 || c.turnsCol == nil {
		return nil
	}
	reader, err := doccodec.NewReader(c.turnsCol)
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

func (c *ControlStore) loadTurnsReverseLimitLocked(ids [][]byte, limit int, match func(TurnRecord) bool) []TurnRecord {
	if len(ids) == 0 || c.turnsCol == nil || limit <= 0 {
		return nil
	}
	reader, err := doccodec.NewReader(c.turnsCol)
	if err != nil {
		return nil
	}
	defer reader.Close()

	out := make([]TurnRecord, 0, min(len(ids), limit))
	var buf []byte
	for i := len(ids) - 1; i >= 0; i-- {
		raw, nextBuf, found, err := reader.GetIntoJSON(ids[i], buf)
		buf = nextBuf
		if err != nil || !found || len(raw) == 0 {
			continue
		}
		var rec TurnRecord
		if DecodeTurnRecord(raw, &rec) != nil {
			continue
		}
		if match(rec) {
			out = append(out, rec)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func (c *ControlStore) loadEventsByIDsLocked(ids [][]byte) []EventRecord {
	if len(ids) == 0 || c.eventsCol == nil {
		return nil
	}
	reader, err := doccodec.NewReader(c.eventsCol)
	if err != nil {
		return nil
	}
	defer reader.Close()

	out := make([]EventRecord, 0, len(ids))
	var buf []byte
	for _, id := range ids {
		raw, nextBuf, found, err := reader.GetIntoJSON(id, buf)
		buf = nextBuf
		if err != nil || !found || len(raw) == 0 {
			continue
		}
		var rec EventRecord
		if DecodeEventRecord(raw, &rec) == nil {
			out = append(out, rec)
		}
	}
	return out
}

func (c *ControlStore) loadEventsReverseLimitLocked(ids [][]byte, limit int, match func(EventRecord) bool) []EventRecord {
	if len(ids) == 0 || c.eventsCol == nil || limit <= 0 {
		return nil
	}
	reader, err := doccodec.NewReader(c.eventsCol)
	if err != nil {
		return nil
	}
	defer reader.Close()

	out := make([]EventRecord, 0, min(len(ids), limit))
	var buf []byte
	for i := len(ids) - 1; i >= 0; i-- {
		raw, nextBuf, found, err := reader.GetIntoJSON(ids[i], buf)
		buf = nextBuf
		if err != nil || !found || len(raw) == 0 {
			continue
		}
		var rec EventRecord
		if DecodeEventRecord(raw, &rec) != nil {
			continue
		}
		if match(rec) {
			out = append(out, rec)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func (c *ControlStore) searchTurnsTextLocked(query string, limit int) ([]TurnRecord, bool) {
	if c.turnsCol == nil || strings.TrimSpace(query) == "" {
		return nil, false
	}
	const maxCompleteTopK = 500
	resp, err := c.turnsCol.SearchText(collections.TextSearchOptions{
		IndexName: store.TextIndexName,
		Query:     strings.TrimSpace(query),
		TopK:      maxCompleteTopK,
	})
	if err != nil || len(resp.Results) == 0 {
		return nil, false
	}
	// If SearchText hit the TopK ceiling, the result set may be truncated relative
	// to newest-first ordering or additional filters; decline shortcut so caller
	// uses complete scalar index intersection or full scan.
	if len(resp.Results) >= maxCompleteTopK {
		return nil, false
	}
	ids := make([][]byte, 0, len(resp.Results))
	for _, hit := range resp.Results {
		ids = append(ids, hit.DocumentID)
	}
	c.idxStats.recordIndexed(ColAgentTurns, store.TextIndexName)
	return c.loadTurnsByIDsLocked(ids), true
}

// SchemaHealth inspects all control.db TreeDB collections (telemetry + coord)
// and returns live index metadata, document counts, and index hit-rate telemetry.
func (c *ControlStore) SchemaHealth() SchemaHealthReport {
	rep := SchemaHealthReport{
		GeneratedAt:     time.Now().UTC().Format(time.RFC3339),
		StorageWarnings: []StorageWarning{},
	}
	if c == nil {
		return rep
	}

	c.idxStats.mu.Lock()
	ctrlIndexed := c.idxStats.indexed
	ctrlFull := c.idxStats.fullScans
	ctrlPerIdx := make(map[string]int64, len(c.idxStats.perIndex))
	for k, v := range c.idxStats.perIndex {
		ctrlPerIdx[k] = v
	}
	backfilled := append([]string(nil), c.idxStats.backfilled...)
	c.idxStats.mu.Unlock()

	var coordStats coord.IndexTelemetrySnapshot
	var coordCols []coord.CollectionIndexInfo
	if c.coord != nil {
		coordStats = c.coord.IndexStats()
		coordCols = c.coord.InspectCollections()
		backfilled = append(backfilled, coordStats.BackfilledIndexes...)
	}

	rep.IndexedQueries = ctrlIndexed + coordStats.IndexedQueries
	rep.FullScanQueries = ctrlFull + coordStats.FullScanQueries
	if total := rep.IndexedQueries + rep.FullScanQueries; total > 0 {
		rep.IndexHitRatePct = float64(rep.IndexedQueries) * 100.0 / float64(total)
	}
	rep.BackfilledIndexes = backfilled

	c.mu.RLock()
	if !c.closed {
		type colCount struct {
			col   *collections.Collection
			count int
		}
		c.trendsMu.RLock()
		trendsCol := c.trendsCol
		c.trendsMu.RUnlock()
		cols := []colCount{
			{c.turnsCol, int(c.turnsCount.Load())},
			{c.eventsCol, int(c.eventsCount.Load())},
			{c.usageCol, int(c.usageCount.Load())},
			{trendsCol, int(c.trendsCount.Load())},
		}
		for _, cc := range cols {
			if cc.col == nil {
				continue
			}
			meta := cc.col.Meta()
			fmtStr := string(meta.Options.DocumentFormat)
			if fmtStr == "" {
				fmtStr = string(collections.DocumentFormatJSON)
			}
			count := cc.count
			if count < 0 {
				count = 0
			}
			info := coord.CollectionIndexInfo{
				Name:           meta.Name,
				DocumentFormat: fmtStr,
				DocumentCount:  count,
				Indexes:        make([]coord.CollectionIndexDetail, 0, len(meta.Indexes)),
			}
			for _, idx := range meta.Indexes {
				info.Indexes = append(info.Indexes, coord.CollectionIndexDetail{
					Name:      idx.Name,
					Field:     idx.Field,
					ValueType: string(idx.ValueType),
					MultiKey:  idx.MultiKey,
					Unique:    idx.Unique,
					Hits:      ctrlPerIdx[meta.Name+"."+idx.Name],
				})
			}
			for _, ti := range meta.TextIndexes {
				info.TextIndexes = append(info.TextIndexes, ti.Name)
			}
			rep.Collections = append(rep.Collections, info)
		}
	}
	c.mu.RUnlock()

	rep.Collections = append(rep.Collections, coordCols...)
	sort.Slice(rep.Collections, func(i, j int) bool {
		return rep.Collections[i].Name < rep.Collections[j].Name
	})
	return rep
}

// percentileInt64 returns the nearest-rank percentile p in [0, 1] from a
// non-decreasing sorted slice of int64 values, returning 0 for an empty slice.
// Using ceiling-based nearest-rank (idx = ceil(p*n) - 1, clamped to [0, n-1])
// guarantees monotonicity: p50 <= p95 for every n >= 1.
func percentileInt64(sorted []int64, p float64) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[n-1]
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

// computeToolBreakdownOverview summarizes per-tool metrics from slim overview projections.
func computeToolBreakdownOverview(events []eventOverviewDoc) []ToolMetrics {
	type acc struct {
		count    int
		errors   int
		zeroHits int
		reqToks  int64
		respToks int64
		lats     []int64
	}
	byTool := make(map[string]*acc)
	for _, e := range events {
		name := strings.TrimSpace(e.Tool)
		if name == "" {
			continue
		}
		a, ok := byTool[name]
		if !ok {
			a = &acc{}
			byTool[name] = a
		}
		a.count++
		if e.IsError {
			a.errors++
		}
		if e.ZeroHits {
			a.zeroHits++
		}
		a.reqToks += int64(e.EstReqTokens)
		a.respToks += int64(e.EstRespTokens)
		a.lats = append(a.lats, e.LatencyMs)
	}
	out := make([]ToolMetrics, 0, len(byTool))
	for name, a := range byTool {
		sort.Slice(a.lats, func(i, j int) bool { return a.lats[i] < a.lats[j] })
		p50 := percentileInt64(a.lats, 0.50)
		p95 := percentileInt64(a.lats, 0.95)
		var errRate float64
		var avgResp int64
		if a.count > 0 {
			errRate = float64(a.errors) * 100.0 / float64(a.count)
			avgResp = a.respToks / int64(a.count)
		}
		out = append(out, ToolMetrics{
			Tool:            name,
			Count:           a.count,
			Errors:          a.errors,
			ErrorRatePct:    errRate,
			ZeroHits:        a.zeroHits,
			P50Ms:           p50,
			P95Ms:           p95,
			TotalReqTokens:  a.reqToks,
			TotalRespTokens: a.respToks,
			AvgRespTokens:   avgResp,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Tool < out[j].Tool
	})
	return out
}

// ComputeToolBreakdown summarizes per-tool counts, errors, zero-hits, latencies, and token volume.
func computeToolBreakdown(events []EventRecord) []ToolMetrics {
	type acc struct {
		count    int
		errors   int
		zeroHits int
		reqToks  int64
		respToks int64
		lats     []int64
	}
	byTool := make(map[string]*acc)
	for _, e := range events {
		name := strings.TrimSpace(e.Tool)
		if name == "" {
			continue
		}
		a, ok := byTool[name]
		if !ok {
			a = &acc{}
			byTool[name] = a
		}
		a.count++
		if e.IsError {
			a.errors++
		}
		if e.ZeroHits {
			a.zeroHits++
		}
		a.reqToks += int64(e.EstReqTokens)
		a.respToks += int64(e.EstRespTokens)
		a.lats = append(a.lats, e.LatencyMs)
	}
	out := make([]ToolMetrics, 0, len(byTool))
	for name, a := range byTool {
		sort.Slice(a.lats, func(i, j int) bool { return a.lats[i] < a.lats[j] })
		p50 := percentileInt64(a.lats, 0.50)
		p95 := percentileInt64(a.lats, 0.95)
		var errRate float64
		var avgResp int64
		if a.count > 0 {
			errRate = float64(a.errors) * 100.0 / float64(a.count)
			avgResp = a.respToks / int64(a.count)
		}
		out = append(out, ToolMetrics{
			Tool:            name,
			Count:           a.count,
			Errors:          a.errors,
			ErrorRatePct:    errRate,
			ZeroHits:        a.zeroHits,
			P50Ms:           p50,
			P95Ms:           p95,
			TotalReqTokens:  a.reqToks,
			TotalRespTokens: a.respToks,
			AvgRespTokens:   avgResp,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Tool < out[j].Tool
	})
	return out
}
