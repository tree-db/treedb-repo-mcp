package mcpserver

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

const (
	maxFleetImpactSymbols  = 10
	maxFleetImpactHits     = 25
	maxFleetImpactWorkers  = 8
	fleetImpactTimeout     = 45 * time.Millisecond
	maxConsumerGoFileBytes = 512 << 10 // 512 KiB per consumer Go file parsed for receiver resolution
)

// FleetCallerHit describes one downstream call site in a sibling registered repo
// that references a public API symbol changed in the reviewed repository.
type FleetCallerHit struct {
	Repo               string `json:"repo"`
	Path               string `json:"path"`
	Line               int    `json:"line"`
	CallerName         string `json:"caller_name,omitempty"`
	TargetSymbol       string `json:"target_symbol"`
	TargetSigChanged   bool   `json:"target_sig_changed,omitempty"`
	UnresolvedReceiver bool   `json:"unresolved_receiver,omitempty"`
}

// FleetImpactSummary aggregates bounded cross-repo caller hits across sibling
// repositories registered in multi-repo mode.
type FleetImpactSummary struct {
	Hits      []FleetCallerHit `json:"hits,omitempty"`
	Notes     []string         `json:"notes,omitempty"`
	Truncated bool             `json:"truncated,omitempty"`
}

type reviewContextWithFleetResponse struct {
	search.ReviewContextResponse
	FleetImpact *FleetImpactSummary `json:"fleet_impact,omitempty"`
}

// decodeIncludeFleetImpact reads the optional boolean include_fleet_impact arg
// without modifying shared reviewContextParams pagination fingerprints.
func decodeIncludeFleetImpact(args jsoncodec.RawMessage) (bool, error) {
	if len(args) == 0 {
		return true, nil
	}
	var ptr *bool
	err := jsoncodec.DecodeObjectStrict(args, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) != "include_fleet_impact" {
			return nil
		}
		var parseErr error
		ptr, parseErr = jsoncodec.BoolPtr(val, dt)
		return parseErr
	})
	if err != nil {
		return false, err
	}
	if ptr == nil {
		return true, nil
	}
	return *ptr, nil
}

type fleetTargetSymbol struct {
	query            string
	priority         int
	signatureChanged bool
	path             string
	name             string
	kind             string
}

func fleetSymbolPriority(s search.ChangedSymbolDelta) int {
	switch {
	case s.ChangeKind == "removed":
		return 0
	case s.SignatureChanged:
		return 1
	default:
		return 2
	}
}

func fleetSymbolQuery(s search.ChangedSymbolDelta) string {
	if q := strings.TrimSpace(s.QualifiedName); q != "" {
		return q
	}
	return strings.TrimSpace(s.Name)
}

func selectFleetImpactSymbols(changed []search.ChangedSymbolDelta, limit int) ([]fleetTargetSymbol, bool) {
	if len(changed) == 0 || limit <= 0 {
		return nil, false
	}
	candidates := make([]fleetTargetSymbol, 0, len(changed))
	for _, s := range changed {
		if !s.IsPublicAPI {
			continue
		}
		q := fleetSymbolQuery(s)
		if q == "" {
			continue
		}
		candidates = append(candidates, fleetTargetSymbol{
			query:            q,
			priority:         fleetSymbolPriority(s),
			signatureChanged: s.SignatureChanged,
			path:             s.Path,
			name:             s.Name,
			kind:             s.Kind,
		})
	}
	if len(candidates) == 0 {
		return nil, false
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.priority != b.priority {
			return a.priority < b.priority
		}
		if a.path != b.path {
			return a.path < b.path
		}
		if a.name != b.name {
			return a.name < b.name
		}
		return a.query < b.query
	})

	seen := make(map[string]struct{}, len(candidates))
	selected := make([]fleetTargetSymbol, 0, min(len(candidates), limit))
	truncated := false
	for _, c := range candidates {
		pkgDir := path.Dir(strings.TrimPrefix(strings.ReplaceAll(c.path, "\\", "/"), "./"))
		key := strings.ToLower(pkgDir + "\x00" + c.query)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if len(selected) >= limit {
			truncated = true
			break
		}
		selected = append(selected, c)
	}
	return selected, truncated
}

// computeFleetImpact queries registered sibling repos (excluding selfRepo) for
// callers of changed public API symbols. It is strictly bounded (<= 10 symbols,
// <= 25 hits, < 50ms fan-out deadline) and fail-open per sibling repo.
func computeFleetImpact(
	ctx context.Context,
	targets []RepoTarget,
	selfRepo string,
	changed []search.ChangedSymbolDelta,
) *FleetImpactSummary {
	if len(targets) == 0 || len(changed) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}

	symbols, symbolsTruncated := selectFleetImpactSymbols(changed, maxFleetImpactSymbols)
	if len(symbols) == 0 {
		return nil
	}

	selfNorm := strings.TrimSpace(selfRepo)
	siblings := make([]RepoTarget, 0, len(targets))
	seenRepos := make(map[string]struct{}, len(targets))
	var selfTarget *RepoTarget
	for i := range targets {
		t := targets[i]
		name := strings.TrimSpace(t.Name)
		if name == "" {
			continue
		}
		if strings.EqualFold(name, selfNorm) {
			cp := t
			selfTarget = &cp
			continue
		}
		low := strings.ToLower(name)
		if _, dup := seenRepos[low]; dup {
			continue
		}
		seenRepos[low] = struct{}{}
		t.Name = name
		siblings = append(siblings, t)
	}
	if len(siblings) == 0 {
		return nil
	}

	qCtx, cancel := context.WithTimeout(ctx, fleetImpactTimeout)
	defer cancel()

	prov := fleetProviderIdentity{
		selfRepo:    selfNorm,
		repoBase:    path.Base(selfNorm),
		declaredPkg: make(map[string]string, len(symbols)),
	}
	if selfTarget != nil && selfTarget.Engine != nil && selfTarget.Engine.Store() != nil {
		repoDir := strings.TrimSpace(selfTarget.Engine.Store().Config().RepoDir)
		if repoDir != "" {
			prov.modulePath = readGoModulePath(repoDir)
			for _, sym := range symbols {
				relDir := path.Dir(strings.TrimPrefix(strings.ReplaceAll(sym.path, "\\", "/"), "./"))
				if _, ok := prov.declaredPkg[relDir]; ok {
					continue
				}
				prov.declaredPkg[relDir] = readGoPackageClauseName(filepath.Join(repoDir, filepath.FromSlash(relDir)))
			}
		}
	}

	type siblingResult struct {
		idx       int
		hits      []FleetCallerHit
		note      string
		truncated bool
	}
	results := make([]siblingResult, len(siblings))
	completed := make([]bool, len(siblings))

	workers := len(siblings)
	if workers > maxFleetImpactWorkers {
		workers = maxFleetImpactWorkers
	}
	work := make(chan int, len(siblings))
	for i := range siblings {
		work <- i
	}
	close(work)
	doneCh := make(chan siblingResult, len(siblings))

	for w := 0; w < workers; w++ {
		go func() {
			for idx := range work {
				t := siblings[idx]
				sr := siblingResult{idx: idx}
				if qCtx.Err() != nil {
					sr.note = fleetSkipNote(t.Name, qCtx.Err())
					doneCh <- sr
					continue
				}
				if t.Engine == nil || t.Engine.Store() == nil {
					sr.note = "skipped " + t.Name + ": unavailable"
					doneCh <- sr
					continue
				}
				if t.Engine.Store().RepoEdges == nil {
					sr.note = "skipped " + t.Name + ": call graph unavailable"
					doneCh <- sr
					continue
				}
				var consumerRoot *os.Root
				if consumerRepoDir := strings.TrimSpace(t.Engine.Store().Config().RepoDir); consumerRepoDir != "" {
					if r, rErr := os.OpenRoot(consumerRepoDir); rErr == nil {
						consumerRoot = r
					}
				}
				consumerFiles := make(map[string]*parsedGoConsumerFile)
				for _, sym := range symbols {
					if qCtx.Err() != nil {
						sr.note = fleetSkipNote(t.Name, qCtx.Err())
						break
					}
					resp, err := t.Engine.CodeGraph(qCtx, search.CodeGraphOptions{
						Symbol: sym.query,
						Mode:   "callers",
						TopK:   maxFleetImpactHits,
					})
					if err != nil {
						sr.note = fleetSkipNote(t.Name, err)
						break
					}
					for _, edge := range resp.Callers {
						match := classifyFleetEdge(qCtx, edge, prov, sym, consumerRoot, consumerFiles)
						if match == fleetEdgeNoMatch {
							continue
						}
						caller := edge.CallerName
						if caller == "" {
							caller = edge.CallerQualifiedName
						}
						sr.hits = append(sr.hits, FleetCallerHit{
							Repo:               t.Name,
							Path:               edge.Path,
							Line:               edge.Line,
							CallerName:         caller,
							TargetSymbol:       sym.query,
							TargetSigChanged:   sym.signatureChanged,
							UnresolvedReceiver: match == fleetEdgeUnresolvedReceiver,
						})
					}
					if len(resp.Callers) >= maxFleetImpactHits {
						sr.truncated = true
					}
				}
				if consumerRoot != nil {
					_ = consumerRoot.Close()
				}
				doneCh <- sr
			}
		}()
	}

	remaining := len(siblings)
	timedOut := false
	for remaining > 0 && !timedOut {
		select {
		case sr := <-doneCh:
			results[sr.idx] = sr
			completed[sr.idx] = true
			remaining--
		case <-qCtx.Done():
			timedOut = true
		}
	}
	if timedOut {
		for i, t := range siblings {
			if !completed[i] {
				results[i].note = fleetSkipNote(t.Name, qCtx.Err())
			}
		}
	}

	symPriority := make(map[string]int, len(symbols))
	for _, sym := range symbols {
		symPriority[sym.query] = sym.priority
	}

	type hitDedupKey struct {
		repo         string
		path         string
		line         int
		callerName   string
		targetSymbol string
	}
	seenHits := make(map[hitDedupKey]struct{}, maxFleetImpactHits)
	var hits []FleetCallerHit
	var notes []string
	truncated := symbolsTruncated
	for _, sr := range results {
		if sr.note != "" {
			notes = append(notes, sr.note)
		}
		if sr.truncated {
			truncated = true
		}
		for _, h := range sr.hits {
			dk := hitDedupKey{
				repo:         h.Repo,
				path:         h.Path,
				line:         h.Line,
				callerName:   h.CallerName,
				targetSymbol: h.TargetSymbol,
			}
			if _, dup := seenHits[dk]; dup {
				continue
			}
			seenHits[dk] = struct{}{}
			hits = append(hits, h)
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		pa, pb := symPriority[a.TargetSymbol], symPriority[b.TargetSymbol]
		if pa != pb {
			return pa < pb
		}
		if a.TargetSigChanged != b.TargetSigChanged {
			return a.TargetSigChanged
		}
		if a.TargetSymbol != b.TargetSymbol {
			return a.TargetSymbol < b.TargetSymbol
		}
		if a.UnresolvedReceiver != b.UnresolvedReceiver {
			return !a.UnresolvedReceiver
		}
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.CallerName < b.CallerName
	})
	if len(hits) > maxFleetImpactHits {
		hits = hits[:maxFleetImpactHits]
		truncated = true
	}
	sort.Strings(notes)

	if len(hits) == 0 && len(notes) == 0 && !truncated {
		return nil
	}
	return &FleetImpactSummary{
		Hits:      hits,
		Notes:     notes,
		Truncated: truncated,
	}
}

type fleetProviderIdentity struct {
	selfRepo    string
	repoBase    string
	modulePath  string
	declaredPkg map[string]string
}

func (p fleetProviderIdentity) expectedImportPath(relDir string) string {
	if p.modulePath == "" {
		return ""
	}
	if relDir == "" || relDir == "." || relDir == "/" {
		return p.modulePath
	}
	return p.modulePath + "/" + relDir
}

type fleetEdgeMatch int

const (
	fleetEdgeNoMatch fleetEdgeMatch = iota
	fleetEdgeVerified
	fleetEdgeUnresolvedReceiver
)

type receiverOrigin int

const (
	receiverOriginUnknown receiverOrigin = iota
	receiverOriginProvider
	receiverOriginOther
)

type parsedGoConsumerImport struct {
	alias string // explicit alias, ".", "_", or ""
	path  string
}

type parsedGoConsumerFile struct {
	fset        *token.FileSet
	file        *ast.File
	imports     []parsedGoConsumerImport
	importNames map[string]struct{} // all non-blank, non-dot local import identifiers
	localTypes  map[string]struct{}
	structFlds  map[string]map[string]ast.Expr // struct type name -> field name -> type expr
	pkgVars     []goVarDeclEntry
}

type goVarDeclEntry struct {
	name string
	typ  ast.Expr
	val  ast.Expr
}

func readGoModulePath(repoDir string) string {
	raw, err := os.ReadFile(filepath.Join(repoDir, "go.mod"))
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
			return strings.TrimSpace(mod)
		}
	}
	return ""
}

func readGoPackageClauseName(absDir string) string {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return ""
	}
	fset := token.NewFileSet()
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if f, pErr := parser.ParseFile(fset, filepath.Join(absDir, name), nil, parser.PackageClauseOnly); pErr == nil && f != nil && f.Name != nil {
			if pkg := strings.TrimSpace(f.Name.Name); pkg != "" && pkg != "main" {
				return pkg
			}
		}
	}
	return ""
}

func parseGoConsumerFile(root *os.Root, relPath string) *parsedGoConsumerFile {
	if root == nil {
		return nil
	}
	norm := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relPath, "\\", "/")), "./")
	if norm == "" || norm == "." || strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "..") {
		return nil
	}
	f, err := root.Open(filepath.FromSlash(norm))
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxConsumerGoFileBytes {
		return nil
	}
	src, err := io.ReadAll(io.LimitReader(f, maxConsumerGoFileBytes+1))
	if err != nil || int64(len(src)) > maxConsumerGoFileBytes {
		return nil
	}
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, norm, src, 0)
	if file == nil {
		return nil
	}
	cf := &parsedGoConsumerFile{
		fset:        fset,
		file:        file,
		importNames: make(map[string]struct{}, len(file.Imports)),
		localTypes:  make(map[string]struct{}),
		structFlds:  make(map[string]map[string]ast.Expr),
	}
	for _, imp := range file.Imports {
		if imp == nil || imp.Path == nil {
			continue
		}
		impPath, uErr := strconv.Unquote(imp.Path.Value)
		if uErr != nil {
			impPath = strings.Trim(imp.Path.Value, `"`)
		}
		if impPath == "" {
			continue
		}
		alias := ""
		if imp.Name != nil {
			alias = strings.TrimSpace(imp.Name.Name)
		}
		cf.imports = append(cf.imports, parsedGoConsumerImport{alias: alias, path: impPath})
		if alias == "_" || alias == "." {
			continue
		}
		if alias != "" {
			cf.importNames[alias] = struct{}{}
		} else if def := goImportDefaultName(impPath); def != "" {
			cf.importNames[def] = struct{}{}
		}
	}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		switch gd.Tok {
		case token.TYPE:
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil || ts.Name.Name == "" {
					continue
				}
				cf.localTypes[ts.Name.Name] = struct{}{}
				if st, ok := ts.Type.(*ast.StructType); ok && st.Fields != nil {
					flds := make(map[string]ast.Expr, len(st.Fields.List))
					for _, fld := range st.Fields.List {
						for _, id := range fld.Names {
							if id != nil && id.Name != "" && id.Name != "_" {
								flds[id.Name] = fld.Type
							}
						}
					}
					cf.structFlds[ts.Name.Name] = flds
				}
			}
		case token.VAR:
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, id := range vs.Names {
					if id == nil || id.Name == "" || id.Name == "_" {
						continue
					}
					var val ast.Expr
					if len(vs.Values) == len(vs.Names) {
						val = vs.Values[i]
					} else if len(vs.Values) == 1 && i == 0 {
						val = vs.Values[0]
					}
					cf.pkgVars = append(cf.pkgVars, goVarDeclEntry{
						name: id.Name,
						typ:  vs.Type,
						val:  val,
					})
				}
			}
		}
	}
	return cf
}

func goImportDefaultName(impPath string) string {
	base := path.Base(impPath)
	if base == "" || base == "." || base == "/" {
		return ""
	}
	if len(base) >= 2 && base[0] == 'v' && isAllDigits(base[1:]) {
		parent := path.Base(path.Dir(impPath))
		if parent != "" && parent != "." && parent != "/" {
			return parent
		}
	}
	return base
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func matchProviderImports(cf *parsedGoConsumerFile, prov fleetProviderIdentity, relDir string, sym fleetTargetSymbol) (localNames map[string]struct{}, hasDotImport bool) {
	expectedImp := prov.expectedImportPath(relDir)
	declaredPkg := prov.declaredPkg[relDir]
	dirBase := ""
	if d := path.Base(relDir); d != "" && d != "." && d != "/" {
		dirBase = d
	}
	repoBase := ""
	repoStripped := ""
	if prov.repoBase != "" && prov.repoBase != "." && prov.repoBase != "/" {
		repoBase = prov.repoBase
		if s := strings.TrimPrefix(repoBase, "go-"); s != repoBase && s != "" {
			repoStripped = s
		}
	}

	for _, imp := range cf.imports {
		if imp.alias == "_" {
			continue
		}
		matched := false
		if expectedImp != "" {
			matched = imp.path == expectedImp
		} else {
			def := goImportDefaultName(imp.path)
			if def != "" {
				if declaredPkg != "" && strings.EqualFold(def, declaredPkg) {
					matched = true
				} else if dirBase != "" && strings.EqualFold(def, dirBase) {
					matched = true
				} else if repoBase != "" && strings.EqualFold(def, repoBase) {
					matched = true
				} else if repoStripped != "" && strings.EqualFold(def, repoStripped) {
					matched = true
				}
			}
		}
		if !matched {
			continue
		}
		if imp.alias == "." {
			hasDotImport = true
			continue
		}
		if localNames == nil {
			localNames = make(map[string]struct{}, 2)
		}
		if imp.alias != "" {
			localNames[imp.alias] = struct{}{}
			continue
		}
		if declaredPkg != "" {
			localNames[declaredPkg] = struct{}{}
		}
		if def := goImportDefaultName(imp.path); def != "" {
			localNames[def] = struct{}{}
		}
	}
	return localNames, hasDotImport
}

func classifyFleetEdge(
	ctx context.Context,
	edge search.CodeGraphEdgeHit,
	prov fleetProviderIdentity,
	sym fleetTargetSymbol,
	consumerRoot *os.Root,
	consumerFiles map[string]*parsedGoConsumerFile,
) fleetEdgeMatch {
	q := strings.TrimSpace(edge.CalleeQualifiedName)
	if q == "" {
		return fleetEdgeNoMatch
	}
	var prefix string
	if idx := strings.Index(q, "::"); idx > 0 {
		prefix = q[:idx]
	} else if idx := strings.IndexByte(q, '.'); idx > 0 {
		prefix = q[:idx]
	} else {
		// Reject bare unqualified name collisions (e.g. local Close()).
		return fleetEdgeNoMatch
	}
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return fleetEdgeNoMatch
	}

	relDir := path.Dir(strings.TrimPrefix(strings.ReplaceAll(sym.path, "\\", "/"), "./"))
	declaredPkg := prov.declaredPkg[relDir]
	isGo := strings.EqualFold(edge.Lang, "go") || strings.HasSuffix(strings.ToLower(edge.Path), ".go")
	if !isGo || consumerRoot == nil || (ctx != nil && ctx.Err() != nil) {
		if fleetEdgeMatchesProvider(q, prov.selfRepo, declaredPkg, sym) {
			return fleetEdgeVerified
		}
		return fleetEdgeNoMatch
	}

	cf, cached := consumerFiles[edge.Path]
	if !cached {
		cf = parseGoConsumerFile(consumerRoot, edge.Path)
		consumerFiles[edge.Path] = cf
	}
	if cf == nil {
		if fleetEdgeMatchesProvider(q, prov.selfRepo, declaredPkg, sym) {
			return fleetEdgeVerified
		}
		return fleetEdgeNoMatch
	}

	localNames, hasDotImport := matchProviderImports(cf, prov, relDir, sym)
	if len(localNames) == 0 && !hasDotImport {
		// Consumer file does not import the provider package.
		return fleetEdgeNoMatch
	}
	if _, ok := localNames[prefix]; ok {
		return fleetEdgeVerified
	}

	recvType := ""
	if dot := strings.IndexByte(sym.query, '.'); dot > 0 {
		recvType = strings.TrimSpace(sym.query[:dot])
	}
	isMethod := strings.EqualFold(sym.kind, "method") || recvType != ""
	if !isMethod {
		return fleetEdgeNoMatch
	}

	if recvType != "" && prefix == recvType {
		if _, hasLocal := cf.localTypes[recvType]; !hasLocal {
			return fleetEdgeVerified
		}
		return fleetEdgeUnresolvedReceiver
	}

	switch resolveGoReceiverOrigin(cf, edge, prefix, localNames, hasDotImport, recvType) {
	case receiverOriginProvider:
		return fleetEdgeVerified
	case receiverOriginOther:
		return fleetEdgeNoMatch
	default:
		return fleetEdgeUnresolvedReceiver
	}
}

func resolveGoReceiverOrigin(
	cf *parsedGoConsumerFile,
	edge search.CodeGraphEdgeHit,
	prefix string,
	localNames map[string]struct{},
	hasDotImport bool,
	recvType string,
) receiverOrigin {
	bindings := make(map[string]receiverOrigin)
	allImportNames := cf.importNames
	// Ensure provider aliases are always recognized as import names even if declaredPkg differed from path.Base.
	if len(localNames) > 0 {
		allImportNames = make(map[string]struct{}, len(cf.importNames)+len(localNames))
		for k := range cf.importNames {
			allImportNames[k] = struct{}{}
		}
		for k := range localNames {
			allImportNames[k] = struct{}{}
		}
	}

	evalType := func(expr ast.Expr) receiverOrigin {
		return classifyGoTypeExpr(expr, localNames, allImportNames, hasDotImport, recvType, cf.localTypes)
	}
	evalExpr := func(expr ast.Expr, recvIdent, recvStructName string) receiverOrigin {
		return classifyGoValueExpr(expr, bindings, localNames, allImportNames, hasDotImport, recvType, cf.localTypes, recvIdent, recvStructName, cf.structFlds)
	}

	for _, v := range cf.pkgVars {
		var o receiverOrigin
		if v.typ != nil {
			o = evalType(v.typ)
		}
		if o == receiverOriginUnknown && v.val != nil {
			o = evalExpr(v.val, "", "")
		}
		if o != receiverOriginUnknown {
			bindings[v.name] = o
		}
	}

	var enclosing *ast.FuncDecl
	for _, decl := range cf.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		start := cf.fset.PositionFor(fn.Pos(), false).Line
		end := cf.fset.PositionFor(fn.End(), false).Line
		if edge.Line >= start && edge.Line <= end {
			enclosing = fn
			break
		}
		if enclosing == nil && edge.CallerName != "" && fn.Name != nil && fn.Name.Name == edge.CallerName {
			enclosing = fn
		}
	}
	if enclosing == nil {
		if o, ok := bindings[prefix]; ok {
			return o
		}
		return receiverOriginUnknown
	}

	recvIdent := ""
	recvStructName := ""
	if enclosing.Recv != nil && len(enclosing.Recv.List) > 0 {
		fld := enclosing.Recv.List[0]
		if len(fld.Names) > 0 && fld.Names[0] != nil {
			recvIdent = fld.Names[0].Name
			if o := evalType(fld.Type); o != receiverOriginUnknown {
				bindings[recvIdent] = o
			}
		}
		if rt := unwrapGoTypeIdent(fld.Type); rt != "" {
			if _, ok := cf.structFlds[rt]; ok {
				recvStructName = rt
			}
		}
	}

	recordFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, fld := range fl.List {
			o := evalType(fld.Type)
			if o == receiverOriginUnknown {
				continue
			}
			for _, id := range fld.Names {
				if id != nil && id.Name != "" && id.Name != "_" {
					bindings[id.Name] = o
				}
			}
		}
	}
	recordFields(enclosing.Type.Params)

	recordAssign := func(lhs, rhs []ast.Expr) {
		if len(lhs) == len(rhs) {
			for i, l := range lhs {
				id, ok := l.(*ast.Ident)
				if !ok || id == nil || id.Name == "" || id.Name == "_" {
					continue
				}
				if o := evalExpr(rhs[i], recvIdent, recvStructName); o != receiverOriginUnknown {
					bindings[id.Name] = o
				}
			}
			return
		}
		if len(rhs) == 1 && len(lhs) > 0 {
			if id, ok := lhs[0].(*ast.Ident); ok && id != nil && id.Name != "" && id.Name != "_" {
				if o := evalExpr(rhs[0], recvIdent, recvStructName); o != receiverOriginUnknown {
					bindings[id.Name] = o
				}
			}
		}
	}

	ast.Inspect(enclosing.Body, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		startLine := cf.fset.PositionFor(n.Pos(), false).Line
		if edge.Line > 0 && startLine > edge.Line {
			return false
		}
		switch s := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.BlockStmt:
			endLine := cf.fset.PositionFor(n.End(), false).Line
			if edge.Line > 0 && endLine < edge.Line {
				return false
			}
		case *ast.FuncLit:
			endLine := cf.fset.PositionFor(s.End(), false).Line
			if edge.Line >= startLine && edge.Line <= endLine {
				recordFields(s.Type.Params)
				return true
			}
			return false
		case *ast.AssignStmt:
			recordAssign(s.Lhs, s.Rhs)
		case *ast.DeclStmt:
			gd, ok := s.Decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				return true
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, id := range vs.Names {
					if id == nil || id.Name == "" || id.Name == "_" {
						continue
					}
					var o receiverOrigin
					if vs.Type != nil {
						o = evalType(vs.Type)
					}
					if o == receiverOriginUnknown {
						if len(vs.Values) == len(vs.Names) {
							o = evalExpr(vs.Values[i], recvIdent, recvStructName)
						} else if len(vs.Values) == 1 && i == 0 {
							o = evalExpr(vs.Values[0], recvIdent, recvStructName)
						}
					}
					if o != receiverOriginUnknown {
						bindings[id.Name] = o
					}
				}
			}
		}
		return true
	})

	// If the call on edge.Line is a field selector `recv.prefix.Method(...)`, prefer the struct field type.
	if edge.Line > 0 && recvIdent != "" && recvStructName != "" {
		foundField := receiverOriginUnknown
		ast.Inspect(enclosing.Body, func(n ast.Node) bool {
			if n == nil || foundField != receiverOriginUnknown {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if cf.fset.PositionFor(call.Pos(), false).Line != edge.Line {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel == nil || sel.Sel.Name != edge.CalleeName {
				return true
			}
			if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel != nil && inner.Sel.Name == prefix {
				if id, ok := inner.X.(*ast.Ident); ok && id.Name == recvIdent {
					if flds, ok := cf.structFlds[recvStructName]; ok {
						if fType, ok := flds[prefix]; ok {
							foundField = evalType(fType)
						}
					}
				}
			}
			return false
		})
		if foundField != receiverOriginUnknown {
			return foundField
		}
	}

	if o, ok := bindings[prefix]; ok {
		return o
	}
	return receiverOriginUnknown
}

func unwrapGoTypeIdent(expr ast.Expr) string {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return strings.TrimSpace(e.Name)
		default:
			return ""
		}
	}
	return ""
}

func classifyGoTypeExpr(
	expr ast.Expr,
	localNames map[string]struct{},
	allImportNames map[string]struct{},
	hasDotImport bool,
	recvType string,
	localTypes map[string]struct{},
) receiverOrigin {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.SelectorExpr:
			if id, ok := e.X.(*ast.Ident); ok && id != nil && e.Sel != nil {
				if _, isProv := localNames[id.Name]; isProv {
					if recvType == "" || e.Sel.Name == recvType {
						return receiverOriginProvider
					}
					return receiverOriginUnknown
				}
				if _, isImp := allImportNames[id.Name]; isImp {
					return receiverOriginOther
				}
			}
			return receiverOriginUnknown
		case *ast.Ident:
			name := e.Name
			if hasDotImport && recvType != "" && name == recvType {
				if _, local := localTypes[name]; local {
					return receiverOriginUnknown
				}
				return receiverOriginProvider
			}
			if _, local := localTypes[name]; local {
				return receiverOriginOther
			}
			if isGoBuiltinType(name) {
				return receiverOriginOther
			}
			return receiverOriginUnknown
		case *ast.InterfaceType, *ast.StructType, *ast.MapType, *ast.ChanType, *ast.ArrayType, *ast.FuncType:
			return receiverOriginOther
		default:
			return receiverOriginUnknown
		}
	}
	return receiverOriginUnknown
}

func classifyGoValueExpr(
	expr ast.Expr,
	bindings map[string]receiverOrigin,
	localNames map[string]struct{},
	allImportNames map[string]struct{},
	hasDotImport bool,
	recvType string,
	localTypes map[string]struct{},
	recvIdent, recvStructName string,
	structFlds map[string]map[string]ast.Expr,
) receiverOrigin {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.UnaryExpr:
			if e.Op == token.AND {
				expr = e.X
				continue
			}
			return receiverOriginUnknown
		case *ast.CompositeLit:
			return classifyGoTypeExpr(e.Type, localNames, allImportNames, hasDotImport, recvType, localTypes)
		case *ast.CallExpr:
			switch fn := e.Fun.(type) {
			case *ast.SelectorExpr:
				if id, ok := fn.X.(*ast.Ident); ok && id != nil {
					if _, isProv := localNames[id.Name]; isProv {
						return receiverOriginProvider
					}
					if _, isImp := allImportNames[id.Name]; isImp {
						return receiverOriginOther
					}
				}
			case *ast.Ident:
				if fn.Name == "new" && len(e.Args) == 1 {
					return classifyGoTypeExpr(e.Args[0], localNames, allImportNames, hasDotImport, recvType, localTypes)
				}
			}
			return receiverOriginUnknown
		case *ast.TypeAssertExpr:
			return classifyGoTypeExpr(e.Type, localNames, allImportNames, hasDotImport, recvType, localTypes)
		case *ast.Ident:
			if o, ok := bindings[e.Name]; ok {
				return o
			}
			return receiverOriginUnknown
		case *ast.SelectorExpr:
			if id, ok := e.X.(*ast.Ident); ok && id != nil && e.Sel != nil {
				if recvIdent != "" && recvStructName != "" && id.Name == recvIdent {
					if flds, ok := structFlds[recvStructName]; ok {
						if fType, ok := flds[e.Sel.Name]; ok {
							return classifyGoTypeExpr(fType, localNames, allImportNames, hasDotImport, recvType, localTypes)
						}
					}
				}
			}
			return receiverOriginUnknown
		default:
			return receiverOriginUnknown
		}
	}
	return receiverOriginUnknown
}

func isGoBuiltinType(name string) bool {
	switch name {
	case "bool", "byte", "complex64", "complex128", "error", "float32", "float64",
		"int", "int8", "int16", "int32", "int64", "rune", "string",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr", "any":
		return true
	default:
		return false
	}
}

func fleetEdgeMatchesProvider(calleeQual, selfRepo, declaredPkg string, sym fleetTargetSymbol) bool {
	q := strings.TrimSpace(calleeQual)
	if q == "" {
		return false
	}
	var prefix string
	if idx := strings.Index(q, "::"); idx > 0 {
		prefix = q[:idx]
	} else if idx := strings.IndexByte(q, '.'); idx > 0 {
		prefix = q[:idx]
	} else {
		// Reject bare unqualified name collisions (e.g. local Close()).
		return false
	}
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if prefix == "" {
		return false
	}
	if declaredPkg != "" && strings.EqualFold(prefix, declaredPkg) {
		return true
	}
	if dir := path.Base(path.Dir(strings.TrimPrefix(sym.path, "./"))); dir != "" && dir != "." && dir != "/" {
		if strings.EqualFold(prefix, dir) {
			return true
		}
	}
	if repoBase := path.Base(strings.TrimSpace(selfRepo)); repoBase != "" && repoBase != "." && repoBase != "/" {
		if strings.EqualFold(prefix, repoBase) {
			return true
		}
		if stripped := strings.TrimPrefix(repoBase, "go-"); stripped != repoBase && stripped != "" && strings.EqualFold(prefix, stripped) {
			return true
		}
	}
	return false
}

func fleetSkipNote(repo string, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "skipped " + repo + ": timeout"
	case errors.Is(err, context.Canceled):
		return "skipped " + repo + ": canceled"
	default:
		msg := strings.TrimSpace(err.Error())
		if len(msg) > 80 {
			msg = msg[:80] + "..."
		}
		return "skipped " + repo + ": " + msg
	}
}
