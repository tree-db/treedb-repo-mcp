package symbols

import (
	"path"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/odvcencio/gotreesitter"
)

// isPythonExported reports whether a Python symbol name is part of its public
// surface. Single-leading-underscore helpers (_foo) and name-mangled private
// attributes (__secret) are unexported, whereas Python protocol/dunder methods
// (__init__, __call__, __aenter__, etc.) are exported public entrypoints.
func isPythonExported(name string) bool {
	if name == "" || name == "_" {
		return false
	}
	if !strings.HasPrefix(name, "_") {
		return true
	}
	return len(name) > 4 && strings.HasPrefix(name, "__") && strings.HasSuffix(name, "__")
}

// IsPythonExported exposes the canonical Python exportability rule for
// downstream review_context and code_graph callers.
func IsPythonExported(name string) bool {
	return isPythonExported(name)
}

type pyImportAlias struct {
	origName  string // imported symbol name (empty for module imports)
	qualified string // normalized dotted module or module.symbol path
	isModule  bool
}

type pyClassInfo struct {
	name          string
	qual          string
	startLine     int
	endLine       int
	primaryBase   string // resolved first concrete superclass (for super().method())
}

type pyCallerSpan struct {
	name      string
	qual      string
	kind      string
	startLine int
	endLine   int
	classQual string // enclosing class QualifiedName if method or class
	classBase string // enclosing class primaryBase for super() resolution
}

func extractPythonWithEdges(filePath string, src []byte) ([]Symbol, []Edge, error) {
	gp := tsPools["python"]
	if gp == nil {
		return nil, nil, nil
	}
	doneUse := beginTreeSitterUse()
	defer doneUse()
	lang, pool := gp.get()
	if lang == nil || pool == nil {
		return nil, nil, nil
	}
	tree, err := pool.Parse(src)
	if tree == nil {
		return nil, nil, err
	}
	defer tree.Release()

	root := tree.RootNode()
	if root == nil {
		return nil, nil, err
	}

	var syms []Symbol
	var classes []pyClassInfo
	definedNames := make(map[string]string, 32) // bare name -> qualified name (top-level funcs/classes)

	walkPythonSymbols(root, lang, src, "", &syms, &classes, definedNames)

	var edges []Edge
	fileBase := filepath.Base(filePath)
	moduleAliases := make(map[string]pyImportAlias, 32)
	collectPythonImports(root, lang, src, filePath, fileBase, moduleAliases, true, &edges)

	// Resolve primaryBase for each class using module-level import aliases.
	for i := range classes {
		if classes[i].primaryBase != "" {
			if al, ok := moduleAliases[classes[i].primaryBase]; ok && al.origName != "" {
				classes[i].primaryBase = al.origName
			}
		}
	}
	classBaseByQual := make(map[string]string, len(classes))
	for _, ci := range classes {
		if ci.primaryBase != "" {
			classBaseByQual[ci.qual] = ci.primaryBase
		}
	}

	// Build enclosing caller spans (functions, methods, and classes).
	callers := make([]pyCallerSpan, 0, len(syms))
	callerByNodeStart := make(map[int]int, len(syms))
	for _, s := range syms {
		if !s.IsDef {
			continue
		}
		switch s.Kind {
		case "func", "method", "class":
			cQual := ""
			if s.Kind == "class" {
				cQual = s.QualifiedName
			} else if s.Kind == "method" {
				if dot := strings.LastIndexByte(s.QualifiedName, '.'); dot > 0 {
					cQual = s.QualifiedName[:dot]
				}
			}
			idx := len(callers)
			callers = append(callers, pyCallerSpan{
				name:      s.Name,
				qual:      s.QualifiedName,
				kind:      s.Kind,
				startLine: s.StartLine,
				endLine:   s.EndLine,
				classQual: cQual,
				classBase: classBaseByQual[cQual],
			})
			if _, exists := callerByNodeStart[s.StartLine]; !exists {
				callerByNodeStart[s.StartLine] = idx
			}
		}
	}

	enclosingCaller := func(line int, override *pyCallerSpan) pyCallerSpan {
		if override != nil {
			return *override
		}
		bestIdx := -1
		bestSpan := int(1<<31 - 1)
		for i, c := range callers {
			if line < c.startLine || line > c.endLine {
				continue
			}
			span := c.endLine - c.startLine
			if bestIdx < 0 || span < bestSpan || (span == bestSpan && callers[bestIdx].kind == "class" && c.kind != "class") {
				bestIdx = i
				bestSpan = span
			}
		}
		if bestIdx >= 0 {
			return callers[bestIdx]
		}
		return pyCallerSpan{
			name:      fileBase,
			qual:      filePath,
			kind:      "file",
			startLine: 1,
			endLine:   line,
		}
	}

	lookupAlias := func(name string, localAliases map[string]pyImportAlias) (pyImportAlias, bool) {
		if localAliases != nil {
			if al, ok := localAliases[name]; ok {
				return al, true
			}
		}
		al, ok := moduleAliases[name]
		return al, ok
	}

	isKnownLocalOrImported := func(name string, localAliases map[string]pyImportAlias) bool {
		if _, ok := definedNames[name]; ok {
			return true
		}
		_, ok := lookupAlias(name, localAliases)
		return ok
	}

	emitCallEdge := func(calleeName, calleeQual string, line int, snippet string, override *pyCallerSpan, localAliases map[string]pyImportAlias) {
		if len(edges) >= maxEdgesPerFile || calleeName == "" {
			return
		}
		if pyNoiseCall(calleeName, calleeQual) && !isKnownLocalOrImported(calleeName, localAliases) {
			return
		}
		caller := enclosingCaller(line, override)
		edges = append(edges, Edge{
			CallerName:          caller.name,
			CallerQualifiedName: caller.qual,
			CallerKind:          caller.kind,
			CallerStartLine:     caller.startLine,
			CallerEndLine:       caller.endLine,
			CalleeName:          calleeName,
			CalleeQualifiedName: calleeQual,
			Kind:                "calls",
			Lang:                "python",
			Line:                line,
			Snippet:             snippet,
		})
	}

	resolveCallee := func(rawName, rawQual string, caller pyCallerSpan, localAliases map[string]pyImportAlias) (string, string) {
		if rawName == "" {
			return "", ""
		}
		// Resolve self.method / cls.method / receiver.method calls.
		if rawQual != rawName {
			if dot := strings.IndexByte(rawQual, '.'); dot > 0 {
				recv := rawQual[:dot]
				rest := rawQual[dot+1:]
				if (recv == "self" || recv == "cls") && caller.classQual != "" {
					return rawName, caller.classQual + "." + rest
				}
				if al, ok := lookupAlias(recv, localAliases); ok && al.qualified != "" {
					// For symbol imports (`from pkg.base import Base as B; B.work()`),
					// preserve `Base.work` so code_graph receiver matching aligns with
					// stored class method definitions (`Base.work`).
					if !al.isModule && al.origName != "" {
						return rawName, al.origName + "." + rest
					}
					return rawName, al.qualified + "." + rest
				}
			}
			return rawName, rawQual
		}
		// Bare identifier call: check imported symbol alias (e.g. `from pkg import fn as alias`).
		if al, ok := lookupAlias(rawName, localAliases); ok && al.qualified != "" {
			if !al.isModule && al.origName != "" {
				return al.origName, al.qualified
			}
			return rawName, al.qualified
		}
		return rawName, rawQual
	}

	extractPyValueRef := func(n *gotreesitter.Node, caller pyCallerSpan, localAliases map[string]pyImportAlias) (string, string) {
		if n == nil {
			return "", ""
		}
		switch n.Type(lang) {
		case "identifier":
			name := strings.TrimSpace(n.Text(src))
			if name == "" || name == "_" || name == "self" || name == "cls" {
				return "", ""
			}
			// Honor known imported symbols and same-file definitions BEFORE builtin noise
			// so repository-defined functions sharing builtin names (e.g. `def open()`) are preserved.
			if al, ok := lookupAlias(name, localAliases); ok && !al.isModule && al.origName != "" {
				return al.origName, al.qualified
			}
			if qual, ok := definedNames[name]; ok {
				return name, qual
			}
			if pyBuiltinNoise[name] || pyTypingNoise[name] {
				return "", ""
			}
			// PascalCase class-like reference not in builtin/typing noise.
			if isPyClassLikeIdent(name) {
				return name, name
			}
		case "attribute":
			nm, qual := pyExtractAttrExpr(n, lang, src, caller)
			if nm == "" {
				return "", ""
			}
			// Include module.func / self.method / cls.method / Class.method references.
			if dot := strings.IndexByte(qual, '.'); dot > 0 {
				recv := qual[:dot]
				rest := qual[dot+1:]
				if recv == "self" || recv == "cls" {
					if caller.classQual != "" {
						return nm, caller.classQual + "." + rest
					}
					return "", ""
				}
				if al, ok := lookupAlias(recv, localAliases); ok && al.qualified != "" {
					if !al.isModule && al.origName != "" {
						return nm, al.origName + "." + rest
					}
					return nm, al.qualified + "." + rest
				}
				if pyBuiltinNoise[nm] || pyTypingNoise[nm] {
					return "", ""
				}
				if _, ok := definedNames[recv]; ok || isPyClassLikeIdent(recv) || isPyClassLikeIdent(nm) {
					return nm, qual
				}
			}
		}
		return "", ""
	}

	var collectValueRefs func(n *gotreesitter.Node, caller pyCallerSpan, localAliases map[string]pyImportAlias, fn func(name, qual string, refNode *gotreesitter.Node))
	collectValueRefs = func(n *gotreesitter.Node, caller pyCallerSpan, localAliases map[string]pyImportAlias, fn func(name, qual string, refNode *gotreesitter.Node)) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "identifier", "attribute":
			if nm, qual := extractPyValueRef(n, caller, localAliases); nm != "" {
				fn(nm, qual, n)
			}
			return
		case "keyword_argument":
			if val := n.ChildByFieldName("value", lang); val != nil {
				collectValueRefs(val, caller, localAliases, fn)
			}
			return
		case "pair":
			if val := n.ChildByFieldName("value", lang); val != nil {
				collectValueRefs(val, caller, localAliases, fn)
			}
			return
		case "call", "lambda", "function_definition", "class_definition",
			"list_comprehension", "dictionary_comprehension", "set_comprehension", "generator_expression":
			// Nested calls are visited by walkCalls directly; skip descending here.
			return
		case "argument_list", "list", "tuple", "set", "dictionary", "parenthesized_expression",
			"list_splat", "dictionary_splat", "conditional_expression":
			for i := 0; i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch != nil && ch.IsNamed() {
					collectValueRefs(ch, caller, localAliases, fn)
				}
			}
		}
	}

	var walkCalls func(n *gotreesitter.Node, override *pyCallerSpan, localAliases map[string]pyImportAlias)
	walkCalls = func(n *gotreesitter.Node, override *pyCallerSpan, localAliases map[string]pyImportAlias) {
		if n == nil || len(edges) >= maxEdgesPerFile {
			return
		}
		typ := n.Type(lang)
		switch typ {
		case "function_definition":
			// Python evaluates function headers (parameter defaults, annotations) in
			// the enclosing lexical scope, while body-local imports apply only inside
			// the function body and never leak to sibling functions.
			body := n.ChildByFieldName("body", lang)
			fnAliases := localAliases
			if body != nil {
				var scoped map[string]pyImportAlias
				if localAliases != nil {
					scoped = make(map[string]pyImportAlias, len(localAliases)+4)
					for k, v := range localAliases {
						scoped[k] = v
					}
				} else {
					scoped = make(map[string]pyImportAlias, 4)
				}
				collectPythonImports(body, lang, src, filePath, fileBase, scoped, false, &edges)
				if len(scoped) > 0 {
					fnAliases = scoped
				}
			}
			for i := 0; i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch == nil || !ch.IsNamed() {
					continue
				}
				if ch == body {
					walkCalls(ch, override, fnAliases)
				} else {
					walkCalls(ch, override, localAliases)
				}
			}
			return

		case "decorated_definition":
			// Attribute all decorators directly to the decorated class or function.
			var targetOverride *pyCallerSpan
			if defNode := n.ChildByFieldName("definition", lang); defNode != nil {
				sLine, _ := nodeLineRange(n)
				if idx, ok := callerByNodeStart[sLine]; ok {
					targetOverride = &callers[idx]
				}
			}
			for i := 0; i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch == nil || !ch.IsNamed() {
					continue
				}
				if ch.Type(lang) == "decorator" {
					walkCalls(ch, targetOverride, localAliases)
				} else {
					walkCalls(ch, override, localAliases)
				}
			}
			return

		case "decorator":
			// Bare decorators (@login_required, @pytest.fixture) have identifier/attribute;
			// parenthesized decorators (@app.get("/x")) wrap a call node visited below.
			for i := 0; i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch == nil || !ch.IsNamed() {
					continue
				}
				ct := ch.Type(lang)
				if ct == "identifier" || ct == "attribute" {
					line, _ := nodeLineRange(n)
					caller := enclosingCaller(line, override)
					rawName, rawQual := pyExtractAttrExpr(ch, lang, src, caller)
					nm, qual := resolveCallee(rawName, rawQual, caller, localAliases)
					if nm != "" {
						emitCallEdge(nm, qual, line, firstLineOfNode(n, src), override, localAliases)
					}
				} else {
					walkCalls(ch, override, localAliases)
				}
			}
			return

		case "class_definition":
			sLine, _ := nodeLineRange(n)
			var classOverride *pyCallerSpan
			if idx, ok := callerByNodeStart[sLine]; ok && callers[idx].kind == "class" {
				classOverride = &callers[idx]
			} else {
				// Decorated class has caller span starting on the first decorator line.
				if p := n.Parent(); p != nil && p.Type(lang) == "decorated_definition" {
					pLine, _ := nodeLineRange(p)
					if idx, ok := callerByNodeStart[pLine]; ok && callers[idx].kind == "class" {
						classOverride = &callers[idx]
					}
				}
			}
			// Emit inheritance edges for concrete base classes (`class Child(Base, Mixin):`)
			// AND walk superclass expressions for dynamic base calls (`class Child(make_base()):`).
			if supers := n.ChildByFieldName("superclasses", lang); supers != nil {
				caller := enclosingCaller(sLine, classOverride)
				seen := map[string]struct{}{}
				for _, ref := range extractPythonBaseRefs(supers, lang, src) {
					nm, qual := resolveCallee(ref.name, ref.qual, caller, localAliases)
					if nm == "" || (pyBuiltinNoise[nm] && !isKnownLocalOrImported(nm, localAliases)) || pyTypingNoise[nm] {
						continue
					}
					key := nm + "\x00" + qual
					if _, dup := seen[key]; dup {
						continue
					}
					seen[key] = struct{}{}
					emitCallEdge(nm, qual, ref.line, firstLineOfNode(n, src), classOverride, localAliases)
				}
				walkCalls(supers, classOverride, localAliases)
			}
			if body := n.ChildByFieldName("body", lang); body != nil {
				// Class-body imports are visible to direct class-body statements,
				// but per Python scoping rules they are NOT visible to methods
				// inside the class nor to module code outside the class.
				classAliases := localAliases
				var scoped map[string]pyImportAlias
				if localAliases != nil {
					scoped = make(map[string]pyImportAlias, len(localAliases)+4)
					for k, v := range localAliases {
						scoped[k] = v
					}
				} else {
					scoped = make(map[string]pyImportAlias, 4)
				}
				collectPythonImports(body, lang, src, filePath, fileBase, scoped, false, &edges)
				if len(scoped) > 0 {
					classAliases = scoped
				}
				for i := 0; i < body.ChildCount(); i++ {
					ch := body.Child(i)
					if ch == nil || !ch.IsNamed() {
						continue
					}
					chType := ch.Type(lang)
					isMethodOrNestedDef := chType == "function_definition" || chType == "class_definition"
					if chType == "decorated_definition" {
						if def := ch.ChildByFieldName("definition", lang); def != nil {
							dt := def.Type(lang)
							isMethodOrNestedDef = dt == "function_definition" || dt == "class_definition"
						}
					}
					if isMethodOrNestedDef {
						walkCalls(ch, nil, localAliases)
					} else {
						walkCalls(ch, nil, classAliases)
					}
				}
			}
			return

		case "call":
			line, _ := nodeLineRange(n)
			caller := enclosingCaller(line, override)
			snippet := firstLineOfNode(n, src)
			fnNode := n.ChildByFieldName("function", lang)
			rawName, rawQual := pyExtractAttrExpr(fnNode, lang, src, caller)
			calleeName, calleeQual := resolveCallee(rawName, rawQual, caller, localAliases)
			if calleeName != "" {
				emitCallEdge(calleeName, calleeQual, line, snippet, override, localAliases)
			}
			// Extract callable/class value references passed in arguments
			// (e.g. execute_activity(acquire_v3_lock), Depends(get_user), Field(default_factory=make_id)).
			if argsNode := n.ChildByFieldName("arguments", lang); argsNode != nil {
				seen := map[string]struct{}{}
				if calleeName != "" {
					seen[calleeName+"\x00"+calleeQual] = struct{}{}
				}
				collectValueRefs(argsNode, caller, localAliases, func(refName, refQual string, refNode *gotreesitter.Node) {
					key := refName + "\x00" + refQual
					if _, dup := seen[key]; dup {
						return
					}
					seen[key] = struct{}{}
					refLine, _ := nodeLineRange(refNode)
					refSnip := snippet
					if refLine != line {
						refSnip = firstLineOfNode(refNode, src)
					}
					emitCallEdge(refName, refQual, refLine, refSnip, override, localAliases)
				})
			}

		case "assignment":
			// Capture registry/collection literals referencing functions/classes
			// (e.g. ACTIVITIES = [acquire_v3_lock], HANDLERS = {"a": handle_a}).
			if val := n.ChildByFieldName("right", lang); val != nil {
				vt := val.Type(lang)
				if vt == "list" || vt == "tuple" || vt == "set" || vt == "dictionary" {
					line, _ := nodeLineRange(n)
					caller := enclosingCaller(line, override)
					seen := map[string]struct{}{}
					collectValueRefs(val, caller, localAliases, func(refName, refQual string, refNode *gotreesitter.Node) {
						key := refName + "\x00" + refQual
						if _, dup := seen[key]; dup {
							return
						}
						seen[key] = struct{}{}
						refLine, _ := nodeLineRange(refNode)
						emitCallEdge(refName, refQual, refLine, firstLineOfNode(refNode, src), override, localAliases)
					})
				}
			}
		}

		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			walkCalls(ch, override, localAliases)
		}
	}

	walkCalls(root, nil, nil)
	return syms, edges, nil
}

func walkPythonSymbols(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	scope string,
	out *[]Symbol,
	classes *[]pyClassInfo,
	definedNames map[string]string,
) {
	if n == nil {
		return
	}
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		target := ch
		spanNode := ch
		var decorators []string
		if ch.Type(lang) == "decorated_definition" {
			for j := 0; j < ch.ChildCount(); j++ {
				dc := ch.Child(j)
				if dc != nil && dc.IsNamed() && dc.Type(lang) == "decorator" {
					if dTxt := compactPythonDecorator(dc.Text(src)); dTxt != "" {
						decorators = append(decorators, dTxt)
					}
				}
			}
			if inner := ch.ChildByFieldName("definition", lang); inner != nil {
				target = inner
			}
		}

		switch target.Type(lang) {
		case "if_statement", "elif_clause", "else_clause",
			"try_statement", "except_clause", "except_group_clause", "finally_clause",
			"with_statement", "match_statement", "case_clause", "block":
			walkPythonSymbols(target, lang, src, scope, out, classes, definedNames)

		case "class_definition":
			nameNode := target.ChildByFieldName("name", lang)
			if nameNode == nil {
				continue
			}
			name := strings.TrimSpace(nameNode.Text(src))
			if name == "" {
				continue
			}
			qual := name
			if scope != "" {
				qual = scope + "." + name
			}
			body := target.ChildByFieldName("body", lang)
			sigEnd := target.EndByte()
			if body != nil {
				sigEnd = body.StartByte()
			}
			sig := prependDecorators(decorators, sliceBetween(src, target.StartByte(), sigEnd))
			sLine, eLine := nodeLineRange(spanNode)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          "class",
				Lang:          "python",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sig,
				IsDef:         true,
				IsExported:    isPythonExported(name),
			})
			if scope == "" {
				definedNames[name] = qual
			}
			primaryBase := ""
			if supers := target.ChildByFieldName("superclasses", lang); supers != nil {
				for _, ref := range extractPythonBaseRefs(supers, lang, src) {
					if ref.name != "" && !pyBuiltinNoise[ref.name] && !pyTypingNoise[ref.name] {
						primaryBase = ref.name
						break
					}
				}
			}
			*classes = append(*classes, pyClassInfo{
				name:        name,
				qual:        qual,
				startLine:   sLine,
				endLine:     eLine,
				primaryBase: primaryBase,
			})
			if body != nil {
				walkPythonSymbols(body, lang, src, qual, out, classes, definedNames)
			}

		case "function_definition":
			nameNode := target.ChildByFieldName("name", lang)
			if nameNode == nil {
				continue
			}
			name := strings.TrimSpace(nameNode.Text(src))
			if name == "" {
				continue
			}
			kind := "func"
			qual := name
			if scope != "" {
				kind = "method"
				qual = scope + "." + name
			}
			body := target.ChildByFieldName("body", lang)
			sigEnd := target.EndByte()
			if body != nil {
				sigEnd = body.StartByte()
			}
			sig := prependDecorators(decorators, sliceBetween(src, target.StartByte(), sigEnd))
			sLine, eLine := nodeLineRange(spanNode)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          "python",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sig,
				IsDef:         true,
				IsExported:    isPythonExported(name),
			})
			if scope == "" {
				definedNames[name] = qual
			}

		case "type_alias_statement":
			// Python 3.12+ PEP 695: `type UserID = int` / `type Matrix[T] = list[list[T]]`
			if scope == "" {
				name := extractPythonTypeAliasName(target, lang, src)
				if name != "" {
					sLine, eLine := nodeLineRange(target)
					*out = append(*out, Symbol{
						Name:          name,
						QualifiedName: name,
						Kind:          "type",
						Lang:          "python",
						StartLine:     sLine,
						EndLine:       eLine,
						Sig:           firstLineOfNode(target, src),
						IsDef:         true,
						IsExported:    isPythonExported(name),
					})
					definedNames[name] = name
				}
			}

		case "assignment":
			if scope != "" {
				continue
			}
			extractPythonAssignmentNode(target, lang, src, out, definedNames)

		case "expression_statement":
			if scope != "" {
				continue
			}
			for j := 0; j < target.ChildCount(); j++ {
				ec := target.Child(j)
				if ec != nil && ec.IsNamed() && ec.Type(lang) == "assignment" {
					extractPythonAssignmentNode(ec, lang, src, out, definedNames)
					break
				}
			}
		}
	}
}

func extractPythonTypeAliasName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "type":
			// Unwrap `type` wrapper node (contains identifier or generic_type).
			return extractPythonTypeAliasName(ch, lang, src)
		case "generic_type":
			for j := 0; j < ch.ChildCount(); j++ {
				gc := ch.Child(j)
				if gc != nil && gc.IsNamed() && gc.Type(lang) == "identifier" {
					return strings.TrimSpace(gc.Text(src))
				}
			}
		case "identifier":
			return strings.TrimSpace(ch.Text(src))
		}
	}
	return ""
}

func extractPythonAssignmentNode(
	assign *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	out *[]Symbol,
	definedNames map[string]string,
) {
	if assign == nil || assign.Type(lang) != "assignment" {
		return
	}
	left := assign.ChildByFieldName("left", lang)
	if left == nil || left.Type(lang) != "identifier" {
		return
	}
	name := strings.TrimSpace(left.Text(src))
	if name == "" || name == "_" || name == "__all__" || name == "__version__" {
		return
	}
	typeNode := assign.ChildByFieldName("type", lang)
	right := assign.ChildByFieldName("right", lang)

	kind := ""
	if typeNode != nil {
		tTxt := strings.TrimSpace(typeNode.Text(src))
		if tTxt == "TypeAlias" || strings.HasSuffix(tTxt, ".TypeAlias") {
			kind = "type"
		}
	}
	if kind == "" && right != nil && right.Type(lang) == "call" {
		if fn := right.ChildByFieldName("function", lang); fn != nil {
			fnTxt := strings.TrimSpace(fn.Text(src))
			if dot := strings.LastIndexByte(fnTxt, '.'); dot >= 0 {
				fnTxt = fnTxt[dot+1:]
			}
			switch fnTxt {
			case "TypeVar", "ParamSpec", "TypeVarTuple", "NewType", "NamedTuple", "TypedDict", "Enum", "IntEnum", "StrEnum", "Flag", "IntFlag":
				kind = "type"
			}
		}
	}
	if kind == "" && isPythonUpperConst(name) && right != nil {
		kind = "const"
	}
	if kind == "" {
		return
	}
	sLine, eLine := nodeLineRange(assign)
	*out = append(*out, Symbol{
		Name:          name,
		QualifiedName: name,
		Kind:          kind,
		Lang:          "python",
		StartLine:     sLine,
		EndLine:       eLine,
		Sig:           firstLineOfNode(assign, src),
		IsDef:         true,
		IsExported:    isPythonExported(name),
	})
	if kind == "type" {
		definedNames[name] = name
	}
}

func isPythonUpperConst(name string) bool {
	if len(name) < 2 {
		return false
	}
	trimmed := strings.TrimLeft(name, "_")
	if len(trimmed) < 2 {
		return false
	}
	hasUpper := false
	for _, r := range trimmed {
		if unicode.IsUpper(r) {
			hasUpper = true
		} else if !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return hasUpper
}

func compactPythonDecorator(raw string) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, " ")
}

func prependDecorators(decorators []string, baseSig string) string {
	if len(decorators) == 0 {
		return baseSig
	}
	return strings.Join(decorators, " ") + " " + baseSig
}

func collectPythonImports(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	filePath, fileBase string,
	aliases map[string]pyImportAlias,
	moduleScope bool,
	edges *[]Edge,
) {
	if n == nil || len(*edges) >= maxEdgesPerFile {
		return
	}
	switch n.Type(lang) {
	case "function_definition", "class_definition":
		// Do not hoist function- or class-body imports into outer lexical aliases;
		// each body collects its own lexically scoped imports during walkCalls.
		return

	case "import_statement":
		line, _ := nodeLineRange(n)
		snippet := firstLineOfNode(n, src)
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			var modName, localAlias, bindingTarget string
			switch ch.Type(lang) {
			case "dotted_name":
				modName = strings.TrimSpace(ch.Text(src))
				if dot := strings.IndexByte(modName, '.'); dot > 0 {
					localAlias = modName[:dot]
					// Unaliased `import pkg.jobs` binds `pkg` -> `pkg` in Python,
					// so `pkg.jobs.run()` resolves to `pkg.jobs.run` (not `pkg.jobs.jobs.run`).
					bindingTarget = localAlias
				} else {
					localAlias = modName
					bindingTarget = modName
				}
			case "aliased_import":
				if nm := ch.ChildByFieldName("name", lang); nm != nil {
					modName = strings.TrimSpace(nm.Text(src))
				}
				if al := ch.ChildByFieldName("alias", lang); al != nil {
					localAlias = strings.TrimSpace(al.Text(src))
				}
				bindingTarget = modName
			}
			if modName == "" {
				continue
			}
			if localAlias == "" {
				localAlias = modName
			}
			if bindingTarget == "" {
				bindingTarget = modName
			}
			aliases[localAlias] = pyImportAlias{
				qualified: bindingTarget,
				isModule:  true,
			}
			if len(*edges) < maxEdgesPerFile {
				*edges = append(*edges, Edge{
					CallerName:          fileBase,
					CallerQualifiedName: filePath,
					CallerKind:          "file",
					CallerStartLine:     1,
					CallerEndLine:       line,
					CalleeName:          localAlias,
					CalleeQualifiedName: modName,
					Kind:                "imports",
					Lang:                "python",
					Line:                line,
					Snippet:             snippet,
				})
			}
		}
		return

	case "import_from_statement":
		line, _ := nodeLineRange(n)
		snippet := firstLineOfNode(n, src)
		modNode := n.ChildByFieldName("module_name", lang)
		rawMod := ""
		if modNode != nil {
			rawMod = strings.TrimSpace(modNode.Text(src))
		}
		resolvedMod := resolvePythonRelativeImport(filePath, rawMod)
		if resolvedMod == "" {
			resolvedMod = rawMod
		}

		// Collect imported names / aliases from named children other than module_name.
		importedCount := 0
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() || ch == modNode {
				continue
			}
			var symName, localAlias string
			switch ch.Type(lang) {
			case "dotted_name":
				symName = strings.TrimSpace(ch.Text(src))
				localAlias = symName
			case "aliased_import":
				if nm := ch.ChildByFieldName("name", lang); nm != nil {
					symName = strings.TrimSpace(nm.Text(src))
				}
				if al := ch.ChildByFieldName("alias", lang); al != nil {
					localAlias = strings.TrimSpace(al.Text(src))
				}
			case "wildcard_import":
				// Record module import edge below.
				continue
			default:
				continue
			}
			if symName == "" {
				continue
			}
			if localAlias == "" {
				localAlias = symName
			}
			importedCount++
			qualTarget := symName
			if resolvedMod != "" {
				qualTarget = resolvedMod + "." + symName
			}
			aliases[localAlias] = pyImportAlias{
				origName:  symName,
				qualified: qualTarget,
				isModule:  false,
			}
		}

		if resolvedMod != "" && len(*edges) < maxEdgesPerFile {
			short := resolvedMod
			if dot := strings.LastIndexByte(short, '.'); dot >= 0 && dot+1 < len(short) {
				short = short[dot+1:]
			}
			// When `from . import helpers` (rawMod is dots only), emit per-imported-submodule
			// edges so package_graph_delta and importers resolve `pkg.helpers`.
			if isDotsOnly(rawMod) && importedCount > 0 {
				for i := 0; i < n.ChildCount(); i++ {
					ch := n.Child(i)
					if ch == nil || !ch.IsNamed() || ch == modNode {
						continue
					}
					var symName, localAlias string
					switch ch.Type(lang) {
					case "dotted_name":
						symName = strings.TrimSpace(ch.Text(src))
						localAlias = symName
					case "aliased_import":
						if nm := ch.ChildByFieldName("name", lang); nm != nil {
							symName = strings.TrimSpace(nm.Text(src))
						}
						if al := ch.ChildByFieldName("alias", lang); al != nil {
							localAlias = strings.TrimSpace(al.Text(src))
						}
					}
					if symName == "" || len(*edges) >= maxEdgesPerFile {
						continue
					}
					if localAlias == "" {
						localAlias = symName
					}
					*edges = append(*edges, Edge{
						CallerName:          fileBase,
						CallerQualifiedName: filePath,
						CallerKind:          "file",
						CallerStartLine:     1,
						CallerEndLine:       line,
						CalleeName:          localAlias,
						CalleeQualifiedName: resolvedMod + "." + symName,
						Kind:                "imports",
						Lang:                "python",
						Line:                line,
						Snippet:             snippet,
					})
				}
			} else {
				*edges = append(*edges, Edge{
					CallerName:          fileBase,
					CallerQualifiedName: filePath,
					CallerKind:          "file",
					CallerStartLine:     1,
					CallerEndLine:       line,
					CalleeName:          short,
					CalleeQualifiedName: resolvedMod,
					Kind:                "imports",
					Lang:                "python",
					Line:                line,
					Snippet:             snippet,
				})
			}
		}
		return
	}

	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch != nil && ch.IsNamed() {
			collectPythonImports(ch, lang, src, filePath, fileBase, aliases, moduleScope, edges)
		}
	}
}

func isDotsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '.' {
			return false
		}
	}
	return true
}

// resolvePythonRelativeImport resolves leading dots in Python relative imports
// (e.g. `.hooks`, `..utils.email`, `.`) against filePath's directory segments.
// Absolute imports are returned unchanged.
func resolvePythonRelativeImport(filePath, rawMod string) string {
	rawMod = strings.TrimSpace(rawMod)
	if rawMod == "" || !strings.HasPrefix(rawMod, ".") {
		return rawMod
	}
	dots := 0
	for dots < len(rawMod) && rawMod[dots] == '.' {
		dots++
	}
	tail := strings.TrimSpace(rawMod[dots:])
	dir := path.Dir(filepath.ToSlash(filePath))
	if dir == "." || dir == "/" || dir == "" {
		return tail
	}
	parts := strings.Split(strings.Trim(dir, "/"), "/")
	// 1 dot = current package dir; 2 dots = parent package dir, etc.
	ascend := dots - 1
	if ascend >= len(parts) {
		return tail
	}
	baseParts := parts[:len(parts)-ascend]
	base := strings.Join(baseParts, ".")
	if tail == "" {
		return base
	}
	return base + "." + tail
}

type pyBaseRef struct {
	name string
	qual string
	line int
}

func extractPythonBaseRefs(supers *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []pyBaseRef {
	var refs []pyBaseRef
	for i := 0; i < supers.ChildCount(); i++ {
		ch := supers.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		expr := ch
		if expr.Type(lang) == "keyword_argument" {
			// e.g. `metaclass=ABCMeta` -> inspect RHS value
			expr = expr.ChildByFieldName("value", lang)
			if expr == nil {
				continue
			}
		}
		// Unwrap generic base classes like `DataUpdateCoordinator[VizioData]` -> `DataUpdateCoordinator`.
		if expr.Type(lang) == "subscript" {
			if val := expr.ChildByFieldName("value", lang); val != nil {
				expr = val
			}
		}
		line, _ := nodeLineRange(expr)
		switch expr.Type(lang) {
		case "identifier":
			nm := strings.TrimSpace(expr.Text(src))
			if nm != "" {
				refs = append(refs, pyBaseRef{name: nm, qual: nm, line: line})
			}
		case "attribute":
			nm, qual := pyExtractAttrExpr(expr, lang, src, pyCallerSpan{})
			if nm != "" {
				refs = append(refs, pyBaseRef{name: nm, qual: qual, line: line})
			}
		}
	}
	return refs
}

func pyExtractAttrExpr(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, caller pyCallerSpan) (string, string) {
	if n == nil {
		return "", ""
	}
	switch n.Type(lang) {
	case "identifier":
		txt := strings.TrimSpace(n.Text(src))
		return txt, txt
	case "attribute":
		attr := n.ChildByFieldName("attribute", lang)
		if attr == nil {
			return "", ""
		}
		nm := strings.TrimSpace(attr.Text(src))
		if nm == "" {
			return "", ""
		}
		obj := n.ChildByFieldName("object", lang)
		if obj != nil {
			// Handle `super().method()` / `super(Child, self).method()` cleanly.
			if obj.Type(lang) == "call" {
				if superFn := obj.ChildByFieldName("function", lang); superFn != nil && strings.TrimSpace(superFn.Text(src)) == "super" {
					if caller.classBase != "" {
						return nm, caller.classBase + "." + nm
					}
					return nm, "super." + nm
				}
			}
			ot := strings.TrimSpace(obj.Text(src))
			if ot != "" && len(ot) <= 64 && !strings.ContainsAny(ot, " \t\n()[]{}") {
				return nm, ot + "." + nm
			}
		}
		return nm, nm
	}
	return "", ""
}

func isPyClassLikeIdent(name string) bool {
	if len(name) < 2 {
		return false
	}
	r0 := rune(name[0])
	if r0 < 'A' || r0 > 'Z' {
		return false
	}
	// Exclude ALL_CAPS constants (e.g. DEFAULT_TIMEOUT, HTTP_OK).
	for _, r := range name[1:] {
		if r >= 'a' && r <= 'z' {
			return true
		}
	}
	return false
}

var pyBuiltinNoise = map[string]bool{
	"abs": true, "aiter": true, "all": true, "anext": true, "any": true, "ascii": true,
	"bin": true, "bool": true, "breakpoint": true, "bytearray": true, "bytes": true,
	"callable": true, "chr": true, "classmethod": true, "compile": true, "complex": true,
	"delattr": true, "dict": true, "dir": true, "divmod": true,
	"enumerate": true, "eval": true, "exec": true,
	"filter": true, "float": true, "format": true, "frozenset": true,
	"getattr": true, "globals": true,
	"hasattr": true, "hash": true, "help": true, "hex": true,
	"id": true, "input": true, "int": true, "isinstance": true, "issubclass": true, "iter": true,
	"len": true, "list": true, "locals": true,
	"map": true, "max": true, "memoryview": true, "min": true,
	"next": true,
	"object": true, "oct": true, "open": true, "ord": true,
	"pow": true, "print": true, "property": true,
	"range": true, "repr": true, "reversed": true, "round": true,
	"set": true, "setattr": true, "slice": true, "sorted": true, "staticmethod": true, "str": true, "sum": true, "super": true,
	"tuple": true, "type": true,
	"vars": true, "zip": true,
	// Common built-in exceptions & constants
	"True": true, "False": true, "None": true, "NotImplemented": true, "Ellipsis": true,
	"BaseException": true, "Exception": true, "ArithmeticError": true, "AssertionError": true,
	"AttributeError": true, "EOFError": true, "FileExistsError": true, "FileNotFoundError": true,
	"ImportError": true, "IndexError": true, "KeyError": true, "LookupError": true,
	"MemoryError": true, "ModuleNotFoundError": true, "NameError": true, "NotImplementedError": true,
	"OSError": true, "OverflowError": true, "PermissionError": true, "RecursionError": true,
	"RuntimeError": true, "StopAsyncIteration": true, "StopIteration": true, "SyntaxError": true,
	"SystemExit": true, "TimeoutError": true, "TypeError": true, "UnicodeError": true,
	"ValueError": true, "ZeroDivisionError": true,
}

var pyTypingNoise = map[string]bool{
	"ABC": true, "ABCMeta": true, "AbstractSet": true, "Annotated": true, "Any": true,
	"AsyncGenerator": true, "AsyncIterable": true, "AsyncIterator": true, "Awaitable": true,
	"Callable": true, "ClassVar": true, "Collection": true, "Concatenate": true, "Container": true,
	"Coroutine": true, "DefaultDict": true, "Deque": true, "Dict": true,
	"Enum": true, "Final": true, "Flag": true, "FrozenSet": true,
	"Generator": true, "Generic": true, "Hashable": true, "IntEnum": true, "IntFlag": true,
	"Iterable": true, "Iterator": true, "List": true, "Literal": true,
	"Mapping": true, "MutableMapping": true, "MutableSequence": true, "MutableSet": true,
	"NamedTuple": true, "Never": true, "NewType": true, "NoReturn": true, "NotRequired": true,
	"Optional": true, "ParamSpec": true, "Protocol": true, "ReadOnly": true, "Required": true,
	"Self": true, "Sequence": true, "Set": true, "Sized": true, "StrEnum": true,
	"Tuple": true, "Type": true, "TypeAlias": true, "TypeGuard": true, "TypeIs": true,
	"TypeVar": true, "TypeVarTuple": true, "TypedDict": true, "Union": true, "Unpack": true,
}

func pyNoiseCall(name, qual string) bool {
	if name == "" || name == "_" {
		return true
	}
	if qual == name && pyBuiltinNoise[name] {
		return true
	}
	return false
}
