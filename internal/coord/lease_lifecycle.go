package coord

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	maxLeaseAutoRenewThrottleEntries = 256
	// DefaultStaleLeaseRetention is the default age after expiry before
	// unreferenced stale agent and compute leases are automatically reaped
	// during maintenance.
	DefaultStaleLeaseRetention = 24 * time.Hour
	// DefaultTerminalComputeLeaseRetention is the default age after completion
	// before terminal ("released" or "expired") compute leases are pruned.
	DefaultTerminalComputeLeaseRetention = 7 * 24 * time.Hour
	// terminalComputeLeasePruneIntervalSec throttles automatic terminal compute
	// lease pruning inside advanceWaitlistLocked to at most once per hour.
	terminalComputeLeasePruneIntervalSec int64 = 3600
)

// PruneStaleLeasesResult summarizes expired stale lease rows deleted by PruneStaleLeases.
type PruneStaleLeasesResult struct {
	AgentLeasesPruned   int `json:"agent_leases_pruned"`
	ComputeLeasesPruned int `json:"compute_leases_pruned"`
}

func leaseStaleAgeSec(expiresAt, fallbackAt, nowUnix int64) int64 {
	ref := expiresAt
	if ref <= 0 {
		ref = fallbackAt
	}
	if ref <= 0 || nowUnix <= ref {
		return 0
	}
	return nowUnix - ref
}

func computeLeaseTerminalAgeSec(rec ComputeLeaseRecord, nowUnix int64) int64 {
	ref := rec.UpdatedAt
	if ref <= 0 {
		ref = rec.ExpiresAt
	}
	if ref <= 0 {
		ref = rec.CreatedAt
	}
	if ref <= 0 || nowUnix <= ref {
		return 0
	}
	return nowUnix - ref
}

func shouldPruneComputeLease(rec ComputeLeaseRecord, now time.Time, staleRetentionSec, terminalRetentionSec int64) bool {
	nowUnix := now.Unix()
	if isTerminalComputeLeaseState(rec.State) {
		return computeLeaseTerminalAgeSec(rec, nowUnix) >= terminalRetentionSec
	}
	rec = hydrateComputeLease(rec, now)
	if rec.State != "stale" {
		return false
	}
	fallback := rec.UpdatedAt
	if rec.CreatedAt > fallback {
		fallback = rec.CreatedAt
	}
	return leaseStaleAgeSec(rec.ExpiresAt, fallback, nowUnix) >= staleRetentionSec
}

func (s *Service) shouldPruneTerminalComputeLeasesLocked(nowUnix int64) bool {
	if s == nil || s.readOnly || s.computeLeaseCol == nil {
		return false
	}
	if s.lastTerminalComputeLeasePruneAt == 0 {
		return true
	}
	return nowUnix-s.lastTerminalComputeLeasePruneAt >= terminalComputeLeasePruneIntervalSec
}

func (s *Service) pruneTerminalComputeLeasesLocked(nowUnix int64, retention time.Duration) int {
	if s == nil || s.readOnly || s.computeLeaseCol == nil {
		return 0
	}
	if retention <= 0 {
		retention = DefaultTerminalComputeLeaseRetention
	}
	retentionSec := int64(retention.Seconds())
	if retentionSec < 1 {
		retentionSec = 1
	}
	var toDelete []string
	if s.computeLeaseCacheLoaded {
		for id, rec := range s.computeLeaseCache {
			if !isTerminalComputeLeaseState(rec.State) {
				continue
			}
			if computeLeaseTerminalAgeSec(rec, nowUnix) >= retentionSec {
				toDelete = append(toDelete, id)
			}
		}
	} else {
		_ = forEachDoc(s.computeLeaseCol, func(_, doc []byte) error {
			var rec ComputeLeaseRecord
			if DecodeComputeLeaseRecord(doc, &rec) != nil || rec.LeaseID == "" {
				return nil
			}
			if !isTerminalComputeLeaseState(rec.State) {
				return nil
			}
			if computeLeaseTerminalAgeSec(rec, nowUnix) >= retentionSec {
				toDelete = append(toDelete, rec.LeaseID)
			}
			return nil
		})
	}
	pruned := 0
	for _, id := range toDelete {
		if deleted, err := s.deleteComputeLeaseLocked(id); err == nil && deleted {
			pruned++
		}
	}
	return pruned
}

// PruneStaleLeases deletes expired stale agent leases and expired stale compute
// leases that have been stale for at least retention (default 24h when <= 0),
// as well as terminal ("released" or "expired") compute leases older than
// DefaultTerminalComputeLeaseRetention (7 days). Active, pending_ack, and
// recently-stale leases within retention are preserved for explicit
// override/inspect and /dashboard visibility.
func (s *Service) PruneStaleLeases(_ context.Context, retention time.Duration) (PruneStaleLeasesResult, error) {
	var res PruneStaleLeasesResult
	if s == nil || s.readOnly {
		return res, nil
	}
	if retention <= 0 {
		retention = DefaultStaleLeaseRetention
	}
	retentionSec := int64(retention.Seconds())
	if retentionSec < 1 {
		retentionSec = 1
	}
	terminalRetentionSec := int64(DefaultTerminalComputeLeaseRetention.Seconds())

	// Fast read-only scan under RLock so idle maintenance ticks with nothing to
	// prune never acquire the write lock or trigger disk flushes.
	var staleAgentIDs [][]byte
	var pruneComputeIDs []string
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return res, nil
	}
	now := s.now()
	nowUnix := now.Unix()
	if s.leaseCol != nil && s.leaseCount.Load() > 0 {
		_ = doccodec.ForEachJSON(s.leaseCol, 0, func(id, raw []byte) error {
			var rec LeaseRecord
			if err := DecodeLeaseRecord(raw, &rec); err != nil {
				return nil
			}
			rec = hydrateLease(rec, now)
			if rec.State != "stale" {
				return nil
			}
			fallback := rec.LastHeartbeatAt
			if rec.AcquiredAt > fallback {
				fallback = rec.AcquiredAt
			}
			if leaseStaleAgeSec(rec.ExpiresAt, fallback, nowUnix) >= retentionSec {
				staleAgentIDs = append(staleAgentIDs, append([]byte(nil), id...))
			}
			return nil
		})
	}
	if s.computeLeaseCol != nil {
		if s.computeLeaseCacheLoaded {
			for id, rec := range s.computeLeaseCache {
				if shouldPruneComputeLease(rec, now, retentionSec, terminalRetentionSec) {
					pruneComputeIDs = append(pruneComputeIDs, id)
				}
			}
		} else {
			_ = doccodec.ForEachJSON(s.computeLeaseCol, 0, func(id, raw []byte) error {
				var rec ComputeLeaseRecord
				if err := DecodeComputeLeaseRecord(raw, &rec); err != nil {
					return nil
				}
				if shouldPruneComputeLease(rec, now, retentionSec, terminalRetentionSec) {
					lid := rec.LeaseID
					if lid == "" {
						lid = string(id)
					}
					pruneComputeIDs = append(pruneComputeIDs, lid)
				}
				return nil
			})
		}
	}
	s.mu.RUnlock()

	if len(staleAgentIDs) == 0 && len(pruneComputeIDs) == 0 {
		return res, nil
	}

	needFlush := false
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			return
		}
		now := s.now()
		nowUnix := now.Unix()
		if s.leaseCol != nil {
			for _, id := range staleAgentIDs {
				raw, err := doccodec.GetJSON(s.leaseCol, id)
				if err != nil || len(raw) == 0 {
					continue
				}
				var rec LeaseRecord
				if err := DecodeLeaseRecord(raw, &rec); err != nil {
					continue
				}
				rec = hydrateLease(rec, now)
				if rec.State != "stale" {
					continue
				}
				fallback := rec.LastHeartbeatAt
				if rec.AcquiredAt > fallback {
					fallback = rec.AcquiredAt
				}
				if leaseStaleAgeSec(rec.ExpiresAt, fallback, nowUnix) < retentionSec {
					continue
				}
				// Preserve a minimal fencing tombstone so reacquiring or
				// overriding the same resource keeps fence_token strictly
				// monotonic while hiding the pruned row from ListLeases /
				// InspectLease / CheckLeasePaths.
				tombstone := LeaseRecord{
					Resource:      rec.Resource,
					Repo:          rec.Repo,
					FenceToken:    rec.FenceToken,
					State:         "pruned",
					ReleasedAt:    nowUnix,
					ReleasedAtISO: now.Format(time.RFC3339),
					ReleaseReason: "auto-pruned expired stale lease",
				}
				populateLeaseLowerFields(&tombstone)
				if encoded, mErr := jsoncodec.Marshal(tombstone); mErr == nil {
					if pErr := s.putDoc(s.leaseCol, id, encoded); pErr == nil {
						res.AgentLeasesPruned++
						needFlush = true
					}
				}
			}
		}
		if s.computeLeaseCol != nil {
			for _, id := range pruneComputeIDs {
				rec, found, err := s.getComputeLeaseLocked(id)
				if err != nil || !found {
					continue
				}
				if !shouldPruneComputeLease(rec, now, retentionSec, terminalRetentionSec) {
					continue
				}
				if deleted, err := s.deleteComputeLeaseLocked(id); err == nil && deleted {
					res.ComputeLeasesPruned++
					needFlush = true
				}
			}
		}
	}()

	if needFlush {
		if err := s.flushUnlocked(); err != nil {
			return res, err
		}
	}
	return res, nil
}

// ExtendAgentLeasesPassive cheaply renews active leases held by agentID (or its
// canonical session) when the agent demonstrates active work (MCP tool calls or
// presence heartbeats). Throttled to at most once every 60s per agent in memory
// (with a strictly bounded cache) to avoid COW write amplification, and skips
// short-lived test leases (<120s).
func (s *Service) ExtendAgentLeasesPassive(agentID, sessionID string) int {
	if s == nil || s.readOnly {
		return 0
	}
	if s.leaseCount.Load() == 0 {
		return 0
	}
	aid := strings.TrimSpace(agentID)
	low := strings.ToLower(aid)
	sessLow := strings.ToLower(strings.TrimSpace(sessionID))
	if low == "" && !isCanonicalSessionID(sessLow) {
		return 0
	}

	throttleNowUnix := s.now().Unix()
	throttleKey := low
	if isCanonicalSessionID(sessLow) {
		throttleKey = "s:" + sessLow + "|a:" + low
	}

	s.leaseRenewMu.Lock()
	if s.lastLeaseAutoRenew == nil {
		s.lastLeaseAutoRenew = make(map[string]int64)
	}
	if last, ok := s.lastLeaseAutoRenew[throttleKey]; ok && throttleNowUnix-last < leaseAutoRenewThrottleSec {
		s.leaseRenewMu.Unlock()
		return 0
	}
	if len(s.lastLeaseAutoRenew) >= maxLeaseAutoRenewThrottleEntries {
		for k, ts := range s.lastLeaseAutoRenew {
			if throttleNowUnix-ts >= leaseAutoRenewThrottleSec {
				delete(s.lastLeaseAutoRenew, k)
			}
		}
		if len(s.lastLeaseAutoRenew) >= maxLeaseAutoRenewThrottleEntries {
			// Still at cap: evict the oldest entry so the map stays strictly bounded.
			var oldestKey string
			var oldestTS int64
			first := true
			for k, ts := range s.lastLeaseAutoRenew {
				if first || ts < oldestTS {
					oldestKey, oldestTS, first = k, ts, false
				}
			}
			if !first {
				delete(s.lastLeaseAutoRenew, oldestKey)
			}
		}
	}
	s.lastLeaseAutoRenew[throttleKey] = throttleNowUnix
	s.leaseRenewMu.Unlock()

	extended := 0
	needFlush := false
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed || s.leaseCol == nil || s.msgCol == nil {
			return
		}
		now := s.now()
		nowUnix := now.Unix()
		canonSess, _ := s.resolveSessionIdentityLocked(aid, sessionID)
		_ = doccodec.ForEachJSON(s.leaseCol, 0, func(id, raw []byte) error {
			var rec LeaseRecord
			if err := DecodeLeaseRecord(raw, &rec); err != nil {
				return nil
			}
			if rec.State != "active" || rec.TTLSec < leaseMinAutoLifecycleTTL {
				return nil
			}
			// Only extend leases that are still active (not already expired/stale).
			if nowUnix >= rec.ExpiresAt {
				return nil
			}
			// Skip write if lease was already refreshed within the last 60s.
			// Use strict '>' so a 120s lease arriving at exactly 60s still renews.
			if rec.ExpiresAt-nowUnix > rec.TTLSec-leaseAutoRenewThrottleSec {
				return nil
			}
			if !leaseOwnedByIdentity(rec, aid, sessionID, canonSess) {
				return nil
			}
			rec.LastHeartbeatAt = nowUnix
			rec.LastHeartbeatISO = now.Format(time.RFC3339)
			rec.ExpiresAt = nowUnix + rec.TTLSec
			rec.ExpiresAtISO = now.Add(time.Duration(rec.TTLSec) * time.Second).Format(time.RFC3339)
			rec.HeartbeatCount++
			rec.ExpiryNotifiedAt = 0
			populateLeaseLowerFields(&rec)
			if encoded, err := jsoncodec.Marshal(rec); err == nil {
				if err := s.putDoc(s.leaseCol, id, encoded); err == nil {
					extended++
					needFlush = true
				}
			}
			return nil
		})
	}()
	if needFlush {
		_ = s.flushUnlocked()
	}
	return extended
}

// NotifyExpiringLeases scans open leases (TTL >= 120s) whose expiry is within
// warnWindow (or already elapsed) and sends at most ONE high-priority wake-up
// message from "treedb-lease-monitor" per TTL cycle so silent agents can either
// heartbeat (if still working) or release (if done).
func (s *Service) NotifyExpiringLeases(ctx context.Context, warnWindow time.Duration) int {
	if s == nil || s.readOnly {
		return 0
	}
	if s.leaseCount.Load() == 0 {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	warnSec := int64(warnWindow.Seconds())
	if warnSec < 0 {
		warnSec = 0
	}

	type pendingPing struct {
		id         []byte
		rec        LeaseRecord
		expired    bool
		remainingS int64
	}
	var toNotify []pendingPing
	needAutoRenewFlush := false

	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed || s.leaseCol == nil || s.msgCol == nil {
			return
		}
		now := s.now()
		nowUnix := now.Unix()
		activeHolders := make(map[string]int64)
		activeSessions := make(map[string]int64)
		if s.presenceCol != nil {
			_ = doccodec.ForEachJSON(s.presenceCol, 0, func(_, raw []byte) error {
				var p AgentPresenceRecord
				if err := DecodeAgentPresenceRecord(raw, &p); err != nil {
					return nil
				}
				st := strings.ToLower(strings.TrimSpace(p.Status))
				if st == "offline" || st == "done" || st == "idle" {
					return nil
				}
				if p.LastSeenAt > 0 && nowUnix-p.LastSeenAt <= 300 {
					if a := strings.ToLower(strings.TrimSpace(p.AgentID)); a != "" && p.LastSeenAt > activeHolders[a] {
						activeHolders[a] = p.LastSeenAt
					}
					if sid := strings.ToLower(strings.TrimSpace(p.SessionID)); isCanonicalSessionID(sid) && p.LastSeenAt > activeSessions[sid] {
						activeSessions[sid] = p.LastSeenAt
					}
				}
				return nil
			})
		}
		_ = doccodec.ForEachJSON(s.leaseCol, 0, func(id, raw []byte) error {
			var rec LeaseRecord
			if err := DecodeLeaseRecord(raw, &rec); err != nil {
				return nil
			}
			if rec.State != "active" || rec.TTLSec < leaseMinAutoLifecycleTTL || rec.ExpiryNotifiedAt > 0 {
				return nil
			}
			if strings.TrimSpace(rec.HolderAgentID) == "" {
				return nil
			}
			rem := rec.ExpiresAt - nowUnix
			if rem > warnSec {
				return nil
			}
			// Suppress expiry pings and renew in place if the holder's session
			// was actively seen within min(5m, TTL/2) (prevents wakeup churn
			// during active sprints without masking short-TTL test expirations).
			activeWindow := rec.TTLSec / 2
			if activeWindow > 300 {
				activeWindow = 300
			}
			holderLow := strings.ToLower(strings.TrimSpace(rec.HolderAgentID))
			holderSess := strings.ToLower(strings.TrimSpace(rec.HolderSessionID))
			recentlyActive := false
			if isCanonicalSessionID(holderSess) {
				if ts := activeSessions[holderSess]; ts > 0 && nowUnix-ts <= activeWindow {
					recentlyActive = true
				}
			} else if ts := activeHolders[holderLow]; ts > 0 && nowUnix-ts <= activeWindow {
				recentlyActive = true
			}
			if rem > 0 && recentlyActive {
				rec.LastHeartbeatAt = nowUnix
				rec.LastHeartbeatISO = now.Format(time.RFC3339)
				rec.ExpiresAt = nowUnix + rec.TTLSec
				rec.ExpiresAtISO = now.Add(time.Duration(rec.TTLSec) * time.Second).Format(time.RFC3339)
				rec.HeartbeatCount++
				rec.ExpiryNotifiedAt = 0
				populateLeaseLowerFields(&rec)
				if encoded, err := jsoncodec.Marshal(rec); err == nil {
					if err := s.putDoc(s.leaseCol, id, encoded); err == nil {
						needAutoRenewFlush = true
					}
				}
				return nil
			}
			idCopy := append([]byte(nil), id...)
			toNotify = append(toNotify, pendingPing{
				id:         idCopy,
				rec:        rec,
				expired:    rem <= 0,
				remainingS: rem,
			})
			return nil
		})
	}()
	if needAutoRenewFlush {
		_ = s.flushUnlocked()
	}

	type sentPing struct {
		id        []byte
		expiresAt int64
	}
	var sentItems []sentPing
	for _, item := range toNotify {
		if ctx.Err() != nil {
			break
		}
		rec := item.rec
		var statusLine string
		if item.expired {
			statusLine = fmt.Sprintf("Lease %q (lease_id=%s) has EXPIRED (%ds overdue).", rec.Resource, rec.LeaseID, -item.remainingS)
		} else {
			statusLine = fmt.Sprintf("Lease %q (lease_id=%s) expires in %ds.", rec.Resource, rec.LeaseID, item.remainingS)
		}
		body := fmt.Sprintf(
			"%s If you are still actively working on this resource, renew it with agent_lease(action=\"heartbeat\", lease_id=%q). If your work is finished, release it with agent_lease(action=\"release\", lease_id=%q) so /dashboard stays clean.",
			statusLine, rec.LeaseID, rec.LeaseID,
		)
		subject := fmt.Sprintf("Lease expiring: %s", rec.Resource)
		if item.expired {
			subject = fmt.Sprintf("Lease expired (stale): %s", rec.Resource)
		}
		if _, err := s.SendMessage(ctx, SendMessageInput{
			FromAgentID: leaseMonitorAgentID,
			ToAgentID:   rec.HolderAgentID,
			Subject:     subject,
			Body:        body,
			Repo:        rec.Repo,
			TaskRef:     rec.Resource,
			Priority:    "high",
		}); err == nil {
			sentItems = append(sentItems, sentPing{id: item.id, expiresAt: rec.ExpiresAt})
		}
	}

	if len(sentItems) > 0 {
		needFlush := false
		func() {
			unlock := s.lockWrite()
			defer unlock()
			if s.closed || s.leaseCol == nil {
				return
			}
			stampUnix := s.now().Unix()
			for _, item := range sentItems {
				raw, err := doccodec.GetJSON(s.leaseCol, item.id)
				if err != nil || len(raw) == 0 {
					continue
				}
				var cur LeaseRecord
				if err := DecodeLeaseRecord(raw, &cur); err != nil {
					continue
				}
				// Do not overwrite if a concurrent heartbeat/release already updated the lease.
				if cur.State != "active" || cur.ExpiresAt != item.expiresAt || cur.ExpiryNotifiedAt > 0 {
					continue
				}
				cur.ExpiryNotifiedAt = stampUnix
				if encoded, err := jsoncodec.Marshal(cur); err == nil {
					if err := s.putDoc(s.leaseCol, item.id, encoded); err == nil {
						needFlush = true
					}
				}
			}
		}()
		if needFlush {
			_ = s.flushUnlocked()
		}
	}
	return len(sentItems)
}

// CheckLeasePaths returns all active leases in repo (or across all repos when
// repo is empty) whose owned_paths overlap with paths, excluding leases held by
// excludeAgentID. Scans all leases in leaseCol directly so >500 leases never
// miss a conflict.
func (s *Service) CheckLeasePaths(_ context.Context, repo string, paths []string, excludeAgentID string) []LeaseRecord {
	if s == nil || len(paths) == 0 {
		return nil
	}
	normPaths := normalizeOwnedPaths(paths)
	if len(normPaths) == 0 {
		return nil
	}
	repoKeys := s.repoMatchKeys(repo)
	exclLow := strings.ToLower(strings.TrimSpace(excludeAgentID))
	now := s.now()
	var conflicts []LeaseRecord

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.leaseCol == nil {
		return nil
	}
	_ = doccodec.ForEachJSON(s.leaseCol, 0, func(_, raw []byte) error {
		var rec LeaseRecord
		if err := DecodeLeaseRecord(raw, &rec); err != nil {
			return nil
		}
		rec = hydrateLease(rec, now)
		if rec.State != "active" || rec.IsStale {
			return nil
		}
		if len(repoKeys) > 0 {
			rLow := strings.ToLower(strings.TrimSpace(rec.Repo))
			matched := false
			for _, rk := range repoKeys {
				if rLow == rk {
					matched = true
					break
				}
			}
			if !matched {
				return nil
			}
		}
		if exclLow != "" && strings.EqualFold(rec.HolderAgentID, exclLow) {
			return nil
		}
		if len(rec.OwnedPaths) == 0 {
			return nil
		}
		if pathSlicesOverlap(normPaths, rec.OwnedPaths) {
			conflicts = append(conflicts, rec)
		}
		return nil
	})
	return conflicts
}
