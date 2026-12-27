package symbols

import (
	"path/filepath"
	"sort"
	"strings"
)

// SymbolsVersion is stored on RepoFileMeta so incremental SyncRepo detects
// pre-#57 or outdated symbol extractions and backfills repo_symbols cleanly.
const SymbolsVersion = "v1"

// EdgesVersion is stored on RepoFileMeta so incremental SyncRepo detects
// outdated or missing AST call-graph extractions and backfills native TreeDB
// adjacency edges cleanly.
const EdgesVersion = "v5"

const (
	pythonSymbolsVersion = "v2-py"
	pythonEdgesVersion   = "v6-py"
	jstsSymbolsVersion   = "v2-jsts"
	jstsEdgesVersion     = "v6-jsts"
	rustSymbolsVersion   = "v2-rs"
	rustEdgesVersion     = "v6-rs"
	javaSymbolsVersion   = "v2-java"
	javaEdgesVersion     = "v6-java"
	ccppSymbolsVersion     = "v2-ccpp"
	ccppEdgesVersion       = "v6-ccpp"
	polyglotSymbolsVersion = "v2-poly"
	polyglotEdgesVersion   = "v6-poly"
)

// SymbolsVersionForLang returns the symbol extractor version for (lang, path),
// allowing language-specific upgrades to backfill only affected files without
// triggering full-repo re-extraction for untouched languages.
func SymbolsVersionForLang(lang, path string) string {
	switch normalizeLang(lang, path) {
	case "python":
		return pythonSymbolsVersion
	case "typescript", "javascript", "vue":
		return jstsSymbolsVersion
	case "rust":
		return rustSymbolsVersion
	case "java":
		return javaSymbolsVersion
	case "c", "cpp":
		return ccppSymbolsVersion
	case "csharp", "kotlin", "swift", "ruby", "php", "scala":
		return polyglotSymbolsVersion
	default:
		return SymbolsVersion
	}
}

// EdgesVersionForLang returns the call-graph edge extractor version for (lang, path).
func EdgesVersionForLang(lang, path string) string {
	switch normalizeLang(lang, path) {
	case "python":
		return pythonEdgesVersion
	case "typescript", "javascript", "vue":
		return jstsEdgesVersion
	case "rust":
		return rustEdgesVersion
	case "java":
		return javaEdgesVersion
	case "c", "cpp":
		return ccppEdgesVersion
	case "csharp", "kotlin", "swift", "ruby", "php", "scala":
		return polyglotEdgesVersion
	default:
		return EdgesVersion
	}
}

// MaxSourceBytes caps per-file AST parsing to avoid spending excessive CPU or
// memory on giant generated/minified source blobs.
const MaxSourceBytes = 1 << 20

const (
	maxSigRunes     = 240
	maxSnippetRunes = 160
	maxEdgesPerFile = 2000
)

// Symbol represents a single AST-extracted declaration or definition in a source file.
type Symbol struct {
	Name          string `json:"name"`
	QualifiedName string `json:"qualified_name"`
	Kind          string `json:"kind"` // func, method, struct, interface, class, trait, enum, type, const, var, macro
	Lang          string `json:"lang"`
	StartLine     int    `json:"start_line"` // 1-based inclusive
	EndLine       int    `json:"end_line"`   // 1-based inclusive
	Sig           string `json:"sig"`
	IsDef         bool   `json:"is_def"`
	IsExported    bool   `json:"is_exported"`
}

// Edge represents a single AST-extracted call or import edge inside a source file.
type Edge struct {
	CallerName          string `json:"caller_name"`
	CallerQualifiedName string `json:"caller_qualified_name"`
	CallerKind          string `json:"caller_kind"` // func, method, file
	CallerStartLine     int    `json:"caller_start_line"`
	CallerEndLine       int    `json:"caller_end_line"`
	CalleeName          string `json:"callee_name"`
	CalleeQualifiedName string `json:"callee_qualified_name"`
	Kind                string `json:"kind"` // "calls" or "imports"
	Lang                string `json:"lang"`
	Line                int    `json:"line"` // 1-based inclusive
	Snippet             string `json:"snippet,omitempty"`
}

// SupportedLang reports whether lang (or the extension of path) has an AST
// symbol extractor enabled.
func SupportedLang(lang, path string) bool {
	return normalizeLang(lang, path) != ""
}

// Extract parses src using the pure-Go AST extractor for lang (falling back to
// path's extension when lang is empty) and returns deterministically ordered,
// deduplicated symbols. Unsupported, empty, or oversized inputs return (nil, nil).
func Extract(lang, path string, src []byte) ([]Symbol, error) {
	syms, _, err := ExtractWithEdges(lang, path, src)
	return syms, err
}

// ExtractWithEdges parses src in a single AST pass and returns both
// deterministically ordered symbols and call/import edges.
func ExtractWithEdges(lang, path string, src []byte) ([]Symbol, []Edge, error) {
	if len(src) == 0 || len(src) > MaxSourceBytes {
		return nil, nil, nil
	}
	norm := normalizeLang(lang, path)
	if norm == "" {
		return nil, nil, nil
	}

	var syms []Symbol
	var edges []Edge
	var err error
	switch norm {
	case "go":
		syms, edges, err = extractGoWithEdges(path, src)
	case "python":
		syms, edges, err = extractPythonWithEdges(path, src)
	case "typescript", "javascript":
		syms, edges, err = extractJSTSWithEdges(norm, path, src)
	case "rust":
		syms, edges, err = extractRustWithEdges(path, src)
	case "java":
		syms, edges, err = extractJavaWithEdges(path, src)
	case "c", "cpp":
		syms, edges, err = extractCCppWithEdges(norm, path, src)
	case "csharp", "kotlin", "swift", "ruby", "php", "scala":
		syms, edges, err = extractPolyglotWithEdges(norm, path, src)
	case "vue":
		syms, edges, err = extractVueWithEdges(path, src)
	default:
		return nil, nil, nil
	}
	if err != nil && len(syms) == 0 && len(edges) == 0 {
		return nil, nil, err
	}
	return finalizeSymbols(norm, syms), finalizeEdges(norm, edges), nil
}

func normalizeLang(lang, path string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "go", "golang":
		return "go"
	case "c":
		return "c"
	case "cpp", "c++", "cc", "cxx", "hpp":
		return "cpp"
	case "rust", "rs":
		return "rust"
	case "python", "py", "pyi", "pyw":
		return "python"
	case "typescript", "ts", "tsx", "mts", "cts":
		return "typescript"
	case "javascript", "js", "jsx", "mjs", "cjs":
		return "javascript"
	case "java":
		return "java"
	case "csharp", "c#", "cs":
		return "csharp"
	case "kotlin", "kt", "kts":
		return "kotlin"
	case "swift":
		return "swift"
	case "ruby", "rb":
		return "ruby"
	case "php":
		return "php"
	case "scala", "sc":
		return "scala"
	case "vue":
		return "vue"
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return "go"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp", ".hh", ".hxx":
		return "cpp"
	case ".rs":
		return "rust"
	case ".py", ".pyi", ".pyw":
		return "python"
	case ".ts", ".tsx", ".mts", ".cts":
		return "typescript"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".java":
		return "java"
	case ".cs":
		return "csharp"
	case ".kt", ".kts":
		return "kotlin"
	case ".swift":
		return "swift"
	case ".rb", ".rake", ".gemspec":
		return "ruby"
	case ".php":
		return "php"
	case ".scala", ".sc":
		return "scala"
	case ".vue":
		return "vue"
	default:
		return ""
	}
}

func compactSig(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	s = strings.Join(fields, " ")
	s = strings.TrimRight(s, " {;:")
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) > maxSigRunes {
		return strings.TrimSpace(string(runes[:maxSigRunes]))
	}
	return s
}

func finalizeSymbols(lang string, syms []Symbol) []Symbol {
	if len(syms) == 0 {
		return nil
	}
	type dedupKey struct {
		name      string
		qualified string
		kind      string
		startLine int
		isDef     bool
	}
	seen := make(map[dedupKey]struct{}, len(syms))
	out := make([]Symbol, 0, len(syms))
	for _, s := range syms {
		s.Name = strings.TrimSpace(s.Name)
		if s.Name == "" || s.Name == "_" {
			continue
		}
		if s.QualifiedName == "" {
			s.QualifiedName = s.Name
		}
		s.Lang = lang
		if s.StartLine < 1 {
			s.StartLine = 1
		}
		if s.EndLine < s.StartLine {
			s.EndLine = s.StartLine
		}
		s.Sig = compactSig(s.Sig)
		k := dedupKey{
			name:      s.Name,
			qualified: s.QualifiedName,
			kind:      s.Kind,
			startLine: s.StartLine,
			isDef:     s.IsDef,
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartLine != out[j].StartLine {
			return out[i].StartLine < out[j].StartLine
		}
		if out[i].EndLine != out[j].EndLine {
			return out[i].EndLine < out[j].EndLine
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].QualifiedName < out[j].QualifiedName
	})
	return out
}

func compactSnippet(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		s = s[:nl]
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	s = strings.Join(fields, " ")
	runes := []rune(s)
	if len(runes) > maxSnippetRunes {
		return strings.TrimSpace(string(runes[:maxSnippetRunes]))
	}
	return s
}

func finalizeEdges(lang string, edges []Edge) []Edge {
	if len(edges) == 0 {
		return nil
	}
	type dedupKey struct {
		callerQual string
		calleeName string
		calleeQual string
		kind       string
		line       int
	}
	seen := make(map[dedupKey]struct{}, len(edges))
	out := make([]Edge, 0, min(len(edges), maxEdgesPerFile))
	for _, e := range edges {
		e.CallerName = strings.TrimSpace(e.CallerName)
		e.CalleeName = strings.TrimSpace(e.CalleeName)
		if e.CallerName == "" || e.CalleeName == "" || e.CalleeName == "_" {
			continue
		}
		if e.CallerQualifiedName == "" {
			e.CallerQualifiedName = e.CallerName
		}
		if e.CalleeQualifiedName == "" {
			e.CalleeQualifiedName = e.CalleeName
		}
		if e.Kind == "" {
			e.Kind = "calls"
		}
		e.Lang = lang
		if e.Line < 1 {
			e.Line = 1
		}
		if e.CallerStartLine < 1 {
			e.CallerStartLine = e.Line
		}
		if e.CallerEndLine < e.CallerStartLine {
			e.CallerEndLine = e.CallerStartLine
		}
		e.Snippet = compactSnippet(e.Snippet)
		k := dedupKey{
			callerQual: e.CallerQualifiedName,
			calleeName: e.CalleeName,
			calleeQual: e.CalleeQualifiedName,
			kind:       e.Kind,
			line:       e.Line,
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, e)
		if len(out) >= maxEdgesPerFile {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].CallerQualifiedName != out[j].CallerQualifiedName {
			return out[i].CallerQualifiedName < out[j].CallerQualifiedName
		}
		if out[i].CalleeQualifiedName != out[j].CalleeQualifiedName {
			return out[i].CalleeQualifiedName < out[j].CalleeQualifiedName
		}
		return out[i].CalleeName < out[j].CalleeName
	})
	return out
}
