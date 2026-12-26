package coord

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

const (
	DefaultComputeWaitTTLSec            = 4 * 3600 // 14400s (4h)
	MinComputeWaitTTLSec                = 60       // 1 minute
	MaxComputeWaitTTLSec                = 24 * 3600
	DefaultComputeAckTimeoutSec         = 60 // 60s ack-to-accept offer window
	DefaultComputeMaxMissedAcks         = 2
	DefaultComputeWaitlistSweepInterval = 5 * time.Second
	computeSchedulerAgentID             = "treedb-compute-scheduler"
	waiterActivePresenceWindowSec       = 15 * 60 // 15m presence recency for active/online requeue
)

// ComputeWaiterRecord is a durable FIFO waitlist entry stored in TreeDB (compute_waiters).
type ComputeWaiterRecord struct {
	WaiterID       string   `json:"waiter_id"`
	AgentID        string   `json:"agent_id"`
	AgentLower     string   `json:"agent_lower,omitempty"`
	SessionID      string   `json:"session_id,omitempty"`
	HostID         string   `json:"host_id,omitempty"`
	HostIDs        []string `json:"host_ids,omitempty"`
	ExcludeHosts   []string `json:"exclude_hosts,omitempty"`
	Workload       string   `json:"workload"`
	Repo           string   `json:"repo,omitempty"`
	TaskRef        string   `json:"task_ref,omitempty"`
	Slots          int      `json:"slots"`
	Exclusive      bool     `json:"exclusive,omitempty"`
	EstMemGB       float64  `json:"est_mem_gb,omitempty"`
	RequireTags    []string `json:"require_tags,omitempty"`
	RequireAnyTags []string `json:"require_any_tags,omitempty"`
	PreferTags     []string `json:"prefer_tags,omitempty"`
	AllowCloud     bool     `json:"allow_cloud,omitempty"`
	TTLSec         int64    `json:"ttl_sec,omitempty"`
	WaitTTLSec     int64    `json:"wait_ttl_sec,omitempty"`
	CreatedAt      int64    `json:"created_at"`
	CreatedAtISO   string   `json:"created_at_iso,omitempty"`
	CreatedSeq     int64    `json:"created_seq,omitempty"`
	UpdatedAt      int64    `json:"updated_at"`
	UpdatedAtISO   string   `json:"updated_at_iso,omitempty"`
	ExpiresAt      int64    `json:"expires_at"`
	ExpiresAtISO   string   `json:"expires_at_iso,omitempty"`
	MissedAcks     int      `json:"missed_acks,omitempty"`
	MaxMissedAcks  int      `json:"max_missed_acks,omitempty"`
	QueuePosition  int      `json:"queue_position,omitempty"`
}

// ComputeAcceptInput accepts a pending_ack compute lease offer.
type ComputeAcceptInput struct {
	LeaseID   string `json:"lease_id"`
	AgentID   string `json:"agent_id"`
	SessionID string `json:"session_id,omitempty"`
}

// ComputeDeclineInput declines a pending_ack compute lease offer.
type ComputeDeclineInput struct {
	LeaseID   string `json:"lease_id"`
	AgentID   string `json:"agent_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// ComputeCancelWaitInput removes one or all waitlist entries for an agent.
type ComputeCancelWaitInput struct {
	WaiterID  string `json:"waiter_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// ComputeWaitlistSweeperConfig configures the background compute waitlist sweeper.
type ComputeWaitlistSweeperConfig struct {
	Interval time.Duration
	Logf     func(format string, args ...any)
}

func newComputeWaiterID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "cwait_" + hex.EncodeToString(b[:])
}

func clampComputeWaitTTL(sec int64) int64 {
	if sec <= 0 {
		return DefaultComputeWaitTTLSec
	}
	if sec < MinComputeWaitTTLSec {
		return MinComputeWaitTTLSec
	}
	if sec > MaxComputeWaitTTLSec {
		return MaxComputeWaitTTLSec
	}
	return sec
}

func (s *Service) nextWaiterSeqLocked() int64 {
	s.waiterSeq++
	return s.waiterSeq
}

func sortWaitersFIFO(waiters []ComputeWaiterRecord) {
	sort.Slice(waiters, func(i, j int) bool {
		if waiters[i].CreatedAt != waiters[j].CreatedAt {
			return waiters[i].CreatedAt < waiters[j].CreatedAt
		}
		if waiters[i].CreatedSeq != waiters[j].CreatedSeq {
			return waiters[i].CreatedSeq < waiters[j].CreatedSeq
		}
		return waiters[i].WaiterID < waiters[j].WaiterID
	})
}

func (s *Service) loadComputeWaitersLocked(now time.Time) []ComputeWaiterRecord {
	if s.computeWaiterCol == nil {
		return nil
	}
	nowUnix := now.Unix()
	var out []ComputeWaiterRecord
	_ = forEachDoc(s.computeWaiterCol, func(_, doc []byte) error {
		var w ComputeWaiterRecord
		if DecodeComputeWaiterRecord(doc, &w) == nil && w.WaiterID != "" {
			if w.ExpiresAt > 0 && nowUnix > w.ExpiresAt {
				return nil
			}
			out = append(out, w)
		}
		return nil
	})
	sortWaitersFIFO(out)
	for i := range out {
		out[i].QueuePosition = i + 1
	}
	return out
}

func (s *Service) loadAllComputeWaitersRawLocked() []ComputeWaiterRecord {
	if s.computeWaiterCol == nil {
		return nil
	}
	var out []ComputeWaiterRecord
	_ = forEachDoc(s.computeWaiterCol, func(_, doc []byte) error {
		var w ComputeWaiterRecord
		if DecodeComputeWaiterRecord(doc, &w) == nil && w.WaiterID != "" {
			out = append(out, w)
		}
		return nil
	})
	sortWaitersFIFO(out)
	return out
}

func (s *Service) hasWaitersOrPendingAcksLocked() bool {
	if s.computeWaiterCol != nil {
		found := false
		_ = forEachDoc(s.computeWaiterCol, func(_, _ []byte) error {
			found = true
			return errStopScan
		})
		if found {
			return true
		}
	}
	if s.computeLeaseCol != nil {
		if !s.readOnly && s.computeLeaseCacheLoaded {
			for id := range s.computeOpenLeaseIDs {
				if l, ok := s.computeLeaseCache[id]; ok && l.State == "pending_ack" {
					return true
				}
			}
			return false
		}
		found := false
		_ = forEachDoc(s.computeLeaseCol, func(_, doc []byte) error {
			var l ComputeLeaseRecord
			if DecodeComputeLeaseRecord(doc, &l) == nil && l.State == "pending_ack" {
				found = true
				return errStopScan
			}
			return nil
		})
		if found {
			return true
		}
	}
	return false
}

var errStopScan = errors.New("stop scan")

// isAgentActiveOnlineLocked checks agent_presence to see whether agentID (and
// when canonical, specifically sessionID) is currently working/online/active
// within waiterActivePresenceWindowSec (15m). Legacy offers without a canonical
// session ID fall back to matching agentID alone.
func (s *Service) isAgentActiveOnlineLocked(agentID, sessionID string, nowUnix int64) bool {
	aidLow := strings.ToLower(strings.TrimSpace(agentID))
	if aidLow == "" {
		return false
	}
	sessTrim := strings.TrimSpace(sessionID)
	requireSess := isCanonicalSessionID(sessTrim)
	if requireSess {
		sessLow := strings.ToLower(sessTrim)
		if s.presence != nil {
			s.presence.cacheMu.Lock()
			ts := s.presence.sessionLastActive[presenceSessionActivityKey(aidLow, sessLow)]
			s.presence.cacheMu.Unlock()
			if ts > 0 && nowUnix-ts <= waiterActivePresenceWindowSec {
				return true
			}
		}
		if s.broker != nil {
			bySess, _ := s.broker.identitySnapshot()
			for _, low := range bySess[sessLow] {
				if low == aidLow {
					return true
				}
			}
		}
	}
	if s.presenceCol != nil {
		active := false
		_ = forEachDoc(s.presenceCol, func(_, raw []byte) error {
			var p AgentPresenceRecord
			if DecodeAgentPresenceRecord(raw, &p) != nil {
				return nil
			}
			if !strings.EqualFold(strings.TrimSpace(p.AgentID), aidLow) && !strings.EqualFold(strings.TrimSpace(p.AgentLower), aidLow) {
				return nil
			}
			if requireSess && !strings.EqualFold(strings.TrimSpace(p.SessionID), sessTrim) {
				return nil
			}
			st := strings.ToLower(strings.TrimSpace(p.Status))
			if st != "working" && st != "online" && st != "active" {
				return nil
			}
			if p.LastSeenAt > 0 && nowUnix-p.LastSeenAt <= waiterActivePresenceWindowSec {
				active = true
				return errStopScan
			}
			return nil
		})
		if active {
			return true
		}
	}
	return false
}

func waiterSessionMatches(existingSess, reqSess string) bool {
	return strings.EqualFold(strings.TrimSpace(existingSess), strings.TrimSpace(reqSess))
}

func waiterSessionsConflict(existingSess, reqSess string) bool {
	return isCanonicalSessionID(existingSess) &&
		isCanonicalSessionID(reqSess) &&
		!strings.EqualFold(strings.TrimSpace(existingSess), strings.TrimSpace(reqSess))
}

func waiterSelectorMatches(w ComputeWaiterRecord, explicitHost string, allowHosts, denyHosts, reqTags, reqAnyTags []string) bool {
	return normalizeHostID(w.HostID) == explicitHost &&
		stringSlicesEqual(normalizeHostIDs(w.HostIDs), allowHosts) &&
		stringSlicesEqual(normalizeHostIDs(w.ExcludeHosts), denyHosts) &&
		stringSlicesEqual(normalizeTags(w.RequireTags), reqTags) &&
		stringSlicesEqual(normalizeTags(w.RequireAnyTags), reqAnyTags)
}

// computeWaitlistNotification carries a scheduler agent_message alongside an
// optional explicit canonical ToSessionID so session-pinned notifications are
// persisted with MessageRecord.ToSessionID instead of overloading ToAgentID.
type computeWaitlistNotification struct {
	SendMessageInput
	ToSessionID string
}

func newComputeWaitlistNotification(toAgentID, toSessionID, priority, repo, taskRef, subject, body string) computeWaitlistNotification {
	toSess := ""
	if sid := strings.TrimSpace(toSessionID); isCanonicalSessionID(sid) {
		toSess = sid
	}
	return computeWaitlistNotification{
		SendMessageInput: SendMessageInput{
			FromAgentID: computeSchedulerAgentID,
			ToAgentID:   strings.TrimSpace(toAgentID),
			Priority:    priority,
			Repo:        repo,
			TaskRef:     taskRef,
			Subject:     subject,
			Body:        body,
		},
		ToSessionID: toSess,
	}
}

func formatSessionHintFields(sessionID string) (meta, arg string) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return "", ""
	}
	return " session_id=" + sid, fmt.Sprintf(", session_id=%q", sid)
}

// findMatchingPendingOfferLocked returns an existing live pending_ack offer
// matching (agent_id, workload, host/tag selector) so wait_if_busy retries do
// not create duplicate waitlist entries after an offer has already been issued.
// Caller must hold s.mu.Lock() or s.mu.RLock().
func (s *Service) findMatchingPendingOfferLocked(agentID, sessionID, workload, explicitHost string, allowHosts, denyHosts, reqTags, reqAnyTags []string, allowCloud bool, reqSlots int, reqExclusive bool, now time.Time) *ComputeLeaseRecord {
	nowUnix := now.Unix()
	leases := s.loadOpenComputeLeasesLocked(now)
	hosts := s.loadComputeHostsLocked()
	hostsByID := make(map[string]ComputeHostRecord, len(hosts))
	for _, h := range hosts {
		hostsByID[h.HostID] = h
	}
	for i := range leases {
		l := leases[i]
		if l.State != "pending_ack" {
			continue
		}
		if l.AckDeadline > 0 && nowUnix > l.AckDeadline {
			continue
		}
		if !strings.EqualFold(l.HolderAgentID, agentID) || !strings.EqualFold(l.Workload, workload) {
			continue
		}
		if !waiterSessionMatches(l.HolderSessionID, sessionID) {
			continue
		}
		if l.Exclusive != reqExclusive || (!reqExclusive && l.Slots < reqSlots) {
			continue
		}
		if len(denyHosts) > 0 && containsString(denyHosts, l.HostID) {
			continue
		}
		if explicitHost != "" {
			waiterHost := ""
			if l.WaiterMeta != nil {
				waiterHost = normalizeHostID(l.WaiterMeta.HostID)
			}
			if l.HostID != explicitHost && waiterHost != explicitHost {
				continue
			}
		} else if len(allowHosts) > 0 && !containsString(allowHosts, l.HostID) {
			continue
		}
		if l.WaiterMeta != nil {
			if !waiterSelectorMatches(*l.WaiterMeta, explicitHost, allowHosts, denyHosts, reqTags, reqAnyTags) {
				continue
			}
		}
		h, ok := hostsByID[l.HostID]
		if ok {
			explicitlyTargetsHost := explicitHost == h.HostID || containsString(allowHosts, h.HostID)
			if h.Kind == "cloud" && !allowCloud && len(reqTags) == 0 && len(reqAnyTags) == 0 && !explicitlyTargetsHost {
				continue
			}
		}
		if len(reqTags) > 0 || len(reqAnyTags) > 0 {
			if !ok || !hasAllTags(h.Tags, reqTags) || !hasAnyTag(h.Tags, reqAnyTags) {
				continue
			}
		}
		cp := l
		return &cp
	}
	return nil
}

// removeExpiredMatchingOffersForSelectorLocked deletes any expired pending_ack
// offers for (agentID, workload) whose persisted waiter selector matches the
// incoming retry selector, so the sweeper cannot later requeue the old
// WaiterMeta alongside this newly queued waiter. Caller must hold s.mu.Lock().
func (s *Service) removeExpiredMatchingOffersForSelectorLocked(agentID, sessionID, workload, explicitHost string, allowHosts, denyHosts, reqTags, reqAnyTags []string, now time.Time) {
	if s.computeLeaseCol == nil {
		return
	}
	nowUnix := now.Unix()
	leases := s.loadOpenComputeLeasesLocked(now)
	for _, l := range leases {
		if l.State != "pending_ack" || l.AckDeadline <= 0 || nowUnix <= l.AckDeadline {
			continue
		}
		if !strings.EqualFold(l.HolderAgentID, agentID) || !strings.EqualFold(l.Workload, workload) {
			continue
		}
		if !waiterSessionMatches(l.HolderSessionID, sessionID) {
			continue
		}
		if l.WaiterMeta != nil {
			if !waiterSelectorMatches(*l.WaiterMeta, explicitHost, allowHosts, denyHosts, reqTags, reqAnyTags) {
				continue
			}
		} else if explicitHost != "" && l.HostID != explicitHost {
			continue
		}
		_, _ = s.deleteComputeLeaseLocked(l.LeaseID)
	}
}

func grantSatisfiesWaiterResources(w ComputeWaiterRecord, grantedSlots int, grantedExclusive bool) bool {
	if w.Exclusive && !grantedExclusive {
		return false
	}
	if !grantedExclusive && w.Slots > grantedSlots {
		return false
	}
	return true
}

// removeMatchingWaitersForGrantLocked deletes any queued waiters AND any
// expired pending_ack offers for (agentID, workload) whose complete constraints
// and resource requirements are satisfied by the actually granted lease on
// chosenHost. Waiters for other hosts, excluded hosts, unsatisfied tags, or
// larger/exclusive resource requirements remain queued.
// Caller must hold s.mu.Lock().
func (s *Service) removeMatchingWaitersForGrantLocked(agentID, sessionID, workload string, chosenHost ComputeHostRecord, grantedSlots int, grantedExclusive bool, now time.Time) {
	if s.computeWaiterCol != nil {
		all := s.loadAllComputeWaitersRawLocked()
		for _, w := range all {
			if !strings.EqualFold(w.AgentID, agentID) || !strings.EqualFold(w.Workload, workload) {
				continue
			}
			if !waiterSessionMatches(w.SessionID, sessionID) {
				continue
			}
			if !waiterSelectorMatchesHost(w, chosenHost) || !grantSatisfiesWaiterResources(w, grantedSlots, grantedExclusive) {
				continue
			}
			_, _ = s.deleteDoc(s.computeWaiterCol, []byte(w.WaiterID))
		}
	}
	if s.computeLeaseCol != nil {
		nowUnix := now.Unix()
		leases := s.loadOpenComputeLeasesLocked(now)
		for _, l := range leases {
			if l.State != "pending_ack" || l.AckDeadline <= 0 || nowUnix <= l.AckDeadline {
				continue
			}
			if !strings.EqualFold(l.HolderAgentID, agentID) || !strings.EqualFold(l.Workload, workload) {
				continue
			}
			if !waiterSessionMatches(l.HolderSessionID, sessionID) {
				continue
			}
			if l.WaiterMeta != nil {
				if !waiterSelectorMatchesHost(*l.WaiterMeta, chosenHost) || !grantSatisfiesWaiterResources(*l.WaiterMeta, grantedSlots, grantedExclusive) {
					continue
				}
			} else if l.HostID != chosenHost.HostID || (l.Exclusive && !grantedExclusive) || (!grantedExclusive && l.Slots > grantedSlots) {
				continue
			}
			_, _ = s.deleteComputeLeaseLocked(l.LeaseID)
		}
	}
}

// enqueueComputeWaiterLocked deduplicates or inserts a FIFO waiter record.
// Caller must hold s.mu.Lock().
func (s *Service) enqueueComputeWaiterLocked(in ComputeAcquireInput, wd workloadDefaults, reqSlots int, reqExclusive bool, reqEstMem float64, leaseTTL int64, now time.Time) (ComputeWaiterRecord, int, error) {
	if s.computeWaiterCol == nil {
		return ComputeWaiterRecord{}, 0, errors.New("coord: compute waiter collection not initialized")
	}
	agentID := strings.TrimSpace(in.AgentID)
	agentLow := strings.ToLower(agentID)
	explicitHost := normalizeHostID(in.HostID)
	allowHosts := normalizeHostIDs(in.HostIDs)
	denyHosts := normalizeHostIDs(in.ExcludeHosts)
	reqTags := normalizeTags(in.RequireTags)
	reqAnyTags := normalizeTags(in.RequireAnyTags)
	waitTTL := clampComputeWaitTTL(in.WaitTTLSec)
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339)
	expUnix := nowUnix + waitTTL
	expISO := time.Unix(expUnix, 0).UTC().Format(time.RFC3339)

	// Reconcile any matching expired pending_ack offers so a subsequent sweep
	// cannot requeue the old WaiterMeta alongside this newly queued waiter.
	s.removeExpiredMatchingOffersForSelectorLocked(agentID, in.SessionID, wd.Name, explicitHost, allowHosts, denyHosts, reqTags, reqAnyTags, now)

	existing := s.loadComputeWaitersLocked(now)
	var rec ComputeWaiterRecord
	found := false
	for _, w := range existing {
		if strings.EqualFold(w.AgentID, agentID) &&
			waiterSessionMatches(w.SessionID, in.SessionID) &&
			strings.EqualFold(w.Workload, wd.Name) &&
			waiterSelectorMatches(w, explicitHost, allowHosts, denyHosts, reqTags, reqAnyTags) {
			rec = w
			found = true
			break
		}
	}
	if !found {
		rec = ComputeWaiterRecord{
			WaiterID:      newComputeWaiterID(),
			AgentID:       agentID,
			AgentLower:    agentLow,
			CreatedAt:     nowUnix,
			CreatedAtISO:  nowISO,
			CreatedSeq:    s.nextWaiterSeqLocked(),
			MissedAcks:    0,
			MaxMissedAcks: DefaultComputeMaxMissedAcks,
		}
	}
	rec.AgentID = agentID
	rec.AgentLower = agentLow
	rec.SessionID = strings.TrimSpace(in.SessionID)
	rec.HostID = explicitHost
	rec.HostIDs = allowHosts
	rec.ExcludeHosts = denyHosts
	rec.Workload = wd.Name
	rec.Repo = strings.TrimSpace(in.Repo)
	rec.TaskRef = strings.TrimSpace(in.TaskRef)
	rec.Slots = reqSlots
	rec.Exclusive = reqExclusive
	rec.EstMemGB = reqEstMem
	rec.RequireTags = reqTags
	rec.RequireAnyTags = reqAnyTags
	rec.PreferTags = normalizeTags(in.PreferTags)
	rec.AllowCloud = in.AllowCloud
	rec.TTLSec = leaseTTL
	rec.WaitTTLSec = waitTTL
	rec.UpdatedAt = nowUnix
	rec.UpdatedAtISO = nowISO
	rec.ExpiresAt = expUnix
	rec.ExpiresAtISO = expISO
	if rec.MaxMissedAcks <= 0 {
		rec.MaxMissedAcks = DefaultComputeMaxMissedAcks
	}
	rec.QueuePosition = 0

	raw, err := jsoncodec.Marshal(rec)
	if err != nil {
		return ComputeWaiterRecord{}, 0, err
	}
	if err := s.putDoc(s.computeWaiterCol, []byte(rec.WaiterID), raw); err != nil {
		return ComputeWaiterRecord{}, 0, err
	}

	// Recompute FIFO position.
	all := s.loadComputeWaitersLocked(now)
	pos := len(all)
	for _, w := range all {
		if w.WaiterID == rec.WaiterID {
			pos = w.QueuePosition
			break
		}
	}
	rec.QueuePosition = pos
	return rec, pos, nil
}

// advanceWaitlistLocked expires old waiters, revokes/requeues timed-out pending_ack
// offers, and offers available hosts to FIFO waiters in order.
// Caller must hold s.mu.Lock(). Outgoing messages MUST be sent after releasing s.mu.
func (s *Service) advanceWaitlistLocked(now time.Time) ([]computeWaitlistNotification, bool) {
	if s.readOnly || s.computeLeaseCol == nil || s.computeHostCol == nil || s.computeWaiterCol == nil {
		return nil, false
	}
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339)
	mutated := false
	var msgs []computeWaitlistNotification

	// 0. Collect active leases needing 20-minute affirmation action AND expired
	// pending_ack offers in a single pass over open leases (zero terminal history
	// scan and zero duplicate scan).
	var activeCandidates []ComputeLeaseRecord
	var expiredPending []ComputeLeaseRecord
	inspectOpenLease := func(l ComputeLeaseRecord, needClone bool) {
		switch l.State {
		case "active":
			if l.ExpiresAt > 0 && nowUnix > l.ExpiresAt {
				return
			}
			lastAff := l.LastAffirmedAt
			if lastAff == 0 {
				lastAff = l.CreatedAt
			}
			nextAff := l.NextAffirmAt
			if nextAff == 0 && lastAff > 0 {
				nextAff = lastAff + DefaultComputeAffirmIntervalSec
			}
			if nextAff <= 0 {
				return
			}
			if (l.AffirmDeadline > 0 && nowUnix > l.AffirmDeadline) || (nowUnix >= nextAff && l.AffirmReminderSentAt < lastAff) {
				if needClone {
					l = cloneComputeLeaseRecord(l)
				}
				activeCandidates = append(activeCandidates, l)
			}
		case "pending_ack":
			if l.AckDeadline > 0 && nowUnix > l.AckDeadline {
				if needClone {
					l = cloneComputeLeaseRecord(l)
				}
				expiredPending = append(expiredPending, l)
			}
		}
	}
	if !s.readOnly && s.computeLeaseCacheLoaded {
		for id := range s.computeOpenLeaseIDs {
			if l, ok := s.computeLeaseCache[id]; ok {
				inspectOpenLease(l, true)
			}
		}
	} else {
		_ = forEachDoc(s.computeLeaseCol, func(_, doc []byte) error {
			var l ComputeLeaseRecord
			if DecodeComputeLeaseRecord(doc, &l) == nil && l.LeaseID != "" {
				inspectOpenLease(l, false)
			}
			return nil
		})
	}
	if len(activeCandidates) > 1 {
		sort.Slice(activeCandidates, func(i, j int) bool {
			return activeCandidates[i].LeaseID < activeCandidates[j].LeaseID
		})
	}
	if len(expiredPending) > 1 {
		sortComputeLeasesDesc(expiredPending)
	}

	waiterCount := -1
	for _, l := range activeCandidates {
		lastAff := l.LastAffirmedAt
		if lastAff == 0 {
			lastAff = l.CreatedAt
		}
		nextAff := l.NextAffirmAt
		if nextAff == 0 && lastAff > 0 {
			nextAff = lastAff + DefaultComputeAffirmIntervalSec
		}

		// Case A: past grace deadline -> persist stale and notify holder.
		if l.AffirmDeadline > 0 && nowUnix > l.AffirmDeadline {
			l.State = "stale"
			l.UpdatedAt = nowUnix
			l.UpdatedAtISO = nowISO
			if err := s.putComputeLeaseLocked(l); err == nil {
				mutated = true
			}
			msgs = append(msgs, newComputeWaitlistNotification(
				l.HolderAgentID,
				l.HolderSessionID,
				"high",
				l.Repo,
				l.TaskRef,
				fmt.Sprintf("Compute lease marked stale — missed 20m affirmation (%s)", l.HostID),
				fmt.Sprintf("Compute lease %s on %s was marked stale after missing its %dm affirmation deadline (%s). "+
					"Its slots have been released back to the compute pool. "+
					"Check %s and kill any running process from this lease if it is no longer needed, or re-acquire a lease if work must continue.",
					l.LeaseID, l.HostID, DefaultComputeAffirmGraceSec/60, l.AffirmDeadlineISO, l.HostID),
			))
			continue
		}

		// Case B: check-in due, reminder not yet sent for this cycle.
		if nowUnix >= nextAff && l.AffirmReminderSentAt < lastAff {
			l.AffirmReminderSentAt = nowUnix
			l.AffirmDeadline = nowUnix + DefaultComputeAffirmGraceSec
			l.AffirmDeadlineISO = time.Unix(l.AffirmDeadline, 0).UTC().Format(time.RFC3339)
			l.LastAffirmedAt = lastAff
			l.NextAffirmAt = nextAff
			l.NextAffirmISO = time.Unix(nextAff, 0).UTC().Format(time.RFC3339)
			l.UpdatedAt = nowUnix
			l.UpdatedAtISO = nowISO
			if err := s.putComputeLeaseLocked(l); err == nil {
				mutated = true
			}
			if waiterCount < 0 {
				waiterCount = len(s.loadComputeWaitersLocked(now))
			}
			heldMin := max(int64(1), (nowUnix-l.CreatedAt)/60)
			body := fmt.Sprintf("Your compute lease %s on %s has been held for %dm (%d agent(s) waiting in compute waitlist).\n"+
				"1. Inspect your running job on %s (CPU/progress/ETA — is it stuck, single-threaded, or taking too long?).\n"+
				"2. If still appropriate: call compute_lease(action=\"affirm\", lease_id=%q, agent_id=%q, reason=\"<observed progress & ETA>\") before %s (within %dm).\n"+
				"3. Otherwise: kill the job and call compute_lease(action=\"release\", lease_id=%q, agent_id=%q).",
				l.LeaseID, l.HostID, heldMin, waiterCount,
				l.HostID,
				l.LeaseID, l.HolderAgentID, l.AffirmDeadlineISO, DefaultComputeAffirmGraceSec/60,
				l.LeaseID, l.HolderAgentID)
			if l.Exclusive && waiterCount > 0 {
				body += fmt.Sprintf("\n4. Default exclusive-lease staging rule: if you are between phases or can checkpoint/split this run into <=10-15m stages, release now and re-queue so the %d waiting agent(s) can drain through (unless indivisible or overridden by directive).", waiterCount)
			}
			msgs = append(msgs, newComputeWaitlistNotification(
				l.HolderAgentID,
				l.HolderSessionID,
				"high",
				l.Repo,
				l.TaskRef,
				fmt.Sprintf("ACTION REQUIRED: 20m compute lease check-in on %s (affirm within %dm)", l.HostID, DefaultComputeAffirmGraceSec/60),
				body,
			))
		}
	}

	// 1. Expire any waiter with now > waiter.ExpiresAt.
	rawWaiters := s.loadAllComputeWaitersRawLocked()
	survivingWaiters := 0
	for _, w := range rawWaiters {
		if w.ExpiresAt > 0 && nowUnix > w.ExpiresAt {
			if deleted, err := s.deleteDoc(s.computeWaiterCol, []byte(w.WaiterID)); err == nil && deleted {
				mutated = true
			}
			continue
		}
		survivingWaiters++
	}

	// 2. Check every pending_ack lease with now > AckDeadline (collected in Step 0).
	var justRequeued map[string]struct{}
	for _, l := range expiredPending {
		if deleted, err := s.deleteComputeLeaseLocked(l.LeaseID); err == nil && deleted {
			mutated = true
		}

		maxMissed := DefaultComputeMaxMissedAcks
		prevMissed := 0
		if l.WaiterMeta != nil {
			prevMissed = l.WaiterMeta.MissedAcks
			if l.WaiterMeta.MaxMissedAcks > 0 {
				maxMissed = l.WaiterMeta.MaxMissedAcks
			}
		}
		newMissed := prevMissed + 1
		active := s.isAgentActiveOnlineLocked(l.HolderAgentID, l.HolderSessionID, nowUnix)

		if active && newMissed < maxMissed {
			var reqW ComputeWaiterRecord
			if l.WaiterMeta != nil {
				reqW = *l.WaiterMeta
			} else {
				reqW = ComputeWaiterRecord{
					WaiterID:   firstNonEmpty(l.PendingWaiterID, newComputeWaiterID()),
					AgentID:    l.HolderAgentID,
					AgentLower: strings.ToLower(strings.TrimSpace(l.HolderAgentID)),
					SessionID:  l.HolderSessionID,
					Workload:   l.Workload,
					Repo:       l.Repo,
					TaskRef:    l.TaskRef,
					Slots:      l.Slots,
					Exclusive:  l.Exclusive,
					EstMemGB:   l.EstMemGB,
					TTLSec:     l.TTLSec,
					WaitTTLSec: DefaultComputeWaitTTLSec,
				}
			}
			if reqW.WaiterID == "" {
				reqW.WaiterID = newComputeWaiterID()
			}
			if reqW.WaitTTLSec <= 0 {
				reqW.WaitTTLSec = DefaultComputeWaitTTLSec
			}
			if reqW.ExpiresAt == 0 {
				reqW.ExpiresAt = nowUnix + reqW.WaitTTLSec
				reqW.ExpiresAtISO = time.Unix(reqW.ExpiresAt, 0).UTC().Format(time.RFC3339)
			}
			if reqW.ExpiresAt > nowUnix {
				reqW.CreatedAt = nowUnix
				reqW.CreatedAtISO = nowISO
				reqW.CreatedSeq = s.nextWaiterSeqLocked()
				reqW.UpdatedAt = nowUnix
				reqW.UpdatedAtISO = nowISO
				reqW.MissedAcks = newMissed
				reqW.MaxMissedAcks = maxMissed
				reqW.QueuePosition = 0
				if raw, err := jsoncodec.Marshal(reqW); err == nil {
					if err := s.putDoc(s.computeWaiterCol, []byte(reqW.WaiterID), raw); err == nil {
						mutated = true
						if justRequeued == nil {
							justRequeued = make(map[string]struct{})
						}
						justRequeued[reqW.WaiterID] = struct{}{}
					}
				}
				msgs = append(msgs, newComputeWaitlistNotification(
					l.HolderAgentID,
					l.HolderSessionID,
					"normal",
					l.Repo,
					l.TaskRef,
					fmt.Sprintf("Compute offer timed out — moved to back of queue (%s)", l.HostID),
					fmt.Sprintf("Your %ds compute lease offer %s on %s timed out without accept (%d/%d missed acks). Because you are still active/online, you were moved to the back of the FIFO waitlist (waiter_id=%s).",
						DefaultComputeAckTimeoutSec, l.LeaseID, l.HostID, newMissed, maxMissed, reqW.WaiterID),
				))
				continue
			}
		}

		// Drop from waitlist completely.
		dropReason := "inactivity/offline"
		if active && newMissed >= maxMissed {
			dropReason = fmt.Sprintf("missed %d/%d offer acks", newMissed, maxMissed)
		}
		msgs = append(msgs, newComputeWaitlistNotification(
			l.HolderAgentID,
			l.HolderSessionID,
			"normal",
			l.Repo,
			l.TaskRef,
			fmt.Sprintf("Compute offer expired — removed from waitlist (%s)", l.HostID),
			fmt.Sprintf("Your %ds compute lease offer %s on %s expired without accept and you were removed from the compute waitlist (%s). Call compute_lease(action=\"acquire\", wait_if_busy=true, ...) to re-enter the queue when ready.",
				DefaultComputeAckTimeoutSec, l.LeaseID, l.HostID, dropReason),
		))
	}

	// 3. Scan active FIFO waitlist, evict statically unfillable waiters, and offer eligible hosts.
	if survivingWaiters > 0 {
		waiters := s.loadComputeWaitersLocked(now)
		if len(waiters) > 0 {
			hosts, hostsErr := s.loadComputeHostsStrictLocked()
			var waitersAhead []ComputeWaiterRecord
			for _, w := range waiters {
				if _, skip := justRequeued[w.WaiterID]; skip {
					continue
				}
				if hostsErr == nil {
					if feasible, infeasibleReason := s.hasStaticallyFeasibleHost(
						hosts,
						normalizeHostID(w.HostID),
						normalizeHostIDs(w.HostIDs),
						normalizeHostIDs(w.ExcludeHosts),
						normalizeTags(w.RequireTags),
						normalizeTags(w.RequireAnyTags),
						w.AllowCloud,
						w.Slots,
						w.Exclusive,
						w.EstMemGB,
						nowUnix,
					); !feasible {
						if deleted, err := s.deleteDoc(s.computeWaiterCol, []byte(w.WaiterID)); err == nil && deleted {
							mutated = true
							targetLabel := normalizeHostID(w.HostID)
							if targetLabel == "" {
								targetLabel = "compute pool"
							}
							msgs = append(msgs, newComputeWaitlistNotification(
								w.AgentID,
								w.SessionID,
								"high",
								w.Repo,
								w.TaskRef,
								fmt.Sprintf("Compute waitlist entry removed — unfillable request (%s)", targetLabel),
								fmt.Sprintf("Your compute waitlist entry %s was removed because no registered compute host can satisfy it: %s. "+
									"Re-acquire with adjusted est_mem_gb, slots, or host selectors.",
									w.WaiterID, infeasibleReason),
							))
						}
						continue
					}
				}
				excl := w.Exclusive
				req := ComputeAcquireInput{
					HostID:         w.HostID,
					HostIDs:        w.HostIDs,
					ExcludeHosts:   w.ExcludeHosts,
					AutoPick:       w.HostID == "",
					AgentID:        w.AgentID,
					SessionID:      w.SessionID,
					Repo:           w.Repo,
					TaskRef:        w.TaskRef,
					Workload:       w.Workload,
					Slots:          w.Slots,
					Exclusive:      &excl,
					EstMemGB:       w.EstMemGB,
					AllowCloud:     w.AllowCloud,
					PreferTags:     w.PreferTags,
					RequireTags:    w.RequireTags,
					RequireAnyTags: w.RequireAnyTags,
					TTLSec:         w.TTLSec,
				}
				candidates := s.evaluateHostsWithWaitersLocked(req, now, waitersAhead)
				chosen := pickBestCandidate(candidates, normalizeHostID(w.HostID))
				if chosen == nil {
					waitersAhead = append(waitersAhead, w)
					continue
				}

				ackDeadline := nowUnix + DefaultComputeAckTimeoutSec
				ackDeadlineISO := time.Unix(ackDeadline, 0).UTC().Format(time.RFC3339)
				leaseTTL := w.TTLSec
				if leaseTTL <= 0 {
					leaseTTL = DefaultComputeLeaseTTLSec
				}
				wCopy := w
				wCopy.QueuePosition = 0
				rec := ComputeLeaseRecord{
					LeaseID:         newComputeLeaseID(),
					HostID:          chosen.Host.HostID,
					HolderAgentID:   w.AgentID,
					HolderLower:     strings.ToLower(w.AgentID),
					HolderSessionID: w.SessionID,
					Repo:            w.Repo,
					TaskRef:         w.TaskRef,
					Workload:        w.Workload,
					Slots:           w.Slots,
					Exclusive:       w.Exclusive,
					EstMemGB:        w.EstMemGB,
					State:           "pending_ack",
					AckDeadline:     ackDeadline,
					AckDeadlineISO:  ackDeadlineISO,
					AckInSec:        DefaultComputeAckTimeoutSec,
					PendingWaiterID: w.WaiterID,
					WaiterMeta:      &wCopy,
					ExpiresInSec:    DefaultComputeAckTimeoutSec,
					CreatedAt:       nowUnix,
					CreatedAtISO:    nowISO,
					UpdatedAt:       nowUnix,
					UpdatedAtISO:    nowISO,
					ExpiresAt:       ackDeadline,
					ExpiresAtISO:    ackDeadlineISO,
					TTLSec:          leaseTTL,
				}
				if err := s.putComputeLeaseLocked(rec); err != nil {
					waitersAhead = append(waitersAhead, w)
					continue
				}
				_, _ = s.deleteDoc(s.computeWaiterCol, []byte(w.WaiterID))
				mutated = true

				sessMeta, sessArg := formatSessionHintFields(w.SessionID)
				msgs = append(msgs, newComputeWaitlistNotification(
					w.AgentID,
					w.SessionID,
					"high",
					w.Repo,
					w.TaskRef,
					fmt.Sprintf("Compute lease offer ready on %s (accept within %ds)", chosen.Host.HostID, DefaultComputeAckTimeoutSec),
					fmt.Sprintf("A compute slot is reserved for you until %s.\n"+
						"lease_id=%s host_id=%s ssh_target=%s recommended_go_p=%d workload=%s slots=%d ack_deadline_iso=%s agent_id=%s%s\n"+
						"Accept within %ds: compute_lease(action=\"accept\", lease_id=%q, agent_id=%q%s)\n"+
						"Or decline immediately: compute_lease(action=\"decline\", lease_id=%q, agent_id=%q%s)",
						ackDeadlineISO,
						rec.LeaseID, chosen.Host.HostID, chosen.Host.SSHTarget, chosen.RecommendedGoP, w.Workload, w.Slots, ackDeadlineISO, w.AgentID, sessMeta,
						DefaultComputeAckTimeoutSec, rec.LeaseID, w.AgentID, sessArg,
						rec.LeaseID, w.AgentID, sessArg),
				))
			}
		}
	}

	// 4. Periodically (at most once per hour) reap terminal released/expired
	// compute leases older than DefaultTerminalComputeLeaseRetention (7d).
	if s.shouldPruneTerminalComputeLeasesLocked(nowUnix) {
		if pruned := s.pruneTerminalComputeLeasesLocked(nowUnix, DefaultTerminalComputeLeaseRetention); pruned > 0 {
			mutated = true
		}
		s.lastTerminalComputeLeasePruneAt = nowUnix
	}

	return msgs, mutated
}

func (s *Service) sendWaitlistMessages(ctx context.Context, msgs []computeWaitlistNotification) {
	if len(msgs) == 0 || s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, m := range msgs {
		if isCanonicalSessionID(m.ToSessionID) {
			_, _ = s.sendSessionPinnedWaitlistMessage(ctx, m.SendMessageInput, m.ToSessionID)
			continue
		}
		_, _ = s.SendMessage(ctx, m.SendMessageInput)
	}
}

// sendSessionPinnedWaitlistMessage persists and pushes a scheduler notification
// pinned to an explicit canonical ToSessionID (never overloading ToAgentID or
// setting Broadcast=true).
func (s *Service) sendSessionPinnedWaitlistMessage(_ context.Context, in SendMessageInput, toSessionID string) (MessageRecord, error) {
	defer s.beginMutation()()
	if s == nil {
		return MessageRecord{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return MessageRecord{}, errors.New("coord: store is read-only")
	}
	to := trimRunes(in.ToAgentID, 120)
	toSess := trimRunes(toSessionID, 120)
	if !isCanonicalSessionID(toSess) {
		return MessageRecord{}, errors.New("to_session_id must be canonical")
	}
	if isBroadcastTarget(to) {
		return MessageRecord{}, errors.New("coord: session-pinned compute notification cannot use broadcast to_agent_id")
	}
	from := firstNonEmpty(trimRunes(in.FromAgentID, 120), computeSchedulerAgentID)
	subject := trimRunes(in.Subject, 200)
	const maxMessageBodyRunes = 16000
	origBodyRunes := utf8.RuneCountInString(strings.TrimSpace(in.Body))
	body := trimRunes(in.Body, maxMessageBodyRunes)
	bodyTruncated := origBodyRunes > maxMessageBodyRunes
	if body == "" {
		return MessageRecord{}, errors.New("body is required")
	}
	if err := memory.ScanSecrets(subject, body, in.TaskRef, in.ThreadID); err != nil {
		return MessageRecord{}, err
	}

	var (
		rec MessageRecord
		err error
	)
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			err = errors.New("coord: service closed")
			return
		}
		now := s.now()
		ttl := clampMessageTTL(in.TTLSec)
		exp := now.Add(time.Duration(ttl) * time.Second)
		rec = MessageRecord{
			ID:          newID("msg", now),
			FromAgentID: from,
			ToAgentID:   to,
			ToSessionID: toSess,
			Broadcast:   false,
			Subject:     subject,
			Body:        body,
			Truncated:   bodyTruncated,
			OriginalRunes: func() int {
				if bodyTruncated {
					return origBodyRunes
				}
				return 0
			}(),
			Repo:         trimRunes(s.canonicalizeRepo(in.Repo), 160),
			TaskRef:      trimRunes(in.TaskRef, 160),
			ThreadID:     trimRunes(in.ThreadID, 120),
			Priority:     normalizePriority(in.Priority),
			CreatedAt:    now.Unix(),
			CreatedAtISO: now.Format(time.RFC3339),
			ExpiresAt:    exp.Unix(),
			ExpiresAtISO: exp.Format(time.RFC3339),
			DeliveryMode: "queued",
		}
		populateMessageLowerFields(&rec)

		raw, mErr := jsoncodec.Marshal(rec)
		if mErr != nil {
			err = mErr
			return
		}
		if _, iErr := s.insertDoc(s.msgCol, []byte(rec.ID), raw); iErr != nil {
			err = fmt.Errorf("coord: insert compute waitlist message: %w", iErr)
			return
		}
		s.msgCount.Add(1)
		if s.broker != nil {
			targetSessLow := strings.ToLower(strings.TrimSpace(toSess))
			if accepted, acceptedSessionless, acceptedSessions := s.broker.PublishWithIdentity(rec, "", nil, targetSessLow, nil); len(accepted) > 0 {
				rec.PushedLiveTo = accepted
				rec.PushedLiveCount = len(accepted)
				rec.DeliveryMode = "live_push"
				if len(acceptedSessionless) > 0 {
					rec.DeliveredBy = make(map[string]int64, len(acceptedSessionless))
					for _, target := range acceptedSessionless {
						rec.DeliveredBy[strings.ToLower(target)] = now.Unix()
					}
				}
				if len(acceptedSessions) > 0 {
					rec.DeliveredBySession = make(map[string]int64, len(acceptedSessions))
					for _, sessLow := range acceptedSessions {
						if sessLow != "" {
							rec.DeliveredBySession[sessLow] = now.Unix()
						}
					}
				}
				rec.DeliveredCount = countIdentityMarkers(rec.DeliveredBy, rec.DeliveredBySession)
				if updated, uErr := jsoncodec.Marshal(rec); uErr == nil {
					_ = s.putDoc(s.msgCol, []byte(rec.ID), updated)
				}
			}
		}
		if s.presence != nil {
			s.presence.msgSeq.Add(1)
		}
	}()
	if err != nil {
		return rec, err
	}
	if err := s.flushUnlocked(); err != nil {
		return rec, err
	}
	return rec, nil
}

// AdvanceComputeWaitlist runs one waitlist expiration + offer sweep.
func (s *Service) AdvanceComputeWaitlist(ctx context.Context) error {
	if s == nil || s.readOnly {
		return nil
	}
	now := s.nowFn()
	s.mu.Lock()
	msgs, mutated := s.advanceWaitlistLocked(now)
	s.mu.Unlock()
	if mutated {
		_ = s.flushUnlocked()
	}
	s.sendWaitlistMessages(ctx, msgs)
	return nil
}

// AcceptComputeLease activates a pending_ack compute lease offer before AckDeadline.
func (s *Service) AcceptComputeLease(_ context.Context, in ComputeAcceptInput) (ComputeLeaseResult, error) {
	if s == nil {
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	if s.readOnly {
		return ComputeLeaseResult{}, errors.New("coord: store is read-only")
	}
	lid := strings.TrimSpace(in.LeaseID)
	if lid == "" {
		return ComputeLeaseResult{}, errors.New("lease_id is required")
	}
	aid := strings.TrimSpace(in.AgentID)
	if aid == "" {
		return ComputeLeaseResult{}, errors.New("agent_id is required")
	}
	now := s.nowFn()
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339)

	s.mu.Lock()
	if s.computeLeaseCol == nil || s.computeHostCol == nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, errors.New("coord: compute collections not initialized")
	}
	rec, found, err := s.getComputeLeaseLocked(lid)
	if err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	if !found {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q not found", lid)
	}
	if rec.State != "pending_ack" {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q is in state %q, expected pending_ack", lid, rec.State)
	}
	if !strings.EqualFold(aid, rec.HolderAgentID) || waiterSessionsConflict(rec.HolderSessionID, in.SessionID) {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("NOT_LEASE_HOLDER: compute lease offer %q belongs to %q, not %q", lid, rec.HolderAgentID, aid)
	}
	if rec.AckDeadline > 0 && nowUnix > rec.AckDeadline {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease offer %q expired at %s", lid, rec.AckDeadlineISO)
	}

	ttl := rec.TTLSec
	if ttl <= 0 {
		ttl = DefaultComputeLeaseTTLSec
	}
	if ttl < MinLeaseTTLSec {
		ttl = MinLeaseTTLSec
	}
	if ttl > MaxLeaseTTLSec {
		ttl = MaxLeaseTTLSec
	}
	expUnix := nowUnix + ttl

	rec.State = "active"
	rec.AckDeadline = 0
	rec.AckDeadlineISO = ""
	rec.AckInSec = 0
	rec.WaiterMeta = nil
	rec.TTLSec = ttl
	rec.UpdatedAt = nowUnix
	rec.UpdatedAtISO = nowISO
	rec.ExpiresAt = expUnix
	rec.ExpiresAtISO = time.Unix(expUnix, 0).UTC().Format(time.RFC3339)
	rec.LastAffirmedAt = nowUnix
	rec.NextAffirmAt = nowUnix + DefaultComputeAffirmIntervalSec
	rec.NextAffirmISO = time.Unix(rec.NextAffirmAt, 0).UTC().Format(time.RFC3339)
	rec.AffirmDeadline = 0
	rec.AffirmDeadlineISO = ""
	rec.AffirmReminderSentAt = 0
	if strings.TrimSpace(in.SessionID) != "" {
		rec.HolderSessionID = strings.TrimSpace(in.SessionID)
	}

	if err := s.putComputeLeaseLocked(rec); err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	// Record 20s pending-reservation shadow in memory to prevent thundering herds.
	s.recordComputeShadowLocked(rec.HostID, rec.EstMemGB, nowUnix)

	var hostPtr *ComputeHostRecord
	recGoP := 2
	if hRaw, err := doccodec.GetJSON(s.computeHostCol, []byte(rec.HostID)); err == nil && len(hRaw) > 0 {
		var h ComputeHostRecord
		if DecodeComputeHostRecord(hRaw, &h) == nil {
			hostPtr = &h
			var freshP *ComputePressureSnapshot
			if p, ok := s.computePressure[h.HostID]; ok && nowUnix <= p.ExpiresAt {
				cp := p
				freshP = &cp
			}
			// Compute used slots on this host to scale RecommendedGoP accurately.
			usedSlots := 0
			for _, l := range s.loadOpenComputeLeasesLocked(now) {
				if l.HostID != h.HostID {
					continue
				}
				if l.State == "active" || (l.State == "pending_ack" && (l.AckDeadline == 0 || nowUnix <= l.AckDeadline)) {
					if l.Exclusive {
						usedSlots = h.MaxSlots
					} else {
						usedSlots += max(1, l.Slots)
					}
				}
			}
			recGoP = computeRecommendedGoP(h, usedSlots, freshP)
		}
	}
	s.mu.Unlock()

	_ = s.flushUnlocked()
	rec = hydrateComputeLease(rec, now)
	return ComputeLeaseResult{
		Acquired:       true,
		Accepted:       true,
		Lease:          &rec,
		Host:           hostPtr,
		RecommendedGoP: recGoP,
		Reason:         fmt.Sprintf("accepted compute lease offer %s on %s (go_p=%d)", rec.LeaseID, rec.HostID, recGoP),
	}, nil
}

// DeclineComputeLease declines a pending_ack offer (does not requeue) and immediately
// advances the FIFO waitlist so the next waiter gets offered right away.
func (s *Service) DeclineComputeLease(ctx context.Context, in ComputeDeclineInput) (ComputeLeaseResult, error) {
	if s == nil {
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	if s.readOnly {
		return ComputeLeaseResult{}, errors.New("coord: store is read-only")
	}
	lid := strings.TrimSpace(in.LeaseID)
	if lid == "" {
		return ComputeLeaseResult{}, errors.New("lease_id is required")
	}
	now := s.nowFn()

	s.mu.Lock()
	if s.computeLeaseCol == nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	rec, found, err := s.getComputeLeaseLocked(lid)
	if err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	if !found {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q not found", lid)
	}
	if rec.State != "pending_ack" {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q is in state %q, expected pending_ack", lid, rec.State)
	}
	aid := strings.TrimSpace(in.AgentID)
	if (aid != "" && !strings.EqualFold(aid, rec.HolderAgentID)) || waiterSessionsConflict(rec.HolderSessionID, in.SessionID) {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("NOT_LEASE_HOLDER: compute lease offer %q belongs to %q, not %q", lid, rec.HolderAgentID, aid)
	}
	if _, err := s.deleteComputeLeaseLocked(lid); err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	msgs, _ := s.advanceWaitlistLocked(now)
	s.mu.Unlock()

	_ = s.flushUnlocked()
	s.sendWaitlistMessages(ctx, msgs)
	rec.State = "released"
	return ComputeLeaseResult{
		Declined: true,
		Released: true,
		Lease:    &rec,
		Reason:   fmt.Sprintf("declined compute lease offer %s on %s", rec.LeaseID, rec.HostID),
	}, nil
}

// CancelComputeWait removes a specific waiter_id (or all waiters for agent_id if waiter_id is empty).
func (s *Service) CancelComputeWait(ctx context.Context, in ComputeCancelWaitInput) (ComputeLeaseResult, error) {
	if s == nil {
		return ComputeLeaseResult{}, errors.New("coord: compute waiter collection not initialized")
	}
	if s.readOnly {
		return ComputeLeaseResult{}, errors.New("coord: store is read-only")
	}
	wid := strings.TrimSpace(in.WaiterID)
	aid := strings.TrimSpace(in.AgentID)
	if wid == "" && aid == "" {
		return ComputeLeaseResult{}, errors.New("waiter_id or agent_id is required")
	}

	s.mu.Lock()
	if s.computeWaiterCol == nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, errors.New("coord: compute waiter collection not initialized")
	}
	var cancelled []string
	if wid != "" {
		raw, err := doccodec.GetJSON(s.computeWaiterCol, []byte(wid))
		if err != nil || len(raw) == 0 {
			s.mu.Unlock()
			return ComputeLeaseResult{}, fmt.Errorf("compute waiter %q not found", wid)
		}
		var w ComputeWaiterRecord
		if err := DecodeComputeWaiterRecord(raw, &w); err != nil {
			s.mu.Unlock()
			return ComputeLeaseResult{}, err
		}
		if (aid != "" && !strings.EqualFold(aid, w.AgentID)) || waiterSessionsConflict(w.SessionID, in.SessionID) {
			s.mu.Unlock()
			return ComputeLeaseResult{}, fmt.Errorf("NOT_WAITER_OWNER: compute waiter %q belongs to %q, not %q", wid, w.AgentID, aid)
		}
		if deleted, err := s.deleteDoc(s.computeWaiterCol, []byte(wid)); err != nil {
			s.mu.Unlock()
			return ComputeLeaseResult{}, err
		} else if deleted {
			cancelled = append(cancelled, wid)
		}
	} else {
		all := s.loadAllComputeWaitersRawLocked()
		sessScope := strings.TrimSpace(in.SessionID)
		for _, w := range all {
			if !strings.EqualFold(w.AgentID, aid) {
				continue
			}
			if sessScope != "" && !waiterSessionMatches(w.SessionID, sessScope) {
				continue
			}
			if deleted, err := s.deleteDoc(s.computeWaiterCol, []byte(w.WaiterID)); err == nil && deleted {
				cancelled = append(cancelled, w.WaiterID)
			}
		}
	}
	var msgs []computeWaitlistNotification
	if len(cancelled) > 0 && !s.readOnly {
		msgs, _ = s.advanceWaitlistLocked(s.nowFn())
	}
	s.mu.Unlock()

	if len(cancelled) > 0 {
		_ = s.flushUnlocked()
	}
	s.sendWaitlistMessages(ctx, msgs)
	reason := fmt.Sprintf("cancelled %d compute waitlist entry(s)", len(cancelled))
	if len(cancelled) == 0 {
		reason = "no matching compute waitlist entries found"
	}
	return ComputeLeaseResult{
		Cancelled:    len(cancelled) > 0,
		CancelledIDs: cancelled,
		Reason:       reason,
	}, nil
}

// StartComputeWaitlistSweeper runs a lightweight background loop (default 5s) that
// expires stale waiters, revokes/requeues unacked pending_ack offers, and offers
// available compute slots to FIFO waiters.
func StartComputeWaitlistSweeper(ctx context.Context, svc *Service, cfg ComputeWaitlistSweeperConfig) func() {
	if svc == nil {
		return func() {}
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultComputeWaitlistSweepInterval
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(cfg.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := svc.AdvanceComputeWaitlist(ctx); err != nil && cfg.Logf != nil && ctx.Err() == nil {
					cfg.Logf("compute waitlist sweep error: %v", err)
				}
			}
		}
	}()
	return wg.Wait
}
