package coord

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestComputeWaitlistFIFO_NoSnipe_AcceptAndDecline(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 6, 6, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 2, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatalf("register host111: %v", err)
	}

	// Holder fills all 2 slots with go-test-race.
	held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-holder", Workload: "go-test-race", Repo: "snissn/treedb-repo-mcp",
	})
	if err != nil || !held.Acquired {
		t.Fatalf("holder acquire: err=%v res=%+v", err, held)
	}

	// Agent A queues with wait_if_busy=true -> position 1.
	qA, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", Repo: "snissn/treedb-repo-mcp",
		WaitIfBusy: true, TTLSec: 600,
	})
	if err != nil || qA.Acquired || !qA.Queued || qA.Waiter == nil || qA.QueuePosition != 1 {
		t.Fatalf("expected agy-a queued at pos 1, got err=%v res=%+v", err, qA)
	}

	// Agent B queues -> position 2.
	qB, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-b", Workload: "go-test-race", Repo: "snissn/treedb-repo-mcp",
		WaitIfBusy: true,
	})
	if err != nil || qB.Acquired || !qB.Queued || qB.Waiter == nil || qB.QueuePosition != 2 {
		t.Fatalf("expected agy-b queued at pos 2, got err=%v res=%+v", err, qB)
	}

	// Deduplication: Agent A re-requesting same (agent, workload, host) keeps WaiterID and pos 1.
	qADup, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", Repo: "snissn/treedb-repo-mcp",
		WaitIfBusy: true, TTLSec: 720,
	})
	if err != nil || !qADup.Queued || qADup.Waiter.WaiterID != qA.Waiter.WaiterID || qADup.QueuePosition != 1 {
		t.Fatalf("expected deduped waiter for agy-a at pos 1, got err=%v res=%+v", err, qADup)
	}

	// Pool snapshot exposes waitlist and count.
	snap, err := svc.ComputePoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.WaitlistCount != 2 || len(snap.Waitlist) != 2 || snap.Waitlist[0].AgentID != "agy-a" || snap.Waitlist[1].AgentID != "agy-b" {
		t.Fatalf("unexpected waitlist in snapshot: count=%d list=%+v", snap.WaitlistCount, snap.Waitlist)
	}

	// Holder releases -> auto-offers host111 to agy-a as pending_ack for 60s.
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: held.Lease.LeaseID, AgentID: "agy-holder",
	}); err != nil {
		t.Fatalf("release holder: %v", err)
	}

	pending, err := svc.ListComputeLeases(ctx, "host111", "agy-a", "pending_ack")
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 pending_ack lease for agy-a, got err=%v leases=%+v", err, pending)
	}
	offer := pending[0]
	if offer.AckDeadline != now.Unix()+DefaultComputeAckTimeoutSec || offer.AckInSec != DefaultComputeAckTimeoutSec {
		t.Fatalf("unexpected ack deadline on offer: %+v", offer)
	}

	// High-priority offer message delivered to agy-a's inbox.
	inboxA, err := svc.Inbox(ctx, InboxOptions{AgentID: "agy-a"})
	if err != nil {
		t.Fatalf("inbox agy-a: %v", err)
	}
	if len(inboxA.Messages) == 0 || inboxA.Messages[0].FromAgentID != computeSchedulerAgentID || inboxA.Messages[0].Priority != "high" {
		t.Fatalf("expected high-priority offer message for agy-a, got %+v", inboxA.Messages)
	}
	if !strings.Contains(inboxA.Messages[0].Body, offer.LeaseID) || !strings.Contains(inboxA.Messages[0].Body, `action="accept"`) {
		t.Fatalf("offer message missing lease_id or accept hint: %s", inboxA.Messages[0].Body)
	}

	// Anti-snipe: Agent C cannot acquire host111 while pending_ack is reserved.
	snipe, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-sniper", Workload: "go-test-race",
	})
	if err != nil || snipe.Acquired {
		t.Fatalf("expected sniper blocked during pending_ack, got err=%v res=%+v", err, snipe)
	}

	// Wrong agent cannot accept agy-a's offer.
	if _, err := svc.AcceptComputeLease(ctx, ComputeAcceptInput{
		LeaseID: offer.LeaseID, AgentID: "agy-b",
	}); err == nil || !strings.Contains(err.Error(), "NOT_LEASE_HOLDER") {
		t.Fatalf("expected NOT_LEASE_HOLDER for agy-b accept, got %v", err)
	}

	// Agent A declines -> does NOT requeue A, and immediately offers to B!
	dec, err := svc.DeclineComputeLease(ctx, ComputeDeclineInput{
		LeaseID: offer.LeaseID, AgentID: "agy-a",
	})
	if err != nil || !dec.Declined {
		t.Fatalf("decline failed: err=%v res=%+v", err, dec)
	}

	pendingB, err := svc.ListComputeLeases(ctx, "host111", "agy-b", "pending_ack")
	if err != nil || len(pendingB) != 1 {
		t.Fatalf("expected immediate pending_ack offer for agy-b after agy-a declined, got err=%v leases=%+v", err, pendingB)
	}

	// Agent B accepts within 60s -> transitions to active with full TTL.
	now = now.Add(20 * time.Second)
	accB, err := svc.AcceptComputeLease(ctx, ComputeAcceptInput{
		LeaseID: pendingB[0].LeaseID, AgentID: "agy-b",
	})
	if err != nil || !accB.Acquired || !accB.Accepted || accB.Lease.State != "active" {
		t.Fatalf("accept agy-b failed: err=%v res=%+v", err, accB)
	}
	if accB.Lease.AckDeadline != 0 || accB.Lease.WaiterMeta != nil || accB.Host == nil || accB.Host.HostID != "host111" || accB.RecommendedGoP < 1 {
		t.Fatalf("unexpected accepted lease state: %+v", accB)
	}
}

func TestComputeWaitlistAckTimeout_ActiveRequeuesAndDropsAtMax_InactiveDropsImmediately(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 6, 7, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 2, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Mark agy-active as working, agy-idle as idle.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agy-active", Status: "working"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agy-second", Status: "working"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agy-idle", Status: "idle"}); err != nil {
		t.Fatal(err)
	}

	held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-holder", Workload: "go-test-race",
	})
	if err != nil || !held.Acquired {
		t.Fatalf("holder acquire: err=%v res=%+v", err, held)
	}

	// Enqueue: 1) agy-active, 2) agy-idle, 3) agy-second.
	for _, aid := range []string{"agy-active", "agy-idle", "agy-second"} {
		res, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			AutoPick: true, AgentID: aid, Workload: "go-test-race", WaitIfBusy: true,
		})
		if err != nil || !res.Queued {
			t.Fatalf("enqueue %s: err=%v res=%+v", aid, err, res)
		}
	}

	// Release holder -> offers to agy-active.
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: held.Lease.LeaseID, AgentID: "agy-holder"}); err != nil {
		t.Fatal(err)
	}

	// 61s passes without accept: agy-active (working, missed 1/2) moves to back of FIFO;
	// agy-idle (next in FIFO) gets offered pending_ack.
	now = now.Add(61 * time.Second)
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatal(err)
	}
	pendingIdle, _ := svc.ListComputeLeases(ctx, "host111", "agy-idle", "pending_ack")
	if len(pendingIdle) != 1 {
		t.Fatalf("expected agy-idle to receive offer after agy-active timed out, got %+v", pendingIdle)
	}
	snap, _ := svc.ComputePoolSnapshot(ctx)
	if len(snap.Waitlist) != 2 || snap.Waitlist[0].AgentID != "agy-second" || snap.Waitlist[1].AgentID != "agy-active" || snap.Waitlist[1].MissedAcks != 1 {
		t.Fatalf("expected waitlist=[agy-second, agy-active(missed=1)], got %+v", snap.Waitlist)
	}

	// 61s passes without accept for agy-idle: agy-idle is status=idle -> DROPPED immediately!
	// agy-second gets offered pending_ack.
	now = now.Add(61 * time.Second)
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatal(err)
	}
	pendingSecond, _ := svc.ListComputeLeases(ctx, "host111", "agy-second", "pending_ack")
	if len(pendingSecond) != 1 {
		t.Fatalf("expected agy-second to receive offer after agy-idle dropped, got %+v", pendingSecond)
	}
	snap, _ = svc.ComputePoolSnapshot(ctx)
	if len(snap.Waitlist) != 1 || snap.Waitlist[0].AgentID != "agy-active" {
		t.Fatalf("expected only agy-active left in waitlist (agy-idle dropped), got %+v", snap.Waitlist)
	}

	// agy-second declines -> agy-active gets its 2nd offer.
	if _, err := svc.DeclineComputeLease(ctx, ComputeDeclineInput{
		LeaseID: pendingSecond[0].LeaseID, AgentID: "agy-second",
	}); err != nil {
		t.Fatal(err)
	}
	pendingActive2, _ := svc.ListComputeLeases(ctx, "host111", "agy-active", "pending_ack")
	if len(pendingActive2) != 1 {
		t.Fatalf("expected agy-active to receive 2nd offer, got %+v", pendingActive2)
	}

	// 61s passes without accept -> missed_acks reaches 2/2 -> agy-active is DROPPED!
	now = now.Add(61 * time.Second)
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatal(err)
	}
	snap, _ = svc.ComputePoolSnapshot(ctx)
	if snap.WaitlistCount != 0 {
		t.Fatalf("expected agy-active dropped after reaching max_missed_acks=2, got waitlist=%+v", snap.Waitlist)
	}
	pendingAny, _ := svc.ListComputeLeases(ctx, "host111", "", "pending_ack")
	if len(pendingAny) != 0 {
		t.Fatalf("expected 0 pending_ack leases remaining, got %+v", pendingAny)
	}
}

func TestComputeWaitlistPressureRecoveryAndCancelWaitAndSweeper(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host185", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.185",
		Cores: 32, MemTotalGB: 128, MaxSlots: 4, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Mark host185 overloaded via critical swap pressure.
	lowMem := 3.0
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host185", MemAvailGB: &lowMem, SwapPressure: "critical", Load1: 4.0,
	}); err != nil {
		t.Fatal(err)
	}

	// Agent A and Agent B queue while host185 is overloaded.
	qA, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", WaitIfBusy: true, WaitTTLSec: 120,
	})
	if err != nil || !qA.Queued {
		t.Fatalf("expected agy-a queued while overloaded, got err=%v res=%+v", err, qA)
	}
	qB, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-b", Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qB.Queued {
		t.Fatalf("expected agy-b queued while overloaded, got err=%v res=%+v", err, qB)
	}

	// Cancel agy-b by waiter_id.
	canc, err := svc.CancelComputeWait(ctx, ComputeCancelWaitInput{
		WaiterID: qB.Waiter.WaiterID, AgentID: "agy-b",
	})
	if err != nil || !canc.Cancelled || len(canc.CancelledIDs) != 1 {
		t.Fatalf("cancel_wait failed: err=%v res=%+v", err, canc)
	}

	// Host185 recovers to normal pressure -> auto-offers to agy-a!
	goodMem := 32.0
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host185", MemAvailGB: &goodMem, SwapPressure: "normal", Load1: 1.0,
	}); err != nil {
		t.Fatal(err)
	}
	pendingA, _ := svc.ListComputeLeases(ctx, "host185", "agy-a", "pending_ack")
	if len(pendingA) != 1 {
		t.Fatalf("expected auto-offer on pressure recovery for agy-a, got %+v", pendingA)
	}

	// Verify sweeper starts and stops cleanly.
	sweepCtx, cancel := context.WithCancel(ctx)
	wait := StartComputeWaitlistSweeper(sweepCtx, svc, ComputeWaitlistSweeperConfig{
		Interval: 20 * time.Millisecond,
	})
	time.Sleep(50 * time.Millisecond)
	cancel()
	wait()
}

func TestComputeWaitlistPendingOfferReservesMemoryAndDedupesRetry(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	// 4-slot host with 8 GiB memory reserve.
	reserve := 8.0
	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 32, MaxSlots: 4, MemReserveGB: &reserve, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Start overloaded (low mem) so two 2-slot 6 GiB go-test-race waiters enqueue.
	lowMem := 10.0
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host111", MemAvailGB: &lowMem, SwapPressure: "normal", Load1: 1.0,
	}); err != nil {
		t.Fatal(err)
	}
	qA, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qA.Queued {
		t.Fatalf("expected agy-a queued, got err=%v res=%+v", err, qA)
	}
	qB, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-b", Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qB.Queued {
		t.Fatalf("expected agy-b queued, got err=%v res=%+v", err, qB)
	}

	// Recover to 16 GiB available: enough for ONE 6 GiB lease (16 >= 8+6=14),
	// NOT TWO (16-6=10 < 8+6=14). Sweep must offer ONLY agy-a and keep agy-b queued!
	medMem := 16.0
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host111", MemAvailGB: &medMem, SwapPressure: "normal", Load1: 1.0,
	}); err != nil {
		t.Fatal(err)
	}
	pendingA, _ := svc.ListComputeLeases(ctx, "host111", "agy-a", "pending_ack")
	pendingB, _ := svc.ListComputeLeases(ctx, "host111", "agy-b", "pending_ack")
	if len(pendingA) != 1 {
		t.Fatalf("expected 1 pending_ack offer for agy-a, got %+v", pendingA)
	}
	if len(pendingB) != 0 {
		t.Fatalf("expected 0 pending_ack offers for agy-b (memory budget exhausted by agy-a offer), got %+v", pendingB)
	}
	snap, _ := svc.ComputePoolSnapshot(ctx)
	if snap.WaitlistCount != 1 || snap.Waitlist[0].AgentID != "agy-b" {
		t.Fatalf("expected agy-b to remain queued, got waitlist=%+v", snap.Waitlist)
	}

	// Deduplication: agy-a retrying acquire(wait_if_busy=true) while holding pending_ack
	// must return its existing offer and NOT enqueue a duplicate waiter or acquire a
	// second lease even when spare capacity becomes available!
	highMem := 32.0
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host111", MemAvailGB: &highMem, SwapPressure: "normal", Load1: 1.0,
	}); err != nil {
		t.Fatal(err)
	}
	retryA, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil {
		t.Fatalf("retry acquire agy-a: %v", err)
	}
	if retryA.Acquired || retryA.Queued || retryA.Lease == nil || retryA.Lease.LeaseID != pendingA[0].LeaseID {
		t.Fatalf("expected retry to return existing pending_ack offer %s without acquiring/queueing, got %+v", pendingA[0].LeaseID, retryA)
	}
	activeA, _ := svc.ListComputeLeases(ctx, "host111", "agy-a", "active")
	if len(activeA) != 0 {
		t.Fatalf("expected 0 duplicate active leases for agy-a, got %+v", activeA)
	}
}

func TestComputeWaitlistDirectAcquireRemovesMatchingWaiter(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 2, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Holder acquires short-TTL lease filling host111.
	held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-holder", Workload: "go-test-race", TTLSec: 60,
	})
	if err != nil || !held.Acquired {
		t.Fatalf("holder acquire: err=%v res=%+v", err, held)
	}

	// agy-a queues with wait_if_busy=true.
	qA, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qA.Queued {
		t.Fatalf("expected agy-a queued, got err=%v res=%+v", err, qA)
	}

	// Blocking lease expires before the next sweeper tick; agy-a retries and acquires directly.
	now = now.Add(65 * time.Second)
	direct, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !direct.Acquired {
		t.Fatalf("expected direct acquire after holder expiry, got err=%v res=%+v", err, direct)
	}

	// Matching waiter must have been atomically removed.
	snap, _ := svc.ComputePoolSnapshot(ctx)
	if snap.WaitlistCount != 0 {
		t.Fatalf("expected matching waiter removed on direct acquire, got waitlist=%+v", snap.Waitlist)
	}

	// Releasing the direct lease must NOT issue a duplicate pending_ack offer to agy-a.
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: direct.Lease.LeaseID, AgentID: "agy-a",
	}); err != nil {
		t.Fatal(err)
	}
	pendingA, _ := svc.ListComputeLeases(ctx, "host111", "agy-a", "pending_ack")
	if len(pendingA) != 0 {
		t.Fatalf("expected 0 duplicate pending_ack offers for agy-a after release, got %+v", pendingA)
	}

	// Also verify that retrying after a pending_ack offer expires (before sweep) removes
	// the expired offer atomically so a later sweep does NOT requeue it for an active agent.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agy-a", Status: "working"}); err != nil {
		t.Fatal(err)
	}
	h2, _ := svc.AcquireComputeLease(ctx, ComputeAcquireInput{AutoPick: true, AgentID: "agy-h2", Workload: "go-test-race"})
	_, _ = svc.AcquireComputeLease(ctx, ComputeAcquireInput{AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", WaitIfBusy: true})
	_, _ = svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: h2.Lease.LeaseID, AgentID: "agy-h2"})
	// Advance past 60s ack deadline WITHOUT running sweeper, then retry acquire directly.
	now = now.Add(65 * time.Second)
	direct2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", WaitIfBusy: true})
	if err != nil || !direct2.Acquired {
		t.Fatalf("expected direct acquire after expired offer, got err=%v res=%+v", err, direct2)
	}
	// Sweeping now must NOT requeue the expired offer!
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatal(err)
	}
	snap, _ = svc.ComputePoolSnapshot(ctx)
	if snap.WaitlistCount != 0 {
		t.Fatalf("expected expired offer deleted on direct acquire (not requeued by sweep), got waitlist=%+v", snap.Waitlist)
	}

	// Also verify blocked retry after an expired offer reconciles the expired offer
	// so the sweeper does NOT create a duplicate waiter.
	_, _ = svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: direct2.Lease.LeaseID, AgentID: "agy-a"})
	h3, _ := svc.AcquireComputeLease(ctx, ComputeAcquireInput{AutoPick: true, AgentID: "agy-h3", Workload: "go-test-race"})
	_, _ = svc.AcquireComputeLease(ctx, ComputeAcquireInput{AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", WaitIfBusy: true})
	_, _ = svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: h3.Lease.LeaseID, AgentID: "agy-h3"})
	now = now.Add(65 * time.Second)
	// Another agent grabs host111 before sweep, so agy-a's retry is blocked and enqueues.
	_, _ = svc.AcquireComputeLease(ctx, ComputeAcquireInput{AutoPick: true, AgentID: "agy-h4", Workload: "go-test-race"})
	qBlocked, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{AutoPick: true, AgentID: "agy-a", Workload: "go-test-race", WaitIfBusy: true})
	if err != nil || !qBlocked.Queued {
		t.Fatalf("expected blocked retry to enqueue, got err=%v res=%+v", err, qBlocked)
	}
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatal(err)
	}
	snap, _ = svc.ComputePoolSnapshot(ctx)
	if snap.WaitlistCount != 1 {
		t.Fatalf("expected exactly 1 waiter (no duplicate requeued from expired offer), got waitlist=%+v", snap.Waitlist)
	}
}
