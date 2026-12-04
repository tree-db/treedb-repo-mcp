package coord

import (
	"context"
	"strings"
	"testing"
	"time"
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
