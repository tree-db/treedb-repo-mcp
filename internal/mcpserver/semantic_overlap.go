package mcpserver

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

const (
	defaultSemanticOverlapThreshold     = 0.78
	maxSemanticOverlapCandidatesPerKind = 25
	semanticOverlapLeaseFetchLimit      = 60
	semanticOverlapAgentFetchLimit      = 100
	semanticOverlapGitHubFetchLimit     = 60
	maxSemanticOverlapResults           = 5
	semanticOverlapBudget               = 500 * time.Millisecond
)

// SemanticOverlap describes a high-similarity active peer lease, active/online
// peer session, or open GitHub issue/PR in the same repository.
type SemanticOverlap struct {
	Kind     string  `json:"kind"` // "active_lease" | "active_session" | "open_github_issue"
	Score    float64 `json:"score"`
	Repo     string  `json:"repo,omitempty"`
	AgentID  string  `json:"agent_id,omitempty"`
	Resource string  `json:"resource,omitempty"`
	TaskRef  string  `json:"task_ref,omitempty"`
	Number   int     `json:"number,omitempty"`
	Title    string  `json:"title,omitempty"`
	Summary  string  `json:"summary,omitempty"`
	URL      string  `json:"url,omitempty"`
}

type semanticOverlapRequest struct {
	Repo            string
	AgentID         string
	SessionID       string
	ExcludeResource string
	ExcludeTaskRef  string
	QueryText       string
}

type semanticOverlapCandidate struct {
	item SemanticOverlap
	text string
}

type leaseResultWithOverlaps struct {
	coord.LeaseResult
	SemanticOverlaps []SemanticOverlap `json:"semantic_overlaps,omitempty"`
}

type telemetryTurnWithOverlaps struct {
	telemetry.TurnRecord
	SemanticOverlaps []SemanticOverlap `json:"semantic_overlaps,omitempty"`
}

type coordTurnWithOverlaps struct {
	coord.TurnRecord
	SemanticOverlaps []SemanticOverlap `json:"semantic_overlaps,omitempty"`
}

func buildSemanticOverlapQueryText(summary, taskRef, resource string) string {
	s := strings.TrimSpace(summary)
	t := strings.TrimSpace(taskRef)
	r := strings.TrimSpace(resource)
	q := strings.TrimSpace(s + " " + t)
	if len(q) < 12 && r != "" && !strings.EqualFold(r, t) {
		q = strings.TrimSpace(q + " " + r)
	}
	return q
}

func jsonToolResultWithSemanticOverlaps(v any, overlaps []SemanticOverlap) toolCallResult {
	res := jsonToolResult(v)
	if res.IsError || len(overlaps) == 0 {
		return res
	}
	notice := formatSemanticOverlapNotice(overlaps)
	if notice != "" {
		res.Content = append(res.Content, toolContent{
			Type: "text",
			Text: notice,
		})
	}
	return res
}

// detectSemanticOverlaps checks active peer leases, active/online peer sessions,
// and open GitHub issues/PRs in the same canonical repository for high cosine
// similarity against req.QueryText. It is a zero-cost no-op on lexical-only
// repositories and always fails open within semanticOverlapBudget.
//
// Caller holds s.runtimeMu.RLock() (invoked inside dispatchToolInner).
func (s *Server) detectSemanticOverlaps(ctx context.Context, req semanticOverlapRequest) []SemanticOverlap {
	if s == nil {
		return nil
	}
	repo := strings.TrimSpace(req.Repo)
	queryText := strings.TrimSpace(req.QueryText)
	if repo == "" || len(queryText) < 12 {
		return nil
	}
	target, err := s.resolveOneTarget(repo)
	if err != nil || target.Store == nil || !target.Store.HasEmbedder() {
		return nil
	}

	targetRepo := strings.TrimSpace(target.Name)
	if targetRepo == "" {
		targetRepo = repo
	}

	octx, cancel := context.WithTimeout(ctx, semanticOverlapBudget)
	defer cancel()

	coordSvc, _ := s.activeCoord()

	reqAgentTrim := strings.TrimSpace(req.AgentID)
	reqAgentLower := strings.ToLower(reqAgentTrim)
	reqSessTrim := strings.TrimSpace(req.SessionID)
	var canonSessionLower string
	var selfAliases map[string]struct{}
	if coordSvc != nil {
		canonSessionLower, selfAliases = coordSvc.ResolveSessionIdentity(reqAgentTrim, reqSessTrim)
	} else {
		if reqAgentLower != "" {
			selfAliases = map[string]struct{}{reqAgentLower: {}}
		}
		if coord.IsCanonicalSessionID(reqSessTrim) {
			canonSessionLower = strings.ToLower(reqSessTrim)
		}
	}

	excludeResKey := coord.NormalizeResourceKey(req.ExcludeResource)
	excludedIssues := extractReferencedIssueNumbers(req.ExcludeTaskRef, req.ExcludeResource)

	differentSession := func(otherCanon string) bool {
		if otherCanon == "" {
			return false
		}
		if reqSessTrim != "" && !strings.EqualFold(reqSessTrim, otherCanon) {
			return true
		}
		if canonSessionLower != "" && canonSessionLower != otherCanon {
			return true
		}
		return false
	}

	isSelfLease := func(l coord.LeaseRecord) bool {
		holderSessTrim := strings.TrimSpace(l.HolderSessionID)
		holderCanon := ""
		if coord.IsCanonicalSessionID(holderSessTrim) {
			holderCanon = strings.ToLower(holderSessTrim)
		}
		if canonSessionLower != "" && holderCanon != "" && holderCanon == canonSessionLower {
			return true
		}
		if reqAgentLower != "" && strings.EqualFold(strings.TrimSpace(l.HolderAgentID), reqAgentTrim) {
			if differentSession(holderCanon) {
				return false
			}
			return true
		}
		if holderSessTrim == "" {
			if holderLow := strings.ToLower(strings.TrimSpace(l.HolderAgentID)); holderLow != "" {
				if _, ok := selfAliases[holderLow]; ok {
					return true
				}
			}
		}
		return false
	}

	isSelfAgent := func(a coord.AgentSummary) bool {
		aSessTrim := strings.TrimSpace(a.SessionID)
		aCanon := ""
		if coord.IsCanonicalSessionID(aSessTrim) {
			aCanon = strings.ToLower(aSessTrim)
		}
		if canonSessionLower != "" && aCanon != "" && aCanon == canonSessionLower {
			return true
		}
		differentExplicitSession := differentSession(aCanon)
		if aLow := strings.ToLower(strings.TrimSpace(a.AgentID)); aLow != "" {
			if reqAgentLower != "" && aLow == reqAgentLower && !differentExplicitSession {
				return true
			}
			if (aSessTrim == "" || !differentExplicitSession) && selfAliases != nil {
				if _, ok := selfAliases[aLow]; ok {
					return true
				}
			}
		}
		for _, al := range a.AliasIDs {
			alLow := strings.ToLower(strings.TrimSpace(al))
			if alLow == "" {
				continue
			}
			if differentExplicitSession {
				continue
			}
			if reqAgentLower != "" && alLow == reqAgentLower {
				return true
			}
			if _, ok := selfAliases[alLow]; ok {
				return true
			}
		}
		return false
	}

	candidates := make([]semanticOverlapCandidate, 0, 16)
	seenLeaseAgentSummary := make(map[string]struct{}, 8)
	seenLeaseSessionSummary := make(map[string]struct{}, 8)

	if coordSvc != nil {
		// 1. Active leases in the same canonical repo.
		leases := coordSvc.ListLeases(octx, coord.LeaseFilter{
			Repo:   targetRepo,
			Status: "active",
			Limit:  semanticOverlapLeaseFetchLimit,
		})
		leaseAdded := 0
		for _, l := range leases {
			if leaseAdded >= maxSemanticOverlapCandidatesPerKind {
				break
			}
			if l.State != "active" {
				continue
			}
			if excludeResKey != "" && coord.NormalizeResourceKey(l.Resource) == excludeResKey {
				continue
			}
			if isSelfLease(l) {
				continue
			}
			candText := strings.TrimSpace(l.Summary + " " + l.TaskRef)
			if candText == "" {
				continue
			}
			dedupText := strings.ToLower(strings.TrimSpace(l.Summary))
			if dedupText == "" {
				dedupText = strings.ToLower(candText)
			}
			if lAgentLow := strings.ToLower(strings.TrimSpace(l.HolderAgentID)); lAgentLow != "" {
				seenLeaseAgentSummary[lAgentLow+"\x00"+dedupText] = struct{}{}
			}
			if coord.IsCanonicalSessionID(l.HolderSessionID) {
				seenLeaseSessionSummary[strings.ToLower(strings.TrimSpace(l.HolderSessionID))+"\x00"+dedupText] = struct{}{}
			}
			candidates = append(candidates, semanticOverlapCandidate{
				item: SemanticOverlap{
					Kind:     "active_lease",
					Repo:     targetRepo,
					AgentID:  l.HolderAgentID,
					Resource: l.Resource,
					TaskRef:  l.TaskRef,
					Summary:  trimSemanticText(l.Summary, 200),
				},
				text: candText,
			})
			leaseAdded++
		}

		// 2. Active / online peer sessions in the same canonical repo.
		// CRITICAL: State MUST be "active_or_online" so recently active/push-connected
		// peers in "online" state are included. Fetch with headroom (Limit: 100) so
		// cross-repo SSE peers or self/duplicate rows cannot crowd out same-repo peers.
		agents, _ := coordSvc.ListActiveAgents(octx, coord.ActiveAgentsOptions{
			Repo:                    targetRepo,
			State:                   "active_or_online",
			Limit:                   semanticOverlapAgentFetchLimit,
			IncludeSubagentChildren: "none",
		})
		sessionAdded := 0
		for _, a := range agents {
			if sessionAdded >= maxSemanticOverlapCandidatesPerKind {
				break
			}
			if !a.IsActive || isInactiveOverlapStatus(a.Status) {
				continue
			}
			aRepo := strings.TrimSpace(s.canonicalRepoNameLocked(a.Repo))
			if aRepo == "" || !strings.EqualFold(aRepo, targetRepo) {
				continue
			}
			if isSelfAgent(a) {
				continue
			}
			candText := strings.TrimSpace(a.Summary + " " + a.TaskRef)
			if candText == "" {
				continue
			}
			dedupText := strings.ToLower(strings.TrimSpace(a.Summary))
			if dedupText == "" {
				dedupText = strings.ToLower(candText)
			}
			isLeaseDup := false
			if aLow := strings.ToLower(strings.TrimSpace(a.AgentID)); aLow != "" {
				if _, dup := seenLeaseAgentSummary[aLow+"\x00"+dedupText]; dup {
					isLeaseDup = true
				}
			}
			if !isLeaseDup && coord.IsCanonicalSessionID(a.SessionID) {
				if _, dup := seenLeaseSessionSummary[strings.ToLower(strings.TrimSpace(a.SessionID))+"\x00"+dedupText]; dup {
					isLeaseDup = true
				}
			}
			if !isLeaseDup {
				for _, al := range a.AliasIDs {
					if alLow := strings.ToLower(strings.TrimSpace(al)); alLow != "" {
						if _, dup := seenLeaseAgentSummary[alLow+"\x00"+dedupText]; dup {
							isLeaseDup = true
							break
						}
					}
				}
			}
			if isLeaseDup {
				continue
			}
			candidates = append(candidates, semanticOverlapCandidate{
				item: SemanticOverlap{
					Kind:    "active_session",
					Repo:    targetRepo,
					AgentID: a.AgentID,
					TaskRef: a.TaskRef,
					Summary: trimSemanticText(a.Summary, 200),
				},
				text: candText,
			})
			sessionAdded++
		}
	}

	// 3. Open GitHub issues/PRs in the same repo.
	if target.Engine != nil && octx.Err() == nil {
		if ghResp, ghErr := target.Engine.ListGitHubOpen(octx, search.GitHubOpenOptions{
			State:       "open",
			Scope:       "all",
			ExcludeBots: true,
			Limit:       semanticOverlapGitHubFetchLimit,
		}); ghErr == nil {
			ghAdded := 0
			for _, item := range ghResp.Items {
				if ghAdded >= maxSemanticOverlapCandidatesPerKind {
					break
				}
				if _, excluded := excludedIssues[item.Number]; excluded {
					continue
				}
				candText := strings.TrimSpace(item.Title + " " + strings.Join(item.Labels, " "))
				if candText == "" {
					continue
				}
				candidates = append(candidates, semanticOverlapCandidate{
					item: SemanticOverlap{
						Kind:   "open_github_issue",
						Repo:   targetRepo,
						Number: item.Number,
						Title:  trimSemanticText(item.Title, 200),
						URL:    item.URL,
					},
					text: candText,
				})
				ghAdded++
			}
		}
	}

	if len(candidates) == 0 || octx.Err() != nil {
		return nil
	}

	batchTexts := make([]string, 1+len(candidates))
	batchTexts[0] = queryText
	for i, c := range candidates {
		batchTexts[1+i] = c.text
	}

	vecs, embErr := target.Store.EmbedQueryBatch(octx, batchTexts)
	if embErr != nil || len(vecs) != len(batchTexts) {
		return nil
	}

	qVec := vecs[0]
	overlaps := make([]SemanticOverlap, 0, maxSemanticOverlapResults)
	for i, c := range candidates {
		rawScore := cosineSimilarity(qVec, vecs[1+i])
		if math.IsNaN(rawScore) || math.IsInf(rawScore, 0) || rawScore < defaultSemanticOverlapThreshold {
			continue
		}
		item := c.item
		item.Score = math.Round(rawScore*1000) / 1000
		overlaps = append(overlaps, item)
	}
	if len(overlaps) == 0 {
		return nil
	}

	kindRank := func(kind string) int {
		switch kind {
		case "active_lease":
			return 0
		case "active_session":
			return 1
		case "open_github_issue":
			return 2
		default:
			return 3
		}
	}
	sort.Slice(overlaps, func(i, j int) bool {
		if overlaps[i].Score != overlaps[j].Score {
			return overlaps[i].Score > overlaps[j].Score
		}
		ri, rj := kindRank(overlaps[i].Kind), kindRank(overlaps[j].Kind)
		if ri != rj {
			return ri < rj
		}
		if overlaps[i].AgentID != overlaps[j].AgentID {
			return overlaps[i].AgentID < overlaps[j].AgentID
		}
		if overlaps[i].Resource != overlaps[j].Resource {
			return overlaps[i].Resource < overlaps[j].Resource
		}
		if overlaps[i].Number != overlaps[j].Number {
			return overlaps[i].Number < overlaps[j].Number
		}
		if overlaps[i].Title != overlaps[j].Title {
			return overlaps[i].Title < overlaps[j].Title
		}
		return overlaps[i].Summary < overlaps[j].Summary
	})

	if len(overlaps) > maxSemanticOverlapResults {
		overlaps = overlaps[:maxSemanticOverlapResults]
	}
	return overlaps
}

func cosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		av := float64(a[i])
		bv := float64(b[i])
		dot += av * bv
		normA += av * av
		normB += bv * bv
	}
	if normA <= 0 || normB <= 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

func trimSemanticText(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-1]) + "…"
}

func isInactiveOverlapStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "done", "idle", "inactive", "failed", "offline":
		return true
	default:
		return false
	}
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// extractReferencedIssueNumbers parses explicit issue/PR numbers from task_ref
// and resource strings (e.g. "#42", "owner/repo#42", "owner/repo#PR-3848",
// "PR#42", "PR-42", "pr:42", "issue-42", "issue:42", ".../issues/42",
// ".../pull/42").
func extractReferencedIssueNumbers(texts ...string) map[int]struct{} {
	var out map[int]struct{}
	add := func(n int) {
		if n <= 0 {
			return
		}
		if out == nil {
			out = make(map[int]struct{}, 2)
		}
		out[n] = struct{}{}
	}
	prefixes := []string{"issues", "issue", "pulls", "pull", "github", "gh", "pr"}

	for _, raw := range texts {
		low := strings.ToLower(strings.TrimSpace(raw))
		if low == "" {
			continue
		}
		for i := 0; i < len(low); i++ {
			if low[i] == '#' {
				j := i + 1
				for j < len(low) && isASCIIDigit(low[j]) {
					j++
				}
				if j > i+1 && (j == len(low) || !isASCIIAlnum(low[j])) {
					if n, err := strconv.Atoi(low[i+1 : j]); err == nil && n > 0 {
						add(n)
					}
					i = j - 1
				}
				continue
			}
			if i > 0 && isASCIIAlnum(low[i-1]) {
				continue
			}
			for _, p := range prefixes {
				if !strings.HasPrefix(low[i:], p) {
					continue
				}
				sepIdx := i + len(p)
				if sepIdx >= len(low) {
					continue
				}
				sep := low[sepIdx]
				if sep != ':' && sep != '/' && sep != '#' && sep != '-' {
					continue
				}
				start := sepIdx + 1
				j := start
				for j < len(low) && isASCIIDigit(low[j]) {
					j++
				}
				if j > start && (j == len(low) || !isASCIIAlnum(low[j])) {
					if n, err := strconv.Atoi(low[start:j]); err == nil && n > 0 {
						add(n)
					}
					i = j - 1
				}
				break
			}
		}
	}
	return out
}

func formatSemanticOverlapNotice(overlaps []SemanticOverlap) string {
	if len(overlaps) == 0 {
		return ""
	}
	repo := overlaps[0].Repo
	var b strings.Builder
	if repo != "" {
		fmt.Fprintf(&b, "[TREEDB SEMANTIC OVERLAP: %d related active item(s) in %s]\n", len(overlaps), repo)
	} else {
		fmt.Fprintf(&b, "[TREEDB SEMANTIC OVERLAP: %d related active item(s)]\n", len(overlaps))
	}
	for _, ov := range overlaps {
		switch ov.Kind {
		case "active_lease":
			fmt.Fprintf(&b, "- [active_lease score=%.3f] agent=%s", ov.Score, ov.AgentID)
			if ov.Resource != "" {
				fmt.Fprintf(&b, " resource=%s", ov.Resource)
			}
			if ov.TaskRef != "" {
				fmt.Fprintf(&b, " task=%s", ov.TaskRef)
			}
			if ov.Summary != "" {
				fmt.Fprintf(&b, ": %s", trimSemanticText(ov.Summary, 140))
			}
			b.WriteByte('\n')
		case "active_session":
			fmt.Fprintf(&b, "- [active_session score=%.3f] agent=%s", ov.Score, ov.AgentID)
			if ov.TaskRef != "" {
				fmt.Fprintf(&b, " task=%s", ov.TaskRef)
			}
			if ov.Summary != "" {
				fmt.Fprintf(&b, ": %s", trimSemanticText(ov.Summary, 140))
			}
			b.WriteByte('\n')
		case "open_github_issue":
			fmt.Fprintf(&b, "- [open_github_issue score=%.3f] #%d", ov.Score, ov.Number)
			if ov.Title != "" {
				fmt.Fprintf(&b, ": %s", trimSemanticText(ov.Title, 140))
			}
			if ov.URL != "" {
				fmt.Fprintf(&b, " (%s)", ov.URL)
			}
			b.WriteByte('\n')
		default:
			fmt.Fprintf(&b, "- [%s score=%.3f] %s\n", ov.Kind, ov.Score, trimSemanticText(ov.Summary+" "+ov.Title, 140))
		}
	}
	b.WriteString("Coordinate via agent_message or inspect via get_github_thread before duplicating work.")
	return b.String()
}
