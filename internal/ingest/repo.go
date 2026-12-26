package ingest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"
	"treedb.dev/collections/chunking"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/contracts"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/symbols"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/okf"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// RepoFileMeta is persisted in repo_files_meta to drive incremental SHA-256 sync.
type RepoFileMeta struct {
	Path                     string    `json:"path"`
	SHA256                   string    `json:"sha256"`
	SizeBytes                int64     `json:"size_bytes"`
	ChunkCount               int       `json:"chunk_count"`
	Ext                      string    `json:"ext"`
	Lang                     string    `json:"lang"`
	TopDir                   string    `json:"top_dir"`
	SubDir                   string    `json:"sub_dir"`
	UpdatedAt                int64     `json:"updated_at"`
	IndexedAt                time.Time `json:"indexed_at"`
	SkippedReason            string    `json:"skipped_reason,omitempty"`
	EmbedFingerprint         string    `json:"embed_fingerprint,omitempty"`
	ChunkConfig              string    `json:"chunk_config,omitempty"`
	SymbolsVersion           string    `json:"symbols_version,omitempty"`
	SymbolCount              int       `json:"symbol_count,omitempty"`
	EdgesVersion             string    `json:"edges_version,omitempty"`
	EdgeCount                int       `json:"edge_count,omitempty"`
	ContractsVersion         string    `json:"contracts_version,omitempty"`
	ContractCount            int       `json:"contract_count,omitempty"`
	DocTitle                 string    `json:"doc_title,omitempty"`
	DocAuthor                string    `json:"doc_author,omitempty"`
	PageCount                int       `json:"page_count,omitempty"`
	ExtractorVersion         string    `json:"extractor_version,omitempty"`
	ExtractConfigFingerprint string    `json:"extract_config_fingerprint,omitempty"`
	ExtractionQuality        string    `json:"extraction_quality,omitempty"`
	ComplexPageCount         int       `json:"complex_page_count,omitempty"`
	OutlineCount             int       `json:"outline_count,omitempty"`
	// A PDF that could not be read completely, see pdf_retry.go. SHA256 always
	// describes the stored chunks; RetryDeferred says that the present content is
	// not stored, or not with current vectors.
	OCRReadPages        int    `json:"ocr_read_pages,omitempty"`
	OCRFailedPages      int    `json:"ocr_failed_pages,omitempty"`
	RetryKey            string `json:"retry_key,omitempty"`
	RetryAttempts       int    `json:"retry_attempts,omitempty"`
	RetryAt             int64  `json:"retry_at,omitempty"`
	RetryDeferred       bool   `json:"retry_deferred,omitempty"`
	DocCitationsVersion string `json:"doc_citations_version,omitempty"`
	DocEdgeCount        int    `json:"doc_edge_count,omitempty"`
	OKFVersion          string `json:"okf_version,omitempty"`
	OKFBundleContext    string `json:"okf_bundle_context,omitempty"`
}

// RepoSyncStats reports the delta applied by one SyncRepo or SyncRepoPaths call.
type RepoSyncStats struct {
	HeadSHA             string `json:"head_sha"`
	TotalSeen           int    `json:"total_seen"`
	FilesIndexed        int    `json:"files_indexed"`
	FilesUnchanged      int    `json:"files_unchanged"`
	FilesDeleted        int    `json:"files_deleted"`
	FilesSkipped        int    `json:"files_skipped"`
	ChunksWritten       int    `json:"chunks_written"`
	SymbolsWritten      int    `json:"symbols_written,omitempty"`
	EdgesWritten        int    `json:"edges_written,omitempty"`
	OversizedEmbedTexts int    `json:"oversized_embed_texts,omitempty"`
	ReachIncremental    bool   `json:"reach_incremental,omitempty"`
	ReachFallbackReason string `json:"reach_fallback_reason,omitempty"`
	// FilesDeferred counts PDFs whose present content is not indexed yet;
	// OCRPagesFailed counts pages that could not be read in this sync, and
	// NextRetryAt is the earliest scheduled retry (Unix seconds, 0 = none).
	FilesDeferred  int   `json:"files_deferred,omitempty"`
	OCRPagesFailed int   `json:"ocr_pages_failed,omitempty"`
	NextRetryAt    int64 `json:"next_retry_at,omitempty"`

	oldTextDocs []string // for SyncStateRecord.OldTextDocs, in no order
}

// RepoSyncOptions configures repo ingestion logging, document extraction, and batching.
type RepoSyncOptions struct {
	BatchChunks      int
	SkipEmbeddings   bool
	PDFExtractor     extract.PDFExtractor
	RichDocExtractor extract.PDFExtractor
	PageOCR          extract.PageOCR
	ProgressFn       func(done, total int)
	Logf             func(format string, args ...any)
	Now              func() time.Time // clock for retries of incomplete PDFs (default time.Now)
}

func (o RepoSyncOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// testBeforeRepoReachRebuild is an optional hook used by unit tests to
// observe committed sync_state right before RebuildCodeGraphReachIndexContext runs.
var testBeforeRepoReachRebuild func()

// testBeforeRepoVectorRebuild is an optional hook used by unit tests to
// observe committed sync_state right before RebuildVectorIndexesContext runs.
var testBeforeRepoVectorRebuild func()

// SyncRepo performs an incremental sync of all tracked + non-ignored files in
// cfg.RepoDir into st, deleting chunks for removed/excluded files and
// re-indexing only files whose SHA-256 changed.
func SyncRepo(ctx context.Context, st *store.Store, opts RepoSyncOptions) (RepoSyncStats, error) {
	totalStart := time.Now()
	cfg := st.Config()
	useEmbeddings := st.HasEmbedder() && !opts.SkipEmbeddings
	callerBatchChunks := opts.BatchChunks
	if opts.BatchChunks <= 0 {
		if useEmbeddings {
			opts.BatchChunks = 512
		} else {
			opts.BatchChunks = 4096
		}
	}
	var stats RepoSyncStats
	stats.HeadSHA = gitHeadSHA(cfg.RepoDir)
	cleanBefore := stats.HeadSHA != "" && gitWorkingTreeClean(ctx, cfg.RepoDir, opts.Logf)

	repoRoot, err := openRepoRoot(cfg.RepoDir)
	if err != nil {
		return stats, fmt.Errorf("open repo root: %w", err)
	}
	defer repoRoot.Close()

	listStart := time.Now()
	files, err := listRepoFiles(cfg.RepoDir)
	if err != nil {
		return stats, fmt.Errorf("list repo files: %w", err)
	}
	listDur := time.Since(listStart)
	stats.TotalSeen = len(files)
	if callerBatchChunks <= 0 && !useEmbeddings {
		switch {
		case len(files) < 512:
			opts.BatchChunks = 512
		case len(files) < 2048:
			opts.BatchChunks = 1024
		}
	}

	// Load existing file metadata to diff incremental changes and detect deletions.
	existingMeta, err := loadAllRepoFileMeta(st)
	if err != nil {
		return stats, fmt.Errorf("load existing repo_files_meta: %w", err)
	}
	prevWorkflowSHAs := collectWorkflowSHAs(existingMeta)

	present := make(map[string]struct{}, len(files))
	seenPaths := make(map[string]struct{}, len(files))
	allRepoFiles := make([]string, 0, len(files))
	changedPaths := make([]string, 0, len(files))
	for _, rel := range files {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		norm := filepath.ToSlash(rel)
		if _, dup := seenPaths[norm]; dup {
			continue
		}
		seenPaths[norm] = struct{}{}
		allRepoFiles = append(allRepoFiles, norm)
		_, _, include, _ := cfg.ClassifyRepoFile(norm)
		if !include {
			stats.FilesSkipped++
			continue
		}
		present[norm] = struct{}{}
		changedPaths = append(changedPaths, norm)
	}

	// Delete files that disappeared or are now excluded.
	// (Symlink replacements and unreadable/binary files are handled in syncFileList via staleToDelete.)
	var toDelete []string
	for path := range existingMeta {
		if _, ok := present[path]; !ok {
			toDelete = append(toDelete, path)
		}
	}
	workflowsDeleted := false
	for _, path := range toDelete {
		if IsWorkflowFile(path) {
			workflowsDeleted = true
			break
		}
	}
	delStart := time.Now()
	if len(toDelete) > 0 {
		deleted, err := deleteRepoFiles(st, toDelete, existingMeta)
		if err != nil {
			return stats, fmt.Errorf("delete removed repo files: %w", err)
		}
		stats.FilesDeleted = deleted
	}
	delDur := time.Since(delStart)

	syncStart := time.Now()
	if err := syncFileList(ctx, st, repoRoot, changedPaths, allRepoFiles, existingMeta, &stats, opts); err != nil {
		return stats, err
	}
	stats.NextRetryAt = nextRetryAt(existingMeta, opts.now())
	syncDur := time.Since(syncStart)
	ciStart := time.Now()
	if err := syncCITopology(st, repoRoot, allRepoFiles, prevWorkflowSHAs, existingMeta, workflowsDeleted); err != nil {
		return stats, fmt.Errorf("update ci topology: %w", err)
	}
	ciDur := time.Since(ciStart)

	// Persist repo sync watermark & clear BaseInvalidated BEFORE running
	// RebuildVectorIndexesContext so commit-pinned overlay queries immediately
	// see the coherent new HeadSHA instead of failing closed for the entire
	// vector-index rebuild/GC window (which can take 2-3+ min on large repos).
	// Vector/hybrid search handles transient delta/rebuild windows cleanly, and
	// if RebuildVectorIndexesContext fails or is canceled, SyncRepo still
	// returns that error so the next poll retries and self-heals the index.
	stateStart := time.Now()
	totalIndexed, totalChunks, totalSymbols, totalEdges := 0, 0, 0, 0
	for _, m := range existingMeta {
		if m.ChunkCount > 0 {
			totalIndexed++
			totalChunks += m.ChunkCount
			totalSymbols += m.SymbolCount
			if m.EdgesVersion == symbols.EdgesVersionForLang(m.Lang, m.Path) {
				totalEdges += m.EdgeCount
			}
		}
	}
	var workingTreeClean *bool
	if stats.HeadSHA != "" {
		cleanAfter := cleanBefore && gitHeadSHA(cfg.RepoDir) == stats.HeadSHA && gitWorkingTreeClean(ctx, cfg.RepoDir, opts.Logf)
		workingTreeClean = &cleanAfter
	}
	prevCaptionCount := 0
	prevCaptionSet := false
	if prevState, ok, pErr := st.GetSyncState("repo"); pErr == nil && ok {
		prevCaptionCount = prevState.CaptionAnchorsCount
		prevCaptionSet = prevState.CaptionAnchorsCountSet || prevState.CaptionAnchorsCount > 0
	}
	captionAnchorsCount := prevCaptionCount
	if st.DocOutlines != nil {
		if n, nErr := st.DocOutlines.EstimatedDocumentCount(); nErr == nil && n > 0 {
			if stats.FilesIndexed > 0 || stats.FilesDeleted > 0 || !prevCaptionSet {
				captionAnchorsCount = countDocOutlineCaptions(st)
			}
		} else {
			captionAnchorsCount = 0
		}
	}
	rec := store.SyncStateRecord{
		GitHubRepo:             cfg.GitHubRepo,
		RepoDir:                cfg.RepoDir,
		SourceKind:             cfg.ResolvedSourceKind(),
		HeadSHA:                stats.HeadSHA,
		WorkingTreeClean:       workingTreeClean,
		OldTextDocs:            slices.Sorted(slices.Values(stats.oldTextDocs)),
		CaptionAnchorsCount:    captionAnchorsCount,
		CaptionAnchorsCountSet: true,
		FilesIndexed:           totalIndexed,
		ChunksIndexed:          totalChunks,
		SymbolsIndexed:         totalSymbols,
		EdgesIndexed:           totalEdges,
		FilesSkipped:           stats.FilesSkipped,
		SyncedAt:               time.Now().UTC(),
		ChunkConfigFingerprint: cfg.ChunkConfigFingerprint(),
	}
	if useEmbeddings {
		rec.EmbedProvider = cfg.Embedding.Provider
		rec.EmbedModel = cfg.Embedding.Model
		rec.EmbedDims = cfg.Embedding.Dimensions
		rec.EmbedFingerprint = cfg.Embedding.Fingerprint()
	}
	if err := st.PutSyncState("repo", rec); err != nil {
		return stats, fmt.Errorf("save repo sync state: %w", err)
	}
	stateDur := time.Since(stateStart)

	var (
		reachDur    time.Duration
		reachMode   string
		vecDur      time.Duration
		cochangeDur time.Duration
	)
	logSyncTimings := func(resErr error) {
		if opts.Logf == nil {
			return
		}
		totalDur := time.Since(totalStart)
		if totalDur < 5*time.Second && resErr == nil {
			return
		}
		headShort := stats.HeadSHA
		if len(headShort) > 10 {
			headShort = headShort[:10]
		}
		reachField := reachDur.Round(time.Millisecond).String()
		if reachMode != "" {
			reachField += "(" + reachMode + ")"
		}
		opts.Logf("[ingest] SyncRepo timings: head=%s indexed=%d deleted=%d chunks=%d total=%s list=%s del=%s sync=%s ci=%s state=%s reach=%s vec=%s cochange=%s err=%v",
			headShort, stats.FilesIndexed, stats.FilesDeleted, stats.ChunksWritten,
			totalDur.Round(time.Millisecond), listDur.Round(time.Millisecond), delDur.Round(time.Millisecond),
			syncDur.Round(time.Millisecond), ciDur.Round(time.Millisecond), stateDur.Round(time.Millisecond),
			reachField, vecDur.Round(time.Millisecond), cochangeDur.Round(time.Millisecond), resErr)
	}

	// Rebuild the precomputed native code-graph reachability index AFTER
	// persisting sync_state so commit-pinned overlay queries never fail closed
	// across a reach rebuild (readers fall back seamlessly to live BFS while
	// m\x1freach is absent).
	if st.HasNativeCodeGraph() && !st.HasCodeGraphReachIndex() {
		if testBeforeRepoReachRebuild != nil {
			testBeforeRepoReachRebuild()
		}
		reachStart := time.Now()
		rStats, err := st.RebuildCodeGraphReachIndexContext(ctx)
		reachDur = time.Since(reachStart)
		if err != nil {
			logSyncTimings(err)
			return stats, fmt.Errorf("rebuild native code graph reach index: %w", err)
		}
		stats.ReachIncremental = rStats.Incremental
		stats.ReachFallbackReason = rStats.FallbackReason
		if rStats.Incremental {
			reachMode = "inc"
		} else if rStats.FallbackReason != "" {
			reachMode = "full:" + rStats.FallbackReason
		} else {
			reachMode = "full"
		}
	}

	if testBeforeRepoVectorRebuild != nil {
		testBeforeRepoVectorRebuild()
	}
	if useEmbeddings {
		vecStart := time.Now()
		needsVectorRebuild := stats.FilesIndexed > 0 || stats.FilesDeleted > 0 || stats.ChunksWritten > 0
		if needsVectorRebuild {
			st.InvalidateRepoVectorPolicyCache()
		} else if st.RepoChunks != nil {
			liveDocs, definitelyEmpty := store.CollectionLiveDocsForVectorPolicy(st.RepoChunks)
			if !definitelyEmpty && !st.IsRepoVectorPolicyHealthy(liveDocs) {
				if vs, vsErr := st.RepoChunks.VectorIndexStatus(store.VectorIndexName); vsErr != nil || store.ShouldRebuildVectorIndex(vs, liveDocs, false) {
					needsVectorRebuild = true
				} else {
					st.MarkRepoVectorPolicyHealthy(liveDocs)
				}
			}
			if !needsVectorRebuild && st.CollectionNeedsColumnHygiene(ctx, st.RepoChunks) {
				needsVectorRebuild = true
			}
		}
		if needsVectorRebuild {
			if err := st.RebuildVectorIndexesContextWithLogf(ctx, opts.Logf, st.RepoChunks); err != nil {
				vecDur = time.Since(vecStart)
				logSyncTimings(err)
				return stats, fmt.Errorf("rebuild repo vector index: %w", err)
			}
		}
		vecDur = time.Since(vecStart)
	}

	if stats.HeadSHA != "" {
		cochangeStart := time.Now()
		// Evolutionary co-change mining is fail-open on missing git history/shallow clones.
		_, _ = MineCoChanges(ctx, st, cfg.RepoDir, CoChangeMineOptions{})
		cochangeDur = time.Since(cochangeStart)
	}
	logSyncTimings(nil)
	symbols.ReleaseIdlePools()
	debug.FreeOSMemory()
	return stats, nil
}

// SyncRepoPaths incrementally syncs a specific set of repo-relative file paths
// (used by the realtime fsnotify watcher for sub-second updates).
func SyncRepoPaths(ctx context.Context, st *store.Store, relPaths []string, opts RepoSyncOptions) (RepoSyncStats, error) {
	cfg := st.Config()
	if opts.BatchChunks <= 0 {
		opts.BatchChunks = 256
	}
	// If lexical-first backfill is still pending for this repo, keep incremental
	// fsnotify updates lexical-only until the background GPU backfill runs.
	if !opts.SkipEmbeddings && st.EmbeddingPending("repo") {
		opts.SkipEmbeddings = true
	}
	useEmbeddings := st.HasEmbedder() && !opts.SkipEmbeddings
	// If the embedding model/config changed (or needs a one-time compatible
	// legacy v1->v2 fingerprint metadata upgrade) since the last repo sync,
	// perform a full reconciliation before publishing the v2 watermark.
	if useEmbeddings {
		wantFP := cfg.Embedding.Fingerprint()
		if prevState, hasState, err := st.GetSyncState("repo"); err == nil && hasState &&
			(prevState.FilesIndexed > 0 || prevState.ChunksIndexed > 0) &&
			(!prevState.MatchesEmbedding(cfg.Embedding) || (prevState.EmbedFingerprint != "" && prevState.EmbedFingerprint != wantFP)) {
			return SyncRepo(ctx, st, opts)
		}
	}
	// If an existing indexed store predates the native TreeDB B+Tree call-graph
	// keyspace (\x00cg/), promote this incremental fsnotify sync to a full
	// SyncRepo so unchanged files are backfilled into \x00cg/ instead of writing
	// a partial \x00cg/m marker.
	if st.RepoEdges != nil && !st.HasNativeCodeGraph() {
		hasExisting := false
		if prevState, hasState, err := st.GetSyncState("repo"); err == nil && hasState &&
			(prevState.FilesIndexed > 0 || prevState.ChunksIndexed > 0) {
			hasExisting = true
		} else if st.RepoFilesMeta != nil {
			_, _ = st.RepoFilesMeta.ScanDocumentsAfterFunc(nil, 1, func(collections.DocumentRecord) (bool, error) {
				hasExisting = true
				return false, nil
			})
		}
		if hasExisting {
			return SyncRepo(ctx, st, opts)
		}
	}

	repoRoot, err := openRepoRoot(cfg.RepoDir)
	if err != nil {
		return RepoSyncStats{}, fmt.Errorf("open repo root: %w", err)
	}
	defer repoRoot.Close()

	var stats RepoSyncStats
	stats.HeadSHA = gitHeadSHA(cfg.RepoDir)
	cleanBefore := stats.HeadSHA != "" && gitWorkingTreeClean(ctx, cfg.RepoDir, opts.Logf)
	// Capture prior watermark before deleteRepoFiles/syncFileList call invalidateRepoBaseClean.
	priorState, hasPriorState, _ := st.GetSyncState("repo")
	priorHead := priorState.HeadSHA
	var priorClean *bool
	if priorState.WorkingTreeClean != nil {
		v := *priorState.WorkingTreeClean
		priorClean = &v
	}
	priorBaseInvalidated := priorState.BaseInvalidated

	existing := make(map[string]RepoFileMeta, len(relPaths))
	var toIndex []string
	var toDelete []string
	seen := make(map[string]struct{}, len(relPaths))
	var normPaths []string
	for _, p := range relPaths {
		norm := filepath.ToSlash(strings.TrimSpace(p))
		norm = strings.TrimPrefix(norm, "./")
		if norm == "" || norm == "." || strings.HasPrefix(norm, ".git/") || norm == ".git" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		normPaths = append(normPaths, norm)
	}
	for _, norm := range normPaths {
		if IsWorkflowFile(norm) || isWorkflowAncestorDir(norm) {
			// Promote workflow updates/deletes (including .github or .github/workflows moves) to full SyncRepo so cached CI topology stays exact.
			return SyncRepo(ctx, st, opts)
		}
	}
	ignoredSet := gitIgnoredPaths(cfg.RepoDir, normPaths)
	var missingDirPrefixes []string
	metaReader, mrErr := doccodec.NewReader(st.RepoFilesMeta)
	if mrErr != nil {
		metaReader = nil
	}
	closeMetaReader := func() {
		if metaReader != nil {
			_ = metaReader.Close()
			metaReader = nil
		}
	}
	defer closeMetaReader()
	var rawBuf []byte
	for _, norm := range normPaths {
		parentID := store.EncodeParentID(norm)
		if metaReader != nil {
			var found bool
			var raw []byte
			raw, rawBuf, found, _ = metaReader.GetIntoJSON([]byte(parentID), rawBuf)
			if found && len(raw) > 0 {
				var m RepoFileMeta
				if decodeRepoFileMeta(raw, &m) == nil {
					existing[norm] = m
				}
			}
		}
		if _, safeOK := lstatSafeRegularRepoFile(repoRoot, norm); !safeOK {
			if _, had := existing[norm]; had {
				toDelete = append(toDelete, norm)
			} else if linfo, statErr := repoRoot.Lstat(filepath.FromSlash(norm)); os.IsNotExist(statErr) || (statErr == nil && linfo.Mode()&os.ModeSymlink != 0) {
				missingDirPrefixes = append(missingDirPrefixes, norm+"/")
			}
			continue
		}
		if ignoredSet[norm] {
			stats.FilesSkipped++
			if _, had := existing[norm]; had {
				toDelete = append(toDelete, norm)
			}
			continue
		}
		_, _, include, _ := cfg.ClassifyRepoFile(norm)
		if !include {
			stats.FilesSkipped++
			if _, had := existing[norm]; had {
				toDelete = append(toDelete, norm)
			}
			continue
		}
		toIndex = append(toIndex, norm)
	}
	// Release the TreeDB snapshot before performing any delete/ingest/index
	// writes so COW B+Tree freelist pages are not pinned across commits.
	closeMetaReader()
	if len(missingDirPrefixes) > 0 {
		if allMeta, err := loadAllRepoFileMeta(st); err == nil {
			for oldPath := range allMeta {
				for _, pref := range missingDirPrefixes {
					if strings.HasPrefix(oldPath, pref) {
						toDelete = append(toDelete, oldPath)
						break
					}
				}
			}
		}
	}
	if len(toDelete) > 0 {
		del, err := deleteRepoFiles(st, toDelete, existing)
		if err != nil {
			return stats, err
		}
		stats.FilesDeleted = del
	}
	if len(toIndex) > 0 {
		if err := syncFileList(ctx, st, repoRoot, toIndex, nil, existing, &stats, opts); err != nil {
			return stats, err
		}
		stats.NextRetryAt = nextRetryAt(existing, opts.now())
	}
	// Persist sync_state before RebuildCodeGraphReachIndexContext and
	// RebuildVectorIndexesContext so commit-pinned overlay queries do not stay
	// blinded across a slow reach or vector rebuild/GC pass.
	prev, hasPrev, _ := st.GetSyncState("repo")
	didInvalidate := hasPrev && prev.BaseInvalidated && !priorBaseInvalidated
	if stats.FilesIndexed > 0 || stats.FilesDeleted > 0 || didInvalidate {
		prev.GitHubRepo = cfg.GitHubRepo
		prev.RepoDir = cfg.RepoDir
		prev.SourceKind = cfg.ResolvedSourceKind()
		prev.HeadSHA = stats.HeadSHA
		// Only removals: a file that is newly unreadable here differs from HEAD.
		prev.OldTextDocs = slices.DeleteFunc(slices.Clone(prev.OldTextDocs), func(p string) bool {
			return slices.Contains(toDelete, p) || (slices.Contains(toIndex, p) && !slices.Contains(stats.oldTextDocs, p))
		})
		if stats.HeadSHA != "" {
			// Incremental path-only sync preserves clean status only if the prior
			// sync was clean (and not invalidated) at the exact same HEAD, the
			// tree is clean before & after, and every mutated/indexed path is
			// verified directly against HEAD (defeating assume-unchanged/skip-worktree).
			cleanAfter := cleanBefore &&
				hasPriorState &&
				!priorBaseInvalidated &&
				priorHead == stats.HeadSHA &&
				priorClean != nil && *priorClean &&
				gitHeadSHA(cfg.RepoDir) == stats.HeadSHA &&
				gitWorkingTreeClean(ctx, cfg.RepoDir, opts.Logf) &&
				gitPathsMatchHead(ctx, cfg.RepoDir, stats.HeadSHA, toIndex, toDelete, existing, opts.Logf)
			prev.WorkingTreeClean = &cleanAfter
			if cleanAfter {
				prev.BaseInvalidated = false
			} else {
				prev.BaseInvalidated = priorBaseInvalidated
			}
		} else {
			prev.WorkingTreeClean = nil
			prev.BaseInvalidated = false
		}
		prev.SyncedAt = time.Now().UTC()
		if useEmbeddings {
			prev.EmbedProvider = cfg.Embedding.Provider
			prev.EmbedModel = cfg.Embedding.Model
			prev.EmbedDims = cfg.Embedding.Dimensions
			prev.EmbedFingerprint = cfg.Embedding.Fingerprint()
		} else {
			prev.EmbedProvider = ""
			prev.EmbedModel = ""
			prev.EmbedDims = 0
			prev.EmbedFingerprint = ""
		}
		prev.ChunkConfigFingerprint = cfg.ChunkConfigFingerprint()
		if allMeta, err := loadAllRepoFileMeta(st); err == nil {
			totalIndexed, totalChunks, totalSymbols, totalEdges := 0, 0, 0, 0
			for _, m := range allMeta {
				if m.ChunkCount > 0 {
					totalIndexed++
					totalChunks += m.ChunkCount
					totalSymbols += m.SymbolCount
					if m.EdgesVersion == symbols.EdgesVersionForLang(m.Lang, m.Path) {
						totalEdges += m.EdgeCount
					}
				}
			}
			prev.FilesIndexed = totalIndexed
			prev.ChunksIndexed = totalChunks
			prev.SymbolsIndexed = totalSymbols
			prev.EdgesIndexed = totalEdges
			if st.DocOutlines != nil && (stats.FilesIndexed > 0 || stats.FilesDeleted > 0 || !prev.CaptionAnchorsCountSet) {
				prev.CaptionAnchorsCount = countDocOutlineCaptions(st)
				prev.CaptionAnchorsCountSet = true
			}
		}
		if err := st.PutSyncState("repo", prev); err != nil {
			return stats, fmt.Errorf("save repo sync state: %w", err)
		}
	}
	if st.HasNativeCodeGraph() && !st.HasCodeGraphReachIndex() {
		rStats, err := st.RebuildCodeGraphReachIndexContext(ctx)
		if err != nil {
			return stats, fmt.Errorf("rebuild native code graph reach index: %w", err)
		}
		stats.ReachIncremental = rStats.Incremental
		stats.ReachFallbackReason = rStats.FallbackReason
	}
	if useEmbeddings {
		needsVectorRebuild := stats.FilesIndexed > 0 || stats.FilesDeleted > 0 || stats.ChunksWritten > 0
		if needsVectorRebuild {
			st.InvalidateRepoVectorPolicyCache()
		} else if st.RepoChunks != nil {
			liveDocs, definitelyEmpty := store.CollectionLiveDocsForVectorPolicy(st.RepoChunks)
			if !definitelyEmpty && !st.IsRepoVectorPolicyHealthy(liveDocs) {
				if vs, vsErr := st.RepoChunks.VectorIndexStatus(store.VectorIndexName); vsErr != nil || store.ShouldRebuildVectorIndex(vs, liveDocs, false) {
					needsVectorRebuild = true
				} else {
					st.MarkRepoVectorPolicyHealthy(liveDocs)
				}
			}
			if !needsVectorRebuild && st.CollectionNeedsColumnHygiene(ctx, st.RepoChunks) {
				needsVectorRebuild = true
			}
		}
		if needsVectorRebuild {
			if err := st.RebuildVectorIndexesContextWithLogf(ctx, opts.Logf, st.RepoChunks); err != nil {
				return stats, fmt.Errorf("rebuild repo vector index: %w", err)
			}
		}
	}
	return stats, nil
}

func countDocOutlineCaptions(st *store.Store) int {
	if st == nil || st.DocOutlines == nil {
		return 0
	}
	count := 0
	_ = doccodec.ForEachJSON(st.DocOutlines, 256, func(_, raw []byte) error {
		_, _ = jsonparser.ArrayEach(raw, func(_ []byte, _ jsonparser.ValueType, _ int, _ error) {
			count++
		}, "captions")
		return nil
	})
	return count
}

type pendingChunk struct {
	id       []byte
	doc      map[string]any
	docRaw   []byte
	bodyText []byte
}

type pendingSymbol struct {
	id     []byte
	docRaw []byte
}

type pendingEdge struct {
	parentID string
	edges    []store.NativeCodeGraphEdge
}

type pendingOutline struct {
	id     []byte
	docRaw []byte
}

func buildPendingSymbolAndEdgeDocs(parentID, normPath, topDir, lang string, raw []byte, wantSymbols, wantEdges, wantContracts bool) ([]pendingSymbol, []pendingEdge, []store.HTTPContract, error) {
	if !wantSymbols && !wantEdges && !wantContracts {
		return nil, nil, nil, nil
	}
	if !wantSymbols && !wantEdges && !contracts.SupportedLang(lang, normPath) {
		return nil, nil, nil, nil
	}
	extractedSyms, extractedEdges, _ := symbols.ExtractWithEdges(lang, normPath, raw)
	var extractedContracts []store.HTTPContract
	if wantContracts {
		extractedContracts = contracts.ExtractHTTP(lang, normPath, raw, extractedSyms)
	}
	var symOut []pendingSymbol
	if wantSymbols && len(extractedSyms) > 0 {
		symOut = make([]pendingSymbol, 0, len(extractedSyms))
		for i, sym := range extractedSyms {
			docID := chunking.ChildDocumentID(parentID, i)
			name := sanitizeUTF8(sym.Name)
			qual := sanitizeUTF8(sym.QualifiedName)
			nameLower := strings.ToLower(name)
			if nameLower == name {
				nameLower = ""
			}
			scopedName := ""
			if qual != "" && qual != name {
				scopedName = qual
			}
			doc := repoSymbolDoc{
				ID:            docID,
				Name:          name,
				NameLower:     nameLower,
				QualifiedName: qual,
				ScopedName:    scopedName,
				Kind:          sym.Kind,
				Lang:          sym.Lang,
				Path:          normPath,
				TopDir:        topDir,
				StartLine:     sym.StartLine,
				EndLine:       sym.EndLine,
				Sig:           sanitizeUTF8(sym.Sig),
				IsDef:         sym.IsDef,
				IsExported:    sym.IsExported,
				ChunkParent:   parentID,
				ChunkOrdinal:  i,
				ChunkKind:     chunking.KindChunk,
			}
			docRaw, err := jsoncodec.Marshal(&doc)
			if err != nil {
				return nil, nil, nil, err
			}
			symOut = append(symOut, pendingSymbol{
				id:     []byte(docID),
				docRaw: docRaw,
			})
		}
	}
	var edgeOut []pendingEdge
	if wantEdges && len(extractedEdges) > 0 {
		isTest := store.IsTestSourcePath(normPath)
		nativeEdges := make([]store.NativeCodeGraphEdge, 0, len(extractedEdges))
		for _, e := range extractedEdges {
			if e.Kind != "calls" {
				continue
			}
			callerName := sanitizeUTF8(e.CallerName)
			callerQual := sanitizeUTF8(e.CallerQualifiedName)
			if callerQual == "" || callerQual == callerName {
				callerQual = ""
			}
			calleeName := sanitizeUTF8(e.CalleeName)
			calleeQual := sanitizeUTF8(e.CalleeQualifiedName)
			if calleeQual == "" || calleeQual == calleeName {
				calleeQual = ""
			}
			callerLower := strings.ToLower(callerName)
			calleeLower := strings.ToLower(calleeName)
			if callerLower == "" || calleeLower == "" {
				continue
			}
			docLang := lang
			if e.Lang != "" {
				docLang = e.Lang
			}
			nativeEdges = append(nativeEdges, store.NativeCodeGraphEdge{
				CallerName:          callerName,
				CallerLower:         callerLower,
				CallerQualifiedName: callerQual,
				CallerKind:          e.CallerKind,
				CallerStartLine:     e.CallerStartLine,
				CallerEndLine:       e.CallerEndLine,
				CalleeName:          calleeName,
				CalleeLower:         calleeLower,
				CalleeQualifiedName: calleeQual,
				Lang:                docLang,
				Path:                normPath,
				TopDir:              topDir,
				ParentID:            parentID,
				Line:                e.Line,
				IsTest:              isTest,
				Snippet:             sanitizeUTF8(e.Snippet),
			})
		}
		if len(nativeEdges) > 0 {
			edgeOut = []pendingEdge{{parentID: parentID, edges: nativeEdges}}
		}
	}
	return symOut, edgeOut, extractedContracts, nil
}

type repoSymbolDoc struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	NameLower     string `json:"name_lower,omitempty"`
	QualifiedName string `json:"qualified_name"`
	ScopedName    string `json:"scoped_name,omitempty"`
	Kind          string `json:"kind"`
	Lang          string `json:"lang"`
	Path          string `json:"path"`
	TopDir        string `json:"top_dir"`
	StartLine     int    `json:"start_line"`
	EndLine       int    `json:"end_line"`
	Sig           string `json:"sig"`
	IsDef         bool   `json:"is_def"`
	IsExported    bool   `json:"is_exported"`
	ChunkParent   string `json:"chunk_parent"`
	ChunkOrdinal  int    `json:"chunk_ordinal"`
	ChunkKind     string `json:"chunk_kind"`
}

func buildPendingSymbolDocs(parentID, normPath, topDir, lang string, raw []byte) ([]pendingSymbol, error) {
	extracted, _ := symbols.Extract(lang, normPath, raw)
	if len(extracted) == 0 {
		return nil, nil
	}
	out := make([]pendingSymbol, 0, len(extracted))
	for i, sym := range extracted {
		docID := chunking.ChildDocumentID(parentID, i)
		name := sanitizeUTF8(sym.Name)
		qual := sanitizeUTF8(sym.QualifiedName)
		nameLower := strings.ToLower(name)
		if nameLower == name {
			// Omit redundant lowercase index entry for already-lowercase identifiers;
			// SearchSymbols Tier 2 checks both "name" and "name_lower" on lower(query).
			nameLower = ""
		}
		scopedName := ""
		if qual != "" && qual != name {
			// Index qualified_name only when distinct from name (methods, namespaces).
			scopedName = qual
		}
		doc := repoSymbolDoc{
			ID:            docID,
			Name:          name,
			NameLower:     nameLower,
			QualifiedName: qual,
			ScopedName:    scopedName,
			Kind:          sym.Kind,
			Lang:          sym.Lang,
			Path:          normPath,
			TopDir:        topDir,
			StartLine:     sym.StartLine,
			EndLine:       sym.EndLine,
			Sig:           sanitizeUTF8(sym.Sig),
			IsDef:         sym.IsDef,
			IsExported:    sym.IsExported,
			ChunkParent:   parentID,
			ChunkOrdinal:  i,
			ChunkKind:     chunking.KindChunk,
		}
		docRaw, err := jsoncodec.Marshal(&doc)
		if err != nil {
			return nil, err
		}
		out = append(out, pendingSymbol{
			id:     []byte(docID),
			docRaw: docRaw,
		})
	}
	return out, nil
}

type repoChunkDoc struct {
	ID           string        `json:"id"`
	Path         string        `json:"path"`
	Title        string        `json:"title"`
	Heading      string        `json:"heading"`
	Body         string        `json:"body"`
	ChunkParent  string        `json:"chunk_parent"`
	ChunkOrdinal int           `json:"chunk_ordinal"`
	ChunkKind    string        `json:"chunk_kind"`
	Meta         repoChunkMeta `json:"meta"`
}

type repoChunkMeta struct {
	TopDir            string        `json:"top_dir"`
	SubDir            string        `json:"sub_dir"`
	Ext               string        `json:"ext"`
	Lang              string        `json:"lang"`
	StartLine         int           `json:"start_line"`
	EndLine           int           `json:"end_line"`
	SHA256            string        `json:"sha256"`
	SizeBytes         int64         `json:"size_bytes"`
	ChunkCount        int           `json:"chunk_count"`
	UpdatedAt         int64         `json:"updated_at"`
	MediaKind         string        `json:"media_kind,omitempty"`
	StartPage         int           `json:"start_page,omitempty"`
	EndPage           int           `json:"end_page,omitempty"`
	PageLabel         string        `json:"page_label,omitempty"`
	BBox              *extract.BBox `json:"bbox,omitempty"`
	Author            string        `json:"author,omitempty"`
	IsReferences      bool          `json:"is_references,omitempty"`
	OKFBundle         string        `json:"okf_bundle,omitempty"`
	OKFType           string        `json:"okf_type,omitempty"`
	OKFTags           []string      `json:"okf_tags,omitempty"`
	OKFStatus         string        `json:"okf_status,omitempty"`
	OKFTrust          string        `json:"okf_trust,omitempty"`
	OKFStaleAfter     int64         `json:"okf_stale_after,omitempty"`
	OKFHasStaleAfter  bool          `json:"okf_has_stale_after,omitempty"`
	OKFStaleMalformed bool          `json:"okf_stale_malformed,omitempty"`
	OKFSupersededBy   string        `json:"okf_superseded_by,omitempty"`
	OKFAttested       bool          `json:"okf_attested,omitempty"`
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

type repoRawBatch struct {
	parentsToReplace        [][]byte
	symbolParentsToReplace  [][]byte
	edgeParentsToReplace    [][]byte
	docEdgeParentsToReplace [][]byte
	outlineParentsToDelete  [][]byte
	chunks                  []pendingChunk
	symbols                 []pendingSymbol
	edges                   []pendingEdge
	contractUpdates         map[string][]store.HTTPContract
	docEdges                []pendingDocEdge
	outlines                []pendingOutline
	metas                   []RepoFileMeta
}

type repoPreparedBatch struct {
	parentsToReplace        [][]byte
	symbolParentsToReplace  [][]byte
	edgeParentsToReplace    [][]byte
	docEdgeParentsToReplace [][]byte
	outlineParentsToDelete  [][]byte
	ids                     [][]byte
	docs                    [][]byte
	vecs                    [][]float32
	symbolIDs               [][]byte
	symbolDocs              [][]byte
	nativeEdgeUpdates       map[string][]store.NativeCodeGraphEdge
	edgesWritten            int
	contractUpdates         map[string][]store.HTTPContract
	docEdgeIDs              [][]byte
	docEdgeDocs             [][]byte
	outlines                []pendingOutline
	metas                   []RepoFileMeta
	oversizedEmbedTexts     int
	err                     error
}

func prepareRepoBatch(ctx context.Context, st *store.Store, raw repoRawBatch, useEmbeddings bool) repoPreparedBatch {
	prep := repoPreparedBatch{
		parentsToReplace:        raw.parentsToReplace,
		symbolParentsToReplace:  raw.symbolParentsToReplace,
		edgeParentsToReplace:    raw.edgeParentsToReplace,
		docEdgeParentsToReplace: raw.docEdgeParentsToReplace,
		outlineParentsToDelete:  raw.outlineParentsToDelete,
		contractUpdates:         raw.contractUpdates,
		outlines:                raw.outlines,
		metas:                   raw.metas,
	}
	if len(raw.symbols) > 0 {
		prep.symbolIDs = make([][]byte, len(raw.symbols))
		prep.symbolDocs = make([][]byte, len(raw.symbols))
		for i := range raw.symbols {
			prep.symbolIDs[i] = raw.symbols[i].id
			prep.symbolDocs[i] = raw.symbols[i].docRaw
		}
	}
	if len(raw.docEdges) > 0 {
		prep.docEdgeIDs = make([][]byte, len(raw.docEdges))
		prep.docEdgeDocs = make([][]byte, len(raw.docEdges))
		for i := range raw.docEdges {
			prep.docEdgeIDs[i] = raw.docEdges[i].id
			prep.docEdgeDocs[i] = raw.docEdges[i].docRaw
		}
	}
	if len(raw.edges) > 0 {
		prep.nativeEdgeUpdates = make(map[string][]store.NativeCodeGraphEdge, len(raw.edges))
		for i := range raw.edges {
			pe := raw.edges[i]
			if pe.parentID != "" && len(pe.edges) > 0 {
				prep.nativeEdgeUpdates[pe.parentID] = append(prep.nativeEdgeUpdates[pe.parentID], pe.edges...)
				prep.edgesWritten += len(pe.edges)
			}
		}
	}
	if len(raw.chunks) == 0 {
		return prep
	}
	if useEmbeddings {
		texts := make([][]byte, len(raw.chunks))
		for i := range raw.chunks {
			texts[i] = raw.chunks[i].bodyText
		}
		prep.oversizedEmbedTexts = st.CountOversizedEmbedTexts(texts)
		vecs, err := st.EmbedTexts(ctx, texts)
		if err != nil {
			prep.err = fmt.Errorf("embed repo chunks: %w", err)
			return prep
		}
		if len(vecs) != len(raw.chunks) {
			prep.err = fmt.Errorf("embed repo chunks: got %d vectors for %d chunks", len(vecs), len(raw.chunks))
			return prep
		}
		prep.vecs = vecs
	}
	prep.ids = make([][]byte, len(raw.chunks))
	prep.docs = make([][]byte, len(raw.chunks))
	for i := range raw.chunks {
		prep.ids[i] = raw.chunks[i].id
		if len(raw.chunks[i].docRaw) > 0 {
			prep.docs[i] = raw.chunks[i].docRaw
			continue
		}
		docRaw, err := jsoncodec.Marshal(raw.chunks[i].doc)
		if err != nil {
			prep.err = err
			return prep
		}
		prep.docs[i] = docRaw
	}
	return prep
}

func uniqueChildParents(ids [][]byte) [][]byte {
	parents := make([][]byte, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		parent, _, ok := chunking.ParseChildID(string(id))
		if !ok || parent == "" {
			continue
		}
		if _, dup := seen[parent]; dup {
			continue
		}
		seen[parent] = struct{}{}
		parents = append(parents, []byte(parent))
	}
	return parents
}

func isInsertDuplicateOrphanError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, collections.ErrDocumentExists) {
		return true
	}
	// On TemplateV1 + TextIndexV2 collections in CommandWAL mode, text-v2
	// planning can observe an already-live document ordinal before primary-root
	// duplicate preflight runs; no mutation was applied, so orphan cleanup +
	// retry is safe.
	return strings.Contains(err.Error(), "live text-v2 ordinal already exists for insert")
}

func applyPreparedRepoBatch(
	ctx context.Context,
	st *store.Store,
	existingMeta map[string]RepoFileMeta,
	stats *RepoSyncStats,
	prep repoPreparedBatch,
) error {
	if prep.err != nil {
		return prep.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(prep.parentsToReplace) > 0 {
		if _, err := doccodec.DeleteChunkedDocuments(st.RepoChunks, prep.parentsToReplace); err != nil {
			return fmt.Errorf("delete stale repo chunks: %w", err)
		}
	}
	if len(prep.ids) > 0 {
		if err := st.InsertBatchWithVectors(st.RepoChunks, prep.ids, prep.docs, prep.vecs); err != nil {
			chunkParents := uniqueChildParents(prep.ids)
			if isInsertDuplicateOrphanError(err) && len(chunkParents) > 0 {
				// Self-heal after an interrupted prior sync that persisted chunks
				// before writing repo_files_meta: clear orphaned chunks ONLY for
				// parents represented in prep.ids (never unrelated symbol/edge-only
				// entries in prep.metas) and retry the insert once.
				if _, delErr := doccodec.DeleteChunkedDocuments(st.RepoChunks, chunkParents); delErr != nil {
					return fmt.Errorf("delete orphaned repo chunks after exists conflict: %w", delErr)
				}
				if retryErr := st.InsertBatchWithVectors(st.RepoChunks, prep.ids, prep.docs, prep.vecs); retryErr != nil {
					return fmt.Errorf("insert repo chunks batch (retry after orphan cleanup): %w", retryErr)
				}
			} else {
				return fmt.Errorf("insert repo chunks batch: %w", err)
			}
		}
	}
	if st.RepoSymbols != nil {
		if len(prep.symbolParentsToReplace) > 0 {
			if _, err := doccodec.DeleteChunkedDocuments(st.RepoSymbols, prep.symbolParentsToReplace); err != nil {
				return fmt.Errorf("delete stale repo symbols: %w", err)
			}
		}
		if len(prep.symbolIDs) > 0 {
			if _, err := doccodec.InsertBatchJSON(st.RepoSymbols, prep.symbolIDs, prep.symbolDocs); err != nil {
				symbolParents := uniqueChildParents(prep.symbolIDs)
				if isInsertDuplicateOrphanError(err) && len(symbolParents) > 0 {
					if _, delErr := doccodec.DeleteChunkedDocuments(st.RepoSymbols, symbolParents); delErr != nil {
						return fmt.Errorf("delete orphaned repo symbols after exists conflict: %w", delErr)
					}
					if _, retryErr := doccodec.InsertBatchJSON(st.RepoSymbols, prep.symbolIDs, prep.symbolDocs); retryErr != nil {
						return fmt.Errorf("insert repo symbols batch (retry after orphan cleanup): %w", retryErr)
					}
				} else {
					return fmt.Errorf("insert repo symbols batch: %w", err)
				}
			}
		}
	}
	if len(prep.nativeEdgeUpdates) > 0 || len(prep.edgeParentsToReplace) > 0 {
		var replaceParents []string
		if len(prep.edgeParentsToReplace) > 0 {
			replaceParents = make([]string, len(prep.edgeParentsToReplace))
			for i, p := range prep.edgeParentsToReplace {
				replaceParents[i] = string(p)
			}
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(prep.nativeEdgeUpdates, replaceParents, nil); err != nil {
			return fmt.Errorf("write native code graph edges batch: %w", err)
		}
	}
	if len(prep.contractUpdates) > 0 {
		if err := st.ReplaceFileContractsBatch(prep.contractUpdates); err != nil {
			return fmt.Errorf("write http contracts batch: %w", err)
		}
	}
	if st.DocEdges != nil {
		if len(prep.docEdgeParentsToReplace) > 0 {
			if _, err := doccodec.DeleteChunkedDocuments(st.DocEdges, prep.docEdgeParentsToReplace); err != nil {
				return fmt.Errorf("delete stale doc edges: %w", err)
			}
		}
		if len(prep.docEdgeIDs) > 0 {
			if _, err := doccodec.InsertBatchJSON(st.DocEdges, prep.docEdgeIDs, prep.docEdgeDocs); err != nil {
				docEdgeParents := uniqueChildParents(prep.docEdgeIDs)
				if isInsertDuplicateOrphanError(err) && len(docEdgeParents) > 0 {
					if _, delErr := doccodec.DeleteChunkedDocuments(st.DocEdges, docEdgeParents); delErr != nil {
						return fmt.Errorf("delete orphaned doc edges after exists conflict: %w", delErr)
					}
					if _, retryErr := doccodec.InsertBatchJSON(st.DocEdges, prep.docEdgeIDs, prep.docEdgeDocs); retryErr != nil {
						return fmt.Errorf("insert doc edges batch (retry after orphan cleanup): %w", retryErr)
					}
				} else {
					return fmt.Errorf("insert doc edges batch: %w", err)
				}
			}
		}
	}
	if st.DocOutlines != nil {
		if len(prep.outlineParentsToDelete) > 0 {
			if _, err := st.DocOutlines.DeleteBatch(prep.outlineParentsToDelete); err != nil {
				return fmt.Errorf("delete stale doc outlines: %w", err)
			}
		}
		if len(prep.outlines) > 0 {
			if err := upsertDocOutlinesBatch(st, prep.outlines); err != nil {
				return err
			}
		}
	}
	filesIndexed := 0
	filesCleared := 0
	for _, m := range prep.metas {
		if m.ChunkCount > 0 {
			filesIndexed++
		} else if prev, hadPrev := existingMeta[m.Path]; hadPrev && prev.ChunkCount > 0 {
			// A previously indexed document lost all searchable chunks (e.g. replaced
			// with a scanned or corrupt PDF); report it as a deletion mutation so
			// watermarks, vector rebuilds, and daemon maintenance stay coherent.
			filesCleared++
		}
	}
	if err := upsertRepoFileMetasBatch(st, existingMeta, prep.metas); err != nil {
		return err
	}
	stats.ChunksWritten += len(prep.ids)
	stats.SymbolsWritten += len(prep.symbolIDs)
	stats.EdgesWritten += prep.edgesWritten
	stats.FilesIndexed += filesIndexed
	stats.FilesDeleted += filesCleared
	stats.OversizedEmbedTexts += prep.oversizedEmbedTexts
	return nil
}

func syncFileList(
	ctx context.Context,
	st *store.Store,
	repoRoot *os.Root,
	paths []string,
	allRepoFiles []string,
	existingMeta map[string]RepoFileMeta,
	stats *RepoSyncStats,
	opts RepoSyncOptions,
) error {
	cfg := st.Config()
	hasEmbedder := st.HasEmbedder() && !opts.SkipEmbeddings
	wantEmbedFP := ""
	if hasEmbedder {
		wantEmbedFP = cfg.Embedding.Fingerprint()
	}
	wantChunkCfg := cfg.ChunkConfigFingerprint()

	pipeCtx, pipeCancel := context.WithCancel(ctx)
	rawCh := make(chan repoRawBatch, 1)
	preparedCh := make(chan repoPreparedBatch, 1)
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
				prep := prepareRepoBatch(pipeCtx, st, raw, hasEmbedder)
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

	dirCache := newRepoDirRootCache()
	bundleReg := okf.DiscoverBundleRoots(paths, cfg.IsCorpus(), func(relIndexPath string) ([]byte, bool) {
		return readSafeRepoFileHeaderWithDirCache(repoRoot, relIndexPath, okf.MaxFrontmatterBytes+64, dirCache)
	})
	bundleFPs := buildOKFBundleFileFingerprints(paths, allRepoFiles, bundleReg)
	hasFullRepoFiles := len(allRepoFiles) > 0
	var readWG sync.WaitGroup
	defer func() {
		pipeCancel()
		readWG.Wait()
		dirCache.Close()
		closeRaw()
		wg.Wait()
	}()

	var batchParentsToReplace [][]byte
	var batchSymbolParentsToReplace [][]byte
	var batchEdgeParentsToReplace [][]byte
	var batchDocEdgeParentsToReplace [][]byte
	var batchOutlineParentsToDelete [][]byte
	var batchChunks []pendingChunk
	var batchSymbols []pendingSymbol
	var batchEdges []pendingEdge
	var batchContractUpdates map[string][]store.HTTPContract
	var batchDocEdges []pendingDocEdge
	var batchOutlines []pendingOutline
	batchNativeEdgeCount := 0
	batchRawBytes := 0
	var batchMetas []RepoFileMeta
	lastLogFiles := stats.FilesIndexed
	submittedBatches := 0
	appliedBatches := 0

	applyPrep := func(prep repoPreparedBatch) error {
		if err := applyPreparedRepoBatch(ctx, st, existingMeta, stats, prep); err != nil {
			return err
		}
		appliedBatches++
		if opts.ProgressFn != nil {
			opts.ProgressFn(stats.FilesIndexed+stats.FilesUnchanged+stats.FilesSkipped, len(paths))
		}
		if opts.Logf != nil && stats.FilesIndexed-lastLogFiles >= 2000 {
			lastLogFiles = stats.FilesIndexed
			opts.Logf("repo sync: indexed=%d unchanged=%d skipped=%d chunks=%d symbols=%d", stats.FilesIndexed, stats.FilesUnchanged, stats.FilesSkipped, stats.ChunksWritten, stats.SymbolsWritten)
		}
		return nil
	}

	invalidatedBase := false
	submitBatch := func() error {
		if len(batchChunks) == 0 && len(batchParentsToReplace) == 0 &&
			len(batchSymbols) == 0 && len(batchSymbolParentsToReplace) == 0 &&
			len(batchEdges) == 0 && len(batchEdgeParentsToReplace) == 0 &&
			len(batchContractUpdates) == 0 &&
			len(batchDocEdges) == 0 && len(batchDocEdgeParentsToReplace) == 0 &&
			len(batchOutlines) == 0 && len(batchOutlineParentsToDelete) == 0 && len(batchMetas) == 0 {
			return nil
		}
		if !invalidatedBase {
			if err := invalidateRepoBaseClean(st); err != nil {
				return err
			}
			invalidatedBase = true
		}
		// Transfer ownership of freshly allocated slices to the worker.
		raw := repoRawBatch{
			parentsToReplace:        batchParentsToReplace,
			symbolParentsToReplace:  batchSymbolParentsToReplace,
			edgeParentsToReplace:    batchEdgeParentsToReplace,
			docEdgeParentsToReplace: batchDocEdgeParentsToReplace,
			outlineParentsToDelete:  batchOutlineParentsToDelete,
			chunks:                  batchChunks,
			symbols:                 batchSymbols,
			edges:                   batchEdges,
			contractUpdates:         batchContractUpdates,
			docEdges:                batchDocEdges,
			outlines:                batchOutlines,
			metas:                   batchMetas,
		}
		batchParentsToReplace = nil
		batchSymbolParentsToReplace = nil
		batchEdgeParentsToReplace = nil
		batchDocEdgeParentsToReplace = nil
		batchOutlineParentsToDelete = nil
		batchChunks = nil
		batchSymbols = nil
		batchEdges = nil
		batchContractUpdates = nil
		batchDocEdges = nil
		batchOutlines = nil
		batchNativeEdgeCount = 0
		batchRawBytes = 0
		batchMetas = nil

		if !hasEmbedder {
			submittedBatches++
			return applyPrep(prepareRepoBatch(ctx, st, raw, false))
		}

		for {
			select {
			case prep, ok := <-preparedCh:
				if !ok {
					if err := ctx.Err(); err != nil {
						return err
					}
					return errors.New("repo ingest worker terminated unexpectedly")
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
					return errors.New("repo ingest worker terminated unexpectedly")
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

	var staleToDelete []string
	markStaleIfHadPrev := func(norm string) {
		if _, hadPrev := existingMeta[norm]; hadPrev {
			staleToDelete = append(staleToDelete, norm)
		}
	}

	hasSymbols := st.RepoSymbols != nil
	hasEdges := st.RepoEdges != nil
	hasDocEdges := st.DocEdges != nil
	var prevMetaSnap map[string]RepoFileMeta
	if len(existingMeta) > 0 {
		prevMetaSnap = maps.Clone(existingMeta)
	}

	maxWorkers := min(4, max(1, runtime.NumCPU()/2))
	if len(paths) < 256 {
		maxWorkers = min(maxWorkers, 2)
	}
	numWorkers := min(runtime.GOMAXPROCS(0), maxWorkers)

	pdfExtractor := opts.PDFExtractor
	pageOCR := opts.PageOCR
	if pdfExtractor == nil && cfg.EffectiveIndexPDFs() {
		pdfExtractor = extract.NewDefaultExtractor(cfg.EffectivePDFExtractor())
		if pageOCR == nil {
			pageOCR = buildDefaultPageOCR(cfg)
		}
	}
	// One limit for the whole run: if the OCR backend is down, the remaining
	// PDFs keep their own text and are read again later.
	pageOCR = extract.LimitOCROutage(pageOCR)
	now := opts.now
	richDocExtractor := opts.RichDocExtractor
	if richDocExtractor == nil {
		richDocExtractor = &extract.RichDocExtractor{
			MaxInputBytes: cfg.EffectiveMaxDocBytes(),
		}
	}
	pdfSem := make(chan struct{}, min(2, max(1, numWorkers)))

	type processedRepoFile struct {
		norm                   string
		skipped                bool
		unchanged              bool
		symbolsOnly            bool
		metaOnly               bool
		markStale              bool
		parentToReplace        []byte
		symbolParentToReplace  []byte
		edgeParentToReplace    []byte
		docEdgeParentToReplace []byte
		deleteOutline          []byte
		chunks                 []pendingChunk
		symbols                []pendingSymbol
		edges                  []pendingEdge
		contracts              []store.HTTPContract
		replaceContracts       bool
		docEdges               []pendingDocEdge
		outline                *pendingOutline
		meta                   RepoFileMeta
		deferred               bool           // present content not indexed; the stored one stays
		oldText                bool           // the stored text belongs to other content
		pagesFailed            int            // pages OCR could not read in this sync
		note                   string         // why, for the log
		ocrPagesToSave         map[int]string // cached OCR page text for incomplete PDF retries
		ocrPagesSHA            string
		ocrPagesFP             string
		deleteOCRPages         bool
		err                    error
	}

	processOnePDF := func(norm, ext, lang string) processedRepoFile {
		info, raw, safeOK, tooLarge, err := readSafeRepoFileWithDirCache(repoRoot, norm, cfg.EffectiveMaxDocBytes(), dirCache)
		if !safeOK {
			return processedRepoFile{norm: norm, markStale: true}
		}
		if tooLarge {
			return processedRepoFile{norm: norm, skipped: true, markStale: true}
		}
		if err != nil {
			gone, prev := os.IsNotExist(err), prevMetaSnap[norm]
			waiting := !gone && prev.RetryDeferred
			return processedRepoFile{norm: norm, markStale: gone, deferred: waiting, oldText: waiting && prev.ChunkCount > 0}
		}
		if len(raw) == 0 {
			return processedRepoFile{norm: norm, skipped: true, markStale: true}
		}

		sum := sha256.Sum256(raw)
		shaHex := hex.EncodeToString(sum[:])
		var baseExtractorVersion, wantExtractorVersion string
		if pdfExtractor != nil {
			baseExtractorVersion = pdfExtractor.Version()
			wantExtractorVersion = extract.FormatExtractorVersionWithOCR(baseExtractorVersion, cfg.EffectivePDFOCR(), pageOCR)
		}
		wantExtractCfg := cfg.PDFExtractConfigFingerprint()
		prev, hadPrev := prevMetaSnap[norm]
		isSkippedQuality := prev.ChunkCount == 0 &&
			(prev.ExtractionQuality == "scanned_no_text" ||
				prev.ExtractionQuality == "truncated_no_text" ||
				prev.ExtractionQuality == pdfNoTextQuality ||
				prev.ExtractionQuality == pdfFailedQuality ||
				prev.ExtractionQuality == "corrupt_pdf")
		embedMatches := isSkippedQuality || !hasEmbedder || (prev.EmbedFingerprint != "" && cfg.Embedding.MatchesFingerprint(prev.EmbedFingerprint))
		chunkMatches := prev.ChunkConfig == "" || prev.ChunkConfig == wantChunkCfg
		extractorMatches := prev.ExtractorVersion != "" && prev.ExtractorVersion == wantExtractorVersion
		extractCfgMatches := prev.ExtractConfigFingerprint == wantExtractCfg
		docCitationsMatch := !hasDocEdges || isSkippedQuality || prev.DocCitationsVersion == DocCitationsVersion
		citationsBackfillOnly := false
		retryKey := pdfRetryKey(shaHex, wantExtractorVersion, wantExtractCfg, cfg.EffectivePDFOCRTimeout())
		oldText := hadPrev && prev.ChunkCount > 0 && prev.SHA256 != shaHex
		if hadPrev && prev.RetryDeferred && pdfRetryWaiting(prev, retryKey, now()) {
			return processedRepoFile{norm: norm, deferred: true, oldText: oldText}
		}
		// A better text from other settings stays until the retry is due.
		keptUntilRetry := prev.RetryAt > 0 && pdfRetryWaiting(prev, retryKey, now())
		matches := hadPrev && prev.SHA256 == shaHex && ((extractorMatches && extractCfgMatches) || keptUntilRetry) && embedMatches && chunkMatches &&
			(prev.ChunkCount > 0 || isSkippedQuality)
		if matches && !pdfRetryDue(prev, retryKey, now()) {
			// An incomplete read cannot renew the citations; its retry can.
			if docCitationsMatch || keptUntilRetry {
				if hasEmbedder && !isSkippedQuality && prev.EmbedFingerprint != wantEmbedFP {
					updatedMeta := prev
					updatedMeta.EmbedFingerprint = wantEmbedFP
					return processedRepoFile{norm: norm, unchanged: true, metaOnly: true, meta: updatedMeta}
				}
				return processedRepoFile{norm: norm, unchanged: true}
			}
			citationsBackfillOnly = true
		}

		select {
		case pdfSem <- struct{}{}:
			defer func() { <-pdfSem }()
		case <-pipeCtx.Done():
			return processedRepoFile{norm: norm, err: pipeCtx.Err()}
		}

		snapPath, snapErr := writeDocSnapshotTemp(raw, ".pdf")
		if snapErr != nil {
			return processedRepoFile{norm: norm, err: fmt.Errorf("create pdf snapshot %s: %w", norm, snapErr)}
		}
		defer func() { _ = os.Remove(snapPath) }()

		ocrFP := extract.OCRFingerprint(baseExtractorVersion, cfg.EffectivePDFOCR(), pageOCR)
		var knownOCRPages map[int]string
		if mayHavePDFOCRPages(prev) && ocrFP != "" {
			if cached, ok, loadErr := st.GetPDFOCRPages(norm, shaHex, ocrFP); loadErr == nil && ok {
				knownOCRPages = cached
			}
		}

		extOpts := extract.ExtractOptions{
			MaxPages:          cfg.EffectivePDFMaxPages(),
			MaxExtractedBytes: cfg.EffectivePDFMaxExtractedBytes(),
			OCRMode:           cfg.EffectivePDFOCR(),
			OCR:               pageOCR,
			OCRConcurrency:    cfg.EffectivePDFOCRConcurrency(),
			OCRMaxPages:       cfg.EffectivePDFOCRMaxPages(),
			OCRTimeout:        cfg.EffectivePDFOCRTimeout(),
			OCRCmd:            cfg.EffectivePDFOCRCmd(),
			KnownOCRPages:     knownOCRPages,
		}
		if prev.RetryKey == retryKey {
			extOpts.OCRAttempt = prev.RetryAttempts
		}
		doc, extErr := extract.SafeExtract(pipeCtx, pdfExtractor, snapPath, extOpts)
		if pipeCtx.Err() != nil {
			return processedRepoFile{norm: norm, err: pipeCtx.Err()}
		}

		parentID := store.EncodeParentID(norm)
		topDir, subDir := splitDirHierarchy(norm)
		updatedAt := info.ModTime().UTC().Unix()
		var replaceParent, deleteOutline, docEdgeReplace []byte
		if hadPrev && prev.ChunkCount > 0 {
			replaceParent = []byte(parentID)
			deleteOutline = []byte(parentID)
		}
		if hasDocEdges && hadPrev && (prev.DocEdgeCount > 0 || prev.DocCitationsVersion != "") {
			docEdgeReplace = []byte(parentID)
		}

		buildSkippedPDFMeta := func(quality string, pageCount int) processedRepoFile {
			meta := RepoFileMeta{
				Path:                     norm,
				SHA256:                   shaHex,
				SizeBytes:                info.Size(),
				ChunkCount:               0,
				Ext:                      ext,
				Lang:                     lang,
				TopDir:                   topDir,
				SubDir:                   subDir,
				UpdatedAt:                updatedAt,
				IndexedAt:                time.Now().UTC(),
				SkippedReason:            quality,
				ChunkConfig:              wantChunkCfg,
				PageCount:                pageCount,
				ExtractorVersion:         wantExtractorVersion,
				ExtractConfigFingerprint: wantExtractCfg,
				ExtractionQuality:        quality,
			}
			if hasSymbols {
				meta.SymbolsVersion = symbols.SymbolsVersion
			}
			if hasEdges {
				meta.EdgesVersion = symbols.EdgesVersion
			}
			if hasDocEdges {
				meta.DocCitationsVersion = DocCitationsVersion
			}
			skipReplaceParent := replaceParent
			skipDeleteOutline := deleteOutline
			skipDocEdgeReplace := docEdgeReplace
			if quality == "scanned_no_text" || quality == "corrupt_pdf" || quality == "truncated_no_text" ||
				quality == pdfNoTextQuality || quality == pdfFailedQuality {
				// Always purge any orphaned chunks/outlines/doc_edges on terminal skip outcomes,
				// even if previous RepoFilesMeta was missing after an earlier partial failure.
				skipReplaceParent = []byte(parentID)
				skipDeleteOutline = []byte(parentID)
				if hasDocEdges {
					skipDocEdgeReplace = []byte(parentID)
				}
			}
			return processedRepoFile{
				norm:                   norm,
				skipped:                true,
				metaOnly:               true,
				parentToReplace:        skipReplaceParent,
				docEdgeParentToReplace: skipDocEdgeReplace,
				deleteOutline:          skipDeleteOutline,
				meta:                   meta,
				deleteOCRPages:         mayHavePDFOCRPages(prev),
			}
		}

		// incomplete settles a read with failed pages or without a result. The
		// second value is the record to copy the retry fields from when the new
		// result is to be stored; then the first value is unused.
		incomplete := func(read pdfRead, giveUpQuality, cause string) (processedRepoFile, *RepoFileMeta) {
			decision, rec := decidePDFRead(prev, retryKey, shaHex, pdfStored{
				current:   embedMatches && chunkMatches,
				matches:   matches && docCitationsMatch,
				readPages: storedOCRReadPages(prev, cfg.EffectivePDFOCRMaxPages()),
			}, read, now())
			res := processedRepoFile{norm: norm, metaOnly: true, meta: rec, pagesFailed: read.failedPages, note: cause}
			switch decision {
			case pdfStore:
				if doc != nil && doc.OCRFailedPages > 0 && len(doc.OCRPageTexts) > 0 && ocrFP != "" && rec.RetryAt != pdfNoRetry {
					res.ocrPagesToSave, res.ocrPagesSHA, res.ocrPagesFP = doc.OCRPageTexts, shaHex, ocrFP
				} else if mayHavePDFOCRPages(prev) {
					res.deleteOCRPages = true
				}
				return res, &rec
			case pdfKeep:
				res.unchanged = true
				if rec.RetryAt == pdfNoRetry {
					// Settled for these settings, even if the chunks are older. All that
					// the unchanged test compares must match, or every sync reads again.
					res.meta.ExtractorVersion, res.meta.ExtractConfigFingerprint = wantExtractorVersion, wantExtractCfg
					if !docCitationsMatch {
						// The citations are older and need a complete read.
						res.meta.RetryAt = now().Add(pdfRetryWaits[len(pdfRetryWaits)-1]).Unix()
					}
				}
				if res.meta.RetryAt == pdfNoRetry {
					if mayHavePDFOCRPages(prev) {
						res.deleteOCRPages = true
					}
				} else if doc != nil && doc.OCRFailedPages > 0 && len(doc.OCRPageTexts) > 0 && ocrFP != "" && prev.SHA256 == shaHex {
					res.ocrPagesToSave, res.ocrPagesSHA, res.ocrPagesFP = doc.OCRPageTexts, shaHex, ocrFP
				}
			case pdfDefer:
				res.deferred, res.oldText = true, oldText
				if res.meta.RetryAt > 0 && doc != nil && doc.OCRFailedPages > 0 && len(doc.OCRPageTexts) > 0 && ocrFP != "" {
					res.ocrPagesToSave, res.ocrPagesSHA, res.ocrPagesFP = doc.OCRPageTexts, shaHex, ocrFP
				} else if prev.SHA256 != shaHex && mayHavePDFOCRPages(prev) {
					res.deleteOCRPages = true
				}
				// A PDF has no symbols or calls. Without this it would count as not
				// yet analysed, and the call graph would not be used.
				if hasSymbols {
					res.meta.SymbolsVersion = symbols.SymbolsVersion
				}
				if hasEdges {
					res.meta.EdgesVersion = symbols.EdgesVersion
				}
				if !hadPrev {
					res.meta.Path, res.meta.SizeBytes, res.meta.Ext, res.meta.Lang = norm, info.Size(), ext, lang
					res.meta.TopDir, res.meta.SubDir, res.meta.UpdatedAt = topDir, subDir, updatedAt
					res.meta.IndexedAt, res.meta.SkippedReason = now().UTC(), pdfDeferredReason
				}
			case pdfGiveUp:
				pageCount := 0
				if doc != nil {
					pageCount = doc.PageCount
				}
				res = buildSkippedPDFMeta(giveUpQuality, pageCount)
				res.deleteOCRPages = mayHavePDFOCRPages(prev)
				rec.OCRFailedPages = read.failedPages
				copyPDFRetry(&res.meta, rec) // a longer time limit starts over
				res.pagesFailed, res.note = read.failedPages, cause
			}
			return res, nil
		}
		readFrom := func(doc *extract.ExtractedDoc, noResult bool) pdfRead {
			return pdfRead{readPages: doc.OCRReadPages, failedPages: doc.OCRFailedPages, retryable: doc.OCRRetryablePages > 0, outage: doc.OCRUnavailable, noResult: noResult}
		}

		if extErr != nil {
			if citationsBackfillOnly && errors.Is(extErr, extract.ErrExtractorUnavailable) {
				return processedRepoFile{norm: norm, skipped: true, deferred: prev.RetryDeferred}
			}
			pageCount := 0
			if doc != nil {
				pageCount = doc.PageCount
			}
			switch {
			case errors.Is(extErr, extract.ErrExtractorUnavailable):
				// Preserve previously indexed chunks/outlines, and a file that waits for
				// its next attempt, if the extractor becomes temporarily unavailable.
				// If reading was switched off on purpose, nothing waits any more; the
				// kept attempt makes the file due when it is switched on again.
				off := cfg.EffectivePDFExtractor() == "off"
				if off && hadPrev && prev.ChunkCount > 0 && (prev.RetryDeferred || prev.RetryAt > 0) {
					rec := prev
					rec.RetryKey, rec.RetryAttempts, rec.RetryAt, rec.RetryDeferred = "", max(1, prev.RetryAttempts), pdfNoRetry, false
					return processedRepoFile{norm: norm, unchanged: true, metaOnly: true, meta: rec, oldText: oldText}
				}
				if oldText && !off {
					// Like an OCR backend that is down: not an attempt.
					res, _ := incomplete(pdfRead{outage: true, noResult: true}, pdfFailedQuality, extErr.Error())
					return res
				}
				if prev.RetryDeferred && prev.SHA256 == shaHex && prev.ChunkCount > 0 && embedMatches && chunkMatches {
					// The file was changed back: its stored text is current again.
					rec := prev
					rec.RetryKey, rec.RetryAttempts, rec.RetryAt, rec.RetryDeferred = "", 0, pdfNoRetry, false
					if prev.OCRFailedPages > 0 {
						rec.RetryKey, rec.RetryAt = retryKey, now().Add(pdfOutageWait).Unix()
					}
					return processedRepoFile{norm: norm, unchanged: true, metaOnly: true, meta: rec}
				}
				if hadPrev && (prev.ChunkCount > 0 || (prev.RetryDeferred && !off)) {
					return processedRepoFile{norm: norm, skipped: true, deferred: prev.RetryDeferred, oldText: oldText}
				}
				return buildSkippedPDFMeta("extractor_unavailable", pageCount)
			case errors.Is(extErr, extract.ErrScannedNoText):
				return buildSkippedPDFMeta("scanned_no_text", pageCount)
			case errors.Is(extErr, extract.ErrTruncatedNoText):
				return buildSkippedPDFMeta("truncated_no_text", pageCount)
			case errors.Is(extErr, extract.ErrCorruptPDF):
				return buildSkippedPDFMeta("corrupt_pdf", pageCount)
			case errors.Is(extErr, extract.ErrOCRRecursionGuard):
				// A wrong setup, not a bad file: nothing could be read correctly.
				return processedRepoFile{norm: norm, err: fmt.Errorf("extract pdf %s: %w", norm, extErr)}
			case errors.Is(extErr, extract.ErrOCRTransient) && doc != nil && doc.OCRFailedPages > 0:
				res, _ := incomplete(readFrom(doc, true), pdfNoTextQuality, extErr.Error())
				return res
			default:
				// One file that cannot be extracted costs that file, not the sync.
				res, _ := incomplete(pdfRead{retryable: true, noResult: true}, pdfFailedQuality, extErr.Error())
				return res
			}
		}
		if doc == nil {
			return buildSkippedPDFMeta("scanned_no_text", 0)
		}
		if citationsBackfillOnly && doc.OCRFailedPages == 0 && prev.OCRFailedPages == 0 {
			// Backfill doc_edges + doc_outlines.doc_ids without re-chunking or re-embedding!
			docTitle := doc.Title
			if docTitle == "" {
				docTitle = prev.DocTitle
			}
			selfIDs, docEdges := ExtractDocCitations(norm, docTitle, DocCitationPagesFromExtracted(doc))
			fileDocEdges, deErr := buildPendingDocEdgeDocs(parentID, docEdges)
			if deErr != nil {
				return processedRepoFile{norm: norm, err: deErr}
			}
			updatedOutline, uoErr := updateExistingOutlineDocIDs(st, parentID, norm, docTitle, selfIDs)
			if uoErr != nil {
				return processedRepoFile{norm: norm, err: uoErr}
			}
			updatedMeta := prev
			if hasEmbedder && !isSkippedQuality && updatedMeta.EmbedFingerprint != wantEmbedFP {
				updatedMeta.EmbedFingerprint = wantEmbedFP
			}
			updatedMeta.DocCitationsVersion = DocCitationsVersion
			updatedMeta.DocEdgeCount = len(docEdges)
			return processedRepoFile{
				norm:                   norm,
				metaOnly:               true,
				docEdgeParentToReplace: docEdgeReplace,
				docEdges:               fileDocEdges,
				outline:                updatedOutline,
				meta:                   updatedMeta,
			}
		}
		if doc.ExtractorVersion == "" {
			doc.ExtractorVersion = wantExtractorVersion
		}
		var retryRec *RepoFileMeta
		var ocrPagesToSave map[int]string
		var ocrPagesSHA, ocrPagesFP string
		deleteOCRPages := mayHavePDFOCRPages(prev)
		if doc.OCRFailedPages > 0 {
			var res processedRepoFile
			if res, retryRec = incomplete(readFrom(doc, false), pdfNoTextQuality, doc.OCRError); retryRec == nil {
				return res
			}
			ocrPagesToSave, ocrPagesSHA, ocrPagesFP = res.ocrPagesToSave, res.ocrPagesSHA, res.ocrPagesFP
			deleteOCRPages = res.deleteOCRPages
		}
		pdfRes, chunkErr := ChunkExtractedPDF(parentID, norm, doc, cfg)
		if chunkErr != nil {
			return processedRepoFile{norm: norm, err: chunkErr}
		}
		if pdfRes == nil || len(pdfRes.Chunks) == 0 {
			if doc.OCRFailedPages > 0 {
				res, _ := incomplete(readFrom(doc, true), pdfNoTextQuality, doc.OCRError)
				return res
			}
			if doc.Truncated {
				return buildSkippedPDFMeta("truncated_no_text", doc.PageCount)
			}
			return buildSkippedPDFMeta("scanned_no_text", doc.PageCount)
		}

		fileChunks := make([]pendingChunk, 0, len(pdfRes.Chunks))
		for _, ch := range pdfRes.Chunks {
			cdoc := repoChunkDoc{
				ID:           ch.Chunk.ID,
				Path:         norm,
				Title:        pdfRes.Title,
				Heading:      ch.Heading,
				Body:         ch.Chunk.Text,
				ChunkParent:  ch.Chunk.ParentID,
				ChunkOrdinal: ch.Chunk.Ordinal,
				ChunkKind:    chunking.KindChunk,
				Meta: repoChunkMeta{
					TopDir:       topDir,
					SubDir:       subDir,
					Ext:          ext,
					Lang:         lang,
					StartLine:    ch.StartLine,
					EndLine:      ch.EndLine,
					SHA256:       shaHex,
					SizeBytes:    info.Size(),
					ChunkCount:   len(pdfRes.Chunks),
					UpdatedAt:    updatedAt,
					MediaKind:    "pdf",
					StartPage:    ch.StartPage,
					EndPage:      ch.EndPage,
					PageLabel:    ch.PageLabel,
					BBox:         ch.BBox,
					Author:       pdfRes.Author,
					IsReferences: ch.IsReferences,
				},
			}
			docRaw, mErr := jsoncodec.Marshal(&cdoc)
			if mErr != nil {
				return processedRepoFile{norm: norm, err: mErr}
			}
			var embedText []byte
			if hasEmbedder {
				embedText = ch.EmbedText
			}
			fileChunks = append(fileChunks, pendingChunk{
				id:       []byte(ch.Chunk.ID),
				docRaw:   docRaw,
				bodyText: embedText,
			})
		}

		var fileDocEdges []pendingDocEdge
		if hasDocEdges {
			selfIDs, docEdges := ExtractDocCitations(norm, pdfRes.Title, DocCitationPagesFromExtracted(doc))
			pdfRes.Outline.DocIDs = selfIDs
			var deErr error
			fileDocEdges, deErr = buildPendingDocEdgeDocs(parentID, docEdges)
			if deErr != nil {
				return processedRepoFile{norm: norm, err: deErr}
			}
		}

		outlineRaw, oErr := jsoncodec.Marshal(pdfRes.Outline)
		if oErr != nil {
			return processedRepoFile{norm: norm, err: oErr}
		}
		quality := doc.ExtractionQuality
		if quality == "" {
			quality = "high"
		}
		complexPages := doc.ComplexPageCount
		if complexPages == 0 {
			for _, p := range doc.Pages {
				if p.Complex {
					complexPages++
				}
			}
		}
		meta := RepoFileMeta{
			Path:                     norm,
			SHA256:                   shaHex,
			SizeBytes:                info.Size(),
			ChunkCount:               len(fileChunks),
			Ext:                      ext,
			Lang:                     lang,
			TopDir:                   topDir,
			SubDir:                   subDir,
			UpdatedAt:                updatedAt,
			IndexedAt:                time.Now().UTC(),
			EmbedFingerprint:         wantEmbedFP,
			ChunkConfig:              wantChunkCfg,
			DocTitle:                 pdfRes.Title,
			DocAuthor:                pdfRes.Author,
			PageCount:                pdfRes.Outline.PageCount,
			ExtractorVersion:         doc.ExtractorVersion,
			ExtractConfigFingerprint: wantExtractCfg,
			ExtractionQuality:        quality,
			ComplexPageCount:         complexPages,
			OutlineCount:             len(pdfRes.Outline.Outline),
		}
		if hasSymbols {
			meta.SymbolsVersion = symbols.SymbolsVersion
		}
		if hasEdges {
			meta.EdgesVersion = symbols.EdgesVersion
		}
		if hasDocEdges {
			meta.DocCitationsVersion = DocCitationsVersion
			meta.DocEdgeCount = len(fileDocEdges)
		}
		meta.OCRReadPages = doc.OCRReadPages
		if retryRec != nil {
			copyPDFRetry(&meta, *retryRec)
		}
		return processedRepoFile{
			norm:                   norm,
			parentToReplace:        replaceParent,
			docEdgeParentToReplace: docEdgeReplace,
			chunks:                 fileChunks,
			docEdges:               fileDocEdges,
			outline: &pendingOutline{
				id:     []byte(parentID),
				docRaw: outlineRaw,
			},
			meta:           meta,
			pagesFailed:    doc.OCRFailedPages,
			note:           doc.OCRError,
			ocrPagesToSave: ocrPagesToSave,
			ocrPagesSHA:    ocrPagesSHA,
			ocrPagesFP:     ocrPagesFP,
			deleteOCRPages: deleteOCRPages,
		}
	}

	processOneRichDoc := func(norm, ext, lang string) processedRepoFile {
		info, raw, safeOK, tooLarge, err := readSafeRepoFileWithDirCache(repoRoot, norm, cfg.EffectiveMaxDocBytes(), dirCache)
		if !safeOK {
			return processedRepoFile{norm: norm, markStale: true}
		}
		if tooLarge {
			return processedRepoFile{norm: norm, skipped: true, markStale: true}
		}
		if err != nil {
			return processedRepoFile{norm: norm, markStale: os.IsNotExist(err)}
		}

		sum := sha256.Sum256(raw)
		shaHex := hex.EncodeToString(sum[:])
		wantExtractorVersion := richDocExtractor.Version()
		wantExtractCfg := cfg.RichDocExtractConfigFingerprint()
		prev, hadPrev := prevMetaSnap[norm]
		isSkippedQuality := prev.ChunkCount == 0 &&
			(prev.ExtractionQuality == "richdoc_corrupt" ||
				prev.ExtractionQuality == "richdoc_encrypted" ||
				prev.ExtractionQuality == "richdoc_empty" ||
				prev.ExtractionQuality == "richdoc_limit_exceeded")
		embedMatches := isSkippedQuality || !hasEmbedder || (prev.EmbedFingerprint != "" && cfg.Embedding.MatchesFingerprint(prev.EmbedFingerprint))
		chunkMatches := prev.ChunkConfig == "" || prev.ChunkConfig == wantChunkCfg
		extractorMatches := prev.ExtractorVersion != "" && prev.ExtractorVersion == wantExtractorVersion
		extractCfgMatches := prev.ExtractConfigFingerprint == wantExtractCfg
		docCitationsMatch := !hasDocEdges || isSkippedQuality || prev.DocCitationsVersion == DocCitationsVersion
		citationsBackfillOnly := false
		if hadPrev && prev.SHA256 == shaHex && extractorMatches && extractCfgMatches && embedMatches && chunkMatches &&
			(prev.ChunkCount > 0 || isSkippedQuality) {
			if docCitationsMatch {
				if hasEmbedder && !isSkippedQuality && prev.EmbedFingerprint != wantEmbedFP {
					updatedMeta := prev
					updatedMeta.EmbedFingerprint = wantEmbedFP
					return processedRepoFile{norm: norm, unchanged: true, metaOnly: true, meta: updatedMeta}
				}
				return processedRepoFile{norm: norm, unchanged: true}
			}
			citationsBackfillOnly = true
		}

		parentID := store.EncodeParentID(norm)
		topDir, subDir := splitDirHierarchy(norm)
		updatedAt := info.ModTime().UTC().Unix()
		var replaceParent, symReplace, edgeReplace, docEdgeReplace, deleteOutline []byte
		if hadPrev && prev.ChunkCount > 0 {
			replaceParent = []byte(parentID)
			deleteOutline = []byte(parentID)
		}
		if hasSymbols && hadPrev && (prev.SymbolCount > 0 || prev.SymbolsVersion != "") {
			symReplace = []byte(parentID)
		}
		if hasEdges && hadPrev && (prev.EdgeCount > 0 || prev.EdgesVersion != "") {
			edgeReplace = []byte(parentID)
		}
		if hasDocEdges && hadPrev && (prev.DocEdgeCount > 0 || prev.DocCitationsVersion != "") {
			docEdgeReplace = []byte(parentID)
		}

		buildSkippedRichDocMeta := func(quality string, pageCount int) processedRepoFile {
			meta := RepoFileMeta{
				Path:                     norm,
				SHA256:                   shaHex,
				SizeBytes:                info.Size(),
				ChunkCount:               0,
				Ext:                      ext,
				Lang:                     lang,
				TopDir:                   topDir,
				SubDir:                   subDir,
				UpdatedAt:                updatedAt,
				IndexedAt:                time.Now().UTC(),
				SkippedReason:            quality,
				ChunkConfig:              wantChunkCfg,
				PageCount:                pageCount,
				ExtractorVersion:         wantExtractorVersion,
				ExtractConfigFingerprint: wantExtractCfg,
				ExtractionQuality:        quality,
			}
			if hasSymbols {
				meta.SymbolsVersion = symbols.SymbolsVersion
			}
			if hasEdges {
				meta.EdgesVersion = symbols.EdgesVersion
			}
			if hasDocEdges {
				meta.DocCitationsVersion = DocCitationsVersion
			}
			var skipDocEdgeReplace []byte
			if hasDocEdges {
				skipDocEdgeReplace = []byte(parentID)
			}
			return processedRepoFile{
				norm:                   norm,
				skipped:                true,
				metaOnly:               true,
				parentToReplace:        []byte(parentID),
				symbolParentToReplace:  symReplace,
				edgeParentToReplace:    edgeReplace,
				docEdgeParentToReplace: skipDocEdgeReplace,
				deleteOutline:          []byte(parentID),
				meta:                   meta,
			}
		}

		if len(raw) == 0 {
			return buildSkippedRichDocMeta("richdoc_empty", 0)
		}

		snapExt := "." + strings.TrimPrefix(strings.ToLower(strings.TrimSpace(ext)), ".")
		if snapExt == "." {
			snapExt = "." + strings.ToLower(strings.TrimSpace(lang))
		}
		snapPath, snapErr := writeDocSnapshotTemp(raw, snapExt)
		if snapErr != nil {
			return processedRepoFile{norm: norm, err: fmt.Errorf("create richdoc snapshot %s: %w", norm, snapErr)}
		}
		defer func() { _ = os.Remove(snapPath) }()

		extOpts := extract.ExtractOptions{
			MaxPages:          cfg.EffectivePDFMaxPages(),
			MaxExtractedBytes: cfg.EffectivePDFMaxExtractedBytes(),
		}
		doc, extErr := extract.SafeExtract(pipeCtx, richDocExtractor, snapPath, extOpts)
		if pipeCtx.Err() != nil {
			return processedRepoFile{norm: norm, err: pipeCtx.Err()}
		}
		if extErr != nil {
			pageCount := 0
			if doc != nil {
				pageCount = doc.PageCount
			}
			switch {
			case errors.Is(extErr, extract.ErrEncryptedRichDoc):
				return buildSkippedRichDocMeta("richdoc_encrypted", pageCount)
			case errors.Is(extErr, extract.ErrRichDocLimitExceeded):
				return buildSkippedRichDocMeta("richdoc_limit_exceeded", pageCount)
			case errors.Is(extErr, extract.ErrEmptyRichDoc), errors.Is(extErr, extract.ErrScannedNoText), errors.Is(extErr, extract.ErrTruncatedNoText):
				return buildSkippedRichDocMeta("richdoc_empty", pageCount)
			case errors.Is(extErr, extract.ErrCorruptRichDoc), errors.Is(extErr, extract.ErrCorruptPDF):
				return buildSkippedRichDocMeta("richdoc_corrupt", pageCount)
			default:
				return processedRepoFile{norm: norm, err: fmt.Errorf("extract richdoc %s: %w", norm, extErr)}
			}
		}
		if doc == nil {
			return buildSkippedRichDocMeta("richdoc_empty", 0)
		}
		if citationsBackfillOnly {
			docTitle := doc.Title
			if docTitle == "" {
				docTitle = prev.DocTitle
			}
			selfIDs, docEdges := ExtractDocCitations(norm, docTitle, DocCitationPagesFromExtracted(doc))
			fileDocEdges, deErr := buildPendingDocEdgeDocs(parentID, docEdges)
			if deErr != nil {
				return processedRepoFile{norm: norm, err: deErr}
			}
			updatedOutline, uoErr := updateExistingOutlineDocIDs(st, parentID, norm, docTitle, selfIDs)
			if uoErr != nil {
				return processedRepoFile{norm: norm, err: uoErr}
			}
			updatedMeta := prev
			if hasEmbedder && !isSkippedQuality && updatedMeta.EmbedFingerprint != wantEmbedFP {
				updatedMeta.EmbedFingerprint = wantEmbedFP
			}
			updatedMeta.DocCitationsVersion = DocCitationsVersion
			updatedMeta.DocEdgeCount = len(docEdges)
			return processedRepoFile{
				norm:                   norm,
				metaOnly:               true,
				docEdgeParentToReplace: docEdgeReplace,
				docEdges:               fileDocEdges,
				outline:                updatedOutline,
				meta:                   updatedMeta,
			}
		}
		if doc.ExtractorVersion == "" {
			doc.ExtractorVersion = wantExtractorVersion
		}
		docRes, chunkErr := ChunkStructuredDocument(parentID, norm, doc, cfg)
		if chunkErr != nil {
			return processedRepoFile{norm: norm, err: chunkErr}
		}
		if docRes == nil || len(docRes.Chunks) == 0 {
			return buildSkippedRichDocMeta("richdoc_empty", doc.PageCount)
		}

		mediaKind := strings.ToLower(strings.TrimSpace(lang))
		if mediaKind == "" {
			mediaKind = strings.ToLower(strings.TrimSpace(ext))
		}
		fileChunks := make([]pendingChunk, 0, len(docRes.Chunks))
		for _, ch := range docRes.Chunks {
			cdoc := repoChunkDoc{
				ID:           ch.Chunk.ID,
				Path:         norm,
				Title:        docRes.Title,
				Heading:      ch.Heading,
				Body:         ch.Chunk.Text,
				ChunkParent:  ch.Chunk.ParentID,
				ChunkOrdinal: ch.Chunk.Ordinal,
				ChunkKind:    chunking.KindChunk,
				Meta: repoChunkMeta{
					TopDir:       topDir,
					SubDir:       subDir,
					Ext:          ext,
					Lang:         lang,
					StartLine:    ch.StartLine,
					EndLine:      ch.EndLine,
					SHA256:       shaHex,
					SizeBytes:    info.Size(),
					ChunkCount:   len(docRes.Chunks),
					UpdatedAt:    updatedAt,
					MediaKind:    mediaKind,
					StartPage:    ch.StartPage,
					EndPage:      ch.EndPage,
					PageLabel:    ch.PageLabel,
					BBox:         ch.BBox,
					Author:       docRes.Author,
					IsReferences: ch.IsReferences,
				},
			}
			docRaw, mErr := jsoncodec.Marshal(&cdoc)
			if mErr != nil {
				return processedRepoFile{norm: norm, err: mErr}
			}
			var embedText []byte
			if hasEmbedder {
				embedText = ch.EmbedText
			}
			fileChunks = append(fileChunks, pendingChunk{
				id:       []byte(ch.Chunk.ID),
				docRaw:   docRaw,
				bodyText: embedText,
			})
		}

		var fileDocEdges []pendingDocEdge
		if hasDocEdges {
			selfIDs, docEdges := ExtractDocCitations(norm, docRes.Title, DocCitationPagesFromExtracted(doc))
			docRes.Outline.DocIDs = selfIDs
			var deErr error
			fileDocEdges, deErr = buildPendingDocEdgeDocs(parentID, docEdges)
			if deErr != nil {
				return processedRepoFile{norm: norm, err: deErr}
			}
		}

		outlineRaw, oErr := jsoncodec.Marshal(docRes.Outline)
		if oErr != nil {
			return processedRepoFile{norm: norm, err: oErr}
		}
		quality := doc.ExtractionQuality
		if quality == "" {
			quality = "richdoc_ok"
		}
		meta := RepoFileMeta{
			Path:                     norm,
			SHA256:                   shaHex,
			SizeBytes:                info.Size(),
			ChunkCount:               len(fileChunks),
			Ext:                      ext,
			Lang:                     lang,
			TopDir:                   topDir,
			SubDir:                   subDir,
			UpdatedAt:                updatedAt,
			IndexedAt:                time.Now().UTC(),
			EmbedFingerprint:         wantEmbedFP,
			ChunkConfig:              wantChunkCfg,
			DocTitle:                 docRes.Title,
			DocAuthor:                docRes.Author,
			PageCount:                docRes.Outline.PageCount,
			ExtractorVersion:         doc.ExtractorVersion,
			ExtractConfigFingerprint: wantExtractCfg,
			ExtractionQuality:        quality,
			OutlineCount:             len(docRes.Outline.Outline),
		}
		if hasSymbols {
			meta.SymbolsVersion = symbols.SymbolsVersion
		}
		if hasEdges {
			meta.EdgesVersion = symbols.EdgesVersion
		}
		if hasDocEdges {
			meta.DocCitationsVersion = DocCitationsVersion
			meta.DocEdgeCount = len(fileDocEdges)
		}
		_ = deleteOutline
		return processedRepoFile{
			norm:                   norm,
			parentToReplace:        replaceParent,
			symbolParentToReplace:  symReplace,
			edgeParentToReplace:    edgeReplace,
			docEdgeParentToReplace: docEdgeReplace,
			chunks:                 fileChunks,
			docEdges:               fileDocEdges,
			outline: &pendingOutline{
				id:     []byte(parentID),
				docRaw: outlineRaw,
			},
			meta: meta,
		}
	}

	processOneFile := func(norm string) processedRepoFile {
		ext, lang, include, _ := cfg.ClassifyRepoFile(norm)
		if !include {
			return processedRepoFile{norm: norm, skipped: true, markStale: true}
		}
		if lang == "pdf" {
			return processOnePDF(norm, ext, lang)
		}
		if isRichDocDispatch(lang, cfg) {
			return processOneRichDoc(norm, ext, lang)
		}
		info, raw, safeOK, tooLarge, err := readSafeRepoFileWithDirCache(repoRoot, norm, cfg.MaxFileBytes, dirCache)
		if !safeOK {
			return processedRepoFile{norm: norm, markStale: true}
		}
		if tooLarge {
			return processedRepoFile{norm: norm, skipped: true, markStale: true}
		}
		if err != nil {
			return processedRepoFile{norm: norm, markStale: os.IsNotExist(err)}
		}
		if len(bytes.TrimSpace(raw)) == 0 || config.LooksBinary(raw) {
			return processedRepoFile{norm: norm, skipped: true, markStale: true}
		}
		sum := sha256.Sum256(raw)
		shaHex := hex.EncodeToString(sum[:])
		prev, hadPrev := prevMetaSnap[norm]
		embedMatches := !hasEmbedder || (prev.EmbedFingerprint != "" && cfg.Embedding.MatchesFingerprint(prev.EmbedFingerprint))
		chunkMatches := prev.ChunkConfig == "" || prev.ChunkConfig == wantChunkCfg
		richDocCleared := prev.ExtractorVersion == "" && prev.ExtractConfigFingerprint == ""
		wantSymVer := symbols.SymbolsVersionForLang(lang, norm)
		wantEdgeVer := symbols.EdgesVersionForLang(lang, norm)
		symbolsMatch := !hasSymbols || prev.SymbolsVersion == wantSymVer
		edgesMatch := !hasEdges || prev.EdgesVersion == wantEdgeVer
		contractsMatch := prev.ContractsVersion == contracts.ContractsVersion
		wantDocCitations := hasDocEdges && shouldExtractDocCitationsForTextFile(cfg, ext, lang)
		docCitationsMatch := !wantDocCitations || prev.DocCitationsVersion == DocCitationsVersion
		inBundle := false
		var bundleInfo okf.BundleInfo
		if lang == "markdown" {
			inBundle, bundleInfo = bundleReg.BundleForPath(norm)
		}
		isOKFManaged := lang == "markdown" && (inBundle || okf.HasLeadingFrontmatterDelimiter(raw))
		wantOKFVer := ""
		wantOKFBundleCtx := ""
		if isOKFManaged {
			wantOKFVer = okf.ExtractVersion
			fpRoot := ""
			if inBundle {
				fpRoot = bundleInfo.Root
			}
			wantOKFBundleCtx = okfBundleContextKey(inBundle, bundleInfo, bundleFPs[fpRoot])
		}
		okfMatches := prev.OKFVersion == wantOKFVer && okfBundleContextMatches(prev.OKFBundleContext, wantOKFBundleCtx, hasFullRepoFiles)
		if hadPrev && prev.SHA256 == shaHex && prev.ChunkCount > 0 && embedMatches && chunkMatches && richDocCleared && okfMatches {
			if symbolsMatch && edgesMatch && contractsMatch && docCitationsMatch {
				if hasEmbedder && prev.EmbedFingerprint != wantEmbedFP {
					updatedMeta := prev
					updatedMeta.EmbedFingerprint = wantEmbedFP
					return processedRepoFile{norm: norm, unchanged: true, metaOnly: true, meta: updatedMeta}
				}
				return processedRepoFile{norm: norm, unchanged: true}
			}
			// Automatic one-time symbol/edge/contract/doc-citation backfill for outdated stores:
			// preserve existing repo_chunks and embeddings without re-embedding.
			parentID := store.EncodeParentID(norm)
			topDir, _ := splitDirHierarchy(norm)
			wantSym := hasSymbols && !symbolsMatch
			wantEdg := hasEdges && !edgesMatch
			wantCtr := !contractsMatch
			fileSymbols, fileEdges, fileContracts, symErr := buildPendingSymbolAndEdgeDocs(parentID, norm, topDir, lang, raw, wantSym, wantEdg, wantCtr)
			if symErr != nil {
				return processedRepoFile{norm: norm, err: symErr}
			}
			var symReplace, edgeReplace, docEdgeReplace, deleteOutline []byte
			if wantSym && (prev.SymbolCount > 0 || prev.SymbolsVersion != "") {
				symReplace = []byte(parentID)
			}
			if wantEdg && (prev.EdgeCount > 0 || prev.EdgesVersion != "") {
				edgeReplace = []byte(parentID)
			}
			replaceContracts := wantCtr
			var fileDocEdges []pendingDocEdge
			var textOutline *pendingOutline
			updatedMeta := prev
			if hasEmbedder && updatedMeta.EmbedFingerprint != wantEmbedFP {
				updatedMeta.EmbedFingerprint = wantEmbedFP
			}
			if wantSym {
				updatedMeta.SymbolsVersion = wantSymVer
				updatedMeta.SymbolCount = len(fileSymbols)
			}
			if wantEdg {
				edgeCount := 0
				for _, pe := range fileEdges {
					edgeCount += len(pe.edges)
				}
				updatedMeta.EdgesVersion = wantEdgeVer
				updatedMeta.EdgeCount = edgeCount
			}
			if wantCtr {
				updatedMeta.ContractsVersion = contracts.ContractsVersion
				updatedMeta.ContractCount = len(fileContracts)
			}
			if wantDocCitations && !docCitationsMatch {
				text := string(raw)
				if !utf8.ValidString(text) {
					text = strings.ToValidUTF8(text, " ")
				}
				title := sanitizeUTF8(extractDocumentTitle(norm, lang, text))
				selfIDs, docEdges := ExtractDocCitations(norm, title, []DocCitationPage{{PageNum: 1, Text: text}})
				var deErr error
				fileDocEdges, deErr = buildPendingDocEdgeDocs(parentID, docEdges)
				if deErr != nil {
					return processedRepoFile{norm: norm, err: deErr}
				}
				if prev.DocEdgeCount > 0 || prev.DocCitationsVersion != "" {
					docEdgeReplace = []byte(parentID)
				}
				if st.DocOutlines != nil {
					if len(selfIDs) > 0 {
						rec := DocOutlineRecord{
							Path:     norm,
							DocTitle: title,
							DocIDs:   selfIDs,
						}
						rawOutline, oErr := jsoncodec.Marshal(rec)
						if oErr != nil {
							return processedRepoFile{norm: norm, err: oErr}
						}
						textOutline = &pendingOutline{id: []byte(parentID), docRaw: rawOutline}
					} else if prev.DocCitationsVersion != "" {
						deleteOutline = []byte(parentID)
					}
				}
				updatedMeta.DocCitationsVersion = DocCitationsVersion
				updatedMeta.DocEdgeCount = len(docEdges)
			}
			return processedRepoFile{
				norm:                   norm,
				symbolsOnly:            true,
				symbolParentToReplace:  symReplace,
				edgeParentToReplace:    edgeReplace,
				docEdgeParentToReplace: docEdgeReplace,
				deleteOutline:          deleteOutline,
				symbols:                fileSymbols,
				edges:                  fileEdges,
				contracts:              fileContracts,
				replaceContracts:       replaceContracts,
				docEdges:               fileDocEdges,
				outline:                textOutline,
				meta:                   updatedMeta,
			}
		}

		text := string(raw)
		okfRaw := raw
		if !utf8.ValidString(text) {
			text = strings.ToValidUTF8(text, " ")
			okfRaw = []byte(text)
		}
		var parsedOKF *okf.ParsedDocument
		if isOKFManaged {
			parsedOKF = okf.ParseDocument(norm, bundleInfo.Root, okfRaw)
		}
		chunkText := text
		bodyByteOffset := 0
		if parsedOKF != nil && parsedOKF.HasFrontmatter && parsedOKF.FrontmatterErr == nil {
			bodyByteOffset = parsedOKF.BodyByteOffset
			if bodyByteOffset > len(text) {
				bodyByteOffset = len(text)
			}
			chunkText = text[bodyByteOffset:]
		}
		parentID := store.EncodeParentID(norm)
		chunkCfg := chunkConfigForLang(cfg, lang)
		var chunks []chunking.Chunk
		emptyOKFDoc := false
		if parsedOKF != nil && parsedOKF.HasFrontmatter && parsedOKF.FrontmatterErr == nil &&
			(parsedOKF.Role == okf.RoleConcept || parsedOKF.Role == okf.RoleBundleIndex) &&
			strings.TrimSpace(chunkText) == "" {
			emptyOKFDoc = true
			chunks = []chunking.Chunk{{
				ID:       chunking.ChildDocumentID(parentID, 0),
				ParentID: parentID,
				Ordinal:  0,
				Text:     "",
			}}
		} else {
			chunks, err = splitFormattedChunks(parentID, chunkText, lang, chunkCfg)
			if err != nil || len(chunks) == 0 {
				return processedRepoFile{norm: norm, skipped: true, markStale: true}
			}
		}

		var replaceParent []byte
		if hadPrev && prev.ChunkCount > 0 {
			replaceParent = []byte(parentID)
		}
		var symReplace []byte
		if hasSymbols && hadPrev && (prev.SymbolCount > 0 || prev.SymbolsVersion != "") {
			symReplace = []byte(parentID)
		}
		var edgeReplace []byte
		if hasEdges && hadPrev && (prev.EdgeCount > 0 || prev.EdgesVersion != "") {
			edgeReplace = []byte(parentID)
		}
		var docEdgeReplace []byte
		if hasDocEdges && hadPrev && (prev.DocEdgeCount > 0 || prev.DocCitationsVersion != "" || prev.OKFVersion != "") {
			docEdgeReplace = []byte(parentID)
		}
		var deleteOutline []byte
		if hadPrev && (prev.ExtractorVersion != "" || prev.ExtractConfigFingerprint != "" || prev.OutlineCount > 0 || prev.DocCitationsVersion != "" || prev.OKFVersion != "") {
			deleteOutline = []byte(parentID)
		}

		topDir, subDir := splitDirHierarchy(norm)
		fileSymbols, fileEdges, fileContracts, symErr := buildPendingSymbolAndEdgeDocs(parentID, norm, topDir, lang, raw, hasSymbols, hasEdges, true)
		if symErr != nil {
			return processedRepoFile{norm: norm, err: symErr}
		}
		replaceContracts := true
		existsInRepo := func(repoRelPath string) bool {
			_, ok := lstatSafeRegularRepoFileWithDirCache(repoRoot, repoRelPath, dirCache)
			return ok
		}
		resolvedSupersededBy := ""
		if parsedOKF != nil && parsedOKF.SupersededBy != "" {
			resolvedSupersededBy = parsedOKF.SupersededBy
			res := okf.ResolveInBundleTarget(bundleInfo.Root, norm, resolvedSupersededBy, bundleInfo.AllowV02RootFallback(), existsInRepo)
			if res.Kind == okf.TargetInBundle && res.RepoRelPath != "" {
				resolvedSupersededBy = res.RepoRelPath
			}
		}
		title := sanitizeUTF8(extractDocumentTitle(norm, lang, chunkText))
		outlineTitle := title
		if parsedOKF != nil {
			switch parsedOKF.Role {
			case okf.RoleConcept:
				outlineTitle = sanitizeUTF8(parsedOKF.EffectiveTitle)
				title = formatOKFIndexTitle(parsedOKF.EffectiveTitle, parsedOKF.Type, parsedOKF.Description, parsedOKF.Tags)
			case okf.RoleBundleIndex:
				if parsedOKF.EffectiveTitle != "" {
					outlineTitle = sanitizeUTF8(parsedOKF.EffectiveTitle)
					title = outlineTitle
				}
			}
		}
		lineStarts := buildLineByteOffsets(text)
		ascii := isASCII(chunkText)
		var runeCursor runeByteCursor
		if !ascii {
			runeCursor = runeByteCursor{text: chunkText}
		}
		updatedAt := info.ModTime().UTC().Unix()
		var mdHeadings *markdownHeadingIndex
		if lang == "markdown" && !emptyOKFDoc {
			mdHeadings = buildMarkdownHeadingIndex(chunkText)
		}

		var chunkOKFBundle, chunkOKFType, chunkOKFStatus, chunkOKFTrust, chunkOKFSupersededBy string
		var chunkOKFTags []string
		var chunkOKFStaleAfter int64
		var chunkOKFHasStaleAfter, chunkOKFStaleMalformed, chunkOKFAttested bool
		if parsedOKF != nil {
			if inBundle || parsedOKF.Role == okf.RoleConcept {
				chunkOKFBundle = bundleInfo.CanonicalBundleKey()
			}
			if parsedOKF.Role == okf.RoleConcept {
				chunkOKFType = parsedOKF.Type
				chunkOKFTags = parsedOKF.Tags
				chunkOKFStatus = parsedOKF.Status
				chunkOKFTrust = string(parsedOKF.TrustTier)
				chunkOKFStaleAfter = parsedOKF.StaleAfterUnix
				chunkOKFHasStaleAfter = parsedOKF.HasStaleAfter
				chunkOKFStaleMalformed = parsedOKF.MalformedStaleAfter
				chunkOKFSupersededBy = resolvedSupersededBy
				chunkOKFAttested = parsedOKF.AttestedDefined
			}
		}

		fileChunks := make([]pendingChunk, 0, len(chunks))
		for _, ch := range chunks {
			var startLine, endLine int
			heading := ""
			if emptyOKFDoc {
				line := byteOffsetToLine(lineStarts, max(0, bodyByteOffset-1))
				startLine = line
				endLine = line
			} else {
				var startByte, endByte int
				if ascii {
					startByte = ch.StartOffset
					endByte = ch.EndOffset
				} else {
					startByte = runeCursor.byteOffset(ch.StartOffset)
					runeCursor.setMark(ch.StartOffset, startByte)
					endByte = runeCursor.byteOffset(ch.EndOffset)
				}
				startLine = byteOffsetToLine(lineStarts, bodyByteOffset+startByte)
				endLine = byteOffsetToLine(lineStarts, bodyByteOffset+max(startByte, endByte-1))
				if mdHeadings != nil {
					heading = sanitizeUTF8(mdHeadings.headingAt(startByte, ch.Text))
				}
			}
			bodySanitized := sanitizeUTF8(ch.Text)

			doc := repoChunkDoc{
				ID:           ch.ID,
				Path:         norm,
				Title:        title,
				Heading:      heading,
				Body:         bodySanitized,
				ChunkParent:  ch.ParentID,
				ChunkOrdinal: ch.Ordinal,
				ChunkKind:    chunking.KindChunk,
				Meta: repoChunkMeta{
					TopDir:            topDir,
					SubDir:            subDir,
					Ext:               ext,
					Lang:              lang,
					StartLine:         startLine,
					EndLine:           endLine,
					SHA256:            shaHex,
					SizeBytes:         info.Size(),
					ChunkCount:        len(chunks),
					UpdatedAt:         updatedAt,
					OKFBundle:         chunkOKFBundle,
					OKFType:           chunkOKFType,
					OKFTags:           chunkOKFTags,
					OKFStatus:         chunkOKFStatus,
					OKFTrust:          chunkOKFTrust,
					OKFStaleAfter:     chunkOKFStaleAfter,
					OKFHasStaleAfter:  chunkOKFHasStaleAfter,
					OKFStaleMalformed: chunkOKFStaleMalformed,
					OKFSupersededBy:   chunkOKFSupersededBy,
					OKFAttested:       chunkOKFAttested,
				},
			}
			docRaw, err := jsoncodec.Marshal(&doc)
			if err != nil {
				return processedRepoFile{norm: norm, err: err}
			}
			var embedText []byte
			if hasEmbedder {
				embedText = formatRepoEmbedText(title, norm, heading, bodySanitized)
			}
			fileChunks = append(fileChunks, pendingChunk{
				id:       []byte(ch.ID),
				docRaw:   docRaw,
				bodyText: embedText,
			})
		}

		meta := RepoFileMeta{
			Path:             norm,
			SHA256:           shaHex,
			SizeBytes:        info.Size(),
			ChunkCount:       len(chunks),
			Ext:              ext,
			Lang:             lang,
			TopDir:           topDir,
			SubDir:           subDir,
			UpdatedAt:        updatedAt,
			IndexedAt:        time.Now().UTC(),
			EmbedFingerprint: wantEmbedFP,
			ChunkConfig:      wantChunkCfg,
			OKFVersion:       wantOKFVer,
			OKFBundleContext: wantOKFBundleCtx,
		}
		if hasSymbols {
			meta.SymbolsVersion = wantSymVer
			meta.SymbolCount = len(fileSymbols)
		}
		if hasEdges {
			edgeCount := 0
			for _, pe := range fileEdges {
				edgeCount += len(pe.edges)
			}
			meta.EdgesVersion = wantEdgeVer
			meta.EdgeCount = edgeCount
		}
		meta.ContractsVersion = contracts.ContractsVersion
		meta.ContractCount = len(fileContracts)
		var fileDocEdges []pendingDocEdge
		var textOutline *pendingOutline
		var okfFindings []okf.Finding
		if parsedOKF != nil && len(parsedOKF.Findings) > 0 {
			okfFindings = append(okfFindings, parsedOKF.Findings...)
		}
		emitOKFEdges := parsedOKF != nil &&
			(parsedOKF.Role == okf.RoleConcept ||
				(inBundle && (parsedOKF.Role == okf.RoleBundleIndex || parsedOKF.Role == okf.RoleSubIndex)))
		var selfIDs []string
		if wantDocCitations || (hasDocEdges && emitOKFEdges) {
			var docEdges []DocEdgeRecord
			if emitOKFEdges {
				bodyLineOffset := 0
				if bodyByteOffset > 0 {
					bodyLineOffset = byteOffsetToLine(lineStarts, bodyByteOffset) - 1
				}
				bundleEdges, edgeFindings := okf.BuildBundleEdges(parsedOKF, chunkText, bodyLineOffset, bundleInfo, existsInRepo)
				if len(edgeFindings) > 0 {
					okfFindings = append(okfFindings, edgeFindings...)
				}
				if hasDocEdges {
					for _, be := range bundleEdges {
						docEdges = append(docEdges, DocEdgeRecord{
							SourcePath:    norm,
							TargetKey:     be.TargetPath,
							Kind:          be.Kind,
							Page:          be.Line,
							Excerpt:       be.Excerpt,
							TargetMissing: !existsInRepo(be.TargetPath),
						})
					}
				}
				var citeEdges []DocEdgeRecord
				selfIDs, citeEdges = ExtractDocCitations(norm, outlineTitle, []DocCitationPage{{PageNum: 1, Text: chunkText}})
				if bodyByteOffset > 0 {
					fmExternal := ExtractExternalDocCitations(norm, text[:bodyByteOffset], selfIDs)
					docEdges = appendUniqueExternalDocEdges(docEdges, fmExternal)
				}
				docEdges = appendUniqueExternalDocEdges(docEdges, citeEdges)
			} else {
				selfIDs, docEdges = ExtractDocCitations(norm, outlineTitle, []DocCitationPage{{PageNum: 1, Text: chunkText}})
				if bodyByteOffset > 0 {
					fmExternal := ExtractExternalDocCitations(norm, text[:bodyByteOffset], selfIDs)
					docEdges = appendUniqueExternalDocEdges(docEdges, fmExternal)
				}
			}
			if len(docEdges) > MaxDocEdgesPerDocument {
				docEdges = docEdges[:MaxDocEdgesPerDocument]
			}
			if hasDocEdges {
				var deErr error
				fileDocEdges, deErr = buildPendingDocEdgeDocs(parentID, docEdges)
				if deErr != nil {
					return processedRepoFile{norm: norm, err: deErr}
				}
				meta.DocCitationsVersion = DocCitationsVersion
				meta.DocEdgeCount = len(docEdges)
			}
		}
		shouldPersistOKFOutline := parsedOKF != nil && (parsedOKF.Role == okf.RoleConcept ||
			(inBundle && (parsedOKF.Role == okf.RoleBundleIndex ||
				parsedOKF.Role == okf.RoleSubIndex ||
				parsedOKF.Role == okf.RoleNonConceptMarkdown ||
				parsedOKF.Role == okf.RoleMalformedFM ||
				(parsedOKF.Role == okf.RoleLog && len(okfFindings) > 0))))
		if st.DocOutlines != nil {
			if shouldPersistOKFOutline {
				rec := DocOutlineRecord{
					Path:              norm,
					DocTitle:          outlineTitle,
					DocIDs:            selfIDs,
					OKFRole:           string(parsedOKF.Role),
					OKFBundle:         bundleInfo.CanonicalBundleKey(),
					OKFSpecVersion:    parsedOKF.OKFSpecVersion,
					OKFType:           parsedOKF.Type,
					OKFDescription:    parsedOKF.Description,
					OKFLicense:        parsedOKF.License,
					OKFTags:           parsedOKF.Tags,
					OKFStatus:         parsedOKF.Status,
					OKFStaleAfter:     parsedOKF.StaleAfterUnix,
					OKFHasStaleAfter:  parsedOKF.HasStaleAfter,
					OKFStaleMalformed: parsedOKF.MalformedStaleAfter,
					OKFSupersededBy:   resolvedSupersededBy,
					OKFAttested:       parsedOKF.AttestedDefined,
					OKFFindings:       okfFindings,
				}
				if parsedOKF.Role == okf.RoleConcept {
					rec.OKFTrust = string(parsedOKF.TrustTier)
				}
				rawOutline, oErr := jsoncodec.Marshal(rec)
				if oErr != nil {
					return processedRepoFile{norm: norm, err: oErr}
				}
				textOutline = &pendingOutline{id: []byte(parentID), docRaw: rawOutline}
				deleteOutline = nil
			} else if len(selfIDs) > 0 {
				rec := DocOutlineRecord{
					Path:     norm,
					DocTitle: outlineTitle,
					DocIDs:   selfIDs,
				}
				rawOutline, oErr := jsoncodec.Marshal(rec)
				if oErr != nil {
					return processedRepoFile{norm: norm, err: oErr}
				}
				textOutline = &pendingOutline{id: []byte(parentID), docRaw: rawOutline}
				deleteOutline = nil
			}
		}

		return processedRepoFile{
			norm:                   norm,
			parentToReplace:        replaceParent,
			symbolParentToReplace:  symReplace,
			edgeParentToReplace:    edgeReplace,
			docEdgeParentToReplace: docEdgeReplace,
			deleteOutline:          deleteOutline,
			chunks:                 fileChunks,
			symbols:                fileSymbols,
			edges:                  fileEdges,
			contracts:              fileContracts,
			replaceContracts:       replaceContracts,
			docEdges:               fileDocEdges,
			outline:                textOutline,
			meta:                   meta,
		}
	}

	incompleteNativeBackfill := false
	var unchangedMetaUpgrades []RepoFileMeta
	consumeFile := func(res processedRepoFile) error {
		if res.err != nil {
			return res.err
		}
		if len(res.ocrPagesToSave) > 0 {
			if err := st.PutPDFOCRPages(res.norm, res.ocrPagesSHA, res.ocrPagesFP, res.ocrPagesToSave); err != nil {
				return err
			}
		} else if res.deleteOCRPages {
			if err := st.DeletePDFOCRPagesBatch([]string{res.norm}); err != nil {
				return err
			}
		}
		stats.OCRPagesFailed += res.pagesFailed
		if res.oldText {
			stats.oldTextDocs = append(stats.oldTextDocs, res.norm)
		}
		if res.note != "" && opts.Logf != nil {
			switch {
			case res.deferred:
				opts.Logf("[ingest] %s: not indexed now, trying again %s: %s", res.norm, retryTimeText(res.meta.RetryAt), res.note)
			case res.unchanged:
				opts.Logf("[ingest] %s: read again without a better result, the stored text stays (next attempt %s): %s", res.norm, retryTimeText(res.meta.RetryAt), res.note)
			case res.pagesFailed > 0:
				opts.Logf("[ingest] %s: %d pages could not be read by OCR and keep their own text: %s", res.norm, res.pagesFailed, res.note)
			default:
				opts.Logf("[ingest] %s: skipped: %s", res.norm, res.note)
			}
		}
		if res.unchanged || res.deferred {
			if res.deferred {
				stats.FilesDeferred++
			} else {
				stats.FilesUnchanged++
			}
			if res.metaOnly {
				unchangedMetaUpgrades = append(unchangedMetaUpgrades, res.meta)
				if len(unchangedMetaUpgrades) >= opts.BatchChunks {
					if err := upsertRepoFileMetasBatch(st, existingMeta, unchangedMetaUpgrades); err != nil {
						return err
					}
					unchangedMetaUpgrades = unchangedMetaUpgrades[:0]
				}
			}
			return nil
		}
		if res.skipped {
			stats.FilesSkipped++
		}
		if res.markStale {
			markStaleIfHadPrev(res.norm)
		}
		if len(res.chunks) == 0 && !res.symbolsOnly && !res.metaOnly {
			if !res.markStale {
				if prev, ok := existingMeta[res.norm]; ok && prev.EdgesVersion != symbols.EdgesVersionForLang(prev.Lang, prev.Path) {
					incompleteNativeBackfill = true
				}
			}
			return nil
		}
		if len(res.parentToReplace) > 0 {
			batchParentsToReplace = append(batchParentsToReplace, res.parentToReplace)
		}
		if len(res.symbolParentToReplace) > 0 {
			batchSymbolParentsToReplace = append(batchSymbolParentsToReplace, res.symbolParentToReplace)
		}
		if len(res.edgeParentToReplace) > 0 {
			batchEdgeParentsToReplace = append(batchEdgeParentsToReplace, res.edgeParentToReplace)
		}
		if len(res.docEdgeParentToReplace) > 0 {
			batchDocEdgeParentsToReplace = append(batchDocEdgeParentsToReplace, res.docEdgeParentToReplace)
		}
		if len(res.deleteOutline) > 0 {
			batchOutlineParentsToDelete = append(batchOutlineParentsToDelete, res.deleteOutline)
		}
		if res.outline != nil {
			batchOutlines = append(batchOutlines, *res.outline)
			batchRawBytes += len(res.outline.docRaw)
		}
		batchChunks = append(batchChunks, res.chunks...)
		for i := range res.chunks {
			batchRawBytes += len(res.chunks[i].docRaw)
		}
		batchSymbols = append(batchSymbols, res.symbols...)
		for i := range res.symbols {
			batchRawBytes += len(res.symbols[i].docRaw)
		}
		batchEdges = append(batchEdges, res.edges...)
		for _, pe := range res.edges {
			batchNativeEdgeCount += len(pe.edges)
		}
		if res.replaceContracts {
			if batchContractUpdates == nil {
				batchContractUpdates = make(map[string][]store.HTTPContract)
			}
			batchContractUpdates[res.norm] = res.contracts
		}
		batchDocEdges = append(batchDocEdges, res.docEdges...)
		for i := range res.docEdges {
			batchRawBytes += len(res.docEdges[i].docRaw)
		}
		batchMetas = append(batchMetas, res.meta)
		if len(batchChunks) >= opts.BatchChunks || len(batchSymbols) >= opts.BatchChunks*8 || len(batchDocEdges) >= opts.BatchChunks*8 || batchNativeEdgeCount >= 65536 || batchRawBytes >= 20<<20 || len(batchMetas) >= opts.BatchChunks {
			return submitBatch()
		}
		return nil
	}

	if numWorkers <= 1 || len(paths) < 16 {
		for _, norm := range paths {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := consumeFile(processOneFile(norm)); err != nil {
				return err
			}
		}
	} else {
		pathCh := make(chan string, numWorkers*4)
		resCh := make(chan processedRepoFile, numWorkers*2)
		var workersWG sync.WaitGroup
		workersWG.Add(numWorkers)
		readWG.Add(numWorkers + 2)
		for w := 0; w < numWorkers; w++ {
			go func() {
				defer readWG.Done()
				defer workersWG.Done()
				for norm := range pathCh {
					if pipeCtx.Err() != nil {
						return
					}
					res := processOneFile(norm)
					select {
					case resCh <- res:
					case <-pipeCtx.Done():
						return
					}
				}
			}()
		}
		go func() {
			defer readWG.Done()
			defer close(pathCh)
			for _, norm := range paths {
				select {
				case pathCh <- norm:
				case <-pipeCtx.Done():
					return
				}
			}
		}()
		go func() {
			defer readWG.Done()
			workersWG.Wait()
			close(resCh)
		}()
		for res := range resCh {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := consumeFile(res); err != nil {
				return err
			}
		}
	}
	if err := submitBatch(); err != nil {
		return err
	}
	closeRaw()
	for prep := range preparedCh {
		if err := applyPrep(prep); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if appliedBatches != submittedBatches {
		return fmt.Errorf("repo ingest pipeline incomplete: applied %d of %d batches", appliedBatches, submittedBatches)
	}
	if len(unchangedMetaUpgrades) > 0 {
		if err := upsertRepoFileMetasBatch(st, existingMeta, unchangedMetaUpgrades); err != nil {
			return err
		}
	}
	if len(staleToDelete) > 0 {
		del, err := deleteRepoFiles(st, staleToDelete, existingMeta)
		if err != nil {
			return err
		}
		stats.FilesDeleted += del
	}
	if hasEdges && !incompleteNativeBackfill && !st.HasNativeCodeGraph() {
		for _, m := range existingMeta {
			if m.EdgesVersion != symbols.EdgesVersionForLang(m.Lang, m.Path) {
				incompleteNativeBackfill = true
				break
			}
		}
	}
	if hasEdges && !incompleteNativeBackfill && !st.HasNativeCodeGraph() {
		if err := st.MarkNativeCodeGraphReadyOnly(); err != nil {
			return fmt.Errorf("mark native code graph ready: %w", err)
		}
	}
	if (stats.FilesDeferred > 0 || stats.OCRPagesFailed > 0) && opts.Logf != nil {
		opts.Logf("[ingest] incomplete PDFs: %d files not indexed yet, %d pages not read by OCR in this sync", stats.FilesDeferred, stats.OCRPagesFailed)
	}
	if stats.OversizedEmbedTexts > 0 && opts.Logf != nil {
		opts.Logf("warning: %d prepared repo embedding texts exceeded embedder context window (max_context_tokens=%d); consider lowering --chunk-size", stats.OversizedEmbedTexts, cfg.Embedding.MaxContextTokens)
	}
	return nil
}

func invalidateRepoBaseClean(st *store.Store) error {
	if st == nil || st.ReadOnly() {
		return nil
	}
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		return nil
	}
	if rec.BaseInvalidated && rec.WorkingTreeClean != nil && !*rec.WorkingTreeClean {
		return nil
	}
	dirty := false
	rec.WorkingTreeClean = &dirty
	rec.BaseInvalidated = true
	rec.SyncedAt = time.Now().UTC()
	return st.PutSyncState("repo", rec)
}

func deleteRepoFiles(st *store.Store, paths []string, existingMeta map[string]RepoFileMeta) (int, error) {
	if len(paths) == 0 {
		return 0, nil
	}
	if err := invalidateRepoBaseClean(st); err != nil {
		return 0, err
	}
	const batchSize = 256
	deleted := 0
	for start := 0; start < len(paths); start += batchSize {
		end := min(start+batchSize, len(paths))
		parentIDs := make([][]byte, 0, end-start)
		for _, p := range paths[start:end] {
			parentIDs = append(parentIDs, []byte(store.EncodeParentID(p)))
		}
		if _, err := doccodec.DeleteChunkedDocuments(st.RepoChunks, parentIDs); err != nil {
			return deleted, err
		}
		if st.RepoSymbols != nil {
			if _, err := doccodec.DeleteChunkedDocuments(st.RepoSymbols, parentIDs); err != nil {
				return deleted, err
			}
		}
		if st.RepoEdges != nil {
			if _, err := doccodec.DeleteChunkedDocuments(st.RepoEdges, parentIDs); err != nil {
				return deleted, err
			}
		}
		parentStrs := make([]string, len(parentIDs))
		for i, p := range parentIDs {
			parentStrs[i] = string(p)
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(nil, nil, parentStrs); err != nil {
			return deleted, err
		}
		contractDeletes := make(map[string][]store.HTTPContract, end-start)
		for _, p := range paths[start:end] {
			contractDeletes[p] = nil
		}
		if len(contractDeletes) > 0 {
			if err := st.ReplaceFileContractsBatch(contractDeletes); err != nil {
				return deleted, err
			}
		}
		if st.DocOutlines != nil {
			if _, err := st.DocOutlines.DeleteBatch(parentIDs); err != nil {
				return deleted, err
			}
		}
		if st.DocEdges != nil {
			if _, err := doccodec.DeleteChunkedDocuments(st.DocEdges, parentIDs); err != nil {
				return deleted, err
			}
		}
		if _, err := st.RepoFilesMeta.DeleteBatch(parentIDs); err != nil {
			return deleted, err
		}
		if existingMeta != nil {
			var ocrToDelete []string
			for _, p := range paths[start:end] {
				if mayHavePDFOCRPages(existingMeta[p]) {
					ocrToDelete = append(ocrToDelete, p)
				}
				delete(existingMeta, p)
			}
			if len(ocrToDelete) > 0 {
				if err := st.DeletePDFOCRPagesBatch(ocrToDelete); err != nil {
					return deleted, err
				}
			}
		}
		deleted += len(parentIDs)
	}
	return deleted, nil
}

func upsertRepoFileMetasBatch(st *store.Store, existingMeta map[string]RepoFileMeta, metas []RepoFileMeta) error {
	if len(metas) == 0 {
		return nil
	}
	var newIDs, newDocs [][]byte
	type updateEntry struct {
		id  []byte
		raw []byte
	}
	var updates []updateEntry
	for _, m := range metas {
		id := []byte(store.EncodeParentID(m.Path))
		raw, err := jsoncodec.Marshal(m)
		if err != nil {
			return err
		}
		if _, existed := existingMeta[m.Path]; existed {
			updates = append(updates, updateEntry{id: id, raw: raw})
		} else {
			newIDs = append(newIDs, id)
			newDocs = append(newDocs, raw)
		}
	}
	if len(newIDs) > 0 {
		if _, err := doccodec.InsertBatchJSON(st.RepoFilesMeta, newIDs, newDocs); err != nil {
			if errors.Is(err, collections.ErrDocumentExists) {
				for i := range newIDs {
					updates = append(updates, updateEntry{id: newIDs[i], raw: newDocs[i]})
				}
			} else {
				return fmt.Errorf("insert repo_files_meta batch: %w", err)
			}
		}
	}
	if len(updates) > 0 {
		updateIDs := make([][]byte, len(updates))
		updateDocs := make([][]byte, len(updates))
		for i, u := range updates {
			updateIDs[i] = u.id
			updateDocs[i] = u.raw
		}
		results, err := doccodec.UpdateBatchJSON(st.RepoFilesMeta, updateIDs, updateDocs)
		if err != nil {
			return fmt.Errorf("update repo_files_meta batch: %w", err)
		}
		var missingIDs, missingDocs [][]byte
		for i, res := range results {
			if !res.Matched {
				missingIDs = append(missingIDs, updates[i].id)
				missingDocs = append(missingDocs, updates[i].raw)
			}
		}
		if len(missingIDs) > 0 {
			if _, err := doccodec.InsertBatchJSON(st.RepoFilesMeta, missingIDs, missingDocs); err != nil {
				return fmt.Errorf("insert missing repo_files_meta batch: %w", err)
			}
		}
	}
	for _, m := range metas {
		existingMeta[m.Path] = m
	}
	return nil
}

func upsertDocOutlinesBatch(st *store.Store, outlines []pendingOutline) error {
	if st == nil || st.DocOutlines == nil || len(outlines) == 0 {
		return nil
	}
	ids := make([][]byte, len(outlines))
	docs := make([][]byte, len(outlines))
	for i, o := range outlines {
		ids[i] = o.id
		docs[i] = o.docRaw
	}
	results, err := doccodec.UpdateBatchJSON(st.DocOutlines, ids, docs)
	if err != nil {
		return fmt.Errorf("update doc_outlines batch: %w", err)
	}
	var missingIDs, missingDocs [][]byte
	for i, res := range results {
		if !res.Matched {
			missingIDs = append(missingIDs, ids[i])
			missingDocs = append(missingDocs, docs[i])
		}
	}
	if len(missingIDs) > 0 {
		if _, err := doccodec.InsertBatchJSON(st.DocOutlines, missingIDs, missingDocs); err != nil {
			return fmt.Errorf("insert doc_outlines batch: %w", err)
		}
	}
	return nil
}

func updateExistingOutlineDocIDs(st *store.Store, parentID, norm, fallbackTitle string, docIDs []string) (*pendingOutline, error) {
	if st == nil || st.DocOutlines == nil {
		return nil, nil
	}
	raw, err := doccodec.GetJSON(st.DocOutlines, []byte(parentID))
	if err != nil {
		return nil, err
	}
	var rec DocOutlineRecord
	if len(raw) > 0 {
		if err := DecodeDocOutlineRecord(raw, &rec); err != nil {
			return nil, err
		}
	} else {
		if len(docIDs) == 0 {
			return nil, nil
		}
		rec = DocOutlineRecord{
			Path:     norm,
			DocTitle: fallbackTitle,
		}
	}
	rec.DocIDs = docIDs
	updatedRaw, err := jsoncodec.Marshal(rec)
	if err != nil {
		return nil, err
	}
	return &pendingOutline{
		id:     []byte(parentID),
		docRaw: updatedRaw,
	}, nil
}

func loadAllRepoFileMeta(st *store.Store) (map[string]RepoFileMeta, error) {
	out := make(map[string]RepoFileMeta)
	const pageSize = 65536
	err := doccodec.ForEachJSON(st.RepoFilesMeta, pageSize, func(_, doc []byte) error {
		var m RepoFileMeta
		if err := decodeRepoFileMeta(doc, &m); err == nil && m.Path != "" {
			out[m.Path] = m
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GitHeadSHA returns the current git HEAD commit hash for repoDir, or "" if not a git repo.
func GitHeadSHA(repoDir string) string {
	return gitHeadSHA(repoDir)
}

func listRepoFiles(repoDir string) ([]string, error) {
	// Prefer git ls-files (tracked + non-ignored untracked) to respect .gitignore.
	cmd := exec.Command("git", "-C", repoDir, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Env = scrubbedGitEnv()
	out, err := cmd.Output()
	if err == nil {
		parts := bytes.Split(out, []byte{0})
		files := make([]string, 0, len(parts))
		for _, p := range parts {
			if len(p) > 0 {
				files = append(files, string(p))
			}
		}
		return files, nil
	}
	// Fallback for non-git directories.
	var files []string
	err = filepath.WalkDir(repoDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == ".venv" || name == "__pycache__" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(repoDir, path)
		if relErr == nil {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	return files, err
}

func gitHeadSHA(repoDir string) string {
	sha, _ := ResolveGitHeadFast(context.Background(), repoDir)
	return sha
}

func splitDirHierarchy(normPath string) (string, string) {
	parts := strings.Split(normPath, "/")
	if len(parts) <= 1 {
		return "(root)", "(root)"
	}
	if len(parts) == 2 {
		return parts[0], parts[0]
	}
	return parts[0], parts[0] + "/" + parts[1]
}

func extractDocumentTitle(normPath, lang, text string) string {
	if lang == "markdown" {
		sc := bufio.NewScanner(strings.NewReader(text))
		for i := 0; i < 40 && sc.Scan(); i++ {
			line := strings.TrimSpace(sc.Text())
			if strings.HasPrefix(line, "# ") {
				return strings.TrimSpace(strings.TrimPrefix(line, "# "))
			}
		}
	}
	return filepath.Base(normPath)
}

func buildOKFBundleFileFingerprints(paths, allRepoFiles []string, bundleReg *okf.BundleRegistry) map[string]string {
	if len(allRepoFiles) == 0 {
		return nil
	}
	rootsNeeded := make(map[string]struct{})
	for _, p := range paths {
		if !strings.HasSuffix(strings.ToLower(p), ".md") {
			continue
		}
		inBundle, info := bundleReg.BundleForPath(p)
		if inBundle {
			rootsNeeded[info.Root] = struct{}{}
		} else {
			rootsNeeded[""] = struct{}{}
		}
	}
	if len(rootsNeeded) == 0 {
		return nil
	}
	sorted := make([]string, len(allRepoFiles))
	copy(sorted, allRepoFiles)
	slices.Sort(sorted)

	out := make(map[string]string, len(rootsNeeded))
	for root := range rootsNeeded {
		h := sha256.New()
		prefix := ""
		if root != "" {
			prefix = root + "/"
		}
		for _, f := range sorted {
			if prefix == "" || strings.HasPrefix(f, prefix) {
				_, _ = h.Write([]byte(f))
				_, _ = h.Write([]byte{0})
			}
		}
		sum := h.Sum(nil)
		out[root] = hex.EncodeToString(sum[:8])
	}
	return out
}

func okfBundleContextKey(inBundle bool, info okf.BundleInfo, bundleFP string) string {
	base := "standalone"
	if inBundle {
		base = "bundle:" + info.CanonicalBundleKey() + "|" + strings.TrimSpace(info.OKFVersion)
	}
	if bundleFP != "" {
		return base + "|" + bundleFP
	}
	return base
}

func okfBundleContextMatches(prevCtx, wantCtx string, hasFullRepoFiles bool) bool {
	if prevCtx == wantCtx {
		return true
	}
	if !hasFullRepoFiles && wantCtx != "" && strings.HasPrefix(prevCtx, wantCtx+"|") {
		return true
	}
	return false
}

func appendUniqueExternalDocEdges(dst, extra []DocEdgeRecord) []DocEdgeRecord {
	if len(extra) == 0 {
		return dst
	}
	seen := make(map[string]struct{}, len(dst))
	for _, e := range dst {
		seen[e.Kind+"\x00"+e.TargetKey] = struct{}{}
	}
	for _, e := range extra {
		if e.Kind == DocEdgeKindPath {
			continue
		}
		k := e.Kind + "\x00" + e.TargetKey
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		dst = append(dst, e)
	}
	return dst
}

func formatOKFIndexTitle(title, typ, description string, tags []string) string {
	var parts []string
	if t := strings.TrimSpace(title); t != "" {
		parts = append(parts, t)
	}
	if tp := strings.TrimSpace(typ); tp != "" {
		parts = append(parts, "["+tp+"]")
	}
	if d := strings.TrimSpace(description); d != "" {
		parts = append(parts, d)
	}
	if len(tags) > 0 {
		cleanTags := make([]string, 0, len(tags))
		for _, tg := range tags {
			if s := strings.TrimSpace(tg); s != "" {
				cleanTags = append(cleanTags, s)
			}
		}
		if len(cleanTags) > 0 {
			parts = append(parts, "tags: "+strings.Join(cleanTags, ", "))
		}
	}
	out := collapseWhitespace(sanitizeUTF8(strings.Join(parts, " | ")))
	const maxRunes = 512
	if utf8.RuneCountInString(out) > maxRunes {
		runes := []rune(out)
		out = strings.TrimSpace(string(runes[:maxRunes]))
	}
	return out
}

func buildLineByteOffsets(s string) []int {
	offs := []int{0}
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			offs = append(offs, i+1)
		}
	}
	return offs
}

func byteOffsetToLine(lineStarts []int, byteOff int) int {
	lo, hi := 0, len(lineStarts)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if lineStarts[mid] <= byteOff {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo + 1
}

// runeByteCursor maps rune offsets to UTF-8 byte offsets in O(1) memory across
// monotonically advancing (and optionally overlapping) chunk ranges.
type runeByteCursor struct {
	text     string
	markRune int
	markByte int
	curRune  int
	curByte  int
}

func (c *runeByteCursor) byteOffset(targetRune int) int {
	if targetRune <= 0 {
		return 0
	}
	r, b := 0, 0
	if c.curRune <= targetRune {
		r, b = c.curRune, c.curByte
	} else if c.markRune <= targetRune {
		r, b = c.markRune, c.markByte
	}
	for r < targetRune && b < len(c.text) {
		if c.text[b] < utf8.RuneSelf {
			b++
		} else {
			_, sz := utf8.DecodeRuneInString(c.text[b:])
			b += sz
		}
		r++
	}
	if r > c.curRune {
		c.curRune, c.curByte = r, b
	}
	return b
}

func (c *runeByteCursor) setMark(runeOff, byteOff int) {
	if runeOff >= c.markRune {
		c.markRune = runeOff
		c.markByte = byteOff
	}
}

func gitIgnoredPaths(repoDir string, relPaths []string) map[string]bool {
	out := make(map[string]bool)
	if len(relPaths) == 0 {
		return out
	}
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return out
	}
	var stdin bytes.Buffer
	for _, p := range relPaths {
		stdin.WriteString(p)
		stdin.WriteByte(0)
	}
	cmd := exec.Command("git", "-C", repoDir, "check-ignore", "-z", "--stdin")
	cmd.Env = scrubbedGitEnv()
	cmd.Stdin = &stdin
	raw, err := cmd.Output()
	if err != nil && len(raw) == 0 {
		return out
	}
	for _, entry := range bytes.Split(raw, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		out[filepath.ToSlash(string(entry))] = true
	}
	return out
}

func openRepoRoot(repoDir string) (*os.Root, error) {
	realRoot, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(realRoot)
}

const maxCachedRepoDirRoots = 128

// repoDirRootCache pins verified non-symlink repository subdirectories as open
// *os.Root handles for the duration of one syncFileList call. Pinning the
// kernel directory FD both avoids repeated intermediate Lstat syscalls and
// prevents mid-sync directory-to-symlink replacements from redirecting reads.
type repoDirRootCache struct {
	mu   sync.RWMutex
	dirs map[string]*os.Root
}

func newRepoDirRootCache() *repoDirRootCache {
	return &repoDirRootCache{dirs: make(map[string]*os.Root, 32)}
}

func (c *repoDirRootCache) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, r := range c.dirs {
		if r != nil {
			_ = r.Close()
		}
		delete(c.dirs, k)
	}
}

func (c *repoDirRootCache) get(dir string) *os.Root {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	r := c.dirs[dir]
	c.mu.RUnlock()
	return r
}

// put stores r under dir if capacity permits and no handle is already cached.
// It returns the handle to use and whether the caller still owns it (must close).
func (c *repoDirRootCache) put(dir string, r *os.Root) (*os.Root, bool) {
	if c == nil {
		return r, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing := c.dirs[dir]; existing != nil {
		_ = r.Close()
		return existing, false
	}
	if len(c.dirs) < maxCachedRepoDirRoots {
		c.dirs[dir] = r
		return r, false
	}
	return r, true
}

func splitCleanRepoRelPath(norm string) (dirParts []string, dirKey, base string, ok bool) {
	if norm == "" || norm == "." || strings.HasPrefix(norm, "/") {
		return nil, "", "", false
	}
	parts := strings.Split(norm, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, "", "", false
		}
	}
	base = parts[len(parts)-1]
	if len(parts) == 1 {
		return nil, "", base, true
	}
	dirParts = parts[:len(parts)-1]
	return dirParts, strings.Join(dirParts, "/"), base, true
}

// resolveSafeRepoDir opens and pins the non-symlink directory referenced by
// dirParts inside repoRoot. When owned is true, the caller must Close dirRoot.
func resolveSafeRepoDir(repoRoot *os.Root, dirParts []string, dirKey string, cache *repoDirRootCache) (dirRoot *os.Root, owned bool, ok bool) {
	if repoRoot == nil {
		return nil, false, false
	}
	if len(dirParts) == 0 {
		return repoRoot, false, true
	}
	if cached := cache.get(dirKey); cached != nil {
		return cached, false, true
	}
	parent := repoRoot
	ownedParent := false
	cur := ""
	for i, part := range dirParts {
		if i == 0 {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		if cached := cache.get(cur); cached != nil {
			if ownedParent {
				_ = parent.Close()
			}
			parent = cached
			ownedParent = false
			continue
		}
		info, err := parent.Lstat(part)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			if ownedParent {
				_ = parent.Close()
			}
			return nil, false, false
		}
		child, err := parent.OpenRoot(part)
		if err != nil {
			if ownedParent {
				_ = parent.Close()
			}
			return nil, false, false
		}
		childInfo, err := child.Stat(".")
		if err != nil || !childInfo.IsDir() || !os.SameFile(info, childInfo) {
			_ = child.Close()
			if ownedParent {
				_ = parent.Close()
			}
			return nil, false, false
		}
		next, ownedChild := cache.put(cur, child)
		if ownedParent {
			_ = parent.Close()
		}
		parent = next
		ownedParent = ownedChild
	}
	return parent, ownedParent, true
}

// lstatSafeRegularRepoFile verifies that norm is a clean repository-relative
// path with zero symlink components (neither intermediate directories nor the
// target file itself) and points to a regular file inside repoRoot.
func lstatSafeRegularRepoFile(repoRoot *os.Root, norm string) (os.FileInfo, bool) {
	return lstatSafeRegularRepoFileWithDirCache(repoRoot, norm, nil)
}

func lstatSafeRegularRepoFileWithDirCache(repoRoot *os.Root, norm string, dirCache *repoDirRootCache) (os.FileInfo, bool) {
	dirParts, dirKey, base, ok := splitCleanRepoRelPath(norm)
	if !ok {
		return nil, false
	}
	dirRoot, ownedDir, ok := resolveSafeRepoDir(repoRoot, dirParts, dirKey, dirCache)
	if !ok {
		return nil, false
	}
	if ownedDir {
		defer dirRoot.Close()
	}
	info, err := dirRoot.Lstat(base)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false
	}
	return info, true
}

func readSafeRepoFileHeaderWithDirCache(repoRoot *os.Root, norm string, maxBytes int64, dirCache *repoDirRootCache) ([]byte, bool) {
	dirParts, dirKey, base, ok := splitCleanRepoRelPath(norm)
	if !ok {
		return nil, false
	}
	dirRoot, ownedDir, ok := resolveSafeRepoDir(repoRoot, dirParts, dirKey, dirCache)
	if !ok {
		return nil, false
	}
	if ownedDir {
		defer dirRoot.Close()
	}
	linfo, err := dirRoot.Lstat(base)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, false
	}
	f, err := dirRoot.Open(base)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return nil, false
	}
	var r io.Reader = f
	if maxBytes > 0 {
		r = io.LimitReader(f, maxBytes)
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, false
	}
	return raw, true
}

func readSafeRepoFile(repoRoot *os.Root, norm string, maxBytes int64) (os.FileInfo, []byte, bool, bool, error) {
	return readSafeRepoFileWithDirCache(repoRoot, norm, maxBytes, nil)
}

func readSafeRepoFileWithDirCache(repoRoot *os.Root, norm string, maxBytes int64, dirCache *repoDirRootCache) (os.FileInfo, []byte, bool, bool, error) {
	dirParts, dirKey, base, ok := splitCleanRepoRelPath(norm)
	if !ok {
		return nil, nil, false, false, nil
	}
	dirRoot, ownedDir, ok := resolveSafeRepoDir(repoRoot, dirParts, dirKey, dirCache)
	if !ok {
		return nil, nil, false, false, nil
	}
	if ownedDir {
		defer dirRoot.Close()
	}
	linfo, err := dirRoot.Lstat(base)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, nil, false, false, nil
	}
	if maxBytes > 0 && linfo.Size() > maxBytes {
		return linfo, nil, true, true, nil
	}
	f, err := dirRoot.Open(base)
	if err != nil {
		return nil, nil, true, false, err
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil {
		return nil, nil, true, false, err
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return nil, nil, false, false, nil
	}
	if maxBytes > 0 && finfo.Size() > maxBytes {
		return finfo, nil, true, true, nil
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	var r io.Reader = f
	if maxBytes > 0 {
		limit := maxBytes
		if limit < maxInt64 {
			limit++
		}
		r = io.LimitReader(f, limit)
	}
	raw, err := readAllWithSizeHint(r, finfo.Size(), maxBytes)
	if err != nil {
		return finfo, nil, true, false, err
	}
	if maxBytes > 0 && int64(len(raw)) > maxBytes {
		return finfo, nil, true, true, nil
	}
	return finfo, raw, true, false, nil
}

// maxInitialReadHint bounds the initial pre-allocated capacity derived from an
// untrusted f.Stat() size hint when maxBytes <= 0 or huge, preventing overflow
// or multi-gibibyte upfront allocations on sparse/bogus metadata while covering
// normal repository source and document files in a single allocation.
const maxInitialReadHint = 64 << 20

func readAllWithSizeHint(r io.Reader, sizeHint, maxBytes int64) ([]byte, error) {
	clamped := sizeHint
	if clamped < 0 {
		clamped = 0
	}
	if maxBytes > 0 && clamped > maxBytes {
		clamped = maxBytes
	}
	const maxInt = int(^uint(0) >> 1)
	maxCap := maxInitialReadHint
	if maxCap > maxInt {
		maxCap = maxInt
	}
	var capHint int
	if clamped >= int64(maxCap-1) {
		capHint = maxCap
	} else {
		capHint = int(clamped) + 1
	}
	buf := make([]byte, 0, capHint)
	for {
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				return buf, nil
			}
			return buf, err
		}
		if len(buf) == cap(buf) {
			if cap(buf) < 512 {
				next := make([]byte, len(buf), 512)
				copy(next, buf)
				buf = next
			} else {
				buf = append(buf, 0)[:len(buf)]
			}
		}
	}
}

// isRichDocDispatch reports whether a classified file should be routed through
// the pure-Go rich document extractor rather than raw code chunking.
func isRichDocDispatch(lang string, cfg config.Config) bool {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "docx", "xlsx", "pptx", "epub":
		return true
	case "html":
		return cfg.EffectiveIndexRichDocs()
	default:
		return false
	}
}

// writeDocSnapshotTemp writes validated document bytes into a private 0600 temp
// file preserving the file's real extension so path-based extractors dispatch
// cleanly without a TOCTOU window against the live workspace path.
func writeDocSnapshotTemp(raw []byte, ext string) (string, error) {
	safeExt := sanitizeTempDocExt(ext)
	f, err := os.CreateTemp("", "treedb-doc-snap-*"+safeExt)
	if err != nil {
		return "", err
	}
	snapPath := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(snapPath)
		return "", err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(snapPath)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(snapPath)
		return "", err
	}
	return snapPath, nil
}

func sanitizeTempDocExt(ext string) string {
	s := strings.ToLower(strings.TrimSpace(ext))
	s = strings.TrimPrefix(s, ".")
	if s == "" || len(s) > 16 {
		return ".bin"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return ".bin"
		}
	}
	return "." + s
}

func writePDFSnapshotTemp(raw []byte) (string, error) {
	return writeDocSnapshotTemp(raw, ".pdf")
}

func buildDefaultPageOCR(cfg config.Config) extract.PageOCR {
	extMode := cfg.EffectivePDFExtractor()
	if extMode == "off" || extMode == "pdftotext" {
		return nil
	}
	mode := cfg.EffectivePDFOCR()
	if mode == "off" {
		return nil
	}
	if mode == "cmd" || cfg.EffectivePDFOCRCmd() != "" {
		return &extract.HarnessPageOCR{
			Command: cfg.EffectivePDFOCRCmd(),
			Timeout: cfg.EffectivePDFOCRTimeout(),
		}
	}
	switch mode {
	case "auto", "all":
		// Construction is zero-cost; LlamaPageOCR lazily starts managed
		// LightOnOCR-3-0.8B llama-server ONLY when a PDF actually has complex
		// pages to OCR.
		return &extract.LlamaPageOCR{
			Timeout: cfg.EffectivePDFOCRTimeout(),
		}
	default:
		return nil
	}
}

func scrubbedGitEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(k) {
		case "GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_COMMON_DIR",
			"GIT_SUPER_PREFIX",
			"GIT_PREFIX",
			"GIT_NAMESPACE",
			"GIT_CONFIG",
			"GIT_CONFIG_PARAMETERS",
			"GIT_CONFIG_COUNT":
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "GIT_TERMINAL_PROMPT=0")
	return out
}

// gitWorkingTreeClean reports true iff repoDir is a git working tree with zero
// staged, unstaged, or untracked (non-ignored) changes.
func gitWorkingTreeClean(ctx context.Context, repoDir string, logf func(string, ...any)) bool {
	if strings.TrimSpace(repoDir) == "" {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > defaultGitLocalTimeout {
		runCtx, cancel = context.WithTimeout(ctx, defaultGitLocalTimeout)
		defer cancel()
	}
	cmd := exec.CommandContext(runCtx, "git", "--no-replace-objects", "--no-optional-locks", "-C", repoDir, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
	configureGitCommand(cmd)
	cmd.Env = scrubbedGitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if logf != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				logf("warning: git status clean check failed for %s: %v (%s)", repoDir, err, msg)
			} else {
				logf("warning: git status clean check failed for %s: %v", repoDir, err)
			}
		}
		return false
	}
	return stdout.Len() == 0
}

const maxCleanVerifyPaths = 64

// gitPathsMatchHead verifies that every path in toIndex matches the blob bytes
// at headSHA (by SHA-256) and every path in toDelete is absent from headSHA.
// Fails closed on any git error, timeout, missing metadata, or excessive path count.
func gitPathsMatchHead(
	ctx context.Context,
	repoDir string,
	headSHA string,
	toIndex []string,
	toDelete []string,
	meta map[string]RepoFileMeta,
	logf func(string, ...any),
) bool {
	if strings.TrimSpace(repoDir) == "" || strings.TrimSpace(headSHA) == "" {
		return false
	}
	if len(toIndex)+len(toDelete) > maxCleanVerifyPaths {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	env := scrubbedGitEnv()
	for _, p := range toIndex {
		m, ok := meta[p]
		if !ok || m.SHA256 == "" {
			return false
		}
		runCtx, cancel := context.WithTimeout(ctx, defaultGitLocalTimeout)
		cmd := exec.CommandContext(runCtx, "git", "--no-replace-objects", "--no-optional-locks", "-C", repoDir, "cat-file", "blob", headSHA+":./"+p)
		configureGitCommand(cmd)
		cmd.Env = env
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			cancel()
			return false
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			cancel()
			return false
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, stdout)
		waitErr := cmd.Wait()
		cancel()
		if copyErr != nil || waitErr != nil {
			if logf != nil {
				logf("warning: git head blob check failed for %s: %v", p, waitErr)
			}
			return false
		}
		if hex.EncodeToString(h.Sum(nil)) != m.SHA256 {
			return false
		}
	}
	for _, p := range toDelete {
		runCtx, cancel := context.WithTimeout(ctx, defaultGitLocalTimeout)
		cmd := exec.CommandContext(runCtx, "git", "--no-replace-objects", "--literal-pathspecs", "--no-optional-locks", "-C", repoDir, "ls-tree", "--name-only", "-z", headSHA, "--", p)
		configureGitCommand(cmd)
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		cancel()
		if err != nil {
			if logf != nil {
				logf("warning: git head delete check failed for %s: %v", p, err)
			}
			return false
		}
		if stdout.Len() != 0 {
			return false
		}
	}
	return true
}
