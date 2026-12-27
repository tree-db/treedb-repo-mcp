package autoreview

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestLanguageCapabilities_NoticeForCppAndSilentForGo(t *testing.T) {
	t.Run("tier classification and aliases", func(t *testing.T) {
		cases := []struct {
			input    string
			wantLang string
			wantTier LanguageTier
		}{
			{input: "go", wantLang: "go", wantTier: LanguageTier1Full},
			{input: "Go", wantLang: "go", wantTier: LanguageTier1Full},
			{input: "golang", wantLang: "go", wantTier: LanguageTier1Full},
			{input: "c", wantLang: "c", wantTier: LanguageTier0AST},
			{input: "cpp", wantLang: "cpp", wantTier: LanguageTier0AST},
			{input: "c++", wantLang: "cpp", wantTier: LanguageTier0AST},
			{input: "C++", wantLang: "cpp", wantTier: LanguageTier0AST},
			{input: "cc", wantLang: "cpp", wantTier: LanguageTier0AST},
			{input: "rust", wantLang: "rust", wantTier: LanguageTier0AST},
			{input: "rs", wantLang: "rust", wantTier: LanguageTier0AST},
			{input: "typescript", wantLang: "typescript", wantTier: LanguageTier0AST},
			{input: "ts", wantLang: "typescript", wantTier: LanguageTier0AST},
			{input: "tsx", wantLang: "typescript", wantTier: LanguageTier0AST},
			{input: "javascript", wantLang: "javascript", wantTier: LanguageTier0AST},
			{input: "js", wantLang: "javascript", wantTier: LanguageTier0AST},
			{input: "python", wantLang: "python", wantTier: LanguageTier0AST},
			{input: "py", wantLang: "python", wantTier: LanguageTier0AST},
			{input: "java", wantLang: "java", wantTier: LanguageTier0AST},
			{input: "ruby", wantLang: "ruby", wantTier: LanguageTier0AST},
			{input: "rb", wantLang: "ruby", wantTier: LanguageTier0AST},
			{input: "Swift", wantLang: "swift", wantTier: LanguageTier0AST},
			{input: "Kotlin", wantLang: "kotlin", wantTier: LanguageTier0AST},
			{input: "csharp", wantLang: "csharp", wantTier: LanguageTier0AST},
			{input: "php", wantLang: "php", wantTier: LanguageTier0AST},
			{input: "scala", wantLang: "scala", wantTier: LanguageTier0AST},
			{input: "shell", wantLang: "shell", wantTier: LanguageTierLexicalOnly},
			{input: "sh", wantLang: "shell", wantTier: LanguageTierLexicalOnly},
			{input: "bash", wantLang: "shell", wantTier: LanguageTierLexicalOnly},
			{input: "   ", wantLang: "", wantTier: ""},
		}

		for _, tc := range cases {
			got := LookupLanguageCapability(tc.input)
			if got.Language != tc.wantLang || got.Tier != tc.wantTier {
				t.Errorf("LookupLanguageCapability(%q) = {Language:%q Tier:%q}, want {Language:%q Tier:%q}",
					tc.input, got.Language, got.Tier, tc.wantLang, tc.wantTier)
			}
			if tc.wantLang == "" {
				continue
			}
			if len(got.ActiveCapabilities) == 0 {
				t.Errorf("LookupLanguageCapability(%q): expected non-empty ActiveCapabilities", tc.input)
			}
			if tc.wantTier == LanguageTier1Full && len(got.UnavailableCapabilities) != 0 {
				t.Errorf("LookupLanguageCapability(%q): expected no UnavailableCapabilities for tier1_full, got %v",
					tc.input, got.UnavailableCapabilities)
			}
			if tc.wantTier != LanguageTier1Full && len(got.UnavailableCapabilities) == 0 {
				t.Errorf("LookupLanguageCapability(%q): expected UnavailableCapabilities for %s",
					tc.input, tc.wantTier)
			}
		}

		// Returned slices must be isolated copies.
		c1 := LookupLanguageCapability("cpp")
		orig := c1.ActiveCapabilities[0]
		c1.ActiveCapabilities[0] = "mutated"
		c2 := LookupLanguageCapability("cpp")
		if c2.ActiveCapabilities[0] != orig {
			t.Fatalf("LookupLanguageCapability returned aliased slice: got %q, want %q", c2.ActiveCapabilities[0], orig)
		}
	})

	t.Run("silent for go and docs-only", func(t *testing.T) {
		for _, lang := range []string{"", "   ", "go", "Go", "golang"} {
			if got := FormatDeveloperPreviewNotice(lang); got != "" {
				t.Errorf("FormatDeveloperPreviewNotice(%q) = %q, want empty", lang, got)
			}
		}

		docsOnly := []ChangedFileLines{
			{Path: "README.md", ChangedLines: 120},
			{Path: "docs/architecture.rst", ChangedLines: 80},
			{Path: "CHANGELOG.txt", ChangedLines: 40},
			{Path: "LICENSE", ChangedLines: 20},
			{Path: "assets/diagram.png", ChangedLines: 1},
		}
		if lang := DetectPrimaryPRLanguage(docsOnly); lang != "" {
			t.Fatalf("DetectPrimaryPRLanguage(docsOnly) = %q, want empty", lang)
		}
		if notice := FormatDeveloperPreviewNotice(DetectPrimaryPRLanguage(docsOnly)); notice != "" {
			t.Fatalf("expected empty notice for docs-only PR, got %q", notice)
		}
	})

	t.Run("notice content and URL escaping for non-tier1 languages", func(t *testing.T) {
		cases := []struct {
			input       string
			wantLang    string
			wantTier    LanguageTier
			wantActive  string
			wantMissing string
		}{
			{
				input:       "c++",
				wantLang:    "cpp",
				wantTier:    LanguageTier0AST,
				wantActive:  "Tree-sitter AST",
				wantMissing: "Compiler/vet",
			},
			{
				input:       "Ruby",
				wantLang:    "ruby",
				wantTier:    LanguageTier0AST,
				wantActive:  "Tree-sitter AST",
				wantMissing: "Compiler/vet",
			},
			{
				input:       "swift",
				wantLang:    "swift",
				wantTier:    LanguageTier0AST,
				wantActive:  "Tree-sitter AST",
				wantMissing: "Compiler/vet",
			},
			{
				input:       "kotlin",
				wantLang:    "kotlin",
				wantTier:    LanguageTier0AST,
				wantActive:  "Tree-sitter AST",
				wantMissing: "Compiler/vet",
			},
			{
				input:       "sh",
				wantLang:    "shell",
				wantTier:    LanguageTierLexicalOnly,
				wantActive:  "Lexical",
				wantMissing: "Call graph",
			},
			{
				input:       "c# & f#",
				wantLang:    "c# & f#",
				wantTier:    LanguageTierLexicalOnly,
				wantActive:  "Lexical",
				wantMissing: "AST symbol extraction",
			},
		}

		for _, tc := range cases {
			notice := FormatDeveloperPreviewNotice(tc.input)
			if notice == "" {
				t.Fatalf("FormatDeveloperPreviewNotice(%q) returned empty string", tc.input)
			}
			for _, substr := range []string{
				"TreeDB Code Review",
				"Developer Preview",
				tc.wantLang,
				string(tc.wantTier),
				tc.wantActive,
				tc.wantMissing,
			} {
				if !strings.Contains(notice, substr) {
					t.Errorf("notice for %q missing %q:\n%s", tc.input, substr, notice)
				}
			}

			expectedIssueURL := (&url.URL{
				Scheme: "https",
				Host:   "github.com",
				Path:   "/tree-db/treedb-repo-mcp/issues/new",
				RawQuery: url.Values{
					"labels": []string{"enhancement"},
					"title":  []string{"Language support request: " + tc.wantLang + " code review toolchain"},
				}.Encode(),
			}).String()
			if !strings.Contains(notice, expectedIssueURL) {
				t.Errorf("notice for %q missing escaped issue URL %q:\n%s", tc.input, expectedIssueURL, notice)
			}
		}
	})

	t.Run("mixed-language weighting by non-doc changed lines", func(t *testing.T) {
		mixedCppHeavy := []ChangedFileLines{
			{Path: "README.md", ChangedLines: 500},
			{Path: "docs/design.md", ChangedLines: 300},
			{Path: "package-lock.json", ChangedLines: 1000},
			{Path: "cmd/tool/main.go", ChangedLines: 12},
			{Path: "engine/core.cpp", ChangedLines: 30},
			{Path: "engine/util.cc", ChangedLines: 25},
		}
		if got := DetectPrimaryPRLanguage(mixedCppHeavy); got != "cpp" {
			t.Fatalf("DetectPrimaryPRLanguage(mixedCppHeavy) = %q, want %q", got, "cpp")
		}
		if notice := FormatDeveloperPreviewNotice(DetectPrimaryPRLanguage(mixedCppHeavy)); notice == "" {
			t.Fatal("expected Developer Preview notice when cpp dominates changed non-doc lines")
		}

		mixedGoHeavy := []ChangedFileLines{
			{Path: "README.md", ChangedLines: 400},
			{Path: "internal/server/handler.go", ChangedLines: 45},
			{Path: "internal/server/handler_test.go", ChangedLines: 20},
			{Path: "scripts/helper.py", ChangedLines: 15},
		}
		if got := DetectPrimaryPRLanguage(mixedGoHeavy); got != "go" {
			t.Fatalf("DetectPrimaryPRLanguage(mixedGoHeavy) = %q, want %q", got, "go")
		}
		if notice := FormatDeveloperPreviewNotice(DetectPrimaryPRLanguage(mixedGoHeavy)); notice != "" {
			t.Fatalf("expected silent notice when go dominates changed non-doc lines, got %q", notice)
		}

		// Zero/negative counts are ignored.
		zeroLines := []ChangedFileLines{
			{Path: "engine/core.cpp", ChangedLines: 0},
			{Path: "scripts/build.sh", ChangedLines: -3},
		}
		if got := DetectPrimaryPRLanguage(zeroLines); got != "" {
			t.Fatalf("DetectPrimaryPRLanguage(zeroLines) = %q, want empty", got)
		}

		// Ties break deterministically alphabetically.
		tied := []ChangedFileLines{
			{Path: "src/app.swift", ChangedLines: 20},
			{Path: "src/app.kt", ChangedLines: 20},
		}
		if got := DetectPrimaryPRLanguage(tied); got != "kotlin" {
			t.Fatalf("DetectPrimaryPRLanguage(tied) = %q, want %q", got, "kotlin")
		}
	})
}

type stubStaticAnalyzer struct {
	name  string
	langs []string
	fn    func(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error)
}

func (s *stubStaticAnalyzer) Name() string { return s.name }

func (s *stubStaticAnalyzer) Languages() []string { return s.langs }

func (s *stubStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	if s.fn != nil {
		return s.fn(ctx, req)
	}
	return StaticAnalyzeResult{
		Analyzer: s.name,
		Language: req.Language,
		Diagnostics: []StaticDiagnostic{
			{
				Analyzer: s.name,
				Path:     "sample.go",
				Line:     10,
				Severity: "medium",
				Message:  "finding from " + s.name,
			},
		},
	}, nil
}

func TestAnalyzerRegistry_DispatchByLanguage(t *testing.T) {
	t.Run("nil and empty registry safety", func(t *testing.T) {
		var nilReg *AnalyzerRegistry
		if got := nilReg.List(); got != nil {
			t.Fatalf("nilReg.List() = %v, want nil", got)
		}
		if got := nilReg.LookupByLanguage("go"); got != nil {
			t.Fatalf("nilReg.LookupByLanguage(go) = %v, want nil", got)
		}
		res, err := nilReg.DispatchByLanguage(context.Background(), StaticAnalyzeRequest{Language: "go"})
		if err != nil || res != nil {
			t.Fatalf("nilReg.DispatchByLanguage = (%v, %v), want (nil, nil)", res, err)
		}
		if err := nilReg.Register(&stubStaticAnalyzer{name: "x", langs: []string{"go"}}); err == nil {
			t.Fatal("expected error registering on nil registry")
		}

		empty := NewAnalyzerRegistry()
		res, err = empty.DispatchByLanguage(context.Background(), StaticAnalyzeRequest{Language: "go"})
		if err != nil || res != nil {
			t.Fatalf("empty.DispatchByLanguage = (%v, %v), want (nil, nil)", res, err)
		}
	})

	t.Run("registration validation", func(t *testing.T) {
		reg := NewAnalyzerRegistry()
		if err := reg.Register(nil); err == nil {
			t.Fatal("expected error for nil analyzer")
		}
		if err := reg.Register(&stubStaticAnalyzer{name: "   ", langs: []string{"go"}}); err == nil {
			t.Fatal("expected error for blank analyzer name")
		}
		if err := reg.Register(&stubStaticAnalyzer{name: "go-vet", langs: []string{"go"}}); err != nil {
			t.Fatalf("unexpected register error: %v", err)
		}
		if err := reg.Register(&stubStaticAnalyzer{name: "GO-VET", langs: []string{"go"}}); err == nil {
			t.Fatal("expected error for duplicate analyzer name (case-insensitive)")
		}
	})

	t.Run("matching, non-matching, multiple analyzers, deterministic order", func(t *testing.T) {
		reg := NewAnalyzerRegistry()
		var callOrder []string

		langs := []string{"Golang", "c++"}
		aZ := &stubStaticAnalyzer{
			name:  "z-analyzer",
			langs: langs,
			fn: func(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
				callOrder = append(callOrder, "z-analyzer:"+req.Language)
				return StaticAnalyzeResult{
					Diagnostics: []StaticDiagnostic{{Path: "a.go", Line: 1, Message: "z"}},
				}, nil
			},
		}
		aA := &stubStaticAnalyzer{
			name:  "a-analyzer",
			langs: []string{"go"},
			fn: func(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
				callOrder = append(callOrder, "a-analyzer:"+req.Language)
				return StaticAnalyzeResult{
					Diagnostics: []StaticDiagnostic{{Path: "a.go", Line: 2, Message: "a"}},
				}, nil
			},
		}
		aPy := &stubStaticAnalyzer{
			name:  "py-analyzer",
			langs: []string{"py"},
			fn: func(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
				callOrder = append(callOrder, "py-analyzer:"+req.Language)
				return StaticAnalyzeResult{}, nil
			},
		}

		if err := reg.Register(aZ); err != nil {
			t.Fatal(err)
		}
		// Mutate caller slice after registration to verify defensive copy.
		langs[0] = "rust"
		if err := reg.Register(aPy); err != nil {
			t.Fatal(err)
		}
		if err := reg.Register(aA); err != nil {
			t.Fatal(err)
		}

		// Non-matching language returns empty, no error.
		res, err := reg.DispatchByLanguage(context.Background(), StaticAnalyzeRequest{Language: "rust"})
		if err != nil || len(res) != 0 {
			t.Fatalf("DispatchByLanguage(rust) = (%v, %v), want empty nil", res, err)
		}

		// Matching Go runs both a-analyzer and z-analyzer in deterministic alphabetical order.
		res, err = reg.DispatchByLanguage(context.Background(), StaticAnalyzeRequest{Language: "GO"})
		if err != nil {
			t.Fatalf("DispatchByLanguage(GO) error: %v", err)
		}
		wantCalls := []string{"a-analyzer:go", "z-analyzer:go"}
		if !reflect.DeepEqual(callOrder, wantCalls) {
			t.Fatalf("callOrder = %v, want %v", callOrder, wantCalls)
		}
		if len(res) != 2 {
			t.Fatalf("len(res) = %d, want 2", len(res))
		}
		if res[0].Analyzer != "a-analyzer" || res[0].Language != "go" {
			t.Errorf("res[0] metadata not populated: %+v", res[0])
		}
		if res[1].Analyzer != "z-analyzer" || res[1].Language != "go" {
			t.Errorf("res[1] metadata not populated: %+v", res[1])
		}

		// Alias matching: "cpp" matches analyzer registered with "c++".
		matched := reg.LookupByLanguage("cpp")
		if len(matched) != 1 || matched[0].Name() != "z-analyzer" {
			t.Fatalf("LookupByLanguage(cpp) = %v, want [z-analyzer]", matched)
		}

		// Alias matching: "python" matches analyzer registered with "py".
		matched = reg.LookupByLanguage("python")
		if len(matched) != 1 || matched[0].Name() != "py-analyzer" {
			t.Fatalf("LookupByLanguage(python) = %v, want [py-analyzer]", matched)
		}

		// List returns deterministic alphabetical order.
		all := reg.List()
		var names []string
		for _, a := range all {
			names = append(names, a.Name())
		}
		wantNames := []string{"a-analyzer", "py-analyzer", "z-analyzer"}
		if !reflect.DeepEqual(names, wantNames) {
			t.Fatalf("List() names = %v, want %v", names, wantNames)
		}
	})

	t.Run("error propagation and context cancellation", func(t *testing.T) {
		sentinel := errors.New("static pass failed")
		reg := NewAnalyzerRegistry()
		if err := reg.Register(&stubStaticAnalyzer{
			name:  "first",
			langs: []string{"go"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := reg.Register(&stubStaticAnalyzer{
			name:  "second",
			langs: []string{"go"},
			fn: func(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
				return StaticAnalyzeResult{}, sentinel
			},
		}); err != nil {
			t.Fatal(err)
		}
		thirdCalled := false
		if err := reg.Register(&stubStaticAnalyzer{
			name:  "third",
			langs: []string{"go"},
			fn: func(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
				thirdCalled = true
				return StaticAnalyzeResult{}, nil
			},
		}); err != nil {
			t.Fatal(err)
		}

		res, err := reg.DispatchByLanguage(context.Background(), StaticAnalyzeRequest{Language: "go"})
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected wrapped sentinel error, got %v", err)
		}
		if thirdCalled {
			t.Fatal("expected dispatch to stop after analyzer error")
		}
		if len(res) != 1 || res[0].Analyzer != "first" {
			t.Fatalf("expected partial result from first analyzer, got %+v", res)
		}

		// Cancelled context fails before invoking any analyzer.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err = reg.DispatchByLanguage(ctx, StaticAnalyzeRequest{Language: "go"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if len(res) != 0 {
			t.Fatalf("expected no results on cancelled context, got %+v", res)
		}
	})
}
