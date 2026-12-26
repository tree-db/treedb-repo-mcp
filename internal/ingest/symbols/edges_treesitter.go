package symbols

import (
	"path/filepath"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

func extractTreeSitterWithEdges(langName, path string, src []byte) ([]Symbol, []Edge, error) {
	gp := tsPools[langName]
	if gp == nil {
		return nil, nil, nil
	}
	endUse := beginTreeSitterUse()
	defer endUse()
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
	switch langName {
	case "c":
		walkCCpp(root, lang, src, "c", nil, false, &syms)
	case "cpp":
		walkCCpp(root, lang, src, "cpp", nil, false, &syms)
	case "rust":
		walkRust(root, lang, src, "", false, &syms)
	case "python":
		walkPython(root, lang, src, "", &syms)
	case "typescript", "javascript":
		walkJSOrTS(root, lang, src, langName, "", false, &syms)
	case "java":
		walkJava(root, lang, src, "", &syms)
	}

	var edges []Edge
	fileBase := filepath.Base(path)
	// Map line ranges of extracted function/method definitions so call sites
	// cleanly attribute to their tightest enclosing caller symbol.
	type callerSpan struct {
		name      string
		qual      string
		kind      string
		startLine int
		endLine   int
	}
	isJSTS := langName == "typescript" || langName == "javascript"
	callers := make([]callerSpan, 0, len(syms))
	classCallerByStartLine := make(map[int]int, len(syms))
	methodCallerByStartLine := make(map[int]int, len(syms))
	for _, s := range syms {
		if !s.IsDef {
			continue
		}
		switch s.Kind {
		case "func", "method":
			idx := len(callers)
			callers = append(callers, callerSpan{
				name:      s.Name,
				qual:      s.QualifiedName,
				kind:      s.Kind,
				startLine: s.StartLine,
				endLine:   s.EndLine,
			})
			if s.Kind == "method" {
				if _, exists := methodCallerByStartLine[s.StartLine]; !exists {
					methodCallerByStartLine[s.StartLine] = idx
				}
			}
		case "class":
			if isJSTS {
				idx := len(callers)
				callers = append(callers, callerSpan{
					name:      s.Name,
					qual:      s.QualifiedName,
					kind:      s.Kind,
					startLine: s.StartLine,
					endLine:   s.EndLine,
				})
				if _, exists := classCallerByStartLine[s.StartLine]; !exists {
					classCallerByStartLine[s.StartLine] = idx
				}
			}
		}
	}
	enclosingCaller := func(line int, override *callerSpan) (string, string, string, int, int) {
		if override != nil {
			return override.name, override.qual, override.kind, override.startLine, override.endLine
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
			c := callers[bestIdx]
			return c.name, c.qual, c.kind, c.startLine, c.endLine
		}
		return fileBase, path, "file", 1, line
	}

	emitCallEdge := func(calleeName, calleeQual string, line int, snippet string, override *callerSpan) {
		if len(edges) >= maxEdgesPerFile || calleeName == "" || tsNoiseCall(langName, calleeName, calleeQual) {
			return
		}
		cName, cQual, cKind, cStart, cEnd := enclosingCaller(line, override)
		edges = append(edges, Edge{
			CallerName:          cName,
			CallerQualifiedName: cQual,
			CallerKind:          cKind,
			CallerStartLine:     cStart,
			CallerEndLine:       cEnd,
			CalleeName:          calleeName,
			CalleeQualifiedName: calleeQual,
			Kind:                "calls",
			Lang:                langName,
			Line:                line,
			Snippet:             snippet,
		})
	}

	var walkCalls func(n *gotreesitter.Node, override *callerSpan)
	walkCalls = func(n *gotreesitter.Node, override *callerSpan) {
		if n == nil || len(edges) >= maxEdgesPerFile {
			return
		}
		typ := n.Type(lang)
		switch typ {
		case "call_expression", "call", "method_invocation", "new_expression", "object_creation_expression":
			calleeName, calleeQual := tsCallTarget(n, typ, lang, src)
			line, _ := nodeLineRange(n)
			snippet := firstLineOfNode(n, src)
			if calleeName != "" && !tsNoiseCall(langName, calleeName, calleeQual) {
				emitCallEdge(calleeName, calleeQual, line, snippet, override)
			}
			// In TypeScript/JavaScript, classes and DI tokens are frequently passed
			// as value arguments (e.g. @UseGuards(AuthGuard), moduleRef.resolve(AuthGuard),
			// @Module({ providers: [AuthGuard] })). Emit call/reference edges for
			// PascalCase value identifiers in argument positions while excluding
			// type-only positions, lowercase locals, ALL_CAPS constants, and builtins.
			if isJSTS && (typ == "call_expression" || typ == "new_expression") {
				if argsNode := n.ChildByFieldName("arguments", lang); argsNode != nil {
					seen := map[string]struct{}{}
					if calleeName != "" {
						seen[calleeName+"\x00"+calleeQual] = struct{}{}
					}
					tsCollectValueRefExprs(argsNode, lang, src, func(refName, refQual string, refNode *gotreesitter.Node) {
						refLine, _ := nodeLineRange(refNode)
						key := refName + "\x00" + refQual
						if _, dup := seen[key]; dup {
							return
						}
						seen[key] = struct{}{}
						refSnip := snippet
						if refLine != line {
							refSnip = firstLineOfNode(refNode, src)
						}
						emitCallEdge(refName, refQual, refLine, refSnip, override)
					})
				}
			}
		case "decorator":
			if isJSTS {
				// Bare decorators without parentheses (e.g. @AuthGuard, @guards.AuthGuard).
				// Decorators with parentheses contain a call_expression handled above.
				for i := 0; i < n.ChildCount(); i++ {
					ch := n.Child(i)
					if ch == nil || !ch.IsNamed() {
						continue
					}
					chType := ch.Type(lang)
					if chType == "identifier" || chType == "member_expression" {
						calleeName, calleeQual := tsExtractCalleeExpr(ch, lang, src)
						if calleeName != "" && !tsNoiseCall(langName, calleeName, calleeQual) {
							line, _ := nodeLineRange(n)
							emitCallEdge(calleeName, calleeQual, line, firstLineOfNode(n, src), override)
						}
					}
				}
			}
		case "extends_clause":
			if isJSTS {
				// Class inheritance (`class AdminGuard extends AuthGuard`) references
				// the base class as a runtime value (unlike `implements`, which is type-only).
				valNode := n.ChildByFieldName("value", lang)
				if valNode == nil {
					for i := 0; i < n.ChildCount(); i++ {
						ch := n.Child(i)
						if ch != nil && ch.IsNamed() {
							ct := ch.Type(lang)
							if ct == "identifier" || ct == "member_expression" {
								valNode = ch
								break
							}
						}
					}
				}
				if valNode != nil {
					calleeName, calleeQual := tsExtractCalleeExpr(valNode, lang, src)
					if isTSValueClassLikeIdent(calleeName) {
						line, _ := nodeLineRange(n)
						emitCallEdge(calleeName, calleeQual, line, firstLineOfNode(n, src), override)
					}
				}
			}
		case "variable_declarator", "public_field_definition":
			if isJSTS {
				// Capture DI provider arrays/objects outside call expressions, e.g.
				// `export const AUTH_PROVIDERS = [AuthGuard];` or
				// `const p = { provide: APP_GUARD, useClass: AuthGuard };`.
				if val := n.ChildByFieldName("value", lang); val != nil {
					vt := val.Type(lang)
					if vt == "array" || vt == "object" {
						seen := map[string]struct{}{}
						tsCollectValueRefExprs(val, lang, src, func(refName, refQual string, refNode *gotreesitter.Node) {
							refLine, _ := nodeLineRange(refNode)
							key := refName + "\x00" + refQual
							if _, dup := seen[key]; dup {
								return
							}
							seen[key] = struct{}{}
							emitCallEdge(refName, refQual, refLine, firstLineOfNode(refNode, src), override)
						})
					}
				}
			}
		case "preproc_include", "use_declaration", "import_statement", "import_from_statement", "import_declaration":
			impTarget := tsImportTarget(n, typ, lang, src)
			if impTarget != "" {
				line, _ := nodeLineRange(n)
				short := impTarget
				for _, sep := range []string{"/", "::", "."} {
					if idx := strings.LastIndex(short, sep); idx >= 0 && idx+len(sep) < len(short) {
						short = short[idx+len(sep):]
					}
				}
				edges = append(edges, Edge{
					CallerName:          fileBase,
					CallerQualifiedName: path,
					CallerKind:          "file",
					CallerStartLine:     1,
					CallerEndLine:       line,
					CalleeName:          short,
					CalleeQualifiedName: impTarget,
					Kind:                "imports",
					Lang:                langName,
					Line:                line,
					Snippet:             firstLineOfNode(n, src),
				})
			}
		}
		var classSelfOverride *callerSpan
		if isJSTS && (typ == "class_declaration" || typ == "abstract_class_declaration") {
			cLine, _ := nodeLineRange(n)
			if idx, ok := classCallerByStartLine[cLine]; ok {
				classSelfOverride = &callers[idx]
			}
		}
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			chType := ch.Type(lang)
			childOverride := override
			// Attribute class heritage (`extends_clause`) and direct class-level
			// `decorator` children explicitly to the containing class so single-line
			// classes with methods don't misattribute them to a method.
			if classSelfOverride != nil && (chType == "class_heritage" || chType == "decorator") {
				childOverride = classSelfOverride
			}
			// In tree-sitter-typescript, decorators on exported classes or class methods
			// often appear as sibling `decorator` nodes immediately preceding the
			// decorated declaration. Attribute those decorators to the decorated
			// class/method so callers and multi-hop blast_radius flow through it.
			if isJSTS && chType == "decorator" && childOverride == nil {
				for j := i + 1; j < n.ChildCount(); j++ {
					sib := n.Child(j)
					if sib == nil || !sib.IsNamed() {
						continue
					}
					st := sib.Type(lang)
					if st == "decorator" || st == "comment" {
						continue
					}
					sLine, _ := nodeLineRange(sib)
					switch st {
					case "class_declaration", "abstract_class_declaration":
						if idx, ok := classCallerByStartLine[sLine]; ok {
							childOverride = &callers[idx]
						}
					case "method_definition":
						if idx, ok := methodCallerByStartLine[sLine]; ok {
							childOverride = &callers[idx]
						}
					}
					break
				}
			}
			walkCalls(ch, childOverride)
		}
	}
	walkCalls(root, nil)
	return syms, edges, nil
}

func tsCallTarget(n *gotreesitter.Node, typ string, lang *gotreesitter.Language, src []byte) (name, qualified string) {
	var fnNode *gotreesitter.Node
	switch typ {
	case "method_invocation":
		nameNode := n.ChildByFieldName("name", lang)
		if nameNode == nil {
			return "", ""
		}
		nm := strings.TrimSpace(nameNode.Text(src))
		if obj := n.ChildByFieldName("object", lang); obj != nil {
			objTxt := strings.TrimSpace(obj.Text(src))
			if objTxt != "" && len(objTxt) <= 64 && !strings.ContainsAny(objTxt, " \t\n()") {
				return nm, objTxt + "." + nm
			}
		}
		return nm, nm
	case "new_expression":
		fnNode = n.ChildByFieldName("constructor", lang)
	case "object_creation_expression":
		fnNode = n.ChildByFieldName("type", lang)
	default:
		fnNode = n.ChildByFieldName("function", lang)
	}
	if fnNode == nil {
		return "", ""
	}
	return tsExtractCalleeExpr(fnNode, lang, src)
}

func tsExtractCalleeExpr(fnNode *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, string) {
	if fnNode == nil {
		return "", ""
	}
	switch fnNode.Type(lang) {
	case "identifier", "type_identifier", "field_identifier", "property_identifier":
		txt := strings.TrimSpace(fnNode.Text(src))
		return txt, txt
	case "member_expression", "attribute", "field_expression":
		prop := fnNode.ChildByFieldName("property", lang)
		if prop == nil {
			prop = fnNode.ChildByFieldName("attribute", lang)
		}
		if prop == nil {
			prop = fnNode.ChildByFieldName("field", lang)
		}
		if prop == nil {
			return "", ""
		}
		nm := strings.TrimSpace(prop.Text(src))
		obj := fnNode.ChildByFieldName("object", lang)
		if obj == nil {
			obj = fnNode.ChildByFieldName("argument", lang)
		}
		if obj == nil {
			obj = fnNode.ChildByFieldName("value", lang)
		}
		if obj != nil {
			ot := strings.TrimSpace(obj.Text(src))
			if ot != "" && len(ot) <= 64 && !strings.ContainsAny(ot, " \t\n()") {
				return nm, ot + "." + nm
			}
		}
		return nm, nm
	case "scoped_identifier", "qualified_identifier":
		nmNode := fnNode.ChildByFieldName("name", lang)
		full := strings.TrimSpace(fnNode.Text(src))
		if nmNode != nil {
			nm := strings.TrimSpace(nmNode.Text(src))
			if full != "" && len(full) <= 96 {
				return nm, full
			}
			return nm, nm
		}
		if idx := strings.LastIndex(full, "::"); idx >= 0 && idx+2 < len(full) {
			return full[idx+2:], full
		}
		return full, full
	case "generic_function":
		if inner := fnNode.ChildByFieldName("function", lang); inner != nil {
			return tsExtractCalleeExpr(inner, lang, src)
		}
	}
	return "", ""
}

func tsImportTarget(n *gotreesitter.Node, typ string, lang *gotreesitter.Language, src []byte) string {
	switch typ {
	case "preproc_include":
		if p := n.ChildByFieldName("path", lang); p != nil {
			return strings.Trim(strings.TrimSpace(p.Text(src)), `"<>`)
		}
	case "import_statement":
		if s := n.ChildByFieldName("source", lang); s != nil {
			return strings.Trim(strings.TrimSpace(s.Text(src)), `"'`)
		}
		txt := strings.TrimSpace(firstLineOfNode(n, src))
		txt = strings.TrimPrefix(txt, "import ")
		return strings.Trim(strings.TrimSpace(txt), `;"'`)
	case "import_from_statement":
		if m := n.ChildByFieldName("module_name", lang); m != nil {
			return strings.TrimSpace(m.Text(src))
		}
	case "use_declaration":
		txt := strings.TrimSpace(firstLineOfNode(n, src))
		txt = strings.TrimPrefix(txt, "pub ")
		txt = strings.TrimPrefix(txt, "use ")
		return strings.TrimSpace(strings.TrimRight(txt, ";"))
	case "import_declaration":
		txt := strings.TrimSpace(firstLineOfNode(n, src))
		txt = strings.TrimPrefix(txt, "import ")
		txt = strings.TrimPrefix(txt, "static ")
		return strings.TrimSpace(strings.TrimRight(txt, ";"))
	}
	return ""
}

var tsNoiseByLang = map[string]map[string]struct{}{
	"python":     {"len": {}, "str": {}, "int": {}, "float": {}, "bool": {}, "list": {}, "dict": {}, "set": {}, "tuple": {}, "range": {}, "print": {}, "isinstance": {}, "type": {}, "super": {}},
	"javascript": {"require": {}, "Number": {}, "String": {}, "Boolean": {}, "Array": {}, "Object": {}},
	"typescript": {"require": {}, "Number": {}, "String": {}, "Boolean": {}, "Array": {}, "Object": {}},
	"rust":       {"Some": {}, "None": {}, "Ok": {}, "Err": {}, "Box": {}, "Vec": {}},
}

func tsNoiseCall(langName, name, qual string) bool {
	if name == "" || name == "_" {
		return true
	}
	if m := tsNoiseByLang[langName]; m != nil && qual == name {
		_, skip := m[name]
		return skip
	}
	return false
}

// tsValueRefBuiltinNoise lists common JS/TS built-in constructors, globals, and
// utility types that are PascalCase but should not emit call-graph reference
// edges when passed as arguments (e.g. `expect(x).toBeInstanceOf(Error)` or
// `Reflect.construct(Map, ...)`).
var tsValueRefBuiltinNoise = map[string]struct{}{
	"Object": {}, "Array": {}, "String": {}, "Number": {}, "Boolean": {},
	"Promise": {}, "Map": {}, "Set": {}, "WeakMap": {}, "WeakSet": {},
	"Error": {}, "TypeError": {}, "RangeError": {}, "SyntaxError": {},
	"ReferenceError": {}, "URIError": {}, "EvalError": {}, "AggregateError": {},
	"Date": {}, "RegExp": {}, "Symbol": {}, "BigInt": {}, "Function": {},
	"Math": {}, "Reflect": {}, "Proxy": {}, "Intl": {}, "WebAssembly": {},
	"Atomics": {}, "Infinity": {}, "NaN": {}, "Buffer": {},
	"ArrayBuffer": {}, "SharedArrayBuffer": {}, "DataView": {},
	"Int8Array": {}, "Uint8Array": {}, "Uint8ClampedArray": {},
	"Int16Array": {}, "Uint16Array": {}, "Int32Array": {}, "Uint32Array": {},
	"Float32Array": {}, "Float64Array": {}, "BigInt64Array": {}, "BigUint64Array": {},
	"AbortController": {}, "AbortSignal": {}, "URLSearchParams": {},
	"Headers": {}, "Request": {}, "Response": {}, "FormData": {},
	"Blob": {}, "File": {}, "Event": {}, "CustomEvent": {}, "EventTarget": {},
	"ReadableStream": {}, "WritableStream": {}, "TransformStream": {},
	"TextEncoder": {}, "TextDecoder": {}, "WebSocket": {}, "Worker": {},
	"Console": {}, "Window": {}, "Document": {}, "Element": {}, "HTMLElement": {},
	"Node": {}, "NodeList": {}, "Record": {}, "Partial": {}, "Required": {},
	"Readonly": {}, "Pick": {}, "Omit": {}, "Exclude": {}, "Extract": {},
	"NonNullable": {}, "ReturnType": {}, "InstanceType": {}, "Awaited": {},
}

// isTSValueClassLikeIdent reports whether name looks like a user-defined
// TypeScript/JavaScript class or constructor identifier passed as a value
// (PascalCase with at least one lowercase letter, excluding ALL_CAPS constants,
// single-letter generics, lowercase local variables, and JS/TS built-ins).
func isTSValueClassLikeIdent(name string) bool {
	if len(name) < 2 || len(name) > 96 {
		return false
	}
	if name[0] < 'A' || name[0] > 'Z' {
		return false
	}
	hasLower := false
	for i := 1; i < len(name); i++ {
		if name[i] >= 'a' && name[i] <= 'z' {
			hasLower = true
			break
		}
	}
	if !hasLower {
		return false
	}
	_, skip := tsValueRefBuiltinNoise[name]
	return !skip
}

// tsCollectValueRefExprs walks a TypeScript/JavaScript value expression subtree
// (such as call arguments, DI provider arrays, or provider config objects) and
// invokes emit for each PascalCase class/symbol identifier passed as a value.
// It intentionally stops at nested call/new expressions, function/class bodies,
// object keys, and all type-only positions to avoid duplicates and false positives.
func tsCollectValueRefExprs(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, emit func(name, qual string, node *gotreesitter.Node)) {
	if n == nil {
		return
	}
	switch n.Type(lang) {
	case "identifier", "shorthand_property_identifier":
		txt := strings.TrimSpace(n.Text(src))
		if isTSValueClassLikeIdent(txt) {
			emit(txt, txt, n)
		}
	case "member_expression":
		nm, qual := tsExtractCalleeExpr(n, lang, src)
		if isTSValueClassLikeIdent(nm) {
			emit(nm, qual, n)
		}
	case "arguments", "array", "parenthesized_expression", "spread_element", "non_null_expression":
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch != nil && ch.IsNamed() {
				tsCollectValueRefExprs(ch, lang, src, emit)
			}
		}
	case "object":
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			switch ch.Type(lang) {
			case "pair":
				if val := ch.ChildByFieldName("value", lang); val != nil {
					tsCollectValueRefExprs(val, lang, src, emit)
				}
			case "shorthand_property_identifier", "spread_element":
				tsCollectValueRefExprs(ch, lang, src, emit)
			}
		}
	case "as_expression", "satisfies_expression":
		// Only inspect the value expression (left side), never the type assertion (right side).
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch != nil && ch.IsNamed() {
				tsCollectValueRefExprs(ch, lang, src, emit)
				break
			}
		}
	case "ternary_expression":
		if cons := n.ChildByFieldName("consequence", lang); cons != nil {
			tsCollectValueRefExprs(cons, lang, src, emit)
		}
		if alt := n.ChildByFieldName("alternative", lang); alt != nil {
			tsCollectValueRefExprs(alt, lang, src, emit)
		}
	case "binary_expression":
		if left := n.ChildByFieldName("left", lang); left != nil {
			tsCollectValueRefExprs(left, lang, src, emit)
		}
		if right := n.ChildByFieldName("right", lang); right != nil {
			tsCollectValueRefExprs(right, lang, src, emit)
		}
	}
}
