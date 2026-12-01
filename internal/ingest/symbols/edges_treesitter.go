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
	callers := make([]callerSpan, 0, len(syms))
	for _, s := range syms {
		if !s.IsDef {
			continue
		}
		switch s.Kind {
		case "func", "method":
			callers = append(callers, callerSpan{
				name:      s.Name,
				qual:      s.QualifiedName,
				kind:      s.Kind,
				startLine: s.StartLine,
				endLine:   s.EndLine,
			})
		}
	}
	enclosingCaller := func(line int) (string, string, string, int, int) {
		bestIdx := -1
		bestSpan := int(1<<31 - 1)
		for i, c := range callers {
			if line < c.startLine || line > c.endLine {
				continue
			}
			span := c.endLine - c.startLine
			if bestIdx < 0 || span < bestSpan {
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

	var walkCalls func(n *gotreesitter.Node)
	walkCalls = func(n *gotreesitter.Node) {
		if n == nil || len(edges) >= maxEdgesPerFile {
			return
		}
		typ := n.Type(lang)
		switch typ {
		case "call_expression", "call", "method_invocation", "new_expression", "object_creation_expression":
			calleeName, calleeQual := tsCallTarget(n, typ, lang, src)
			if calleeName != "" && !tsNoiseCall(langName, calleeName, calleeQual) {
				line, _ := nodeLineRange(n)
				cName, cQual, cKind, cStart, cEnd := enclosingCaller(line)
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
					Snippet:             firstLineOfNode(n, src),
				})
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
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch != nil && ch.IsNamed() {
				walkCalls(ch)
			}
		}
	}
	walkCalls(root)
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
