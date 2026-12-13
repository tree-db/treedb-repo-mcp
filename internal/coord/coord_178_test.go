package coord

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func openTestCoordAt(t *testing.T, dir string) (*Service, *store.Store) {
	t.Helper()
	st, err := store.Open(config.Config{
		DataDir:       dir,
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	svc, err := OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		_ = st.Close()
		t.Fatalf("OpenOnManager: %v", err)
	}
	return svc, st
}

func wireAstraCanonicalizer(svc *Service) {
	svc.SetRepoCanonicalizer(func(raw string) string {
		trimmed := strings.TrimSpace(raw)
		switch strings.ToLower(trimmed) {
		case "":
			return ""
		case "global":
			return "global"
		case "snissn/astra-work", "astra-work", "snissn/kpx-work", "kpx-work":
			return "snissn/astra-work"
		case "snissn/physics", "physics":
			return "snissn/physics"
		default:
			return trimmed
		}
	})
	svc.SetRepoAliasesResolver(func(raw string) []string {
		trimmed := strings.TrimSpace(raw)
		switch strings.ToLower(trimmed) {
		case "":
			return nil
		case "global":
			return []string{"global"}
		case "snissn/astra-work", "astra-work", "snissn/kpx-work", "kpx-work":
			return []string{"snissn/astra-work", "kpx-work", "snissn/kpx-work", "astra-work"}
		case "snissn/physics", "physics":
			return []string{"snissn/physics", "physics"}
		default:
			return []string{trimmed}
		}
	})
}

func TestRepoAliasNormalizationAndLegacyUnion(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	svc, st := openTestCoordAt(t, dir)
	defer func() {
		svc.Close()
		_ = st.Close()
	}()

	const sessA = "414b3b4d-e378-4651-8f1d-b31ba2f5380d"
	const sessB = "99999999-aaaa-bbbb-cccc-dddddddddddd"

	// 1. Seed legacy records under old alias "snissn/kpx-work" BEFORE wiring canonicalizer.
	legacyMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "legacy-peer",
		ToAgentID:   "agy-a",
		Repo:        "snissn/kpx-work",
		Body:        "legacy alias message",
	})
	if err != nil {
		t.Fatalf("legacy SendMessage: %v", err)
	}
	if legacyMsg.Repo != "snissn/kpx-work" {
		t.Fatalf("expected uncanonicalized legacy repo, got %q", legacyMsg.Repo)
	}
	legacyLease, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "snissn/kpx-work#PR-10",
		Repo:       "snissn/kpx-work",
		AgentID:    "agy-a",
		SessionID:  sessA,
		OwnedPaths: []string{"internal/coord"},
		TTLSec:     600,
	})
	if err != nil || !legacyLease.OK {
		t.Fatalf("legacy AcquireLease: err=%v res=%+v", err, legacyLease)
	}
	if _, err := svc.RecordTurn(ctx, TurnInput{
		AgentID:   "agy-a",
		SessionID: sessA,
		Repo:      "snissn/kpx-work",
		Status:    "working",
		Summary:   "legacy turn",
	}); err != nil {
		t.Fatalf("legacy RecordTurn: %v", err)
	}
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agy-a",
		SessionID: sessA,
		Repo:      "snissn/kpx-work",
		Status:    "working",
	}); err != nil {
		t.Fatalf("legacy TouchPresence: %v", err)
	}

	// 2. Wire canonicalizer & alias resolver (kpx-work / snissn/kpx-work -> snissn/astra-work).
	wireAstraCanonicalizer(svc)
	baseStats := svc.IndexStats()

	// Writes with alias strings must persist canonical "snissn/astra-work".
	newMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "peer-new",
		ToAgentID:   "agy-a",
		Repo:        "kpx-work",
		Body:        "new alias message",
	})
	if err != nil {
		t.Fatalf("new SendMessage: %v", err)
	}
	if newMsg.Repo != "snissn/astra-work" {
		t.Fatalf("expected canonical repo snissn/astra-work on SendMessage, got %q", newMsg.Repo)
	}

	turnRec, err := svc.RecordTurn(ctx, TurnInput{
		AgentID:   "agy-b",
		SessionID: sessB,
		Repo:      "snissn/kpx-work",
		Status:    "working",
		Summary:   "canonicalized turn",
	})
	if err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}
	if turnRec.Repo != "snissn/astra-work" {
		t.Fatalf("expected canonical repo on RecordTurn, got %q", turnRec.Repo)
	}

	// 3. TouchPresence with empty repo must preserve existing non-empty repo (and canonicalize it).
	presAfterEmpty, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agy-a",
		SessionID: sessA,
		Repo:      "",
		Status:    "working",
	})
	if err != nil {
		t.Fatalf("TouchPresence empty repo: %v", err)
	}
	if presAfterEmpty.Repo != "snissn/astra-work" {
		t.Fatalf("expected empty TouchPresence to preserve & canonicalize repo to snissn/astra-work, got %q", presAfterEmpty.Repo)
	}

	// 4. Path conflict check catches overlapping path between legacy snissn/kpx-work lease
	//    and new snissn/astra-work acquire by a different agent/session.
	conflictRes, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "snissn/astra-work#PR-11",
		Repo:       "snissn/astra-work",
		AgentID:    "agy-b",
		SessionID:  sessB,
		OwnedPaths: []string{"internal/coord/coord.go"},
		TTLSec:     600,
	})
	if err != nil {
		t.Fatalf("conflict AcquireLease err: %v", err)
	}
	if conflictRes.OK || conflictRes.Conflict != "OVERLAPPING_PATH_LEASE" || len(conflictRes.ConflictingLeases) != 1 {
		t.Fatalf("expected OVERLAPPING_PATH_LEASE against legacy alias lease, got %+v", conflictRes)
	}

	// Same canonical session under another alias skips its own lease during path conflict check!
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agy-a-coord",
		SessionID: sessA,
		Repo:      "kpx-work",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence agy-a-coord: %v", err)
	}
	sameSessLease, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "snissn/astra-work#PR-12",
		Repo:       "kpx-work",
		AgentID:    "agy-a-coord",
		SessionID:  sessA,
		OwnedPaths: []string{"internal/coord/coord.go"},
		TTLSec:     600,
	})
	if err != nil || !sameSessLease.OK || sameSessLease.Lease == nil {
		t.Fatalf("expected same canonical session alias to skip own path conflict, got err=%v res=%+v", err, sameSessLease)
	}
	if sameSessLease.Lease.Repo != "snissn/astra-work" {
		t.Fatalf("expected canonical repo on AcquireLease, got %q", sameSessLease.Lease.Repo)
	}

	// OverrideLease also canonicalizes repo.
	ovRes, err := svc.OverrideLease(ctx, OverrideLeaseInput{
		Resource:  "snissn/astra-work#PR-12",
		Repo:      "snissn/kpx-work",
		AgentID:   "agy-b",
		SessionID: sessB,
		Reason:    "handover",
		Force:     true,
		TTLSec:    600,
	})
	if err != nil || !ovRes.OK || ovRes.Lease == nil || ovRes.Lease.Repo != "snissn/astra-work" {
		t.Fatalf("expected OverrideLease canonical repo, got err=%v res=%+v", err, ovRes)
	}

	// 5. All read queries union legacy + canonical records regardless of filter spelling.
	//    Note: OverrideLease on PR-12 also sends an audited override notification to agy-a-coord
	//    (sharing sessA with agy-a) in canonical snissn/astra-work -> 3 total unified messages!
	for _, qRepo := range []string{"snissn/astra-work", "snissn/kpx-work", "kpx-work"} {
		inbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "agy-a", SessionID: sessA, Repo: qRepo, Limit: 20})
		if err != nil {
			t.Fatalf("Inbox(%q): %v", qRepo, err)
		}
		if len(inbox.Messages) != 3 {
			t.Fatalf("Inbox(%q): expected 3 unified messages (legacy + new + override notice), got %d", qRepo, len(inbox.Messages))
		}

		listed := svc.ListMessages(ctx, MessageListOptions{Repo: qRepo, Limit: 20})
		if len(listed) != 3 {
			t.Fatalf("ListMessages(%q): expected 3 unified messages, got %d", qRepo, len(listed))
		}

		leases := svc.ListLeases(ctx, LeaseFilter{Repo: qRepo, Status: "active", Limit: 20})
		if len(leases) != 2 {
			t.Fatalf("ListLeases(%q): expected 2 unified active leases, got %d", qRepo, len(leases))
		}

		_, turns := svc.ListTurnsAndSessions(qRepo, "", "", 0, 20)
		if len(turns) != 2 {
			t.Fatalf("ListTurnsAndSessions(%q): expected 2 unified turns, got %d", qRepo, len(turns))
		}

		agents, _ := svc.ListActiveAgents(ctx, ActiveAgentsOptions{
			Repo:  qRepo,
			Limit: 20,
			ExternalSessions: []ExternalSessionHint{
				{
					AgentID:    "ext-agent",
					Repo:       "snissn/kpx-work",
					Status:     "working",
					LastSeenAt: time.Now().UTC().Unix(),
				},
			},
		})
		foundAgyA := false
		foundExt := false
		for _, a := range agents {
			if a.AgentID == "agy-a" || a.AgentID == "agy-a-coord" {
				foundAgyA = true
			}
			if a.AgentID == "ext-agent" {
				foundExt = true
				if a.Repo != "snissn/astra-work" {
					t.Fatalf("expected hydrated ExternalSessionHint.Repo to be canonicalized, got %q", a.Repo)
				}
			}
		}
		if !foundAgyA || !foundExt {
			t.Fatalf("ListActiveAgents(%q): expected agy-a and ext-agent, got %+v", qRepo, agents)
		}
	}

	if stats := svc.IndexStats(); stats.FullScanQueries != baseStats.FullScanQueries {
		t.Fatalf("expected 0 new FullScanQueries across canonical/alias queries, before=%+v after=%+v", baseStats, stats)
	} else if hits := stats.PerIndexHits[ColCoordTurns+".repo_lower"] - baseStats.PerIndexHits[ColCoordTurns+".repo_lower"]; hits == 0 {
		t.Fatalf("expected %s.repo_lower index hits > 0 from ListTurnsAndSessions, got %+v", ColCoordTurns, stats.PerIndexHits)
	}
}

func TestSessionBoundMailboxUnreadAccuracyAndSelfBroadcastSuppression(t *testing.T) {
	ctx := context.Background()
	svc, st := openTestCoordAt(t, t.TempDir())
	defer func() {
		svc.Close()
		_ = st.Close()
	}()

	const canonSess = "414b3b4d-e378-4651-8f1d-b31ba2f5380d"
	const peerSess = "99999999-aaaa-bbbb-cccc-dddddddddddd"

	// Register two aliases sharing one canonical session_id, plus one unrelated peer.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "antigravity-laptop",
		SessionID: canonSess,
		Repo:      "snissn/astra-work",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence alias1: %v", err)
	}
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "antigravity-coordinator-laptop",
		SessionID: canonSess,
		Repo:      "snissn/astra-work",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence alias2: %v", err)
	}
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "codex-laptop",
		SessionID: peerSess,
		Repo:      "snissn/astra-work",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence peer: %v", err)
	}

	// Subscribe live push under alias 2 AND peer.
	subCoord, unsubCoord, err := svc.SubscribeMessages("antigravity-coordinator-laptop", "sse", canonSess, "mac", "snissn/astra-work")
	if err != nil {
		t.Fatalf("SubscribeMessages coord: %v", err)
	}
	defer unsubCoord()
	subPeer, unsubPeer, err := svc.SubscribeMessages("codex-laptop", "sse", peerSess, "mac", "snissn/astra-work")
	if err != nil {
		t.Fatalf("SubscribeMessages peer: %v", err)
	}
	defer unsubPeer()

	baseStats := svc.IndexStats()

	// 1. Direct message to alias 1 ("antigravity-laptop") must:
	//    (a) fan out live to alias 2's SSE subscription ("antigravity-coordinator-laptop")
	//    (b) appear in Inbox & PopPiggybackMessagesForSession for alias 2
	//    (c) report UnreadCount == 1 (NOT 2!) in ListActiveAgents after coalescing.
	directMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID:   "codex-laptop",
		FromSessionID: peerSess,
		ToAgentID:     "antigravity-laptop",
		Repo:          "snissn/astra-work",
		Subject:       "Ready for review",
		Body:          "PR #178 ready",
	})
	if err != nil {
		t.Fatalf("SendMessage direct: %v", err)
	}

	select {
	case pushed := <-subCoord.Ch:
		if pushed.ID != directMsg.ID {
			t.Fatalf("expected live push %s on alias 2, got %s", directMsg.ID, pushed.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cross-alias live push on antigravity-coordinator-laptop")
	}

	inboxAlias2, err := svc.Inbox(ctx, InboxOptions{
		AgentID:   "antigravity-coordinator-laptop",
		SessionID: canonSess,
	})
	if err != nil {
		t.Fatalf("Inbox alias2: %v", err)
	}
	if inboxAlias2.UnreadCount != 1 || len(inboxAlias2.Messages) != 1 || inboxAlias2.Messages[0].ID != directMsg.ID {
		t.Fatalf("expected alias2 inbox to contain directMsg with unread=1, got %+v", inboxAlias2)
	}

	// Verify ListActiveAgents reports UnreadCount == 1 (NOT 2x double-counted!).
	agents, _ := svc.ListActiveAgents(ctx, ActiveAgentsOptions{Repo: "snissn/astra-work"})
	foundCoalesced := false
	for _, a := range agents {
		if a.SessionID == canonSess {
			foundCoalesced = true
			if a.UnreadCount != 1 {
				t.Fatalf("expected coalesced agent UnreadCount == 1 (no double-counting), got %d (%+v)", a.UnreadCount, a)
			}
		}
	}
	if !foundCoalesced {
		t.Fatalf("expected coalesced agent with session %s in ListActiveAgents, got %+v", canonSess, agents)
	}

	// Because directMsg was already delivered live via SSE on canonSess, piggyback
	// MUST NOT double-deliver it on either alias.
	if dup := svc.PopPiggybackMessagesForSession(ctx, "antigravity-coordinator-laptop", canonSess, 5); len(dup) != 0 {
		t.Fatalf("expected 0 duplicate piggyback messages for already-SSE-delivered directMsg, got %+v", dup)
	}

	// 2. Acking via alias 2 clears unread count for alias 1 AND ListActiveAgents.
	ackRes, err := svc.AckMessages(ctx, AckInput{
		AgentID:   "antigravity-coordinator-laptop",
		SessionID: canonSess,
		MessageID: directMsg.ID,
	})
	if err != nil || len(ackRes.Acked) != 1 {
		t.Fatalf("AckMessages alias2: err=%v res=%+v", err, ackRes)
	}
	inboxAlias1, err := svc.Inbox(ctx, InboxOptions{
		AgentID:   "antigravity-laptop",
		SessionID: canonSess,
	})
	if err != nil {
		t.Fatalf("Inbox alias1 after ack: %v", err)
	}
	if inboxAlias1.UnreadCount != 0 {
		t.Fatalf("expected alias1 unread_count=0 after alias2 ack, got %d", inboxAlias1.UnreadCount)
	}

	// 2b. When SSE is disconnected, a direct message sent to alias 1 ("antigravity-laptop")
	//     must be popped by PopPiggybackMessagesForSession under alias 2, and switching
	//     back to alias 1 must NOT duplicate delivery AND must hit the O(1) fast path.
	unsubCoord()
	piggyMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID:   "codex-laptop",
		FromSessionID: peerSess,
		ToAgentID:     "antigravity-laptop",
		Repo:          "snissn/astra-work",
		Subject:       "Offline piggyback ping",
		Body:          "Please check piggyback delivery",
	})
	if err != nil {
		t.Fatalf("SendMessage piggyMsg: %v", err)
	}
	piggy2 := svc.PopPiggybackMessagesForSession(ctx, "antigravity-coordinator-laptop", canonSess, 5)
	if len(piggy2) != 1 || piggy2[0].ID != piggyMsg.ID {
		t.Fatalf("expected piggyback on alias2 to return piggyMsg, got %+v", piggy2)
	}
	beforeSwitchStats := svc.IndexStats()
	piggy1 := svc.PopPiggybackMessagesForSession(ctx, "antigravity-laptop", canonSess, 5)
	if len(piggy1) != 0 {
		t.Fatalf("expected 0 duplicate piggyback messages after switching to alias1, got %+v", piggy1)
	}
	afterSwitchStats := svc.IndexStats()
	if afterSwitchStats.IndexedQueries != beforeSwitchStats.IndexedQueries {
		t.Fatalf("expected zero TreeDB queries on session-keyed piggyback fast path across alias switch, before=%d after=%d",
			beforeSwitchStats.IndexedQueries, afterSwitchStats.IndexedQueries)
	}
	// Ack piggyMsg so unread count returns to 0 before self-broadcast test.
	if _, err := svc.AckMessages(ctx, AckInput{
		AgentID:   "antigravity-laptop",
		SessionID: canonSess,
		MessageID: piggyMsg.ID,
	}); err != nil {
		t.Fatalf("AckMessages piggyMsg: %v", err)
	}

	// Reconnect alias 2 SSE subscriber to verify self-broadcast suppression on live push.
	subCoord, unsubCoord, err = svc.SubscribeMessages("antigravity-coordinator-laptop", "sse", canonSess, "mac", "snissn/astra-work")
	if err != nil {
		t.Fatalf("re-SubscribeMessages coord: %v", err)
	}
	defer unsubCoord()

	// 3. Broadcast "*" from alias 2 with FromSessionID=canonSess is suppressed for BOTH
	//    aliases across Inbox, PopPiggybackMessagesForSession, WaitForMessages, and live push,
	//    while still delivered to unrelated peer codex-laptop.
	waitDone := make(chan WaitMessagesResult, 1)
	go func() {
		res, _ := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID:   "antigravity-laptop",
			SessionID: canonSess,
			Timeout:   150 * time.Millisecond,
		})
		waitDone <- res
	}()
	time.Sleep(25 * time.Millisecond)

	bcast, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID:   "antigravity-coordinator-laptop",
		FromSessionID: canonSess,
		ToAgentID:     "*",
		Repo:          "snissn/astra-work",
		Subject:       "Wave update",
		Body:          "Wave 1 starting",
	})
	if err != nil {
		t.Fatalf("SendMessage broadcast: %v", err)
	}

	// Peer MUST receive live broadcast.
	select {
	case pm := <-subPeer.Ch:
		if pm.ID != bcast.ID {
			t.Fatalf("expected peer to receive broadcast %s, got %s", bcast.ID, pm.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for broadcast delivery to unrelated peer codex-laptop")
	}

	// Alias 2 SSE MUST NOT receive self-broadcast.
	select {
	case echo := <-subCoord.Ch:
		t.Fatalf("self-broadcast leaked to alias2 SSE subscriber: %+v", echo)
	case <-time.After(80 * time.Millisecond):
	}

	// WaitForMessages on alias 1 MUST time out with 0 messages (self-broadcast suppressed).
	wRes := <-waitDone
	if len(wRes.Messages) != 0 || !wRes.TimedOut {
		t.Fatalf("expected self-broadcast suppressed in WaitForMessages on alias1, got %+v", wRes)
	}

	// Inbox and PopPiggybackMessagesForSession on BOTH aliases MUST suppress self-broadcast.
	for _, alias := range []string{"antigravity-laptop", "antigravity-coordinator-laptop"} {
		inb, err := svc.Inbox(ctx, InboxOptions{AgentID: alias, SessionID: canonSess})
		if err != nil {
			t.Fatalf("Inbox(%s): %v", alias, err)
		}
		if inb.UnreadCount != 0 {
			t.Fatalf("expected 0 unread (self-broadcast suppressed) for %s, got %d (%+v)", alias, inb.UnreadCount, inb.Messages)
		}
		for _, m := range inb.Messages {
			if m.ID == bcast.ID {
				t.Fatalf("self-broadcast %s appeared in %s inbox", bcast.ID, alias)
			}
		}
		if pm := svc.PopPiggybackMessagesForSession(ctx, alias, canonSess, 5); len(pm) != 0 {
			t.Fatalf("self-broadcast leaked into PopPiggybackMessagesForSession for %s: %+v", alias, pm)
		}
	}

	// Peer Inbox MUST include the broadcast as unread.
	peerInb, err := svc.Inbox(ctx, InboxOptions{AgentID: "codex-laptop", SessionID: peerSess})
	if err != nil {
		t.Fatalf("Inbox peer: %v", err)
	}
	if peerInb.UnreadCount != 1 || len(peerInb.Messages) != 1 || peerInb.Messages[0].ID != bcast.ID {
		t.Fatalf("expected peer to see broadcast unread=1, got %+v", peerInb)
	}

	// 4. Negative isolation test: two unrelated agents sharing non-canonical placeholder
	//    session_id ("sess-1", "default", "local") MUST NOT share mailboxes or suppress broadcasts.
	for _, placeholder := range []string{"sess-1", "default", "local"} {
		a1 := "iso-a-" + placeholder
		a2 := "iso-b-" + placeholder
		if _, err := svc.TouchPresence(ctx, TouchPresenceInput{AgentID: a1, SessionID: placeholder, Status: "working"}); err != nil {
			t.Fatalf("TouchPresence %s: %v", a1, err)
		}
		if _, err := svc.TouchPresence(ctx, TouchPresenceInput{AgentID: a2, SessionID: placeholder, Status: "working"}); err != nil {
			t.Fatalf("TouchPresence %s: %v", a2, err)
		}
		dm, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "owner",
			ToAgentID:   a1,
			Body:        "private to " + a1,
		})
		if err != nil {
			t.Fatalf("SendMessage to %s: %v", a1, err)
		}
		inb2, err := svc.Inbox(ctx, InboxOptions{AgentID: a2, SessionID: placeholder})
		if err != nil {
			t.Fatalf("Inbox %s: %v", a2, err)
		}
		for _, m := range inb2.Messages {
			if m.ID == dm.ID {
				t.Fatalf("placeholder session %q leaked %s's private message into %s's inbox!", placeholder, a1, a2)
			}
		}
		// Broadcast from a1 with placeholder session MUST still reach a2!
		bc, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID:   a1,
			FromSessionID: placeholder,
			ToAgentID:     "*",
			Body:          "broadcast from " + a1,
		})
		if err != nil {
			t.Fatalf("SendMessage broadcast %s: %v", a1, err)
		}
		inb2After, err := svc.Inbox(ctx, InboxOptions{AgentID: a2, SessionID: placeholder})
		if err != nil {
			t.Fatalf("Inbox %s after broadcast: %v", a2, err)
		}
		seenBC := false
		for _, m := range inb2After.Messages {
			if m.ID == bc.ID && m.Unread {
				seenBC = true
			}
		}
		if !seenBC {
			t.Fatalf("placeholder session %q erroneously suppressed broadcast from %s to %s", placeholder, a1, a2)
		}
	}

	if stats := svc.IndexStats(); stats.FullScanQueries != baseStats.FullScanQueries {
		t.Fatalf("expected 0 new FullScanQueries in session mailbox test, before=%+v after=%+v", baseStats, stats)
	}
}

func TestLeaseIDOnlyInspectHeartbeatAndRelease(t *testing.T) {
	ctx := context.Background()
	svc, st := openTestCoordAt(t, t.TempDir())
	defer func() {
		svc.Close()
		_ = st.Close()
	}()

	const canonSess = "414b3b4d-e378-4651-8f1d-b31ba2f5380d"
	const otherSess = "11111111-2222-3333-4444-555555555555"

	acq, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "snissn/astra-work#PR-1",
		Repo:       "snissn/astra-work",
		AgentID:    "antigravity-laptop",
		SessionID:  canonSess,
		OwnedPaths: []string{"internal/coord"},
		TTLSec:     300,
	})
	if err != nil || !acq.OK || acq.Lease == nil || acq.Lease.LeaseID == "" {
		t.Fatalf("AcquireLease: err=%v res=%+v", err, acq)
	}
	leaseID := acq.Lease.LeaseID

	baseStats := svc.IndexStats()

	// 1. InspectLeaseByID with valid and unknown lease_id.
	insp, err := svc.InspectLeaseByID(ctx, leaseID)
	if err != nil || insp == nil || insp.Resource != "snissn/astra-work#PR-1" || insp.LeaseID != leaseID {
		t.Fatalf("InspectLeaseByID(%s): err=%v rec=%+v", leaseID, err, insp)
	}
	missing, err := svc.InspectLeaseByID(ctx, "lease-does-not-exist")
	if err != nil || missing != nil {
		t.Fatalf("expected (nil, nil) for unknown lease_id, got err=%v rec=%+v", err, missing)
	}

	// 2. HeartbeatLease with empty Resource + valid LeaseID (holder AND same-session alias).
	baseHB := acq.Lease.HeartbeatCount
	hb1, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		AgentID:   "antigravity-laptop",
		SessionID: canonSess,
		LeaseID:   leaseID,
		TTLSec:    600,
	})
	if err != nil || !hb1.OK || !hb1.Renewed || hb1.Lease == nil || hb1.Lease.HeartbeatCount != baseHB+1 {
		t.Fatalf("HeartbeatLease by lease_id (owner): err=%v res=%+v", err, hb1)
	}
	hb2, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		AgentID:   "antigravity-coordinator-laptop",
		SessionID: canonSess,
		LeaseID:   leaseID,
		TTLSec:    600,
	})
	if err != nil || !hb2.OK || !hb2.Renewed || hb2.Lease == nil || hb2.Lease.HeartbeatCount != baseHB+2 {
		t.Fatalf("HeartbeatLease by lease_id (same-session alias): err=%v res=%+v", err, hb2)
	}

	// Wrong agent + different session -> NOT_LEASE_HOLDER.
	hbWrong, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		AgentID:   "stranger-agent",
		SessionID: otherSess,
		LeaseID:   leaseID,
	})
	if err != nil || hbWrong.OK || hbWrong.Conflict != "NOT_LEASE_HOLDER" {
		t.Fatalf("expected NOT_LEASE_HOLDER on stranger HeartbeatLease, got err=%v res=%+v", err, hbWrong)
	}

	// Unknown lease_id -> LEASE_NOT_FOUND.
	hbMissing, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		AgentID: "antigravity-laptop",
		LeaseID: "lease-missing-999",
	})
	if err != nil || hbMissing.OK || hbMissing.Conflict != "LEASE_NOT_FOUND" {
		t.Fatalf("expected LEASE_NOT_FOUND on unknown HeartbeatLease, got err=%v res=%+v", err, hbMissing)
	}

	// 3. ReleaseLease with empty Resource: wrong agent -> NOT_LEASE_HOLDER; unknown -> LEASE_NOT_FOUND; same session -> OK.
	relWrong, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
		AgentID:   "stranger-agent",
		SessionID: otherSess,
		LeaseID:   leaseID,
	})
	if err != nil || relWrong.OK || relWrong.Conflict != "NOT_LEASE_HOLDER" {
		t.Fatalf("expected NOT_LEASE_HOLDER on stranger ReleaseLease, got err=%v res=%+v", err, relWrong)
	}
	relMissing, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
		AgentID: "antigravity-laptop",
		LeaseID: "lease-missing-999",
	})
	if err != nil || relMissing.OK || relMissing.Conflict != "LEASE_NOT_FOUND" {
		t.Fatalf("expected LEASE_NOT_FOUND on unknown ReleaseLease, got err=%v res=%+v", err, relMissing)
	}
	relOK, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
		AgentID:   "antigravity-coordinator-laptop",
		SessionID: canonSess,
		LeaseID:   leaseID,
		Reason:    "PR merged",
	})
	if err != nil || !relOK.OK || relOK.Lease == nil || relOK.Lease.State != "released" {
		t.Fatalf("ReleaseLease by lease_id (same-session alias): err=%v res=%+v", err, relOK)
	}

	stats := svc.IndexStats()
	if stats.FullScanQueries != baseStats.FullScanQueries {
		t.Fatalf("expected 0 new FullScanQueries for lease_id-only ops, before=%+v after=%+v", baseStats, stats)
	}
	if hits := stats.PerIndexHits[ColAgentLeases+".lease_id"] - baseStats.PerIndexHits[ColAgentLeases+".lease_id"]; hits == 0 {
		t.Fatalf("expected %s.lease_id secondary index hits > 0, got %+v", ColAgentLeases, stats.PerIndexHits)
	}
}

func TestLeaseOwnershipDoesNotLeakAcrossReboundPresenceSession(t *testing.T) {
	ctx := context.Background()
	svc, st := openTestCoordAt(t, t.TempDir())
	defer func() {
		svc.Close()
		_ = st.Close()
	}()

	const sess1 = "11111111-aaaa-4bbb-8ccc-111111111111"
	const sess2 = "22222222-dddd-4eee-8fff-222222222222"

	// 1. Agent A acquires a lease under canonical session S1.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agent-a",
		SessionID: sess1,
		Repo:      "snissn/astra-work",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence A in S1: %v", err)
	}
	acq, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "snissn/astra-work#PR-99",
		Repo:       "snissn/astra-work",
		AgentID:    "agent-a",
		SessionID:  sess1,
		OwnedPaths: []string{"internal/coord"},
		TTLSec:     600,
	})
	if err != nil || !acq.OK || acq.Lease == nil {
		t.Fatalf("AcquireLease A in S1: err=%v res=%+v", err, acq)
	}
	leaseID := acq.Lease.LeaseID

	// 2. Agent A updates its presence to a NEW canonical session S2, where agent B also lives.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agent-a",
		SessionID: sess2,
		Repo:      "snissn/astra-work",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence A in S2: %v", err)
	}
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "agent-b",
		SessionID: sess2,
		Repo:      "snissn/astra-work",
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence B in S2: %v", err)
	}

	// 3. Agent B (in S2) MUST NOT be treated as the holder of S1's active lease
	//    across AcquireLease, HeartbeatLease, ReleaseLease, and findPathConflictsLocked
	//    (whether passing SessionID=S2 explicitly or omitting SessionID).
	for _, callerSess := range []string{sess2, ""} {
		acqB, err := svc.AcquireLease(ctx, AcquireLeaseInput{
			Resource:  "snissn/astra-work#PR-99",
			Repo:      "snissn/astra-work",
			AgentID:   "agent-b",
			SessionID: callerSess,
			TTLSec:    600,
		})
		if err != nil || acqB.OK || acqB.Conflict != "ACTIVE_LEASE_HELD" {
			t.Fatalf("AcquireLease by B (sess=%q) must get ACTIVE_LEASE_HELD, got err=%v res=%+v", callerSess, err, acqB)
		}

		hbRes, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
			Resource:  "snissn/astra-work#PR-99",
			AgentID:   "agent-b",
			SessionID: callerSess,
		})
		if err != nil || hbRes.OK || hbRes.Conflict != "NOT_LEASE_HOLDER" {
			t.Fatalf("HeartbeatLease by resource for B (sess=%q) must get NOT_LEASE_HOLDER, got err=%v res=%+v", callerSess, err, hbRes)
		}

		hbByID, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
			LeaseID:   leaseID,
			AgentID:   "agent-b",
			SessionID: callerSess,
		})
		if err != nil || hbByID.OK || hbByID.Conflict != "NOT_LEASE_HOLDER" {
			t.Fatalf("HeartbeatLease by lease_id for B (sess=%q) must get NOT_LEASE_HOLDER, got err=%v res=%+v", callerSess, err, hbByID)
		}

		relRes, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
			Resource:  "snissn/astra-work#PR-99",
			AgentID:   "agent-b",
			SessionID: callerSess,
		})
		if err != nil || relRes.OK || relRes.Conflict != "NOT_LEASE_HOLDER" {
			t.Fatalf("ReleaseLease by resource for B (sess=%q) must get NOT_LEASE_HOLDER, got err=%v res=%+v", callerSess, err, relRes)
		}

		relByID, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
			LeaseID:   leaseID,
			AgentID:   "agent-b",
			SessionID: callerSess,
		})
		if err != nil || relByID.OK || relByID.Conflict != "NOT_LEASE_HOLDER" {
			t.Fatalf("ReleaseLease by lease_id for B (sess=%q) must get NOT_LEASE_HOLDER, got err=%v res=%+v", callerSess, err, relByID)
		}

		pathRes, err := svc.AcquireLease(ctx, AcquireLeaseInput{
			Resource:   "snissn/astra-work#PR-100",
			Repo:       "snissn/astra-work",
			AgentID:    "agent-b",
			SessionID:  callerSess,
			OwnedPaths: []string{"internal/coord/coord.go"},
			TTLSec:     600,
		})
		if err != nil || pathRes.OK || pathRes.Conflict != "OVERLAPPING_PATH_LEASE" {
			t.Fatalf("AcquireLease overlapping paths for B (sess=%q) must get OVERLAPPING_PATH_LEASE, got err=%v res=%+v", callerSess, err, pathRes)
		}
	}

	// 4. Agent A explicitly presenting the DIFFERENT session S2 is also rejected,
	//    while an alias still presenting S1 succeeds on HeartbeatLease and ReleaseLease.
	if hbA2, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		LeaseID:   leaseID,
		AgentID:   "agent-a",
		SessionID: sess2,
	}); err != nil || hbA2.OK || hbA2.Conflict != "NOT_LEASE_HOLDER" {
		t.Fatalf("HeartbeatLease by A with explicit S2 must get NOT_LEASE_HOLDER, got err=%v res=%+v", err, hbA2)
	}
	if hbS1, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		LeaseID:   leaseID,
		AgentID:   "agent-a-alias",
		SessionID: sess1,
	}); err != nil || !hbS1.OK || !hbS1.Renewed {
		t.Fatalf("HeartbeatLease by same-session S1 alias must succeed, got err=%v res=%+v", err, hbS1)
	}
	if relS1, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
		LeaseID:   leaseID,
		AgentID:   "agent-a-alias",
		SessionID: sess1,
		Reason:    "done",
	}); err != nil || !relS1.OK || relS1.Lease == nil || relS1.Lease.State != "released" {
		t.Fatalf("ReleaseLease by same-session S1 alias must succeed, got err=%v res=%+v", err, relS1)
	}
}

func TestPushBrokerTargetSessionIsolationAcrossSameAgentSubscriptions(t *testing.T) {
	ctx := context.Background()
	svc, st := openTestCoordAt(t, t.TempDir())
	defer func() {
		svc.Close()
		_ = st.Close()
	}()

	const sess1 = "11111111-aaaa-4bbb-8ccc-111111111111"
	const sess2 = "22222222-dddd-4eee-8fff-222222222222"

	// Agent A has two live subscriptions bound to two distinct canonical sessions S1 and S2.
	sub1, unsub1, err := svc.SubscribeMessages("agent-a", "sse", sess1, "mac", "snissn/astra-work")
	if err != nil {
		t.Fatalf("SubscribeMessages S1: %v", err)
	}
	defer unsub1()

	// When ONLY S1 is connected, LiveTargetsForIdentity targeting S2 must NOT match S1,
	// and sending to S2 must stay queued (not delivered to S1).
	if targets := svc.broker.LiveTargetsForIdentity(
		sess2, sess2, map[string]struct{}{"agent-a": {}},
		"owner", "", nil,
		"snissn/astra-work", false,
	); len(targets) != 0 {
		t.Fatalf("LiveTargetsForIdentity(S2) erroneously matched S1 subscription: %v", targets)
	}
	queuedMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   sess2,
		Repo:        "snissn/astra-work",
		Body:        "queued for S2 only",
	})
	if err != nil {
		t.Fatalf("SendMessage S2 (before S2 sub): %v", err)
	}
	if queuedMsg.DeliveryMode != "queued" || queuedMsg.PushedLiveCount != 0 || len(queuedMsg.DeliveredBy) != 0 {
		t.Fatalf("expected S2 message to stay queued while only S1 is subscribed, got %+v", queuedMsg)
	}
	select {
	case leaked := <-sub1.Ch:
		t.Fatalf("message addressed to S2 leaked to S1 subscription: %+v", leaked)
	default:
	}

	// Now subscribe agent-a on S2 as well.
	sub2, unsub2, err := svc.SubscribeMessages("agent-a", "sse", sess2, "mac", "snissn/astra-work")
	if err != nil {
		t.Fatalf("SubscribeMessages S2: %v", err)
	}
	defer unsub2()

	if targets := svc.broker.LiveTargetsForIdentity(
		sess2, sess2, map[string]struct{}{"agent-a": {}},
		"owner", "", nil,
		"snissn/astra-work", false,
	); len(targets) != 1 || targets[0] != "agent-a" {
		t.Fatalf("expected LiveTargetsForIdentity(S2) to match agent-a on S2, got %v", targets)
	}

	// Send a message explicitly addressed to S2 -> MUST deliver ONLY to sub2 (S2),
	// MUST NOT deliver to sub1 (S1), and MUST NOT mark S1 delivered!
	sent, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   sess2,
		Repo:        "snissn/astra-work",
		Body:        "live for S2 only",
	})
	if err != nil {
		t.Fatalf("SendMessage S2: %v", err)
	}

	select {
	case got := <-sub2.Ch:
		if got.ID != sent.ID {
			t.Fatalf("sub2 got %s, want %s", got.ID, sent.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for S2 message on sub2")
	}
	select {
	case leaked := <-sub1.Ch:
		t.Fatalf("message addressed to S2 leaked to S1 subscription: %+v", leaked)
	case <-time.After(60 * time.Millisecond):
	}
	if _, s1Marked := sent.DeliveredBySession[sess1]; s1Marked {
		t.Fatalf("S1 must NOT be marked delivered in DeliveredBySession: %+v", sent.DeliveredBySession)
	}
	if _, s2Marked := sent.DeliveredBySession[sess2]; !s2Marked {
		t.Fatalf("expected S2 marked delivered in DeliveredBySession: %+v", sent.DeliveredBySession)
	}
	if _, prefixed := sent.DeliveredBy[sessionMarkerKey(sess2)]; prefixed {
		t.Fatalf("session marker must live in DeliveredBySession, not DeliveredBy: %+v", sent.DeliveredBy)
	}
}

func TestAckAndDeliveredSessionNamespaceIsolationAndLegacyCompat(t *testing.T) {
	ctx := context.Background()
	svc, st := openTestCoordAt(t, t.TempDir())
	defer func() {
		svc.Close()
		_ = st.Close()
	}()

	const canonSess = "414b3b4d-e378-4651-8f1d-b31ba2f5380d"
	literalSessionAgent := "session:" + canonSess

	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "real-agent",
		SessionID: canonSess,
		Status:    "working",
	}); err != nil {
		t.Fatalf("TouchPresence: %v", err)
	}

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "*",
		Repo:        "snissn/astra-work",
		Body:        "namespace isolation test",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Ack by real-agent in canonSess records AckBy["real-agent"] and AckBySession[canonSess],
	// keeping AckCount == 1 and NOT marking an unrelated agent literally named "session:<uuid>".
	if _, err := svc.AckMessages(ctx, AckInput{
		AgentID:   "real-agent",
		SessionID: canonSess,
		MessageID: msg.ID,
	}); err != nil {
		t.Fatalf("AckMessages: %v", err)
	}
	msgs := svc.ListMessages(ctx, MessageListOptions{Repo: "snissn/astra-work", Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	got := msgs[0]
	if got.AckCount != 1 {
		t.Fatalf("expected AckCount == 1, got %d (ack_by=%+v ack_by_session=%+v)", got.AckCount, got.AckBy, got.AckBySession)
	}
	if _, ok := got.AckBySession[canonSess]; !ok {
		t.Fatalf("expected AckBySession[%s] set, got %+v", canonSess, got.AckBySession)
	}
	if _, ok := got.AckBy[literalSessionAgent]; ok {
		t.Fatalf("AckBy must NOT contain prefixed session marker %q: %+v", literalSessionAgent, got.AckBy)
	}
	// Unrelated agent literally named "session:<canonSess>" still sees the broadcast as unread!
	inbLiteral, err := svc.Inbox(ctx, InboxOptions{AgentID: literalSessionAgent})
	if err != nil {
		t.Fatalf("Inbox literalSessionAgent: %v", err)
	}
	if inbLiteral.UnreadCount != 1 {
		t.Fatalf("expected unrelated agent %q to still see unread=1, got %d", literalSessionAgent, inbLiteral.UnreadCount)
	}

	// Legacy compatibility: records written with old "session:<id>" key inside AckBy/DeliveredBy
	// are still recognized as acked/delivered for canonSess.
	legacyRec := MessageRecord{
		AckBy:       map[string]int64{sessionMarkerKey(canonSess): 123},
		DeliveredBy: map[string]int64{sessionMarkerKey(canonSess): 123},
	}
	if isUnreadForIdentity(legacyRec, canonSess, map[string]struct{}{"real-agent": {}}) {
		t.Fatal("expected legacy AckBy[\"session:\"+id] to remain recognized as read")
	}
	if !isDeliveredForIdentity(legacyRec, canonSess, map[string]struct{}{"real-agent": {}}) {
		t.Fatal("expected legacy DeliveredBy[\"session:\"+id] to remain recognized as delivered")
	}
}

func TestSessionlessLeaseCannotBeTakenOverAcrossSessionAliases(t *testing.T) {
	ctx := context.Background()
	svc, st := openTestCoordAt(t, t.TempDir())
	defer func() {
		svc.Close()
		_ = st.Close()
	}()

	const canonSess = "55555555-aaaa-4bbb-8ccc-555555555555"

	// Agent A acquires a lease WITHOUT any session_id.
	acq, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "snissn/astra-work#PR-55",
		Repo:       "snissn/astra-work",
		AgentID:    "agent-a",
		OwnedPaths: []string{"internal/sessionless"},
		TTLSec:     600,
	})
	if err != nil || !acq.OK || acq.Lease == nil {
		t.Fatalf("AcquireLease sessionless: err=%v res=%+v", err, acq)
	}
	leaseID := acq.Lease.LeaseID

	// Later, A and B both report presence under canonical session S1.
	_, _ = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agent-a", SessionID: canonSess, Status: "working"})
	_, _ = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agent-b", SessionID: canonSess, Status: "working"})

	// B MUST NOT be treated as co-holder of A's sessionless lease!
	if res, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:  "snissn/astra-work#PR-55",
		Repo:      "snissn/astra-work",
		AgentID:   "agent-b",
		SessionID: canonSess,
		TTLSec:    600,
	}); err != nil || res.OK || res.Conflict != "ACTIVE_LEASE_HELD" {
		t.Fatalf("expected ACTIVE_LEASE_HELD for B on A's sessionless lease, got err=%v res=%+v", err, res)
	}
	if res, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		LeaseID:   leaseID,
		AgentID:   "agent-b",
		SessionID: canonSess,
	}); err != nil || res.OK || res.Conflict != "NOT_LEASE_HOLDER" {
		t.Fatalf("expected NOT_LEASE_HOLDER for B heartbeat on A's sessionless lease, got err=%v res=%+v", err, res)
	}
	if res, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
		LeaseID:   leaseID,
		AgentID:   "agent-b",
		SessionID: canonSess,
	}); err != nil || res.OK || res.Conflict != "NOT_LEASE_HOLDER" {
		t.Fatalf("expected NOT_LEASE_HOLDER for B release on A's sessionless lease, got err=%v res=%+v", err, res)
	}
	if res, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:   "snissn/astra-work#PR-56",
		Repo:       "snissn/astra-work",
		AgentID:    "agent-b",
		SessionID:  canonSess,
		OwnedPaths: []string{"internal/sessionless/x.go"},
		TTLSec:     600,
	}); err != nil || res.OK || res.Conflict != "OVERLAPPING_PATH_LEASE" {
		t.Fatalf("expected OVERLAPPING_PATH_LEASE for B against A's sessionless lease, got err=%v res=%+v", err, res)
	}
}

func TestConcurrentPopPiggybackAtomicClaimNoDuplicates(t *testing.T) {
	ctx := context.Background()
	svc, st := openTestCoordAt(t, t.TempDir())
	defer func() {
		svc.Close()
		_ = st.Close()
	}()

	const canonSess = "66666666-aaaa-4bbb-8ccc-666666666666"
	_, _ = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "alias-1", SessionID: canonSess, Status: "working"})
	_, _ = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "alias-2", SessionID: canonSess, Status: "working"})

	const totalMsgs = 10
	for i := 0; i < totalMsgs; i++ {
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "owner",
			ToAgentID:   "alias-1",
			Body:        fmt.Sprintf("concurrent piggyback msg #%d", i),
		}); err != nil {
			t.Fatalf("SendMessage #%d: %v", i, err)
		}
	}

	var mu sync.Mutex
	seen := make(map[string]int, totalMsgs)
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	aliases := []string{"alias-1", "alias-2", "alias-1", "alias-2"}
	for _, al := range aliases {
		wg.Add(1)
		go func(agentID string) {
			defer wg.Done()
			<-startCh
			for round := 0; round < 4; round++ {
				msgs := svc.PopPiggybackMessagesForSession(ctx, agentID, canonSess, 10)
				if len(msgs) > 0 {
					mu.Lock()
					for _, m := range msgs {
						seen[m.ID]++
					}
					mu.Unlock()
				}
			}
		}(al)
	}
	close(startCh)
	wg.Wait()

	if len(seen) != totalMsgs {
		t.Fatalf("expected all %d messages claimed exactly once, got %d unique: %+v", totalMsgs, len(seen), seen)
	}
	for id, count := range seen {
		if count != 1 {
			t.Fatalf("message %s was piggyback-delivered %d times across concurrent aliases (want 1)", id, count)
		}
	}
}

func TestBroadcastFromS1NotSuppressedInS2AfterAgentMovesSession(t *testing.T) {
	ctx := context.Background()
	svc, st := openTestCoordAt(t, t.TempDir())
	defer func() {
		svc.Close()
		_ = st.Close()
	}()

	const sess1 = "11111111-aaaa-4bbb-8ccc-111111111111"
	const sess2 = "22222222-dddd-4eee-8fff-222222222222"

	// Agent A moves presence to S2 alongside agent B.
	_, _ = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agent-a", SessionID: sess2, Repo: "snissn/astra-work", Status: "working"})
	_, _ = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agent-b", SessionID: sess2, Repo: "snissn/astra-work", Status: "working"})

	// Subscribe B in S2 and verify a live broadcast from A in S1 reaches B in S2!
	subB, unsubB, err := svc.SubscribeMessages("agent-b", "sse", sess2, "mac", "snissn/astra-work")
	if err != nil {
		t.Fatalf("SubscribeMessages B in S2: %v", err)
	}
	defer unsubB()

	liveBC, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID:   "agent-a",
		FromSessionID: sess1,
		ToAgentID:     "*",
		Repo:          "snissn/astra-work",
		Body:          "live broadcast from S1",
	})
	if err != nil {
		t.Fatalf("SendMessage liveBC: %v", err)
	}
	select {
	case got := <-subB.Ch:
		if got.ID != liveBC.ID {
			t.Fatalf("subB got %s, want %s", got.ID, liveBC.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("broadcast from A in S1 was erroneously suppressed for live subscriber B in S2")
	}

	// Disconnect B and send a second broadcast from A in S1 -> B in S2 MUST see it
	// in both Inbox and PopPiggybackMessagesForSession!
	unsubB()
	offlineBC, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID:   "agent-a",
		FromSessionID: sess1,
		ToAgentID:     "*",
		Repo:          "snissn/astra-work",
		Body:          "offline broadcast from S1",
	})
	if err != nil {
		t.Fatalf("SendMessage offlineBC: %v", err)
	}

	inbB, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-b", SessionID: sess2, Repo: "snissn/astra-work"})
	if err != nil {
		t.Fatalf("Inbox B in S2: %v", err)
	}
	if inbB.UnreadCount != 2 {
		t.Fatalf("expected B in S2 to see 2 unread broadcasts from S1, got %d (%+v)", inbB.UnreadCount, inbB.Messages)
	}

	piggyB := svc.PopPiggybackMessagesForSession(ctx, "agent-b", sess2, 5)
	if len(piggyB) != 1 || piggyB[0].ID != offlineBC.ID {
		t.Fatalf("expected B in S2 piggyback to return offlineBC (%s), got %+v", offlineBC.ID, piggyB)
	}

	// Meanwhile S1 itself still suppresses its own broadcasts.
	inbS1, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-a", SessionID: sess1, Repo: "snissn/astra-work"})
	if err != nil {
		t.Fatalf("Inbox A in S1: %v", err)
	}
	if inbS1.UnreadCount != 0 {
		t.Fatalf("expected S1 self-broadcast suppressed, got unread=%d", inbS1.UnreadCount)
	}
}

func TestCanonicalSessionDeliveryAndAckDoNotPolluteOtherSessionSharingBareAgent(t *testing.T) {
	ctx := context.Background()
	svc, st := openTestCoordAt(t, t.TempDir())
	defer func() {
		svc.Close()
		_ = st.Close()
	}()

	const sess1 = "11111111-aaaa-4bbb-8ccc-111111111111"
	const sess2 = "22222222-dddd-4eee-8fff-222222222222"

	// Agent A has live streams in S1 (repo-1) and S2 (repo-2); B also belongs to S2.
	sub1, unsub1, err := svc.SubscribeMessages("agent-a", "sse", sess1, "mac", "org/repo-1")
	if err != nil {
		t.Fatalf("SubscribeMessages A in S1: %v", err)
	}
	defer unsub1()
	_, unsub2, err := svc.SubscribeMessages("agent-a", "sse", sess2, "mac", "org/repo-2")
	if err != nil {
		t.Fatalf("SubscribeMessages A in S2: %v", err)
	}
	defer unsub2()
	_, _ = svc.TouchPresence(ctx, TouchPresenceInput{AgentID: "agent-b", SessionID: sess2, Repo: "org/repo-1", Status: "working"})

	// Broadcast in org/repo-1 delivers live ONLY to A's S1 stream -> must record
	// DeliveredBySession[S1] ONLY (NOT bare DeliveredBy["agent-a"])!
	bc, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "*",
		Repo:        "org/repo-1",
		Body:        "repo-1 broadcast",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	select {
	case got := <-sub1.Ch:
		if got.ID != bc.ID {
			t.Fatalf("sub1 got %s, want %s", got.ID, bc.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for broadcast on sub1")
	}
	if len(bc.DeliveredBy) != 0 {
		t.Fatalf("canonical session live push must NOT write bare agent DeliveredBy, got %+v", bc.DeliveredBy)
	}
	if _, ok := bc.DeliveredBySession[sess1]; !ok || bc.DeliveredCount != 1 {
		t.Fatalf("expected DeliveredBySession[S1] with DeliveredCount=1, got count=%d map=%+v", bc.DeliveredCount, bc.DeliveredBySession)
	}

	// B in S2 (which shares bare agent "agent-a" via sub2) MUST still receive bc via piggyback!
	piggyB := svc.PopPiggybackMessagesForSession(ctx, "agent-b", sess2, 5)
	if len(piggyB) != 1 || piggyB[0].ID != bc.ID {
		t.Fatalf("expected B in S2 to receive bc via piggyback despite S1 delivery to agent-a, got %+v", piggyB)
	}

	// Acking in S1 records AckBySession[S1] ONLY (NOT bare AckBy["agent-a"]),
	// so B in S2 STILL sees unread=1!
	if _, err := svc.AckMessages(ctx, AckInput{
		AgentID:   "agent-a",
		SessionID: sess1,
		MessageID: bc.ID,
	}); err != nil {
		t.Fatalf("AckMessages S1: %v", err)
	}
	listed := svc.ListMessages(ctx, MessageListOptions{Repo: "org/repo-1", Limit: 10})
	if len(listed) != 1 || len(listed[0].AckBy) != 0 || listed[0].AckCount != 1 {
		t.Fatalf("expected AckBy empty and AckCount=1 after S1 ack, got %+v", listed)
	}
	inbB, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-b", SessionID: sess2, Repo: "org/repo-1"})
	if err != nil {
		t.Fatalf("Inbox B in S2 after S1 ack: %v", err)
	}
	if inbB.UnreadCount != 1 {
		t.Fatalf("S1 ack polluted S2: expected B unread=1, got %d", inbB.UnreadCount)
	}

	// Acking in S2 increments AckCount to 2 and clears S2 unread.
	if _, err := svc.AckMessages(ctx, AckInput{
		AgentID:   "agent-b",
		SessionID: sess2,
		MessageID: bc.ID,
	}); err != nil {
		t.Fatalf("AckMessages S2: %v", err)
	}
	listed = svc.ListMessages(ctx, MessageListOptions{Repo: "org/repo-1", Limit: 10})
	if len(listed) != 1 || listed[0].AckCount != 2 {
		t.Fatalf("expected AckCount == 2 after both S1 and S2 ack, got %+v", listed)
	}
}

func BenchmarkPopPiggybackMessagesForSession(b *testing.B) {
	ctx := context.Background()
	st, err := store.Open(config.Config{
		DataDir:       b.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	svc, err := OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		b.Fatalf("OpenOnManager: %v", err)
	}
	defer svc.Close()

	const canonSess = "414b3b4d-e378-4651-8f1d-b31ba2f5380d"
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "antigravity-laptop",
		SessionID: canonSess,
		Repo:      "snissn/astra-work",
		Status:    "working",
	}); err != nil {
		b.Fatalf("TouchPresence: %v", err)
	}
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
		AgentID:   "antigravity-coordinator-laptop",
		SessionID: canonSess,
		Repo:      "snissn/astra-work",
		Status:    "working",
	}); err != nil {
		b.Fatalf("TouchPresence alias: %v", err)
	}
	// Prime piggyback cursor so idle path is warmed.
	_ = svc.PopPiggybackMessagesForSession(ctx, "antigravity-laptop", canonSess, 5)

	b.Run("IdleFastPath", func(b *testing.B) {
		before := svc.IndexStats()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if msgs := svc.PopPiggybackMessagesForSession(ctx, "antigravity-laptop", canonSess, 5); len(msgs) != 0 {
				b.Fatalf("unexpected msgs: %d", len(msgs))
			}
		}
		b.StopTimer()
		if after := svc.IndexStats(); after.IndexedQueries != before.IndexedQueries || after.FullScanQueries != before.FullScanQueries {
			b.Fatalf("expected 0 DB queries on IdleFastPath, before=%+v after=%+v", before, after)
		}
	})

	b.Run("SessionAliasSwitchFastPath", func(b *testing.B) {
		before := svc.IndexStats()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			alias := "antigravity-laptop"
			if i&1 == 1 {
				alias = "antigravity-coordinator-laptop"
			}
			if msgs := svc.PopPiggybackMessagesForSession(ctx, alias, canonSess, 5); len(msgs) != 0 {
				b.Fatalf("unexpected msgs: %d", len(msgs))
			}
		}
		b.StopTimer()
		if after := svc.IndexStats(); after.IndexedQueries != before.IndexedQueries || after.FullScanQueries != before.FullScanQueries {
			b.Fatalf("expected 0 DB queries on SessionAliasSwitchFastPath, before=%+v after=%+v", before, after)
		}
	})
}

func BenchmarkReleaseLeaseByLeaseID(b *testing.B) {
	ctx := context.Background()
	st, err := store.Open(config.Config{
		DataDir:       b.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	svc, err := OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		b.Fatalf("OpenOnManager: %v", err)
	}
	defer svc.Close()

	const canonSess = "414b3b4d-e378-4651-8f1d-b31ba2f5380d"
	// Seed 32 background leases so secondary index lookup is exercised over non-trivial collection.
	for i := 0; i < 32; i++ {
		if _, err := svc.AcquireLease(ctx, AcquireLeaseInput{
			Resource:  "snissn/astra-work#BG-" + string(rune('A'+i%26)) + string(rune('0'+i/26)),
			Repo:      "snissn/astra-work",
			AgentID:   "bg-agent",
			SessionID: "99999999-aaaa-bbbb-cccc-dddddddddddd",
			TTLSec:    600,
		}); err != nil {
			b.Fatalf("seed AcquireLease: %v", err)
		}
	}

	baseStats := svc.IndexStats()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		acq, err := svc.AcquireLease(ctx, AcquireLeaseInput{
			Resource:  "snissn/astra-work#BENCH-LEASE",
			Repo:      "snissn/astra-work",
			AgentID:   "antigravity-laptop",
			SessionID: canonSess,
			TTLSec:    300,
		})
		if err != nil || !acq.OK || acq.Lease == nil {
			b.Fatalf("AcquireLease: err=%v res=%+v", err, acq)
		}
		lid := acq.Lease.LeaseID
		b.StartTimer()

		rel, err := svc.ReleaseLease(ctx, ReleaseLeaseInput{
			AgentID:   "antigravity-laptop",
			SessionID: canonSess,
			LeaseID:   lid,
		})
		if err != nil || !rel.OK {
			b.Fatalf("ReleaseLease: err=%v res=%+v", err, rel)
		}
	}
	b.StopTimer()
	if stats := svc.IndexStats(); stats.FullScanQueries != baseStats.FullScanQueries {
		b.Fatalf("expected 0 new FullScanQueries in BenchmarkReleaseLeaseByLeaseID, before=%+v after=%+v", baseStats, stats)
	}
}
