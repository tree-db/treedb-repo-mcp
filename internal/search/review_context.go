package search

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/symbols"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	defaultReviewDepth      = 2
	maxReviewDepth          = 2
	defaultReviewMaxSymbols = 20
	maxReviewMaxSymbols     = 50
	defaultReviewMaxCallers = 40
	maxReviewMaxCallers     = 100
	maxReviewUntouchedTests = 50
	maxReviewCalleeList     = 20
	maxReviewSnippetRunes   = 100
	maxReviewPackageEdges   = 50
)

// ReviewContextOptions configures Engine.ReviewContext and the review_context MCP tool.
type ReviewContextOptions struct {
	BaseRef         string                 `json:"base_ref,omitempty"`
	Ref             string                 `json:"ref"`
	Depth           int                    `json:"depth,omitempty"`
	MaxSymbols      int                    `json:"max_symbols,omitempty"`
	MaxCallers      int                    `json:"max_callers,omitempty"`
	IncludeTests    *bool                  `json:"include_tests,omitempty"`
	IncludeMemory   *bool                  `json:"include_memory,omitempty"`
	MaxMemoryTokens int                    `json:"max_memory_tokens,omitempty"`
	IncludeEvidence bool                   `json:"include_evidence,omitempty"`
	Evidence        *ReviewEvidenceOptions `json:"evidence,omitempty"`
}

// ReviewSnapshot identifies the exact verified commit pair and overlay stats for review_context.
type ReviewSnapshot struct {
	VerifiedCommit    string `json:"verified_commit"`
	BaseCommit        string `json:"base_commit"`
	IndexedCommit     string `json:"indexed_commit,omitempty"`
	MergeBaseResolved bool   `json:"merge_base_resolved,omitempty"`
	Drift             bool   `json:"drift"`
	OverlayFiles      int    `json:"overlay_files"`
}

// DiffHunkRange is a 1-based inclusive line span modified in a changed file.
type DiffHunkRange struct {
	StartLine int `json:"start_line"`
	EndLine   int `json:"end_line"`
}

// ChangedFileSummary describes one file changed between base_commit and verified_commit.
type ChangedFileSummary struct {
	Path         string          `json:"path"`
	OldPath      string          `json:"old_path,omitempty"`
	Status       string          `json:"status"` // "A", "M", "D", "R"
	AddedLines   int             `json:"added_lines,omitempty"`
	DeletedLines int             `json:"deleted_lines,omitempty"`
	Binary       bool            `json:"binary,omitempty"`
	Hunks        []DiffHunkRange `json:"hunks,omitempty"`
}

// ChangedSymbolDelta describes one AST symbol added, modified, or removed in the diff.
type ChangedSymbolDelta struct {
	Name             string   `json:"name"`
	QualifiedName    string   `json:"qualified_name,omitempty"`
	Kind             string   `json:"kind"`
	Lang             string   `json:"lang,omitempty"`
	Path             string   `json:"path"`
	StartLine        int      `json:"start_line,omitempty"`
	EndLine          int      `json:"end_line,omitempty"`
	ChangeKind       string   `json:"change_kind"` // "added" | "modified" | "removed"
	BaseSig          string   `json:"base_sig,omitempty"`
	HeadSig          string   `json:"head_sig,omitempty"`
	SignatureChanged bool     `json:"signature_changed,omitempty"`
	AddedCallees     []string `json:"added_callees,omitempty"`
	RemovedCallees   []string `json:"removed_callees,omitempty"`
	IsExported       bool     `json:"is_exported,omitempty"`
	IsPublicAPI      bool     `json:"is_public_api,omitempty"`
}

// UntouchedCallerHit is a production call site outside changed_files that calls a changed symbol.
type UntouchedCallerHit struct {
	CallerName             string `json:"caller_name"`
	CallerQualifiedName    string `json:"caller_qualified_name,omitempty"`
	CallerKind             string `json:"caller_kind,omitempty"`
	Path                   string `json:"path"`
	Line                   int    `json:"line"`
	Snippet                string `json:"snippet,omitempty"`
	Hop                    int    `json:"hop"`
	TargetSymbol           string `json:"target_symbol"`
	TargetPath             string `json:"target_path,omitempty"`
	TargetSigChanged       bool   `json:"target_sig_changed,omitempty"`
	TargetChangeKind       string `json:"target_change_kind,omitempty"`
	IsPublicAPI            bool   `json:"is_public_api,omitempty"`
	CrossesPackageBoundary bool   `json:"crosses_package_boundary,omitempty"`
}

// PackageEdgeDelta describes one net-new or removed cross-package dependency edge.
type PackageEdgeDelta struct {
	FromPkg      string `json:"from_pkg"`
	ToPkg        string `json:"to_pkg"`
	Kind         string `json:"kind"` // "imports" | "calls"
	SampleSymbol string `json:"sample_symbol,omitempty"`
}

// PackageGraphDelta summarizes net-new and removed cross-package import/call edges
// across changed files between base_commit and verified_commit.
type PackageGraphDelta struct {
	AddedEdges   []PackageEdgeDelta `json:"added_edges,omitempty"`
	RemovedEdges []PackageEdgeDelta `json:"removed_edges,omitempty"`
	Truncated    bool               `json:"truncated,omitempty"`
}

// ReviewImpact aggregates bounded 1-2 hop blast radius across changed_symbols.
type ReviewImpact struct {
	Depth              int                  `json:"depth"`
	TotalUntouched     int                  `json:"total_untouched"`
	ByDepthCounts      map[string]int       `json:"by_depth_counts,omitempty"`
	UntouchedCallers   []UntouchedCallerHit `json:"untouched_callers,omitempty"`
	UntouchedTestFiles []string             `json:"untouched_test_files,omitempty"`
	Truncated          bool                 `json:"truncated,omitempty"`
}

// ReviewMemorySummary is a compact memory record attached to review_context by mcpserver.
type ReviewMemorySummary struct {
	ID                 string   `json:"id"`
	Repo               string   `json:"repo,omitempty"`
	Kind               string   `json:"kind"`
	Tier               string   `json:"tier,omitempty"`
	VerificationStatus string   `json:"verification_status,omitempty"`
	Title              string   `json:"title,omitempty"`
	Body               string   `json:"body"`
	LinkedPaths        []string `json:"linked_paths,omitempty"`
	StaleCodeWarning   bool     `json:"stale_code_warning,omitempty"`
	StaleCodeReason    string   `json:"stale_code_reason,omitempty"`
	ChangedPaths       []string `json:"changed_paths,omitempty"`
	CheckedCommitSHA   string   `json:"checked_commit_sha,omitempty"`
}

// ReviewContextResponse is returned by Engine.ReviewContext and the review_context MCP tool.
type ReviewContextResponse struct {
	Repo              string                   `json:"repo,omitempty"`
	ElapsedMs         float64                  `json:"elapsed_ms"`
	Snapshot          *ReviewSnapshot          `json:"snapshot"`
	ChangedFiles      []ChangedFileSummary     `json:"changed_files"`
	ChangedSymbols    []ChangedSymbolDelta     `json:"changed_symbols,omitempty"`
	PackageGraphDelta *PackageGraphDelta       `json:"package_graph_delta,omitempty"`
	Impact            *ReviewImpact            `json:"impact,omitempty"`
	TestCoverage      *ReviewTestCoverage      `json:"test_coverage,omitempty"`
	CIGates           *store.CITopologySummary `json:"ci_gates,omitempty"`
	MissingCoChanges  []store.CoChangeHint     `json:"missing_cochanges,omitempty"`
	Evidence          *ReviewEvidence          `json:"evidence,omitempty"`
	PotentialClones   []SemanticCloneHint      `json:"potential_clones,omitempty"`
	Memories          []ReviewMemorySummary    `json:"memories,omitempty"`
	Notes             []string                 `json:"notes,omitempty"`
}

var errReviewBaseDrift = errors.New("review_context failed closed: base index changed concurrently during query; retry")

// IsReviewBaseDriftError reports whether err is the fail-closed concurrent
// base-index drift error returned when sync_state shifts during a review query.
func IsReviewBaseDriftError(err error) bool {
	return errors.Is(err, errReviewBaseDrift)
}

// PreparedReviewContext bundles a commit-verified base ReviewContextResponse
// (with Evidence == nil) alongside the immutable diff/AST prerequisites needed
// by Engine.ComputePreparedReviewEvidence. It retains zero open Store/TreeDB
// handles and is safe for concurrent ComputePreparedReviewEvidence calls.
type PreparedReviewContext struct {
	Response ReviewContextResponse

	cfg          config.Config
	repoDir      string
	subdirPrefix string
	baseSHA      string
	headSHA      string
	includeTests bool
	emptyDiff    bool
	ov           *commitOverlay
	evInput      *reviewEvidenceInput
	retained     int64
}

// RetainedBytes returns the estimated retained heap bytes of p, including its
// base ReviewContextResponse, preloaded diff/AST evidence inputs, and any
// retained commitOverlay.
func (p *PreparedReviewContext) RetainedBytes() int64 {
	if p == nil {
		return 0
	}
	if p.retained > 0 {
		return p.retained
	}
	return p.computeRetainedBytes()
}

func (p *PreparedReviewContext) computeRetainedBytes() int64 {
	if p == nil {
		return 0
	}
	total := int64(unsafe.Sizeof(*p))
	total += int64(len(p.repoDir) + len(p.subdirPrefix) + len(p.baseSHA) + len(p.headSHA))
	total += EstimateReviewContextResponseBytes(p.Response)
	total += estimateReviewEvidenceInputBytes(p.evInput)
	total += estimateCommitOverlayBytes(p.ov)
	return total
}

type validatedReviewOpts struct {
	cfg          config.Config
	repoDir      string
	headRef      string
	baseRef      string
	depth        int
	maxSymbols   int
	maxCallers   int
	includeTests bool
}

func (e *Engine) validateReviewContextOptions(ctx context.Context, opts ReviewContextOptions) (validatedReviewOpts, error) {
	if err := ctx.Err(); err != nil {
		return validatedReviewOpts{}, err
	}
	if e == nil || e.store == nil {
		return validatedReviewOpts{}, errors.New("review_context failed closed: store is unavailable")
	}

	headRef, err := validateCommitRefArg(opts.Ref)
	if err != nil {
		return validatedReviewOpts{}, fmt.Errorf("review_context failed closed: %w", err)
	}
	if headRef == "" {
		return validatedReviewOpts{}, errors.New("review_context failed closed: ref is required")
	}
	baseRef, err := validateCommitRefArg(opts.BaseRef)
	if err != nil {
		return validatedReviewOpts{}, fmt.Errorf("review_context failed closed: invalid base_ref: %w", err)
	}

	depth := opts.Depth
	if depth < 0 {
		return validatedReviewOpts{}, fmt.Errorf("review_context failed closed: depth must be 1..%d (got %d)", maxReviewDepth, depth)
	}
	if depth == 0 {
		depth = defaultReviewDepth
	}
	if depth > maxReviewDepth {
		depth = maxReviewDepth
	}

	maxSymbols := opts.MaxSymbols
	if maxSymbols <= 0 {
		maxSymbols = defaultReviewMaxSymbols
	}
	if maxSymbols > maxReviewMaxSymbols {
		maxSymbols = maxReviewMaxSymbols
	}

	maxCallers := opts.MaxCallers
	if maxCallers <= 0 {
		maxCallers = defaultReviewMaxCallers
	}
	if maxCallers > maxReviewMaxCallers {
		maxCallers = maxReviewMaxCallers
	}

	includeTests := true
	if opts.IncludeTests != nil {
		includeTests = *opts.IncludeTests
	}

	cfg := e.store.Config()
	repoDir := strings.TrimSpace(cfg.RepoDir)
	if repoDir == "" {
		return validatedReviewOpts{}, errors.New("review_context failed closed: repository directory is unavailable")
	}

	return validatedReviewOpts{
		cfg:          cfg,
		repoDir:      repoDir,
		headRef:      headRef,
		baseRef:      baseRef,
		depth:        depth,
		maxSymbols:   maxSymbols,
		maxCallers:   maxCallers,
		includeTests: includeTests,
	}, nil
}

// PrepareReviewContext executes the base diff, AST symbol/callee delta, package
// graph delta, semantic clone, blast-radius impact, co-change, test coverage,
// and CI topology stages of ReviewContext once without running incremental
// ReviewEvidence traversal. It retries up to 2 attempts on concurrent base-index
// drift and fails closed if the base index remains unstable.
func (e *Engine) PrepareReviewContext(ctx context.Context, opts ReviewContextOptions) (*PreparedReviewContext, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	v, err := e.validateReviewContextOptions(ctx, opts)
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		prep, prepErr := e.prepareReviewContextOnce(ctx, v, start)
		if prepErr != nil {
			if errors.Is(prepErr, errReviewBaseDrift) && attempt == 0 {
				continue
			}
			return nil, prepErr
		}
		return prep, nil
	}
	return nil, errReviewBaseDrift
}

func (e *Engine) prepareReviewContextOnce(ctx context.Context, v validatedReviewOpts, start time.Time) (*PreparedReviewContext, error) {
	ov, ovErr := e.resolveReviewOverlay(ctx, v.cfg, v.repoDir, v.headRef)
	if ovErr != nil {
		return nil, ovErr
	}
	prep, err := e.prepareReviewContextWithOverlay(ctx, v.cfg, v.repoDir, v.baseRef, v.depth, v.maxSymbols, v.maxCallers, v.includeTests, ov, start)
	if err != nil {
		return nil, err
	}
	if ciGates, ok, ciErr := e.store.GetCITopology(); ciErr == nil && ok && !ciGates.IsEmpty() {
		if ov == nil || ov.TargetSHA == "" || ov.TargetSHA == ov.BaseSHA {
			prep.Response.CIGates = ciGates
		} else if out, dErr := gitRunStdoutScrubbed(ctx, v.repoDir, nil, "diff", "--name-only", ov.BaseSHA, ov.TargetSHA, "--", ".github/workflows"); dErr == nil && len(bytes.TrimSpace(out)) == 0 {
			prep.Response.CIGates = ciGates
		}
	}
	if !e.verifyOverlayBaseStable(ov) {
		return nil, errReviewBaseDrift
	}
	prep.Response.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	prep.retained = prep.computeRetainedBytes()
	return prep, nil
}

// ComputePreparedReviewEvidence executes bounded opt-in ReviewEvidence search
// against a previously verified PreparedReviewContext, failing closed if the
// underlying base index drifted or invalidated either before or during the
// evidence query, and preserving zero-diff Backend=="none" parity.
func (e *Engine) ComputePreparedReviewEvidence(
	ctx context.Context,
	prep *PreparedReviewContext,
	evOpts *ReviewEvidenceOptions,
) (*ReviewEvidence, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e == nil || e.store == nil {
		return nil, errors.New("review_context failed closed: store is unavailable")
	}
	if prep == nil {
		return nil, errors.New("review_context failed closed: prepared review context is nil")
	}
	if !e.verifyOverlayBaseStable(prep.ov) {
		return nil, errReviewBaseDrift
	}
	if prep.emptyDiff {
		return emptyReviewEvidence(evOpts), nil
	}
	eqc, closeEQC, err := e.openReviewEdgeQueryCtx(prep.ov)
	if err != nil {
		return nil, err
	}
	if closeEQC != nil {
		defer closeEQC()
	}
	if !e.verifyOverlayBaseStable(prep.ov) {
		return nil, errReviewBaseDrift
	}
	ev, err := e.computeReviewEvidence(ctx, prep.cfg, prep.repoDir, prep.subdirPrefix, prep.baseSHA, prep.headSHA, evOpts, prep.includeTests, prep.evInput, eqc)
	if err != nil {
		return nil, err
	}
	if !e.verifyOverlayBaseStable(prep.ov) {
		return nil, errReviewBaseDrift
	}
	return ev, nil
}

// ReviewContext computes a single-round-trip, commit-exact diff-aware PR review
// bundle: changed files and hunks, AST symbol/signature/callee deltas, and
// bounded 1-2 hop untouched callers and test files anchored to opts.Ref.
func (e *Engine) ReviewContext(ctx context.Context, opts ReviewContextOptions) (ReviewContextResponse, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	v, err := e.validateReviewContextOptions(ctx, opts)
	if err != nil {
		return ReviewContextResponse{}, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		prep, prepErr := e.prepareReviewContextOnce(ctx, v, start)
		if prepErr != nil {
			if errors.Is(prepErr, errReviewBaseDrift) && attempt == 0 {
				continue
			}
			return ReviewContextResponse{}, prepErr
		}
		res := prep.Response
		if opts.IncludeEvidence {
			ev, evErr := e.ComputePreparedReviewEvidence(ctx, prep, opts.Evidence)
			if evErr != nil {
				if errors.Is(evErr, errReviewBaseDrift) && attempt == 0 {
					continue
				}
				return ReviewContextResponse{}, evErr
			}
			res.Evidence = ev
		}
		res.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return res, nil
	}
	return ReviewContextResponse{}, errReviewBaseDrift
}

func (e *Engine) prepareReviewContextWithOverlay(
	ctx context.Context,
	cfg config.Config,
	repoDir, baseRef string,
	depth, maxSymbols, maxCallers int,
	includeTests bool,
	ov *commitOverlay,
	start time.Time,
) (*PreparedReviewContext, error) {
	headSHA := ov.TargetSHA
	indexedSHA := ov.BaseSHA
	baseSHA := indexedSHA
	mergeBaseResolved := false
	if baseRef != "" {
		resolvedBase, err := gitResolveCommitSHAScrubbed(ctx, repoDir, baseRef)
		if err != nil {
			return nil, fmt.Errorf("review_context failed closed: %w", err)
		}
		baseSHA = resolvedBase
	} else if indexedSHA != "" && indexedSHA != headSHA {
		mergeBaseSHA, err := gitResolveUniqueMergeBaseScrubbed(ctx, repoDir, indexedSHA, headSHA)
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(mergeBaseSHA, headSHA) {
			return nil, fmt.Errorf(
				"review_context failed closed: requested commit %s is an ancestor of indexed commit %s; supply explicit base_ref",
				shortReviewSHA(headSHA), shortReviewSHA(indexedSHA),
			)
		}
		baseSHA = mergeBaseSHA
		mergeBaseResolved = true
	}

	snap := &ReviewSnapshot{
		VerifiedCommit:    headSHA,
		BaseCommit:        baseSHA,
		MergeBaseResolved: mergeBaseResolved,
		Drift:             false,
		OverlayFiles:      len(ov.MaskedPaths),
	}
	if indexedSHA != "" && indexedSHA != baseSHA {
		snap.IndexedCommit = indexedSHA
	}

	resp := ReviewContextResponse{
		Snapshot:     snap,
		ChangedFiles: []ChangedFileSummary{},
	}

	if baseSHA == headSHA {
		resp.Impact = &ReviewImpact{
			Depth:         depth,
			ByDepthCounts: initDepthCounts(depth),
		}
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return &PreparedReviewContext{
			Response:     resp,
			cfg:          cfg,
			repoDir:      repoDir,
			baseSHA:      baseSHA,
			headSHA:      headSHA,
			includeTests: includeTests,
			emptyDiff:    true,
			ov:           ov,
		}, nil
	}

	subdirPrefix, err := gitRepoSubdirPrefixScrubbed(ctx, repoDir)
	if err != nil {
		return nil, fmt.Errorf("review_context failed closed: git rev-parse --show-prefix: %w", err)
	}

	// 1. Enumerate changed files with exact git modes and blob OIDs via plumbing diff-tree.
	diffTreeArgs := []string{
		"-c", "core.quotepath=false",
		"diff-tree", "-r", "--no-commit-id", "--raw", "-z", "-M", baseSHA, headSHA,
	}
	if subdirPrefix != "" {
		diffTreeArgs = append(diffTreeArgs, "--", ".")
	}
	rawDiffTree, err := gitRunStdoutScrubbed(ctx, repoDir, nil, diffTreeArgs...)
	if err != nil {
		return nil, fmt.Errorf("review_context failed closed: git diff-tree %s..%s: %w", shortReviewSHA(baseSHA), shortReviewSHA(headSHA), err)
	}
	entries, err := parseReviewDiffTreeRawZ(rawDiffTree, subdirPrefix)
	if err != nil {
		return nil, fmt.Errorf("review_context failed closed: parse git diff-tree: %w", err)
	}
	if len(entries) > defaultMaxOverlayFiles {
		return nil, fmt.Errorf(
			"review_context failed closed: diff %s..%s changes %d files (exceeds safety limit %d)",
			shortReviewSHA(baseSHA), shortReviewSHA(headSHA), len(entries), defaultMaxOverlayFiles,
		)
	}
	if len(entries) == 0 {
		resp.Impact = &ReviewImpact{
			Depth:         depth,
			ByDepthCounts: initDepthCounts(depth),
		}
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return &PreparedReviewContext{
			Response:     resp,
			cfg:          cfg,
			repoDir:      repoDir,
			subdirPrefix: subdirPrefix,
			baseSHA:      baseSHA,
			headSHA:      headSHA,
			includeTests: includeTests,
			emptyDiff:    true,
			ov:           ov,
		}, nil
	}

	// Sort entries deterministically by effective path.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].path != entries[j].path {
			return entries[i].path < entries[j].path
		}
		return entries[i].oldPath < entries[j].oldPath
	})

	knownPaths := make(map[string]int, len(entries))
	changedFilesSet := make(map[string]struct{}, len(entries)*2)
	for i, ent := range entries {
		knownPaths[ent.path] = i
		changedFilesSet[ent.path] = struct{}{}
		if ent.oldPath != "" {
			changedFilesSet[ent.oldPath] = struct{}{}
		}
	}

	// 2. Enforce delta byte-size bounds via git cat-file --batch-check BEFORE reading any blobs or diffs.
	var sizeCheckOIDs []string
	for _, ent := range entries {
		if ent.status != "D" && isRegularGitMode(ent.dstMode) && isValidBlobOID(ent.dstOID) {
			sizeCheckOIDs = append(sizeCheckOIDs, ent.dstOID)
		}
		if ent.status != "A" && isRegularGitMode(ent.srcMode) && isValidBlobOID(ent.srcOID) {
			sizeCheckOIDs = append(sizeCheckOIDs, ent.srcOID)
		}
	}
	var blobSizes map[string]int64
	if len(sizeCheckOIDs) > 0 {
		blobSizes, err = gitBatchCheckBlobSizesScrubbed(ctx, repoDir, sizeCheckOIDs)
		if err != nil {
			return nil, fmt.Errorf("review_context failed closed: check diff blob sizes: %w", err)
		}
		var totalDeltaBytes int64
		for _, ent := range entries {
			if ent.status != "D" && isRegularGitMode(ent.dstMode) && isValidBlobOID(ent.dstOID) {
				totalDeltaBytes += blobSizes[ent.dstOID]
			}
			if ent.status != "A" && isRegularGitMode(ent.srcMode) && isValidBlobOID(ent.srcOID) {
				totalDeltaBytes += blobSizes[ent.srcOID]
			}
		}
		if totalDeltaBytes > defaultMaxOverlayTotalBytes {
			return nil, fmt.Errorf(
				"review_context failed closed: diff %s..%s combined delta (%d bytes) exceeds %d MiB safety limit",
				shortReviewSHA(baseSHA), shortReviewSHA(headSHA), totalDeltaBytes, defaultMaxOverlayTotalBytes>>20,
			)
		}
	}

	// 3. Collect per-file line counts (--numstat) and exact -U0 diff hunks.
	numstatArgs := []string{
		"-c", "core.quotepath=false",
		"-c", "diff.relative=false",
		"-c", "diff.external=",
		"diff", "--numstat", "-z", "-M", "--no-ext-diff", "--no-textconv", baseSHA, headSHA, "--",
	}
	if subdirPrefix != "" {
		numstatArgs = append(numstatArgs, ".")
	}
	rawNumstat, err := gitRunStdoutScrubbed(ctx, repoDir, nil, numstatArgs...)
	if err != nil {
		return nil, fmt.Errorf("review_context failed closed: git diff --numstat: %w", err)
	}
	numstats := parseGitDiffNumstatZ(rawNumstat, subdirPrefix)

	hunkDiffArgs := []string{
		"-c", "core.quotepath=false",
		"-c", "diff.relative=false",
		"-c", "diff.noprefix=false",
		"-c", "diff.external=",
		"diff", "-U0", "-M", "--text", "--inter-hunk-context=0", "--no-ext-diff", "--no-textconv", "--no-color",
		"--src-prefix=a/", "--dst-prefix=b/",
		baseSHA, headSHA, "--",
	}
	if subdirPrefix != "" {
		hunkDiffArgs = append(hunkDiffArgs, ".")
	}
	rawUnified, err := gitRunStdoutScrubbedLimit(ctx, repoDir, nil, defaultMaxOverlayTotalBytes, hunkDiffArgs...)
	if err != nil {
		return nil, fmt.Errorf("review_context failed closed: git diff -U0: %w", err)
	}
	hunksByPath := parseUnifiedDiffHunks(rawUnified, subdirPrefix, knownPaths)

	changedFiles := make([]ChangedFileSummary, 0, len(entries))
	for _, ent := range entries {
		cf := ChangedFileSummary{
			Path:   ent.path,
			Status: ent.status,
		}
		if ent.status == "R" && ent.oldPath != "" && ent.oldPath != ent.path {
			cf.OldPath = ent.oldPath
		}
		if ns, ok := numstats[ent.path]; ok {
			cf.AddedLines = ns.added
			cf.DeletedLines = ns.deleted
			cf.Binary = ns.binary
		}
		if ent.status != "D" {
			if hi, ok := hunksByPath[ent.path]; ok && len(hi.summaryHunks) > 0 {
				cf.Hunks = hi.summaryHunks
			}
		}
		changedFiles = append(changedFiles, cf)
	}
	resp.ChangedFiles = changedFiles

	// 4. Batch-read git blobs needed for base & head AST symbol/callee extraction.
	maxBlobBytes := int64(symbols.MaxSourceBytes)
	if cfg.MaxFileBytes > 0 && cfg.MaxFileBytes < maxBlobBytes {
		maxBlobBytes = cfg.MaxFileBytes
	}

	var oidsToRead []string
	needHeadFromGit := make([]bool, len(entries))
	needBaseFromGit := make([]bool, len(entries))
	headEligible := make([]bool, len(entries))
	baseEligible := make([]bool, len(entries))
	headParsed := make([]bool, len(entries))
	baseParsed := make([]bool, len(entries))
	headSkipReason := make([]string, len(entries))
	baseSkipReason := make([]string, len(entries))
	reuseOverlayHead := make([]bool, len(entries))
	needHeadRawForImports := make([]bool, len(entries))

	for i, ent := range entries {
		// Head side
		if ent.status != "D" && isRegularGitMode(ent.dstMode) && isValidBlobOID(ent.dstOID) {
			_, headLang, include, _ := cfg.ClassifyRepoFile(ent.path)
			if include && symbols.SupportedLang(headLang, ent.path) {
				headEligible[i] = true
				sz, ok := blobSizes[ent.dstOID]
				switch {
				case !ok:
					headSkipReason[i] = "head blob missing"
				case sz == 0:
					headParsed[i] = true
				case sz > maxBlobBytes:
					headSkipReason[i] = fmt.Sprintf("head exceeds AST size limit (%d > %d bytes)", sz, maxBlobBytes)
				default:
					// Reuse already-extracted overlay AST only when within AST size limit and non-empty
					// (if empty in overlay, re-extract from git to distinguish empty file from parse error).
					if ov != nil && !ov.isFastPath() {
						if ovFile := ov.Files[ent.path]; ovFile != nil && ovFile.Status == "indexed" && len(ovFile.Symbols) > 0 {
							reuseOverlayHead[i] = true
							headParsed[i] = true
							// When reusing overlay edges for a Go file that has qualified exported calls
							// alongside imports, fetch its blob in the same cat-file batch so go/parser.ImportsOnly
							// can resolve import aliases symmetrically with the base side.
							// Also include changed non-test blobs in the same batch when includeTests is true
							// so static uncovered-branch scanning reuses one cat-file read.
							if (includeTests && !isTestSourcePath(ent.path)) || (isGoReviewFile(headLang, ent.path) && hasPotentialGoImportCall(ovFile.Edges)) {
								needHeadRawForImports[i] = true
								oidsToRead = append(oidsToRead, ent.dstOID)
							}
						}
					}
					if !reuseOverlayHead[i] {
						needHeadFromGit[i] = true
						oidsToRead = append(oidsToRead, ent.dstOID)
					}
				}
			}
		}
		// Base side
		if ent.status != "A" && isRegularGitMode(ent.srcMode) && isValidBlobOID(ent.srcOID) {
			basePath := ent.oldPath
			if basePath == "" {
				basePath = ent.path
			}
			_, baseLang, include, _ := cfg.ClassifyRepoFile(basePath)
			if include && symbols.SupportedLang(baseLang, basePath) {
				baseEligible[i] = true
				sz, ok := blobSizes[ent.srcOID]
				switch {
				case !ok:
					baseSkipReason[i] = "base blob missing"
				case sz == 0:
					baseParsed[i] = true
				case sz > maxBlobBytes:
					baseSkipReason[i] = fmt.Sprintf("base exceeds AST size limit (%d > %d bytes)", sz, maxBlobBytes)
				default:
					needBaseFromGit[i] = true
					oidsToRead = append(oidsToRead, ent.srcOID)
				}
			}
		}
	}

	var blobsByOID map[string][]byte
	if len(oidsToRead) > 0 {
		blobsByOID, err = gitBatchReadBlobsByOIDScrubbed(ctx, repoDir, oidsToRead)
		if err != nil {
			return nil, fmt.Errorf("review_context failed closed: read diff blobs: %w", err)
		}
	}

	// 5. Compute AST symbol, callee, and cross-package edge deltas across changed_files.
	var allChangedSymbols []ChangedSymbolDelta
	basePkgEdges := make(map[packageEdgeKey]string)
	headPkgEdges := make(map[packageEdgeKey]string)
	pkgEdgesPartial := false
	evInput := &reviewEvidenceInput{
		entries:         entries,
		changedFilesSet: changedFilesSet,
		hunksByPath:     hunksByPath,
		headSymsByPath:  make(map[string][]reviewSymbol, len(entries)),
		headBlobsByPath: make(map[string][]byte, len(entries)),
	}
	var testCovBlobs map[string][]byte
	if includeTests {
		testCovBlobs = make(map[string][]byte, len(entries))
	}
	for i, ent := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		basePath := ent.oldPath
		if basePath == "" {
			basePath = ent.path
		}
		var baseLang string
		var baseRaw []byte
		var baseSyms []reviewSymbol
		var baseEdges []reviewCallEdge
		var baseImports []reviewImportEdge
		if needBaseFromGit[i] {
			raw, ok := blobsByOID[ent.srcOID]
			if !ok {
				baseSkipReason[i] = "base blob unreadable"
			} else if isLikelyBinaryBlob(raw) {
				baseSkipReason[i] = "base blob is binary"
			} else {
				baseRaw = raw
				_, baseLang, _, _ = cfg.ClassifyRepoFile(basePath)
				syms, edges, extractErr := symbols.ExtractWithEdges(baseLang, basePath, raw)
				if extractErr != nil {
					baseSkipReason[i] = "base AST parse error"
				} else {
					baseSyms = convertExtractedSymbols(syms)
					baseEdges, baseImports = splitExtractedEdges(edges)
					baseParsed[i] = true
				}
			}
		}

		var headLang string
		var headRaw []byte
		var headSyms []reviewSymbol
		var headEdges []reviewCallEdge
		var headImports []reviewImportEdge
		if ent.status != "D" {
			if reuseOverlayHead[i] {
				_, headLang, _, _ = cfg.ClassifyRepoFile(ent.path)
				ovFile := ov.Files[ent.path]
				headSyms = convertOverlaySymbols(ovFile.Symbols)
				headEdges, headImports = splitOverlayEdges(ovFile.Edges)
				if needHeadRawForImports[i] {
					if raw, ok := blobsByOID[ent.dstOID]; ok && !isLikelyBinaryBlob(raw) {
						headRaw = raw
					}
				}
			} else if needHeadFromGit[i] {
				raw, ok := blobsByOID[ent.dstOID]
				if !ok {
					headSkipReason[i] = "head blob unreadable"
				} else if isLikelyBinaryBlob(raw) {
					headSkipReason[i] = "head blob is binary"
				} else {
					headRaw = raw
					if evInput != nil {
						evInput.headBlobsByPath[ent.path] = raw
					}
					_, headLang, _, _ = cfg.ClassifyRepoFile(ent.path)
					syms, edges, extractErr := symbols.ExtractWithEdges(headLang, ent.path, raw)
					if extractErr != nil {
						headSkipReason[i] = "head AST parse error"
					} else {
						headSyms = convertExtractedSymbols(syms)
						headEdges, headImports = splitExtractedEdges(edges)
						headParsed[i] = true
					}
				}
			}
		}
		if evInput != nil && len(headSyms) > 0 {
			evInput.headSymsByPath[ent.path] = headSyms
		}
		if testCovBlobs != nil && len(headRaw) > 0 && !isTestSourcePath(ent.path) {
			testCovBlobs[ent.path] = headRaw
		}

		// Distinguish an unparsed blob from a genuinely empty symbol list so
		// oversized or unparseable sides never produce false symbol additions or removals.
		switch ent.status {
		case "A":
			if headEligible[i] && !headParsed[i] {
				pkgEdgesPartial = true
				resp.Notes = append(resp.Notes, fmt.Sprintf("incomplete AST analysis for %s (%s); symbol diff skipped", ent.path, headSkipReason[i]))
				if evInput != nil {
					evInput.partialReasons = append(evInput.partialReasons, classifyASTSkipReason(ent.path, headSkipReason[i]))
				}
				continue
			}
		case "D":
			if baseEligible[i] && !baseParsed[i] {
				pkgEdgesPartial = true
				resp.Notes = append(resp.Notes, fmt.Sprintf("incomplete AST analysis for %s (%s); symbol diff skipped", ent.path, baseSkipReason[i]))
				if evInput != nil {
					evInput.partialReasons = append(evInput.partialReasons, classifyASTSkipReason(ent.path, baseSkipReason[i]))
				}
				continue
			}
		default:
			baseMissing := baseEligible[i] && !baseParsed[i]
			headMissing := headEligible[i] && !headParsed[i]
			if baseMissing || headMissing {
				pkgEdgesPartial = true
				var reasons []string
				if baseMissing && baseSkipReason[i] != "" {
					reasons = append(reasons, baseSkipReason[i])
				}
				if headMissing && headSkipReason[i] != "" {
					reasons = append(reasons, headSkipReason[i])
				}
				reason := strings.Join(reasons, "; ")
				if reason == "" {
					reason = "AST extraction unavailable"
				}
				resp.Notes = append(resp.Notes, fmt.Sprintf("incomplete AST analysis for %s (%s); symbol diff skipped", ent.path, reason))
				if evInput != nil {
					evInput.partialReasons = append(evInput.partialReasons, classifyASTSkipReason(ent.path, reason))
				}
				continue
			}
		}

		if evInput != nil && ent.status != "D" && !headEligible[i] && isRegularGitMode(ent.dstMode) {
			_, headLang, include, _ := cfg.ClassifyRepoFile(ent.path)
			if !include {
				evInput.partialReasons = append(evInput.partialReasons, ReviewEvidencePartialReason{
					Code:    "excluded_source",
					Path:    ent.path,
					Message: fmt.Sprintf("changed file %s is excluded from indexing", ent.path),
				})
			} else if !symbols.SupportedLang(headLang, ent.path) {
				evInput.partialReasons = append(evInput.partialReasons, ReviewEvidencePartialReason{
					Code:    "unsupported_language",
					Path:    ent.path,
					Message: fmt.Sprintf("changed file %s uses unsupported language %q for AST symbol extraction", ent.path, headLang),
				})
			}
		}

		baseRawCount := len(baseEdges) + len(baseImports)
		headRawCount := len(headEdges) + len(headImports)
		edgesComplete := baseRawCount < reviewMaxEdgesPerFile && headRawCount < reviewMaxEdgesPerFile
		if !edgesComplete {
			pkgEdgesPartial = true
		} else {
			if ent.status != "A" && len(baseImports) > 0 {
				recordCrossPackageEdges(basePkgEdges, basePath, baseLang, baseRaw, baseImports, baseEdges)
			}
			if ent.status != "D" && len(headImports) > 0 {
				recordCrossPackageEdges(headPkgEdges, ent.path, headLang, headRaw, headImports, headEdges)
			}
		}

		if len(baseSyms) == 0 && len(headSyms) == 0 {
			continue
		}
		hi := hunksByPath[ent.path]
		fileDeltas := diffFileSymbols(subdirPrefix, ent.path, basePath, ent.status, baseSyms, baseEdges, headSyms, headEdges, hi)
		allChangedSymbols = append(allChangedSymbols, fileDeltas...)
	}

	sortChangedSymbolDeltas(allChangedSymbols)
	var siblingPkgEdges map[packageEdgeKey]string
	if hasCandidatePackageEdgeDelta(basePkgEdges, headPkgEdges) {
		changedPkgPaths := make(map[string]struct{}, len(entries)*2)
		for _, ent := range entries {
			if p := normalizeReviewPath(ent.path); p != "" {
				changedPkgPaths[p] = struct{}{}
			}
			if p := normalizeReviewPath(ent.oldPath); p != "" {
				changedPkgPaths[p] = struct{}{}
			}
		}
		var sibPartial bool
		siblingPkgEdges, sibPartial = loadUnchangedSiblingPackageEdges(ctx, repoDir, subdirPrefix, baseSHA, cfg, basePkgEdges, headPkgEdges, changedPkgPaths, blobsByOID, maxBlobBytes)
		if sibPartial {
			pkgEdgesPartial = true
		}
	}
	resp.PackageGraphDelta = diffPackageGraphDelta(basePkgEdges, headPkgEdges, siblingPkgEdges, pkgEdgesPartial)
	evInput.allChangedSymbols = allChangedSymbols
	var maskedPaths map[string]struct{}
	if ov != nil {
		maskedPaths = ov.MaskedPaths
	}
	resp.PotentialClones = e.detectReviewSemanticClones(ctx, repoDir, entries, blobsByOID, allChangedSymbols, changedFilesSet, maskedPaths, defaultSemanticCloneMinScore)
	symbolsTruncated := false
	respChangedSymbols := allChangedSymbols
	if len(respChangedSymbols) > maxSymbols {
		respChangedSymbols = respChangedSymbols[:maxSymbols]
		symbolsTruncated = true
	}
	resp.ChangedSymbols = cloneChangedSymbolDeltas(respChangedSymbols)

	// 6. Compute aggregated 1-2 hop blast radius anchored to headSHA overlay (ov).
	var eqc *edgeQueryCtx
	var closeEQC func()
	if len(respChangedSymbols) > 0 {
		var eqcErr error
		eqc, closeEQC, eqcErr = e.openReviewEdgeQueryCtx(ov)
		if eqcErr != nil {
			return nil, eqcErr
		}
		if closeEQC != nil {
			defer closeEQC()
		}
	}

	impact, notes, err := e.computeReviewImpactWithEQC(ctx, subdirPrefix, respChangedSymbols, changedFilesSet, depth, maxCallers, includeTests, symbolsTruncated, ov, eqc)
	if err != nil {
		return nil, err
	}
	resp.Impact = impact
	if len(changedFilesSet) > 0 && e.store != nil {
		changedList := make([]string, 0, len(changedFilesSet))
		for p := range changedFilesSet {
			changedList = append(changedList, p)
		}
		if candidates, hErr := e.store.QueryMissingCoChangesCandidates(changedList, store.DefaultCoChangeMinCount, store.DefaultCoChangeMinProb); hErr == nil && len(candidates) > 0 {
			if hints, fErr := filterCoChangeHintsAtCommit(ctx, repoDir, subdirPrefix, headSHA, candidates, store.DefaultCoChangeLimit); fErr == nil && len(hints) > 0 {
				resp.MissingCoChanges = hints
			}
		}
	}
	if len(notes) > 0 {
		resp.Notes = append(resp.Notes, notes...)
	}
	if includeTests && len(respChangedSymbols) > 0 {
		cov, covErr := e.computeReviewTestCoverage(ctx, respChangedSymbols, changedFilesSet, hunksByPath, testCovBlobs, depth, symbolsTruncated, eqc)
		if covErr != nil {
			return nil, covErr
		}
		resp.TestCoverage = cov
	}
	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return &PreparedReviewContext{
		Response:     resp,
		cfg:          cfg,
		repoDir:      repoDir,
		subdirPrefix: subdirPrefix,
		baseSHA:      baseSHA,
		headSHA:      headSHA,
		includeTests: includeTests,
		emptyDiff:    false,
		ov:           ov,
		evInput:      evInput,
	}, nil
}

func cloneChangedSymbolDeltas(in []ChangedSymbolDelta) []ChangedSymbolDelta {
	if in == nil {
		return nil
	}
	out := make([]ChangedSymbolDelta, len(in))
	for i, cs := range in {
		cs.AddedCallees = slices.Clone(cs.AddedCallees)
		cs.RemovedCallees = slices.Clone(cs.RemovedCallees)
		out[i] = cs
	}
	return out
}

// EstimateReviewContextResponseBytes estimates the retained Go-heap footprint
// of a ReviewContextResponse (including optional ReviewEvidence).
func EstimateReviewContextResponseBytes(res ReviewContextResponse) int64 {
	total := int64(unsafe.Sizeof(res)) + int64(len(res.Repo))
	const strHdr = int64(unsafe.Sizeof(""))

	if res.Snapshot != nil {
		total += int64(unsafe.Sizeof(*res.Snapshot))
		total += int64(len(res.Snapshot.VerifiedCommit) + len(res.Snapshot.BaseCommit) + len(res.Snapshot.IndexedCommit))
	}

	total += int64(cap(res.ChangedFiles)) * int64(unsafe.Sizeof(ChangedFileSummary{}))
	for _, cf := range res.ChangedFiles {
		total += int64(len(cf.Path) + len(cf.OldPath) + len(cf.Status))
		total += int64(cap(cf.Hunks)) * int64(unsafe.Sizeof(DiffHunkRange{}))
	}

	total += estimateChangedSymbolDeltasBytes(res.ChangedSymbols)

	if res.PackageGraphDelta != nil {
		total += int64(unsafe.Sizeof(*res.PackageGraphDelta))
		total += int64(cap(res.PackageGraphDelta.AddedEdges)+cap(res.PackageGraphDelta.RemovedEdges)) * int64(unsafe.Sizeof(PackageEdgeDelta{}))
		for _, e := range res.PackageGraphDelta.AddedEdges {
			total += int64(len(e.FromPkg) + len(e.ToPkg) + len(e.Kind) + len(e.SampleSymbol))
		}
		for _, e := range res.PackageGraphDelta.RemovedEdges {
			total += int64(len(e.FromPkg) + len(e.ToPkg) + len(e.Kind) + len(e.SampleSymbol))
		}
	}

	if res.Impact != nil {
		total += int64(unsafe.Sizeof(*res.Impact))
		total += int64(len(res.Impact.ByDepthCounts)) * 32
		for k := range res.Impact.ByDepthCounts {
			total += int64(len(k))
		}
		total += int64(cap(res.Impact.UntouchedCallers)) * int64(unsafe.Sizeof(UntouchedCallerHit{}))
		for _, uc := range res.Impact.UntouchedCallers {
			total += int64(len(uc.CallerName) + len(uc.CallerQualifiedName) + len(uc.CallerKind) + len(uc.Path) + len(uc.Snippet) + len(uc.TargetSymbol) + len(uc.TargetPath) + len(uc.TargetChangeKind))
		}
		total += int64(cap(res.Impact.UntouchedTestFiles)) * strHdr
		for _, tf := range res.Impact.UntouchedTestFiles {
			total += int64(len(tf))
		}
	}

	if res.TestCoverage != nil {
		total += int64(unsafe.Sizeof(*res.TestCoverage))
		for _, s := range res.TestCoverage.PRTestCallers {
			total += strHdr + int64(len(s))
		}
		for _, s := range res.TestCoverage.ExistingTestCallers {
			total += strHdr + int64(len(s))
		}
		for _, s := range res.TestCoverage.UntestedChangedSymbols {
			total += strHdr + int64(len(s))
		}
		total += int64(cap(res.TestCoverage.UncoveredBranches)) * int64(unsafe.Sizeof(UncoveredBranchHint{}))
		for _, ub := range res.TestCoverage.UncoveredBranches {
			total += int64(len(ub.Path) + len(ub.Symbol) + len(ub.Kind) + len(ub.Snippet))
		}
	}

	if res.CIGates != nil {
		total += int64(unsafe.Sizeof(*res.CIGates))
		for _, w := range res.CIGates.Warnings {
			total += strHdr + int64(len(w))
		}
		total += int64(cap(res.CIGates.Workflows)) * int64(unsafe.Sizeof(store.CIWorkflowSummary{}))
		for _, wf := range res.CIGates.Workflows {
			total += int64(len(wf.WorkflowPath))
			for _, tr := range wf.Triggers {
				total += strHdr + int64(len(tr))
			}
			for _, cmd := range wf.Commands {
				total += strHdr + int64(len(cmd))
			}
		}
	}

	total += int64(cap(res.MissingCoChanges)) * int64(unsafe.Sizeof(store.CoChangeHint{}))
	for _, mc := range res.MissingCoChanges {
		total += int64(len(mc.File) + len(mc.TriggeredBy))
	}

	if res.Evidence != nil {
		ev := res.Evidence
		total += int64(unsafe.Sizeof(*ev)) + int64(len(ev.OrderedDigest)+len(ev.Work.Backend))
		total += int64(cap(ev.Seeds)) * int64(unsafe.Sizeof(ReviewEvidenceSeed{}))
		for _, s := range ev.Seeds {
			total += int64(len(s.Symbol) + len(s.BareName) + len(s.Kind) + len(s.Path) + len(s.ReplacedBy))
		}
		total += int64(cap(ev.Candidates)) * int64(unsafe.Sizeof(ReviewEvidenceCandidate{}))
		for _, c := range ev.Candidates {
			total += int64(len(c.Path) + len(c.CallerName) + len(c.CallerQualifiedName) + len(c.CallerKind) + len(c.CalleeName) + len(c.CalleeQualifiedName) + len(c.Relation) + len(c.SeedSymbol) + len(c.SeedKind) + len(c.SeedPath) + len(c.RouteKind) + len(c.SyntaxStatus))
			total += int64(cap(c.Route)) * int64(unsafe.Sizeof(ReviewEvidenceRouteStep{}))
			for _, r := range c.Route {
				total += int64(len(r.CallerName) + len(r.CallerQualifiedName) + len(r.CallerKind) + len(r.CalleeName) + len(r.CalleeQualifiedName) + len(r.Path))
			}
			if c.CallSpan != nil {
				total += int64(unsafe.Sizeof(*c.CallSpan)) + int64(len(c.CallSpan.Path))
			}
			total += int64(cap(c.Arguments)) * int64(unsafe.Sizeof(ReviewEvidenceArgExpr{}))
			for _, a := range c.Arguments {
				total += int64(len(a.Kind) + len(a.Expr) + len(a.Location.Path))
			}
		}
		total += int64(cap(ev.Frontier)) * int64(unsafe.Sizeof(ReviewEvidenceFrontierEntry{}))
		for _, f := range ev.Frontier {
			total += int64(len(f.Symbol) + len(f.Path) + len(f.Reason) + len(f.FollowUp))
		}
		total += int64(cap(ev.PartialReasons)) * int64(unsafe.Sizeof(ReviewEvidencePartialReason{}))
		for _, pr := range ev.PartialReasons {
			total += int64(len(pr.Code) + len(pr.Message) + len(pr.Path) + len(pr.Symbol) + len(pr.FollowUp))
		}
	}

	total += int64(cap(res.PotentialClones)) * int64(unsafe.Sizeof(SemanticCloneHint{}))
	for _, pc := range res.PotentialClones {
		total += int64(len(pc.AddedSymbol) + len(pc.AddedQualName) + len(pc.AddedPath) + len(pc.MatchPath) + len(pc.MatchSymbol) + len(pc.MatchSnippet))
	}

	total += int64(cap(res.Memories)) * int64(unsafe.Sizeof(ReviewMemorySummary{}))
	for _, m := range res.Memories {
		total += int64(len(m.ID) + len(m.Repo) + len(m.Kind) + len(m.Tier) + len(m.VerificationStatus) + len(m.Title) + len(m.Body) + len(m.StaleCodeReason) + len(m.CheckedCommitSHA))
		for _, lp := range m.LinkedPaths {
			total += strHdr + int64(len(lp))
		}
		for _, cp := range m.ChangedPaths {
			total += strHdr + int64(len(cp))
		}
	}

	total += int64(cap(res.Notes)) * strHdr
	for _, n := range res.Notes {
		total += int64(len(n))
	}

	return total
}

func estimateChangedSymbolDeltasBytes(syms []ChangedSymbolDelta) int64 {
	const strHdr = int64(unsafe.Sizeof(""))
	total := int64(cap(syms)) * int64(unsafe.Sizeof(ChangedSymbolDelta{}))
	for _, cs := range syms {
		total += int64(len(cs.Name) + len(cs.QualifiedName) + len(cs.Kind) + len(cs.Lang) + len(cs.Path) + len(cs.ChangeKind) + len(cs.BaseSig) + len(cs.HeadSig))
		total += int64(cap(cs.AddedCallees)+cap(cs.RemovedCallees)) * strHdr
		for _, c := range cs.AddedCallees {
			total += int64(len(c))
		}
		for _, c := range cs.RemovedCallees {
			total += int64(len(c))
		}
	}
	return total
}

func estimateReviewEvidenceInputBytes(in *reviewEvidenceInput) int64 {
	if in == nil {
		return 0
	}
	total := int64(unsafe.Sizeof(*in))
	total += int64(cap(in.entries)) * int64(unsafe.Sizeof(reviewDiffEntry{}))
	for _, ent := range in.entries {
		total += int64(len(ent.srcMode) + len(ent.dstMode) + len(ent.srcOID) + len(ent.dstOID) + len(ent.status) + len(ent.path) + len(ent.oldPath))
	}
	for p := range in.changedFilesSet {
		total += 24 + int64(len(p))
	}
	for p, hi := range in.hunksByPath {
		total += 32 + int64(len(p))
		if hi != nil {
			total += int64(unsafe.Sizeof(*hi))
			total += int64(cap(hi.headHunks)+cap(hi.baseHunks)+cap(hi.summaryHunks)) * int64(unsafe.Sizeof(DiffHunkRange{}))
			total += int64(cap(hi.pureDeletes)) * int64(unsafe.Sizeof(pureDeleteAnchor{}))
		}
	}
	total += estimateChangedSymbolDeltasBytes(in.allChangedSymbols)
	for p, syms := range in.headSymsByPath {
		total += 32 + int64(len(p)) + int64(cap(syms))*int64(unsafe.Sizeof(reviewSymbol{}))
		for _, s := range syms {
			total += int64(len(s.Name) + len(s.QualifiedName) + len(s.Kind) + len(s.Lang) + len(s.Sig))
		}
	}
	for p, raw := range in.headBlobsByPath {
		total += 32 + int64(len(p)) + int64(cap(raw))
	}
	total += int64(cap(in.partialReasons)) * int64(unsafe.Sizeof(ReviewEvidencePartialReason{}))
	for _, pr := range in.partialReasons {
		total += int64(len(pr.Code) + len(pr.Message) + len(pr.Path) + len(pr.Symbol) + len(pr.FollowUp))
	}
	return total
}

func (e *Engine) openReviewEdgeQueryCtx(ov *commitOverlay) (*edgeQueryCtx, func(), error) {
	if e.store.CodeGraphAdj == nil && e.store.RepoEdges == nil && (ov == nil || ov.isFastPath()) {
		return nil, nil, nil
	}
	var masked map[string]struct{}
	if ov != nil && !ov.isFastPath() {
		masked = ov.MaskedPaths
	}
	eqc := &edgeQueryCtx{
		masked: masked,
		ov:     ov,
	}
	if len(masked) > 0 {
		maskedIDs := make(map[string]struct{}, len(masked))
		for p := range masked {
			maskedIDs[store.EncodeParentID(p)] = struct{}{}
		}
		eqc.maskedIDs = maskedIDs
	}

	var closeFn func()
	if nv, nvErr := e.store.AcquireNativeGraphSnapshot(); nvErr == nil && nv != nil {
		if nv.HasNativeData() {
			eqc.nativeView = nv
			closeFn = func() { _ = nv.Close() }
		} else {
			_ = nv.Close()
		}
	}
	if eqc.nativeView == nil && e.store.RepoEdges != nil {
		eqc.packedV2 = isPackedEdgesV2(e.store.RepoEdges)
		if eqc.packedV2 {
			eqc.docCache = make(map[string]*storedCallerEdgesDoc, 64)
		}
		view, viewErr := e.store.RepoEdges.OpenCollectionReadView()
		if viewErr != nil {
			if closeFn != nil {
				closeFn()
			}
			return nil, nil, viewErr
		}
		eqc.view = view
		prevClose := closeFn
		closeFn = func() {
			view.Close()
			if prevClose != nil {
				prevClose()
			}
		}
	}
	return eqc, closeFn, nil
}

func (e *Engine) computeReviewImpactWithEQC(
	ctx context.Context,
	subdirPrefix string,
	changedSymbols []ChangedSymbolDelta,
	changedFilesSet map[string]struct{},
	depth, maxCallers int,
	includeTests bool,
	symbolsTruncated bool,
	ov *commitOverlay,
	eqc *edgeQueryCtx,
) (*ReviewImpact, []string, error) {
	impact := &ReviewImpact{
		Depth:         depth,
		ByDepthCounts: initDepthCounts(depth),
		Truncated:     symbolsTruncated,
	}
	if len(changedSymbols) == 0 {
		return impact, nil, nil
	}

	var notes []string
	if eqc == nil || (e.store.RepoEdges == nil && eqc.nativeView == nil && (ov == nil || ov.isFastPath())) {
		notes = append(notes, "repo_edges collection unavailable; impact analysis skipped")
		return impact, notes, nil
	}

	type callerKey struct {
		callerQual string
		path       string
		line       int
	}
	bestCaller := make(map[callerKey]UntouchedCallerHit, maxCallers)
	untouchedTests := make(map[string]struct{})
	seenQuerySym := make(map[string]struct{}, len(changedSymbols))
	prodFetchCap := max(maxCallers*2, 100)
	testFetchCap := max(maxReviewUntouchedTests*2, 100)

	for _, sym := range changedSymbols {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !includeTests && isTestSourcePath(sym.Path) {
			continue
		}
		targetSym := sym.QualifiedName
		if targetSym == "" {
			targetSym = sym.Name
		}
		if targetSym == "" {
			continue
		}
		qKey := strings.ToLower(targetSym) + "|" + sym.Path
		if _, dup := seenQuerySym[qKey]; dup {
			continue
		}
		seenQuerySym[qKey] = struct{}{}

		hits, testPaths, truncated, err := e.computeReviewBlastRadius(ctx, targetSym, depth, prodFetchCap, testFetchCap, includeTests, changedFilesSet, eqc)
		if err != nil {
			return nil, nil, err
		}
		if truncated {
			impact.Truncated = true
		}
		if includeTests {
			for _, tp := range testPaths {
				untouchedTests[tp] = struct{}{}
			}
		}

		for _, h := range hits {
			callerQual := h.CallerQualifiedName
			if callerQual == "" {
				callerQual = h.CallerName
			}
			hop := h.Hop
			if hop <= 0 {
				hop = 1
			}
			cand := UntouchedCallerHit{
				CallerName:             h.CallerName,
				CallerQualifiedName:    callerQual,
				CallerKind:             h.CallerKind,
				Path:                   h.Path,
				Line:                   h.Line,
				Snippet:                truncateUTF8RunesWithEllipsis(h.Snippet, maxReviewSnippetRunes),
				Hop:                    hop,
				TargetSymbol:           targetSym,
				TargetPath:             sym.Path,
				TargetSigChanged:       sym.SignatureChanged,
				TargetChangeKind:       sym.ChangeKind,
				IsPublicAPI:            isPublicAPIPathWithPrefix(subdirPrefix, h.Path, isCallerSymbolExported(h)),
				CrossesPackageBoundary: crossesPackageBoundary(h.Path, sym.Path),
			}
			ck := callerKey{callerQual: callerQual, path: h.Path, line: h.Line}
			if prev, exists := bestCaller[ck]; !exists || untouchedCallerBetter(cand, prev) {
				bestCaller[ck] = cand
			}
		}
	}

	callers := make([]UntouchedCallerHit, 0, len(bestCaller))
	for _, c := range bestCaller {
		callers = append(callers, c)
		hk := strconv.Itoa(c.Hop)
		impact.ByDepthCounts[hk]++
	}
	impact.TotalUntouched = len(callers)

	sort.Slice(callers, func(i, j int) bool {
		return untouchedCallerBetter(callers[i], callers[j])
	})
	if len(callers) > maxCallers {
		callers = callers[:maxCallers]
		impact.Truncated = true
	}
	impact.UntouchedCallers = callers

	if includeTests && len(untouchedTests) > 0 {
		testFiles := sortedKeys(untouchedTests)
		if len(testFiles) > maxReviewUntouchedTests {
			testFiles = testFiles[:maxReviewUntouchedTests]
			impact.Truncated = true
		}
		impact.UntouchedTestFiles = testFiles
	}

	return impact, notes, nil
}

// computeReviewBlastRadius traverses 1..maxDepth callers of sym while applying
// the untouched-file filter BEFORE filling result budgets. Callers in
// changedFilesSet are still expanded for hop-two discovery, and untouched
// production callers and untouched test files have independent caps so neither
// can crowd out the other.
func (e *Engine) computeReviewBlastRadius(
	ctx context.Context,
	sym string,
	maxDepth, prodCap, testCap int,
	includeTests bool,
	changedFilesSet map[string]struct{},
	eqc *edgeQueryCtx,
) ([]CodeGraphEdgeHit, []string, bool, error) {
	isQualified := hasSymQual(sym)
	canUsePrecomputed := !isQualified &&
		eqc != nil &&
		eqc.nativeView != nil &&
		eqc.callerPathPrefix == "" &&
		(eqc.ov == nil || eqc.ov.isFastPath()) &&
		len(eqc.masked) == 0 &&
		len(eqc.maskedIDs) == 0 &&
		eqc.nativeView.HasReachIndex()
	if canUsePrecomputed {
		rec, found, err := eqc.nativeView.GetCodeGraphReach(strings.ToLower(strings.TrimSpace(sym)))
		if err != nil {
			return nil, nil, false, err
		}
		// Only use the precomputed reach record when it exists and is complete at the
		// requested depth; if missing or truncated, fall through to exact traversal.
		if found && (!rec.Truncated || (rec.TruncatedDepth > 0 && maxDepth < int(rec.TruncatedDepth))) {
			tiers := [3][]store.NativeReachEntry{rec.D1, rec.D2, rec.D3}
			truncated := false
			prodHits := make([]CodeGraphEdgeHit, 0, min(prodCap, len(rec.D1)+len(rec.D2)))
			testSet := make(map[string]struct{})
			for hop := 1; hop <= maxDepth && hop <= 3; hop++ {
				for _, entry := range tiers[hop-1] {
					if !includeTests && entry.IsTest {
						continue
					}
					if _, touched := changedFilesSet[entry.Path]; touched {
						continue
					}
					if entry.IsTest || isTestSourcePath(entry.Path) {
						if includeTests {
							if _, seen := testSet[entry.Path]; !seen {
								if len(testSet) < testCap {
									testSet[entry.Path] = struct{}{}
								} else {
									truncated = true
								}
							}
						}
						continue
					}
					if len(prodHits) < prodCap {
						prodHits = append(prodHits, CodeGraphEdgeHit{
							CallerName:          entry.CallerName,
							CallerQualifiedName: entry.CallerQualifiedName,
							CallerKind:          entry.CallerKind,
							CallerStartLine:     entry.CallerStartLine,
							CallerEndLine:       entry.CallerEndLine,
							CalleeName:          entry.CalleeName,
							CalleeQualifiedName: entry.CalleeQualifiedName,
							Kind:                "calls",
							Lang:                entry.Lang,
							Path:                entry.Path,
							Line:                entry.Line,
							Snippet:             entry.Snippet,
							IsTest:              entry.IsTest,
							Hop:                 hop,
						})
					} else {
						truncated = true
					}
				}
			}
			return prodHits, sortedKeys(testSet), truncated, nil
		}
	}

	seedLower := strings.ToLower(sym)
	seedBareLower := strings.ToLower(bareSymbolName(sym))
	visitedSym := map[string]struct{}{
		seedLower:     {},
		seedBareLower: {},
	}
	frontier := []string{sym}
	var prodHits []CodeGraphEdgeHit
	testSet := make(map[string]struct{})
	impactedSyms := make(map[callerSymKey]struct{})
	truncated := false

	for hop := 1; hop <= maxDepth && len(frontier) > 0; hop++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		var nextFrontier []string
		for _, cur := range frontier {
			callers, err := e.lookupCallers(ctx, cur, includeTests, 0, eqc)
			if err != nil {
				return nil, nil, false, err
			}
			for _, c := range callers {
				if eqc != nil && eqc.callerPathPrefix != "" && !strings.HasPrefix(c.Path, eqc.callerPathPrefix) {
					continue
				}
				callerQual := c.CallerQualifiedName
				if callerQual == "" {
					callerQual = c.CallerName
				}
				if strings.EqualFold(callerQual, seedLower) || (!isQualified && strings.EqualFold(c.CallerName, seedBareLower)) {
					continue
				}
				symKey := callerSymKey{qual: callerQual, path: c.Path}
				if _, seen := impactedSyms[symKey]; seen {
					continue
				}
				impactedSyms[symKey] = struct{}{}
				c.Hop = hop

				isTest := c.IsTest || isTestSourcePath(c.Path)
				if _, touched := changedFilesSet[c.Path]; !touched {
					if isTest {
						if includeTests {
							if _, seen := testSet[c.Path]; !seen {
								if len(testSet) < testCap {
									testSet[c.Path] = struct{}{}
								} else {
									truncated = true
								}
							}
						}
					} else {
						if len(prodHits) < prodCap {
							prodHits = append(prodHits, c)
						} else {
							truncated = true
						}
					}
				}

				if hop < maxDepth {
					nextKey := strings.ToLower(callerQual)
					if _, seen := visitedSym[nextKey]; !seen && c.CallerKind != "file" && !isTest {
						visitedSym[nextKey] = struct{}{}
						if len(nextFrontier) < maxBlastRadiusFrontier {
							nextFrontier = append(nextFrontier, callerQual)
						} else {
							truncated = true
						}
					}
				}
			}
		}
		frontier = nextFrontier
	}

	return prodHits, sortedKeys(testSet), truncated, nil
}

// resolveReviewOverlay resolves the review head commit and builds/reuses the
// head overlay using strictly scrubbed Git commands so inherited GIT_DIR or
// GIT_WORK_TREE variables cannot redirect head resolution to another checkout.
func (e *Engine) resolveReviewOverlay(ctx context.Context, cfg config.Config, repoDir, ref string) (*commitOverlay, error) {
	ref, err := validateCommitRefArg(ref)
	if err != nil {
		return nil, err
	}
	if ref == "" {
		return nil, nil
	}
	rec, ok, err := e.store.GetSyncState("repo")
	if err != nil {
		return nil, fmt.Errorf("read repo sync state: %w", err)
	}
	baseSHA := strings.TrimSpace(rec.HeadSHA)
	if !ok || baseSHA == "" {
		return nil, errors.New("commit-pinned ref failed closed: repository has no indexed git head_sha (run sync first)")
	}
	if err := validateOverlayBaseClean(rec, baseSHA); err != nil {
		return nil, err
	}
	targetSHA, err := gitResolveCommitSHAScrubbed(ctx, repoDir, ref)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: %w", err)
	}
	if targetSHA == baseSHA {
		ov := &commitOverlay{
			BaseSHA:      baseSHA,
			BaseSyncedAt: rec.SyncedAt,
			TargetSHA:    targetSHA,
		}
		return ov.hideOldText(rec.OldTextDocs), nil
	}
	if _, err := gitResolveCommitSHAScrubbed(ctx, repoDir, baseSHA); err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: indexed base commit %s is unavailable in git (%w); run sync first", baseSHA, err)
	}

	fullKey := overlayKey{
		repoDir:     repoDir,
		baseSHA:     baseSHA,
		targetSHA:   targetSHA,
		chunkConfig: cfg.ChunkConfigFingerprint(),
	}
	reviewKey := overlayKey{
		repoDir:     repoDir,
		baseSHA:     baseSHA,
		targetSHA:   targetSHA,
		chunkConfig: cfg.ChunkConfigFingerprint() + "|review",
	}
	if e.overlays != nil {
		e.overlays.pruneStaleBase(repoDir, baseSHA, rec.SyncedAt)
		if cached, found := e.overlays.get(fullKey); found {
			cp := *cached
			cp.BaseSyncedAt = rec.SyncedAt
			return cp.hideOldText(rec.OldTextDocs), nil
		}
		if cached, found := e.overlays.get(reviewKey); found {
			cp := *cached
			cp.BaseSyncedAt = rec.SyncedAt
			return cp.hideOldText(rec.OldTextDocs), nil
		}
	}

	ov, err := e.buildReviewOverlayScrubbed(ctx, cfg, repoDir, baseSHA, targetSHA, rec.SyncedAt)
	if err != nil {
		return nil, err
	}
	if e.overlays != nil {
		e.overlays.put(reviewKey, ov)
	}
	return ov.hideOldText(rec.OldTextDocs), nil
}

func (e *Engine) buildReviewOverlayScrubbed(ctx context.Context, cfg config.Config, repoDir, baseSHA, targetSHA string, baseSyncedAt time.Time) (*commitOverlay, error) {
	subdirPrefix, err := gitRepoSubdirPrefixScrubbed(ctx, repoDir)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: git rev-parse --show-prefix: %w", err)
	}
	diffArgs := []string{"-c", "core.quotepath=false", "diff-tree", "-r", "--no-commit-id", "--raw", "-z", "-M", baseSHA, targetSHA}
	if subdirPrefix != "" {
		diffArgs = append(diffArgs, "--", ".")
	}
	diffOut, err := gitRunStdoutScrubbed(ctx, repoDir, nil, diffArgs...)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: git diff-tree %s..%s: %w", baseSHA, targetSHA, err)
	}
	entries, err := parseReviewDiffTreeRawZ(diffOut, subdirPrefix)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: parse git diff-tree: %w", err)
	}

	masked := make(map[string]struct{}, len(entries)*2)
	type candidateBlob struct {
		path string
		oid  string
		ext  string
		lang string
	}
	var candidates []candidateBlob

	ov := &commitOverlay{
		BaseSHA:      baseSHA,
		BaseSyncedAt: baseSyncedAt,
		TargetSHA:    targetSHA,
		MaskedPaths:  masked,
		Files:        make(map[string]*overlayFile, len(entries)*2),
	}

	for _, ent := range entries {
		switch ent.status {
		case "D":
			masked[ent.path] = struct{}{}
			ov.Files[ent.path] = &overlayFile{
				Path:       ent.path,
				Status:     "deleted",
				SkipReason: "not_found",
				Detail:     fmt.Sprintf("file does not exist at commit %s", targetSHA[:min(12, len(targetSHA))]),
			}
			continue
		case "R":
			if ent.oldPath != "" {
				masked[ent.oldPath] = struct{}{}
				ov.Files[ent.oldPath] = &overlayFile{
					Path:       ent.oldPath,
					Status:     "deleted",
					SkipReason: "not_found",
					Detail:     fmt.Sprintf("file was renamed to %s at commit %s", ent.path, targetSHA[:min(12, len(targetSHA))]),
				}
			}
			masked[ent.path] = struct{}{}
		default:
			masked[ent.path] = struct{}{}
		}
		if !isRegularGitMode(ent.dstMode) {
			topDir, subDir := overlayTopAndSubDir(ent.path)
			ov.Files[ent.path] = &overlayFile{
				Path:       ent.path,
				Status:     "excluded",
				SkipReason: "non_regular_file",
				Detail:     fmt.Sprintf("git mode %s is not a regular file", ent.dstMode),
				TopDir:     topDir,
				SubDir:     subDir,
			}
			continue
		}
		ext, lang, include, reason := cfg.ClassifyRepoFile(ent.path)
		if !include {
			topDir, subDir := overlayTopAndSubDir(ent.path)
			ov.Files[ent.path] = &overlayFile{
				Path:       ent.path,
				Status:     "excluded",
				SkipReason: "excluded_extension",
				Detail:     reason,
				Ext:        ext,
				Lang:       lang,
				TopDir:     topDir,
				SubDir:     subDir,
			}
			continue
		}
		candidates = append(candidates, candidateBlob{
			path: ent.path,
			oid:  ent.dstOID,
			ext:  ext,
			lang: lang,
		})
	}

	if len(masked) > defaultMaxOverlayFiles {
		return nil, fmt.Errorf("commit-pinned ref %q differs from indexed base %s by %d files (exceeds overlay limit %d); run sync first",
			targetSHA, baseSHA[:min(10, len(baseSHA))], len(masked), defaultMaxOverlayFiles)
	}
	if len(candidates) == 0 {
		return ov, nil
	}

	oids := make([]string, len(candidates))
	for i, c := range candidates {
		oids[i] = c.oid
	}
	sizes, err := gitBatchCheckBlobSizesScrubbed(ctx, repoDir, oids)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: check blob sizes at %s: %w", targetSHA, err)
	}

	var toRead []candidateBlob
	var totalBytes int64
	for _, c := range candidates {
		sz, ok := sizes[c.oid]
		if !ok {
			return nil, fmt.Errorf("commit-pinned ref failed closed: expected blob %s for %q is missing at %s", c.oid, c.path, targetSHA)
		}
		topDir, subDir := overlayTopAndSubDir(c.path)
		if sz == 0 {
			ov.Files[c.path] = &overlayFile{
				Path:       c.path,
				Status:     "excluded",
				SkipReason: "empty_or_binary",
				Detail:     "file is empty",
				Ext:        c.ext,
				Lang:       c.lang,
				TopDir:     topDir,
				SubDir:     subDir,
			}
			continue
		}
		if cfg.MaxFileBytes > 0 && sz > cfg.MaxFileBytes {
			ov.Files[c.path] = &overlayFile{
				Path:       c.path,
				Status:     "excluded",
				SkipReason: "too_large",
				Detail:     fmt.Sprintf("file size %d exceeds max_file_bytes %d", sz, cfg.MaxFileBytes),
				Ext:        c.ext,
				Lang:       c.lang,
				TopDir:     topDir,
				SubDir:     subDir,
			}
			continue
		}
		totalBytes += sz
		if totalBytes > defaultMaxOverlayTotalBytes {
			return nil, fmt.Errorf("commit-pinned ref %q eligible overlay delta exceeds %d MiB budget; run sync first",
				targetSHA[:min(12, len(targetSHA))], defaultMaxOverlayTotalBytes>>20)
		}
		toRead = append(toRead, c)
	}
	if len(toRead) == 0 {
		return ov, nil
	}

	readOIDs := make([]string, len(toRead))
	for i, c := range toRead {
		readOIDs[i] = c.oid
	}
	blobsByOID, err := gitBatchReadBlobsByOIDScrubbed(ctx, repoDir, readOIDs)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: read blobs at %s: %w", targetSHA, err)
	}

	spec := e.store.TextAnalyzerFor(e.store.RepoChunks)
	for _, c := range toRead {
		blob, exists := blobsByOID[c.oid]
		if !exists {
			return nil, fmt.Errorf("commit-pinned ref failed closed: expected blob %s for %q could not be read at %s", c.oid, c.path, targetSHA)
		}
		ov.Files[c.path] = buildOverlayFileReviewOnly(cfg, spec, c.path, blob)
	}
	return ov, nil
}

func untouchedCallerBetter(a, b UntouchedCallerHit) bool {
	if a.Hop != b.Hop {
		return a.Hop < b.Hop
	}
	if a.TargetSigChanged != b.TargetSigChanged {
		return a.TargetSigChanged
	}
	aRemoved := a.TargetChangeKind == "removed"
	bRemoved := b.TargetChangeKind == "removed"
	if aRemoved != bRemoved {
		return aRemoved
	}
	if a.Path != b.Path {
		return a.Path < b.Path
	}
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	if a.CallerQualifiedName != b.CallerQualifiedName {
		return a.CallerQualifiedName < b.CallerQualifiedName
	}
	return a.TargetSymbol < b.TargetSymbol
}

func initDepthCounts(depth int) map[string]int {
	m := make(map[string]int, depth)
	for h := 1; h <= depth; h++ {
		m[strconv.Itoa(h)] = 0
	}
	return m
}

func truncateUTF8RunesWithEllipsis(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return truncateUTF8Runes(s, maxRunes) + "…"
}

func shortReviewSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func isValidBlobOID(oid string) bool {
	if len(oid) < 7 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		if oid[i] != '0' {
			return true
		}
	}
	return false
}

func isLikelyBinaryBlob(raw []byte) bool {
	if len(raw) == 0 {
		return true
	}
	return bytes.IndexByte(raw[:min(len(raw), 8192)], 0) >= 0
}

// --- Scrubbed git plumbing helpers ---

func scrubbedGitEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		key := strings.ToUpper(kv[:eq])
		if strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			continue
		}
		if strings.HasPrefix(key, "GIT_TRACE") {
			continue
		}
		switch key {
		case "GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_COMMON_DIR",
			"GIT_SUPER_PREFIX",
			"GIT_PREFIX",
			"GIT_NAMESPACE",
			"GIT_SHALLOW_FILE",
			"GIT_GRAFT_FILE",
			"GIT_REPLACE_REF_BASE",
			"GIT_NO_REPLACE_OBJECTS",
			"GIT_CONFIG",
			"GIT_CONFIG_PARAMETERS",
			"GIT_CONFIG_COUNT",
			"GIT_TERMINAL_PROMPT":
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "GIT_TERMINAL_PROMPT=0")
	return out
}

func scrubbedGitEnvWithOverrides(extraEnv ...string) []string {
	env := scrubbedGitEnv()
	if len(extraEnv) == 0 {
		return env
	}
	return append(env, extraEnv...)
}

type limitedReviewStdout struct {
	buf      bytes.Buffer
	limit    int64
	exceeded bool
	cancel   context.CancelFunc
}

func (l *limitedReviewStdout) Write(p []byte) (int, error) {
	if l.exceeded {
		return len(p), nil
	}
	if int64(l.buf.Len())+int64(len(p)) > l.limit {
		if rem := int(l.limit) - l.buf.Len(); rem > 0 {
			_, _ = l.buf.Write(p[:rem])
		}
		l.exceeded = true
		if l.cancel != nil {
			l.cancel()
		}
		return len(p), nil
	}
	return l.buf.Write(p)
}

func gitRunStdoutScrubbedLimit(ctx context.Context, repoDir string, stdin io.Reader, maxBytes int64, args ...string) ([]byte, error) {
	return gitRunStdoutScrubbedLimitWithEnv(ctx, repoDir, stdin, maxBytes, nil, args...)
}

func gitRunStdoutScrubbedLimitWithEnv(ctx context.Context, repoDir string, stdin io.Reader, maxBytes int64, extraEnv []string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", append([]string{"--no-replace-objects", "-C", repoDir}, args...)...)
	cmd.Env = scrubbedGitEnvWithOverrides(extraEnv...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	stdout := &limitedReviewStdout{limit: maxBytes, cancel: cancel}
	var stderr bytes.Buffer
	cmd.Stdout = stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if stdout.exceeded {
		if maxBytes < 1<<20 {
			return nil, fmt.Errorf("git stdout exceeds %d bytes safety limit", maxBytes)
		}
		return nil, fmt.Errorf("unified patch exceeds %d MiB safety limit", maxBytes>>20)
	}
	if err != nil {
		if runCtx.Err() != nil && !stdout.exceeded {
			return nil, fmt.Errorf("%w: %w", runCtx.Err(), err)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return stdout.buf.Bytes(), nil
}

func gitRunStdoutScrubbed(ctx context.Context, repoDir string, stdin io.Reader, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", append([]string{"--no-replace-objects", "-C", repoDir}, args...)...)
	cmd.Env = scrubbedGitEnv()
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

func gitResolveCommitSHAScrubbed(ctx context.Context, repoDir, ref string) (string, error) {
	out, err := gitRunStdoutScrubbed(ctx, repoDir, nil, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve git ref %q: %w", ref, err)
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "", fmt.Errorf("resolve git ref %q: empty commit SHA", ref)
	}
	return sha, nil
}

func isGitMergeBaseNoCommonAncestorErr(err error) bool {
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		return false
	}
	// git merge-base exits 1 with empty stderr solely when no common ancestor exists.
	return err.Error() == exitErr.Error()
}

func isValidCommitSHAHex(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

const (
	maxReviewShallowFileBytes    = 16 << 20
	maxReviewShallowSyncAttempts = 4
)

// testBeforeMergeBaseHook and testAfterMergeBaseHook are optional test-only hooks
// invoked immediately before and after git merge-base --all inside
// gitResolveUniqueMergeBaseScrubbed to exercise concurrent or transient A-B-A
// shallow/graft boundary mutations.
var (
	testBeforeMergeBaseHook atomic.Pointer[func()]
	testAfterMergeBaseHook  atomic.Pointer[func()]
)

type shallowFileSnapshot struct {
	exists     bool
	unstable   bool
	size       int64
	modTime    time.Time
	fi         os.FileInfo
	raw        []byte
	invalidSHA bool
	shallowSet map[string]struct{}
}

func (s shallowFileSnapshot) sameStable(other shallowFileSnapshot) bool {
	if s.unstable || other.unstable || s.exists != other.exists {
		return false
	}
	if !s.exists {
		return true
	}
	if s.size != other.size || !s.modTime.Equal(other.modTime) {
		return false
	}
	if s.fi == nil || other.fi == nil || !os.SameFile(s.fi, other.fi) {
		return false
	}
	return bytes.Equal(s.raw, other.raw)
}

func readMetadataFileSnapshot(filePath string, parseHexSHAs bool) (shallowFileSnapshot, error) {
	fiBefore, err := os.Lstat(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return shallowFileSnapshot{exists: false}, nil
		}
		return shallowFileSnapshot{}, err
	}
	if !fiBefore.Mode().IsRegular() {
		return shallowFileSnapshot{}, fmt.Errorf("git metadata path %q is not a regular file", filePath)
	}
	if fiBefore.Size() > maxReviewShallowFileBytes {
		return shallowFileSnapshot{}, fmt.Errorf("git metadata file %q exceeds %d MiB safety limit", filePath, maxReviewShallowFileBytes>>20)
	}

	f, err := os.Open(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return shallowFileSnapshot{exists: false, unstable: true}, nil
		}
		return shallowFileSnapshot{}, err
	}
	defer func() { _ = f.Close() }()

	fiOpen, err := f.Stat()
	if err != nil {
		return shallowFileSnapshot{}, err
	}
	if !fiOpen.Mode().IsRegular() || !os.SameFile(fiBefore, fiOpen) {
		return shallowFileSnapshot{exists: true, unstable: true}, nil
	}
	if fiOpen.Size() > maxReviewShallowFileBytes {
		return shallowFileSnapshot{}, fmt.Errorf("git metadata file %q exceeds %d MiB safety limit", filePath, maxReviewShallowFileBytes>>20)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxReviewShallowFileBytes+1))
	if err != nil {
		return shallowFileSnapshot{}, err
	}
	if int64(len(raw)) > maxReviewShallowFileBytes {
		return shallowFileSnapshot{}, fmt.Errorf("git metadata file %q exceeds %d MiB safety limit", filePath, maxReviewShallowFileBytes>>20)
	}

	fiAfter, err := os.Lstat(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return shallowFileSnapshot{exists: true, unstable: true}, nil
		}
		return shallowFileSnapshot{}, err
	}
	if !os.SameFile(fiOpen, fiAfter) || fiOpen.Size() != fiAfter.Size() || !fiOpen.ModTime().Equal(fiAfter.ModTime()) || int64(len(raw)) != fiOpen.Size() {
		return shallowFileSnapshot{exists: true, unstable: true}, nil
	}

	snap := shallowFileSnapshot{
		exists:  true,
		size:    fiOpen.Size(),
		modTime: fiOpen.ModTime(),
		fi:      fiOpen,
		raw:     raw,
	}
	if parseHexSHAs {
		shallowSet := make(map[string]struct{})
		trimmedRaw := strings.TrimSuffix(string(raw), "\n")
		trimmedRaw = strings.TrimSuffix(trimmedRaw, "\r")
		if len(raw) > 0 {
			for _, line := range strings.Split(trimmedRaw, "\n") {
				sha := strings.TrimSuffix(line, "\r")
				if !isValidCommitSHAHex(sha) {
					snap.invalidSHA = true
					break
				}
				shallowSet[strings.ToLower(sha)] = struct{}{}
			}
			if len(shallowSet) == 0 {
				snap.invalidSHA = true
			}
		}
		snap.shallowSet = shallowSet
	}
	return snap, nil
}

type gitHistoryBoundarySnapshot struct {
	shallow shallowFileSnapshot
	grafts  shallowFileSnapshot
}

func readGitHistoryBoundarySnapshot(shallowPath, graftsPath string) (gitHistoryBoundarySnapshot, error) {
	sh, err := readMetadataFileSnapshot(shallowPath, true)
	if err != nil {
		return gitHistoryBoundarySnapshot{}, err
	}
	gr, err := readMetadataFileSnapshot(graftsPath, false)
	if err != nil {
		return gitHistoryBoundarySnapshot{}, err
	}
	return gitHistoryBoundarySnapshot{shallow: sh, grafts: gr}, nil
}

func (s gitHistoryBoundarySnapshot) unstable() bool {
	return s.shallow.unstable || s.grafts.unstable
}

func (s gitHistoryBoundarySnapshot) sameStable(other gitHistoryBoundarySnapshot) bool {
	return s.shallow.sameStable(other.shallow) && s.grafts.sameStable(other.grafts)
}

func hasActiveCommitGrafts(graftsSnap shallowFileSnapshot) bool {
	if !graftsSnap.exists {
		return false
	}
	if bytes.IndexByte(graftsSnap.raw, 0) >= 0 {
		return true
	}
	for _, line := range strings.Split(string(graftsSnap.raw), "\n") {
		trimmedRight := strings.TrimRight(line, " \t\r")
		if strings.TrimSpace(trimmedRight) == "" {
			continue
		}
		if strings.HasPrefix(trimmedRight, "#") {
			continue
		}
		return true
	}
	return false
}

func resolveGitHistoryBoundaryPathsScrubbed(ctx context.Context, repoDir string) (shallowPath, graftsPath string, err error) {
	resolveAbs := func(p string) string {
		if !filepath.IsAbs(p) {
			return filepath.Join(repoDir, p)
		}
		return p
	}
	out, err := gitRunStdoutScrubbed(ctx, repoDir, nil, "rev-parse", "--git-path", "shallow", "--git-path", "info/grafts")
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		return "", "", fmt.Errorf("review_context failed closed: resolve git metadata paths: %w", err)
	}
	trimmed := strings.TrimSuffix(string(out), "\n")
	if parts := strings.Split(trimmed, "\n"); len(parts) == 2 {
		p0 := strings.TrimSuffix(parts[0], "\r")
		p1 := strings.TrimSuffix(parts[1], "\r")
		if p0 != "" && p1 != "" {
			return resolveAbs(p0), resolveAbs(p1), nil
		}
	}
	sOut, err := gitRunStdoutScrubbed(ctx, repoDir, nil, "rev-parse", "--git-path", "shallow")
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		return "", "", fmt.Errorf("review_context failed closed: resolve git shallow file: %w", err)
	}
	gOut, err := gitRunStdoutScrubbed(ctx, repoDir, nil, "rev-parse", "--git-path", "info/grafts")
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		return "", "", fmt.Errorf("review_context failed closed: resolve git grafts file: %w", err)
	}
	sPath := strings.TrimRight(string(sOut), "\r\n")
	gPath := strings.TrimRight(string(gOut), "\r\n")
	if sPath == "" || gPath == "" {
		return "", "", errors.New("review_context failed closed: empty git metadata path")
	}
	return resolveAbs(sPath), resolveAbs(gPath), nil
}

func preparePinnedGitBoundaryEnv(snap gitHistoryBoundarySnapshot) (extraEnv []string, cleanup func(), isShallow bool, err error) {
	pinDir, err := os.MkdirTemp("", "treedb-git-boundary-*")
	if err != nil {
		return nil, nil, false, fmt.Errorf("create pinned git boundary dir: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(pinDir) }

	isShallow = snap.shallow.exists && len(snap.shallow.shallowSet) > 0
	pinnedShallowPath := filepath.Join(pinDir, "no.shallow")
	if isShallow {
		pinnedShallowPath = filepath.Join(pinDir, "pinned.shallow")
		if err := os.WriteFile(pinnedShallowPath, snap.shallow.raw, 0o600); err != nil {
			cleanup()
			return nil, nil, false, fmt.Errorf("write pinned shallow boundary: %w", err)
		}
	}
	pinnedGraftsPath := filepath.Join(pinDir, "no.grafts")
	extraEnv = []string{
		"GIT_SHALLOW_FILE=" + pinnedShallowPath,
		"GIT_GRAFT_FILE=" + pinnedGraftsPath,
		"GIT_NO_REPLACE_OBJECTS=1",
	}
	return extraEnv, cleanup, isShallow, nil
}

// ErrShallowHistoryUncertain is returned (wrapped) by ResolveUniqueMergeBase
// when a repository's shallow boundary prevents proving a unique merge base.
// Daemon-managed shallow mirrors may react by deepening within a bounded budget
// and retrying verification, while user-managed checkouts remain fail-closed.
var ErrShallowHistoryUncertain = errors.New("shallow history makes merge base uncertain")

// ErrConclusiveMergeBase is wrapped by ResolveUniqueMergeBase when complete
// (non-shallow) history conclusively fails unique merge-base verification
// (active commit grafts, zero common ancestors, or multiple merge bases).
// Callers must treat it as terminal rather than scheduling infrastructure retries.
var ErrConclusiveMergeBase = errors.New("conclusive merge-base failure")

// ResolveUniqueMergeBase resolves the unique merge base between baseSHA and
// headSHA while failing closed on active commit grafts, reachable shallow
// boundaries, ambiguous criss-cross merge bases, or concurrent metadata churn.
func ResolveUniqueMergeBase(ctx context.Context, repoDir, baseSHA, headSHA string) (string, error) {
	return gitResolveUniqueMergeBaseScrubbed(ctx, repoDir, baseSHA, headSHA)
}

// gitResolveUniqueMergeBaseScrubbed resolves a unique merge base between indexedSHA
// and headSHA while pinning both merge-base selection and the
// (mergeBase..indexedSHA) U (mergeBase..headSHA) boundary walk to the exact
// immutable shallow/graft boundary captured in snapBefore (via private
// GIT_SHALLOW_FILE / GIT_GRAFT_FILE overrides and core.commitGraph=false) and
// verifying live metadata stability across the attempt. If active commit grafts
// exist in info/grafts, implicit merge-base derivation fails closed. If a
// concurrent fetch deepens or unshallows the repository mid-check, it retries up to
// maxReviewShallowSyncAttempts times and fails closed if state remains unstable or
// exposes != 1 merge bases.
func gitResolveUniqueMergeBaseScrubbed(ctx context.Context, repoDir, indexedSHA, headSHA string) (string, error) {
	shallowPath, graftsPath, err := resolveGitHistoryBoundaryPathsScrubbed(ctx, repoDir)
	if err != nil {
		return "", err
	}

	runAttempt := func() (mergeBase string, retry bool, err error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return "", false, err
			}
		}
		snapBefore, err := readGitHistoryBoundarySnapshot(shallowPath, graftsPath)
		if err != nil {
			return "", false, fmt.Errorf("review_context failed closed: inspect git shallow/graft state: %w", err)
		}
		if snapBefore.unstable() {
			return "", true, nil
		}
		if hasActiveCommitGrafts(snapBefore.grafts) {
			snapConfirm, cErr := readGitHistoryBoundarySnapshot(shallowPath, graftsPath)
			if cErr != nil {
				return "", false, fmt.Errorf("review_context failed closed: inspect git shallow/graft state: %w", cErr)
			}
			if !snapBefore.sameStable(snapConfirm) {
				return "", true, nil
			}
			return "", false, fmt.Errorf(
				"review_context failed closed (%w): commit grafts in info/grafts make implicit merge base between %s and %s uncertain; remove grafts or supply explicit base_ref",
				ErrConclusiveMergeBase, shortReviewSHA(indexedSHA), shortReviewSHA(headSHA),
			)
		}
		if snapBefore.shallow.invalidSHA {
			snapConfirm, cErr := readGitHistoryBoundarySnapshot(shallowPath, graftsPath)
			if cErr != nil {
				return "", false, fmt.Errorf("review_context failed closed: inspect git shallow/graft state: %w", cErr)
			}
			if !snapBefore.sameStable(snapConfirm) {
				return "", true, nil
			}
			return "", false, fmt.Errorf(
				"review_context failed closed: shallow history makes merge base between %s and %s uncertain; deepen checkout or supply explicit base_ref",
				shortReviewSHA(indexedSHA), shortReviewSHA(headSHA),
			)
		}

		pinnedEnv, cleanupPin, isShallow, err := preparePinnedGitBoundaryEnv(snapBefore)
		if err != nil {
			return "", false, fmt.Errorf("review_context failed closed: %w", err)
		}
		defer cleanupPin()

		if hookPtr := testBeforeMergeBaseHook.Load(); hookPtr != nil && *hookPtr != nil {
			(*hookPtr)()
		}
		out, mbErr := gitRunStdoutScrubbedLimitWithEnv(
			ctx,
			repoDir,
			nil,
			4096,
			pinnedEnv,
			"-c", "core.commitGraph=false",
			"merge-base", "--all", indexedSHA, headSHA,
		)
		if mbErr != nil && ctx != nil && ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		if hookPtr := testAfterMergeBaseHook.Load(); hookPtr != nil && *hookPtr != nil {
			(*hookPtr)()
		}

		snapMid, err := readGitHistoryBoundarySnapshot(shallowPath, graftsPath)
		if err != nil {
			return "", false, fmt.Errorf("review_context failed closed: inspect git shallow/graft state: %w", err)
		}
		if !snapBefore.sameStable(snapMid) {
			return "", true, nil
		}

		if mbErr != nil {
			if isGitMergeBaseNoCommonAncestorErr(mbErr) {
				if isShallow {
					return "", false, fmt.Errorf(
						"review_context failed closed: review requires one merge base between %s and %s (%w; deepen checkout or supply explicit base_ref)",
						shortReviewSHA(indexedSHA), shortReviewSHA(headSHA), ErrShallowHistoryUncertain,
					)
				}
				return "", false, fmt.Errorf(
					"review_context failed closed (%w): review requires one merge base between %s and %s",
					ErrConclusiveMergeBase, shortReviewSHA(indexedSHA), shortReviewSHA(headSHA),
				)
			}
			return "", false, fmt.Errorf(
				"review_context failed closed: merge-base between %s and %s failed: %w",
				shortReviewSHA(indexedSHA), shortReviewSHA(headSHA), mbErr,
			)
		}

		var bases []string
		allValid := true
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if sha := strings.TrimSpace(line); sha != "" {
				if !isValidCommitSHAHex(sha) {
					allValid = false
				}
				bases = append(bases, sha)
			}
		}
		if len(bases) > 1 && allValid && isShallow {
			return "", false, fmt.Errorf(
				"review_context failed closed: review requires one merge base between %s and %s (%w; deepen checkout or supply explicit base_ref)",
				shortReviewSHA(indexedSHA), shortReviewSHA(headSHA), ErrShallowHistoryUncertain,
			)
		}
		if len(bases) != 1 || !allValid {
			return "", false, fmt.Errorf(
				"review_context failed closed (%w): review requires one merge base between %s and %s",
				ErrConclusiveMergeBase, shortReviewSHA(indexedSHA), shortReviewSHA(headSHA),
			)
		}
		mergeBase = strings.ToLower(bases[0])
		if !isShallow || strings.EqualFold(mergeBase, indexedSHA) || strings.EqualFold(mergeBase, headSHA) {
			return mergeBase, false, nil
		}

		hitBoundary, rlErr := gitRevListIntersectsShallowScrubbed(
			ctx,
			repoDir,
			mergeBase,
			indexedSHA,
			headSHA,
			snapBefore.shallow.shallowSet,
			pinnedEnv,
		)
		if rlErr != nil && ctx != nil && ctx.Err() != nil {
			return "", false, ctx.Err()
		}

		snapAfter, err := readGitHistoryBoundarySnapshot(shallowPath, graftsPath)
		if err != nil {
			return "", false, fmt.Errorf("review_context failed closed: inspect git shallow/graft state: %w", err)
		}
		if !snapBefore.sameStable(snapAfter) {
			return "", true, nil
		}
		if rlErr != nil {
			return "", false, fmt.Errorf(
				"review_context failed closed: shallow history makes merge base between %s and %s uncertain (%w); deepen checkout or supply explicit base_ref",
				shortReviewSHA(indexedSHA), shortReviewSHA(headSHA), rlErr,
			)
		}
		if hitBoundary {
			return "", false, fmt.Errorf(
				"review_context failed closed: %w between %s and %s; deepen checkout or supply explicit base_ref",
				ErrShallowHistoryUncertain, shortReviewSHA(indexedSHA), shortReviewSHA(headSHA),
			)
		}
		return mergeBase, false, nil
	}

	for attempt := 0; attempt < maxReviewShallowSyncAttempts; attempt++ {
		mergeBase, retry, err := runAttempt()
		if retry {
			continue
		}
		return mergeBase, err
	}

	return "", fmt.Errorf(
		"review_context failed closed: shallow history changed concurrently while resolving merge base between %s and %s; retry or supply explicit base_ref",
		shortReviewSHA(indexedSHA), shortReviewSHA(headSHA),
	)
}

func scanRevListForShallowBoundary(r io.Reader, shallowSet map[string]struct{}) (hitBoundary bool, seen int, err error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 256), 1024)
	var lowerBuf [64]byte
	for scanner.Scan() {
		rawLine := bytes.TrimSuffix(scanner.Bytes(), []byte{'\r'})
		n := len(rawLine)
		if n != 40 && n != 64 {
			return false, seen, fmt.Errorf("malformed rev-list commit SHA %q", truncateUTF8RunesWithEllipsis(string(rawLine), 40))
		}
		for i := 0; i < n; i++ {
			c := rawLine[i]
			switch {
			case (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f'):
				lowerBuf[i] = c
			case c >= 'A' && c <= 'F':
				lowerBuf[i] = c + ('a' - 'A')
			default:
				return false, seen, fmt.Errorf("malformed rev-list commit SHA %q", truncateUTF8RunesWithEllipsis(string(rawLine), 40))
			}
		}
		seen++
		if _, grafted := shallowSet[string(lowerBuf[:n])]; grafted {
			return true, seen, nil
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return false, seen, scanErr
	}
	return false, seen, nil
}

func gitRevListIntersectsShallowScrubbed(
	ctx context.Context,
	repoDir, mergeBase, indexedSHA, headSHA string,
	shallowSet map[string]struct{},
	extraEnv []string,
) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		runCtx,
		"git",
		"--no-replace-objects",
		"-c", "core.commitGraph=false",
		"-C", repoDir,
		"rev-list",
		mergeBase+".."+indexedSHA,
		mergeBase+".."+headSHA,
		"--",
	)
	cmd.Env = scrubbedGitEnvWithOverrides(extraEnv...)
	stderr := &limitedReviewStdout{limit: 4096}
	cmd.Stderr = stderr
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}

	hitBoundary, seen, scanErr := scanRevListForShallowBoundary(stdoutPipe, shallowSet)
	if hitBoundary || scanErr != nil {
		runErr := runCtx.Err()
		cancel()
		_, _ = io.Copy(io.Discard, stdoutPipe)
		_ = cmd.Wait()
		if scanErr != nil {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if errors.Is(runErr, context.DeadlineExceeded) {
				return false, runErr
			}
			return false, scanErr
		}
		return true, nil
	}

	waitErr := cmd.Wait()
	if waitErr != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		msg := strings.TrimSpace(stderr.buf.String())
		if msg != "" {
			return false, fmt.Errorf("%w: %s", waitErr, msg)
		}
		return false, waitErr
	}
	if runErr := runCtx.Err(); runErr != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, runErr
	}
	if seen == 0 {
		return false, errors.New("incomplete empty rev-list walk")
	}
	return false, nil
}

func gitRepoSubdirPrefixScrubbed(ctx context.Context, repoDir string) (string, error) {
	out, err := gitRunStdoutScrubbed(ctx, repoDir, nil, "rev-parse", "--show-prefix")
	if err != nil {
		return "", err
	}
	p := filepath.ToSlash(strings.TrimSuffix(string(out), "\n"))
	if p == "." || p == "./" {
		return "", nil
	}
	if p != "" && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p, nil
}

func filterCoChangeHintsAtCommit(
	ctx context.Context,
	repoDir, subdirPrefix, commitSHA string,
	candidates []store.CoChangeHint,
	limit int,
) ([]store.CoChangeHint, error) {
	if len(candidates) == 0 || limit <= 0 {
		return nil, nil
	}
	const chunkSize = 64
	out := make([]store.CoChangeHint, 0, min(limit, len(candidates)))
	for start := 0; start < len(candidates) && len(out) < limit; start += chunkSize {
		end := start + chunkSize
		if end > len(candidates) {
			end = len(candidates)
		}
		chunk := candidates[start:end]
		args := make([]string, 0, len(chunk)+6)
		args = append(args, "--literal-pathspecs", "ls-tree", "--full-tree", "-z", commitSHA, "--")
		for _, h := range chunk {
			if subdirPrefix != "" {
				args = append(args, subdirPrefix+h.File)
			} else {
				args = append(args, h.File)
			}
		}
		rawOut, err := gitRunStdoutScrubbed(ctx, repoDir, nil, args...)
		if err != nil {
			return nil, err
		}
		exists := make(map[string]struct{}, len(chunk))
		for _, tok := range bytes.Split(rawOut, []byte{0}) {
			if len(tok) == 0 {
				continue
			}
			entry := string(tok)
			tabIdx := strings.IndexByte(entry, '\t')
			if tabIdx < 0 {
				continue
			}
			fields := strings.Fields(entry[:tabIdx])
			if len(fields) < 3 {
				continue
			}
			mode, objType := fields[0], fields[1]
			if objType != "blob" || !isRegularGitMode(mode) {
				continue
			}
			p := filepath.ToSlash(entry[tabIdx+1:])
			if subdirPrefix != "" {
				if !strings.HasPrefix(p, subdirPrefix) {
					continue
				}
				p = strings.TrimPrefix(p, subdirPrefix)
			}
			exists[p] = struct{}{}
		}
		for _, h := range chunk {
			if _, ok := exists[h.File]; ok {
				out = append(out, h)
				if len(out) >= limit {
					break
				}
			}
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func gitBatchCheckBlobSizesScrubbed(ctx context.Context, repoDir string, oids []string) (map[string]int64, error) {
	seen := make(map[string]struct{}, len(oids))
	unique := make([]string, 0, len(oids))
	var in bytes.Buffer
	for _, oid := range oids {
		if oid == "" {
			continue
		}
		if _, dup := seen[oid]; dup {
			continue
		}
		seen[oid] = struct{}{}
		unique = append(unique, oid)
		in.WriteString(oid)
		in.WriteByte('\n')
	}
	if len(unique) == 0 {
		return nil, nil
	}
	rawOut, err := gitRunStdoutScrubbed(ctx, repoDir, &in, "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(rawOut), "\n"), "\n")
	if len(lines) != len(unique) {
		return nil, fmt.Errorf("cat-file --batch-check returned %d lines for %d OIDs", len(lines), len(unique))
	}
	out := make(map[string]int64, len(unique))
	for i, line := range lines {
		if strings.HasSuffix(line, " missing") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return nil, fmt.Errorf("unexpected cat-file --batch-check line %q", line)
		}
		if fields[1] != "blob" {
			continue
		}
		sz, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || sz < 0 {
			return nil, fmt.Errorf("invalid blob size in %q", line)
		}
		out[unique[i]] = sz
	}
	return out, nil
}

func gitBatchReadBlobsByOIDScrubbed(ctx context.Context, repoDir string, oids []string) (map[string][]byte, error) {
	seen := make(map[string]struct{}, len(oids))
	unique := make([]string, 0, len(oids))
	var in bytes.Buffer
	for _, oid := range oids {
		if oid == "" {
			continue
		}
		if _, dup := seen[oid]; dup {
			continue
		}
		seen[oid] = struct{}{}
		unique = append(unique, oid)
		in.WriteString(oid)
		in.WriteByte('\n')
	}
	if len(unique) == 0 {
		return nil, nil
	}
	rawOut, err := gitRunStdoutScrubbed(ctx, repoDir, &in, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	reader := bufio.NewReader(bytes.NewReader(rawOut))
	out := make(map[string][]byte, len(unique))
	for _, oid := range unique {
		hdr, err := reader.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("cat-file header for %q: %w", oid, err)
		}
		hdr = strings.TrimSuffix(hdr, "\n")
		if strings.HasSuffix(hdr, " missing") {
			continue
		}
		fields := strings.Fields(hdr)
		if len(fields) < 3 {
			return nil, fmt.Errorf("unexpected cat-file header %q for %q", hdr, oid)
		}
		objType := fields[1]
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return nil, fmt.Errorf("invalid cat-file size in %q for %q", hdr, oid)
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(reader, buf); err != nil {
			return nil, fmt.Errorf("cat-file read body for %q: %w", oid, err)
		}
		if b, err := reader.ReadByte(); err != nil || b != '\n' {
			if err != nil {
				return nil, fmt.Errorf("cat-file read trailing newline for %q: %w", oid, err)
			}
			return nil, fmt.Errorf("cat-file expected LF after %q, got %q", oid, b)
		}
		if objType == "blob" {
			out[oid] = buf
		}
	}
	return out, nil
}

// --- Git diff parsing ---

type reviewDiffEntry struct {
	srcMode string
	dstMode string
	srcOID  string
	dstOID  string
	status  string // "A", "M", "D", "R"
	path    string
	oldPath string
}

func parseReviewDiffTreeRawZ(raw []byte, subdirPrefix string) ([]reviewDiffEntry, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	tokens := bytes.Split(raw, []byte{0})
	if len(tokens) > 0 && len(tokens[len(tokens)-1]) == 0 {
		tokens = tokens[:len(tokens)-1]
	}
	var out []reviewDiffEntry
	for i := 0; i < len(tokens); {
		meta := string(tokens[i])
		i++
		if meta == "" {
			continue
		}
		if !strings.HasPrefix(meta, ":") {
			return nil, fmt.Errorf("unexpected diff-tree meta token %q", meta)
		}
		fields := strings.Fields(meta[1:])
		if len(fields) < 5 {
			return nil, fmt.Errorf("malformed diff-tree meta %q", meta)
		}
		stByte := fields[4][0]
		ent := reviewDiffEntry{
			srcMode: fields[0],
			dstMode: fields[1],
			srcOID:  fields[2],
			dstOID:  fields[3],
		}
		var oldP, newP string
		switch stByte {
		case 'R', 'C':
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("truncated rename/copy entry for %q", meta)
			}
			oldP = filepath.ToSlash(string(tokens[i]))
			newP = filepath.ToSlash(string(tokens[i+1]))
			i += 2
			if stByte == 'R' {
				ent.status = "R"
			} else {
				ent.status = "A"
			}
		case 'D':
			if i >= len(tokens) {
				return nil, fmt.Errorf("truncated delete entry for %q", meta)
			}
			oldP = filepath.ToSlash(string(tokens[i]))
			i++
			ent.status = "D"
		case 'A':
			if i >= len(tokens) {
				return nil, fmt.Errorf("truncated add entry for %q", meta)
			}
			newP = filepath.ToSlash(string(tokens[i]))
			i++
			ent.status = "A"
		default: // M, T, U
			if i >= len(tokens) {
				return nil, fmt.Errorf("truncated entry for %q", meta)
			}
			p := filepath.ToSlash(string(tokens[i]))
			oldP = p
			newP = p
			i++
			ent.status = "M"
		}

		if subdirPrefix != "" {
			inOld := oldP != "" && strings.HasPrefix(oldP, subdirPrefix)
			inNew := newP != "" && strings.HasPrefix(newP, subdirPrefix)
			switch ent.status {
			case "R":
				switch {
				case inOld && inNew:
					oldP = strings.TrimPrefix(oldP, subdirPrefix)
					newP = strings.TrimPrefix(newP, subdirPrefix)
				case inOld && !inNew:
					ent.status = "D"
					oldP = strings.TrimPrefix(oldP, subdirPrefix)
					newP = ""
				case !inOld && inNew:
					ent.status = "A"
					newP = strings.TrimPrefix(newP, subdirPrefix)
					oldP = ""
				default:
					continue
				}
			case "D":
				if !inOld {
					continue
				}
				oldP = strings.TrimPrefix(oldP, subdirPrefix)
			default:
				if !inNew {
					continue
				}
				newP = strings.TrimPrefix(newP, subdirPrefix)
				if inOld {
					oldP = strings.TrimPrefix(oldP, subdirPrefix)
				}
			}
		}

		switch ent.status {
		case "D":
			ent.path = oldP
			ent.oldPath = oldP
		case "R":
			ent.path = newP
			ent.oldPath = oldP
		case "A":
			ent.path = newP
		default:
			ent.path = newP
			ent.oldPath = oldP
		}
		if ent.path == "" {
			continue
		}
		out = append(out, ent)
	}
	return out, nil
}

type fileNumstat struct {
	added   int
	deleted int
	binary  bool
}

func parseGitDiffNumstatZ(raw []byte, subdirPrefix string) map[string]fileNumstat {
	out := make(map[string]fileNumstat)
	if len(raw) == 0 {
		return out
	}
	tokens := bytes.Split(raw, []byte{0})
	for i := 0; i < len(tokens); i++ {
		tok := string(tokens[i])
		if tok == "" {
			continue
		}
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		var path string
		if parts[2] == "" {
			// Rename record in `git diff --numstat -z -M`: "<add>\t<del>\t\0<old>\0<new>\0"
			if i+2 >= len(tokens) {
				break
			}
			// tokens[i+1] is oldPath, tokens[i+2] is newPath
			path = filepath.ToSlash(string(tokens[i+2]))
			i += 2
		} else {
			path = filepath.ToSlash(parts[2])
		}
		if subdirPrefix != "" {
			if !strings.HasPrefix(path, subdirPrefix) {
				continue
			}
			path = strings.TrimPrefix(path, subdirPrefix)
		}
		if path == "" {
			continue
		}
		if parts[0] == "-" && parts[1] == "-" {
			out[path] = fileNumstat{binary: true}
			continue
		}
		add, _ := strconv.Atoi(parts[0])
		del, _ := strconv.Atoi(parts[1])
		out[path] = fileNumstat{added: add, deleted: del}
	}
	return out
}

type pureDeleteAnchor struct {
	afterLine int
	baseStart int
	baseEnd   int
}

type fileHunkInfo struct {
	headHunks    []DiffHunkRange
	baseHunks    []DiffHunkRange
	pureDeletes  []pureDeleteAnchor
	summaryHunks []DiffHunkRange
}

// unquoteGitPath decodes a Git C-quoted path (e.g. `"b/core\tfile.go"` or
// `"b/foo\303\251.go"`) emitted in unified diff headers when a path contains
// tabs, newlines, quotes, or other control characters even under
// core.quotepath=false. Unquoted inputs are returned unchanged.
func unquoteGitPath(s string) string {
	if len(s) < 2 || s[0] != '"' {
		return s
	}
	trimmed := strings.TrimRight(s, "\t")
	if len(trimmed) < 2 || trimmed[len(trimmed)-1] != '"' {
		return s
	}
	inner := trimmed[1 : len(trimmed)-1]
	out := make([]byte, 0, len(inner))
	for i := 0; i < len(inner); i++ {
		if inner[i] != '\\' || i+1 >= len(inner) {
			out = append(out, inner[i])
			continue
		}
		i++
		switch inner[i] {
		case 'a':
			out = append(out, '\a')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'v':
			out = append(out, '\v')
		case '\\', '"':
			out = append(out, inner[i])
		case '0', '1', '2', '3', '4', '5', '6', '7':
			val := int(inner[i] - '0')
			for j := 0; j < 2 && i+1 < len(inner) && inner[i+1] >= '0' && inner[i+1] <= '7'; j++ {
				i++
				val = (val << 3) | int(inner[i]-'0')
			}
			out = append(out, byte(val))
		default:
			out = append(out, '\\', inner[i])
		}
	}
	return string(out)
}

func parseUnifiedDiffHunks(raw []byte, subdirPrefix string, knownPaths map[string]int) map[string]*fileHunkInfo {
	out := make(map[string]*fileHunkInfo)
	if len(raw) == 0 {
		return out
	}

	normalizeDiffPath := func(p string) string {
		p = filepath.ToSlash(p)
		if subdirPrefix != "" {
			if strings.HasPrefix(p, subdirPrefix) {
				p = strings.TrimPrefix(p, subdirPrefix)
			}
		}
		return p
	}
	stripHeaderTabSeparator := func(rawP string) string {
		if len(rawP) > 0 && rawP[0] != '"' && strings.HasSuffix(rawP, "\t") {
			return strings.TrimSuffix(rawP, "\t")
		}
		return rawP
	}

	var curPath string
	var curOldPath string
	inFileHeader := true

	// Iterate directly over raw bytes so arbitrarily long diff body lines (>4 MiB)
	// are skipped without scanner token-length errors or partial-patch truncation.
	rem := raw
	for len(rem) > 0 {
		var lineBytes []byte
		if nl := bytes.IndexByte(rem, '\n'); nl >= 0 {
			lineBytes = rem[:nl]
			rem = rem[nl+1:]
		} else {
			lineBytes = rem
			rem = nil
		}
		if len(lineBytes) > 0 && lineBytes[len(lineBytes)-1] == '\r' {
			lineBytes = lineBytes[:len(lineBytes)-1]
		}
		if len(lineBytes) == 0 {
			continue
		}
		switch lineBytes[0] {
		case 'd':
			if bytes.HasPrefix(lineBytes, []byte("diff --git ")) {
				curPath = ""
				curOldPath = ""
				inFileHeader = true
			}
		case 'r':
			if !inFileHeader {
				continue
			}
			if bytes.HasPrefix(lineBytes, []byte("rename from ")) {
				curOldPath = normalizeDiffPath(unquoteGitPath(string(lineBytes[len("rename from "):])))
			} else if bytes.HasPrefix(lineBytes, []byte("rename to ")) {
				curPath = normalizeDiffPath(unquoteGitPath(string(lineBytes[len("rename to "):])))
			}
		case '-':
			if !inFileHeader || !bytes.HasPrefix(lineBytes, []byte("--- ")) {
				continue
			}
			rawP := stripHeaderTabSeparator(string(lineBytes[len("--- "):]))
			if rawP == "/dev/null" {
				continue
			}
			unq := unquoteGitPath(rawP)
			if strings.HasPrefix(unq, "a/") && curOldPath == "" {
				curOldPath = normalizeDiffPath(strings.TrimPrefix(unq, "a/"))
			}
		case '+':
			if !inFileHeader || !bytes.HasPrefix(lineBytes, []byte("+++ ")) {
				continue
			}
			rawP := stripHeaderTabSeparator(string(lineBytes[len("+++ "):]))
			if rawP == "/dev/null" {
				if curPath == "" {
					curPath = curOldPath
				}
				continue
			}
			unq := unquoteGitPath(rawP)
			if strings.HasPrefix(unq, "b/") {
				curPath = normalizeDiffPath(strings.TrimPrefix(unq, "b/"))
			}
		case '@':
			if !bytes.HasPrefix(lineBytes, []byte("@@ ")) {
				continue
			}
			inFileHeader = false
			if curPath == "" {
				continue
			}
			oldStart, oldCount, newStart, newCount, ok := parseUnifiedHunkHeader(string(lineBytes))
			if !ok {
				continue
			}
			hi := out[curPath]
			if hi == nil {
				hi = &fileHunkInfo{}
				out[curPath] = hi
			}
			if oldCount > 0 {
				hi.baseHunks = append(hi.baseHunks, DiffHunkRange{
					StartLine: oldStart,
					EndLine:   oldStart + oldCount - 1,
				})
			}
			if newCount > 0 {
				r := DiffHunkRange{
					StartLine: newStart,
					EndLine:   newStart + newCount - 1,
				}
				hi.headHunks = append(hi.headHunks, r)
				hi.summaryHunks = append(hi.summaryHunks, r)
			} else if oldCount > 0 {
				hi.pureDeletes = append(hi.pureDeletes, pureDeleteAnchor{
					afterLine: newStart,
					baseStart: oldStart,
					baseEnd:   oldStart + oldCount - 1,
				})
				anchor := newStart
				if anchor < 1 {
					anchor = 1
				}
				hi.summaryHunks = append(hi.summaryHunks, DiffHunkRange{
					StartLine: anchor,
					EndLine:   anchor,
				})
			}
		}
	}

	for _, hi := range out {
		hi.headHunks = mergeHunkRanges(hi.headHunks)
		hi.baseHunks = mergeHunkRanges(hi.baseHunks)
		hi.summaryHunks = mergeHunkRanges(hi.summaryHunks)
	}
	return out
}

func parseUnifiedHunkHeader(line string) (oldStart, oldCount, newStart, newCount int, ok bool) {
	// Format: "@@ -oldStart[,oldCount] +newStart[,newCount] @@..."
	if !strings.HasPrefix(line, "@@ ") {
		return 0, 0, 0, 0, false
	}
	rest := line[3:]
	endIdx := strings.Index(rest, " @@")
	if endIdx < 0 {
		return 0, 0, 0, 0, false
	}
	parts := strings.Fields(rest[:endIdx])
	if len(parts) < 2 {
		return 0, 0, 0, 0, false
	}
	var err error
	oldStart, oldCount, err = parseHunkSpanToken(parts[0], '-')
	if err != nil {
		return 0, 0, 0, 0, false
	}
	newStart, newCount, err = parseHunkSpanToken(parts[1], '+')
	if err != nil {
		return 0, 0, 0, 0, false
	}
	return oldStart, oldCount, newStart, newCount, true
}

func parseHunkSpanToken(tok string, prefix byte) (int, int, error) {
	if len(tok) < 2 || tok[0] != prefix {
		return 0, 0, fmt.Errorf("invalid hunk span %q", tok)
	}
	body := tok[1:]
	if comma := strings.IndexByte(body, ','); comma >= 0 {
		start, err := strconv.Atoi(body[:comma])
		if err != nil {
			return 0, 0, err
		}
		count, err := strconv.Atoi(body[comma+1:])
		if err != nil {
			return 0, 0, err
		}
		return start, count, nil
	}
	start, err := strconv.Atoi(body)
	if err != nil {
		return 0, 0, err
	}
	return start, 1, nil
}

func mergeHunkRanges(in []DiffHunkRange) []DiffHunkRange {
	if len(in) <= 1 {
		return in
	}
	sort.Slice(in, func(i, j int) bool {
		if in[i].StartLine != in[j].StartLine {
			return in[i].StartLine < in[j].StartLine
		}
		return in[i].EndLine < in[j].EndLine
	})
	out := make([]DiffHunkRange, 0, len(in))
	cur := in[0]
	for _, r := range in[1:] {
		if r.StartLine <= cur.EndLine+1 {
			if r.EndLine > cur.EndLine {
				cur.EndLine = r.EndLine
			}
			continue
		}
		out = append(out, cur)
		cur = r
	}
	out = append(out, cur)
	return out
}

// --- AST symbol & callee diffing ---

type reviewSymbol struct {
	Name          string
	QualifiedName string
	Kind          string
	Lang          string
	StartLine     int
	EndLine       int
	Sig           string
	IsDef         bool
	IsExported    bool
}

type reviewCallEdge struct {
	CallerName          string
	CallerQualifiedName string
	CallerStartLine     int
	CalleeName          string
	CalleeQualifiedName string
	Line                int
}

type reviewImportEdge struct {
	LocalName string
	Target    string
}

type packageEdgeKey struct {
	FromPkg string
	ToPkg   string
	Kind    string
}

func convertExtractedSymbols(in []symbols.Symbol) []reviewSymbol {
	if len(in) == 0 {
		return nil
	}
	out := make([]reviewSymbol, 0, len(in))
	for _, s := range in {
		qn := sanitizeOverlayUTF8(s.QualifiedName)
		nm := sanitizeOverlayUTF8(s.Name)
		if qn == "" {
			qn = nm
		}
		out = append(out, reviewSymbol{
			Name:          nm,
			QualifiedName: qn,
			Kind:          s.Kind,
			Lang:          s.Lang,
			StartLine:     s.StartLine,
			EndLine:       s.EndLine,
			Sig:           sanitizeOverlayUTF8(s.Sig),
			IsDef:         s.IsDef,
			IsExported:    s.IsExported,
		})
	}
	return out
}

func convertOverlaySymbols(in []storedSymbolDoc) []reviewSymbol {
	if len(in) == 0 {
		return nil
	}
	out := make([]reviewSymbol, 0, len(in))
	for _, s := range in {
		qn := s.QualifiedName
		if qn == "" {
			qn = s.Name
		}
		out = append(out, reviewSymbol{
			Name:          s.Name,
			QualifiedName: qn,
			Kind:          s.Kind,
			Lang:          s.Lang,
			StartLine:     s.StartLine,
			EndLine:       s.EndLine,
			Sig:           s.Sig,
			IsDef:         s.IsDef,
			IsExported:    s.IsExported,
		})
	}
	return out
}

func splitExtractedEdges(in []symbols.Edge) (calls []reviewCallEdge, imports []reviewImportEdge) {
	if len(in) == 0 {
		return nil, nil
	}
	for _, ed := range in {
		switch ed.Kind {
		case "calls":
			calls = append(calls, reviewCallEdge{
				CallerName:          sanitizeOverlayUTF8(ed.CallerName),
				CallerQualifiedName: sanitizeOverlayUTF8(ed.CallerQualifiedName),
				CallerStartLine:     ed.CallerStartLine,
				CalleeName:          sanitizeOverlayUTF8(ed.CalleeName),
				CalleeQualifiedName: sanitizeOverlayUTF8(ed.CalleeQualifiedName),
				Line:                ed.Line,
			})
		case "imports":
			target := strings.TrimSpace(sanitizeOverlayUTF8(ed.CalleeQualifiedName))
			if target == "" {
				target = strings.TrimSpace(sanitizeOverlayUTF8(ed.CalleeName))
			}
			if target == "" {
				continue
			}
			// Leave LocalName empty for non-Go edges because the extractor populates
			// CalleeName with the import target's short name rather than the local binding;
			// Go files resolve exact aliases via go/parser.ImportsOnly.
			imports = append(imports, reviewImportEdge{
				Target: target,
			})
		}
	}
	return calls, imports
}

func splitOverlayEdges(in []storedEdgeDoc) (calls []reviewCallEdge, imports []reviewImportEdge) {
	if len(in) == 0 {
		return nil, nil
	}
	for _, ed := range in {
		switch ed.Kind {
		case "calls":
			calls = append(calls, reviewCallEdge{
				CallerName:          ed.CallerName,
				CallerQualifiedName: ed.CallerQualifiedName,
				CallerStartLine:     ed.CallerStartLine,
				CalleeName:          ed.CalleeName,
				CalleeQualifiedName: ed.CalleeQualifiedName,
				Line:                ed.Line,
			})
		case "imports":
			target := strings.TrimSpace(ed.CalleeQualifiedName)
			if target == "" {
				target = strings.TrimSpace(ed.CalleeName)
			}
			if target == "" {
				continue
			}
			// Leave LocalName empty for non-Go edges because the extractor populates
			// CalleeName with the import target's short name rather than the local binding;
			// Go files resolve exact aliases via go/parser.ImportsOnly.
			imports = append(imports, reviewImportEdge{
				Target: target,
			})
		}
	}
	return calls, imports
}

// --- Public API & cross-package boundary classification ---

const reviewMaxEdgesPerFile = 2000

func normalizeReviewPath(p string) string {
	if p == "" {
		return ""
	}
	p = path.Clean(p)
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	if p == "." {
		return ""
	}
	return p
}

func isPublicAPIPath(p string, isExported bool) bool {
	return isPublicAPIPathWithPrefix("", p, isExported)
}

func isPublicAPIPathWithPrefix(subdirPrefix, p string, isExported bool) bool {
	if !isExported {
		return false
	}
	norm := normalizeReviewPath(p)
	if norm == "" {
		return false
	}
	if isTestSourcePath(norm) {
		return false
	}
	full := norm
	if pref := normalizeReviewPath(subdirPrefix); pref != "" {
		full = pref + "/" + norm
	}
	if dir := path.Dir(full); dir != "." {
		for _, seg := range strings.Split(dir, "/") {
			if seg == "internal" {
				return false
			}
		}
	}
	return true
}

func isCallerSymbolExported(h CodeGraphEdgeHit) bool {
	if h.CallerKind == "file" || h.CallerName == "" {
		return false
	}
	if isGoReviewFile(h.Lang, h.Path) {
		return ast.IsExported(h.CallerName)
	}
	if isPythonReviewFile(h.Lang, h.Path) {
		return symbols.IsPythonExported(h.CallerName)
	}
	return false
}

func isPythonReviewFile(lang, filePath string) bool {
	if strings.EqualFold(lang, "python") {
		return true
	}
	low := strings.ToLower(filePath)
	return strings.HasSuffix(low, ".py") || strings.HasSuffix(low, ".pyi") || strings.HasSuffix(low, ".pyw")
}

func crossesPackageBoundary(callerPath, targetPath string) bool {
	cp := normalizeReviewPath(callerPath)
	tp := normalizeReviewPath(targetPath)
	if cp == "" || tp == "" {
		return false
	}
	return path.Dir(cp) != path.Dir(tp)
}

func isGoReviewFile(lang, filePath string) bool {
	return strings.EqualFold(lang, "go") || strings.HasSuffix(strings.ToLower(filePath), ".go")
}

func isGoMajorVersionSeg(seg string) bool {
	if len(seg) < 2 || seg[0] != 'v' || seg[1] == '0' {
		return false
	}
	v, err := strconv.Atoi(seg[1:])
	return err == nil && v >= 2
}

func defaultGoImportAlias(impPath string) string {
	base := path.Base(impPath)
	if base == "." || base == "/" || base == "" {
		return ""
	}
	if isGoMajorVersionSeg(base) {
		if dir := path.Dir(impPath); dir != "." && dir != "/" {
			base = path.Base(dir)
		}
	}
	if strings.HasPrefix(impPath, "gopkg.in/") {
		if i := strings.LastIndex(base, "."); i > 0 && isGoMajorVersionSeg(base[i+1:]) {
			base = base[:i]
		}
	}
	return base
}

func splitQualifiedCallPrefix(calleeQual string) (prefix, rest string, ok bool) {
	if idx := strings.Index(calleeQual, "::"); idx > 0 && idx+2 < len(calleeQual) {
		return calleeQual[:idx], calleeQual[idx+2:], true
	}
	if idx := strings.IndexByte(calleeQual, '.'); idx > 0 && idx+1 < len(calleeQual) {
		return calleeQual[:idx], calleeQual[idx+1:], true
	}
	return "", "", false
}

func hasPotentialGoImportCall(edges []storedEdgeDoc) bool {
	hasImport := false
	hasQualExportedCall := false
	for _, ed := range edges {
		switch ed.Kind {
		case "imports":
			hasImport = true
		case "calls":
			if !hasQualExportedCall && ed.CalleeName != "" && ast.IsExported(ed.CalleeName) {
				if _, _, ok := splitQualifiedCallPrefix(ed.CalleeQualifiedName); ok {
					hasQualExportedCall = true
				}
			}
		}
		if hasImport && hasQualExportedCall {
			return true
		}
	}
	return false
}

func buildImportEdgesAndAliases(filePath string, isGo bool, raw []byte, fallback []reviewImportEdge) ([]reviewImportEdge, map[string]string) {
	imports := fallback
	if isGo && len(raw) > 0 {
		fset := token.NewFileSet()
		if f, err := parser.ParseFile(fset, filePath, raw, parser.ImportsOnly); err == nil && f != nil {
			goImports := make([]reviewImportEdge, 0, len(f.Imports))
			for _, imp := range f.Imports {
				if imp == nil || imp.Path == nil {
					continue
				}
				impPath, unqErr := strconv.Unquote(imp.Path.Value)
				if unqErr != nil {
					impPath = strings.Trim(imp.Path.Value, `"`)
				}
				impPath = strings.TrimSpace(impPath)
				if impPath == "" {
					continue
				}
				var local string
				if imp.Name != nil {
					if imp.Name.Name != "_" && imp.Name.Name != "." {
						local = imp.Name.Name
					}
				} else {
					local = defaultGoImportAlias(impPath)
				}
				goImports = append(goImports, reviewImportEdge{
					LocalName: local,
					Target:    impPath,
				})
			}
			imports = goImports
		}
	}

	aliases := make(map[string]string, len(imports))
	for _, imp := range imports {
		if imp.LocalName == "" || imp.Target == "" {
			continue
		}
		if prev, exists := aliases[imp.LocalName]; exists && prev != imp.Target {
			// Ambiguous local alias across different import paths: do not misattribute calls.
			aliases[imp.LocalName] = ""
			continue
		}
		aliases[imp.LocalName] = imp.Target
	}
	return imports, aliases
}

func putPackageEdgeSample(dst map[packageEdgeKey]string, key packageEdgeKey, sample string) {
	prev, exists := dst[key]
	if !exists || (sample != "" && (prev == "" || sample < prev)) {
		dst[key] = sample
	}
}

type goUnshadowedCallKey struct {
	line   int
	prefix string
	sel    string
}

type goImportCallBindings struct {
	byLine map[goUnshadowedCallKey]bool
	byQual map[string]bool
}

func collectGoUnshadowedImportCalls(filePath string, raw []byte, aliases map[string]string) (goImportCallBindings, bool) {
	if len(raw) == 0 || len(aliases) == 0 {
		return goImportCallBindings{}, false
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filePath, raw, 0)
	if err != nil || f == nil {
		return goImportCallBindings{}, false
	}
	out := goImportCallBindings{
		byLine: make(map[goUnshadowedCallKey]bool),
		byQual: make(map[string]bool),
	}
	shadow := make(map[string]int)
	pushName := func(id *ast.Ident) {
		if id == nil || id.Name == "" || id.Name == "_" {
			return
		}
		shadow[id.Name]++
	}
	popNames := func(names []string) {
		for _, n := range names {
			if shadow[n] <= 1 {
				delete(shadow, n)
			} else {
				shadow[n]--
			}
		}
	}
	bindNames := func(ids []*ast.Ident, scope *[]string) {
		for _, id := range ids {
			if id == nil || id.Name == "" || id.Name == "_" {
				continue
			}
			pushName(id)
			*scope = append(*scope, id.Name)
		}
	}
	bindExprIdent := func(expr ast.Expr, scope *[]string) {
		if id, ok := expr.(*ast.Ident); ok {
			pushName(id)
			if id.Name != "" && id.Name != "_" {
				*scope = append(*scope, id.Name)
			}
		}
	}
	bindFieldList := func(fl *ast.FieldList, scope *[]string) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			if field != nil {
				bindNames(field.Names, scope)
			}
		}
	}

	var walk func(n ast.Node)
	var walkStmt func(s ast.Stmt, scope *[]string)
	walkBlock := func(b *ast.BlockStmt) {
		if b == nil {
			return
		}
		var scope []string
		for _, stmt := range b.List {
			walkStmt(stmt, &scope)
		}
		popNames(scope)
	}
	walkExpr := func(e ast.Expr) {
		if e != nil {
			walk(e)
		}
	}
	walkStmtList := func(stmts []ast.Stmt) {
		var scope []string
		for _, s := range stmts {
			walkStmt(s, &scope)
		}
		popNames(scope)
	}
	walkDecl := func(d ast.Decl, scope *[]string) {
		if gd, ok := d.(*ast.GenDecl); ok {
			for _, spec := range gd.Specs {
				switch sp := spec.(type) {
				case *ast.ValueSpec:
					for _, v := range sp.Values {
						walkExpr(v)
					}
					if scope != nil {
						bindNames(sp.Names, scope)
					}
				case *ast.TypeSpec:
					if sp.Type != nil {
						walkExpr(sp.Type)
					}
					if scope != nil {
						bindNames([]*ast.Ident{sp.Name}, scope)
					}
				}
			}
			return
		}
		if d != nil {
			walk(d)
		}
	}
	walkStmt = func(s ast.Stmt, scope *[]string) {
		if s == nil {
			return
		}
		switch st := s.(type) {
		case *ast.BlockStmt:
			walkBlock(st)
		case *ast.DeclStmt:
			walkDecl(st.Decl, scope)
		case *ast.AssignStmt:
			for _, rhs := range st.Rhs {
				walkExpr(rhs)
			}
			if st.Tok == token.DEFINE {
				for _, lhs := range st.Lhs {
					bindExprIdent(lhs, scope)
				}
			} else {
				for _, lhs := range st.Lhs {
					walkExpr(lhs)
				}
			}
		case *ast.IfStmt:
			var inner []string
			if st.Init != nil {
				walkStmt(st.Init, &inner)
			}
			walkExpr(st.Cond)
			walkBlock(st.Body)
			if st.Else != nil {
				walkStmt(st.Else, &inner)
			}
			popNames(inner)
		case *ast.ForStmt:
			var inner []string
			if st.Init != nil {
				walkStmt(st.Init, &inner)
			}
			walkExpr(st.Cond)
			walkStmt(st.Post, &inner)
			walkBlock(st.Body)
			popNames(inner)
		case *ast.RangeStmt:
			var inner []string
			walkExpr(st.X)
			if st.Tok == token.DEFINE {
				bindExprIdent(st.Key, &inner)
				bindExprIdent(st.Value, &inner)
			} else {
				walkExpr(st.Key)
				walkExpr(st.Value)
			}
			walkBlock(st.Body)
			popNames(inner)
		case *ast.SwitchStmt:
			var inner []string
			if st.Init != nil {
				walkStmt(st.Init, &inner)
			}
			walkExpr(st.Tag)
			if st.Body != nil {
				for _, cs := range st.Body.List {
					if cc, ok := cs.(*ast.CaseClause); ok {
						for _, e := range cc.List {
							walkExpr(e)
						}
						walkStmtList(cc.Body)
					}
				}
			}
			popNames(inner)
		case *ast.TypeSwitchStmt:
			var inner []string
			if st.Init != nil {
				walkStmt(st.Init, &inner)
			}
			var boundName *ast.Ident
			switch as := st.Assign.(type) {
			case *ast.AssignStmt:
				for _, rhs := range as.Rhs {
					walkExpr(rhs)
				}
				if as.Tok == token.DEFINE && len(as.Lhs) == 1 {
					if id, ok := as.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
						boundName = id
					}
				}
			case *ast.ExprStmt:
				walkExpr(as.X)
			}
			if st.Body != nil {
				for _, cs := range st.Body.List {
					if cc, ok := cs.(*ast.CaseClause); ok {
						for _, e := range cc.List {
							walkExpr(e)
						}
						var caseScope []string
						if boundName != nil {
							bindNames([]*ast.Ident{boundName}, &caseScope)
						}
						for _, bs := range cc.Body {
							walkStmt(bs, &caseScope)
						}
						popNames(caseScope)
					}
				}
			}
			popNames(inner)
		case *ast.SelectStmt:
			if st.Body != nil {
				for _, cs := range st.Body.List {
					if cc, ok := cs.(*ast.CommClause); ok {
						var commScope []string
						if cc.Comm != nil {
							walkStmt(cc.Comm, &commScope)
						}
						for _, bs := range cc.Body {
							walkStmt(bs, &commScope)
						}
						popNames(commScope)
					}
				}
			}
		case *ast.LabeledStmt:
			walkStmt(st.Stmt, scope)
		default:
			walk(st)
		}
	}

	walk = func(n ast.Node) {
		if n == nil {
			return
		}
		switch node := n.(type) {
		case *ast.FuncDecl:
			var scope []string
			bindFieldList(node.Recv, &scope)
			if node.Type != nil {
				bindFieldList(node.Type.TypeParams, &scope)
				bindFieldList(node.Type.Params, &scope)
				bindFieldList(node.Type.Results, &scope)
			}
			walkBlock(node.Body)
			popNames(scope)
		case *ast.FuncLit:
			var scope []string
			if node.Type != nil {
				bindFieldList(node.Type.Params, &scope)
				bindFieldList(node.Type.Results, &scope)
			}
			walkBlock(node.Body)
			popNames(scope)
		case *ast.BlockStmt:
			walkBlock(node)
		case *ast.CallExpr:
			funExpr := node.Fun
			for {
				switch fe := funExpr.(type) {
				case *ast.ParenExpr:
					funExpr = fe.X
				case *ast.IndexExpr:
					funExpr = fe.X
				case *ast.IndexListExpr:
					funExpr = fe.X
				default:
					goto doneUnwrapCallFun
				}
			}
		doneUnwrapCallFun:
			if sel, ok := funExpr.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && sel.Sel != nil {
					if pkg := aliases[id.Name]; pkg != "" && shadow[id.Name] == 0 {
						line := fset.PositionFor(node.Pos(), false).Line
						out.byLine[goUnshadowedCallKey{line: line, prefix: id.Name, sel: sel.Sel.Name}] = true
						out.byQual[id.Name+"."+sel.Sel.Name] = true
					}
				}
			}
			ast.Inspect(node.Fun, func(child ast.Node) bool {
				if fl, ok := child.(*ast.FuncLit); ok {
					walk(fl)
					return false
				}
				if ce, ok := child.(*ast.CallExpr); ok {
					walk(ce)
					return false
				}
				return true
			})
			for _, arg := range node.Args {
				walk(arg)
			}
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.AssignStmt, *ast.DeclStmt, *ast.LabeledStmt:
			var scope []string
			walkStmt(node.(ast.Stmt), &scope)
			popNames(scope)
		default:
			ast.Inspect(node, func(child ast.Node) bool {
				if child == node || child == nil {
					return true
				}
				switch child.(type) {
				case *ast.FuncDecl, *ast.FuncLit, *ast.BlockStmt, *ast.CallExpr,
					*ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.AssignStmt, *ast.DeclStmt, *ast.LabeledStmt:
					walk(child)
					return false
				}
				return true
			})
		}
	}

	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok {
			walk(fd)
			continue
		}
		walkDecl(d, nil)
	}
	return out, true
}

func recordCrossPackageEdges(
	dst map[packageEdgeKey]string,
	filePath, lang string,
	raw []byte,
	fallbackImports []reviewImportEdge,
	calls []reviewCallEdge,
) {
	norm := normalizeReviewPath(filePath)
	if norm == "" {
		return
	}
	fromPkg := path.Dir(norm)
	isGo := isGoReviewFile(lang, norm)
	imports, aliases := buildImportEdgesAndAliases(norm, isGo, raw, fallbackImports)
	for _, imp := range imports {
		toPkg := strings.TrimSpace(imp.Target)
		if toPkg == "" || (!isGo && toPkg == fromPkg) {
			continue
		}
		putPackageEdgeSample(dst, packageEdgeKey{
			FromPkg: fromPkg,
			ToPkg:   toPkg,
			Kind:    "imports",
		}, "")
	}
	if len(aliases) == 0 || len(calls) == 0 {
		return
	}
	var goBindings goImportCallBindings
	haveGoBindings := false
	if isGo && len(raw) > 0 {
		goBindings, haveGoBindings = collectGoUnshadowedImportCalls(norm, raw, aliases)
	}
	for _, c := range calls {
		qual := strings.TrimSpace(c.CalleeQualifiedName)
		if qual == "" || qual == c.CalleeName {
			continue
		}
		if isGo && (c.CalleeName == "" || !ast.IsExported(c.CalleeName)) {
			continue
		}
		prefix, _, ok := splitQualifiedCallPrefix(qual)
		if !ok {
			continue
		}
		toPkg := aliases[prefix]
		if toPkg == "" || (!isGo && toPkg == fromPkg) {
			continue
		}
		if haveGoBindings {
			if c.Line > 0 {
				if !goBindings.byLine[goUnshadowedCallKey{line: c.Line, prefix: prefix, sel: c.CalleeName}] {
					continue
				}
			} else if !goBindings.byQual[prefix+"."+c.CalleeName] {
				continue
			}
		}
		putPackageEdgeSample(dst, packageEdgeKey{
			FromPkg: fromPkg,
			ToPkg:   toPkg,
			Kind:    "calls",
		}, qual)
	}
}

func hasCandidatePackageEdgeDelta(baseEdges, headEdges map[packageEdgeKey]string) bool {
	for k := range headEdges {
		if _, ok := baseEdges[k]; !ok {
			return true
		}
	}
	for k := range baseEdges {
		if _, ok := headEdges[k]; !ok {
			return true
		}
	}
	return false
}

// loadUnchangedSiblingPackageEdges inspects unchanged regular source files in
// packages that have candidate added/removed cross-package edges so edges
// already present (or retained) in untouched sibling files are not misreported.
func loadUnchangedSiblingPackageEdges(
	ctx context.Context,
	repoDir, subdirPrefix, baseSHA string,
	cfg config.Config,
	baseEdges, headEdges map[packageEdgeKey]string,
	changedPaths map[string]struct{},
	blobsByOID map[string][]byte,
	maxBlobBytes int64,
) (map[packageEdgeKey]string, bool) {
	pkgSet := make(map[string]struct{})
	for k := range headEdges {
		if _, ok := baseEdges[k]; !ok && k.FromPkg != "" {
			pkgSet[k.FromPkg] = struct{}{}
		}
	}
	for k := range baseEdges {
		if _, ok := headEdges[k]; !ok && k.FromPkg != "" {
			pkgSet[k.FromPkg] = struct{}{}
		}
	}
	if len(pkgSet) == 0 || baseSHA == "" || repoDir == "" {
		return nil, false
	}
	pkgs := make([]string, 0, len(pkgSet))
	for p := range pkgSet {
		pkgs = append(pkgs, p)
	}
	sort.Strings(pkgs)

	const (
		maxSiblingsPerPkg        = 200
		maxAggregateSiblingBytes = int64(16 << 20)
		maxSiblingBatchBytes     = int64(4 << 20)
	)
	type siblingRef struct {
		path string
		lang string
		oid  string
	}
	var siblings []siblingRef
	var missingOIDs []string
	partial := false

	for _, pkg := range pkgs {
		if ctx.Err() != nil {
			return nil, true
		}
		target := subdirPrefix
		if pkg != "." {
			target = subdirPrefix + pkg + "/"
		}
		var out []byte
		var err error
		if target == "" {
			out, err = gitRunStdoutScrubbed(ctx, repoDir, nil, "ls-tree", "--full-tree", "-z", baseSHA)
		} else {
			out, err = gitRunStdoutScrubbed(ctx, repoDir, nil, "ls-tree", "--full-tree", "-z", baseSHA, "--", target)
		}
		if err != nil {
			partial = true
			continue
		}
		if len(out) == 0 {
			continue
		}
		pkgCount := 0
		for _, rec := range bytes.Split(out, []byte{0}) {
			if len(rec) == 0 {
				continue
			}
			tab := bytes.IndexByte(rec, '\t')
			if tab <= 0 {
				continue
			}
			meta := strings.Fields(string(rec[:tab]))
			if len(meta) < 3 || meta[1] != "blob" || !isRegularGitMode(meta[0]) || !isValidBlobOID(meta[2]) {
				continue
			}
			rawPath := filepath.ToSlash(string(rec[tab+1:]))
			if subdirPrefix != "" {
				if !strings.HasPrefix(rawPath, subdirPrefix) {
					continue
				}
				rawPath = strings.TrimPrefix(rawPath, subdirPrefix)
			}
			relPath := normalizeReviewPath(rawPath)
			if relPath == "" {
				continue
			}
			if _, isChanged := changedPaths[relPath]; isChanged {
				continue
			}
			_, lang, include, _ := cfg.ClassifyRepoFile(relPath)
			if !include || !symbols.SupportedLang(lang, relPath) {
				continue
			}
			if pkgCount >= maxSiblingsPerPkg {
				partial = true
				break
			}
			oid := meta[2]
			siblings = append(siblings, siblingRef{path: relPath, lang: lang, oid: oid})
			if _, cached := blobsByOID[oid]; !cached {
				missingOIDs = append(missingOIDs, oid)
			}
			pkgCount++
		}
	}
	if len(siblings) == 0 {
		return nil, partial
	}

	siblingEdges := make(map[packageEdgeKey]string)
	processSibling := func(s siblingRef, raw []byte) {
		if len(raw) == 0 {
			return
		}
		_, edges, extractErr := symbols.ExtractWithEdges(s.lang, s.path, raw)
		if extractErr != nil {
			partial = true
			return
		}
		if len(edges) >= reviewMaxEdgesPerFile {
			partial = true
			return
		}
		calls, imports := splitExtractedEdges(edges)
		if len(imports) == 0 {
			return
		}
		recordCrossPackageEdges(siblingEdges, s.path, s.lang, raw, imports, calls)
	}

	var uncached []siblingRef
	for _, s := range siblings {
		if raw, ok := blobsByOID[s.oid]; ok {
			processSibling(s, raw)
		} else {
			uncached = append(uncached, s)
		}
	}
	if len(uncached) > 0 {
		sizes, err := gitBatchCheckBlobSizesScrubbed(ctx, repoDir, missingOIDs)
		if err != nil {
			return siblingEdges, true
		}
		var (
			aggBytes   int64
			batchBytes int64
			batchRefs  []siblingRef
			batchOIDs  []string
		)
		flushBatch := func() bool {
			if len(batchOIDs) == 0 {
				return true
			}
			fetched, fErr := gitBatchReadBlobsByOIDScrubbed(ctx, repoDir, batchOIDs)
			if fErr != nil {
				partial = true
				return false
			}
			for _, s := range batchRefs {
				processSibling(s, fetched[s.oid])
			}
			batchRefs = batchRefs[:0]
			batchOIDs = batchOIDs[:0]
			batchBytes = 0
			return true
		}
		for _, s := range uncached {
			sz, ok := sizes[s.oid]
			if !ok || sz < 0 || sz > maxBlobBytes {
				partial = true
				continue
			}
			if sz == 0 {
				continue
			}
			if aggBytes+sz > maxAggregateSiblingBytes {
				partial = true
				break
			}
			if len(batchOIDs) > 0 && batchBytes+sz > maxSiblingBatchBytes {
				if !flushBatch() {
					break
				}
			}
			batchRefs = append(batchRefs, s)
			batchOIDs = append(batchOIDs, s.oid)
			batchBytes += sz
			aggBytes += sz
		}
		_ = flushBatch()
	}
	return siblingEdges, partial
}

func diffPackageGraphDelta(baseEdges, headEdges, siblingEdges map[packageEdgeKey]string, partial bool) *PackageGraphDelta {
	if partial {
		return &PackageGraphDelta{Truncated: true}
	}
	var added, removed []PackageEdgeDelta
	for k, sample := range headEdges {
		if _, inSib := siblingEdges[k]; inSib {
			continue
		}
		if _, exists := baseEdges[k]; !exists {
			added = append(added, PackageEdgeDelta{
				FromPkg:      k.FromPkg,
				ToPkg:        k.ToPkg,
				Kind:         k.Kind,
				SampleSymbol: sample,
			})
		}
	}
	for k, sample := range baseEdges {
		if _, inSib := siblingEdges[k]; inSib {
			continue
		}
		if _, exists := headEdges[k]; !exists {
			removed = append(removed, PackageEdgeDelta{
				FromPkg:      k.FromPkg,
				ToPkg:        k.ToPkg,
				Kind:         k.Kind,
				SampleSymbol: sample,
			})
		}
	}
	if len(added) == 0 && len(removed) == 0 && !partial {
		return nil
	}
	sortPackageEdgeDeltas(added)
	sortPackageEdgeDeltas(removed)
	truncated := partial
	if len(added) > maxReviewPackageEdges {
		added = added[:maxReviewPackageEdges]
		truncated = true
	}
	if len(removed) > maxReviewPackageEdges {
		removed = removed[:maxReviewPackageEdges]
		truncated = true
	}
	return &PackageGraphDelta{
		AddedEdges:   added,
		RemovedEdges: removed,
		Truncated:    truncated,
	}
}

func sortPackageEdgeDeltas(edges []PackageEdgeDelta) {
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].FromPkg != edges[j].FromPkg {
			return edges[i].FromPkg < edges[j].FromPkg
		}
		if edges[i].ToPkg != edges[j].ToPkg {
			return edges[i].ToPkg < edges[j].ToPkg
		}
		if edges[i].Kind != edges[j].Kind {
			return edges[i].Kind < edges[j].Kind
		}
		return edges[i].SampleSymbol < edges[j].SampleSymbol
	})
}

func canonicalReviewSymbols(syms []reviewSymbol) []reviewSymbol {
	if len(syms) == 0 {
		return nil
	}
	defKeys := make(map[string]struct{}, len(syms))
	for _, s := range syms {
		if s.IsDef {
			defKeys[reviewSymbolMatchKey(s)] = struct{}{}
		}
	}
	out := make([]reviewSymbol, 0, len(syms))
	for _, s := range syms {
		if !s.IsDef {
			if _, hasDef := defKeys[reviewSymbolMatchKey(s)]; hasDef {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

func reviewSymbolMatchKey(s reviewSymbol) string {
	qn := strings.TrimSpace(s.QualifiedName)
	if qn == "" {
		qn = strings.TrimSpace(s.Name)
	}
	return qn + "|" + strings.ToLower(strings.TrimSpace(s.Kind))
}

func collectSymbolCallees(syms []reviewSymbol, edges []reviewCallEdge) []map[string]struct{} {
	res := make([]map[string]struct{}, len(syms))
	if len(syms) == 0 || len(edges) == 0 {
		return res
	}
	for i, s := range syms {
		for _, ed := range edges {
			if ed.Line > 0 && s.StartLine > 0 && s.EndLine >= s.StartLine {
				if ed.Line < s.StartLine || ed.Line > s.EndLine {
					continue
				}
			} else if ed.CallerStartLine > 0 && s.StartLine > 0 && ed.CallerStartLine != s.StartLine {
				continue
			}
			callerMatches := ed.CallerQualifiedName == s.QualifiedName ||
				(s.QualifiedName == s.Name && ed.CallerName == s.Name) ||
				(ed.CallerStartLine > 0 && ed.CallerStartLine == s.StartLine && ed.CallerName == s.Name)
			if !callerMatches {
				continue
			}
			callee := strings.TrimSpace(ed.CalleeQualifiedName)
			if callee == "" {
				callee = strings.TrimSpace(ed.CalleeName)
			}
			if callee == "" {
				continue
			}
			if res[i] == nil {
				res[i] = make(map[string]struct{}, 4)
			}
			res[i][callee] = struct{}{}
		}
	}
	return res
}

func diffCalleeSets(baseSet, headSet map[string]struct{}) (added, removed []string) {
	for c := range headSet {
		if _, ok := baseSet[c]; !ok {
			added = append(added, c)
		}
	}
	for c := range baseSet {
		if _, ok := headSet[c]; !ok {
			removed = append(removed, c)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	if len(added) > maxReviewCalleeList {
		added = added[:maxReviewCalleeList]
	}
	if len(removed) > maxReviewCalleeList {
		removed = removed[:maxReviewCalleeList]
	}
	return added, removed
}

func spanOverlapsAny(startLine, endLine int, ranges []DiffHunkRange) bool {
	if startLine <= 0 || endLine < startLine || len(ranges) == 0 {
		return false
	}
	for _, r := range ranges {
		if r.StartLine <= endLine && startLine <= r.EndLine {
			return true
		}
	}
	return false
}

func spanEnclosesPureDelete(startLine, endLine int, deletes []pureDeleteAnchor) bool {
	if startLine <= 0 || endLine <= startLine || len(deletes) == 0 {
		return false
	}
	for _, d := range deletes {
		if d.afterLine > 0 && d.afterLine >= startLine && d.afterLine < endLine {
			return true
		}
	}
	return false
}

func diffFileSymbols(
	subdirPrefix, path, basePath, status string,
	baseRaw []reviewSymbol, baseEdges []reviewCallEdge,
	headRaw []reviewSymbol, headEdges []reviewCallEdge,
	hi *fileHunkInfo,
) []ChangedSymbolDelta {
	if basePath == "" {
		basePath = path
	}
	baseSyms := canonicalReviewSymbols(baseRaw)
	headSyms := canonicalReviewSymbols(headRaw)
	baseCallees := collectSymbolCallees(baseSyms, baseEdges)
	headCallees := collectSymbolCallees(headSyms, headEdges)

	// Deleted file: every base symbol is removed.
	if status == "D" {
		out := make([]ChangedSymbolDelta, 0, len(baseSyms))
		for i, bs := range baseSyms {
			_, rem := diffCalleeSets(baseCallees[i], nil)
			out = append(out, ChangedSymbolDelta{
				Name:           bs.Name,
				QualifiedName:  bs.QualifiedName,
				Kind:           bs.Kind,
				Lang:           bs.Lang,
				Path:           basePath,
				StartLine:      bs.StartLine,
				EndLine:        bs.EndLine,
				ChangeKind:     "removed",
				BaseSig:        bs.Sig,
				RemovedCallees: rem,
				IsExported:     bs.IsExported,
				IsPublicAPI:    isPublicAPIPathWithPrefix(subdirPrefix, basePath, bs.IsExported),
			})
		}
		return out
	}

	// Added file: every head symbol is added.
	if status == "A" {
		out := make([]ChangedSymbolDelta, 0, len(headSyms))
		for i, hs := range headSyms {
			add, _ := diffCalleeSets(nil, headCallees[i])
			out = append(out, ChangedSymbolDelta{
				Name:          hs.Name,
				QualifiedName: hs.QualifiedName,
				Kind:          hs.Kind,
				Lang:          hs.Lang,
				Path:          path,
				StartLine:     hs.StartLine,
				EndLine:       hs.EndLine,
				ChangeKind:    "added",
				HeadSig:       hs.Sig,
				AddedCallees:  add,
				IsExported:    hs.IsExported,
				IsPublicAPI:   isPublicAPIPathWithPrefix(subdirPrefix, path, hs.IsExported),
			})
		}
		return out
	}

	// Modified or renamed file: match base and head symbols by qualifiedName|kind.
	baseByKey := make(map[string][]int, len(baseSyms))
	for i, bs := range baseSyms {
		k := reviewSymbolMatchKey(bs)
		baseByKey[k] = append(baseByKey[k], i)
	}
	matchedBase := make([]bool, len(baseSyms))

	var headHunks, baseHunks []DiffHunkRange
	var pureDeletes []pureDeleteAnchor
	if hi != nil {
		headHunks = hi.headHunks
		baseHunks = hi.baseHunks
		pureDeletes = hi.pureDeletes
	}

	var out []ChangedSymbolDelta
	for i, hs := range headSyms {
		k := reviewSymbolMatchKey(hs)
		cands := baseByKey[k]
		baseIdx := -1
		for _, ci := range cands {
			if !matchedBase[ci] {
				baseIdx = ci
				matchedBase[ci] = true
				break
			}
		}
		if baseIdx < 0 {
			add, _ := diffCalleeSets(nil, headCallees[i])
			out = append(out, ChangedSymbolDelta{
				Name:          hs.Name,
				QualifiedName: hs.QualifiedName,
				Kind:          hs.Kind,
				Lang:          hs.Lang,
				Path:          path,
				StartLine:     hs.StartLine,
				EndLine:       hs.EndLine,
				ChangeKind:    "added",
				HeadSig:       hs.Sig,
				AddedCallees:  add,
				IsExported:    hs.IsExported,
				IsPublicAPI:   isPublicAPIPathWithPrefix(subdirPrefix, path, hs.IsExported),
			})
			continue
		}

		bs := baseSyms[baseIdx]
		sigChanged := strings.TrimSpace(bs.Sig) != strings.TrimSpace(hs.Sig)
		addedC, removedC := diffCalleeSets(baseCallees[baseIdx], headCallees[i])
		touched := sigChanged ||
			len(addedC) > 0 ||
			len(removedC) > 0 ||
			spanOverlapsAny(hs.StartLine, hs.EndLine, headHunks) ||
			spanEnclosesPureDelete(hs.StartLine, hs.EndLine, pureDeletes) ||
			spanOverlapsAny(bs.StartLine, bs.EndLine, baseHunks)
		if !touched {
			continue
		}
		out = append(out, ChangedSymbolDelta{
			Name:             hs.Name,
			QualifiedName:    hs.QualifiedName,
			Kind:             hs.Kind,
			Lang:             hs.Lang,
			Path:             path,
			StartLine:        hs.StartLine,
			EndLine:          hs.EndLine,
			ChangeKind:       "modified",
			BaseSig:          bs.Sig,
			HeadSig:          hs.Sig,
			SignatureChanged: sigChanged,
			AddedCallees:     addedC,
			RemovedCallees:   removedC,
			IsExported:       hs.IsExported,
			IsPublicAPI:      isPublicAPIPathWithPrefix(subdirPrefix, path, hs.IsExported),
		})
	}

	// Any unmatched base symbol was removed.
	for i, bs := range baseSyms {
		if matchedBase[i] {
			continue
		}
		_, rem := diffCalleeSets(baseCallees[i], nil)
		out = append(out, ChangedSymbolDelta{
			Name:           bs.Name,
			QualifiedName:  bs.QualifiedName,
			Kind:           bs.Kind,
			Lang:           bs.Lang,
			Path:           basePath,
			StartLine:      bs.StartLine,
			EndLine:        bs.EndLine,
			ChangeKind:     "removed",
			BaseSig:        bs.Sig,
			RemovedCallees: rem,
			IsExported:     bs.IsExported,
			IsPublicAPI:    isPublicAPIPathWithPrefix(subdirPrefix, basePath, bs.IsExported),
		})
	}

	return out
}

func sortChangedSymbolDeltas(deltas []ChangedSymbolDelta) {
	changePriority := func(d ChangedSymbolDelta) int {
		if d.SignatureChanged {
			return 0
		}
		switch d.ChangeKind {
		case "removed":
			return 1
		case "modified":
			return 2
		default:
			return 3
		}
	}
	sort.Slice(deltas, func(i, j int) bool {
		pi, pj := changePriority(deltas[i]), changePriority(deltas[j])
		if pi != pj {
			return pi < pj
		}
		iTest, jTest := isTestSourcePath(deltas[i].Path), isTestSourcePath(deltas[j].Path)
		if iTest != jTest {
			return !iTest
		}
		if deltas[i].IsExported != deltas[j].IsExported {
			return deltas[i].IsExported
		}
		if deltas[i].Path != deltas[j].Path {
			return deltas[i].Path < deltas[j].Path
		}
		if deltas[i].StartLine != deltas[j].StartLine {
			return deltas[i].StartLine < deltas[j].StartLine
		}
		return deltas[i].QualifiedName < deltas[j].QualifiedName
	})
}
