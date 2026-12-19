package autoreview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// ErrNilAnalyzerRegistry is returned when Register is called on a nil registry.
var ErrNilAnalyzerRegistry = errors.New("autoreview: nil analyzer registry")

// StaticDiagnostic represents a single finding emitted by a read-only
// StaticAnalyzer pre-pass.
type StaticDiagnostic struct {
	Analyzer   string `json:"analyzer,omitempty"`
	Path       string `json:"path"`
	Line       int    `json:"line,omitempty"`
	EndLine    int    `json:"end_line,omitempty"`
	Severity   string `json:"severity,omitempty"`
	Category   string `json:"category,omitempty"`
	Rule       string `json:"rule,omitempty"`
	Title      string `json:"title,omitempty"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion,omitempty"`
	InDiffHunk bool   `json:"in_diff_hunk,omitempty"`
}

// StaticAnalyzeRequest carries read-only PR diff and checkout context for a
// StaticAnalyzer invocation.
type StaticAnalyzeRequest struct {
	Repo         string                `json:"repo,omitempty"`
	RepoDir      string                `json:"repo_dir,omitempty"`
	BaseSHA      string                `json:"base_sha,omitempty"`
	HeadSHA      string                `json:"head_sha,omitempty"`
	Language     string                `json:"language"`
	ChangedFiles []string              `json:"changed_files,omitempty"`
	DiffHunks    map[string][]DiffHunk `json:"diff_hunks,omitempty"`
	Diff         string                `json:"diff,omitempty"`
}

// StaticAnalyzeResult captures the diagnostics and metadata produced by one
// StaticAnalyzer invocation.
type StaticAnalyzeResult struct {
	Analyzer    string             `json:"analyzer,omitempty"`
	Language    string             `json:"language,omitempty"`
	Diagnostics []StaticDiagnostic `json:"diagnostics,omitempty"`
	Skipped     bool               `json:"skipped,omitempty"`
	SkipReason  string             `json:"skip_reason,omitempty"`
	DurationMs  int64              `json:"duration_ms,omitempty"`
}

// StaticAnalyzer executes a read-only static-analysis pre-pass for one or more
// programming languages against a prepared PR checkout or diff.
//
// Hard contract:
//   - Implementations MUST be strictly read-only: never mutate repository files,
//     git index/refs, or external state.
//   - Implementations MUST NEVER execute tests (e.g., never invoke `go test`,
//     `pytest`, `cargo test`, or `npm test`). TreeDB code review runs fast,
//     read-only, and simultaneously with CI.
//   - Implementations MUST honor ctx cancellation and return promptly when ctx
//     is done.
type StaticAnalyzer interface {
	// Name returns a stable, non-empty identifier for the analyzer.
	Name() string
	// Languages returns the programming languages supported by the analyzer.
	// Entries are normalized case-insensitively with aliases resolved.
	Languages() []string
	// AnalyzeDiff performs read-only static analysis on the requested diff.
	// It MUST NOT execute tests or mutate repository state.
	AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error)
}

type registeredAnalyzer struct {
	analyzer  StaticAnalyzer
	name      string
	nameLower string
	languages map[string]struct{}
}

// AnalyzerRegistry stores read-only StaticAnalyzer plugins and dispatches them
// deterministically by normalized language name. All methods are safe for
// concurrent use and nil/empty receivers (except Register on nil, which returns
// ErrNilAnalyzerRegistry).
type AnalyzerRegistry struct {
	mu      sync.RWMutex
	entries map[string]registeredAnalyzer
}

// NewAnalyzerRegistry returns an empty AnalyzerRegistry.
func NewAnalyzerRegistry() *AnalyzerRegistry {
	return &AnalyzerRegistry{
		entries: make(map[string]registeredAnalyzer),
	}
}

// Register adds analyzer to the registry. It rejects nil registries, nil
// analyzers, blank names, and duplicate names (case-insensitive). The
// analyzer's declared Languages slice is normalized and snapshotted.
func (r *AnalyzerRegistry) Register(a StaticAnalyzer) error {
	if r == nil {
		return ErrNilAnalyzerRegistry
	}
	if a == nil {
		return errors.New("autoreview: cannot register nil static analyzer")
	}
	name := strings.TrimSpace(a.Name())
	if name == "" {
		return errors.New("autoreview: cannot register static analyzer with empty name")
	}
	key := strings.ToLower(name)

	langs := make(map[string]struct{})
	for _, raw := range a.Languages() {
		if norm := normalizeLanguage(raw); norm != "" {
			langs[norm] = struct{}{}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[string]registeredAnalyzer)
	}
	if _, exists := r.entries[key]; exists {
		return fmt.Errorf("autoreview: duplicate static analyzer %q", name)
	}
	r.entries[key] = registeredAnalyzer{
		analyzer:  a,
		name:      name,
		nameLower: key,
		languages: langs,
	}
	return nil
}

// List returns all registered analyzers in deterministic alphabetical order by
// analyzer name.
func (r *AnalyzerRegistry) List() []StaticAnalyzer {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	if len(r.entries) == 0 {
		r.mu.RUnlock()
		return nil
	}
	matched := make([]registeredAnalyzer, 0, len(r.entries))
	for _, entry := range r.entries {
		matched = append(matched, entry)
	}
	r.mu.RUnlock()

	sortRegisteredAnalyzers(matched)
	out := make([]StaticAnalyzer, len(matched))
	for i, entry := range matched {
		out[i] = entry.analyzer
	}
	return out
}

// LookupByLanguage returns all registered analyzers supporting lang (after
// alias normalization) in deterministic alphabetical order by analyzer name.
func (r *AnalyzerRegistry) LookupByLanguage(lang string) []StaticAnalyzer {
	if r == nil {
		return nil
	}
	norm := normalizeLanguage(lang)
	if norm == "" {
		return nil
	}

	r.mu.RLock()
	var matched []registeredAnalyzer
	for _, entry := range r.entries {
		if _, ok := entry.languages[norm]; ok {
			matched = append(matched, entry)
		}
	}
	r.mu.RUnlock()

	if len(matched) == 0 {
		return nil
	}
	sortRegisteredAnalyzers(matched)
	out := make([]StaticAnalyzer, len(matched))
	for i, entry := range matched {
		out[i] = entry.analyzer
	}
	return out
}

// DispatchByLanguage runs every registered analyzer matching req.Language in
// deterministic alphabetical order by analyzer name. It stops immediately on
// context cancellation or the first analyzer error, returning any results
// completed before the failure alongside the wrapped error.
//
// Callers rely on the StaticAnalyzer hard contract: dispatched analyzers are
// read-only and never execute tests.
func (r *AnalyzerRegistry) DispatchByLanguage(ctx context.Context, req StaticAnalyzeRequest) ([]StaticAnalyzeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, nil
	}

	norm := normalizeLanguage(req.Language)
	if norm == "" {
		return nil, nil
	}
	analyzers := r.LookupByLanguage(norm)
	if len(analyzers) == 0 {
		return nil, nil
	}

	req.Language = norm
	results := make([]StaticAnalyzeResult, 0, len(analyzers))
	for _, a := range analyzers {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		res, err := a.AnalyzeDiff(ctx, req)
		if err != nil {
			return results, fmt.Errorf("autoreview: static analyzer %q (%s): %w", a.Name(), norm, err)
		}
		if res.Analyzer == "" {
			res.Analyzer = a.Name()
		}
		if res.Language == "" {
			res.Language = norm
		}
		results = append(results, res)
	}
	return results, nil
}

func sortRegisteredAnalyzers(entries []registeredAnalyzer) {
	slices.SortFunc(entries, func(a, b registeredAnalyzer) int {
		if c := strings.Compare(a.nameLower, b.nameLower); c != 0 {
			return c
		}
		return strings.Compare(a.name, b.name)
	})
}
