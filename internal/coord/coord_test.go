package coord

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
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
