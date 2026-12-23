package coord

import (
	"context"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// presenceExpirySec automatically expires dead inactive presence records
	// after 7 days of inactivity (unless holding an active lease or push stream).
	presenceExpirySec = 7 * 24 * 60 * 60
	// deadNoTurnExpirySec expires ephemeral hook/probe rows with zero turns
	// after 24 hours of inactivity so dead rows clean themselves up automatically.
	deadNoTurnExpirySec = 24 * 60 * 60
	// autoPruneIntervalSec throttles automatic lazy dead-row expiry.
	autoPruneIntervalSec = 10 * 60
)

// SubagentLink declares a parent -> child subagent relationship discovered
// passively from harness transcripts (e.g. Antigravity invoke_subagent) or
// reported explicitly.
type SubagentLink struct {
	SessionID string `json:"session_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	Role      string `json:"role,omitempty"`
}

// IsCanonicalSessionID reports whether sid is a specific, non-placeholder
// session identifier safe to coalesce across agent aliases.
func IsCanonicalSessionID(sid string) bool {
	return isCanonicalSessionID(sid)
}

func isCanonicalSessionID(sid string) bool {
	s := strings.TrimSpace(sid)
	if len(s) < 8 || utf8.RuneCountInString(s) > 120 {
		return false
	}
	// Avoid merging generic placeholder or reserved broadcast session IDs.
	low := strings.ToLower(s)
	if isBroadcastTarget(low) {
		return false
	}
	switch low {
	case "default", "unknown", "none", "local", "session", "session-1", "sess-1":
		return false
	}
	return true
}

// SessionKey is the form in which two session IDs are compared. It is empty for an
// ID that does not name one session.
func SessionKey(sessionID string) string {
	if !isCanonicalSessionID(sessionID) {
		return ""
	}
	return normalizePresenceSessionKey(sessionID)
}

func normalizePresenceSessionKey(sessionID string) string {
	return strings.ToLower(strings.TrimSpace(sessionID))
}

func isHarnessHookClient(client string) bool {
	switch strings.ToLower(strings.TrimSpace(client)) {
	case "antigravity", "codex", "claude-code", "pi", "agent-hook":
		return true
	default:
		return false
	}
}

func isGeneratedHookAgentID(agentID, sessionID string) bool {
	aid := strings.ToLower(strings.TrimSpace(agentID))
	sid := strings.ToLower(strings.TrimSpace(sessionID))
	if aid == "" {
		return true
	}
	if sid != "" && (aid == sid || aid == "pi-"+sid) {
		return true
	}
	// Strip non-alnum from sid prefix (8 chars) to match agy-<sid8>, agy-<repo>-<sid8>, codex-<sid8>, etc.
	var sb strings.Builder
	for _, r := range sid {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
			if sb.Len() == 8 {
				break
			}
		}
	}
	shortSID := sb.String()
	if shortSID != "" && strings.HasSuffix(aid, "-"+shortSID) {
		if strings.HasPrefix(aid, "agy-") || strings.HasPrefix(aid, "codex-") || strings.HasPrefix(aid, "claude-") || strings.HasPrefix(aid, "agent-hook-") {
			return true
		}
		if len(shortSID) == 8 && strings.HasPrefix(aid, "pi-") {
			return true
		}
	}
	return aid == "antigravity" || aid == "codex" || aid == "claude-code" || aid == "pi"
}

func mergeSubagentLinks(dst, src []SubagentLink) []SubagentLink {
	if len(src) == 0 {
		return dst
	}
	seen := make(map[string]int, len(dst)+len(src))
	out := make([]SubagentLink, 0, len(dst)+len(src))
	add := func(l SubagentLink) {
		sid := strings.TrimSpace(l.SessionID)
		aid := strings.TrimSpace(l.AgentID)
		role := trimRunes(l.Role, 80)
		if sid == "" && aid == "" {
			return
		}
		key := strings.ToLower(sid)
		if key == "" {
			key = "aid:" + strings.ToLower(aid)
		}
		if idx, ok := seen[key]; ok {
			if out[idx].Role == "" && role != "" {
				out[idx].Role = role
			}
			if out[idx].AgentID == "" && aid != "" {
				out[idx].AgentID = aid
			}
			if out[idx].SessionID == "" && sid != "" {
				out[idx].SessionID = sid
			}
			return
		}
		if len(out) >= 64 {
			return
		}
		seen[key] = len(out)
		out = append(out, SubagentLink{SessionID: sid, AgentID: aid, Role: role})
	}
	for _, l := range dst {
		add(l)
	}
	for _, l := range src {
		add(l)
	}
	return out
}

// coalesceAgentsBySession merges duplicate agent records that share the same
// canonical session_id (e.g., an automatic harness hook row `agy-<sid8>` and an
// explicit `register_turn` row `agy-gomap-wave-b` from the same conversation).
// This prevents split active/inactive states and double-counted token totals.
func coalesceAgentsBySession(byAgent map[string]*AgentSummary) []*AgentSummary {
	groups := make(map[string][]*AgentSummary, len(byAgent))
	var standalone []*AgentSummary
	for _, a := range byAgent {
		if a == nil {
			continue
		}
		if isCanonicalSessionID(a.SessionID) {
			key := normalizePresenceSessionKey(a.SessionID)
			groups[key] = append(groups[key], a)
		} else {
			standalone = append(standalone, a)
		}
	}

	result := make([]*AgentSummary, 0, len(groups)+len(standalone))
	result = append(result, standalone...)

	for _, members := range groups {
		if len(members) == 1 {
			result = append(result, members[0])
			continue
		}
		// Sort deterministically: most recently seen first, then AgentID.
		sort.Slice(members, func(i, j int) bool {
			if members[i].LastSeenAt != members[j].LastSeenAt {
				return members[i].LastSeenAt > members[j].LastSeenAt
			}
			return members[i].AgentID < members[j].AgentID
		})

		// Pick the friendliest display AgentID: prefer non-generated names (e.g.
		// agy-gomap-wave-b) over generated hook IDs (agy-90dbc0c1), breaking ties
		// by most recently seen.
		primaryName := members[0].AgentID
		bestFriendlySeen := int64(-1)
		for _, m := range members {
			if !isGeneratedHookAgentID(m.AgentID, m.SessionID) && m.LastSeenAt > bestFriendlySeen {
				primaryName = m.AgentID
				bestFriendlySeen = m.LastSeenAt
			}
		}

		// Pick authoritative live status: if a harness hook member exists and is
		// recent (within 60s of the newest event or newer), its status (especially
		// Stop fullyIdle=true -> idle) is authoritative.
		freshest := members[0].LastSeenAt
		authStatus := members[0].Status
		var bestHook *AgentSummary
		for _, m := range members {
			if isHarnessHookClient(m.Client) {
				if bestHook == nil || m.LastSeenAt > bestHook.LastSeenAt {
					bestHook = m
				}
			}
		}
		if bestHook != nil && (bestHook.LastSeenAt >= freshest-60 || isInactiveTurnStatus(bestHook.Status)) && bestHook.LastSeenAt >= freshest-120 {
			authStatus = bestHook.Status
		}

		merged := &AgentSummary{
			AgentID:     primaryName,
			SessionID:   members[0].SessionID,
			Status:      authStatus,
			LastSeenAt:  members[0].LastSeenAt,
			LastSeenISO: members[0].LastSeenISO,
			Members:     members,
		}

		aliasSet := make(map[string]bool)
		transportSet := make(map[string]bool)
		leaseResSet := make(map[string]bool)
		for _, m := range members {
			if !strings.EqualFold(m.AgentID, primaryName) && m.AgentID != "" {
				aliasSet[m.AgentID] = true
			}
			for _, al := range m.AliasIDs {
				if !strings.EqualFold(al, primaryName) && al != "" {
					aliasSet[al] = true
				}
			}
			if merged.Host == "" && m.Host != "" {
				merged.Host = m.Host
			}
			if merged.Client == "" && m.Client != "" {
				merged.Client = m.Client
			} else if !isHarnessHookClient(merged.Client) && isHarnessHookClient(m.Client) {
				merged.Client = m.Client
			}
			if merged.Model == "" && m.Model != "" {
				merged.Model = m.Model
			}
			if merged.Repo == "" && m.Repo != "" {
				merged.Repo = m.Repo
			}
			if merged.Branch == "" && m.Branch != "" {
				merged.Branch = m.Branch
			}
			if merged.TaskRef == "" && m.TaskRef != "" {
				merged.TaskRef = m.TaskRef
			}
			if merged.Summary == "" && m.Summary != "" {
				merged.Summary = m.Summary
			}
			if merged.Lane == "" && m.Lane != "" {
				merged.Lane = m.Lane
			}
			if merged.CurrentWork == "" && m.CurrentWork != "" && authStatus != "done" && authStatus != "idle" && authStatus != "offline" {
				merged.CurrentWork, merged.WorkUpdatedAt = m.CurrentWork, m.WorkUpdatedAt
			}
			if merged.WorkSummary == "" && m.WorkSummary != "" {
				merged.WorkSummary = m.WorkSummary
			}
			if len(merged.NextSteps) == 0 && len(m.NextSteps) > 0 {
				merged.NextSteps = append([]string(nil), m.NextSteps...)
			}
			if merged.LastTool == "" && m.LastTool != "" {
				merged.LastTool = m.LastTool
			}
			if merged.ParentSessionID == "" && m.ParentSessionID != "" {
				merged.ParentSessionID = m.ParentSessionID
			}
			if merged.ParentAgentID == "" && m.ParentAgentID != "" {
				merged.ParentAgentID = m.ParentAgentID
			}
			if merged.SubagentRole == "" && m.SubagentRole != "" {
				merged.SubagentRole = m.SubagentRole
			}
			if merged.DisplayName == "" && m.DisplayName != "" {
				merged.DisplayName = m.DisplayName
			}
			if merged.LatestPromptPreview == "" && m.LatestPromptPreview != "" {
				merged.LatestPromptPreview = m.LatestPromptPreview
			}
			if merged.ActiveRepo == "" && m.ActiveRepo != "" {
				merged.ActiveRepo = m.ActiveRepo
			}
			if merged.ResumeCommand == "" && m.ResumeCommand != "" {
				merged.ResumeCommand = m.ResumeCommand
			}
			merged.SubagentChildren = mergeSubagentLinks(merged.SubagentChildren, m.SubagentChildren)

			if m.PushConnected {
				merged.PushConnected = true
			}
			if m.WatchConnected {
				merged.WatchConnected = true
			}
			merged.PushStreams += m.PushStreams
			for _, tr := range m.PushTransports {
				transportSet[tr] = true
			}
			merged.ActiveLeaseCount += m.ActiveLeaseCount
			merged.StaleLeaseCount += m.StaleLeaseCount
			for _, lr := range m.LeasedResources {
				leaseResSet[lr] = true
			}
			// UnreadCount and UrgentUnreadCount are computed AFTER session coalescing
			// in ListActiveAgents using each coalesced agent's unified session identity
			// to avoid N× double-counting across session aliases.
			merged.TurnCount += m.TurnCount
			merged.CallCount += m.CallCount

			// Take the highest monotonic token snapshot (same conversation transcript,
			// so summing would double-count!).
			if m.TokenTotal > merged.TokenTotal || (m.TokenTotal == merged.TokenTotal && m.TokenInputTotal > merged.TokenInputTotal) {
				merged.TokenInputTotal = m.TokenInputTotal
				merged.TokenUncachedInput = m.TokenUncachedInput
				merged.TokenCacheRead = m.TokenCacheRead
				merged.TokenCacheWrite = m.TokenCacheWrite
				merged.TokenOutputTotal = m.TokenOutputTotal
				merged.TokenTotal = m.TokenTotal
				merged.TokenCacheHitPct = m.TokenCacheHitPct
			}
			if m.LLMCalls > merged.LLMCalls || (m.LLMCalls == merged.LLMCalls && m.LLMCacheHits > merged.LLMCacheHits) {
				merged.LLMCalls = m.LLMCalls
				merged.LLMCacheHits = m.LLMCacheHits
				merged.LLMCacheHitPct = m.LLMCacheHitPct
			}
		}
		for al := range aliasSet {
			merged.AliasIDs = append(merged.AliasIDs, al)
		}
		sort.Strings(merged.AliasIDs)
		for tr := range transportSet {
			merged.PushTransports = append(merged.PushTransports, tr)
		}
		sort.Strings(merged.PushTransports)
		for lr := range leaseResSet {
			merged.LeasedResources = append(merged.LeasedResources, lr)
		}
		sort.Strings(merged.LeasedResources)
		result = append(result, merged)
	}
	return result
}

// resolveSubagentLinks resolves parent <-> child relationships across coalesced
// agents, propagates roles from parent transcripts onto child rows, computes
// deduplicated total/active/historical subagent counts, keeps parents with
// active subagents visible in Active Now, and optionally compacts each parent's
// SubagentChildren slice according to includeChildren (""/"all" | "active_only" | "none").
func resolveSubagentLinks(agents []*AgentSummary, includeChildren string) {
	bySession := make(map[string]*AgentSummary, len(agents))
	byID := make(map[string]*AgentSummary, len(agents)*2)
	for _, a := range agents {
		if a == nil {
			continue
		}
		if sid := strings.ToLower(strings.TrimSpace(a.SessionID)); sid != "" {
			bySession[sid] = a
		}
		if aid := strings.ToLower(strings.TrimSpace(a.AgentID)); aid != "" {
			byID[aid] = a
		}
		for _, al := range a.AliasIDs {
			if alLow := strings.ToLower(strings.TrimSpace(al)); alLow != "" {
				byID[alLow] = a
			}
		}
	}

	matchLinkChild := func(parent *AgentSummary, ch SubagentLink) *AgentSummary {
		var child *AgentSummary
		if sid := strings.ToLower(strings.TrimSpace(ch.SessionID)); sid != "" {
			child = bySession[sid]
		}
		if child == nil && ch.AgentID != "" {
			child = byID[strings.ToLower(strings.TrimSpace(ch.AgentID))]
		}
		if child == parent {
			return nil
		}
		return child
	}

	// 1. Propagate parent -> child hints declared in parent.SubagentChildren.
	for _, parent := range agents {
		if parent == nil || len(parent.SubagentChildren) == 0 {
			continue
		}
		for _, ch := range parent.SubagentChildren {
			child := matchLinkChild(parent, ch)
			if child == nil {
				continue
			}
			if child.ParentSessionID == "" && parent.SessionID != "" {
				child.ParentSessionID = parent.SessionID
			}
			if child.ParentAgentID == "" {
				child.ParentAgentID = parent.AgentID
			}
			if child.SubagentRole == "" && ch.Role != "" {
				child.SubagentRole = ch.Role
			}
		}
	}

	// 2. Resolve ParentAgentID from ParentSessionID (e.g. Codex parent_thread_id)
	//    and build the deduplicated set of live child AgentSummary rows per parent.
	liveChildren := make(map[*AgentSummary]map[*AgentSummary]struct{}, len(agents))
	childParent := make(map[*AgentSummary]*AgentSummary, len(agents))
	for _, child := range agents {
		if child == nil {
			continue
		}
		var parent *AgentSummary
		if psid := strings.ToLower(strings.TrimSpace(child.ParentSessionID)); psid != "" {
			parent = bySession[psid]
		}
		if parent == nil && child.ParentAgentID != "" {
			parent = byID[strings.ToLower(strings.TrimSpace(child.ParentAgentID))]
		}
		if parent == nil || parent == child {
			continue
		}
		child.ParentAgentID = parent.AgentID
		if child.ParentSessionID == "" && parent.SessionID != "" {
			child.ParentSessionID = parent.SessionID
		}
		set := liveChildren[parent]
		if set == nil {
			set = make(map[*AgentSummary]struct{}, 2)
			liveChildren[parent] = set
		}
		set[child] = struct{}{}
		childParent[child] = parent
	}

	// 3. Compute deduplicated total, active, and historical subagent counts per
	//    parent across live child rows and stored SubagentChildren links.
	for _, parent := range agents {
		if parent == nil {
			continue
		}
		live := liveChildren[parent]
		var histKeys map[string]struct{}
		for _, ch := range parent.SubagentChildren {
			if child := matchLinkChild(parent, ch); child != nil {
				if childParent[child] == nil {
					if live == nil {
						live = make(map[*AgentSummary]struct{}, 2)
						liveChildren[parent] = live
					}
					live[child] = struct{}{}
					childParent[child] = parent
				}
				continue
			}
			key := ""
			if sid := strings.ToLower(strings.TrimSpace(ch.SessionID)); sid != "" {
				key = "sid:" + sid
			} else if aid := strings.ToLower(strings.TrimSpace(ch.AgentID)); aid != "" {
				key = "aid:" + aid
			}
			if key == "" {
				continue
			}
			if histKeys == nil {
				histKeys = make(map[string]struct{}, len(parent.SubagentChildren))
			}
			histKeys[key] = struct{}{}
		}
		total := len(live) + len(histKeys)
		active := 0
		for child := range live {
			if child.IsActive {
				active++
			}
		}
		parent.SubagentCount = total
		parent.ActiveSubagentCount = active
		parent.HistoricalSubagentCount = total - active
	}

	// 4. Keep any parent with an active child subagent in Active Now (before pruning).
	for _, parent := range agents {
		if parent != nil && parent.ActiveSubagentCount > 0 && !parent.IsActive {
			parent.IsActive = true
			if parent.State == "inactive" || parent.State == "offline" {
				parent.State = "active"
			}
		}
	}

	// 5. Filter SubagentChildren payload per includeChildren mode.
	switch strings.ToLower(strings.TrimSpace(includeChildren)) {
	case "none":
		for _, parent := range agents {
			if parent != nil {
				parent.SubagentChildren = nil
			}
		}
	case "active_only":
		for _, parent := range agents {
			if parent == nil || len(parent.SubagentChildren) == 0 {
				continue
			}
			var activeLinks []SubagentLink
			for _, ch := range parent.SubagentChildren {
				if child := matchLinkChild(parent, ch); child != nil && child.IsActive {
					activeLinks = append(activeLinks, ch)
				}
			}
			parent.SubagentChildren = activeLinks
		}
	}
}

func hasPresenceUsage(rec AgentPresenceRecord) bool {
	return rec.TokenInputTotal > 0 ||
		rec.TokenCacheRead > 0 ||
		rec.TokenCacheWrite > 0 ||
		rec.TokenOutputTotal > 0 ||
		rec.TokenTotal > 0 ||
		rec.LLMCalls > 0 ||
		rec.LLMCacheHits > 0
}

// PruneStalePresence deletes expired inactive presence records (older than
// maxAgeSec, defaulting to 7 days) and optionally removes redundant split
// duplicate records sharing the same canonical session_id. Records with active
// leases or live push streams are never pruned.
func (s *Service) PruneStalePresence(_ context.Context, maxAgeSec int64, removeDuplicates bool) (int, error) {
	if s == nil || s.readOnly {
		return 0, nil
	}
	if maxAgeSec <= 0 {
		maxAgeSec = presenceExpirySec
	}
	nowUnix := s.now().Unix()
	cutoff := nowUnix - maxAgeSec

	// Protect agents with live push streams or active leases.
	protected := make(map[string]bool)
	if s.broker != nil {
		for _, snap := range s.broker.Snapshot() {
			protected[strings.ToLower(strings.TrimSpace(snap.AgentID))] = true
		}
	}
	for _, l := range s.ListLeases(context.Background(), LeaseFilter{Status: "active", Limit: 500}) {
		protected[strings.ToLower(strings.TrimSpace(l.HolderAgentID))] = true
	}

	s.mu.RLock()
	if s.closed || s.presenceCol == nil {
		s.mu.RUnlock()
		return 0, nil
	}
	var all []AgentPresenceRecord
	_ = forEachDoc(s.presenceCol, func(_, val []byte) error {
		var rec AgentPresenceRecord
		if DecodeAgentPresenceRecord(val, &rec) == nil && rec.AgentLower != "" {
			all = append(all, rec)
		}
		return nil
	})
	s.mu.RUnlock()

	toDelete := make(map[string]bool)

	// 1. Mark expired dead rows (24h for ephemeral zero-turn rows, maxAgeSec for all others).
	shortCutoff := nowUnix - deadNoTurnExpirySec
	if cutoff > shortCutoff {
		shortCutoff = cutoff
	}
	for _, rec := range all {
		if protected[rec.AgentLower] {
			continue
		}
		if rec.LastSeenAt > 0 && (rec.LastSeenAt < cutoff || (rec.TurnCount == 0 && rec.LastSeenAt < shortCutoff)) {
			toDelete[rec.AgentLower] = true
		}
	}

	// 2. Optionally remove redundant split-identity duplicates for the same
	//    canonical session_id, preserving the friendly non-generated agent row
	//    (which carries summary/task_ref/repo) and the freshest hook row.
	if removeDuplicates {
		bySess := make(map[string][]AgentPresenceRecord)
		for _, rec := range all {
			if toDelete[rec.AgentLower] || !isCanonicalSessionID(rec.SessionID) {
				continue
			}
			key := normalizePresenceSessionKey(rec.SessionID)
			bySess[key] = append(bySess[key], rec)
		}
		for _, members := range bySess {
			if len(members) <= 1 {
				continue
			}
			var hookRows, friendlyRows []AgentPresenceRecord
			for _, m := range members {
				if isGeneratedHookAgentID(m.AgentID, m.SessionID) {
					hookRows = append(hookRows, m)
				} else {
					friendlyRows = append(friendlyRows, m)
				}
			}
			// Keep all active/recent friendly aliases (seen within 24h) so unified
			// session mailboxes, acks, and piggyback delivery never lose live alias
			// bindings; prune redundant stale hook rows (>1h) and stale friendly
			// duplicates (>24h).
			sortByFresh := func(s []AgentPresenceRecord) {
				sort.Slice(s, func(i, j int) bool {
					if s[i].LastSeenAt != s[j].LastSeenAt {
						return s[i].LastSeenAt > s[j].LastSeenAt
					}
					return s[i].TokenTotal > s[j].TokenTotal
				})
			}
			sortByFresh(hookRows)
			sortByFresh(friendlyRows)
			for _, dup := range hookRows[min(1, len(hookRows)):] {
				if !protected[dup.AgentLower] && !hasPresenceUsage(dup) && dup.LastSeenAt > 0 && nowUnix-dup.LastSeenAt > 3600 {
					toDelete[dup.AgentLower] = true
				}
			}
			for _, dup := range friendlyRows[min(1, len(friendlyRows)):] {
				if !protected[dup.AgentLower] && !hasPresenceUsage(dup) && dup.LastSeenAt > 0 && nowUnix-dup.LastSeenAt > deadNoTurnExpirySec {
					toDelete[dup.AgentLower] = true
				}
			}
		}
	}

	if len(toDelete) == 0 {
		return 0, nil
	}

	s.presenceWriteMu.Lock()
	deleted := 0
	for low := range toDelete {
		const maxPruneDeleteAttempts = 16
		for attempt := 0; attempt < maxPruneDeleteAttempts; attempt++ {
			var unlock func()
			if attempt >= 2 {
				unlock = s.lockWriteExclusive()
			} else {
				unlock = s.lockWrite()
			}
			if s.closed || s.presenceCol == nil {
				unlock()
				s.presenceWriteMu.Unlock()
				return deleted, nil
			}
			if attempt > 0 && s.manager != nil {
				if reopened, rErr := s.manager.OpenCollection(ColAgentPresence); rErr == nil && reopened != nil {
					s.presenceCol = reopened
				}
			}
			ok, dErr := s.presenceCol.DeleteDocument([]byte(low))
			if dErr == nil && ok {
				deleted++
				s.presenceCount.Add(-1)
			}
			unlock()
			if dErr == nil || !isRetriableRootPublishErr(dErr) {
				break
			}
			if attempt+1 < maxPruneDeleteAttempts {
				time.Sleep(retryBackoff(attempt))
			}
		}
	}
	s.presenceWriteMu.Unlock()
	if deleted > 0 {
		_ = s.flushUnlocked()
	}

	if deleted > 0 {
		s.presence.cacheMu.Lock()
		for low := range toDelete {
			delete(s.presence.cache, low)
		}
		s.presence.cacheMu.Unlock()
	}
	return deleted, nil
}
