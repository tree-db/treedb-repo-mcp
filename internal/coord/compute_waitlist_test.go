package coord

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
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

func TestComputeExclusiveWaiterBlocksNewSharedAcquire(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 10, 21, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, Tags: []string{"linux", "bench"},
	})
	if err != nil {
		t.Fatalf("register host111: %v", err)
	}
	_, err = svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host185", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.185",
		Cores: 32, MemTotalGB: 128, MaxSlots: 4, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatalf("register host185: %v", err)
	}

	// Existing shared lease uses 1/4 slots on host111.
	holder, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agent-holder", Workload: "go-build", Slots: 1,
	})
	if err != nil || !holder.Acquired {
		t.Fatalf("holder acquire: err=%v res=%+v", err, holder)
	}

	// agent-excl queues exclusive=true on host111.
	exclTrue := true
	qExcl, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agent-excl", Workload: "bench", Exclusive: &exclTrue, WaitIfBusy: true,
	})
	if err != nil || qExcl.Acquired || !qExcl.Queued || qExcl.QueuePosition != 1 {
		t.Fatalf("expected agent-excl queued at pos 1, got err=%v res=%+v", err, qExcl)
	}

	// agent-shared tries to acquire 2 shared slots on host111 -> blocked with draining reason.
	blocked, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agent-shared", Workload: "go-test-race", Slots: 2,
	})
	if err != nil {
		t.Fatalf("blocked shared acquire unexpected err: %v", err)
	}
	if blocked.Acquired {
		t.Fatalf("expected shared acquire on host111 to be blocked while exclusive waiter is queued, got %+v", blocked)
	}
	if !strings.Contains(blocked.Reason, "draining for queued exclusive waiter agent-excl") {
		t.Fatalf("expected draining skip reason, got %q", blocked.Reason)
	}

	// agent-shared with auto_pick=true falls back to unblocked host185.
	autoRes, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agent-shared", Workload: "go-test-race", Slots: 2,
	})
	if err != nil || !autoRes.Acquired || autoRes.Host == nil || autoRes.Host.HostID != "host185" {
		t.Fatalf("expected auto_pick shared acquire to fall back to host185, got err=%v res=%+v", err, autoRes)
	}

	// Force=true still overrides the exclusive-waiter drain gate.
	forced, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agent-force", Workload: "go-build", Slots: 1, Force: true,
	})
	if err != nil || !forced.Acquired || forced.Host == nil || forced.Host.HostID != "host111" {
		t.Fatalf("expected Force:true acquire on host111 to succeed, got err=%v res=%+v", err, forced)
	}
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: forced.Lease.LeaseID, AgentID: "agent-force",
	}); err != nil {
		t.Fatalf("release forced lease: %v", err)
	}

	// Releasing the initial 1/4 shared lease frees host111 and immediately offers pending_ack to agent-excl.
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: holder.Lease.LeaseID, AgentID: "agent-holder",
	}); err != nil {
		t.Fatalf("release holder lease: %v", err)
	}
	pending, err := svc.ListComputeLeases(ctx, "host111", "agent-excl", "pending_ack")
	if err != nil || len(pending) != 1 || !pending[0].Exclusive {
		t.Fatalf("expected 1 exclusive pending_ack offer for agent-excl on host111, got err=%v leases=%+v", err, pending)
	}
}

func TestComputeExclusiveWaiterBlocksLaterSharedWaiterInAdvance(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 10, 21, 15, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, Tags: []string{"linux", "bench"},
	})
	if err != nil {
		t.Fatalf("register host111: %v", err)
	}

	// Two 1-slot shared leases occupy 2/4 slots on host111.
	h1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "holder-1", Workload: "go-build", Slots: 1,
	})
	if err != nil || !h1.Acquired {
		t.Fatalf("holder-1 acquire: err=%v res=%+v", err, h1)
	}
	h2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "holder-2", Workload: "go-build", Slots: 1,
	})
	if err != nil || !h2.Acquired {
		t.Fatalf("holder-2 acquire: err=%v res=%+v", err, h2)
	}

	// agent-excl queues exclusive=true on host111 at pos 1.
	exclTrue := true
	qExcl, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agent-excl", Workload: "bench", Exclusive: &exclTrue, WaitIfBusy: true,
	})
	if err != nil || !qExcl.Queued || qExcl.QueuePosition != 1 {
		t.Fatalf("expected agent-excl queued at pos 1, got err=%v res=%+v", err, qExcl)
	}

	// agent-shared2 queues shared on host111 behind agent-excl at pos 2.
	qShared2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agent-shared2", Workload: "go-test-race", Slots: 2, WaitIfBusy: true,
	})
	if err != nil || !qShared2.Queued || qShared2.QueuePosition != 2 {
		t.Fatalf("expected agent-shared2 queued at pos 2, got err=%v res=%+v", err, qShared2)
	}

	// Release 1 of the 2 slots (1/4 used): advanceWaitlistLocked must NOT offer host111 to agent-shared2.
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: h1.Lease.LeaseID, AgentID: "holder-1",
	}); err != nil {
		t.Fatalf("release holder-1: %v", err)
	}
	pendingShared2, err := svc.ListComputeLeases(ctx, "host111", "agent-shared2", "pending_ack")
	if err != nil || len(pendingShared2) != 0 {
		t.Fatalf("expected 0 pending_ack offers for agent-shared2 while host111 drains for agent-excl, got err=%v leases=%+v", err, pendingShared2)
	}
	pendingExcl, err := svc.ListComputeLeases(ctx, "host111", "agent-excl", "pending_ack")
	if err != nil || len(pendingExcl) != 0 {
		t.Fatalf("expected 0 pending_ack offers for agent-excl while 1/4 slot still busy, got err=%v leases=%+v", err, pendingExcl)
	}
	snap, err := svc.ComputePoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.WaitlistCount != 2 || snap.Waitlist[0].AgentID != "agent-excl" || snap.Waitlist[1].AgentID != "agent-shared2" {
		t.Fatalf("expected both waiters still queued in FIFO order, got waitlist=%+v", snap.Waitlist)
	}

	// Release the second slot (0/4 used): agent-excl immediately gets the pending_ack offer.
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: h2.Lease.LeaseID, AgentID: "holder-2",
	}); err != nil {
		t.Fatalf("release holder-2: %v", err)
	}
	pendingExcl, err = svc.ListComputeLeases(ctx, "host111", "agent-excl", "pending_ack")
	if err != nil || len(pendingExcl) != 1 || !pendingExcl[0].Exclusive {
		t.Fatalf("expected exclusive pending_ack offer for agent-excl once host111 drained, got err=%v leases=%+v", err, pendingExcl)
	}
	pendingShared2, err = svc.ListComputeLeases(ctx, "host111", "agent-shared2", "pending_ack")
	if err != nil || len(pendingShared2) != 0 {
		t.Fatalf("expected 0 pending_ack offers for agent-shared2 while agent-excl holds pending_ack, got err=%v leases=%+v", err, pendingShared2)
	}
}

func TestComputeExclusiveWaiterAutoPickTagsCloudInfeasibleAndExpiry(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 10, 21, 30, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	exclOnlyFalse := false
	reserve4 := 4.0
	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host-bench", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, Tags: []string{"linux", "bench"},
	})
	if err != nil {
		t.Fatalf("register host-bench: %v", err)
	}
	_, err = svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host-plain", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.185",
		Cores: 16, MemTotalGB: 16, MemReserveGB: &reserve4, MaxSlots: 4, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatalf("register host-plain: %v", err)
	}
	_, err = svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host-cloud", Kind: "cloud", OS: "linux", SSHTarget: "ubuntu@54.1.2.3",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, ExclusiveOnly: &exclOnlyFalse, TTLSec: 3600, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatalf("register host-cloud: %v", err)
	}

	// 1. Auto-pick exclusive waiter with RequireTags=["bench"] blocks host-bench but NOT host-plain.
	hBench, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-bench", AgentID: "holder-bench", Workload: "go-build", Slots: 1,
	})
	if err != nil || !hBench.Acquired {
		t.Fatalf("holder-bench acquire: err=%v res=%+v", err, hBench)
	}
	exclTrue := true
	qBenchTags, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agent-excl-tags", Workload: "bench", Exclusive: &exclTrue,
		RequireTags: []string{"bench"}, WaitIfBusy: true,
	})
	if err != nil || !qBenchTags.Queued {
		t.Fatalf("expected agent-excl-tags queued, got err=%v res=%+v", err, qBenchTags)
	}
	blockedBench, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-bench", AgentID: "shared-on-bench", Workload: "go-build", Slots: 1,
	})
	if err != nil || blockedBench.Acquired || !strings.Contains(blockedBench.Reason, "draining for queued exclusive waiter agent-excl-tags") {
		t.Fatalf("expected host-bench blocked by agent-excl-tags, got err=%v res=%+v", err, blockedBench)
	}
	okPlain, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-plain", AgentID: "shared-on-plain", Workload: "go-build", Slots: 1,
	})
	if err != nil || !okPlain.Acquired || okPlain.Host.HostID != "host-plain" {
		t.Fatalf("expected host-plain NOT blocked by bench-tagged exclusive waiter, got err=%v res=%+v", err, okPlain)
	}

	// Cancel tagged waiter and test auto-pick exclusive waiter with AllowCloud=false:
	// both LAN hosts are busy (1/4 each), so waiter queues and does NOT block host-cloud.
	if _, err := svc.CancelComputeWait(ctx, ComputeCancelWaitInput{
		WaiterID: qBenchTags.Waiter.WaiterID, AgentID: "agent-excl-tags",
	}); err != nil {
		t.Fatalf("cancel agent-excl-tags: %v", err)
	}
	qNoCloud, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agent-excl-lan", Workload: "bench", Exclusive: &exclTrue,
		AllowCloud: false, WaitIfBusy: true,
	})
	if err != nil || !qNoCloud.Queued {
		t.Fatalf("expected agent-excl-lan queued, got err=%v res=%+v", err, qNoCloud)
	}
	okCloud, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-cloud", AgentID: "shared-on-cloud", Workload: "go-build", Slots: 1, AllowCloud: true,
	})
	if err != nil || !okCloud.Acquired || okCloud.Host.HostID != "host-cloud" {
		t.Fatalf("expected cloud host NOT blocked by AllowCloud=false exclusive waiter, got err=%v res=%+v", err, okCloud)
	}
	if _, err := svc.CancelComputeWait(ctx, ComputeCancelWaitInput{
		WaiterID: qNoCloud.Waiter.WaiterID, AgentID: "agent-excl-lan",
	}); err != nil {
		t.Fatalf("cancel agent-excl-lan: %v", err)
	}

	// 2. Explicit-host exclusive requests with unsatisfied EstMemGB or RequireTags are
	//    rejected immediately (not parked in the waitlist), and even if a persisted waiter
	//    becomes infeasible later (e.g. after a host resize), it must NOT block shared acquires.
	// host-plain has MemTotalGB=16, MemReserveGB=4 -> EstMemGB=20 (4+20=24 > 16) can never fit.
	qBadMem, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-plain", AgentID: "agent-excl-bigmem", Workload: "bench", Exclusive: &exclTrue,
		EstMemGB: 20, WaitIfBusy: true,
	})
	if err != nil || qBadMem.Acquired || qBadMem.Queued {
		t.Fatalf("expected agent-excl-bigmem rejected (not queued), got err=%v res=%+v", err, qBadMem)
	}
	if !strings.Contains(qBadMem.Reason, "unfillable") || !strings.Contains(qBadMem.Reason, "max est_mem_gb=12.0GB") {
		t.Fatalf("expected actionable max est_mem_gb reason, got %q", qBadMem.Reason)
	}
	qBadTags, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-plain", AgentID: "agent-excl-gpu", Workload: "bench", Exclusive: &exclTrue,
		RequireTags: []string{"gpu"}, WaitIfBusy: true,
	})
	if err != nil || qBadTags.Acquired || qBadTags.Queued {
		t.Fatalf("expected agent-excl-gpu rejected (not queued), got err=%v res=%+v", err, qBadTags)
	}
	if !strings.Contains(qBadTags.Reason, "unfillable") || !strings.Contains(qBadTags.Reason, "missing required tags") {
		t.Fatalf("expected actionable missing required tags reason, got %q", qBadTags.Reason)
	}
	// Also verify defense-in-depth drain check on a pre-existing persisted infeasible waiter.
	svc.mu.Lock()
	_, _, err = svc.enqueueComputeWaiterLocked(
		ComputeAcquireInput{HostID: "host-plain", AgentID: "agent-legacy-bigmem", Workload: "bench", Exclusive: &exclTrue, EstMemGB: 20, WaitIfBusy: true},
		resolveWorkloadDefaults("bench"), 1, true, 20, DefaultComputeLeaseTTLSec, now,
	)
	svc.mu.Unlock()
	if err != nil {
		t.Fatalf("seed legacy infeasible waiter: %v", err)
	}
	okPlainAfterInfeasible, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-plain", AgentID: "shared-plain-2", Workload: "go-build", Slots: 1,
	})
	if err != nil || !okPlainAfterInfeasible.Acquired {
		t.Fatalf("expected infeasible explicit-host exclusive waiters not to block host-plain, got err=%v res=%+v", err, okPlainAfterInfeasible)
	}
	// AdvanceComputeWaitlist must auto-evict the persisted infeasible waiter and notify the agent.
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatalf("advance waitlist for legacy infeasible waiter: %v", err)
	}
	legacyInbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-legacy-bigmem"})
	if err != nil || len(legacyInbox.Messages) == 0 || !strings.Contains(legacyInbox.Messages[0].Body, "max est_mem_gb=12.0GB") {
		t.Fatalf("expected eviction notice for agent-legacy-bigmem, got err=%v msgs=%+v", err, legacyInbox.Messages)
	}

	// 3. Expired exclusive waiter (now > waiter.ExpiresAt) no longer blocks shared acquires.
	qShort, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-bench", AgentID: "agent-excl-expiring", Workload: "bench", Exclusive: &exclTrue,
		WaitIfBusy: true, WaitTTLSec: MinComputeWaitTTLSec,
	})
	if err != nil || !qShort.Queued {
		t.Fatalf("expected agent-excl-expiring queued, got err=%v res=%+v", err, qShort)
	}
	blockedBeforeExpiry, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-bench", AgentID: "shared-after-expiry", Workload: "go-build", Slots: 1,
	})
	if err != nil || blockedBeforeExpiry.Acquired {
		t.Fatalf("expected host-bench blocked before waiter expiry, got err=%v res=%+v", err, blockedBeforeExpiry)
	}
	now = now.Add(time.Duration(MinComputeWaitTTLSec+1) * time.Second)
	okAfterExpiry, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-bench", AgentID: "shared-after-expiry", Workload: "go-build", Slots: 1,
	})
	if err != nil || !okAfterExpiry.Acquired || okAfterExpiry.Host.HostID != "host-bench" {
		t.Fatalf("expected expired exclusive waiter not to block host-bench, got err=%v res=%+v", err, okAfterExpiry)
	}
}

func TestComputeCancelExclusiveWaiterUnblocksQueuedSharedWaiter(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 10, 21, 45, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, Tags: []string{"linux", "bench"},
	})
	if err != nil {
		t.Fatalf("register host111: %v", err)
	}

	// Holder occupies 1/4 slots on host111.
	holder, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agent-holder", Workload: "go-build", Slots: 1,
	})
	if err != nil || !holder.Acquired {
		t.Fatalf("holder acquire: err=%v res=%+v", err, holder)
	}

	// agent-excl queues exclusive on host111 (pos 1).
	exclTrue := true
	qExcl, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agent-excl", Workload: "bench", Exclusive: &exclTrue, WaitIfBusy: true,
	})
	if err != nil || !qExcl.Queued || qExcl.QueuePosition != 1 {
		t.Fatalf("expected agent-excl queued at pos 1, got err=%v res=%+v", err, qExcl)
	}

	// agent-shared queues shared (2 slots) on host111 behind agent-excl (pos 2).
	qShared, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agent-shared", Workload: "go-test-race", Slots: 2, WaitIfBusy: true,
	})
	if err != nil || !qShared.Queued || qShared.QueuePosition != 2 {
		t.Fatalf("expected agent-shared queued at pos 2, got err=%v res=%+v", err, qShared)
	}

	// Cancel agent-excl -> CancelComputeWait immediately advances waitlist and offers pending_ack to agent-shared!
	canc, err := svc.CancelComputeWait(ctx, ComputeCancelWaitInput{
		WaiterID: qExcl.Waiter.WaiterID, AgentID: "agent-excl",
	})
	if err != nil || !canc.Cancelled || len(canc.CancelledIDs) != 1 {
		t.Fatalf("cancel agent-excl failed: err=%v res=%+v", err, canc)
	}

	pending, err := svc.ListComputeLeases(ctx, "host111", "agent-shared", "pending_ack")
	if err != nil || len(pending) != 1 || pending[0].Exclusive {
		t.Fatalf("expected 1 shared pending_ack offer for agent-shared immediately after cancelling agent-excl, got err=%v leases=%+v", err, pending)
	}
	inbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-shared"})
	if err != nil {
		t.Fatalf("inbox agent-shared: %v", err)
	}
	if len(inbox.Messages) == 0 || inbox.Messages[0].FromAgentID != computeSchedulerAgentID || !strings.Contains(inbox.Messages[0].Body, pending[0].LeaseID) {
		t.Fatalf("expected scheduler offer message in agent-shared inbox, got %+v", inbox.Messages)
	}
}

func TestComputeLeaseAffirm20mCheckInAndAutoStale(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	t0 := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
	now := t0
	svc.nowFn = func() time.Time { return now }

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, Tags: []string{"linux", "bench"},
	})
	if err != nil {
		t.Fatalf("register host111: %v", err)
	}

	// 1. Acquire exclusive lease on host111 at T=0, queue a waiter agy-waiter behind it.
	exclTrue := true
	held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-holder", Workload: "bench", Exclusive: &exclTrue,
		Repo: "snissn/treedb-repo-mcp", TaskRef: "#425", TTLSec: 3600,
	})
	if err != nil || !held.Acquired || held.Lease == nil {
		t.Fatalf("holder acquire: err=%v res=%+v", err, held)
	}
	if held.Lease.LastAffirmedAt != t0.Unix() || held.Lease.NextAffirmAt != t0.Unix()+DefaultComputeAffirmIntervalSec {
		t.Fatalf("unexpected initial affirm fields: %+v", held.Lease)
	}
	leaseID := held.Lease.LeaseID

	qW, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-waiter", Workload: "bench", Exclusive: &exclTrue,
		WaitIfBusy: true,
	})
	if err != nil || !qW.Queued || qW.Waiter == nil {
		t.Fatalf("waiter enqueue: err=%v res=%+v", err, qW)
	}

	// 2. Advance clock to T=19m59s -> 0 check-in messages, lease still active with no AffirmDeadline.
	now = t0.Add(19*time.Minute + 59*time.Second)
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatalf("advance at 19m59s: %v", err)
	}
	inbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "agy-holder"})
	if err != nil {
		t.Fatalf("inbox at 19m59s: %v", err)
	}
	if len(inbox.Messages) != 0 {
		t.Fatalf("expected 0 check-in messages at 19m59s, got %+v", inbox.Messages)
	}
	active, err := svc.ListComputeLeases(ctx, "host111", "agy-holder", "active")
	if err != nil || len(active) != 1 || active[0].AffirmDeadline != 0 {
		t.Fatalf("expected 1 active lease without affirm deadline at 19m59s, got err=%v leases=%+v", err, active)
	}

	// 3. Advance clock to T=20m -> 1 high-priority check-in message, AffirmDeadline = T+25m.
	now = t0.Add(20 * time.Minute)
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatalf("advance at 20m: %v", err)
	}
	inbox, err = svc.Inbox(ctx, InboxOptions{AgentID: "agy-holder"})
	if err != nil {
		t.Fatalf("inbox at 20m: %v", err)
	}
	if len(inbox.Messages) != 1 {
		t.Fatalf("expected 1 check-in message at 20m, got %d (%+v)", len(inbox.Messages), inbox.Messages)
	}
	msg1 := inbox.Messages[0]
	if msg1.FromAgentID != computeSchedulerAgentID || msg1.Priority != "high" {
		t.Fatalf("unexpected check-in message metadata: %+v", msg1)
	}
	if !strings.Contains(msg1.Body, "20m") || !strings.Contains(msg1.Body, "1 agent(s) waiting") || !strings.Contains(msg1.Body, `action="affirm"`) {
		t.Fatalf("check-in message missing held minutes, waiter count, or affirm hint: %s", msg1.Body)
	}
	active, err = svc.ListComputeLeases(ctx, "host111", "agy-holder", "active")
	wantDeadline1 := t0.Add(25 * time.Minute).Unix()
	if err != nil || len(active) != 1 || active[0].AffirmDeadline != wantDeadline1 {
		t.Fatalf("expected AffirmDeadline=%d at 20m, got err=%v leases=%+v", wantDeadline1, err, active)
	}

	// Second sweep at T=21m must NOT send duplicate reminder.
	now = t0.Add(21 * time.Minute)
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatalf("advance at 21m: %v", err)
	}
	inbox, err = svc.Inbox(ctx, InboxOptions{AgentID: "agy-holder"})
	if err != nil {
		t.Fatalf("inbox at 21m: %v", err)
	}
	if len(inbox.Messages) != 1 {
		t.Fatalf("expected still 1 check-in message at 21m (no duplicate), got %d", len(inbox.Messages))
	}

	// 4. Plain HeartbeatComputeLease at T=22m renews TTL, returns WARNING in Reason, and does NOT clear AffirmDeadline.
	now = t0.Add(22 * time.Minute)
	hb, err := svc.HeartbeatComputeLease(ctx, ComputeHeartbeatInput{
		LeaseID: leaseID, AgentID: "agy-holder", TTLSec: 3600,
	})
	if err != nil || !hb.Renewed || hb.Lease == nil {
		t.Fatalf("heartbeat at 22m: err=%v res=%+v", err, hb)
	}
	if !strings.Contains(hb.Reason, "WARNING") {
		t.Fatalf("expected WARNING in heartbeat reason during affirm grace window, got %q", hb.Reason)
	}
	if hb.Lease.AffirmDeadline != wantDeadline1 {
		t.Fatalf("plain heartbeat must not clear AffirmDeadline: got %d want %d", hb.Lease.AffirmDeadline, wantDeadline1)
	}

	// 5. AffirmComputeLease with empty Reason fails; with valid Reason succeeds.
	if _, err := svc.AffirmComputeLease(ctx, ComputeAffirmInput{
		LeaseID: leaseID, AgentID: "agy-holder", Reason: "   ",
	}); err == nil || !strings.Contains(err.Error(), "reason is required") {
		t.Fatalf("expected empty-reason affirm to fail, got err=%v", err)
	}
	aff, err := svc.AffirmComputeLease(ctx, ComputeAffirmInput{
		LeaseID: leaseID, AgentID: "agy-holder", Reason: "bench iteration 3/5 running at 1400% CPU, ETA 12m", TTLSec: 3600,
	})
	if err != nil || !aff.Affirmed || !aff.Renewed || aff.Lease == nil {
		t.Fatalf("affirm at 22m failed: err=%v res=%+v", err, aff)
	}
	wantNextAffirm := t0.Add(42 * time.Minute).Unix()
	if aff.Lease.AffirmCount != 1 || aff.Lease.NextAffirmAt != wantNextAffirm || aff.Lease.AffirmDeadline != 0 {
		t.Fatalf("unexpected affirmed lease state: %+v (want next_affirm=%d)", aff.Lease, wantNextAffirm)
	}
	if aff.Lease.LastAffirmReason != "bench iteration 3/5 running at 1400% CPU, ETA 12m" {
		t.Fatalf("unexpected last_affirm_reason: %q", aff.Lease.LastAffirmReason)
	}

	// 6. Advance clock to second check-in (T=42m -> reminder sent, AffirmDeadline=T+47m),
	//    then advance to T=47m01s without affirming -> marks lease stale, sends stale notification,
	//    AND immediately offers host111 (pending_ack) to agy-waiter in the same sweep!
	now = t0.Add(42 * time.Minute)
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatalf("advance at 42m: %v", err)
	}
	active, err = svc.ListComputeLeases(ctx, "host111", "agy-holder", "active")
	wantDeadline2 := t0.Add(47 * time.Minute).Unix()
	if err != nil || len(active) != 1 || active[0].AffirmDeadline != wantDeadline2 {
		t.Fatalf("expected AffirmDeadline=%d at 42m, got err=%v leases=%+v", wantDeadline2, err, active)
	}
	inbox, err = svc.Inbox(ctx, InboxOptions{AgentID: "agy-holder"})
	if err != nil || len(inbox.Messages) != 2 {
		t.Fatalf("expected 2 check-in messages at 42m, got err=%v count=%d", err, len(inbox.Messages))
	}

	now = t0.Add(47*time.Minute + 1*time.Second)
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatalf("advance at 47m01s: %v", err)
	}

	stale, err := svc.ListComputeLeases(ctx, "host111", "agy-holder", "stale")
	if err != nil || len(stale) != 1 || stale[0].LeaseID != leaseID {
		t.Fatalf("expected holder lease marked stale at 47m01s, got err=%v leases=%+v", err, stale)
	}
	inbox, err = svc.Inbox(ctx, InboxOptions{AgentID: "agy-holder"})
	if err != nil || len(inbox.Messages) != 3 {
		t.Fatalf("expected 3 messages (2 reminders + 1 stale notice) for agy-holder, got err=%v count=%d", err, len(inbox.Messages))
	}
	if !strings.Contains(inbox.Messages[0].Subject, "stale") && !strings.Contains(inbox.Messages[len(inbox.Messages)-1].Subject, "stale") {
		t.Fatalf("expected stale notification subject in holder inbox, got %+v", inbox.Messages)
	}

	// agy-waiter must immediately receive a pending_ack offer on host111 in the same sweep!
	pendingW, err := svc.ListComputeLeases(ctx, "host111", "agy-waiter", "pending_ack")
	if err != nil || len(pendingW) != 1 {
		t.Fatalf("expected immediate pending_ack offer for agy-waiter after auto-stale, got err=%v leases=%+v", err, pendingW)
	}

	// Both HeartbeatComputeLease and AffirmComputeLease must reject the stale lease.
	if _, err := svc.HeartbeatComputeLease(ctx, ComputeHeartbeatInput{
		LeaseID: leaseID, AgentID: "agy-holder",
	}); err == nil || !strings.Contains(err.Error(), "AFFIRM_REQUIRED") {
		t.Fatalf("expected AFFIRM_REQUIRED from heartbeat on stale lease, got err=%v", err)
	}
	if _, err := svc.AffirmComputeLease(ctx, ComputeAffirmInput{
		LeaseID: leaseID, AgentID: "agy-holder", Reason: "too late",
	}); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected stale rejection from affirm on stale lease, got err=%v", err)
	}
}

func TestComputeWaitlistMultiHostSelectorDrainAndOffer(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 15, 19, 15, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	for _, h := range []RegisterComputeHostInput{
		{HostID: "host111", Kind: "lan", OS: "linux", Cores: 16, MemTotalGB: 29, MaxSlots: 4, Tags: []string{"bench", "fast-nvme", "gpu", "linux"}},
		{HostID: "host171", Kind: "lan", OS: "linux", Cores: 10, MemTotalGB: 30, MaxSlots: 3, Tags: []string{"bench", "fast-nvme", "gpu", "linux"}},
		{HostID: "host185", Kind: "lan", OS: "linux", Cores: 12, MemTotalGB: 31, MaxSlots: 2, Tags: []string{"bench", "fast-nvme", "gpu", "linux"}},
	} {
		if _, err := svc.RegisterComputeHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}

	// Occupy host111 exclusively and host171 with a shared lease; host185 stays free.
	exclTrue := true
	l111, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "holder-111", Workload: "bench", Exclusive: &exclTrue,
	})
	if err != nil || !l111.Acquired {
		t.Fatalf("holder-111 acquire failed: err=%v res=%+v", err, l111)
	}
	l171, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host171", AgentID: "holder-171", Workload: "go-build", Slots: 1,
	})
	if err != nil || !l171.Acquired {
		t.Fatalf("holder-171 acquire failed: err=%v res=%+v", err, l171)
	}

	// agy-flex wants an exclusive benchmark on ANY of [host111, host171] (NOT host185).
	q, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostIDs:    []string{"host111", "host171"},
		AgentID:    "agy-flex",
		Workload:   "bench",
		Exclusive:  &exclTrue,
		WaitIfBusy: true,
	})
	if err != nil || q.Acquired || !q.Queued || q.Waiter == nil {
		t.Fatalf("expected agy-flex queued for host_ids=[host111,host171], got err=%v res=%+v", err, q)
	}
	if len(q.Waiter.HostIDs) != 2 || q.Waiter.HostIDs[0] != "host111" || q.Waiter.HostIDs[1] != "host171" {
		t.Fatalf("unexpected persisted waiter host_ids: %+v", q.Waiter.HostIDs)
	}

	// New shared job on host171 is blocked (draining for agy-flex), while host185 is NOT blocked!
	blocked171, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host171", AgentID: "agy-shared", Workload: "go-build", Slots: 1,
	})
	if err != nil || blocked171.Acquired || !strings.Contains(blocked171.Reason, "draining for queued exclusive waiter agy-flex") {
		t.Fatalf("expected host171 draining for agy-flex, got err=%v res=%+v", err, blocked171)
	}
	ok185, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host185", AgentID: "agy-shared", Workload: "go-build", Slots: 1,
	})
	if err != nil || !ok185.Acquired || ok185.Host == nil || ok185.Host.HostID != "host185" {
		t.Fatalf("expected host185 unaffected by [host111,host171] exclusive waiter, got err=%v res=%+v", err, ok185)
	}

	// Releasing holder-171 immediately offers host171 to agy-flex (even though host111 is still busy!).
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: l171.Lease.LeaseID, AgentID: "holder-171",
	}); err != nil {
		t.Fatalf("release holder-171: %v", err)
	}
	pending, err := svc.ListComputeLeases(ctx, "host171", "agy-flex", "pending_ack")
	if err != nil || len(pending) != 1 || !pending[0].Exclusive {
		t.Fatalf("expected pending_ack exclusive offer on host171 for agy-flex, got err=%v leases=%+v", err, pending)
	}
}

func TestComputeWaitlistSelectorPreservationAndPendingOfferTagCheck(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 15, 19, 30, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	for _, h := range []RegisterComputeHostInput{
		{HostID: "host111", Kind: "lan", OS: "linux", Cores: 16, MemTotalGB: 29, MaxSlots: 1, Tags: []string{"linux", "gpu"}},
		{HostID: "host171", Kind: "lan", OS: "linux", Cores: 10, MemTotalGB: 30, MaxSlots: 1, Tags: []string{"linux"}},
		{HostID: "laptop", Kind: "local", OS: "darwin", Cores: 8, MemTotalGB: 16, MaxSlots: 1, Tags: []string{"macos"}},
	} {
		if _, err := svc.RegisterComputeHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Occupy host111 so agy-a queues specifically for host111.
	h111Lease, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "holder-111", Workload: "go-build", Slots: 1,
	})
	if err != nil || !h111Lease.Acquired {
		t.Fatalf("holder-111 acquire: err=%v res=%+v", err, h111Lease)
	}
	q111, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-a", Workload: "go-build", WaitIfBusy: true,
	})
	if err != nil || !q111.Queued {
		t.Fatalf("expected agy-a queued on host111, got err=%v res=%+v", err, q111)
	}

	// agy-a also queues for require_any_tags=["gpu"] (matches host111 only).
	qGPU, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, RequireAnyTags: []string{"gpu"}, AgentID: "agy-a", Workload: "go-build", WaitIfBusy: true,
	})
	if err != nil || !qGPU.Queued {
		t.Fatalf("expected agy-a queued for gpu tag, got err=%v res=%+v", err, qGPU)
	}

	// agy-a directly acquires host171 via host_ids=["host111","host171"].
	// Neither the host111 waiter nor the gpu waiter is satisfied by host171, so BOTH must stay queued!
	got171, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostIDs: []string{"host111", "host171"}, AgentID: "agy-a", Workload: "go-build",
	})
	if err != nil || !got171.Acquired || got171.Host == nil || got171.Host.HostID != "host171" {
		t.Fatalf("expected agy-a to acquire host171, got err=%v res=%+v", err, got171)
	}
	snap, err := svc.ComputePoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.WaitlistCount != 2 {
		t.Fatalf("expected both host111 and gpu waiters preserved after non-matching host171 grant, got waitlist_count=%d (%+v)", snap.WaitlistCount, snap.Waitlist)
	}

	// 2. Release holder-111 -> agy-a receives a pending_ack offer on host111 (linux,gpu).
	//    When agy-a submits a new wait_if_busy request with require_any_tags=["macos"],
	//    it MUST NOT reuse the linux host111 pending offer; it must acquire laptop instead!
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: h111Lease.Lease.LeaseID, AgentID: "holder-111",
	}); err != nil {
		t.Fatalf("release holder-111: %v", err)
	}
	gotMac, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, RequireAnyTags: []string{"macos"}, AgentID: "agy-a", Workload: "go-build", WaitIfBusy: true,
	})
	if err != nil || !gotMac.Acquired || gotMac.Host == nil || gotMac.Host.HostID != "laptop" {
		t.Fatalf("expected macos request to acquire laptop rather than reusing linux pending offer, got err=%v res=%+v", err, gotMac)
	}

	// 3. Pending cloud offer created via explicit host_ids=["ec2-1"] must NOT be reused by a
	//    subsequent unrestricted auto_pick request with allow_cloud=false.
	exclFalse := false
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "ec2-1", Kind: "cloud", OS: "linux", Cores: 16, MemTotalGB: 32, MaxSlots: 1,
		ExclusiveOnly: &exclFalse, Tags: []string{"ec2", "linux"},
	}); err != nil {
		t.Fatal(err)
	}
	ec2Holder, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "ec2-1", AgentID: "holder-ec2", Workload: "go-build", Slots: 1,
	})
	if err != nil || !ec2Holder.Acquired {
		t.Fatalf("holder-ec2 acquire: err=%v res=%+v", err, ec2Holder)
	}
	if qEC2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostIDs: []string{"ec2-1"}, AgentID: "agy-cloud", Workload: "go-build", WaitIfBusy: true,
	}); err != nil || !qEC2.Queued {
		t.Fatalf("expected agy-cloud queued on ec2-1, got err=%v res=%+v", err, qEC2)
	}
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: ec2Holder.Lease.LeaseID, AgentID: "holder-ec2",
	}); err != nil {
		t.Fatalf("release holder-ec2: %v", err)
	}
	// Release host171 so auto_pick with allow_cloud=false should acquire host171 instead of reusing ec2-1 offer.
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: got171.Lease.LeaseID, AgentID: "agy-a",
	}); err != nil {
		t.Fatalf("release host171: %v", err)
	}
	noCloudRes, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AllowCloud: false, AgentID: "agy-cloud", Workload: "go-build", WaitIfBusy: true,
	})
	if err != nil || !noCloudRes.Acquired || noCloudRes.Host == nil || noCloudRes.Host.HostID != "host171" {
		t.Fatalf("expected allow_cloud=false auto_pick to acquire host171 rather than reusing ec2-1 pending offer, got err=%v res=%+v", err, noCloudRes)
	}

	// 4. Resource-preservation on direct grant: a 2-slot waiter on host171 must NOT be deleted
	//    by a 1-slot direct grant on host171.
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host171", Kind: "lan", OS: "linux", Cores: 10, MemTotalGB: 30, MaxSlots: 2, Tags: []string{"linux"},
	}); err != nil {
		t.Fatal(err)
	}
	// host171 currently has 1/2 slots used by agy-cloud; agy-res queues for 2 slots on host171.
	if q2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostIDs: []string{"host111", "host171"}, AgentID: "agy-res", Workload: "go-build", Slots: 2, WaitIfBusy: true,
	}); err != nil || !q2.Queued {
		t.Fatalf("expected 2-slot agy-res queued, got err=%v res=%+v", err, q2)
	}
	// agy-res directly acquires 1 slot on host171 -> must NOT delete its 2-slot queued waiter.
	got1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host171", AgentID: "agy-res", Workload: "go-build", Slots: 1,
	})
	if err != nil || !got1.Acquired {
		t.Fatalf("expected 1-slot direct acquire on host171, got err=%v res=%+v", err, got1)
	}
	snap2, err := svc.ComputePoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found2Slot := false
	for _, w := range snap2.Waitlist {
		if w.AgentID == "agy-res" && w.Slots == 2 {
			found2Slot = true
		}
	}
	if !found2Slot {
		t.Fatalf("expected 2-slot waiter for agy-res to survive 1-slot direct grant, waitlist=%+v", snap2.Waitlist)
	}
}

func TestComputeWaitlistRejectsUnfillableRequestsAndAutoEvictsOnHostResize(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	reserve6 := 6.0
	allowExclFalse := false
	exclOnlyTrue := true
	for _, h := range []RegisterComputeHostInput{
		{HostID: "host111", Kind: "lan", OS: "linux", Cores: 16, MemTotalGB: 29, MemReserveGB: &reserve6, MaxSlots: 4, Tags: []string{"bench", "linux"}},
		{HostID: "host185", Kind: "lan", OS: "linux", Cores: 12, MemTotalGB: 31, MemReserveGB: &reserve6, MaxSlots: 2, Tags: []string{"linux"}},
		{HostID: "host-excl-only", Kind: "lan", OS: "linux", Cores: 8, MemTotalGB: 32, MemReserveGB: &reserve6, MaxSlots: 2, ExclusiveOnly: &exclOnlyTrue, Tags: []string{"bench"}},
		{HostID: "laptop", Kind: "local", OS: "darwin", Cores: 8, MemTotalGB: 16, MemReserveGB: &reserve6, MaxSlots: 1, AllowExclusive: &allowExclFalse, Tags: []string{"macos"}},
	} {
		if _, err := svc.RegisterComputeHost(ctx, h); err != nil {
			t.Fatalf("register %s: %v", h.HostID, err)
		}
	}

	// Occupy host111 exclusively (exact reproduction of busy host111 + est_mem_gb=24 > 29-6=23).
	exclTrue := true
	exclFalse := false
	held111, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "holder-111", Workload: "bench", Exclusive: &exclTrue, EstMemGB: 8,
	})
	if err != nil || !held111.Acquired {
		t.Fatalf("holder-111 acquire: err=%v res=%+v", err, held111)
	}
	held185, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host185", AgentID: "holder-185", Workload: "go-test-race", Slots: 2, EstMemGB: 6,
	})
	if err != nil || !held185.Acquired {
		t.Fatalf("holder-185 acquire: err=%v res=%+v", err, held185)
	}

	// 1. est_mem_gb=24 on host111 (24+6=30 > 29) MUST NOT queue even while host111 is busy!
	tooBig, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-24g", Workload: "bench", Exclusive: &exclTrue, EstMemGB: 24, WaitIfBusy: true,
	})
	if err != nil || tooBig.Acquired || tooBig.Queued {
		t.Fatalf("expected est_mem_gb=24 on host111 rejected without queuing, got err=%v res=%+v", err, tooBig)
	}
	if !strings.Contains(tooBig.Reason, "max est_mem_gb=23.0GB") {
		t.Fatalf("expected max est_mem_gb=23.0GB hint, got %q", tooBig.Reason)
	}

	// 2. Exact boundary est_mem_gb=23 on host111 (23+6=29 <= 29) queues cleanly.
	okBoundary, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-23g", Workload: "bench", Exclusive: &exclTrue, EstMemGB: 23, WaitIfBusy: true,
	})
	if err != nil || !okBoundary.Queued || okBoundary.Waiter == nil {
		t.Fatalf("expected est_mem_gb=23 on host111 to queue, got err=%v res=%+v", err, okBoundary)
	}

	// 3. Slots exceeding max_slots on explicit host -> rejected.
	tooManySlots, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host185", AgentID: "agy-slots", Workload: "go-build", Slots: 3, Exclusive: &exclFalse, WaitIfBusy: true,
	})
	if err != nil || tooManySlots.Queued || !strings.Contains(tooManySlots.Reason, "exceeds host max_slots=2") {
		t.Fatalf("expected slots=3 > max_slots=2 rejected, got err=%v res=%+v", err, tooManySlots)
	}

	// 4. Exclusive on allow_exclusive=false host -> rejected.
	noExcl, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "laptop", AgentID: "agy-lap-excl", Workload: "bench", Exclusive: &exclTrue, EstMemGB: 4, WaitIfBusy: true,
	})
	if err != nil || noExcl.Queued || !strings.Contains(noExcl.Reason, "disallows exclusive") {
		t.Fatalf("expected exclusive on laptop rejected, got err=%v res=%+v", err, noExcl)
	}

	// 5. Shared on exclusive_only=true host -> rejected.
	exclOnlyReject, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-excl-only", AgentID: "agy-shared-eo", Workload: "go-build", Slots: 1, Exclusive: &exclFalse, WaitIfBusy: true,
	})
	if err != nil || exclOnlyReject.Queued || !strings.Contains(exclOnlyReject.Reason, "exclusive_only") {
		t.Fatalf("expected shared on exclusive_only host rejected, got err=%v res=%+v", err, exclOnlyReject)
	}

	// 6. Unknown explicit host -> rejected.
	unknownHost, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host999", AgentID: "agy-unknown", Workload: "go-build", WaitIfBusy: true,
	})
	if err != nil || unknownHost.Queued || !strings.Contains(unknownHost.Reason, "not registered") {
		t.Fatalf("expected unknown host rejected, got err=%v res=%+v", err, unknownHost)
	}

	// 7. auto_pick with est_mem_gb=99 exceeding all hosts -> rejected.
	tooBigPool, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-99g", Workload: "bench", Exclusive: &exclTrue, EstMemGB: 99, WaitIfBusy: true,
	})
	if err != nil || tooBigPool.Queued || !strings.Contains(tooBigPool.Reason, "no registered compute host can satisfy request") {
		t.Fatalf("expected est_mem_gb=99 auto_pick rejected, got err=%v res=%+v", err, tooBigPool)
	}

	// 8. auto_pick with est_mem_gb=24, require_tags=["linux"]: host111 cannot fit (23G max),
	//    but host185 (31-6=25G max, currently busy) CAN fit -> queues cleanly!
	fits185, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, RequireTags: []string{"linux"}, AgentID: "agy-24g-auto", Workload: "bench", Exclusive: &exclTrue, EstMemGB: 24, WaitIfBusy: true,
	})
	if err != nil || !fits185.Queued {
		t.Fatalf("expected est_mem_gb=24 auto_pick to queue because host185 fits, got err=%v res=%+v", err, fits185)
	}

	// 9. Raising host111 mem_reserve_gb from 6 -> 8 makes agy-23g (23+8=31 > 29) unfillable;
	//    RegisterComputeHost advances waitlist, auto-evicts agy-23g, and sends a high-priority notice!
	reserve8 := 8.0
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", MemReserveGB: &reserve8,
	}); err != nil {
		t.Fatalf("update host111 reserve: %v", err)
	}
	snap, err := svc.ComputePoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range snap.Waitlist {
		if w.AgentID == "agy-23g" {
			t.Fatalf("expected agy-23g auto-evicted after host111 reserve raised to 8GB, waitlist=%+v", snap.Waitlist)
		}
	}
	inbox23, err := svc.Inbox(ctx, InboxOptions{AgentID: "agy-23g"})
	if err != nil || len(inbox23.Messages) == 0 || !strings.Contains(inbox23.Messages[0].Subject, "unfillable") || !strings.Contains(inbox23.Messages[0].Body, "max est_mem_gb=21.0GB") {
		t.Fatalf("expected unfillable eviction notice for agy-23g, got err=%v msgs=%+v", err, inbox23.Messages)
	}

	// 10. Transient offline/draining host MUST still allow wait_if_busy queuing.
	if _, err := svc.SetComputeHostStatus(ctx, "host185", "offline"); err != nil {
		t.Fatalf("set host185 offline: %v", err)
	}
	qOffline, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host185", AgentID: "agy-wait-offline", Workload: "go-build", EstMemGB: 4, WaitIfBusy: true,
	})
	if err != nil || !qOffline.Queued {
		t.Fatalf("expected transient offline host to still allow queuing, got err=%v res=%+v", err, qOffline)
	}

	// 11. Malformed host record (missing host_id) causes loadComputeHostsStrictLocked to fail;
	//     advanceWaitlistLocked must skip destructive eviction so valid waiters are preserved!
	svc.mu.Lock()
	putErr := svc.putDoc(svc.computeHostCol, []byte("zzz-corrupt"), []byte(`{"kind":"lan"}`))
	svc.mu.Unlock()
	if putErr != nil {
		t.Fatalf("insert corrupt host record: %v", putErr)
	}
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatalf("advance waitlist with corrupt host record: %v", err)
	}
	snapAfterCorrupt, err := svc.ComputePoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundOffline := false
	for _, w := range snapAfterCorrupt.Waitlist {
		if w.AgentID == "agy-wait-offline" {
			foundOffline = true
		}
	}
	if !foundOffline {
		t.Fatalf("expected valid waiter agy-wait-offline preserved when host registry scan fails, waitlist=%+v", snapAfterCorrupt.Waitlist)
	}
	offlineInbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "agy-wait-offline"})
	if err != nil || len(offlineInbox.Messages) != 0 {
		t.Fatalf("expected no false eviction notice when host registry scan fails, got err=%v msgs=%+v", err, offlineInbox.Messages)
	}
	// Acquisition with WaitIfBusy must also propagate the registry scan error rather than
	// falsely rejecting as unfillable against an incomplete host list.
	if res, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host185", AgentID: "agy-wait-scan-err", Workload: "go-build", EstMemGB: 4, WaitIfBusy: true,
	}); err == nil || !strings.Contains(err.Error(), "missing host_id") {
		t.Fatalf("expected strict host scan error during WaitIfBusy acquire, got err=%v res=%+v", err, res)
	}
}

func TestComputeWaitlistFastLanePassesMultiSlotRaceWithBoundedBackfill(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 20, 7, 10, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", Cores: 16, MemTotalGB: 64, MaxSlots: 2, Tags: []string{"linux"},
	}); err != nil {
		t.Fatal(err)
	}

	// Fill both slots with two 1-slot leases.
	h1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{HostID: "host111", AgentID: "h1", Workload: "go-build"})
	if err != nil || !h1.Acquired {
		t.Fatalf("h1 acquire failed: err=%v res=%+v", err, h1)
	}
	h2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{HostID: "host111", AgentID: "h2", Workload: "go-build"})
	if err != nil || !h2.Acquired {
		t.Fatalf("h2 acquire failed: err=%v res=%+v", err, h2)
	}

	// Queue 2-slot go-test-race at pos 1, then 1-slot go-test-unit behind it at pos 2.
	qRace, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "race-head", Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qRace.Queued || qRace.QueuePosition != 1 {
		t.Fatalf("expected race-head queued at pos 1, got err=%v res=%+v", err, qRace)
	}
	qUnit, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "unit-tail", Workload: "go-test-unit", WaitIfBusy: true,
	})
	if err != nil || !qUnit.Queued || qUnit.QueuePosition != 2 {
		t.Fatalf("expected unit-tail queued at pos 2, got err=%v res=%+v", err, qUnit)
	}

	// Release h1 -> 1 free slot gap opens (1/2 used).
	// race-head (2 slots) cannot fit, so unit-tail (1 slot fast-lane) IS offered the gap!
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: h1.Lease.LeaseID, AgentID: "h1"}); err != nil {
		t.Fatal(err)
	}
	pendingUnit, err := svc.ListComputeLeases(ctx, "host111", "unit-tail", "pending_ack")
	if err != nil || len(pendingUnit) != 1 || pendingUnit[0].TTLSec != DefaultComputeUnitLeaseTTLSec {
		t.Fatalf("expected unit-tail offered pending_ack with 300s default TTL, got err=%v leases=%+v", err, pendingUnit)
	}
	pendingRace, err := svc.ListComputeLeases(ctx, "host111", "race-head", "pending_ack")
	if err != nil || len(pendingRace) != 0 {
		t.Fatalf("expected race-head still waiting while only 1 slot free, got err=%v leases=%+v", err, pendingRace)
	}

	// Accept unit-tail, then queue unit-late; once race-head has waited >= 300s,
	// releasing unit-tail must NOT backfill unit-late past race-head.
	if _, err := svc.AcceptComputeLease(ctx, ComputeAcceptInput{LeaseID: pendingUnit[0].LeaseID, AgentID: "unit-tail"}); err != nil {
		t.Fatal(err)
	}
	qLate, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "unit-late", Workload: "go-test-unit", WaitIfBusy: true,
	})
	if err != nil || !qLate.Queued {
		t.Fatalf("expected unit-late queued, got err=%v res=%+v", err, qLate)
	}
	now = now.Add(DefaultComputeUnitLeaseTTLSec * time.Second)
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: pendingUnit[0].LeaseID, AgentID: "unit-tail"}); err != nil {
		t.Fatal(err)
	}
	pendingLate, err := svc.ListComputeLeases(ctx, "host111", "unit-late", "pending_ack")
	if err != nil || len(pendingLate) != 0 {
		t.Fatalf("expected unit-late held back after race-head waited >= 300s, got err=%v leases=%+v", err, pendingLate)
	}

	// Release h2 (0/2 used) -> race-head immediately gets offered host111!
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: h2.Lease.LeaseID, AgentID: "h2"}); err != nil {
		t.Fatal(err)
	}
	pendingRace, err = svc.ListComputeLeases(ctx, "host111", "race-head", "pending_ack")
	if err != nil || len(pendingRace) != 1 || pendingRace[0].Slots != 2 {
		t.Fatalf("expected race-head offered host111 once drained, got err=%v leases=%+v", err, pendingRace)
	}
}

func TestComputeFastLaneDoesNotSnipeAgedMultiSlotWaiterOnExpiredLease(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 20, 7, 15, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", Cores: 16, MemTotalGB: 64, MaxSlots: 2, Tags: []string{"linux"},
	}); err != nil {
		t.Fatal(err)
	}

	// Single 1-slot lease with 60s TTL occupies 1/2 slots on host111.
	h1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "holder-exp", Workload: "go-build", TTLSec: 60,
	})
	if err != nil || !h1.Acquired {
		t.Fatalf("holder acquire failed: err=%v res=%+v", err, h1)
	}

	// 2-slot go-test-race cannot fit (1/2 used), queues at t=0.
	qRace, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "race-aged", Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qRace.Queued || qRace.QueuePosition != 1 {
		t.Fatalf("expected race-aged queued at pos 1, got err=%v res=%+v", err, qRace)
	}

	// Advance clock 300s WITHOUT running AdvanceComputeWaitlist:
	// h1 is now expired (hydrated usedSlots=0) while race-aged has waited >= 300s.
	now = now.Add(DefaultComputeUnitLeaseTTLSec * time.Second)

	// Direct go-test-unit acquire MUST NOT snipe a slot from race-aged between sweeps.
	snipe, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "unit-sniper", Workload: "go-test-unit",
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if snipe.Acquired || !strings.Contains(snipe.Reason, "draining for queued multi-slot waiter race-aged") {
		t.Fatalf("expected direct go-test-unit blocked by aged multi-slot waiter when lease expired between sweeps, got res=%+v", snipe)
	}

	// Next waitlist sweep immediately offers host111 to race-aged.
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatal(err)
	}
	pendingRace, err := svc.ListComputeLeases(ctx, "host111", "race-aged", "pending_ack")
	if err != nil || len(pendingRace) != 1 || pendingRace[0].Slots != 2 {
		t.Fatalf("expected race-aged offered host111 on sweep, got err=%v leases=%+v", err, pendingRace)
	}
}

func TestComputeWaitlistOfferRoutingExactAgentAndSessionID(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 20, 7, 20, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", Cores: 16, MemTotalGB: 64, MaxSlots: 2, Tags: []string{"linux"},
	}); err != nil {
		t.Fatal(err)
	}

	drainCh := func(ch <-chan MessageRecord) []MessageRecord {
		var out []MessageRecord
		for {
			select {
			case m := <-ch:
				out = append(out, m)
			default:
				return out
			}
		}
	}

	// Case A: Distinct worker agent_id with canonical session_id.
	t.Run("distinct agent_id and canonical session_id", func(t *testing.T) {
		parentSub, parentUnsub, err := svc.SubscribeMessages("coord-distinct", "watch", "sess-parent-aaa11111", "", "")
		if err != nil {
			t.Fatal(err)
		}
		defer parentUnsub()
		workerSub, workerUnsub, err := svc.SubscribeMessages("worker-distinct", "watch", "sess-worker-bbb22222", "", "")
		if err != nil {
			t.Fatal(err)
		}
		defer workerUnsub()

		held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "holder-a", Workload: "go-test-race",
		})
		if err != nil || !held.Acquired {
			t.Fatalf("holder acquire failed: err=%v res=%+v", err, held)
		}
		q, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "worker-distinct", SessionID: "sess-worker-bbb22222",
			Workload: "go-test-unit", WaitIfBusy: true,
		})
		if err != nil || !q.Queued {
			t.Fatalf("worker queue failed: err=%v res=%+v", err, q)
		}
		if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: held.Lease.LeaseID, AgentID: "holder-a"}); err != nil {
			t.Fatal(err)
		}

		workerMsgs := drainCh(workerSub.Ch)
		parentMsgs := drainCh(parentSub.Ch)
		if len(workerMsgs) != 1 {
			t.Fatalf("expected 1 live push offer for worker-distinct, got %d: %+v", len(workerMsgs), workerMsgs)
		}
		if len(parentMsgs) != 0 {
			t.Fatalf("expected 0 live push offers for parent, got %d: %+v", len(parentMsgs), parentMsgs)
		}
		body := workerMsgs[0].Body
		if !strings.Contains(body, "agent_id=worker-distinct") || !strings.Contains(body, "session_id=sess-worker-bbb22222") {
			t.Fatalf("offer body missing exact agent_id/session_id metadata: %s", body)
		}
		if !strings.Contains(body, `session_id="sess-worker-bbb22222"`) {
			t.Fatalf("offer accept/decline hint missing session_id: %s", body)
		}
		inboxWorker, err := svc.Inbox(ctx, InboxOptions{AgentID: "worker-distinct", SessionID: "sess-worker-bbb22222"})
		if err != nil || len(inboxWorker.Messages) != 1 {
			t.Fatalf("expected 1 inbox message for worker-distinct, got err=%v msgs=%+v", err, inboxWorker.Messages)
		}
		pending, _ := svc.ListComputeLeases(ctx, "host111", "worker-distinct", "pending_ack")
		if len(pending) != 1 || pending[0].HolderSessionID != "sess-worker-bbb22222" {
			t.Fatalf("unexpected pending offer: %+v", pending)
		}
		if _, err := svc.DeclineComputeLease(ctx, ComputeDeclineInput{
			LeaseID: pending[0].LeaseID, AgentID: "worker-distinct", SessionID: "sess-worker-bbb22222",
		}); err != nil {
			t.Fatal(err)
		}
	})

	// Case B: Two distinct canonical session_ids sharing the exact same agent_id.
	// Worker subscribes BEFORE parent so canonicalSessionForAgentLocked("shared-coord")
	// would wrongly prefer parent if ToAgentID were left as "shared-coord".
	t.Run("shared agent_id distinct canonical session_ids", func(t *testing.T) {
		workerSub, workerUnsub, err := svc.SubscribeMessages("shared-coord", "watch", "sess-shared-worker-11", "", "")
		if err != nil {
			t.Fatal(err)
		}
		defer workerUnsub()
		now = now.Add(time.Second)
		parentSub, parentUnsub, err := svc.SubscribeMessages("shared-coord", "watch", "sess-shared-parent-22", "", "")
		if err != nil {
			t.Fatal(err)
		}
		defer parentUnsub()

		held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "holder-b", Workload: "go-test-race",
		})
		if err != nil || !held.Acquired {
			t.Fatalf("holder acquire failed: err=%v res=%+v", err, held)
		}

		// Both worker and parent queue with the same agent_id but different session_ids.
		qWorker, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "shared-coord", SessionID: "sess-shared-worker-11",
			Workload: "go-test-race", WaitIfBusy: true,
		})
		if err != nil || !qWorker.Queued || qWorker.QueuePosition != 1 {
			t.Fatalf("expected worker queued at pos 1, got err=%v res=%+v", err, qWorker)
		}
		qParent, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "shared-coord", SessionID: "sess-shared-parent-22",
			Workload: "go-test-race", WaitIfBusy: true,
		})
		if err != nil || !qParent.Queued || qParent.QueuePosition != 2 || qParent.Waiter.WaiterID == qWorker.Waiter.WaiterID {
			t.Fatalf("expected parent kept as separate waiter at pos 2, got err=%v res=%+v", err, qParent)
		}

		// Release holder -> offer MUST route directly to sess-shared-worker-11 ONLY.
		if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: held.Lease.LeaseID, AgentID: "holder-b"}); err != nil {
			t.Fatal(err)
		}

		workerMsgs := drainCh(workerSub.Ch)
		parentMsgs := drainCh(parentSub.Ch)
		if len(workerMsgs) != 1 {
			t.Fatalf("expected 1 live push offer for worker session, got %d: %+v", len(workerMsgs), workerMsgs)
		}
		if len(parentMsgs) != 0 {
			t.Fatalf("expected 0 live push offers for parent session, got %d: %+v", len(parentMsgs), parentMsgs)
		}
		if workerMsgs[0].ToAgentID != "shared-coord" || workerMsgs[0].ToSessionID != "sess-shared-worker-11" {
			t.Fatalf("expected ToAgentID=shared-coord ToSessionID=sess-shared-worker-11 for shared agent routing, got ToAgentID=%q ToSessionID=%q",
				workerMsgs[0].ToAgentID, workerMsgs[0].ToSessionID)
		}
		if workerMsgs[0].Broadcast {
			t.Fatalf("expected Broadcast=false on session-pinned offer, got %+v", workerMsgs[0])
		}
		if !strings.Contains(workerMsgs[0].Body, "agent_id=shared-coord") || !strings.Contains(workerMsgs[0].Body, "session_id=sess-shared-worker-11") {
			t.Fatalf("offer body missing exact agent_id/session_id: %s", workerMsgs[0].Body)
		}

		inboxWorker, err := svc.Inbox(ctx, InboxOptions{AgentID: "shared-coord", SessionID: "sess-shared-worker-11"})
		if err != nil || len(inboxWorker.Messages) != 1 {
			t.Fatalf("expected 1 inbox message for worker session, got err=%v msgs=%+v", err, inboxWorker.Messages)
		}
		inboxParent, err := svc.Inbox(ctx, InboxOptions{AgentID: "shared-coord", SessionID: "sess-shared-parent-22"})
		if err != nil || len(inboxParent.Messages) != 0 {
			t.Fatalf("expected 0 inbox messages for parent session, got err=%v msgs=%+v", err, inboxParent.Messages)
		}

		// Cross-session accept must be rejected with NOT_LEASE_HOLDER.
		pending, _ := svc.ListComputeLeases(ctx, "host111", "shared-coord", "pending_ack")
		if len(pending) != 1 || pending[0].HolderSessionID != "sess-shared-worker-11" {
			t.Fatalf("unexpected pending offer: %+v", pending)
		}
		if _, err := svc.AcceptComputeLease(ctx, ComputeAcceptInput{
			LeaseID: pending[0].LeaseID, AgentID: "shared-coord", SessionID: "sess-shared-parent-22",
		}); err == nil || !strings.Contains(err.Error(), "NOT_LEASE_HOLDER") {
			t.Fatalf("expected NOT_LEASE_HOLDER on cross-session accept, got %v", err)
		}
		// Cross-session decline must also be rejected.
		if _, err := svc.DeclineComputeLease(ctx, ComputeDeclineInput{
			LeaseID: pending[0].LeaseID, AgentID: "shared-coord", SessionID: "sess-shared-parent-22",
		}); err == nil || !strings.Contains(err.Error(), "NOT_LEASE_HOLDER") {
			t.Fatalf("expected NOT_LEASE_HOLDER on cross-session decline, got %v", err)
		}
		// Cross-session non-forced release on pending_ack must also be rejected.
		if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
			LeaseID: pending[0].LeaseID, AgentID: "shared-coord", SessionID: "sess-shared-parent-22",
		}); err == nil || !strings.Contains(err.Error(), "NOT_LEASE_HOLDER") {
			t.Fatalf("expected NOT_LEASE_HOLDER on cross-session release, got %v", err)
		}
		// Exact requesting session accepts cleanly.
		acc, err := svc.AcceptComputeLease(ctx, ComputeAcceptInput{
			LeaseID: pending[0].LeaseID, AgentID: "shared-coord", SessionID: "sess-shared-worker-11",
		})
		if err != nil || !acc.Accepted {
			t.Fatalf("expected worker session accept to succeed, got err=%v res=%+v", err, acc)
		}
		if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
			LeaseID: pending[0].LeaseID, AgentID: "shared-coord", SessionID: "sess-shared-worker-11",
		}); err != nil {
			t.Fatal(err)
		}
		if pendingParent, _ := svc.ListComputeLeases(ctx, "host111", "shared-coord", "pending_ack"); len(pendingParent) > 0 {
			if _, err := svc.DeclineComputeLease(ctx, ComputeDeclineInput{
				LeaseID: pendingParent[0].LeaseID, AgentID: "shared-coord", SessionID: "sess-shared-parent-22",
			}); err != nil {
				t.Fatal(err)
			}
		}
	})

	// Case C: Sibling session B connects AFTER session A's offer is created.
	// Because offers always address canonical session_id directly, B's inbox
	// must NOT see A's offer.
	t.Run("late sibling session connects after offer", func(t *testing.T) {
		held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "holder-c", Workload: "go-test-race",
		})
		if err != nil || !held.Acquired {
			t.Fatalf("holder acquire failed: err=%v res=%+v", err, held)
		}
		qA, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "shared-late", SessionID: "sess-late-a-11111111",
			Workload: "go-test-race", WaitIfBusy: true,
		})
		if err != nil || !qA.Queued {
			t.Fatalf("session A queue failed: err=%v res=%+v", err, qA)
		}
		if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
			LeaseID: held.Lease.LeaseID, AgentID: "holder-c",
		}); err != nil {
			t.Fatal(err)
		}

		// Sibling session B connects ONLY after A's offer has already been persisted & sent.
		if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
			AgentID: "shared-late", SessionID: "sess-late-b-22222222", Status: "working",
		}); err != nil {
			t.Fatal(err)
		}
		inboxA, err := svc.Inbox(ctx, InboxOptions{AgentID: "shared-late", SessionID: "sess-late-a-11111111"})
		if err != nil || len(inboxA.Messages) != 1 {
			t.Fatalf("expected 1 inbox message for session A, got err=%v msgs=%+v", err, inboxA.Messages)
		}
		if inboxA.Messages[0].ToAgentID != "shared-late" || inboxA.Messages[0].ToSessionID != "sess-late-a-11111111" {
			t.Fatalf("expected ToAgentID=shared-late ToSessionID=sess-late-a-11111111, got ToAgentID=%q ToSessionID=%q",
				inboxA.Messages[0].ToAgentID, inboxA.Messages[0].ToSessionID)
		}
		inboxB, err := svc.Inbox(ctx, InboxOptions{AgentID: "shared-late", SessionID: "sess-late-b-22222222"})
		if err != nil || len(inboxB.Messages) != 0 {
			t.Fatalf("expected 0 inbox messages for late sibling session B, got err=%v msgs=%+v", err, inboxB.Messages)
		}
	})

	// Case D: Reserved broadcast names and >120-rune session IDs are rejected by
	// isCanonicalSessionID so waiter and notification identities never disagree or broadcast.
	t.Run("reserved broadcast session_id never broadcasts", func(t *testing.T) {
		overlong := strings.Repeat("s", 121)
		for _, reserved := range []string{"broadcast", "BROADCAST", "all", "*", overlong} {
			if isCanonicalSessionID(reserved) {
				t.Fatalf("expected isCanonicalSessionID(%q)=false", reserved)
			}
		}
		// Reset host111 cleanly before Case D.
		if pending, _ := svc.ListComputeLeases(ctx, "host111", "", "pending_ack"); len(pending) > 0 {
			_, _ = svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: pending[0].LeaseID, Force: true})
		}

		bystanderSub, bystanderUnsub, err := svc.SubscribeMessages("bystander-bcast", "watch", "sess-bystander-99999", "", "")
		if err != nil {
			t.Fatal(err)
		}
		defer bystanderUnsub()

		held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "holder-d", Workload: "go-test-race",
		})
		if err != nil || !held.Acquired {
			t.Fatalf("holder acquire failed: err=%v res=%+v", err, held)
		}
		q, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "worker-bcast-sess", SessionID: "broadcast",
			Workload: "go-test-race", WaitIfBusy: true,
		})
		if err != nil || !q.Queued {
			t.Fatalf("queue failed: err=%v res=%+v", err, q)
		}
		if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
			LeaseID: held.Lease.LeaseID, AgentID: "holder-d",
		}); err != nil {
			t.Fatal(err)
		}
		if got := drainCh(bystanderSub.Ch); len(got) != 0 {
			t.Fatalf("expected 0 live push messages for bystander, got %d: %+v", len(got), got)
		}
		inboxBystander, err := svc.Inbox(ctx, InboxOptions{AgentID: "bystander-bcast", SessionID: "sess-bystander-99999"})
		if err != nil || len(inboxBystander.Messages) != 0 {
			t.Fatalf("expected 0 inbox messages for bystander, got err=%v msgs=%+v", err, inboxBystander.Messages)
		}
		inboxReq, err := svc.Inbox(ctx, InboxOptions{AgentID: "worker-bcast-sess"})
		if err != nil || len(inboxReq.Messages) != 1 || inboxReq.Messages[0].Broadcast || inboxReq.Messages[0].ToAgentID != "worker-bcast-sess" || inboxReq.Messages[0].ToSessionID != "" {
			t.Fatalf("expected non-broadcast fallback offer to worker-bcast-sess, got err=%v msgs=%+v", err, inboxReq.Messages)
		}
		if pending, _ := svc.ListComputeLeases(ctx, "host111", "worker-bcast-sess", "pending_ack"); len(pending) > 0 {
			_, _ = svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: pending[0].LeaseID, Force: true})
		}
	})

	// Case E: A canonical session_id equal to another agent's agent_id must NOT
	// deliver to that unrelated agent.
	t.Run("session_id colliding with another agent_id does not cross-deliver", func(t *testing.T) {
		const collidingID = "other-agent-123456"
		otherSub, otherUnsub, err := svc.SubscribeMessages(collidingID, "watch", "sess-other-own-88888", "", "")
		if err != nil {
			t.Fatal(err)
		}
		defer otherUnsub()
		reqSub, reqUnsub, err := svc.SubscribeMessages("worker-collider", "watch", collidingID, "", "")
		if err != nil {
			t.Fatal(err)
		}
		defer reqUnsub()

		held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "holder-e", Workload: "go-test-race",
		})
		if err != nil || !held.Acquired {
			t.Fatalf("holder acquire failed: err=%v res=%+v", err, held)
		}
		q, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: "worker-collider", SessionID: collidingID,
			Workload: "go-test-race", WaitIfBusy: true,
		})
		if err != nil || !q.Queued {
			t.Fatalf("queue failed: err=%v res=%+v", err, q)
		}
		if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
			LeaseID: held.Lease.LeaseID, AgentID: "holder-e",
		}); err != nil {
			t.Fatal(err)
		}

		reqMsgs := drainCh(reqSub.Ch)
		otherMsgs := drainCh(otherSub.Ch)
		if len(reqMsgs) != 1 || reqMsgs[0].ToAgentID != "worker-collider" || reqMsgs[0].ToSessionID != collidingID {
			t.Fatalf("expected 1 offer to worker-collider/%s, got %+v", collidingID, reqMsgs)
		}
		if len(otherMsgs) != 0 {
			t.Fatalf("expected 0 live push messages for unrelated agent %s, got %+v", collidingID, otherMsgs)
		}
		inboxOther, err := svc.Inbox(ctx, InboxOptions{AgentID: collidingID, SessionID: "sess-other-own-88888"})
		if err != nil || len(inboxOther.Messages) != 0 {
			t.Fatalf("expected 0 inbox messages for unrelated agent %s, got err=%v msgs=%+v", collidingID, err, inboxOther.Messages)
		}
		inboxReq, err := svc.Inbox(ctx, InboxOptions{AgentID: "worker-collider", SessionID: collidingID})
		if err != nil || len(inboxReq.Messages) != 1 || inboxReq.Messages[0].ToSessionID != collidingID {
			t.Fatalf("expected 1 inbox message for worker-collider/%s, got err=%v msgs=%+v", collidingID, err, inboxReq.Messages)
		}
	})
}

func TestComputeWaitlistAckTimeout_OfflineSessionNotRevivedByOnlineSibling(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", Cores: 16, MemTotalGB: 64, MaxSlots: 2, Tags: []string{"linux"},
	}); err != nil {
		t.Fatal(err)
	}

	// Session A starts idle/offline while sibling session B sharing the same agent_id is working.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID: "shared-presence", SessionID: "sess-sibling-online-22", Status: "working",
	}); err != nil {
		t.Fatal(err)
	}

	held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "holder-pres", Workload: "go-test-race",
	})
	if err != nil || !held.Acquired {
		t.Fatalf("holder acquire failed: err=%v res=%+v", err, held)
	}
	qA, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "shared-presence", SessionID: "sess-offline-a-111111",
		Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qA.Queued {
		t.Fatalf("session A queue failed: err=%v res=%+v", err, qA)
	}

	// Release holder -> session A receives pending_ack offer.
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: held.Lease.LeaseID, AgentID: "holder-pres",
	}); err != nil {
		t.Fatal(err)
	}
	pendingA, err := svc.ListComputeLeases(ctx, "host111", "shared-presence", "pending_ack")
	if err != nil || len(pendingA) != 1 || pendingA[0].HolderSessionID != "sess-offline-a-111111" {
		t.Fatalf("expected pending_ack offer for session A, got err=%v leases=%+v", err, pendingA)
	}

	// Offer times out after 61s; sibling B is STILL working, but A has no active presence.
	// A MUST be dropped from the waitlist rather than requeued!
	now = now.Add(61 * time.Second)
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatal(err)
	}
	snap, err := svc.ComputePoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.WaitlistCount != 0 {
		t.Fatalf("expected offline session A dropped instead of revived by online sibling B, got waitlist=%+v", snap.Waitlist)
	}
	// Verify drop message was pinned to session A and did NOT leak to sibling B.
	inboxA, err := svc.Inbox(ctx, InboxOptions{AgentID: "shared-presence", SessionID: "sess-offline-a-111111"})
	if err != nil || len(inboxA.Messages) < 2 {
		t.Fatalf("expected offer + expired drop messages in session A inbox, got err=%v msgs=%+v", err, inboxA.Messages)
	}
	inboxB, err := svc.Inbox(ctx, InboxOptions{AgentID: "shared-presence", SessionID: "sess-sibling-online-22"})
	if err != nil || len(inboxB.Messages) != 0 {
		t.Fatalf("expected 0 messages in sibling B inbox, got err=%v msgs=%+v", err, inboxB.Messages)
	}

	// Now verify active session A is NOT evicted when sibling B heartbeats AFTER A
	// (overwriting the single presenceCol row keyed by agent_id).
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID: "shared-presence", SessionID: "sess-active-a-333333", Status: "working",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID: "shared-presence", SessionID: "sess-sibling-online-22", Status: "working",
	}); err != nil {
		t.Fatal(err)
	}
	held2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "holder-pres-2", Workload: "go-test-race",
	})
	if err != nil || !held2.Acquired {
		t.Fatalf("holder2 acquire failed: err=%v res=%+v", err, held2)
	}
	qActiveA, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "shared-presence", SessionID: "sess-active-a-333333",
		Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qActiveA.Queued {
		t.Fatalf("active session A queue failed: err=%v res=%+v", err, qActiveA)
	}
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: held2.Lease.LeaseID, AgentID: "holder-pres-2",
	}); err != nil {
		t.Fatal(err)
	}
	// Active session A misses its first offer while sibling B was the latest TouchPresence caller.
	now = now.Add(61 * time.Second)
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatal(err)
	}
	// A MUST be requeued (missed_acks=1) rather than dropped!
	snap, err = svc.ComputePoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.WaitlistCount != 1 || snap.Waitlist[0].WaiterID != qActiveA.Waiter.WaiterID || snap.Waitlist[0].MissedAcks != 1 {
		t.Fatalf("expected active session A requeued with missed_acks=1 despite sibling B overwriting presenceCol, got waitlist=%+v", snap.Waitlist)
	}
	// Next sweep re-offers host111 to active session A.
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatal(err)
	}
	pendingActiveA, err := svc.ListComputeLeases(ctx, "host111", "shared-presence", "pending_ack")
	if err != nil || len(pendingActiveA) != 1 || pendingActiveA[0].HolderSessionID != "sess-active-a-333333" || pendingActiveA[0].WaiterMeta == nil || pendingActiveA[0].WaiterMeta.MissedAcks != 1 {
		t.Fatalf("expected active session A re-offered with missed_acks=1, got err=%v leases=%+v", err, pendingActiveA)
	}
}

func TestComputeCancelWaitSessionIsolation(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 20, 7, 35, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", Cores: 16, MemTotalGB: 64, MaxSlots: 2, Tags: []string{"linux"},
	}); err != nil {
		t.Fatal(err)
	}

	held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "holder-cancel", Workload: "go-test-race",
	})
	if err != nil || !held.Acquired {
		t.Fatalf("holder acquire failed: err=%v res=%+v", err, held)
	}

	qA, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "shared-cancel", SessionID: "sess-cancel-a-111111",
		Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qA.Queued {
		t.Fatalf("session A queue failed: err=%v res=%+v", err, qA)
	}
	qB, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "shared-cancel", SessionID: "sess-cancel-b-222222",
		Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qB.Queued {
		t.Fatalf("session B queue failed: err=%v res=%+v", err, qB)
	}

	// 1. Explicit waiter_id cancel by sibling canonical session fails with NOT_WAITER_OWNER.
	if _, err := svc.CancelComputeWait(ctx, ComputeCancelWaitInput{
		WaiterID: qA.Waiter.WaiterID, AgentID: "shared-cancel", SessionID: "sess-cancel-b-222222",
	}); err == nil || !strings.Contains(err.Error(), "NOT_WAITER_OWNER") {
		t.Fatalf("expected NOT_WAITER_OWNER on cross-session explicit cancel_wait, got %v", err)
	}
	snap, err := svc.ComputePoolSnapshot(ctx)
	if err != nil || snap.WaitlistCount != 2 {
		t.Fatalf("expected both waiters intact after rejected cross-session cancel, got err=%v count=%d", err, snap.WaitlistCount)
	}

	// 2. Bulk cancel scoped to session A cancels ONLY A's waiter, leaving B intact.
	resBulkA, err := svc.CancelComputeWait(ctx, ComputeCancelWaitInput{
		AgentID: "shared-cancel", SessionID: "sess-cancel-a-111111",
	})
	if err != nil || !resBulkA.Cancelled || len(resBulkA.CancelledIDs) != 1 || resBulkA.CancelledIDs[0] != qA.Waiter.WaiterID {
		t.Fatalf("expected bulk cancel to remove only session A waiter %s, got err=%v res=%+v", qA.Waiter.WaiterID, err, resBulkA)
	}
	snap, err = svc.ComputePoolSnapshot(ctx)
	if err != nil || snap.WaitlistCount != 1 || snap.Waitlist[0].WaiterID != qB.Waiter.WaiterID {
		t.Fatalf("expected only session B waiter %s remaining, got err=%v waitlist=%+v", qB.Waiter.WaiterID, err, snap.Waitlist)
	}

	// 3. Explicit waiter_id cancel by session B succeeds.
	resB, err := svc.CancelComputeWait(ctx, ComputeCancelWaitInput{
		WaiterID: qB.Waiter.WaiterID, AgentID: "shared-cancel", SessionID: "sess-cancel-b-222222",
	})
	if err != nil || !resB.Cancelled || len(resB.CancelledIDs) != 1 || resB.CancelledIDs[0] != qB.Waiter.WaiterID {
		t.Fatalf("expected explicit cancel for session B to succeed, got err=%v res=%+v", err, resB)
	}
}

func BenchmarkAdvanceWaitlistAndLoadLeases_WithTerminalHistory(b *testing.B) {
	ctx := context.Background()
	dbDir := filepath.Join(b.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		b.Fatalf("open treedb: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	flushFn := func() error {
		if err := mgr.FlushAll(); err != nil {
			return err
		}
		return backend.Checkpoint()
	}
	defer func() {
		_ = mgr.FlushAll()
		_ = backend.Checkpoint()
		_ = mgr.Close()
		_ = closeFn()
	}()

	seedSvc, err := OpenOnManager(mgr, flushFn, false)
	if err != nil {
		b.Fatalf("OpenOnManager(seed): %v", err)
	}
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	seedSvc.SetNowFunc(func() time.Time { return now })

	for _, hostID := range []string{"host111", "host171"} {
		if _, err := seedSvc.RegisterComputeHost(ctx, RegisterComputeHostInput{
			HostID:     hostID,
			Kind:       "lan",
			OS:         "linux",
			Cores:      16,
			MemTotalGB: 64,
			MaxSlots:   8,
			Tags:       []string{"linux"},
		}); err != nil {
			b.Fatalf("register %s: %v", hostID, err)
		}
	}

	// Seed 5,000 terminal leases (2,500 released + 2,500 expired) within 7d retention window.
	histTime := now.Add(-1 * time.Hour)
	histUnix := histTime.Unix()
	histISO := histTime.Format(time.RFC3339)
	seedSvc.mu.Lock()
	for i := 0; i < 5000; i++ {
		state := "released"
		if i%2 == 1 {
			state = "expired"
		}
		hostID := "host111"
		if i%2 == 1 {
			hostID = "host171"
		}
		rec := ComputeLeaseRecord{
			LeaseID:       fmt.Sprintf("clease_hist_%05d", i),
			HostID:        hostID,
			HolderAgentID: fmt.Sprintf("agy-hist-%03d", i%100),
			HolderLower:   fmt.Sprintf("agy-hist-%03d", i%100),
			Repo:          "tree-db/treedb-repo-mcp",
			TaskRef:       fmt.Sprintf("#%d", 1000+i%500),
			Workload:      "go-test-race",
			Slots:         2,
			EstMemGB:      6,
			State:         state,
			CreatedAt:     histUnix - int64(i),
			CreatedAtISO:  time.Unix(histUnix-int64(i), 0).UTC().Format(time.RFC3339),
			UpdatedAt:     histUnix,
			UpdatedAtISO:  histISO,
			ExpiresAt:     histUnix + 900,
			ExpiresAtISO:  time.Unix(histUnix+900, 0).UTC().Format(time.RFC3339),
			TTLSec:        900,
		}
		raw, err := jsoncodec.Marshal(rec)
		if err != nil {
			seedSvc.mu.Unlock()
			b.Fatalf("marshal hist lease %d: %v", i, err)
		}
		if err := seedSvc.putDoc(seedSvc.computeLeaseCol, []byte(rec.LeaseID), raw); err != nil {
			seedSvc.mu.Unlock()
			b.Fatalf("put hist lease %d: %v", i, err)
		}
	}
	seedSvc.mu.Unlock()
	if err := flushFn(); err != nil {
		b.Fatalf("flush seeded terminal leases: %v", err)
	}

	// Reopen Service as on daemon startup so write-through cache eagerly loads all persisted leases.
	svc, err := OpenOnManager(mgr, flushFn, false)
	if err != nil {
		b.Fatalf("OpenOnManager(bench): %v", err)
	}
	svc.SetNowFunc(func() time.Time { return now })

	// Acquire 10 active compute leases (5 on host111, 5 on host171).
	for i := 0; i < 10; i++ {
		hostID := "host111"
		if i >= 5 {
			hostID = "host171"
		}
		res, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID:   hostID,
			AgentID:  fmt.Sprintf("agy-active-%02d", i),
			Workload: "go-build",
			Slots:    1,
			TTLSec:   3600,
		})
		if err != nil || !res.Acquired {
			b.Fatalf("acquire active lease %d: err=%v res=%+v", i, err, res)
		}
	}

	// One warm-up iteration before timing.
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		b.Fatalf("warmup AdvanceComputeWaitlist: %v", err)
	}
	if got, err := svc.ListComputeLeases(ctx, "", "", "open"); err != nil || len(got) != 10 {
		b.Fatalf("warmup ListComputeLeases: err=%v len=%d", err, len(got))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
			b.Fatalf("AdvanceComputeWaitlist: %v", err)
		}
		leases, err := svc.ListComputeLeases(ctx, "", "", "open")
		if err != nil {
			b.Fatalf("ListComputeLeases: %v", err)
		}
		if len(leases) != 10 {
			b.Fatalf("expected 10 open leases, got %d", len(leases))
		}
	}
}
