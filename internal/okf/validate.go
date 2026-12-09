package okf

import (
	"bytes"
	"cmp"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// DefaultMaxValidateItems is the recommended default wire cap for summary slices.
const DefaultMaxValidateItems = 50

// ValidateOptions configures OKF v0.3 bundle validation and zero-FS summary aggregation.
type ValidateOptions struct {
	// Now is the reference timestamp used to evaluate stale_after (§5.5).
	// When zero, time.Now().UTC() is used.
	Now time.Time

	// TargetExists optionally reports whether a normalized path exists in the
	// repository/bundle (including non-.md assets such as attesters/sql_equality.py).
	TargetExists func(relPath string) bool

	// MaxItems caps returned slices (Findings, BrokenLinks, OrphanConcepts, Superseded).
	// When > 0, each returned slice is truncated to at most MaxItems entries while
	// total counters remain exact. When <= 0, no truncation is applied.
	MaxItems int

	// IncludeLifecycleInfo emits an info-level finding (I203) for each deprecated
	// concept when true. Excluded from WarningCount and ErrorCount.
	IncludeLifecycleInfo bool
}

// IndexedDocSummary is a zero-FS summary of one indexed document in an OKF bundle,
// constructed from persisted TreeDB records (DocOutlineRecord) or ValidateBundleFS.
type IndexedDocSummary struct {
	Path                string    `json:"path"`
	BundleRoot          string    `json:"bundle_root,omitempty"`
	Role                FileRole  `json:"role"`
	Type                string    `json:"type,omitempty"`
	Title               string    `json:"title,omitempty"`
	TrustTier           TrustTier `json:"trust_tier,omitempty"`
	Status              string    `json:"status,omitempty"`
	SupersededBy        string    `json:"superseded_by,omitempty"`
	StaleAfterRaw       string    `json:"stale_after_raw,omitempty"`
	StaleAfterUnix      int64     `json:"stale_after_unix,omitempty"`
	HasStaleAfter       bool      `json:"has_stale_after,omitempty"`
	MalformedStaleAfter bool      `json:"malformed_stale_after,omitempty"`
	OKFVersion          string    `json:"okf_version,omitempty"`
	Findings            []Finding `json:"findings,omitempty"`
}

// IndexedEdgeSummary is a zero-FS summary of one directed OKF bundle edge,
// constructed from persisted TreeDB records (DocEdgeRecord) or ValidateBundleFS.
type IndexedEdgeSummary struct {
	SourcePath    string `json:"source_path"`
	TargetPath    string `json:"target_path"`
	Kind          string `json:"kind"`
	Line          int    `json:"line,omitempty"`
	RawTarget     string `json:"raw_target,omitempty"`
	TargetMissing bool   `json:"target_missing,omitempty"`
}

// BrokenLink records an in-bundle OKF edge whose resolved target does not exist.
type BrokenLink struct {
	SourcePath string `json:"source_path"`
	TargetPath string `json:"target_path"`
	Kind       string `json:"kind"`
	Line       int    `json:"line,omitempty"`
	RawTarget  string `json:"raw_target,omitempty"`
}

// SupersededRedirect records a deprecated OKF concept and its replacement target.
type SupersededRedirect struct {
	Path         string `json:"path"`
	SupersededBy string `json:"superseded_by,omitempty"`
}

// BundleSummary holds the conformance evaluation and graph diagnostics for one OKF bundle.
type BundleSummary struct {
	BundleRoot      string               `json:"bundle_root,omitempty"`
	OKFVersion      string               `json:"okf_version,omitempty"`
	Conformant      bool                 `json:"conformant"`
	ErrorCount      int                  `json:"error_count"`
	WarningCount    int                  `json:"warning_count"`
	InfoCount       int                  `json:"info_count"`
	ConceptCount    int                  `json:"concept_count"`
	ByType          map[string]int       `json:"by_type,omitempty"`
	ByTrust         map[TrustTier]int    `json:"by_trust,omitempty"`
	ByStatus        map[string]int       `json:"by_status,omitempty"`
	StaleCount      int                  `json:"stale_count"`
	BrokenLinkCount int                  `json:"broken_link_count"`
	OrphanCount     int                  `json:"orphan_count"`
	Findings        []Finding            `json:"findings,omitempty"`
	BrokenLinks     []BrokenLink         `json:"broken_links,omitempty"`
	OrphanConcepts  []string             `json:"orphan_concepts,omitempty"`
	Superseded      []SupersededRedirect `json:"superseded,omitempty"`
}

// ValidateBundleFS validates an OKF v0.3 bundle directory on the local filesystem.
// Dot-prefixed paths are excluded per §3.2 rule 4, symlinks escaping bundleRootDir
// are rejected without being read, and all non-.md assets inside bundleRootDir are
// recognized as valid link/path targets.
func ValidateBundleFS(bundleRootDir string, opts ValidateOptions) (*BundleSummary, error) {
	absRoot, err := filepath.Abs(bundleRootDir)
	if err != nil {
		return nil, fmt.Errorf("okf: resolve bundle root: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("okf: eval bundle root symlinks: %w", err)
	}
	rootStat, err := os.Stat(realRoot)
	if err != nil {
		return nil, fmt.Errorf("okf: stat bundle root: %w", err)
	}
	if !rootStat.IsDir() {
		return nil, fmt.Errorf("okf: bundle root %q is not a directory", bundleRootDir)
	}

	type walkedFile struct {
		relPath  string
		fullPath string
		isMD     bool
	}

	var files []walkedFile
	existingFiles := make(map[string]struct{})
	existingDirs := make(map[string]struct{})
	var fsFindings []Finding

	err = filepath.WalkDir(realRoot, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if fullPath == realRoot {
			return nil
		}

		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		relOS, err := filepath.Rel(realRoot, fullPath)
		if err != nil {
			return err
		}
		relSlash := NormalizeRelPath(filepath.ToSlash(relOS))
		if relSlash == "" || hasDotPathSegment(relSlash) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Reject symlinks that escape bundleRootDir or are broken (§3.2).
		if d.Type()&fs.ModeSymlink != 0 {
			resolved, evalErr := filepath.EvalSymlinks(fullPath)
			if evalErr != nil || !isPathWithinRoot(realRoot, resolved) {
				fsFindings = append(fsFindings, Finding{
					Path:    relSlash,
					Line:    1,
					Level:   LevelWarning,
					Code:    "W117",
					Message: fmt.Sprintf("symlink %q escapes OKF bundle root or cannot be resolved (OKF §3.2)", relSlash),
				})
				return nil
			}
			targetStat, statErr := os.Stat(resolved)
			if statErr != nil || !targetStat.Mode().IsRegular() {
				// Do not recurse into symlinked directories or read non-regular files (FIFOs, sockets, devices).
				return nil
			}
			existingFiles[relSlash] = struct{}{}
			recordAncestorDirs(existingDirs, relSlash)
			files = append(files, walkedFile{
				relPath:  relSlash,
				fullPath: resolved,
				isMD:     strings.HasSuffix(relSlash, ".md"),
			})
			return nil
		}

		if d.IsDir() {
			existingDirs[relSlash] = struct{}{}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}

		existingFiles[relSlash] = struct{}{}
		recordAncestorDirs(existingDirs, relSlash)
		files = append(files, walkedFile{
			relPath:  relSlash,
			fullPath: fullPath,
			isMD:     strings.HasSuffix(relSlash, ".md"),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("okf: walk bundle root: %w", err)
	}

	// Sort files deterministically before parsing.
	slices.SortFunc(files, func(a, b walkedFile) int {
		return cmp.Compare(a.relPath, b.relPath)
	})

	existsFn := func(relPath string) bool {
		norm := NormalizeRelPath(relPath)
		if _, ok := existingFiles[norm]; ok {
			return true
		}
		if opts.TargetExists != nil {
			return opts.TargetExists(norm)
		}
		return false
	}

	// Read root index.md first (if present) so BundleInfo.OKFVersion governs v0.2 fallback.
	bundleInfo := BundleInfo{Root: ""}
	for _, f := range files {
		if f.relPath == "index.md" {
			raw, readErr := os.ReadFile(f.fullPath)
			if readErr != nil {
				return nil, fmt.Errorf("okf: read %s: %w", f.relPath, readErr)
			}
			idxDoc := ParseDocument(f.relPath, "", raw)
			if idxDoc.FrontmatterErr == nil {
				bundleInfo.OKFVersion = idxDoc.OKFSpecVersion
				bundleInfo.Title = idxDoc.Title
				bundleInfo.Description = idxDoc.Description
				bundleInfo.License = idxDoc.License
				bundleInfo.Explicit = idxDoc.OKFSpecVersion != "" || idxDoc.License != ""
			}
			break
		}
	}

	docs := make([]IndexedDocSummary, 0, len(files)+len(fsFindings))
	var edges []IndexedEdgeSummary

	for _, f := range files {
		if !f.isMD {
			docs = append(docs, IndexedDocSummary{
				Path:       f.relPath,
				BundleRoot: "",
				Role:       RoleAsset,
			})
			continue
		}

		raw, readErr := os.ReadFile(f.fullPath)
		if readErr != nil {
			return nil, fmt.Errorf("okf: read %s: %w", f.relPath, readErr)
		}

		parsed := ParseDocument(f.relPath, "", raw)
		docFindings := append([]Finding(nil), parsed.Findings...)

		body := ""
		bodyStartLine := 0
		if parsed.BodyByteOffset <= len(raw) {
			body = string(raw[parsed.BodyByteOffset:])
			bodyStartLine = bytes.Count(raw[:parsed.BodyByteOffset], []byte("\n"))
		}

		// Rebase body-derived log.md findings (E005/W118) to physical file line numbers
		// when forbidden frontmatter preceded the log body.
		if parsed.Role == RoleLog && parsed.HasFrontmatter && parsed.FrontmatterErr == nil && bodyStartLine > 0 {
			for i := range docFindings {
				if (docFindings[i].Code == "E005" || docFindings[i].Code == "W118") && docFindings[i].Line > 0 {
					docFindings[i].Line += bodyStartLine
				}
			}
		}

		bundleEdges, edgeFindings := BuildBundleEdges(parsed, body, bodyStartLine, bundleInfo, existsFn)
		docFindings = append(docFindings, edgeFindings...)

		supersededTarget := parsed.SupersededBy
		if parsed.Role == RoleConcept && parsed.Status == "deprecated" && parsed.SupersededBy != "" {
			res := ResolveInBundleTarget("", parsed.RelPath, parsed.SupersededBy, bundleInfo.AllowV02RootFallback(), existsFn)
			if res.Kind == TargetInBundle && res.RepoRelPath != "" {
				supersededTarget = res.RepoRelPath
			}
			if NormalizeRelPath(supersededTarget) == parsed.RelPath {
				supersededTarget = ""
			}
		}

		docs = append(docs, IndexedDocSummary{
			Path:                parsed.RelPath,
			BundleRoot:          parsed.BundleRoot,
			Role:                parsed.Role,
			Type:                parsed.Type,
			Title:               parsed.EffectiveTitle,
			TrustTier:           parsed.TrustTier,
			Status:              parsed.Status,
			SupersededBy:        supersededTarget,
			StaleAfterRaw:       parsed.StaleAfterRaw,
			StaleAfterUnix:      parsed.StaleAfterUnix,
			HasStaleAfter:       parsed.HasStaleAfter,
			MalformedStaleAfter: parsed.MalformedStaleAfter,
			OKFVersion:          parsed.OKFSpecVersion,
			Findings:            docFindings,
		})

		for _, e := range bundleEdges {
			targetExists := existsFn(e.TargetPath)
			if !targetExists {
				if dirPath, isDir := directoryTargetPath(e.RawTarget, e.TargetPath); isDir {
					if dirPath == "" {
						targetExists = true
					} else if _, ok := existingDirs[dirPath]; ok {
						targetExists = true
					}
				}
			}
			edges = append(edges, IndexedEdgeSummary{
				SourcePath:    e.SourcePath,
				TargetPath:    e.TargetPath,
				Kind:          e.Kind,
				Line:          e.Line,
				RawTarget:     e.RawTarget,
				TargetMissing: !targetExists,
			})
		}
	}

	// Attach filesystem-level symlink findings as excluded synthetic doc records so
	// SummarizeIndexedBundle aggregates and sorts them identically.
	for _, f := range fsFindings {
		docs = append(docs, IndexedDocSummary{
			Path:     f.Path,
			Role:     RoleExcluded,
			Findings: []Finding{f},
		})
	}

	aggOpts := opts
	aggOpts.TargetExists = existsFn
	return SummarizeIndexedBundle(docs, edges, aggOpts), nil
}

// SummarizeIndexedBundle aggregates pre-indexed OKF document and edge summaries
// into a deterministic BundleSummary with zero filesystem access.
func SummarizeIndexedBundle(
	docs []IndexedDocSummary,
	edges []IndexedEdgeSummary,
	opts ValidateOptions,
) *BundleSummary {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	summary := &BundleSummary{
		ByType:   make(map[string]int),
		ByTrust:  make(map[TrustTier]int),
		ByStatus: make(map[string]int),
	}

	docSet := make(map[string]struct{}, len(docs))
	dirSet := make(map[string]struct{})
	roleByPath := make(map[string]FileRole, len(docs))
	supersededEdgeBySource := make(map[string]string)

	for _, e := range edges {
		if e.Kind == EdgeKindSupersededBy {
			src := NormalizeRelPath(e.SourcePath)
			dst := NormalizeRelPath(e.TargetPath)
			if src != "" && dst != "" {
				if _, exists := supersededEdgeBySource[src]; !exists {
					supersededEdgeBySource[src] = dst
				}
			}
		}
	}

	var allFindings []Finding
	var activeConcepts []string
	var superseded []SupersededRedirect

	for _, d := range docs {
		docPath := NormalizeRelPath(d.Path)
		if docPath != "" && d.Role != RoleExcluded {
			docSet[docPath] = struct{}{}
			roleByPath[docPath] = d.Role
			recordAncestorDirs(dirSet, docPath)
		}
		if summary.BundleRoot == "" && d.BundleRoot != "" {
			summary.BundleRoot = NormalizeRelPath(d.BundleRoot)
		}
		if d.Role == RoleBundleIndex && d.OKFVersion != "" {
			summary.OKFVersion = d.OKFVersion
		}

		// Collect persisted per-file findings.
		for _, f := range d.Findings {
			if f.Path == "" {
				f.Path = docPath
			} else {
				f.Path = NormalizeRelPath(f.Path)
			}
			allFindings = append(allFindings, f)
		}

		if d.Role != RoleConcept {
			continue
		}

		summary.ConceptCount++
		if d.Type != "" {
			summary.ByType[d.Type]++
		}

		trust := d.TrustTier
		if trust == "" {
			trust = TrustUnverified
		}
		summary.ByTrust[trust]++

		status := strings.TrimSpace(d.Status)
		if status == "" {
			status = "stable"
		}
		summary.ByStatus[status]++

		// Dynamic stale_after evaluation (§5.5).
		hasStaleAfter := d.HasStaleAfter || d.StaleAfterUnix != 0 || strings.TrimSpace(d.StaleAfterRaw) != ""
		if d.MalformedStaleAfter {
			summary.StaleCount++
		} else if IsStaleWithPresence(d.StaleAfterUnix, hasStaleAfter, false, now) {
			summary.StaleCount++
			staleLabel := strings.TrimSpace(d.StaleAfterRaw)
			if staleLabel == "" {
				staleLabel = time.Unix(d.StaleAfterUnix, 0).UTC().Format(time.RFC3339)
			}
			allFindings = append(allFindings, Finding{
				Path:    docPath,
				Line:    1,
				Level:   LevelInfo,
				Code:    "I201",
				Message: fmt.Sprintf("concept is past stale_after %s (OKF §5.5)", staleLabel),
			})
		}

		if status == "deprecated" {
			target := supersededEdgeBySource[docPath]
			if target == "" && strings.TrimSpace(d.SupersededBy) != "" {
				res := ResolveInBundleTarget(d.BundleRoot, docPath, d.SupersededBy, false, opts.TargetExists)
				if res.Kind == TargetInBundle && res.RepoRelPath != "" {
					target = res.RepoRelPath
				} else {
					target = strings.TrimSpace(d.SupersededBy)
				}
			}
			if NormalizeRelPath(target) == docPath {
				target = ""
			}
			superseded = append(superseded, SupersededRedirect{
				Path:         docPath,
				SupersededBy: target,
			})
			if opts.IncludeLifecycleInfo {
				msg := "concept is deprecated (OKF §5.4)"
				if target != "" {
					msg = fmt.Sprintf("concept is deprecated; superseded by %s (OKF §5.4)", target)
				}
				allFindings = append(allFindings, Finding{
					Path:    docPath,
					Line:    1,
					Level:   LevelInfo,
					Code:    "I203",
					Message: msg,
				})
			}
		} else {
			activeConcepts = append(activeConcepts, docPath)
		}
	}

	// Evaluate edges for broken targets (W116) and incoming references for orphan detection.
	referencedConcepts := make(map[string]struct{}, len(activeConcepts))
	var brokenLinks []BrokenLink

	for _, e := range edges {
		if !IsOKFEdgeKind(e.Kind) {
			continue
		}
		src := NormalizeRelPath(e.SourcePath)
		dst := NormalizeRelPath(e.TargetPath)
		if dst == "" {
			continue
		}

		// Track incoming references from index.md or other concepts.
		if src != dst {
			if e.Kind == EdgeKindIndexLink {
				referencedConcepts[dst] = struct{}{}
			} else if roleByPath[src] == RoleConcept {
				referencedConcepts[dst] = struct{}{}
			}
		}

		// Broken link check: TargetMissing AND not in docs AND not confirmed by TargetExists
		// (allowing directory targets when the target directory exists per OKF §6.1 / §8).
		if e.TargetMissing {
			_, inDocs := docSet[dst]
			targetOK := inDocs || (opts.TargetExists != nil && opts.TargetExists(dst))
			if !targetOK {
				if dirPath, isDir := directoryTargetPath(e.RawTarget, dst); isDir {
					if dirPath == "" && len(docSet) > 0 {
						targetOK = true
					} else if _, ok := dirSet[dirPath]; ok {
						targetOK = true
					} else if opts.TargetExists != nil && opts.TargetExists(dirPath) {
						targetOK = true
					}
				}
			}
			if !targetOK {
				line := e.Line
				if line <= 0 {
					line = 1
				}
				brokenLinks = append(brokenLinks, BrokenLink{
					SourcePath: src,
					TargetPath: dst,
					Kind:       e.Kind,
					Line:       line,
					RawTarget:  e.RawTarget,
				})
				displayTarget := e.RawTarget
				if displayTarget == "" {
					displayTarget = dst
				}
				allFindings = append(allFindings, Finding{
					Path:    src,
					Line:    line,
					Level:   LevelWarning,
					Code:    "W116",
					Message: fmt.Sprintf("broken in-bundle %s target %q (resolved %q) does not exist (OKF §6.1)", e.Kind, displayTarget, dst),
				})
			}
		}
	}

	// Compute orphan concepts (active concepts with zero incoming concept/index edges).
	var orphans []string
	for _, c := range activeConcepts {
		if _, ref := referencedConcepts[c]; !ref {
			orphans = append(orphans, c)
		}
	}

	// Sort all slices deterministically.
	slices.SortFunc(allFindings, func(a, b Finding) int {
		if c := cmp.Compare(findingSeverityRank(a.Level), findingSeverityRank(b.Level)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Line, b.Line); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Code, b.Code); c != 0 {
			return c
		}
		return cmp.Compare(a.Message, b.Message)
	})

	slices.SortFunc(brokenLinks, func(a, b BrokenLink) int {
		if c := cmp.Compare(a.SourcePath, b.SourcePath); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Line, b.Line); c != 0 {
			return c
		}
		if c := cmp.Compare(a.TargetPath, b.TargetPath); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return cmp.Compare(a.RawTarget, b.RawTarget)
	})

	slices.Sort(orphans)

	slices.SortFunc(superseded, func(a, b SupersededRedirect) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(a.SupersededBy, b.SupersededBy)
	})

	// Tally exact total counters prior to MaxItems truncation.
	for _, f := range allFindings {
		switch f.Level {
		case LevelError:
			summary.ErrorCount++
		case LevelWarning:
			summary.WarningCount++
		case LevelInfo:
			summary.InfoCount++
		}
	}
	summary.Conformant = summary.ErrorCount == 0
	summary.BrokenLinkCount = len(brokenLinks)
	summary.OrphanCount = len(orphans)

	if opts.MaxItems > 0 {
		if len(allFindings) > opts.MaxItems {
			allFindings = allFindings[:opts.MaxItems]
		}
		if len(brokenLinks) > opts.MaxItems {
			brokenLinks = brokenLinks[:opts.MaxItems]
		}
		if len(orphans) > opts.MaxItems {
			orphans = orphans[:opts.MaxItems]
		}
		if len(superseded) > opts.MaxItems {
			superseded = superseded[:opts.MaxItems]
		}
	}

	summary.Findings = allFindings
	summary.BrokenLinks = brokenLinks
	summary.OrphanConcepts = orphans
	summary.Superseded = superseded
	return summary
}

func findingSeverityRank(level string) int {
	switch level {
	case LevelError:
		return 0
	case LevelWarning:
		return 1
	case LevelInfo:
		return 2
	default:
		return 3
	}
}

func isPathWithinRoot(realRoot, candidate string) bool {
	rel, err := filepath.Rel(realRoot, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func recordAncestorDirs(dirs map[string]struct{}, relPath string) {
	for dir := parentDir(relPath); dir != ""; dir = parentDir(dir) {
		dirs[dir] = struct{}{}
	}
}

// directoryTargetPath reports whether rawTarget was a trailing-slash directory link
// (e.g. "guides/" or "/guides/#top") resolved to "<dir>/index.md" or "index.md",
// returning the normalized directory path ("guides" or "").
func directoryTargetPath(rawTarget, resolvedTargetPath string) (string, bool) {
	trimmed := strings.TrimSpace(rawTarget)
	if strings.HasPrefix(trimmed, "<") && strings.HasSuffix(trimmed, ">") && len(trimmed) >= 2 {
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	if idx := strings.IndexByte(trimmed, '#'); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if idx := strings.IndexByte(trimmed, '?'); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if !strings.HasSuffix(trimmed, "/") {
		return "", false
	}
	norm := NormalizeRelPath(resolvedTargetPath)
	if norm == "index.md" {
		return "", true
	}
	if strings.HasSuffix(norm, "/index.md") {
		return strings.TrimSuffix(norm, "/index.md"), true
	}
	return "", false
}
