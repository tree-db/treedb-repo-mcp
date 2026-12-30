package coord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func openTestCoord(t *testing.T) (*Service, func()) {
	t.Helper()
	dbDir := filepath.Join(t.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open treedb: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	svc, err := OpenOnManager(mgr, func() error {
		if err := mgr.FlushAll(); err != nil {
			return err
		}
		return backend.Checkpoint()
	}, false)
	if err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("OpenOnManager: %v", err)
	}
	cleanup := func() {
		_ = mgr.FlushAll()
		_ = backend.Checkpoint()
		_ = mgr.Close()
		_ = closeFn()
	}
	return svc, cleanup
}

func TestLeaseLifecycleHeartbeatStaleTakeoverAndOverride(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })
	ctx := context.Background()

	// 1. Agent A acquires lease on PR 3848.
	resA, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "snissn/gomap#PR-3848",
		Repo:       "snissn/gomap",
		AgentID:    "agent-a",
		SessionID:  "sess-1",
		Branch:     "feat/pr-3848",
		TaskRef:    "PR#3848",
		Summary:    "Implementing flush optimization",
		OwnedPaths: []string{"TreeDB/db/flush.go", "TreeDB/caching"},
		TTLSec:     120,
	})
	if err != nil || !resA.OK || !resA.Acquired || resA.Lease == nil || resA.Lease.FenceToken != 1 {
		t.Fatalf("acquire A failed: res=%+v err=%v", resA, err)
	}

	// 2. Agent B fails to acquire the same resource while active.
	resB, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: "snissn/gomap#PR-3848",
		Repo:     "snissn/gomap",
		AgentID:  "agent-b",
		Summary:  "Trying to work on PR 3848",
	})
	if err != nil || resB.Acquired || resB.Conflict != "ACTIVE_LEASE_HELD" || resB.CurrentHolder == nil {
		t.Fatalf("expected ACTIVE_LEASE_HELD for B, got res=%+v err=%v", resB, err)
	}

	// 3. Agent B also gets blocked on overlapping owned_paths in the same repo.
	resPath, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "snissn/gomap#PR-3900",
		Repo:       "snissn/gomap",
		AgentID:    "agent-b",
		OwnedPaths: []string{"TreeDB/caching/memtable.go"},
	})
	if err != nil || resPath.Acquired || resPath.Conflict != "OVERLAPPING_PATH_LEASE" || len(resPath.ConflictingLeases) != 1 {
		t.Fatalf("expected OVERLAPPING_PATH_LEASE, got res=%+v err=%v", resPath, err)
	}

	// 4. Agent A heartbeats after 60s -> extends expiry and increments heartbeat count.
	now = now.Add(60 * time.Second)
	hb, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		Resource: "snissn/gomap#PR-3848",
		AgentID:  "agent-a",
		LeaseID:  resA.Lease.LeaseID,
		Summary:  "Running benchmarks",
	})
	if err != nil || !hb.OK || !hb.Renewed || hb.Lease.HeartbeatCount != 2 || hb.Lease.ExpiresInSec != 120 {
		t.Fatalf("heartbeat A failed: res=%+v err=%v", hb, err)
	}

	// 5. Override on active lease without force=true is safely rejected.
	ovNoForce, err := svc.OverrideLease(ctx, OverrideLeaseInput{
		Resource: "snissn/gomap#PR-3848",
		AgentID:  "agent-b",
		Reason:   "Taking over urgently",
		Force:    false,
	})
	if err != nil || ovNoForce.Overridden || ovNoForce.Conflict != "OVERRIDE_REQUIRES_FORCE" {
		t.Fatalf("expected OVERRIDE_REQUIRES_FORCE, got res=%+v err=%v", ovNoForce, err)
	}

	// 6. Explicit forced override succeeds, bumps fence token, audits reason, and messages agent-a.
	ovForce, err := svc.OverrideLease(ctx, OverrideLeaseInput{
		Resource: "snissn/gomap#PR-3848",
		AgentID:  "agent-b",
		Reason:   "Owner reassigned PR 3848 to agent-b",
		Force:    true,
		TTLSec:   90,
	})
	if err != nil || !ovForce.OK || !ovForce.Overridden || !ovForce.Acquired || ovForce.Lease.FenceToken != 2 || len(ovForce.Lease.OverrideHistory) != 1 {
		t.Fatalf("forced override failed: res=%+v err=%v", ovForce, err)
	}

	// Old holder's heartbeat now fails with LEASE_SUPERSEDED and reports the unread urgent message!
	hbStale, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		Resource: "snissn/gomap#PR-3848",
		AgentID:  "agent-a",
		LeaseID:  resA.Lease.LeaseID,
	})
	if err != nil || hbStale.OK || hbStale.Conflict != "LEASE_SUPERSEDED" || hbStale.UnreadMessages != 1 {
		t.Fatalf("expected LEASE_SUPERSEDED + 1 unread message for agent-a, got res=%+v err=%v", hbStale, err)
	}

	// 7. Advance clock past B's 90s TTL -> lease goes stale -> Agent C can take over without force.
	now = now.Add(120 * time.Second)
	inspected, err := svc.InspectLease(ctx, "snissn/gomap#PR-3848")
	if err != nil || inspected == nil || inspected.State != "stale" || !inspected.IsStale {
		t.Fatalf("expected stale lease after TTL, got %+v err=%v", inspected, err)
	}

	resC, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: "snissn/gomap#PR-3848",
		Repo:     "snissn/gomap",
		AgentID:  "agent-c",
		Summary:  "Resuming after agent-b went stale",
	})
	if err != nil || !resC.OK || !resC.Acquired || !resC.TookOverStale || resC.PreviousHolder != "agent-b" || resC.Lease.FenceToken != 3 {
		t.Fatalf("expected stale takeover by C, got res=%+v err=%v", resC, err)
	}

	// 8. Clean release by C.
	rel, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
		Resource: "snissn/gomap#PR-3848",
		AgentID:  "agent-c",
		LeaseID:  resC.Lease.LeaseID,
		Reason:   "PR 3848 merged",
		HeadSHA:  "abc1234",
	})
	if err != nil || !rel.OK || !rel.Released || rel.Lease.State != "released" {
		t.Fatalf("release C failed: res=%+v err=%v", rel, err)
	}
}

func TestOverrideLease_OnlyTheLeaseThatWasSeen(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC()
	svc.nowFn = func() time.Time { return now }

	const resource = "example/repo#PR-1"
	acquire := func(agent string) LeaseRecord {
		t.Helper()
		res, err := svc.AcquireLease(ctx, AcquireLeaseInput{Resource: resource, Repo: "example/repo", AgentID: agent, TTLSec: 60})
		if err != nil || !res.OK || res.Lease == nil {
			t.Fatalf("AcquireLease(%s): res=%+v err=%v", agent, res, err)
		}
		return *res.Lease
	}
	release := func(agent string, lease LeaseRecord) {
		t.Helper()
		if res, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{Resource: resource, AgentID: agent, LeaseID: lease.LeaseID}); err != nil || !res.Released {
			t.Fatalf("ReleaseLease(%s): res=%+v err=%v", agent, res, err)
		}
	}
	retire := func(id string, fence int64, force bool) LeaseResult {
		t.Helper()
		in := OverrideLeaseInput{Resource: resource, AgentID: "owner", Reason: "test", Force: force, ReleaseOnly: true}
		if id != "" {
			in.ExpectedLeaseID = &id
		}
		if fence != 0 {
			in.ExpectedFenceToken = &fence
		}
		res, err := svc.OverrideLease(ctx, in)
		if err != nil {
			t.Fatalf("OverrideLease: %v", err)
		}
		return res
	}
	// refused checks that the stored lease is the same as before.
	refused := func(name string, id string, fence int64, force bool) {
		t.Helper()
		before, err := svc.InspectLease(ctx, resource)
		if err != nil {
			t.Fatal(err)
		}
		res := retire(id, fence, force)
		if res.OK || res.Overridden || res.Conflict != "LEASE_CHANGED" || res.Guidance == "" {
			t.Fatalf("%s: want LEASE_CHANGED, got %+v", name, res)
		}
		after, err := svc.InspectLease(ctx, resource)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(res.CurrentHolder, before) {
			t.Fatalf("%s: lease changed\nbefore %+v\nafter  %+v\nanswer %+v", name, before, after, res.CurrentHolder)
		}
	}

	refused("no lease at all", "lease-x", 0, true)

	first := acquire("agent-a")
	release("agent-a", first)
	refused("released", first.LeaseID, first.FenceToken, true)

	second := acquire("agent-b")
	refused("taken by another agent", first.LeaseID, first.FenceToken, true)
	refused("another fence token only", "", first.FenceToken, true)
	refused("another id only", first.LeaseID, 0, false)
	release("agent-b", second)

	// The same agent with a new lease is another lease, too.
	third := acquire("agent-b")
	refused("the same agent, a new lease", second.LeaseID, second.FenceToken, true)

	// The one that was seen: "force" is still needed while it is active.
	if res := retire(third.LeaseID, third.FenceToken, false); res.Conflict != "OVERRIDE_REQUIRES_FORCE" {
		t.Fatalf("active lease without force: %+v", res)
	}
	now = now.Add(2 * time.Minute)
	if res := retire(" "+third.LeaseID+" ", third.FenceToken, false); !res.OK || !res.Overridden || res.Lease.FenceToken != third.FenceToken+1 {
		t.Fatalf("abandoned lease: %+v", res)
	}
	refused("retired twice", third.LeaseID, third.FenceToken, false)
	refused("retired twice, by its id only", third.LeaseID, 0, false)

	// Without the new fields it is as it was.
	if res := retire("", 0, false); !res.OK || len(res.Lease.OverrideHistory) != 2 {
		t.Fatalf("without an expected lease: %+v", res)
	}
}

func TestMessagingBroadcastAckAndSecretGate(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	ctx := context.Background()

	// Secret scanning blocks credentials in message body.
	if _, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "agent-a",
		ToAgentID:   "agent-b",
		Body:        "Here is my token ghp_1234567890abcdefghijklmnopqrstuvwxyz1234",
	}); err == nil {
		t.Fatalf("expected secret scanner to reject GitHub token in agent message")
	}

	// Direct message + broadcast message.
	m1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "agent-a",
		ToAgentID:   "agent-b",
		Subject:     "Rebase heads-up",
		Body:        "Just merged PR 3848; rebase before pushing.",
		Repo:        "snissn/gomap",
		TaskRef:     "PR#3848",
		Priority:    "high",
	})
	if err != nil {
		t.Fatalf("SendMessage direct: %v", err)
	}
	m2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "agent-a",
		ToAgentID:   "*",
		Subject:     "Fleet freeze",
		Body:        "Hold benchmark runs on host185 for 10m.",
	})
	if err != nil || !m2.Broadcast {
		t.Fatalf("SendMessage broadcast: %+v err=%v", m2, err)
	}

	// Agent B sees both unread; Agent C sees only the broadcast.
	inboxB, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-b"})
	if err != nil || inboxB.UnreadCount != 2 || len(inboxB.Messages) != 2 {
		t.Fatalf("unexpected inboxB: %+v err=%v", inboxB, err)
	}
	inboxC, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-c"})
	if err != nil || inboxC.UnreadCount != 1 || len(inboxC.Messages) != 1 || inboxC.Messages[0].ID != m2.ID {
		t.Fatalf("unexpected inboxC: %+v err=%v", inboxC, err)
	}

	// Acking broadcast for B leaves it unread for C.
	ackB, err := svc.AckMessages(ctx, AckInput{AgentID: "agent-b", MessageIDs: []string{m1.ID, m2.ID}})
	if err != nil || len(ackB.Acked) != 2 {
		t.Fatalf("AckMessages B: %+v err=%v", ackB, err)
	}
	inboxB2, _ := svc.Inbox(ctx, InboxOptions{AgentID: "agent-b"})
	if inboxB2.UnreadCount != 0 || len(inboxB2.Messages) != 0 {
		t.Fatalf("expected 0 unread for B after ack, got %+v", inboxB2)
	}
	inboxC2, _ := svc.Inbox(ctx, InboxOptions{AgentID: "agent-c"})
	if inboxC2.UnreadCount != 1 || !strings.Contains(inboxC2.Messages[0].Body, "host185") {
		t.Fatalf("expected broadcast still unread for C, got %+v", inboxC2)
	}
}

func TestLeaseRenewalPathConflictRejected(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	ctx := context.Background()

	// Two agents acquire disjoint resources and disjoint paths in the same repo.
	resA, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "pr:101",
		Repo:       "snissn/gomap",
		AgentID:    "agent-a",
		OwnedPaths: []string{"TreeDB/db/"},
		TTLSec:     120,
	})
	if err != nil || !resA.OK || !resA.Acquired {
		t.Fatalf("acquire A: %+v err=%v", resA, err)
	}
	resB, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "pr:102",
		Repo:       "snissn/gomap",
		AgentID:    "agent-b",
		OwnedPaths: []string{"TreeDB/node/"},
		TTLSec:     120,
	})
	if err != nil || !resB.OK || !resB.Acquired {
		t.Fatalf("acquire B: %+v err=%v", resB, err)
	}

	// Agent B tries to expand owned_paths over Agent A's path via HeartbeatLease -> rejected!
	hbConflict, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		Resource:   "pr:102",
		AgentID:    "agent-b",
		LeaseID:    resB.Lease.LeaseID,
		OwnedPaths: []string{"TreeDB/node/", "TreeDB/db/flush.go"},
	})
	if err != nil || hbConflict.OK || hbConflict.Conflict != "OVERLAPPING_PATH_LEASE" || len(hbConflict.ConflictingLeases) != 1 {
		t.Fatalf("expected HeartbeatLease path conflict, got %+v err=%v", hbConflict, err)
	}

	// Agent B tries to expand owned_paths over Agent A's path via same-holder AcquireLease -> rejected!
	acqConflict, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "pr:102",
		Repo:       "snissn/gomap",
		AgentID:    "agent-b",
		OwnedPaths: []string{"TreeDB/"},
		TTLSec:     120,
	})
	if err != nil || acqConflict.OK || acqConflict.Conflict != "OVERLAPPING_PATH_LEASE" || len(acqConflict.ConflictingLeases) != 1 {
		t.Fatalf("expected same-holder AcquireLease path conflict, got %+v err=%v", acqConflict, err)
	}

	// Disjoint heartbeat renewal still succeeds and preserves original non-conflicting paths.
	hbOK, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		Resource:   "pr:102",
		AgentID:    "agent-b",
		LeaseID:    resB.Lease.LeaseID,
		OwnedPaths: []string{"TreeDB/node/", "TreeDB/caching/"},
	})
	if err != nil || !hbOK.OK || !hbOK.Renewed {
		t.Fatalf("expected disjoint HeartbeatLease renewal to succeed, got %+v err=%v", hbOK, err)
	}
}

func TestMixedCaseRepoConflictAndMixedCaseInbox(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	ctx := context.Background()

	// Mixed-case repo lease in "snissn/JSONBench" must block overlapping path acquire in "snissn/jsonbench".
	res1, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "pr:501",
		Repo:       "snissn/JSONBench",
		AgentID:    "Agent-Alpha",
		OwnedPaths: []string{"cmd/bench/"},
		TTLSec:     120,
	})
	if err != nil || !res1.OK || !res1.Acquired {
		t.Fatalf("acquire mixed-case repo: %+v err=%v", res1, err)
	}
	res2, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "pr:502",
		Repo:       "snissn/jsonbench",
		AgentID:    "agent-beta",
		OwnedPaths: []string{"cmd/bench/main.go"},
		TTLSec:     120,
	})
	if err != nil || res2.OK || res2.Conflict != "OVERLAPPING_PATH_LEASE" {
		t.Fatalf("expected mixed-case OVERLAPPING_PATH_LEASE conflict, got %+v err=%v", res2, err)
	}

	// Message addressed to "Agent-Alpha" must appear in inbox polled as "agent-alpha".
	if _, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "Agent-Beta",
		ToAgentID:   "Agent-Alpha",
		Repo:        "snissn/JSONBench",
		Subject:     "Case check",
		Body:        "Checking case-insensitive indexed inbox.",
	}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	inbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-alpha"})
	if err != nil || inbox.UnreadCount != 1 || len(inbox.Messages) != 1 {
		t.Fatalf("expected 1 unread message for lowercase agent-alpha, got %+v err=%v", inbox, err)
	}
	msgs := svc.ListMessages(ctx, MessageListOptions{Repo: "snissn/jsonbench", AgentID: "agent-alpha"})
	if len(msgs) != 1 {
		t.Fatalf("expected ListMessages mixed-case repo+agent hit, got %d", len(msgs))
	}
	leases := svc.ListLeases(ctx, LeaseFilter{Repo: "snissn/jsonbench", AgentID: "agent-alpha", Status: "active"})
	if len(leases) != 1 {
		t.Fatalf("expected ListLeases mixed-case repo+holder hit, got %d", len(leases))
	}
}

func TestAcquireLease_FailsClosedOnCorruptLeasePayload(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()
	ctx := context.Background()

	resource := "pr:corrupt-payload"
	key := []byte(normalizeResourceKey(resource))
	if _, err := doccodec.InsertJSON(svc.leaseCol, key, []byte(`{"resource":"pr:corrupt-payload","fence_token":"not-an-int"}`)); err != nil {
		t.Fatalf("seed corrupt lease payload: %v", err)
	}

	res, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: resource,
		Repo:     "snissn/treedb-repo-mcp",
		AgentID:  "agent-x",
		TTLSec:   120,
	})
	if err == nil {
		t.Fatalf("expected AcquireLease to fail closed on corrupt existing lease, got res=%+v err=nil", res)
	}

	// Ensure the corrupt record was not silently overwritten as a fresh lease.
	raw, getErr := doccodec.GetJSON(svc.leaseCol, key)
	if getErr != nil || !strings.Contains(string(raw), "not-an-int") {
		t.Fatalf("expected existing lease record to remain untouched, raw=%q err=%v", string(raw), getErr)
	}
}

func TestListReadsDoNotBlockDuringFlushCheckpoint(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open treedb: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)

	var gateArmed atomic.Bool
	flushEntered := make(chan struct{}, 4)
	releaseFlush := make(chan struct{})
	var releaseOnce sync.Once
	unlockFlush := func() {
		releaseOnce.Do(func() { close(releaseFlush) })
	}

	svc, err := OpenOnManager(mgr, func() error {
		if gateArmed.Load() {
			select {
			case flushEntered <- struct{}{}:
			default:
			}
			<-releaseFlush
		}
		if err := mgr.FlushAll(); err != nil {
			return err
		}
		return backend.Checkpoint()
	}, false)
	if err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("OpenOnManager: %v", err)
	}
	defer func() {
		unlockFlush()
		svc.Close()
		_ = mgr.FlushAll()
		_ = backend.Checkpoint()
		_ = mgr.Close()
		_ = closeFn()
	}()

	ctx := context.Background()

	// Seed baseline presence, message, and lease so list queries exercise indexes.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID: "agent-seed",
		Repo:    "snissn/treedb-repo-mcp",
		Status:  "working",
	}); err != nil {
		t.Fatalf("seed TouchPresence: %v", err)
	}
	if _, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "agent-seed",
		ToAgentID:   "agent-target",
		Repo:        "snissn/treedb-repo-mcp",
		Subject:     "seed",
		Body:        "baseline message",
	}); err != nil {
		t.Fatalf("seed SendMessage: %v", err)
	}
	if res, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: "seed:res",
		Repo:     "snissn/treedb-repo-mcp",
		AgentID:  "agent-seed",
		TTLSec:   120,
	}); err != nil || !res.OK {
		t.Fatalf("seed AcquireLease: res=%+v err=%v", res, err)
	}

	// Arm blocking checkpoint gate.
	gateArmed.Store(true)

	// Start SendMessage and wait until it is blocked inside flushFn().
	sendDone := make(chan error, 1)
	go func() {
		_, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "agent-writer",
			ToAgentID:   "agent-target",
			Repo:        "snissn/treedb-repo-mcp",
			Subject:     "during-flush",
			Body:        "message written while flush blocks",
		})
		sendDone <- err
	}()

	select {
	case <-flushEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SendMessage to enter flushFn")
	}

	// Start a concurrent AcquireLease while SendMessage is still blocked in flushFn.
	// It must commit its lease under s.mu without blocking readers while waiting on flushMu.
	leaseDone := make(chan error, 1)
	go func() {
		res, err := svc.AcquireLease(ctx, AcquireLeaseInput{
			Resource: "blocked-flush:res",
			Repo:     "snissn/treedb-repo-mcp",
			AgentID:  "agent-lease-writer",
			TTLSec:   120,
		})
		if err == nil && !res.OK {
			err = context.DeadlineExceeded
		}
		leaseDone <- err
	}()

	// Give AcquireLease a moment to reach flushMu (and verify it does not deadlock readers).
	time.Sleep(15 * time.Millisecond)

	// Verify ListMessages, ListLeases, and ListActiveAgents all complete promptly (< 200ms)
	// while both SendMessage and AcquireLease are blocked on the checkpoint gate.
	readDone := make(chan error, 1)
	go func() {
		msgs := svc.ListMessages(ctx, MessageListOptions{Repo: "snissn/treedb-repo-mcp", Limit: 20})
		if len(msgs) < 2 {
			readDone <- context.Canceled
			return
		}
		leases := svc.ListLeases(ctx, LeaseFilter{Repo: "snissn/treedb-repo-mcp", Status: "open", Limit: 20})
		if len(leases) < 2 {
			readDone <- context.Canceled
			return
		}
		agents, summary := svc.ListActiveAgents(ctx, ActiveAgentsOptions{Repo: "snissn/treedb-repo-mcp", Limit: 50})
		if len(agents) == 0 || summary.TotalCount == 0 {
			readDone <- context.Canceled
			return
		}
		readDone <- nil
	}()

	select {
	case err := <-readDone:
		if err != nil {
			t.Fatalf("concurrent list reads returned unexpected result during blocked flush: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("ListMessages/ListLeases/ListActiveAgents stalled behind blocked flushFn checkpoint")
	}

	// Unblock flushFn and verify both writers complete cleanly.
	gateArmed.Store(false)
	unlockFlush()

	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("SendMessage failed after unblocking flush: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendMessage did not finish after unblocking flush")
	}
	select {
	case err := <-leaseDone:
		if err != nil {
			t.Fatalf("AcquireLease failed after unblocking flush: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AcquireLease did not finish after unblocking flush")
	}
}

func TestMessageCursorAtBoundary(t *testing.T) {
	now := time.Unix(1796947000, 123456789).UTC()
	cur := MessageCursorAt(now)
	if !strings.HasPrefix(cur, "msg_") || strings.Contains(cur, "-") {
		t.Fatalf("unexpected cursor format: %q", cur)
	}

	// Any message strictly before now (even 1ns before with non-zero random suffix) must be <= cur.
	for i := 0; i < 32; i++ {
		beforeID := newID("msg", now.Add(-time.Nanosecond))
		if beforeID > cur {
			t.Fatalf("beforeID %q > cursor %q", beforeID, cur)
		}
		atID := newID("msg", now)
		if atID <= cur {
			t.Fatalf("atID %q <= cursor %q", atID, cur)
		}
		afterID := newID("msg", now.Add(time.Nanosecond))
		if afterID <= cur {
			t.Fatalf("afterID %q <= cursor %q", afterID, cur)
		}
	}

	// Zero and pre-epoch timestamps must produce valid non-negative cursors.
	for _, ts := range []time.Time{time.Time{}, time.Unix(0, 0).UTC(), time.Unix(-10, 0).UTC()} {
		got := MessageCursorAt(ts)
		if got != "msg_0000000000000000_00000000" {
			t.Fatalf("MessageCursorAt(%v) = %q, want msg_0000000000000000_00000000", ts, got)
		}
	}

	// Nil receiver must not panic and must return a valid cursor.
	var nilSvc *Service
	if got := nilSvc.MessageCursor(); !strings.HasPrefix(got, "msg_") || strings.Contains(got, "-") {
		t.Fatalf("nil Service.MessageCursor() = %q", got)
	}
}

func mustListMessagesPage(t *testing.T, svc *Service, ctx context.Context, opts MessageListOptions) MessageListPage {
	t.Helper()
	pg, err := svc.ListMessagesPage(ctx, opts)
	if err != nil {
		t.Fatalf("ListMessagesPage(%+v): %v", opts, err)
	}
	return pg
}

func TestListMessagesPage_NilAndClosedReturnZeroPage(t *testing.T) {
	ctx := context.Background()
	var nilSvc *Service
	if got, err := nilSvc.ListMessagesPage(ctx, MessageListOptions{Limit: 10, Offset: 2}); err != nil || got.Messages != nil || got.Total != 0 || got.Offset != 0 || got.Limit != 0 || got.HasMore {
		t.Fatalf("nil ListMessagesPage = (%+v, %v), want zero page, nil", got, err)
	}

	svc, cleanup := openTestCoord(t)
	defer cleanup()
	svc.Close()
	if got, err := svc.ListMessagesPage(ctx, MessageListOptions{Limit: 10, Offset: 2}); err != nil || got.Messages != nil || got.Total != 0 || got.Offset != 0 || got.Limit != 0 || got.HasMore {
		t.Fatalf("closed ListMessagesPage = (%+v, %v), want zero page, nil", got, err)
	}
}

func TestListMessagesPage_FiltersAndPagination(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	cur := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return cur })

	// 1. Direct message from Alice -> Bob.
	cur = cur.Add(time.Second)
	mAliceBob, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "Alice",
		ToAgentID:   "Bob",
		Repo:        "tree-db/alpha",
		TaskRef:     "issue#101",
		ThreadID:    "thread-ab",
		Priority:    "high",
		Subject:     "AlphaSubject",
		Body:        "BetaBody details",
	})
	if err != nil {
		t.Fatalf("SendMessage mAliceBob: %v", err)
	}

	// 2. Direct message from Bob -> Carol.
	cur = cur.Add(time.Second)
	mBobCarol, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "Bob",
		ToAgentID:   "Carol",
		Repo:        "tree-db/alpha",
		Priority:    "normal",
		Subject:     "Handoff",
		Body:        "Passing to Carol",
	})
	if err != nil {
		t.Fatalf("SendMessage mBobCarol: %v", err)
	}

	// 3. Broadcast from Carol -> *.
	cur = cur.Add(time.Second)
	mCarolBcast, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "Carol",
		ToAgentID:   "*",
		Repo:        "tree-db/beta",
		Priority:    "urgent",
		Subject:     "Release freeze",
		Body:        "Hold deploys",
	})
	if err != nil {
		t.Fatalf("SendMessage mCarolBcast: %v", err)
	}

	// 4. Legacy broadcast stored with ToAgentID="*" and Broadcast=false (to_lower="*").
	cur = cur.Add(time.Second)
	legacyRec := MessageRecord{
		ID:           newID("msg", cur),
		FromAgentID:  "Alice",
		FromLower:    "alice",
		ToAgentID:    "*",
		ToLower:      "*",
		Broadcast:    false,
		Repo:         "tree-db/alpha",
		RepoLower:    "tree-db/alpha",
		Priority:     "normal",
		Subject:      "Legacy star broadcast",
		Body:         "Stored without broadcast=true",
		CreatedAt:    cur.Unix(),
		CreatedAtISO: cur.Format(time.RFC3339),
		ExpiresAt:    cur.Add(7 * 24 * time.Hour).Unix(),
		ExpiresAtISO: cur.Add(7 * 24 * time.Hour).Format(time.RFC3339),
	}
	rawLegacy, err := jsoncodec.Marshal(legacyRec)
	if err != nil {
		t.Fatalf("marshal legacyRec: %v", err)
	}
	if _, err := svc.insertDoc(svc.msgCol, []byte(legacyRec.ID), rawLegacy); err != nil {
		t.Fatalf("insert legacyRec: %v", err)
	}

	// Sender filter (case-insensitive exact from_agent_id).
	bySender := mustListMessagesPage(t, svc, ctx, MessageListOptions{Sender: "aLiCe", Limit: 20})
	if bySender.Total != 2 || len(bySender.Messages) != 2 {
		t.Fatalf("Sender=aLiCe got total=%d len=%d", bySender.Total, len(bySender.Messages))
	}
	if bySender.Messages[0].ID != legacyRec.ID || bySender.Messages[1].ID != mAliceBob.ID {
		t.Fatalf("Sender=aLiCe unexpected order: %+v", []string{bySender.Messages[0].ID, bySender.Messages[1].ID})
	}

	// Participant filter (from == p || to == p): excludes unrelated broadcasts (mCarolBcast, legacyRec).
	byParticipant := mustListMessagesPage(t, svc, ctx, MessageListOptions{Participant: "bOb", Limit: 20})
	if byParticipant.Total != 2 || len(byParticipant.Messages) != 2 {
		t.Fatalf("Participant=bOb got total=%d len=%d msgs=%+v", byParticipant.Total, len(byParticipant.Messages), byParticipant.Messages)
	}
	if byParticipant.Messages[0].ID != mBobCarol.ID || byParticipant.Messages[1].ID != mAliceBob.ID {
		t.Fatalf("Participant=bOb unexpected IDs: %s, %s", byParticipant.Messages[0].ID, byParticipant.Messages[1].ID)
	}

	// BroadcastOnly matches both Broadcast=true and legacy ToAgentID="*".
	bcasts := mustListMessagesPage(t, svc, ctx, MessageListOptions{BroadcastOnly: true, Limit: 20})
	if bcasts.Total != 2 || len(bcasts.Messages) != 2 {
		t.Fatalf("BroadcastOnly got total=%d len=%d", bcasts.Total, len(bcasts.Messages))
	}
	if bcasts.Messages[0].ID != legacyRec.ID || bcasts.Messages[1].ID != mCarolBcast.ID {
		t.Fatalf("BroadcastOnly unexpected IDs: %s, %s", bcasts.Messages[0].ID, bcasts.Messages[1].ID)
	}

	// Logical AND combinations:
	// Sender + Participant -> only Alice->Bob.
	andSP := mustListMessagesPage(t, svc, ctx, MessageListOptions{Sender: "alice", Participant: "bob", Limit: 20})
	if andSP.Total != 1 || len(andSP.Messages) != 1 || andSP.Messages[0].ID != mAliceBob.ID {
		t.Fatalf("Sender+Participant got %+v, want [%s]", andSP, mAliceBob.ID)
	}
	// Sender + BroadcastOnly -> only Alice's legacy broadcast.
	andSB := mustListMessagesPage(t, svc, ctx, MessageListOptions{Sender: "alice", BroadcastOnly: true, Limit: 20})
	if andSB.Total != 1 || len(andSB.Messages) != 1 || andSB.Messages[0].ID != legacyRec.ID {
		t.Fatalf("Sender+BroadcastOnly got %+v, want [%s]", andSB, legacyRec.ID)
	}
	// Participant + BroadcastOnly -> Carol's broadcast (Carol is sender).
	andPB := mustListMessagesPage(t, svc, ctx, MessageListOptions{Participant: "carol", BroadcastOnly: true, Limit: 20})
	if andPB.Total != 1 || len(andPB.Messages) != 1 || andPB.Messages[0].ID != mCarolBcast.ID {
		t.Fatalf("Participant+BroadcastOnly got %+v, want [%s]", andPB, mCarolBcast.ID)
	}
	// BroadcastOnly + Repo -> only tree-db/beta broadcast.
	andBR := mustListMessagesPage(t, svc, ctx, MessageListOptions{BroadcastOnly: true, Repo: "tree-db/beta", Limit: 20})
	if andBR.Total != 1 || len(andBR.Messages) != 1 || andBR.Messages[0].ID != mCarolBcast.ID {
		t.Fatalf("BroadcastOnly+Repo got %+v, want [%s]", andBR, mCarolBcast.ID)
	}

	// Per-field Query matching across all 9 fields + no cross-field false positives.
	for _, tc := range []struct {
		name   string
		query  string
		wantID string
	}{
		{"id", mAliceBob.ID[len(mAliceBob.ID)-8:], mAliceBob.ID},
		{"from_agent_id", "carol", mCarolBcast.ID},
		{"to_agent_id", "bob", mAliceBob.ID},
		{"subject", "alphasubject", mAliceBob.ID},
		{"body", "betabody", mAliceBob.ID},
		{"repo", "tree-db/beta", mCarolBcast.ID},
		{"task_ref", "issue#101", mAliceBob.ID},
		{"thread_id", "thread-ab", mAliceBob.ID},
		{"priority", "urgent", mCarolBcast.ID},
	} {
		res := mustListMessagesPage(t, svc, ctx, MessageListOptions{Query: tc.query, Limit: 20})
		found := false
		for _, m := range res.Messages {
			if m.ID == tc.wantID {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Query(%s=%q) did not match %s; got %+v", tc.name, tc.query, tc.wantID, res.Messages)
		}
	}
	// Cross-field concatenation ("AlphaSubject BetaBody") MUST NOT match.
	cross := mustListMessagesPage(t, svc, ctx, MessageListOptions{Query: "AlphaSubject BetaBody", Limit: 20})
	if cross.Total != 0 || len(cross.Messages) != 0 {
		t.Fatalf("expected cross-field query not to match, got %+v", cross)
	}

	// Pagination, offset clamping, and limit clamping.
	pNeg := mustListMessagesPage(t, svc, ctx, MessageListOptions{Offset: -5, Limit: 2})
	if pNeg.Offset != 0 || pNeg.Limit != 2 || pNeg.Total != 4 || !pNeg.HasMore || len(pNeg.Messages) != 2 {
		t.Fatalf("negative offset page = %+v", pNeg)
	}
	p2 := mustListMessagesPage(t, svc, ctx, MessageListOptions{Offset: 2, Limit: 2})
	if p2.Offset != 2 || p2.Limit != 2 || p2.Total != 4 || p2.HasMore || len(p2.Messages) != 2 {
		t.Fatalf("second page = %+v", p2)
	}
	if pNeg.Messages[0].ID == p2.Messages[0].ID || pNeg.Messages[1].ID == p2.Messages[0].ID {
		t.Fatalf("overlapping pages: p1=%v p2=%v", pNeg.Messages, p2.Messages)
	}
	pPast := mustListMessagesPage(t, svc, ctx, MessageListOptions{Offset: 10, Limit: 2})
	if pPast.Messages != nil || pPast.Total != 4 || pPast.Offset != 10 || pPast.Limit != 2 || pPast.HasMore {
		t.Fatalf("past-end page = %+v", pPast)
	}
	pClamp := mustListMessagesPage(t, svc, ctx, MessageListOptions{Limit: 999})
	if pClamp.Limit != 200 || pClamp.Total != 4 || len(pClamp.Messages) != 4 || pClamp.HasMore {
		t.Fatalf("limit>200 clamp page = %+v", pClamp)
	}
	pDef := mustListMessagesPage(t, svc, ctx, MessageListOptions{Limit: 0})
	if pDef.Limit != 50 {
		t.Fatalf("limit<=0 default = %d, want 50", pDef.Limit)
	}
}

func TestListMessagesPage_IncludeExpiredBeyondMaxMessageTTL(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	// Send an old message 45 days ago (> 30d MaxMessageTTLSec).
	oldTime := now.Add(-45 * 24 * time.Hour)
	svc.SetNowFunc(func() time.Time { return oldTime })
	oldMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "historian",
		ToAgentID:   "worker-1",
		Subject:     "Ancient incident",
		Body:        "Needle from forty-five days ago: ancient-needle-45d",
		TTLSec:      7 * 86400,
	})
	if err != nil {
		t.Fatalf("SendMessage oldMsg: %v", err)
	}

	// Send a recent active message at now - 1h so the 30d created_at index is non-empty!
	recentTime := now.Add(-time.Hour)
	svc.SetNowFunc(func() time.Time { return recentTime })
	recentMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "worker-1",
		Subject:     "Recent update",
		Body:        "Fresh active message",
	})
	if err != nil {
		t.Fatalf("SendMessage recentMsg: %v", err)
	}

	svc.SetNowFunc(func() time.Time { return now })

	// IncludeExpired=false keeps the 30d optimization and omits the expired 45d-old message.
	active := mustListMessagesPage(t, svc, ctx, MessageListOptions{IncludeExpired: false, Limit: 50})
	if active.Total != 1 || len(active.Messages) != 1 || active.Messages[0].ID != recentMsg.ID {
		t.Fatalf("IncludeExpired=false got %+v, want only [%s]", active, recentMsg.ID)
	}

	// IncludeExpired=true with SinceUnix==0 streams all docs and returns both recent and 45d-old messages.
	all := mustListMessagesPage(t, svc, ctx, MessageListOptions{IncludeExpired: true, Limit: 50})
	if all.Total != 2 || len(all.Messages) != 2 {
		t.Fatalf("IncludeExpired=true got total=%d len=%d, want 2", all.Total, len(all.Messages))
	}
	if all.Messages[0].ID != recentMsg.ID || all.Messages[1].ID != oldMsg.ID {
		t.Fatalf("IncludeExpired=true order = [%s, %s], want [%s, %s]",
			all.Messages[0].ID, all.Messages[1].ID, recentMsg.ID, oldMsg.ID)
	}

	// Text search with IncludeExpired=true finds the 45d-old message even when recent messages exist.
	searched := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		IncludeExpired: true,
		Query:          "ancient-needle-45d",
		Limit:          50,
	})
	if searched.Total != 1 || len(searched.Messages) != 1 || searched.Messages[0].ID != oldMsg.ID {
		t.Fatalf("IncludeExpired=true Query got %+v, want [%s]", searched, oldMsg.ID)
	}

	// IncludeExpired=true with SinceUnix still bounds to the requested window.
	bounded := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		IncludeExpired: true,
		SinceUnix:      now.Add(-24 * time.Hour).Unix(),
		Limit:          50,
	})
	if bounded.Total != 1 || len(bounded.Messages) != 1 || bounded.Messages[0].ID != recentMsg.ID {
		t.Fatalf("IncludeExpired=true with SinceUnix got %+v, want [%s] (old=%s)", bounded, recentMsg.ID, fmt.Sprintf("%+v", oldMsg))
	}
}

func TestListMessagesPage_IncludeExpiredIndexedPaginationAndTieBreaking(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	// Seed 12 messages spanning >45 days ago through now, including same-second tie
	// groups of sizes 4 and 3 so page boundaries cut directly through ties.
	tOld45 := now.Add(-45 * 24 * time.Hour)
	tOld35 := now.Add(-35 * 24 * time.Hour)
	tRecent := now.Add(-2 * time.Hour)
	schedule := []struct {
		ts    time.Time
		query bool
		label string
	}{
		{tOld45, true, "old45-a"},
		{tOld45, false, "old45-b"},
		{tOld45, true, "old45-c"},
		{tOld35, false, "old35-a"},
		{tOld35, true, "old35-b"},
		{tOld35, true, "old35-c"},
		{tOld35, false, "old35-d"},
		{tRecent.Add(-10 * time.Second), false, "recent-prev"},
		{tRecent, true, "recent-a"},
		{tRecent, false, "recent-b"},
		{tRecent, true, "recent-c"},
		{now.Add(-time.Minute), false, "newest"},
	}

	all := make([]MessageRecord, 0, len(schedule))
	matchedExpected := make([]MessageRecord, 0, 6)
	for i, item := range schedule {
		// Advance nanoseconds slightly inside same-second groups so IDs are distinct
		// while sharing identical CreatedAt Unix seconds.
		ts := item.ts.Add(time.Duration(i) * time.Millisecond)
		svc.SetNowFunc(func() time.Time { return ts })
		body := "body-" + item.label
		if item.query {
			body += " match-token-xyz"
		}
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "agent-a",
			ToAgentID:   "agent-b",
			Subject:     item.label,
			Body:        body,
			TTLSec:      7 * 86400,
		})
		if err != nil {
			t.Fatalf("SendMessage %d (%s): %v", i, item.label, err)
		}
		all = append(all, rec)
		if item.query {
			matchedExpected = append(matchedExpected, rec)
		}
	}
	// Also insert same-second records with varying-length IDs ("m1", "m10", "m2")
	// to prove TreeDB's native (created_at, id) key order matches (CreatedAt DESC, ID DESC).
	tVary := now.Add(-40 * 24 * time.Hour).Truncate(time.Second)
	for _, id := range []string{"m1", "m10", "m2"} {
		rec := MessageRecord{
			ID:           id,
			FromAgentID:  "agent-a",
			FromLower:    "agent-a",
			ToAgentID:    "agent-b",
			ToLower:      "agent-b",
			Priority:     "normal",
			Subject:      "vary-" + id,
			Body:         "body-" + id + " match-token-xyz",
			CreatedAt:    tVary.Unix(),
			CreatedAtISO: tVary.Format(time.RFC3339),
			ExpiresAt:    tVary.Add(7 * 24 * time.Hour).Unix(),
			ExpiresAtISO: tVary.Add(7 * 24 * time.Hour).Format(time.RFC3339),
		}
		raw, err := jsoncodec.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal %s: %v", id, err)
		}
		if _, err := svc.insertDoc(svc.msgCol, []byte(rec.ID), raw); err != nil {
			t.Fatalf("insertDoc %s: %v", id, err)
		}
		all = append(all, rec)
		matchedExpected = append(matchedExpected, rec)
	}
	svc.SetNowFunc(func() time.Time { return now })

	sortDesc := func(msgs []MessageRecord) {
		sort.Slice(msgs, func(i, j int) bool {
			if msgs[i].CreatedAt != msgs[j].CreatedAt {
				return msgs[i].CreatedAt > msgs[j].CreatedAt
			}
			return msgs[i].ID > msgs[j].ID
		})
	}
	sortDesc(all)
	sortDesc(matchedExpected)

	statsBefore := svc.IndexStats()

	// 1. Unfiltered IncludeExpired paging across limit=1, 2, 3, 5 matches full sort identically.
	for _, pageSize := range []int{1, 2, 3, 5} {
		var collected []string
		for off := 0; ; {
			pg := mustListMessagesPage(t, svc, ctx, MessageListOptions{
				IncludeExpired: true,
				Offset:         off,
				Limit:          pageSize,
			})
			if pg.Total != len(all) || pg.Offset != off || pg.Limit != pageSize {
				t.Fatalf("unfiltered limit=%d off=%d metadata=%+v want total=%d", pageSize, off, pg, len(all))
			}
			for _, m := range pg.Messages {
				collected = append(collected, m.ID)
			}
			wantMore := off+len(pg.Messages) < len(all)
			if pg.HasMore != wantMore {
				t.Fatalf("unfiltered limit=%d off=%d hasMore=%v want %v", pageSize, off, pg.HasMore, wantMore)
			}
			if !pg.HasMore {
				break
			}
			off += len(pg.Messages)
		}
		if len(collected) != len(all) {
			t.Fatalf("unfiltered limit=%d collected %d want %d", pageSize, len(collected), len(all))
		}
		for i := range all {
			if collected[i] != all[i].ID {
				t.Fatalf("unfiltered limit=%d idx=%d got %s want %s", pageSize, i, collected[i], all[i].ID)
			}
		}
	}

	// Past-end offset on unfiltered IncludeExpired returns empty page with exact Total.
	past := mustListMessagesPage(t, svc, ctx, MessageListOptions{IncludeExpired: true, Offset: len(all) + 3, Limit: 2})
	if past.Messages != nil || past.Total != len(all) || past.HasMore {
		t.Fatalf("unfiltered past-end = %+v, want nil messages & total=%d", past, len(all))
	}

	// 2. Post-filtered Query + IncludeExpired streams bounded pages matching full sort identically.
	for _, pageSize := range []int{1, 2, 4} {
		var collected []string
		for off := 0; ; {
			pg := mustListMessagesPage(t, svc, ctx, MessageListOptions{
				IncludeExpired: true,
				Query:          "match-token-xyz",
				Offset:         off,
				Limit:          pageSize,
			})
			if pg.Total != len(matchedExpected) || pg.Offset != off || pg.Limit != pageSize {
				t.Fatalf("filtered limit=%d off=%d metadata=%+v want total=%d", pageSize, off, pg, len(matchedExpected))
			}
			for _, m := range pg.Messages {
				collected = append(collected, m.ID)
			}
			if !pg.HasMore {
				break
			}
			off += len(pg.Messages)
		}
		if len(collected) != len(matchedExpected) {
			t.Fatalf("filtered limit=%d collected %d want %d", pageSize, len(collected), len(matchedExpected))
		}
		for i := range matchedExpected {
			if collected[i] != matchedExpected[i].ID {
				t.Fatalf("filtered limit=%d idx=%d got %s want %s", pageSize, i, collected[i], matchedExpected[i].ID)
			}
		}
	}

	// Confirm all unfiltered & query IncludeExpired calls used the created_at index (zero full scans).
	statsAfter := svc.IndexStats()
	if statsAfter.FullScanQueries != statsBefore.FullScanQueries {
		t.Fatalf("expected zero full scans for indexed IncludeExpired paging, delta=%d",
			statsAfter.FullScanQueries-statsBefore.FullScanQueries)
	}
	if statsAfter.PerIndexHits[ColAgentMessages+".created_at"] <= statsBefore.PerIndexHits[ColAgentMessages+".created_at"] {
		t.Fatalf("expected created_at index hits to increase, before=%d after=%d",
			statsBefore.PerIndexHits[ColAgentMessages+".created_at"], statsAfter.PerIndexHits[ColAgentMessages+".created_at"])
	}
}

func TestListMessagesPage_SkipsMalformedRecordsAtBothEnds(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	// Insert corrupt/unreadable records bookending valid messages (oldest and newest)
	// directly in msgCol with valid created_at values so they appear at both ends
	// of the created_at index range.
	oldestBadTS := now.Add(-60 * 24 * time.Hour).Unix()
	if _, err := svc.insertDoc(svc.msgCol, []byte("msg_bad_oldest"), []byte(fmt.Sprintf(`{"id":"msg_bad_oldest","created_at":%d,"ack_count":"not-an-int"}`, oldestBadTS))); err != nil {
		t.Fatalf("insert oldest corrupt doc: %v", err)
	}

	svc.SetNowFunc(func() time.Time { return now.Add(-45 * 24 * time.Hour) })
	m1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Subject:     "valid-1",
		Body:        "older valid message",
		TTLSec:      7 * 86400,
	})
	if err != nil {
		t.Fatalf("SendMessage m1: %v", err)
	}

	svc.SetNowFunc(func() time.Time { return now.Add(-2 * time.Hour) })
	m2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Subject:     "valid-2",
		Body:        "newer valid message",
	})
	if err != nil {
		t.Fatalf("SendMessage m2: %v", err)
	}

	newestBadTS := now.Add(-time.Minute).Unix()
	if _, err := svc.insertDoc(svc.msgCol, []byte("msg_bad_newest"), []byte(fmt.Sprintf(`{"id":"msg_bad_newest","created_at":%d,"ack_count":"not-an-int"}`, newestBadTS))); err != nil {
		t.Fatalf("insert newest corrupt doc: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return now })

	// Best-effort ListMessages skips malformed records at both ends cleanly.
	best := svc.ListMessages(ctx, MessageListOptions{IncludeExpired: true, Limit: 10})
	if len(best) != 2 || best[0].ID != m2.ID || best[1].ID != m1.ID {
		t.Fatalf("best-effort ListMessages = %+v, want [%s %s]", best, m2.ID, m1.ID)
	}
	bestP0, err := svc.listMessagesPage(ctx, MessageListOptions{IncludeExpired: true, Offset: 0, Limit: 1}, false)
	if err != nil || bestP0.Total != 2 || len(bestP0.Messages) != 1 || bestP0.Messages[0].ID != m2.ID || !bestP0.HasMore {
		t.Fatalf("best-effort offset=0 = %+v err=%v, want [%s] total=2 hasMore=true", bestP0, err, m2.ID)
	}
	bestP1, err := svc.listMessagesPage(ctx, MessageListOptions{IncludeExpired: true, Offset: 1, Limit: 1}, false)
	if err != nil || bestP1.Total != 2 || len(bestP1.Messages) != 1 || bestP1.Messages[0].ID != m1.ID || bestP1.HasMore {
		t.Fatalf("best-effort offset=1 = %+v err=%v, want [%s] total=2 hasMore=false", bestP1, err, m1.ID)
	}
	bestP2, err := svc.listMessagesPage(ctx, MessageListOptions{IncludeExpired: true, Offset: 2, Limit: 1}, false)
	if err != nil || bestP2.Total != 2 || len(bestP2.Messages) != 0 || bestP2.HasMore {
		t.Fatalf("best-effort offset=2 = %+v err=%v, want empty total=2 hasMore=false", bestP2, err)
	}

	// Strict ListMessagesPage propagates decode errors with the offending document ID.
	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{IncludeExpired: true, Offset: 0, Limit: 10}); err == nil || !strings.Contains(err.Error(), "msg_bad_") {
		t.Fatalf("strict ListMessagesPage expected decode error with doc ID, got %v", err)
	}
}

func TestListMessagesPage_ContextCancellationAndStorageError(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open treedb: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	svc, err := OpenOnManager(mgr, func() error {
		if err := mgr.FlushAll(); err != nil {
			return err
		}
		return backend.Checkpoint()
	}, false)
	if err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("OpenOnManager: %v", err)
	}
	closedBackend := false
	defer func() {
		if !closedBackend {
			_ = mgr.Close()
			_ = closeFn()
		}
	}()

	ctx := context.Background()
	if _, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Subject:     "seed",
		Body:        "hello",
	}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// 1. Pre-canceled context returns context.Canceled (never a partial empty page).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.ListMessagesPage(canceledCtx, MessageListOptions{IncludeExpired: true, Limit: 10}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ListMessagesPage err = %v, want context.Canceled", err)
	}

	// 2. Deadline-exceeded context returns context.DeadlineExceeded.
	expiredCtx, expireCancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer expireCancel()
	if _, err := svc.ListMessagesPage(expiredCtx, MessageListOptions{IncludeExpired: true, Limit: 10}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline ListMessagesPage err = %v, want context.DeadlineExceeded", err)
	}

	// 3. Storage failure on underlying closed DB propagates an error across both
	//    the created_at streaming path and narrowed-index path (never returns nil err).
	_ = mgr.Close()
	_ = closeFn()
	closedBackend = true

	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{IncludeExpired: true, Limit: 10}); err == nil {
		t.Fatalf("expected storage error on closed backend for IncludeExpired streaming path, got nil")
	}
	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{Sender: "alice", Limit: 10}); err == nil {
		t.Fatalf("expected storage error on closed backend for Sender indexed path, got nil")
	}
}

func TestListMessagesPage_CreatedAtSingleSnapshotConsistency(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open treedb: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	flushFn := func() error {
		if err := mgr.FlushAll(); err != nil {
			return err
		}
		return backend.Checkpoint()
	}
	svcReader, err := OpenOnManager(mgr, flushFn, false)
	if err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("OpenOnManager reader: %v", err)
	}
	svcWriter, err := OpenOnManager(mgr, flushFn, false)
	if err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("OpenOnManager writer: %v", err)
	}
	defer func() {
		_ = mgr.Close()
		_ = closeFn()
	}()

	if !doccodec.IsTemplateV1(svcReader.msgCol) {
		t.Fatalf("expected msgCol to use DocumentFormatTemplateV1")
	}

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	var seeded []MessageRecord
	for i := 1; i <= 4; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		svcWriter.SetNowFunc(func() time.Time { return ts })
		rec, err := svcWriter.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Subject:     fmt.Sprintf("msg-%d", i),
			Body:        fmt.Sprintf("body-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		seeded = append(seeded, rec)
	}
	svcReader.SetNowFunc(func() time.Time { return base.Add(10 * time.Second) })

	// Inject two concurrent writes from a second Service on the same CollectionManager
	// (including a new TemplateV1 field shape) strictly between Pass 1 (count) and
	// Pass 2 (collect). Both passes share one pinned CollectionReadView snapshot,
	// so the page must reflect the 4-message snapshot consistently.
	var injected []MessageRecord
	hookFired := false
	svcReader.testAfterCreatedAtCountHook = func() {
		hookFired = true
		for i := 5; i <= 6; i++ {
			ts := base.Add(time.Duration(i) * time.Second)
			svcWriter.SetNowFunc(func() time.Time { return ts })
			rec, err := svcWriter.SendMessage(ctx, SendMessageInput{
				FromAgentID: "carol",
				ToAgentID:   "bob",
				Priority:    "high",
				Repo:        "tree-db/treedb-repo-mcp",
				TaskRef:     fmt.Sprintf("#%d", i),
				ThreadID:    seeded[0].ID,
				Subject:     fmt.Sprintf("late-%d", i),
				Body:        fmt.Sprintf("late-body-%d", i),
			})
			if err != nil {
				t.Errorf("concurrent SendMessage %d: %v", i, err)
				return
			}
			injected = append(injected, rec)
		}
	}

	// Offset > 0 executes Pass 2 after testAfterCreatedAtCountHook; both passes
	// share one pinned CollectionReadView snapshot so the page reflects the
	// 4-message snapshot consistently (offset=1, limit=2 -> [seeded[2], seeded[1]]).
	pg := mustListMessagesPage(t, svcReader, ctx, MessageListOptions{
		IncludeExpired: true,
		Offset:         1,
		Limit:          2,
	})
	if !hookFired {
		t.Fatalf("expected testAfterCreatedAtCountHook to run between count and collect passes")
	}
	if len(injected) != 2 {
		t.Fatalf("expected 2 concurrent messages written during scan, got %d", len(injected))
	}
	if pg.Total != 4 || pg.Offset != 1 || !pg.HasMore || len(pg.Messages) != 2 ||
		pg.Messages[0].ID != seeded[2].ID || pg.Messages[1].ID != seeded[1].ID {
		t.Fatalf("single-snapshot page = %+v, want total=4 offset=1 hasMore=true [%s, %s]", pg, seeded[2].ID, seeded[1].ID)
	}

	// Next read opens a fresh CollectionReadView and observes all 6 messages (including new TemplateV1 shapes).
	svcReader.testAfterCreatedAtCountHook = nil
	pgAfter := mustListMessagesPage(t, svcReader, ctx, MessageListOptions{
		IncludeExpired: true,
		Offset:         0,
		Limit:          2,
	})
	if pgAfter.Total != 6 || !pgAfter.HasMore || len(pgAfter.Messages) != 2 ||
		pgAfter.Messages[0].ID != injected[1].ID || pgAfter.Messages[1].ID != injected[0].ID {
		t.Fatalf("post-write page = %+v, want total=6 hasMore=true [%s, %s]", pgAfter, injected[1].ID, injected[0].ID)
	}
}

func TestListMessages_BestEffortVsStrictReadError(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	svc.SetNowFunc(func() time.Time { return base.Add(1 * time.Second) })
	m1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Subject:     "unreadable-row",
		Body:        "first",
	})
	if err != nil {
		t.Fatalf("SendMessage m1: %v", err)
	}

	svc.SetNowFunc(func() time.Time { return base.Add(2 * time.Second) })
	m2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Subject:     "readable-row",
		Body:        "second",
	})
	if err != nil {
		t.Fatalf("SendMessage m2: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(10 * time.Second) })

	simErr := errors.New("simulated row read error")
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == m1.ID {
			return simErr
		}
		return nil
	}

	// 1. created_at streaming path: ListMessagesPage fails strictly; ListMessages skips unreadable row.
	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{IncludeExpired: true, Limit: 10}); !errors.Is(err, simErr) {
		t.Fatalf("streaming ListMessagesPage err = %v, want %v", err, simErr)
	}
	streamMsgs := svc.ListMessages(ctx, MessageListOptions{IncludeExpired: true, Limit: 10})
	if len(streamMsgs) != 1 || streamMsgs[0].ID != m2.ID {
		t.Fatalf("streaming ListMessages = %+v, want [%s]", streamMsgs, m2.ID)
	}

	// 2. narrowed secondary-index path: ListMessagesPage fails strictly; ListMessages skips unreadable row.
	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{Sender: "alice", Limit: 10}); !errors.Is(err, simErr) {
		t.Fatalf("indexed ListMessagesPage err = %v, want %v", err, simErr)
	}
	idxMsgs := svc.ListMessages(ctx, MessageListOptions{Sender: "alice", Limit: 10})
	if len(idxMsgs) != 1 || idxMsgs[0].ID != m2.ID {
		t.Fatalf("indexed ListMessages = %+v, want [%s]", idxMsgs, m2.ID)
	}

	// 3. TemplateV1 materialization error on created_at streaming path:
	// strict ListMessagesPage returns the materialization error; legacy ListMessages skips best-effort.
	svc.testReadMessageErr = nil
	svc.testCorruptTemplatePayload = func(id []byte) bool {
		return string(id) == m1.ID
	}
	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{IncludeExpired: true, Limit: 10}); err == nil {
		t.Fatalf("streaming ListMessagesPage with corrupt TemplateV1 payload succeeded, want error")
	}
	matSkipMsgs := svc.ListMessages(ctx, MessageListOptions{IncludeExpired: true, Limit: 10})
	if len(matSkipMsgs) != 1 || matSkipMsgs[0].ID != m2.ID {
		t.Fatalf("streaming ListMessages with corrupt TemplateV1 payload = %+v, want [%s]", matSkipMsgs, m2.ID)
	}
	svc.testCorruptTemplatePayload = nil

	// Clearing the read failure restores both rows on both APIs.
	fullPage := mustListMessagesPage(t, svc, ctx, MessageListOptions{IncludeExpired: true, Limit: 10})
	if fullPage.Total != 2 || len(fullPage.Messages) != 2 || fullPage.Messages[0].ID != m2.ID || fullPage.Messages[1].ID != m1.ID {
		t.Fatalf("restored ListMessagesPage = %+v, want [%s, %s]", fullPage, m2.ID, m1.ID)
	}
}

func TestListMessagesPage_CreatedAtOffsetZeroSinglePassRing(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	var msgs []MessageRecord
	for i := 1; i <= 5; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Subject:     fmt.Sprintf("ring-%d", i),
			Body:        fmt.Sprintf("body-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		msgs = append(msgs, rec)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(10 * time.Second) })

	reads := 0
	svc.testReadMessageErr = func([]byte) error {
		reads++
		return nil
	}
	defer func() { svc.testReadMessageErr = nil }()

	// Ring wraparound (total=5 > limit=3): must read each row strictly once.
	reads = 0
	pgWrap := mustListMessagesPage(t, svc, ctx, MessageListOptions{IncludeExpired: true, Offset: 0, Limit: 3})
	if reads != 5 {
		t.Fatalf("offset=0 limit=3 performed %d row reads, want 5 (single pass)", reads)
	}
	if pgWrap.Total != 5 || !pgWrap.HasMore || len(pgWrap.Messages) != 3 ||
		pgWrap.Messages[0].ID != msgs[4].ID || pgWrap.Messages[1].ID != msgs[3].ID || pgWrap.Messages[2].ID != msgs[2].ID {
		t.Fatalf("offset=0 limit=3 page = %+v, want [m5 m4 m3] total=5 hasMore=true", pgWrap)
	}

	// Exact fill (total=5 == limit=5): single pass, hasMore=false.
	reads = 0
	pgExact := mustListMessagesPage(t, svc, ctx, MessageListOptions{IncludeExpired: true, Offset: 0, Limit: 5})
	if reads != 5 {
		t.Fatalf("offset=0 limit=5 performed %d row reads, want 5 (single pass)", reads)
	}
	if pgExact.Total != 5 || pgExact.HasMore || len(pgExact.Messages) != 5 ||
		pgExact.Messages[0].ID != msgs[4].ID || pgExact.Messages[4].ID != msgs[0].ID {
		t.Fatalf("offset=0 limit=5 page = %+v, want [m5..m1] total=5 hasMore=false", pgExact)
	}

	// Partial ring (total=5 < limit=10): single pass, hasMore=false.
	reads = 0
	pgPartial := mustListMessagesPage(t, svc, ctx, MessageListOptions{IncludeExpired: true, Offset: 0, Limit: 10})
	if reads != 5 {
		t.Fatalf("offset=0 limit=10 performed %d row reads, want 5 (single pass)", reads)
	}
	if pgPartial.Total != 5 || pgPartial.HasMore || len(pgPartial.Messages) != 5 ||
		pgPartial.Messages[0].ID != msgs[4].ID || pgPartial.Messages[4].ID != msgs[0].ID {
		t.Fatalf("offset=0 limit=10 page = %+v, want [m5..m1] total=5 hasMore=false", pgPartial)
	}

	// Offset > 0 continues cleanly from Pass 2 with exact alignment against the ring page.
	pgPage2 := mustListMessagesPage(t, svc, ctx, MessageListOptions{IncludeExpired: true, Offset: 3, Limit: 3})
	if pgPage2.Total != 5 || pgPage2.HasMore || len(pgPage2.Messages) != 2 ||
		pgPage2.Messages[0].ID != msgs[1].ID || pgPage2.Messages[1].ID != msgs[0].ID {
		t.Fatalf("offset=3 limit=3 page = %+v, want [m2 m1] total=5 hasMore=false", pgPage2)
	}
}

func TestListMessagesPage_CancelOnFinalRecordRead(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	var msgs []MessageRecord
	for i := 1; i <= 4; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(context.Background(), SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/alpha",
			Subject:     fmt.Sprintf("cancel-%d", i),
			Body:        fmt.Sprintf("body-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		msgs = append(msgs, rec)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(10 * time.Second) })

	// 1. Selective index path: cancel ctx during the final record read.
	ctx0, cancel0 := context.WithCancel(context.Background())
	readCount := 0
	svc.testReadMessageErr = func(id []byte) error {
		readCount++
		if readCount == 4 {
			cancel0()
		}
		return nil
	}
	if _, err := svc.ListMessagesPage(ctx0, MessageListOptions{
		Sender:         "alice",
		Repo:           "tree-db/alpha",
		IncludeExpired: true,
		Offset:         0,
		Limit:          2,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("selective index cancel during final record read err = %v, want context.Canceled", err)
	}

	// 2. Streaming created_at path (offset == 0): cancel ctx during the final record read of Pass 1.
	ctx1, cancel1 := context.WithCancel(context.Background())
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == msgs[3].ID {
			cancel1()
		}
		return nil
	}
	if _, err := svc.ListMessagesPage(ctx1, MessageListOptions{
		IncludeExpired: true,
		Offset:         0,
		Limit:          2,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("offset=0 cancel during final record read err = %v, want context.Canceled", err)
	}

	// 3. Streaming created_at path (offset > 0): cancel ctx during the final collected record read of Pass 2.
	ctx2, cancel2 := context.WithCancel(context.Background())
	reads := 0
	svc.testReadMessageErr = func(id []byte) error {
		reads++
		// Pass 1 reads all 4 rows; Pass 2 reads rows 1..3 (stops at wantEnd=3, msgs[2]).
		if reads > 4 && string(id) == msgs[2].ID {
			cancel2()
		}
		return nil
	}
	if _, err := svc.ListMessagesPage(ctx2, MessageListOptions{
		IncludeExpired: true,
		Offset:         1,
		Limit:          2,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("offset=1 cancel during final Pass 2 read err = %v, want context.Canceled", err)
	}
	svc.testReadMessageErr = nil
}

func TestListMessagesPage_SelectiveThreadIndexAndCapFallback(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	// Seed 40 unrelated archive messages across other threads/repos.
	for i := 1; i <= 40; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "noise-agent",
			ToAgentID:   "bob",
			Repo:        "tree-db/other",
			Subject:     fmt.Sprintf("noise-%d", i),
			Body:        "noise-body",
		}); err != nil {
			t.Fatalf("SendMessage noise %d: %v", i, err)
		}
	}

	svc.SetNowFunc(func() time.Time { return base.Add(50 * time.Second) })
	root, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Repo:        "tree-db/alpha",
		Subject:     "root",
		Body:        "root-body",
	})
	if err != nil {
		t.Fatalf("SendMessage root: %v", err)
	}

	var replies []MessageRecord
	for i := 1; i <= 5; i++ {
		ts := base.Add(time.Duration(50+i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/alpha",
			ThreadID:    root.ID,
			Subject:     fmt.Sprintf("reply-%d", i),
			Body:        fmt.Sprintf("reply-body-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage reply %d: %v", i, err)
		}
		replies = append(replies, rec)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(100 * time.Second) })

	reads := 0
	svc.testReadMessageErr = func([]byte) error {
		reads++
		return nil
	}
	defer func() {
		svc.testReadMessageErr = nil
		svc.testMaxIndexedCandidates = 0
	}()

	// 1. Selective thread_lower index path reads ONLY the 6 thread rows (never the 40 archive rows),
	// promotes root losslessly, and clones the returned page so cap <= limit.
	statsBefore := svc.IndexStats()
	p0 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       root.ID,
		IncludeExpired: true,
		PreserveRoot:   true,
		Offset:         0,
		Limit:          3,
	})
	if reads != 6 {
		t.Fatalf("selective thread lookup performed %d reads, want 6 (must not scan 40 unrelated rows)", reads)
	}
	statsAfter := svc.IndexStats()
	if statsAfter.PerIndexHits[ColAgentMessages+".thread_lower"] <= statsBefore.PerIndexHits[ColAgentMessages+".thread_lower"] {
		t.Fatalf("expected thread_lower index hit to increment, before=%+v after=%+v", statsBefore.PerIndexHits, statsAfter.PerIndexHits)
	}
	if p0.Total != 6 || !p0.HasMore || len(p0.Messages) != 3 || cap(p0.Messages) > 3 ||
		p0.Messages[0].ID != root.ID || p0.Messages[1].ID != replies[4].ID || p0.Messages[2].ID != replies[3].ID {
		t.Fatalf("selective PreserveRoot p0 = %+v (cap=%d), want [root r5 r4] total=6 hasMore=true cap<=3", p0, cap(p0.Messages))
	}

	// Page 1 on selective path delivers [r3 r2 r1] without duplicating root.
	reads = 0
	p1 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       root.ID,
		IncludeExpired: true,
		PreserveRoot:   true,
		Offset:         3,
		Limit:          3,
	})
	if reads != 6 {
		t.Fatalf("selective thread page 1 performed %d reads, want 6", reads)
	}
	if p1.Total != 6 || p1.HasMore || len(p1.Messages) != 3 || cap(p1.Messages) > 3 ||
		p1.Messages[0].ID != replies[2].ID || p1.Messages[1].ID != replies[1].ID || p1.Messages[2].ID != replies[0].ID {
		t.Fatalf("selective PreserveRoot p1 = %+v (cap=%d), want [r3 r2 r1] total=6 hasMore=false cap<=3", p1, cap(p1.Messages))
	}

	// 2. When a thread exceeds maxCandidates and no narrower selector fits, the
	// streaming K-way intersection stays proportional to the thread (6 reads at
	// offset=0 and 6 reads at offset=3 via bounded top-K selection) without
	// scanning the 40 unrelated archive rows.
	svc.testMaxIndexedCandidates = 3
	reads = 0
	f0 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       root.ID,
		IncludeExpired: true,
		PreserveRoot:   true,
		Offset:         0,
		Limit:          3,
	})
	if reads != 6 {
		t.Fatalf("large-thread offset=0 performed %d reads, want 6 (must stay scoped to thread)", reads)
	}
	if f0.Total != 6 || !f0.HasMore || len(f0.Messages) != 3 || cap(f0.Messages) > 3 ||
		f0.Messages[0].ID != root.ID || f0.Messages[1].ID != replies[4].ID || f0.Messages[2].ID != replies[3].ID {
		t.Fatalf("large-thread p0 = %+v (cap=%d), want [root r5 r4] total=6 hasMore=true cap<=3", f0, cap(f0.Messages))
	}
	reads = 0
	f1 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       root.ID,
		IncludeExpired: true,
		PreserveRoot:   true,
		Offset:         3,
		Limit:          3,
	})
	if reads != 6 {
		t.Fatalf("large-thread offset=3 performed %d reads, want 6 (single-pass bounded top-K selection)", reads)
	}
	if f1.Total != 6 || f1.HasMore || len(f1.Messages) != 3 || cap(f1.Messages) > 3 ||
		f1.Messages[0].ID != replies[2].ID || f1.Messages[1].ID != replies[1].ID || f1.Messages[2].ID != replies[0].ID {
		t.Fatalf("large-thread p1 = %+v (cap=%d), want [r3 r2 r1] total=6 hasMore=false cap<=3", f1, cap(f1.Messages))
	}

	// 3. Broad non-thread selector exceeding maxCandidates uses an index-only
	// allowlist + bounded O(limit) created_at streaming so unrelated rows are never read.
	reads = 0
	broad0 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Sender:         "noise-agent",
		IncludeExpired: true,
		Offset:         0,
		Limit:          3,
	})
	if reads != 40 {
		t.Fatalf("broad-sender fallback offset=0 performed %d reads, want 40 (allowlist-scoped created_at ring)", reads)
	}
	if broad0.Total != 40 || !broad0.HasMore || len(broad0.Messages) != 3 || cap(broad0.Messages) > 3 {
		t.Fatalf("broad-sender fallback page = %+v (cap=%d), want total=40 hasMore=true len=3 cap<=3", broad0, cap(broad0.Messages))
	}
}

func TestListMessagesPage_IntersectsIndexedSelectorsBeforeRowRead(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	svc.SetNowFunc(func() time.Time { return base.Add(1 * time.Second) })
	mAlpha, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Repo:        "tree-db/alpha",
		ThreadID:    "shared-thread",
		Subject:     "alpha-msg",
		Body:        "alpha-body",
	})
	if err != nil {
		t.Fatalf("SendMessage mAlpha: %v", err)
	}

	svc.SetNowFunc(func() time.Time { return base.Add(2 * time.Second) })
	mBeta, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Repo:        "tree-db/beta",
		ThreadID:    "shared-thread",
		Subject:     "beta-msg",
		Body:        "beta-body",
	})
	if err != nil {
		t.Fatalf("SendMessage mBeta: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(10 * time.Second) })

	// Inject a fatal row-read error on mBeta (which is in shared-thread but outside tree-db/alpha).
	simErr := errors.New("corrupt beta row")
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == mBeta.ID {
			return simErr
		}
		return nil
	}
	defer func() { svc.testReadMessageErr = nil }()

	// Intersecting thread_lower with repo_lower on the pinned view must exclude mBeta
	// before readAndMatch is ever invoked, so the query succeeds with [mAlpha].
	pg := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       "shared-thread",
		Repo:           "tree-db/alpha",
		IncludeExpired: true,
		Limit:          10,
	})
	if pg.Total != 1 || len(pg.Messages) != 1 || pg.Messages[0].ID != mAlpha.ID {
		t.Fatalf("intersected page = %+v, want [%s]", pg, mAlpha.ID)
	}
}

func TestListMessagesPage_AppliesTimeWindowBeforeReadingIndexedCandidates(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	sendAt := func(sec int, from, thread, subject string) MessageRecord {
		svc.SetNowFunc(func() time.Time { return base.Add(time.Duration(sec) * time.Second) })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: from,
			ToAgentID:   "bob",
			Repo:        "tree-db/alpha",
			ThreadID:    thread,
			Subject:     subject,
			Body:        subject + "-body",
		})
		if err != nil {
			t.Fatalf("SendMessage %s: %v", subject, err)
		}
		return rec
	}

	// Unreadable row just 1 second BEFORE SinceUnix (base + 11s).
	oldCorrupt := sendAt(10, "alice", "t-window", "too-old")
	atBound := sendAt(11, "alice", "t-window", "exact-bound")
	m2 := sendAt(12, "alice", "t-window", "in-window-2")
	m3 := sendAt(13, "alice", "t-window", "in-window-3")
	m4 := sendAt(14, "alice", "t-window", "in-window-4")
	// Unrelated archive row inside the window to ensure unrelated rows are skipped too.
	_ = sendAt(15, "noise", "other-thread", "noise")
	svc.SetNowFunc(func() time.Time { return base.Add(30 * time.Second) })

	simErr := errors.New("corrupt out-of-window row")
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == oldCorrupt.ID {
			return simErr
		}
		return nil
	}
	rangeScans := 0
	svc.testOnCreatedAtRangeScan = func() {
		rangeScans++
	}
	defer func() {
		svc.testReadMessageErr = nil
		svc.testOnCreatedAtRangeScan = nil
		svc.testMaxIndexedCandidates = 0
	}()

	since := base.Add(11 * time.Second).Unix()
	wantIDs := []string{m4.ID, m3.ID, m2.ID, atBound.ID}

	// 1. Bounded selective sender path excludes oldCorrupt before fetch, keeps exact lower bound,
	// and avoids fleet-wide created_at range scans (candidate-local timestamp lookup only).
	rangeScans = 0
	pgSender := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Sender:         "alice",
		SinceUnix:      since,
		IncludeExpired: true,
		Limit:          10,
	})
	if rangeScans != 0 {
		t.Fatalf("bounded sender query performed %d fleet-wide created_at range scans, want 0", rangeScans)
	}
	if pgSender.Total != 4 || len(pgSender.Messages) != 4 {
		t.Fatalf("bounded sender page = %+v, want 4 in-window rows", pgSender)
	}
	for i, want := range wantIDs {
		if pgSender.Messages[i].ID != want {
			t.Fatalf("bounded sender[%d] = %s, want %s", i, pgSender.Messages[i].ID, want)
		}
	}

	// 2. Bounded selective thread path excludes oldCorrupt before fetch, keeps exact lower bound,
	// and avoids fleet-wide created_at range scans even with synthetic thread ID.
	rangeScans = 0
	pgThread := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       "t-window",
		SinceUnix:      since,
		IncludeExpired: true,
		Limit:          10,
	})
	if rangeScans != 0 {
		t.Fatalf("bounded thread query performed %d fleet-wide created_at range scans, want 0", rangeScans)
	}
	if pgThread.Total != 4 || len(pgThread.Messages) != 4 || pgThread.Messages[3].ID != atBound.ID {
		t.Fatalf("bounded thread page = %+v, want 4 in-window rows ending with %s", pgThread, atBound.ID)
	}

	// 3. Oversized-thread fallback (forced cap = 2) ALSO excludes oldCorrupt before fetch
	// across offset=0 and offset=2 without scanning the fleet-wide created_at index.
	svc.testMaxIndexedCandidates = 2
	rangeScans = 0
	pgOver0 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       "t-window",
		SinceUnix:      since,
		IncludeExpired: true,
		Offset:         0,
		Limit:          2,
	})
	if rangeScans != 0 {
		t.Fatalf("oversized thread offset=0 performed %d fleet-wide created_at range scans, want 0", rangeScans)
	}
	if pgOver0.Total != 4 || !pgOver0.HasMore || len(pgOver0.Messages) != 2 ||
		pgOver0.Messages[0].ID != m4.ID || pgOver0.Messages[1].ID != m3.ID {
		t.Fatalf("oversized thread offset=0 = %+v, want [%s %s] total=4", pgOver0, m4.ID, m3.ID)
	}
	rangeScans = 0
	pgOver1 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       "t-window",
		SinceUnix:      since,
		IncludeExpired: true,
		Offset:         2,
		Limit:          2,
	})
	if rangeScans != 0 {
		t.Fatalf("oversized thread offset=2 performed %d fleet-wide created_at range scans, want 0", rangeScans)
	}
	if pgOver1.Total != 4 || pgOver1.HasMore || len(pgOver1.Messages) != 2 ||
		pgOver1.Messages[0].ID != m2.ID || pgOver1.Messages[1].ID != atBound.ID {
		t.Fatalf("oversized thread offset=2 = %+v, want [%s %s] total=4", pgOver1, m2.ID, atBound.ID)
	}
}

func TestListMessagesPage_ScopesBroadRepoAndOversizedThreadFallbacksBeforeRowRead(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	svc.SetRepoCanonicalizer(func(raw string) string {
		if strings.EqualFold(strings.TrimSpace(raw), "legacy/alpha") {
			return "tree-db/alpha"
		}
		return raw
	})
	svc.SetRepoAliasesResolver(func(raw string) []string {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "tree-db/alpha", "legacy/alpha":
			return []string{"tree-db/alpha", "legacy/alpha"}
		default:
			return nil
		}
	})

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	send := func(sec int, repo, thread, subject string) MessageRecord {
		svc.SetNowFunc(func() time.Time { return base.Add(time.Duration(sec) * time.Second) })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        repo,
			ThreadID:    thread,
			Subject:     subject,
			Body:        subject + "-body",
		})
		if err != nil {
			t.Fatalf("SendMessage %s: %v", subject, err)
		}
		return rec
	}

	// Alias-expanded repo rows (exceeding forced candidate cap = 2).
	a1 := send(10, "legacy/alpha", "shared-thread", "alpha-old-thread")
	a2 := send(12, "tree-db/alpha", "shared-thread", "alpha-new-thread")
	a3 := send(13, "legacy/alpha", "other-alpha-thread", "alpha-other-1")
	a4 := send(14, "tree-db/alpha", "other-alpha-thread", "alpha-other-2")
	// Unrelated repository rows (both inside shared-thread and outside it) — both corrupt!
	corruptBetaThread := send(15, "tree-db/beta", "shared-thread", "beta-corrupt-thread")
	corruptBetaOther := send(16, "tree-db/beta", "beta-only", "beta-corrupt-other")
	svc.SetNowFunc(func() time.Time { return base.Add(30 * time.Second) })

	simErr := errors.New("corrupt unrelated repo row")
	svc.testReadMessageErr = func(id []byte) error {
		switch string(id) {
		case corruptBetaThread.ID, corruptBetaOther.ID:
			return simErr
		}
		return nil
	}
	svc.testMaxIndexedCandidates = 2
	defer func() {
		svc.testReadMessageErr = nil
		svc.testMaxIndexedCandidates = 0
	}()

	// 1. Broad alias-expanded repo filter exceeding cap must skip unrelated beta rows before fetch (offset=0 and offset=2).
	pgRepo0 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/alpha",
		IncludeExpired: true,
		Offset:         0,
		Limit:          2,
	})
	if pgRepo0.Total != 4 || !pgRepo0.HasMore || len(pgRepo0.Messages) != 2 ||
		pgRepo0.Messages[0].ID != a4.ID || pgRepo0.Messages[1].ID != a3.ID {
		t.Fatalf("broad repo offset=0 = %+v, want [%s %s] total=4", pgRepo0, a4.ID, a3.ID)
	}
	pgRepo1 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/alpha",
		IncludeExpired: true,
		Offset:         2,
		Limit:          2,
	})
	if pgRepo1.Total != 4 || pgRepo1.HasMore || len(pgRepo1.Messages) != 2 ||
		pgRepo1.Messages[0].ID != a2.ID || pgRepo1.Messages[1].ID != a1.ID {
		t.Fatalf("broad repo offset=2 = %+v, want [%s %s] total=4", pgRepo1, a2.ID, a1.ID)
	}

	// 2. Oversized thread (3 rows > cap=2) + repo filter with unbounded time skips corrupt beta row in shared-thread.
	pgThreadUnbounded := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       "shared-thread",
		Repo:           "tree-db/alpha",
		IncludeExpired: true,
		Offset:         0,
		Limit:          5,
	})
	if pgThreadUnbounded.Total != 2 || pgThreadUnbounded.HasMore || len(pgThreadUnbounded.Messages) != 2 ||
		pgThreadUnbounded.Messages[0].ID != a2.ID || pgThreadUnbounded.Messages[1].ID != a1.ID {
		t.Fatalf("oversized thread+repo unbounded = %+v, want [%s %s] total=2", pgThreadUnbounded, a2.ID, a1.ID)
	}

	// 3. Oversized thread + repo filter + SinceUnix excludes both corrupt beta rows and out-of-window alpha row.
	svc.testReadMessageErr = func(id []byte) error {
		switch string(id) {
		case corruptBetaThread.ID, corruptBetaOther.ID, a1.ID:
			return simErr
		}
		return nil
	}
	pgThreadBounded := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       "shared-thread",
		Repo:           "tree-db/alpha",
		SinceUnix:      base.Add(12 * time.Second).Unix(),
		IncludeExpired: true,
		Limit:          5,
	})
	if pgThreadBounded.Total != 1 || pgThreadBounded.HasMore || len(pgThreadBounded.Messages) != 1 ||
		pgThreadBounded.Messages[0].ID != a2.ID {
		t.Fatalf("oversized thread+repo bounded = %+v, want [%s] total=1", pgThreadBounded, a2.ID)
	}
}

func TestListMessagesPage_RepoEmptyOnlyAppliedBeforePagination(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	svc.SetNowFunc(func() time.Time { return base.Add(1 * time.Second) })
	e1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "*",
		ThreadID:    "release",
		Subject:     "Empty repo 1",
		Body:        "body 1",
	})
	if err != nil {
		t.Fatalf("SendMessage e1: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(2 * time.Second) })
	e2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "worker",
		ToAgentID:   "owner",
		ThreadID:    "release",
		Subject:     "Empty repo 2",
		Body:        "body 2",
	})
	if err != nil {
		t.Fatalf("SendMessage e2: %v", err)
	}
	// Newer repo-scoped replies with the same thread ID must not crowd out repositoryless rows,
	// and corrupt named-repository rows must be excluded via the repo_empty index BEFORE row read.
	var repoMsgIDs []string
	for i := 0; i < 5; i++ {
		ts := base.Add(time.Duration(10+i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "worker",
			ToAgentID:   "owner",
			Repo:        "tree-db/alpha",
			ThreadID:    "release",
			Subject:     fmt.Sprintf("Repo reply %d", i),
			Body:        "repo body",
		})
		if err != nil {
			t.Fatalf("SendMessage repo %d: %v", i, err)
		}
		repoMsgIDs = append(repoMsgIDs, rec.ID)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(30 * time.Second) })

	corruptErr := errors.New("corrupt named-repo row")
	svc.testReadMessageErr = func(id []byte) error {
		for _, rid := range repoMsgIDs {
			if string(id) == rid {
				return corruptErr
			}
		}
		return nil
	}
	defer func() { svc.testReadMessageErr = nil }()

	pg := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       "release",
		RepoEmptyOnly:  true,
		IncludeExpired: true,
		Limit:          2,
	})
	if pg.Total != 2 || pg.HasMore || len(pg.Messages) != 2 ||
		pg.Messages[0].ID != e2.ID || pg.Messages[1].ID != e1.ID {
		t.Fatalf("RepoEmptyOnly page = %+v, want [%s %s] total=2", pg, e2.ID, e1.ID)
	}

	// Conflicting Repo + RepoEmptyOnly yields an empty page cleanly.
	pgConflict := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       "release",
		Repo:           "tree-db/alpha",
		RepoEmptyOnly:  true,
		IncludeExpired: true,
		Limit:          5,
	})
	if pgConflict.Total != 0 || len(pgConflict.Messages) != 0 {
		t.Fatalf("conflicting Repo+RepoEmptyOnly = %+v, want empty", pgConflict)
	}
}

func TestListMessagesPage_ReadOnlyPartiallyMigratedStoreKeepsLegacyRepoVisible(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	// Simulate a partially migrated collection: repo_lower and created_at exist,
	// thread_lower is absent, and an older legacy row has "repo" without "repo_lower".
	if _, err := mgr.CreateCollection(&collections.CollectionMeta{
		Name: ColAgentMessages,
		Indexes: []collections.IndexDefinition{
			{Name: "repo_lower", Field: "repo_lower", ValueType: collections.IndexValueString},
			{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
		},
	}); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("CreateCollection: %v", err)
	}
	col, err := mgr.OpenCollection(ColAgentMessages)
	if err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("mgr.OpenCollection: %v", err)
	}
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC).Unix()
	legacyDoc := fmt.Sprintf(
		`{"id":"legacy-1","from_agent_id":"alice","to_agent_id":"bob","repo":"tree-db/alpha","subject":"Legacy","body":"Visible","priority":"normal","created_at":%d,"expires_at":%d}`,
		now, now+86400,
	)
	if _, err := col.Insert([]byte("legacy-1"), []byte(legacyDoc)); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("col.Insert: %v", err)
	}
	if err := mgr.FlushAll(); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("FlushAll: %v", err)
	}
	if err := backend.Checkpoint(); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("Checkpoint: %v", err)
	}
	_ = mgr.Close()
	if err := closeFn(); err != nil {
		t.Fatalf("closeFn: %v", err)
	}

	roOpts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	roOpts.ReadOnly = true
	roOpts.BackgroundCheckpointInterval = -1
	roOpts.BackgroundCheckpointIdleDuration = -1
	roOpts.BackgroundIndexVacuumInterval = -1
	roBackend, roCloseFn, err := treedb.OpenBackendWithCachedLeafLog(roOpts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog readOnly: %v", err)
	}
	defer func() { _ = roCloseFn() }()
	roMgr := collections.NewCollectionManager(roBackend)
	defer func() { _ = roMgr.Close() }()
	roSvc, err := OpenOnManager(roMgr, nil, true)
	if err != nil {
		t.Fatalf("OpenOnManager readOnly: %v", err)
	}
	defer roSvc.Close()
	roSvc.SetNowFunc(func() time.Time { return time.Unix(now+60, 0).UTC() })

	pg := mustListMessagesPage(t, roSvc, context.Background(), MessageListOptions{
		Repo:           "tree-db/alpha",
		IncludeExpired: true,
		Limit:          10,
	})
	if pg.Total != 1 || len(pg.Messages) != 1 || pg.Messages[0].ID != "legacy-1" {
		t.Fatalf("read-only partially migrated repo query = %+v, want [legacy-1]", pg)
	}
}

func TestListMessagesPage_BroadRepoBoundedWindowSeedsFromCreatedAtFirst(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	// Seed 20 old messages in tree-db/alpha before SinceUnix, plus 3 recent in-window
	// messages in tree-db/alpha and 1 corrupt recent message in unrelated tree-db/beta.
	var oldAlphaIDs []string
	for i := 0; i < 20; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/alpha",
			Subject:     fmt.Sprintf("old-%d", i),
			Body:        "old-body",
		})
		if err != nil {
			t.Fatalf("SendMessage old %d: %v", i, err)
		}
		oldAlphaIDs = append(oldAlphaIDs, rec.ID)
	}
	var recent []MessageRecord
	for i := 0; i < 3; i++ {
		ts := base.Add(time.Duration(100+i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/alpha",
			Subject:     fmt.Sprintf("recent-%d", i),
			Body:        "recent-body",
		})
		if err != nil {
			t.Fatalf("SendMessage recent %d: %v", i, err)
		}
		recent = append(recent, rec)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(105 * time.Second) })
	corruptBeta, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Repo:        "tree-db/beta",
		Subject:     "corrupt-beta",
		Body:        "beta-body",
	})
	if err != nil {
		t.Fatalf("SendMessage corruptBeta: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(120 * time.Second) })

	oldSet := make(map[string]struct{}, len(oldAlphaIDs))
	for _, id := range oldAlphaIDs {
		oldSet[id] = struct{}{}
	}
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == corruptBeta.ID {
			return errors.New("corrupt beta row must not be read")
		}
		if _, isOld := oldSet[string(id)]; isOld {
			return errors.New("out-of-window alpha row must not be read")
		}
		return nil
	}
	svc.testMaxIndexedCandidates = 2
	defer func() {
		svc.testReadMessageErr = nil
		svc.testMaxIndexedCandidates = 0
	}()

	since := base.Add(100 * time.Second).Unix()
	p0 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/alpha",
		SinceUnix:      since,
		IncludeExpired: true,
		Offset:         0,
		Limit:          2,
	})
	if p0.Total != 3 || !p0.HasMore || len(p0.Messages) != 2 ||
		p0.Messages[0].ID != recent[2].ID || p0.Messages[1].ID != recent[1].ID {
		t.Fatalf("bounded broad repo offset=0 = %+v, want [%s %s] total=3", p0, recent[2].ID, recent[1].ID)
	}
	p1 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/alpha",
		SinceUnix:      since,
		IncludeExpired: true,
		Offset:         2,
		Limit:          2,
	})
	if p1.Total != 3 || p1.HasMore || len(p1.Messages) != 1 || p1.Messages[0].ID != recent[0].ID {
		t.Fatalf("bounded broad repo offset=2 = %+v, want [%s] total=3", p1, recent[0].ID)
	}
}

func TestListMessagesPage_RepoQueriesBoundRetainedCandidatesWithGrowingUnrelatedTraffic(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	// Seed 6 target messages in tree-db/alpha (priority=normal) inside the window,
	// plus 15 earlier unrelated in-window normal-priority messages so noise precedes alpha in index order.
	addUnrelated := func(baseSec, start, count int) {
		for i := start; i < start+count; i++ {
			ts := base.Add(time.Duration(baseSec+i) * time.Second)
			svc.SetNowFunc(func() time.Time { return ts })
			if _, err := svc.SendMessage(ctx, SendMessageInput{
				FromAgentID: "noise",
				ToAgentID:   "bob",
				Repo:        "tree-db/unrelated",
				Priority:    "normal",
				Subject:     fmt.Sprintf("noise-%d-%d", baseSec, i),
				Body:        "noise-body",
			}); err != nil {
				t.Fatalf("SendMessage unrelated %d: %v", i, err)
			}
		}
	}
	addUnrelated(10, 0, 15)
	for i := 0; i < 6; i++ {
		ts := base.Add(time.Duration(100+i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/alpha",
			Priority:    "normal",
			Subject:     fmt.Sprintf("alpha-%d", i),
			Body:        "alpha-body",
		}); err != nil {
			t.Fatalf("SendMessage alpha %d: %v", i, err)
		}
	}

	svc.testMaxIndexedCandidates = 3
	maxRetained := 0
	reads := 0
	rangeScans := 0
	svc.testOnRetainedCandidates = func(n int) {
		if n > maxRetained {
			maxRetained = n
		}
	}
	svc.testReadMessageErr = func([]byte) error {
		reads++
		return nil
	}
	svc.testOnCreatedAtRangeScan = func() {
		rangeScans++
	}
	defer func() {
		svc.testMaxIndexedCandidates = 0
		svc.testOnRetainedCandidates = nil
		svc.testReadMessageErr = nil
		svc.testOnCreatedAtRangeScan = nil
	}()

	measure := func(opts MessageListOptions) (int, int, int) {
		maxRetained, reads, rangeScans = 0, 0, 0
		pg := mustListMessagesPage(t, svc, ctx, opts)
		if pg.Total != 6 || len(pg.Messages) != 2 || !pg.HasMore {
			t.Fatalf("unexpected page %+v", pg)
		}
		return maxRetained, reads, rangeScans
	}

	since := base.Add(100 * time.Second).Unix()
	svc.SetNowFunc(func() time.Time { return base.Add(500 * time.Second) })

	// Phase 1: 30 additional unrelated in-window normal-priority messages.
	addUnrelated(200, 0, 30)
	bRet1, bReads1, bScans1 := measure(MessageListOptions{
		Repo:           "tree-db/alpha",
		SinceUnix:      since,
		IncludeExpired: true,
		Limit:          2,
	})
	uRet1, uReads1, uScans1 := measure(MessageListOptions{
		Repo:           "tree-db/alpha",
		Priority:       "normal",
		IncludeExpired: true,
		Limit:          2,
	})

	// Phase 2: grow unrelated in-window normal-priority traffic by 60 more messages.
	addUnrelated(200, 30, 60)
	bRet2, bReads2, bScans2 := measure(MessageListOptions{
		Repo:           "tree-db/alpha",
		SinceUnix:      since,
		IncludeExpired: true,
		Limit:          2,
	})
	uRet2, uReads2, uScans2 := measure(MessageListOptions{
		Repo:           "tree-db/alpha",
		Priority:       "normal",
		IncludeExpired: true,
		Limit:          2,
	})

	// Retained candidates, row reads, and fleet range scans must stay strictly bounded
	// and invariant as unrelated traffic triples (no fleet-wide created_at or priority ID sets).
	if bRet1 > 3 || bRet2 > 3 || bRet1 != bRet2 || bReads1 != 6 || bReads2 != 6 || bScans1 != 0 || bScans2 != 0 {
		t.Fatalf("bounded repo growth regression: phase1=(ret=%d reads=%d scans=%d) phase2=(ret=%d reads=%d scans=%d)",
			bRet1, bReads1, bScans1, bRet2, bReads2, bScans2)
	}
	if uRet1 > 3 || uRet2 > 3 || uRet1 != uRet2 || uReads1 != 6 || uReads2 != 6 || uScans1 != 0 || uScans2 != 0 {
		t.Fatalf("unbounded repo+priority growth regression: phase1=(ret=%d reads=%d scans=%d) phase2=(ret=%d reads=%d scans=%d)",
			uRet1, uReads1, uScans1, uRet2, uReads2, uScans2)
	}
}

func TestListMessagesPage_IndexedIntersectionExcludesCorruptRowsAndBoundsVisits(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	// 1. Seed 5 urgent rows and 1 corrupt normal-priority row in tree-db/alpha (> cap=2).
	var urgentIDs []string
	for i := 0; i < 5; i++ {
		ts := base.Add(time.Duration(100+i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/alpha",
			Priority:    "urgent",
			Subject:     fmt.Sprintf("urgent-%d", i),
			Body:        "urgent-body",
		})
		if err != nil {
			t.Fatalf("SendMessage urgent %d: %v", i, err)
		}
		urgentIDs = append(urgentIDs, rec.ID)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(110 * time.Second) })
	corruptNormal, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Repo:        "tree-db/alpha",
		Priority:    "normal",
		Subject:     "corrupt-normal",
		Body:        "must-not-read",
	})
	if err != nil {
		t.Fatalf("SendMessage corruptNormal: %v", err)
	}

	// 2. Insert a legacy non-standard ID indexed below SinceUnix in tree-db/alpha (also corrupt!).
	oldTs := base.Add(10 * time.Second).Unix()
	legacyOldDoc := fmt.Sprintf(
		`{"id":"legacy-old-corrupt","from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/alpha","repo_lower":"tree-db/alpha","priority":"urgent","subject":"old-legacy","body":"must-not-read","created_at":%d,"expires_at":%d}`,
		oldTs, oldTs+86400,
	)
	if _, err := svc.insertDoc(svc.msgCol, []byte("legacy-old-corrupt"), []byte(legacyOldDoc)); err != nil {
		t.Fatalf("insertDoc legacy-old-corrupt: %v", err)
	}

	// 3. Seed two large disjoint postings (40 rows from charlie in tree-db/gamma,
	// 40 rows from dave in tree-db/beta) to prove intersection visits stay linear O(|A|+|B|).
	for i := 0; i < 40; i++ {
		ts := base.Add(time.Duration(200+i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "charlie",
			ToAgentID:   "bob",
			Repo:        "tree-db/gamma",
			Priority:    "normal",
			Subject:     fmt.Sprintf("charlie-%d", i),
			Body:        "gamma-body",
		}); err != nil {
			t.Fatalf("SendMessage charlie %d: %v", i, err)
		}
		ts2 := base.Add(time.Duration(300+i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts2 })
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "dave",
			ToAgentID:   "bob",
			Repo:        "tree-db/beta",
			Priority:    "normal",
			Subject:     fmt.Sprintf("dave-%d", i),
			Body:        "beta-body",
		}); err != nil {
			t.Fatalf("SendMessage dave %d: %v", i, err)
		}
	}
	svc.SetNowFunc(func() time.Time { return base.Add(500 * time.Second) })

	svc.testMaxIndexedCandidates = 2
	svc.testReadMessageErr = func(id []byte) error {
		switch string(id) {
		case corruptNormal.ID, "legacy-old-corrupt":
			return errors.New("excluded row must not be read")
		}
		return nil
	}
	visits := 0
	svc.testOnIndexPostingVisit = func(string) { visits++ }
	defer func() {
		svc.testMaxIndexedCandidates = 0
		svc.testReadMessageErr = nil
		svc.testOnIndexPostingVisit = nil
	}()

	// A. Strict urgent page excludes corruptNormal before readAndMatch.
	pgUrgent := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/alpha",
		Priority:       "urgent",
		SinceUnix:      base.Add(100 * time.Second).Unix(),
		IncludeExpired: true,
		Limit:          10,
	})
	if pgUrgent.Total != 5 || len(pgUrgent.Messages) != 5 || pgUrgent.Messages[0].ID != urgentIDs[4] {
		t.Fatalf("strict urgent+since page = %+v, want 5 urgent rows excluding corruptNormal & legacy-old-corrupt", pgUrgent)
	}

	// B. Strict recent repo page excludes corrupt legacy non-standard row below SinceUnix before readAndMatch.
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == "legacy-old-corrupt" {
			return errors.New("out-of-window legacy row must not be read")
		}
		return nil
	}
	pgRecent := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/alpha",
		SinceUnix:      base.Add(100 * time.Second).Unix(),
		IncludeExpired: true,
		Limit:          10,
	})
	if pgRecent.Total != 6 || len(pgRecent.Messages) != 6 {
		t.Fatalf("strict recent repo page = %+v, want 6 in-window alpha rows excluding legacy-old-corrupt", pgRecent)
	}

	// C. Large disjoint sender + repo postings advance linearly O(|A|+|B|) without restarting per chunk.
	visits = 0
	pgDisjoint := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Sender:         "charlie",
		Repo:           "tree-db/beta",
		IncludeExpired: true,
		Limit:          10,
	})
	if pgDisjoint.Total != 0 || len(pgDisjoint.Messages) != 0 {
		t.Fatalf("disjoint sender+repo = %+v, want empty", pgDisjoint)
	}
	if visits > 80 {
		t.Fatalf("disjoint 40x40 intersection visited %d postings, want <= 80 (linear single-pass)", visits)
	}

	// D. N matching messages sharing the EXACT same created_at second traverse the
	// created_at posting list at most once (linear O(N), never quadratic N(N+1)/2).
	sameSec := base.Add(450 * time.Second)
	for i := 0; i < 40; i++ {
		ts := sameSec.Add(time.Duration(i) * time.Millisecond)
		svc.SetNowFunc(func() time.Time { return ts })
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "burst",
			ToAgentID:   "bob",
			Repo:        "tree-db/same-second",
			Priority:    "normal",
			Subject:     fmt.Sprintf("same-sec-%d", i),
			Body:        "same-second-body",
		}); err != nil {
			t.Fatalf("SendMessage same-second %d: %v", i, err)
		}
	}
	svc.SetNowFunc(func() time.Time { return base.Add(500 * time.Second) })
	createdAtVisits := 0
	svc.testOnIndexPostingVisit = func(index string) {
		if index == "created_at" {
			createdAtVisits++
		}
	}
	pgSameSec := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/same-second",
		SinceUnix:      sameSec.Unix(),
		IncludeExpired: true,
		Limit:          5,
	})
	if pgSameSec.Total != 40 || !pgSameSec.HasMore || len(pgSameSec.Messages) != 5 {
		t.Fatalf("same-second page = %+v, want total=40 len=5 hasMore=true", pgSameSec)
	}
	if createdAtVisits > 40 {
		t.Fatalf("40 same-second messages caused %d created_at posting visits, want <= 40 (no per-ID restarts)", createdAtVisits)
	}
}

func TestListMessagesPage_NonzeroOffsetStaysBoundedByPageSize(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	svc.SetNowFunc(func() time.Time { return base.Add(1 * time.Second) })
	root, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Repo:        "tree-db/alpha",
		Subject:     "root",
		Body:        "root-body",
	})
	if err != nil {
		t.Fatalf("SendMessage root: %v", err)
	}
	var replies []MessageRecord
	for i := 0; i < 29; i++ {
		ts := base.Add(time.Duration(10+i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/alpha",
			ThreadID:    root.ID,
			Subject:     fmt.Sprintf("reply-%d", i),
			Body:        "reply-body",
		})
		if err != nil {
			t.Fatalf("SendMessage reply %d: %v", i, err)
		}
		replies = append(replies, rec)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(100 * time.Second) })

	maxRetained := 0
	svc.testSelectionWindowCap = 4
	svc.testOnRetainedCandidates = func(n int) {
		if n > maxRetained {
			maxRetained = n
		}
	}
	defer func() {
		svc.testSelectionWindowCap = 0
		svc.testOnRetainedCandidates = nil
	}()

	// 1. offset=1, limit=1 retains at most 2 records (not O(30 matches)) and honors PreserveRoot.
	maxRetained = 0
	p1 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       root.ID,
		PreserveRoot:   true,
		IncludeExpired: true,
		Offset:         1,
		Limit:          1,
	})
	if maxRetained > 2 {
		t.Fatalf("offset=1 limit=1 retained %d records, want <= 2", maxRetained)
	}
	if p1.Total != 30 || !p1.HasMore || len(p1.Messages) != 1 || p1.Messages[0].ID != replies[28].ID {
		t.Fatalf("offset=1 limit=1 = %+v, want [%s] total=30", p1, replies[28].ID)
	}

	// 2. Straddling window boundary (offset=3, limit=3 with windowCap=4) returns exact ordered slice.
	maxRetained = 0
	pStraddle := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		ThreadID:       root.ID,
		PreserveRoot:   true,
		IncludeExpired: true,
		Offset:         3,
		Limit:          3,
	})
	if maxRetained > 4 {
		t.Fatalf("offset=3 limit=3 retained %d records, want <= 4", maxRetained)
	}
	// Global order with PreserveRoot: [root, replies[28], replies[27], replies[26], replies[25], replies[24], ...]
	if pStraddle.Total != 30 || !pStraddle.HasMore || len(pStraddle.Messages) != 3 ||
		pStraddle.Messages[0].ID != replies[26].ID ||
		pStraddle.Messages[1].ID != replies[25].ID ||
		pStraddle.Messages[2].ID != replies[24].ID {
		t.Fatalf("straddle offset=3 limit=3 = %+v, want [%s %s %s]", pStraddle, replies[26].ID, replies[25].ID, replies[24].ID)
	}

	// 3. Deep offset=20, limit=2 without PreserveRoot uses the 2-pass monotonic fast path
	// (2 passes total regardless of offset depth, NOT ceil(22/4)=6 passes) and retains <= 2 records.
	passes := 0
	svc.testOnStreamPass = func() { passes++ }
	defer func() { svc.testOnStreamPass = nil }()
	maxRetained = 0
	pDeep := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/alpha",
		IncludeExpired: true,
		Offset:         20,
		Limit:          2,
	})
	if passes != 2 {
		t.Fatalf("deep monotonic offset=20 limit=2 took %d stream passes, want 2 (no per-window rescan)", passes)
	}
	if maxRetained > 2 {
		t.Fatalf("deep offset=20 limit=2 retained %d records, want <= 2", maxRetained)
	}
	// Global order without PreserveRoot: replies[28] (idx 0) .. replies[8] (idx 20), replies[7] (idx 21)
	if pDeep.Total != 30 || !pDeep.HasMore || len(pDeep.Messages) != 2 ||
		pDeep.Messages[0].ID != replies[8].ID || pDeep.Messages[1].ID != replies[7].ID {
		t.Fatalf("deep offset=20 limit=2 = %+v, want [%s %s] total=30", pDeep, replies[8].ID, replies[7].ID)
	}

	// 4. Legacy batch overflow (> cap real non-standard IDs with time bound) falls back ONCE
	// to a single time-ordered created_at scan (1 range scan, never repeating per batch)
	// while still excluding corrupt legacy rows below SinceUnix before readAndMatch.
	legacyBase := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("legacy-old-%d", i)
		ts := legacyBase.Add(time.Duration(10+i) * time.Second).Unix()
		doc := fmt.Sprintf(
			`{"id":%q,"from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/legacy-many","repo_lower":"tree-db/legacy-many","priority":"normal","subject":"old","body":"old","created_at":%d,"expires_at":%d}`,
			id, ts, ts+86400*10,
		)
		if _, err := svc.insertDoc(svc.msgCol, []byte(id), []byte(doc)); err != nil {
			t.Fatalf("insertDoc %s: %v", id, err)
		}
	}
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("legacy-new-%d", i)
		ts := legacyBase.Add(time.Duration(100+i) * time.Second).Unix()
		doc := fmt.Sprintf(
			`{"id":%q,"from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/legacy-many","repo_lower":"tree-db/legacy-many","priority":"normal","subject":"new","body":"new","created_at":%d,"expires_at":%d}`,
			id, ts, ts+86400*10,
		)
		if _, err := svc.insertDoc(svc.msgCol, []byte(id), []byte(doc)); err != nil {
			t.Fatalf("insertDoc %s: %v", id, err)
		}
	}
	svc.SetNowFunc(func() time.Time { return legacyBase.Add(200 * time.Second) })
	rangeScans := 0
	svc.testMaxIndexedCandidates = 2
	svc.testOnCreatedAtRangeScan = func() { rangeScans++ }
	svc.testReadMessageErr = func(id []byte) error {
		if strings.HasPrefix(string(id), "legacy-old-") {
			return errors.New("out-of-window legacy row must not be read")
		}
		return nil
	}
	defer func() {
		svc.testMaxIndexedCandidates = 0
		svc.testOnCreatedAtRangeScan = nil
		svc.testReadMessageErr = nil
	}()
	pgLeg := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/legacy-many",
		SinceUnix:      legacyBase.Add(100 * time.Second).Unix(),
		IncludeExpired: true,
		Limit:          2,
	})
	if rangeScans != 1 {
		t.Fatalf("10 legacy IDs over cap=2 caused %d created_at range scans, want 1 (single time-ordered fallback)", rangeScans)
	}
	if pgLeg.Total != 4 || !pgLeg.HasMore || len(pgLeg.Messages) != 2 || pgLeg.Messages[0].ID != "legacy-new-3" {
		t.Fatalf("legacy fallback page = %+v, want total=4 newest=legacy-new-3", pgLeg)
	}
}

func TestListMessagesPage_ReadOnlyRepoEmptyMissingFieldKeepsLegacyVisible(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	// Simulate an interrupted migration: ALL normalized indexes INCLUDING repo_empty exist,
	// but an existing legacy repositoryless row was written before repo_empty backfill ran.
	if _, err := mgr.CreateCollection(&collections.CollectionMeta{
		Name: ColAgentMessages,
		Indexes: []collections.IndexDefinition{
			{Name: "repo_lower", Field: "repo_lower", ValueType: collections.IndexValueString},
			{Name: "to_lower", Field: "to_lower", ValueType: collections.IndexValueString},
			{Name: "from_lower", Field: "from_lower", ValueType: collections.IndexValueString},
			{Name: "thread_lower", Field: "thread_lower", ValueType: collections.IndexValueString},
			{Name: "repo_empty", Field: "repo_empty", ValueType: collections.IndexValueBool},
			{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
		},
	}); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("CreateCollection: %v", err)
	}
	col, err := mgr.OpenCollection(ColAgentMessages)
	if err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("mgr.OpenCollection: %v", err)
	}
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC).Unix()
	legacyEmptyDoc := fmt.Sprintf(
		`{"id":"legacy-empty-1","from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","thread_id":"release","thread_lower":"release","subject":"Legacy Empty","body":"Visible","priority":"normal","created_at":%d,"expires_at":%d}`,
		now, now+86400,
	)
	namedRepoDoc := fmt.Sprintf(
		`{"id":"named-1","from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/alpha","repo_lower":"tree-db/alpha","thread_id":"release","thread_lower":"release","subject":"Named","body":"Hidden","priority":"normal","created_at":%d,"expires_at":%d}`,
		now+1, now+86400,
	)
	if _, err := col.Insert([]byte("legacy-empty-1"), []byte(legacyEmptyDoc)); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("Insert legacy-empty-1: %v", err)
	}
	if _, err := col.Insert([]byte("named-1"), []byte(namedRepoDoc)); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("Insert named-1: %v", err)
	}
	if err := mgr.FlushAll(); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("FlushAll: %v", err)
	}
	if err := backend.Checkpoint(); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("Checkpoint: %v", err)
	}
	_ = mgr.Close()
	if err := closeFn(); err != nil {
		t.Fatalf("closeFn: %v", err)
	}

	roOpts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	roOpts.ReadOnly = true
	roOpts.BackgroundCheckpointInterval = -1
	roOpts.BackgroundCheckpointIdleDuration = -1
	roOpts.BackgroundIndexVacuumInterval = -1
	roBackend, roCloseFn, err := treedb.OpenBackendWithCachedLeafLog(roOpts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog readOnly: %v", err)
	}
	defer func() { _ = roCloseFn() }()
	roMgr := collections.NewCollectionManager(roBackend)
	defer func() { _ = roMgr.Close() }()
	roSvc, err := OpenOnManager(roMgr, nil, true)
	if err != nil {
		t.Fatalf("OpenOnManager readOnly: %v", err)
	}
	defer roSvc.Close()
	roSvc.SetNowFunc(func() time.Time { return time.Unix(now+60, 0).UTC() })

	pg := mustListMessagesPage(t, roSvc, context.Background(), MessageListOptions{
		ThreadID:       "release",
		RepoEmptyOnly:  true,
		IncludeExpired: true,
		Limit:          10,
	})
	if pg.Total != 1 || len(pg.Messages) != 1 || pg.Messages[0].ID != "legacy-empty-1" {
		t.Fatalf("read-only RepoEmptyOnly with unbackfilled legacy doc = %+v, want [legacy-empty-1]", pg)
	}
}

func TestListMessagesPage_NonExpiringOldMessageParity(t *testing.T) {
	svc, closeFn := openTestCoord(t)
	defer closeFn()
	ctx := context.Background()

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldTS := now.Add(-45 * 24 * time.Hour).Unix() // older than 30d MaxMessageTTLSec
	recentTS := now.Add(-1 * time.Hour).Unix()

	// Insert an old non-expiring message (expires_at omitted -> 0) and an old expired message.
	oldNonExpDoc := fmt.Sprintf(
		`{"id":"legacy-no-expiry","from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/old-parity","repo_lower":"tree-db/old-parity","priority":"normal","subject":"forever","body":"still valid","created_at":%d}`,
		oldTS,
	)
	if _, err := svc.insertDoc(svc.msgCol, []byte("legacy-no-expiry"), []byte(oldNonExpDoc)); err != nil {
		t.Fatalf("insertDoc oldNonExpDoc: %v", err)
	}
	oldExpDoc := fmt.Sprintf(
		`{"id":"legacy-expired","from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/old-parity","repo_lower":"tree-db/old-parity","priority":"normal","subject":"expired","body":"gone","created_at":%d,"expires_at":%d}`,
		oldTS+10, oldTS+3600,
	)
	if _, err := svc.insertDoc(svc.msgCol, []byte("legacy-expired"), []byte(oldExpDoc)); err != nil {
		t.Fatalf("insertDoc oldExpDoc: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return time.Unix(recentTS, 0).UTC() })
	recent, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice",
		ToAgentID:   "bob",
		Repo:        "tree-db/old-parity",
		Subject:     "recent",
		Body:        "active",
	})
	if err != nil {
		t.Fatalf("SendMessage recent: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return now })

	// Both unfiltered and repo-filtered queries with IncludeExpired=false MUST return
	// both recent and old non-expiring messages (omitting only legacy-expired).
	for _, tc := range []struct {
		name string
		opts MessageListOptions
	}{
		{name: "unfiltered", opts: MessageListOptions{IncludeExpired: false, Limit: 20}},
		{name: "repo_filtered", opts: MessageListOptions{Repo: "tree-db/old-parity", IncludeExpired: false, Limit: 20}},
	} {
		pg := mustListMessagesPage(t, svc, ctx, tc.opts)
		if pg.Total != 2 || len(pg.Messages) != 2 ||
			pg.Messages[0].ID != recent.ID || pg.Messages[1].ID != "legacy-no-expiry" {
			t.Fatalf("%s IncludeExpired=false = %+v, want [%s, legacy-no-expiry] total=2", tc.name, pg, recent.ID)
		}
	}
}

func TestSelectPageFromIDStream_NondeterministicOrderDisablesPositionalPaging(t *testing.T) {
	ctx := context.Background()
	docs := make(map[string]MessageRecord, 12)
	pass1Order := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("leg-%02d", i)
		docs[id] = MessageRecord{
			ID:        id,
			CreatedAt: int64(1000 + i),
		}
		pass1Order = append(pass1Order, id)
	}
	// Pass 2+ emits the exact same IDs in a different order (simulating Go map iteration).
	pass2Order := []string{
		"leg-05", "leg-11", "leg-00", "leg-09", "leg-02", "leg-07",
		"leg-04", "leg-10", "leg-01", "leg-08", "leg-03", "leg-06",
	}

	call := 0
	stream := func(emit func(id string) error) (bool, bool, error) {
		call++
		order := pass1Order
		if call > 1 {
			order = pass2Order
		}
		for _, id := range order {
			if err := emit(id); err != nil {
				return true, false, err
			}
		}
		// deterministic=false disables positional monotonic paging even though Pass 1 was ascending.
		return true, false, nil
	}
	readAndMatch := func(id []byte) (MessageRecord, bool, error) {
		rec, ok := docs[string(id)]
		return rec, ok, nil
	}

	// Descending order: leg-11 (idx 0) .. leg-04 (idx 7), leg-03 (idx 8), leg-02 (idx 9), ...
	pg, handled, err := selectPageFromIDStream(
		ctx, 8, 2, "", 4, nil, nil, stream, nil, readAndMatch,
	)
	if err != nil || !handled {
		t.Fatalf("selectPageFromIDStream handled=%v err=%v", handled, err)
	}
	if pg.Total != 12 || !pg.HasMore || len(pg.Messages) != 2 ||
		pg.Messages[0].ID != "leg-03" || pg.Messages[1].ID != "leg-02" {
		t.Fatalf("nondeterministic deep page = %+v, want [leg-03, leg-02] total=12", pg)
	}
}

func TestListMessagesPage_LegacyOverflowPreservesSelectorExclusions(t *testing.T) {
	svc, closeFn := openTestCoord(t)
	defer closeFn()
	ctx := context.Background()

	base := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("leg-target-%d", i)
		ts := base.Add(time.Duration(100+i) * time.Second).Unix()
		doc := fmt.Sprintf(
			`{"id":%q,"from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/target","repo_lower":"tree-db/target","priority":"normal","subject":"t","body":"t","created_at":%d,"expires_at":%d}`,
			id, ts, ts+86400*10,
		)
		if _, err := svc.insertDoc(svc.msgCol, []byte(id), []byte(doc)); err != nil {
			t.Fatalf("insertDoc %s: %v", id, err)
		}
	}
	// Insert an unreadable row in an UNRELATED repository inside the exact same time window.
	unrelatedTS := base.Add(102 * time.Second).Unix()
	unrelatedDoc := fmt.Sprintf(
		`{"id":"corrupt-unrelated","from_agent_id":"eve","from_lower":"eve","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/other","repo_lower":"tree-db/other","priority":"normal","subject":"bad","body":"bad","created_at":%d,"expires_at":%d}`,
		unrelatedTS, unrelatedTS+86400*10,
	)
	if _, err := svc.insertDoc(svc.msgCol, []byte("corrupt-unrelated"), []byte(unrelatedDoc)); err != nil {
		t.Fatalf("insertDoc corrupt-unrelated: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(200 * time.Second) })

	svc.testMaxIndexedCandidates = 2
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == "corrupt-unrelated" {
			return errors.New("unrelated repo row must never be read")
		}
		return nil
	}
	defer func() {
		svc.testMaxIndexedCandidates = 0
		svc.testReadMessageErr = nil
	}()

	// Offset 0 and Offset 2 must both succeed strictly without reading corrupt-unrelated.
	p0 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/target",
		SinceUnix:      base.Add(100 * time.Second).Unix(),
		IncludeExpired: true,
		Offset:         0,
		Limit:          2,
	})
	if p0.Total != 5 || !p0.HasMore || len(p0.Messages) != 2 ||
		p0.Messages[0].ID != "leg-target-4" || p0.Messages[1].ID != "leg-target-3" {
		t.Fatalf("legacy overflow offset=0 = %+v, want [leg-target-4 leg-target-3] total=5", p0)
	}

	p2 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/target",
		SinceUnix:      base.Add(100 * time.Second).Unix(),
		IncludeExpired: true,
		Offset:         2,
		Limit:          2,
	})
	if p2.Total != 5 || !p2.HasMore || len(p2.Messages) != 2 ||
		p2.Messages[0].ID != "leg-target-2" || p2.Messages[1].ID != "leg-target-1" {
		t.Fatalf("legacy overflow offset=2 = %+v, want [leg-target-2 leg-target-1] total=5", p2)
	}
}

func TestListMessagesPage_DeepNonMonotonicOffsetUsesTimeIndexAndPreservesExclusions(t *testing.T) {
	svc, closeFn := openTestCoord(t)
	defer closeFn()
	ctx := context.Background()

	base := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	// Insert 24 messages whose lexicographical ID order is REVERSE of CreatedAt order
	// (nm-00 is newest, nm-23 is oldest) so the secondary-index ID stream is non-monotonic.
	for i := 0; i < 24; i++ {
		id := fmt.Sprintf("nm-%02d", i)
		ts := base.Add(time.Duration(200-i) * time.Second).Unix()
		doc := fmt.Sprintf(
			`{"id":%q,"from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/nonmono","repo_lower":"tree-db/nonmono","priority":"normal","subject":"nm","body":"nm","created_at":%d,"expires_at":%d}`,
			id, ts, ts+86400*10,
		)
		if _, err := svc.insertDoc(svc.msgCol, []byte(id), []byte(doc)); err != nil {
			t.Fatalf("insertDoc %s: %v", id, err)
		}
	}
	// Insert an unreadable row in an unrelated repository in the same time range.
	otherTS := base.Add(190 * time.Second).Unix()
	otherDoc := fmt.Sprintf(
		`{"id":"corrupt-other","from_agent_id":"eve","from_lower":"eve","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/other","repo_lower":"tree-db/other","priority":"normal","subject":"bad","body":"bad","created_at":%d,"expires_at":%d}`,
		otherTS, otherTS+86400*10,
	)
	if _, err := svc.insertDoc(svc.msgCol, []byte("corrupt-other"), []byte(otherDoc)); err != nil {
		t.Fatalf("insertDoc corrupt-other: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(300 * time.Second) })

	streamPasses := 0
	rangeScans := 0
	svc.testSelectionWindowCap = 4
	svc.testOnStreamPass = func() { streamPasses++ }
	svc.testOnCreatedAtRangeScan = func() { rangeScans++ }
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == "corrupt-other" {
			return errors.New("unrelated repo row must not be read")
		}
		return nil
	}
	defer func() {
		svc.testSelectionWindowCap = 0
		svc.testOnStreamPass = nil
		svc.testOnCreatedAtRangeScan = nil
		svc.testReadMessageErr = nil
	}()

	// Offset=16, Limit=2 with windowCap=4 would take ceil(18/4)=5 heap passes;
	// instead it must use the constant-pass selector-filtered created_at scan.
	pg := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/nonmono",
		IncludeExpired: true,
		Offset:         16,
		Limit:          2,
	})
	if streamPasses != 1 {
		t.Fatalf("deep non-monotonic offset took %d selector stream passes, want 1 (no repeated heap windows)", streamPasses)
	}
	if rangeScans != 2 {
		t.Fatalf("deep non-monotonic offset took %d created_at range scans, want 2", rangeScans)
	}
	// Descending order: nm-00 (idx 0) .. nm-16 (idx 16), nm-17 (idx 17)
	if pg.Total != 24 || !pg.HasMore || len(pg.Messages) != 2 ||
		pg.Messages[0].ID != "nm-16" || pg.Messages[1].ID != "nm-17" {
		t.Fatalf("deep non-monotonic page = %+v, want [nm-16 nm-17] total=24", pg)
	}
}

func TestListMessages_RecentSliceAvoidsFullArchiveScan(t *testing.T) {
	svc, closeFn := openTestCoord(t)
	defer closeFn()
	ctx := context.Background()

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldBase := now.Add(-45 * 24 * time.Hour)
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("archive-old-%02d", i)
		ts := oldBase.Add(time.Duration(i) * time.Second).Unix()
		doc := fmt.Sprintf(
			`{"id":%q,"from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/archive","repo_lower":"tree-db/archive","priority":"normal","subject":"old","body":"old","created_at":%d}`,
			id, ts,
		)
		if _, err := svc.insertDoc(svc.msgCol, []byte(id), []byte(doc)); err != nil {
			t.Fatalf("insertDoc %s: %v", id, err)
		}
	}
	var recent []MessageRecord
	for i := 0; i < 5; i++ {
		ts := now.Add(-time.Duration(30-i) * time.Minute)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/recent",
			Subject:     fmt.Sprintf("recent-%d", i),
			Body:        "active",
		})
		if err != nil {
			t.Fatalf("SendMessage recent %d: %v", i, err)
		}
		recent = append(recent, rec)
	}
	svc.SetNowFunc(func() time.Time { return now })

	archiveReads := 0
	svc.testReadMessageErr = func(id []byte) error {
		if strings.HasPrefix(string(id), "archive-old-") {
			archiveReads++
		}
		return nil
	}
	defer func() { svc.testReadMessageErr = nil }()

	// 1. Slice-only ListMessages(Limit=3) stops in the recent 1h window without decoding archive rows.
	gotRecent := svc.ListMessages(ctx, MessageListOptions{Limit: 3})
	if archiveReads != 0 {
		t.Fatalf("ListMessages(Limit=3) decoded %d 45d-old archive rows, want 0", archiveReads)
	}
	if len(gotRecent) != 3 || gotRecent[0].ID != recent[4].ID || gotRecent[1].ID != recent[3].ID || gotRecent[2].ID != recent[2].ID {
		t.Fatalf("ListMessages(Limit=3) = %+v, want newest 3 recent messages", gotRecent)
	}

	// 2. When Limit exceeds recent rows, ListMessages widens seamlessly and includes older non-expiring rows.
	gotWide := svc.ListMessages(ctx, MessageListOptions{Limit: 8})
	if len(gotWide) != 8 || gotWide[0].ID != recent[4].ID || gotWide[4].ID != recent[0].ID ||
		gotWide[5].ID != "archive-old-19" || gotWide[6].ID != "archive-old-18" || gotWide[7].ID != "archive-old-17" {
		t.Fatalf("ListMessages(Limit=8) = %+v, want 5 recent + 3 newest archive-old", gotWide)
	}

	// 2b. ListMessagesFeed probes limit+1 matches in the recent window to set HasMore=true
	// without decoding the 45d-old archive, and skips individual corrupt rows best-effort.
	archiveReads = 0
	feedPage, err := svc.ListMessagesFeed(ctx, MessageListOptions{Limit: 3})
	if err != nil {
		t.Fatalf("ListMessagesFeed(Limit=3): %v", err)
	}
	if archiveReads != 0 {
		t.Fatalf("ListMessagesFeed(Limit=3) decoded %d 45d-old archive rows, want 0", archiveReads)
	}
	if !feedPage.HasMore || len(feedPage.Messages) != 3 || feedPage.Messages[0].ID != recent[4].ID {
		t.Fatalf("ListMessagesFeed(Limit=3) = %+v, want len=3 has_more=true", feedPage)
	}
	// Exact-count feed (Limit=25 across 25 total rows) reports HasMore=false.
	feedAll, err := svc.ListMessagesFeed(ctx, MessageListOptions{Limit: 25})
	if err != nil {
		t.Fatalf("ListMessagesFeed(Limit=25): %v", err)
	}
	if feedAll.HasMore || len(feedAll.Messages) != 25 {
		t.Fatalf("ListMessagesFeed(Limit=25) = %+v, want len=25 has_more=false", feedAll)
	}

	// 3. ListMessagesPage still reports exact fleet-wide Total (25) across all non-expiring rows.
	pg := mustListMessagesPage(t, svc, ctx, MessageListOptions{Limit: 3})
	if pg.Total != 25 || !pg.HasMore || len(pg.Messages) != 3 || pg.Messages[0].ID != recent[4].ID {
		t.Fatalf("ListMessagesPage(Limit=3) = %+v, want total=25 has_more=true", pg)
	}
}

func TestListMessagesPage_TimeOrderedFallbackBoundsSelectorMemory(t *testing.T) {
	svc, closeFn := openTestCoord(t)
	defer closeFn()
	ctx := context.Background()

	base := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	// Insert 12 legacy messages in tree-db/broad: 8 old (below SinceUnix) + 4 recent (in window).
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("broad-old-%02d", i)
		ts := base.Add(time.Duration(10+i) * time.Second).Unix()
		doc := fmt.Sprintf(
			`{"id":%q,"from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/broad","repo_lower":"tree-db/broad","priority":"normal","subject":"old","body":"old","created_at":%d,"expires_at":%d}`,
			id, ts, ts+86400*10,
		)
		if _, err := svc.insertDoc(svc.msgCol, []byte(id), []byte(doc)); err != nil {
			t.Fatalf("insertDoc %s: %v", id, err)
		}
	}
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("broad-new-%02d", i)
		ts := base.Add(time.Duration(200+i) * time.Second).Unix()
		doc := fmt.Sprintf(
			`{"id":%q,"from_agent_id":"alice","from_lower":"alice","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/broad","repo_lower":"tree-db/broad","priority":"normal","subject":"new","body":"new","created_at":%d,"expires_at":%d}`,
			id, ts, ts+86400*10,
		)
		if _, err := svc.insertDoc(svc.msgCol, []byte(id), []byte(doc)); err != nil {
			t.Fatalf("insertDoc %s: %v", id, err)
		}
	}
	// Insert unreadable rows in an unrelated repository inside the exact same SinceUnix window
	// (including enough unrelated rows to exercise multi-chunk created_at streaming as well).
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("corrupt-other-%02d", i)
		ts := base.Add(time.Duration(200+i) * time.Second).Unix()
		doc := fmt.Sprintf(
			`{"id":%q,"from_agent_id":"eve","from_lower":"eve","to_agent_id":"bob","to_lower":"bob","repo":"tree-db/other","repo_lower":"tree-db/other","priority":"normal","subject":"bad","body":"bad","created_at":%d,"expires_at":%d}`,
			id, ts, ts+86400*10,
		)
		if _, err := svc.insertDoc(svc.msgCol, []byte(id), []byte(doc)); err != nil {
			t.Fatalf("insertDoc %s: %v", id, err)
		}
	}
	svc.SetNowFunc(func() time.Time { return base.Add(300 * time.Second) })

	// 1. Narrow SinceUnix window (|T|=8 <= cap=8) with broad selector (|S|=12 > cap=8):
	// single-window fast path caps materialized IDs <= 8, runs 1 created_at scan + 1 selector
	// pass, and never reads broad-old-* or corrupt-other-* rows.
	maxMat := 0
	postingVisits := 0
	svc.testMaxIndexedCandidates = 2
	svc.testMaxTimeOrderSelectorIDs = 8
	svc.testOnSelectorMaterialize = func(n int) {
		if n > maxMat {
			maxMat = n
		}
	}
	svc.testOnIndexPostingVisit = func(string) {
		postingVisits++
	}
	svc.testReadMessageErr = func(id []byte) error {
		if strings.HasPrefix(string(id), "corrupt-other-") || strings.HasPrefix(string(id), "broad-old-") {
			return fmt.Errorf("excluded row %s must not be read", string(id))
		}
		return nil
	}
	defer func() {
		svc.testMaxIndexedCandidates = 0
		svc.testMaxTimeOrderSelectorIDs = 0
		svc.testOnSelectorMaterialize = nil
		svc.testOnIndexPostingVisit = nil
		svc.testReadMessageErr = nil
	}()

	// Narrow window with 4 broad-new + 4 corrupt-other = 8 in-window rows (<= cap=8).
	p0 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/broad",
		SinceUnix:      base.Add(200 * time.Second).Unix(),
		IncludeExpired: true,
		Offset:         0,
		Limit:          2,
	})
	if maxMat > 8 {
		t.Fatalf("narrow window offset=0 materialized %d IDs, want <= 8", maxMat)
	}
	if p0.Total != 4 || !p0.HasMore || len(p0.Messages) != 2 ||
		p0.Messages[0].ID != "broad-new-03" || p0.Messages[1].ID != "broad-new-02" {
		t.Fatalf("narrow window offset=0 = %+v, want [broad-new-03 broad-new-02] total=4", p0)
	}

	maxMat = 0
	p1 := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/broad",
		SinceUnix:      base.Add(200 * time.Second).Unix(),
		IncludeExpired: true,
		Offset:         1,
		Limit:          2,
	})
	if maxMat > 8 {
		t.Fatalf("narrow window offset=1 materialized %d IDs, want <= 8", maxMat)
	}
	if p1.Total != 4 || !p1.HasMore || len(p1.Messages) != 2 ||
		p1.Messages[0].ID != "broad-new-02" || p1.Messages[1].ID != "broad-new-01" {
		t.Fatalf("narrow window offset=1 = %+v, want [broad-new-02 broad-new-01] total=4", p1)
	}

	// 2. Both broad selector (|S|=12 > cap=3) AND broad time window (|T|=8 > cap=3):
	// MUST NOT restart selector postings per timestamp chunk (linear O(|S|) visits, not
	// O(ceil(|T|/cap) * |S|)), keeps materialized memory <= 3, and NEVER decodes corrupt-other-*.
	svc.testMaxTimeOrderSelectorIDs = 3
	svc.testReadMessageErr = func(id []byte) error {
		if strings.HasPrefix(string(id), "corrupt-other-") {
			return fmt.Errorf("unrelated repo row %s must not be read", string(id))
		}
		return nil
	}
	maxMat = 0
	postingVisits = 0
	pBroad := mustListMessagesPage(t, svc, ctx, MessageListOptions{
		Repo:           "tree-db/broad",
		SinceUnix:      base.Add(200 * time.Second).Unix(),
		IncludeExpired: true,
		Offset:         0,
		Limit:          2,
	})
	if maxMat > 3 {
		t.Fatalf("broad-both materialized %d IDs, want <= 3", maxMat)
	}
	// Linear visits: initial legacyCap(<=3) + sortedIDSet cap(<=4) + direct selector pass(12) <= 24
	// (vs quadratic chunk restarts which would replay all 12 postings per 3-row chunk).
	if postingVisits > 24 {
		t.Fatalf("broad-both visited %d selector postings, want <= 24 (no per-chunk selector restarts)", postingVisits)
	}
	if pBroad.Total != 4 || !pBroad.HasMore || len(pBroad.Messages) != 2 ||
		pBroad.Messages[0].ID != "broad-new-03" || pBroad.Messages[1].ID != "broad-new-02" {
		t.Fatalf("broad-both offset=0 = %+v, want [broad-new-03 broad-new-02] total=4", pBroad)
	}
}

func TestListMessages_BestEffortPostingErrorFallsBackToFullScan(t *testing.T) {
	svc, closeFn := openTestCoord(t)
	defer closeFn()
	ctx := context.Background()

	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	var ids []string
	for i := 0; i < 6; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice",
			ToAgentID:   "bob",
			Repo:        "tree-db/posting-err",
			Subject:     fmt.Sprintf("m-%d", i),
			Body:        "body",
		})
		if err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		ids = append(ids, rec.ID)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(60 * time.Second) })

	simErr := errors.New("simulated posting traversal error")
	svc.testPostingCursorErr = func(index string, visits int) error {
		if index == "repo_lower" && visits == 2 {
			return simErr
		}
		return nil
	}
	defer func() { svc.testPostingCursorErr = nil }()

	// Best-effort ListMessages MUST fall back to full scan and return all 6 readable matches
	// instead of silently returning the 1-item prefix visited before the posting error.
	got := svc.ListMessages(ctx, MessageListOptions{
		Repo:           "tree-db/posting-err",
		IncludeExpired: true,
		Limit:          10,
	})
	if len(got) != 6 || got[0].ID != ids[5] || got[5].ID != ids[0] {
		t.Fatalf("best-effort ListMessages on posting error = %+v, want all 6 messages", got)
	}

	// Strict ListMessagesPage MUST propagate the posting traversal error.
	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:           "tree-db/posting-err",
		IncludeExpired: true,
		Limit:          10,
	}); !errors.Is(err, simErr) {
		t.Fatalf("strict ListMessagesPage err = %v, want %v", err, simErr)
	}
}

func TestSelectPageFromIDStream_DeepNonMonotonicRejectsExcessiveRescanBudget(t *testing.T) {
	ctx := context.Background()
	docs := make(map[string]MessageRecord, 30)
	order := make([]string, 0, 30)
	for i := 0; i < 30; i++ {
		id := fmt.Sprintf("nm-budget-%02d", i)
		docs[id] = MessageRecord{
			ID:        id,
			CreatedAt: int64(2000 - i), // reverse order -> non-monotonic
		}
		order = append(order, id)
	}
	passes := 0
	stream := func(emit func(id string) error) (bool, bool, error) {
		passes++
		for _, id := range order {
			if err := emit(id); err != nil {
				return true, true, err
			}
		}
		return true, true, nil
	}
	readAndMatch := func(id []byte) (MessageRecord, bool, error) {
		rec, ok := docs[string(id)]
		return rec, ok, nil
	}

	// offset=20, limit=2, windowCap=4 -> neededHeapPasses=6 > maxNonMonotonicHeapPasses(4)
	// with tryTimeOrdered declining (nil) MUST fail fast with ErrDeepOffsetBudgetExceeded
	// after Pass 1 instead of running 6 full-stream rescans.
	_, handled, err := selectPageFromIDStream(
		ctx, 20, 2, "", 4, nil, nil, stream, nil, readAndMatch,
	)
	if !handled || !errors.Is(err, ErrDeepOffsetBudgetExceeded) {
		t.Fatalf("expected ErrDeepOffsetBudgetExceeded, got handled=%v err=%v", handled, err)
	}
	if passes != 1 {
		t.Fatalf("expected 1 stream pass before budget rejection, got %d", passes)
	}
}

func TestListMessagesPage_ReadOnlyNormalizedIndexesMissingFieldsKeepsSenderParticipantVisible(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	// Create ColAgentMessages with ALL 4 normalized index definitions present, plus created_at.
	if _, err := mgr.CreateCollection(&collections.CollectionMeta{
		Name: ColAgentMessages,
		Indexes: []collections.IndexDefinition{
			{Name: "repo_lower", Field: "repo_lower", ValueType: collections.IndexValueString},
			{Name: "to_lower", Field: "to_lower", ValueType: collections.IndexValueString},
			{Name: "from_lower", Field: "from_lower", ValueType: collections.IndexValueString},
			{Name: "thread_lower", Field: "thread_lower", ValueType: collections.IndexValueString},
			{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
		},
	}); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("CreateCollection: %v", err)
	}
	col, err := mgr.OpenCollection(ColAgentMessages)
	if err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("OpenCollection: %v", err)
	}
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC).Unix()
	// Legacy row has raw from_agent_id/to_agent_id WITHOUT backfilled from_lower/to_lower.
	rawDoc := fmt.Sprintf(
		`{"id":"legacy-unbackfilled-1","from_agent_id":"Alice","to_agent_id":"Bob","repo":"tree-db/ro","subject":"hi","body":"legacy","created_at":%d,"expires_at":%d}`,
		now, now+86400,
	)
	if _, err := doccodec.InsertJSON(col, []byte("legacy-unbackfilled-1"), []byte(rawDoc)); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("InsertJSON: %v", err)
	}
	if err := mgr.FlushAll(); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("FlushAll: %v", err)
	}
	if err := backend.Checkpoint(); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("Checkpoint: %v", err)
	}
	_ = mgr.Close()
	if err := closeFn(); err != nil {
		t.Fatalf("closeFn: %v", err)
	}

	roOpts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	roOpts.ReadOnly = true
	roOpts.BackgroundCheckpointInterval = -1
	roOpts.BackgroundCheckpointIdleDuration = -1
	roOpts.BackgroundIndexVacuumInterval = -1
	roBackend, roCloseFn, err := treedb.OpenBackendWithCachedLeafLog(roOpts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog readOnly: %v", err)
	}
	defer func() { _ = roCloseFn() }()
	roMgr := collections.NewCollectionManager(roBackend)
	defer func() { _ = roMgr.Close() }()
	roSvc, err := OpenOnManager(roMgr, nil, true)
	if err != nil {
		t.Fatalf("OpenOnManager readOnly: %v", err)
	}
	defer roSvc.Close()
	roSvc.SetNowFunc(func() time.Time { return time.Unix(now+60, 0).UTC() })

	pgSender := mustListMessagesPage(t, roSvc, context.Background(), MessageListOptions{
		Sender:         "alice",
		IncludeExpired: true,
		Limit:          10,
	})
	if pgSender.Total != 1 || len(pgSender.Messages) != 1 || pgSender.Messages[0].ID != "legacy-unbackfilled-1" {
		t.Fatalf("read-only Sender query = %+v, want [legacy-unbackfilled-1] total=1", pgSender)
	}
	pgParticipant := mustListMessagesPage(t, roSvc, context.Background(), MessageListOptions{
		Participant:    "bob",
		IncludeExpired: true,
		Limit:          10,
	})
	if pgParticipant.Total != 1 || len(pgParticipant.Messages) != 1 || pgParticipant.Messages[0].ID != "legacy-unbackfilled-1" {
		t.Fatalf("read-only Participant query = %+v, want [legacy-unbackfilled-1] total=1", pgParticipant)
	}
}

func TestListMessagesFeed_IndexedReadAndScanErrorsPropagateAndFullScanSkipsCorruptTemplateV1(t *testing.T) {
	// Part 1 & 2: Indexed feed path propagates BOTH index-scan errors and per-doc
	// GetIntoWithFormat read failures (never silently omitting rows or falling back
	// to a full scan), while still skipping corrupt TemplateV1 payloads best-effort.
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now.Add(-3 * time.Minute) })
	m1, err := svc.SendMessage(ctx, SendMessageInput{FromAgentID: "alice", ToAgentID: "bob", Body: "first"})
	if err != nil {
		t.Fatalf("SendMessage m1: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return now.Add(-2 * time.Minute) })
	m2, err := svc.SendMessage(ctx, SendMessageInput{FromAgentID: "alice", ToAgentID: "bob", Body: "second"})
	if err != nil {
		t.Fatalf("SendMessage m2: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return now.Add(-1 * time.Minute) })
	m3, err := svc.SendMessage(ctx, SendMessageInput{FromAgentID: "alice", ToAgentID: "bob", Body: "third"})
	if err != nil {
		t.Fatalf("SendMessage m3: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return now })

	// 1a. Indexed posting cursor error must fail ListMessagesFeed immediately without falling back to full scan.
	beforeFull := svc.IndexStats().FullScanQueries
	idxErr := errors.New("injected-index-scan-err")
	svc.SetIndexPostingErrorHookForTest(func(index string, visits int) error {
		if index == "created_at" && visits == 1 {
			return idxErr
		}
		return nil
	})
	if _, err := svc.ListMessagesFeed(ctx, MessageListOptions{IncludeExpired: true, Limit: 2}); !errors.Is(err, idxErr) {
		t.Fatalf("ListMessagesFeed index scan err = %v, want %v", err, idxErr)
	}
	if afterFull := svc.IndexStats().FullScanQueries; afterFull != beforeFull {
		t.Fatalf("ListMessagesFeed fell back to full scan on indexed store error: fullScans %d -> %d", beforeFull, afterFull)
	}
	svc.SetIndexPostingErrorHookForTest(nil)

	// 1b. Isolated indexed document read error (GetIntoWithFormat) is skipped best-effort by
	// ListMessagesFeed and ListMessagesPageBestEffort so legacy requests & feeds retain
	// readable rows, while strict ListMessagesPage fails and context cancellation propagates.
	readErr := errors.New("injected-doc-read-err")
	svc.SetMessageReadErrorHookForTest(func(id []byte) error {
		if string(id) == m2.ID {
			return readErr
		}
		return nil
	})
	feedReadSkip, err := svc.ListMessagesFeed(ctx, MessageListOptions{IncludeExpired: true, Limit: 10})
	if err != nil {
		t.Fatalf("ListMessagesFeed failed on isolated doc read error: %v", err)
	}
	if feedReadSkip.HasMore || len(feedReadSkip.Messages) != 2 || feedReadSkip.Messages[0].ID != m3.ID || feedReadSkip.Messages[1].ID != m1.ID {
		t.Fatalf("ListMessagesFeed isolated doc read skip = %+v, want [%s, %s] has_more=false", feedReadSkip, m3.ID, m1.ID)
	}
	bestReadSkip, err := svc.ListMessagesPageBestEffort(ctx, MessageListOptions{IncludeExpired: true, Limit: 10})
	if err != nil {
		t.Fatalf("ListMessagesPageBestEffort failed on isolated doc read error: %v", err)
	}
	if bestReadSkip.Total != 2 || len(bestReadSkip.Messages) != 2 || bestReadSkip.Messages[0].ID != m3.ID || bestReadSkip.Messages[1].ID != m1.ID {
		t.Fatalf("ListMessagesPageBestEffort isolated doc read skip = %+v, want [%s, %s] total=2", bestReadSkip, m3.ID, m1.ID)
	}
	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{IncludeExpired: true, Limit: 10}); !errors.Is(err, readErr) {
		t.Fatalf("strict ListMessagesPage doc read err = %v, want %v", err, readErr)
	}
	canceledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	if _, err := svc.ListMessagesFeed(canceledCtx, MessageListOptions{IncludeExpired: true, Limit: 2}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ListMessagesFeed err = %v, want context.Canceled", err)
	}
	svc.SetMessageReadErrorHookForTest(nil)

	// 1c. Corrupt TemplateV1 payload on indexed feed path IS skipped best-effort while ListMessagesPage fails strictly.
	svc.testCorruptTemplatePayload = func(id []byte) bool { return string(id) == m2.ID }
	feedSkip, err := svc.ListMessagesFeed(ctx, MessageListOptions{IncludeExpired: true, Limit: 10})
	if err != nil {
		t.Fatalf("ListMessagesFeed with corrupt TemplateV1 payload failed: %v", err)
	}
	if feedSkip.HasMore || len(feedSkip.Messages) != 2 || feedSkip.Messages[0].ID != m3.ID || feedSkip.Messages[1].ID != m1.ID {
		t.Fatalf("ListMessagesFeed skipped corrupt row = %+v, want [%s, %s] has_more=false", feedSkip, m3.ID, m1.ID)
	}
	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{IncludeExpired: true, Limit: 10}); err == nil {
		t.Fatalf("ListMessagesPage with corrupt TemplateV1 payload succeeded, want error")
	}
	svc.testCorruptTemplatePayload = nil

	// Part 3: Read-only TemplateV1 collection WITHOUT created_at index (forces full-scan path):
	// ListMessagesFeed must skip a real corrupt middle TemplateV1 document and return readable
	// rows on BOTH sides, while ListMessagesPage stays strict and cancellation/store errors propagate.
	dir := t.TempDir()
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	if _, err := mgr.CreateCollection(&collections.CollectionMeta{
		Name: ColAgentMessages,
		Options: collections.CollectionOptions{
			DocumentFormat: collections.DocumentFormatTemplateV1,
		},
	}); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("CreateCollection: %v", err)
	}
	col, err := mgr.OpenCollection(ColAgentMessages)
	if err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("OpenCollection: %v", err)
	}
	baseTS := now.Unix()
	for idx, id := range []string{"ro-msg-1", "ro-msg-2", "ro-msg-3"} {
		doc := fmt.Sprintf(
			`{"id":%q,"from_agent_id":"alice","to_agent_id":"bob","body":"row-%d","created_at":%d,"expires_at":%d}`,
			id, idx+1, baseTS+int64(idx*10), baseTS+86400,
		)
		if _, err := doccodec.InsertJSON(col, []byte(id), []byte(doc)); err != nil {
			_ = mgr.Close()
			_ = closeFn()
			t.Fatalf("InsertJSON(%s): %v", id, err)
		}
	}
	if err := mgr.FlushAll(); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("FlushAll: %v", err)
	}
	if err := backend.Checkpoint(); err != nil {
		_ = mgr.Close()
		_ = closeFn()
		t.Fatalf("Checkpoint: %v", err)
	}
	_ = mgr.Close()
	if err := closeFn(); err != nil {
		t.Fatalf("closeFn: %v", err)
	}

	roOpts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	roOpts.ReadOnly = true
	roOpts.BackgroundCheckpointInterval = -1
	roOpts.BackgroundCheckpointIdleDuration = -1
	roOpts.BackgroundIndexVacuumInterval = -1
	roBackend, roCloseFn, err := treedb.OpenBackendWithCachedLeafLog(roOpts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog readOnly: %v", err)
	}
	defer func() { _ = roCloseFn() }()
	roMgr := collections.NewCollectionManager(roBackend)
	defer func() { _ = roMgr.Close() }()
	roSvc, err := OpenOnManager(roMgr, nil, true)
	if err != nil {
		t.Fatalf("OpenOnManager readOnly: %v", err)
	}
	defer roSvc.Close()
	roSvc.SetNowFunc(func() time.Time { return time.Unix(baseTS+100, 0).UTC() })

	// Inject corrupt TD1D bytes for middle row ro-msg-2 before full-scan materialization.
	roSvc.testCorruptTemplatePayload = func(id []byte) bool {
		return bytes.Equal(id, []byte("ro-msg-2"))
	}
	defer func() { roSvc.testCorruptTemplatePayload = nil }()

	roFeed, err := roSvc.ListMessagesFeed(ctx, MessageListOptions{IncludeExpired: true, Limit: 10})
	if err != nil {
		t.Fatalf("read-only full-scan ListMessagesFeed failed on corrupt TemplateV1 row: %v", err)
	}
	if len(roFeed.Messages) != 2 || roFeed.Messages[0].ID != "ro-msg-3" || roFeed.Messages[1].ID != "ro-msg-1" {
		t.Fatalf("read-only full-scan ListMessagesFeed = %+v, want [ro-msg-3, ro-msg-1]", roFeed)
	}
	if _, err := roSvc.ListMessagesPage(ctx, MessageListOptions{IncludeExpired: true, Limit: 10}); err == nil {
		t.Fatalf("read-only full-scan ListMessagesPage succeeded on corrupt TemplateV1 row, want error")
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := roSvc.ListMessagesFeed(canceledCtx, MessageListOptions{IncludeExpired: true, Limit: 10}); !errors.Is(err, context.Canceled) {
		t.Fatalf("read-only canceled ListMessagesFeed err = %v, want context.Canceled", err)
	}
	_ = roCloseFn()
	if _, err := roSvc.ListMessagesFeed(ctx, MessageListOptions{IncludeExpired: true, Limit: 10}); err == nil {
		t.Fatalf("closed read-only ListMessagesFeed succeeded, want store error")
	}
}

func TestListMessagesPage_MonotonicLegacyTailUsesPositionalPaging(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)

	// Insert 12 monotonic legacy IDs (in ascending ID order AND ascending CreatedAt order)
	// under repo "tree-db/legacy-tail" so flushLegacy emits a deterministic, monotonic tail.
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("zlegacy-%02d", i)
		ts := base.Add(time.Duration(i*10) * time.Second).Unix()
		rec := MessageRecord{
			ID:          id,
			FromAgentID: "alice",
			FromLower:   "alice",
			ToAgentID:   "bob",
			ToLower:     "bob",
			Repo:        "tree-db/legacy-tail",
			RepoLower:   "tree-db/legacy-tail",
			ThreadID:    "legacy-tail-th",
			ThreadLower: "legacy-tail-th",
			Body:        fmt.Sprintf("legacy-%02d", i),
			Priority:    "normal",
			CreatedAt:   ts,
			ExpiresAt:   ts + 86400,
		}
		raw, err := jsoncodec.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal %s: %v", id, err)
		}
		if _, err := doccodec.InsertJSON(svc.msgCol, []byte(id), raw); err != nil {
			t.Fatalf("InsertJSON %s: %v", id, err)
		}
	}
	svc.SetNowFunc(func() time.Time { return base.Add(5 * time.Minute) })

	// Force time-ordered fallback to decline (both |S| and |T| > 1) AND cap selection window
	// so non-monotonic heap passes would exceed maxNonMonotonicHeapPasses (offset=9, limit=2 -> 6 passes > 4).
	svc.testMaxTimeOrderSelectorIDs = 1
	svc.testSelectionWindowCap = 1
	passes := 0
	svc.testOnStreamPass = func() { passes++ }

	pg, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:           "tree-db/legacy-tail",
		SinceUnix:      base.Unix(),
		IncludeExpired: true,
		Offset:         9,
		Limit:          2,
	})
	if err != nil {
		t.Fatalf("monotonic legacy tail deep-offset ListMessagesPage failed: %v", err)
	}
	if passes != 2 {
		t.Fatalf("expected 2-pass positional paging on monotonic legacy tail, got %d passes", passes)
	}
	if pg.Total != 12 || !pg.HasMore || len(pg.Messages) != 2 || pg.Messages[0].ID != "zlegacy-02" || pg.Messages[1].ID != "zlegacy-01" {
		t.Fatalf("got page %+v, want [zlegacy-02, zlegacy-01] total=12 has_more=true", pg)
	}
}

func TestDiscoverThreadMessages_SinglePassRepoSamplesCapsAndCorruption(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 17, 0, 0, 0, time.UTC)

	// Older messages in repo B and empty repo, plus 25 newer messages in repo A (with limit=5).
	svc.SetNowFunc(func() time.Time { return base.Add(-100 * time.Second) })
	emptyMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "*",
		ThreadID:    "disc-shared",
		Subject:     "Fleet thread",
		Body:        "empty repo message",
	})
	if err != nil {
		t.Fatalf("SendMessage empty: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(-90 * time.Second) })
	repoBMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "worker-b",
		ToAgentID:   "owner",
		Repo:        "org/beta",
		ThreadID:    "disc-shared",
		Subject:     "Beta thread",
		Body:        "older repo B message",
	})
	if err != nil {
		t.Fatalf("SendMessage beta: %v", err)
	}
	var lastRepoA MessageRecord
	for i := 0; i < 10; i++ {
		ts := base.Add(time.Duration(-50+i) * time.Second)
		svc.SetNowFunc(func() time.Time { return ts })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "worker-a",
			ToAgentID:   "owner",
			Repo:        "org/alpha",
			ThreadID:    "disc-shared",
			Subject:     "Alpha thread",
			Body:        fmt.Sprintf("alpha-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage alpha %d: %v", i, err)
		}
		lastRepoA = rec
	}
	svc.SetNowFunc(func() time.Time { return base })

	// 1. Single-pass discovery with limit=5 returns 5 newest messages, has_more=true,
	// repo_discovery_complete=true, and repo_samples covering ALL 3 raw repos (including older beta & empty)!
	disc, err := svc.DiscoverThreadMessages(ctx, MessageListOptions{
		ThreadID:       "disc-shared",
		IncludeExpired: true,
		PreserveRoot:   true,
		Limit:          5,
	})
	if err != nil {
		t.Fatalf("DiscoverThreadMessages: %v", err)
	}
	if disc.RepoDiscoveryComplete == nil || !*disc.RepoDiscoveryComplete {
		t.Fatalf("expected RepoDiscoveryComplete=true, got %+v", disc.RepoDiscoveryComplete)
	}
	if !disc.HasMore || disc.Total != 12 || len(disc.Messages) != 5 || disc.Messages[0].ID != lastRepoA.ID {
		t.Fatalf("unexpected discovery page: total=%d has_more=%v len=%d", disc.Total, disc.HasMore, len(disc.Messages))
	}
	sampleRepos := map[string]string{}
	for _, s := range disc.RepoSamples {
		sampleRepos[strings.ToLower(strings.TrimSpace(s.Repo))] = s.ID
	}
	if len(sampleRepos) != 3 || sampleRepos["org/alpha"] != lastRepoA.ID || sampleRepos["org/beta"] != repoBMsg.ID || sampleRepos[""] != emptyMsg.ID {
		t.Fatalf("unexpected repo_samples: %+v", sampleRepos)
	}

	// 2. Scan-row cap exceeded marks RepoDiscoveryComplete=false without failing.
	svc.SetThreadDiscoveryCapsForTest(4, 64)
	cappedScan, err := svc.DiscoverThreadMessages(ctx, MessageListOptions{
		ThreadID:       "disc-shared",
		IncludeExpired: true,
		Limit:          5,
	})
	if err != nil {
		t.Fatalf("DiscoverThreadMessages scan cap: %v", err)
	}
	if cappedScan.RepoDiscoveryComplete == nil || *cappedScan.RepoDiscoveryComplete || !cappedScan.HasMore {
		t.Fatalf("expected scan-capped discovery incomplete+has_more, got complete=%v has_more=%v", cappedScan.RepoDiscoveryComplete, cappedScan.HasMore)
	}

	// 3. Distinct-repo cap exceeded marks RepoDiscoveryComplete=false and caps samples at maxRepos.
	svc.SetThreadDiscoveryCapsForTest(100, 2)
	cappedRepos, err := svc.DiscoverThreadMessages(ctx, MessageListOptions{
		ThreadID:       "disc-shared",
		IncludeExpired: true,
		Limit:          5,
	})
	if err != nil {
		t.Fatalf("DiscoverThreadMessages repo cap: %v", err)
	}
	if cappedRepos.RepoDiscoveryComplete == nil || *cappedRepos.RepoDiscoveryComplete || len(cappedRepos.RepoSamples) != 2 {
		t.Fatalf("expected repo-capped discovery incomplete with 2 samples, got complete=%v len=%d", cappedRepos.RepoDiscoveryComplete, len(cappedRepos.RepoSamples))
	}
	svc.SetThreadDiscoveryCapsForTest(0, 0)

	// 4. Corrupt TemplateV1 payload on one row skips the row and marks RepoDiscoveryComplete=false (fail-closed).
	svc.testCorruptTemplatePayload = func(id []byte) bool { return string(id) == repoBMsg.ID }
	corruptDisc, err := svc.DiscoverThreadMessages(ctx, MessageListOptions{
		ThreadID:       "disc-shared",
		IncludeExpired: true,
		Limit:          5,
	})
	svc.testCorruptTemplatePayload = nil
	if err != nil {
		t.Fatalf("DiscoverThreadMessages corrupt payload: %v", err)
	}
	if corruptDisc.RepoDiscoveryComplete == nil || *corruptDisc.RepoDiscoveryComplete {
		t.Fatalf("expected corrupt payload to mark RepoDiscoveryComplete=false, got %v", corruptDisc.RepoDiscoveryComplete)
	}

	// 5. Store/document read errors propagate strictly.
	readErr := errors.New("discover-doc-read-err")
	svc.SetMessageReadErrorHookForTest(func(id []byte) error {
		if string(id) == repoBMsg.ID {
			return readErr
		}
		return nil
	})
	if _, err := svc.DiscoverThreadMessages(ctx, MessageListOptions{ThreadID: "disc-shared", IncludeExpired: true, Limit: 5}); !errors.Is(err, readErr) {
		t.Fatalf("DiscoverThreadMessages read error = %v, want %v", err, readErr)
	}
	svc.SetMessageReadErrorHookForTest(nil)

	// 6. Invalid discovery arguments (including unsupported message filters) fail closed with ErrInvalidThreadDiscovery.
	badOpts := []MessageListOptions{
		{},
		{ThreadID: "disc-shared", Repo: "org/alpha"},
		{ThreadID: "disc-shared", RepoEmptyOnly: true},
		{ThreadID: "disc-shared", Offset: 1},
		{ThreadID: "disc-shared", AgentID: "bob"},
		{ThreadID: "disc-shared", Sender: "alice"},
		{ThreadID: "disc-shared", Participant: "alice"},
		{ThreadID: "disc-shared", BroadcastOnly: true},
		{ThreadID: "disc-shared", TaskRef: "pr:1"},
		{ThreadID: "disc-shared", Priority: "urgent"},
		{ThreadID: "disc-shared", Query: "alpha"},
	}
	for i, bad := range badOpts {
		if _, err := svc.DiscoverThreadMessages(ctx, bad); !errors.Is(err, ErrInvalidThreadDiscovery) {
			t.Fatalf("badOpts[%d] (%+v) err = %v, want ErrInvalidThreadDiscovery", i, bad, err)
		}
	}

	// 7. Read-only / fallback discovery charges EVERY raw row (non-matching AND corrupt)
	// against maxScanRows BEFORE materialization and marks RepoDiscoveryComplete=false.
	dir := t.TempDir()
	roBaseOpts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	roBaseOpts.BackgroundCheckpointInterval = -1
	roBaseOpts.BackgroundCheckpointIdleDuration = -1
	roBaseOpts.BackgroundIndexVacuumInterval = -1
	be, closeBe, err := treedb.OpenBackendWithCachedLeafLog(roBaseOpts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog: %v", err)
	}
	mgr := collections.NewCollectionManager(be)
	if _, err := mgr.CreateCollection(&collections.CollectionMeta{
		Name: ColAgentMessages,
		Options: collections.CollectionOptions{
			DocumentFormat: collections.DocumentFormatTemplateV1,
		},
	}); err != nil {
		_ = mgr.Close()
		_ = closeBe()
		t.Fatalf("CreateCollection: %v", err)
	}
	msgCol, err := mgr.OpenCollection(ColAgentMessages)
	if err != nil {
		_ = mgr.Close()
		_ = closeBe()
		t.Fatalf("OpenCollection: %v", err)
	}
	baseTS := base.Unix()
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("ro-disc-%02d", i)
		th := "unrelated-thread"
		if i == 5 {
			th = "target-tail-thread"
		}
		doc := fmt.Sprintf(
			`{"id":%q,"thread_id":%q,"from_agent_id":"alice","to_agent_id":"bob","repo":"org/tail","body":"msg","created_at":%d,"expires_at":%d}`,
			id, th, baseTS+int64(i), baseTS+86400,
		)
		if _, err := doccodec.InsertJSON(msgCol, []byte(id), []byte(doc)); err != nil {
			_ = mgr.Close()
			_ = closeBe()
			t.Fatalf("InsertJSON(%s): %v", id, err)
		}
	}
	// Also insert a corrupt JSON legacy row (valid indexed fields, bad non-indexed field type)
	// so opening writable reconciles indexes cleanly while backfill marks incomplete.
	if _, err := doccodec.InsertJSON(msgCol, []byte("ro-disc-01-corrupt"), []byte(fmt.Sprintf(`{"id":"ro-disc-01-corrupt","created_at":%d,"ack_count":"not-an-int"}`, baseTS))); err != nil {
		_ = mgr.Close()
		_ = closeBe()
		t.Fatalf("InsertJSON corrupt: %v", err)
	}
	if err := mgr.FlushAll(); err != nil {
		_ = mgr.Close()
		_ = closeBe()
		t.Fatalf("FlushAll: %v", err)
	}
	if err := be.Checkpoint(); err != nil {
		_ = mgr.Close()
		_ = closeBe()
		t.Fatalf("Checkpoint: %v", err)
	}
	_ = mgr.Close()
	if err := closeBe(); err != nil {
		t.Fatalf("closeBe: %v", err)
	}

	// 7a. Read-only fallback with maxScanRows=3 must stop after 3 raw rows (BEFORE reaching
	// ro-disc-05) and NOT materialize rows past the budget.
	roOpts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	roOpts.ReadOnly = true
	roOpts.BackgroundCheckpointInterval = -1
	roOpts.BackgroundCheckpointIdleDuration = -1
	roOpts.BackgroundIndexVacuumInterval = -1
	roBe, roClose, err := treedb.OpenBackendWithCachedLeafLog(roOpts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog ro: %v", err)
	}
	roMgr := collections.NewCollectionManager(roBe)
	roSvc, err := OpenOnManager(roMgr, nil, true)
	if err != nil {
		_ = roMgr.Close()
		_ = roClose()
		t.Fatalf("OpenOnManager ro: %v", err)
	}
	roSvc.SetNowFunc(func() time.Time { return base.Add(time.Minute) })
	roSvc.SetThreadDiscoveryCapsForTest(3, 64)
	rawVisited := 0
	roSvc.testOnFallbackRawRow = func() {
		rawVisited++
	}
	roDisc, err := roSvc.DiscoverThreadMessages(ctx, MessageListOptions{
		ThreadID:       "target-tail-thread",
		IncludeExpired: true,
		Limit:          10,
	})
	roSvc.testOnFallbackRawRow = nil
	roSvc.Close()
	_ = roMgr.Close()
	_ = roClose()
	if err != nil {
		t.Fatalf("read-only bounded DiscoverThreadMessages: %v", err)
	}
	if rawVisited != 3 {
		t.Fatalf("read-only fallback materialized %d raw rows, want exactly 3 (pre-filter budget)", rawVisited)
	}
	if roDisc.RepoDiscoveryComplete == nil || *roDisc.RepoDiscoveryComplete || !roDisc.HasMore {
		t.Fatalf("expected truncated read-only discovery incomplete+has_more, got complete=%v has_more=%v", roDisc.RepoDiscoveryComplete, roDisc.HasMore)
	}

	// 7b. Writable reopen on the store containing ro-disc-01-corrupt sets
	// recipientIDKeysBackfillIncomplete=true; even though thread_lower exists after
	// OpenOnManager, DiscoverThreadMessages MUST NOT trust thread_lower as complete.
	rwBe, rwClose, err := treedb.OpenBackendWithCachedLeafLog(roBaseOpts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog rw: %v", err)
	}
	defer func() { _ = rwClose() }()
	rwMgr := collections.NewCollectionManager(rwBe)
	defer func() { _ = rwMgr.Close() }()
	rwSvc, err := OpenOnManager(rwMgr, nil, false)
	if err != nil {
		t.Fatalf("OpenOnManager rw: %v", err)
	}
	defer rwSvc.Close()
	if !rwSvc.recipientIDKeysBackfillIncomplete.Load() {
		t.Fatalf("expected recipientIDKeysBackfillIncomplete=true after corrupt legacy row")
	}
	rwSvc.SetNowFunc(func() time.Time { return base.Add(time.Minute) })
	rwDisc, err := rwSvc.DiscoverThreadMessages(ctx, MessageListOptions{
		ThreadID:       "target-tail-thread",
		IncludeExpired: true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("DiscoverThreadMessages after incomplete backfill: %v", err)
	}
	if rwDisc.RepoDiscoveryComplete == nil || *rwDisc.RepoDiscoveryComplete {
		t.Fatalf("expected RepoDiscoveryComplete=false after incomplete backfill, got %v", rwDisc.RepoDiscoveryComplete)
	}
}

func TestListMessagesPage_PartialFinalPageFitsBudgetAndKeysetCursorContinuesPastBudget(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)

	// Insert 8 non-monotonic legacy IDs (ID order reverses CreatedAt order) under repo
	// "tree-db/cursor" so non-monotonic heap passes are exercised with windowCap=2.
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("nm-%02d", 7-i) // nm-07 oldest .. nm-00 newest (reversed vs CreatedAt)
		ts := base.Add(time.Duration(i*10) * time.Second).Unix()
		rec := MessageRecord{
			ID:          id,
			FromAgentID: "alice",
			FromLower:   "alice",
			ToAgentID:   "bob",
			ToLower:     "bob",
			Repo:        "tree-db/cursor",
			RepoLower:   "tree-db/cursor",
			Body:        fmt.Sprintf("msg-%d", i),
			Priority:    "normal",
			CreatedAt:   ts,
			ExpiresAt:   ts + 86400,
		}
		raw, err := jsoncodec.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal %s: %v", id, err)
		}
		if _, err := doccodec.InsertJSON(svc.msgCol, []byte(id), raw); err != nil {
			t.Fatalf("InsertJSON %s: %v", id, err)
		}
	}
	svc.SetNowFunc(func() time.Time { return base.Add(5 * time.Minute) })
	// Disable time-ordered fallback and set windowCap=2 (max 4 passes = 8 rows).
	svc.testMaxTimeOrderSelectorIDs = 1
	svc.testSelectionWindowCap = 2

	// 1. Final partial page with offset=7, limit=2, windowCap=2 over 8 rows:
	// offset+limit=9 would estimate ceil(9/2)=5 passes (>4) and fail, but
	// min(offset+limit, nonRootTotal)=8 fits in exactly 4 heap passes and MUST succeed!
	pgPartial, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:           "tree-db/cursor",
		IncludeExpired: true,
		Offset:         7,
		Limit:          2,
	})
	if err != nil {
		t.Fatalf("final partial page within budget failed: %v", err)
	}
	if pgPartial.Total != 8 || pgPartial.HasMore || len(pgPartial.Messages) != 1 || pgPartial.Messages[0].ID != "nm-07" {
		t.Fatalf("partial final page = %+v, want [nm-07] total=8 has_more=false", pgPartial)
	}

	// 2. With windowCap=1 and limit=1 (max 4 passes = 4 rows), offset=5 exceeds the offset budget,
	// while filter-preserving keyset cursor pagination (offset=0 + BeforeCreatedAt/BeforeID)
	// reaches ALL 8 rows in 1 pass per page without hitting ErrDeepOffsetBudgetExceeded!
	svc.testSelectionWindowCap = 1
	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:           "tree-db/cursor",
		IncludeExpired: true,
		Offset:         5,
		Limit:          1,
	}); !errors.Is(err, ErrDeepOffsetBudgetExceeded) {
		t.Fatalf("offset=5 limit=1 windowCap=1 err = %v, want ErrDeepOffsetBudgetExceeded", err)
	}

	var walked []string
	var cursorTS int64
	var cursorID string
	for {
		pg, err := svc.ListMessagesPage(ctx, MessageListOptions{
			Repo:            "tree-db/cursor",
			IncludeExpired:  true,
			BeforeCreatedAt: cursorTS,
			BeforeID:        cursorID,
			Offset:          0,
			Limit:           2,
		})
		if err != nil {
			t.Fatalf("cursor page after (%d,%q): %v", cursorTS, cursorID, err)
		}
		for _, m := range pg.Messages {
			walked = append(walked, m.ID)
		}
		if !pg.HasMore || len(pg.Messages) == 0 {
			break
		}
		last := pg.Messages[len(pg.Messages)-1]
		cursorTS = last.CreatedAt
		cursorID = last.ID
	}
	wantOrder := []string{"nm-00", "nm-01", "nm-02", "nm-03", "nm-04", "nm-05", "nm-06", "nm-07"}
	if !reflect.DeepEqual(walked, wantOrder) {
		t.Fatalf("cursor-walked IDs = %v, want %v", walked, wantOrder)
	}
}

func TestListMessagesPage_BeforeCreatedAtPrunesNewerRowsBeforeDecode(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	base := time.Date(2026, 12, 29, 19, 0, 0, 0, time.UTC)

	// Older standard messages at t=100, t=200, t=300 in repo "tree-db/prune".
	svc.SetNowFunc(func() time.Time { return base.Add(100 * time.Second) })
	m1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/prune", ThreadID: "prune-th", Body: "m1",
	})
	if err != nil {
		t.Fatalf("SendMessage m1: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(200 * time.Second) })
	m2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/prune", ThreadID: "prune-th", Body: "m2",
	})
	if err != nil {
		t.Fatalf("SendMessage m2: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(300 * time.Second) })
	m3, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/prune", ThreadID: "prune-th", Body: "m3",
	})
	if err != nil {
		t.Fatalf("SendMessage m3: %v", err)
	}

	// Newer standard message at t=500 AND newer legacy ID message at t=520 in the same repo.
	svc.SetNowFunc(func() time.Time { return base.Add(500 * time.Second) })
	mNewerStd, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/prune", ThreadID: "prune-th", Body: "newer-std",
	})
	if err != nil {
		t.Fatalf("SendMessage newer-std: %v", err)
	}
	newerLegacyTS := base.Add(520 * time.Second).Unix()
	newerLegacyRec := MessageRecord{
		ID:          "legacy-newer-520",
		FromAgentID: "alice",
		FromLower:   "alice",
		ToAgentID:   "bob",
		ToLower:     "bob",
		Repo:        "tree-db/prune",
		RepoLower:   "tree-db/prune",
		ThreadID:    "prune-th",
		ThreadLower: "prune-th",
		Body:        "newer-legacy",
		Priority:    "normal",
		CreatedAt:   newerLegacyTS,
		ExpiresAt:   newerLegacyTS + 86400,
	}
	rawLeg, err := jsoncodec.Marshal(newerLegacyRec)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	if _, err := doccodec.InsertJSON(svc.msgCol, []byte(newerLegacyRec.ID), rawLeg); err != nil {
		t.Fatalf("InsertJSON legacy: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return base.Add(600 * time.Second) })

	// Inject strict read failure for BOTH newer rows (and for the root ID when excluded):
	// neither exact-total unfiltered created_at scans nor selector streams may read/decode them.
	svc.testReadMessageErr = func(id []byte) error {
		switch string(id) {
		case mNewerStd.ID, newerLegacyRec.ID:
			return fmt.Errorf("injected error: newer row %s must be pruned by BeforeCreatedAt before decode", string(id))
		}
		return nil
	}
	defer func() { svc.testReadMessageErr = nil }()

	// 1. Unfiltered exact-total created_at scan with BeforeCreatedAt=m3.CreatedAt, BeforeID=m3.ID.
	pgAll, err := svc.ListMessagesPage(ctx, MessageListOptions{
		IncludeExpired:  true,
		BeforeCreatedAt: m3.CreatedAt,
		BeforeID:        m3.ID,
		Limit:           10,
	})
	if err != nil {
		t.Fatalf("unfiltered exact-total cursor page failed: %v", err)
	}
	if pgAll.Total != 2 || len(pgAll.Messages) != 2 || pgAll.Messages[0].ID != m2.ID || pgAll.Messages[1].ID != m1.ID {
		t.Fatalf("unfiltered cursor page = %+v, want [%s, %s] total=2", pgAll, m2.ID, m1.ID)
	}

	// 2. Selector-filtered exact-total query (Repo) MUST prune both standard and legacy newer IDs before decode.
	pgRepo, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:            "tree-db/prune",
		IncludeExpired:  true,
		BeforeCreatedAt: m3.CreatedAt,
		BeforeID:        m3.ID,
		Limit:           10,
	})
	if err != nil {
		t.Fatalf("selector exact-total cursor page failed: %v", err)
	}
	if pgRepo.Total != 2 || len(pgRepo.Messages) != 2 || pgRepo.Messages[0].ID != m2.ID || pgRepo.Messages[1].ID != m1.ID {
		t.Fatalf("selector cursor page = %+v, want [%s, %s] total=2", pgRepo, m2.ID, m1.ID)
	}

	// 3. BeforeCreatedAt without BeforeID uses exclusive upper bound (prunes rows at == BeforeCreatedAt too).
	svc.testReadMessageErr = func(id []byte) error {
		switch string(id) {
		case m3.ID, mNewerStd.ID, newerLegacyRec.ID:
			return fmt.Errorf("injected error: row %s at/above exclusive BeforeCreatedAt must be pruned before decode", string(id))
		}
		return nil
	}
	pgExcl, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:            "tree-db/prune",
		IncludeExpired:  true,
		BeforeCreatedAt: m3.CreatedAt,
		Limit:           10,
	})
	if err != nil {
		t.Fatalf("exclusive BeforeCreatedAt page failed: %v", err)
	}
	if pgExcl.Total != 2 || len(pgExcl.Messages) != 2 || pgExcl.Messages[0].ID != m2.ID || pgExcl.Messages[1].ID != m1.ID {
		t.Fatalf("exclusive BeforeCreatedAt page = %+v, want [%s, %s] total=2", pgExcl, m2.ID, m1.ID)
	}

	// 4. ExcludeRoot skips the root message before decode.
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == m1.ID {
			return fmt.Errorf("injected error: excluded root %s must be skipped before decode", string(id))
		}
		return nil
	}
	// Make m1 a thread root with a reply in thread m1.ID.
	svc.SetNowFunc(func() time.Time { return base.Add(350 * time.Second) })
	reply, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "bob", ToAgentID: "alice", Repo: "tree-db/prune", ThreadID: m1.ID, Body: "reply-to-m1",
	})
	if err != nil {
		t.Fatalf("SendMessage reply: %v", err)
	}
	pgNoRoot, err := svc.ListMessagesPage(ctx, MessageListOptions{
		ThreadID:       m1.ID,
		IncludeExpired: true,
		ExcludeRoot:    true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("ExcludeRoot page failed: %v", err)
	}
	if pgNoRoot.Total != 1 || len(pgNoRoot.Messages) != 1 || pgNoRoot.Messages[0].ID != reply.ID {
		t.Fatalf("ExcludeRoot page = %+v, want [%s] total=1", pgNoRoot, reply.ID)
	}

	// 5. Same-second BeforeCreatedAt + BeforeID skips boundary-second rows with ID >= BeforeID BEFORE decode!
	sameSecTS := base.Add(700 * time.Second)
	svc.SetNowFunc(func() time.Time { return sameSecTS })
	var sameSec []MessageRecord
	for i := 0; i < 4; i++ {
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/same-sec", Body: fmt.Sprintf("ss-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage same-sec %d: %v", i, err)
		}
		sameSec = append(sameSec, rec)
	}
	sort.Slice(sameSec, func(i, j int) bool { return sameSec[i].ID < sameSec[j].ID })
	svc.SetNowFunc(func() time.Time { return base.Add(710 * time.Second) })
	cursor := sameSec[2]
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == cursor.ID || string(id) == sameSec[3].ID {
			return fmt.Errorf("injected error: boundary-second row %s >= cursor %s must be skipped pre-decode", string(id), cursor.ID)
		}
		return nil
	}
	pgSSAll, err := svc.ListMessagesPage(ctx, MessageListOptions{
		IncludeExpired:  true,
		BeforeCreatedAt: cursor.CreatedAt,
		BeforeID:        cursor.ID,
		Limit:           2,
	})
	if err != nil {
		t.Fatalf("unfiltered same-second cursor page failed: %v", err)
	}
	if len(pgSSAll.Messages) != 2 || pgSSAll.Messages[0].ID != sameSec[1].ID || pgSSAll.Messages[1].ID != sameSec[0].ID {
		t.Fatalf("unfiltered same-second page = %+v, want [%s, %s]", pgSSAll, sameSec[1].ID, sameSec[0].ID)
	}
	pgSSRepo, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:            "tree-db/same-sec",
		IncludeExpired:  true,
		BeforeCreatedAt: cursor.CreatedAt,
		BeforeID:        cursor.ID,
		Limit:           2,
	})
	if err != nil {
		t.Fatalf("selector same-second cursor page failed: %v", err)
	}
	if len(pgSSRepo.Messages) != 2 || pgSSRepo.Messages[0].ID != sameSec[1].ID || pgSSRepo.Messages[1].ID != sameSec[0].ID {
		t.Fatalf("selector same-second page = %+v, want [%s, %s]", pgSSRepo, sameSec[1].ID, sameSec[0].ID)
	}
	svc.testReadMessageErr = nil
}

func TestListMessagesFeed_DenseRecentWindowBoundsDocReads(t *testing.T) {
	svc, closeFn := openTestCoord(t)
	defer closeFn()
	ctx := context.Background()

	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	// Seed 40 messages 30 minutes ago (inside the 1h window, outside the 5s window).
	for i := 0; i < 40; i++ {
		svc.SetNowFunc(func() time.Time { return now.Add(-30*time.Minute + time.Duration(i)*time.Second) })
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/dense", Body: fmt.Sprintf("old-%d", i),
		}); err != nil {
			t.Fatalf("SendMessage old %d: %v", i, err)
		}
	}
	// Seed 5 messages in the newest 4 seconds.
	var newest []string
	for i := 0; i < 5; i++ {
		svc.SetNowFunc(func() time.Time { return now.Add(-time.Duration(4-i) * time.Second) })
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/dense", Body: fmt.Sprintf("new-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage new %d: %v", i, err)
		}
		newest = append(newest, rec.ID)
	}
	svc.SetNowFunc(func() time.Time { return now })

	reads := 0
	svc.testReadMessageErr = func([]byte) error {
		reads++
		return nil
	}
	defer func() { svc.testReadMessageErr = nil }()

	pg, err := svc.ListMessagesFeed(ctx, MessageListOptions{Limit: 3})
	if err != nil {
		t.Fatalf("ListMessagesFeed(Limit=3): %v", err)
	}
	if !pg.HasMore || len(pg.Messages) != 3 || pg.Messages[0].ID != newest[4] {
		t.Fatalf("unexpected dense feed page: %+v", pg)
	}
	if reads > 6 {
		t.Fatalf("dense recent feed read %d documents, want <= 6 (must stop in narrow probe without decoding 30m-old rows)", reads)
	}

	// Same-second burst of 60 messages at `now`: ListMessagesFeed(Limit=3) walks
	// collected IDs newest-first and reads EXACTLY 4 documents (limit+1), never all 60!
	svc.SetNowFunc(func() time.Time { return now })
	var burstIDs []string
	for i := 0; i < 60; i++ {
		rec, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/burst", Body: fmt.Sprintf("burst-%02d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage burst %d: %v", i, err)
		}
		burstIDs = append(burstIDs, rec.ID)
	}
	sort.Strings(burstIDs)
	reads = 0
	pgBurst, err := svc.ListMessagesFeed(ctx, MessageListOptions{Limit: 3})
	if err != nil {
		t.Fatalf("ListMessagesFeed(burst, Limit=3): %v", err)
	}
	if !pgBurst.HasMore || len(pgBurst.Messages) != 3 || pgBurst.Messages[0].ID != burstIDs[len(burstIDs)-1] {
		t.Fatalf("unexpected burst feed page: %+v", pgBurst)
	}
	if reads != 4 {
		t.Fatalf("same-second burst feed read %d documents, want exactly 4 (limit+1)", reads)
	}
}

func TestListMessagesPage_LegacyOverflowFallbackRetainsBoundsPreDecode(t *testing.T) {
	svc, closeFn := openTestCoord(t)
	defer closeFn()
	ctx := context.Background()

	base := time.Date(2026, 12, 29, 21, 0, 0, 0, time.UTC)
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("leg-ov-%02d", i)
		ts := base.Add(time.Duration(i*10) * time.Second).Unix()
		rec := MessageRecord{
			ID: id, FromAgentID: "alice", FromLower: "alice", ToAgentID: "bob", ToLower: "bob",
			Repo: "tree-db/legov", RepoLower: "tree-db/legov", Body: id, Priority: "normal",
			CreatedAt: ts, ExpiresAt: ts + 86400,
		}
		raw, err := jsoncodec.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal %s: %v", id, err)
		}
		if _, err := doccodec.InsertJSON(svc.msgCol, []byte(id), raw); err != nil {
			t.Fatalf("InsertJSON %s: %v", id, err)
		}
	}
	// Extra newer rows at t=100..t=120 beyond the cursor cutoff.
	cutoff := base.Add(55 * time.Second).Unix()
	svc.SetNowFunc(func() time.Time { return base.Add(200 * time.Second) })
	svc.testReadMessageErr = func(id []byte) error {
		switch string(id) {
		case "leg-ov-06", "leg-ov-07":
			return fmt.Errorf("injected error: newer legacy row %s must be pruned pre-decode in legacy-overflow fallback", string(id))
		}
		return nil
	}
	defer func() {
		svc.testMaxIndexedCandidates = 0
		svc.testMaxTimeOrderSelectorIDs = 0
		svc.testReadMessageErr = nil
	}()

	// 1. Strict exact-total cursor query exceeding single-pass legacy filter budget drains
	// the buffer once (no rescan loop) and streams remaining unresolved legacy IDs directly
	// so emitted strict cursors remain usable at any legacy history size.
	svc.testMaxIndexedCandidates = 2
	svc.testMaxTimeOrderSelectorIDs = 2
	svc.testReadMessageErr = nil
	pgStrictOver, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:            "tree-db/legov",
		IncludeExpired:  true,
		BeforeCreatedAt: cutoff,
		Limit:           2,
	})
	if err != nil {
		t.Fatalf("strict legacy-overflow cursor replay failed: %v", err)
	}
	if pgStrictOver.Total != 6 || !pgStrictOver.HasMore || len(pgStrictOver.Messages) != 2 ||
		pgStrictOver.Messages[0].ID != "leg-ov-05" || pgStrictOver.Messages[1].ID != "leg-ov-04" {
		t.Fatalf("strict legacy-overflow cursor page = %+v, want [leg-ov-05 leg-ov-04] total=6", pgStrictOver)
	}

	// 1b. Best-effort cursor replay (default omitted include_total) on the SAME oversized
	// legacy history streams unresolved legacy IDs in O(limit) memory with zero rescan loops
	// and zero budget errors so advertised cursors remain usable at any history size.
	svc.testReadMessageErr = nil
	pgBestEffort, err := svc.ListMessagesPageBestEffort(ctx, MessageListOptions{
		Repo:            "tree-db/legov",
		IncludeExpired:  true,
		BeforeCreatedAt: cutoff,
		Limit:           2,
	})
	if err != nil {
		t.Fatalf("best-effort legacy-overflow cursor replay failed: %v", err)
	}
	if pgBestEffort.Total != 6 || !pgBestEffort.HasMore || len(pgBestEffort.Messages) != 2 ||
		pgBestEffort.Messages[0].ID != "leg-ov-05" || pgBestEffort.Messages[1].ID != "leg-ov-04" {
		t.Fatalf("best-effort legacy-overflow cursor page = %+v, want [leg-ov-05 leg-ov-04] total=6", pgBestEffort)
	}
	svc.testReadMessageErr = func(id []byte) error {
		switch string(id) {
		case "leg-ov-06", "leg-ov-07":
			return fmt.Errorf("injected error: newer legacy row %s must be pruned pre-decode in legacy-overflow fallback", string(id))
		}
		return nil
	}

	// 2. When nonstandard legacy IDs fit within legacyCap, the single flush prunes leg-ov-06/07 pre-decode.
	svc.testMaxIndexedCandidates = 10
	svc.testMaxTimeOrderSelectorIDs = 2
	pg, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:            "tree-db/legov",
		IncludeExpired:  true,
		BeforeCreatedAt: cutoff,
		Limit:           2,
	})
	if err != nil {
		t.Fatalf("legacy-overflow cursor page failed: %v", err)
	}
	if pg.Total != 6 || !pg.HasMore || len(pg.Messages) != 2 ||
		pg.Messages[0].ID != "leg-ov-05" || pg.Messages[1].ID != "leg-ov-04" {
		t.Fatalf("legacy-overflow cursor page = %+v, want [leg-ov-05 leg-ov-04] total=6", pg)
	}
}

func TestListMessagesPage_NarrowBoundedWindowSkipsHistoricalPostingCursors(t *testing.T) {
	svc, closeFn := openTestCoord(t)
	defer closeFn()
	ctx := context.Background()

	base := time.Date(2026, 12, 29, 22, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		svc.SetNowFunc(func() time.Time { return base.Add(time.Duration(i*7200) * time.Second) })
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/narrow", Body: fmt.Sprintf("hist-%d", i),
		}); err != nil {
			t.Fatalf("SendMessage hist %d: %v", i, err)
		}
	}
	// Target row inside a narrow 60s window well after the historical rows.
	winStart := base.Add(24 * time.Hour)
	svc.SetNowFunc(func() time.Time { return winStart.Add(30 * time.Second) })
	target, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/narrow", Body: "target",
	})
	if err != nil {
		t.Fatalf("SendMessage target: %v", err)
	}
	svc.SetNowFunc(func() time.Time { return winStart.Add(2 * time.Minute) })

	createdAtLookups := 0
	svc.testOnIndexPostingVisit = func(idx string) {
		if idx == "created_at" {
			createdAtLookups++
		}
	}
	defer func() { svc.testOnIndexPostingVisit = nil }()

	pg, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:            "tree-db/narrow",
		SinceUnix:       winStart.Unix(),
		BeforeCreatedAt: winStart.Add(60 * time.Second).Unix(),
		IncludeExpired:  true,
		Limit:           5,
	})
	if err != nil {
		t.Fatalf("narrow bounded window page failed: %v", err)
	}
	if createdAtLookups != 0 {
		t.Fatalf("narrow bounded window opened %d created_at per-second equality lookups, want 0", createdAtLookups)
	}
	if pg.Total != 1 || len(pg.Messages) != 1 || pg.Messages[0].ID != target.ID {
		t.Fatalf("narrow bounded window page = %+v, want [%s] total=1", pg, target.ID)
	}

	// Open-ended short window (SinceUnix within 1h, no BeforeCreatedAt) on broad Repo
	// selector starts selector-first (zero range scans on selective repos) and switches
	// to the row-capped time-first scan once out-of-window created_at lookups exceed 8.
	createdAtLookups = 0
	pgOpen, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:           "tree-db/narrow",
		SinceUnix:      winStart.Unix(),
		IncludeExpired: true,
		Limit:          5,
	})
	if err != nil {
		t.Fatalf("open-ended short window page failed: %v", err)
	}
	if createdAtLookups > 9 {
		t.Fatalf("open-ended short window opened %d created_at per-second equality lookups, want <= 9", createdAtLookups)
	}
	if pgOpen.Total != 1 || len(pgOpen.Messages) != 1 || pgOpen.Messages[0].ID != target.ID {
		t.Fatalf("open-ended short window page = %+v, want [%s] total=1", pgOpen, target.ID)
	}
}

func TestListMessagesFeed_RepoScopedRecentSliceSkipsFullHistory(t *testing.T) {
	svc, closeFn := openTestCoord(t)
	defer closeFn()
	ctx := context.Background()

	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	now := base.Add(10 * 24 * time.Hour)

	// 80 historical messages for busy-repo (many days before now).
	for i := 0; i < 80; i++ {
		svc.SetNowFunc(func() time.Time { return base.Add(time.Duration(i*3600) * time.Second) })
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/busy-repo", Body: fmt.Sprintf("old-%d", i),
		}); err != nil {
			t.Fatalf("SendMessage busy old %d: %v", i, err)
		}
	}
	// 5 old messages for sparse-repo (days before now).
	for i := 0; i < 5; i++ {
		svc.SetNowFunc(func() time.Time { return base.Add(time.Duration(i*60) * time.Second) })
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/sparse-repo", Body: fmt.Sprintf("sparse-%d", i),
		}); err != nil {
			t.Fatalf("SendMessage sparse %d: %v", i, err)
		}
	}
	// 300 unrelated recent messages within the last 10 minutes (exceeds maxRecentReads=256).
	for i := 0; i < 300; i++ {
		svc.SetNowFunc(func() time.Time { return now.Add(-time.Duration(600-i) * time.Second) })
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "carol", ToAgentID: "dave", Repo: "tree-db/noise", Body: fmt.Sprintf("noise-%d", i),
		}); err != nil {
			t.Fatalf("SendMessage noise %d: %v", i, err)
		}
	}
	// 4 newest messages for busy-repo in the last 4 seconds.
	var wantBusy []string
	for i := 0; i < 4; i++ {
		svc.SetNowFunc(func() time.Time { return now.Add(-time.Duration(4-i) * time.Second) })
		m, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "alice", ToAgentID: "bob", Repo: "tree-db/busy-repo", Body: fmt.Sprintf("new-%d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage busy new %d: %v", i, err)
		}
		wantBusy = append(wantBusy, m.ID)
	}
	svc.SetNowFunc(func() time.Time { return now })

	reads := 0
	svc.testReadMessageErr = func([]byte) error {
		reads++
		return nil
	}
	defer func() { svc.testReadMessageErr = nil }()

	pgBusy, err := svc.ListMessagesFeed(ctx, MessageListOptions{
		Repo:           "tree-db/busy-repo",
		IncludeExpired: true,
		Limit:          3,
	})
	if err != nil {
		t.Fatalf("ListMessagesFeed busy-repo: %v", err)
	}
	if !pgBusy.HasMore || len(pgBusy.Messages) != 3 ||
		pgBusy.Messages[0].ID != wantBusy[3] ||
		pgBusy.Messages[1].ID != wantBusy[2] ||
		pgBusy.Messages[2].ID != wantBusy[1] {
		t.Fatalf("busy-repo feed = %+v, want [%s %s %s] has_more=true", pgBusy, wantBusy[3], wantBusy[2], wantBusy[1])
	}
	if reads > 10 {
		t.Fatalf("busy-repo feed read %d docs, want <= 10 (must skip 80-row history)", reads)
	}

	// Sparse repo hits maxRecentReads on unrelated recent noise and falls back cleanly.
	reads = 0
	pgSparse, err := svc.ListMessagesFeed(ctx, MessageListOptions{
		Repo:           "tree-db/sparse-repo",
		IncludeExpired: true,
		Limit:          3,
	})
	if err != nil {
		t.Fatalf("ListMessagesFeed sparse-repo: %v", err)
	}
	if !pgSparse.HasMore || len(pgSparse.Messages) != 3 {
		t.Fatalf("sparse-repo feed = %+v, want len=3 has_more=true", pgSparse)
	}
	pgSparseAll, err := svc.ListMessagesFeed(ctx, MessageListOptions{
		Repo:           "tree-db/sparse-repo",
		IncludeExpired: true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("ListMessagesFeed sparse-repo all: %v", err)
	}
	if pgSparseAll.HasMore || len(pgSparseAll.Messages) != 5 {
		t.Fatalf("sparse-repo feed all = %+v, want len=5 has_more=false", pgSparseAll)
	}

	// An unrelated recent document read error must NOT fail a filtered feed whose matching
	// rows are all readable; fall back to the selector path cleanly. A read error on a
	// matching row MUST still propagate.
	unrelatedErr := fmt.Errorf("injected unrelated doc read error")
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) != wantBusy[3] && string(id) != wantBusy[2] && string(id) != wantBusy[1] && string(id) != wantBusy[0] {
			return unrelatedErr
		}
		return nil
	}
	pgBusyFallback, err := svc.ListMessagesFeed(ctx, MessageListOptions{
		Repo:           "tree-db/busy-repo",
		IncludeExpired: true,
		Limit:          3,
	})
	if err != nil {
		t.Fatalf("busy-repo feed failed on unrelated recent doc read error: %v", err)
	}
	if !pgBusyFallback.HasMore || len(pgBusyFallback.Messages) != 3 || pgBusyFallback.Messages[0].ID != wantBusy[3] {
		t.Fatalf("busy-repo fallback feed = %+v, want newest 3 with has_more=true", pgBusyFallback)
	}

	// An isolated document read error on a matching row is skipped best-effort by
	// ListMessagesFeed (returning the remaining readable rows), while strict
	// ListMessagesPage MUST still fail with that error.
	targetErr := fmt.Errorf("injected target doc read error")
	svc.testReadMessageErr = func(id []byte) error {
		if string(id) == wantBusy[3] {
			return targetErr
		}
		return nil
	}
	pgBusySkip, err := svc.ListMessagesFeed(ctx, MessageListOptions{
		Repo:           "tree-db/busy-repo",
		IncludeExpired: true,
		Limit:          3,
	})
	if err != nil {
		t.Fatalf("busy-repo feed failed on isolated matching doc read error: %v", err)
	}
	if !pgBusySkip.HasMore || len(pgBusySkip.Messages) != 3 || pgBusySkip.Messages[0].ID != wantBusy[2] {
		t.Fatalf("busy-repo skip feed = %+v, want [%s %s %s] has_more=true", pgBusySkip, wantBusy[2], wantBusy[1], wantBusy[0])
	}
	if _, err := svc.ListMessagesPage(ctx, MessageListOptions{
		Repo:           "tree-db/busy-repo",
		IncludeExpired: true,
		Limit:          3,
	}); !errors.Is(err, targetErr) {
		t.Fatalf("strict busy-repo page err on matching doc = %v, want %v", err, targetErr)
	}

	// An index scan error on created_at during the filtered recency probe MUST propagate
	// immediately instead of falling back silently to the selector path.
	svc.testReadMessageErr = nil
	idxErr := fmt.Errorf("injected created_at scan failure")
	svc.SetIndexPostingErrorHookForTest(func(index string, visits int) error {
		if index == "created_at" && visits == 1 {
			return idxErr
		}
		return nil
	})
	defer svc.SetIndexPostingErrorHookForTest(nil)
	if _, err := svc.ListMessagesFeed(ctx, MessageListOptions{
		Repo:           "tree-db/busy-repo",
		IncludeExpired: true,
		Limit:          3,
	}); !errors.Is(err, idxErr) {
		t.Fatalf("busy-repo feed err on created_at scan failure = %v, want %v", err, idxErr)
	}
}

func TestDiscoverThreadMessages_FallbackSingleSnapshotAcrossBatchBoundary(t *testing.T) {
	dir := t.TempDir()
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	be, closeBe, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog: %v", err)
	}
	defer func() { _ = closeBe() }()

	mgr := collections.NewCollectionManager(be)
	defer func() { _ = mgr.Close() }()
	svc1, err := OpenOnManager(mgr, nil, false)
	if err != nil {
		t.Fatalf("OpenOnManager svc1: %v", err)
	}
	defer svc1.Close()

	// Seed >4096 rows (crossing the legacy 4096-row batch boundary) with deterministic IDs.
	const totalRows = 4110
	base := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	ctx := context.Background()
	for i := 0; i < totalRows; i++ {
		id := fmt.Sprintf("m-%05d", i+1)
		rec := MessageRecord{
			ID:          id,
			FromAgentID: "alice",
			FromLower:   "alice",
			ToAgentID:   "bob",
			ToLower:     "bob",
			Repo:        "tree-db/snap",
			RepoLower:   "tree-db/snap",
			ThreadID:    "noise-thread",
			ThreadLower: "noise-thread",
			Body:        "noise",
			CreatedAt:   base.Unix(),
			ExpiresAt:   base.Unix() + 86400,
		}
		raw, mErr := jsoncodec.Marshal(rec)
		if mErr != nil {
			t.Fatalf("marshal noise %d: %v", i, mErr)
		}
		if _, pErr := doccodec.InsertJSON(svc1.msgCol, []byte(id), raw); pErr != nil {
			t.Fatalf("InsertJSON noise %d: %v", i, pErr)
		}
	}

	// Open a second handle sharing the same manager so writes bypass svc1.mu.
	svc2, err := OpenOnManager(mgr, nil, false)
	if err != nil {
		t.Fatalf("OpenOnManager svc2: %v", err)
	}
	defer svc2.Close()

	svc1.SetNowFunc(func() time.Time { return base.Add(time.Minute) })
	svc1.SetThreadDiscoveryCapsForTest(totalRows+50, 64)
	svc1.recipientIDKeysBackfillIncomplete.Store(true)

	// At row 4096 (where a multi-batch scan would acquire a new snapshot), write BOTH:
	//  - "m-00000" (strictly behind cursor) — must NOT cause inconsistency
	//  - "m-99999" (strictly ahead of cursor) — must NOT appear in svc1's single snapshot!
	seenRows := 0
	injected := false
	svc1.testOnFallbackRawRow = func() {
		seenRows++
		if seenRows == 4096 && !injected {
			injected = true
			for _, injID := range []string{"m-00000", "m-99999"} {
				rec := MessageRecord{
					ID:          injID,
					FromAgentID: "alice",
					FromLower:   "alice",
					ToAgentID:   "bob",
					ToLower:     "bob",
					Repo:        "tree-db/snap",
					RepoLower:   "tree-db/snap",
					ThreadID:    "late-thread",
					ThreadLower: "late-thread",
					Body:        "late write",
					CreatedAt:   base.Unix(),
					ExpiresAt:   base.Unix() + 86400,
				}
				raw, mErr := jsoncodec.Marshal(rec)
				if mErr != nil {
					t.Errorf("marshal late %s: %v", injID, mErr)
					return
				}
				if _, pErr := doccodec.InsertJSON(svc2.msgCol, []byte(injID), raw); pErr != nil {
					t.Errorf("InsertJSON late %s: %v", injID, pErr)
				}
			}
		}
	}
	defer func() { svc1.testOnFallbackRawRow = nil }()

	disc, err := svc1.DiscoverThreadMessages(ctx, MessageListOptions{
		ThreadID:       "late-thread",
		IncludeExpired: true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("DiscoverThreadMessages: %v", err)
	}
	if !injected {
		t.Fatalf("expected concurrent write injection at raw row 4096, saw %d rows", seenRows)
	}
	if seenRows != totalRows {
		t.Fatalf("single-snapshot fallback saw %d rows, want %d (must not observe post-snapshot write m-99999)", seenRows, totalRows)
	}
	if disc.RepoDiscoveryComplete == nil || !*disc.RepoDiscoveryComplete {
		t.Fatalf("expected RepoDiscoveryComplete=true on single snapshot, got %v", disc.RepoDiscoveryComplete)
	}
	if len(disc.Messages) != 0 {
		t.Fatalf("expected 0 messages from pre-write snapshot, got %+v", disc.Messages)
	}
}
