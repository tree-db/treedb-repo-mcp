package autoreview

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// FollowUpStage identifies the purpose of a follow-up review round in a
// harness-agnostic multi-round delta review flow.
type FollowUpStage string

const (
	// FollowUpConfirm verifies previously reported findings against code at the
	// pinned ref, removing false positives and refining evidence.
	FollowUpConfirm FollowUpStage = "confirm"
	// FollowUpCrossFile inspects callers, callees, and adjacent boundary
	// contracts at the pinned ref to catch cross-file defects missed earlier.
	FollowUpCrossFile FollowUpStage = "cross_file"
)

// FindingDelta captures incremental changes to a review finding set emitted by
// any follow-up review harness (pi, codex, claude, gemini, opencode, agy, etc.).
type FindingDelta struct {
	Add             []ReviewFinding  `json:"add,omitempty"`
	Update          []FindingPatch   `json:"update,omitempty"`
	Remove          []FindingRemoval `json:"remove,omitempty"`
	ReviewConfirmed bool             `json:"review_confirmed"`
	Summary         string           `json:"summary,omitempty"`
}

// IsEmpty reports whether the delta contains no add, update, or remove entries.
func (d FindingDelta) IsEmpty() bool {
	return len(d.Add) == 0 && len(d.Update) == 0 && len(d.Remove) == 0
}

// FindingPatch applies partial field updates to an existing finding identified
// by ID. Only non-nil, non-empty fields (and positive line numbers) overwrite
// the existing finding.
type FindingPatch struct {
	ID         string  `json:"id"`
	Path       *string `json:"path,omitempty"`
	Line       *int    `json:"line,omitempty"`
	EndLine    *int    `json:"end_line,omitempty"`
	Severity   *string `json:"severity,omitempty"`
	Category   *string `json:"category,omitempty"`
	Title      *string `json:"title,omitempty"`
	Body       *string `json:"body,omitempty"`
	Suggestion *string `json:"suggestion,omitempty"`
}

// FindingRemoval removes an existing finding identified by ID with an optional
// human-readable rationale.
type FindingRemoval struct {
	ID     string `json:"id"`
	Reason string `json:"reason,omitempty"`
}

// IdentifiedFinding pairs a stable accumulator ID (e.g. "f1") with its
// ReviewFinding payload.
type IdentifiedFinding struct {
	ID string `json:"id"`
	ReviewFinding
}

// ApplyStats summarizes the mutations and warnings produced by applying one
// FindingDelta to a FindingAccumulator.
type ApplyStats struct {
	Added                int      `json:"added"`
	Deduplicated         int      `json:"deduplicated"`
	Updated              int      `json:"updated"`
	Removed              int      `json:"removed"`
	SkippedUnknownUpdate int      `json:"skipped_unknown_update,omitempty"`
	SkippedUnknownRemove int      `json:"skipped_unknown_remove,omitempty"`
	SummaryUpdated       bool     `json:"summary_updated,omitempty"`
	Warnings             []string `json:"warnings,omitempty"`
}

type findingDedupeKey struct {
	path  string
	line  int
	title string
}

func makeFindingDedupeKey(f ReviewFinding) findingDedupeKey {
	return findingDedupeKey{
		path:  normalizeRepoRelPath(strings.TrimSpace(f.Path)),
		line:  f.Line,
		title: strings.ToLower(strings.TrimSpace(f.Title)),
	}
}

type accumulatorEntry struct {
	id      string
	finding ReviewFinding
	removed bool
}

// FindingAccumulator maintains a deterministic, ID-addressed set of review
// findings across multi-round delta follow-up passes. It is safe to serialize
// via MarshalJSON and does not depend on any specific CLI harness.
type FindingAccumulator struct {
	entries    []accumulatorEntry
	byID       map[string]int
	activeKeys map[findingDedupeKey]int
	removed    []FindingRemoval
	summary    string
	nextID     int
}

// NewFindingAccumulator initializes a FindingAccumulator with initial findings,
// assigning deterministic stable IDs f1, f2, ... in slice order.
func NewFindingAccumulator(initial []ReviewFinding) *FindingAccumulator {
	acc := &FindingAccumulator{
		entries:    make([]accumulatorEntry, 0, len(initial)),
		byID:       make(map[string]int, len(initial)),
		activeKeys: make(map[findingDedupeKey]int, len(initial)),
		nextID:     1,
	}
	for _, raw := range initial {
		f := cloneReviewFinding(raw)
		id := fmt.Sprintf("f%d", acc.nextID)
		acc.nextID++
		idx := len(acc.entries)
		acc.entries = append(acc.entries, accumulatorEntry{
			id:      id,
			finding: f,
		})
		acc.byID[id] = idx
		acc.activeKeys[makeFindingDedupeKey(f)]++
	}
	return acc
}

// Apply merges delta into the accumulator in order: remove, update, add, then
// optional summary replacement. Unknown or already-removed IDs are skipped and
// recorded in stats.Warnings. Added findings that match an active entry on
// (normalized path, line, normalized title) are deduplicated.
func (a *FindingAccumulator) Apply(delta FindingDelta) ApplyStats {
	var stats ApplyStats
	if a == nil {
		return stats
	}
	a.ensureInit()

	// 1. Apply removals first so a replacement added in the same delta is not
	//    falsely deduplicated against a removed entry, and same-delta updates to
	//    a removed entry are cleanly rejected.
	for _, rem := range delta.Remove {
		id := strings.TrimSpace(rem.ID)
		if id == "" {
			stats.SkippedUnknownRemove++
			stats.Warnings = append(stats.Warnings, "skipped remove with empty finding id")
			continue
		}
		idx, ok := a.byID[id]
		if !ok || a.entries[idx].removed {
			stats.SkippedUnknownRemove++
			stats.Warnings = append(stats.Warnings, fmt.Sprintf("skipped remove for unknown or already-removed finding id %q", id))
			continue
		}
		key := makeFindingDedupeKey(a.entries[idx].finding)
		a.decrementActiveKey(key)
		a.entries[idx].removed = true
		a.removed = append(a.removed, FindingRemoval{
			ID:     id,
			Reason: strings.TrimSpace(rem.Reason),
		})
		stats.Removed++
	}

	// 2. Apply partial updates to active entries.
	for _, patch := range delta.Update {
		id := strings.TrimSpace(patch.ID)
		if id == "" {
			stats.SkippedUnknownUpdate++
			stats.Warnings = append(stats.Warnings, "skipped update with empty finding id")
			continue
		}
		idx, ok := a.byID[id]
		if !ok || a.entries[idx].removed {
			stats.SkippedUnknownUpdate++
			stats.Warnings = append(stats.Warnings, fmt.Sprintf("skipped update for unknown or removed finding id %q", id))
			continue
		}
		oldKey := makeFindingDedupeKey(a.entries[idx].finding)
		changed, warn := applyFindingPatch(&a.entries[idx].finding, patch)
		if warn != "" {
			stats.Warnings = append(stats.Warnings, warn)
		}
		if changed {
			newKey := makeFindingDedupeKey(a.entries[idx].finding)
			if newKey != oldKey {
				a.decrementActiveKey(oldKey)
				a.activeKeys[newKey]++
			}
			stats.Updated++
		}
	}

	// 3. Apply additions with monotonic IDs and exact active deduplication.
	for _, raw := range delta.Add {
		f := normalizeReviewFindingFields(cloneReviewFinding(raw))
		f.InDiffHunk = false
		if f.Line < 0 || f.EndLine < 0 || (f.Line > 0 && f.EndLine > 0 && f.EndLine < f.Line) {
			stats.Warnings = append(stats.Warnings, fmt.Sprintf("skipped add with invalid line range %d-%d for path %q", f.Line, f.EndLine, f.Path))
			continue
		}
		if f.Severity != "" && SeverityRank(f.Severity) == 0 {
			stats.Warnings = append(stats.Warnings, fmt.Sprintf("normalized unrecognized severity %q to %q for path %q", f.Severity, config.AutoReviewSeverityHigh, f.Path))
			f.Severity = config.AutoReviewSeverityHigh
		}
		key := makeFindingDedupeKey(f)
		if a.activeKeys[key] > 0 {
			stats.Deduplicated++
			continue
		}
		id := fmt.Sprintf("f%d", a.nextID)
		a.nextID++
		pos := len(a.entries)
		a.entries = append(a.entries, accumulatorEntry{
			id:      id,
			finding: f,
		})
		a.byID[id] = pos
		a.activeKeys[key]++
		stats.Added++
	}

	// 4. Update summary when provided.
	if s := strings.TrimSpace(delta.Summary); s != "" {
		a.summary = s
		stats.SummaryUpdated = true
	}

	return stats
}

func (a *FindingAccumulator) ensureInit() {
	if a.byID == nil {
		a.byID = make(map[string]int)
	}
	if a.activeKeys == nil {
		a.activeKeys = make(map[findingDedupeKey]int)
	}
	if a.nextID < 1 {
		a.nextID = 1
	}
}

func (a *FindingAccumulator) decrementActiveKey(key findingDedupeKey) {
	if n := a.activeKeys[key]; n <= 1 {
		delete(a.activeKeys, key)
	} else {
		a.activeKeys[key] = n - 1
	}
}

func applyFindingPatch(f *ReviewFinding, p FindingPatch) (bool, string) {
	next := *f
	changed := false
	warn := ""
	hasLine := p.Line != nil && *p.Line > 0
	hasEndLine := p.EndLine != nil && *p.EndLine > 0
	if hasLine || hasEndLine {
		newLine := next.Line
		newEndLine := next.EndLine
		if hasLine {
			newLine = *p.Line
		}
		if hasEndLine {
			newEndLine = *p.EndLine
		} else if hasLine && newEndLine > 0 && newEndLine < newLine {
			// Moving start line past the old end_line without supplying a new
			// end_line clears the stale end_line instead of leaving an inverted range.
			newEndLine = 0
		}
		if newLine > 0 && newEndLine > 0 && newEndLine < newLine {
			return false, fmt.Sprintf("rejected inverted line range %d-%d for finding %q", newLine, newEndLine, strings.TrimSpace(p.ID))
		}
		next.Line = newLine
		next.EndLine = newEndLine
		changed = true
	}
	if p.Path != nil {
		if v := strings.TrimSpace(*p.Path); v != "" {
			next.Path = v
			changed = true
		}
	}
	if p.Severity != nil {
		if v := normalizeFindingSeverity(*p.Severity); v != "" {
			if SeverityRank(v) == 0 {
				warn = fmt.Sprintf("normalized unrecognized severity %q to %q for finding %q", *p.Severity, config.AutoReviewSeverityHigh, strings.TrimSpace(p.ID))
				v = config.AutoReviewSeverityHigh
			}
			next.Severity = v
			changed = true
		}
	}
	if p.Category != nil {
		if v := strings.TrimSpace(*p.Category); v != "" {
			next.Category = v
			changed = true
		}
	}
	if p.Title != nil {
		if v := strings.TrimSpace(*p.Title); v != "" {
			next.Title = v
			changed = true
		}
	}
	if p.Body != nil {
		if v := strings.TrimSpace(*p.Body); v != "" {
			next.Body = v
			changed = true
		}
	}
	if p.Suggestion != nil {
		if v := strings.TrimSpace(*p.Suggestion); v != "" {
			next.Suggestion = v
			changed = true
		}
	}
	if !changed {
		return false, ""
	}
	if normalizeRepoRelPath(strings.TrimSpace(next.Path)) != normalizeRepoRelPath(strings.TrimSpace(f.Path)) || next.Line != f.Line {
		next.InDiffHunk = false
	}
	*f = next
	return true, warn
}

// Entries returns all active (non-removed) findings with their stable IDs in
// deterministic insertion order. Returned values are deep copies.
func (a *FindingAccumulator) Entries() []IdentifiedFinding {
	if a == nil {
		return nil
	}
	out := make([]IdentifiedFinding, 0, len(a.entries)-len(a.removed))
	for _, entry := range a.entries {
		if entry.removed {
			continue
		}
		out = append(out, IdentifiedFinding{
			ID:            entry.id,
			ReviewFinding: cloneReviewFinding(entry.finding),
		})
	}
	return out
}

// Findings returns all active (non-removed) findings in deterministic insertion
// order. Returned values are deep copies.
func (a *FindingAccumulator) Findings() []ReviewFinding {
	if a == nil {
		return nil
	}
	out := make([]ReviewFinding, 0, len(a.entries)-len(a.removed))
	for _, entry := range a.entries {
		if entry.removed {
			continue
		}
		out = append(out, cloneReviewFinding(entry.finding))
	}
	return out
}

// Removed returns all recorded removals in application order.
func (a *FindingAccumulator) Removed() []FindingRemoval {
	if a == nil || len(a.removed) == 0 {
		return nil
	}
	out := make([]FindingRemoval, len(a.removed))
	copy(out, a.removed)
	return out
}

// Summary returns the latest non-empty summary recorded on the accumulator.
func (a *FindingAccumulator) Summary() string {
	if a == nil {
		return ""
	}
	return a.summary
}

// CompactIndex formats active findings as a compact one-line-per-finding index
// suitable for follow-up review prompts: "f1: path:line [severity] title".
func (a *FindingAccumulator) CompactIndex() string {
	if a == nil {
		return ""
	}
	var lines []string
	for _, entry := range a.entries {
		if entry.removed {
			continue
		}
		f := entry.finding
		loc := sanitizeIndexField(normalizeRepoRelPath(strings.TrimSpace(f.Path)))
		if loc == "" {
			loc = "<unknown>"
		}
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", loc, f.Line)
		}
		var b strings.Builder
		b.WriteString(sanitizeIndexField(entry.id))
		b.WriteString(": ")
		b.WriteString(loc)
		if sev := sanitizeIndexField(normalizeFindingSeverity(f.Severity)); sev != "" {
			b.WriteString(" [")
			b.WriteString(sev)
			b.WriteByte(']')
		}
		label := compactFindingLabel(f)
		b.WriteByte(' ')
		b.WriteString(label)
		lines = append(lines, b.String())
	}
	return strings.Join(lines, "\n")
}

func compactFindingLabel(f ReviewFinding) string {
	if t := strings.TrimSpace(f.Title); t != "" {
		return collapseSingleLine(t, 120)
	}
	if body := strings.TrimSpace(f.Body); body != "" {
		return collapseSingleLine(body, 80)
	}
	return "(untitled)"
}

func collapseSingleLine(s string, maxRunes int) string {
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = s[:idx]
	}
	s = sanitizeIndexField(strings.TrimSpace(s))
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func sanitizeIndexField(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteByte(' ')
		default:
			if r < 0x20 || r == 0x7f {
				b.WriteByte(' ')
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

type accumulatorSnapshot struct {
	Summary  string              `json:"summary,omitempty"`
	Findings []IdentifiedFinding `json:"findings"`
	Removed  []FindingRemoval    `json:"removed,omitempty"`
}

// MarshalJSON encodes the accumulator state deterministically via jsoncodec.
func (a *FindingAccumulator) MarshalJSON() ([]byte, error) {
	if a == nil {
		return jsoncodec.Marshal(accumulatorSnapshot{Findings: []IdentifiedFinding{}})
	}
	findings := a.Entries()
	if findings == nil {
		findings = []IdentifiedFinding{}
	}
	return jsoncodec.Marshal(accumulatorSnapshot{
		Summary:  a.summary,
		Findings: findings,
		Removed:  a.Removed(),
	})
}

func cloneReviewFinding(f ReviewFinding) ReviewFinding {
	out := f
	if len(f.Evidence) > 0 {
		out.Evidence = make([]EvidenceRef, len(f.Evidence))
		copy(out.Evidence, f.Evidence)
	}
	if f.TestSpec != nil {
		spec := *f.TestSpec
		out.TestSpec = &spec
	}
	return out
}

func normalizeReviewFindingFields(f ReviewFinding) ReviewFinding {
	f.Path = strings.TrimSpace(f.Path)
	f.Title = strings.TrimSpace(f.Title)
	f.Body = strings.TrimSpace(f.Body)
	f.Category = strings.TrimSpace(f.Category)
	f.Suggestion = strings.TrimSpace(f.Suggestion)
	f.Severity = normalizeFindingSeverity(f.Severity)
	for i := range f.Evidence {
		f.Evidence[i] = normalizeEvidenceRef(f.Evidence[i])
	}
	f.TestSpec = normalizeMissingTestSpec(f.TestSpec)
	return f
}

// ParseFindingDelta extracts and validates a FindingDelta JSON object from raw
// model output. It accepts direct JSON objects, markdown fenced JSON blocks, or
// a JSON object embedded in surrounding prose.
func ParseFindingDelta(raw []byte) (FindingDelta, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return FindingDelta{}, errors.New("autoreview: empty delta output")
	}
	payload, ok := extractDeltaJSONObject(trimmed)
	if !ok {
		return FindingDelta{}, errors.New("autoreview: delta output contained no valid JSON object")
	}
	return decodeFindingDeltaPayload(payload)
}

// ParseStrictFindingDelta validates a FindingDelta strictly as a single JSON
// object (optionally wrapped as the sole contents of one markdown code fence).
// Unlike ParseFindingDelta, it rejects surrounding prose, multiple JSON objects,
// or truncated trailing objects so live follow-up callers fail closed instead of
// matching an earlier example object (see #688 PRRT_kwDOV7_xSs7HRBMl).
func ParseStrictFindingDelta(raw []byte) (FindingDelta, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return FindingDelta{}, errors.New("autoreview: empty delta output")
	}
	if bytes.HasPrefix(trimmed, []byte("```")) {
		nl := bytes.IndexByte(trimmed, '\n')
		if nl < 0 {
			return FindingDelta{}, errors.New("autoreview: unterminated fenced delta JSON")
		}
		rest := trimmed[nl+1:]
		closeIdx := bytes.LastIndex(rest, []byte("```"))
		if closeIdx < 0 {
			return FindingDelta{}, errors.New("autoreview: unterminated fenced delta JSON")
		}
		if len(bytes.TrimSpace(rest[closeIdx+3:])) != 0 {
			return FindingDelta{}, errors.New("autoreview: unexpected trailing content after fenced delta JSON")
		}
		trimmed = bytes.TrimSpace(rest[:closeIdx])
	}
	if len(trimmed) == 0 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' || !jsoncodec.Valid(trimmed) {
		return FindingDelta{}, errors.New("autoreview: delta output must be a single valid JSON object")
	}
	return decodeFindingDeltaPayload(trimmed)
}

func extractDeltaJSONObject(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	if (trimmed[0] == '{' || trimmed[0] == '[') && jsoncodec.Valid(trimmed) {
		return trimmed, true
	}

	type span struct {
		start int
		end   int
	}

	// Scan markdown code fences, retaining the final schema-valid delta so an
	// earlier fenced example never shadows a later fenced or unfenced result.
	text := string(trimmed)
	var (
		firstFenced        []byte
		lastValidFenced    []byte
		lastValidFencedEnd int
		validFenced        []span
	)
	for searchFrom := 0; searchFrom < len(text); {
		idx := strings.Index(text[searchFrom:], "```")
		if idx < 0 {
			break
		}
		fenceStart := searchFrom + idx + 3
		nl := strings.IndexByte(text[fenceStart:], '\n')
		if nl < 0 {
			break
		}
		bodyStart := fenceStart + nl + 1
		closeRel := strings.Index(text[bodyStart:], "```")
		if closeRel < 0 {
			break
		}
		cand := bytes.TrimSpace([]byte(text[bodyStart : bodyStart+closeRel]))
		if len(cand) > 0 && (cand[0] == '{' || cand[0] == '[') && jsoncodec.Valid(cand) {
			validFenced = append(validFenced, span{start: bodyStart, end: bodyStart + closeRel})
			if cand[0] == '{' {
				if _, err := decodeFindingDeltaPayload(cand); err == nil || hasTopLevelReviewConfirmedKey(cand) {
					lastValidFenced = cand
					lastValidFencedEnd = bodyStart + closeRel
				}
			}
			if firstFenced == nil {
				firstFenced = cand
			}
		}
		searchFrom = bodyStart + closeRel + 3
	}

	smallValidatedBytes := 0
	validatedCache := make(map[span]bool)
	tryValidate := func(s span) bool {
		if ok, seen := validatedCache[s]; seen {
			return ok
		}
		cand := trimmed[s.start:s.end]
		if len(cand) == 0 || len(cand) > maxJSONExtractValidationBytes {
			validatedCache[s] = false
			return false
		}
		if smallValidatedBytes+len(cand) > maxJSONExtractValidationBytes {
			validatedCache[s] = false
			return false
		}
		smallValidatedBytes += len(cand)
		ok := jsoncodec.Valid(cand)
		validatedCache[s] = ok
		return ok
	}

	type candidate struct {
		span
		insideEnclosing bool
	}

	prevNonWS := func(idx int) int {
		for j := idx - 1; j >= 0; j-- {
			switch trimmed[j] {
			case ' ', '\t', '\r', '\n':
				continue
			default:
				return j
			}
		}
		return -1
	}
	isJSONValueEnd := func(b byte) bool {
		return b == '}' || b == ']' || b == '"' || (b >= '0' && b <= '9') || b == 'e' || b == 'l'
	}

	// Bounded single-pass stack-based balanced {...} scan preferring objects
	// containing "review_confirmed". Track array and unclosed JSON container
	// containment directly on retained candidates so trailing unrelated [] spans
	// cannot evict array boundaries and truncated containers cannot leak nested deltas.
	confirmedOffsets := findAllSubsliceOffsets(trimmed, []byte(`"review_confirmed"`), 128)
	const maxBraceDepth = 512
	openStack := make([]int, 0, 32)
	bracketStack := make([]int, 0, 16)
	var (
		withConfirmed []candidate
		otherTop      []candidate
		inString      bool
		escaped       bool
	)
	isInsideUnclosedJSONContainer := func(start int) bool {
		if len(openStack) == 0 && len(bracketStack) == 0 {
			return false
		}
		p := prevNonWS(start)
		if p < 0 {
			return false
		}
		if len(openStack) > 0 && trimmed[p] == ':' {
			if q := prevNonWS(p); q >= 0 && trimmed[q] == '"' {
				return true
			}
		}
		if len(bracketStack) > 0 {
			bStart := bracketStack[len(bracketStack)-1]
			if p == bStart {
				return true
			}
			if p > bStart && trimmed[p] == ',' {
				if q := prevNonWS(p); q >= 0 && isJSONValueEnd(trimmed[q]) {
					return true
				}
			}
		}
		return false
	}
	markEnclosedInArray := func(as span, cands []candidate, arrayChecked, arrayValid *bool) {
		for j := len(cands) - 1; j >= 0; j-- {
			if cands[j].insideEnclosing {
				continue
			}
			if cands[j].start <= as.start || cands[j].end >= as.end {
				continue
			}
			if !*arrayChecked {
				*arrayChecked = true
				*arrayValid = tryValidate(as)
			}
			if !*arrayValid {
				return
			}
			cands[j].insideEnclosing = true
		}
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if escaped {
			escaped = false
			continue
		}
		if inString {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			} else if c == '\n' {
				inString = false
				escaped = false
			}
			continue
		}
		switch c {
		case '"':
			if len(openStack) > 0 || len(bracketStack) > 0 {
				inString = true
			}
		case '{':
			if len(openStack) >= maxBraceDepth {
				copy(openStack, openStack[1:])
				openStack[len(openStack)-1] = i
			} else {
				openStack = append(openStack, i)
			}
		case '[':
			if len(bracketStack) >= maxBraceDepth {
				copy(bracketStack, bracketStack[1:])
				bracketStack[len(bracketStack)-1] = i
			} else {
				bracketStack = append(bracketStack, i)
			}
		case ']':
			if len(bracketStack) == 0 {
				continue
			}
			start := bracketStack[len(bracketStack)-1]
			bracketStack = bracketStack[:len(bracketStack)-1]
			as := span{start: start, end: i + 1}
			var arrayChecked, arrayValid bool
			markEnclosedInArray(as, withConfirmed, &arrayChecked, &arrayValid)
			if !arrayChecked || arrayValid {
				markEnclosedInArray(as, otherTop, &arrayChecked, &arrayValid)
			}
		case '}':
			if len(openStack) == 0 {
				continue
			}
			start := openStack[len(openStack)-1]
			openStack = openStack[:len(openStack)-1]
			isTop := len(openStack) == 0
			inside := isInsideUnclosedJSONContainer(start)
			if hasOffsetInRange(confirmedOffsets, start, i+1) {
				if len(withConfirmed) >= maxJSONExtractCandidates {
					copy(withConfirmed, withConfirmed[1:])
					withConfirmed[len(withConfirmed)-1] = candidate{span: span{start: start, end: i + 1}, insideEnclosing: inside}
				} else {
					withConfirmed = append(withConfirmed, candidate{span: span{start: start, end: i + 1}, insideEnclosing: inside})
				}
			} else if isTop {
				if len(otherTop) >= maxJSONExtractCandidates {
					copy(otherTop, otherTop[1:])
					otherTop[len(otherTop)-1] = candidate{span: span{start: start, end: i + 1}, insideEnclosing: inside}
				} else {
					otherTop = append(otherTop, candidate{span: span{start: start, end: i + 1}, insideEnclosing: inside})
				}
			}
		}
	}

	// Track syntactically valid enclosing objects independently of absolute brace
	// depth so nested objects inside a schema-invalid wrapper object cannot
	// bypass validation even after unmatched prose braces. Any valid object
	// enclosing a withConfirmed candidate also contains "review_confirmed" and
	// closes after it, so reverse traversal visits the outer wrapper before any
	// nested candidate and avoids eviction by unrelated {}.
	var validObjects []span
	isInsideValidEnclosing := func(c candidate) bool {
		if c.insideEnclosing {
			return true
		}
		for _, enc := range validFenced {
			if c.start >= enc.start && c.end <= enc.end {
				return true
			}
		}
		for _, enc := range validObjects {
			if c.start > enc.start && c.end < enc.end {
				return true
			}
		}
		return false
	}

	var (
		bestValid      = lastValidFenced
		bestValidStart = -1
		bestValidEnd   = lastValidFencedEnd
		fallbackValid  []byte
	)
	if lastValidFenced != nil {
		bestValidStart = lastValidFencedEnd
	}
	for i := len(withConfirmed) - 1; i >= 0; i-- {
		c := withConfirmed[i]
		if c.start < bestValidStart {
			break
		}
		if isInsideValidEnclosing(c) {
			continue
		}
		cand := trimmed[c.start:c.end]
		if tryValidate(c.span) {
			validObjects = append(validObjects, c.span)
			if _, err := decodeFindingDeltaPayload(cand); err == nil || hasTopLevelReviewConfirmedKey(cand) {
				if bestValid == nil || c.start >= bestValidStart {
					bestValid = cand
					bestValidStart = c.start
					bestValidEnd = c.end
				}
				break
			}
			if fallbackValid == nil {
				fallbackValid = cand
			}
		}
	}
	var otherFallback []byte
	for i := len(otherTop) - 1; i >= 0; i-- {
		c := otherTop[i]
		if c.start < bestValidStart {
			break
		}
		if isInsideValidEnclosing(c) {
			continue
		}
		cand := trimmed[c.start:c.end]
		if tryValidate(c.span) {
			if _, err := decodeFindingDeltaPayload(cand); err == nil || hasTopLevelReviewConfirmedKey(cand) {
				if bestValid == nil || c.start >= bestValidStart {
					bestValid = cand
					bestValidStart = c.start
					bestValidEnd = c.end
				}
				break
			}
			if otherFallback == nil {
				otherFallback = cand
			}
		}
	}
	if bestValid != nil {
		if hasTrailingDeltaKey(trimmed[bestValidEnd:]) {
			return nil, false
		}
		return bestValid, true
	}
	if fallbackValid != nil {
		return fallbackValid, true
	}
	if firstFenced != nil {
		return firstFenced, true
	}
	if otherFallback != nil {
		return otherFallback, true
	}
	return nil, false
}

func hasTrailingDeltaKey(tail []byte) bool {
	specs := []struct {
		needle        []byte
		requireArray  bool
		requireString bool
	}{
		{needle: []byte(`"review_confirmed"`)},
		{needle: []byte(`"review\u005fconfirmed"`)},
		{needle: []byte(`"add"`), requireArray: true},
		{needle: []byte(`"update"`), requireArray: true},
		{needle: []byte(`"remove"`), requireArray: true},
		{needle: []byte(`"summary"`), requireString: true},
	}
	for _, spec := range specs {
		for pos := 0; pos <= len(tail)-len(spec.needle); {
			rel := bytes.Index(tail[pos:], spec.needle)
			if rel < 0 {
				break
			}
			idx := pos + rel
			pos = idx + len(spec.needle)
			if idx > 0 && tail[idx-1] == '\\' {
				continue
			}
			j := pos
			for j < len(tail) && (tail[j] == ' ' || tail[j] == '\t' || tail[j] == '\r' || tail[j] == '\n') {
				j++
			}
			if j >= len(tail) || tail[j] != ':' {
				continue
			}
			if !spec.requireArray && !spec.requireString {
				return true
			}
			k := j + 1
			for k < len(tail) && (tail[k] == ' ' || tail[k] == '\t' || tail[k] == '\r' || tail[k] == '\n') {
				k++
			}
			if k == len(tail) ||
				bytes.HasPrefix(tail[k:], []byte("```")) ||
				tail[k] == '}' || tail[k] == ']' || tail[k] == ',' ||
				(spec.requireArray && tail[k] == '[') ||
				(spec.requireString && tail[k] == '"') {
				return true
			}
		}
	}
	return false
}

func hasTopLevelReviewConfirmedKey(data []byte) bool {
	found := false
	_ = jsoncodec.DecodeObject(data, func(key, _ []byte, _ jsonparser.ValueType) error {
		if string(key) == "review_confirmed" {
			found = true
		}
		return nil
	})
	return found
}

func decodeFindingDeltaPayload(data []byte) (FindingDelta, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' || !jsoncodec.Valid(trimmed) {
		return FindingDelta{}, errors.New("autoreview: delta payload is not a valid JSON object")
	}

	var (
		out                FindingDelta
		scratch            []byte
		hasReviewConfirmed bool
	)

	err := jsoncodec.DecodeObject(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "review_confirmed":
			if dt != jsonparser.Boolean {
				return fmt.Errorf("autoreview: expected review_confirmed boolean, got %s", dt)
			}
			hasReviewConfirmed = true
			out.ReviewConfirmed, fErr = jsoncodec.Bool(val, dt)
		case "summary":
			if dt == jsonparser.Null {
				out.Summary = ""
				return nil
			}
			if dt != jsonparser.String {
				return fmt.Errorf("autoreview: expected summary string, got %s", dt)
			}
			out.Summary, fErr = jsoncodec.String(val, dt, &scratch)
			out.Summary = strings.TrimSpace(out.Summary)
		case "add":
			if dt == jsonparser.Null {
				out.Add = nil
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("autoreview: expected add array, got %s", dt)
			}
			var items []ReviewFinding
			fErr = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return fmt.Errorf("autoreview: expected add entry object, got %s", edt)
				}
				var f ReviewFinding
				if dErr := decodeReviewFindingJSON(elem, &f); dErr != nil {
					return dErr
				}
				if f.Line < 0 {
					return fmt.Errorf("autoreview: add.line must be >= 0, got %d", f.Line)
				}
				if f.EndLine < 0 {
					return fmt.Errorf("autoreview: add.end_line must be >= 0, got %d", f.EndLine)
				}
				if f.Line > 0 && f.EndLine > 0 && f.EndLine < f.Line {
					return fmt.Errorf("autoreview: add line range %d-%d is inverted", f.Line, f.EndLine)
				}
				f = normalizeReviewFindingFields(f)
				f.InDiffHunk = false
				if f.Severity != "" && SeverityRank(f.Severity) == 0 {
					f.Severity = config.AutoReviewSeverityHigh
				}
				items = append(items, f)
				return nil
			})
			if fErr == nil {
				out.Add = items
			}
		case "update":
			if dt == jsonparser.Null {
				out.Update = nil
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("autoreview: expected update array, got %s", dt)
			}
			var items []FindingPatch
			fErr = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return fmt.Errorf("autoreview: expected update entry object, got %s", edt)
				}
				var p FindingPatch
				if dErr := decodeFindingPatchJSON(elem, &p); dErr != nil {
					return dErr
				}
				items = append(items, p)
				return nil
			})
			if fErr == nil {
				out.Update = items
			}
		case "remove":
			if dt == jsonparser.Null {
				out.Remove = nil
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("autoreview: expected remove array, got %s", dt)
			}
			var items []FindingRemoval
			fErr = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return fmt.Errorf("autoreview: expected remove entry object, got %s", edt)
				}
				var r FindingRemoval
				if dErr := decodeFindingRemovalJSON(elem, &r); dErr != nil {
					return dErr
				}
				items = append(items, r)
				return nil
			})
			if fErr == nil {
				out.Remove = items
			}
		}
		return fErr
	})
	if err != nil {
		return FindingDelta{}, err
	}
	if !hasReviewConfirmed {
		return FindingDelta{}, errors.New(`autoreview: delta JSON object must include "review_confirmed" (boolean)`)
	}
	return out, nil
}

func decodeFindingPatchJSON(data []byte, out *FindingPatch) error {
	var scratch []byte
	decodeOptString := func(field string, val []byte, dt jsonparser.ValueType) (*string, error) {
		if dt == jsonparser.Null {
			return nil, nil
		}
		if dt != jsonparser.String {
			return nil, fmt.Errorf("autoreview: expected update.%s string, got %s", field, dt)
		}
		s, err := jsoncodec.String(val, dt, &scratch)
		if err != nil {
			return nil, err
		}
		return &s, nil
	}
	decodeOptLine := func(field string, val []byte, dt jsonparser.ValueType) (*int, error) {
		if dt == jsonparser.Null {
			return nil, nil
		}
		if dt != jsonparser.Number {
			return nil, fmt.Errorf("autoreview: expected update.%s integer, got %s", field, dt)
		}
		n, err := jsoncodec.Int(val, dt)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, fmt.Errorf("autoreview: update.%s must be >= 0, got %d", field, n)
		}
		return &n, nil
	}
	err := jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "id":
			if dt != jsonparser.String {
				return fmt.Errorf("autoreview: expected update.id string, got %s", dt)
			}
			out.ID, fErr = jsoncodec.String(val, dt, &scratch)
			out.ID = strings.TrimSpace(out.ID)
		case "path":
			out.Path, fErr = decodeOptString("path", val, dt)
		case "line":
			out.Line, fErr = decodeOptLine("line", val, dt)
		case "end_line":
			out.EndLine, fErr = decodeOptLine("end_line", val, dt)
		case "severity":
			out.Severity, fErr = decodeOptString("severity", val, dt)
		case "category":
			out.Category, fErr = decodeOptString("category", val, dt)
		case "title":
			out.Title, fErr = decodeOptString("title", val, dt)
		case "body":
			out.Body, fErr = decodeOptString("body", val, dt)
		case "suggestion":
			out.Suggestion, fErr = decodeOptString("suggestion", val, dt)
		}
		return fErr
	})
	if err != nil {
		return err
	}
	if out.ID == "" {
		return errors.New(`autoreview: update entry must include non-empty "id"`)
	}
	if out.Line != nil && *out.Line > 0 && out.EndLine != nil && *out.EndLine > 0 && *out.EndLine < *out.Line {
		return fmt.Errorf("autoreview: update line range %d-%d is inverted", *out.Line, *out.EndLine)
	}
	if out.Severity != nil {
		if v := normalizeFindingSeverity(*out.Severity); v != "" {
			if SeverityRank(v) == 0 {
				v = config.AutoReviewSeverityHigh
			}
			*out.Severity = v
		}
	}
	return nil
}

func decodeFindingRemovalJSON(data []byte, out *FindingRemoval) error {
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "id":
			if dt != jsonparser.String {
				return fmt.Errorf("autoreview: expected remove.id string, got %s", dt)
			}
			out.ID, fErr = jsoncodec.String(val, dt, &scratch)
			out.ID = strings.TrimSpace(out.ID)
		case "reason":
			if dt == jsonparser.Null {
				out.Reason = ""
				return nil
			}
			if dt != jsonparser.String {
				return fmt.Errorf("autoreview: expected remove.reason string, got %s", dt)
			}
			out.Reason, fErr = jsoncodec.String(val, dt, &scratch)
			out.Reason = strings.TrimSpace(out.Reason)
		}
		return fErr
	})
	if err != nil {
		return err
	}
	if out.ID == "" {
		return errors.New(`autoreview: remove entry must include non-empty "id"`)
	}
	return nil
}

// BuildDeltaFollowUpPrompt constructs a generic, harness-agnostic follow-up
// prompt asking the reviewer to emit only a FindingDelta JSON object.
func BuildDeltaFollowUpPrompt(stage FollowUpStage, repo, ref, index string) string {
	var b strings.Builder

	target := strings.TrimSpace(repo)
	pinnedRef := strings.TrimSpace(ref)
	b.WriteString("Follow-up code review pass")
	if target != "" {
		b.WriteString(" for ")
		b.WriteString(target)
	}
	if pinnedRef != "" {
		b.WriteString(" pinned at ref ")
		b.WriteString(pinnedRef)
	}
	b.WriteString(".\n\n")

	switch stage {
	case FollowUpConfirm:
		b.WriteString("Stage: confirm\n")
		b.WriteString("Verify each currently recorded finding directly against the source at the pinned ref. ")
		b.WriteString("Batch independent get_file_context, code_graph, find_symbol, and search_code calls in parallel or via batch_query instead of one call per turn. ")
		b.WriteString("Remove disproved or unsupported findings with a concise reason. ")
		b.WriteString("Update severity, line range, body, or suggestion only where verified evidence refines a finding. ")
		b.WriteString("Add any concrete defect discovered during verification that is not already listed. ")
		b.WriteString("Set review_confirmed to false if cross-file callers, callees, or boundary contracts still need a dedicated cross_file pass; set review_confirmed to true ONLY if the entire review (including cross-file impact) is already complete and no cross_file pass is needed (for example, a trivial or fully verified clean PR).\n\n")
	case FollowUpCrossFile:
		b.WriteString("Stage: cross_file\n")
		b.WriteString("Inspect callers, callees, and adjacent boundary contracts at the pinned ref for the reviewed changes. ")
		b.WriteString("Batch independent get_file_context, code_graph, find_symbol, and search_code calls in parallel or via batch_query instead of one call per turn. ")
		b.WriteString("Emit only net-new findings or updates/removals to the currently recorded findings. ")
		b.WriteString("Do not repeat unchanged findings. ")
		b.WriteString("Set review_confirmed to true when cross-file checking is complete.\n\n")
	default:
		b.WriteString("Stage: follow_up\n")
		b.WriteString("Re-check the reviewed code at the pinned ref and emit only changes to the currently recorded findings. ")
		b.WriteString("Set review_confirmed to true when no further follow-up is needed.\n\n")
	}

	b.WriteString("Current findings index:\n")
	if trimmedIdx := strings.TrimSpace(index); trimmedIdx != "" {
		b.WriteString(trimmedIdx)
		b.WriteString("\n\n")
	} else {
		b.WriteString("(none)\n\n")
	}

	b.WriteString("Respond with ONLY a single valid JSON object matching this delta schema (no prose, no unchanged findings):\n")
	b.WriteString("{\n")
	b.WriteString(`  "add": [{"path": "...", "line": 1, "end_line": 1, "severity": "critical|high|medium|low", "category": "...", "title": "...", "body": "...", "suggestion": "..."}],` + "\n")
	b.WriteString(`  "update": [{"id": "f1", "severity": "critical|high|medium|low", "line": 1, "end_line": 1, "title": "...", "body": "...", "suggestion": "..."}],` + "\n")
	b.WriteString(`  "remove": [{"id": "f1", "reason": "..."}],` + "\n")
	if stage == FollowUpConfirm {
		b.WriteString(`  "review_confirmed": false,` + "\n")
	} else {
		b.WriteString(`  "review_confirmed": true,` + "\n")
	}
	b.WriteString(`  "summary": "optional updated summary"` + "\n")
	b.WriteString("}\n")
	b.WriteString("Omit empty add/update/remove/summary fields when not needed. Always include review_confirmed.")
	return b.String()
}

// FollowUpPolicy configures bounded stopping criteria for multi-round delta
// follow-up review loops across any harness.
type FollowUpPolicy struct {
	MaxRounds        int
	MaxToolCalls     int
	StopOnConfirmed  bool
	StopOnEmptyDelta bool
}

// DefaultFollowUpPolicy returns conservative bounded defaults for follow-up
// review rounds.
func DefaultFollowUpPolicy() FollowUpPolicy {
	return FollowUpPolicy{
		MaxRounds:        2,
		StopOnConfirmed:  true,
		StopOnEmptyDelta: true,
	}
}

// ShouldStop reports whether a follow-up loop should stop after round
// (1-based; pass 0 before the first follow-up runs) given the parsed delta and
// cumulative tool call count.
func (p FollowUpPolicy) ShouldStop(round int, delta FindingDelta, toolCalls int) bool {
	return p.ShouldStopAfterStage(round, "", "", delta, toolCalls)
}

// ShouldStopAfterStage reports whether a follow-up loop should stop after
// completing currentStage before advancing to nextStage. Unlike ShouldStop,
// an empty delta does not short-circuit advancing into a distinct follow-up
// stage (for example confirm -> cross_file): verifying existing findings
// unchanged does not mean cross-file callers and boundary contracts have been
// audited. An explicit review_confirmed=true still stops early.
func (p FollowUpPolicy) ShouldStopAfterStage(round int, currentStage, nextStage FollowUpStage, delta FindingDelta, toolCalls int) bool {
	if p.MaxRounds <= 0 || round >= p.MaxRounds {
		return true
	}
	if p.MaxToolCalls > 0 && toolCalls >= p.MaxToolCalls {
		return true
	}
	if round > 0 && p.StopOnConfirmed && delta.ReviewConfirmed {
		return true
	}
	if round > 0 && p.StopOnEmptyDelta && delta.IsEmpty() && (nextStage == "" || nextStage == currentStage) {
		return true
	}
	return false
}

// ShouldStopFollowUp applies DefaultFollowUpPolicy with the supplied maxRounds
// cap. toolCalls is retained for parity with FollowUpPolicy.ShouldStop.
func ShouldStopFollowUp(round int, maxRounds int, delta FindingDelta, toolCalls int) bool {
	policy := DefaultFollowUpPolicy()
	policy.MaxRounds = maxRounds
	return policy.ShouldStop(round, delta, toolCalls)
}
