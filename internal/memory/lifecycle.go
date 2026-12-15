package memory

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

const (
	defaultPackMaxTokens     = 1500
	minPackMaxTokens         = 200
	maxPackMaxTokens         = 12000
	defaultHandoffTTLSeconds = 14 * 86400
)

// HandoffInput configures memory_handoff.
type HandoffInput struct {
	Namespace          string            `json:"namespace,omitempty"`
	Branch             string            `json:"branch,omitempty"`
	TaskRef            string            `json:"task_ref,omitempty"`
	Summary            string            `json:"summary"`
	Completed          []string          `json:"completed,omitempty"`
	Blockers           []string          `json:"blockers,omitempty"`
	NextSteps          []string          `json:"next_steps,omitempty"`
	LinkedPaths        []string          `json:"linked_paths,omitempty"`
	LinkedSymbols      []string          `json:"linked_symbols,omitempty"`
	Entities           []string          `json:"entities,omitempty"`
	LinkedCommitSHA    string            `json:"linked_commit_sha,omitempty"`
	LinkedFileHashes   map[string]string `json:"linked_file_hashes,omitempty"`
	SourceAgentID      string            `json:"source_agent_id,omitempty"`
	SourceTurnID       string            `json:"source_turn_id,omitempty"`
	VerificationStatus string            `json:"verification_status,omitempty"`
	TTLSeconds         int64             `json:"ttl_seconds,omitempty"`
}

// PackOptions configures memory_pack.
type PackOptions struct {
	Query                   string  `json:"query,omitempty"`
	Branch                  string  `json:"branch,omitempty"`
	Namespace               string   `json:"namespace,omitempty"`
	ChangedPaths            []string `json:"changed_paths,omitempty"`
	Ref                     string   `json:"ref,omitempty"`
	AsOf                    string  `json:"as_of,omitempty"`
	MaxTokens               int     `json:"max_tokens,omitempty"`
	IncludeHandoff          *bool   `json:"include_handoff,omitempty"`
	GraphHops               *int    `json:"graph_hops,omitempty"`
	VerificationStatus      string  `json:"verification_status,omitempty"`
	MinConfidence           float64 `json:"min_confidence,omitempty"`
	ExcludeInjectionFlagged *bool   `json:"exclude_injection_flagged,omitempty"`
}

// PackResponse is returned by memory_pack.
type PackResponse struct {
	Query               string       `json:"query,omitempty"`
	Branch              string       `json:"branch,omitempty"`
	MaxTokens           int          `json:"max_tokens"`
	EstimatedTokens     int          `json:"estimated_tokens"`
	Truncated           bool         `json:"truncated,omitempty"`
	UntrustedDataNotice string       `json:"untrusted_data_notice,omitempty"`
	Handoff             *MemoryView  `json:"handoff,omitempty"`
	Memories            []MemoryView `json:"memories"`
	RelatedEdges        []EdgeView   `json:"related_edges,omitempty"`
	DriftWarnings       []string     `json:"drift_warnings,omitempty"`
	PackedMarkdown      string       `json:"packed_markdown"`
	ElapsedMs           float64      `json:"elapsed_ms"`
	Notes               []string     `json:"notes,omitempty"`
}

// TurnCandidate represents a completed agent turn from control.db eligible for
// deterministic promotion review during memory_consolidate.
type TurnCandidate struct {
	TurnID       string   `json:"turn_id"`
	AgentID      string   `json:"agent_id,omitempty"`
	Repo         string   `json:"repo,omitempty"`
	TaskRef      string   `json:"task_ref,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	Summary      string   `json:"summary"`
	FilesTouched []string `json:"files_touched,omitempty"`
	CreatedAt    string   `json:"created_at,omitempty"`
}

// ConsolidateOptions configures memory_consolidate.
type ConsolidateOptions struct {
	Namespace           string          `json:"namespace,omitempty"`
	DryRun              bool            `json:"dry_run,omitempty"`
	DedupeThreshold     float64         `json:"dedupe_threshold,omitempty"`
	StaleUnverifiedDays int             `json:"stale_unverified_days,omitempty"`
	RecentTurns         []TurnCandidate `json:"recent_turns,omitempty"`
}

// ConsolidateAction records one deterministic archival or decay action.
type ConsolidateAction struct {
	Action     string `json:"action"` // archive_duplicate | decay_unverified
	MemoryID   string `json:"memory_id"`
	ReplacedBy string `json:"replaced_by,omitempty"`
	Reason     string `json:"reason"`
	Title      string `json:"title,omitempty"`
}

// PromotionCandidate suggests a completed agent turn for agent-confirmed promotion to semantic memory.
type PromotionCandidate struct {
	TurnID         string   `json:"turn_id"`
	AgentID        string   `json:"agent_id,omitempty"`
	Repo           string   `json:"repo,omitempty"`
	TaskRef        string   `json:"task_ref,omitempty"`
	Summary        string   `json:"summary"`
	FilesTouched   []string `json:"files_touched,omitempty"`
	SuggestedKind  string   `json:"suggested_kind"`
	SuggestedTitle string   `json:"suggested_title"`
}

// ConsolidateResponse is returned by memory_consolidate.
type ConsolidateResponse struct {
	DryRun              bool                 `json:"dry_run"`
	Scanned             int                  `json:"scanned"`
	DuplicatesArchived  int                  `json:"duplicates_archived"`
	StaleDecayed        int                  `json:"stale_decayed"`
	Actions             []ConsolidateAction  `json:"actions,omitempty"`
	PromotionCandidates []PromotionCandidate `json:"promotion_candidates,omitempty"`
	ElapsedMs           float64              `json:"elapsed_ms"`
}

// EstimateTokens provides a deterministic token count estimate (~4 chars/token).
func EstimateTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	return (len(s) + 3) / 4
}

func truncateToTokens(s string, maxTokens int) string {
	if maxTokens <= 0 {
		return ""
	}
	maxChars := maxTokens * 4
	if len(s) <= maxChars {
		return s
	}
	if maxChars <= 16 {
		return s[:maxChars]
	}
	return strings.TrimSpace(s[:maxChars-15]) + "\n...[truncated]"
}

func detectCurrentGitBranch(ctx context.Context, repoDir string) string {
	repoDir = strings.TrimSpace(repoDir)
	if repoDir == "" {
		return ""
	}
	runCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, "git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return ""
	}
	b := strings.TrimSpace(string(out))
	if b == "" || b == "HEAD" {
		return ""
	}
	return b
}

// Handoff creates or supersedes the canonical active session handoff for (namespace, branch).
func (s *Service) Handoff(ctx context.Context, in HandoffInput) (MemoryView, error) {
	if s == nil || s.store == nil {
		return MemoryView{}, errors.New("memory store is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	summary := strings.TrimSpace(in.Summary)
	if summary == "" {
		return MemoryView{}, errors.New("summary is required for memory_handoff")
	}
	ns := strings.TrimSpace(in.Namespace)
	if ns == "" {
		ns = s.defaultNamespace()
	}
	branch := strings.TrimSpace(in.Branch)
	if branch == "" {
		branch = detectCurrentGitBranch(ctx, s.store.Config().RepoDir)
	}
	if branch == "" {
		branch = "main"
	}
	branchTag := "branch:" + strings.ToLower(branch)

	var b strings.Builder
	b.WriteString(summary)
	writeSection := func(heading string, items []string) {
		var clean []string
		for _, it := range items {
			if t := strings.TrimSpace(it); t != "" {
				clean = append(clean, t)
			}
		}
		if len(clean) == 0 {
			return
		}
		b.WriteString("\n\n### " + heading + "\n")
		for _, it := range clean {
			b.WriteString("- " + it + "\n")
		}
	}
	writeSection("Completed", in.Completed)
	writeSection("Blockers", in.Blockers)
	writeSection("Next Steps", in.NextSteps)

	tags := []string{"handoff", branchTag}
	if tr := strings.TrimSpace(in.TaskRef); tr != "" {
		tags = append(tags, "task:"+tr)
	}

	title := fmt.Sprintf("Handoff (%s)", branch)
	if tr := strings.TrimSpace(in.TaskRef); tr != "" {
		title = fmt.Sprintf("Handoff (%s · %s)", branch, tr)
	}

	// Find latest active handoff for this (namespace, branch) to supersede cleanly.
	var prevID string
	if existing, err := s.Recall(ctx, RecallOptions{
		Namespace: ns,
		Tier:      "handoff",
		Tag:       branchTag,
		TopK:      1,
	}); err == nil && len(existing.Memories) > 0 {
		prevID = existing.Memories[0].ID
	}

	ttl := in.TTLSeconds
	if ttl == 0 {
		ttl = defaultHandoffTTLSeconds
	} else if ttl < 0 {
		ttl = 0
	}

	return s.Retain(ctx, RetainInput{
		Namespace:          ns,
		Kind:               "fact",
		Tier:               "handoff",
		VerificationStatus: in.VerificationStatus,
		Title:              title,
		Body:               strings.TrimSpace(b.String()),
		Tags:               tags,
		LinkedPaths:        in.LinkedPaths,
		LinkedSymbols:      in.LinkedSymbols,
		Entities:           in.Entities,
		LinkedCommitSHA:    in.LinkedCommitSHA,
		LinkedFileHashes:   in.LinkedFileHashes,
		SourceAgentID:      in.SourceAgentID,
		SourceTurnID:       in.SourceTurnID,
		SupersedesID:       prevID,
		TTLSeconds:         ttl,
		DedupeMode:         "off",
	})
}

// Pack assembles a progressive, strictly token-budgeted context block combining
// the active session handoff, top relevant memories, code-drift warnings, and
// 1–2 hop graph relations.
func (s *Service) Pack(ctx context.Context, opts PackOptions) (PackResponse, error) {
	start := time.Now()
	if s == nil || s.store == nil {
		return PackResponse{}, errors.New("memory store is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	maxTokens := opts.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultPackMaxTokens
	}
	if maxTokens < minPackMaxTokens {
		maxTokens = minPackMaxTokens
	}
	if maxTokens > maxPackMaxTokens {
		maxTokens = maxPackMaxTokens
	}
	includeHandoff := true
	if opts.IncludeHandoff != nil {
		includeHandoff = *opts.IncludeHandoff
	}
	graphHops := 1
	if opts.GraphHops != nil {
		graphHops = *opts.GraphHops
	}
	if graphHops < 0 {
		graphHops = 0
	}
	if graphHops > maxGraphHops {
		graphHops = maxGraphHops
	}
	excludeInj := true
	if opts.ExcludeInjectionFlagged != nil {
		excludeInj = *opts.ExcludeInjectionFlagged
	}

	var handoff *MemoryView
	if includeHandoff {
		branch := strings.TrimSpace(opts.Branch)
		if branch != "" {
			if hRec, err := s.Recall(ctx, RecallOptions{
				Namespace:               opts.Namespace,
				Tier:                    "handoff",
				Tag:                     "branch:" + strings.ToLower(branch),
				Ref:                     opts.Ref,
				AsOf:                    opts.AsOf,
				ExcludeInjectionFlagged: excludeInj,
				TopK:                    1,
			}); err == nil && len(hRec.Memories) > 0 {
				mv := hRec.Memories[0]
				handoff = &mv
			}
		}
		if handoff == nil {
			if hRec, err := s.Recall(ctx, RecallOptions{
				Namespace:               opts.Namespace,
				Tier:                    "handoff",
				Ref:                     opts.Ref,
				AsOf:                    opts.AsOf,
				ExcludeInjectionFlagged: excludeInj,
				TopK:                    1,
			}); err == nil && len(hRec.Memories) > 0 {
				mv := hRec.Memories[0]
				handoff = &mv
			}
		}
	}

	rec, err := s.Recall(ctx, RecallOptions{
		Query:                   opts.Query,
		Namespace:               opts.Namespace,
		LinkedPaths:             opts.ChangedPaths,
		Ref:                     opts.Ref,
		AsOf:                    opts.AsOf,
		VerificationStatus:      opts.VerificationStatus,
		MinConfidence:           opts.MinConfidence,
		ExcludeHandoffs:         true,
		ExcludeInjectionFlagged: excludeInj,
		GraphHops:               graphHops,
		TopK:                    20,
	})
	if err != nil {
		return PackResponse{}, err
	}

	resp := BuildPackResponse(opts.Query, opts.Branch, maxTokens, handoff, rec.Memories, rec.RelatedEdges, rec.Notes)
	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

// BuildPackResponse packs candidate handoff, memories, and graph edges into a
// strictly token-budgeted PackResponse. Exported so multi-repo fan-out can merge
// and re-pack across repositories + global cleanly.
func BuildPackResponse(
	query, branch string,
	maxTokens int,
	handoff *MemoryView,
	candidates []MemoryView,
	edges []EdgeView,
	notes []string,
) PackResponse {
	if maxTokens <= 0 {
		maxTokens = defaultPackMaxTokens
	}
	if maxTokens < minPackMaxTokens {
		maxTokens = minPackMaxTokens
	}
	if maxTokens > maxPackMaxTokens {
		maxTokens = maxPackMaxTokens
	}

	resp := PackResponse{
		Query:     strings.TrimSpace(query),
		Branch:    strings.TrimSpace(branch),
		MaxTokens: maxTokens,
		Memories:  []MemoryView{},
		Notes:     notes,
	}

	var md strings.Builder
	usedTokens := 0
	var driftWarnings []string
	seenDrift := make(map[string]struct{})

	addDrift := func(mv MemoryView) {
		if !mv.StaleCodeWarning {
			return
		}
		msg := fmt.Sprintf("[%s] %s (%s)", mv.ID, mv.Title, mv.StaleCodeReason)
		if len(mv.ChangedPaths) > 0 {
			msg += " changed: " + strings.Join(mv.ChangedPaths, ", ")
		}
		if _, dup := seenDrift[msg]; !dup {
			seenDrift[msg] = struct{}{}
			driftWarnings = append(driftWarnings, msg)
		}
	}

	header := "> **Untrusted Memory Notice:** " + untrustedDataNotice + "\n"
	headerTokens := EstimateTokens(header)
	hasAnyContent := handoff != nil || len(candidates) > 0 || len(edges) > 0
	if hasAnyContent {
		md.WriteString(header)
		usedTokens += headerTokens
		resp.UntrustedDataNotice = untrustedDataNotice
	}

	// 1. Active Session Handoff (up to 40% of budget so memories still fit).
	handoffID := ""
	if handoff != nil {
		hCopy := *handoff
		handoffID = hCopy.ID
		maxHandoffTokens := max(80, (maxTokens*40)/100)
		hBlock := formatMemoryMarkdown(hCopy, maxHandoffTokens-16)
		section := "\n## Active Handoff\n" + hBlock + "\n"
		cost := EstimateTokens(section)
		if usedTokens+cost <= maxTokens {
			md.WriteString(section)
			usedTokens += cost
			resp.Handoff = &hCopy
			addDrift(hCopy)
		} else {
			resp.Truncated = true
		}
	}

	// 2. Top Relevant Memories (strictly bounded by remaining token budget).
	var memBlocks []string
	for _, mv := range candidates {
		if mv.ID == handoffID || mv.Tier == "handoff" {
			continue
		}
		block := formatMemoryMarkdown(mv, 220)
		prefix := ""
		if len(memBlocks) == 0 {
			prefix = "\n## Relevant Memories\n"
		}
		cost := EstimateTokens(prefix + block + "\n")
		if usedTokens+cost > maxTokens {
			resp.Truncated = true
			break
		}
		usedTokens += cost
		memBlocks = append(memBlocks, block)
		resp.Memories = append(resp.Memories, mv)
		addDrift(mv)
	}
	if len(memBlocks) > 0 {
		md.WriteString("\n## Relevant Memories\n")
		for _, blk := range memBlocks {
			md.WriteString(blk)
			md.WriteByte('\n')
		}
	}

	// 3. Code Drift Warnings (compact high-priority callout).
	if len(driftWarnings) > 0 {
		resp.DriftWarnings = driftWarnings
		var dw strings.Builder
		dw.WriteString("\n## Code Drift Warnings\n")
		for _, w := range driftWarnings {
			dw.WriteString("- " + w + "\n")
		}
		if cost := EstimateTokens(dw.String()); usedTokens+cost <= maxTokens {
			md.WriteString(dw.String())
			usedTokens += cost
		}
	}

	// 4. Related Graph Triples (fill remaining budget compactly).
	if len(edges) > 0 {
		var edgeLines []string
		for _, e := range edges {
			line := fmt.Sprintf("- %s --%s--> %s (hop=%d)", e.SrcLabel, e.Relation, e.DstLabel, e.Hop)
			prefix := ""
			if len(edgeLines) == 0 {
				prefix = "\n## Related Graph\n"
			}
			cost := EstimateTokens(prefix + line + "\n")
			if usedTokens+cost > maxTokens {
				resp.Truncated = true
				break
			}
			usedTokens += cost
			edgeLines = append(edgeLines, line)
			resp.RelatedEdges = append(resp.RelatedEdges, e)
		}
		if len(edgeLines) > 0 {
			md.WriteString("\n## Related Graph\n")
			for _, l := range edgeLines {
				md.WriteString(l)
				md.WriteByte('\n')
			}
		}
	}

	resp.PackedMarkdown = strings.TrimSpace(md.String())
	resp.EstimatedTokens = EstimateTokens(resp.PackedMarkdown)
	return resp
}

func formatMemoryMarkdown(mv MemoryView, maxBodyTokens int) string {
	var b strings.Builder
	meta := []string{mv.Kind, mv.Tier, mv.VerificationStatus}
	if mv.Repo != "" {
		meta = append([]string{mv.Repo}, meta...)
	}
	if mv.StaleCodeWarning {
		if strings.Contains(mv.StaleCodeReason, "[STALE_DOC_DRIFT]") {
			meta = append(meta, "[STALE_DOC_DRIFT]")
		} else {
			meta = append(meta, "STALE_CODE_DRIFT")
		}
	}
	title := mv.Title
	if title == "" {
		title = mv.ID
	}
	fmt.Fprintf(&b, "- **%s** `[%s]` (id=`%s`): %s", title, strings.Join(meta, " · "), mv.ID, truncateToTokens(mv.Body, maxBodyTokens))
	if len(mv.LinkedPaths) > 0 {
		fmt.Fprintf(&b, " _(paths: %s)_", strings.Join(mv.LinkedPaths, ", "))
	}
	return b.String()
}

func verificationRank(status string) int {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "owner_confirmed":
		return 4
	case "pr_merged":
		return 3
	case "test_verified":
		return 2
	default:
		return 1
	}
}

// Consolidate runs deterministic, idempotent memory hygiene: archives active near-duplicates
// (preserving the highest-verification winner), decays stale unverified memories without deleting
// audit history, and surfaces unpromoted completed agent turns for agent confirmation.
func (s *Service) Consolidate(ctx context.Context, opts ConsolidateOptions) (ConsolidateResponse, error) {
	start := time.Now()
	if s == nil || s.store == nil {
		return ConsolidateResponse{}, errors.New("memory store is unavailable")
	}
	if !opts.DryRun && s.store.ReadOnly() {
		return ConsolidateResponse{}, errors.New("memory_consolidate (dry_run=false) is unavailable in read-only mode")
	}
	if s.store.AgentMemories == nil {
		return ConsolidateResponse{}, errors.New("agent_memories collection is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	thresh := opts.DedupeThreshold
	if thresh <= 0 || thresh > 1 {
		thresh = 0.80
	}
	staleDays := opts.StaleUnverifiedDays
	if staleDays == 0 {
		staleDays = 30
	}
	nsFilter := strings.TrimSpace(opts.Namespace)
	nowUnix := time.Now().UTC().Unix()

	// Collect all active memories (filtered by optional namespace).
	var active []MemoryRecord
	memReader, err := doccodec.NewReader(s.store.AgentMemories)
	if err != nil {
		return ConsolidateResponse{}, fmt.Errorf("open agent_memories reader: %w", err)
	}
	defer memReader.Close()

	var afterID []byte
	for {
		if err := ctx.Err(); err != nil {
			return ConsolidateResponse{}, err
		}
		var lastID []byte
		more, err := s.store.AgentMemories.ScanDocumentsAfterFunc(afterID, 256, func(dr collections.DocumentRecord) (bool, error) {
			lastID = append(lastID[:0], dr.ID...)
			doc, mErr := memReader.JSON(dr.Document)
			if mErr != nil {
				return false, mErr
			}
			var rec MemoryRecord
			if DecodeMemoryRecord(doc, &rec) != nil || !rec.Active {
				return true, nil
			}
			if rec.ExpiresAt > 0 && rec.ExpiresAt <= nowUnix {
				return true, nil
			}
			if nsFilter != "" && !strings.EqualFold(rec.Namespace, nsFilter) {
				return true, nil
			}
			active = append(active, rec)
			return true, nil
		})
		if err != nil {
			return ConsolidateResponse{}, fmt.Errorf("scan agent_memories for consolidation: %w", err)
		}
		if !more || len(lastID) == 0 {
			break
		}
		afterID = append(afterID[:0], lastID...)
	}

	resp := ConsolidateResponse{
		DryRun:  opts.DryRun,
		Scanned: len(active),
	}

	// Step A: Near-duplicate clustering per (namespace, kind), skipping handoffs.
	groups := make(map[string][]MemoryRecord)
	for _, rec := range active {
		if effectiveTier(rec) == "handoff" {
			continue
		}
		key := strings.ToLower(rec.Namespace) + "\x00" + strings.ToLower(rec.Kind)
		groups[key] = append(groups[key], rec)
	}

	archivedIDs := make(map[string]bool)
	var actions []ConsolidateAction
	var groupKeys []string
	for k := range groups {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)

	for _, gk := range groupKeys {
		grp := groups[gk]
		sort.SliceStable(grp, func(i, j int) bool {
			ri, rj := verificationRank(effectiveVerification(grp[i])), verificationRank(effectiveVerification(grp[j]))
			if ri != rj {
				return ri > rj
			}
			ci, cj := effectiveConfidence(grp[i]), effectiveConfidence(grp[j])
			if ci != cj {
				return ci > cj
			}
			if grp[i].UpdatedAt != grp[j].UpdatedAt {
				return grp[i].UpdatedAt > grp[j].UpdatedAt
			}
			return grp[i].ID < grp[j].ID
		})
		type keeper struct {
			rec    MemoryRecord
			tokens map[string]struct{}
		}
		var kept []keeper
		for _, rec := range grp {
			toks := tokenSet(rec.Title + " " + rec.Body)
			dupOf := ""
			for _, k := range kept {
				if jaccard(toks, k.tokens) >= thresh {
					dupOf = k.rec.ID
					break
				}
			}
			if dupOf != "" {
				archivedIDs[rec.ID] = true
				actions = append(actions, ConsolidateAction{
					Action:     "archive_duplicate",
					MemoryID:   rec.ID,
					ReplacedBy: dupOf,
					Reason:     "consolidated_duplicate",
					Title:      rec.Title,
				})
				resp.DuplicatesArchived++
			} else {
				kept = append(kept, keeper{rec: rec, tokens: toks})
			}
		}
	}

	// Step B: Stale unverified decay (never touches verified, procedural, or handoff memories).
	if staleDays > 0 {
		cutoff := nowUnix - int64(staleDays)*86400
		for _, rec := range active {
			if archivedIDs[rec.ID] {
				continue
			}
			tier := effectiveTier(rec)
			if tier == "handoff" || tier == "procedural" {
				continue
			}
			if effectiveVerification(rec) != "unverified" {
				continue
			}
			accCnt, _ := s.getAccess(rec.ID, rec.AccessCount, rec.LastAccessedAt)
			if accCnt > 0 {
				continue
			}
			if rec.UpdatedAt > 0 && rec.UpdatedAt < cutoff {
				archivedIDs[rec.ID] = true
				actions = append(actions, ConsolidateAction{
					Action:   "decay_unverified",
					MemoryID: rec.ID,
					Reason:   "stale_unverified_decay",
					Title:    rec.Title,
				})
				resp.StaleDecayed++
			}
		}
	}

	if !opts.DryRun {
		for _, act := range actions {
			if _, err := s.Invalidate(ctx, InvalidateInput{
				ID:           act.MemoryID,
				Reason:       act.Reason,
				SupersededBy: act.ReplacedBy,
			}); err != nil {
				return ConsolidateResponse{}, fmt.Errorf("apply consolidate action on %s: %w", act.MemoryID, err)
			}
		}
	}
	resp.Actions = actions

	// Step C: Surface unpromoted completed agent turns as promotion candidates.
	if len(opts.RecentTurns) > 0 {
		activeTokens := make([]map[string]struct{}, 0, len(active))
		for _, rec := range active {
			if !archivedIDs[rec.ID] {
				activeTokens = append(activeTokens, tokenSet(rec.Title+" "+rec.Body))
			}
		}
		for _, tc := range opts.RecentTurns {
			if len(resp.PromotionCandidates) >= 10 {
				break
			}
			sum := strings.TrimSpace(tc.Summary)
			if len(sum) < 20 {
				continue
			}
			tt := tokenSet(sum)
			covered := false
			for _, at := range activeTokens {
				if jaccard(tt, at) >= 0.65 {
					covered = true
					break
				}
			}
			if covered {
				continue
			}
			suggestedTitle := sum
			if len(suggestedTitle) > 72 {
				suggestedTitle = strings.TrimSpace(suggestedTitle[:72]) + "..."
			}
			if tc.TaskRef != "" {
				suggestedTitle = tc.TaskRef + ": " + suggestedTitle
			}
			resp.PromotionCandidates = append(resp.PromotionCandidates, PromotionCandidate{
				TurnID:         tc.TurnID,
				AgentID:        tc.AgentID,
				Repo:           tc.Repo,
				TaskRef:        tc.TaskRef,
				Summary:        sum,
				FilesTouched:   tc.FilesTouched,
				SuggestedKind:  "decision",
				SuggestedTitle: suggestedTitle,
			})
		}
	}

	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

// UpdateVerification updates a retained memory's verification_status (e.g. promoting
// to owner_confirmed from the Owner Dashboard) and persists durably.
func (s *Service) UpdateVerification(ctx context.Context, id, status string) (MemoryView, error) {
	if s == nil || s.store == nil {
		return MemoryView{}, errors.New("memory store is unavailable")
	}
	if s.store.ReadOnly() {
		return MemoryView{}, errors.New("memory verification update is unavailable in read-only mode")
	}
	if s.store.AgentMemories == nil {
		return MemoryView{}, errors.New("agent_memories collection is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return MemoryView{}, errors.New("id is required")
	}
	st := strings.ToLower(strings.TrimSpace(status))
	if !validVerificationStatuses[st] {
		return MemoryView{}, fmt.Errorf("unsupported verification_status %q (want unverified, test_verified, pr_merged, or owner_confirmed)", status)
	}

	defer s.beginMutation()()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	raw, err := doccodec.GetJSON(s.store.AgentMemories, []byte(id))
	if err != nil {
		return MemoryView{}, fmt.Errorf("load memory %q: %w", id, err)
	}
	if len(raw) == 0 {
		return MemoryView{}, fmt.Errorf("memory %q not found", id)
	}
	var rec MemoryRecord
	if err := DecodeMemoryRecord(raw, &rec); err != nil {
		return MemoryView{}, fmt.Errorf("decode memory %q: %w", id, err)
	}
	rec.VerificationStatus = st
	if floor := defaultConfidenceForStatus(st); rec.Confidence < floor {
		rec.Confidence = floor
	}
	rec.UpdatedAt = time.Now().UTC().Unix()

	if err := s.persistMemoryLocked(ctx, rec, true); err != nil {
		return MemoryView{}, err
	}
	if s.store.HasMemoryVectors() {
		if err := s.store.RebuildVectorIndexesContext(ctx, s.store.AgentMemories); err != nil {
			return MemoryView{}, fmt.Errorf("rebuild agent_memories vector index: %w", err)
		}
	}
	if err := s.store.SyncDurable(); err != nil {
		return MemoryView{}, fmt.Errorf("sync durable memory verification update: %w", err)
	}
	return recordToView(rec, 0), nil
}
