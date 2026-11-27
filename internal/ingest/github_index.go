package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/snissn/gomap/TreeDB/collections/chunking"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func chunkParentPrefix(chunkID []byte) string {
	s := string(chunkID)
	if idx := strings.LastIndexByte(s, '#'); idx > 0 {
		return s[:idx]
	}
	return s
}

// IndexGitHubItems replaces (upsert via atomic chunk deletion + batch insert)
// the given GitHub issues, PRs, and their comments/reviews into TreeDB.
// Any previously indexed comments for an updated thread that were deleted or
// emptied are reconciled and removed before inserting the surviving comments.
func IndexGitHubItems(ctx context.Context, st *store.Store, items []GitHubItem) (int, int, error) {
	if len(items) == 0 {
		return 0, 0, nil
	}
	cfg := st.Config()
	chunkCfg := chunking.Config{
		Strategy:   chunking.StrategyRecursive,
		SizeUnit:   chunking.SizeUnitRunes,
		Size:       3500,
		Overlap:    250,
		Separators: []string{"\n## ", "\n\n", "\n", ". ", " ", ""},
	}

	dedupItems := make([]GitHubItem, 0, len(items))
	itemIdx := make(map[string]int, len(items))
	for _, it := range items {
		if it.Number <= 0 {
			continue
		}
		key := fmt.Sprintf("%s:%d", it.Kind, it.Number)
		if idx, exists := itemIdx[key]; exists {
			dedupItems[idx] = it
		} else {
			itemIdx[key] = len(dedupItems)
			dedupItems = append(dedupItems, it)
		}
	}

	var itemParentsToReplace [][]byte
	itemParentsSeen := make(map[string]struct{})
	var itemChunks []pendingChunk

	var commentParentsToReplace [][]byte
	commentParentsSeen := make(map[string]struct{})
	var commentChunks []pendingChunk

	itemChunksWritten := 0
	commentChunksWritten := 0

	addCommentReplace := func(parentID string) {
		if parentID == "" {
			return
		}
		if _, dup := commentParentsSeen[parentID]; dup {
			return
		}
		commentParentsSeen[parentID] = struct{}{}
		commentParentsToReplace = append(commentParentsToReplace, []byte(parentID))
	}

	flushItems := func() error {
		var ids, docs [][]byte
		if len(itemChunks) > 0 {
			if st.HasEmbedder() {
				texts := make([][]byte, len(itemChunks))
				for i := range itemChunks {
					texts[i] = itemChunks[i].bodyText
				}
				vecs, err := st.EmbedTexts(ctx, texts)
				if err != nil {
					return fmt.Errorf("embed gh_items: %w", err)
				}
				if len(vecs) != len(itemChunks) {
					return fmt.Errorf("embed gh_items: got %d vectors for %d chunks", len(vecs), len(itemChunks))
				}
				for i := range itemChunks {
					itemChunks[i].doc["embedding"] = vecs[i]
				}
			}
			ids = make([][]byte, len(itemChunks))
			docs = make([][]byte, len(itemChunks))
			for i := range itemChunks {
				ids[i] = itemChunks[i].id
				raw, err := json.Marshal(itemChunks[i].doc)
				if err != nil {
					return err
				}
				docs[i] = raw
			}
		}
		if len(itemParentsToReplace) > 0 {
			if _, err := st.GHItems.DeleteChunkedDocuments(itemParentsToReplace); err != nil {
				return fmt.Errorf("delete stale gh_items chunks: %w", err)
			}
		}
		if len(ids) > 0 {
			if _, err := st.GHItems.InsertBatch(ids, docs); err != nil {
				return fmt.Errorf("insert gh_items batch: %w", err)
			}
			itemChunksWritten += len(ids)
		}
		itemParentsToReplace = itemParentsToReplace[:0]
		clear(itemParentsSeen)
		itemChunks = itemChunks[:0]
		return nil
	}

	flushComments := func() error {
		var ids, docs [][]byte
		if len(commentChunks) > 0 {
			if st.HasEmbedder() {
				texts := make([][]byte, len(commentChunks))
				for i := range commentChunks {
					texts[i] = commentChunks[i].bodyText
				}
				vecs, err := st.EmbedTexts(ctx, texts)
				if err != nil {
					return fmt.Errorf("embed gh_comments: %w", err)
				}
				if len(vecs) != len(commentChunks) {
					return fmt.Errorf("embed gh_comments: got %d vectors for %d chunks", len(vecs), len(commentChunks))
				}
				for i := range commentChunks {
					commentChunks[i].doc["embedding"] = vecs[i]
				}
			}
			ids = make([][]byte, len(commentChunks))
			docs = make([][]byte, len(commentChunks))
			for i := range commentChunks {
				ids[i] = commentChunks[i].id
				raw, err := json.Marshal(commentChunks[i].doc)
				if err != nil {
					return err
				}
				docs[i] = raw
			}
		}
		if len(commentParentsToReplace) > 0 {
			if _, err := st.GHComments.DeleteChunkedDocuments(commentParentsToReplace); err != nil {
				return fmt.Errorf("delete stale gh_comments chunks: %w", err)
			}
		}
		if len(ids) > 0 {
			if _, err := st.GHComments.InsertBatch(ids, docs); err != nil {
				return fmt.Errorf("insert gh_comments batch: %w", err)
			}
			commentChunksWritten += len(ids)
		}
		commentParentsToReplace = commentParentsToReplace[:0]
		clear(commentParentsSeen)
		commentChunks = commentChunks[:0]
		return nil
	}

	for _, it := range dedupItems {
		if err := ctx.Err(); err != nil {
			return itemChunksWritten, commentChunksWritten, err
		}
		parentID := fmt.Sprintf("%s:%d", it.Kind, it.Number)
		if _, dup := itemParentsSeen[parentID]; !dup {
			itemParentsSeen[parentID] = struct{}{}
			itemParentsToReplace = append(itemParentsToReplace, []byte(parentID))
		}

		titleSanitized := sanitizeUTF8(it.Title)
		body := sanitizeUTF8(it.Body)
		if strings.TrimSpace(body) == "" {
			body = titleSanitized
		}
		chunks, err := chunking.SplitChunks(parentID, body, chunkCfg)
		if err != nil || len(chunks) == 0 {
			chunks = []chunking.Chunk{{ID: parentID + "#0", ParentID: parentID, Ordinal: 0, Kind: chunking.KindChunk, Text: body, StartOffset: 0, EndOffset: utf8.RuneCountInString(body)}}
		}
		snapSHA := gitHubItemSnapshotSHA256(it)
		wantEmbedFP := cfg.Embedding.Fingerprint()
		wantBotFP := cfg.BotConfigFingerprint()
		labels := make([]string, 0, len(it.Labels))
		for _, l := range it.Labels {
			if trimmed := strings.ToLower(strings.TrimSpace(l)); trimmed != "" {
				labels = append(labels, trimmed)
			}
		}
		filesStr := sanitizeUTF8(strings.Join(it.FilesChanged, "\n"))
		labelsStr := sanitizeUTF8(strings.Join(labels, " "))
		authorLower := strings.ToLower(strings.TrimSpace(it.Author))
		isBot := it.AuthorIsBot || cfg.IsBotLogin(it.Author)
		var mergedUnix int64
		if it.MergedAt != nil {
			mergedUnix = it.MergedAt.UTC().Unix()
		}

		for _, ch := range chunks {
			doc := map[string]any{
				"kind":                    it.Kind,
				"number":                  it.Number,
				"title":                   titleSanitized,
				"labels_text":             labelsStr,
				"files_changed":           filesStr,
				"body":                    ch.Text,
				chunking.MetaFieldParent:  ch.ParentID,
				chunking.MetaFieldOrdinal: ch.Ordinal,
				chunking.MetaFieldKind:    chunking.KindChunk,
				"meta": map[string]any{
					"kind":                   it.Kind,
					"number":                 int64(it.Number),
					"state":                  strings.ToLower(strings.TrimSpace(it.State)),
					"author":                 authorLower,
					"is_bot":                 isBot,
					"url":                    it.URL,
					"labels":                 labels,
					"files_changed":          it.FilesChanged,
					"comment_count":          len(it.Comments),
					"chunk_count":            len(chunks),
					"start_rune":             ch.StartOffset,
					"end_rune":               ch.EndOffset,
					"created_at":             it.CreatedAt.UTC().Unix(),
					"updated_at":             it.UpdatedAt.UTC().Unix(),
					"merged_at":              mergedUnix,
					"snapshot_sha256":        snapSHA,
					"embed_fingerprint":      wantEmbedFP,
					"bot_config_fingerprint": wantBotFP,
				},
			}
			itemChunks = append(itemChunks, pendingChunk{
				id:       []byte(ch.ID),
				doc:      doc,
				bodyText: []byte(titleSanitized + "\n" + ch.Text),
			})
		}

		if existingChunkIDs, err := st.GHComments.FindByIndexValue("parent_number", int64(it.Number)); err == nil {
			for _, cid := range existingChunkIDs {
				addCommentReplace(chunkParentPrefix(cid))
			}
		}

		dedupComments := make([]GitHubComment, 0, len(it.Comments))
		cmIdx := make(map[string]int, len(it.Comments))
		for _, cm := range it.Comments {
			if strings.TrimSpace(cm.ID) == "" {
				continue
			}
			if idx, exists := cmIdx[cm.ID]; exists {
				dedupComments[idx] = cm
			} else {
				cmIdx[cm.ID] = len(dedupComments)
				dedupComments = append(dedupComments, cm)
			}
		}

		for _, cm := range dedupComments {
			cmParentID := fmt.Sprintf("comment:%s:%d:%s", it.Kind, it.Number, store.EncodeParentID(cm.ID))
			addCommentReplace(cmParentID)
			cmBody := sanitizeUTF8(cm.Body)
			if strings.TrimSpace(cmBody) == "" {
				continue
			}
			cmChunks, err := chunking.SplitChunks(cmParentID, cmBody, chunkCfg)
			if err != nil || len(cmChunks) == 0 {
				cmChunks = []chunking.Chunk{{ID: cmParentID + "#0", ParentID: cmParentID, Ordinal: 0, Kind: chunking.KindChunk, Text: cmBody, StartOffset: 0, EndOffset: utf8.RuneCountInString(cmBody)}}
			}
			cmAuthorLower := strings.ToLower(strings.TrimSpace(cm.Author))
			cmIsBot := cm.AuthorIsBot || cfg.IsBotLogin(cm.Author)
			reviewPathSanitized := sanitizeUTF8(cm.ReviewPath)
			for _, ch := range cmChunks {
				doc := map[string]any{
					"parent_kind":             it.Kind,
					"parent_number":           it.Number,
					"parent_title":            titleSanitized,
					"comment_kind":            cm.CommentKind,
					"review_path":             reviewPathSanitized,
					"body":                    ch.Text,
					chunking.MetaFieldParent:  ch.ParentID,
					chunking.MetaFieldOrdinal: ch.Ordinal,
					chunking.MetaFieldKind:    chunking.KindChunk,
					"meta": map[string]any{
						"parent_kind":   it.Kind,
						"parent_number": int64(it.Number),
						"parent_url":    it.URL,
						"comment_id":    cm.ID,
						"comment_kind":  cm.CommentKind,
						"author":        cmAuthorLower,
						"is_bot":        cmIsBot,
						"state":         strings.ToLower(strings.TrimSpace(cm.State)),
						"review_path":   cm.ReviewPath,
						"review_line":   cm.ReviewLine,
						"url":           cm.URL,
						"chunk_count":   len(cmChunks),
						"start_rune":    ch.StartOffset,
						"end_rune":      ch.EndOffset,
						"created_at":    cm.CreatedAt.UTC().Unix(),
						"updated_at":    cm.UpdatedAt.UTC().Unix(),
					},
				}
				commentChunks = append(commentChunks, pendingChunk{
					id:       []byte(ch.ID),
					doc:      doc,
					bodyText: []byte(titleSanitized + "\n" + ch.Text),
				})
			}
		}

		if len(itemChunks) >= 256 || len(commentChunks) >= 512 {
			// Always persist comments BEFORE items so item snapshot_sha256 /
			// embed_fingerprint markers are never published unless all comments
			// for those discussions have been indexed successfully.
			if err := flushComments(); err != nil {
				return itemChunksWritten, commentChunksWritten, err
			}
			if err := flushItems(); err != nil {
				return itemChunksWritten, commentChunksWritten, err
			}
		}
	}
	if err := flushComments(); err != nil {
		return itemChunksWritten, commentChunksWritten, err
	}
	if err := flushItems(); err != nil {
		return itemChunksWritten, commentChunksWritten, err
	}
	return itemChunksWritten, commentChunksWritten, nil
}

// SyncGitHub performs an initial full fetch or incremental updatedAt sync of all
// issues, PRs, reviews, and comments for cfg.GitHubRepo into st.
func SyncGitHub(ctx context.Context, st *store.Store, client *GitHubClient, fromCacheOnly bool) (GitHubSyncStats, error) {
	cfg := st.Config()
	if cfg.DisableGitHub || strings.TrimSpace(cfg.GitHubRepo) == "" {
		return GitHubSyncStats{}, nil
	}
	prev, hasPrev, _ := st.GetSyncState("github")
	if hasPrev && strings.TrimSpace(prev.GitHubRepo) != "" &&
		!strings.EqualFold(strings.TrimSpace(prev.GitHubRepo), strings.TrimSpace(cfg.GitHubRepo)) {
		return GitHubSyncStats{}, fmt.Errorf("github repo mismatch: data dir %q was indexed for %q, requested %q (use a separate --data-dir or reset the data dir to switch repositories)",
			cfg.DataDir, prev.GitHubRepo, cfg.GitHubRepo)
	}
	wantBotFP := cfg.BotConfigFingerprint()
	hasIndexedGH := hasPrev && (prev.IssuesCount > 0 || prev.PRsCount > 0 || prev.CommentsCount > 0)
	embedChanged := st.HasEmbedder() && hasIndexedGH && !prev.MatchesEmbedding(cfg.Embedding)
	botConfigChanged := hasIndexedGH && prev.BotConfigFingerprint != wantBotFP
	fullReindexNeeded := embedChanged || botConfigChanged

	if fromCacheOnly {
		items, err := LoadGitHubCache(cfg.GitHubCacheDir())
		if err != nil {
			return GitHubSyncStats{}, fmt.Errorf("load github cache: %w", err)
		}
		var stats GitHubSyncStats
		stats.FromCacheOnly = true
		if len(items) == 0 {
			if st.HasEmbedder() {
				if err := st.RebuildVectorIndexesContext(ctx, st.GHItems, st.GHComments); err != nil {
					return stats, err
				}
			}
			return stats, nil
		}
		var latestIssue, latestPR time.Time
		for _, it := range items {
			if it.Kind == "pr" {
				stats.PRsFetched++
				if it.UpdatedAt.After(latestPR) {
					latestPR = it.UpdatedAt
				}
			} else {
				stats.IssuesFetched++
				if it.UpdatedAt.After(latestIssue) {
					latestIssue = it.UpdatedAt
				}
			}
			stats.CommentsFetched += len(it.Comments)
		}
		if _, _, err := IndexGitHubItems(ctx, st, items); err != nil {
			return stats, err
		}
		if st.HasEmbedder() {
			if err := st.RebuildVectorIndexesContext(ctx, st.GHItems, st.GHComments); err != nil {
				return stats, err
			}
		}
		if err := st.PutSyncState("github", store.SyncStateRecord{
			GitHubRepo:           cfg.GitHubRepo,
			IssuesCount:          stats.IssuesFetched,
			PRsCount:             stats.PRsFetched,
			CommentsCount:        stats.CommentsFetched,
			LastIssueAt:          latestIssue,
			LastPRAt:             latestPR,
			SyncedAt:             time.Now().UTC(),
			EmbedProvider:        cfg.Embedding.Provider,
			EmbedModel:           cfg.Embedding.Model,
			EmbedDims:            cfg.Embedding.Dimensions,
			EmbedFingerprint:     cfg.Embedding.Fingerprint(),
			BotConfigFingerprint: wantBotFP,
		}); err != nil {
			return stats, fmt.Errorf("save github sync state: %w", err)
		}
		return stats, nil
	}

	if client == nil {
		var err error
		client, err = NewGitHubClient("")
		if err != nil {
			return GitHubSyncStats{}, err
		}
	}

	sinceIssue := prev.LastIssueAt
	sincePR := prev.LastPRAt
	if fullReindexNeeded {
		cached, cacheErr := LoadGitHubCache(cfg.GitHubCacheDir())
		if cacheErr == nil && len(cached) > 0 {
			if _, _, err := IndexGitHubItems(ctx, st, cached); err != nil {
				return GitHubSyncStats{}, fmt.Errorf("re-index cached github items: %w", err)
			}
		} else {
			sinceIssue = time.Time{}
			sincePR = time.Time{}
		}
	}

	wantEmbedFP := cfg.Embedding.Fingerprint()
	seenIssues := make(map[int]struct{})
	seenPRs := make(map[int]struct{})
	totalFetchedComments := 0
	appliedIssues := 0
	appliedPRs := 0
	appliedComments := 0
	newIssues := 0
	newPRs := 0

	stats, err := client.FetchUpdatedSince(ctx, cfg.GitHubRepo, sinceIssue, sincePR, func(batch []GitHubItem) error {
		toCache := make([]GitHubItem, 0, len(batch))
		toIndex := make([]GitHubItem, 0, len(batch))
		for _, it := range batch {
			if it.Kind == "pr" {
				seenPRs[it.Number] = struct{}{}
			} else {
				seenIssues[it.Number] = struct{}{}
			}
			totalFetchedComments += len(it.Comments)

			snapSHA := gitHubItemSnapshotSHA256(it)
			oldSnap, oldEmbedFP, oldBotFP, exists := lookupGHItemSnapshot(st, it.Kind, it.Number)
			snapChanged := !exists || oldSnap == "" || oldSnap != snapSHA
			embedNeedsUpdate := st.HasEmbedder() && (oldEmbedFP == "" || oldEmbedFP != wantEmbedFP)
			botNeedsUpdate := oldBotFP != wantBotFP
			if !snapChanged && !embedNeedsUpdate && !botNeedsUpdate {
				continue
			}
			if snapChanged {
				toCache = append(toCache, it)
			}
			toIndex = append(toIndex, it)
			if it.Kind == "pr" {
				appliedPRs++
				if !exists {
					newPRs++
				}
			} else {
				appliedIssues++
				if !exists {
					newIssues++
				}
			}
			appliedComments += len(it.Comments)
		}
		// Persist cache BEFORE indexing so TreeDB snapshot_sha256 markers are
		// published only after cache persistence and comment indexing have both
		// succeeded; if either cache write or later indexing fails, retries repair
		// the unfinished work without losing cache entries.
		if len(toCache) > 0 {
			if err := AppendGitHubCache(cfg.GitHubCacheDir(), toCache); err != nil {
				return fmt.Errorf("append github cache: %w", err)
			}
		}
		if len(toIndex) > 0 {
			if _, _, err := IndexGitHubItems(ctx, st, toIndex); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return stats, err
	}

	stats.IssuesFetched = appliedIssues
	stats.PRsFetched = appliedPRs
	stats.CommentsFetched = appliedComments

	latestIssue := prev.LastIssueAt
	if stats.LatestIssueAt.After(latestIssue) {
		latestIssue = stats.LatestIssueAt
	}
	latestPR := prev.LastPRAt
	if stats.LatestPRAt.After(latestPR) {
		latestPR = stats.LatestPRAt
	}
	if st.HasEmbedder() {
		if err := st.RebuildVectorIndexesContext(ctx, st.GHItems, st.GHComments); err != nil {
			return stats, err
		}
	}
	rec := store.SyncStateRecord{
		GitHubRepo:           cfg.GitHubRepo,
		IssuesCount:          prev.IssuesCount + newIssues,
		PRsCount:             prev.PRsCount + newPRs,
		CommentsCount:        prev.CommentsCount,
		LastIssueAt:          latestIssue,
		LastPRAt:             latestPR,
		SyncedAt:             time.Now().UTC(),
		EmbedProvider:        cfg.Embedding.Provider,
		EmbedModel:           cfg.Embedding.Model,
		EmbedDims:            cfg.Embedding.Dimensions,
		EmbedFingerprint:     cfg.Embedding.Fingerprint(),
		BotConfigFingerprint: wantBotFP,
	}
	if sinceIssue.IsZero() && sincePR.IsZero() {
		rec.IssuesCount = len(seenIssues)
		rec.PRsCount = len(seenPRs)
		rec.CommentsCount = totalFetchedComments
	}
	if err := st.PutSyncState("github", rec); err != nil {
		return stats, fmt.Errorf("save github sync state: %w", err)
	}
	return stats, nil
}

func sanitizeUTF8(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, " ")
	}
	return config.SanitizeIndexText(s)
}

func gitHubItemSnapshotSHA256(it GitHubItem) string {
	canon := it
	canon.CreatedAt = it.CreatedAt.UTC()
	canon.UpdatedAt = it.UpdatedAt.UTC()
	if it.MergedAt != nil {
		m := it.MergedAt.UTC()
		canon.MergedAt = &m
	}
	if len(it.Labels) > 0 {
		labels := append([]string(nil), it.Labels...)
		sort.Strings(labels)
		canon.Labels = labels
	}
	if len(it.FilesChanged) > 0 {
		files := append([]string(nil), it.FilesChanged...)
		sort.Strings(files)
		canon.FilesChanged = files
	}
	if len(it.Comments) > 0 {
		cms := make([]GitHubComment, len(it.Comments))
		for i, cm := range it.Comments {
			cm.CreatedAt = cm.CreatedAt.UTC()
			cm.UpdatedAt = cm.UpdatedAt.UTC()
			cms[i] = cm
		}
		sort.Slice(cms, func(i, j int) bool {
			if cms[i].ID != cms[j].ID {
				return cms[i].ID < cms[j].ID
			}
			if cms[i].CommentKind != cms[j].CommentKind {
				return cms[i].CommentKind < cms[j].CommentKind
			}
			return cms[i].CreatedAt.Before(cms[j].CreatedAt)
		})
		canon.Comments = cms
	}
	raw, _ := json.Marshal(canon)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func lookupGHItemSnapshot(st *store.Store, kind string, number int) (snapSHA, embedFP, botFP string, exists bool) {
	key := []byte(fmt.Sprintf("%s:%d#0", kind, number))
	raw, err := st.GHItems.Get(key)
	if err != nil || len(raw) == 0 {
		return "", "", "", false
	}
	var probe struct {
		Meta struct {
			SnapshotSHA256       string `json:"snapshot_sha256"`
			EmbedFingerprint     string `json:"embed_fingerprint"`
			BotConfigFingerprint string `json:"bot_config_fingerprint"`
		} `json:"meta"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return "", "", "", true
	}
	return probe.Meta.SnapshotSHA256, probe.Meta.EmbedFingerprint, probe.Meta.BotConfigFingerprint, true
}
