package symbols

import (
	"path/filepath"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

const maxPolyglotWalkDepth = 256

// extractPolyglotWithEdges extracts AST symbols, import edges, and call-graph
// edges for C#, Kotlin, Swift, Ruby, PHP, and Scala using their bundled
// gotreesitter grammars while honoring idle pool eviction via beginTreeSitterUse().
func extractPolyglotWithEdges(langName, filePath string, src []byte) ([]Symbol, []Edge, error) {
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
	type pCaller struct {
		name      string
		qual      string
		kind      string
		startLine int
		endLine   int
		startByte uint32
		endByte   uint32
	}
	var symSpans [][2]uint32
	sep := "."
	if langName == "ruby" {
		sep = "::"
	} else if langName == "php" {
		sep = "\\"
	}
	walkPolyglotSymbols(root, lang, src, langName, sep, "", false, false, 0, &syms, &symSpans)

	callers := make([]pCaller, 0, len(syms))
	for i, s := range syms {
		if !s.IsDef {
			continue
		}
		if s.Kind == "func" || s.Kind == "method" || s.Kind == "class" || s.Kind == "struct" || s.Kind == "interface" || s.Kind == "trait" || s.Kind == "enum" {
			var sb, eb uint32
			if i < len(symSpans) {
				sb, eb = symSpans[i][0], symSpans[i][1]
			}
			callers = append(callers, pCaller{
				name:      s.Name,
				qual:      s.QualifiedName,
				kind:      s.Kind,
				startLine: s.StartLine,
				endLine:   s.EndLine,
				startByte: sb,
				endByte:   eb,
			})
		}
	}

	fileBase := filepath.Base(filePath)
	isTypeKind := func(k string) bool {
		return k == "class" || k == "struct" || k == "interface" || k == "trait" || k == "enum"
	}
	enclosing := func(bytePos uint32, line int) pCaller {
		best := -1
		bestSpan := uint64(^uint32(0)) + 1
		for i, c := range callers {
			if bytePos < c.startByte || bytePos > c.endByte {
				continue
			}
			span := uint64(c.endByte - c.startByte)
			if best < 0 || span < bestSpan || (span == bestSpan && isTypeKind(callers[best].kind) && !isTypeKind(c.kind)) {
				best = i
				bestSpan = span
			}
		}
		if best >= 0 {
			return callers[best]
		}
		return pCaller{name: fileBase, qual: filePath, kind: "file", startLine: 1, endLine: line}
	}
	enclosingTypeQual := func(bytePos uint32) string {
		best := -1
		bestSpan := uint64(^uint32(0)) + 1
		for i, c := range callers {
			if !isTypeKind(c.kind) || bytePos < c.startByte || bytePos > c.endByte {
				continue
			}
			span := uint64(c.endByte - c.startByte)
			if best < 0 || span < bestSpan {
				best = i
				bestSpan = span
			}
		}
		if best >= 0 {
			return callers[best].qual
		}
		return ""
	}

	var edges []Edge
	emitEdge := func(kind, calleeName, calleeQual string, bytePos uint32, line int, snippet string, fileScope bool) {
		if len(edges) >= maxEdgesPerFile || calleeName == "" || calleeName == "_" {
			return
		}
		if fileScope {
			edges = append(edges, Edge{
				CallerName:          fileBase,
				CallerQualifiedName: filePath,
				CallerKind:          "file",
				CallerStartLine:     1,
				CallerEndLine:       line,
				CalleeName:          calleeName,
				CalleeQualifiedName: calleeQual,
				Kind:                kind,
				Lang:                langName,
				Line:                line,
				Snippet:             snippet,
			})
			return
		}
		c := enclosing(bytePos, line)
		edges = append(edges, Edge{
			CallerName:          c.name,
			CallerQualifiedName: c.qual,
			CallerKind:          c.kind,
			CallerStartLine:     c.startLine,
			CallerEndLine:       c.endLine,
			CalleeName:          calleeName,
			CalleeQualifiedName: calleeQual,
			Kind:                kind,
			Lang:                langName,
			Line:                line,
			Snippet:             snippet,
		})
	}

	var walkEdges func(n *gotreesitter.Node, depth int)
	walkEdges = func(n *gotreesitter.Node, depth int) {
		if n == nil || depth > maxPolyglotWalkDepth || len(edges) >= maxEdgesPerFile {
			return
		}
		typ := n.Type(lang)
		switch typ {
		case "using_directive", "import_header", "import_declaration", "namespace_use_declaration":
			raw := n.Text(src)
			if len(raw) > 1024 {
				raw = firstLineOfNode(n, src)
			}
			snip := firstLineOfNode(n, src)
			line, _ := nodeLineRange(n)
			for _, target := range polyglotCleanImports(langName, raw) {
				if target != "" {
					emitEdge("imports", polyglotShortName(target), target, n.StartByte(), line, snip, true)
				}
			}
			return

		case "call":
			// Ruby `require` / `require_relative` (receiverless or Kernel) vs normal method calls.
			if langName == "ruby" {
				meth := n.ChildByFieldName("method", lang)
				recv := n.ChildByFieldName("receiver", lang)
				recvText := ""
				if recv != nil {
					recvText = strings.TrimSpace(recv.Text(src))
				}
				if meth != nil {
					mn := strings.TrimSpace(meth.Text(src))
					line, _ := nodeLineRange(n)
					snip := firstLineOfNode(n, src)
					isBareRequire := (recvText == "" || recvText == "Kernel" || recvText == "::Kernel") &&
						(mn == "require" || mn == "require_relative")
					if isBareRequire {
						if args := n.ChildByFieldName("arguments", lang); args != nil {
							if spec := extractFirstStringArg(args, lang, src); spec != "" {
								emitEdge("imports", polyglotShortName(spec), spec, n.StartByte(), line, snip, true)
								return
							}
						}
					}
					qual := mn
					if recvText != "" && len(recvText) <= 64 && !strings.ContainsAny(recvText, " \t\n()") {
						if recvText == "self" {
							if tq := enclosingTypeQual(n.StartByte()); tq != "" {
								qual = tq + sep + mn
							} else {
								qual = "self." + mn
							}
						} else {
							qual = recvText + "." + mn
						}
					}
					emitEdge("calls", mn, qual, n.StartByte(), line, snip, false)
				}
			}

		case "invocation_expression", "call_expression", "function_call_expression",
			"member_call_expression", "nullsafe_member_call_expression",
			"scoped_call_expression", "object_creation_expression",
			"instance_expression":
			line, _ := nodeLineRange(n)
			name, qual := polyglotCallTarget(n, typ, lang, src, langName, sep, enclosingTypeQual(n.StartByte()))
			if name != "" {
				emitEdge("calls", name, qual, n.StartByte(), line, firstLineOfNode(n, src), false)
			}
		}

		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch != nil && ch.IsNamed() {
				walkEdges(ch, depth+1)
			}
		}
	}

	walkEdges(root, 0)
	return syms, edges, nil
}

func walkPolyglotSymbols(
	n *gotreesitter.Node,
	lang *gotreesitter.Language,
	src []byte,
	langName, sep, scope string,
	inType, inInterface bool,
	depth int,
	out *[]Symbol,
	spans *[][2]uint32,
) {
	if n == nil || depth > maxPolyglotWalkDepth {
		return
	}
	curScope := scope
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		typ := ch.Type(lang)
		switch typ {
		case "program", "compilation_unit", "source_file", "declaration_list", "class_body",
			"enum_class_body", "protocol_body", "template_body", "body_statement",
			"statement_block", "compound_statement", "indented_block":
			walkPolyglotSymbols(ch, lang, src, langName, sep, curScope, inType, inInterface, depth+1, out, spans)

		case "package_header":
			if pkg := polyglotPackageName(ch, lang, src); pkg != "" {
				curScope = polyglotJoinScope(sep, scope, pkg)
			}

		case "package_clause":
			pkg := polyglotPackageName(ch, lang, src)
			body := polyglotBodyChild(ch, lang)
			if body != nil {
				childScope := curScope
				if pkg != "" {
					childScope = polyglotJoinScope(sep, curScope, pkg)
				}
				walkPolyglotSymbols(body, lang, src, langName, sep, childScope, false, false, depth+1, out, spans)
			} else if pkg != "" {
				// Consecutive unbraced Scala package clauses extend the active prefix.
				curScope = polyglotJoinScope(sep, curScope, pkg)
			}

		case "file_scoped_namespace_declaration":
			if name := polyglotNamespaceName(ch, lang, src); name != "" {
				curScope = polyglotJoinScope(sep, scope, name)
			}

		case "namespace_declaration", "namespace_definition", "module":
			name := polyglotNamespaceName(ch, lang, src)
			body := polyglotBodyChild(ch, lang)
			nextScope := curScope
			if name != "" {
				if langName == "ruby" && typ == "module" {
					sLine, eLine := nodeLineRange(ch)
					qual := polyglotJoinScope(sep, curScope, name)
					*out = append(*out, Symbol{
						Name:          name,
						QualifiedName: qual,
						Kind:          "class",
						Lang:          langName,
						StartLine:     sLine,
						EndLine:       eLine,
						Sig:           firstLineOfNode(ch, src),
						IsDef:         true,
						IsExported:    polyglotIsExported(ch, lang, src, langName, name, false),
					})
					*spans = append(*spans, [2]uint32{ch.StartByte(), ch.EndByte()})
					nextScope = qual
				} else if body != nil {
					nextScope = polyglotJoinScope(sep, curScope, name)
				} else if langName == "php" {
					// Sibling-scoped namespace (e.g., PHP `namespace App\Auth;`).
					curScope = polyglotJoinScope(sep, scope, name)
					continue
				}
			}
			if body != nil {
				walkPolyglotSymbols(body, lang, src, langName, sep, nextScope, typ == "module", false, depth+1, out, spans)
			}

		case "companion_object", "singleton_class":
			if body := polyglotBodyChild(ch, lang); body != nil {
				walkPolyglotSymbols(body, lang, src, langName, sep, curScope, true, false, depth+1, out, spans)
			}

		case "class_declaration", "struct_declaration", "interface_declaration",
			"enum_declaration", "enum_definition", "record_declaration", "object_declaration",
			"protocol_declaration", "trait_declaration", "trait_definition",
			"class_definition", "object_definition", "extension_declaration", "class":
			name := polyglotTypeName(ch, lang, src)
			if name == "" {
				continue
			}
			body := polyglotBodyChild(ch, lang)
			sigEnd := ch.EndByte()
			if body != nil {
				sigEnd = body.StartByte()
			} else if limit := ch.StartByte() + uint32(maxSigRunes*4); sigEnd > limit {
				sigEnd = limit
			}
			header := sliceBetween(src, ch.StartByte(), sigEnd)
			kind := polyglotTypeKind(typ, langName, header)
			qual := polyglotJoinScope(sep, curScope, name)
			sLine, eLine := nodeLineRange(ch)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          langName,
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           header,
				IsDef:         true,
				IsExported:    polyglotIsExported(ch, lang, src, langName, name, inInterface),
			})
			*spans = append(*spans, [2]uint32{ch.StartByte(), ch.EndByte()})
			if body != nil {
				walkPolyglotSymbols(body, lang, src, langName, sep, qual, true, kind == "interface", depth+1, out, spans)
			}

		case "method_declaration", "constructor_declaration", "secondary_constructor",
			"function_declaration", "function_definition", "init_declaration",
			"method", "singleton_method":
			name := polyglotNodeName(ch, lang, src)
			if name == "" {
				switch typ {
				case "init_declaration":
					name = "init"
				case "secondary_constructor":
					name = "constructor"
				}
			}
			if name == "" {
				continue
			}
			kind := "func"
			if inType || typ == "method_declaration" || typ == "constructor_declaration" ||
				typ == "secondary_constructor" || typ == "init_declaration" ||
				typ == "method" || typ == "singleton_method" {
				kind = "method"
			}
			body := polyglotBodyChild(ch, lang)
			sigEnd := ch.EndByte()
			if body != nil {
				sigEnd = body.StartByte()
			} else if limit := ch.StartByte() + uint32(maxSigRunes*4); sigEnd > limit {
				sigEnd = limit
			}
			qual := polyglotJoinScope(sep, curScope, name)
			sLine, eLine := nodeLineRange(ch)
			sig := sliceBetween(src, ch.StartByte(), sigEnd)
			if sig == "" {
				sig = firstLineOfNode(ch, src)
			}
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          langName,
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sig,
				IsDef:         body != nil || typ == "method" || typ == "singleton_method",
				IsExported:    polyglotIsExported(ch, lang, src, langName, name, inInterface),
			})
			*spans = append(*spans, [2]uint32{ch.StartByte(), ch.EndByte()})
		}
	}
}

func polyglotTypeKind(typ, langName, header string) string {
	switch typ {
	case "interface_declaration", "protocol_declaration":
		return "interface"
	case "trait_declaration", "trait_definition":
		return "trait"
	case "struct_declaration":
		return "struct"
	case "enum_declaration", "enum_definition":
		return "enum"
	}
	if langName == "swift" && typ == "class_declaration" {
		for _, tok := range strings.Fields(header) {
			switch tok {
			case "struct":
				return "struct"
			case "enum":
				return "enum"
			case "protocol":
				return "interface"
			case "class", "actor", "extension":
				return "class"
			}
		}
	}
	return "class"
}

func polyglotBodyChild(n *gotreesitter.Node, lang *gotreesitter.Language) *gotreesitter.Node {
	if b := n.ChildByFieldName("body", lang); b != nil {
		return b
	}
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "class_body", "enum_class_body", "protocol_body", "declaration_list",
			"template_body", "body_statement", "statement_block", "compound_statement",
			"function_body", "block", "indented_block", "arrow_expression_clause":
			return ch
		}
	}
	return nil
}

func polyglotPackageName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if nm := n.ChildByFieldName("name", lang); nm != nil {
		if s := strings.TrimSpace(nm.Text(src)); s != "" {
			return s
		}
	}
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "identifier", "package_identifier", "qualified_name":
			if s := strings.TrimSpace(ch.Text(src)); s != "" {
				return s
			}
		}
	}
	return ""
}

func polyglotNamespaceName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if nm := n.ChildByFieldName("name", lang); nm != nil {
		if s := strings.TrimSpace(nm.Text(src)); s != "" {
			return s
		}
	}
	return polyglotNodeName(n, lang, src)
}

func polyglotTypeName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if nm := polyglotNodeName(n, lang, src); nm != "" {
		return nm
	}
	// Swift extensions (e.g. `extension Foo: Equatable`) may expose `user_type`.
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch != nil && ch.IsNamed() && ch.Type(lang) == "user_type" {
			if s := strings.TrimSpace(ch.Text(src)); s != "" {
				return stripPolyglotTypeArgs(s)
			}
		}
	}
	return ""
}

func polyglotNodeName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	for _, field := range []string{"name", "identifier"} {
		if nm := n.ChildByFieldName(field, lang); nm != nil {
			if s := strings.TrimSpace(nm.Text(src)); s != "" {
				return s
			}
		}
	}
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "type_identifier", "simple_identifier", "identifier", "constant", "name":
			if s := strings.TrimSpace(ch.Text(src)); s != "" {
				return s
			}
		}
	}
	return ""
}

func polyglotJoinScope(sep, scope, name string) string {
	if scope == "" {
		return name
	}
	return scope + sep + name
}

func polyglotIsExported(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, langName, name string, inInterface bool) bool {
	if name == "" || name == "_" {
		return false
	}
	if langName == "ruby" {
		return !strings.HasPrefix(name, "_")
	}
	sawPrivate := false
	sawPublic := false
	var scanMod func(m *gotreesitter.Node)
	scanMod = func(m *gotreesitter.Node) {
		if m == nil {
			return
		}
		mt := m.Type(lang)
		// Skip annotations/attributes so strings like @Deprecated("privateApi") don't trip visibility checks.
		if strings.Contains(mt, "annotation") || strings.Contains(mt, "attribute") {
			return
		}
		if mt == "visibility_modifier" || mt == "access_modifier" || mt == "modifier" {
			txt := strings.ToLower(strings.TrimSpace(m.Text(src)))
			for _, tok := range strings.FieldsFunc(txt, func(r rune) bool {
				return !(r >= 'a' && r <= 'z')
			}) {
				switch tok {
				case "private", "protected", "fileprivate", "internal":
					sawPrivate = true
				case "public", "open":
					sawPublic = true
				}
			}
			return
		}
		if mt == "modifiers" {
			for i := 0; i < m.ChildCount(); i++ {
				scanMod(m.Child(i))
			}
		}
	}
	for i := 0; i < n.ChildCount(); i++ {
		scanMod(n.Child(i))
	}
	if sawPublic {
		return true
	}
	if sawPrivate {
		return false
	}
	// C# and Swift default to private/internal (not public API unless explicit public/open,
	// except interface/protocol members). PHP, Kotlin, and Scala default to public.
	if langName == "csharp" || langName == "swift" {
		return inInterface
	}
	return true
}

func polyglotCleanImports(langName, raw string) []string {
	// Strip line/block comments per line before collapsing whitespace.
	var lines []string
	for _, ln := range strings.Split(raw, "\n") {
		if idx := strings.Index(ln, "//"); idx >= 0 {
			ln = ln[:idx]
		}
		if idx := strings.Index(ln, "/*"); idx >= 0 {
			ln = ln[:idx]
		}
		if langName == "php" || langName == "ruby" {
			if idx := strings.Index(ln, "#"); idx >= 0 {
				ln = ln[:idx]
			}
		}
		if s := strings.TrimSpace(ln); s != "" {
			lines = append(lines, s)
		}
	}
	s := strings.Join(lines, " ")
	s = strings.TrimSpace(strings.TrimRight(s, ";"))
	// Strip leading attributes/visibility modifiers (e.g. `@testable import`, `global using`).
	for {
		trimmed := false
		for _, pref := range []string{
			"@testable ", "@_exported ", "global ", "public ", "internal ", "private ", "fileprivate ",
		} {
			if strings.HasPrefix(s, pref) {
				s = strings.TrimSpace(strings.TrimPrefix(s, pref))
				trimmed = true
				break
			}
		}
		if !trimmed {
			break
		}
	}
	for _, pref := range []string{"using static ", "using ", "import ", "use "} {
		if strings.HasPrefix(s, pref) {
			s = strings.TrimSpace(strings.TrimPrefix(s, pref))
			break
		}
	}
	for _, kind := range []string{"function ", "const ", "class ", "struct ", "enum ", "protocol ", "func ", "typealias ", "var ", "let "} {
		if strings.HasPrefix(s, kind) {
			s = strings.TrimSpace(strings.TrimPrefix(s, kind))
			break
		}
	}
	if s == "" {
		return nil
	}
	// C# alias: `using Json = System.Text.Json;`
	if langName == "csharp" {
		if idx := strings.Index(s, "="); idx >= 0 {
			s = strings.TrimSpace(s[idx+1:])
		}
	}
	// Split top-level comma-separated clauses outside {...} so PHP multi-clause `use A as A1, B;`
	// and Scala multi-expression `import foo.A, bar.{B, C as C1}` emit one edge per target.
	var out []string
	for _, clause := range splitPolyglotTopLevelCommas(s) {
		c := strings.TrimSpace(clause)
		for _, kind := range []string{"function ", "const ", "class ", "struct ", "enum ", "protocol ", "func ", "typealias ", "var ", "let "} {
			if strings.HasPrefix(c, kind) {
				c = strings.TrimSpace(strings.TrimPrefix(c, kind))
				break
			}
		}
		if c == "" {
			continue
		}
		if open := strings.Index(c, "{"); open >= 0 {
			if closeIdx := strings.Index(c[open+1:], "}"); closeIdx >= 0 {
				prefix := strings.TrimSpace(c[:open])
				inner := c[open+1 : open+1+closeIdx]
				for _, part := range strings.Split(inner, ",") {
					item := strings.TrimSpace(part)
					for _, kind := range []string{"function ", "const "} {
						if strings.HasPrefix(item, kind) {
							item = strings.TrimSpace(strings.TrimPrefix(item, kind))
							break
						}
					}
					item = polyglotStripImportAlias(item)
					if item == "" || item == "_" || item == "*" {
						continue
					}
					out = append(out, prefix+item)
				}
				continue
			}
			// Unclosed brace (truncated long multiline import) — emit prefix only if non-empty.
			prefix := strings.TrimRight(strings.TrimSpace(c[:open]), `.:\ `)
			if prefix != "" {
				out = append(out, prefix)
			}
			continue
		}
		if item := polyglotStripImportAlias(c); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func splitPolyglotTopLevelCommas(s string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func polyglotStripImportAlias(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.Index(s, " as "); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if idx := strings.Index(s, "=>"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return strings.TrimSpace(strings.TrimRight(s, ";,"))
}

func polyglotShortName(target string) string {
	s := stripPolyglotTypeArgs(strings.Trim(target, `"' `))
	s = strings.TrimSuffix(s, ".*")
	s = strings.TrimSuffix(s, "._")
	if idx := strings.LastIndexAny(s, "./:\\"); idx >= 0 && idx+1 < len(s) {
		return s[idx+1:]
	}
	return s
}

func stripPolyglotTypeArgs(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	angle, square := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case '[':
			square++
		case ']':
			if square > 0 {
				square--
			}
		default:
			if angle == 0 && square == 0 {
				b.WriteByte(s[i])
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func polyglotCallTarget(n *gotreesitter.Node, typ string, lang *gotreesitter.Language, src []byte, langName, sep, enclosingType string) (name, qual string) {
	resolveSelf := func(recv, mn, defaultSep string) string {
		if (recv == "this" || recv == "$this" || recv == "self" || recv == "Self") && enclosingType != "" {
			return enclosingType + sep + mn
		}
		if strings.HasPrefix(recv, ".") {
			return mn
		}
		return recv + defaultSep + mn
	}
	switch typ {
	case "object_creation_expression":
		if t := n.ChildByFieldName("type", lang); t != nil {
			raw := stripPolyglotTypeArgs(strings.TrimSpace(t.Text(src)))
			if raw != "" {
				return polyglotShortName(raw), raw
			}
		}
		// PHP `object_creation_expression` uses `name`/`qualified_name` child rather than `type` field.
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			switch ch.Type(lang) {
			case "qualified_name", "name", "generic_name", "type_identifier":
				raw := stripPolyglotTypeArgs(strings.TrimSpace(ch.Text(src)))
				if langName == "php" {
					raw = strings.TrimPrefix(raw, "\\")
				}
				if raw != "" && !strings.HasPrefix(raw, "$") {
					return polyglotShortName(raw), raw
				}
			}
		}
	case "instance_expression":
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			switch ch.Type(lang) {
			case "type_identifier", "scoped_type_identifier", "generic_type":
				raw := stripPolyglotTypeArgs(strings.TrimSpace(ch.Text(src)))
				if raw != "" {
					return polyglotShortName(raw), raw
				}
			}
		}
	case "member_call_expression", "nullsafe_member_call_expression", "scoped_call_expression":
		if nm := n.ChildByFieldName("name", lang); nm != nil {
			s := strings.TrimSpace(nm.Text(src))
			if s == "" || (langName == "php" && strings.HasPrefix(s, "$")) {
				return "", ""
			}
			if obj := n.ChildByFieldName("object", lang); obj != nil {
				ot := strings.TrimSpace(obj.Text(src))
				if ot != "" && len(ot) <= 64 && !strings.ContainsAny(ot, " \t\n()") {
					callSep := "."
					if langName == "php" {
						callSep = "->"
					}
					return s, resolveSelf(ot, s, callSep)
				}
			}
			if sc := n.ChildByFieldName("scope", lang); sc != nil {
				st := strings.TrimSpace(sc.Text(src))
				if langName == "php" {
					st = strings.TrimPrefix(st, "\\")
				}
				if st != "" && len(st) <= 64 && !strings.ContainsAny(st, " \t\n()") {
					callSep := "::"
					if langName == "php" {
						callSep = sep
					}
					return s, resolveSelf(st, s, callSep)
				}
			}
			return s, s
		}
	case "function_call_expression":
		if fn := n.ChildByFieldName("function", lang); fn != nil {
			txt := stripPolyglotTypeArgs(strings.TrimSpace(fn.Text(src)))
			if txt == "" || strings.HasPrefix(txt, "$") {
				return "", ""
			}
			return polyglotShortName(txt), txt
		}
	case "invocation_expression", "call_expression":
		fn := n.ChildByFieldName("function", lang)
		if fn == nil && n.ChildCount() > 0 {
			cand := n.Child(0)
			if cand != nil {
				switch cand.Type(lang) {
				case "identifier", "simple_identifier", "member_access_expression",
					"navigation_expression", "field_expression", "scoped_identifier",
					"generic_name", "qualified_name", "conditional_access_expression":
					fn = cand
				}
			}
		}
		if fn == nil {
			return "", ""
		}
		txt := stripPolyglotTypeArgs(strings.TrimSpace(fn.Text(src)))
		txt = strings.ReplaceAll(txt, "?.", ".")
		txt = strings.TrimPrefix(txt, ".")
		if txt == "" || len(txt) > 256 || strings.ContainsAny(txt, " \t\n{}") {
			return "", ""
		}
		if strings.ContainsAny(txt, "()") {
			// Receiver is a call expression (e.g. `Make().Run()`): keep the bare terminal
			// method name without attaching the chained call as its qualifier.
			if idx := strings.LastIndexByte(txt, '.'); idx >= 0 && idx+1 < len(txt) {
				mn := txt[idx+1:]
				if mn != "" && !strings.ContainsAny(mn, " \t\n{}()") {
					return mn, mn
				}
			}
			return "", ""
		}
		if len(txt) > 96 {
			return "", ""
		}
		if idx := strings.LastIndexAny(txt, "."); idx >= 0 && idx+1 < len(txt) {
			recv := txt[:idx]
			mn := txt[idx+1:]
			if mn == "" || recv == "" {
				return mn, mn
			}
			return mn, resolveSelf(recv, mn, ".")
		}
		return txt, txt
	}
	return "", ""
}
