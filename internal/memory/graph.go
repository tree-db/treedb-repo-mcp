package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

const (
	maxEntityRunes      = 256
	maxRelationRunes    = 64
	maxGraphHops        = 2
	defaultGraphEdges   = 50
	maxGraphEdges       = 200
	maxFrontierPerHop   = 32
	maxRelationsPerNote = 64
)

// RelationInput specifies a directed entity-relation edge attached to a retained memory.
type RelationInput struct {
	Src        string   `json:"src"`
	Relation   string   `json:"relation"`
	Dst        string   `json:"dst"`
	Confidence *float64 `json:"confidence,omitempty"`
	ValidFrom  string   `json:"valid_from,omitempty"`
	ValidUntil string   `json:"valid_until,omitempty"`
}

// EdgeRecord is the persisted JSON document stored in TreeDB's memory_edges collection.
type EdgeRecord struct {
	ID         string  `json:"id"`
	SrcEntity  string  `json:"src_entity"`
	SrcLabel   string  `json:"src_label"`
	Relation   string  `json:"relation"`
	DstEntity  string  `json:"dst_entity"`
	DstLabel   string  `json:"dst_label"`
	MemoryID   string  `json:"memory_id,omitempty"`
	Namespace  string  `json:"namespace"`
	Confidence float64 `json:"confidence"`
	Active     bool    `json:"active"`
	ValidFrom  int64   `json:"valid_from,omitempty"`
	ValidUntil int64   `json:"valid_until,omitempty"`
	CreatedAt  int64   `json:"created_at"`
	UpdatedAt  int64   `json:"updated_at"`
}

// EdgeView is the external representation of a directed entity-relation edge.
type EdgeView struct {
	ID         string  `json:"id"`
	Repo       string  `json:"repo,omitempty"`
	SrcEntity  string  `json:"src_entity"`
	SrcLabel   string  `json:"src_label"`
	Relation   string  `json:"relation"`
	DstEntity  string  `json:"dst_entity"`
	DstLabel   string  `json:"dst_label"`
	MemoryID   string  `json:"memory_id,omitempty"`
	Namespace  string  `json:"namespace"`
	Confidence float64 `json:"confidence"`
	Active     bool    `json:"active"`
	ValidFrom  string  `json:"valid_from,omitempty"`
	ValidUntil string  `json:"valid_until,omitempty"`
	CreatedAt  string  `json:"created_at"`
	UpdatedAt  string  `json:"updated_at"`
	Hop        int     `json:"hop,omitempty"`
}

// LinkInput configures memory_link.
type LinkInput struct {
	Namespace  string   `json:"namespace,omitempty"`
	Src        string   `json:"src"`
	Relation   string   `json:"relation"`
	Dst        string   `json:"dst"`
	MemoryID   string   `json:"memory_id,omitempty"`
	Confidence *float64 `json:"confidence,omitempty"`
	ValidFrom  string   `json:"valid_from,omitempty"`
	ValidUntil string   `json:"valid_until,omitempty"`
}

// GraphQueryOptions configures memory_graph.
type GraphQueryOptions struct {
	Entity          string `json:"entity"`
	Relation        string `json:"relation,omitempty"`
	Namespace       string `json:"namespace,omitempty"`
	Direction       string `json:"direction,omitempty"` // both (default) | out | in
	Hops            int    `json:"hops,omitempty"`      // 1 (default) or 2
	AsOf            string `json:"as_of,omitempty"`
	IncludeInactive bool   `json:"include_inactive,omitempty"`
	IncludeMemories bool   `json:"include_memories,omitempty"`
	MaxEdges        int    `json:"max_edges,omitempty"`
}

// GraphResponse is returned by memory_graph.
type GraphResponse struct {
	Entity              string       `json:"entity"`
	Hops                int          `json:"hops"`
	AsOf                string       `json:"as_of,omitempty"`
	ElapsedMs           float64      `json:"elapsed_ms"`
	Nodes               []string     `json:"nodes"`
	Edges               []EdgeView   `json:"edges"`
	Memories            []MemoryView `json:"memories,omitempty"`
	UntrustedDataNotice string       `json:"untrusted_data_notice,omitempty"`
	Notes               []string     `json:"notes,omitempty"`
}

// NormalizeEntity produces a canonical lowercase lookup key for an entity identifier.
func NormalizeEntity(raw string) (key string, label string, err error) {
	label = strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if label == "" {
		return "", "", errors.New("entity cannot be empty")
	}
	if utf8.RuneCountInString(label) > maxEntityRunes {
		return "", "", fmt.Errorf("entity exceeds %d runes", maxEntityRunes)
	}
	key = strings.ToLower(label)
	return key, label, nil
}

// NormalizeRelation produces a canonical snake_case relation verb.
func NormalizeRelation(raw string) (string, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return "", errors.New("relation cannot be empty")
	}
	var b strings.Builder
	prevUnderscore := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevUnderscore = false
		case r == '_' || r == '-' || r == ' ' || r == ':' || r == '/':
			if b.Len() > 0 && !prevUnderscore {
				b.WriteByte('_')
				prevUnderscore = true
			}
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "", fmt.Errorf("invalid relation %q", raw)
	}
	if utf8.RuneCountInString(out) > maxRelationRunes {
		return "", fmt.Errorf("relation exceeds %d runes", maxRelationRunes)
	}
	return out, nil
}

func normalizeEntityList(items []string) ([]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		k, label, err := NormalizeEntity(raw)
		if err != nil {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, label)
	}
	return out, nil
}

func deterministicEdgeID(ns, srcEntity, relation, dstEntity, memoryID string) string {
	h := sha256.Sum256([]byte(ns + "\x00" + srcEntity + "\x00" + relation + "\x00" + dstEntity + "\x00" + memoryID))
	return "edge-" + hex.EncodeToString(h[:8])
}

func edgeRecordToView(rec EdgeRecord, hop int) EdgeView {
	v := EdgeView{
		ID:         rec.ID,
		SrcEntity:  rec.SrcEntity,
		SrcLabel:   rec.SrcLabel,
		Relation:   rec.Relation,
		DstEntity:  rec.DstEntity,
		DstLabel:   rec.DstLabel,
		MemoryID:   rec.MemoryID,
		Namespace:  rec.Namespace,
		Confidence: rec.Confidence,
		Active:     rec.Active,
		CreatedAt:  time.Unix(rec.CreatedAt, 0).UTC().Format(time.RFC3339),
		UpdatedAt:  time.Unix(rec.UpdatedAt, 0).UTC().Format(time.RFC3339),
		Hop:        hop,
	}
	if rec.ValidFrom > 0 {
		v.ValidFrom = time.Unix(rec.ValidFrom, 0).UTC().Format(time.RFC3339)
	}
	if rec.ValidUntil > 0 {
		v.ValidUntil = time.Unix(rec.ValidUntil, 0).UTC().Format(time.RFC3339)
	}
	return v
}

// Link creates or updates a directed bi-temporal entity-relation edge in memory_edges.
func (s *Service) Link(ctx context.Context, in LinkInput) (EdgeView, error) {
	if s == nil || s.store == nil {
		return EdgeView{}, errors.New("memory store is unavailable")
	}
	if s.store.ReadOnly() {
		return EdgeView{}, errors.New("memory_link is unavailable in read-only mode")
	}
	if s.store.MemoryEdges == nil {
		return EdgeView{}, errors.New("memory_edges collection is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return EdgeView{}, err
	}

	srcKey, srcLabel, err := NormalizeEntity(in.Src)
	if err != nil {
		return EdgeView{}, fmt.Errorf("src: %w", err)
	}
	dstKey, dstLabel, err := NormalizeEntity(in.Dst)
	if err != nil {
		return EdgeView{}, fmt.Errorf("dst: %w", err)
	}
	rel, err := NormalizeRelation(in.Relation)
	if err != nil {
		return EdgeView{}, err
	}
	ns := strings.TrimSpace(in.Namespace)
	if ns == "" {
		ns = s.defaultNamespace()
	}
	memID := strings.TrimSpace(in.MemoryID)
	if err := ScanSecrets(srcLabel, dstLabel, rel, ns, memID); err != nil {
		return EdgeView{}, err
	}

	conf := 0.8
	if in.Confidence != nil {
		if *in.Confidence <= 0 || *in.Confidence > 1 {
			return EdgeView{}, fmt.Errorf("confidence must be in (0, 1], got %v", *in.Confidence)
		}
		conf = *in.Confidence
	}
	nowUnix := time.Now().UTC().Unix()
	validFrom, err := parseFlexibleTime(in.ValidFrom)
	if err != nil {
		return EdgeView{}, fmt.Errorf("valid_from: %w", err)
	}
	if validFrom == 0 {
		validFrom = nowUnix
	}
	validUntil, err := parseFlexibleTime(in.ValidUntil)
	if err != nil {
		return EdgeView{}, fmt.Errorf("valid_until: %w", err)
	}
	if validUntil > 0 && validUntil < validFrom {
		return EdgeView{}, errors.New("valid_until must be >= valid_from")
	}

	rec := EdgeRecord{
		ID:         deterministicEdgeID(ns, srcKey, rel, dstKey, memID),
		SrcEntity:  srcKey,
		SrcLabel:   srcLabel,
		Relation:   rel,
		DstEntity:  dstKey,
		DstLabel:   dstLabel,
		MemoryID:   memID,
		Namespace:  ns,
		Confidence: conf,
		Active:     true,
		ValidFrom:  validFrom,
		ValidUntil: validUntil,
		CreatedAt:  nowUnix,
		UpdatedAt:  nowUnix,
	}

	defer s.beginMutation()()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.upsertEdgesLocked([]EdgeRecord{rec}); err != nil {
		return EdgeView{}, err
	}
	if err := s.store.SyncDurable(); err != nil {
		return EdgeView{}, fmt.Errorf("sync durable memory_link: %w", err)
	}
	return edgeRecordToView(rec, 0), nil
}

func (s *Service) upsertEdgesLocked(edges []EdgeRecord) error {
	if s.store.MemoryEdges == nil || len(edges) == 0 {
		return nil
	}
	ids := make([][]byte, 0, len(edges))
	docs := make([][]byte, 0, len(edges))
	seen := make(map[string]struct{}, len(edges))
	for _, e := range edges {
		if _, dup := seen[e.ID]; dup {
			continue
		}
		seen[e.ID] = struct{}{}
		idBytes := []byte(e.ID)
		// Preserve original CreatedAt on upsert and delete prior version cleanly.
		if raw, err := doccodec.GetJSON(s.store.MemoryEdges, idBytes); err == nil && len(raw) > 0 {
			var prev EdgeRecord
			if DecodeEdgeRecord(raw, &prev) == nil && prev.CreatedAt > 0 {
				e.CreatedAt = prev.CreatedAt
			}
			if delErr := s.store.MemoryEdges.Delete(idBytes); delErr != nil {
				return fmt.Errorf("replace edge %q: %w", e.ID, delErr)
			}
		}
		doc, err := jsoncodec.Marshal(e)
		if err != nil {
			return fmt.Errorf("encode edge %q: %w", e.ID, err)
		}
		ids = append(ids, idBytes)
		docs = append(docs, doc)
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := doccodec.InsertBatchJSON(s.store.MemoryEdges, ids, docs); err != nil {
		return fmt.Errorf("insert memory_edges batch: %w", err)
	}
	return nil
}

func (s *Service) deactivateEdgesForMemoryLocked(memoryID string, validUntil, nowUnix int64) error {
	if s.store.MemoryEdges == nil || strings.TrimSpace(memoryID) == "" {
		return nil
	}
	edgeIDs, err := s.store.MemoryEdges.FindByIndexValue("memory_id", memoryID)
	if err != nil || len(edgeIDs) == 0 {
		return nil
	}
	reader, err := doccodec.NewReader(s.store.MemoryEdges)
	if err != nil {
		return err
	}
	var updated []EdgeRecord
	var rawBuf []byte
	for _, eid := range edgeIDs {
		raw, nextBuf, found, err := reader.GetIntoJSON(eid, rawBuf)
		rawBuf = nextBuf
		if err != nil || !found || len(raw) == 0 {
			continue
		}
		var rec EdgeRecord
		if DecodeEdgeRecord(raw, &rec) != nil || !rec.Active {
			continue
		}
		rec.Active = false
		if rec.ValidUntil == 0 {
			if validUntil > 0 {
				rec.ValidUntil = validUntil
			} else {
				rec.ValidUntil = nowUnix
			}
		}
		rec.UpdatedAt = nowUnix
		updated = append(updated, rec)
	}
	_ = reader.Close()
	if len(updated) == 0 {
		return nil
	}
	return s.upsertEdgesLocked(updated)
}

func buildEdgesForMemory(rec MemoryRecord, relations []RelationInput) ([]EdgeRecord, error) {
	edges := make([]EdgeRecord, 0, len(rec.LinkedPaths)+len(rec.LinkedSymbols)+len(rec.Entities)+len(relations))
	memKey := "memory:" + strings.ToLower(rec.ID)
	memLabel := "memory:" + rec.ID

	addAuto := func(rel, dstKey, dstLabel string) {
		edges = append(edges, EdgeRecord{
			ID:         deterministicEdgeID(rec.Namespace, memKey, rel, dstKey, rec.ID),
			SrcEntity:  memKey,
			SrcLabel:   memLabel,
			Relation:   rel,
			DstEntity:  dstKey,
			DstLabel:   dstLabel,
			MemoryID:   rec.ID,
			Namespace:  rec.Namespace,
			Confidence: rec.Confidence,
			Active:     rec.Active,
			ValidFrom:  rec.ValidFrom,
			ValidUntil: rec.ValidUntil,
			CreatedAt:  rec.CreatedAt,
			UpdatedAt:  rec.UpdatedAt,
		})
	}

	seenBasePaths := make(map[string]struct{}, len(rec.LinkedPaths))
	for _, p := range rec.LinkedPaths {
		base, _ := SplitPathPageAnchor(p)
		if _, dup := seenBasePaths[base]; dup {
			continue
		}
		seenBasePaths[base] = struct{}{}
		addAuto("refers_to_file", "path:"+strings.ToLower(base), "path:"+base)
	}
	for _, sym := range rec.LinkedSymbols {
		addAuto("refers_to_symbol", "symbol:"+strings.ToLower(sym), "symbol:"+sym)
	}
	for _, ent := range rec.Entities {
		k, lbl, err := NormalizeEntity(ent)
		if err != nil {
			continue
		}
		addAuto("mentions", k, lbl)
	}

	if len(relations) > maxRelationsPerNote {
		return nil, fmt.Errorf("too many relations (%d > max %d)", len(relations), maxRelationsPerNote)
	}
	for _, r := range relations {
		srcKey, srcLabel, err := NormalizeEntity(r.Src)
		if err != nil {
			return nil, fmt.Errorf("relation src: %w", err)
		}
		dstKey, dstLabel, err := NormalizeEntity(r.Dst)
		if err != nil {
			return nil, fmt.Errorf("relation dst: %w", err)
		}
		rel, err := NormalizeRelation(r.Relation)
		if err != nil {
			return nil, fmt.Errorf("relation: %w", err)
		}
		if err := ScanSecrets(srcLabel, dstLabel, rel); err != nil {
			return nil, err
		}
		conf := rec.Confidence
		if r.Confidence != nil {
			if *r.Confidence <= 0 || *r.Confidence > 1 {
				return nil, fmt.Errorf("relation confidence must be in (0, 1], got %v", *r.Confidence)
			}
			conf = *r.Confidence
		}
		vf := rec.ValidFrom
		if strings.TrimSpace(r.ValidFrom) != "" {
			parsed, err := parseFlexibleTime(r.ValidFrom)
			if err != nil {
				return nil, fmt.Errorf("relation valid_from: %w", err)
			}
			vf = parsed
		}
		vu := rec.ValidUntil
		if strings.TrimSpace(r.ValidUntil) != "" {
			parsed, err := parseFlexibleTime(r.ValidUntil)
			if err != nil {
				return nil, fmt.Errorf("relation valid_until: %w", err)
			}
			vu = parsed
		}
		if vu > 0 && vf > 0 && vu < vf {
			return nil, errors.New("relation valid_until must be >= valid_from")
		}
		edges = append(edges, EdgeRecord{
			ID:         deterministicEdgeID(rec.Namespace, srcKey, rel, dstKey, rec.ID),
			SrcEntity:  srcKey,
			SrcLabel:   srcLabel,
			Relation:   rel,
			DstEntity:  dstKey,
			DstLabel:   dstLabel,
			MemoryID:   rec.ID,
			Namespace:  rec.Namespace,
			Confidence: conf,
			Active:     rec.Active,
			ValidFrom:  vf,
			ValidUntil: vu,
			CreatedAt:  rec.CreatedAt,
			UpdatedAt:  rec.UpdatedAt,
		})
	}
	return edges, nil
}

type graphTraverseOpts struct {
	Namespace       string
	Relation        string
	Direction       string // "both" | "out" | "in"
	Hops            int
	AsOfUnix        int64
	IncludeInactive bool
	MaxEdges        int
	AllowPrefixed   bool // on hop 1, also probe path:<e> and symbol:<e> if bare <e> has 0 hits
}

func (s *Service) traverseEdges(ctx context.Context, seedEntities []string, opts graphTraverseOpts) ([]EdgeView, []string, []string, error) {
	if s == nil || s.store == nil || s.store.MemoryEdges == nil || len(seedEntities) == 0 {
		return nil, nil, nil, nil
	}
	hops := opts.Hops
	if hops <= 0 {
		hops = 1
	}
	if hops > maxGraphHops {
		hops = maxGraphHops
	}
	maxEdges := opts.MaxEdges
	if maxEdges <= 0 {
		maxEdges = defaultGraphEdges
	}
	if maxEdges > maxGraphEdges {
		maxEdges = maxGraphEdges
	}
	dir := strings.ToLower(strings.TrimSpace(opts.Direction))
	if dir == "" {
		dir = "both"
	}
	if dir != "both" && dir != "out" && dir != "in" {
		return nil, nil, nil, fmt.Errorf("unsupported graph direction %q (want both, out, or in)", opts.Direction)
	}
	relFilter := ""
	if strings.TrimSpace(opts.Relation) != "" {
		var err error
		relFilter, err = NormalizeRelation(opts.Relation)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	nsFilter := strings.TrimSpace(opts.Namespace)
	nowUnix := time.Now().UTC().Unix()

	matchesEdge := func(rec EdgeRecord) bool {
		if nsFilter != "" && !strings.EqualFold(rec.Namespace, nsFilter) {
			return false
		}
		if relFilter != "" && rec.Relation != relFilter {
			return false
		}
		if opts.AsOfUnix > 0 {
			if rec.ValidFrom > 0 && rec.ValidFrom > opts.AsOfUnix {
				return false
			}
			if rec.ValidUntil > 0 && rec.ValidUntil <= opts.AsOfUnix {
				return false
			}
		} else {
			if !opts.IncludeInactive && !rec.Active {
				return false
			}
			if !opts.IncludeInactive && rec.Active && rec.ValidUntil > 0 && rec.ValidUntil <= nowUnix {
				return false
			}
		}
		return true
	}

	visitedNodes := make(map[string]struct{}, len(seedEntities)*2)
	frontier := make([]string, 0, len(seedEntities))
	for _, raw := range seedEntities {
		k, _, err := NormalizeEntity(raw)
		if err != nil {
			continue
		}
		if _, ok := visitedNodes[k]; ok {
			continue
		}
		visitedNodes[k] = struct{}{}
		frontier = append(frontier, k)
		if len(frontier) >= maxFrontierPerHop {
			break
		}
	}

	edgeByID := make(map[string]EdgeView)
	memIDSet := make(map[string]struct{})
	nodeSet := make(map[string]struct{})

	view, err := s.store.MemoryEdges.OpenCollectionReadView()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open memory_edges read view: %w", err)
	}
	defer view.Close()

	visitEntity := func(ent string, out *[][]byte, seenCand map[string]struct{}) {
		visitFn := func(id []byte) error {
			idStr := string(id)
			if _, ok := edgeByID[idStr]; ok {
				return nil
			}
			if _, ok := seenCand[idStr]; ok {
				return nil
			}
			seenCand[idStr] = struct{}{}
			*out = append(*out, append([]byte(nil), id...))
			return nil
		}
		if dir == "both" || dir == "out" {
			_ = view.VisitIndexValueIDs("src_entity", ent, visitFn)
		}
		if dir == "both" || dir == "in" {
			_ = view.VisitIndexValueIDs("dst_entity", ent, visitFn)
		}
	}

	for hop := 1; hop <= hops && len(frontier) > 0 && len(edgeByID) < maxEdges; hop++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		var candIDs [][]byte
		seenCand := make(map[string]struct{}, maxEdges*2)
		maxCandThisHop := (maxEdges - len(edgeByID)) * 4
		if maxCandThisHop < 64 {
			maxCandThisHop = 64
		}
		for _, ent := range frontier {
			before := len(candIDs)
			visitEntity(ent, &candIDs, seenCand)
			if hop == 1 && len(candIDs) == before && opts.AllowPrefixed && !strings.Contains(ent, ":") {
				visitEntity("path:"+ent, &candIDs, seenCand)
				visitEntity("symbol:"+ent, &candIDs, seenCand)
			}
			if len(candIDs) >= maxCandThisHop {
				break
			}
		}
		if len(candIDs) == 0 {
			break
		}
		if len(candIDs) > maxCandThisHop {
			candIDs = candIDs[:maxCandThisHop]
		}
		fetchResp, err := view.FetchDocumentsByID(candIDs, collections.DocumentFetchOptions{})
		if err != nil {
			return nil, nil, nil, fmt.Errorf("fetch memory_edges batch: %w", err)
		}
		if err := doccodec.MaterializeFetchResults(s.store.MemoryEdges, fetchResp.Results); err != nil {
			return nil, nil, nil, fmt.Errorf("materialize memory_edges batch: %w", err)
		}
		nextFrontier := make([]string, 0, maxFrontierPerHop)
		for _, docRes := range fetchResp.Results {
			if !docRes.Found || len(docRes.Document) == 0 {
				continue
			}
			var rec EdgeRecord
			if DecodeEdgeRecord(docRes.Document, &rec) != nil {
				continue
			}
			if !matchesEdge(rec) {
				continue
			}
			edgeByID[rec.ID] = edgeRecordToView(rec, hop)
			nodeSet[rec.SrcLabel] = struct{}{}
			nodeSet[rec.DstLabel] = struct{}{}
			if rec.MemoryID != "" {
				memIDSet[rec.MemoryID] = struct{}{}
			}
			for _, nbr := range []string{rec.SrcEntity, rec.DstEntity} {
				if _, seen := visitedNodes[nbr]; seen {
					continue
				}
				visitedNodes[nbr] = struct{}{}
				if len(nextFrontier) < maxFrontierPerHop {
					nextFrontier = append(nextFrontier, nbr)
				}
			}
			if len(edgeByID) >= maxEdges {
				break
			}
		}
		frontier = nextFrontier
	}

	edges := make([]EdgeView, 0, len(edgeByID))
	for _, ev := range edgeByID {
		edges = append(edges, ev)
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].Hop != edges[j].Hop {
			return edges[i].Hop < edges[j].Hop
		}
		if edges[i].Confidence != edges[j].Confidence {
			return edges[i].Confidence > edges[j].Confidence
		}
		return edges[i].ID < edges[j].ID
	})

	nodes := make([]string, 0, len(nodeSet))
	for n := range nodeSet {
		nodes = append(nodes, n)
	}
	sort.Strings(nodes)

	memIDs := make([]string, 0, len(memIDSet))
	for mid := range memIDSet {
		memIDs = append(memIDs, mid)
	}
	sort.Strings(memIDs)

	return edges, nodes, memIDs, nil
}

// QueryGraph traverses 1–2 hops from opts.Entity in memory_edges and optionally
// materializes linked agent memories.
func (s *Service) QueryGraph(ctx context.Context, opts GraphQueryOptions) (GraphResponse, error) {
	start := time.Now()
	if s == nil || s.store == nil {
		return GraphResponse{}, errors.New("memory store is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	entKey, entLabel, err := NormalizeEntity(opts.Entity)
	if err != nil {
		return GraphResponse{}, err
	}
	hops := opts.Hops
	if hops <= 0 {
		hops = 1
	}
	if hops > maxGraphHops {
		hops = maxGraphHops
	}
	asOfUnix, err := parseFlexibleTime(opts.AsOf)
	if err != nil {
		return GraphResponse{}, fmt.Errorf("as_of: %w", err)
	}

	resp := GraphResponse{
		Entity: entLabel,
		Hops:   hops,
		AsOf:   strings.TrimSpace(opts.AsOf),
		Nodes:  []string{},
		Edges:  []EdgeView{},
	}
	if s.store.MemoryEdges == nil {
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}

	edges, nodes, memIDs, err := s.traverseEdges(ctx, []string{entKey}, graphTraverseOpts{
		Namespace:       opts.Namespace,
		Relation:        opts.Relation,
		Direction:       opts.Direction,
		Hops:            hops,
		AsOfUnix:        asOfUnix,
		IncludeInactive: opts.IncludeInactive,
		MaxEdges:        opts.MaxEdges,
		AllowPrefixed:   true,
	})
	if err != nil {
		return GraphResponse{}, err
	}
	if len(edges) > 0 {
		resp.Edges = edges
	}
	if len(nodes) > 0 {
		resp.Nodes = nodes
	}

	if opts.IncludeMemories && len(memIDs) > 0 && s.store.AgentMemories != nil {
		nowUnix := time.Now().UTC().Unix()
		if memReader, rErr := doccodec.NewReader(s.store.AgentMemories); rErr == nil {
			var rawBuf []byte
			for _, mid := range memIDs {
				if len(resp.Memories) >= 20 {
					break
				}
				raw, nextBuf, found, err := memReader.GetIntoJSON([]byte(mid), rawBuf)
				rawBuf = nextBuf
				if err != nil || !found || len(raw) == 0 {
					continue
				}
				var rec MemoryRecord
				if DecodeMemoryRecord(raw, &rec) != nil {
					continue
				}
				if asOfUnix > 0 {
					if rec.ValidFrom > 0 && rec.ValidFrom > asOfUnix {
						continue
					}
					if rec.ValidUntil > 0 && rec.ValidUntil <= asOfUnix {
						continue
					}
				} else if !opts.IncludeInactive && !rec.Active {
					continue
				}
				v := recordToView(rec, 0)
				accCnt, accLast := s.getAccess(rec.ID, rec.AccessCount, rec.LastAccessedAt)
				v.AccessCount = accCnt
				if accLast > 0 {
					v.LastAccessedAt = time.Unix(accLast, 0).UTC().Format(time.RFC3339)
				}
				if sigs := ScanPromptInjection(rec.Title, rec.Body); len(sigs) > 0 {
					v.InjectionWarning = true
					v.InjectionSignals = sigs
				}
				_ = nowUnix
				resp.Memories = append(resp.Memories, v)
			}
			_ = memReader.Close()
		}
		if len(resp.Memories) > 0 {
			resp.UntrustedDataNotice = untrustedDataNotice
		}
	}

	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}
