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
	startLine   int
	endLine     int
	primaryBase string // resolved superclass name for super.method() / super()
}

type javaCallerSpan struct {
	name      string
	qual      string
	kind      string
	startLine int
	endLine   int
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
	classCallerByDeclStart := make(map[int]string, 16)
	methodCallerByDeclStart := make(map[int]string, 32)

	walkJavaSymbols(root, lang, src, "", false, &syms, &classes, definedNames, classCallerByDeclStart, methodCallerByDeclStart)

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
	classBaseByQual := make(map[string]string, len(classes))
	for _, ci := range classes {
		if ci.primaryBase != "" {
			classBaseByQual[ci.qual] = ci.primaryBase
		}
	}

	callers := make([]javaCallerSpan, 0, len(syms))
	classCallerIdxByQual := make(map[string]int, len(classes))
	methodCallerIdxByQual := make(map[string]int, len(syms))
	for _, s := range syms {
		if !s.IsDef {
			continue
		}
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
			idx := len(callers)
			callers = append(callers, javaCallerSpan{
				name:      s.Name,
				qual:      s.QualifiedName,
				kind:      s.Kind,
				startLine: s.StartLine,
				endLine:   s.EndLine,
				classQual: cQual,
				classBase: classBaseByQual[cQual],
			})
			if s.Kind == "method" {
				if _, exists := methodCallerIdxByQual[s.QualifiedName]; !exists {
					methodCallerIdxByQual[s.QualifiedName] = idx
				}
			} else {
				if _, exists := classCallerIdxByQual[s.QualifiedName]; !exists {
					classCallerIdxByQual[s.QualifiedName] = idx
				}
			}
		}
	}

	classCallerByLine := make(map[int]int, len(classCallerByDeclStart))
	for line, qual := range classCallerByDeclStart {
		if idx, ok := classCallerIdxByQual[qual]; ok {
			classCallerByLine[line] = idx
		}
	}
	methodCallerByLine := make(map[int]int, len(methodCallerByDeclStart))
	for line, qual := range methodCallerByDeclStart {
		if idx, ok := methodCallerIdxByQual[qual]; ok {
			methodCallerByLine[line] = idx
		}
	}

	enclosingCaller := func(line int, override *javaCallerSpan) javaCallerSpan {
		if override != nil {
			return *override
		}
		bestIdx := -1
		bestSpan := int(1<<31 - 1)
		isType := func(k string) bool { return k == "class" || k == "interface" || k == "enum" }
		for i, c := range callers {
			if line < c.startLine || line > c.endLine {
				continue
			}
			span := c.endLine - c.startLine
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

	emitCallEdge := func(calleeName, calleeQual string, line int, snippet string, override *javaCallerSpan, aliases map[string]javaImportAlias) {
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
				caller := enclosingCaller(line, override)
				cName, cQual := resolveJavaCallee(nm, qual, caller, aliases)
				emitCallEdge(cName, cQual, line, firstLineOfNode(n, src), override, aliases)
			}

		case "explicit_constructor_invocation":
			// `super(...)` inside a constructor.
			if strings.HasPrefix(strings.TrimSpace(n.Text(src)), "super") {
				line, _ := nodeLineRange(n)
				caller := enclosingCaller(line, override)
				if caller.classBase != "" {
					emitCallEdge(caller.classBase, caller.classBase, line, firstLineOfNode(n, src), override, aliases)
				}
			}

		case "object_creation_expression":
			if typeNode := n.ChildByFieldName("type", lang); typeNode != nil {
				tName := javaBaseTypeName(typeNode, lang, src)
				if tName != "" && !javaBuiltinTypeNoise(tName) {
					line, _ := nodeLineRange(n)
					caller := enclosingCaller(line, override)
					cName, cQual := resolveJavaCallee(tName, tName, caller, aliases)
					emitCallEdge(cName, cQual, line, firstLineOfNode(n, src), override, aliases)
				}
			}

		case "method_reference":
			// `Foo::bar`, `this::handle`, `super::run`
			parts := make([]*gotreesitter.Node, 0, 3)
			for i := 0; i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch != nil && ch.IsNamed() {
					parts = append(parts, ch)
				}
			}
			if len(parts) >= 2 {
				recv := strings.TrimSpace(parts[0].Text(src))
				meth := strings.TrimSpace(parts[len(parts)-1].Text(src))
				if meth != "" && meth != "new" && !strings.ContainsAny(recv, " \t\n()") {
					line, _ := nodeLineRange(n)
					caller := enclosingCaller(line, override)
					cName, cQual := resolveJavaCallee(meth, recv+"."+meth, caller, aliases)
					emitCallEdge(cName, cQual, line, firstLineOfNode(n, src), override, aliases)
				} else if meth == "new" {
					tName := javaBaseTypeName(parts[0], lang, src)
					if tName != "" && !javaBuiltinTypeNoise(tName) {
						line, _ := nodeLineRange(n)
						emitCallEdge(tName, tName, line, firstLineOfNode(n, src), override, aliases)
					}
				}
			}

		case "marker_annotation", "annotation":
			if nameNode := n.ChildByFieldName("name", lang); nameNode != nil {
				aName := javaLastDotSeg(strings.TrimSpace(nameNode.Text(src)))
				if aName != "" && !javaBuiltinAnnotationNoise(aName) {
					line, _ := nodeLineRange(n)
					emitCallEdge(aName, aName, line, firstLineOfNode(n, src), override, aliases)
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
					emitCallEdge(bName, bName, line, firstLineOfNode(n, src), override, aliases)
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
							emitCallEdge(iName, iName, line, firstLineOfNode(n, src), override, aliases)
						}
					}
				}
			}
		}

		// Attribute class/method modifiers (annotations), superclass, and super_interfaces
		// strictly to the owning class/method caller span.
		var declOverride *javaCallerSpan
		if typ == "class_declaration" || typ == "interface_declaration" || typ == "enum_declaration" || typ == "record_declaration" {
			dLine, _ := nodeLineRange(n)
			if idx, ok := classCallerByLine[dLine]; ok {
				declOverride = &callers[idx]
			}
		} else if typ == "method_declaration" || typ == "constructor_declaration" {
			dLine, _ := nodeLineRange(n)
			if idx, ok := methodCallerByLine[dLine]; ok {
				declOverride = &callers[idx]
			}
		}

		// Lexical shadowing: mask static/type import aliases overridden by method
		// parameters or block-local variable declarations.
		childAliases := aliases
		if typ == "block" {
			childAliases = javaMaskBlockLocalAliases(n, lang, src, aliases)
		}
		var fnBodyAliases map[string]javaImportAlias
		if typ == "method_declaration" || typ == "constructor_declaration" {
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
	classes *[]javaClassInfo,
	definedNames map[string]string,
	classCallerByDeclStart map[int]string,
	methodCallerByDeclStart map[int]string,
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
			if scope == "" {
				definedNames[name] = qual
			}
			classCallerByDeclStart[sLine] = qual
			*classes = append(*classes, javaClassInfo{
				name:        name,
				qual:        qual,
				startLine:   sLine,
				endLine:     eLine,
				primaryBase: extractJavaPrimaryBase(ch, lang, src),
			})
			if body != nil {
				walkJavaSymbols(body, lang, src, qual, typ == "interface_declaration", out, classes, definedNames, classCallerByDeclStart, methodCallerByDeclStart)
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
			if body != nil {
				methodCallerByDeclStart[sLine] = qual
			}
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
		raw := strings.TrimSpace(firstLineOfNode(ch, src))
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

func javaCompactStaticQual(full string) string {
	parts := strings.Split(full, ".")
	if len(parts) < 2 {
		return ""
	}
	cls := parts[len(parts)-2]
	mem := parts[len(parts)-1]
	if len(cls) == 0 || cls[0] < 'A' || cls[0] > 'Z' || mem == "" {
		return ""
	}
	return cls + "." + mem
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
	for i := 0; i < params.ChildCount(); i++ {
		p := params.Child(i)
		if p == nil || !p.IsNamed() {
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

func javaMaskBlockLocalAliases(block *gotreesitter.Node, lang *gotreesitter.Language, src []byte, parent map[string]javaImportAlias) map[string]javaImportAlias {
	if len(parent) == 0 {
		return parent
	}
	var local map[string]javaImportAlias
	for i := 0; i < block.ChildCount(); i++ {
		ch := block.Child(i)
		if ch == nil || !ch.IsNamed() || ch.Type(lang) != "local_variable_declaration" {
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
