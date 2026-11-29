package symbols

import (
	"path/filepath"
	"sort"
	"strings"
)

// SymbolsVersion is stored on RepoFileMeta so incremental SyncRepo detects
// pre-#57 or outdated symbol extractions and backfills repo_symbols cleanly.
const SymbolsVersion = "v1"

// MaxSourceBytes caps per-file AST parsing to avoid spending excessive CPU or
// memory on giant generated/minified source blobs.
const MaxSourceBytes = 1 << 20

const maxSigRunes = 240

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

// SupportedLang reports whether lang (or the extension of path) has an AST
// symbol extractor enabled.
func SupportedLang(lang, path string) bool {
	return normalizeLang(lang, path) != ""
}

// Extract parses src using the pure-Go AST extractor for lang (falling back to
// path's extension when lang is empty) and returns deterministically ordered,
// deduplicated symbols. Unsupported, empty, or oversized inputs return (nil, nil).
func Extract(lang, path string, src []byte) ([]Symbol, error) {
	if len(src) == 0 || len(src) > MaxSourceBytes {
		return nil, nil
	}
	norm := normalizeLang(lang, path)
	if norm == "" {
		return nil, nil
	}

	var syms []Symbol
	var err error
	switch norm {
	case "go":
		syms, err = extractGo(path, src)
	case "c", "cpp", "rust", "python", "typescript", "javascript", "java":
		syms, err = extractTreeSitter(norm, path, src)
	default:
		return nil, nil
	}
	if err != nil && len(syms) == 0 {
		return nil, err
	}
	return finalizeSymbols(norm, syms), nil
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
	case "python", "py":
		return "python"
	case "typescript", "ts", "tsx":
		return "typescript"
	case "javascript", "js", "jsx", "mjs", "cjs":
		return "javascript"
	case "java":
		return "java"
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
	case ".py":
		return "python"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".java":
		return "java"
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
