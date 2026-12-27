package autoreview

import (
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
)

// LanguageTier classifies the code-review analysis depth available for a language.
type LanguageTier string

const (
	// LanguageTier1Full provides AST + call graph analysis plus optional
	// compile/vet and type-checking pre-passes alongside multi-pass LLM review.
	LanguageTier1Full LanguageTier = "tier1_full"

	// LanguageTier0AST provides Tree-sitter AST + call graph analysis and
	// multi-pass LLM review; compiler/vet pre-passes are not yet implemented.
	LanguageTier0AST LanguageTier = "tier0_ast"

	// LanguageTierLexicalOnly provides lexical text/diff search and LLM review
	// without AST, call graph, or compiler/vet pre-passes.
	LanguageTierLexicalOnly LanguageTier = "lexical_only"
)

const languageSupportIssueBaseURL = "https://github.com/tree-db/treedb-repo-mcp/issues/new"

// LanguageCapability describes the normalized language, review tier, and
// active vs. unavailable capabilities for a programming language.
type LanguageCapability struct {
	Language                string       `json:"language"`
	Tier                    LanguageTier `json:"tier"`
	DisplayName             string       `json:"display_name,omitempty"`
	ActiveCapabilities      []string     `json:"active_capabilities,omitempty"`
	UnavailableCapabilities []string     `json:"unavailable_capabilities,omitempty"`
}

// ChangedFileLines records the path and changed line count for a PR file.
type ChangedFileLines struct {
	Path         string `json:"path"`
	ChangedLines int    `json:"changed_lines"`
}

var (
	tier1FullActive = []string{
		"AST symbol extraction",
		"Call graph analysis",
		"Optional compile/vet and go/types pre-pass",
		"Multi-pass LLM review",
	}

	tier0ASTActive = []string{
		"Tree-sitter AST symbol extraction",
		"Call graph analysis",
		"Multi-pass LLM review",
	}
	tier0ASTUnavailable = []string{
		"Compiler/vet static-analysis pre-pass",
	}

	lexicalOnlyActive = []string{
		"Lexical text/diff search",
		"LLM code review",
	}
	lexicalOnlyUnavailable = []string{
		"AST symbol extraction",
		"Call graph analysis",
		"Compiler/vet static-analysis pre-pass",
	}
)

var languageDisplayNames = map[string]string{
	"go":         "Go",
	"c":          "C",
	"cpp":        "C++",
	"rust":       "Rust",
	"typescript": "TypeScript",
	"javascript": "JavaScript",
	"python":     "Python",
	"java":       "Java",
	"ruby":       "Ruby",
	"swift":      "Swift",
	"kotlin":     "Kotlin",
	"shell":      "Shell",
	"csharp":     "C#",
	"php":        "PHP",
	"scala":      "Scala",
	"zig":        "Zig",
	"lua":        "Lua",
	"perl":       "Perl",
	"r":          "R",
	"sql":        "SQL",
	"elixir":     "Elixir",
	"erlang":     "Erlang",
	"haskell":    "Haskell",
	"ocaml":      "OCaml",
	"dart":       "Dart",
	"objc":       "Objective-C",
	"protobuf":   "Protocol Buffers",
	"terraform":  "Terraform",
	"vue":        "Vue",
	"svelte":     "Svelte",
	"css":        "CSS",
	"html":       "HTML",
}

// normalizeLanguage trims, lowercases, and resolves common language aliases to
// canonical identifiers matching internal/ingest/symbols conventions.
func normalizeLanguage(lang string) string {
	s := strings.ToLower(strings.TrimSpace(lang))
	if s == "" {
		return ""
	}
	switch s {
	case "go", "golang":
		return "go"
	case "c":
		return "c"
	case "cpp", "c++", "cc", "cxx", "hpp", "hh", "hxx":
		return "cpp"
	case "rust", "rs":
		return "rust"
	case "typescript", "ts", "tsx", "mts", "cts":
		return "typescript"
	case "javascript", "js", "jsx", "mjs", "cjs":
		return "javascript"
	case "python", "py", "pyi", "pyw":
		return "python"
	case "java":
		return "java"
	case "ruby", "rb":
		return "ruby"
	case "swift":
		return "swift"
	case "kotlin", "kt", "kts":
		return "kotlin"
	case "scala", "sc":
		return "scala"
	case "shell", "sh", "bash", "zsh", "fish":
		return "shell"
	case "c#", "cs", "csharp":
		return "csharp"
	case "objective-c", "objc":
		return "objc"
	default:
		return s
	}
}

// codeLanguageFromPath maps a file path to a normalized programming language.
// Documentation, metadata, lockfiles, data files, and unrecognized extensions
// return "".
func codeLanguageFromPath(filePath string) string {
	p := strings.ReplaceAll(strings.TrimSpace(filePath), "\\", "/")
	if p == "" {
		return ""
	}
	base := strings.ToLower(path.Base(p))
	switch base {
	case "license", "copying", "notice", "authors", "changelog", "contributing", "readme", "codeowners":
		return ""
	}
	if strings.HasPrefix(base, "license.") || strings.HasPrefix(base, "readme.") {
		return ""
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".go":
		return "go"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp", ".hh", ".hxx":
		return "cpp"
	case ".rs":
		return "rust"
	case ".ts", ".tsx", ".mts", ".cts":
		return "typescript"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".py", ".pyi", ".pyw":
		return "python"
	case ".java":
		return "java"
	case ".rb", ".rake", ".gemspec":
		return "ruby"
	case ".swift":
		return "swift"
	case ".kt", ".kts":
		return "kotlin"
	case ".sh", ".bash", ".zsh", ".fish":
		return "shell"
	case ".cs":
		return "csharp"
	case ".php":
		return "php"
	case ".scala", ".sc":
		return "scala"
	case ".zig":
		return "zig"
	case ".lua":
		return "lua"
	case ".pl", ".pm":
		return "perl"
	case ".r":
		return "r"
	case ".sql":
		return "sql"
	case ".ex", ".exs":
		return "elixir"
	case ".erl", ".hrl":
		return "erlang"
	case ".hs":
		return "haskell"
	case ".ml", ".mli":
		return "ocaml"
	case ".dart":
		return "dart"
	case ".m", ".mm":
		return "objc"
	case ".proto":
		return "protobuf"
	case ".tf", ".tfvars":
		return "terraform"
	case ".vue":
		return "vue"
	case ".svelte":
		return "svelte"
	case ".css", ".scss", ".sass", ".less":
		return "css"
	case ".html", ".htm":
		return "html"
	default:
		return ""
	}
}

// LookupLanguageCapability returns the capability classification for lang.
// Input is normalized case-insensitively with common aliases resolved (e.g.,
// "c++" -> "cpp", "ts" -> "typescript", "js" -> "javascript", "py" -> "python",
// "golang" -> "go"). An empty or whitespace-only lang returns a zero value.
// Returned capability slices are fresh copies safe for caller mutation.
func LookupLanguageCapability(lang string) LanguageCapability {
	norm := normalizeLanguage(lang)
	if norm == "" {
		return LanguageCapability{}
	}
	display := languageDisplayNames[norm]
	if display == "" {
		display = norm
	}

	switch norm {
	case "go":
		return LanguageCapability{
			Language:           norm,
			Tier:               LanguageTier1Full,
			DisplayName:        display,
			ActiveCapabilities: slices.Clone(tier1FullActive),
		}
	case "c", "cpp", "rust", "typescript", "javascript", "python", "java",
		"csharp", "kotlin", "swift", "ruby", "php", "scala":
		return LanguageCapability{
			Language:                norm,
			Tier:                    LanguageTier0AST,
			DisplayName:             display,
			ActiveCapabilities:      slices.Clone(tier0ASTActive),
			UnavailableCapabilities: slices.Clone(tier0ASTUnavailable),
		}
	default:
		return LanguageCapability{
			Language:                norm,
			Tier:                    LanguageTierLexicalOnly,
			DisplayName:             display,
			ActiveCapabilities:      slices.Clone(lexicalOnlyActive),
			UnavailableCapabilities: slices.Clone(lexicalOnlyUnavailable),
		}
	}
}

// DetectPrimaryPRLanguage returns the normalized primary programming language
// changed in a PR weighted by positive non-doc changed lines. Documentation and
// non-code files are ignored. Ties break deterministically in lexical order.
// Returns "" for docs-only PRs or when no code file has positive changed lines.
func DetectPrimaryPRLanguage(files []ChangedFileLines) string {
	if len(files) == 0 {
		return ""
	}
	totals := make(map[string]int, len(files))
	for _, f := range files {
		if f.ChangedLines <= 0 {
			continue
		}
		lang := codeLanguageFromPath(f.Path)
		if lang == "" {
			continue
		}
		totals[lang] += f.ChangedLines
	}
	if len(totals) == 0 {
		return ""
	}

	var bestLang string
	var bestLines int
	for lang, lines := range totals {
		if lines > bestLines || (lines == bestLines && lang < bestLang) {
			bestLang = lang
			bestLines = lines
		}
	}
	return bestLang
}

// FormatDeveloperPreviewNotice builds a concise Markdown Developer Preview
// notice when lang is below LanguageTier1Full. It returns "" for Go (tier1_full)
// and empty/docs-only inputs.
func FormatDeveloperPreviewNotice(lang string) string {
	cap := LookupLanguageCapability(lang)
	if cap.Language == "" || cap.Tier == LanguageTier1Full {
		return ""
	}

	issueURL := buildLanguageSupportIssueURL(cap.Language)
	label := fmt.Sprintf("`%s`", cap.Language)
	if cap.DisplayName != "" && !strings.EqualFold(cap.DisplayName, cap.Language) {
		label = fmt.Sprintf("**%s** (`%s`)", cap.DisplayName, cap.Language)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "> **TreeDB Code Review — Developer Preview** (`%s` / `%s`)\n", cap.Language, cap.Tier)
	b.WriteString(">\n")
	fmt.Fprintf(&b, "> Detected primary language: %s (tier: `%s`).\n", label, cap.Tier)
	fmt.Fprintf(&b, "> - **Active:** %s\n", strings.Join(cap.ActiveCapabilities, ", "))
	fmt.Fprintf(&b, "> - **Not yet available:** %s\n", strings.Join(cap.UnavailableCapabilities, ", "))
	b.WriteString(">\n")
	fmt.Fprintf(&b, "> Want full static-analysis support for `%s`? [Request `%s` code review toolchain support](%s).",
		cap.Language, cap.Language, issueURL)
	return b.String()
}

func buildLanguageSupportIssueURL(lang string) string {
	u, err := url.Parse(languageSupportIssueBaseURL)
	if err != nil {
		return languageSupportIssueBaseURL
	}
	q := u.Query()
	q.Set("labels", "enhancement")
	q.Set("title", fmt.Sprintf("Language support request: %s code review toolchain", lang))
	u.RawQuery = q.Encode()
	return u.String()
}
