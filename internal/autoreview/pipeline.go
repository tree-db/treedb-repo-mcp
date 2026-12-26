package autoreview

import (
	"context"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

// TouchedInvariant represents a symbol- or path-anchored invariant matched
// against a PR's changed files, changed symbols, or 1-hop untouched callers (#546).
type TouchedInvariant struct {
	ID                 string   `json:"id"`
	Title              string   `json:"title,omitempty"`
	Body               string   `json:"body"`
	InvariantClass     string   `json:"invariant_class,omitempty"`
	VerificationStatus string   `json:"verification_status,omitempty"`
	MatchKind          string   `json:"match_kind,omitempty"` // "path" | "symbol" | "caller"
	LinkedPaths        []string `json:"linked_paths,omitempty"`
	LinkedSymbols      []string `json:"linked_symbols,omitempty"`
	MatchedPaths       []string `json:"matched_paths,omitempty"`
	MatchedSymbols     []string `json:"matched_symbols,omitempty"`
	MatchedCallers     []string `json:"matched_callers,omitempty"`
	StaleCodeWarning   bool     `json:"stale_code_warning,omitempty"`
	StaleCodeReason    string   `json:"stale_code_reason,omitempty"`
}

// TouchedInvariantsFromMatches converts memory.MatchTouchedInvariants results
// into autoreview TouchedInvariant entries.
func TouchedInvariantsFromMatches(matches []memory.TouchedInvariantMatch) []TouchedInvariant {
	if len(matches) == 0 {
		return nil
	}
	out := make([]TouchedInvariant, 0, len(matches))
	for _, m := range matches {
		out = append(out, TouchedInvariant{
			ID:                 m.Memory.ID,
			Title:              m.Memory.Title,
			Body:               m.Memory.Body,
			InvariantClass:     m.Memory.InvariantClass,
			VerificationStatus: m.Memory.VerificationStatus,
			MatchKind:          m.MatchKind,
			LinkedPaths:        append([]string(nil), m.Memory.LinkedPaths...),
			LinkedSymbols:      append([]string(nil), m.Memory.LinkedSymbols...),
			MatchedPaths:       append([]string(nil), m.MatchedPaths...),
			MatchedSymbols:     append([]string(nil), m.MatchedSymbols...),
			MatchedCallers:     append([]string(nil), m.MatchedCallers...),
			StaleCodeWarning:   m.Memory.StaleCodeWarning,
			StaleCodeReason:    m.Memory.StaleCodeReason,
		})
	}
	return out
}

// GuardMemoryKindInvariant is the evergreen TreeDB memory kind used for
// upstream code guards/preconditions persisted into the Living Invariant Twin.
const GuardMemoryKindInvariant = "invariant"

// GuardMemoryCandidate is a structured invariant candidate anchored to repo
// paths, symbols, and commit SHA.
type GuardMemoryCandidate struct {
	Kind            string   `json:"kind"`
	Repo            string   `json:"repo"`
	Title           string   `json:"title"`
	Body            string   `json:"body"`
	LinkedPaths     []string `json:"linked_paths,omitempty"`
	LinkedSymbols   []string `json:"linked_symbols,omitempty"`
	LinkedCommitSHA string   `json:"linked_commit_sha,omitempty"`
}

// GuardMemoryWriter persists guard memory candidates.
// Implementations must be safe for concurrent use by review workers.
type GuardMemoryWriter interface {
	WriteGuardMemory(ctx context.Context, cand GuardMemoryCandidate) error
}

// GuardMemoryWriterFunc adapts a function to GuardMemoryWriter.
type GuardMemoryWriterFunc func(ctx context.Context, cand GuardMemoryCandidate) error

// WriteGuardMemory calls f(ctx, cand).
func (f GuardMemoryWriterFunc) WriteGuardMemory(ctx context.Context, cand GuardMemoryCandidate) error {
	return f(ctx, cand)
}

// GuardMemoryCandidateToRetainInput converts a GuardMemoryCandidate into a
// memory.RetainInput anchored as an evergreen invariant in the Living
// Invariant Twin (#546).
func GuardMemoryCandidateToRetainInput(cand GuardMemoryCandidate) memory.RetainInput {
	kind := strings.ToLower(strings.TrimSpace(cand.Kind))
	if kind == "" {
		kind = GuardMemoryKindInvariant
	}
	var namespace string
	if norm := NormalizeRepoPattern(cand.Repo); norm != "" {
		namespace = "repo:" + strings.ToLower(norm)
	}
	return memory.RetainInput{
		Namespace:       namespace,
		Kind:            kind,
		Tier:            "semantic",
		Title:           strings.TrimSpace(cand.Title),
		Body:            strings.TrimSpace(cand.Body),
		LinkedPaths:     append([]string(nil), cand.LinkedPaths...),
		LinkedSymbols:   append([]string(nil), cand.LinkedSymbols...),
		LinkedCommitSHA: strings.ToLower(strings.TrimSpace(cand.LinkedCommitSHA)),
		SourceAgentID:   "autoreview",
	}
}

// NewGuardMemoryWriter adapts a *memory.Service into a GuardMemoryWriter so
// guard invariant candidates persist directly into TreeDB's Living Invariant
// Twin. Returns nil if svc is nil.
func NewGuardMemoryWriter(svc *memory.Service) GuardMemoryWriter {
	if svc == nil {
		return nil
	}
	return GuardMemoryWriterFunc(func(ctx context.Context, cand GuardMemoryCandidate) error {
		_, err := svc.Retain(ctx, GuardMemoryCandidateToRetainInput(cand))
		return err
	})
}

// InvariantMatcher resolves symbol-anchored invariants touched by a specific
// review request (repo, changed paths/symbols/callers, head SHA).
type InvariantMatcher func(ctx context.Context, req ReviewRequest) ([]TouchedInvariant, error)
