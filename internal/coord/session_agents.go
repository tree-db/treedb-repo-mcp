package coord

import (
	"sort"
	"strings"
)

// SessionAgent is what one agent published about itself for a session.
type SessionAgent struct {
	AgentID     string
	Repo        string
	Lane        string
	CurrentWork string
	DisplayName string
	LastSeenAt  int64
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
			AgentID: rec.AgentID, Repo: rec.Repo, Lane: rec.Lane, CurrentWork: rec.CurrentWork,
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
