package symbols

import (
	"path/filepath"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

type ccppCallerSpan struct {
	name      string
	qual      string
	kind      string
	startLine int
	endLine   int
	startByte uint32
	endByte   uint32
	classQual string
}

func extractCCppWithEdges(langName, filePath string, src []byte) ([]Symbol, []Edge, error) {
	gp := tsPools[langName]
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
	var symMeta []struct {
		startByte uint32
		endByte   uint32
	}
	walkCCppSymbols(root, lang, src, langName, nil, false, &syms, &symMeta)

	var edges []Edge
	fileBase := filepath.Base(filePath)

	callers := make([]ccppCallerSpan, 0, len(syms))
	callerIdxByStartByte := make(map[uint32]int, len(syms))
	for i, s := range syms {
		if !s.IsDef {
			continue
		}
		meta := symMeta[i]
		switch s.Kind {
		case "func", "method", "class", "struct":
			cQual := ""
			if s.Kind == "class" || s.Kind == "struct" {
				cQual = s.QualifiedName
			} else if s.Kind == "method" {
				if idx := strings.LastIndex(s.QualifiedName, "::"); idx > 0 {
					cQual = s.QualifiedName[:idx]
				}
			}
			idx := len(callers)
			callers = append(callers, ccppCallerSpan{
				name:      s.Name,
				qual:      s.QualifiedName,
				kind:      s.Kind,
				startLine: s.StartLine,
				endLine:   s.EndLine,
				startByte: meta.startByte,
				endByte:   meta.endByte,
				classQual: cQual,
			})
			callerIdxByStartByte[meta.startByte] = idx
		}
	}

	enclosingCaller := func(line int, nodeStartByte uint32, override *ccppCallerSpan) ccppCallerSpan {
		if override != nil {
			return *override
		}
		bestIdx := -1
		bestSpan := uint32(1<<32 - 1)
		isType := func(k string) bool { return k == "class" || k == "struct" }
		for i, c := range callers {
			if nodeStartByte < c.startByte || nodeStartByte > c.endByte {
				continue
			}
			span := c.endByte - c.startByte
			if bestIdx < 0 || span < bestSpan || (span == bestSpan && isType(callers[bestIdx].kind) && !isType(c.kind)) {
				bestIdx = i
				bestSpan = span
			}
		}
		if bestIdx >= 0 {
			return callers[bestIdx]
		}
		return ccppCallerSpan{
			name:      fileBase,
			qual:      filePath,
			kind:      "file",
			startLine: 1,
			endLine:   line,
		}
	}

	emitCallEdge := func(calleeName, calleeQual string, line int, nodeStartByte uint32, snippet string, override *ccppCallerSpan) {
		if len(edges) >= maxEdgesPerFile || calleeName == "" || calleeName == "_" {
			return
		}
		caller := enclosingCaller(line, nodeStartByte, override)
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

	emitImportEdge := func(impTarget string, line int, snippet string) {
		if len(edges) >= maxEdgesPerFile || impTarget == "" {
			return
		}
		short := impTarget
		if idx := strings.LastIndexAny(short, "/:"); idx >= 0 && idx+1 < len(short) {
			short = short[idx+1:]
		}
		edges = append(edges, Edge{
			CallerName:          fileBase,
			CallerQualifiedName: filePath,
			CallerKind:          "file",
			CallerStartLine:     1,
			CallerEndLine:       line,
			CalleeName:          short,
			CalleeQualifiedName: impTarget,
			Kind:                "imports",
			Lang:                langName,
			Line:                line,
			Snippet:             snippet,
		})
	}

	var walkCalls func(n *gotreesitter.Node, override *ccppCallerSpan)
	walkCalls = func(n *gotreesitter.Node, override *ccppCallerSpan) {
		if n == nil || len(edges) >= maxEdgesPerFile {
			return
		}
		typ := n.Type(lang)
		switch typ {
		case "preproc_include":
			if p := n.ChildByFieldName("path", lang); p != nil {
				line, _ := nodeLineRange(n)
				emitImportEdge(strings.Trim(strings.TrimSpace(p.Text(src)), `"<>`), line, firstLineOfNode(n, src))
			}
			return

		case "using_declaration":
			if langName == "cpp" {
				txt := stripInlineComment(strings.TrimSpace(firstLineOfNode(n, src)))
				txt = strings.TrimPrefix(txt, "using ")
				txt = strings.TrimPrefix(txt, "namespace ")
				txt = strings.TrimSpace(strings.TrimRight(txt, ";"))
				if txt != "" {
					line, _ := nodeLineRange(n)
					emitImportEdge(txt, line, firstLineOfNode(n, src))
				}
			}
			return

		case "base_class_clause":
			if langName == "cpp" {
				line, _ := nodeLineRange(n)
				for i := 0; i < n.ChildCount(); i++ {
					ch := n.Child(i)
					if ch == nil || !ch.IsNamed() {
						continue
					}
					if bName, bQual := ccppBaseClassName(ch, lang, src); bName != "" {
						emitCallEdge(bName, bQual, line, n.StartByte(), firstLineOfNode(n, src), override)
					}
				}
			}
			return

		case "call_expression":
			line, _ := nodeLineRange(n)
			caller := enclosingCaller(line, n.StartByte(), override)
			calleeName, calleeQual := ccppCallTarget(n, lang, src, caller)
			if calleeName != "" {
				emitCallEdge(calleeName, calleeQual, line, n.StartByte(), firstLineOfNode(n, src), override)
			}

		case "new_expression":
			if langName == "cpp" {
				if tNode := n.ChildByFieldName("type", lang); tNode != nil {
					if tName, tQual := ccppBaseClassName(tNode, lang, src); tName != "" {
						line, _ := nodeLineRange(n)
						emitCallEdge(tName, tQual, line, n.StartByte(), firstLineOfNode(n, src), override)
					}
				}
			}
		}

		var classOverride *ccppCallerSpan
		if langName == "cpp" && (typ == "class_specifier" || typ == "struct_specifier") {
			if idx, ok := callerIdxByStartByte[n.StartByte()]; ok {
				classOverride = &callers[idx]
			}
		}
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			childOv := override
			if classOverride != nil && ch.Type(lang) == "base_class_clause" {
				childOv = classOverride
			}
			walkCalls(ch, childOv)
		}
	}

	walkCalls(root, nil)
	return syms, edges, nil
}

func walkCCppSymbols(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	langName string,
	scope []string,
	inClass bool,
	out *[]Symbol,
	symMeta *[]struct {
		startByte uint32
		endByte   uint32
	},
) {
	if n == nil {
		return
	}
	pushMeta := func(node *gotreesitter.Node) {
		*symMeta = append(*symMeta, struct {
			startByte uint32
			endByte   uint32
		}{startByte: node.StartByte(), endByte: node.EndByte()})
	}
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		typ := ch.Type(lang)
		switch typ {
		case "translation_unit", "declaration_list", "linkage_specification",
			"preproc_if", "preproc_ifdef", "preproc_else", "preproc_elif",
			"template_declaration":
			walkCCppSymbols(ch, lang, src, langName, scope, inClass, out, symMeta)

		case "namespace_definition":
			nextScope := scope
			if nameNode := ch.ChildByFieldName("name", lang); nameNode != nil {
				if ns := strings.TrimSpace(nameNode.Text(src)); ns != "" {
					nextScope = append(append([]string(nil), scope...), ns)
				}
			}
			if body := ch.ChildByFieldName("body", lang); body != nil {
				walkCCppSymbols(body, lang, src, langName, nextScope, false, out, symMeta)
			}

		case "function_definition":
			prev := len(*out)
			emitCCppFunctionDef(ch, lang, src, langName, scope, inClass, out)
			for len(*symMeta) < len(*out) && len(*out) > prev {
				pushMeta(ch)
			}

		case "declaration", "field_declaration":
			prev := len(*out)
			emitCCppDeclarationWithMeta(ch, lang, src, langName, scope, inClass, out, symMeta)
			for len(*symMeta) < len(*out) && len(*out) > prev {
				pushMeta(ch)
			}

		case "struct_specifier", "union_specifier", "class_specifier":
			emitCCppAggregateWithMeta(ch, lang, src, langName, scope, out, symMeta)

		case "enum_specifier":
			prev := len(*out)
			emitCCppEnum(ch, lang, src, langName, scope, out)
			for len(*symMeta) < len(*out) && len(*out) > prev {
				pushMeta(ch)
			}

		case "type_definition":
			prev := len(*out)
			emitCCppTypedef(ch, lang, src, langName, scope, out)
			for len(*symMeta) < len(*out) && len(*out) > prev {
				pushMeta(ch)
			}

		case "preproc_function_def":
			if nameNode := ch.ChildByFieldName("name", lang); nameNode != nil {
				name := strings.TrimSpace(nameNode.Text(src))
				if name != "" {
					sLine, eLine := nodeLineRange(ch)
					*out = append(*out, Symbol{
						Name:          name,
						QualifiedName: joinScope("::", scope, name),
						Kind:          "macro",
						Lang:          langName,
						StartLine:     sLine,
						EndLine:       eLine,
						Sig:           firstLineOfNode(ch, src),
						IsDef:         true,
						IsExported:    true,
					})
					pushMeta(ch)
				}
			}

		case "preproc_def":
			nameNode := ch.ChildByFieldName("name", lang)
			valNode := ch.ChildByFieldName("value", lang)
			if nameNode != nil && valNode != nil && strings.TrimSpace(valNode.Text(src)) != "" {
				name := strings.TrimSpace(nameNode.Text(src))
				if name != "" {
					sLine, eLine := nodeLineRange(ch)
					*out = append(*out, Symbol{
						Name:          name,
						QualifiedName: joinScope("::", scope, name),
						Kind:          "macro",
						Lang:          langName,
						StartLine:     sLine,
						EndLine:       eLine,
						Sig:           firstLineOfNode(ch, src),
						IsDef:         true,
						IsExported:    true,
					})
					pushMeta(ch)
				}
			}
		}
	}
}

func emitCCppDeclarationWithMeta(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	langName string,
	scope []string,
	inClass bool,
	out *[]Symbol,
	symMeta *[]struct {
		startByte uint32
		endByte   uint32
	},
) {
	pushMeta := func(node *gotreesitter.Node) {
		*symMeta = append(*symMeta, struct {
			startByte uint32
			endByte   uint32
		}{startByte: node.StartByte(), endByte: node.EndByte()})
	}
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "struct_specifier", "union_specifier", "class_specifier":
			emitCCppAggregateWithMeta(ch, lang, src, langName, scope, out, symMeta)
		case "enum_specifier":
			prev := len(*out)
			emitCCppEnum(ch, lang, src, langName, scope, out)
			for len(*symMeta) < len(*out) && len(*out) > prev {
				pushMeta(ch)
			}
		}
	}
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		if n.FieldNameForChild(i, lang) != "declarator" {
			continue
		}
		if !containsNodeType(ch, lang, "function_declarator") {
			continue
		}
		name, qualPrefix, ok := extractCFunctionName(ch, lang, src)
		if !ok || name == "" {
			continue
		}
		fullScope := scope
		if qualPrefix != "" {
			fullScope = append(append([]string(nil), scope...), qualPrefix)
		}
		kind := "func"
		if langName == "cpp" && (inClass || qualPrefix != "") {
			kind = "method"
		}
		sLine, eLine := nodeLineRange(n)
		*out = append(*out, Symbol{
			Name:          name,
			QualifiedName: joinScope("::", fullScope, name),
			Kind:          kind,
			Lang:          langName,
			StartLine:     sLine,
			EndLine:       eLine,
			Sig:           sliceBetween(src, n.StartByte(), n.EndByte()),
			IsDef:         false,
			IsExported:    !cHasStaticKeyword(n, lang, src),
		})
		pushMeta(n)
	}
}

func emitCCppAggregateWithMeta(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	langName string,
	scope []string,
	out *[]Symbol,
	symMeta *[]struct {
		startByte uint32
		endByte   uint32
	},
) {
	body := n.ChildByFieldName("body", lang)
	if body == nil {
		return
	}
	nameNode := n.ChildByFieldName("name", lang)
	var name string
	if nameNode != nil {
		name = strings.TrimSpace(nameNode.Text(src))
	}
	kind := "struct"
	if n.Type(lang) == "class_specifier" {
		kind = "class"
	}
	if name != "" {
		qual := joinScope("::", scope, name)
		sLine, eLine := nodeLineRange(n)
		*out = append(*out, Symbol{
			Name:          name,
			QualifiedName: qual,
			Kind:          kind,
			Lang:          langName,
			StartLine:     sLine,
			EndLine:       eLine,
			Sig:           sliceBetween(src, n.StartByte(), body.StartByte()),
			IsDef:         true,
			IsExported:    true,
		})
		*symMeta = append(*symMeta, struct {
			startByte uint32
			endByte   uint32
		}{startByte: n.StartByte(), endByte: n.EndByte()})
	}
	if langName == "cpp" {
		nextScope := scope
		if name != "" {
			nextScope = append(append([]string(nil), scope...), name)
		}
		walkCCppSymbols(body, lang, src, langName, nextScope, true, out, symMeta)
	}
}

func ccppBaseClassName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (name, qual string) {
	if n == nil {
		return "", ""
	}
	switch n.Type(lang) {
	case "access_specifier", "virtual":
		return "", ""
	case "type_identifier", "identifier":
		t := strings.TrimSpace(n.Text(src))
		return t, t
	case "qualified_identifier":
		raw := strings.TrimSpace(n.Text(src))
		if idx := strings.IndexByte(raw, '<'); idx >= 0 {
			raw = strings.TrimSpace(raw[:idx])
		}
		if sep := strings.LastIndex(raw, "::"); sep >= 0 && sep+2 < len(raw) {
			return raw[sep+2:], raw[sep+2:]
		}
		return raw, raw
	case "template_type":
		if nm := n.ChildByFieldName("name", lang); nm != nil {
			return ccppBaseClassName(nm, lang, src)
		}
	}
	return "", ""
}

func ccppCallTarget(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, caller ccppCallerSpan) (name, qual string) {
	fnNode := n.ChildByFieldName("function", lang)
	if fnNode == nil {
		return "", ""
	}
	switch fnNode.Type(lang) {
	case "field_expression":
		fieldNode := fnNode.ChildByFieldName("field", lang)
		if fieldNode == nil {
			return "", ""
		}
		nm := strings.TrimSpace(fieldNode.Text(src))
		argNode := fnNode.ChildByFieldName("argument", lang)
		if argNode == nil {
			argNode = fnNode.ChildByFieldName("object", lang)
		}
		if argNode != nil {
			at := strings.TrimSpace(argNode.Text(src))
			if at == "this" && caller.classQual != "" {
				return nm, caller.classQual + "::" + nm
			}
			if at != "" && len(at) <= 64 && !strings.ContainsAny(at, " \t\n().->") {
				return nm, at + "." + nm
			}
		}
		return nm, nm

	case "qualified_identifier":
		raw := stripCppTemplateArgs(strings.TrimSpace(fnNode.Text(src)))
		if sep := strings.LastIndex(raw, "::"); sep >= 0 && sep+2 < len(raw) {
			return raw[sep+2:], raw
		}
		return raw, raw

	case "template_function":
		if nm := fnNode.ChildByFieldName("name", lang); nm != nil {
			tName := strings.TrimSpace(nm.Text(src))
			if sep := strings.LastIndex(tName, "::"); sep >= 0 && sep+2 < len(tName) {
				return tName[sep+2:], tName
			}
			return tName, tName
		}

	default:
		return tsExtractCalleeExpr(fnNode, lang, src)
	}
	return "", ""
}

// stripCppTemplateArgs removes balanced `<...>` template argument spans while
// preserving qualified `::` segments (e.g. `std::vector<int>::push_back` ->
// `std::vector::push_back`).
func stripCppTemplateArgs(s string) string {
	if !strings.ContainsRune(s, '<') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteByte(s[i])
			}
		}
	}
	return strings.TrimSpace(b.String())
}
