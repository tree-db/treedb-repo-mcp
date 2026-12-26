package coord

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func TestLeaseDefaultTTLAndPassiveAutoRenew(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 4, 19, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	const sess = "90dbc0c1-ad9e-4f93-aac6-a57864745181"
	res, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:  "snissn/gomap#PR-6250",
		Repo:      "snissn/gomap",
		AgentID:   "agy-worker-1",
		SessionID: sess,
		Summary:   "active PR work",
	})
	if err != nil || !res.OK || res.Lease == nil {
		t.Fatalf("AcquireLease: err=%v res=%+v", err, res)
	}
	if res.Lease.TTLSec != DefaultLeaseTTLSec || DefaultLeaseTTLSec != 1800 {
		t.Fatalf("default TTLSec=%d, want 1800", res.Lease.TTLSec)
	}
	initialExpiry := res.Lease.ExpiresAt

	// Advance 10 minutes: TouchPresence (active status) passively renews the lease.
	now = now.Add(10 * time.Minute)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agy-worker-1",
		SessionID: sess,
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence: %v", err)
	}
	leases := svc.ListLeases(ctx, LeaseFilter{Repo: "snissn/gomap", Limit: 10})
	if len(leases) != 1 {
		t.Fatalf("ListLeases: len=%d", len(leases))
	}
	if leases[0].ExpiresAt <= initialExpiry {
		t.Fatalf("expected passive auto-renew to advance ExpiresAt beyond %d, got %d", initialExpiry, leases[0].ExpiresAt)
	}
	afterFirstRenew := leases[0].ExpiresAt

	// Within 60s throttle window, another active call must NOT write again.
	now = now.Add(20 * time.Second)
	if n := svc.ExtendAgentLeasesPassive("agy-worker-1", sess); n != 0 {
		t.Fatalf("expected throttled auto-renew count=0, got %d", n)
	}

	// Status "done"/"idle"/"offline" must NOT extend the lease.
	now = now.Add(5 * time.Minute)
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agy-worker-1",
		SessionID: sess,
		Status:    "idle",
	}); err != nil {
		t.Fatalf("TouchPresence(idle): %v", err)
	}
	leases = svc.ListLeases(ctx, LeaseFilter{Repo: "snissn/gomap", Limit: 10})
	if leases[0].ExpiresAt != afterFirstRenew {
		t.Fatalf("idle TouchPresence must NOT extend lease: got %d want %d", leases[0].ExpiresAt, afterFirstRenew)
	}
}

func TestNotifyExpiringLeasesSendsOneShotPingAndResetsOnHeartbeat(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 4, 19, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	const sess = "f6992ee3-a252-45ad-8938-a45c77fad3fc"
	sub, unsub, err := svc.SubscribeSessionMessages("watch-"+sess, "agy-silent", "watch", sess, "laptop", "")
	if err != nil {
		t.Fatalf("SubscribeSessionMessages: %v", err)
	}
	defer unsub()

	res, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:  "snissn/gomap#PR-6299",
		Repo:      "snissn/gomap",
		AgentID:   "agy-silent",
		SessionID: sess,
		TTLSec:    600,
	})
	if err != nil || !res.OK || res.Lease == nil {
		t.Fatalf("AcquireLease: err=%v res=%+v", err, res)
	}

	// Also create a short-lived test lease (<120s) that must NOT trigger pings.
	if _, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: "test/short-ttl",
		AgentID:  "agy-silent",
		TTLSec:   30,
	}); err != nil {
		t.Fatalf("AcquireLease(short): %v", err)
	}

	// At T+2m (8m remaining > 5m warnWindow): zero pings.
	now = now.Add(2 * time.Minute)
	if n := svc.NotifyExpiringLeases(ctx, 5*time.Minute); n != 0 {
		t.Fatalf("expected 0 pings at 8m remaining, got %d", n)
	}

	// At T+6m (4m remaining <= 5m warnWindow): exactly 1 ping delivered live!
	now = now.Add(4 * time.Minute)
	if n := svc.NotifyExpiringLeases(ctx, 5*time.Minute); n != 1 {
		t.Fatalf("expected 1 ping at 4m remaining, got %d", n)
	}
	select {
	case msg := <-sub.Ch:
		if msg.FromAgentID != leaseMonitorAgentID || !strings.Contains(msg.Body, res.Lease.LeaseID) {
			t.Fatalf("unexpected lease monitor ping: %+v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for lease monitor ping")
	}

	// Second sweep in the same window must NOT re-ping (idempotent).
	now = now.Add(1 * time.Minute)
	if n := svc.NotifyExpiringLeases(ctx, 5*time.Minute); n != 0 {
		t.Fatalf("expected 0 duplicate pings, got %d", n)
	}

	// Explicit heartbeat clears ExpiryNotifiedAt so a future expiry window pings again.
	if hb, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		LeaseID:   res.Lease.LeaseID,
		AgentID:   "agy-silent",
		SessionID: sess,
	}); err != nil || !hb.OK {
		t.Fatalf("HeartbeatLease: err=%v res=%+v", err, hb)
	}
	now = now.Add(7 * time.Minute)
	if n := svc.NotifyExpiringLeases(ctx, 5*time.Minute); n != 1 {
		t.Fatalf("expected 1 ping in renewed expiry window, got %d", n)
	}
}

func TestPassiveRenewThrottleBoundedAndSessionlessIsolated(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 4, 19, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	// 1. Sessionless lease held by agent-A must NOT be renewed by agent-B sharing a canonical session.
	const sharedSess = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	resA, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: "snissn/gomap#sessionless",
		AgentID:  "agent-a",
		TTLSec:   120,
	})
	if err != nil || !resA.OK {
		t.Fatalf("AcquireLease(agent-a): err=%v res=%+v", err, resA)
	}
	_, _ = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agent-a", SessionID: sharedSess, Status: "working"})
	_, _ = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agent-b", SessionID: sharedSess, Status: "working"})

	// Advance exactly 60s: agent-b must NOT renew agent-a's sessionless lease,
	// while agent-a at exactly 60s MUST renew its 120s lease.
	now = now.Add(60 * time.Second)
	if n := svc.ExtendAgentLeasesPassive("agent-b", sharedSess); n != 0 {
		t.Fatalf("expected 0 renewals from alias agent-b for sessionless lease, got %d", n)
	}
	if n := svc.ExtendAgentLeasesPassive("agent-a", ""); n != 1 {
		t.Fatalf("expected 1 renewal for 120s lease at exact 60s boundary, got %d", n)
	}

	// 2. Throttle map must stay strictly bounded <= maxLeaseAutoRenewThrottleEntries.
	for i := 0; i < maxLeaseAutoRenewThrottleEntries+50; i++ {
		svc.ExtendAgentLeasesPassive("agent-spam-"+string(rune('a'+i%26))+"-"+time.Duration(i).String(), "")
	}
	svc.leaseRenewMu.Lock()
	gotLen := len(svc.lastLeaseAutoRenew)
	svc.leaseRenewMu.Unlock()
	if gotLen > maxLeaseAutoRenewThrottleEntries {
		t.Fatalf("throttle map grew to %d > cap %d", gotLen, maxLeaseAutoRenewThrottleEntries)
	}

	// 3. Cancelled context in NotifyExpiringLeases must not leave unsent leases stamped.
	now = now.Add(110 * time.Second)
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if n := svc.NotifyExpiringLeases(cancelCtx, 5*time.Minute); n != 0 {
		t.Fatalf("expected 0 pings on cancelled ctx, got %d", n)
	}
	if n := svc.NotifyExpiringLeases(ctx, 5*time.Minute); n != 1 {
		t.Fatalf("expected 1 ping on subsequent live ctx after cancelled sweep, got %d", n)
	}
}

func TestRetroSprintErgonomics(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	// 1. Canonical UUID acquire -> non-canonical transport mcp_* release succeeds;
	//    different canonical UUID release still fails with NOT_LEASE_HOLDER.
	const canonA = "932d3060-13d7-4736-a7e5-0425fb81ac08"
	const canonB = "11111111-2222-4333-8444-555555555555"
	acq, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "pr:6264",
		Repo:       "snissn/gomap",
		AgentID:    "agy-laptop",
		SessionID:  canonA,
		OwnedPaths: []string{"TreeDB/collections/column_query.go"},
		TTLSec:     600,
	})
	if err != nil || !acq.OK {
		t.Fatalf("AcquireLease: err=%v res=%+v", err, acq)
	}
	// CheckLeasePaths detects overlap for peer agent, ignores self.
	if conflicts := svc.CheckLeasePaths(ctx, "snissn/gomap", []string{"TreeDB/collections/column_query.go"}, "agy-other"); len(conflicts) != 1 {
		t.Fatalf("expected 1 path conflict for peer, got %d", len(conflicts))
	}
	if conflicts := svc.CheckLeasePaths(ctx, "snissn/gomap", []string{"TreeDB/collections/column_query.go"}, "agy-laptop"); len(conflicts) != 0 {
		t.Fatalf("expected 0 path conflicts for self, got %d", len(conflicts))
	}
	// Different canonical session must still be rejected.
	if relBad, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
		Resource:  "pr:6264",
		AgentID:   "agy-laptop",
		SessionID: canonB,
	}); err != nil || relBad.OK {
		t.Fatalf("expected different canonical session to be rejected, err=%v res=%+v", err, relBad)
	}
	// Non-canonical transport fallback (mcp_*) with matching agent_id must succeed.
	if relOK, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
		Resource:  "pr:6264",
		AgentID:   "agy-laptop",
		SessionID: "mcp_ccd8c58c3b48ea62",
	}); err != nil || !relOK.OK {
		t.Fatalf("expected mcp_* transport fallback release to succeed, err=%v res=%+v", err, relOK)
	}

	// 2. NotifyExpiringLeases suppresses ping & renews in place when holder was active <5m ago.
	acq2, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:  "pr:6265",
		Repo:      "snissn/gomap",
		AgentID:   "agy-active-peer",
		SessionID: canonA,
		TTLSec:    600,
	})
	if err != nil || !acq2.OK {
		t.Fatalf("AcquireLease(2): err=%v res=%+v", err, acq2)
	}
	now = now.Add(7 * time.Minute) // 3m remaining (< 5m warnWindow)
	_, _ = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agy-active-peer", SessionID: canonA, Status: "working"})
	if n := svc.NotifyExpiringLeases(ctx, 5*time.Minute); n != 0 {
		t.Fatalf("expected 0 expiry pings for recently active holder, got %d", n)
	}

	// 3. SendMessage supports up to 16000 runes without truncation and sets Truncated=true above 16000.
	msg8k, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "agy-a",
		ToAgentID:   "agy-b",
		Body:        strings.Repeat("x", 8000),
	})
	if err != nil || msg8k.Truncated || len(msg8k.Body) != 8000 {
		t.Fatalf("expected 8000-rune message untruncated, err=%v trunc=%v len=%d", err, msg8k.Truncated, len(msg8k.Body))
	}
	msg20k, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "agy-a",
		ToAgentID:   "agy-b",
		Body:        strings.Repeat("y", 20000),
	})
	if err != nil || !msg20k.Truncated || msg20k.OriginalRunes != 20000 || len(msg20k.Body) != 16000 {
		t.Fatalf("expected 20000-rune message truncated with warning, err=%v trunc=%v orig=%d len=%d", err, msg20k.Truncated, msg20k.OriginalRunes, len(msg20k.Body))
	}
}

func TestPruneStaleLeasesRetentionWindow(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID:   "host185",
		Kind:     "lan",
		Cores:    16,
		MaxSlots: 6,
	}); err != nil {
		t.Fatalf("RegisterComputeHost: %v", err)
	}

	// Acquire old-stale agent & compute leases at t=0 (TTL 60s -> expires at t=1m).
	oldAgent, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: "issue:old-stale",
		Repo:     "snissn/treedb-repo-mcp",
		AgentID:  "agy-old",
		TTLSec:   60,
	})
	if err != nil || !oldAgent.OK {
		t.Fatalf("AcquireLease(old): err=%v res=%+v", err, oldAgent)
	}
	oldComp, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID:   "host185",
		AgentID:  "agy-old",
		Workload: "go-build",
		TTLSec:   60,
	})
	if err != nil || !oldComp.Acquired {
		t.Fatalf("AcquireComputeLease(old): err=%v res=%+v", err, oldComp)
	}

	// Advance 23h -> acquire recent-stale leases (TTL 60s -> expires at t=23h1m).
	now = now.Add(23 * time.Hour)
	recentAgent, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: "issue:recent-stale",
		Repo:     "snissn/treedb-repo-mcp",
		AgentID:  "agy-recent",
		TTLSec:   60,
	})
	if err != nil || !recentAgent.OK {
		t.Fatalf("AcquireLease(recent): err=%v res=%+v", err, recentAgent)
	}
	recentComp, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID:   "host185",
		AgentID:  "agy-recent",
		Workload: "go-build",
		TTLSec:   60,
	})
	if err != nil || !recentComp.Acquired {
		t.Fatalf("AcquireComputeLease(recent): err=%v res=%+v", err, recentComp)
	}

	// Advance 2h (t=25h):
	// - old leases have been stale for 24h59m (>= 24h default retention -> pruned)
	// - recent leases have been stale for 1h59m (< 24h -> preserved)
	now = now.Add(2 * time.Hour)
	activeAgent, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: "issue:still-active",
		Repo:     "snissn/treedb-repo-mcp",
		AgentID:  "agy-active",
		TTLSec:   1800,
	})
	if err != nil || !activeAgent.OK {
		t.Fatalf("AcquireLease(active): err=%v res=%+v", err, activeAgent)
	}
	activeComp, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID:   "host185",
		AgentID:  "agy-active",
		Workload: "go-build",
		TTLSec:   1800,
	})
	if err != nil || !activeComp.Acquired {
		t.Fatalf("AcquireComputeLease(active): err=%v res=%+v", err, activeComp)
	}

	res, err := svc.PruneStaleLeases(ctx, 0)
	if err != nil {
		t.Fatalf("PruneStaleLeases: %v", err)
	}
	if res.AgentLeasesPruned != 1 || res.ComputeLeasesPruned != 1 {
		t.Fatalf("expected 1 agent + 1 compute lease pruned, got %+v", res)
	}

	// Old stale leases are gone; recent stale + active leases remain.
	if rec, err := svc.InspectLease(ctx, "issue:old-stale"); err != nil || rec != nil {
		t.Fatalf("expected old-stale agent lease pruned, got rec=%+v err=%v", rec, err)
	}
	if rec, err := svc.InspectLease(ctx, "issue:recent-stale"); err != nil || rec == nil || rec.State != "stale" {
		t.Fatalf("expected recent-stale agent lease preserved, got rec=%+v err=%v", rec, err)
	}
	if rec, err := svc.InspectLease(ctx, "issue:still-active"); err != nil || rec == nil || rec.State != "active" {
		t.Fatalf("expected still-active agent lease preserved, got rec=%+v err=%v", rec, err)
	}

	compLeases, err := svc.ListComputeLeases(ctx, "host185", "", "all")
	if err != nil {
		t.Fatalf("ListComputeLeases: %v", err)
	}
	if len(compLeases) != 2 {
		t.Fatalf("expected 2 remaining compute leases (recent-stale + active), got %d: %+v", len(compLeases), compLeases)
	}
	seen := make(map[string]string, len(compLeases))
	for _, l := range compLeases {
		seen[l.LeaseID] = l.State
	}
	if _, ok := seen[oldComp.Lease.LeaseID]; ok {
		t.Fatalf("expected old stale compute lease %s to be pruned", oldComp.Lease.LeaseID)
	}
	if seen[recentComp.Lease.LeaseID] != "stale" || seen[activeComp.Lease.LeaseID] != "active" {
		t.Fatalf("unexpected remaining compute lease states: %+v", seen)
	}

	// Second call with nothing past retention must be a no-op.
	res2, err := svc.PruneStaleLeases(ctx, 0)
	if err != nil {
		t.Fatalf("PruneStaleLeases(2): %v", err)
	}
	if res2.AgentLeasesPruned != 0 || res2.ComputeLeasesPruned != 0 {
		t.Fatalf("expected 0 pruned on second pass, got %+v", res2)
	}

	// Pruned tombstone must be excluded from ListLeases(status="all").
	allAgentLeases := svc.ListLeases(ctx, LeaseFilter{Repo: "snissn/treedb-repo-mcp", Status: "all", Limit: 20})
	for _, l := range allAgentLeases {
		if l.Resource == "issue:old-stale" {
			t.Fatalf("expected pruned tombstone to be excluded from ListLeases(all), got %+v", l)
		}
	}

	// Reacquiring the pruned resource must strictly increment fence_token (> previous).
	prevFence := oldAgent.Lease.FenceToken
	reacq, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: "issue:old-stale",
		Repo:     "snissn/treedb-repo-mcp",
		AgentID:  "agy-reacquire",
		TTLSec:   600,
	})
	if err != nil || !reacq.OK || reacq.Lease == nil {
		t.Fatalf("AcquireLease(reacquire pruned): err=%v res=%+v", err, reacq)
	}
	if reacq.Lease.FenceToken <= prevFence {
		t.Fatalf("expected fence_token > %d after pruning and reacquiring, got %d", prevFence, reacq.Lease.FenceToken)
	}
	if reacq.TookOverStale {
		t.Fatalf("expected TookOverStale=false when reacquiring an already-pruned resource")
	}
}

func TestPruneStaleLeasesTerminalComputeRetention(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	base := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := base
	svc.SetNowFunc(func() time.Time { return now })

	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID:   "host111",
		Kind:     "lan",
		Cores:    16,
		MaxSlots: 8,
	}); err != nil {
		t.Fatalf("RegisterComputeHost: %v", err)
	}

	// 1. Seed old released (>7d) and old expired (>7d) leases at t=0.
	oldReleased, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-rel-old", Workload: "go-build", TTLSec: 600,
	})
	if err != nil || !oldReleased.Acquired {
		t.Fatalf("acquire oldReleased: err=%v res=%+v", err, oldReleased)
	}
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: oldReleased.Lease.LeaseID, AgentID: "agy-rel-old",
	}); err != nil {
		t.Fatalf("release oldReleased: %v", err)
	}

	oldExpiredRec := ComputeLeaseRecord{
		LeaseID:       "clease_expired_old_01",
		HostID:        "host111",
		HolderAgentID: "agy-exp-old",
		HolderLower:   "agy-exp-old",
		Workload:      "go-build",
		Slots:         1,
		State:         "expired",
		CreatedAt:     now.Unix(),
		CreatedAtISO:  now.Format(time.RFC3339),
		UpdatedAt:     now.Unix(),
		UpdatedAtISO:  now.Format(time.RFC3339),
		ExpiresAt:     now.Unix() + 60,
		ExpiresAtISO:  now.Add(60 * time.Second).Format(time.RFC3339),
		TTLSec:        60,
	}
	if raw, err := jsoncodec.Marshal(oldExpiredRec); err != nil {
		t.Fatalf("marshal oldExpiredRec: %v", err)
	} else {
		svc.mu.Lock()
		err = svc.putDoc(svc.computeLeaseCol, []byte(oldExpiredRec.LeaseID), raw)
		svc.mu.Unlock()
		if err != nil {
			t.Fatalf("put oldExpiredRec: %v", err)
		}
	}

	// 2. Advance 3 days -> seed recent released (<7d) and recent expired (<7d) leases.
	now = base.Add(3 * 24 * time.Hour)
	recentReleased, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-rel-recent", Workload: "go-build", TTLSec: 600,
	})
	if err != nil || !recentReleased.Acquired {
		t.Fatalf("acquire recentReleased: err=%v res=%+v", err, recentReleased)
	}
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: recentReleased.Lease.LeaseID, AgentID: "agy-rel-recent",
	}); err != nil {
		t.Fatalf("release recentReleased: %v", err)
	}

	recentExpiredRec := ComputeLeaseRecord{
		LeaseID:       "clease_expired_recent_01",
		HostID:        "host111",
		HolderAgentID: "agy-exp-recent",
		HolderLower:   "agy-exp-recent",
		Workload:      "go-build",
		Slots:         1,
		State:         "expired",
		CreatedAt:     now.Unix(),
		CreatedAtISO:  now.Format(time.RFC3339),
		UpdatedAt:     now.Unix(),
		UpdatedAtISO:  now.Format(time.RFC3339),
		ExpiresAt:     now.Unix() + 60,
		ExpiresAtISO:  now.Add(60 * time.Second).Format(time.RFC3339),
		TTLSec:        60,
	}
	if raw, err := jsoncodec.Marshal(recentExpiredRec); err != nil {
		t.Fatalf("marshal recentExpiredRec: %v", err)
	} else {
		svc.mu.Lock()
		err = svc.putDoc(svc.computeLeaseCol, []byte(recentExpiredRec.LeaseID), raw)
		svc.mu.Unlock()
		if err != nil {
			t.Fatalf("put recentExpiredRec: %v", err)
		}
	}

	// 3. Advance to 6d (t=6d): acquire old-stale lease (TTL 60s -> stale for ~25h at t=7d+1h).
	now = base.Add(6 * 24 * time.Hour)
	oldStale, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-stale-old", Workload: "go-build", TTLSec: 60,
	})
	if err != nil || !oldStale.Acquired {
		t.Fatalf("acquire oldStale: err=%v res=%+v", err, oldStale)
	}

	// 4. Advance to 7d (t=7d): acquire recent-stale lease (TTL 60s -> stale for 59m at t=7d+1h).
	now = base.Add(7 * 24 * time.Hour)
	recentStale, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-stale-recent", Workload: "go-build", TTLSec: 60,
	})
	if err != nil || !recentStale.Acquired {
		t.Fatalf("acquire recentStale: err=%v res=%+v", err, recentStale)
	}

	// 5. Advance to 7d+1h: create active lease and pending_ack offer.
	now = base.Add(7*24*time.Hour + time.Hour)
	activeLease, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-active", Workload: "go-build", TTLSec: 1800,
	})
	if err != nil || !activeLease.Acquired {
		t.Fatalf("acquire activeLease: err=%v res=%+v", err, activeLease)
	}
	pendingAckRec := ComputeLeaseRecord{
		LeaseID:        "clease_pending_ack_keep_01",
		HostID:         "host111",
		HolderAgentID:  "agy-pending",
		HolderLower:    "agy-pending",
		Workload:       "go-build",
		Slots:          1,
		State:          "pending_ack",
		AckDeadline:    now.Unix() + 60,
		AckDeadlineISO: now.Add(60 * time.Second).Format(time.RFC3339),
		CreatedAt:      now.Unix(),
		CreatedAtISO:   now.Format(time.RFC3339),
		UpdatedAt:      now.Unix(),
		UpdatedAtISO:   now.Format(time.RFC3339),
		ExpiresAt:      now.Unix() + 60,
		ExpiresAtISO:   now.Add(60 * time.Second).Format(time.RFC3339),
		TTLSec:         900,
	}
	if raw, err := jsoncodec.Marshal(pendingAckRec); err != nil {
		t.Fatalf("marshal pendingAckRec: %v", err)
	} else {
		svc.mu.Lock()
		err = svc.putDoc(svc.computeLeaseCol, []byte(pendingAckRec.LeaseID), raw)
		svc.mu.Unlock()
		if err != nil {
			t.Fatalf("put pendingAckRec: %v", err)
		}
	}

	// Reopen a fresh Service on the same manager so any cache is populated from persisted docs.
	svc2, err := OpenOnManager(svc.manager, svc.flushFn, false)
	if err != nil {
		t.Fatalf("reopen svc2: %v", err)
	}
	svc2.SetNowFunc(func() time.Time { return now })

	// PruneStaleLeases must prune:
	// - oldReleased (>=7d)
	// - oldExpiredRec (>=7d)
	// - oldStale (>=24h)
	// And preserve:
	// - recentReleased (<7d)
	// - recentExpiredRec (<7d)
	// - recentStale (<24h)
	// - activeLease
	// - pendingAckRec
	res, err := svc2.PruneStaleLeases(ctx, 0)
	if err != nil {
		t.Fatalf("PruneStaleLeases: %v", err)
	}
	if res.ComputeLeasesPruned != 3 {
		t.Fatalf("expected 3 compute leases pruned (old stale + old released + old expired), got %+v", res)
	}

	remaining, err := svc2.ListComputeLeases(ctx, "host111", "", "all")
	if err != nil {
		t.Fatalf("ListComputeLeases: %v", err)
	}
	byID := make(map[string]string, len(remaining))
	for _, l := range remaining {
		byID[l.LeaseID] = l.State
	}
	for _, prunedID := range []string{oldReleased.Lease.LeaseID, oldExpiredRec.LeaseID, oldStale.Lease.LeaseID} {
		if _, ok := byID[prunedID]; ok {
			t.Fatalf("expected %s to be pruned, still present: %+v", prunedID, byID)
		}
	}
	wantPreserved := map[string]string{
		recentReleased.Lease.LeaseID: "released",
		recentExpiredRec.LeaseID:     "expired",
		recentStale.Lease.LeaseID:    "stale",
		activeLease.Lease.LeaseID:    "active",
		pendingAckRec.LeaseID:        "pending_ack",
	}
	if len(byID) != len(wantPreserved) {
		t.Fatalf("remaining count=%d want %d: got=%+v", len(byID), len(wantPreserved), byID)
	}
	for id, wantState := range wantPreserved {
		if got := byID[id]; got != wantState {
			t.Fatalf("lease %s state=%q want %q", id, got, wantState)
		}
	}

	// Verify AdvanceComputeWaitlist throttled hourly pruning also reaps recentReleased & recentExpiredRec once >=7d old.
	// Advance to t=10d+2h (recentReleased/recentExpiredRec at t=3d are now 7d2h old).
	now = base.Add(10*24*time.Hour + 2*time.Hour)
	if err := svc2.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatalf("AdvanceComputeWaitlist: %v", err)
	}
	afterSweep, err := svc2.ListComputeLeases(ctx, "host111", "", "all")
	if err != nil {
		t.Fatalf("ListComputeLeases after sweep: %v", err)
	}
	afterByID := make(map[string]string, len(afterSweep))
	for _, l := range afterSweep {
		afterByID[l.LeaseID] = l.State
	}
	if _, ok := afterByID[recentReleased.Lease.LeaseID]; ok {
		t.Fatalf("expected AdvanceComputeWaitlist to prune >=7d released lease %s", recentReleased.Lease.LeaseID)
	}
	if _, ok := afterByID[recentExpiredRec.LeaseID]; ok {
		t.Fatalf("expected AdvanceComputeWaitlist to prune >=7d expired lease %s", recentExpiredRec.LeaseID)
	}
}
