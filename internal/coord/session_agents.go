package coord

import (
	"context"
	"slices"
	"sort"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

// SessionAgent is what one agent published about itself for a session.
type SessionAgent struct {
	AgentID        string
	Repo           string
	RegisteredRepo string
	Lane           string
	CurrentWork    string
	DisplayName    string
	LastSeenAt     int64

	// Set only by SessionPresences.
	Model  string
	Client string
}

// Title is the lane, else the current work, else the display name.
func (a SessionAgent) Title() string {
	for _, v := range []string{a.Lane, a.CurrentWork, a.DisplayName} {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// SessionAgents looks up many sessions at once. Keys are lowercase session IDs,
// and each list is newest first. Placeholder and unknown sessions are left out.
func (s *Service) SessionAgents(sessionIDs []string) map[string][]SessionAgent {
	if s == nil || len(sessionIDs) == 0 {
		return nil
	}
	want := make(map[string]map[string]SessionAgent, len(sessionIDs)) // session -> agent -> record
	for _, id := range sessionIDs {
		if isCanonicalSessionID(id) {
			want[normalizePresenceSessionKey(id)] = nil
		}
	}
	if len(want) == 0 {
		return nil
	}
	add := func(rec *AgentPresenceRecord) {
		key := normalizePresenceSessionKey(rec.SessionID)
		agents, ok := want[key]
		if !ok || rec.AgentID == "" {
			return
		}
		if agents == nil {
			agents = make(map[string]SessionAgent, 1)
			want[key] = agents
		}
		agents[strings.ToLower(strings.TrimSpace(rec.AgentID))] = SessionAgent{
			AgentID: rec.AgentID, Repo: rec.Repo, RegisteredRepo: rec.RegisteredRepo,
			Lane: rec.Lane, CurrentWork: rec.CurrentWork,
			DisplayName: rec.DisplayName, LastSeenAt: rec.LastSeenAt,
		}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.presenceCol != nil && !s.closed && (!s.readOnly || collectionHasIndex(s.presenceCol, "session_lower")) {
		var ids [][]byte
		for key := range want {
			if found, err := s.presenceCol.FindByIndexValue("session_lower", key); err == nil {
				s.stats.recordIndexed(ColAgentPresence, "session_lower")
				ids = append(ids, found...)
			}
		}
		recs := s.loadPresenceByIDsLocked(ids)
		for i := range recs {
			add(&recs[i])
		}
	}
	// The cache can be newer than the stored record, so it wins.
	if s.presence != nil {
		s.presence.cacheMu.Lock()
		for _, entry := range s.presence.cache {
			add(&entry.rec)
		}
		s.presence.cacheMu.Unlock()
	}

	out := make(map[string][]SessionAgent, len(want))
	for key, agents := range want {
		if len(agents) == 0 {
			continue
		}
		list := make([]SessionAgent, 0, len(agents))
		for _, a := range agents {
			list = append(list, a)
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].LastSeenAt != list[j].LastSeenAt {
				return list[i].LastSeenAt > list[j].LastSeenAt
			}
			return list[i].AgentID < list[j].AgentID
		})
		out[key] = list
	}
	return out
}

// SessionRepo returns the repo explicitly registered for sessionID (via
// register_turn or explicit TouchPresence; passive MCP tool touches do not set
// or overwrite it). When multiple agents share a session, an agent matching
// agentID (case-insensitive) with a non-empty registered repo is preferred,
// followed by the most recently seen agent with a non-empty registered repo.
// Returns "" for unknown or non-canonical sessions, or when no registered agent
// has a registered repo.
func (s *Service) SessionRepo(sessionID, agentID string) string {
	if s == nil || !isCanonicalSessionID(sessionID) {
		return ""
	}
	bySession := s.SessionAgents([]string{sessionID})
	agents := bySession[normalizePresenceSessionKey(sessionID)]
	if len(agents) == 0 {
		return ""
	}
	wantAgent := strings.TrimSpace(agentID)
	var fallback string
	for i := range agents {
		repo := strings.TrimSpace(agents[i].RegisteredRepo)
		if repo == "" {
			continue
		}
		if wantAgent != "" && strings.EqualFold(agents[i].AgentID, wantAgent) {
			return repo
		}
		if fallback == "" {
			fallback = repo
		}
	}
	return fallback
}

// RegisteredAgent is the name of an agent and the session it is in.
type RegisteredAgent struct {
	AgentID, SessionID, Repo string
}

// Sessions returns the session to find the agent's traces by. Most clients do not
// record the name that an agent registered with. A client and the agent may write the
// ID in different letter case, and traces are looked up by the exact ID, so it comes
// as registered, in lower and in upper case.
func (a RegisteredAgent) Sessions() []string {
	if SessionKey(a.SessionID) == "" {
		return nil
	}
	id := strings.TrimSpace(a.SessionID)
	var ids []string
	for _, v := range []string{id, strings.ToLower(id), strings.ToUpper(id)} {
		if !slices.Contains(ids, v) {
			ids = append(ids, v)
		}
	}
	return ids
}

// RegisteredAgent looks up an agent by its ID, in any case.
func (s *Service) RegisteredAgent(agentID string) (RegisteredAgent, bool) {
	low := strings.ToLower(strings.TrimSpace(agentID))
	if s == nil || low == "" {
		return RegisteredAgent{}, false
	}
	rec := s.presenceRecord(low)
	return RegisteredAgent{AgentID: rec.AgentID, SessionID: rec.SessionID, Repo: rec.Repo}, rec.AgentID != ""
}

// presenceRecord reads the record of an agent from the cache, else from the store.
func (s *Service) presenceRecord(agentLower string) AgentPresenceRecord {
	if s.presence != nil {
		s.presence.cacheMu.Lock()
		cached, ok := s.presence.cache[agentLower]
		s.presence.cacheMu.Unlock()
		if ok {
			return cached.rec
		}
	}
	var rec AgentPresenceRecord
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.closed && s.presenceCol != nil {
		if raw, err := doccodec.GetJSON(s.presenceCol, []byte(agentLower)); err == nil && len(raw) > 0 {
			_ = DecodeAgentPresenceRecord(raw, &rec)
		}
	}
	return rec
}

// SessionPresence is what the agents of one session published.
type SessionPresence struct {
	SessionKey  string // empty when the agent named no usable session
	SessionID   string
	Status      string // the activity state that the Agents page shows
	FirstSeenAt int64  // 0 when not known
	LastSeenAt  int64
	Agents      []SessionAgent // newest first
}

// SessionPresences lists the sessions that agents registered. Agents of repos that
// allowRepo refuses are left out. Nil allows every repo.
func (s *Service) SessionPresences(ctx context.Context, allowRepo func(string) bool) []SessionPresence {
	agents, _ := s.ListActiveAgents(ctx, ActiveAgentsOptions{
		PresenceOnly: true, Unlimited: true,
		IncludeSubagentChildren: "none", AllowRepo: allowRepo,
	})
	out := make([]SessionPresence, len(agents))
	for i := range agents {
		a := &agents[i]
		members := a.Members
		if len(members) == 0 {
			members = []*AgentSummary{a}
		}
		p := SessionPresence{
			SessionKey: SessionKey(a.SessionID), SessionID: strings.TrimSpace(a.SessionID),
			Status: a.ActivityState, LastSeenAt: a.LastSeenAt,
			Agents: make([]SessionAgent, len(members)),
		}
		for j, m := range members {
			if m.FirstSeenAt > 0 && (p.FirstSeenAt == 0 || m.FirstSeenAt < p.FirstSeenAt) {
				p.FirstSeenAt = m.FirstSeenAt
			}
			client := m.Client
			if slices.Contains(m.PushTransports, client) {
				client = "" // how the agent is connected, not what it is
			}
			p.Agents[j] = SessionAgent{
				AgentID: m.AgentID, Repo: m.Repo, Lane: m.Lane, CurrentWork: m.CurrentWork,
				DisplayName: m.DisplayName, LastSeenAt: m.LastSeenAt, Model: m.Model, Client: client,
			}
		}
		out[i] = p
	}
	return out
}
