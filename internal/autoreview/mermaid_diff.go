package autoreview

import (
	"bytes"
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	mermaidMaxLabelRunes = 160
	mermaidSummaryTitle  = "Architecture Boundary Diff (Mermaid)"

	maxPkgDiffEdges     = 50
	maxPkgDiffFiles     = 256
	maxPkgDiffBlobBytes = 512 * 1024
)

// PackageEdgeDiff represents one added or removed cross-package dependency
// edge between base and head commits (matching the #537 package_graph_delta
// contract without introducing an import cycle).
type PackageEdgeDiff struct {
	FromPkg      string `json:"from_pkg"`
	ToPkg        string `json:"to_pkg"`
	Kind         string `json:"kind,omitempty"`
	SampleSymbol string `json:"sample_symbol,omitempty"`
}

// PackageGraphDiff summarizes cross-package dependency boundary changes
// between base and head commits.
type PackageGraphDiff struct {
	AddedEdges   []PackageEdgeDiff `json:"added_edges,omitempty"`
	RemovedEdges []PackageEdgeDiff `json:"removed_edges,omitempty"`
	Truncated    bool              `json:"truncated,omitempty"`
}

// IsEmpty reports whether d has no renderable added or removed edges.
func (d *PackageGraphDiff) IsEmpty() bool {
	if d == nil {
		return true
	}
	for _, e := range d.AddedEdges {
		if strings.TrimSpace(e.FromPkg) != "" && strings.TrimSpace(e.ToPkg) != "" {
			return false
		}
	}
	for _, e := range d.RemovedEdges {
		if strings.TrimSpace(e.FromPkg) != "" && strings.TrimSpace(e.ToPkg) != "" {
			return false
		}
	}
	return true
}

func normalizeEdgeDiff(e PackageEdgeDiff) (PackageEdgeDiff, bool) {
	out := PackageEdgeDiff{
		FromPkg:      strings.TrimSpace(e.FromPkg),
		ToPkg:        strings.TrimSpace(e.ToPkg),
		Kind:         strings.TrimSpace(e.Kind),
		SampleSymbol: strings.TrimSpace(e.SampleSymbol),
	}
	if out.FromPkg == "" || out.ToPkg == "" {
		return PackageEdgeDiff{}, false
	}
	return out, true
}

func canonicalEdgeDiffs(edges []PackageEdgeDiff) []PackageEdgeDiff {
	if len(edges) == 0 {
		return nil
	}
	seen := make(map[PackageEdgeDiff]struct{}, len(edges))
	out := make([]PackageEdgeDiff, 0, len(edges))
	for _, raw := range edges {
		e, ok := normalizeEdgeDiff(raw)
		if !ok {
			continue
		}
		if _, dup := seen[e]; dup {
			continue
		}
		seen[e] = struct{}{}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].FromPkg != out[j].FromPkg {
			return out[i].FromPkg < out[j].FromPkg
		}
		if out[i].ToPkg != out[j].ToPkg {
			return out[i].ToPkg < out[j].ToPkg
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].SampleSymbol < out[j].SampleSymbol
	})
	return out
}

// stripHTMLTags removes <...> tags (including unclosed trailing '<') repeatedly
// so nested forms like <<script>> leave zero angle brackets behind.
func stripHTMLTags(s string) string {
	for {
		lt := strings.IndexByte(s, '<')
		if lt < 0 {
			break
		}
		gt := strings.IndexByte(s[lt+1:], '>')
		if gt < 0 {
			s = s[:lt]
			break
		}
		s = s[:lt] + " " + s[lt+1+gt+1:]
	}
	return strings.ReplaceAll(s, ">", " ")
}

func sanitizeMermaidText(s string) string {
	s = stripHTMLTags(s)
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r):
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		case r == '"':
			b.WriteString("#quot;")
			lastSpace = false
		case r == '`':
			b.WriteByte('\'')
			lastSpace = false
		case r == '|':
			b.WriteByte('/')
			lastSpace = false
		case r == ' ':
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}
	out := strings.TrimSpace(strings.ReplaceAll(b.String(), "%%", "% %"))
	if utf8.RuneCountInString(out) > mermaidMaxLabelRunes {
		runes := []rune(out)
		out = strings.TrimSpace(string(runes[:mermaidMaxLabelRunes-3])) + "..."
	}
	return out
}

func formatMermaidEdgeLabel(change string, e PackageEdgeDiff) string {
	label := change
	kind := sanitizeMermaidText(e.Kind)
	sym := sanitizeMermaidText(e.SampleSymbol)
	switch {
	case kind != "" && sym != "":
		label = fmt.Sprintf("%s · %s: %s", change, kind, sym)
	case kind != "":
		label = fmt.Sprintf("%s · %s", change, kind)
	case sym != "":
		label = fmt.Sprintf("%s · %s", change, sym)
	}
	return sanitizeMermaidText(label)
}

func normalizePkgMatchPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimSuffix(p, "/")
	return p
}

func findingSeveritiesByPackage(pkgs []string, findings []ReviewFinding) map[string]string {
	if len(pkgs) == 0 || len(findings) == 0 {
		return nil
	}
	pkgNorms := make([]string, len(pkgs))
	for i, p := range pkgs {
		pkgNorms[i] = normalizePkgMatchPath(p)
	}

	out := make(map[string]string)
	for _, f := range findings {
		rank := SeverityRank(f.Severity)
		if rank == 0 {
			continue
		}
		sev := normalizeFindingSeverity(f.Severity)
		rel := normalizeRepoRelPath(f.Path)
		dir := normalizePkgMatchPath(path.Dir(rel))
		if dir == "" {
			dir = "."
		}
		for i, pkg := range pkgs {
			pn := pkgNorms[i]
			matched := pn == dir || (dir != "." && strings.HasSuffix(pn, "/"+dir))
			if !matched {
				continue
			}
			if prev, ok := out[pkg]; !ok || rank > SeverityRank(prev) {
				out[pkg] = sev
			}
		}
	}
	return out
}

func mermaidSeverityClass(sev string) string {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "critical":
		return "sevCritical"
	case "high":
		return "sevHigh"
	case "medium":
		return "sevMedium"
	case "low":
		return "sevLow"
	default:
		return ""
	}
}

// RenderMermaidArchitectureDiff renders a deterministic collapsible Mermaid
// flowchart LR summarizing cross-package boundary changes and optional finding
// severity badges per package. Returns "" when diff has no edges.
func RenderMermaidArchitectureDiff(diff *PackageGraphDiff, findings []ReviewFinding) string {
	var added, removed []PackageEdgeDiff
	if diff != nil {
		added = canonicalEdgeDiffs(diff.AddedEdges)
		removed = canonicalEdgeDiffs(diff.RemovedEdges)
	}
	if len(added) == 0 && len(removed) == 0 {
		return ""
	}

	pkgSet := make(map[string]struct{}, (len(added)+len(removed))*2)
	for _, e := range added {
		pkgSet[e.FromPkg] = struct{}{}
		pkgSet[e.ToPkg] = struct{}{}
	}
	for _, e := range removed {
		pkgSet[e.FromPkg] = struct{}{}
		pkgSet[e.ToPkg] = struct{}{}
	}

	pkgs := make([]string, 0, len(pkgSet))
	for p := range pkgSet {
		pkgs = append(pkgs, p)
	}
	sort.Strings(pkgs)

	nodeIDs := make(map[string]string, len(pkgs))
	for i, p := range pkgs {
		nodeIDs[p] = fmt.Sprintf("p%d", i)
	}

	sevByPkg := findingSeveritiesByPackage(pkgs, findings)

	var b strings.Builder
	fmt.Fprintf(&b, "<details><summary>%s</summary>\n\n```mermaid\nflowchart LR\n", mermaidSummaryTitle)
	if diff.Truncated {
		b.WriteString("  %% edge diff truncated\n")
	}

	// Nodes: always double-quoted, zero HTML tags inside labels.
	usedClasses := make(map[string]bool)
	for _, p := range pkgs {
		label := sanitizeMermaidText(p)
		if label == "" {
			label = "unknown"
		}
		if sev := sevByPkg[p]; sev != "" {
			label = fmt.Sprintf("%s [%s]", label, strings.ToUpper(sev))
		}
		fmt.Fprintf(&b, "  %s[\"%s\"]\n", nodeIDs[p], label)
	}

	edgeIdx := 0
	var addedIdxs, removedIdxs []int
	for _, e := range added {
		lbl := formatMermaidEdgeLabel("added", e)
		fmt.Fprintf(&b, "  %s -->|\"%s\"| %s\n", nodeIDs[e.FromPkg], lbl, nodeIDs[e.ToPkg])
		addedIdxs = append(addedIdxs, edgeIdx)
		edgeIdx++
	}
	for _, e := range removed {
		lbl := formatMermaidEdgeLabel("removed", e)
		fmt.Fprintf(&b, "  %s -.->|\"%s\"| %s\n", nodeIDs[e.FromPkg], lbl, nodeIDs[e.ToPkg])
		removedIdxs = append(removedIdxs, edgeIdx)
		edgeIdx++
	}

	for _, p := range pkgs {
		if cls := mermaidSeverityClass(sevByPkg[p]); cls != "" {
			usedClasses[cls] = true
		}
	}
	if len(usedClasses) > 0 {
		classDefs := []struct {
			name string
			def  string
		}{
			{"sevCritical", "classDef sevCritical fill:#ffe6e6,stroke:#b60205,stroke-width:2px"},
			{"sevHigh", "classDef sevHigh fill:#fff1e6,stroke:#d93f0b,stroke-width:2px"},
			{"sevMedium", "classDef sevMedium fill:#fff8c5,stroke:#9a6700"},
			{"sevLow", "classDef sevLow fill:#ddf4ff,stroke:#0969da"},
		}
		for _, cd := range classDefs {
			if usedClasses[cd.name] {
				fmt.Fprintf(&b, "  %s\n", cd.def)
			}
		}
		for _, p := range pkgs {
			if cls := mermaidSeverityClass(sevByPkg[p]); cls != "" {
				fmt.Fprintf(&b, "  class %s %s\n", nodeIDs[p], cls)
			}
		}
	}
	for _, idx := range addedIdxs {
		fmt.Fprintf(&b, "  linkStyle %d stroke:#1a7f37,stroke-width:2px\n", idx)
	}
	for _, idx := range removedIdxs {
		fmt.Fprintf(&b, "  linkStyle %d stroke:#cf222e,stroke-dasharray:5 5\n", idx)
	}

	b.WriteString("```\n")
	if diff.Truncated {
		b.WriteString("\n_Note: package boundary diff was truncated._\n")
	}
	b.WriteString("\n</details>")
	return b.String()
}

// computeGoPackageGraphDiff computes net added/removed intra-repo Go import
// edges for packages touched between baseSHA and headSHA. It inspects all
// direct non-test .go files in each changed package at both commits so
// unchanged sibling files prevent false edge additions or removals.
// Errors are fail-open (returns nil).
func computeGoPackageGraphDiff(
	ctx context.Context,
	repoDir, baseSHA, headSHA string,
	hunks map[string][]DiffHunk,
) *PackageGraphDiff {
	return computeGoPackageGraphDiffWithMode(ctx, repoDir, baseSHA, headSHA, hunks, true)
}

// computeGoPackageGraphDirectDiff computes net added/removed intra-repo Go
// import edges directly between the already-verified commit pair (baseSHA,
// headSHA) without recomputing merge-base (preserving --no-renames).
func computeGoPackageGraphDirectDiff(
	ctx context.Context,
	repoDir, baseSHA, headSHA string,
	hunks map[string][]DiffHunk,
) *PackageGraphDiff {
	return computeGoPackageGraphDiffWithMode(ctx, repoDir, baseSHA, headSHA, hunks, false)
}

func computeGoPackageGraphDiffWithMode(
	ctx context.Context,
	repoDir, baseSHA, headSHA string,
	hunks map[string][]DiffHunk,
	useMergeBase bool,
) *PackageGraphDiff {
	changedFiles := collectChangedFilesForGraphDiffWithMode(ctx, repoDir, baseSHA, headSHA, hunks, useMergeBase)
	if len(changedFiles) == 0 {
		return nil
	}

	pkgSet := make(map[string]struct{})
	for _, f := range changedFiles {
		if !strings.HasSuffix(f, ".go") || strings.HasSuffix(f, "_test.go") {
			continue
		}
		dir := normalizePkgMatchPath(path.Dir(f))
		if dir == "" {
			dir = "."
		}
		if dir == "vendor" || strings.HasPrefix(dir, "vendor/") {
			continue
		}
		pkgSet[dir] = struct{}{}
	}
	if len(pkgSet) == 0 {
		return nil
	}

	baseModPath := readGoModulePathAtCommit(ctx, repoDir, baseSHA)
	headModPath := readGoModulePathAtCommit(ctx, repoDir, headSHA)
	if baseModPath == "" && headModPath == "" {
		return nil
	}
	if baseModPath == "" {
		baseModPath = headModPath
	}
	if headModPath == "" {
		headModPath = baseModPath
	}

	changedPkgs := make([]string, 0, len(pkgSet))
	for p := range pkgSet {
		changedPkgs = append(changedPkgs, p)
	}
	sort.Strings(changedPkgs)

	baseEdges, basePartial := collectPackageImportEdgesAtCommit(ctx, repoDir, baseSHA, baseModPath, changedPkgs)
	headEdges, headPartial := collectPackageImportEdgesAtCommit(ctx, repoDir, headSHA, headModPath, changedPkgs)
	if basePartial || headPartial {
		return &PackageGraphDiff{Truncated: true}
	}

	var added, removed []PackageEdgeDiff
	for e := range headEdges {
		if _, exists := baseEdges[e]; !exists {
			added = append(added, e)
		}
	}
	for e := range baseEdges {
		if _, exists := headEdges[e]; !exists {
			removed = append(removed, e)
		}
	}
	if len(added) == 0 && len(removed) == 0 {
		return nil
	}

	added = canonicalEdgeDiffs(added)
	removed = canonicalEdgeDiffs(removed)
	truncated := false
	if len(added) > maxPkgDiffEdges {
		added = added[:maxPkgDiffEdges]
		truncated = true
	}
	if len(removed) > maxPkgDiffEdges {
		removed = removed[:maxPkgDiffEdges]
		truncated = true
	}
	return &PackageGraphDiff{
		AddedEdges:   added,
		RemovedEdges: removed,
		Truncated:    truncated,
	}
}

// collectChangedFilesForGraphDiff enumerates changed paths between baseSHA and
// headSHA with rename detection disabled so moves across directories include
// both the source and destination packages.
func collectChangedFilesForGraphDiff(ctx context.Context, repoDir, baseSHA, headSHA string, hunks map[string][]DiffHunk) []string {
	return collectChangedFilesForGraphDiffWithMode(ctx, repoDir, baseSHA, headSHA, hunks, true)
}

func collectChangedFilesForGraphDiffWithMode(ctx context.Context, repoDir, baseSHA, headSHA string, hunks map[string][]DiffHunk, useMergeBase bool) []string {
	seen := make(map[string]struct{}, len(hunks))
	if IsValidCommitSHA(baseSHA) && IsValidCommitSHA(headSHA) {
		args := []string{"diff", "--name-only", "--no-renames", "-z"}
		if useMergeBase {
			args = append(args, "--merge-base")
		}
		args = append(args, baseSHA, headSHA, "--")
		if out, err := runGitCommand(ctx, repoDir, args...); err == nil {
			for _, tok := range bytes.Split(out, []byte{0}) {
				if len(tok) == 0 {
					continue
				}
				if clean, ok := validateCitedPath(string(tok)); ok {
					seen[clean] = struct{}{}
				}
			}
		}
	}
	if len(seen) == 0 {
		for f := range hunks {
			if clean, ok := validateCitedPath(f); ok {
				seen[clean] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	files := make([]string, 0, len(seen))
	for f := range seen {
		files = append(files, f)
	}
	sort.Strings(files)
	return files
}

func readGoModulePathAtCommit(ctx context.Context, repoDir, commitSHA string) string {
	raw, err := runGitCommand(ctx, repoDir, "show", commitSHA+":go.mod")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			mod := fields[1]
			if unq, uErr := strconv.Unquote(mod); uErr == nil {
				mod = unq
			}
			return strings.TrimSuffix(strings.TrimSpace(mod), "/")
		}
	}
	return ""
}

func collectPackageImportEdgesAtCommit(
	ctx context.Context,
	repoDir, commitSHA, modPath string,
	pkgs []string,
) (map[PackageEdgeDiff]struct{}, bool) {
	edges := make(map[PackageEdgeDiff]struct{})
	filesRead := 0
	fset := token.NewFileSet()
	modPrefix := modPath + "/"

	for _, pkg := range pkgs {
		args := []string{"--literal-pathspecs", "ls-tree", "--full-tree", "--long", "-z", commitSHA}
		if pkg != "." {
			args = append(args, "--", pkg+"/")
		}
		rawTree, err := runGitCommand(ctx, repoDir, args...)
		if err != nil {
			return nil, true
		}
		for _, tok := range bytes.Split(rawTree, []byte{0}) {
			if len(tok) == 0 {
				continue
			}
			entry := string(tok)
			tabIdx := strings.IndexByte(entry, '\t')
			if tabIdx < 0 {
				continue
			}
			fields := strings.Fields(entry[:tabIdx])
			if len(fields) < 4 {
				continue
			}
			mode, objType, sizeStr := fields[0], fields[1], fields[3]
			if objType != "blob" || (mode != "100644" && mode != "100755") {
				continue
			}
			relPath := strings.TrimPrefix(strings.ReplaceAll(entry[tabIdx+1:], "\\", "/"), "./")
			if !strings.HasSuffix(relPath, ".go") || strings.HasSuffix(relPath, "_test.go") {
				continue
			}
			if pkgDir := normalizePkgMatchPath(path.Dir(relPath)); (pkgDir == "" && pkg != ".") || (pkgDir != "" && pkgDir != pkg) {
				continue
			}
			if filesRead >= maxPkgDiffFiles {
				return nil, true
			}
			sz, sErr := strconv.ParseInt(sizeStr, 10, 64)
			if sErr != nil || sz < 0 || sz > maxPkgDiffBlobBytes {
				return nil, true
			}
			src, rErr := runGitCommand(ctx, repoDir, "cat-file", "blob", commitSHA+":"+relPath)
			if rErr != nil {
				return nil, true
			}
			filesRead++
			parsed, pErr := parser.ParseFile(fset, relPath, src, parser.ImportsOnly)
			if pErr != nil && parsed == nil {
				continue
			}
			if parsed == nil {
				continue
			}
			for _, imp := range parsed.Imports {
				if imp.Path == nil {
					continue
				}
				impPath, uErr := strconv.Unquote(imp.Path.Value)
				if uErr != nil {
					continue
				}
				var toPkg string
				switch {
				case impPath == modPath:
					toPkg = "."
				case strings.HasPrefix(impPath, modPrefix):
					toPkg = normalizePkgMatchPath(strings.TrimPrefix(impPath, modPrefix))
				default:
					continue
				}
				if toPkg == "" || toPkg == pkg {
					continue
				}
				edges[PackageEdgeDiff{
					FromPkg: pkg,
					ToPkg:   toPkg,
					Kind:    "import",
				}] = struct{}{}
			}
		}
	}
	return edges, false
}
