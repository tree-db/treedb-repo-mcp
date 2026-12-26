package symbols

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

type rustImportAlias struct {
	origName  string // imported leaf symbol name
	qualified string // full Rust path e.g. crate::db::Engine
	isModule  bool   // true when imported item is a module or `self`
}

type rustAttrTargetKey struct {
	qual      string
	startLine int
}

type rustCallerSpan struct {
	name      string
	qual      string
	kind      string
	startLine int
	endLine   int
	implType  string // enclosing impl type QualifiedName (for self. / Self::)
}

func extractRustWithEdges(filePath string, src []byte) ([]Symbol, []Edge, error) {
	gp := tsPools["rust"]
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
	definedNames := make(map[string]string, 32)
	typeCallerByQual := make(map[string]int, 16)
	attrTargetByAttrLine := make(map[int]rustAttrTargetKey, 32) // attribute_item start line -> (qual, symStartLine)

	walkRustSymbols(
		root, lang, src, "", false, false,
		&syms, definedNames, attrTargetByAttrLine,
	)

	var edges []Edge
	fileBase := filepath.Base(filePath)
	moduleAliases := make(map[string]rustImportAlias, 32)

	// Build enclosing caller spans (functions, methods, structs, enums, traits).
	callers := make([]rustCallerSpan, 0, len(syms))
	callerByKey := make(map[rustAttrTargetKey]int, len(syms))
	callerByQual := make(map[string]int, len(syms))
	for _, s := range syms {
		if !s.IsDef {
			continue
		}
		switch s.Kind {
		case "func", "method", "struct", "enum", "trait":
			implType := ""
			if s.Kind == "method" {
				if idx := strings.LastIndex(s.QualifiedName, "::"); idx > 0 {
					implType = s.QualifiedName[:idx]
				}
			}
			idx := len(callers)
			callers = append(callers, rustCallerSpan{
				name:      s.Name,
				qual:      s.QualifiedName,
				kind:      s.Kind,
				startLine: s.StartLine,
				endLine:   s.EndLine,
				implType:  implType,
			})
			callerByKey[rustAttrTargetKey{qual: s.QualifiedName, startLine: s.StartLine}] = idx
			if _, exists := callerByQual[s.QualifiedName]; !exists {
				callerByQual[s.QualifiedName] = idx
			}
			if s.Kind == "struct" || s.Kind == "enum" {
				if _, exists := typeCallerByQual[s.QualifiedName]; !exists {
					typeCallerByQual[s.QualifiedName] = idx
				}
			}
		}
	}

	// Collect top-level `use` declarations, `pub use` re-exports, and external `mod foo;` imports.
	collectRustScopeUsesAndMods(root, lang, src, filePath, fileBase, moduleAliases, true, &edges)

	enclosingCaller := func(line int, override *rustCallerSpan) rustCallerSpan {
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
			isTypeKind := func(k string) bool { return k == "struct" || k == "enum" || k == "trait" }
			if bestIdx < 0 || span < bestSpan || (span == bestSpan && isTypeKind(callers[bestIdx].kind) && !isTypeKind(c.kind)) {
				bestIdx = i
				bestSpan = span
			}
		}
		if bestIdx >= 0 {
			return callers[bestIdx]
		}
		return rustCallerSpan{
			name:      fileBase,
			qual:      filePath,
			kind:      "file",
			startLine: 1,
			endLine:   line,
		}
	}

	emitCallEdge := func(calleeName, calleeQual string, line int, snippet string, override *rustCallerSpan, aliases map[string]rustImportAlias) {
		if len(edges) >= maxEdgesPerFile || calleeName == "" || calleeName == "_" {
			return
		}
		isShadowed := false
		if _, ok := definedNames[calleeName]; ok {
			isShadowed = true
		} else if _, ok := aliases[calleeName]; ok {
			isShadowed = true
		}
		if !isShadowed && rustNoiseCall(calleeName, calleeQual) {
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
			Lang:                "rust",
			Line:                line,
			Snippet:             snippet,
		})
	}

	resolveRustCallee := func(rawName, rawQual string, caller rustCallerSpan, aliases map[string]rustImportAlias) (string, string) {
		if rawName == "" {
			return "", ""
		}
		// Unqualified call: `compute()` or `alias()`
		if rawQual == rawName {
			if al, ok := aliases[rawName]; ok {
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
		// Method call via `.`: resolve only direct `self.method()`; leave delegated
		// field chains like `self.wal.flush()` untouched so attachCalleeDefs does
		// not see a false `Store::wal.flush` receiver.
		if dot := strings.IndexByte(rawQual, '.'); dot > 0 && !strings.Contains(rawQual[:dot], "::") {
			rootObj := rawQual[:dot]
			rest := rawQual[dot+1:]
			if rootObj == "self" && caller.implType != "" && !strings.Contains(rest, ".") {
				return rawName, caller.implType + "::" + rest
			}
			return rawName, rawQual
		}
		// Scoped path via `::`: `Self::new()`, `Alias::open()`, `crate::db::Engine::open()`
		if sep := strings.Index(rawQual, "::"); sep > 0 {
			head := rawQual[:sep]
			rest := rawQual[sep+2:]
			if head == "Self" && caller.implType != "" && !strings.Contains(rest, "::") {
				return rawName, caller.implType + "::" + rest
			}
			resolvedQual := rawQual
			if al, ok := aliases[head]; ok {
				if al.isModule && al.qualified != "" {
					resolvedQual = al.qualified + "::" + rest
				} else if al.origName != "" {
					// Receiver-compatible associated function/method (`OrigType::method`).
					return rawName, al.origName + "::" + rest
				}
			}
			// Keep module-qualified associated calls (`crate::db::Engine::open` or
			// `storage::Engine::open`) receiver-compatible (`Engine::open`) with
			// Symbol.QualifiedName so attachCalleeDefs and code_graph match cleanly.
			if compact := rustCompactTypeMethodQual(resolvedQual); compact != "" {
				return rawName, compact
			}
			return rawName, resolvedQual
		}
		return rawName, rawQual
	}

	var walkCalls func(n *gotreesitter.Node, scope string, override *rustCallerSpan, aliases map[string]rustImportAlias)
	walkCalls = func(n *gotreesitter.Node, scope string, override *rustCallerSpan, aliases map[string]rustImportAlias) {
		if n == nil || len(edges) >= maxEdgesPerFile {
			return
		}
		typ := n.Type(lang)
		switch typ {
		case "use_declaration":
			// Handled at block/module scope; skip descending into use trees.
			return

		case "impl_item":
			// Emit `impl Trait for Type` edge using the active lexical aliases so
			// inline `mod` `use` aliases are respected cleanly.
			traitNode := n.ChildByFieldName("trait", lang)
			if traitNode != nil {
				traitName, traitQual := rustTraitTarget(traitNode, lang, src)
				if traitName != "" {
					typeNode := n.ChildByFieldName("type", lang)
					base := rustBaseTypeName(typeNode, lang, src)
					typeQual := base
					if scope != "" && base != "" {
						typeQual = scope + "::" + base
					}
					var implOverride *rustCallerSpan
					if idx, ok := typeCallerByQual[typeQual]; ok {
						implOverride = &callers[idx]
					} else if idx, ok := typeCallerByQual[base]; ok {
						implOverride = &callers[idx]
					}
					sLine, _ := nodeLineRange(n)
					tName, tQual := resolveRustCallee(traitName, traitQual, rustCallerSpan{}, aliases)
					emitCallEdge(tName, tQual, sLine, "impl "+traitQual+" for "+base, implOverride, aliases)
				}
			}

		case "mod_item":
			body := n.ChildByFieldName("body", lang)
			if body == nil {
				return
			}
			modScope := scope
			if nameNode := n.ChildByFieldName("name", lang); nameNode != nil {
				if mn := strings.TrimSpace(nameNode.Text(src)); mn != "" {
					if modScope != "" {
						modScope = modScope + "::" + mn
					} else {
						modScope = mn
					}
				}
			}
			// In Rust, inline `mod inner { ... }` bodies do NOT inherit outer `use`
			// imports; start with a fresh empty alias map for the inline module.
			modAliases := make(map[string]rustImportAlias, 8)
			collectRustScopeUsesAndMods(body, lang, src, filePath, fileBase, modAliases, true, &edges)
			for i := 0; i < body.ChildCount(); i++ {
				ch := body.Child(i)
				if ch != nil && ch.IsNamed() {
					walkCalls(ch, modScope, nil, modAliases)
				}
			}
			return

		case "call_expression":
			rawName, rawQual := rustCallTarget(n, lang, src)
			if rawName != "" {
				line, _ := nodeLineRange(n)
				caller := enclosingCaller(line, override)
				cName, cQual := resolveRustCallee(rawName, rawQual, caller, aliases)
				emitCallEdge(cName, cQual, line, firstLineOfNode(n, src), override, aliases)
			}

		case "macro_invocation":
			line, _ := nodeLineRange(n)
			snippet := firstLineOfNode(n, src)
			caller := enclosingCaller(line, override)
			rawName, rawQual := rustMacroTarget(n, lang, src)
			if rawName != "" && !rustStdMacroNoise(rawName, rawQual) {
				cName, cQual := resolveRustCallee(rawName, rawQual, caller, aliases)
				emitCallEdge(cName, cQual, line, snippet, override, aliases)
			}
			// Also extract function/method calls nested inside macro token trees
			// (e.g. `assert_eq!(open_engine(), 1)`, `vec![build_item()]`, `tokio::select!{ ... }`).
			for i := 0; i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch != nil && ch.IsNamed() && ch.Type(lang) == "token_tree" {
					rustWalkMacroTokenTreeCalls(ch, lang, src, func(mName, mQual string, mLine int) {
						cName, cQual := resolveRustCallee(mName, mQual, caller, aliases)
						emitCallEdge(cName, cQual, mLine, snippet, override, aliases)
					})
				}
			}
			return

		case "attribute_item":
			line, _ := nodeLineRange(n)
			attrOverride := override
			if attrOverride == nil {
				if key, ok := attrTargetByAttrLine[line]; ok {
					if idx, ok := callerByKey[key]; ok {
						attrOverride = &callers[idx]
					} else if idx, ok := typeCallerByQual[key.qual]; ok {
						attrOverride = &callers[idx]
					} else if idx, ok := callerByQual[key.qual]; ok {
						attrOverride = &callers[idx]
					}
				}
			}
			caller := enclosingCaller(line, attrOverride)
			snippet := firstLineOfNode(n, src)
			rustCollectAttributeTargets(n, lang, src, func(aName, aQual string) {
				cName, cQual := resolveRustCallee(aName, aQual, caller, aliases)
				emitCallEdge(cName, cQual, line, snippet, attrOverride, aliases)
			})
			return
		}

		// Lexical scope isolation:
		// 1. Function/closure parameters shadow outer `use` aliases inside the body.
		// 2. Blocks/impl/trait scopes bind local `use` declarations and mask shadowed
		//    local `let` bindings and nested `fn` declarations.
		childAliases := aliases
		if typ == "block" || typ == "declaration_list" {
			childAliases = rustScopeBlockAliases(n, lang, src, filePath, fileBase, aliases, &edges)
		}
		var fnBodyAliases map[string]rustImportAlias
		if typ == "function_item" || typ == "closure_expression" {
			fnBodyAliases = rustMaskFunctionParamAliases(n, lang, src, aliases)
		}
		bodyNode := n.ChildByFieldName("body", lang)

		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			effAliases := childAliases
			if fnBodyAliases != nil && bodyNode != nil && ch == bodyNode {
				effAliases = fnBodyAliases
			}
			walkCalls(ch, scope, override, effAliases)
		}
	}

	walkCalls(root, "", nil, moduleAliases)
	return syms, edges, nil
}

func rustCompactTypeMethodQual(full string) string {
	parts := strings.Split(full, "::")
	if len(parts) < 3 {
		return ""
	}
	typeSeg := parts[len(parts)-2]
	methodSeg := parts[len(parts)-1]
	if len(typeSeg) == 0 || typeSeg[0] < 'A' || typeSeg[0] > 'Z' || methodSeg == "" {
		return ""
	}
	return typeSeg + "::" + methodSeg
}

func walkRustSymbols(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	scope string,
	inImplOrTrait bool,
	inTraitImpl bool,
	out *[]Symbol,
	definedNames map[string]string,
	attrTargetByAttrLine map[int]rustAttrTargetKey,
) {
	if n == nil {
		return
	}
	var pendingAttrs []*gotreesitter.Node
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		typ := ch.Type(lang)
		switch typ {
		case "line_comment", "block_comment":
			continue

		case "attribute_item":
			pendingAttrs = append(pendingAttrs, ch)
			continue

		case "function_item":
			attrs := pendingAttrs
			pendingAttrs = nil
			nameNode := ch.ChildByFieldName("name", lang)
			if nameNode == nil {
				continue
			}
			name := strings.TrimSpace(nameNode.Text(src))
			if name == "" {
				continue
			}
			body := ch.ChildByFieldName("body", lang)
			sigEnd := ch.EndByte()
			if body != nil {
				sigEnd = body.StartByte()
			}
			kind := "func"
			if inImplOrTrait {
				kind = "method"
			}
			qual := name
			if scope != "" {
				qual = scope + "::" + name
			}
			sLine, eLine := nodeLineRange(ch)
			if len(attrs) > 0 {
				if aStart, _ := nodeLineRange(attrs[0]); aStart < sLine {
					sLine = aStart
				}
				for _, a := range attrs {
					aLine, _ := nodeLineRange(a)
					attrTargetByAttrLine[aLine] = rustAttrTargetKey{qual: qual, startLine: sLine}
				}
			}
			headerSig := sliceBetween(src, ch.StartByte(), sigEnd)
			fullSig := formatRustAttributedSig(attrs, headerSig, src)
			isExp := rustIsExported(ch, lang, src) || inTraitImpl
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          "rust",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           fullSig,
				IsDef:         body != nil,
				IsExported:    isExp,
			})
			if scope == "" && body != nil {
				definedNames[name] = qual
			}

		case "function_signature_item":
			attrs := pendingAttrs
			pendingAttrs = nil
			nameNode := ch.ChildByFieldName("name", lang)
			if nameNode == nil {
				continue
			}
			name := strings.TrimSpace(nameNode.Text(src))
			if name == "" {
				continue
			}
			kind := "func"
			if inImplOrTrait {
				kind = "method"
			}
			qual := name
			if scope != "" {
				qual = scope + "::" + name
			}
			sLine, eLine := nodeLineRange(ch)
			if len(attrs) > 0 {
				if aStart, _ := nodeLineRange(attrs[0]); aStart < sLine {
					sLine = aStart
				}
				for _, a := range attrs {
					aLine, _ := nodeLineRange(a)
					attrTargetByAttrLine[aLine] = rustAttrTargetKey{qual: qual, startLine: sLine}
				}
			}
			headerSig := sliceBetween(src, ch.StartByte(), ch.EndByte())
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          "rust",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           formatRustAttributedSig(attrs, headerSig, src),
				IsDef:         false,
				IsExported:    rustIsExported(ch, lang, src) || inTraitImpl,
			})

		case "struct_item", "enum_item", "trait_item", "type_item", "const_item", "static_item", "macro_definition":
			attrs := pendingAttrs
			pendingAttrs = nil
			nameNode := ch.ChildByFieldName("name", lang)
			if nameNode == nil {
				continue
			}
			name := strings.TrimSpace(nameNode.Text(src))
			if name == "" {
				continue
			}
			kind := rustKindForNodeType(typ)
			sigEnd := ch.EndByte()
			if body := ch.ChildByFieldName("body", lang); body != nil {
				sigEnd = body.StartByte()
			}
			headerSig := sliceBetween(src, ch.StartByte(), sigEnd)
			if typ == "macro_definition" {
				headerSig = firstLineOfNode(ch, src)
			}
			qual := name
			if scope != "" {
				qual = scope + "::" + name
			}
			sLine, eLine := nodeLineRange(ch)
			if len(attrs) > 0 {
				if aStart, _ := nodeLineRange(attrs[0]); aStart < sLine {
					sLine = aStart
				}
				for _, a := range attrs {
					aLine, _ := nodeLineRange(a)
					attrTargetByAttrLine[aLine] = rustAttrTargetKey{qual: qual, startLine: sLine}
				}
			}
			isExp := rustIsExported(ch, lang, src)
			if typ == "macro_definition" && rustHasMacroExportAttr(attrs, src) {
				isExp = true
			}
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          "rust",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           formatRustAttributedSig(attrs, headerSig, src),
				IsDef:         true,
				IsExported:    isExp,
			})
			if scope == "" {
				definedNames[name] = qual
			}
			if typ == "trait_item" {
				if body := ch.ChildByFieldName("body", lang); body != nil {
					walkRustSymbols(body, lang, src, qual, true, isExp, out, definedNames, attrTargetByAttrLine)
				}
			}

		case "impl_item":
			attrs := pendingAttrs
			pendingAttrs = nil
			typeNode := ch.ChildByFieldName("type", lang)
			body := ch.ChildByFieldName("body", lang)
			traitNode := ch.ChildByFieldName("trait", lang)
			base := rustBaseTypeName(typeNode, lang, src)
			implScope := scope
			if base != "" {
				if implScope != "" {
					implScope = implScope + "::" + base
				} else {
					implScope = base
				}
			}
			if len(attrs) > 0 && implScope != "" {
				for _, a := range attrs {
					aLine, _ := nodeLineRange(a)
					attrTargetByAttrLine[aLine] = rustAttrTargetKey{qual: implScope}
				}
			}
			traitName, _ := rustTraitTarget(traitNode, lang, src)
			if body != nil {
				walkRustSymbols(body, lang, src, implScope, true, traitName != "", out, definedNames, attrTargetByAttrLine)
			}

		case "mod_item":
			pendingAttrs = nil
			body := ch.ChildByFieldName("body", lang)
			if body == nil {
				continue
			}
			modScope := scope
			if nameNode := ch.ChildByFieldName("name", lang); nameNode != nil {
				if mn := strings.TrimSpace(nameNode.Text(src)); mn != "" {
					if modScope != "" {
						modScope = modScope + "::" + mn
					} else {
						modScope = mn
					}
				}
			}
			walkRustSymbols(body, lang, src, modScope, false, false, out, definedNames, attrTargetByAttrLine)

		default:
			pendingAttrs = nil
		}
	}
}

func formatRustAttributedSig(attrs []*gotreesitter.Node, headerSig string, src []byte) string {
	if len(attrs) == 0 {
		return headerSig
	}
	parts := make([]string, 0, len(attrs)+1)
	for _, a := range attrs {
		txt := compactSig(a.Text(src))
		if txt != "" {
			parts = append(parts, txt)
		}
	}
	if h := compactSig(headerSig); h != "" {
		parts = append(parts, h)
	}
	return strings.Join(parts, " ")
}

func rustIsExported(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || ch.Type(lang) != "visibility_modifier" {
			continue
		}
		txt := strings.TrimSpace(ch.Text(src))
		// Bare `pub` is crate-public API; restricted `pub(crate)`/`pub(super)`/`pub(self)` are internal.
		return txt == "pub"
	}
	return false
}

func rustHasMacroExportAttr(attrs []*gotreesitter.Node, src []byte) bool {
	for _, a := range attrs {
		if strings.Contains(a.Text(src), "macro_export") {
			return true
		}
	}
	return false
}

func rustTraitTarget(traitNode *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (name, qual string) {
	if traitNode == nil {
		return "", ""
	}
	switch traitNode.Type(lang) {
	case "type_identifier", "identifier":
		t := strings.TrimSpace(traitNode.Text(src))
		return t, t
	case "generic_type":
		if inner := traitNode.ChildByFieldName("type", lang); inner != nil {
			return rustTraitTarget(inner, lang, src)
		}
	case "scoped_type_identifier", "scoped_identifier":
		raw := strings.TrimSpace(traitNode.Text(src))
		if idx := strings.IndexByte(raw, '<'); idx >= 0 {
			raw = strings.TrimSpace(raw[:idx])
		}
		if nmNode := traitNode.ChildByFieldName("name", lang); nmNode != nil {
			return strings.TrimSpace(nmNode.Text(src)), raw
		}
		if sep := strings.LastIndex(raw, "::"); sep >= 0 && sep+2 < len(raw) {
			return raw[sep+2:], raw
		}
		return raw, raw
	}
	raw := strings.TrimSpace(traitNode.Text(src))
	if idx := strings.IndexByte(raw, '<'); idx >= 0 {
		raw = strings.TrimSpace(raw[:idx])
	}
	if sep := strings.LastIndex(raw, "::"); sep >= 0 && sep+2 < len(raw) {
		return raw[sep+2:], raw
	}
	return raw, raw
}

func collectRustScopeUsesAndMods(
	container *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	filePath, fileBase string,
	aliases map[string]rustImportAlias,
	allowReexportCalls bool,
	edges *[]Edge,
) {
	if container == nil {
		return
	}
	emitImp := func(short, full string, line int, snippet string) {
		if len(*edges) >= maxEdgesPerFile || short == "" || full == "" {
			return
		}
		*edges = append(*edges, Edge{
			CallerName:          fileBase,
			CallerQualifiedName: filePath,
			CallerKind:          "file",
			CallerStartLine:     1,
			CallerEndLine:       line,
			CalleeName:          short,
			CalleeQualifiedName: full,
			Kind:                "imports",
			Lang:                "rust",
			Line:                line,
			Snippet:             snippet,
		})
	}
	emitReexport := func(callerName, callerQual, callerKind, short, full string, line int, snippet string) {
		if len(*edges) >= maxEdgesPerFile || short == "" || short == "*" {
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
			CalleeName:          short,
			CalleeQualifiedName: full,
			Kind:                "calls",
			Lang:                "rust",
			Line:                line,
			Snippet:             snippet,
		})
	}

	for i := 0; i < container.ChildCount(); i++ {
		ch := container.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "use_declaration":
			arg := ch.ChildByFieldName("argument", lang)
			if arg == nil {
				continue
			}
			line, _ := nodeLineRange(ch)
			snippet := firstLineOfNode(ch, src)
			isPubUse := allowReexportCalls && rustHasVisibility(ch, lang)
			rustFlattenUseTree(arg, lang, src, "", func(origName, localName, fullPath string, isWildcard bool) {
				if isWildcard {
					emitImp(rustLastPathSeg(fullPath), fullPath, line, snippet)
					return
				}
				if origName == "" || fullPath == "" {
					return
				}
				emitImp(origName, fullPath, line, snippet)
				if localName != "" && localName != "_" {
					isMod := len(origName) > 0 && origName[0] >= 'a' && origName[0] <= 'z' && !strings.Contains(origName, "!")
					aliases[localName] = rustImportAlias{
						origName:  origName,
						qualified: fullPath,
						isModule:  isMod,
					}
				}
				if isPubUse {
					if localName != "" && localName != "_" && localName != origName {
						emitReexport(localName, localName, "reexport", origName, fullPath, line, snippet)
					} else {
						emitReexport(fileBase, filePath, "file", origName, fullPath, line, snippet)
					}
				}
			})

		case "mod_item":
			// External module declaration: `mod sub;` (no body).
			if ch.ChildByFieldName("body", lang) != nil {
				continue
			}
			nameNode := ch.ChildByFieldName("name", lang)
			if nameNode == nil {
				continue
			}
			modName := strings.TrimSpace(nameNode.Text(src))
			if modName == "" {
				continue
			}
			line, _ := nodeLineRange(ch)
			resolved := modName
			if dir := path.Dir(filepath.ToSlash(filePath)); dir != "" && dir != "." {
				resolved = path.Clean(dir + "/" + modName)
			}
			emitImp(modName, resolved, line, firstLineOfNode(ch, src))
		}
	}
}

func rustMaskFunctionParamAliases(
	fnNode *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	parentAliases map[string]rustImportAlias,
) map[string]rustImportAlias {
	if len(parentAliases) == 0 {
		return nil
	}
	params := fnNode.ChildByFieldName("parameters", lang)
	if params == nil {
		return nil
	}
	var shadowed []string
	rustCollectBoundIdentNames(params, lang, src, &shadowed)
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
	child := make(map[string]rustImportAlias, len(parentAliases))
	for k, v := range parentAliases {
		child[k] = v
	}
	for _, nm := range shadowed {
		delete(child, nm)
	}
	return child
}

func rustScopeBlockAliases(
	block *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	filePath, fileBase string,
	parentAliases map[string]rustImportAlias,
	edges *[]Edge,
) map[string]rustImportAlias {
	var local map[string]rustImportAlias
	ensureCloned := func() {
		if local == nil {
			local = make(map[string]rustImportAlias, len(parentAliases)+4)
			for k, v := range parentAliases {
				local[k] = v
			}
		}
	}
	hasUse := false
	for i := 0; i < block.ChildCount(); i++ {
		ch := block.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "use_declaration":
			hasUse = true
		case "mod_item":
			if ch.ChildByFieldName("body", lang) == nil {
				hasUse = true
			}
		case "let_declaration":
			if len(parentAliases) > 0 {
				if pat := ch.ChildByFieldName("pattern", lang); pat != nil {
					var names []string
					rustCollectBoundIdentNames(pat, lang, src, &names)
					for _, nm := range names {
						if _, ok := parentAliases[nm]; ok {
							ensureCloned()
							delete(local, nm)
						}
					}
				}
			}
		case "function_item":
			if len(parentAliases) > 0 {
				if nmNode := ch.ChildByFieldName("name", lang); nmNode != nil {
					nm := strings.TrimSpace(nmNode.Text(src))
					if _, ok := parentAliases[nm]; ok {
						ensureCloned()
						delete(local, nm)
					}
				}
			}
		}
	}
	if hasUse {
		ensureCloned()
		collectRustScopeUsesAndMods(block, lang, src, filePath, fileBase, local, false, edges)
	}
	if local != nil {
		return local
	}
	return parentAliases
}

func rustCollectBoundIdentNames(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, out *[]string) {
	if n == nil {
		return
	}
	switch n.Type(lang) {
	case "identifier":
		if nm := strings.TrimSpace(n.Text(src)); nm != "" && nm != "_" {
			*out = append(*out, nm)
		}
	case "parameter":
		if pat := n.ChildByFieldName("pattern", lang); pat != nil {
			rustCollectBoundIdentNames(pat, lang, src, out)
		}
	case "parameters", "closure_parameters", "tuple_pattern", "slice_pattern", "reference_pattern", "mut_pattern":
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch != nil && ch.IsNamed() {
				rustCollectBoundIdentNames(ch, lang, src, out)
			}
		}
	}
}

func rustJoinPath(prefix, seg string) string {
	seg = strings.TrimSpace(seg)
	if prefix == "" {
		return seg
	}
	if seg == "" || seg == "self" {
		return prefix
	}
	return prefix + "::" + seg
}

func rustLastPathSeg(full string) string {
	if sep := strings.LastIndex(full, "::"); sep >= 0 && sep+2 < len(full) {
		return full[sep+2:]
	}
	return full
}

func rustFlattenUseTree(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	prefix string,
	emit func(origName, localName, fullPath string, isWildcard bool),
) {
	if n == nil {
		return
	}
	switch n.Type(lang) {
	case "identifier", "self", "crate", "super", "metavariable":
		seg := strings.TrimSpace(n.Text(src))
		full := rustJoinPath(prefix, seg)
		orig := seg
		if seg == "self" {
			orig = rustLastPathSeg(full)
		}
		emit(orig, orig, full, false)

	case "scoped_identifier":
		full := rustJoinPath(prefix, strings.TrimSpace(n.Text(src)))
		orig := rustLastPathSeg(full)
		emit(orig, orig, full, false)

	case "use_as_clause":
		pathNode := n.ChildByFieldName("path", lang)
		aliasNode := n.ChildByFieldName("alias", lang)
		if pathNode == nil {
			return
		}
		local := ""
		if aliasNode != nil {
			local = strings.TrimSpace(aliasNode.Text(src))
		}
		rustFlattenUseTree(pathNode, lang, src, prefix, func(origName, _, fullPath string, isWildcard bool) {
			if local == "" {
				local = origName
			}
			emit(origName, local, fullPath, isWildcard)
		})

	case "scoped_use_list":
		subPrefix := prefix
		if pNode := n.ChildByFieldName("path", lang); pNode != nil {
			subPrefix = rustJoinPath(prefix, strings.TrimSpace(pNode.Text(src)))
		}
		if listNode := n.ChildByFieldName("list", lang); listNode != nil {
			rustFlattenUseTree(listNode, lang, src, subPrefix, emit)
		}

	case "use_list":
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch != nil && ch.IsNamed() {
				rustFlattenUseTree(ch, lang, src, prefix, emit)
			}
		}

	case "use_wildcard":
		base := prefix
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch != nil && ch.IsNamed() {
				base = rustJoinPath(prefix, strings.TrimSpace(ch.Text(src)))
				break
			}
		}
		if base != "" {
			emit("*", "", base, true)
		}
	}
}

func rustCallTarget(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, string) {
	fnNode := n.ChildByFieldName("function", lang)
	if fnNode == nil {
		return "", ""
	}
	return rustExtractCalleeExpr(fnNode, lang, src)
}

func rustExtractCalleeExpr(fnNode *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, string) {
	if fnNode == nil {
		return "", ""
	}
	switch fnNode.Type(lang) {
	case "identifier", "type_identifier", "field_identifier":
		txt := strings.TrimSpace(fnNode.Text(src))
		return txt, txt
	case "generic_function":
		if inner := fnNode.ChildByFieldName("function", lang); inner != nil {
			return rustExtractCalleeExpr(inner, lang, src)
		}
	case "field_expression":
		fieldNode := fnNode.ChildByFieldName("field", lang)
		if fieldNode == nil {
			return "", ""
		}
		nm := strings.TrimSpace(fieldNode.Text(src))
		if valNode := fnNode.ChildByFieldName("value", lang); valNode != nil {
			vt := strings.TrimSpace(valNode.Text(src))
			if vt != "" && len(vt) <= 64 && !strings.ContainsAny(vt, " \t\n()") {
				return nm, vt + "." + nm
			}
		}
		return nm, nm
	case "scoped_identifier":
		full := strings.TrimSpace(fnNode.Text(src))
		if idx := strings.IndexByte(full, '<'); idx >= 0 {
			full = strings.TrimSpace(full[:idx])
		}
		if nmNode := fnNode.ChildByFieldName("name", lang); nmNode != nil {
			nm := strings.TrimSpace(nmNode.Text(src))
			if full != "" && len(full) <= 96 {
				return nm, full
			}
			return nm, nm
		}
		if sep := strings.LastIndex(full, "::"); sep >= 0 && sep+2 < len(full) {
			return full[sep+2:], full
		}
		return full, full
	}
	return "", ""
}

func rustMacroTarget(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, string) {
	macroNode := n.ChildByFieldName("macro", lang)
	if macroNode == nil {
		return "", ""
	}
	return rustExtractCalleeExpr(macroNode, lang, src)
}

// rustWalkMacroTokenTreeCalls scans a Rust macro `token_tree` for call patterns
// (`foo(...)`, `a::b(...)`, `self.foo(...)`) and invokes emit for each call target.
func rustWalkMacroTokenTreeCalls(
	tt *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	emit func(name, qual string, line int),
) {
	if tt == nil {
		return
	}
	count := tt.ChildCount()
	for i := 0; i < count; i++ {
		ch := tt.Child(i)
		if ch == nil {
			continue
		}
		ct := ch.Type(lang)
		if ct == "token_tree" {
			rustWalkMacroTokenTreeCalls(ch, lang, src, emit)
			continue
		}
		if ct != "identifier" && ct != "self" && ct != "crate" && ct != "super" {
			continue
		}
		// Check if this starts a scoped path (`a::b::c`) or field call (`x.foo`) followed by `(...)`.
		startIdx := i
		endIdx := i
		for endIdx+2 < count {
			sep := tt.Child(endIdx + 1)
			nxt := tt.Child(endIdx + 2)
			if sep == nil || nxt == nil {
				break
			}
			sepTxt := strings.TrimSpace(sep.Text(src))
			nt := nxt.Type(lang)
			if (sepTxt == "::" || sepTxt == ".") && (nt == "identifier" || nt == "self" || nt == "super") {
				endIdx += 2
				continue
			}
			break
		}
		// Must be immediately followed by a parenthesized token_tree `(...)`.
		if endIdx+1 < count {
			nextTok := tt.Child(endIdx + 1)
			if nextTok != nil && nextTok.Type(lang) == "token_tree" {
				ntText := strings.TrimSpace(nextTok.Text(src))
				if strings.HasPrefix(ntText, "(") {
					var b strings.Builder
					for k := startIdx; k <= endIdx; k++ {
						if tok := tt.Child(k); tok != nil {
							b.WriteString(strings.TrimSpace(tok.Text(src)))
						}
					}
					full := b.String()
					lastTok := tt.Child(endIdx)
					name := ""
					if lastTok != nil {
						name = strings.TrimSpace(lastTok.Text(src))
					}
					if name != "" && name != "if" && name != "for" && name != "while" && name != "match" && name != "let" && name != "return" {
						line, _ := nodeLineRange(lastTok)
						emit(name, full, line)
					}
				}
			}
		}
		i = endIdx
	}
}

func rustCollectAttributeTargets(attrItem *gotreesitter.Node, lang *gotreesitter.Language, src []byte, emit func(name, qual string)) {
	for i := 0; i < attrItem.ChildCount(); i++ {
		attr := attrItem.Child(i)
		if attr == nil || !attr.IsNamed() || attr.Type(lang) != "attribute" {
			continue
		}
		var pathNode, argsNode *gotreesitter.Node
		for j := 0; j < attr.ChildCount(); j++ {
			ch := attr.Child(j)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			ct := ch.Type(lang)
			if ct == "identifier" || ct == "scoped_identifier" {
				pathNode = ch
			} else if ct == "token_tree" {
				argsNode = ch
			}
		}
		if pathNode == nil {
			continue
		}
		attrName, attrQual := rustExtractCalleeExpr(pathNode, lang, src)
		if attrName == "" {
			continue
		}
		if attrName == "derive" && argsNode != nil {
			rustExtractDeriveTargets(argsNode.Text(src), emit)
			continue
		}
		if !rustBuiltinAttrNoise(attrName) {
			emit(attrName, attrQual)
		}
	}
}

func rustExtractDeriveTargets(rawTokenTree string, emit func(name, qual string)) {
	trimmed := strings.TrimSpace(rawTokenTree)
	trimmed = strings.TrimPrefix(trimmed, "(")
	trimmed = strings.TrimSuffix(trimmed, ")")
	for _, part := range strings.Split(trimmed, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		short := rustLastPathSeg(p)
		if short == "" || rustStdDeriveNoise(short) {
			continue
		}
		emit(short, p)
	}
}

var rustBuiltinNoiseMap = map[string]struct{}{
	"Some": {}, "None": {}, "Ok": {}, "Err": {},
	"Box": {}, "Vec": {}, "Arc": {}, "Rc": {}, "String": {},
	"Option": {}, "Result": {}, "drop": {},
}

func rustNoiseCall(name, qual string) bool {
	if qual != name {
		return false
	}
	_, skip := rustBuiltinNoiseMap[name]
	return skip
}

var rustStdMacros = map[string]struct{}{
	"println": {}, "eprintln": {}, "print": {}, "eprint": {},
	"format": {}, "format_args": {}, "write": {}, "writeln": {},
	"vec": {}, "panic": {}, "todo": {}, "unimplemented": {}, "unreachable": {},
	"assert": {}, "assert_eq": {}, "assert_ne": {},
	"debug_assert": {}, "debug_assert_eq": {}, "debug_assert_ne": {},
	"dbg": {}, "matches": {}, "cfg": {},
	"include": {}, "include_str": {}, "include_bytes": {},
	"env": {}, "option_env": {}, "concat": {}, "stringify": {},
	"file": {}, "line": {}, "column": {}, "module_path": {},
	"compile_error": {},
}

func rustStdMacroNoise(name, qual string) bool {
	if qual != name {
		return false
	}
	_, skip := rustStdMacros[name]
	return skip
}

var rustStdDerives = map[string]struct{}{
	"Debug": {}, "Clone": {}, "Copy": {},
	"PartialEq": {}, "Eq": {}, "PartialOrd": {}, "Ord": {},
	"Hash": {}, "Default": {},
}

func rustStdDeriveNoise(name string) bool {
	_, skip := rustStdDerives[name]
	return skip
}

var rustBuiltinAttrs = map[string]struct{}{
	"allow": {}, "warn": {}, "deny": {}, "forbid": {},
	"cfg": {}, "cfg_attr": {}, "doc": {}, "inline": {}, "cold": {},
	"must_use": {}, "deprecated": {}, "non_exhaustive": {}, "repr": {},
	"test": {}, "ignore": {}, "should_panic": {}, "bench": {},
	"macro_export": {}, "macro_use": {}, "no_mangle": {}, "export_name": {},
	"link": {}, "link_name": {}, "link_section": {}, "used": {},
	"track_caller": {}, "automatically_derived": {}, "path": {},
	"feature": {}, "recursion_limit": {}, "type_length_limit": {},
}

func rustBuiltinAttrNoise(name string) bool {
	_, skip := rustBuiltinAttrs[name]
	return skip
}
