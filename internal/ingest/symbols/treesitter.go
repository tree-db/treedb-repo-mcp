package symbols

import (
	"bytes"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/odvcencio/gotreesitter"
	tsc "github.com/odvcencio/gotreesitter/grammars/c"
	tscsharp "github.com/odvcencio/gotreesitter/grammars/c_sharp"
	tscpp "github.com/odvcencio/gotreesitter/grammars/cpp"
	tsjava "github.com/odvcencio/gotreesitter/grammars/java"
	tsjs "github.com/odvcencio/gotreesitter/grammars/javascript"
	tskotlin "github.com/odvcencio/gotreesitter/grammars/kotlin"
	tsphp "github.com/odvcencio/gotreesitter/grammars/php"
	tspython "github.com/odvcencio/gotreesitter/grammars/python"
	tsruby "github.com/odvcencio/gotreesitter/grammars/ruby"
	tsrust "github.com/odvcencio/gotreesitter/grammars/rust"
	tsscala "github.com/odvcencio/gotreesitter/grammars/scala"
	tsswift "github.com/odvcencio/gotreesitter/grammars/swift"
	tstsx "github.com/odvcencio/gotreesitter/grammars/tsx"
	tsts "github.com/odvcencio/gotreesitter/grammars/typescript"
)

const (
	tsParseTimeoutMicros = 5_000_000 // 5s per file cap (prevents Kotlin/GLR timeouts under -race CI load)
	tsParseMemoryBudget  = 32 << 20  // 32 MiB per parse cap
)

var (
	tsUseMu            sync.RWMutex
	tsLastUsedUnixNano atomic.Int64
	tsAllocatedPools   atomic.Int32
)

func beginTreeSitterUse() func() {
	tsUseMu.RLock()
	return func() {
		tsLastUsedUnixNano.Store(time.Now().UnixNano())
		tsUseMu.RUnlock()
	}
}

type tsGrammarPool struct {
	mu      sync.Mutex
	loader  func() *gotreesitter.Language
	lang    *gotreesitter.Language
	pool    *gotreesitter.ParserPool
	counted bool
}

func (g *tsGrammarPool) get() (*gotreesitter.Language, *gotreesitter.ParserPool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lang == nil {
		g.lang = g.loader()
	}
	if g.lang != nil && g.pool == nil {
		g.pool = gotreesitter.NewParserPool(
			g.lang,
			gotreesitter.WithParserPoolTimeoutMicros(tsParseTimeoutMicros),
			gotreesitter.WithParserPoolMemoryBudgetBytes(tsParseMemoryBudget),
		)
	}
	if !g.counted && (g.lang != nil || g.pool != nil) {
		g.counted = true
		tsAllocatedPools.Add(1)
	}
	return g.lang, g.pool
}

func (g *tsGrammarPool) release() bool {
	g.mu.Lock()
	hadAny := g.pool != nil || g.lang != nil
	wasCounted := g.counted
	g.pool = nil
	g.lang = nil
	g.counted = false
	if wasCounted {
		tsAllocatedPools.Add(-1)
	}
	g.mu.Unlock()
	return hadAny
}

// HasRetainedIdlePools reports whether any tree-sitter grammar parser pool is
// currently allocated in memory.
func HasRetainedIdlePools() bool {
	return tsAllocatedPools.Load() > 0
}

// ReleaseIdlePools drops cached tree-sitter grammar tables and parser pools
// after a bulk sync so idle daemons do not retain multi-MiB parser arenas.
// If another goroutine is actively parsing with tree-sitter, it returns without
// blocking so in-flight parses complete undisturbed.
// Subsequent incremental parses lazily re-initialize only the needed grammar.
func ReleaseIdlePools() {
	if !tsUseMu.TryLock() {
		return
	}
	defer tsUseMu.Unlock()
	for _, gp := range tsPools {
		if gp != nil {
			gp.release()
		}
	}
}

// ReleaseIdlePoolsIfUnusedFor drops cached tree-sitter grammar tables and
// parser pools when at least one pool is allocated, no tree-sitter parse is
// currently in flight, and at least minIdle has elapsed since the last
// completed tree-sitter parse.
func ReleaseIdlePoolsIfUnusedFor(now time.Time, minIdle time.Duration) bool {
	if tsAllocatedPools.Load() <= 0 {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	if minIdle > 0 {
		if last := tsLastUsedUnixNano.Load(); last > 0 && now.UnixNano()-last < minIdle.Nanoseconds() {
			return false
		}
	}
	if !tsUseMu.TryLock() {
		return false
	}
	defer tsUseMu.Unlock()
	if tsAllocatedPools.Load() <= 0 {
		return false
	}
	if minIdle > 0 {
		if last := tsLastUsedUnixNano.Load(); last > 0 && now.UnixNano()-last < minIdle.Nanoseconds() {
			return false
		}
	}
	released := false
	for _, gp := range tsPools {
		if gp != nil && gp.release() {
			released = true
		}
	}
	return released
}

var tsPools = map[string]*tsGrammarPool{
	"c":          {loader: tsc.Language},
	"cpp":        {loader: tscpp.Language},
	"rust":       {loader: tsrust.Language},
	"python":     {loader: tspython.Language},
	"typescript": {loader: tsts.Language},
	"tsx":        {loader: tstsx.Language},
	"javascript": {loader: tsjs.Language},
	"java":       {loader: tsjava.Language},
	"csharp":     {loader: tscsharp.Language},
	"kotlin":     {loader: tskotlin.Language},
	"swift":      {loader: tsswift.Language},
	"ruby":       {loader: tsruby.Language},
	"php":        {loader: tsphp.Language},
	"scala":      {loader: tsscala.Language},
}

func extractTreeSitter(langName, _ string, src []byte) ([]Symbol, error) {
	gp := tsPools[langName]
	if gp == nil {
		return nil, nil
	}
	endUse := beginTreeSitterUse()
	defer endUse()
	lang, pool := gp.get()
	if lang == nil || pool == nil {
		return nil, nil
	}
	tree, err := pool.Parse(src)
	if tree == nil {
		return nil, err
	}
	defer tree.Release()

	root := tree.RootNode()
	if root == nil {
		return nil, err
	}

	var out []Symbol
	switch langName {
	case "c":
		walkCCpp(root, lang, src, "c", nil, false, &out)
	case "cpp":
		walkCCpp(root, lang, src, "cpp", nil, false, &out)
	case "rust":
		walkRust(root, lang, src, "", false, &out)
	case "python":
		walkPython(root, lang, src, "", &out)
	case "typescript", "javascript":
		walkJSOrTS(root, lang, src, langName, "", false, &out)
	case "java":
		walkJava(root, lang, src, "", &out)
	}
	return out, nil
}

func nodeLineRange(n *gotreesitter.Node) (int, int) {
	start := int(n.StartPoint().Row) + 1
	endPt := n.EndPoint()
	end := int(endPt.Row) + 1
	if end > start && endPt.Column == 0 {
		end--
	}
	if end < start {
		end = start
	}
	return start, end
}

func sliceBetween(src []byte, startByte, endByte uint32) string {
	s := int(startByte)
	e := int(endByte)
	if s < 0 {
		s = 0
	}
	if e > len(src) {
		e = len(src)
	}
	if s >= e {
		return ""
	}
	return string(src[s:e])
}

func firstLineOfNode(n *gotreesitter.Node, src []byte) string {
	s := int(n.StartByte())
	e := int(n.EndByte())
	if s < 0 {
		s = 0
	}
	if e > len(src) {
		e = len(src)
	}
	if s >= e {
		return ""
	}
	sub := src[s:e]
	if nl := bytes.IndexByte(sub, '\n'); nl >= 0 {
		sub = sub[:nl]
	}
	const maxFirstLineBytes = 1024
	if len(sub) > maxFirstLineBytes {
		sub = sub[:maxFirstLineBytes]
	}
	return string(sub)
}

// --- C and C++ ---

func walkCCpp(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, langName string, scope []string, inClass bool, out *[]Symbol) {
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
		case "translation_unit", "declaration_list", "linkage_specification",
			"preproc_if", "preproc_ifdef", "preproc_else", "preproc_elif",
			"template_declaration":
			walkCCpp(ch, lang, src, langName, scope, inClass, out)

		case "namespace_definition":
			nextScope := scope
			if nameNode := ch.ChildByFieldName("name", lang); nameNode != nil {
				if ns := strings.TrimSpace(nameNode.Text(src)); ns != "" {
					nextScope = append(append([]string(nil), scope...), ns)
				}
			}
			if body := ch.ChildByFieldName("body", lang); body != nil {
				walkCCpp(body, lang, src, langName, nextScope, false, out)
			}

		case "function_definition":
			emitCCppFunctionDef(ch, lang, src, langName, scope, inClass, out)

		case "declaration", "field_declaration":
			emitCCppDeclaration(ch, lang, src, langName, scope, inClass, out)

		case "struct_specifier", "union_specifier", "class_specifier":
			emitCCppAggregate(ch, lang, src, langName, scope, out)

		case "enum_specifier":
			emitCCppEnum(ch, lang, src, langName, scope, out)

		case "type_definition":
			emitCCppTypedef(ch, lang, src, langName, scope, out)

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
				}
			}

		case "preproc_def":
			// Emit object-like #define macros that actually define a value (skip empty header guards).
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
				}
			}
		}
	}
}

func emitCCppFunctionDef(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, langName string, scope []string, inClass bool, out *[]Symbol) {
	decl := n.ChildByFieldName("declarator", lang)
	if decl == nil {
		return
	}
	name, qualPrefix, ok := extractCFunctionName(decl, lang, src)
	if !ok || name == "" {
		return
	}
	body := n.ChildByFieldName("body", lang)
	isDef := body != nil
	sigEnd := n.EndByte()
	if body != nil {
		sigEnd = body.StartByte()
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
		Sig:           sliceBetween(src, n.StartByte(), sigEnd),
		IsDef:         isDef,
		IsExported:    !cHasStaticKeyword(n, lang, src),
	})
}

func emitCCppDeclaration(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, langName string, scope []string, inClass bool, out *[]Symbol) {
	// Also inspect embedded type definitions like `struct foo { ... } bar;`
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "struct_specifier", "union_specifier", "class_specifier":
			emitCCppAggregate(ch, lang, src, langName, scope, out)
		case "enum_specifier":
			emitCCppEnum(ch, lang, src, langName, scope, out)
		}
	}

	// Emit function prototypes (e.g. header declarations) with IsDef=false.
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
	}
}

func emitCCppAggregate(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, langName string, scope []string, out *[]Symbol) {
	body := n.ChildByFieldName("body", lang)
	if body == nil {
		// Skip forward declarations like `struct folio;`.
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
		sLine, eLine := nodeLineRange(n)
		*out = append(*out, Symbol{
			Name:          name,
			QualifiedName: joinScope("::", scope, name),
			Kind:          kind,
			Lang:          langName,
			StartLine:     sLine,
			EndLine:       eLine,
			Sig:           sliceBetween(src, n.StartByte(), body.StartByte()),
			IsDef:         true,
			IsExported:    true,
		})
	}
	if langName == "cpp" {
		nextScope := scope
		if name != "" {
			nextScope = append(append([]string(nil), scope...), name)
		}
		walkCCpp(body, lang, src, langName, nextScope, true, out)
	}
}

func emitCCppEnum(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, langName string, scope []string, out *[]Symbol) {
	body := n.ChildByFieldName("body", lang)
	nameNode := n.ChildByFieldName("name", lang)
	if body == nil || nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Text(src))
	if name == "" {
		return
	}
	sLine, eLine := nodeLineRange(n)
	*out = append(*out, Symbol{
		Name:          name,
		QualifiedName: joinScope("::", scope, name),
		Kind:          "enum",
		Lang:          langName,
		StartLine:     sLine,
		EndLine:       eLine,
		Sig:           sliceBetween(src, n.StartByte(), body.StartByte()),
		IsDef:         true,
		IsExported:    true,
	})
}

func emitCCppTypedef(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, langName string, scope []string, out *[]Symbol) {
	// Also emit named inner struct/enum definitions if present inside typedef.
	if typeNode := n.ChildByFieldName("type", lang); typeNode != nil {
		switch typeNode.Type(lang) {
		case "struct_specifier", "union_specifier", "class_specifier":
			emitCCppAggregate(typeNode, lang, src, langName, scope, out)
		case "enum_specifier":
			emitCCppEnum(typeNode, lang, src, langName, scope, out)
		}
	}
	decl := n.ChildByFieldName("declarator", lang)
	if decl == nil {
		return
	}
	name := extractCTypeDeclaratorName(decl, lang, src)
	if name == "" {
		return
	}
	sLine, eLine := nodeLineRange(n)
	*out = append(*out, Symbol{
		Name:          name,
		QualifiedName: joinScope("::", scope, name),
		Kind:          "type",
		Lang:          langName,
		StartLine:     sLine,
		EndLine:       eLine,
		Sig:           firstLineOfNode(n, src),
		IsDef:         true,
		IsExported:    true,
	})
}

func extractCFunctionName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (name, qualPrefix string, ok bool) {
	if n == nil {
		return "", "", false
	}
	switch n.Type(lang) {
	case "identifier", "field_identifier", "destructor_name", "operator_name":
		return strings.TrimSpace(n.Text(src)), "", true
	case "qualified_identifier":
		raw := strings.TrimSpace(n.Text(src))
		if idx := strings.LastIndex(raw, "::"); idx >= 0 {
			return strings.TrimSpace(raw[idx+2:]), strings.TrimSpace(raw[:idx]), true
		}
		return raw, "", raw != ""
	case "function_declarator", "pointer_declarator", "reference_declarator",
		"attributed_declarator", "init_declarator", "parenthesized_declarator":
		if inner := n.ChildByFieldName("declarator", lang); inner != nil {
			return extractCFunctionName(inner, lang, src)
		}
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			if nm, qp, found := extractCFunctionName(ch, lang, src); found {
				return nm, qp, true
			}
		}
	}
	return "", "", false
}

func extractCTypeDeclaratorName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if n == nil {
		return ""
	}
	switch n.Type(lang) {
	case "type_identifier", "identifier":
		return strings.TrimSpace(n.Text(src))
	default:
		if inner := n.ChildByFieldName("declarator", lang); inner != nil {
			return extractCTypeDeclaratorName(inner, lang, src)
		}
		for i := 0; i < n.ChildCount(); i++ {
			ch := n.Child(i)
			if ch == nil || !ch.IsNamed() {
				continue
			}
			if nm := extractCTypeDeclaratorName(ch, lang, src); nm != "" {
				return nm
			}
		}
	}
	return ""
}

func containsNodeType(n *gotreesitter.Node, lang *gotreesitter.Language, target string) bool {
	if n == nil {
		return false
	}
	if n.Type(lang) == target {
		return true
	}
	for i := 0; i < n.ChildCount(); i++ {
		if containsNodeType(n.Child(i), lang, target) {
			return true
		}
	}
	return false
}

func cHasStaticKeyword(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil {
			continue
		}
		if ch.Type(lang) == "storage_class_specifier" && strings.TrimSpace(ch.Text(src)) == "static" {
			return true
		}
	}
	return false
}

// --- Rust ---

func walkRust(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, scope string, inImplOrTrait bool, out *[]Symbol) {
	if n == nil {
		return
	}
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "function_item":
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
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          "rust",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, ch.StartByte(), sigEnd),
				IsDef:         body != nil,
				IsExported:    rustHasVisibility(ch, lang),
			})

		case "function_signature_item":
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
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          "rust",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, ch.StartByte(), ch.EndByte()),
				IsDef:         false,
				IsExported:    true,
			})

		case "struct_item", "enum_item", "trait_item", "type_item", "const_item", "static_item", "macro_definition":
			nameNode := ch.ChildByFieldName("name", lang)
			if nameNode == nil {
				continue
			}
			name := strings.TrimSpace(nameNode.Text(src))
			if name == "" {
				continue
			}
			kind := rustKindForNodeType(ch.Type(lang))
			sigEnd := ch.EndByte()
			if body := ch.ChildByFieldName("body", lang); body != nil {
				sigEnd = body.StartByte()
			}
			sig := sliceBetween(src, ch.StartByte(), sigEnd)
			if ch.Type(lang) == "macro_definition" {
				sig = firstLineOfNode(ch, src)
			}
			qual := name
			if scope != "" {
				qual = scope + "::" + name
			}
			sLine, eLine := nodeLineRange(ch)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          "rust",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sig,
				IsDef:         true,
				IsExported:    rustHasVisibility(ch, lang),
			})
			if ch.Type(lang) == "trait_item" {
				if body := ch.ChildByFieldName("body", lang); body != nil {
					walkRust(body, lang, src, qual, true, out)
				}
			}

		case "impl_item":
			typeNode := ch.ChildByFieldName("type", lang)
			body := ch.ChildByFieldName("body", lang)
			if body == nil {
				continue
			}
			implScope := scope
			if typeNode != nil {
				base := rustBaseTypeName(typeNode, lang, src)
				if base != "" {
					if implScope != "" {
						implScope = implScope + "::" + base
					} else {
						implScope = base
					}
				}
			}
			walkRust(body, lang, src, implScope, true, out)

		case "mod_item":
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
			walkRust(body, lang, src, modScope, false, out)
		}
	}
}

func rustKindForNodeType(typ string) string {
	switch typ {
	case "struct_item":
		return "struct"
	case "enum_item":
		return "enum"
	case "trait_item":
		return "trait"
	case "type_item":
		return "type"
	case "const_item":
		return "const"
	case "static_item":
		return "var"
	case "macro_definition":
		return "macro"
	default:
		return "type"
	}
}

func rustHasVisibility(n *gotreesitter.Node, lang *gotreesitter.Language) bool {
	for i := 0; i < n.ChildCount(); i++ {
		if ch := n.Child(i); ch != nil && ch.Type(lang) == "visibility_modifier" {
			return true
		}
	}
	return false
}

func rustBaseTypeName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if n == nil {
		return ""
	}
	switch n.Type(lang) {
	case "type_identifier", "identifier":
		return strings.TrimSpace(n.Text(src))
	case "generic_type":
		if t := n.ChildByFieldName("type", lang); t != nil {
			return rustBaseTypeName(t, lang, src)
		}
	case "scoped_type_identifier":
		if nm := n.ChildByFieldName("name", lang); nm != nil {
			return strings.TrimSpace(nm.Text(src))
		}
	}
	raw := strings.TrimSpace(n.Text(src))
	if idx := strings.IndexByte(raw, '<'); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.TrimSpace(raw)
}

// --- Python ---

func walkPython(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, scope string, out *[]Symbol) {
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
		if ch.Type(lang) == "decorated_definition" {
			if inner := ch.ChildByFieldName("definition", lang); inner != nil {
				target = inner
			}
		}
		switch target.Type(lang) {
		case "if_statement", "elif_clause", "else_clause",
			"try_statement", "except_clause", "finally_clause", "block":
			walkPython(target, lang, src, scope, out)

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
			sLine, eLine := nodeLineRange(spanNode)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          "class",
				Lang:          "python",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, target.StartByte(), sigEnd),
				IsDef:         true,
				IsExported:    !strings.HasPrefix(name, "_"),
			})
			if body != nil {
				walkPython(body, lang, src, qual, out)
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
			sLine, eLine := nodeLineRange(spanNode)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          "python",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, target.StartByte(), sigEnd),
				IsDef:         true,
				IsExported:    !strings.HasPrefix(name, "_"),
			})
		}
	}
}

// --- TypeScript and JavaScript ---

func walkJSOrTS(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, langName, scope string, exported bool, out *[]Symbol) {
	if n == nil {
		return
	}
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
		case "export_statement":
			walkJSOrTS(ch, lang, src, langName, scope, true, out)

		case "ambient_declaration":
			walkJSOrTS(ch, lang, src, langName, scope, exported, out)

		case "function_declaration", "generator_function_declaration":
			emitJSTSFunc(ch, lang, src, langName, scope, true, exported, out)

		case "function_signature":
			emitJSTSFunc(ch, lang, src, langName, scope, false, exported, out)

		case "class_declaration", "abstract_class_declaration":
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
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          "class",
				Lang:          langName,
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, ch.StartByte(), sigEnd),
				IsDef:         true,
				IsExported:    exported,
			})
			if body != nil {
				walkJSOrTS(body, lang, src, langName, qual, exported, out)
			}

		case "method_definition", "method_signature", "abstract_method_signature":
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
			isDef := ch.Type(lang) == "method_definition" && body != nil
			sLine, eLine := nodeLineRange(ch)
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          "method",
				Lang:          langName,
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, ch.StartByte(), sigEnd),
				IsDef:         isDef,
				IsExported:    exported && !strings.HasPrefix(name, "#") && !strings.HasPrefix(name, "_"),
			})

		case "interface_declaration", "type_alias_declaration", "enum_declaration":
			nameNode := ch.ChildByFieldName("name", lang)
			if nameNode == nil {
				continue
			}
			name := strings.TrimSpace(nameNode.Text(src))
			if name == "" {
				continue
			}
			kind := "type"
			switch ch.Type(lang) {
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
			if ch.Type(lang) == "type_alias_declaration" {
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
			if ch.Type(lang) == "interface_declaration" && body != nil {
				walkJSOrTS(body, lang, src, langName, qual, exported, out)
			}

		case "lexical_declaration", "variable_declaration":
			if scope != "" {
				continue
			}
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
				vt := valNode.Type(lang)
				if vt != "arrow_function" && vt != "function_expression" && vt != "function" {
					continue
				}
				name := strings.TrimSpace(nameNode.Text(src))
				if name == "" {
					continue
				}
				sigEnd := valNode.EndByte()
				if body := valNode.ChildByFieldName("body", lang); body != nil {
					sigEnd = body.StartByte()
				}
				sLine, eLine := nodeLineRange(decl)
				*out = append(*out, Symbol{
					Name:          name,
					QualifiedName: name,
					Kind:          "func",
					Lang:          langName,
					StartLine:     sLine,
					EndLine:       eLine,
					Sig:           sliceBetween(src, decl.StartByte(), sigEnd),
					IsDef:         true,
					IsExported:    exported,
				})
			}
		}
	}
}

func emitJSTSFunc(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, langName, scope string, isDef, exported bool, out *[]Symbol) {
	nameNode := n.ChildByFieldName("name", lang)
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Text(src))
	if name == "" {
		return
	}
	qual := name
	if scope != "" {
		qual = scope + "." + name
	}
	sigEnd := n.EndByte()
	if body := n.ChildByFieldName("body", lang); body != nil {
		sigEnd = body.StartByte()
	}
	sLine, eLine := nodeLineRange(n)
	*out = append(*out, Symbol{
		Name:          name,
		QualifiedName: qual,
		Kind:          "func",
		Lang:          langName,
		StartLine:     sLine,
		EndLine:       eLine,
		Sig:           sliceBetween(src, n.StartByte(), sigEnd),
		IsDef:         isDef,
		IsExported:    exported,
	})
}

// --- Java ---

func walkJava(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, scope string, out *[]Symbol) {
	if n == nil {
		return
	}
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch == nil || !ch.IsNamed() {
			continue
		}
		switch ch.Type(lang) {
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
			switch ch.Type(lang) {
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
				IsExported:    javaIsPublic(ch, lang, src),
			})
			if body != nil {
				walkJava(body, lang, src, qual, out)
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
			*out = append(*out, Symbol{
				Name:          name,
				QualifiedName: qual,
				Kind:          "method",
				Lang:          "java",
				StartLine:     sLine,
				EndLine:       eLine,
				Sig:           sliceBetween(src, ch.StartByte(), sigEnd),
				IsDef:         body != nil,
				IsExported:    javaIsPublic(ch, lang, src),
			})
		}
	}
}

func javaIsPublic(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	for i := 0; i < n.ChildCount(); i++ {
		ch := n.Child(i)
		if ch != nil && ch.Type(lang) == "modifiers" {
			return strings.Contains(ch.Text(src), "public")
		}
	}
	return false
}

func joinScope(sep string, scope []string, name string) string {
	if len(scope) == 0 {
		return name
	}
	return strings.Join(scope, sep) + sep + name
}
