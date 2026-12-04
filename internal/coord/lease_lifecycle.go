package coord

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

const maxLeaseAutoRenewThrottleEntries = 256

// ExtendAgentLeasesPassive cheaply renews active leases held by agentID (or its
// canonical session) when the agent demonstrates active work (MCP tool calls or
// presence heartbeats). Throttled to at most once every 60s per agent in memory
// (with a strictly bounded cache) to avoid COW write amplification, and skips
// short-lived test leases (<120s).
func (s *Service) ExtendAgentLeasesPassive(agentID, sessionID string) int {
	if s == nil || s.readOnly || s.leaseCol == nil {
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
		if s.closed || s.leaseCol == nil {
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
	if s == nil || s.readOnly || s.leaseCol == nil || s.msgCol == nil {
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

	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed || s.leaseCol == nil {
			return
		}
		nowUnix := s.now().Unix()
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
