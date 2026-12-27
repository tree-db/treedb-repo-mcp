package symbols

import (
	"path/filepath"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

type javaImportAlias struct {
	origName  string // bare class or static member name
	qualified string // full package.Class or package.Class.member path
	isStatic  bool
}

type javaClassInfo struct {
	name        string
	qual        string
	startByte   uint32
	primaryBase string // resolved superclass name for super.method() / super()
}

type javaCallerSpan struct {
	name      string
	qual      string
	kind      string
	startLine int
	endLine   int
	startByte uint32
	endByte   uint32
	classQual string
	classBase string
}

func extractJavaWithEdges(filePath string, src []byte) ([]Symbol, []Edge, error) {
	gp := tsPools["java"]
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
	var classes []javaClassInfo
	definedNames := make(map[string]string, 32)
	var symMeta []struct {
		startByte uint32
		endByte   uint32
	}

	walkJavaSymbols(root, lang, src, "", false, &syms, &symMeta, &classes, definedNames)

	var edges []Edge
	fileBase := filepath.Base(filePath)
	moduleAliases := make(map[string]javaImportAlias, 32)
	collectJavaImports(root, lang, src, filePath, fileBase, moduleAliases, &edges)

	// Resolve primaryBase for each class via imports (keeping receiver-compatible bare name).
	for i := range classes {
		if classes[i].primaryBase != "" {
			if al, ok := moduleAliases[classes[i].primaryBase]; ok && !al.isStatic && al.origName != "" {
				classes[i].primaryBase = al.origName
			}
		}
	}
	classBaseByStartByte := make(map[uint32]string, len(classes))
	classBaseByQual := make(map[string]string, len(classes))
	for _, ci := range classes {
		if ci.primaryBase != "" {
			classBaseByStartByte[ci.startByte] = ci.primaryBase
			classBaseByQual[ci.qual] = ci.primaryBase
		}
	}

	callers := make([]javaCallerSpan, 0, len(syms))
	callerIdxByStartByte := make(map[uint32]int, len(syms))
	for i, s := range syms {
		if !s.IsDef {
			continue
		}
		meta := symMeta[i]
		switch s.Kind {
		case "class", "interface", "enum", "method":
			cQual := ""
			if s.Kind == "method" {
				if dot := strings.LastIndexByte(s.QualifiedName, '.'); dot > 0 {
					cQual = s.QualifiedName[:dot]
				}
			} else {
				cQual = s.QualifiedName
			}
			cBase := classBaseByStartByte[meta.startByte]
			if cBase == "" {
				cBase = classBaseByQual[cQual]
			}
			idx := len(callers)
			callers = append(callers, javaCallerSpan{
				name:      s.Name,
				qual:      s.QualifiedName,
				kind:      s.Kind,
				startLine: s.StartLine,
				endLine:   s.EndLine,
				startByte: meta.startByte,
				endByte:   meta.endByte,
				classQual: cQual,
				classBase: cBase,
			})
			callerIdxByStartByte[meta.startByte] = idx
		}
	}

	enclosingCaller := func(line int, nodeStartByte uint32, override *javaCallerSpan) javaCallerSpan {
		if override != nil {
			return *override
		}
		bestIdx := -1
		bestSpan := uint32(1<<32 - 1)
		isType := func(k string) bool { return k == "class" || k == "interface" || k == "enum" }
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
		return javaCallerSpan{
			name:      fileBase,
			qual:      filePath,
			kind:      "file",
			startLine: 1,
			endLine:   line,
		}
	}

	emitCallEdge := func(calleeName, calleeQual string, line int, nodeStartByte uint32, snippet string, override *javaCallerSpan, aliases map[string]javaImportAlias) {
		if len(edges) >= maxEdgesPerFile || calleeName == "" || calleeName == "_" {
			return
		}
		isShadowed := false
		if _, ok := definedNames[calleeName]; ok {
			isShadowed = true
		} else if _, ok := aliases[calleeName]; ok {
			isShadowed = true
		}
		if !isShadowed && javaNoiseCall(calleeName, calleeQual) {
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
			Lang:                "java",
			Line:                line,
			Snippet:             snippet,
		})
	}

	resolveJavaCallee := func(rawName, rawQual string, caller javaCallerSpan, aliases map[string]javaImportAlias) (string, string) {
		if rawName == "" {
			return "", ""
		}
		if rawQual == rawName {
			if al, ok := aliases[rawName]; ok {
				if al.isStatic && al.qualified != "" {
					// Keep static imports receiver-compatible (`ClassName.member`) when possible.
					if compact := javaCompactStaticQual(al.qualified); compact != "" {
						return al.origName, compact
					}
					return al.origName, al.qualified
				}
				if al.origName != "" {
					return al.origName, al.origName
				}
			}
			if caller.classQual != "" {
				return rawName, rawQual
			}
			return rawName, rawQual
		}
		dot := strings.IndexByte(rawQual, '.')
		if dot <= 0 {
			return rawName, rawQual
		}
		head := rawQual[:dot]
		rest := rawQual[dot+1:]
		switch head {
		case "this":
			// Only rewrite direct `this.method()`, never delegated `this.repo.save()`.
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
		if al, ok := aliases[head]; ok && !al.isStatic && al.origName != "" {
			return rawName, al.origName + "." + rest
		}
		return rawName, rawQual
	}

	var walkCalls func(n *gotreesitter.Node, override *javaCallerSpan, aliases map[string]javaImportAlias)
	walkCalls = func(n *gotreesitter.Node, override *javaCallerSpan, aliases map[string]javaImportAlias) {
		if n == nil || len(edges) >= maxEdgesPerFile {
			return
		}
		typ := n.Type(lang)
		switch typ {
		case "import_declaration", "package_declaration":
			return

		case "method_invocation":
			nameNode := n.ChildByFieldName("name", lang)
			if nameNode != nil {
				nm := strings.TrimSpace(nameNode.Text(src))
				qual := nm
				if obj := n.ChildByFieldName("object", lang); obj != nil {
					ot := strings.TrimSpace(obj.Text(src))
					if ot != "" && len(ot) <= 64 && !strings.ContainsAny(ot, " \t\n()") {
						qual = ot + "." + nm
					}
				}
				line, _ := nodeLineRange(n)
				caller := enclosingCaller(line, n.StartByte(), override)
				cName, cQual := resolveJavaCallee(nm, qual, caller, aliases)
				emitCallEdge(cName, cQual, line, n.StartByte(), firstLineOfNode(n, src), override, aliases)
			}

		case "explicit_constructor_invocation":
			// `super(...)` inside a constructor.
			if strings.HasPrefix(strings.TrimSpace(n.Text(src)), "super") {
				line, _ := nodeLineRange(n)
				caller := enclosingCaller(line, n.StartByte(), override)
				if caller.classBase != "" {
					emitCallEdge(caller.classBase, caller.classBase, line, n.StartByte(), firstLineOfNode(n, src), override, aliases)
				}
			}

		case "object_creation_expression":
			if typeNode := n.ChildByFieldName("type", lang); typeNode != nil {
				tName := javaBaseTypeName(typeNode, lang, src)
				if tName != "" && !javaBuiltinTypeNoise(tName) {
					line, _ := nodeLineRange(n)
					caller := enclosingCaller(line, n.StartByte(), override)
					cName, cQual := resolveJavaCallee(tName, tName, caller, aliases)
					emitCallEdge(cName, cQual, line, n.StartByte(), firstLineOfNode(n, src), override, aliases)
				}
			}

		case "method_reference":
			// `Foo::bar`, `pkg.Helper::format`, `Foo<T>::bar`, `this::handle`, `super::run`, `Foo::new`
			parts := make([]*gotreesitter.Node, 0, 3)
			for i := 0; i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch != nil && ch.IsNamed() {
					parts = append(parts, ch)
				}
			}
			line, _ := nodeLineRange(n)
			caller := enclosingCaller(line, n.StartByte(), override)
			rawRef := strings.TrimSpace(n.Text(src))
			if len(parts) >= 1 && strings.HasSuffix(rawRef, "::new") {
				tName := javaBaseTypeName(parts[0], lang, src)
				if tName != "" && !javaBuiltinTypeNoise(tName) {
					cName, cQual := resolveJavaCallee(tName, tName, caller, aliases)
					emitCallEdge(cName, cQual, line, n.StartByte(), firstLineOfNode(n, src), override, aliases)
				}
			} else if len(parts) >= 2 {
				meth := strings.TrimSpace(parts[len(parts)-1].Text(src))
				recvRaw := strings.TrimSpace(parts[0].Text(src))
				recv := recvRaw
				if recv != "this" && recv != "super" {
					if bt := javaBaseTypeName(parts[0], lang, src); bt != "" {
						recv = bt
					}
				}
				if meth != "" && meth != "new" && !strings.ContainsAny(recv, " \t\n()<>") {
					cName, cQual := resolveJavaCallee(meth, recv+"."+meth, caller, aliases)
					emitCallEdge(cName, cQual, line, n.StartByte(), firstLineOfNode(n, src), override, aliases)
				}
			}

		case "marker_annotation", "annotation":
			if nameNode := n.ChildByFieldName("name", lang); nameNode != nil {
				aName := javaLastDotSeg(strings.TrimSpace(nameNode.Text(src)))
				if aName != "" && !javaBuiltinAnnotationNoise(aName) {
					line, _ := nodeLineRange(n)
					emitCallEdge(aName, aName, line, n.StartByte(), firstLineOfNode(n, src), override, aliases)
				}
			}

		case "superclass":
			for i := 0; i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch == nil || !ch.IsNamed() {
					continue
				}
				if bName := javaBaseTypeName(ch, lang, src); bName != "" && !javaBuiltinTypeNoise(bName) {
					line, _ := nodeLineRange(n)
					emitCallEdge(bName, bName, line, n.StartByte(), firstLineOfNode(n, src), override, aliases)
				}
			}

		case "super_interfaces":
			for i := 0; i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch == nil || !ch.IsNamed() || ch.Type(lang) != "type_list" {
					continue
				}
				for j := 0; j < ch.ChildCount(); j++ {
					ti := ch.Child(j)
					if ti != nil && ti.IsNamed() {
						if iName := javaBaseTypeName(ti, lang, src); iName != "" && !javaBuiltinTypeNoise(iName) {
							line, _ := nodeLineRange(n)
							emitCallEdge(iName, iName, line, n.StartByte(), firstLineOfNode(n, src), override, aliases)
						}
					}
				}
			}
		}

		// Attribute class/method modifiers (annotations), superclass, and super_interfaces
		// strictly to the owning class/method caller span (keyed by StartByte so
		// overloaded methods and same-line nested types never collide).
		var declOverride *javaCallerSpan
		if idx, ok := callerIdxByStartByte[n.StartByte()]; ok {
			declOverride = &callers[idx]
		}

		// Lexical shadowing: mask static/type import aliases overridden by method/
		// constructor/lambda parameters, block/constructor-body locals, for/enhanced-for
		// variables, catch parameters, or try-with-resources variables.
		childAliases := aliases
		switch typ {
		case "block", "constructor_body", "class_body":
			childAliases = javaMaskBlockLocalAliases(n, lang, src, aliases)
		case "for_statement", "enhanced_for_statement", "catch_clause", "try_with_resources_statement":
			childAliases = javaMaskHeaderVarAliases(n, lang, src, aliases)
		}
		var fnBodyAliases map[string]javaImportAlias
		if typ == "method_declaration" || typ == "constructor_declaration" || typ == "lambda_expression" {
			fnBodyAliases = javaMaskParamAliases(n, lang, src, aliases)
		}
		bodyNode := n.ChildByFieldName("body", lang)

		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			ct := ch.Type(lang)
			childOv := override
			if declOverride != nil && (ct == "modifiers" || ct == "superclass" || ct == "super_interfaces") {
				childOv = declOverride
			}
			effAliases := childAliases
			if fnBodyAliases != nil && bodyNode != nil && ch == bodyNode {
				effAliases = fnBodyAliases
			}
			walkCalls(ch, childOv, effAliases)
		}
	}

	walkCalls(root, nil, moduleAliases)
	return syms, edges, nil
}

func walkJavaSymbols(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	scope string,
	inInterface bool,
	out *[]Symbol,
	symMeta *[]struct {
		startByte uint32
		endByte   uint32
	},
	classes *[]javaClassInfo,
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
		typ := ch.Type(lang)
		switch typ {
		case "class_declaration", "interface_declaration", "enum_declaration", "record_declaration":
			nameNode := ch.ChildByFieldName("name", lang)
			if nameNode == nil {
				continue
			}
			name := strings.TrimSpace(nameNode.Text(src))
			if name == "" {
				continue
			}
			kind := "class"
			switch typ {
			case "interface_declaration":
				kind = "interface"
			case "enum_declaration":
				kind = "enum"
			}
			qual := name
			if scope != "" {
				qual = scope + "." + name
			}
			body := ch.ChildByFieldName("body", lang)
			sigEnd := ch.EndByte()
			if body != nil {
				sigEnd = body.StartByte()
			}
			sLine, eLine := nodeLineRange(ch)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          "java",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, ch.StartByte(), sigEnd),
				IsDef:         true,
				IsExported:    javaHasPublicModifier(ch, lang, src),
			})
			*symMeta = append(*symMeta, struct {
				startByte uint32
				endByte   uint32
			}{startByte: ch.StartByte(), endByte: ch.EndByte()})
			if scope == "" {
				definedNames[name] = qual
			}
			*classes = append(*classes, javaClassInfo{
				name:        name,
				qual:        qual,
				startByte:   ch.StartByte(),
				primaryBase: extractJavaPrimaryBase(ch, lang, src),
			})
			if body != nil {
				walkJavaSymbols(body, lang, src, qual, typ == "interface_declaration", out, symMeta, classes, definedNames)
			}

		case "method_declaration", "constructor_declaration":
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
			sigEnd := ch.EndByte()
			if body != nil {
				sigEnd = body.StartByte()
			}
			sLine, eLine := nodeLineRange(ch)
			isPub := javaHasPublicModifier(ch, lang, src)
			if inInterface && !javaHasPrivateOrProtectedModifier(ch, lang, src) {
				isPub = true
			}
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          "method",
				Lang:          "java",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, ch.StartByte(), sigEnd),
				IsDef:         body != nil,
				IsExported:    isPub,
			})
			*symMeta = append(*symMeta, struct {
				startByte uint32
				endByte   uint32
			}{startByte: ch.StartByte(), endByte: ch.EndByte()})
		}
	}
}

func javaHasPublicModifier(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || ch.Type(lang) != "modifiers" {
			continue
		}
		for j := 0; j < ch.ChildCount(); j++ {
			tok := ch.Child(j)
			if tok != nil && !tok.IsNamed() && strings.TrimSpace(tok.Text(src)) == "public" {
				return true
			}
		}
	}
	return false
}

func javaHasPrivateOrProtectedModifier(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || ch.Type(lang) != "modifiers" {
			continue
		}
		for j := 0; j < ch.ChildCount(); j++ {
			tok := ch.Child(j)
			if tok != nil && !tok.IsNamed() {
				txt := strings.TrimSpace(tok.Text(src))
				if txt == "private" || txt == "protected" {
					return true
				}
			}
		}
	}
	return false
}

func collectJavaImports(
	root *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	filePath, fileBase string,
	aliases map[string]javaImportAlias,
	edges *[]Edge,
) {
	for i := 0; i < root.ChildCount(); i++ {
		ch := root.Child(i)
		if ch == nil || !ch.IsNamed() || ch.Type(lang) != "import_declaration" {
			continue
		}
		raw := stripInlineComment(strings.TrimSpace(firstLineOfNode(ch, src)))
		raw = strings.TrimPrefix(raw, "import ")
		isStatic := false
		if strings.HasPrefix(raw, "static ") {
			isStatic = true
			raw = strings.TrimSpace(strings.TrimPrefix(raw, "static "))
		}
		raw = strings.TrimSpace(strings.TrimRight(raw, ";"))
		if raw == "" {
			continue
		}
		isWildcard := strings.HasSuffix(raw, ".*")
		target := strings.TrimSuffix(raw, ".*")
		short := javaLastDotSeg(target)
		line, _ := nodeLineRange(ch)
		if len(*edges) < maxEdgesPerFile {
			*edges = append(*edges, Edge{
				CallerName:          fileBase,
				CallerQualifiedName: filePath,
				CallerKind:          "file",
				CallerStartLine:     1,
				CallerEndLine:       line,
				CalleeName:          short,
				CalleeQualifiedName: target,
				Kind:                "imports",
				Lang:                "java",
				Line:                line,
				Snippet:             firstLineOfNode(ch, src),
			})
		}
		if !isWildcard && short != "" {
			aliases[short] = javaImportAlias{
				origName:  short,
				qualified: target,
				isStatic:  isStatic,
			}
		}
	}
}

func extractJavaPrimaryBase(classNode *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	for i := 0; i < classNode.ChildCount(); i++ {
		ch := classNode.Child(i)
		if ch == nil || !ch.IsNamed() || ch.Type(lang) != "superclass" {
			continue
		}
		for j := 0; j < ch.ChildCount(); j++ {
			ti := ch.Child(j)
			if ti != nil && ti.IsNamed() {
				if nm := javaBaseTypeName(ti, lang, src); nm != "" {
					return nm
				}
			}
		}
	}
	return ""
}

func javaBaseTypeName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if n == nil {
		return ""
	}
	switch n.Type(lang) {
	case "type_identifier", "identifier":
		return strings.TrimSpace(n.Text(src))
	case "generic_type":
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch != nil && ch.IsNamed() {
				return javaBaseTypeName(ch, lang, src)
			}
		}
	case "scoped_type_identifier":
		return javaLastDotSeg(strings.TrimSpace(n.Text(src)))
	}
	raw := strings.TrimSpace(n.Text(src))
	if idx := strings.IndexByte(raw, '<'); idx >= 0 {
		raw = raw[:idx]
	}
	return javaLastDotSeg(strings.TrimSpace(raw))
}

func javaLastDotSeg(s string) string {
	if dot := strings.LastIndexByte(s, '.'); dot >= 0 && dot+1 < len(s) {
		return s[dot+1:]
	}
	return s
}

func stripInlineComment(line string) string {
	if idx := strings.Index(line, "//"); idx >= 0 {
		line = line[:idx]
	}
	if idx := strings.Index(line, "/*"); idx >= 0 {
		line = line[:idx]
	}
	return strings.TrimSpace(line)
}

func javaCompactStaticQual(full string) string {
	parts := strings.Split(full, ".")
	if len(parts) < 2 {
		return ""
	}
	// Preserve nested enclosing uppercase class segments (e.g. Outer.Inner.verifyToken).
	start := len(parts) - 2
	if len(parts[start]) == 0 || parts[start][0] < 'A' || parts[start][0] > 'Z' || parts[len(parts)-1] == "" {
		return ""
	}
	for start > 0 && len(parts[start-1]) > 0 && parts[start-1][0] >= 'A' && parts[start-1][0] <= 'Z' {
		start--
	}
	return strings.Join(parts[start:], ".")
}

func javaMaskParamAliases(fnNode *gotreesitter.Node, lang *gotreesitter.Language, src []byte, parent map[string]javaImportAlias) map[string]javaImportAlias {
	if len(parent) == 0 {
		return nil
	}
	params := fnNode.ChildByFieldName("parameters", lang)
	if params == nil {
		return nil
	}
	var shadowed []string
	if params.Type(lang) == "identifier" {
		if nm := strings.TrimSpace(params.Text(src)); nm != "" {
			if _, ok := parent[nm]; ok {
				shadowed = append(shadowed, nm)
			}
		}
	} else {
		for i := 0; i < params.ChildCount(); i++ {
			p := params.Child(i)
			if p == nil || !p.IsNamed() {
				continue
			}
			pt := p.Type(lang)
			if pt == "identifier" {
				if nm := strings.TrimSpace(p.Text(src)); nm != "" {
					if _, ok := parent[nm]; ok {
						shadowed = append(shadowed, nm)
					}
				}
				continue
			}
			if pt == "spread_parameter" {
				for j := 0; j < p.ChildCount(); j++ {
					vd := p.Child(j)
					if vd != nil && vd.IsNamed() && vd.Type(lang) == "variable_declarator" {
						if nmNode := vd.ChildByFieldName("name", lang); nmNode != nil {
							if nm := strings.TrimSpace(nmNode.Text(src)); nm != "" {
								if _, ok := parent[nm]; ok {
									shadowed = append(shadowed, nm)
								}
							}
						}
					}
				}
				continue
			}
			if nmNode := p.ChildByFieldName("name", lang); nmNode != nil {
				if nm := strings.TrimSpace(nmNode.Text(src)); nm != "" {
					if _, ok := parent[nm]; ok {
						shadowed = append(shadowed, nm)
					}
				}
			}
		}
	}
	if len(shadowed) == 0 {
		return nil
	}
	child := make(map[string]javaImportAlias, len(parent))
	for k, v := range parent {
		child[k] = v
	}
	for _, nm := range shadowed {
		delete(child, nm)
	}
	return child
}

func javaMaskHeaderVarAliases(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, parent map[string]javaImportAlias) map[string]javaImportAlias {
	if len(parent) == 0 {
		return parent
	}
	var local map[string]javaImportAlias
	mask := func(nm string) {
		nm = strings.TrimSpace(nm)
		if nm == "" {
			return
		}
		if _, ok := parent[nm]; ok {
			if local == nil {
				local = make(map[string]javaImportAlias, len(parent))
				for k, v := range parent {
					local[k] = v
				}
			}
			delete(local, nm)
		}
	}
	var scan func(node *gotreesitter.Node)
	scan = func(node *gotreesitter.Node) {
		if node == nil {
			return
		}
		switch node.Type(lang) {
		case "variable_declarator", "resource", "catch_formal_parameter":
			if nmNode := node.ChildByFieldName("name", lang); nmNode != nil {
				mask(nmNode.Text(src))
			}
		case "enhanced_for_statement":
			if nmNode := node.ChildByFieldName("name", lang); nmNode != nil {
				mask(nmNode.Text(src))
			}
		case "for_statement":
			if initNode := node.ChildByFieldName("init", lang); initNode != nil {
				scan(initNode)
			}
		case "local_variable_declaration", "resource_specification":
			for i := 0; i < node.ChildCount(); i++ {
				ch := node.Child(i)
				if ch != nil && ch.IsNamed() {
					scan(ch)
				}
			}
		case "catch_clause":
			for i := 0; i < node.ChildCount(); i++ {
				ch := node.Child(i)
				if ch != nil && ch.IsNamed() && ch.Type(lang) == "catch_formal_parameter" {
					scan(ch)
				}
			}
		case "try_with_resources_statement":
			if res := node.ChildByFieldName("resources", lang); res != nil {
				scan(res)
			}
		}
	}
	scan(n)
	if local != nil {
		return local
	}
	return parent
}

func javaMaskBlockLocalAliases(block *gotreesitter.Node, lang *gotreesitter.Language, src []byte, parent map[string]javaImportAlias) map[string]javaImportAlias {
	if len(parent) == 0 {
		return parent
	}
	var local map[string]javaImportAlias
	for i := 0; i < block.ChildCount(); i++ {
		ch := block.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		ct := ch.Type(lang)
		if ct != "local_variable_declaration" && ct != "field_declaration" {
			continue
		}
		for j := 0; j < ch.ChildCount(); j++ {
			decl := ch.Child(j)
			if decl == nil || !decl.IsNamed() || decl.Type(lang) != "variable_declarator" {
				continue
			}
			if nmNode := decl.ChildByFieldName("name", lang); nmNode != nil {
				nm := strings.TrimSpace(nmNode.Text(src))
				if _, ok := parent[nm]; ok {
					if local == nil {
						local = make(map[string]javaImportAlias, len(parent))
						for k, v := range parent {
							local[k] = v
						}
					}
					delete(local, nm)
				}
			}
		}
	}
	if local != nil {
		return local
	}
	return parent
}

var javaBuiltinTypes = map[string]struct{}{
	"Object": {}, "String": {}, "StringBuilder": {}, "StringBuffer": {},
	"Integer": {}, "Long": {}, "Double": {}, "Float": {}, "Boolean": {},
	"Byte": {}, "Short": {}, "Character": {}, "Void": {}, "Number": {},
	"List": {}, "ArrayList": {}, "LinkedList": {}, "Map": {}, "HashMap": {},
	"LinkedHashMap": {}, "TreeMap": {}, "ConcurrentHashMap": {},
	"Set": {}, "HashSet": {}, "TreeSet": {}, "Collection": {},
	"Optional": {}, "Stream": {}, "Throwable": {}, "Exception": {},
	"RuntimeException": {}, "IllegalArgumentException": {}, "IllegalStateException": {},
	"IOException": {}, "NullPointerException": {}, "UnsupportedOperationException": {},
}

func javaBuiltinTypeNoise(name string) bool {
	_, skip := javaBuiltinTypes[name]
	return skip
}

var javaBuiltinAnnotations = map[string]struct{}{
	"Override": {}, "Deprecated": {}, "SuppressWarnings": {},
	"FunctionalInterface": {}, "SafeVarargs": {}, "Retention": {},
	"Target": {}, "Documented": {}, "Inherited": {},
}

func javaBuiltinAnnotationNoise(name string) bool {
	_, skip := javaBuiltinAnnotations[name]
	return skip
}

func javaNoiseCall(name, qual string) bool {
	if qual != name {
		return false
	}
	return javaBuiltinTypeNoise(name)
}
