package symbols

import (
	"path"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/odvcencio/gotreesitter"
)

type jstsImportAlias struct {
	origName    string // imported symbol name (empty for namespace/module imports)
	qualified   string // normalized module path or module.symbol path
	isNamespace bool
	isTypeOnly  bool
}

type jstsClassInfo struct {
	name        string
	qual        string
	startLine   int
	endLine     int
	primaryBase string // resolved superclass name for super.method() / super()
}

type jstsCallerSpan struct {
	name      string
	qual      string
	kind      string
	startLine int
	endLine   int
	classQual string // enclosing class QualifiedName if method or class
	classBase string // enclosing class primaryBase for super resolution
}

func extractJSTSWithEdges(langName, filePath string, src []byte) ([]Symbol, []Edge, error) {
	poolKey := langName
	emitLang := langName
	if langName == "tsx" {
		poolKey = "tsx"
		emitLang = "typescript"
	} else if langName == "typescript" && strings.HasSuffix(strings.ToLower(filePath), ".tsx") {
		poolKey = "tsx"
	}
	gp := tsPools[poolKey]
	if gp == nil {
		gp = tsPools[emitLang]
	}
	if gp == nil {
		return nil, nil, nil
	}
	langName = emitLang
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
	var classes []jstsClassInfo
	definedNames := make(map[string]string, 32)
	exportedIdents := make(map[string]struct{}, 16)
	privateMembers := make(map[string]struct{}, 16)
	classSpanByDeclStart := make(map[int]string, 16)  // decl node start line -> class qual
	methodSpanByDeclStart := make(map[int]string, 32) // decl node start line -> method qual

	// Pre-scan top-level `export { foo }` / `export default foo` so post-declaration
	// exported constants (e.g. `const timeoutMs = 500; export { timeoutMs };`) are
	// indexed during symbol extraction rather than dropped as non-exported lowercase.
	collectJSTSRootExportedIdents(root, lang, src, exportedIdents)

	walkJSTSSymbols(
		root, lang, src, langName, "", false, false, nil,
		&syms, &classes, definedNames, exportedIdents, privateMembers,
		classSpanByDeclStart, methodSpanByDeclStart,
	)

	// Propagate post-declaration exports (`export { Foo, bar as baz }` and
	// `export default Foo`) onto matching top-level symbols and public methods of
	// newly exported classes.
	if len(exportedIdents) > 0 {
		exportedClasses := make(map[string]struct{}, len(exportedIdents))
		for i := range syms {
			if !strings.Contains(syms[i].QualifiedName, ".") {
				if _, ok := exportedIdents[syms[i].Name]; ok {
					syms[i].IsExported = true
					if syms[i].Kind == "class" {
						exportedClasses[syms[i].QualifiedName] = struct{}{}
					}
				}
			}
		}
		if len(exportedClasses) > 0 {
			for i := range syms {
				if syms[i].Kind != "method" || syms[i].IsExported {
					continue
				}
				if dot := strings.LastIndexByte(syms[i].QualifiedName, '.'); dot > 0 {
					owner := syms[i].QualifiedName[:dot]
					if _, ok := exportedClasses[owner]; ok {
						if _, isPriv := privateMembers[syms[i].QualifiedName]; !isPriv &&
							!strings.HasPrefix(syms[i].Name, "#") && !strings.HasPrefix(syms[i].Name, "_") {
							syms[i].IsExported = true
						}
					}
				}
			}
		}
	}

	var edges []Edge
	fileBase := filepath.Base(filePath)
	moduleAliases := make(map[string]jstsImportAlias, 32)
	collectJSTSModuleImportsAndReexports(root, lang, src, langName, filePath, fileBase, moduleAliases, &edges)

	// Resolve primaryBase for each class through module-level import aliases.
	for i := range classes {
		if classes[i].primaryBase != "" {
			if al, ok := moduleAliases[classes[i].primaryBase]; ok && !al.isNamespace && !al.isTypeOnly && al.origName != "" {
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
	callers := make([]jstsCallerSpan, 0, len(syms))
	classCallerByQual := make(map[string]int, len(classes))
	methodCallerByQual := make(map[string]int, len(syms))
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
			callers = append(callers, jstsCallerSpan{
				name:      s.Name,
				qual:      s.QualifiedName,
				kind:      s.Kind,
				startLine: s.StartLine,
				endLine:   s.EndLine,
				classQual: cQual,
				classBase: classBaseByQual[cQual],
			})
			if s.Kind == "class" {
				if _, exists := classCallerByQual[s.QualifiedName]; !exists {
					classCallerByQual[s.QualifiedName] = idx
				}
			} else if s.Kind == "method" {
				if _, exists := methodCallerByQual[s.QualifiedName]; !exists {
					methodCallerByQual[s.QualifiedName] = idx
				}
			}
		}
	}

	classCallerByStartLine := make(map[int]int, len(classSpanByDeclStart))
	for declLine, qual := range classSpanByDeclStart {
		if idx, ok := classCallerByQual[qual]; ok {
			classCallerByStartLine[declLine] = idx
		}
	}
	methodCallerByStartLine := make(map[int]int, len(methodSpanByDeclStart))
	for declLine, qual := range methodSpanByDeclStart {
		if idx, ok := methodCallerByQual[qual]; ok {
			methodCallerByStartLine[declLine] = idx
		}
	}

	enclosingCaller := func(line int, override *jstsCallerSpan) jstsCallerSpan {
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
		return jstsCallerSpan{
			name:      fileBase,
			qual:      filePath,
			kind:      "file",
			startLine: 1,
			endLine:   line,
		}
	}

	emitCallEdge := func(calleeName, calleeQual string, line int, snippet string, override *jstsCallerSpan, aliases map[string]jstsImportAlias) {
		if len(edges) >= maxEdgesPerFile || calleeName == "" {
			return
		}
		// Allow local definitions and explicit non-type imports to shadow JS/TS builtins.
		isShadowed := false
		if _, ok := definedNames[calleeName]; ok {
			isShadowed = true
		} else if al, ok := aliases[calleeName]; ok && !al.isTypeOnly {
			isShadowed = true
		}
		if !isShadowed && tsNoiseCall(langName, calleeName, calleeQual) {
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
			Lang:                langName,
			Line:                line,
			Snippet:             snippet,
		})
	}

	emitImportEdge := func(modPath string, line int, snippet string) {
		if len(edges) >= maxEdgesPerFile || modPath == "" {
			return
		}
		short := jstsImportShortName(modPath)
		edges = append(edges, Edge{
			CallerName:          fileBase,
			CallerQualifiedName: filePath,
			CallerKind:          "file",
			CallerStartLine:     1,
			CallerEndLine:       line,
			CalleeName:          short,
			CalleeQualifiedName: modPath,
			Kind:                "imports",
			Lang:                langName,
			Line:                line,
			Snippet:             snippet,
		})
	}

	resolveCallee := func(rawName, rawQual string, caller jstsCallerSpan, aliases map[string]jstsImportAlias) (string, string) {
		if rawName == "" {
			return "", ""
		}
		// Unqualified direct call: fn() or Class()
		if rawQual == rawName {
			if al, ok := aliases[rawName]; ok && !al.isTypeOnly {
				if al.origName != "" {
					if al.qualified != "" {
						return al.origName, al.qualified
					}
					return al.origName, al.origName
				}
				if al.qualified != "" {
					return rawName, al.qualified
				}
			}
			return rawName, rawQual
		}
		// Member call: obj.prop or chain.obj.prop
		dot := strings.IndexByte(rawQual, '.')
		if dot <= 0 {
			return rawName, rawQual
		}
		rootObj := rawQual[:dot]
		rest := rawQual[dot+1:]
		switch rootObj {
		case "this":
			// Only resolve direct `this.method()` calls; leave delegated field
			// chains like `this.authService.verify()` untouched so attachCalleeDefs
			// does not see a false `EnclosingClass.authService.verify` receiver.
			if caller.classQual != "" && !strings.Contains(rest, ".") {
				return rawName, caller.classQual + "." + rest
			}
			return rawName, rawQual
		case "super":
			if caller.classBase != "" && !strings.Contains(rest, ".") {
				return rawName, caller.classBase + "." + rest
			}
			return rawName, rawQual
		}
		if al, ok := aliases[rootObj]; ok && !al.isTypeOnly {
			if al.isNamespace {
				// Keep `ns.ClassName.method()` receiver-compatible (`ClassName.method`)
				// with attachCalleeDefs instead of `path/to/mod.ClassName.method`.
				if dot2 := strings.IndexByte(rest, '.'); dot2 > 0 && isTSValueClassLikeIdent(rest[:dot2]) {
					return rawName, rest
				}
				if al.qualified != "" {
					return rawName, al.qualified + "." + rest
				}
				return rawName, rawQual
			}
			// Keep class/symbol static method calls receiver-compatible with attachCalleeDefs
			// (`OrigClass.method` rather than `path/to/mod.OrigClass.method`).
			if al.origName != "" {
				return rawName, al.origName + "." + rest
			}
		}
		return rawName, rawQual
	}

	var walkCalls func(n *gotreesitter.Node, override *jstsCallerSpan, aliases map[string]jstsImportAlias)
	walkCalls = func(n *gotreesitter.Node, override *jstsCallerSpan, aliases map[string]jstsImportAlias) {
		if n == nil || len(edges) >= maxEdgesPerFile {
			return
		}
		typ := n.Type(lang)
		switch typ {
		case "import_statement":
			// Handled at module level; skip walking inside import specifiers.
			return

		case "export_statement":
			if n.ChildByFieldName("source", lang) != nil {
				// Barrel re-export already emitted imports + re-export edges.
				return
			}

		case "call_expression", "new_expression":
			line, _ := nodeLineRange(n)
			snippet := firstLineOfNode(n, src)

			// Detect dynamic `import("./mod")` and CommonJS `require("./mod")`.
			// Suppress only the synthetic `import`/`require` callee while continuing
			// to walk arguments so dynamic expressions like `import(chooseModule())`
			// still emit calls to `chooseModule`.
			skipDirectCallee := false
			if typ == "call_expression" {
				if fnNode := n.ChildByFieldName("function", lang); fnNode != nil {
					fnType := fnNode.Type(lang)
					fnText := strings.TrimSpace(fnNode.Text(src))
					if fnType == "import" || (fnType == "identifier" && fnText == "require") {
						skipDirectCallee = true
						if spec := extractFirstStringArg(n.ChildByFieldName("arguments", lang), lang, src); spec != "" {
							emitImportEdge(resolveJSTSModulePath(filePath, spec), line, snippet)
						}
					} else if fnType == "super" || (fnType == "identifier" && fnText == "super") {
						// `super(...)` constructor invocation inside a subclass.
						skipDirectCallee = true
						caller := enclosingCaller(line, override)
						if caller.classBase != "" {
							emitCallEdge("constructor", caller.classBase+".constructor", line, snippet, override, aliases)
						}
					}
				}
			}

			var calleeName, calleeQual string
			caller := enclosingCaller(line, override)
			if !skipDirectCallee {
				rawName, rawQual := tsCallTarget(n, typ, lang, src)
				calleeName, calleeQual = resolveCallee(rawName, rawQual, caller, aliases)
				if calleeName != "" {
					emitCallEdge(calleeName, calleeQual, line, snippet, override, aliases)
				}
			}

			// Collect PascalCase class/DI value arguments (e.g. @UseGuards(AuthGuard),
			// moduleRef.resolve(AuthGuard), @Module({ providers: [AuthGuard] })).
			if argsNode := n.ChildByFieldName("arguments", lang); argsNode != nil {
				seen := map[string]struct{}{}
				if calleeName != "" {
					seen[calleeName+"\x00"+calleeQual] = struct{}{}
				}
				jstsCollectValueRefExprs(argsNode, lang, src, aliases, func(refName, refQual string, refNode *gotreesitter.Node) {
					refLine, _ := nodeLineRange(refNode)
					rName, rQual := resolveCallee(refName, refQual, caller, aliases)
					key := rName + "\x00" + rQual
					if _, dup := seen[key]; dup {
						return
					}
					seen[key] = struct{}{}
					refSnip := snippet
					if refLine != line {
						refSnip = firstLineOfNode(refNode, src)
					}
					emitCallEdge(rName, rQual, refLine, refSnip, override, aliases)
				})
			}

		case "decorator":
			// Bare decorators without parentheses (e.g. @AuthGuard, @guards.AuthGuard).
			// Parenthesized decorators contain a call_expression handled above.
			for i := 0; i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch == nil || !ch.IsNamed() {
					continue
				}
				ct := ch.Type(lang)
				if ct == "identifier" || ct == "member_expression" {
					rawName, rawQual := tsExtractCalleeExpr(ch, lang, src)
					line, _ := nodeLineRange(n)
					caller := enclosingCaller(line, override)
					calleeName, calleeQual := resolveCallee(rawName, rawQual, caller, aliases)
					if calleeName != "" {
						emitCallEdge(calleeName, calleeQual, line, firstLineOfNode(n, src), override, aliases)
					}
				}
			}

		case "extends_clause":
			valNode := jstsExtendsValueNode(n, lang)
			if valNode != nil {
				rawName, rawQual := tsExtractCalleeExpr(valNode, lang, src)
				line, _ := nodeLineRange(n)
				caller := enclosingCaller(line, override)
				calleeName, calleeQual := resolveCallee(rawName, rawQual, caller, aliases)
				if isTSValueClassLikeIdent(calleeName) {
					emitCallEdge(calleeName, calleeQual, line, firstLineOfNode(n, src), override, aliases)
				}
			}

		case "class_heritage":
			// In tree-sitter-javascript, `class Child extends Base` places the base
			// expression directly under `class_heritage` without an `extends_clause`.
			hasExtendsClause := false
			for i := 0; i < n.ChildCount(); i++ {
				if ch := n.Child(i); ch != nil && ch.IsNamed() && ch.Type(lang) == "extends_clause" {
					hasExtendsClause = true
					break
				}
			}
			if !hasExtendsClause {
				if valNode := jstsExtendsValueNode(n, lang); valNode != nil {
					rawName, rawQual := tsExtractCalleeExpr(valNode, lang, src)
					line, _ := nodeLineRange(n)
					caller := enclosingCaller(line, override)
					calleeName, calleeQual := resolveCallee(rawName, rawQual, caller, aliases)
					if isTSValueClassLikeIdent(calleeName) {
						emitCallEdge(calleeName, calleeQual, line, firstLineOfNode(n, src), override, aliases)
					}
				}
			}

		case "jsx_opening_element", "jsx_self_closing_element":
			if nameNode := n.ChildByFieldName("name", lang); nameNode != nil {
				line, _ := nodeLineRange(n)
				caller := enclosingCaller(line, override)
				switch nameNode.Type(lang) {
				case "identifier":
					raw := strings.TrimSpace(nameNode.Text(src))
					// Only emit JSX component tags (uppercase leading rune), never HTML elements (<div>, <span>).
					if jstsIsJSXComponentIdent(raw, definedNames, aliases) {
						cName, cQual := resolveCallee(raw, raw, caller, aliases)
						emitCallEdge(cName, cQual, line, firstLineOfNode(n, src), override, aliases)
					}
				case "member_expression", "nested_identifier":
					rawName, rawQual := tsExtractCalleeExpr(nameNode, lang, src)
					if rawName == "" {
						raw := strings.TrimSpace(nameNode.Text(src))
						if dot := strings.LastIndexByte(raw, '.'); dot > 0 && dot+1 < len(raw) {
							rawName = raw[dot+1:]
							rawQual = raw
						}
					}
					if rawName != "" {
						cName, cQual := resolveCallee(rawName, rawQual, caller, aliases)
						emitCallEdge(cName, cQual, line, firstLineOfNode(n, src), override, aliases)
					}
				}
			}

		case "variable_declarator", "public_field_definition", "field_definition":
			if val := n.ChildByFieldName("value", lang); val != nil {
				vt := val.Type(lang)
				if vt == "array" || vt == "object" {
					seen := map[string]struct{}{}
					line, _ := nodeLineRange(n)
					caller := enclosingCaller(line, override)
					jstsCollectValueRefExprs(val, lang, src, aliases, func(refName, refQual string, refNode *gotreesitter.Node) {
						refLine, _ := nodeLineRange(refNode)
						rName, rQual := resolveCallee(refName, refQual, caller, aliases)
						key := rName + "\x00" + rQual
						if _, dup := seen[key]; dup {
							return
						}
						seen[key] = struct{}{}
						emitCallEdge(rName, rQual, refLine, firstLineOfNode(refNode, src), override, aliases)
					})
				}
			}
		}

		// Lexical scope isolation:
		// 1. Function/method/arrow parameters shadow outer import aliases inside
		//    the function body (while parameter defaults still see outer aliases).
		// 2. Statement blocks mask outer import aliases for local variable/function/class
		//    declarations and bind block-local `require()` aliases without leaking.
		childAliases := aliases
		if typ == "statement_block" {
			childAliases = jstsScopeBlockAliases(n, lang, src, filePath, aliases)
		}
		var fnBodyAliases map[string]jstsImportAlias
		if typ == "function_declaration" || typ == "generator_function_declaration" ||
			typ == "method_definition" || typ == "arrow_function" ||
			typ == "function_expression" || typ == "generator_function" {
			fnBodyAliases = jstsMaskFunctionParamAliases(n, lang, src, aliases)
		}

		var classSelfOverride *jstsCallerSpan
		if typ == "class_declaration" || typ == "abstract_class_declaration" {
			cLine, _ := nodeLineRange(n)
			if idx, ok := classCallerByStartLine[cLine]; ok {
				classSelfOverride = &callers[idx]
			}
		}

		bodyNode := n.ChildByFieldName("body", lang)
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			chType := ch.Type(lang)
			childOverride := override
			if classSelfOverride != nil && (chType == "class_heritage" || chType == "decorator") {
				childOverride = classSelfOverride
			}
			// Attribute sibling `decorator` nodes immediately preceding a class,
			// export_statement wrapping a class, or method_definition to that target.
			if chType == "decorator" && childOverride == nil {
				if target := jstsFindDecoratedSiblingCaller(n, i, lang, callers, classCallerByStartLine, methodCallerByStartLine); target != nil {
					childOverride = target
				}
			}
			effAliases := childAliases
			if fnBodyAliases != nil && bodyNode != nil && ch == bodyNode {
				effAliases = fnBodyAliases
			}
			walkCalls(ch, childOverride, effAliases)
		}
	}

	walkCalls(root, nil, moduleAliases)
	return syms, edges, nil
}

func jstsFindDecoratedSiblingCaller(
	parent *gotreesitter.Node,
	decIdx int,
	lang *gotreesitter.Language,
	callers []jstsCallerSpan,
	classCallerByStartLine map[int]int,
	methodCallerByStartLine map[int]int,
) *jstsCallerSpan {
	for j := decIdx + 1; j < parent.ChildCount(); j++ {
		sib := parent.Child(j)
		if sib == nil || !sib.IsNamed() {
			continue
		}
		st := sib.Type(lang)
		if st == "decorator" || st == "comment" {
			continue
		}
		if st == "export_statement" {
			// Look inside export_statement for the decorated class.
			for k := 0; k < sib.ChildCount(); k++ {
				inner := sib.Child(k)
				if inner == nil || !inner.IsNamed() {
					continue
				}
				it := inner.Type(lang)
				if it == "class_declaration" || it == "abstract_class_declaration" {
					sLine, _ := nodeLineRange(inner)
					if idx, ok := classCallerByStartLine[sLine]; ok {
						return &callers[idx]
					}
				}
			}
			return nil
		}
		sLine, _ := nodeLineRange(sib)
		switch st {
		case "class_declaration", "abstract_class_declaration":
			if idx, ok := classCallerByStartLine[sLine]; ok {
				return &callers[idx]
			}
		case "method_definition", "public_field_definition", "field_definition":
			if idx, ok := methodCallerByStartLine[sLine]; ok {
				return &callers[idx]
			}
		}
		return nil
	}
	return nil
}

func walkJSTSSymbols(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	langName, scope string,
	exported bool,
	isDefaultExport bool,
	inheritedDecorators []*gotreesitter.Node,
	out *[]Symbol,
	classes *[]jstsClassInfo,
	definedNames map[string]string,
	exportedIdents map[string]struct{},
	privateMembers map[string]struct{},
	classSpanByDeclStart map[int]string,
	methodSpanByDeclStart map[int]string,
) {
	if n == nil {
		return
	}
	var pendingDecorators []*gotreesitter.Node
	if len(inheritedDecorators) > 0 {
		pendingDecorators = append(pendingDecorators, inheritedDecorators...)
	}

	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		typ := ch.Type(lang)
		switch typ {
		case "comment":
			// Preserve pending decorators across comments between decorator and target.
			continue

		case "decorator":
			pendingDecorators = append(pendingDecorators, ch)
			continue

		case "export_statement":
			// Barrel re-exports (`export { ... } from "./mod"` or `export * from "./mod"`)
			// do not declare new local symbols.
			if ch.ChildByFieldName("source", lang) != nil {
				pendingDecorators = nil
				continue
			}
			// Check for `export { Foo, Bar as Baz }` or `export default Foo;`.
			hasDefault := jstsNodeHasKeyword(ch, src, "default")
			jstsCollectExportedIdents(ch, lang, src, hasDefault, exportedIdents)
			decs := pendingDecorators
			pendingDecorators = nil
			walkJSTSSymbols(
				ch, lang, src, langName, scope, true, hasDefault, decs,
				out, classes, definedNames, exportedIdents, privateMembers,
				classSpanByDeclStart, methodSpanByDeclStart,
			)

		case "ambient_declaration":
			decs := pendingDecorators
			pendingDecorators = nil
			walkJSTSSymbols(
				ch, lang, src, langName, scope, exported, false, decs,
				out, classes, definedNames, exportedIdents, privateMembers,
				classSpanByDeclStart, methodSpanByDeclStart,
			)

		case "internal_module", "module":
			pendingDecorators = nil
			nameNode := ch.ChildByFieldName("name", lang)
			body := ch.ChildByFieldName("body", lang)
			if nameNode == nil || body == nil {
				continue
			}
			nsName := strings.Trim(strings.TrimSpace(nameNode.Text(src)), `"'`)
			if nsName == "" {
				continue
			}
			qual := nsName
			if scope != "" {
				qual = scope + "." + nsName
			}
			sLine, eLine := nodeLineRange(ch)
			*out = append(*out, Symbol{
				Name:          nsName,
				QualifiedName: qual,
				Kind:          "type",
				Lang:          langName,
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, ch.StartByte(), body.StartByte()),
				IsDef:         true,
				IsExported:    exported,
			})
			if scope == "" {
				definedNames[nsName] = qual
			}
			walkJSTSSymbols(
				body, lang, src, langName, qual, exported, false, nil,
				out, classes, definedNames, exportedIdents, privateMembers,
				classSpanByDeclStart, methodSpanByDeclStart,
			)

		case "function_declaration", "generator_function_declaration", "function_signature":
			pendingDecorators = nil
			isDef := typ != "function_signature"
			name := ""
			if nameNode := ch.ChildByFieldName("name", lang); nameNode != nil {
				name = strings.TrimSpace(nameNode.Text(src))
			}
			if name == "" && isDefaultExport && scope == "" {
				name = "default"
			}
			if name == "" {
				continue
			}
			qual := name
			if scope != "" {
				qual = scope + "." + name
			}
			sigEnd := ch.EndByte()
			if body := ch.ChildByFieldName("body", lang); body != nil {
				sigEnd = body.StartByte()
			}
			sLine, eLine := nodeLineRange(ch)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          "func",
				Lang:          langName,
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, ch.StartByte(), sigEnd),
				IsDef:         isDef,
				IsExported:    exported,
			})
			if scope == "" && isDef {
				definedNames[name] = qual
			}

		case "class_declaration", "abstract_class_declaration":
			decs := appendJSTSDirectDecorators(pendingDecorators, ch, lang)
			pendingDecorators = nil
			name := ""
			if nameNode := ch.ChildByFieldName("name", lang); nameNode != nil {
				name = strings.TrimSpace(nameNode.Text(src))
			}
			if name == "" && isDefaultExport && scope == "" {
				name = "default"
			}
			if name == "" {
				continue
			}
			qual := name
			if scope != "" {
				qual = scope + "." + name
			}
			body := ch.ChildByFieldName("body", lang)
			sigStart := jstsFirstNonDecoratorByte(ch, lang)
			sigEnd := ch.EndByte()
			if body != nil {
				sigEnd = body.StartByte()
			}
			declStartLine, eLine := nodeLineRange(ch)
			sLine := declStartLine
			if len(decs) > 0 {
				if dStart, _ := nodeLineRange(decs[0]); dStart < sLine {
					sLine = dStart
				}
			}
			headerSig := sliceBetween(src, sigStart, sigEnd)
			fullSig := formatJSTSDecoratedSig(decs, headerSig, src)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          "class",
				Lang:          langName,
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           fullSig,
				IsDef:         true,
				IsExported:    exported,
			})
			if scope == "" {
				definedNames[name] = qual
			}
			classSpanByDeclStart[declStartLine] = qual
			*classes = append(*classes, jstsClassInfo{
				name:        name,
				qual:        qual,
				startLine:   sLine,
				endLine:     eLine,
				primaryBase: extractJSTSPrimaryBase(ch, lang, src),
			})
			if body != nil {
				walkJSTSSymbols(
					body, lang, src, langName, qual, exported, false, nil,
					out, classes, definedNames, exportedIdents, privateMembers,
					classSpanByDeclStart, methodSpanByDeclStart,
				)
			}

		case "method_definition", "method_signature", "abstract_method_signature":
			decs := appendJSTSDirectDecorators(pendingDecorators, ch, lang)
			pendingDecorators = nil
			nameNode := ch.ChildByFieldName("name", lang)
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
			body := ch.ChildByFieldName("body", lang)
			sigStart := jstsFirstNonDecoratorByte(ch, lang)
			sigEnd := ch.EndByte()
			if body != nil {
				sigEnd = body.StartByte()
			}
			isDef := typ == "method_definition" && body != nil
			declStartLine, eLine := nodeLineRange(ch)
			sLine := declStartLine
			if len(decs) > 0 {
				if dStart, _ := nodeLineRange(decs[0]); dStart < sLine {
					sLine = dStart
				}
			}
			isPrivate := jstsHasPrivateAccess(ch, lang, src) || strings.HasPrefix(name, "#") || strings.HasPrefix(name, "_")
			if isPrivate {
				privateMembers[qual] = struct{}{}
			}
			headerSig := sliceBetween(src, sigStart, sigEnd)
			fullSig := formatJSTSDecoratedSig(decs, headerSig, src)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          "method",
				Lang:          langName,
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           fullSig,
				IsDef:         isDef,
				IsExported:    exported && !isPrivate,
			})
			if isDef {
				methodSpanByDeclStart[declStartLine] = qual
			}

		case "public_field_definition", "field_definition":
			decs := appendJSTSDirectDecorators(pendingDecorators, ch, lang)
			pendingDecorators = nil
			if scope == "" {
				continue
			}
			nameNode := ch.ChildByFieldName("name", lang)
			if nameNode == nil {
				nameNode = ch.ChildByFieldName("property", lang)
			}
			valNode := ch.ChildByFieldName("value", lang)
			if nameNode == nil || valNode == nil {
				continue
			}
			vt := valNode.Type(lang)
			if vt != "arrow_function" && vt != "function_expression" && vt != "function" && vt != "generator_function" {
				continue
			}
			name := strings.TrimSpace(nameNode.Text(src))
			if name == "" {
				continue
			}
			qual := scope + "." + name
			sigStart := jstsFirstNonDecoratorByte(ch, lang)
			sigEnd := valNode.EndByte()
			if body := valNode.ChildByFieldName("body", lang); body != nil {
				sigEnd = body.StartByte()
			}
			declStartLine, eLine := nodeLineRange(ch)
			sLine := declStartLine
			if len(decs) > 0 {
				if dStart, _ := nodeLineRange(decs[0]); dStart < sLine {
					sLine = dStart
				}
			}
			isPrivate := jstsHasPrivateAccess(ch, lang, src) || strings.HasPrefix(name, "#") || strings.HasPrefix(name, "_")
			if isPrivate {
				privateMembers[qual] = struct{}{}
			}
			headerSig := sliceBetween(src, sigStart, sigEnd)
			fullSig := formatJSTSDecoratedSig(decs, headerSig, src)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          "method",
				Lang:          langName,
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           fullSig,
				IsDef:         true,
				IsExported:    exported && !isPrivate,
			})
			methodSpanByDeclStart[declStartLine] = qual

		case "interface_declaration", "type_alias_declaration", "enum_declaration":
			pendingDecorators = nil
			nameNode := ch.ChildByFieldName("name", lang)
			if nameNode == nil {
				continue
			}
			name := strings.TrimSpace(nameNode.Text(src))
			if name == "" {
				continue
			}
			kind := "type"
			switch typ {
			case "interface_declaration":
				kind = "interface"
			case "enum_declaration":
				kind = "enum"
			}
			body := ch.ChildByFieldName("body", lang)
			sigEnd := ch.EndByte()
			if body != nil {
				sigEnd = body.StartByte()
			}
			sig := sliceBetween(src, ch.StartByte(), sigEnd)
			if typ == "type_alias_declaration" {
				sig = firstLineOfNode(ch, src)
			}
			qual := name
			if scope != "" {
				qual = scope + "." + name
			}
			sLine, eLine := nodeLineRange(ch)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          langName,
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sig,
				IsDef:         true,
				IsExported:    exported,
			})
			if scope == "" {
				definedNames[name] = qual
			}
			if typ == "interface_declaration" && body != nil {
				walkJSTSSymbols(
					body, lang, src, langName, qual, exported, false, nil,
					out, classes, definedNames, exportedIdents, privateMembers,
					classSpanByDeclStart, methodSpanByDeclStart,
				)
			}

		case "lexical_declaration", "variable_declaration":
			pendingDecorators = nil
			isConst := strings.HasPrefix(strings.TrimSpace(ch.Text(src)), "const ")
			for j := 0; j < ch.ChildCount(); j++ {
				decl := ch.Child(j)
				if decl == nil || decl.Type(lang) != "variable_declarator" {
					continue
				}
				nameNode := decl.ChildByFieldName("name", lang)
				valNode := decl.ChildByFieldName("value", lang)
				if nameNode == nil || valNode == nil {
					continue
				}
				if nameNode.Type(lang) != "identifier" {
					continue
				}
				name := strings.TrimSpace(nameNode.Text(src))
				if name == "" {
					continue
				}
				vt := valNode.Type(lang)
				qual := name
				if scope != "" {
					qual = scope + "." + name
				}
				switch vt {
				case "arrow_function", "function_expression", "function", "generator_function":
					sigEnd := valNode.EndByte()
					if body := valNode.ChildByFieldName("body", lang); body != nil {
						sigEnd = body.StartByte()
					}
					sLine, eLine := nodeLineRange(decl)
					*out = append(*out, Symbol{
						Name:          name,
						QualifiedName: qual,
						Kind:          "func",
						Lang:          langName,
						StartLine:     sLine,
						EndLine:       eLine,
						Sig:           sliceBetween(src, decl.StartByte(), sigEnd),
						IsDef:         true,
						IsExported:    exported,
					})
					if scope == "" {
						definedNames[name] = qual
					}
				default:
					// Emit exported const bindings (including post-declaration exports like
					// `const timeoutMs = 500; export { timeoutMs };`) and top-level UPPER_SNAKE
					// constants, excluding plain CommonJS `const x = require(...)` bindings.
					if !isConst || isJSTSRequireCall(valNode, lang, src) {
						continue
					}
					_, postExported := exportedIdents[name]
					effExported := exported || (scope == "" && postExported)
					if !effExported && !isJSTSUpperSnakeConst(name) {
						continue
					}
					sLine, eLine := nodeLineRange(decl)
					*out = append(*out, Symbol{
						Name:          name,
						QualifiedName: qual,
						Kind:          "const",
						Lang:          langName,
						StartLine:     sLine,
						EndLine:       eLine,
						Sig:           firstLineOfNode(ch, src),
						IsDef:         true,
						IsExported:    effExported,
					})
					if scope == "" {
						definedNames[name] = qual
					}
				}
			}

		default:
			pendingDecorators = nil
		}
	}
}

func appendJSTSDirectDecorators(pending []*gotreesitter.Node, target *gotreesitter.Node, lang *gotreesitter.Language) []*gotreesitter.Node {
	var decs []*gotreesitter.Node
	if len(pending) > 0 {
		decs = append(decs, pending...)
	}
	for i := 0; i < target.ChildCount(); i++ {
		ch := target.Child(i)
		if ch != nil && ch.IsNamed() && ch.Type(lang) == "decorator" {
			decs = append(decs, ch)
		}
	}
	return decs
}

func jstsFirstNonDecoratorByte(target *gotreesitter.Node, lang *gotreesitter.Language) uint32 {
	for i := 0; i < target.ChildCount(); i++ {
		ch := target.Child(i)
		if ch == nil {
			continue
		}
		if ch.IsNamed() && (ch.Type(lang) == "decorator" || ch.Type(lang) == "comment") {
			continue
		}
		return ch.StartByte()
	}
	return target.StartByte()
}

func formatJSTSDecoratedSig(decs []*gotreesitter.Node, headerSig string, src []byte) string {
	if len(decs) == 0 {
		return headerSig
	}
	parts := make([]string, 0, len(decs)+1)
	for _, d := range decs {
		txt := compactSig(d.Text(src))
		if txt != "" {
			parts = append(parts, txt)
		}
	}
	if h := compactSig(headerSig); h != "" {
		parts = append(parts, h)
	}
	return strings.Join(parts, " ")
}

func jstsHasPrivateAccess(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch != nil && ch.IsNamed() && ch.Type(lang) == "accessibility_modifier" {
			txt := strings.TrimSpace(ch.Text(src))
			if txt == "private" || txt == "protected" {
				return true
			}
		}
	}
	return false
}

func jstsNodeHasKeyword(n *gotreesitter.Node, src []byte, kw string) bool {
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch != nil && !ch.IsNamed() && strings.TrimSpace(ch.Text(src)) == kw {
			return true
		}
	}
	return false
}

func collectJSTSRootExportedIdents(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, out map[string]struct{}) {
	if root == nil {
		return
	}
	for i := 0; i < root.ChildCount(); i++ {
		ch := root.Child(i)
		if ch == nil || !ch.IsNamed() || ch.Type(lang) != "export_statement" {
			continue
		}
		if ch.ChildByFieldName("source", lang) != nil {
			continue
		}
		hasDefault := jstsNodeHasKeyword(ch, src, "default")
		jstsCollectExportedIdents(ch, lang, src, hasDefault, out)
	}
}

func jstsCollectExportedIdents(exportStmt *gotreesitter.Node, lang *gotreesitter.Language, src []byte, hasDefault bool, out map[string]struct{}) {
	for i := 0; i < exportStmt.ChildCount(); i++ {
		ch := exportStmt.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "export_clause":
			for j := 0; j < ch.ChildCount(); j++ {
				spec := ch.Child(j)
				if spec == nil || !spec.IsNamed() || spec.Type(lang) != "export_specifier" {
					continue
				}
				if nameNode := spec.ChildByFieldName("name", lang); nameNode != nil {
					if nm := strings.TrimSpace(nameNode.Text(src)); nm != "" {
						out[nm] = struct{}{}
					}
				}
			}
		case "identifier":
			if hasDefault {
				if nm := strings.TrimSpace(ch.Text(src)); nm != "" {
					out[nm] = struct{}{}
				}
			}
		}
	}
}

func extractJSTSPrimaryBase(classNode *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	for i := 0; i < classNode.ChildCount(); i++ {
		ch := classNode.Child(i)
		if ch == nil || !ch.IsNamed() || ch.Type(lang) != "class_heritage" {
			continue
		}
		for j := 0; j < ch.ChildCount(); j++ {
			clause := ch.Child(j)
			if clause == nil || !clause.IsNamed() || clause.Type(lang) != "extends_clause" {
				continue
			}
			if valNode := jstsExtendsValueNode(clause, lang); valNode != nil {
				nm, _ := tsExtractCalleeExpr(valNode, lang, src)
				return nm
			}
		}
		// tree-sitter-javascript puts the superclass expression directly under class_heritage.
		if valNode := jstsExtendsValueNode(ch, lang); valNode != nil {
			nm, _ := tsExtractCalleeExpr(valNode, lang, src)
			return nm
		}
	}
	return ""
}

func jstsExtendsValueNode(clause *gotreesitter.Node, lang *gotreesitter.Language) *gotreesitter.Node {
	if valNode := clause.ChildByFieldName("value", lang); valNode != nil {
		return valNode
	}
	for i := 0; i < clause.ChildCount(); i++ {
		ch := clause.Child(i)
		if ch != nil && ch.IsNamed() {
			ct := ch.Type(lang)
			if ct == "identifier" || ct == "member_expression" {
				return ch
			}
		}
	}
	return nil
}

func isJSTSUpperSnakeConst(name string) bool {
	if len(name) < 2 {
		return false
	}
	hasUpper := false
	for _, r := range name {
		if r >= 'A' && r <= 'Z' {
			hasUpper = true
			continue
		}
		if (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return false
	}
	return hasUpper
}

func isJSTSRequireCall(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	if n == nil || n.Type(lang) != "call_expression" {
		return false
	}
	fn := n.ChildByFieldName("function", lang)
	return fn != nil && fn.Type(lang) == "identifier" && strings.TrimSpace(fn.Text(src)) == "require"
}

func extractFirstStringArg(args *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if args == nil {
		return ""
	}
	for i := 0; i < args.ChildCount(); i++ {
		ch := args.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		if ch.Type(lang) == "string" {
			return strings.Trim(strings.TrimSpace(ch.Text(src)), `"'`+"`")
		}
		return ""
	}
	return ""
}

// resolveJSTSModulePath resolves relative TS/JS module specifiers (`./foo`,
// `../bar.js`) against filePath while keeping package specifiers (`@nestjs/common`,
// `react`, `node:fs`) intact.
func resolveJSTSModulePath(filePath, spec string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return ""
	}
	if !strings.HasPrefix(spec, "./") && !strings.HasPrefix(spec, "../") && spec != "." && spec != ".." {
		return spec
	}
	dir := path.Dir(filepath.ToSlash(filePath))
	joined := spec
	if dir != "" && dir != "." {
		joined = path.Clean(dir + "/" + spec)
	} else {
		joined = path.Clean(spec)
	}
	joined = strings.TrimPrefix(joined, "./")
	for _, ext := range []string{".tsx", ".mts", ".cts", ".ts", ".jsx", ".mjs", ".cjs", ".js"} {
		if strings.HasSuffix(strings.ToLower(joined), ext) && len(joined) > len(ext) {
			joined = joined[:len(joined)-len(ext)]
			break
		}
	}
	return joined
}

func jstsImportShortName(modPath string) string {
	short := modPath
	if idx := strings.LastIndexAny(short, "/:"); idx >= 0 && idx+1 < len(short) {
		short = short[idx+1:]
	}
	return short
}

func collectJSTSModuleImportsAndReexports(
	root *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	langName, filePath, fileBase string,
	aliases map[string]jstsImportAlias,
	edges *[]Edge,
) {
	if root == nil {
		return
	}
	emitImp := func(modPath string, line int, snippet string) {
		if len(*edges) >= maxEdgesPerFile || modPath == "" {
			return
		}
		*edges = append(*edges, Edge{
			CallerName:          fileBase,
			CallerQualifiedName: filePath,
			CallerKind:          "file",
			CallerStartLine:     1,
			CallerEndLine:       line,
			CalleeName:          jstsImportShortName(modPath),
			CalleeQualifiedName: modPath,
			Kind:                "imports",
			Lang:                langName,
			Line:                line,
			Snippet:             snippet,
		})
	}
	emitReexportCall := func(callerName, callerQual, callerKind, calleeName, calleeQual string, line int, snippet string) {
		if len(*edges) >= maxEdgesPerFile || calleeName == "" {
			return
		}
		cStart := 1
		if callerKind != "file" {
			cStart = line
		}
		*edges = append(*edges, Edge{
			CallerName:          callerName,
			CallerQualifiedName: callerQual,
			CallerKind:          callerKind,
			CallerStartLine:     cStart,
			CallerEndLine:       line,
			CalleeName:          calleeName,
			CalleeQualifiedName: calleeQual,
			Kind:                "calls",
			Lang:                langName,
			Line:                line,
			Snippet:             snippet,
		})
	}

	for i := 0; i < root.ChildCount(); i++ {
		ch := root.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "import_statement":
			srcNode := ch.ChildByFieldName("source", lang)
			if srcNode == nil {
				continue
			}
			rawSpec := strings.Trim(strings.TrimSpace(srcNode.Text(src)), `"'`)
			resolvedMod := resolveJSTSModulePath(filePath, rawSpec)
			line, _ := nodeLineRange(ch)
			snippet := firstLineOfNode(ch, src)
			emitImp(resolvedMod, line, snippet)

			stmtTypeOnly := jstsNodeHasKeyword(ch, src, "type")
			for j := 0; j < ch.ChildCount(); j++ {
				clause := ch.Child(j)
				if clause == nil || !clause.IsNamed() || clause.Type(lang) != "import_clause" {
					continue
				}
				jstsCollectImportClause(clause, lang, src, resolvedMod, stmtTypeOnly, aliases)
			}

		case "export_statement":
			srcNode := ch.ChildByFieldName("source", lang)
			if srcNode == nil {
				continue
			}
			rawSpec := strings.Trim(strings.TrimSpace(srcNode.Text(src)), `"'`)
			resolvedMod := resolveJSTSModulePath(filePath, rawSpec)
			line, _ := nodeLineRange(ch)
			snippet := firstLineOfNode(ch, src)
			emitImp(resolvedMod, line, snippet)

			// For non-type named barrel re-exports (`export { AuthGuard, RolesGuard as RG } from "./guards"`),
			// emit file-level reference edges so `code_graph(mode="callers")` and `review_context`
			// discover barrel entrypoints when re-exported symbols change.
			if jstsNodeHasKeyword(ch, src, "type") {
				continue
			}
			for j := 0; j < ch.ChildCount(); j++ {
				clause := ch.Child(j)
				if clause == nil || !clause.IsNamed() || clause.Type(lang) != "export_clause" {
					continue
				}
				for k := 0; k < clause.ChildCount(); k++ {
					spec := clause.Child(k)
					if spec == nil || !spec.IsNamed() || spec.Type(lang) != "export_specifier" {
						continue
					}
					if jstsNodeHasKeyword(spec, src, "type") {
						continue
					}
					nameNode := spec.ChildByFieldName("name", lang)
					if nameNode == nil {
						continue
					}
					orig := strings.TrimSpace(nameNode.Text(src))
					if orig == "" || orig == "default" {
						continue
					}
					exportedAlias := orig
					if aliasNode := spec.ChildByFieldName("alias", lang); aliasNode != nil {
						if a := strings.TrimSpace(aliasNode.Text(src)); a != "" {
							exportedAlias = a
						}
					}
					qual := orig
					if resolvedMod != "" {
						qual = resolvedMod + "." + orig
					}
					if exportedAlias != orig {
						// Use a non-file caller kind (`reexport`) with the exported alias name
						// so multi-hop review_context / native reach continues from the barrel
						// alias to downstream consumers importing `exportedAlias`.
						emitReexportCall(exportedAlias, exportedAlias, "reexport", orig, qual, line, snippet)
					} else {
						emitReexportCall(fileBase, filePath, "file", orig, qual, line, snippet)
					}
				}
			}

		case "lexical_declaration", "variable_declaration":
			// Top-level CommonJS `const db = require("./db")` / `const { query: run } = require("./db")`.
			jstsBindRequireDecl(ch, lang, src, filePath, aliases)
		}
	}
}

func jstsCollectImportClause(
	clause *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	resolvedMod string,
	stmtTypeOnly bool,
	aliases map[string]jstsImportAlias,
) {
	for i := 0; i < clause.ChildCount(); i++ {
		ch := clause.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "identifier":
			// Default import: `import AuthService from "./auth"`
			local := strings.TrimSpace(ch.Text(src))
			if local != "" {
				qual := local
				if resolvedMod != "" {
					qual = resolvedMod + "." + local
				}
				aliases[local] = jstsImportAlias{
					origName:   local,
					qualified:  qual,
					isTypeOnly: stmtTypeOnly,
				}
			}
		case "namespace_import":
			// `import * as svc from "./service"`
			for j := 0; j < ch.ChildCount(); j++ {
				id := ch.Child(j)
				if id != nil && id.IsNamed() && id.Type(lang) == "identifier" {
					local := strings.TrimSpace(id.Text(src))
					if local != "" {
						aliases[local] = jstsImportAlias{
							qualified:   resolvedMod,
							isNamespace: true,
							isTypeOnly:  stmtTypeOnly,
						}
					}
					break
				}
			}
		case "named_imports":
			// `import { a, b as c, type D } from "./mod"`
			for j := 0; j < ch.ChildCount(); j++ {
				spec := ch.Child(j)
				if spec == nil || !spec.IsNamed() || spec.Type(lang) != "import_specifier" {
					continue
				}
				specTypeOnly := stmtTypeOnly || jstsNodeHasKeyword(spec, src, "type")
				nameNode := spec.ChildByFieldName("name", lang)
				if nameNode == nil {
					continue
				}
				orig := strings.TrimSpace(nameNode.Text(src))
				if orig == "" {
					continue
				}
				local := orig
				if aliasNode := spec.ChildByFieldName("alias", lang); aliasNode != nil {
					if a := strings.TrimSpace(aliasNode.Text(src)); a != "" {
						local = a
					}
				}
				qual := orig
				if resolvedMod != "" {
					qual = resolvedMod + "." + orig
				}
				aliases[local] = jstsImportAlias{
					origName:   orig,
					qualified:  qual,
					isTypeOnly: specTypeOnly,
				}
			}
		}
	}
}

func jstsBindRequireDecl(
	declStmt *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	filePath string,
	aliases map[string]jstsImportAlias,
) bool {
	bound := false
	for i := 0; i < declStmt.ChildCount(); i++ {
		decl := declStmt.Child(i)
		if decl == nil || decl.Type(lang) != "variable_declarator" {
			continue
		}
		valNode := decl.ChildByFieldName("value", lang)
		if !isJSTSRequireCall(valNode, lang, src) {
			continue
		}
		spec := extractFirstStringArg(valNode.ChildByFieldName("arguments", lang), lang, src)
		if spec == "" {
			continue
		}
		resolvedMod := resolveJSTSModulePath(filePath, spec)
		nameNode := decl.ChildByFieldName("name", lang)
		if nameNode == nil {
			continue
		}
		switch nameNode.Type(lang) {
		case "identifier":
			local := strings.TrimSpace(nameNode.Text(src))
			if local != "" {
				aliases[local] = jstsImportAlias{
					qualified:   resolvedMod,
					isNamespace: true,
				}
				bound = true
			}
		case "object_pattern":
			for j := 0; j < nameNode.ChildCount(); j++ {
				prop := nameNode.Child(j)
				if prop == nil || !prop.IsNamed() {
					continue
				}
				switch prop.Type(lang) {
				case "shorthand_property_identifier_pattern":
					orig := strings.TrimSpace(prop.Text(src))
					if orig != "" {
						qual := orig
						if resolvedMod != "" {
							qual = resolvedMod + "." + orig
						}
						aliases[orig] = jstsImportAlias{origName: orig, qualified: qual}
						bound = true
					}
				case "pair_pattern":
					keyNode := prop.ChildByFieldName("key", lang)
					valPat := prop.ChildByFieldName("value", lang)
					if keyNode != nil && valPat != nil && valPat.Type(lang) == "identifier" {
						orig := strings.TrimSpace(keyNode.Text(src))
						local := strings.TrimSpace(valPat.Text(src))
						if orig != "" && local != "" {
							qual := orig
							if resolvedMod != "" {
								qual = resolvedMod + "." + orig
							}
							aliases[local] = jstsImportAlias{origName: orig, qualified: qual}
							bound = true
						}
					}
				}
			}
		}
	}
	return bound
}

func jstsMaskFunctionParamAliases(
	fnNode *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	parentAliases map[string]jstsImportAlias,
) map[string]jstsImportAlias {
	if len(parentAliases) == 0 {
		return nil
	}
	var shadowed []string
	collectPat := func(pat *gotreesitter.Node) {
		jstsCollectBoundIdentNames(pat, lang, src, &shadowed)
	}
	if params := fnNode.ChildByFieldName("parameters", lang); params != nil {
		collectPat(params)
	}
	if param := fnNode.ChildByFieldName("parameter", lang); param != nil {
		collectPat(param)
	}
	if len(shadowed) == 0 {
		return nil
	}
	hasOverlap := false
	for _, nm := range shadowed {
		if _, ok := parentAliases[nm]; ok {
			hasOverlap = true
			break
		}
	}
	if !hasOverlap {
		return nil
	}
	child := make(map[string]jstsImportAlias, len(parentAliases))
	for k, v := range parentAliases {
		child[k] = v
	}
	for _, nm := range shadowed {
		delete(child, nm)
	}
	return child
}

func jstsScopeBlockAliases(
	block *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	filePath string,
	parentAliases map[string]jstsImportAlias,
) map[string]jstsImportAlias {
	var local map[string]jstsImportAlias
	ensureCloned := func() {
		if local == nil {
			local = make(map[string]jstsImportAlias, len(parentAliases)+4)
			for k, v := range parentAliases {
				local[k] = v
			}
		}
	}
	for i := 0; i < block.ChildCount(); i++ {
		ch := block.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "lexical_declaration", "variable_declaration":
			for j := 0; j < ch.ChildCount(); j++ {
				decl := ch.Child(j)
				if decl == nil || decl.Type(lang) != "variable_declarator" {
					continue
				}
				if isJSTSRequireCall(decl.ChildByFieldName("value", lang), lang, src) {
					ensureCloned()
					jstsBindRequireDecl(ch, lang, src, filePath, local)
					continue
				}
				if nameNode := decl.ChildByFieldName("name", lang); nameNode != nil && len(parentAliases) > 0 {
					var names []string
					jstsCollectBoundIdentNames(nameNode, lang, src, &names)
					for _, nm := range names {
						if _, ok := parentAliases[nm]; ok {
							ensureCloned()
							delete(local, nm)
						}
					}
				}
			}
		case "function_declaration", "generator_function_declaration", "class_declaration", "abstract_class_declaration":
			if nameNode := ch.ChildByFieldName("name", lang); nameNode != nil && len(parentAliases) > 0 {
				nm := strings.TrimSpace(nameNode.Text(src))
				if _, ok := parentAliases[nm]; ok {
					ensureCloned()
					delete(local, nm)
				}
			}
		}
	}
	if local != nil {
		return local
	}
	return parentAliases
}

func jstsCollectBoundIdentNames(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, out *[]string) {
	if n == nil {
		return
	}
	switch n.Type(lang) {
	case "identifier", "shorthand_property_identifier_pattern":
		if nm := strings.TrimSpace(n.Text(src)); nm != "" {
			*out = append(*out, nm)
		}
	case "required_parameter", "optional_parameter":
		if pat := n.ChildByFieldName("pattern", lang); pat != nil {
			jstsCollectBoundIdentNames(pat, lang, src, out)
		}
	case "assignment_pattern":
		if left := n.ChildByFieldName("left", lang); left != nil {
			jstsCollectBoundIdentNames(left, lang, src, out)
		}
	case "pair_pattern":
		if val := n.ChildByFieldName("value", lang); val != nil {
			jstsCollectBoundIdentNames(val, lang, src, out)
		}
	case "formal_parameters", "rest_pattern", "rest_parameter", "object_pattern", "array_pattern":
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch != nil && ch.IsNamed() {
				jstsCollectBoundIdentNames(ch, lang, src, out)
			}
		}
	}
}

func jstsIsJSXComponentIdent(name string, definedNames map[string]string, aliases map[string]jstsImportAlias) bool {
	if name == "" || len(name) > 96 {
		return false
	}
	r := rune(name[0])
	if !unicode.IsUpper(r) {
		return false
	}
	if al, ok := aliases[name]; ok {
		return !al.isTypeOnly
	}
	if _, ok := definedNames[name]; ok {
		return true
	}
	return isTSValueClassLikeIdent(name)
}

func jstsCollectValueRefExprs(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	aliases map[string]jstsImportAlias,
	emit func(name, qual string, node *gotreesitter.Node),
) {
	tsCollectValueRefExprs(n, lang, src, func(refName, refQual string, refNode *gotreesitter.Node) {
		if refQual == refName {
			if al, ok := aliases[refName]; ok && al.isTypeOnly {
				return
			}
		}
		emit(refName, refQual, refNode)
	})
}
