package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"treedb.dev/collections"
	"treedb.dev/collections/chunking"
)

const (
	defaultGitHubOpenLimit  = 50
	maxGitHubOpenLimit      = 200
	bodyPreviewMaxRunes     = 240
	selectivePostFilterCap  = 128
	unfilteredScanBatchSize = 1024
)

// GitHubOpenOptions configures native TreeDB-indexed GitHub issue/PR listing.
type GitHubOpenOptions struct {
	Scope              string `json:"scope,omitempty"`                // "all" (default), "issues"/"issue", "prs"/"pr"/"pulls"
	State              string `json:"state,omitempty"`                // "open" (default), "closed", "merged", "all"
	Label              string `json:"label,omitempty"`                // optional case-insensitive label match via labels index
	Author             string `json:"author,omitempty"`               // optional case-insensitive author match via author index
	ExcludeBots        bool   `json:"exclude_bots,omitempty"`         // filter out bot-authored issues/PRs
	NumberMin          int    `json:"number_min,omitempty"`           // inclusive minimum issue/PR number
	NumberMax          int    `json:"number_max,omitempty"`           // inclusive maximum issue/PR number
	UpdatedAfter       string `json:"updated_after,omitempty"`        // RFC3339 or YYYY-MM-DD
	UpdatedBefore      string `json:"updated_before,omitempty"`       // RFC3339 or YYYY-MM-DD
	Limit              int    `json:"limit,omitempty"`                // default 50, max 200
	IncludeBodyPreview bool   `json:"include_body_preview,omitempty"` // default false; when true include <= 240 rune body_preview
}

// GitHubOpenItem represents one deduplicated GitHub issue or pull request
// loaded directly from TreeDB's gh_items collection.
type GitHubOpenItem struct {
	Number        int      `json:"number"`
	Kind          string   `json:"kind"`
	State         string   `json:"state"`
	IsDraft       bool     `json:"is_draft,omitempty"`
	Title         string   `json:"title"`
	Author        string   `json:"author,omitempty"`
	IsBot         bool     `json:"is_bot,omitempty"`
	Labels        []string `json:"labels,omitempty"`
	HeadSHA       string   `json:"head_sha,omitempty"`
	BaseSHA       string   `json:"base_sha,omitempty"`
	HeadRefName   string   `json:"head_ref_name,omitempty"`
	BaseRefName   string   `json:"base_ref_name,omitempty"`
	URL           string   `json:"url,omitempty"`
	CreatedAt     string   `json:"created_at,omitempty"`
	UpdatedAt     string   `json:"updated_at,omitempty"`
	UpdatedAtUnix int64    `json:"-"`
	BodyPreview   string   `json:"body_preview,omitempty"`
	Repo          string   `json:"repo,omitempty"`
}

// GitHubOpenResponse is returned by Engine.ListGitHubOpen and the list_github_open MCP tool.
type GitHubOpenResponse struct {
	Repo           string           `json:"repo,omitempty"`
	State          string           `json:"state"`
	Scope          string           `json:"scope"`
	TotalMatching  int              `json:"total_matching"`
	Truncated      bool             `json:"truncated,omitempty"`
	GitHubSyncedAt string           `json:"github_synced_at,omitempty"`
	CacheAgeSec    int64            `json:"cache_age_sec,omitempty"`
	Refreshed      bool             `json:"refreshed,omitempty"`
	ElapsedMs      float64          `json:"elapsed_ms"`
	Items          []GitHubOpenItem `json:"items"`
	Notes          []string         `json:"notes,omitempty"`
}

type normalizedGHOpenOpts struct {
	scope       string
	kindFilter  string
	state       string
	label       string
	author      string
	excludeBots bool
	numberMin   int
	numberMax   int
	afterUnix   int64
	hasAfter    bool
	beforeUnix  int64
	hasBefore   bool
	limit       int
	bodyPreview bool
}

// ValidateGitHubOpenOptions validates GitHubOpenOptions without touching storage.
func ValidateGitHubOpenOptions(opts GitHubOpenOptions) error {
	_, err := normalizeGitHubOpenOptions(opts)
	return err
}

func normalizeGitHubOpenOptions(opts GitHubOpenOptions) (normalizedGHOpenOpts, error) {
	scopeRaw := strings.ToLower(strings.TrimSpace(opts.Scope))
	scope := "all"
	kindFilter := ""
	switch scopeRaw {
	case "", "all":
		scope = "all"
	case "issue", "issues":
		scope = "issues"
		kindFilter = "issue"
	case "pr", "prs", "pull", "pulls":
		scope = "prs"
		kindFilter = "pr"
	default:
		return normalizedGHOpenOpts{}, fmt.Errorf("unsupported github scope %q (want all, issues, or prs)", opts.Scope)
	}

	stateRaw := strings.ToLower(strings.TrimSpace(opts.State))
	state := "open"
	switch stateRaw {
	case "", "open":
		state = "open"
	case "closed", "merged", "all":
		state = stateRaw
	default:
		return normalizedGHOpenOpts{}, fmt.Errorf("unsupported github state %q (want open, closed, merged, or all)", opts.State)
	}

	afterUnix, hasAfter, err := parseTimeFilter(opts.UpdatedAfter, false)
	if err != nil {
		return normalizedGHOpenOpts{}, err
	}
	beforeUnix, hasBefore, err := parseTimeFilter(opts.UpdatedBefore, true)
	if err != nil {
		return normalizedGHOpenOpts{}, err
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultGitHubOpenLimit
	}
	if limit > maxGitHubOpenLimit {
		limit = maxGitHubOpenLimit
	}

	return normalizedGHOpenOpts{
		scope:       scope,
		kindFilter:  kindFilter,
		state:       state,
		label:       strings.ToLower(strings.TrimSpace(opts.Label)),
		author:      strings.ToLower(strings.TrimSpace(opts.Author)),
		excludeBots: opts.ExcludeBots,
		numberMin:   opts.NumberMin,
		numberMax:   opts.NumberMax,
		afterUnix:   afterUnix,
		hasAfter:    hasAfter,
		beforeUnix:  beforeUnix,
		hasBefore:   hasBefore,
		limit:       limit,
		bodyPreview: opts.IncludeBodyPreview,
	}, nil
}

// ListGitHubOpen lists GitHub issues and/or pull requests directly from TreeDB
// secondary indexes on gh_items without calling the GitHub API or running text/vector scoring.
func (e *Engine) ListGitHubOpen(ctx context.Context, opts GitHubOpenOptions) (GitHubOpenResponse, error) {
	return e.listGitHubOpen(ctx, opts, bodyPreviewMaxRunes)
}

func (e *Engine) listGitHubOpen(ctx context.Context, opts GitHubOpenOptions, maxPreviewRunes int) (GitHubOpenResponse, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return GitHubOpenResponse{}, err
	}
	if e == nil || e.store == nil || e.store.GHItems == nil {
		return GitHubOpenResponse{}, errors.New("github items store is unavailable")
	}
	if maxPreviewRunes <= 0 {
		maxPreviewRunes = bodyPreviewMaxRunes
	}

	norm, err := normalizeGitHubOpenOptions(opts)
	if err != nil {
		return GitHubOpenResponse{}, err
	}

	resp := GitHubOpenResponse{
		State: norm.state,
		Scope: norm.scope,
		Items: []GitHubOpenItem{},
	}
	e.populateGHListSyncMeta(&resp)

	// Impossible numeric or temporal bounds short-circuit immediately.
	if (norm.numberMin > 0 && norm.numberMax > 0 && norm.numberMin > norm.numberMax) ||
		(norm.hasAfter && norm.hasBefore && norm.afterUnix > norm.beforeUnix) {
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}

	col := e.store.GHItems
	var candIDs [][]byte
	hasCand := false
	emptyShortCircuit := false

	intersect := func(ids [][]byte) {
		if emptyShortCircuit {
			return
		}
		if len(ids) == 0 {
			candIDs = nil
			hasCand = true
			emptyShortCircuit = true
			return
		}
		if !hasCand {
			candIDs = ids
			hasCand = true
			return
		}
		candIDs = intersectByteIDSets(candIDs, ids)
		if len(candIDs) == 0 {
			emptyShortCircuit = true
		}
	}

	// 1. High-selectivity equality indexes first.
	exactNumber := norm.numberMin > 0 && norm.numberMax > 0 && norm.numberMin == norm.numberMax
	if exactNumber {
		ids, idxErr := col.FindByIndexValue("number", int64(norm.numberMin))
		if idxErr != nil {
			return GitHubOpenResponse{}, idxErr
		}
		intersect(ids)
	}
	if !emptyShortCircuit && norm.author != "" {
		ids, idxErr := col.FindByIndexValue("author", norm.author)
		if idxErr != nil {
			return GitHubOpenResponse{}, idxErr
		}
		intersect(ids)
	}
	if !emptyShortCircuit && norm.label != "" {
		ids, idxErr := col.FindByIndexValue("labels", norm.label)
		if idxErr != nil {
			return GitHubOpenResponse{}, idxErr
		}
		intersect(ids)
	}
	if !emptyShortCircuit && norm.state != "all" {
		ids, idxErr := col.FindByIndexValue("state", norm.state)
		if idxErr != nil {
			return GitHubOpenResponse{}, idxErr
		}
		intersect(ids)
	}

	// 2. Broader / range secondary indexes: intersect unless an earlier
	// selective index already narrowed candidates to a tiny set (which is
	// faster to post-filter directly during document decode without scanning
	// thousands of closed historical index entries).
	if !emptyShortCircuit && norm.kindFilter != "" && (!hasCand || len(candIDs) > selectivePostFilterCap) {
		ids, idxErr := col.FindByIndexValue("kind", norm.kindFilter)
		if idxErr != nil {
			return GitHubOpenResponse{}, idxErr
		}
		intersect(ids)
	}
	if !emptyShortCircuit && !exactNumber && (norm.numberMin > 0 || norm.numberMax > 0) && (!hasCand || len(candIDs) > selectivePostFilterCap) {
		rng := collections.IndexRangeOptions{}
		if norm.numberMin > 0 {
			rng.Lower = collections.IndexRangeBound{Value: int64(norm.numberMin), Inclusive: true}
		} else {
			rng.Lower.Unbounded = true
		}
		if norm.numberMax > 0 {
			rng.Upper = collections.IndexRangeBound{Value: int64(norm.numberMax), Inclusive: true}
		} else {
			rng.Upper.Unbounded = true
		}
		ids, _, idxErr := col.FindByIndexRange("number", rng)
		if idxErr != nil {
			return GitHubOpenResponse{}, idxErr
		}
		intersect(ids)
	}
	if !emptyShortCircuit && (norm.hasAfter || norm.hasBefore) && (!hasCand || len(candIDs) > selectivePostFilterCap) {
		rng := collections.IndexRangeOptions{}
		if norm.hasAfter {
			rng.Lower = collections.IndexRangeBound{Value: norm.afterUnix, Inclusive: true}
		} else {
			rng.Lower.Unbounded = true
		}
		if norm.hasBefore {
			rng.Upper = collections.IndexRangeBound{Value: norm.beforeUnix, Inclusive: true}
		} else {
			rng.Upper.Unbounded = true
		}
		ids, _, idxErr := col.FindByIndexRange("updated_at", rng)
		if idxErr != nil {
			return GitHubOpenResponse{}, idxErr
		}
		intersect(ids)
	}

	// 3. ExcludeBots: only hit the low-selectivity is_bot=false index when no
	// more selective index was used; otherwise post-filter !doc.Meta.IsBot.
	if !emptyShortCircuit && !hasCand && norm.excludeBots {
		ids, idxErr := col.FindByIndexValue("is_bot", false)
		if idxErr != nil {
			return GitHubOpenResponse{}, idxErr
		}
		intersect(ids)
	}

	// 4. Truly unfiltered query (state="all", scope="all", no filters): read
	// IDs from the updated_at secondary index.
	if !emptyShortCircuit && !hasCand {
		ids, _, idxErr := col.FindByIndexRange("updated_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Unbounded: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		})
		if idxErr != nil {
			return GitHubOpenResponse{}, idxErr
		}
		if len(ids) == 0 {
			// Fallback for any synthetic documents missing meta.updated_at.
			ids, idxErr = scanAllCollectionDocIDs(ctx, col)
			if idxErr != nil {
				return GitHubOpenResponse{}, idxErr
			}
		}
		candIDs = ids
	}

	if emptyShortCircuit || len(candIDs) == 0 {
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}

	// Deduplicate multi-chunk IDs (e.g. "issue:101#0", "issue:101#1") down to
	// the lowest chunk ordinal BEFORE materializing documents from TreeDB.
	candIDs = dedupeGHItemChunkIDs(candIDs)

	fetched, _, err := fetchProjectedDocs(ctx, col, candIDs)
	if err != nil {
		return GitHubOpenResponse{}, err
	}

	type itemDedupKey struct {
		kind   string
		number int64
	}
	type dedupEntry struct {
		ord   int
		docID string
		item  GitHubOpenItem
	}
	byItem := make(map[itemDedupKey]dedupEntry, len(fetched))

	for _, r := range fetched {
		if !r.Found || len(r.Document) == 0 {
			continue
		}
		var doc ghItemDoc
		if decodeGHItemDoc(r.Document, &doc) != nil {
			continue
		}
		docKind := strings.ToLower(strings.TrimSpace(doc.Meta.Kind))
		docState := strings.ToLower(strings.TrimSpace(doc.Meta.State))

		// Defense-in-depth scalar checks (covers post-filtered ExcludeBots and
		// any skipped low-cardinality index when candidate set was small).
		if norm.state != "all" && docState != norm.state {
			continue
		}
		if norm.kindFilter != "" && docKind != norm.kindFilter {
			continue
		}
		if norm.author != "" && strings.ToLower(strings.TrimSpace(doc.Meta.Author)) != norm.author {
			continue
		}
		if norm.excludeBots && doc.Meta.IsBot {
			continue
		}
		if norm.label != "" && !ghLabelsContainLower(doc.Meta.Labels, norm.label) {
			continue
		}
		if norm.numberMin > 0 && int(doc.Meta.Number) < norm.numberMin {
			continue
		}
		if norm.numberMax > 0 && int(doc.Meta.Number) > norm.numberMax {
			continue
		}
		if norm.hasAfter && doc.Meta.UpdatedAt < norm.afterUnix {
			continue
		}
		if norm.hasBefore && doc.Meta.UpdatedAt > norm.beforeUnix {
			continue
		}

		key := itemDedupKey{kind: docKind, number: doc.Meta.Number}
		docID := string(r.ID)
		if prev, exists := byItem[key]; exists {
			if doc.ChunkOrdinal > prev.ord || (doc.ChunkOrdinal == prev.ord && docID >= prev.docID) {
				continue
			}
		}

		var labels []string
		if len(doc.Meta.Labels) > 0 {
			labels = append([]string(nil), doc.Meta.Labels...)
		}
		var preview string
		if norm.bodyPreview {
			preview = truncateBodyPreview(doc.Body, maxPreviewRunes)
		}
		byItem[key] = dedupEntry{
			ord:   doc.ChunkOrdinal,
			docID: docID,
			item: GitHubOpenItem{
				Number:        int(doc.Meta.Number),
				Kind:          docKind,
				State:         docState,
				IsDraft:       doc.Meta.IsDraft,
				Title:         doc.Title,
				Author:        doc.Meta.Author,
				IsBot:         doc.Meta.IsBot,
				Labels:        labels,
				HeadSHA:       doc.Meta.HeadSHA,
				BaseSHA:       doc.Meta.BaseSHA,
				HeadRefName:   doc.Meta.HeadRefName,
				BaseRefName:   doc.Meta.BaseRefName,
				URL:           doc.Meta.URL,
				CreatedAt:     formatUnix(doc.Meta.CreatedAt),
				UpdatedAt:     formatUnix(doc.Meta.UpdatedAt),
				UpdatedAtUnix: doc.Meta.UpdatedAt,
				BodyPreview:   preview,
			},
		}
	}

	items := make([]GitHubOpenItem, 0, len(byItem))
	for _, entry := range byItem {
		items = append(items, entry.item)
	}
	SortGitHubOpenItems(items)

	totalMatching := len(items)
	truncated := false
	if totalMatching > norm.limit {
		items = items[:norm.limit]
		truncated = true
	}

	resp.TotalMatching = totalMatching
	resp.Truncated = truncated
	resp.Items = items
	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

// SortGitHubOpenItems sorts items deterministically by UpdatedAtUnix DESC,
// Number DESC, then Repo ASC and Kind ASC.
func SortGitHubOpenItems(items []GitHubOpenItem) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].UpdatedAtUnix != items[j].UpdatedAtUnix {
			return items[i].UpdatedAtUnix > items[j].UpdatedAtUnix
		}
		if items[i].Number != items[j].Number {
			return items[i].Number > items[j].Number
		}
		if items[i].Repo != items[j].Repo {
			return items[i].Repo < items[j].Repo
		}
		return items[i].Kind < items[j].Kind
	})
}

func (e *Engine) populateGHListSyncMeta(resp *GitHubOpenResponse) {
	if e == nil || e.store == nil || resp == nil {
		return
	}
	if rec, ok, err := e.store.GetSyncState("github"); err == nil && ok {
		if strings.TrimSpace(rec.GitHubRepo) != "" {
			resp.Repo = strings.TrimSpace(rec.GitHubRepo)
		}
		if !rec.SyncedAt.IsZero() {
			resp.GitHubSyncedAt = rec.SyncedAt.UTC().Format(time.RFC3339)
			age := int64(time.Since(rec.SyncedAt) / time.Second)
			if age < 0 {
				age = 0
			}
			resp.CacheAgeSec = age
		}
	}
	if resp.Repo == "" {
		cfg := e.store.Config()
		if strings.TrimSpace(cfg.GitHubRepo) != "" {
			resp.Repo = strings.TrimSpace(cfg.GitHubRepo)
		} else if strings.TrimSpace(cfg.RepoDir) != "" {
			resp.Repo = filepath.Base(cfg.RepoDir)
		}
	}
}

func (e *Engine) searchGitHubEmptyQuery(ctx context.Context, opts GitHubOptions) (Response, error) {
	scope := strings.ToLower(strings.TrimSpace(opts.Scope))
	switch scope {
	case "", "all":
		scope = "all"
	case "issue", "issues":
		scope = "issues"
	case "pr", "prs", "pull", "pulls":
		scope = "prs"
	case "comment", "comments":
		scope = "comments"
	default:
		return Response{}, fmt.Errorf("unsupported github scope %q (want all, issues, prs, or comments)", opts.Scope)
	}
	if scope == "comments" || strings.TrimSpace(opts.CommentKind) != "" {
		return Response{}, errors.New("empty query metadata listing is only supported for issues/prs, not comments")
	}

	stateRaw := strings.ToLower(strings.TrimSpace(opts.State))
	hasStateFilter := stateRaw != "" && stateRaw != "all"
	hasFilter := hasStateFilter ||
		scope == "issues" || scope == "prs" ||
		strings.TrimSpace(opts.Label) != "" ||
		strings.TrimSpace(opts.Author) != "" ||
		opts.ExcludeBots ||
		opts.NumberMin > 0 || opts.NumberMax > 0 ||
		strings.TrimSpace(opts.UpdatedAfter) != "" ||
		strings.TrimSpace(opts.UpdatedBefore) != ""
	if !hasFilter {
		return Response{}, errors.New("search_github requires a non-empty query or at least one metadata filter (state=open|closed|merged, scope=issues|prs, label, author, exclude_bots, number_min/number_max, updated_after/updated_before)")
	}

	topK := normalizeTopK(opts.TopK)
	df, err := makeDecodeFormatForTopK(opts.ResponseMode, opts.MaxPassageRunes, topK, opts.Explain, e.getEnclosingSpanFunc())
	if err != nil {
		return Response{}, err
	}

	listState := stateRaw
	if listState == "" {
		listState = "all"
	}
	previewMaxRunes := bodyPreviewMaxRunes
	if df.mode == ResponseModePassage && df.maxPassageRunes > 0 {
		previewMaxRunes = df.maxPassageRunes
	}
	listResp, err := e.listGitHubOpen(ctx, GitHubOpenOptions{
		Scope:              scope,
		State:              listState,
		Label:              opts.Label,
		Author:             opts.Author,
		ExcludeBots:        opts.ExcludeBots,
		NumberMin:          opts.NumberMin,
		NumberMax:          opts.NumberMax,
		UpdatedAfter:       opts.UpdatedAfter,
		UpdatedBefore:      opts.UpdatedBefore,
		Limit:              topK,
		IncludeBodyPreview: true,
	}, previewMaxRunes)
	if err != nil {
		return Response{}, err
	}

	hits := make([]Hit, len(listResp.Items))
	for i, item := range listResp.Items {
		h := Hit{
			ID:        fmt.Sprintf("%s:%d#0", item.Kind, item.Number),
			Repo:      item.Repo,
			Source:    item.Kind,
			Rank:      i + 1,
			Score:     float64(item.UpdatedAtUnix),
			ScoreKind: "updated_at",
			Title:     item.Title,
			Number:    item.Number,
			State:     item.State,
			Author:    item.Author,
			IsBot:     item.IsBot,
			Labels:    item.Labels,
			URL:       item.URL,
			UpdatedAt: item.UpdatedAt,
		}
		if item.BodyPreview != "" {
			switch df.mode {
			case ResponseModePassage:
				h.Passage = truncateBodyPreview(item.BodyPreview, df.maxPassageRunes)
			case ResponseModeChunk:
				h.Snippet = item.BodyPreview
				h.Body = item.BodyPreview
			case ResponseModeLocations:
				h.MatchExcerpt = item.BodyPreview
			default:
				h.Snippet = item.BodyPreview
			}
		}
		hits[i] = h
	}

	resp := Response{
		Query:     opts.Query,
		Mode:      "indexed_list",
		ElapsedMs: listResp.ElapsedMs,
		Snapshot:  e.currentSnapshot(),
		Stats:     buildResultStats(hits, listResp.TotalMatching, 0, 0, listResp.Truncated, false),
		Hits:      hits,
		Notes:     listResp.Notes,
	}
	projectResponseForMode(&resp, df)
	return resp, nil
}

func intersectByteIDSets(a, b [][]byte) [][]byte {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	small, large := a, b
	if len(b) < len(a) {
		small, large = b, a
	}
	set := make(map[string]struct{}, len(small))
	for _, id := range small {
		set[string(id)] = struct{}{}
	}
	out := make([][]byte, 0, min(len(small), len(large)))
	seen := make(map[string]struct{}, len(small))
	for _, id := range large {
		k := string(id)
		if _, ok := set[k]; !ok {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, id)
	}
	return out
}

func dedupeGHItemChunkIDs(ids [][]byte) [][]byte {
	if len(ids) <= 1 {
		return ids
	}
	type bestChunk struct {
		id  []byte
		ord int
	}
	byParent := make(map[string]bestChunk, len(ids))
	order := make([]string, 0, len(ids))
	var nonChunk [][]byte
	var seenNonChunk map[string]struct{}

	for _, id := range ids {
		idStr := string(id)
		parent, ord, ok := chunking.ParseChildID(idStr)
		if !ok {
			if seenNonChunk == nil {
				seenNonChunk = make(map[string]struct{})
			}
			if _, dup := seenNonChunk[idStr]; dup {
				continue
			}
			seenNonChunk[idStr] = struct{}{}
			nonChunk = append(nonChunk, id)
			continue
		}
		if cur, exists := byParent[parent]; exists {
			if ord < cur.ord || (ord == cur.ord && bytes.Compare(id, cur.id) < 0) {
				byParent[parent] = bestChunk{id: id, ord: ord}
			}
		} else {
			byParent[parent] = bestChunk{id: id, ord: ord}
			order = append(order, parent)
		}
	}

	out := make([][]byte, 0, len(order)+len(nonChunk))
	for _, p := range order {
		out = append(out, byParent[p].id)
	}
	out = append(out, nonChunk...)
	return out
}

func scanAllCollectionDocIDs(ctx context.Context, col *collections.Collection) ([][]byte, error) {
	var out [][]byte
	var afterID []byte
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var lastID []byte
		more, err := col.ScanDocumentsAfterFunc(afterID, unfilteredScanBatchSize, func(rec collections.DocumentRecord) (bool, error) {
			lastID = append(lastID[:0], rec.ID...)
			out = append(out, bytes.Clone(rec.ID))
			return true, nil
		})
		if err != nil {
			return nil, err
		}
		if !more || len(lastID) == 0 {
			break
		}
		afterID = append(afterID[:0], lastID...)
	}
	return out, nil
}

func ghLabelsContainLower(labels []string, wantLower string) bool {
	for _, l := range labels {
		if strings.ToLower(strings.TrimSpace(l)) == wantLower {
			return true
		}
	}
	return false
}

func truncateBodyPreview(body string, maxRunes int) string {
	s := strings.TrimSpace(body)
	if s == "" || maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		runes := []rune(s)
		return string(runes[:1])
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
