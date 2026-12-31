package search

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
)

const (
	maxReviewTestCoverageFiles    = maxReviewUntouchedTests
	maxReviewUntestedSymbols      = maxReviewMaxSymbols
	maxReviewUncoveredBranchHints = 25
	maxReviewBranchScanLineBytes  = 4096
)

// UncoveredBranchHint flags a newly added high-risk branch inside a changed
// production symbol that has zero PR test callers.
type UncoveredBranchHint struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Symbol  string `json:"symbol,omitempty"`
	Kind    string `json:"kind"` // "err_check" | "select" | "defer" | "recover" | "replay"
	Snippet string `json:"snippet,omitempty"`
}

// ReviewTestCoverage summarizes static test reachability and uncovered
// high-risk branches for changed production symbols (zero test execution).
type ReviewTestCoverage struct {
	PRTestCallers          []string              `json:"pr_test_callers,omitempty"`
	ExistingTestCallers    []string              `json:"existing_test_callers,omitempty"`
	UntestedChangedSymbols []string              `json:"untested_changed_symbols,omitempty"`
	UncoveredBranches      []UncoveredBranchHint `json:"uncovered_branches,omitempty"`
	Truncated              bool                  `json:"truncated,omitempty"`
}

// computeReviewTestCoverage computes purely static 1-2 hop test reachability
// and uncovered high-risk branch hints on changed hunks only, reusing eqc with
// zero DB opens, zero extra git calls, and zero test execution.
func (e *Engine) computeReviewTestCoverage(
	ctx context.Context,
	changedSymbols []ChangedSymbolDelta,
	changedFilesSet map[string]struct{},
	hunksByPath map[string]*fileHunkInfo,
	headBlobsByPath map[string][]byte,
	depth int,
	symbolsTruncated bool,
	eqc *edgeQueryCtx,
) (*ReviewTestCoverage, error) {
	if len(changedSymbols) == 0 || eqc == nil {
		return nil, nil
	}
	if e.store.RepoEdges == nil && eqc.nativeView == nil && (eqc.ov == nil || eqc.ov.isFastPath()) {
		return nil, nil
	}
	if depth <= 0 {
		depth = defaultReviewDepth
	}
	if depth > maxReviewDepth {
		depth = maxReviewDepth
	}

	type symTestStatus struct {
		sym         ChangedSymbolDelta
		displayName string
		hasPRTest   bool
	}

	prTestSet := make(map[string]struct{})
	existingTestSet := make(map[string]struct{})
	untestedSet := make(map[string]struct{})
	byPath := make(map[string][]symTestStatus)
	truncated := symbolsTruncated

	type cachedCallerResult struct {
		prTests       []string
		existingTests []string
		reachTrunc    bool
	}
	callerCache := make(map[string]cachedCallerResult, len(changedSymbols))

	for _, sym := range changedSymbols {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if isTestSourcePath(sym.Path) {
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
		res, cached := callerCache[qKey]
		if !cached {
			prTests, existingTests, reachTrunc, err := e.collectSymbolTestCallers(ctx, targetSym, depth, changedFilesSet, eqc)
			if err != nil {
				return nil, err
			}
			res = cachedCallerResult{prTests: prTests, existingTests: existingTests, reachTrunc: reachTrunc}
			callerCache[qKey] = res
			if reachTrunc {
				truncated = true
			}
			for _, tp := range prTests {
				prTestSet[tp] = struct{}{}
			}
			for _, tp := range existingTests {
				existingTestSet[tp] = struct{}{}
			}
		}

		if isTestableProductionSymbol(sym) {
			if len(res.prTests) == 0 && len(res.existingTests) == 0 {
				untestedSet[targetSym] = struct{}{}
			}
			byPath[sym.Path] = append(byPath[sym.Path], symTestStatus{
				sym:         sym,
				displayName: targetSym,
				hasPRTest:   len(res.prTests) > 0,
			})
		}
	}

	// Scan changed hunks only for newly added high-risk branches inside
	// production symbols with zero PR test callers.
	var hints []UncoveredBranchHint
	if len(byPath) > 0 && len(headBlobsByPath) > 0 {
		paths := make([]string, 0, len(byPath))
		for filePath := range byPath {
			paths = append(paths, filePath)
		}
		sort.Strings(paths)
		for _, filePath := range paths {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			hi := hunksByPath[filePath]
			if hi == nil || len(hi.headHunks) == 0 {
				continue
			}
			raw := headBlobsByPath[filePath]
			if len(raw) == 0 {
				continue
			}

			candidates := make([]branchCandidateSym, 0, len(byPath[filePath]))
			hasUncoveredSym := false
			for _, st := range byPath[filePath] {
				if st.sym.StartLine <= 0 || st.sym.EndLine < st.sym.StartLine {
					continue
				}
				candidates = append(candidates, branchCandidateSym{
					name:      st.displayName,
					startLine: st.sym.StartLine,
					endLine:   st.sym.EndLine,
					hasPRTest: st.hasPRTest,
				})
				if !st.hasPRTest {
					hasUncoveredSym = true
				}
			}
			if !hasUncoveredSym {
				continue
			}

			var fileHints []UncoveredBranchHint
			if isGoReviewFile("", filePath) {
				fileHints = scanGoUncoveredBranches(filePath, raw, hi.headHunks, candidates)
			} else {
				fileHints = scanTextUncoveredBranches(filePath, raw, hi.headHunks, candidates)
			}
			hints = append(hints, fileHints...)
		}
	}

	if len(hints) > 1 {
		sort.Slice(hints, func(i, j int) bool {
			if hints[i].Path != hints[j].Path {
				return hints[i].Path < hints[j].Path
			}
			if hints[i].Line != hints[j].Line {
				return hints[i].Line < hints[j].Line
			}
			if hints[i].Kind != hints[j].Kind {
				return hints[i].Kind < hints[j].Kind
			}
			return hints[i].Symbol < hints[j].Symbol
		})
	}
	if len(hints) > maxReviewUncoveredBranchHints {
		hints = hints[:maxReviewUncoveredBranchHints]
		truncated = true
	}

	prList := sortedKeys(prTestSet)
	if len(prList) > maxReviewTestCoverageFiles {
		prList = prList[:maxReviewTestCoverageFiles]
		truncated = true
	}
	existingList := sortedKeys(existingTestSet)
	if len(existingList) > maxReviewTestCoverageFiles {
		existingList = existingList[:maxReviewTestCoverageFiles]
		truncated = true
	}
	untestedList := sortedKeys(untestedSet)
	if len(untestedList) > maxReviewUntestedSymbols {
		untestedList = untestedList[:maxReviewUntestedSymbols]
		truncated = true
	}

	if len(prList) == 0 && len(existingList) == 0 && len(untestedList) == 0 && len(hints) == 0 {
		return nil, nil
	}

	return &ReviewTestCoverage{
		PRTestCallers:          prList,
		ExistingTestCallers:    existingList,
		UntestedChangedSymbols: untestedList,
		UncoveredBranches:      hints,
		Truncated:              truncated,
	}, nil
}

func (e *Engine) collectSymbolTestCallers(
	ctx context.Context,
	targetSym string,
	maxDepth int,
	changedFilesSet map[string]struct{},
	eqc *edgeQueryCtx,
) (prTests, existingTests []string, truncated bool, err error) {
	isQualified := hasSymQual(targetSym)
	seedLower := strings.ToLower(targetSym)
	seedBareLower := strings.ToLower(bareSymbolName(targetSym))
	visitedSym := map[string]struct{}{
		seedLower:     {},
		seedBareLower: {},
	}
	frontier := []string{targetSym}
	impactedSyms := make(map[callerSymKey]struct{})
	prSet := make(map[string]struct{})
	existingSet := make(map[string]struct{})

	for hop := 1; hop <= maxDepth && len(frontier) > 0; hop++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		var nextFrontier []string
		for _, cur := range frontier {
			callers, callErr := e.lookupCallers(ctx, cur, true, 0, eqc)
			if callErr != nil {
				return nil, nil, false, callErr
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

				isTest := c.IsTest || isTestSourcePath(c.Path)
				if isTest {
					if _, inPR := changedFilesSet[c.Path]; inPR {
						prSet[c.Path] = struct{}{}
					} else {
						existingSet[c.Path] = struct{}{}
					}
					continue
				}

				if hop < maxDepth && c.CallerKind != "file" {
					nextKey := strings.ToLower(callerQual)
					if _, seen := visitedSym[nextKey]; !seen {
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

	return sortedKeys(prSet), sortedKeys(existingSet), truncated, nil
}

func isTestableProductionSymbol(sym ChangedSymbolDelta) bool {
	if sym.ChangeKind == "removed" || isTestSourcePath(sym.Path) {
		return false
	}
	kind := strings.ToLower(strings.TrimSpace(sym.Kind))
	if kind != "func" && kind != "method" && kind != "function" {
		return false
	}
	name := strings.TrimSpace(sym.Name)
	return name != "" && name != "_" && name != "init"
}

type branchCandidateSym struct {
	name      string
	startLine int
	endLine   int
	hasPRTest bool
}

func matchUncoveredBranchSymbol(line int, syms []branchCandidateSym) (string, bool) {
	bestIdx := -1
	bestSpan := 0
	for i, s := range syms {
		if line < s.startLine || line > s.endLine {
			continue
		}
		span := s.endLine - s.startLine
		if bestIdx < 0 || span < bestSpan {
			bestIdx = i
			bestSpan = span
		}
	}
	if bestIdx < 0 || syms[bestIdx].hasPRTest {
		return "", false
	}
	return syms[bestIdx].name, true
}

func lineInHunks(line int, hunks []DiffHunkRange) bool {
	for _, h := range hunks {
		if line >= h.StartLine && line <= h.EndLine {
			return true
		}
	}
	return false
}

type branchDedupKey struct {
	line int
	kind string
}

func scanGoUncoveredBranches(filePath string, raw []byte, hunks []DiffHunkRange, syms []branchCandidateSym) []UncoveredBranchHint {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filePath, raw, 0)
	if err != nil || f == nil {
		return nil
	}
	lines := bytes.Split(raw, []byte{'\n'})
	seen := make(map[branchDedupKey]struct{})
	v := &goBranchVisitor{
		filePath: filePath,
		fset:     fset,
		lines:    lines,
		hunks:    hunks,
		syms:     syms,
		seen:     seen,
	}
	ast.Walk(v, f)
	return v.hints
}

type goBranchVisitor struct {
	filePath       string
	fset           *token.FileSet
	lines          [][]byte
	hunks          []DiffHunkRange
	syms           []branchCandidateSym
	seen           map[branchDedupKey]struct{}
	hints          []UncoveredBranchHint
	inSelectHinted bool
	inCommHeader   bool
}

func (v *goBranchVisitor) add(pos token.Pos, kind string) bool {
	if !pos.IsValid() || len(v.hints) > maxReviewUncoveredBranchHints {
		return false
	}
	line := v.fset.PositionFor(pos, false).Line
	if line <= 0 || !lineInHunks(line, v.hunks) {
		return false
	}
	symName, uncovered := matchUncoveredBranchSymbol(line, v.syms)
	if !uncovered {
		return false
	}
	dk := branchDedupKey{line: line, kind: kind}
	if _, dup := v.seen[dk]; dup {
		return true
	}
	v.seen[dk] = struct{}{}
	v.hints = append(v.hints, UncoveredBranchHint{
		Path:    v.filePath,
		Line:    line,
		Symbol:  symName,
		Kind:    kind,
		Snippet: branchLineSnippet(v.lines, line),
	})
	return true
}

func (v *goBranchVisitor) Visit(node ast.Node) ast.Visitor {
	if node == nil || len(v.hints) > maxReviewUncoveredBranchHints {
		return nil
	}
	switch n := node.(type) {
	case *ast.IfStmt:
		if pos := v.findGoErrNotNilPos(n.Cond); pos.IsValid() {
			if !v.add(n.If, "err_check") {
				v.add(pos, "err_check")
			}
		}
	case *ast.SelectStmt:
		prev := v.inSelectHinted
		v.inSelectHinted = v.add(n.Select, "select")
		if n.Body != nil {
			ast.Walk(v, n.Body)
		}
		v.inSelectHinted = prev
		return nil
	case *ast.CommClause:
		// Suppress double-flagging `case <-ch:` header only when its enclosing select
		// actually produced a hint; a new case added to an unchanged select must still be flagged.
		if n.Comm != nil {
			prev := v.inCommHeader
			v.inCommHeader = v.inSelectHinted
			ast.Walk(v, n.Comm)
			v.inCommHeader = prev
		}
		for _, stmt := range n.Body {
			ast.Walk(v, stmt)
		}
		return nil
	case *ast.UnaryExpr:
		if n.Op == token.ARROW && !v.inCommHeader {
			v.add(n.OpPos, "select")
		}
	case *ast.SendStmt:
		if !v.inCommHeader {
			v.add(n.Arrow, "select")
		}
	case *ast.DeferStmt:
		v.add(n.Defer, "defer")
	case *ast.CallExpr:
		if ident, ok := n.Fun.(*ast.Ident); ok && ident.Name == "recover" && len(n.Args) == 0 {
			v.add(n.Pos(), "recover")
		} else if callee := goCallExprName(n.Fun); callee != "" && strings.Contains(strings.ToLower(callee), "replay") {
			v.add(n.Pos(), "replay")
		}
	}
	return v
}

func (v *goBranchVisitor) findGoErrNotNilPos(expr ast.Expr) token.Pos {
	if expr == nil {
		return token.NoPos
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return v.findGoErrNotNilPos(e.X)
	case *ast.BinaryExpr:
		switch e.Op {
		case token.NEQ:
			if (isGoErrIdent(e.X) && isGoNilIdent(e.Y)) || (isGoNilIdent(e.X) && isGoErrIdent(e.Y)) {
				return e.Pos()
			}
		case token.LAND, token.LOR:
			lp := v.findGoErrNotNilPos(e.X)
			rp := v.findGoErrNotNilPos(e.Y)
			if lp.IsValid() && lineInHunks(v.fset.PositionFor(lp, false).Line, v.hunks) {
				return lp
			}
			if rp.IsValid() && lineInHunks(v.fset.PositionFor(rp, false).Line, v.hunks) {
				return rp
			}
			if lp.IsValid() {
				return lp
			}
			return rp
		}
	}
	return token.NoPos
}

func isGoErrNotNilExpr(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return isGoErrNotNilExpr(e.X)
	case *ast.BinaryExpr:
		switch e.Op {
		case token.NEQ:
			return (isGoErrIdent(e.X) && isGoNilIdent(e.Y)) || (isGoNilIdent(e.X) && isGoErrIdent(e.Y))
		case token.LAND, token.LOR:
			return isGoErrNotNilExpr(e.X) || isGoErrNotNilExpr(e.Y)
		}
	}
	return false
}

func isGoErrIdent(expr ast.Expr) bool {
	id, ok := expr.(*ast.Ident)
	if !ok || id == nil {
		return false
	}
	low := strings.ToLower(id.Name)
	return low == "err" || strings.HasSuffix(low, "err") || strings.HasSuffix(low, "error")
}

func isGoNilIdent(expr ast.Expr) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id != nil && id.Name == "nil"
}

func goCallExprName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if f.Sel != nil {
			return f.Sel.Name
		}
	}
	return ""
}

func scanTextUncoveredBranches(filePath string, raw []byte, hunks []DiffHunkRange, syms []branchCandidateSym) []UncoveredBranchHint {
	lines := bytes.Split(raw, []byte{'\n'})
	seen := make(map[branchDedupKey]struct{})
	var hints []UncoveredBranchHint

	addHint := func(line int, symName, kind string) {
		if len(hints) > maxReviewUncoveredBranchHints {
			return
		}
		dk := branchDedupKey{line: line, kind: kind}
		if _, dup := seen[dk]; dup {
			return
		}
		seen[dk] = struct{}{}
		hints = append(hints, UncoveredBranchHint{
			Path:    filePath,
			Line:    line,
			Symbol:  symName,
			Kind:    kind,
			Snippet: branchLineSnippet(lines, line),
		})
	}

	for _, h := range hunks {
		start := max(1, h.StartLine)
		end := min(len(lines), h.EndLine)
		for line := start; line <= end; line++ {
			if len(hints) > maxReviewUncoveredBranchHints {
				return hints
			}
			rawLine := lines[line-1]
			if len(rawLine) > maxReviewBranchScanLineBytes {
				continue
			}
			trimmed := strings.TrimSpace(string(rawLine))
			if trimmed == "" || isSingleLineComment(trimmed) {
				continue
			}
			symName, uncovered := matchUncoveredBranchSymbol(line, syms)
			if !uncovered {
				continue
			}
			low := strings.ToLower(trimmed)
			if matchesTextErrCheck(low) {
				addHint(line, symName, "err_check")
			}
			if matchesTextSelect(low) {
				addHint(line, symName, "select")
			}
			if matchesTextDefer(low) {
				addHint(line, symName, "defer")
			}
			if matchesTextRecover(low) {
				addHint(line, symName, "recover")
			}
			if strings.Contains(low, "replay") {
				addHint(line, symName, "replay")
			}
		}
	}
	return hints
}

func isSingleLineComment(trimmed string) bool {
	return strings.HasPrefix(trimmed, "//") ||
		strings.HasPrefix(trimmed, "#") ||
		strings.HasPrefix(trimmed, "--") ||
		strings.HasPrefix(trimmed, "/*") ||
		strings.HasPrefix(trimmed, "* ") ||
		trimmed == "*"
}

func matchesTextErrCheck(low string) bool {
	return strings.Contains(low, "err != nil") ||
		strings.Contains(low, "err != null") ||
		strings.Contains(low, "err !== null") ||
		strings.Contains(low, "err is not none") ||
		strings.Contains(low, "err != nullptr") ||
		strings.Contains(low, "is_err()") ||
		strings.Contains(low, "if let err(") ||
		hasTokenWord(low, "catch") ||
		hasTokenWord(low, "except")
}

func matchesTextSelect(low string) bool {
	return strings.Contains(low, "select {") ||
		strings.Contains(low, "select(") ||
		strings.Contains(low, "select!") ||
		strings.Contains(low, "promise.race") ||
		strings.Contains(low, "promise.allsettled") ||
		strings.Contains(low, "promise.any") ||
		strings.Contains(low, "asyncio.wait(") ||
		strings.Contains(low, "asyncio.gather(")
}

func matchesTextDefer(low string) bool {
	return hasTokenWord(low, "defer") || hasTokenWord(low, "finally")
}

func matchesTextRecover(low string) bool {
	return hasTokenWord(low, "recover") ||
		hasTokenWord(low, "catch_unwind")
}

func hasTokenWord(s, word string) bool {
	wlen := len(word)
	if wlen == 0 || len(s) < wlen {
		return false
	}
	offset := 0
	for offset <= len(s)-wlen {
		idx := strings.Index(s[offset:], word)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		leftOK := pos == 0 || !isASCIIIdentChar(s[pos-1])
		rightPos := pos + wlen
		rightOK := rightPos >= len(s) || !isASCIIIdentChar(s[rightPos])
		if leftOK && rightOK {
			return true
		}
		offset = pos + 1
	}
	return false
}

func isASCIIIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

func branchLineSnippet(lines [][]byte, line int) string {
	if line < 1 || line > len(lines) {
		return ""
	}
	trimmed := strings.TrimSpace(string(lines[line-1]))
	return truncateUTF8RunesWithEllipsis(trimmed, maxReviewSnippetRunes)
}
