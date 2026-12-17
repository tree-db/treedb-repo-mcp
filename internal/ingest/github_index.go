package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/buger/jsonparser"
	"treedb.dev/collections/chunking"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func chunkParentPrefix(chunkID []byte) string {
	s := string(chunkID)
	if idx := strings.LastIndexByte(s, '#'); idx > 0 {
		return s[:idx]
	}
	return s
}

type ghRawBatch struct {
	commentParentsToReplace [][]byte
	commentChunks           []pendingChunk
	itemParentsToReplace    [][]byte
	itemChunks              []pendingChunk
}

type ghPreparedBatch struct {
	commentParentsToReplace [][]byte
	commentIDs              [][]byte
	commentDocs             [][]byte
	commentVecs             [][]float32
	itemParentsToReplace    [][]byte
	itemIDs                 [][]byte
	itemDocs                [][]byte
	itemVecs                [][]float32
	oversizedEmbedTexts     int
	err                     error
}

func prepareGHChunkSlice(ctx context.Context, st *store.Store, label string, chunks []pendingChunk, useEmbeddings bool) (ids, docs [][]byte, vecs [][]float32, oversized int, err error) {
	if len(chunks) == 0 {
		return nil, nil, nil, 0, nil
	}
	if useEmbeddings {
		texts := make([][]byte, len(chunks))
		for i := range chunks {
			texts[i] = chunks[i].bodyText
		}
		oversized = st.CountOversizedEmbedTexts(texts)
		vecs, err = st.EmbedTexts(ctx, texts)
		if err != nil {
			return nil, nil, nil, oversized, fmt.Errorf("embed %s: %w", label, err)
		}
		if len(vecs) != len(chunks) {
			return nil, nil, nil, oversized, fmt.Errorf("embed %s: got %d vectors for %d chunks", label, len(vecs), len(chunks))
		}
	}
	ids = make([][]byte, len(chunks))
	docs = make([][]byte, len(chunks))
	for i := range chunks {
		ids[i] = chunks[i].id
		raw, mErr := jsoncodec.Marshal(chunks[i].doc)
		if mErr != nil {
			return nil, nil, nil, oversized, mErr
		}
		docs[i] = raw
	}
	return ids, docs, vecs, oversized, nil
}

func prepareGHBatch(ctx context.Context, st *store.Store, raw ghRawBatch, useEmbeddings bool) ghPreparedBatch {
	prep := ghPreparedBatch{
		commentParentsToReplace: raw.commentParentsToReplace,
		itemParentsToReplace:    raw.itemParentsToReplace,
	}
	var err error
	var cmOversized, itemOversized int
	prep.commentIDs, prep.commentDocs, prep.commentVecs, cmOversized, err = prepareGHChunkSlice(ctx, st, "gh_comments", raw.commentChunks, useEmbeddings)
	prep.oversizedEmbedTexts += cmOversized
	if err != nil {
		prep.err = err
		return prep
	}
	prep.itemIDs, prep.itemDocs, prep.itemVecs, itemOversized, err = prepareGHChunkSlice(ctx, st, "gh_items", raw.itemChunks, useEmbeddings)
	prep.oversizedEmbedTexts += itemOversized
	if err != nil {
		prep.err = err
		return prep
	}
	return prep
}

func applyPreparedGHBatch(ctx context.Context, st *store.Store, prep ghPreparedBatch) (itemWritten, commentWritten int, err error) {
	if prep.err != nil {
		return 0, 0, prep.err
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	// Always persist comments BEFORE items so item snapshot_sha256 /
	// embed_fingerprint markers are never published unless all comments
	// for those discussions have been indexed successfully.
	if len(prep.commentParentsToReplace) > 0 {
		if _, err := doccodec.DeleteChunkedDocuments(st.GHComments, prep.commentParentsToReplace); err != nil {
			return 0, 0, fmt.Errorf("delete stale gh_comments chunks: %w", err)
		}
	}
	if len(prep.commentIDs) > 0 {
		if err := st.InsertBatchWithVectors(st.GHComments, prep.commentIDs, prep.commentDocs, prep.commentVecs); err != nil {
			return 0, 0, fmt.Errorf("insert gh_comments batch: %w", err)
		}
		commentWritten = len(prep.commentIDs)
	}
	if err := ctx.Err(); err != nil {
		return 0, commentWritten, err
	}
	if len(prep.itemParentsToReplace) > 0 {
		if _, err := doccodec.DeleteChunkedDocuments(st.GHItems, prep.itemParentsToReplace); err != nil {
			return 0, commentWritten, fmt.Errorf("delete stale gh_items chunks: %w", err)
		}
	}
	if len(prep.itemIDs) > 0 {
		if err := st.InsertBatchWithVectors(st.GHItems, prep.itemIDs, prep.itemDocs, prep.itemVecs); err != nil {
			return 0, commentWritten, fmt.Errorf("insert gh_items batch: %w", err)
		}
		itemWritten = len(prep.itemIDs)
	}
	return itemWritten, commentWritten, nil
}

// GitHubSyncOptions configures GitHub issue/PR/comment ingestion behavior.
type GitHubSyncOptions struct {
	SkipEmbeddings bool
	ProgressFn     func(done, total int)
}

// IndexGitHubItems replaces (upsert via atomic chunk deletion + batch insert)
// the given GitHub issues, PRs, and their comments/reviews into TreeDB.
// Any previously indexed comments for an updated thread that were deleted or
// emptied are reconciled and removed before inserting the surviving comments.
func IndexGitHubItems(ctx context.Context, st *store.Store, items []GitHubItem) (int, int, error) {
	iw, cw, _, err := indexGitHubItemsDetailed(ctx, st, items, st.HasEmbedder())
	return iw, cw, err
}

func indexGitHubItemsDetailed(ctx context.Context, st *store.Store, items []GitHubItem, useEmbeddings bool) (int, int, int, error) {
	if len(items) == 0 {
		return 0, 0, 0, nil
	}
	cfg := st.Config()
	chunkCfg := chunkConfigForLang(cfg, "markdown")
	wantChunkFP := cfg.ChunkConfigFingerprint()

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

	pipeCtx, pipeCancel := context.WithCancel(ctx)
	rawCh := make(chan ghRawBatch, 2)
	preparedCh := make(chan ghPreparedBatch, 2)
	var closeRawOnce sync.Once
	closeRaw := func() {
		closeRawOnce.Do(func() {
			close(rawCh)
		})
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(preparedCh)
		for {
			select {
			case <-pipeCtx.Done():
				return
			case raw, ok := <-rawCh:
				if !ok {
					return
				}
				prep := prepareGHBatch(pipeCtx, st, raw, useEmbeddings)
				if prep.err != nil {
					select {
					case preparedCh <- prep:
					case <-pipeCtx.Done():
					}
					return
				}
				select {
				case preparedCh <- prep:
				case <-pipeCtx.Done():
					return
				}
			}
		}
	}()

	defer func() {
		pipeCancel()
		closeRaw()
		wg.Wait()
	}()

	var itemParentsToReplace [][]byte
	itemParentsSeen := make(map[string]struct{})
	var itemChunks []pendingChunk

	var commentParentsToReplace [][]byte
	commentParentsSeen := make(map[string]struct{})
	var commentChunks []pendingChunk

	itemChunksWritten := 0
	commentChunksWritten := 0
	submittedBatches := 0
	appliedBatches := 0
	oversizedEmbedTexts := 0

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

	applyPrep := func(prep ghPreparedBatch) error {
		iw, cw, err := applyPreparedGHBatch(ctx, st, prep)
		itemChunksWritten += iw
		commentChunksWritten += cw
		oversizedEmbedTexts += prep.oversizedEmbedTexts
		if err != nil {
			return err
		}
		appliedBatches++
		return nil
	}

	submitBatch := func() error {
		if len(commentChunks) == 0 && len(commentParentsToReplace) == 0 &&
			len(itemChunks) == 0 && len(itemParentsToReplace) == 0 {
			return nil
		}
		// Transfer freshly owned slices to the worker; never [:0]-reuse shared backing arrays.
		raw := ghRawBatch{
			commentParentsToReplace: commentParentsToReplace,
			commentChunks:           commentChunks,
			itemParentsToReplace:    itemParentsToReplace,
			itemChunks:              itemChunks,
		}
		commentParentsToReplace = nil
		commentParentsSeen = make(map[string]struct{})
		commentChunks = nil
		itemParentsToReplace = nil
		itemParentsSeen = make(map[string]struct{})
		itemChunks = nil

		for {
			select {
			case prep, ok := <-preparedCh:
				if !ok {
					if err := ctx.Err(); err != nil {
						return err
					}
					return errors.New("github ingest worker terminated unexpectedly")
				}
				if err := applyPrep(prep); err != nil {
					return err
				}
				continue
			default:
			}
			select {
			case prep, ok := <-preparedCh:
				if !ok {
					if err := ctx.Err(); err != nil {
						return err
					}
					return errors.New("github ingest worker terminated unexpectedly")
				}
				if err := applyPrep(prep); err != nil {
					return err
				}
			case rawCh <- raw:
				submittedBatches++
				return nil
			case <-pipeCtx.Done():
				return pipeCtx.Err()
			}
		}
	}

	for _, it := range dedupItems {
		if err := ctx.Err(); err != nil {
			return itemChunksWritten, commentChunksWritten, oversizedEmbedTexts, err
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
		chunks, err := splitFormattedChunks(parentID, body, "markdown", chunkCfg)
		if err != nil || len(chunks) == 0 {
			chunks = []chunking.Chunk{{ID: parentID + "#0", ParentID: parentID, Ordinal: 0, Kind: chunking.KindChunk, Text: body, StartOffset: 0, EndOffset: utf8.RuneCountInString(body)}}
		}
		snapSHA := gitHubItemSnapshotSHA256(it)
		wantEmbedFP := ""
		if useEmbeddings {
			wantEmbedFP = cfg.Embedding.Fingerprint()
		}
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

		headSHA := strings.TrimSpace(it.HeadSHA)
		baseSHA := strings.TrimSpace(it.BaseSHA)
		headRefName := strings.TrimSpace(it.HeadRefName)
		baseRefName := strings.TrimSpace(it.BaseRefName)

		for _, ch := range chunks {
			meta := map[string]any{
				"kind":                     it.Kind,
				"number":                   int64(it.Number),
				"state":                    strings.ToLower(strings.TrimSpace(it.State)),
				"author":                   authorLower,
				"is_bot":                   isBot,
				"url":                      it.URL,
				"labels":                   labels,
				"files_changed":            it.FilesChanged,
				"comment_count":            len(it.Comments),
				"chunk_count":              len(chunks),
				"start_rune":               ch.StartOffset,
				"end_rune":                 ch.EndOffset,
				"created_at":               it.CreatedAt.UTC().Unix(),
				"updated_at":               it.UpdatedAt.UTC().Unix(),
				"merged_at":                mergedUnix,
				"snapshot_sha256":          snapSHA,
				"embed_fingerprint":        wantEmbedFP,
				"bot_config_fingerprint":   wantBotFP,
				"chunk_config_fingerprint": wantChunkFP,
			}
			if it.IsDraft {
				meta["is_draft"] = true
			}
			if headSHA != "" {
				meta["head_sha"] = headSHA
			}
			if baseSHA != "" {
				meta["base_sha"] = baseSHA
			}
			if headRefName != "" {
				meta["head_ref_name"] = headRefName
			}
			if baseRefName != "" {
				meta["base_ref_name"] = baseRefName
			}
			doc := map[string]any{
				"id":                      ch.ID,
				"kind":                    it.Kind,
				"number":                  it.Number,
				"title":                   titleSanitized,
				"labels_text":             labelsStr,
				"files_changed":           filesStr,
				"body":                    ch.Text,
				chunking.MetaFieldParent:  ch.ParentID,
				chunking.MetaFieldOrdinal: ch.Ordinal,
				chunking.MetaFieldKind:    chunking.KindChunk,
				"meta":                    meta,
			}
			var itemEmbed []byte
			if useEmbeddings {
				itemEmbed = formatGHItemEmbedText(it.Kind, it.Number, titleSanitized, labelsStr, ch.Text)
			}
			itemChunks = append(itemChunks, pendingChunk{
				id:       []byte(ch.ID),
				doc:      doc,
				bodyText: itemEmbed,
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
			cmChunks, err := splitFormattedChunks(cmParentID, cmBody, "markdown", chunkCfg)
			if err != nil || len(cmChunks) == 0 {
				cmChunks = []chunking.Chunk{{ID: cmParentID + "#0", ParentID: cmParentID, Ordinal: 0, Kind: chunking.KindChunk, Text: cmBody, StartOffset: 0, EndOffset: utf8.RuneCountInString(cmBody)}}
			}
			cmAuthorLower := strings.ToLower(strings.TrimSpace(cm.Author))
			cmIsBot := cm.AuthorIsBot || cfg.IsBotLogin(cm.Author)
			reviewPathSanitized := sanitizeUTF8(cm.ReviewPath)
			for _, ch := range cmChunks {
				doc := map[string]any{
					"id":                      ch.ID,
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
				var cmEmbed []byte
				if useEmbeddings {
					cmEmbed = formatGHCommentEmbedText(titleSanitized, reviewPathSanitized, ch.Text)
				}
				commentChunks = append(commentChunks, pendingChunk{
					id:       []byte(ch.ID),
					doc:      doc,
					bodyText: cmEmbed,
				})
			}
		}

		if len(itemChunks) >= 256 || len(commentChunks) >= 512 {
			if err := submitBatch(); err != nil {
				return itemChunksWritten, commentChunksWritten, oversizedEmbedTexts, err
			}
		}
	}
	if err := submitBatch(); err != nil {
		return itemChunksWritten, commentChunksWritten, oversizedEmbedTexts, err
	}
	closeRaw()
	for prep := range preparedCh {
		if err := applyPrep(prep); err != nil {
			return itemChunksWritten, commentChunksWritten, oversizedEmbedTexts, err
		}
	}
	if err := ctx.Err(); err != nil {
		return itemChunksWritten, commentChunksWritten, oversizedEmbedTexts, err
	}
	if appliedBatches != submittedBatches {
		return itemChunksWritten, commentChunksWritten, oversizedEmbedTexts, fmt.Errorf("github ingest pipeline incomplete: applied %d of %d batches", appliedBatches, submittedBatches)
	}
	return itemChunksWritten, commentChunksWritten, oversizedEmbedTexts, nil
}

// SyncGitHub performs an initial full fetch or incremental updatedAt sync of all
// issues, PRs, reviews, and comments for cfg.GitHubRepo into st.
func SyncGitHub(ctx context.Context, st *store.Store, client *GitHubClient, fromCacheOnly bool) (GitHubSyncStats, error) {
	return SyncGitHubWithOptions(ctx, st, client, fromCacheOnly, GitHubSyncOptions{})
}

// SyncGitHubWithOptions performs a full or incremental GitHub sync with explicit
// embedding/progress controls (used for two-stage lexical-first + GPU backfill).
func SyncGitHubWithOptions(ctx context.Context, st *store.Store, client *GitHubClient, fromCacheOnly bool, opts GitHubSyncOptions) (GitHubSyncStats, error) {
	cfg := st.Config()
	wantRepo := strings.TrimSpace(cfg.GitHubRepo)
	if cfg.DisableGitHub || wantRepo == "" {
		return GitHubSyncStats{}, nil
	}
	useEmbeddings := st.HasEmbedder() && !opts.SkipEmbeddings
	prev, hasPrev, _ := st.GetSyncState("github")
	prevRepo := strings.TrimSpace(prev.GitHubRepo)
	repoMigrated := false
	if hasPrev && prevRepo != "" && !strings.EqualFold(prevRepo, wantRepo) {
		if matchesGitHubRepoAlias(prevRepo, cfg.Aliases) {
			repoMigrated = true
			if client != nil && client.Logf != nil {
				client.Logf("github sync: migrating repo slug %q -> %q via configured alias", prevRepo, wantRepo)
			}
		} else {
			return GitHubSyncStats{}, fmt.Errorf("github repo mismatch: data dir %q was indexed for %q, requested %q (use a separate --data-dir or reset the data dir to switch repositories)",
				cfg.DataDir, prev.GitHubRepo, cfg.GitHubRepo)
		}
	}
	wantBotFP := cfg.BotConfigFingerprint()
	wantEmbedFP := ""
	if useEmbeddings {
		wantEmbedFP = cfg.Embedding.Fingerprint()
	}
	wantChunkFP := cfg.ChunkConfigFingerprint()
	hasIndexedGH := hasPrev && (prev.IssuesCount > 0 || prev.PRsCount > 0 || prev.CommentsCount > 0)
	embedChanged := useEmbeddings && hasIndexedGH && (!prev.MatchesEmbedding(cfg.Embedding) || strings.TrimSpace(prev.EmbedFingerprint) == "")
	botConfigChanged := hasIndexedGH && prev.BotConfigFingerprint != wantBotFP
	chunkConfigChanged := hasIndexedGH && prev.ChunkConfigFingerprint != wantChunkFP
	fullReindexNeeded := embedChanged || botConfigChanged || chunkConfigChanged

	if fromCacheOnly {
		items, err := LoadGitHubCache(cfg.GitHubCacheDir())
		if err != nil {
			return GitHubSyncStats{}, fmt.Errorf("load github cache: %w", err)
		}
		var stats GitHubSyncStats
		stats.FromCacheOnly = true
		if len(items) == 0 {
			if useEmbeddings {
				if err := st.RebuildVectorIndexesContext(ctx, st.GHItems, st.GHComments); err != nil {
					return stats, err
				}
			}
			if repoMigrated {
				ghRec := prev
				ghRec.GitHubRepo = wantRepo
				ghRec.SyncedAt = time.Now().UTC()
				if err := st.PutSyncState("github", ghRec); err != nil {
					return stats, fmt.Errorf("save github sync state: %w", err)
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
		var latestPRFP string
		if !latestPR.IsZero() {
			cutoff := latestPR.Add(-time.Second)
			var fps []string
			for _, it := range items {
				if it.Kind == "pr" && !it.UpdatedAt.IsZero() && !it.UpdatedAt.Before(cutoff) {
					if fp := prItemProbeFingerprint(it); fp != "" {
						fps = append(fps, fp)
					}
				}
			}
			if len(fps) > 0 {
				sort.Strings(fps)
				latestPRFP = strings.Join(fps, "\n")
			}
		}
		_, _, oversized, err := indexGitHubItemsDetailed(ctx, st, items, useEmbeddings)
		stats.OversizedEmbedTexts += oversized
		if err != nil {
			return stats, err
		}
		if stats.OversizedEmbedTexts > 0 && client != nil && client.Logf != nil {
			client.Logf("warning: %d prepared github embedding texts exceeded embedder context window (max_context_tokens=%d); consider lowering --chunk-size", stats.OversizedEmbedTexts, cfg.Embedding.MaxContextTokens)
		}
		if useEmbeddings {
			if err := st.RebuildVectorIndexesContext(ctx, st.GHItems, st.GHComments); err != nil {
				return stats, err
			}
		}
		ghRec := store.SyncStateRecord{
			GitHubRepo:             wantRepo,
			IssuesCount:            stats.IssuesFetched,
			PRsCount:               stats.PRsFetched,
			CommentsCount:          stats.CommentsFetched,
			LastIssueAt:            latestIssue,
			LastPRAt:               latestPR,
			LastPRProbeFingerprint: latestPRFP,
			SyncedAt:               time.Now().UTC(),
			BotConfigFingerprint:   wantBotFP,
			ChunkConfigFingerprint: wantChunkFP,
		}
		if repoMigrated {
			if prev.IssuesCount > ghRec.IssuesCount {
				ghRec.IssuesCount = prev.IssuesCount
			}
			if prev.PRsCount > ghRec.PRsCount {
				ghRec.PRsCount = prev.PRsCount
			}
			if prev.CommentsCount > ghRec.CommentsCount {
				ghRec.CommentsCount = prev.CommentsCount
			}
			if prev.LastIssueAt.After(ghRec.LastIssueAt) {
				ghRec.LastIssueAt = prev.LastIssueAt
			}
			if prev.LastPRAt.After(ghRec.LastPRAt) {
				ghRec.LastPRAt = prev.LastPRAt
			}
		}
		if useEmbeddings {
			ghRec.EmbedProvider = cfg.Embedding.Provider
			ghRec.EmbedModel = cfg.Embedding.Model
			ghRec.EmbedDims = cfg.Embedding.Dimensions
			ghRec.EmbedFingerprint = cfg.Embedding.Fingerprint()
		}
		if err := st.PutSyncState("github", ghRec); err != nil {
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

	rawSinceIssue := prev.LastIssueAt
	rawSincePR := prev.LastPRAt
	sinceIssue := effectiveIncrementalSince(rawSinceIssue, prev.LastIssueObservedAt)
	sincePR := effectiveIncrementalSince(rawSincePR, prev.LastPRObservedAt)
	expectedPRFP := prev.LastPRProbeFingerprint
	oversizedTotal := 0
	if fullReindexNeeded {
		cached, cacheErr := LoadGitHubCache(cfg.GitHubCacheDir())
		if cacheErr == nil && len(cached) > 0 {
			_, _, oversized, err := indexGitHubItemsDetailed(ctx, st, cached, useEmbeddings)
			oversizedTotal += oversized
			if err != nil {
				return GitHubSyncStats{}, fmt.Errorf("re-index cached github items: %w", err)
			}
		} else {
			rawSinceIssue = time.Time{}
			rawSincePR = time.Time{}
			sinceIssue = time.Time{}
			sincePR = time.Time{}
			expectedPRFP = ""
		}
	}

	seenIssues := make(map[int]struct{})
	seenPRs := make(map[int]struct{})
	totalFetchedComments := 0
	appliedIssues := 0
	appliedPRs := 0
	appliedComments := 0
	newIssues := 0
	newPRs := 0

	fetchStart := client.now().UTC()
	stats, err := client.fetchUpdatedSinceWithHints(ctx, wantRepo, sinceIssue, sincePR, fetchWatermarkHints{
		rawSinceIssue: rawSinceIssue,
		rawSincePR:    rawSincePR,
		expectedPRFP:  expectedPRFP,
	}, func(batch []GitHubItem) error {
		toCache := make([]GitHubItem, 0, len(batch))
		toIndex := make([]GitHubItem, 0, len(batch))
		toUpgradeEmbedFP := make([]GitHubItem, 0)
		snapshots := lookupGHItemSnapshotsBatch(st, batch)
		for i, it := range batch {
			if it.Kind == "pr" {
				seenPRs[it.Number] = struct{}{}
			} else {
				seenIssues[it.Number] = struct{}{}
			}
			totalFetchedComments += len(it.Comments)

			snapSHA := gitHubItemSnapshotSHA256(it)
			snap := snapshots[i]
			oldSnap, oldEmbedFP, oldBotFP, oldChunkFP, exists := snap.snapSHA, snap.embedFP, snap.botFP, snap.chunkFP, snap.exists
			snapChanged := !exists || oldSnap == "" || oldSnap != snapSHA
			embedNeedsUpdate := useEmbeddings && (oldEmbedFP == "" || !cfg.Embedding.MatchesFingerprint(oldEmbedFP))
			botNeedsUpdate := oldBotFP != wantBotFP
			chunkNeedsUpdate := oldChunkFP != wantChunkFP
			if !snapChanged && !embedNeedsUpdate && !botNeedsUpdate && !chunkNeedsUpdate {
				if useEmbeddings && oldEmbedFP != wantEmbedFP {
					toUpgradeEmbedFP = append(toUpgradeEmbedFP, it)
				}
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
			_, _, oversized, err := indexGitHubItemsDetailed(ctx, st, toIndex, useEmbeddings)
			oversizedTotal += oversized
			if err != nil {
				return err
			}
		}
		if len(toUpgradeEmbedFP) > 0 {
			if err := upgradeGHItemEmbedFingerprintsBatch(st, toUpgradeEmbedFP, wantEmbedFP); err != nil {
				return fmt.Errorf("upgrade github item embed fingerprints: %w", err)
			}
		}
		return nil
	})
	stats.OversizedEmbedTexts += oversizedTotal
	if err != nil {
		return stats, err
	}
	if stats.OversizedEmbedTexts > 0 && client.Logf != nil {
		client.Logf("warning: %d prepared github embedding texts exceeded embedder context window (max_context_tokens=%d); consider lowering --chunk-size", stats.OversizedEmbedTexts, cfg.Embedding.MaxContextTokens)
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
	lastIssueObservedAt := prev.LastIssueObservedAt
	if stats.IssuesPageFetched {
		lastIssueObservedAt = fetchStart
	}
	lastPRObservedAt := prev.LastPRObservedAt
	if stats.PRsPageFetched {
		lastPRObservedAt = fetchStart
	}
	lastPRFP := prev.LastPRProbeFingerprint
	if stats.LatestPRProbeFingerprint != "" {
		lastPRFP = stats.LatestPRProbeFingerprint
	} else if stats.PRsPageFetched && latestPR.IsZero() {
		lastPRFP = ""
	}
	if useEmbeddings {
		if err := st.RebuildVectorIndexesContext(ctx, st.GHItems, st.GHComments); err != nil {
			return stats, err
		}
	}
	rec := store.SyncStateRecord{
		GitHubRepo:             wantRepo,
		IssuesCount:            prev.IssuesCount + newIssues,
		PRsCount:               prev.PRsCount + newPRs,
		CommentsCount:          prev.CommentsCount,
		LastIssueAt:            latestIssue,
		LastPRAt:               latestPR,
		LastIssueObservedAt:    lastIssueObservedAt,
		LastPRObservedAt:       lastPRObservedAt,
		LastPRProbeFingerprint: lastPRFP,
		SyncedAt:               client.now().UTC(),
		BotConfigFingerprint:   wantBotFP,
		ChunkConfigFingerprint: wantChunkFP,
	}
	if useEmbeddings {
		rec.EmbedProvider = cfg.Embedding.Provider
		rec.EmbedModel = cfg.Embedding.Model
		rec.EmbedDims = cfg.Embedding.Dimensions
		rec.EmbedFingerprint = cfg.Embedding.Fingerprint()
	}
	if sinceIssue.IsZero() && sincePR.IsZero() {
		rec.IssuesCount = len(seenIssues)
		rec.PRsCount = len(seenPRs)
		rec.CommentsCount = totalFetchedComments
	}
	const idleSyncStatePersistInterval = time.Hour
	lastPersisted := st.LastPersistedSyncStateAt("github")
	if lastPersisted.IsZero() && hasPrev {
		lastPersisted = prev.SyncedAt
	}
	if hasPrev &&
		!repoMigrated &&
		appliedIssues == 0 && appliedPRs == 0 && appliedComments == 0 &&
		(!sinceIssue.IsZero() || !sincePR.IsZero()) &&
		prev.SchemaVersion == store.SchemaVersion &&
		store.SyncStateEqualExceptSyncedAt(prev, rec) &&
		!lastPersisted.IsZero() &&
		rec.SyncedAt.Sub(lastPersisted) < idleSyncStatePersistInterval {
		st.TouchSyncState("github", rec)
		return stats, nil
	}
	if err := st.PutSyncState("github", rec); err != nil {
		return stats, fmt.Errorf("save github sync state: %w", err)
	}
	return stats, nil
}

const githubWatermarkSettleMargin = 30 * time.Second

func effectiveIncrementalSince(lastItemAt, lastObservedAt time.Time) time.Time {
	if lastItemAt.IsZero() {
		return time.Time{}
	}
	if !lastObservedAt.IsZero() && lastObservedAt.Sub(lastItemAt) >= githubWatermarkSettleMargin {
		// Once a page fetch started well after the lastItemAt 1-second timestamp
		// closed, advance by +2s so FetchUpdatedSince's -1s tolerance yields an
		// exact cutoff of lastItemAt + 1s (skipping unchanged repos via the
		// 1-point probe while catching any update at the next GitHub timestamp).
		return lastItemAt.Add(2 * time.Second)
	}
	return lastItemAt
}

func matchesGitHubRepoAlias(prevRepo string, aliases []string) bool {
	want := strings.TrimSpace(prevRepo)
	if want == "" {
		return false
	}
	for _, alias := range aliases {
		if a := strings.TrimSpace(alias); a != "" && strings.EqualFold(a, want) {
			return true
		}
	}
	return false
}

func sanitizeUTF8(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, " ")
	}
	return config.SanitizeIndexText(s)
}

func gitHubItemSnapshotSHA256(it GitHubItem) string {
	canon := it
	canon.HeadSHA = strings.TrimSpace(it.HeadSHA)
	canon.BaseSHA = strings.TrimSpace(it.BaseSHA)
	canon.HeadRefName = strings.TrimSpace(it.HeadRefName)
	canon.BaseRefName = strings.TrimSpace(it.BaseRefName)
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
	raw, _ := jsoncodec.Marshal(canon)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type ghItemSnapshot struct {
	snapSHA string
	embedFP string
	botFP   string
	chunkFP string
	exists  bool
}

func parseGHItemSnapshot(raw []byte) ghItemSnapshot {
	if len(raw) == 0 {
		return ghItemSnapshot{}
	}
	var snap ghItemSnapshot
	var scratch []byte
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) != "meta" || dt != jsonparser.Object {
			return nil
		}
		return jsoncodec.DecodeObject(val, func(mk, mv []byte, mdt jsonparser.ValueType) error {
			var fErr error
			switch string(mk) {
			case "snapshot_sha256":
				snap.snapSHA, fErr = jsoncodec.String(mv, mdt, &scratch)
			case "embed_fingerprint":
				snap.embedFP, fErr = jsoncodec.String(mv, mdt, &scratch)
			case "bot_config_fingerprint":
				snap.botFP, fErr = jsoncodec.String(mv, mdt, &scratch)
			case "chunk_config_fingerprint":
				snap.chunkFP, fErr = jsoncodec.String(mv, mdt, &scratch)
			}
			return fErr
		})
	})
	if err != nil {
		return ghItemSnapshot{exists: true}
	}
	snap.exists = true
	return snap
}

func lookupGHItemSnapshotsBatch(st *store.Store, items []GitHubItem) []ghItemSnapshot {
	out := make([]ghItemSnapshot, len(items))
	if len(items) == 0 {
		return out
	}
	view, err := st.GHItems.OpenCollectionReadView()
	if err != nil {
		return out
	}
	defer view.Close()

	keys := make([][]byte, len(items))
	for i, it := range items {
		keys[i] = []byte(fmt.Sprintf("%s:%d#0", it.Kind, it.Number))
	}
	resp, err := view.FetchDocumentsByID(keys, doccodec.DocumentFetchOptionsExcludingEmbedding(context.Background(), st.GHItems))
	if err != nil {
		return out
	}
	if err := doccodec.MaterializeFetchResults(st.GHItems, resp.Results); err != nil {
		return out
	}
	for i, r := range resp.Results {
		if i >= len(out) || !r.Found || len(r.Document) == 0 {
			continue
		}
		out[i] = parseGHItemSnapshot(r.Document)
	}
	return out
}

func upgradeGHItemEmbedFingerprintsBatch(st *store.Store, items []GitHubItem, wantEmbedFP string) error {
	if st == nil || st.GHItems == nil || len(items) == 0 || wantEmbedFP == "" {
		return nil
	}
	ids := make([][]byte, 0, len(items))
	docs := make([][]byte, 0, len(items))
	for _, it := range items {
		key := []byte(fmt.Sprintf("%s:%d#0", it.Kind, it.Number))
		raw, err := doccodec.GetJSON(st.GHItems, key)
		if err != nil {
			return err
		}
		if len(raw) == 0 {
			continue
		}
		docMap, err := jsoncodec.DecodeMap(raw)
		if err != nil {
			return err
		}
		metaMap, ok := docMap["meta"].(map[string]any)
		if !ok || metaMap == nil {
			continue
		}
		if cur, _ := metaMap["embed_fingerprint"].(string); cur == wantEmbedFP {
			continue
		}
		metaMap["embed_fingerprint"] = wantEmbedFP
		updated, err := jsoncodec.Marshal(docMap)
		if err != nil {
			return err
		}
		ids = append(ids, key)
		docs = append(docs, updated)
	}
	if len(ids) == 0 {
		return nil
	}
	_, err := doccodec.UpdateBatchJSON(st.GHItems, ids, docs)
	return err
}
