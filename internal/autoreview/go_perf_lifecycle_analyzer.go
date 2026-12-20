package autoreview

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	goEscapeAnalyzerName      = "go-escape"
	goLifecycleAnalyzerName   = "go-lifecycle"
	maxGoEscapeDiagnostics    = 10
	maxGoLifecycleDiagnostics = 20
	maxGoBuildStderrNoteBytes = 512
)

type goFuncSpan struct {
	relPath   string
	key       string
	name      string
	startLine int
	endLine   int
	inHunk    bool
	decl      *ast.FuncDecl
	file      *ast.File
	fset      *token.FileSet
	typesInfo *types.Info
}

type goEscapeEventKind int

const (
	goEscapeHeap goEscapeEventKind = iota + 1
	goEscapeMovedToHeap
	goInlineCan
	goInlineCannot
)

type goEscapeEvent struct {
	kind    goEscapeEventKind
	relPath string
	line    int
	funcKey string
	symbol  string
	message string
}

// runGoBuildEscapeCheck runs `GOWORK=off go build -gcflags=-m=2` (compile-only,
// NEVER `go test`) on the given package patterns and returns parsed escape and
// inlining events scoped to files in targetRelPaths. It fails open on build-tag
// or cross-OS compilation errors with a compact error note.
func runGoBuildEscapeCheck(
	ctx context.Context,
	goBin string,
	env []string,
	worktreeRoot string,
	modRoot string,
	pkgPatterns []string,
	targetRelPaths map[string]struct{},
) ([]goEscapeEvent, error) {
	if err := validateGoSubcommand("build"); err != nil {
		return nil, err
	}
	if len(pkgPatterns) == 0 {
		return nil, nil
	}

	args := make([]string, 0, len(pkgPatterns)+5)
	args = append(args, "build", "-o", os.DevNull, "-gcflags=-m=2")
	args = append(args, pkgPatterns...)

	cmd := exec.CommandContext(ctx, goBin, args...)
	cmd.Dir = modRoot
	cmd.Env = env
	configureProcessGroup(cmd)

	// Stream compiler diagnostics line-by-line so large packages never blow up
	// memory or truncate relevant escape/inlining events.
	pr, pw := io.Pipe()
	cmd.Stdout = io.Discard
	cmd.Stderr = pw

	var (
		events   []goEscapeEvent
		errLines []string
		wg       sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if ev, ok := parseGoEscapeLine(line, worktreeRoot, modRoot); ok {
				if len(targetRelPaths) == 0 {
					events = append(events, ev)
				} else if _, match := targetRelPaths[ev.relPath]; match {
					events = append(events, ev)
				}
				continue
			}
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "\t") {
				continue
			}
			if len(errLines) < 6 && !isBenignGoCompilerInfo(trimmed) {
				errLines = append(errLines, trimmed)
			}
		}
		_, _ = io.Copy(io.Discard, pr)
	}()

	runErr := cmd.Run()
	_ = pw.Close()
	wg.Wait()
	_ = pr.Close()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if runErr != nil {
		note := compactCompilerError(errLines, runErr)
		return nil, fmt.Errorf("%s", note)
	}
	return events, nil
}

func isBenignGoCompilerInfo(line string) bool {
	return strings.Contains(line, "does not escape") ||
		strings.Contains(line, "leaking param") ||
		strings.Contains(line, "inlining call to") ||
		strings.Contains(line, "can inline ") ||
		strings.Contains(line, "cannot inline ") ||
		strings.Contains(line, "moved to heap:") ||
		strings.Contains(line, "escapes to heap") ||
		strings.Contains(line, "devirtualizing ") ||
		strings.Contains(line, "inlined ") ||
		strings.Contains(line, "inline ")
}

func compactCompilerError(errLines []string, runErr error) string {
	msg := strings.TrimSpace(strings.Join(errLines, "; "))
	if msg == "" {
		msg = runErr.Error()
	}
	if len(msg) > maxGoBuildStderrNoteBytes {
		msg = msg[:maxGoBuildStderrNoteBytes]
	}
	return msg
}

// parseGoEscapeLine parses a single line emitted by `go build -gcflags=-m` (or
// `-gcflags=-m=2`). It recognizes:
//   - `<file>:<line>:<col>: <expr> escapes to heap`
//   - `<file>:<line>:<col>: moved to heap: <sym>`
//   - `<file>:<line>:<col>: can inline <fn>[ with cost ...]`
//   - `<file>:<line>:<col>: cannot inline <fn>: <reason>`
func parseGoEscapeLine(line, worktreeRoot, modRoot string) (goEscapeEvent, bool) {
	if line == "" || line[0] == ' ' || line[0] == '\t' || line[0] == '#' || strings.HasPrefix(line, "<") {
		return goEscapeEvent{}, false
	}

	// Split "<pos>: <msg>" by finding ": " after file:line:col.
	sep := strings.Index(line, ": ")
	if sep <= 0 {
		return goEscapeEvent{}, false
	}
	posPart := line[:sep]
	msgPart := strings.TrimSpace(line[sep+2:])
	if msgPart == "" {
		return goEscapeEvent{}, false
	}

	var (
		ev goEscapeEvent
		ok bool
	)
	switch {
	case strings.HasSuffix(msgPart, "escapes to heap"):
		ev.kind = goEscapeHeap
		ev.symbol = strings.TrimSpace(strings.TrimSuffix(msgPart, "escapes to heap"))
		ev.message = msgPart
		ok = ev.symbol != ""
	case strings.HasPrefix(msgPart, "moved to heap:"):
		ev.kind = goEscapeMovedToHeap
		ev.symbol = strings.TrimSpace(strings.TrimPrefix(msgPart, "moved to heap:"))
		ev.message = msgPart
		ok = true
	case strings.HasPrefix(msgPart, "can inline "):
		ev.kind = goInlineCan
		rest := strings.TrimSpace(strings.TrimPrefix(msgPart, "can inline "))
		if idx := strings.Index(rest, " with cost "); idx >= 0 {
			rest = strings.TrimSpace(rest[:idx])
		}
		if idx := strings.Index(rest, " as: "); idx >= 0 {
			rest = strings.TrimSpace(rest[:idx])
		}
		ev.funcKey = rest
		ev.symbol = rest
		ev.message = "can inline " + rest
		ok = rest != ""
	case strings.HasPrefix(msgPart, "cannot inline "):
		ev.kind = goInlineCannot
		rest := strings.TrimSpace(strings.TrimPrefix(msgPart, "cannot inline "))
		fnName, reason, hasReason := strings.Cut(rest, ":")
		ev.funcKey = strings.TrimSpace(fnName)
		ev.symbol = ev.funcKey
		if hasReason {
			ev.message = fmt.Sprintf("cannot inline %s: %s", ev.funcKey, strings.TrimSpace(reason))
		} else {
			ev.message = "cannot inline " + ev.funcKey
		}
		ok = ev.funcKey != ""
	}
	if !ok {
		return goEscapeEvent{}, false
	}

	relPath, lineNo := parseGoToolPosWithModRoot(posPart, worktreeRoot, modRoot)
	if relPath == "" || lineNo <= 0 {
		return goEscapeEvent{}, false
	}
	ev.relPath = relPath
	ev.line = lineNo
	return ev, true
}

func parseGoToolPosWithModRoot(posn, worktreeRoot, modRoot string) (string, int) {
	posn = strings.TrimSpace(posn)
	if posn == "" {
		return "", 0
	}
	filePart := posn
	lineNo := 0
	parts := strings.Split(posn, ":")
	if len(parts) >= 3 {
		if l, err := strconvAtoiPos(parts[len(parts)-2]); err == nil {
			lineNo = l
			filePart = strings.Join(parts[:len(parts)-2], ":")
		}
	} else if len(parts) == 2 {
		if l, err := strconvAtoiPos(parts[1]); err == nil {
			lineNo = l
			filePart = parts[0]
		}
	}
	if filePart == "" {
		return "", 0
	}
	if !filepath.IsAbs(filePart) && modRoot != "" {
		filePart = filepath.Join(modRoot, filePart)
	}
	return relWorktreePath(filePart, worktreeRoot), lineNo
}

// collectChangedFuncSpans parses non-test Go files in changedGoFiles and
// returns function spans. When onlyInHunk is true, only functions overlapping
// diffHunks are returned (if diffHunks is nil, all functions are included).
func collectChangedFuncSpans(worktreeDir string, changedGoFiles []string, diffHunks map[string][]DiffHunk, onlyInHunk bool) []goFuncSpan {
	fset := token.NewFileSet()
	var spans []goFuncSpan
	for _, relPath := range changedGoFiles {
		if strings.HasSuffix(relPath, "_test.go") {
			continue
		}
		absPath := filepath.Join(worktreeDir, filepath.FromSlash(relPath))
		dir := filepath.Dir(absPath)
		name := filepath.Base(absPath)
		if match, err := build.Default.MatchFile(dir, name); err != nil || !match {
			continue
		}
		af, err := parser.ParseFile(fset, absPath, nil, 0)
		if err != nil {
			continue
		}
		initIdx := 0
		var fileSpans []goFuncSpan
		for _, decl := range af.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Name == nil || fd.Body == nil {
				continue
			}
			key := canonicalFuncDeclKey(fd)
			if key == "init" {
				key = fmt.Sprintf("init#%d", initIdx)
				initIdx++
			}
			startLine := fset.Position(fd.Pos()).Line
			endLine := fset.Position(fd.End()).Line
			inHunk := true
			if diffHunks != nil {
				inHunk = false
				for ln := startLine; ln <= endLine; ln++ {
					if IsLineInDiffHunk(diffHunks, relPath, ln) {
						inHunk = true
						break
					}
				}
			}
			if onlyInHunk && !inHunk {
				continue
			}
			fileSpans = append(fileSpans, goFuncSpan{
				relPath:   relPath,
				key:       key,
				name:      fd.Name.Name,
				startLine: startLine,
				endLine:   endLine,
				inHunk:    inHunk,
				decl:      fd,
				file:      af,
				fset:      fset,
			})
		}
		if len(fileSpans) > 0 && af.Name != nil {
			info := &types.Info{
				Types: make(map[ast.Expr]types.TypeAndValue),
				Uses:  make(map[*ast.Ident]types.Object),
			}
			cfg := types.Config{
				Importer:                 unsafeOnlyImporter{},
				Error:                    func(error) {},
				FakeImportC:              true,
				DisableUnusedImportCheck: true,
			}
			_, _ = cfg.Check(af.Name.Name, fset, []*ast.File{af}, info)
			for i := range fileSpans {
				fileSpans[i].typesInfo = info
			}
		}
		spans = append(spans, fileSpans...)
	}
	return spans
}

func canonicalFuncDeclKey(fd *ast.FuncDecl) string {
	if fd == nil || fd.Name == nil {
		return ""
	}
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	recv := formatRecvType(fd.Recv.List[0].Type)
	if recv == "" {
		return fd.Name.Name
	}
	return recv + "." + fd.Name.Name
}

func formatRecvType(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		base := formatRecvBase(t.X)
		if base == "" {
			return ""
		}
		return "(*" + base + ")"
	default:
		return formatRecvBase(t)
	}
}

func formatRecvBase(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return formatRecvBase(t.X)
	case *ast.IndexListExpr:
		return formatRecvBase(t.X)
	default:
		return ""
	}
}

func normalizeCompilerFuncKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip generic type arguments like (*Foo[go.shape.int]).Bar -> (*Foo).Bar
	for {
		open := strings.IndexByte(s, '[')
		if open < 0 {
			break
		}
		closeIdx := strings.IndexByte(s[open:], ']')
		if closeIdx < 0 {
			break
		}
		s = s[:open] + s[open+closeIdx+1:]
	}
	// Strip anonymous closure suffix (.func1, .func2.1) so escapes/inlining map
	// back cleanly when needed.
	return s
}

func pathDirSlash(rel string) string {
	idx := strings.LastIndexByte(rel, '/')
	if idx < 0 {
		return "."
	}
	return rel[:idx]
}

func findEnclosingFuncSpan(spansByFile map[string][]goFuncSpan, relPath string, line int) (goFuncSpan, bool) {
	for _, sp := range spansByFile[relPath] {
		if line >= sp.startLine && line <= sp.endLine {
			return sp, true
		}
	}
	return goFuncSpan{}, false
}

// runGoPerfLifecycleChecks runs both:
//  1. Compiler escape & inlining diff (`go build -gcflags=-m=2`) on modified
//     functions in req.DiffHunks (lazily invoking base_sha only when head_sha
//     emits escape or non-inlineable events on modified functions).
//  2. AST resource-lifecycle & taint-boundary checks on modified functions.
func runGoPerfLifecycleChecks(
	ctx context.Context,
	goBin string,
	env []string,
	headDir string,
	modGroups []goModuleGroup,
	changedGoFiles []string,
	diffHunks map[string][]DiffHunk,
	baseNorm string,
	ensureBaseDir func() (string, error),
) ([]StaticDiagnostic, []string) {
	var (
		diags    []StaticDiagnostic
		warnings []string
	)

	changedSpans := collectChangedFuncSpans(headDir, changedGoFiles, diffHunks, true)
	if len(changedSpans) == 0 {
		return nil, nil
	}

	// 1. AST resource-lifecycle & taint-boundary checks on changed functions only.
	lifecycleDiags := analyzeGoResourceLifecycle(changedSpans, diffHunks)
	diags = append(diags, lifecycleDiags...)

	// 2. Compiler escape & inlining diff on changed functions only.
	if baseNorm == "" || ctx.Err() != nil {
		return diags, warnings
	}

	spansByFile := make(map[string][]goFuncSpan)
	targetFiles := make(map[string]struct{})
	changedFuncKeys := make(map[string]map[string]struct{})
	for _, sp := range changedSpans {
		spansByFile[sp.relPath] = append(spansByFile[sp.relPath], sp)
		targetFiles[sp.relPath] = struct{}{}
		fnSet, ok := changedFuncKeys[sp.relPath]
		if !ok {
			fnSet = make(map[string]struct{})
			changedFuncKeys[sp.relPath] = fnSet
		}
		fnSet[sp.key] = struct{}{}
	}

	type modEscapeHit struct {
		mg     goModuleGroup
		events []goEscapeEvent
	}
	var (
		headHits       []modEscapeHit
		needBaseLookup bool
	)
	for _, mg := range modGroups {
		if ctx.Err() != nil {
			break
		}
		// Only build packages that contain at least one modified non-test function.
		pkgSet := make(map[string]struct{})
		for _, pkgDir := range mg.pkgDirs {
			for relFile := range targetFiles {
				if pathDirSlash(relFile) == pkgDir {
					pkgSet[pkgDir] = struct{}{}
				}
			}
		}
		if len(pkgSet) == 0 {
			continue
		}
		pkgs := sortedExistingPkgPatterns(headDir, mg.modRel, pkgSet)
		if len(pkgs) == 0 {
			continue
		}
		evs, err := runGoBuildEscapeCheck(ctx, goBin, env, headDir, mg.modRoot, pkgs, targetFiles)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("go build -gcflags=-m (%s): %v", mg.modRel, err))
			continue
		}
		// Filter head events to modified functions only.
		var scoped []goEscapeEvent
		for _, ev := range evs {
			if ev.kind == goInlineCan || ev.kind == goInlineCannot {
				ev.funcKey = normalizeCompilerFuncKey(ev.funcKey)
				if _, isChanged := changedFuncKeys[ev.relPath][ev.funcKey]; !isChanged {
					continue
				}
				scoped = append(scoped, ev)
				if ev.kind == goInlineCannot {
					needBaseLookup = true
				}
				continue
			}
			if sp, ok := findEnclosingFuncSpan(spansByFile, ev.relPath, ev.line); ok {
				ev.funcKey = sp.key
				scoped = append(scoped, ev)
				needBaseLookup = true
			}
		}
		if len(scoped) > 0 {
			headHits = append(headHits, modEscapeHit{mg: mg, events: scoped})
		}
	}

	if !needBaseLookup || ctx.Err() != nil {
		return diags, warnings
	}

	baseDir, err := ensureBaseDir()
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("base worktree unavailable for escape/inlining diff: %v", err))
		return diags, warnings
	}

	var escapeDiags []StaticDiagnostic
	for _, hit := range headHits {
		if ctx.Err() != nil {
			break
		}
		baseModRoot := joinModRoot(baseDir, hit.mg.modRel)
		if !fileExists(filepath.Join(baseModRoot, "go.mod")) {
			continue
		}
		// Restrict base build to packages containing events in headHits.
		pkgSet := make(map[string]struct{})
		for _, ev := range hit.events {
			d := pathDirSlash(ev.relPath)
			pkgSet[d] = struct{}{}
		}
		pkgs := sortedExistingPkgPatterns(baseDir, hit.mg.modRel, pkgSet)
		if len(pkgs) == 0 {
			continue
		}
		baseEvents, bErr := runGoBuildEscapeCheck(ctx, goBin, env, baseDir, baseModRoot, pkgs, targetFiles)
		if bErr != nil {
			warnings = append(warnings, fmt.Sprintf("base go build -gcflags=-m (%s): %v", hit.mg.modRel, bErr))
			continue
		}
		baseRelFiles := make([]string, 0, len(targetFiles))
		for f := range targetFiles {
			baseRelFiles = append(baseRelFiles, f)
		}
		sort.Strings(baseRelFiles)
		baseSpans := collectChangedFuncSpans(baseDir, baseRelFiles, nil, false)
		baseSpansByFile := make(map[string][]goFuncSpan)
		for _, sp := range baseSpans {
			baseSpansByFile[sp.relPath] = append(baseSpansByFile[sp.relPath], sp)
		}
		for i := range baseEvents {
			ev := &baseEvents[i]
			if ev.kind == goInlineCan || ev.kind == goInlineCannot {
				ev.funcKey = normalizeCompilerFuncKey(ev.funcKey)
			} else if sp, ok := findEnclosingFuncSpan(baseSpansByFile, ev.relPath, ev.line); ok {
				ev.funcKey = sp.key
			}
		}

		escapeDiags = append(escapeDiags, diffEscapeAndInliningEvents(hit.events, baseEvents, diffHunks)...)
	}

	escapeDiags = capEscapeDiagnostics(escapeDiags, maxGoEscapeDiagnostics)
	diags = append(diags, escapeDiags...)
	return diags, warnings
}

type escapeFingerprint struct {
	relPath string
	funcKey string
	kind    goEscapeEventKind
	symbol  string
}

type funcFileKey struct {
	relPath string
	funcKey string
}

// diffEscapeAndInliningEvents compares head_sha and base_sha compiler events
// on changed functions and emits ONLY net-new heap escapes and lost inlining.
func diffEscapeAndInliningEvents(headEvents, baseEvents []goEscapeEvent, diffHunks map[string][]DiffHunk) []StaticDiagnostic {
	baseEscapeCounts := make(map[escapeFingerprint]int)
	baseCanInline := make(map[funcFileKey]bool)
	for _, ev := range baseEvents {
		switch ev.kind {
		case goEscapeHeap, goEscapeMovedToHeap:
			if ev.funcKey == "" {
				continue
			}
			baseEscapeCounts[escapeFingerprint{
				relPath: ev.relPath,
				funcKey: ev.funcKey,
				kind:    ev.kind,
				symbol:  ev.symbol,
			}]++
		case goInlineCan:
			if ev.funcKey != "" {
				baseCanInline[funcFileKey{relPath: ev.relPath, funcKey: ev.funcKey}] = true
			}
		}
	}

	// Group head escapes by fingerprint so line-shifted pre-existing escapes are
	// subtracted cleanly while keeping in-hunk net-new duplicates.
	type indexedEvent struct {
		ev     goEscapeEvent
		inHunk bool
	}
	escGroups := make(map[escapeFingerprint][]indexedEvent)
	var escOrder []escapeFingerprint
	headCanInline := make(map[funcFileKey]bool)
	headCannotInline := make(map[funcFileKey]goEscapeEvent)

	for _, ev := range headEvents {
		switch ev.kind {
		case goEscapeHeap, goEscapeMovedToHeap:
			if ev.funcKey == "" {
				continue
			}
			fp := escapeFingerprint{
				relPath: ev.relPath,
				funcKey: ev.funcKey,
				kind:    ev.kind,
				symbol:  ev.symbol,
			}
			if _, ok := escGroups[fp]; !ok {
				escOrder = append(escOrder, fp)
			}
			inHunk := diffHunks != nil && IsLineInDiffHunk(diffHunks, ev.relPath, ev.line)
			escGroups[fp] = append(escGroups[fp], indexedEvent{ev: ev, inHunk: inHunk})
		case goInlineCan:
			if ev.funcKey != "" {
				headCanInline[funcFileKey{relPath: ev.relPath, funcKey: ev.funcKey}] = true
			}
		case goInlineCannot:
			if ev.funcKey != "" {
				headCannotInline[funcFileKey{relPath: ev.relPath, funcKey: ev.funcKey}] = ev
			}
		}
	}

	var diags []StaticDiagnostic
	for _, fp := range escOrder {
		items := escGroups[fp]
		sup := baseEscapeCounts[fp]
		if sup >= len(items) {
			continue
		}
		if sup > 0 {
			sort.SliceStable(items, func(i, j int) bool {
				return !items[i].inHunk && items[j].inHunk
			})
			items = items[sup:]
		}
		for _, it := range items {
			ev := it.ev
			rule := "heap-escape"
			if ev.kind == goEscapeMovedToHeap {
				rule = "moved-to-heap"
			}
			diags = append(diags, StaticDiagnostic{
				Analyzer:   goEscapeAnalyzerName,
				Path:       ev.relPath,
				Line:       ev.line,
				Severity:   "medium",
				Category:   "performance",
				Rule:       rule,
				Title:      fmt.Sprintf("Net-new heap escape in %s", ev.funcKey),
				Message:    fmt.Sprintf("Net-new compiler escape in %s (absent at base_sha): %s", ev.funcKey, ev.message),
				InDiffHunk: it.inHunk,
			})
		}
	}

	// Report lost inlining only for functions that were `can inline` at base_sha
	// and are no longer `can inline` at head_sha.
	var lostKeys []funcFileKey
	for fk := range baseCanInline {
		if headCanInline[fk] {
			continue
		}
		if _, hasHeadEvent := headCannotInline[fk]; hasHeadEvent {
			lostKeys = append(lostKeys, fk)
		}
	}
	sort.Slice(lostKeys, func(i, j int) bool {
		if lostKeys[i].relPath != lostKeys[j].relPath {
			return lostKeys[i].relPath < lostKeys[j].relPath
		}
		return lostKeys[i].funcKey < lostKeys[j].funcKey
	})
	for _, fk := range lostKeys {
		ev := headCannotInline[fk]
		inHunk := diffHunks != nil && IsLineInDiffHunk(diffHunks, ev.relPath, ev.line)
		diags = append(diags, StaticDiagnostic{
			Analyzer:   goEscapeAnalyzerName,
			Path:       ev.relPath,
			Line:       ev.line,
			Severity:   "medium",
			Category:   "performance",
			Rule:       "lost-inlining",
			Title:      fmt.Sprintf("Lost inlining on %s", fk.funcKey),
			Message:    fmt.Sprintf("Function %s was inlineable at base_sha but is no longer inlineable at head_sha: %s", fk.funcKey, ev.message),
			InDiffHunk: inHunk,
		})
	}

	return diags
}

func capEscapeDiagnostics(diags []StaticDiagnostic, limit int) []StaticDiagnostic {
	if len(diags) == 0 {
		return nil
	}
	slices.SortFunc(diags, func(a, b StaticDiagnostic) int {
		if a.InDiffHunk != b.InDiffHunk {
			if a.InDiffHunk {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.Rule, b.Rule); c != 0 {
			return c
		}
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return strings.Compare(a.Message, b.Message)
	})
	if limit > 0 && len(diags) > limit {
		return diags[:limit]
	}
	return diags
}

// --- AST Resource-Lifecycle & Taint-Boundary Checks ---

type resourceAcquire struct {
	mapKey      string // scope-qualified key in held/locked maps (e.g. "f#2" or "f")
	key         string // receiver expr (for mutex/acquire) or var name (for Open/Acquire return)
	varName     string // non-empty when bound to a returned variable (ownership-transferable)
	errVarName  string // non-empty for `res, err := Open(...)`
	acquireKind string // "Lock", "RLock", "Open", "Acquire"
	releaseKind string // "Unlock", "RUnlock", "Close", "Release"
	isMutex     bool
	line        int
	reported    bool
}

func (a *resourceAcquire) heldKey() string {
	if a == nil {
		return ""
	}
	if a.mapKey != "" {
		return a.mapKey
	}
	return a.key
}

type breakFrame struct {
	labels    []string
	isLoop    bool
	breaks    []branchState
	continues []branchState
}

type lifecycleChecker struct {
	span      goFuncSpan
	diffHunks map[string][]DiffHunk
	diags     []StaticDiagnostic
	reported  map[string]struct{}

	// Integer/wire parameters and simple local aliases for unbounded alloc checks.
	taintedVars map[string]string // varName -> origin label
	// Named return result identifiers for resolving bare `return` ownership transfers.
	namedReturns map[string]bool
	// Lexical binding IDs for keeping shadowed resource variables distinct.
	nextBindingID int
	varBindingID  map[string]int
	// Active loop/switch/select frames for break/continue propagation.
	breakStack []breakFrame

	// Quiet mode evaluates deferred closures for guaranteed release paths without
	// emitting diagnostics or mutating caller state.
	quiet          bool
	quietSawReturn bool
	quietStillHeld map[string]bool

	// Suppress diagnostic emission during loop back-edge reconciliation passes
	// while keeping cap, taint, and synchronous IIFE state tracking active.
	suppressDiags bool

	// Synchronous IIFE tracking: when analyzing an immediately invoked closure,
	// collect return-path states so callers see released/acquired captured
	// resources and invalidated caps across all exiting paths.
	syncIIFE              bool
	syncOrigNextBindingID int
	syncReturns           []branchState
}

func analyzeGoResourceLifecycle(changedSpans []goFuncSpan, diffHunks map[string][]DiffHunk) []StaticDiagnostic {
	var all []StaticDiagnostic
	for _, sp := range changedSpans {
		if sp.decl == nil || sp.decl.Body == nil {
			continue
		}
		lc := &lifecycleChecker{
			span:         sp,
			diffHunks:    diffHunks,
			reported:     make(map[string]struct{}),
			taintedVars:  collectTaintedSizeParams(sp.decl),
			namedReturns: collectNamedReturns(sp.decl),
		}
		initHeld := make(map[string]*resourceAcquire)
		initLocked := make(map[string]*resourceAcquire)
		initCapped := make(map[string]bool)

		endHeld, _, _, endDeferred, exits := lc.walkBlockWithDeclared(sp.decl.Body, initHeld, initLocked, initCapped, nil, collectFuncDeclDeclared(sp.decl))
		// Flag mutex/resource leaks that fall off the end of the function body
		// without an explicit return or release.
		if !exits {
			for _, acq := range sortedAcquires(endHeld) {
				if endDeferred[acq.heldKey()] == acq.releaseKind {
					continue
				}
				lc.emitLeak(acq, sp.endLine, "function exits")
			}
		}
		all = append(all, lc.diags...)
	}

	sortStaticDiagnostics(all)
	if len(all) > maxGoLifecycleDiagnostics {
		all = all[:maxGoLifecycleDiagnostics]
	}
	return all
}

func (lc *lifecycleChecker) emit(d StaticDiagnostic) {
	if lc.quiet || lc.suppressDiags {
		return
	}
	key := fmt.Sprintf("%s:%d:%s:%s", d.Path, d.Line, d.Rule, d.Message)
	if _, dup := lc.reported[key]; dup {
		return
	}
	lc.reported[key] = struct{}{}
	d.Analyzer = goLifecycleAnalyzerName
	d.InDiffHunk = lc.diffHunks != nil && IsLineInDiffHunk(lc.diffHunks, d.Path, d.Line)
	lc.diags = append(lc.diags, d)
}

func (lc *lifecycleChecker) recordHeldAcquire(held map[string]*resourceAcquire, acq *resourceAcquire, line int) {
	if acq == nil {
		return
	}
	key := acq.heldKey()
	if prev, exists := held[key]; exists && prev != acq {
		lc.emitLeak(prev, line, "reassignment")
	}
	held[key] = acq
}

func (lc *lifecycleChecker) emitLeak(acq *resourceAcquire, leakLine int, reason string) {
	if lc.quiet || lc.suppressDiags || acq == nil || acq.reported {
		return
	}
	acq.reported = true
	category := "bug"
	severity := "medium"
	if acq.isMutex {
		category = "concurrency"
		severity = "high"
	}
	lc.emit(StaticDiagnostic{
		Path:     lc.span.relPath,
		Line:     leakLine,
		Severity: severity,
		Category: category,
		Rule:     "resource-leak-early-return",
		Title:    fmt.Sprintf("Unreleased %s (%s) on %s", acq.acquireKind, acq.key, reason),
		Message:  fmt.Sprintf("%s acquired at line %d on %q is not released with %s() before %s at line %d (consider defer).", acq.acquireKind, acq.line, acq.key, acq.releaseKind, reason, leakLine),
	})
}

func cloneAcquireMap(src map[string]*resourceAcquire) map[string]*resourceAcquire {
	dst := make(map[string]*resourceAcquire, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneBoolMap(src map[string]bool) map[string]bool {
	dst := make(map[string]bool, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func mergeTaintMaps(maps ...map[string]string) map[string]string {
	merged := make(map[string]string)
	for _, m := range maps {
		for k, v := range m {
			if _, exists := merged[k]; !exists {
				merged[k] = v
			}
		}
	}
	return merged
}

func replaceAcquireMap(dst, src map[string]*resourceAcquire) {
	if dst == nil {
		return
	}
	clear(dst)
	for k, v := range src {
		dst[k] = v
	}
}

func replaceBoolMap(dst, src map[string]bool) {
	if dst == nil {
		return
	}
	clear(dst)
	for k, v := range src {
		dst[k] = v
	}
}

func cloneIntMap(src map[string]int) map[string]int {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]int, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneDeferredMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func applyDeferredReleases(held, locked map[string]*resourceAcquire, deferred map[string]string) {
	for key, relKind := range deferred {
		if acq, exists := held[key]; exists && acq.releaseKind == relKind {
			delete(held, key)
		}
		if acq, exists := locked[key]; exists && acq.releaseKind == relKind {
			delete(locked, key)
		}
	}
}

func sortedAcquires(m map[string]*resourceAcquire) []*resourceAcquire {
	out := make([]*resourceAcquire, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].line != out[j].line {
			return out[i].line < out[j].line
		}
		if out[i].key != out[j].key {
			return out[i].key < out[j].key
		}
		return out[i].heldKey() < out[j].heldKey()
	})
	return out
}

func (lc *lifecycleChecker) pushBreakFrame(labels []string, isLoop bool) int {
	idx := len(lc.breakStack)
	lc.breakStack = append(lc.breakStack, breakFrame{
		labels: labels,
		isLoop: isLoop,
	})
	return idx
}

func (lc *lifecycleChecker) popBreakFrame(idx int) breakFrame {
	frame := lc.breakStack[idx]
	lc.breakStack = lc.breakStack[:idx]
	return frame
}

func (lc *lifecycleChecker) findBreakTarget(label *ast.Ident, loopOnly bool) *breakFrame {
	for i := len(lc.breakStack) - 1; i >= 0; i-- {
		fr := &lc.breakStack[i]
		if loopOnly && !fr.isLoop {
			continue
		}
		if label == nil {
			return fr
		}
		for _, l := range fr.labels {
			if l == label.Name {
				return fr
			}
		}
	}
	return nil
}

type varScopeSnapshot struct {
	hadCapped    bool
	cappedVal    bool
	hadTaint     bool
	taintVal     string
	hadBindingID bool
	bindingIDVal int
}

type bindingUpdate struct {
	name      string
	setCapped bool
	delCapped bool
	setTaint  bool
	delTaint  bool
	taintOrig string
}

func (lc *lifecycleChecker) resolveResourceKey(key string) string {
	if len(lc.varBindingID) == 0 || key == "" {
		return key
	}
	if id, ok := lc.varBindingID[key]; ok && id > 0 {
		return fmt.Sprintf("%s#%d", key, id)
	}
	if dot := strings.IndexByte(key, '.'); dot > 0 {
		root := key[:dot]
		if id, ok := lc.varBindingID[root]; ok && id > 0 {
			return fmt.Sprintf("%s#%d%s", root, id, key[dot:])
		}
	}
	return key
}

func (lc *lifecycleChecker) bindNewVar(name string) {
	if name == "" || name == "_" {
		return
	}
	if lc.varBindingID == nil {
		lc.varBindingID = make(map[string]int)
	}
	lc.nextBindingID++
	lc.varBindingID[name] = lc.nextBindingID
}

// bindFuncLitParams introduces fresh binding IDs for a function literal's
// parameters and named return values, removing them from capped (when non-nil)
// and returning the set of shadowed identifier names.
func (lc *lifecycleChecker) bindFuncLitParams(ft *ast.FuncType, capped map[string]bool) map[string]bool {
	if ft == nil {
		return nil
	}
	var shadowed map[string]bool
	bindList := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			for _, name := range field.Names {
				if name == nil || name.Name == "_" || name.Name == "" {
					continue
				}
				if shadowed == nil {
					shadowed = make(map[string]bool)
				}
				shadowed[name.Name] = true
				if capped != nil {
					delete(capped, name.Name)
				}
				lc.bindNewVar(name.Name)
			}
		}
	}
	bindList(ft.Params)
	bindList(ft.Results)
	return shadowed
}

func isLocalBindingKey(mapKey string, origNextBindingID int) bool {
	if mapKey == "" {
		return false
	}
	root := mapKey
	if dot := strings.IndexByte(root, '.'); dot >= 0 {
		root = root[:dot]
	}
	hash := strings.LastIndexByte(root, '#')
	if hash < 0 || hash+1 >= len(root) {
		return false
	}
	id, err := strconv.Atoi(root[hash+1:])
	return err == nil && id > origNextBindingID
}

func (lc *lifecycleChecker) captureVarShadow(names []string, capped map[string]bool) map[string]varScopeSnapshot {
	if len(names) == 0 {
		return nil
	}
	var shadow map[string]varScopeSnapshot
	for _, name := range names {
		if name == "" || name == "_" {
			continue
		}
		if shadow == nil {
			shadow = make(map[string]varScopeSnapshot, len(names))
		}
		if _, exists := shadow[name]; exists {
			continue
		}
		bVal, hadBinding := lc.varBindingID[name]
		snap := varScopeSnapshot{
			hadBindingID: hadBinding,
			bindingIDVal: bVal,
		}
		if !lc.quiet {
			snap.taintVal, snap.hadTaint = lc.taintedVars[name]
			snap.cappedVal, snap.hadCapped = capped[name]
		}
		shadow[name] = snap
	}
	return shadow
}

func (lc *lifecycleChecker) captureStmtShadow(stmt ast.Stmt, capped map[string]bool) map[string]varScopeSnapshot {
	if stmt == nil {
		return nil
	}
	var names []string
	switch s := stmt.(type) {
	case *ast.AssignStmt:
		if s.Tok == token.DEFINE {
			for _, lhs := range s.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" && id.Name != "" {
					names = append(names, id.Name)
				}
			}
		}
	case *ast.DeclStmt:
		if gd, ok := s.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
			for _, spec := range gd.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, id := range vs.Names {
						if id != nil && id.Name != "_" && id.Name != "" {
							names = append(names, id.Name)
						}
					}
				}
			}
		}
	}
	return lc.captureVarShadow(names, capped)
}

func rangeTargetNames(s *ast.RangeStmt) []string {
	if s == nil || s.Tok == token.ILLEGAL {
		return nil
	}
	var names []string
	for _, expr := range []ast.Expr{s.Key, s.Value} {
		if id, ok := unwrapParens(expr).(*ast.Ident); ok && id.Name != "" && id.Name != "_" {
			names = append(names, id.Name)
		}
	}
	return names
}

func (lc *lifecycleChecker) captureRangeShadow(s *ast.RangeStmt, capped map[string]bool) map[string]varScopeSnapshot {
	if s == nil || s.Tok != token.DEFINE {
		return nil
	}
	return lc.captureVarShadow(rangeTargetNames(s), capped)
}

func (lc *lifecycleChecker) applyRangeBindings(s *ast.RangeStmt, capped map[string]bool) {
	if s == nil || s.Tok == token.ILLEGAL {
		return
	}
	for _, name := range rangeTargetNames(s) {
		if !lc.quiet && capped != nil {
			delete(capped, name)
		}
		if s.Tok == token.DEFINE {
			if !lc.quiet {
				delete(lc.taintedVars, name)
			}
			lc.bindNewVar(name)
		}
	}
}

func restoreShadowTaint(shadow map[string]varScopeSnapshot, taint map[string]string) map[string]string {
	for name, snap := range shadow {
		if snap.hadTaint {
			if taint == nil {
				taint = make(map[string]string)
			}
			taint[name] = snap.taintVal
		} else if taint != nil {
			delete(taint, name)
		}
	}
	return taint
}

func (lc *lifecycleChecker) restoreShadowCappedOnly(shadow map[string]varScopeSnapshot, capped map[string]bool) {
	if capped == nil {
		return
	}
	for name, snap := range shadow {
		if snap.hadCapped {
			capped[name] = snap.cappedVal
		} else {
			delete(capped, name)
		}
	}
}

func (lc *lifecycleChecker) restoreShadow(shadow map[string]varScopeSnapshot, capped map[string]bool) {
	for name, snap := range shadow {
		if snap.hadBindingID {
			if lc.varBindingID == nil {
				lc.varBindingID = make(map[string]int)
			}
			lc.varBindingID[name] = snap.bindingIDVal
		} else {
			delete(lc.varBindingID, name)
		}
		if lc.quiet {
			continue
		}
		if snap.hadCapped {
			capped[name] = snap.cappedVal
		} else {
			delete(capped, name)
		}
		if snap.hadTaint {
			lc.taintedVars[name] = snap.taintVal
		} else {
			delete(lc.taintedVars, name)
		}
	}
}

func collectFieldListNames(dst map[string]bool, fl *ast.FieldList) map[string]bool {
	if fl == nil {
		return dst
	}
	for _, field := range fl.List {
		for _, name := range field.Names {
			if name == nil || name.Name == "_" || name.Name == "" {
				continue
			}
			if dst == nil {
				dst = make(map[string]bool)
			}
			dst[name.Name] = true
		}
	}
	return dst
}

func collectFuncDeclDeclared(decl *ast.FuncDecl) map[string]bool {
	if decl == nil {
		return nil
	}
	var declared map[string]bool
	declared = collectFieldListNames(declared, decl.Recv)
	if decl.Type != nil {
		declared = collectFieldListNames(declared, decl.Type.Params)
		declared = collectFieldListNames(declared, decl.Type.Results)
	}
	return declared
}

func (lc *lifecycleChecker) walkBlock(
	block *ast.BlockStmt,
	held map[string]*resourceAcquire,
	locked map[string]*resourceAcquire,
	capped map[string]bool,
	deferred map[string]string,
) (map[string]*resourceAcquire, map[string]*resourceAcquire, map[string]bool, map[string]string, bool) {
	return lc.walkBlockWithDeclared(block, held, locked, capped, deferred, nil)
}

func (lc *lifecycleChecker) walkBlockWithDeclared(
	block *ast.BlockStmt,
	held map[string]*resourceAcquire,
	locked map[string]*resourceAcquire,
	capped map[string]bool,
	deferred map[string]string,
	initialDeclared map[string]bool,
) (map[string]*resourceAcquire, map[string]*resourceAcquire, map[string]bool, map[string]string, bool) {
	if block == nil {
		return held, locked, capped, deferred, false
	}
	curHeld, curLocked, curCapped, curDeferred, exits, _ := lc.walkStmtsWithAcqDeclared(block.List, held, locked, capped, deferred, true, initialDeclared)
	return curHeld, curLocked, curCapped, curDeferred, exits
}

func (lc *lifecycleChecker) walkStmts(
	stmts []ast.Stmt,
	held map[string]*resourceAcquire,
	locked map[string]*resourceAcquire,
	capped map[string]bool,
	deferred map[string]string,
	restoreOnExit bool,
) (map[string]*resourceAcquire, map[string]*resourceAcquire, map[string]bool, map[string]string, bool) {
	curHeld, curLocked, curCapped, curDeferred, exits, _ := lc.walkStmtsWithAcq(stmts, held, locked, capped, deferred, restoreOnExit)
	return curHeld, curLocked, curCapped, curDeferred, exits
}

func (lc *lifecycleChecker) walkStmtsWithAcq(
	stmts []ast.Stmt,
	held map[string]*resourceAcquire,
	locked map[string]*resourceAcquire,
	capped map[string]bool,
	deferred map[string]string,
	restoreOnExit bool,
) (map[string]*resourceAcquire, map[string]*resourceAcquire, map[string]bool, map[string]string, bool, *resourceAcquire) {
	return lc.walkStmtsWithAcqDeclared(stmts, held, locked, capped, deferred, restoreOnExit, nil)
}

func (lc *lifecycleChecker) walkStmtsWithAcqDeclared(
	stmts []ast.Stmt,
	held map[string]*resourceAcquire,
	locked map[string]*resourceAcquire,
	capped map[string]bool,
	deferred map[string]string,
	restoreOnExit bool,
	initialDeclared map[string]bool,
) (map[string]*resourceAcquire, map[string]*resourceAcquire, map[string]bool, map[string]string, bool, *resourceAcquire) {
	curHeld := cloneAcquireMap(held)
	curLocked := cloneAcquireMap(locked)
	curCapped := cloneBoolMap(capped)
	curDeferred := cloneDeferredMap(deferred)
	recordDefer := func(key, relKind string) {
		if key == "" || relKind == "" {
			return
		}
		if curDeferred == nil {
			curDeferred = make(map[string]string)
		}
		curDeferred[key] = relKind
	}
	var shadowed map[string]varScopeSnapshot
	declaredInBlock := cloneBoolMap(initialDeclared)
	saveShadow := func(name string) {
		if !restoreOnExit || name == "" || name == "_" || declaredInBlock[name] {
			return
		}
		if shadowed == nil {
			shadowed = make(map[string]varScopeSnapshot)
		}
		if _, exists := shadowed[name]; exists {
			return
		}
		bVal, hadBinding := lc.varBindingID[name]
		snap := varScopeSnapshot{
			hadBindingID: hadBinding,
			bindingIDVal: bVal,
		}
		if !lc.quiet {
			snap.taintVal, snap.hadTaint = lc.taintedVars[name]
			snap.cappedVal, snap.hadCapped = curCapped[name]
		}
		shadowed[name] = snap
	}
	declareBinding := func(name string) {
		if name == "" || name == "_" {
			return
		}
		if declaredInBlock == nil {
			declaredInBlock = make(map[string]bool)
		}
		if declaredInBlock[name] {
			return
		}
		declaredInBlock[name] = true
		lc.bindNewVar(name)
	}
	retStart := len(lc.syncReturns)
	if restoreOnExit {
		defer func() {
			if lc.syncIIFE && len(shadowed) > 0 {
				for i := retStart; i < len(lc.syncReturns); i++ {
					lc.restoreShadowCappedOnly(shadowed, lc.syncReturns[i].capped)
					lc.syncReturns[i].taint = restoreShadowTaint(shadowed, lc.syncReturns[i].taint)
				}
			}
			lc.restoreShadow(shadowed, curCapped)
		}()
	}
	var lastAssignAcq *resourceAcquire

	for _, stmt := range stmts {
		var labels []string
		for {
			ls, ok := stmt.(*ast.LabeledStmt)
			if !ok {
				break
			}
			labels = append(labels, ls.Label.Name)
			stmt = ls.Stmt
		}
		stmtLine := lc.span.fset.Position(stmt.Pos()).Line
		switch s := stmt.(type) {
		case *ast.DeferStmt:
			// Inspect synchronously evaluated function/receiver and arguments
			// against the incoming state before applying deferred-release handling.
			if s.Call != nil {
				lc.checkExprsInStmt(s.Call.Fun, curHeld, curLocked, curCapped)
				for _, arg := range s.Call.Args {
					lc.checkExprsInStmt(arg, curHeld, curLocked, curCapped)
				}
			}
			// Defer protects subsequent returns from leak reports, while keeping
			// mutexes locked until function exit for blocking-op checks.
			// Inside a synchronous IIFE, also track registered deferred releases
			// per path so closure exit applies them before updating caller state.
			if key, relKind, ok := lc.matchReleaseCall(s.Call); ok {
				if acq, exists := curHeld[key]; exists && acq.releaseKind == relKind {
					delete(curHeld, key)
				}
				if lc.syncIIFE {
					recordDefer(key, relKind)
				}
			} else if s.Call != nil {
				if fl, ok := s.Call.Fun.(*ast.FuncLit); ok && fl.Body != nil {
					candidates := curHeld
					if lc.syncIIFE && len(curLocked) > 0 {
						candidates = cloneAcquireMap(curHeld)
						for k, acq := range curLocked {
							if _, exists := candidates[k]; !exists {
								candidates[k] = acq
							}
						}
					}
					for key, relKind := range lc.deferredClosureReleases(fl, candidates) {
						// Deferred closures capture variables by reference and read them at
						// execution time, so keep the acquisition in curHeld to catch
						// reassignment before exit; suppress the exit/return leak only when
						// the binding remains protected by this defer.
						recordDefer(key, relKind)
					}
				}
			}
			lastAssignAcq = nil

		case *ast.ReturnStmt:
			if lc.quiet {
				lc.quietSawReturn = true
				for _, retExpr := range s.Results {
					lc.releaseFromExpr(retExpr, curHeld, curLocked)
				}
				for k, acq := range curHeld {
					if curDeferred[k] == acq.releaseKind {
						continue
					}
					lc.quietStillHeld[k] = true
				}
				return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
			}
			lc.checkExprsInStmt(s, curHeld, curLocked, curCapped)
			for _, retExpr := range s.Results {
				lc.releaseFromExpr(retExpr, curHeld, curLocked)
			}
			for _, acq := range sortedAcquires(curHeld) {
				if lc.syncIIFE && !isLocalBindingKey(acq.heldKey(), lc.syncOrigNextBindingID) {
					continue
				}
				if curDeferred[acq.heldKey()] == acq.releaseKind {
					continue
				}
				if acq.varName != "" && lc.returnExprsTransferResource(s.Results, acq) {
					continue
				}
				if len(s.Results) == 0 && acq.varName != "" && lc.namedReturns[acq.varName] && lc.resolveResourceKey(acq.varName) == acq.heldKey() {
					continue
				}
				lc.emitLeak(acq, stmtLine, "early return")
			}
			if lc.syncIIFE {
				retHeld := cloneAcquireMap(curHeld)
				retLocked := cloneAcquireMap(curLocked)
				applyDeferredReleases(retHeld, retLocked, curDeferred)
				lc.syncReturns = append(lc.syncReturns, branchState{
					held:   retHeld,
					locked: retLocked,
					capped: cloneBoolMap(curCapped),
					taint:  cloneStringMap(lc.taintedVars),
				})
			}
			return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq

		case *ast.ExprStmt:
			if key, relKind, ok := lc.matchReleaseCall(asCallExpr(s.X)); ok {
				if acq, exists := curHeld[key]; exists && acq.releaseKind == relKind {
					delete(curHeld, key)
				}
				if acq, exists := curLocked[key]; exists && acq.releaseKind == relKind {
					delete(curLocked, key)
				}
				lastAssignAcq = nil
				continue
			}
			if acq, ok := lc.matchCallAcquire(asCallExpr(s.X), stmtLine); ok {
				if acq.isMutex && len(curLocked) > 0 {
					lc.emitBlockingOp(stmtLine, curLocked, fmt.Sprintf("nested %s.%s()", acq.key, acq.acquireKind), "high")
				}
				curHeld[acq.heldKey()] = acq
				if acq.isMutex {
					curLocked[acq.heldKey()] = acq
				}
				lastAssignAcq = nil
				continue
			}
			lc.checkExprsInStmt(s, curHeld, curLocked, curCapped)
			lc.releaseFromExpr(s.X, curHeld, curLocked)
			lastAssignAcq = nil

		case *ast.AssignStmt:
			// Inspect all RHS expressions and LHS index/selector subexpressions
			// against the incoming state before applying assignment updates.
			lc.checkExprsInStmt(s, curHeld, curLocked, curCapped)
			if s.Tok == token.DEFINE {
				for _, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						saveShadow(id.Name)
					}
				}
			}
			// Detect simple tainted aliases (e.g. n := size, length := int(hdr.Len))
			// and wire-decoded integer sizes (binary.*Endian.Uint*).
			lc.recordAssignTaints(s, curCapped, declaredInBlock)
			// Release any resources closed on the RHS against outer bindings
			// before newly defined LHS identifiers enter scope.
			for _, rhs := range s.Rhs {
				lc.releaseFromExpr(rhs, curHeld, curLocked)
			}
			if s.Tok == token.DEFINE {
				for _, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						declareBinding(id.Name)
					}
				}
			}
			if acq, ok := lc.matchAssignAcquire(s, stmtLine); ok {
				lc.recordHeldAcquire(curHeld, acq, stmtLine)
				lastAssignAcq = acq
				continue
			}
			lastAssignAcq = nil

		case *ast.DeclStmt:
			lastAssignAcq = lc.checkDeclStmt(s, curHeld, curLocked, curCapped, saveShadow, declareBinding)

		case *ast.SendStmt:
			if len(curLocked) > 0 {
				lc.emitBlockingOp(stmtLine, curLocked, "blocking channel send (<-)", "high")
			}
			lc.checkExprsInStmt(s, curHeld, curLocked, curCapped)
			lastAssignAcq = nil

		case *ast.IncDecStmt:
			lc.checkExprsInStmt(s.X, curHeld, curLocked, curCapped)
			if !lc.quiet {
				if id, ok := unwrapParens(s.X).(*ast.Ident); ok && id.Name != "_" && id.Name != "" {
					delete(curCapped, id.Name)
				}
			}
			lastAssignAcq = nil

		case *ast.IfStmt:
			var initShadow map[string]varScopeSnapshot
			if s.Init != nil {
				initShadow = lc.captureStmtShadow(s.Init, curCapped)
				var initExits bool
				var initAcq *resourceAcquire
				curHeld, curLocked, curCapped, curDeferred, initExits, initAcq = lc.walkStmtsWithAcq([]ast.Stmt{s.Init}, curHeld, curLocked, curCapped, curDeferred, false)
				if initExits {
					lc.restoreShadow(initShadow, curCapped)
					return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
				}
				if initAcq != nil {
					lastAssignAcq = initAcq
				}
			}
			lc.checkExprsInStmt(s.Cond, curHeld, curLocked, curCapped)
			// Apply synchronous releases evaluated unconditionally in s.Cond
			// (e.g. `if f.Close() != nil`) before cloning branch states.
			lc.releaseFromExpr(s.Cond, curHeld, curLocked)

			thenHeld := cloneAcquireMap(curHeld)
			thenLocked := cloneAcquireMap(curLocked)
			thenCapped := cloneBoolMap(curCapped)
			thenDeferred := cloneDeferredMap(curDeferred)
			baseTaint := cloneStringMap(lc.taintedVars)
			lc.releaseFromCondForBranch(s.Cond, true, thenHeld, thenLocked)

			// Skip reporting leak for `f, err := Open(...); if err != nil { return ... }`.
			if lastAssignAcq != nil && lastAssignAcq.errVarName != "" && isErrNotNilCond(s.Cond, lastAssignAcq.errVarName) {
				delete(thenHeld, lastAssignAcq.heldKey())
			}
			lc.applyPositiveCapGuards(s.Cond, thenCapped)
			lc.applyNegativeCapGuards(s.Cond, curCapped, false)

			thenHeld, thenLocked, thenCapped, thenDeferred, thenExits := lc.walkBlock(s.Body, thenHeld, thenLocked, thenCapped, thenDeferred)
			thenTaint := cloneStringMap(lc.taintedVars)

			var (
				elseHeld     = cloneAcquireMap(curHeld)
				elseLocked   = cloneAcquireMap(curLocked)
				elseCapped   = cloneBoolMap(curCapped)
				elseDeferred = cloneDeferredMap(curDeferred)
				elseExits    bool
			)
			lc.taintedVars = cloneStringMap(baseTaint)
			lc.releaseFromCondForBranch(s.Cond, false, elseHeld, elseLocked)
			if s.Else != nil {
				lc.applyNegativeCapGuards(s.Cond, elseCapped, true)
				if eb, ok := s.Else.(*ast.BlockStmt); ok {
					elseHeld, elseLocked, elseCapped, elseDeferred, elseExits = lc.walkBlock(eb, elseHeld, elseLocked, elseCapped, elseDeferred)
				} else {
					wrap := &ast.BlockStmt{List: []ast.Stmt{s.Else}}
					elseHeld, elseLocked, elseCapped, elseDeferred, elseExits = lc.walkBlock(wrap, elseHeld, elseLocked, elseCapped, elseDeferred)
				}
			}
			elseTaint := cloneStringMap(lc.taintedVars)

			// If a branch explicitly unlocked a lock or invalidated a cap on all
			// surviving paths, replace state with the sole surviving branch's state.
			if thenExits && elseExits {
				lc.taintedVars = baseTaint
				lc.restoreShadow(initShadow, curCapped)
				return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
			} else if thenExits {
				lc.taintedVars = elseTaint
				curHeld = elseHeld
				curLocked = elseLocked
				curDeferred = elseDeferred
				// Propagate early-return upper-bound guard into the continuation:
				// `if n > max { return err }` guarantees `n` is capped afterwards.
				if s.Else == nil {
					lc.applyNegativeCapGuards(s.Cond, elseCapped, true)
				}
				curCapped = cloneBoolMap(elseCapped)
			} else if elseExits {
				lc.taintedVars = thenTaint
				curHeld = thenHeld
				curLocked = thenLocked
				curDeferred = thenDeferred
				curCapped = cloneBoolMap(thenCapped)
			} else if s.Else != nil {
				lc.taintedVars = mergeTaintMaps(thenTaint, elseTaint)
				curHeld, curLocked, curCapped, curDeferred = mergeBranchStates([]branchState{
					{held: thenHeld, locked: thenLocked, capped: thenCapped, deferred: thenDeferred},
					{held: elseHeld, locked: elseLocked, capped: elseCapped, deferred: elseDeferred},
				})
			} else {
				// No else branch: merge surviving then path with false-condition state.
				lc.taintedVars = mergeTaintMaps(thenTaint, elseTaint)
				curHeld, curLocked, curCapped, curDeferred = mergeBranchStates([]branchState{
					{held: thenHeld, locked: thenLocked, capped: thenCapped, deferred: thenDeferred},
					{held: elseHeld, locked: elseLocked, capped: elseCapped, deferred: elseDeferred},
				})
			}
			lc.restoreShadow(initShadow, curCapped)
			lastAssignAcq = nil

		case *ast.SelectStmt:
			hasDefault := selectHasDefault(s)
			if s.Body != nil {
				frameIdx := lc.pushBreakFrame(labels, false)
				clauses := make([]*ast.CommClause, 0, len(s.Body.List))
				for _, clause := range s.Body.List {
					if cc, ok := clause.(*ast.CommClause); ok {
						clauses = append(clauses, cc)
					}
				}
				// Pass 1: Go evaluates every channel operand and send value in
				// source order before choosing a case or blocking on the select.
				commonHeld := cloneAcquireMap(curHeld)
				commonLocked := cloneAcquireMap(curLocked)
				commonCapped := cloneBoolMap(curCapped)
				commonDeferred := cloneDeferredMap(curDeferred)
				for _, cc := range clauses {
					if cc.Comm != nil {
						lc.checkSelectCommOperands(cc.Comm, commonHeld, commonLocked, commonCapped)
					}
				}
				// Pass 2: analyze blocking checks, receive assignments, and clause
				// bodies starting from clones of the shared post-operand state.
				commonTaint := cloneStringMap(lc.taintedVars)
				var surviving []branchState
				var survivingTaints []map[string]string
				for _, cc := range clauses {
					clauseHeld := cloneAcquireMap(commonHeld)
					clauseLocked := cloneAcquireMap(commonLocked)
					clauseCapped := cloneBoolMap(commonCapped)
					clauseDeferred := cloneDeferredMap(commonDeferred)
					lc.taintedVars = cloneStringMap(commonTaint)
					var commShadow map[string]varScopeSnapshot
					var commDeclared map[string]bool
					if cc.Comm != nil {
						if !hasDefault && len(commonLocked) > 0 {
							lc.checkSelectCommBlocking(cc.Comm, commonLocked)
						}
						if as, ok := cc.Comm.(*ast.AssignStmt); ok {
							commShadow, commDeclared = lc.applySelectCommAssign(as, clauseCapped)
						}
					}
					clauseRetStart := len(lc.syncReturns)
					breakStart := len(lc.breakStack[frameIdx].breaks)
					cHeld, cLocked, cCapped, cDeferred, cExits := lc.walkBlockWithDeclared(&ast.BlockStmt{List: cc.Body}, clauseHeld, clauseLocked, clauseCapped, clauseDeferred, commDeclared)
					if len(commShadow) > 0 {
						if lc.syncIIFE {
							for i := clauseRetStart; i < len(lc.syncReturns); i++ {
								lc.restoreShadowCappedOnly(commShadow, lc.syncReturns[i].capped)
								lc.syncReturns[i].taint = restoreShadowTaint(commShadow, lc.syncReturns[i].taint)
							}
						}
						for i := breakStart; i < len(lc.breakStack[frameIdx].breaks); i++ {
							lc.restoreShadowCappedOnly(commShadow, lc.breakStack[frameIdx].breaks[i].capped)
							lc.breakStack[frameIdx].breaks[i].taint = restoreShadowTaint(commShadow, lc.breakStack[frameIdx].breaks[i].taint)
						}
						lc.restoreShadow(commShadow, cCapped)
					}
					if !cExits {
						surviving = append(surviving, branchState{
							held:     cHeld,
							locked:   cLocked,
							capped:   cCapped,
							deferred: cDeferred,
						})
						survivingTaints = append(survivingTaints, cloneStringMap(lc.taintedVars))
					}
				}
				frame := lc.popBreakFrame(frameIdx)
				surviving = append(surviving, frame.breaks...)
				for _, b := range frame.breaks {
					survivingTaints = append(survivingTaints, b.taint)
				}
				if len(clauses) > 0 {
					if len(surviving) == 0 {
						lc.taintedVars = commonTaint
						return commonHeld, commonLocked, commonCapped, commonDeferred, true, lastAssignAcq
					}
					lc.taintedVars = mergeTaintMaps(survivingTaints...)
					curHeld, curLocked, curCapped, curDeferred = mergeBranchStates(surviving)
				} else {
					lc.taintedVars = commonTaint
				}
			}
			lastAssignAcq = nil

		case *ast.SwitchStmt:
			var initShadow map[string]varScopeSnapshot
			if s.Init != nil {
				initShadow = lc.captureStmtShadow(s.Init, curCapped)
				var initExits bool
				curHeld, curLocked, curCapped, curDeferred, initExits = lc.walkStmts([]ast.Stmt{s.Init}, curHeld, curLocked, curCapped, curDeferred, false)
				if initExits {
					lc.restoreShadow(initShadow, curCapped)
					return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
				}
			}
			lc.checkExprsInStmt(s.Tag, curHeld, curLocked, curCapped)
			if s.Body != nil {
				frameIdx := lc.pushBreakFrame(labels, false)
				hasDefault := false
				baseTaint := cloneStringMap(lc.taintedVars)
				var surviving []branchState
				var survivingTaints []map[string]string
				var pendingFallthrough []branchState
				var pendingFallthroughTaints []map[string]string
				clauses := make([]*ast.CaseClause, 0, len(s.Body.List))
				for _, clause := range s.Body.List {
					if cc, ok := clause.(*ast.CaseClause); ok {
						clauses = append(clauses, cc)
					}
				}
				for i, cc := range clauses {
					if cc.List == nil {
						hasDefault = true
					}
					lc.taintedVars = cloneStringMap(baseTaint)
					for _, expr := range cc.List {
						lc.checkExprsInStmt(expr, curHeld, curLocked, curCapped)
					}
					entryHeld, entryLocked, entryCapped, entryDeferred := curHeld, curLocked, curCapped, curDeferred
					if len(pendingFallthrough) > 0 {
						entryStates := make([]branchState, 0, 1+len(pendingFallthrough))
						entryStates = append(entryStates, branchState{
							held:     curHeld,
							locked:   curLocked,
							capped:   curCapped,
							deferred: curDeferred,
						})
						entryStates = append(entryStates, pendingFallthrough...)
						pendingFallthrough = nil
						entryHeld, entryLocked, entryCapped, entryDeferred = mergeBranchStates(entryStates)
						entryTaints := make([]map[string]string, 0, 1+len(pendingFallthroughTaints))
						entryTaints = append(entryTaints, baseTaint)
						entryTaints = append(entryTaints, pendingFallthroughTaints...)
						pendingFallthroughTaints = nil
						lc.taintedVars = mergeTaintMaps(entryTaints...)
					}
					body := cc.Body
					hasFallthrough := false
					if i+1 < len(clauses) {
						body, hasFallthrough = stripTrailingFallthrough(body)
					}
					cHeld, cLocked, cCapped, cDeferred, cExits := lc.walkBlock(&ast.BlockStmt{List: body}, entryHeld, entryLocked, entryCapped, entryDeferred)
					if !cExits {
						st := branchState{
							held:     cHeld,
							locked:   cLocked,
							capped:   cCapped,
							deferred: cDeferred,
						}
						if hasFallthrough {
							pendingFallthrough = append(pendingFallthrough, st)
							pendingFallthroughTaints = append(pendingFallthroughTaints, cloneStringMap(lc.taintedVars))
						} else {
							surviving = append(surviving, st)
							survivingTaints = append(survivingTaints, cloneStringMap(lc.taintedVars))
						}
					}
				}
				frame := lc.popBreakFrame(frameIdx)
				surviving = append(surviving, frame.breaks...)
				for _, b := range frame.breaks {
					survivingTaints = append(survivingTaints, b.taint)
				}
				if !hasDefault {
					// Without a default clause, the incoming state can bypass every case.
					surviving = append(surviving, branchState{
						held:     curHeld,
						locked:   curLocked,
						capped:   curCapped,
						deferred: curDeferred,
					})
					survivingTaints = append(survivingTaints, baseTaint)
				}
				if len(surviving) == 0 {
					lc.taintedVars = baseTaint
					lc.restoreShadow(initShadow, curCapped)
					return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
				}
				lc.taintedVars = mergeTaintMaps(survivingTaints...)
				curHeld, curLocked, curCapped, curDeferred = mergeBranchStates(surviving)
			}
			lc.restoreShadow(initShadow, curCapped)
			lastAssignAcq = nil

		case *ast.TypeSwitchStmt:
			var scopeShadow map[string]varScopeSnapshot
			if s.Init != nil {
				scopeShadow = lc.captureStmtShadow(s.Init, curCapped)
				var initExits bool
				curHeld, curLocked, curCapped, curDeferred, initExits = lc.walkStmts([]ast.Stmt{s.Init}, curHeld, curLocked, curCapped, curDeferred, false)
				if initExits {
					lc.restoreShadow(scopeShadow, curCapped)
					return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
				}
			}
			if s.Assign != nil {
				assignShadow := lc.captureStmtShadow(s.Assign, curCapped)
				if scopeShadow == nil {
					scopeShadow = assignShadow
				} else {
					for k, v := range assignShadow {
						if _, exists := scopeShadow[k]; !exists {
							scopeShadow[k] = v
						}
					}
				}
				var assignExits bool
				curHeld, curLocked, curCapped, curDeferred, assignExits = lc.walkStmts([]ast.Stmt{s.Assign}, curHeld, curLocked, curCapped, curDeferred, false)
				if assignExits {
					lc.restoreShadow(scopeShadow, curCapped)
					return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
				}
			}
			if s.Body != nil {
				frameIdx := lc.pushBreakFrame(labels, false)
				hasDefault := false
				baseTaint := cloneStringMap(lc.taintedVars)
				var surviving []branchState
				var survivingTaints []map[string]string
				for _, clause := range s.Body.List {
					cc, ok := clause.(*ast.CaseClause)
					if !ok {
						continue
					}
					if cc.List == nil {
						hasDefault = true
					}
					lc.taintedVars = cloneStringMap(baseTaint)
					cHeld, cLocked, cCapped, cDeferred, cExits := lc.walkBlock(&ast.BlockStmt{List: cc.Body}, curHeld, curLocked, curCapped, curDeferred)
					if !cExits {
						surviving = append(surviving, branchState{
							held:     cHeld,
							locked:   cLocked,
							capped:   cCapped,
							deferred: cDeferred,
						})
						survivingTaints = append(survivingTaints, cloneStringMap(lc.taintedVars))
					}
				}
				frame := lc.popBreakFrame(frameIdx)
				surviving = append(surviving, frame.breaks...)
				for _, b := range frame.breaks {
					survivingTaints = append(survivingTaints, b.taint)
				}
				if !hasDefault {
					// Without a default clause, the incoming state can bypass every case.
					surviving = append(surviving, branchState{
						held:     curHeld,
						locked:   curLocked,
						capped:   curCapped,
						deferred: curDeferred,
					})
					survivingTaints = append(survivingTaints, baseTaint)
				}
				if len(surviving) == 0 {
					lc.taintedVars = baseTaint
					lc.restoreShadow(scopeShadow, curCapped)
					return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
				}
				lc.taintedVars = mergeTaintMaps(survivingTaints...)
				curHeld, curLocked, curCapped, curDeferred = mergeBranchStates(surviving)
			}
			lc.restoreShadow(scopeShadow, curCapped)
			lastAssignAcq = nil

		case *ast.GoStmt:
			if s.Call != nil {
				lc.checkExprsInStmt(s.Call.Fun, curHeld, curLocked, curCapped)
				for _, arg := range s.Call.Args {
					lc.checkExprsInStmt(arg, curHeld, curLocked, curCapped)
				}
				if sel, ok := unwrapParens(s.Call.Fun).(*ast.SelectorExpr); ok {
					lc.releaseFromExpr(sel.X, curHeld, curLocked)
				} else {
					lc.releaseFromExpr(s.Call.Fun, curHeld, curLocked)
				}
				for _, arg := range s.Call.Args {
					lc.releaseFromExpr(arg, curHeld, curLocked)
				}
			}
			lastAssignAcq = nil

		case *ast.ForStmt:
			var initShadow map[string]varScopeSnapshot
			if s.Init != nil {
				initShadow = lc.captureStmtShadow(s.Init, curCapped)
				var initExits bool
				curHeld, curLocked, curCapped, curDeferred, initExits = lc.walkStmts([]ast.Stmt{s.Init}, curHeld, curLocked, curCapped, curDeferred, false)
				if initExits {
					lc.restoreShadow(initShadow, curCapped)
					return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
				}
			}
			baseTaint := cloneStringMap(lc.taintedVars)
			loopCapped := lc.reconcileLoopEntryCapped(labels, s.Body, s.Post, nil, curHeld, curLocked, curCapped)
			lc.checkExprsInStmt(s.Cond, curHeld, curLocked, loopCapped)
			frameIdx := lc.pushBreakFrame(labels, true)
			bodyHeld, bodyLocked, bodyCapped, bodyDeferred, bodyExits := lc.walkBlock(s.Body, curHeld, curLocked, loopCapped, curDeferred)
			bodyTaint := cloneStringMap(lc.taintedVars)
			frame := lc.popBreakFrame(frameIdx)

			applyPost := func(st branchState) (branchState, bool) {
				lc.taintedVars = cloneStringMap(st.taint)
				if s.Post == nil {
					return st, false
				}
				pHeld, pLocked, pCapped, pDeferred, pExits := lc.walkStmts([]ast.Stmt{s.Post}, st.held, st.locked, st.capped, st.deferred, false)
				return branchState{held: pHeld, locked: pLocked, capped: pCapped, deferred: pDeferred, taint: cloneStringMap(lc.taintedVars)}, pExits
			}

			var surviving []branchState
			var survivingTaints []map[string]string
			surviving = append(surviving, frame.breaks...)
			for _, b := range frame.breaks {
				survivingTaints = append(survivingTaints, b.taint)
			}
			if s.Cond != nil {
				// Conditional loops may exit after zero iterations, after a continue,
				// or after completing the body. Apply s.Post to surviving body
				// fallthrough and continue paths before merging continuation states.
				surviving = append(surviving, branchState{
					held:     curHeld,
					locked:   curLocked,
					capped:   curCapped,
					deferred: curDeferred,
					taint:    baseTaint,
				})
				survivingTaints = append(survivingTaints, baseTaint)
				for _, cont := range frame.continues {
					if postState, postExits := applyPost(cont); !postExits {
						surviving = append(surviving, postState)
						survivingTaints = append(survivingTaints, postState.taint)
					}
				}
				if !bodyExits {
					if postState, postExits := applyPost(branchState{
						held:     bodyHeld,
						locked:   bodyLocked,
						capped:   bodyCapped,
						deferred: bodyDeferred,
						taint:    bodyTaint,
					}); !postExits {
						surviving = append(surviving, postState)
						survivingTaints = append(survivingTaints, postState.taint)
					}
				}
			} else if s.Post != nil {
				// Still evaluate s.Post on surviving continue/fallthrough paths of
				// an unconditional loop even though only breaks exit the loop.
				for _, cont := range frame.continues {
					applyPost(cont)
				}
				if !bodyExits {
					applyPost(branchState{
						held:     bodyHeld,
						locked:   bodyLocked,
						capped:   bodyCapped,
						deferred: bodyDeferred,
						taint:    bodyTaint,
					})
				}
			}
			if len(surviving) == 0 {
				lc.taintedVars = baseTaint
				lc.restoreShadow(initShadow, curCapped)
				return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
			}
			lc.taintedVars = mergeTaintMaps(survivingTaints...)
			curHeld, curLocked, curCapped, curDeferred = mergeBranchStates(surviving)
			lc.restoreShadow(initShadow, curCapped)
			lastAssignAcq = nil

		case *ast.RangeStmt:
			lc.checkExprsInStmt(s.X, curHeld, curLocked, curCapped)
			rangeShadow := lc.captureRangeShadow(s, curCapped)
			retStart := len(lc.syncReturns)
			baseTaint := cloneStringMap(lc.taintedVars)
			loopCapped := lc.reconcileLoopEntryCapped(labels, s.Body, nil, s, curHeld, curLocked, curCapped)
			bodyInitCapped := cloneBoolMap(loopCapped)
			lc.applyRangeBindings(s, bodyInitCapped)
			frameIdx := lc.pushBreakFrame(labels, true)
			bodyHeld, bodyLocked, bodyCapped, bodyDeferred, bodyExits := lc.walkBlock(s.Body, curHeld, curLocked, bodyInitCapped, curDeferred)
			bodyTaint := cloneStringMap(lc.taintedVars)
			frame := lc.popBreakFrame(frameIdx)

			surviving := []branchState{
				{held: curHeld, locked: curLocked, capped: curCapped, deferred: curDeferred},
			}
			survivingTaints := []map[string]string{baseTaint}
			surviving = append(surviving, frame.breaks...)
			for _, b := range frame.breaks {
				survivingTaints = append(survivingTaints, b.taint)
			}
			surviving = append(surviving, frame.continues...)
			for _, c := range frame.continues {
				survivingTaints = append(survivingTaints, c.taint)
			}
			if !bodyExits {
				surviving = append(surviving, branchState{
					held:     bodyHeld,
					locked:   bodyLocked,
					capped:   bodyCapped,
					deferred: bodyDeferred,
					taint:    bodyTaint,
				})
				survivingTaints = append(survivingTaints, bodyTaint)
			}
			lc.taintedVars = mergeTaintMaps(survivingTaints...)
			curHeld, curLocked, curCapped, curDeferred = mergeBranchStates(surviving)
			if lc.syncIIFE && len(rangeShadow) > 0 {
				for i := retStart; i < len(lc.syncReturns); i++ {
					lc.restoreShadowCappedOnly(rangeShadow, lc.syncReturns[i].capped)
					lc.syncReturns[i].taint = restoreShadowTaint(rangeShadow, lc.syncReturns[i].taint)
				}
			}
			lc.restoreShadow(rangeShadow, curCapped)
			lastAssignAcq = nil

		case *ast.BranchStmt:
			if s.Tok == token.BREAK {
				if target := lc.findBreakTarget(s.Label, false); target != nil {
					target.breaks = append(target.breaks, branchState{
						held:     cloneAcquireMap(curHeld),
						locked:   cloneAcquireMap(curLocked),
						capped:   cloneBoolMap(curCapped),
						deferred: cloneDeferredMap(curDeferred),
						taint:    cloneStringMap(lc.taintedVars),
					})
				}
				return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
			}
			if s.Tok == token.CONTINUE {
				if target := lc.findBreakTarget(s.Label, true); target != nil {
					target.continues = append(target.continues, branchState{
						held:     cloneAcquireMap(curHeld),
						locked:   cloneAcquireMap(curLocked),
						capped:   cloneBoolMap(curCapped),
						deferred: cloneDeferredMap(curDeferred),
						taint:    cloneStringMap(lc.taintedVars),
					})
				}
				return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
			}
			lastAssignAcq = nil

		case *ast.BlockStmt:
			bHeld, bLocked, bCapped, bDeferred, bExits := lc.walkBlock(s, curHeld, curLocked, curCapped, curDeferred)
			curHeld, curLocked, curCapped, curDeferred = bHeld, bLocked, bCapped, bDeferred
			if bExits {
				return curHeld, curLocked, curCapped, curDeferred, true, lastAssignAcq
			}
			lastAssignAcq = nil

		default:
			lc.checkExprsInStmt(s, curHeld, curLocked, curCapped)
			lastAssignAcq = nil
		}
	}

	return curHeld, curLocked, curCapped, curDeferred, false, lastAssignAcq
}

func (lc *lifecycleChecker) reconcileLoopEntryCapped(
	labels []string,
	body *ast.BlockStmt,
	post ast.Stmt,
	rangeStmt *ast.RangeStmt,
	held map[string]*resourceAcquire,
	locked map[string]*resourceAcquire,
	capped map[string]bool,
) map[string]bool {
	if lc.quiet || lc.suppressDiags || body == nil || len(capped) == 0 {
		return capped
	}
	entryCapped := cloneBoolMap(capped)
	maxIter := len(entryCapped) + 1
	if maxIter > 4 {
		maxIter = 4
	}
	for iter := 0; iter < maxIter; iter++ {
		sim := &lifecycleChecker{
			span:          lc.span,
			diffHunks:     lc.diffHunks,
			reported:      make(map[string]struct{}),
			taintedVars:   cloneStringMap(lc.taintedVars),
			namedReturns:  lc.namedReturns,
			nextBindingID: lc.nextBindingID,
			varBindingID:  cloneIntMap(lc.varBindingID),
			suppressDiags: true,
		}
		iterCapped := cloneBoolMap(entryCapped)
		var simRangeShadow map[string]varScopeSnapshot
		if rangeStmt != nil {
			simRangeShadow = sim.captureRangeShadow(rangeStmt, entryCapped)
			sim.applyRangeBindings(rangeStmt, iterCapped)
		}
		frameIdx := sim.pushBreakFrame(labels, true)
		bHeld, bLocked, bCapped, _, bExits := sim.walkBlock(body, cloneAcquireMap(held), cloneAcquireMap(locked), iterCapped, nil)
		frame := sim.popBreakFrame(frameIdx)

		var backEdges []branchState
		applyPost := func(st branchState) (branchState, bool) {
			if post == nil {
				return st, false
			}
			pHeld, pLocked, pCapped, _, pExits := sim.walkStmts([]ast.Stmt{post}, st.held, st.locked, st.capped, nil, false)
			return branchState{held: pHeld, locked: pLocked, capped: pCapped}, pExits
		}
		for _, cont := range frame.continues {
			if postState, postExits := applyPost(cont); !postExits {
				backEdges = append(backEdges, postState)
			}
		}
		if !bExits {
			if postState, postExits := applyPost(branchState{held: bHeld, locked: bLocked, capped: bCapped}); !postExits {
				backEdges = append(backEdges, postState)
			}
		}
		if len(backEdges) == 0 {
			return entryCapped
		}
		_, _, backCapped, _ := mergeBranchStates(backEdges)
		sim.restoreShadow(simRangeShadow, backCapped)
		changed := false
		for k := range entryCapped {
			if !backCapped[k] {
				delete(entryCapped, k)
				changed = true
				if orig, ok := sim.taintedVars[k]; ok {
					if _, exists := lc.taintedVars[k]; !exists {
						lc.taintedVars[k] = orig
					}
				}
			}
		}
		if !changed || len(entryCapped) == 0 {
			break
		}
	}
	return entryCapped
}

func (lc *lifecycleChecker) checkExprsInStmt(node ast.Node, held, locked map[string]*resourceAcquire, capped map[string]bool) {
	if lc.quiet || node == nil {
		return
	}
	lc.checkExprNode(node, held, locked, capped)
}

func (lc *lifecycleChecker) checkExprNode(node ast.Node, held, locked map[string]*resourceAcquire, capped map[string]bool) {
	if lc.quiet || node == nil {
		return
	}
	switch v := node.(type) {
	case *ast.FuncLit:
		// Non-invoked closures run later or in goroutines, not in caller's lock state.
		lc.analyzeFuncLit(v)
	case *ast.GoStmt:
		if v.Call != nil {
			lc.checkExprNode(v.Call.Fun, held, locked, capped)
			for _, arg := range v.Call.Args {
				lc.checkExprNode(arg, held, locked, capped)
			}
		}
	case *ast.DeferStmt:
		if v.Call != nil {
			lc.checkExprNode(v.Call.Fun, held, locked, capped)
			for _, arg := range v.Call.Args {
				lc.checkExprNode(arg, held, locked, capped)
			}
		}
	case *ast.CallExpr:
		// Immediately invoked closure runs synchronously with caller's active locks
		// and caps for captured unshadowed bindings; evaluate arguments first per Go
		// order, then propagate released/acquired resources and cap changes back.
		if fl, isLit := unwrapParens(v.Fun).(*ast.FuncLit); isLit {
			for _, arg := range v.Args {
				lc.checkExprNode(arg, held, locked, capped)
			}
			lc.analyzeFuncLitWithState(fl, true, held, locked, capped)
			return
		}
		lc.checkExprNode(v.Fun, held, locked, capped)
		for _, arg := range v.Args {
			lc.checkExprNode(arg, held, locked, capped)
		}
		lc.checkCallBlocking(v, locked)
		lc.checkCallAlloc(v, capped)
	case *ast.UnaryExpr:
		lc.checkExprNode(v.X, held, locked, capped)
		if v.Op == token.ARROW && len(locked) > 0 {
			line := lc.span.fset.Position(v.Pos()).Line
			lc.emitBlockingOp(line, locked, "blocking channel receive (<-)", "high")
		}
	case *ast.BinaryExpr:
		if v.Op == token.LAND || v.Op == token.LOR {
			lc.checkExprNode(v.X, held, locked, capped)
			rhsHeld := cloneAcquireMap(held)
			rhsLocked := cloneAcquireMap(locked)
			rhsCapped := cloneBoolMap(capped)
			lc.checkExprNode(v.Y, rhsHeld, rhsLocked, rhsCapped)
			mergedHeld, mergedLocked, mergedCapped, _ := mergeBranchStates([]branchState{
				{held: held, locked: locked, capped: capped},
				{held: rhsHeld, locked: rhsLocked, capped: rhsCapped},
			})
			replaceAcquireMap(held, mergedHeld)
			replaceAcquireMap(locked, mergedLocked)
			replaceBoolMap(capped, mergedCapped)
			return
		}
		lc.checkExprNode(v.X, held, locked, capped)
		lc.checkExprNode(v.Y, held, locked, capped)
	case *ast.ParenExpr:
		lc.checkExprNode(v.X, held, locked, capped)
	case *ast.StarExpr:
		lc.checkExprNode(v.X, held, locked, capped)
	case *ast.SelectorExpr:
		lc.checkExprNode(v.X, held, locked, capped)
	case *ast.IndexExpr:
		lc.checkExprNode(v.X, held, locked, capped)
		lc.checkExprNode(v.Index, held, locked, capped)
	case *ast.IndexListExpr:
		lc.checkExprNode(v.X, held, locked, capped)
		for _, idx := range v.Indices {
			lc.checkExprNode(idx, held, locked, capped)
		}
	case *ast.SliceExpr:
		lc.checkExprNode(v.X, held, locked, capped)
		lc.checkExprNode(v.Low, held, locked, capped)
		lc.checkExprNode(v.High, held, locked, capped)
		lc.checkExprNode(v.Max, held, locked, capped)
	case *ast.TypeAssertExpr:
		lc.checkExprNode(v.X, held, locked, capped)
	case *ast.CompositeLit:
		for _, elt := range v.Elts {
			lc.checkExprNode(elt, held, locked, capped)
		}
	case *ast.KeyValueExpr:
		lc.checkExprNode(v.Key, held, locked, capped)
		lc.checkExprNode(v.Value, held, locked, capped)
	case *ast.AssignStmt:
		for _, lhs := range v.Lhs {
			lc.checkExprNode(lhs, held, locked, capped)
		}
		for _, rhs := range v.Rhs {
			lc.checkExprNode(rhs, held, locked, capped)
		}
	case *ast.ReturnStmt:
		for _, res := range v.Results {
			lc.checkExprNode(res, held, locked, capped)
		}
	case *ast.ExprStmt:
		lc.checkExprNode(v.X, held, locked, capped)
	case *ast.SendStmt:
		lc.checkExprNode(v.Chan, held, locked, capped)
		lc.checkExprNode(v.Value, held, locked, capped)
	case *ast.IncDecStmt:
		lc.checkExprNode(v.X, held, locked, capped)
	case *ast.DeclStmt:
		lc.checkExprNode(v.Decl, held, locked, capped)
	case *ast.GenDecl:
		for _, spec := range v.Specs {
			lc.checkExprNode(spec, held, locked, capped)
		}
	case *ast.ValueSpec:
		for _, val := range v.Values {
			lc.checkExprNode(val, held, locked, capped)
		}
	case *ast.LabeledStmt:
		lc.checkExprNode(v.Stmt, held, locked, capped)
	}
}

func (lc *lifecycleChecker) checkSelectCommOperands(comm ast.Stmt, held, locked map[string]*resourceAcquire, capped map[string]bool) {
	if lc.quiet || comm == nil {
		return
	}
	switch c := comm.(type) {
	case *ast.SendStmt:
		lc.checkExprsInStmt(c.Chan, held, locked, capped)
		lc.checkExprsInStmt(c.Value, held, locked, capped)
	case *ast.ExprStmt:
		if ue, ok := unwrapParens(c.X).(*ast.UnaryExpr); ok && ue.Op == token.ARROW {
			lc.checkExprsInStmt(ue.X, held, locked, capped)
		} else {
			lc.checkExprsInStmt(c.X, held, locked, capped)
		}
	case *ast.AssignStmt:
		for _, rhs := range c.Rhs {
			if ue, ok := unwrapParens(rhs).(*ast.UnaryExpr); ok && ue.Op == token.ARROW {
				lc.checkExprsInStmt(ue.X, held, locked, capped)
			} else {
				lc.checkExprsInStmt(rhs, held, locked, capped)
			}
		}
	}
}

func (lc *lifecycleChecker) applySelectCommAssign(as *ast.AssignStmt, capped map[string]bool) (map[string]varScopeSnapshot, map[string]bool) {
	if as == nil {
		return nil, nil
	}
	var shadow map[string]varScopeSnapshot
	if as.Tok == token.DEFINE {
		shadow = lc.captureStmtShadow(as, capped)
	}
	lc.recordAssignTaints(as, capped, nil)
	var declared map[string]bool
	if as.Tok == token.DEFINE {
		for _, lhs := range as.Lhs {
			if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" && id.Name != "" {
				if declared == nil {
					declared = make(map[string]bool)
				}
				if !declared[id.Name] {
					declared[id.Name] = true
					lc.bindNewVar(id.Name)
				}
			}
		}
	}
	return shadow, declared
}

func (lc *lifecycleChecker) checkSelectCommBlocking(comm ast.Stmt, locked map[string]*resourceAcquire) {
	line := lc.span.fset.Position(comm.Pos()).Line
	switch c := comm.(type) {
	case *ast.SendStmt:
		lc.emitBlockingOp(line, locked, "blocking channel send in select without default", "high")
	case *ast.ExprStmt:
		if ue, ok := c.X.(*ast.UnaryExpr); ok && ue.Op == token.ARROW {
			lc.emitBlockingOp(line, locked, "blocking channel receive in select without default", "high")
		}
	case *ast.AssignStmt:
		for _, rhs := range c.Rhs {
			if ue, ok := rhs.(*ast.UnaryExpr); ok && ue.Op == token.ARROW {
				lc.emitBlockingOp(line, locked, "blocking channel receive in select without default", "high")
			}
		}
	}
}

func (lc *lifecycleChecker) checkCallBlocking(v *ast.CallExpr, locked map[string]*resourceAcquire) {
	if lc.quiet || v == nil || len(locked) == 0 {
		return
	}
	line := lc.span.fset.Position(v.Pos()).Line
	if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
		if pkg, isPkg := sel.X.(*ast.Ident); isPkg {
			if desc, sev, hit := classifyPkgBlockingCall(pkg.Name, sel.Sel.Name); hit {
				lc.emitBlockingOp(line, locked, desc, sev)
				return
			}
		}
		if sel.Sel.Name == "Lock" || sel.Sel.Name == "RLock" {
			recv := formatExprCompact(sel.X)
			lc.emitBlockingOp(line, locked, fmt.Sprintf("nested %s.%s()", recv, sel.Sel.Name), "high")
			return
		}
		if desc, sev, hit := classifyMethodBlockingCall(sel.Sel.Name); hit {
			lc.emitBlockingOp(line, locked, desc, sev)
			return
		}
	}
}

func classifyPkgBlockingCall(pkgName, fnName string) (string, string, bool) {
	switch pkgName {
	case "time":
		if fnName == "Sleep" {
			return "time.Sleep()", "medium", true
		}
	case "os":
		switch fnName {
		case "Open", "OpenFile", "Create", "ReadFile", "WriteFile", "Stat", "Lstat", "Remove", "RemoveAll", "Rename", "Mkdir", "MkdirAll":
			return fmt.Sprintf("blocking I/O call %s.%s()", pkgName, fnName), "medium", true
		}
	case "io":
		switch fnName {
		case "ReadAll", "Copy", "CopyBuffer", "CopyN", "ReadFull", "WriteString":
			return fmt.Sprintf("blocking I/O call %s.%s()", pkgName, fnName), "medium", true
		}
	case "http":
		switch fnName {
		case "Get", "Post", "PostForm", "Head":
			return fmt.Sprintf("blocking network call %s.%s()", pkgName, fnName), "medium", true
		}
	case "net":
		switch fnName {
		case "Dial", "DialTimeout", "Listen":
			return fmt.Sprintf("blocking network call %s.%s()", pkgName, fnName), "medium", true
		}
	}
	return "", "", false
}

func classifyMethodBlockingCall(methodName string) (string, string, bool) {
	switch methodName {
	case "Dial", "DialContext", "Query", "QueryContext", "ExecContext", "Sync", "ReadFrom", "WriteTo", "RoundTrip":
		return fmt.Sprintf("blocking I/O method .%s()", methodName), "medium", true
	}
	return "", "", false
}

func (lc *lifecycleChecker) emitBlockingOp(line int, locked map[string]*resourceAcquire, desc, severity string) {
	locks := sortedAcquires(locked)
	if len(locks) == 0 {
		return
	}
	names := make([]string, 0, len(locks))
	for _, l := range locks {
		names = append(names, fmt.Sprintf("%s.%s (line %d)", l.key, l.acquireKind, l.line))
	}
	lc.emit(StaticDiagnostic{
		Path:     lc.span.relPath,
		Line:     line,
		Severity: severity,
		Category: "concurrency",
		Rule:     "blocking-op-while-locked",
		Title:    fmt.Sprintf("Blocking op while holding lock (%s)", desc),
		Message:  fmt.Sprintf("%s invoked while holding mutex %s; this risks contention or deadlock.", desc, strings.Join(names, ", ")),
	})
}

func selectHasDefault(s *ast.SelectStmt) bool {
	if s == nil || s.Body == nil {
		return false
	}
	for _, clause := range s.Body.List {
		if cc, ok := clause.(*ast.CommClause); ok && cc.Comm == nil {
			return true
		}
	}
	return false
}

func asCallExpr(expr ast.Expr) *ast.CallExpr {
	ce, _ := expr.(*ast.CallExpr)
	return ce
}

func (lc *lifecycleChecker) matchCallAcquire(ce *ast.CallExpr, line int) (*resourceAcquire, bool) {
	if ce == nil {
		return nil, false
	}
	sel, ok := ce.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return nil, false
	}
	switch sel.Sel.Name {
	case "Lock":
		recv := formatExprCompact(sel.X)
		return &resourceAcquire{
			mapKey:      lc.resolveResourceKey(recv),
			key:         recv,
			acquireKind: "Lock",
			releaseKind: "Unlock",
			isMutex:     true,
			line:        line,
		}, true
	case "RLock":
		recv := formatExprCompact(sel.X)
		return &resourceAcquire{
			mapKey:      lc.resolveResourceKey(recv),
			key:         recv,
			acquireKind: "RLock",
			releaseKind: "RUnlock",
			isMutex:     true,
			line:        line,
		}, true
	case "Acquire":
		if len(ce.Args) == 0 || isCtxOnlyOrEmpty(ce.Args) {
			recv := formatExprCompact(sel.X)
			return &resourceAcquire{
				mapKey:      lc.resolveResourceKey(recv),
				key:         recv,
				acquireKind: "Acquire",
				releaseKind: "Release",
				isMutex:     true,
				line:        line,
			}, true
		}
	}
	return nil, false
}

func isCtxExpr(expr ast.Expr) bool {
	s := strings.ToLower(formatExprCompact(expr))
	return strings.Contains(s, "ctx") || strings.Contains(s, "context")
}

func isCtxOnlyOrEmpty(args []ast.Expr) bool {
	if len(args) == 0 {
		return true
	}
	return len(args) == 1 && isCtxExpr(args[0])
}

func isErrorVarName(name string) bool {
	if name == "err" || strings.HasSuffix(name, "Err") {
		return true
	}
	return strings.HasPrefix(name, "err") && len(name) > 3 && name[3] >= 'A' && name[3] <= 'Z'
}

func (lc *lifecycleChecker) matchAssignAcquire(as *ast.AssignStmt, line int) (*resourceAcquire, bool) {
	if as == nil || len(as.Lhs) == 0 || len(as.Rhs) != 1 {
		return nil, false
	}
	resIdent, ok := as.Lhs[0].(*ast.Ident)
	if !ok {
		return nil, false
	}
	var errIdent *ast.Ident
	if len(as.Lhs) >= 2 {
		errIdent, _ = as.Lhs[1].(*ast.Ident)
	}
	return lc.matchAcquireCall(len(as.Lhs), resIdent, errIdent, as.Rhs[0], line)
}

func (lc *lifecycleChecker) matchValueSpecAcquire(vs *ast.ValueSpec, line int) (*resourceAcquire, bool) {
	if vs == nil || len(vs.Names) == 0 || len(vs.Values) != 1 {
		return nil, false
	}
	var errIdent *ast.Ident
	if len(vs.Names) >= 2 {
		errIdent = vs.Names[1]
	}
	return lc.matchAcquireCall(len(vs.Names), vs.Names[0], errIdent, vs.Values[0], line)
}

func (lc *lifecycleChecker) matchAcquireCall(lhsCount int, resIdent, errIdent *ast.Ident, rhs ast.Expr, line int) (*resourceAcquire, bool) {
	if lhsCount == 0 || resIdent == nil || resIdent.Name == "" {
		return nil, false
	}
	ce, ok := rhs.(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	sel, ok := ce.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return nil, false
	}
	var acqKind, relKind string
	switch sel.Sel.Name {
	case "Open", "OpenFile":
		acqKind = sel.Sel.Name
		relKind = "Close"
	case "Acquire":
		acqKind = "Acquire"
		relKind = "Release"
	default:
		return nil, false
	}
	// Distinguish error-only receiver-owned Acquire calls (e.g. sem.Acquire(ctx, 1))
	// from resource-returning Acquire calls (e.g. conn, err := pool.Acquire(ctx)).
	if acqKind == "Acquire" && lhsCount == 1 &&
		(resIdent.Name == "_" || isErrorVarName(resIdent.Name) || (len(ce.Args) == 2 && isCtxExpr(ce.Args[0]))) {
		var errVar string
		if resIdent.Name != "_" {
			errVar = resIdent.Name
		}
		recv := formatExprCompact(sel.X)
		return &resourceAcquire{
			mapKey:      lc.resolveResourceKey(recv),
			key:         recv,
			errVarName:  errVar,
			acquireKind: acqKind,
			releaseKind: relKind,
			line:        line,
		}, true
	}
	if resIdent.Name == "_" {
		return nil, false
	}
	var errVar string
	if errIdent != nil && errIdent.Name != "_" {
		errVar = errIdent.Name
	}
	return &resourceAcquire{
		mapKey:      lc.resolveResourceKey(resIdent.Name),
		key:         resIdent.Name,
		varName:     resIdent.Name,
		errVarName:  errVar,
		acquireKind: acqKind,
		releaseKind: relKind,
		line:        line,
	}, true
}

func (lc *lifecycleChecker) matchReleaseCall(ce *ast.CallExpr) (string, string, bool) {
	rawKey, relKind, ok := matchReleaseCall(ce)
	if !ok {
		return "", "", false
	}
	return lc.resolveResourceKey(rawKey), relKind, true
}

func matchReleaseCall(ce *ast.CallExpr) (string, string, bool) {
	if ce == nil {
		return "", "", false
	}
	sel, ok := ce.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return "", "", false
	}
	switch sel.Sel.Name {
	case "Unlock", "RUnlock", "Close", "Release":
		return formatExprCompact(sel.X), sel.Sel.Name, true
	}
	return "", "", false
}

// releaseFromExpr removes resources released by synchronously evaluated call
// expressions (e.g. `err = f.Close()`, `if err := f.Close(); err != nil`,
// `if f.Close() != nil`, `err = errors.Join(err, f.Close())`).
type unsafeOnlyImporter struct{}

func (unsafeOnlyImporter) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	return nil, fmt.Errorf("unsupported import %q", path)
}

// isUnevaluatedUnsafeCall reports whether call is unsafe.Sizeof, unsafe.Alignof,
// or unsafe.Offsetof (including aliased or dot-imported "unsafe"), whose
// arguments Go does not evaluate at runtime.
func (lc *lifecycleChecker) isUnevaluatedUnsafeCall(call *ast.CallExpr) bool {
	if call == nil || call.Fun == nil {
		return false
	}
	isUnsafeFn := func(name string) bool {
		return name == "Sizeof" || name == "Alignof" || name == "Offsetof"
	}
	fun := call.Fun
	for {
		pe, ok := fun.(*ast.ParenExpr)
		if !ok {
			break
		}
		fun = pe.X
	}
	switch fn := fun.(type) {
	case *ast.SelectorExpr:
		if fn.Sel == nil || !isUnsafeFn(fn.Sel.Name) {
			return false
		}
		id, ok := fn.X.(*ast.Ident)
		if !ok {
			return false
		}
		if lc.span.typesInfo != nil && lc.span.typesInfo.Uses != nil {
			if obj := lc.span.typesInfo.Uses[id]; obj != nil {
				pkgName, ok := obj.(*types.PkgName)
				return ok && pkgName.Imported() == types.Unsafe
			}
		}
		if lc.span.file != nil {
			for _, imp := range lc.span.file.Imports {
				if imp.Path == nil || imp.Path.Value != `"unsafe"` {
					continue
				}
				alias := "unsafe"
				if imp.Name != nil {
					alias = imp.Name.Name
				}
				if alias == id.Name {
					return true
				}
			}
		}
	case *ast.Ident:
		if !isUnsafeFn(fn.Name) {
			return false
		}
		if lc.span.typesInfo != nil && lc.span.typesInfo.Uses != nil {
			if obj := lc.span.typesInfo.Uses[fn]; obj != nil {
				b, ok := obj.(*types.Builtin)
				return ok && b.Pkg() == types.Unsafe
			}
		}
		if lc.span.file != nil {
			for _, imp := range lc.span.file.Imports {
				if imp.Path != nil && imp.Path.Value == `"unsafe"` && imp.Name != nil && imp.Name.Name == "." {
					return true
				}
			}
		}
	}
	return false
}

// It intentionally does not descend into function literals or the RHS of
// short-circuiting binary expressions (`&&`, `||`).
func (lc *lifecycleChecker) releaseFromExpr(expr ast.Expr, held, locked map[string]*resourceAcquire) {
	if expr == nil {
		return
	}
	switch v := expr.(type) {
	case *ast.ParenExpr:
		lc.releaseFromExpr(v.X, held, locked)
	case *ast.UnaryExpr:
		lc.releaseFromExpr(v.X, held, locked)
	case *ast.StarExpr:
		lc.releaseFromExpr(v.X, held, locked)
	case *ast.SelectorExpr:
		lc.releaseFromExpr(v.X, held, locked)
	case *ast.BinaryExpr:
		lc.releaseFromExpr(v.X, held, locked)
		if v.Op != token.LAND && v.Op != token.LOR {
			lc.releaseFromExpr(v.Y, held, locked)
		}
	case *ast.CallExpr:
		if key, relKind, hit := lc.matchReleaseCall(v); hit {
			if acq, exists := held[key]; exists && acq.releaseKind == relKind {
				delete(held, key)
			}
			if acq, exists := locked[key]; exists && acq.releaseKind == relKind {
				delete(locked, key)
			}
		}
		if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
			lc.releaseFromExpr(sel.X, held, locked)
		}
		if lc.isUnevaluatedUnsafeCall(v) {
			return
		}
		for _, arg := range v.Args {
			lc.releaseFromExpr(arg, held, locked)
		}
	case *ast.TypeAssertExpr:
		lc.releaseFromExpr(v.X, held, locked)
	case *ast.IndexExpr:
		lc.releaseFromExpr(v.X, held, locked)
		lc.releaseFromExpr(v.Index, held, locked)
	case *ast.IndexListExpr:
		lc.releaseFromExpr(v.X, held, locked)
		for _, idx := range v.Indices {
			lc.releaseFromExpr(idx, held, locked)
		}
	case *ast.SliceExpr:
		lc.releaseFromExpr(v.X, held, locked)
		lc.releaseFromExpr(v.Low, held, locked)
		lc.releaseFromExpr(v.High, held, locked)
		lc.releaseFromExpr(v.Max, held, locked)
	case *ast.CompositeLit:
		for _, elt := range v.Elts {
			lc.releaseFromExpr(elt, held, locked)
		}
	case *ast.KeyValueExpr:
		lc.releaseFromExpr(v.Key, held, locked)
		lc.releaseFromExpr(v.Value, held, locked)
	}
}

// releaseFromCondForBranch applies releases from short-circuiting boolean
// expressions that are guaranteed to have executed on the given branch
// (RHS of `&&` when entering the `then` branch; RHS of `||` when entering
// the `else` branch). Negation (`!`) flips the branch polarity.
func (lc *lifecycleChecker) releaseFromCondForBranch(expr ast.Expr, branchIsThen bool, held, locked map[string]*resourceAcquire) {
	if expr == nil {
		return
	}
	switch v := unwrapParens(expr).(type) {
	case *ast.UnaryExpr:
		if v.Op == token.NOT {
			lc.releaseFromCondForBranch(v.X, !branchIsThen, held, locked)
			return
		}
		lc.releaseFromExpr(v.X, held, locked)
	case *ast.BinaryExpr:
		switch v.Op {
		case token.LAND:
			if branchIsThen {
				lc.releaseFromCondForBranch(v.X, true, held, locked)
				lc.releaseFromCondForBranch(v.Y, true, held, locked)
			} else {
				lc.releaseFromExpr(v.X, held, locked)
			}
		case token.LOR:
			if !branchIsThen {
				lc.releaseFromCondForBranch(v.X, false, held, locked)
				lc.releaseFromCondForBranch(v.Y, false, held, locked)
			} else {
				lc.releaseFromExpr(v.X, held, locked)
			}
		default:
			lc.releaseFromExpr(v, held, locked)
		}
	default:
		lc.releaseFromExpr(v, held, locked)
	}
}

// deferredClosureReleases walks fl.Body in quiet mode starting from held and
// returns key -> releaseKind for every resource in held that is provably
// released on all returning and fallthrough paths of the closure.
func (lc *lifecycleChecker) deferredClosureReleases(fl *ast.FuncLit, held map[string]*resourceAcquire) map[string]string {
	if fl == nil || fl.Body == nil || len(held) == 0 {
		return nil
	}
	sub := &lifecycleChecker{
		span:           lc.span,
		diffHunks:      lc.diffHunks,
		reported:       make(map[string]struct{}),
		quiet:          true,
		quietStillHeld: make(map[string]bool),
		nextBindingID:  lc.nextBindingID,
		varBindingID:   cloneIntMap(lc.varBindingID),
	}
	closureParams := sub.bindFuncLitParams(fl.Type, nil)
	endHeld, _, _, endDeferred, exits := sub.walkBlockWithDeclared(fl.Body, cloneAcquireMap(held), make(map[string]*resourceAcquire), make(map[string]bool), nil, closureParams)
	if !exits {
		for k, acq := range endHeld {
			if endDeferred[k] == acq.releaseKind {
				continue
			}
			sub.quietStillHeld[k] = true
		}
	} else if !sub.quietSawReturn {
		// No return statement and no fallthrough (e.g., unconditional infinite loop):
		// cannot prove release runs.
		return nil
	}
	released := make(map[string]string)
	for k, acq := range held {
		if !sub.quietStillHeld[k] {
			released[k] = acq.releaseKind
		}
	}
	return released
}

func stripTrailingFallthrough(body []ast.Stmt) ([]ast.Stmt, bool) {
	lastIdx := len(body) - 1
	for lastIdx >= 0 {
		if _, ok := body[lastIdx].(*ast.EmptyStmt); ok {
			lastIdx--
			continue
		}
		break
	}
	if lastIdx < 0 {
		return body, false
	}
	lastStmt := body[lastIdx]
	for {
		ls, ok := lastStmt.(*ast.LabeledStmt)
		if !ok {
			break
		}
		lastStmt = ls.Stmt
	}
	if br, ok := lastStmt.(*ast.BranchStmt); ok && br.Tok == token.FALLTHROUGH {
		return body[:lastIdx], true
	}
	return body, false
}

type branchState struct {
	held     map[string]*resourceAcquire
	locked   map[string]*resourceAcquire
	capped   map[string]bool
	deferred map[string]string
	taint    map[string]string
}

func mergeBranchStates(states []branchState) (map[string]*resourceAcquire, map[string]*resourceAcquire, map[string]bool, map[string]string) {
	mergedHeld := make(map[string]*resourceAcquire)
	mergedLocked := make(map[string]*resourceAcquire)
	mergedCapped := make(map[string]bool)
	var mergedDeferred map[string]string
	if len(states) == 0 {
		return mergedHeld, mergedLocked, mergedCapped, mergedDeferred
	}
	for _, st := range states {
		for k, v := range st.held {
			mergedHeld[k] = v
		}
		for k, v := range st.locked {
			mergedLocked[k] = v
		}
	}
	for k, v := range states[0].capped {
		if !v {
			continue
		}
		allCapped := true
		for _, st := range states[1:] {
			if !st.capped[k] {
				allCapped = false
				break
			}
		}
		if allCapped {
			mergedCapped[k] = true
		}
	}
	for k, kind := range states[0].deferred {
		if kind == "" {
			continue
		}
		allDeferred := true
		for _, st := range states[1:] {
			if st.deferred[k] != kind {
				allDeferred = false
				break
			}
		}
		if allDeferred {
			if mergedDeferred == nil {
				mergedDeferred = make(map[string]string)
			}
			mergedDeferred[k] = kind
		}
	}
	return mergedHeld, mergedLocked, mergedCapped, mergedDeferred
}

func unwrapParens(expr ast.Expr) ast.Expr {
	for {
		pe, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = pe.X
	}
}

func (lc *lifecycleChecker) returnExprsTransferResource(results []ast.Expr, acq *resourceAcquire) bool {
	if acq == nil || acq.varName == "" {
		return false
	}
	if lc.resolveResourceKey(acq.varName) != acq.heldKey() {
		return false
	}
	return returnExprsTransferResource(results, acq.varName)
}

func returnExprsTransferResource(results []ast.Expr, name string) bool {
	for _, expr := range results {
		if exprTransfersIdent(expr, name) {
			return true
		}
	}
	return false
}

func exprTransfersIdent(expr ast.Expr, name string) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name == name
	case *ast.ParenExpr:
		return exprTransfersIdent(e.X, name)
	case *ast.StarExpr:
		return exprTransfersIdent(e.X, name)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return exprTransfersIdent(e.X, name)
		}
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if exprTransfersIdent(kv.Value, name) {
					return true
				}
			} else if exprTransfersIdent(elt, name) {
				return true
			}
		}
	}
	return false
}

func isErrNotNilCond(cond ast.Expr, errVar string) bool {
	be, ok := cond.(*ast.BinaryExpr)
	if !ok || be.Op != token.NEQ {
		return false
	}
	lIdent, lOK := be.X.(*ast.Ident)
	rIdent, rOK := be.Y.(*ast.Ident)
	if lOK && lIdent.Name == errVar && rOK && rIdent.Name == "nil" {
		return true
	}
	if rOK && rIdent.Name == errVar && lOK && lIdent.Name == "nil" {
		return true
	}
	return false
}

// --- Unbounded Allocation Taint Checks ---

func collectNamedReturns(fd *ast.FuncDecl) map[string]bool {
	if fd == nil {
		return nil
	}
	return collectNamedReturnsFromFuncType(fd.Type)
}

func collectNamedReturnsFromFuncType(ft *ast.FuncType) map[string]bool {
	var named map[string]bool
	if ft == nil || ft.Results == nil {
		return nil
	}
	for _, field := range ft.Results.List {
		for _, name := range field.Names {
			if name != nil && name.Name != "_" && name.Name != "" {
				if named == nil {
					named = make(map[string]bool)
				}
				named[name.Name] = true
			}
		}
	}
	return named
}

func collectTaintedSizeParams(fd *ast.FuncDecl) map[string]string {
	if fd == nil {
		return make(map[string]string)
	}
	return collectTaintedSizeParamsFromFuncType(fd.Type, nil)
}

func collectTaintedSizeParamsFromFuncType(ft *ast.FuncType, base map[string]string) map[string]string {
	tainted := make(map[string]string, len(base))
	for k, v := range base {
		tainted[k] = v
	}
	if ft == nil || ft.Params == nil {
		return tainted
	}
	for _, field := range ft.Params.List {
		isInt := isIntegerSizeType(field.Type)
		for _, name := range field.Names {
			if name == nil || name.Name == "_" {
				continue
			}
			if isInt {
				tainted[name.Name] = fmt.Sprintf("parameter %q", name.Name)
			} else {
				delete(tainted, name.Name)
			}
		}
	}
	return tainted
}

func isIntegerSizeType(expr ast.Expr) bool {
	id, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}
	switch id.Name {
	case "int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr":
		return true
	}
	return false
}

func (lc *lifecycleChecker) checkDeclStmt(ds *ast.DeclStmt, held, locked map[string]*resourceAcquire, capped map[string]bool, saveShadow, declareBinding func(string)) *resourceAcquire {
	gd, ok := ds.Decl.(*ast.GenDecl)
	if !ok || gd.Tok != token.VAR {
		if !lc.quiet {
			lc.checkExprsInStmt(ds, held, locked, capped)
		}
		return nil
	}
	var lastAcq *resourceAcquire
	for _, spec := range gd.Specs {
		lastAcq = nil
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			if !lc.quiet {
				lc.checkExprsInStmt(spec, held, locked, capped)
			}
			continue
		}
		if !lc.quiet {
			for _, val := range vs.Values {
				lc.checkExprsInStmt(val, held, locked, capped)
			}
		}
		if saveShadow != nil {
			for _, name := range vs.Names {
				if name != nil {
					saveShadow(name.Name)
				}
			}
		}
		if !lc.quiet {
			if len(vs.Values) == len(vs.Names) {
				updates := make([]bindingUpdate, 0, len(vs.Names))
				for i, name := range vs.Names {
					if u, ok := lc.evalBindingUpdate(name, vs.Values[i], capped); ok {
						updates = append(updates, u)
					}
				}
				for _, u := range updates {
					lc.applyBindingUpdate(u, capped)
				}
			} else if len(vs.Values) == 0 {
				for _, name := range vs.Names {
					if name != nil && name.Name != "_" && name.Name != "" {
						capped[name.Name] = true
						delete(lc.taintedVars, name.Name)
					}
				}
			} else {
				for _, name := range vs.Names {
					if name != nil && name.Name != "_" && name.Name != "" {
						delete(capped, name.Name)
						delete(lc.taintedVars, name.Name)
					}
				}
			}
		}
		// Release any resources closed by initializer expressions against outer
		// bindings before newly declared identifiers enter scope.
		for _, val := range vs.Values {
			lc.releaseFromExpr(val, held, locked)
		}
		if declareBinding != nil {
			for _, name := range vs.Names {
				if name != nil {
					declareBinding(name.Name)
				}
			}
		}
		if lc.quiet {
			continue
		}
		specLine := lc.span.fset.Position(vs.Pos()).Line
		if acq, ok := lc.matchValueSpecAcquire(vs, specLine); ok {
			lc.recordHeldAcquire(held, acq, specLine)
			lastAcq = acq
		}
	}
	return lastAcq
}

func (lc *lifecycleChecker) evalBindingUpdate(id *ast.Ident, rhs ast.Expr, capped map[string]bool) (bindingUpdate, bool) {
	if id == nil || id.Name == "_" || id.Name == "" || rhs == nil {
		return bindingUpdate{}, false
	}
	u := bindingUpdate{name: id.Name}
	// Clamping via min(x, cap) or assigning a cap-preserving expression keeps
	// the destination capped while preserving underlying input provenance so
	// subsequent enlarging or negating operations still require a bound.
	if lc.isMinClampedExpr(rhs, capped) || lc.isPreservedCappedExpr(rhs, capped) {
		u.setCapped = true
		if origin, isTainted := lc.exprTaintOriginMode(rhs, capped, true); isTainted {
			u.setTaint = true
			u.taintOrig = origin
		} else {
			u.delTaint = true
		}
		return u, true
	}
	u.delCapped = true
	if origin, isTainted := lc.exprTaintOrigin(rhs, capped); isTainted {
		u.setTaint = true
		u.taintOrig = origin
	}
	return u, true
}

func (lc *lifecycleChecker) applyBindingUpdate(u bindingUpdate, capped map[string]bool) {
	if u.setCapped {
		capped[u.name] = true
	} else if u.delCapped {
		delete(capped, u.name)
	}
	if u.setTaint {
		lc.taintedVars[u.name] = u.taintOrig
	} else if u.delTaint {
		delete(lc.taintedVars, u.name)
	}
}

func (lc *lifecycleChecker) recordAssignTaints(as *ast.AssignStmt, capped map[string]bool, declaredInBlock map[string]bool) {
	if lc.quiet || as == nil {
		return
	}
	if len(as.Lhs) != len(as.Rhs) {
		for _, lhs := range as.Lhs {
			if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" && id.Name != "" {
				delete(capped, id.Name)
				if as.Tok == token.DEFINE && !declaredInBlock[id.Name] {
					delete(lc.taintedVars, id.Name)
				}
			}
		}
		return
	}
	// Evaluate all RHS expressions against incoming state before applying
	// updates so simultaneous assignments preserve Go's evaluation semantics.
	var updates []bindingUpdate
	for i, lhs := range as.Lhs {
		id, ok := lhs.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		rhs := as.Rhs[i]
		// Compound assignments (e.g. n *= 1000000000, n += 100, n <<= 4) invalidate
		// established caps unless the operation is provably non-enlarging and cannot
		// wrap on unsigned underflow.
		if as.Tok != token.ASSIGN && as.Tok != token.DEFINE {
			switch as.Tok {
			case token.QUO_ASSIGN:
				if capped[id.Name] && lc.isPosIntLit(rhs) {
					continue
				}
			case token.SHR_ASSIGN:
				if capped[id.Name] && lc.isNonNegIntLit(rhs) {
					continue
				}
			}
			u := bindingUpdate{name: id.Name, delCapped: true}
			if origin, isTainted := lc.exprTaintOrigin(rhs, capped); isTainted {
				u.setTaint = true
				u.taintOrig = origin
			}
			updates = append(updates, u)
			continue
		}
		if u, ok := lc.evalBindingUpdate(id, rhs, capped); ok {
			updates = append(updates, u)
		}
	}
	for _, u := range updates {
		lc.applyBindingUpdate(u, capped)
	}
}

func (lc *lifecycleChecker) parseIntLit(expr ast.Expr) (int64, bool) {
	if expr == nil {
		return 0, false
	}
	if lc != nil && lc.span.typesInfo != nil {
		if tv, ok := lc.span.typesInfo.Types[expr]; ok && tv.Value != nil && tv.Value.Kind() == constant.Int {
			if n, exact := constant.Int64Val(tv.Value); exact {
				return n, true
			}
			return 0, false
		}
	}
	return parseIntLit(expr)
}

func (lc *lifecycleChecker) isPosIntLit(expr ast.Expr) bool {
	n, ok := lc.parseIntLit(expr)
	return ok && n > 0
}

func (lc *lifecycleChecker) isNonNegIntLit(expr ast.Expr) bool {
	n, ok := lc.parseIntLit(expr)
	return ok && n >= 0
}

func (lc *lifecycleChecker) isConstantIntExpr(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	if lc != nil && lc.span.typesInfo != nil {
		if tv, ok := lc.span.typesInfo.Types[expr]; ok && tv.Value != nil && tv.Value.Kind() == constant.Int {
			return true
		}
	}
	return isConstantIntExpr(expr)
}

func parseIntLit(expr ast.Expr) (int64, bool) {
	expr = unwrapParens(expr)
	switch v := expr.(type) {
	case *ast.BasicLit:
		if v.Kind != token.INT {
			return 0, false
		}
		n, err := strconv.ParseInt(strings.ReplaceAll(v.Value, "_", ""), 0, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	case *ast.UnaryExpr:
		if v.Op == token.SUB {
			n, ok := parseIntLit(v.X)
			if !ok {
				return 0, false
			}
			return -n, true
		}
		if v.Op == token.ADD {
			return parseIntLit(v.X)
		}
	}
	return 0, false
}

func isPosIntLit(expr ast.Expr) bool {
	n, ok := parseIntLit(expr)
	return ok && n > 0
}

func isNonNegIntLit(expr ast.Expr) bool {
	n, ok := parseIntLit(expr)
	return ok && n >= 0
}

func isConstantIntExpr(expr ast.Expr) bool {
	expr = unwrapParens(expr)
	switch v := expr.(type) {
	case *ast.BasicLit:
		return v.Kind == token.INT
	case *ast.UnaryExpr:
		if v.Op == token.ADD || v.Op == token.SUB || v.Op == token.XOR {
			return isConstantIntExpr(v.X)
		}
	case *ast.BinaryExpr:
		return isConstantIntExpr(v.X) && isConstantIntExpr(v.Y)
	}
	return false
}

func (lc *lifecycleChecker) isPreservedCappedExpr(expr ast.Expr, capped map[string]bool) bool {
	if expr == nil {
		return false
	}
	expr = unwrapParens(expr)
	if lc.isConstantIntExpr(expr) {
		return true
	}
	switch v := expr.(type) {
	case *ast.Ident:
		if capped[v.Name] {
			return true
		}
		_, tainted := lc.taintedVars[v.Name]
		return !tainted
	case *ast.UnaryExpr:
		if v.Op == token.ADD {
			return lc.isPreservedCappedExpr(v.X, capped)
		}
		// Negation (-x) and bitwise complement (^x) can wrap/enlarge even a
		// capped operand; do not preserve upper bounds through them.
		return false
	case *ast.CallExpr:
		if fnID, ok := v.Fun.(*ast.Ident); ok && len(v.Args) == 1 {
			if fnID.Name == "len" || fnID.Name == "cap" {
				return true
			}
			if isIntegerSizeType(fnID) {
				// Narrowing or signedness-changing conversions can break an upper
				// bound on input-origin values (e.g. uint32(int8(128))). Only
				// preserve caps when the operand has no input provenance.
				if _, tainted := lc.exprTaintOriginMode(v.Args[0], capped, true); !tainted {
					return lc.isPreservedCappedExpr(v.Args[0], capped)
				}
				return false
			}
		}
		return lc.isMinClampedExpr(v, capped)
	case *ast.BinaryExpr:
		switch v.Op {
		case token.QUO:
			return lc.isPreservedCappedExpr(v.X, capped) && lc.isPosIntLit(v.Y)
		case token.SHR:
			return lc.isPreservedCappedExpr(v.X, capped) && lc.isNonNegIntLit(v.Y)
		}
	}
	return false
}

func (lc *lifecycleChecker) exprTaintOrigin(expr ast.Expr, capped map[string]bool) (string, bool) {
	return lc.exprTaintOriginMode(expr, capped, false)
}

func (lc *lifecycleChecker) exprTaintOriginMode(expr ast.Expr, capped map[string]bool, ignoreCaps bool) (string, bool) {
	if expr == nil {
		return "", false
	}
	expr = unwrapParens(expr)
	switch v := expr.(type) {
	case *ast.Ident:
		if !ignoreCaps && capped[v.Name] {
			return "", false
		}
		origin, ok := lc.taintedVars[v.Name]
		return origin, ok
	case *ast.UnaryExpr:
		switch v.Op {
		case token.ADD:
			// Unary plus preserves input provenance without enlarging value.
			return lc.exprTaintOriginMode(v.X, capped, ignoreCaps)
		case token.SUB, token.XOR:
			// Unary negation and bitwise complement can wrap or enlarge even
			// a capped value (e.g. -uint32(1) == 4294967295, ^uint32(0) ==
			// 4294967295). Preserve provenance and invalidate operand bounds.
			return lc.exprTaintOriginMode(v.X, capped, true)
		}
	case *ast.CallExpr:
		// min(...) clears taint only if at least one argument is bounded (untainted).
		// When ignoreCaps is true (inside enlarging arithmetic such as min(n, 512)*1e9),
		// preserve input provenance so the enlarged result still requires a bound.
		if fnID, ok := v.Fun.(*ast.Ident); ok && fnID.Name == "min" && len(v.Args) > 0 {
			var firstOrigin string
			for _, arg := range v.Args {
				origin, tainted := lc.exprTaintOriginMode(arg, capped, ignoreCaps)
				if !tainted {
					if !ignoreCaps {
						return "", false
					}
					continue
				}
				if firstOrigin == "" {
					firstOrigin = origin
				}
			}
			return firstOrigin, firstOrigin != ""
		}
		// Integer conversions: int(n), int8(n), int64(n), uint32(n), etc.
		// Narrowing or signedness changes can turn a capped value into a huge
		// allocation size (e.g. uint32(int8(128)) == 4294967168). Preserve input
		// provenance and invalidate operand caps conservatively.
		if fnID, ok := v.Fun.(*ast.Ident); ok && isIntegerSizeType(fnID) && len(v.Args) == 1 {
			return lc.exprTaintOriginMode(v.Args[0], capped, true)
		}
		// Wire-decoded lengths: binary.BigEndian.Uint32(...) / LittleEndian.Uint64(...)
		if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
			if strings.HasPrefix(sel.Sel.Name, "Uint") {
				s := formatExprCompact(sel.X)
				if strings.Contains(s, "BigEndian") || strings.Contains(s, "LittleEndian") || strings.Contains(s, "NativeEndian") {
					return fmt.Sprintf("wire value %s.%s(...)", s, sel.Sel.Name), true
				}
			}
		}
	case *ast.BinaryExpr:
		// Preserve non-enlarging arithmetic that cannot underflow on a proven
		// capped expression when evaluating the expression itself (not nested
		// inside enlarging arithmetic).
		if !ignoreCaps {
			switch v.Op {
			case token.QUO:
				if lc.isPreservedCappedExpr(v.X, capped) && lc.isPosIntLit(v.Y) {
					return "", false
				}
			case token.SHR:
				if lc.isPreservedCappedExpr(v.X, capped) && lc.isNonNegIntLit(v.Y) {
					return "", false
				}
			}
		}
		// Arithmetic on an input-origin size (even if the operand itself was capped,
		// e.g. n * 1000000000) preserves input provenance so the result requires a bound.
		switch v.Op {
		case token.ADD, token.SUB, token.MUL, token.SHL:
			if o, ok := lc.exprTaintOriginMode(v.X, capped, true); ok {
				return o, true
			}
			if o, ok := lc.exprTaintOriginMode(v.Y, capped, true); ok {
				return o, true
			}
		case token.QUO, token.SHR:
			if o, ok := lc.exprTaintOriginMode(v.X, capped, true); ok {
				return o, true
			}
		}
	}
	return "", false
}

func (lc *lifecycleChecker) isMinClampedExpr(expr ast.Expr, capped map[string]bool) bool {
	ce, ok := unwrapParens(expr).(*ast.CallExpr)
	if !ok || len(ce.Args) == 0 {
		return false
	}
	id, ok := ce.Fun.(*ast.Ident)
	if !ok || id.Name != "min" {
		return false
	}
	for _, arg := range ce.Args {
		if _, tainted := lc.exprTaintOrigin(arg, capped); !tainted {
			return true
		}
	}
	return false
}

func (lc *lifecycleChecker) analyzeFuncLit(fl *ast.FuncLit) {
	lc.analyzeFuncLitWithState(fl, false, nil, nil, nil)
}

func (lc *lifecycleChecker) analyzeFuncLitWithState(
	fl *ast.FuncLit,
	sync bool,
	callerHeld map[string]*resourceAcquire,
	callerLocked map[string]*resourceAcquire,
	callerCapped map[string]bool,
) {
	if lc.quiet || fl == nil || fl.Body == nil {
		return
	}
	origNextBindingID := lc.nextBindingID
	sub := &lifecycleChecker{
		span:                  lc.span,
		diffHunks:             lc.diffHunks,
		reported:              lc.reported,
		taintedVars:           collectTaintedSizeParamsFromFuncType(fl.Type, lc.taintedVars),
		namedReturns:          collectNamedReturnsFromFuncType(fl.Type),
		nextBindingID:         origNextBindingID,
		varBindingID:          cloneIntMap(lc.varBindingID),
		suppressDiags:         lc.suppressDiags,
		syncIIFE:              sync,
		syncOrigNextBindingID: origNextBindingID,
	}
	subCapped := cloneBoolMap(callerCapped)
	shadowedParams := sub.bindFuncLitParams(fl.Type, subCapped)
	subHeld := make(map[string]*resourceAcquire)
	if sync {
		subHeld = cloneAcquireMap(callerHeld)
	}
	subLocked := cloneAcquireMap(callerLocked)
	endHeld, endLocked, endCapped, endDeferred, exits := sub.walkBlockWithDeclared(fl.Body, subHeld, subLocked, subCapped, nil, shadowedParams)
	var surviving []branchState
	if !exits {
		endLine := lc.span.fset.Position(fl.Body.Rbrace).Line
		for _, acq := range sortedAcquires(endHeld) {
			if sync && !isLocalBindingKey(acq.heldKey(), origNextBindingID) {
				continue
			}
			if endDeferred[acq.heldKey()] == acq.releaseKind {
				continue
			}
			sub.emitLeak(acq, endLine, "function exits")
		}
		if sync {
			applyDeferredReleases(endHeld, endLocked, endDeferred)
			surviving = append(surviving, branchState{
				held:   endHeld,
				locked: endLocked,
				capped: endCapped,
				taint:  cloneStringMap(sub.taintedVars),
			})
		}
	}
	if sync {
		surviving = append(surviving, sub.syncReturns...)
		if len(surviving) > 0 {
			mergedHeld, mergedLocked, mergedCapped, _ := mergeBranchStates(surviving)
			survivingTaints := make([]map[string]string, 0, len(surviving))
			for _, st := range surviving {
				survivingTaints = append(survivingTaints, st.taint)
			}
			mergedTaint := mergeTaintMaps(survivingTaints...)
			if callerHeld != nil {
				for k := range callerHeld {
					if _, stillHeld := mergedHeld[k]; !stillHeld {
						delete(callerHeld, k)
					}
				}
				for k, acq := range mergedHeld {
					if !isLocalBindingKey(k, origNextBindingID) {
						if _, exists := callerHeld[k]; !exists {
							callerHeld[k] = acq
						}
					}
				}
			}
			if callerLocked != nil {
				for k := range callerLocked {
					if _, stillLocked := mergedLocked[k]; !stillLocked {
						delete(callerLocked, k)
					}
				}
				for k, acq := range mergedLocked {
					if !isLocalBindingKey(k, origNextBindingID) {
						if _, exists := callerLocked[k]; !exists {
							callerLocked[k] = acq
						}
					}
				}
			}
			if callerCapped != nil {
				for k := range callerCapped {
					if shadowedParams[k] {
						continue
					}
					if !mergedCapped[k] {
						delete(callerCapped, k)
					}
				}
			}
			for k := range lc.taintedVars {
				if shadowedParams[k] {
					continue
				}
				if _, still := mergedTaint[k]; !still {
					delete(lc.taintedVars, k)
				}
			}
			for k, orig := range mergedTaint {
				if shadowedParams[k] {
					continue
				}
				if _, exists := lc.taintedVars[k]; !exists {
					lc.taintedVars[k] = orig
				}
			}
		}
		if sub.nextBindingID > lc.nextBindingID {
			lc.nextBindingID = sub.nextBindingID
		}
	}
	lc.diags = append(lc.diags, sub.diags...)
}

func (lc *lifecycleChecker) checkCallAlloc(ce *ast.CallExpr, capped map[string]bool) {
	if lc.quiet || ce == nil {
		return
	}
	line := lc.span.fset.Position(ce.Pos()).Line
	// make([]T, len[, cap])
	if id, ok := ce.Fun.(*ast.Ident); ok && id.Name == "make" && len(ce.Args) >= 2 {
		if _, isSlice := ce.Args[0].(*ast.ArrayType); isSlice {
			for _, szArg := range ce.Args[1:] {
				if origin, tainted := lc.exprTaintOrigin(szArg, capped); tainted {
					lc.emit(StaticDiagnostic{
						Path:     lc.span.relPath,
						Line:     line,
						Severity: "high",
						Category: "security",
						Rule:     "unbounded-alloc-from-input",
						Title:    "Unbounded slice allocation from input size",
						Message:  fmt.Sprintf("make(..., %s) allocates directly from uncapped %s without a preceding upper-bound check (e.g. if n > max || min(n, max)).", formatExprCompact(szArg), origin),
					})
					break
				}
			}
		}
		return
	}
	// bytes.NewBuffer(buf) where size is tainted (usually a make call already handled)
	// or buf.Grow(n) where n is an uncapped tainted parameter/wire value.
	if sel, ok := ce.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Grow" && len(ce.Args) == 1 {
		if origin, tainted := lc.exprTaintOrigin(ce.Args[0], capped); tainted {
			lc.emit(StaticDiagnostic{
				Path:     lc.span.relPath,
				Line:     line,
				Severity: "high",
				Category: "security",
				Rule:     "unbounded-alloc-from-input",
				Title:    "Unbounded buffer Grow from input size",
				Message:  fmt.Sprintf("%s.Grow(%s) allocates directly from uncapped %s without a preceding upper-bound check.", formatExprCompact(sel.X), formatExprCompact(ce.Args[0]), origin),
			})
		}
	}
}

// applyPositiveCapGuards records variables bounded inside an `if` body whose
// condition contains `n < cap` / `n <= cap` (conjunction `&&`), provided the
// opposite operand has a proven bound (untainted or already capped).
func (lc *lifecycleChecker) applyPositiveCapGuards(cond ast.Expr, capped map[string]bool) {
	if cond == nil {
		return
	}
	cond = unwrapParens(cond)
	if be, ok := cond.(*ast.BinaryExpr); ok {
		if be.Op == token.LAND {
			lc.applyPositiveCapGuards(be.X, capped)
			lc.applyPositiveCapGuards(be.Y, capped)
			return
		}
		if name, bound, ok := matchUpperBoundIdent(be, false); ok && lc.hasProvenBound(bound, capped) {
			capped[name] = true
		}
	}
}

// applyNegativeCapGuards records variables bounded when a guard condition like
// `n > cap` / `n >= cap` (disjunction `||`) exited/returned (or for the `else`
// branch), provided the opposite operand has a proven bound (untainted or already capped).
func (lc *lifecycleChecker) applyNegativeCapGuards(cond ast.Expr, capped map[string]bool, apply bool) {
	if cond == nil || !apply {
		return
	}
	cond = unwrapParens(cond)
	if be, ok := cond.(*ast.BinaryExpr); ok {
		if be.Op == token.LOR {
			lc.applyNegativeCapGuards(be.X, capped, true)
			lc.applyNegativeCapGuards(be.Y, capped, true)
			return
		}
		if name, bound, ok := matchUpperBoundIdent(be, true); ok && lc.hasProvenBound(bound, capped) {
			capped[name] = true
		}
	}
}

func (lc *lifecycleChecker) hasProvenBound(expr ast.Expr, capped map[string]bool) bool {
	if expr == nil {
		return false
	}
	_, tainted := lc.exprTaintOrigin(expr, capped)
	return !tainted
}

// matchUpperBoundIdent returns the identifier being upper-bounded by be along
// with its opposing bound expression.
// When negated is false, matches `n < cap` / `n <= cap` / `cap > n` / `cap >= n`.
// When negated is true, matches `n > cap` / `n >= cap` / `cap < n` / `cap <= n`.
func matchUpperBoundIdent(be *ast.BinaryExpr, negated bool) (string, ast.Expr, bool) {
	if be == nil {
		return "", nil, false
	}
	x := unwrapParens(be.X)
	y := unwrapParens(be.Y)
	xID, xOK := x.(*ast.Ident)
	yID, yOK := y.(*ast.Ident)
	if !negated {
		if xOK && (be.Op == token.LSS || be.Op == token.LEQ) && xID.Name != "nil" {
			return xID.Name, y, true
		}
		if yOK && (be.Op == token.GTR || be.Op == token.GEQ) && yID.Name != "nil" {
			return yID.Name, x, true
		}
		return "", nil, false
	}
	if xOK && (be.Op == token.GTR || be.Op == token.GEQ) && xID.Name != "nil" {
		return xID.Name, y, true
	}
	if yOK && (be.Op == token.LSS || be.Op == token.LEQ) && yID.Name != "nil" {
		return yID.Name, x, true
	}
	return "", nil, false
}

func formatExprCompact(expr ast.Expr) string {
	var buf bytes.Buffer
	if expr == nil {
		return ""
	}
	formatExprTo(&buf, expr)
	return buf.String()
}

func formatExprTo(buf *bytes.Buffer, expr ast.Expr) {
	switch v := expr.(type) {
	case *ast.Ident:
		buf.WriteString(v.Name)
	case *ast.SelectorExpr:
		formatExprTo(buf, v.X)
		buf.WriteByte('.')
		buf.WriteString(v.Sel.Name)
	case *ast.StarExpr:
		buf.WriteByte('*')
		formatExprTo(buf, v.X)
	case *ast.UnaryExpr:
		buf.WriteString(v.Op.String())
		formatExprTo(buf, v.X)
	case *ast.BinaryExpr:
		formatExprTo(buf, v.X)
		buf.WriteByte(' ')
		buf.WriteString(v.Op.String())
		buf.WriteByte(' ')
		formatExprTo(buf, v.Y)
	case *ast.ParenExpr:
		buf.WriteByte('(')
		formatExprTo(buf, v.X)
		buf.WriteByte(')')
	case *ast.CallExpr:
		formatExprTo(buf, v.Fun)
		buf.WriteByte('(')
		for i, arg := range v.Args {
			if i > 0 {
				buf.WriteString(", ")
			}
			formatExprTo(buf, arg)
		}
		buf.WriteByte(')')
	case *ast.BasicLit:
		buf.WriteString(v.Value)
	case *ast.IndexExpr:
		formatExprTo(buf, v.X)
		buf.WriteByte('[')
		formatExprTo(buf, v.Index)
		buf.WriteByte(']')
	default:
		buf.WriteString("expr")
	}
}
