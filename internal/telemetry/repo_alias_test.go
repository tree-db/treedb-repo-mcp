package telemetry

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestControlStoreCanonicalRepoAliasNormalizationAndLegacyMerge(t *testing.T) {
	ctx := context.Background()
	cs, err := OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	// 1. Seed legacy alias records BEFORE wiring canonicalizer/aliases resolver.
	if _, err := cs.RecordTurn(ctx, TurnInput{
		AgentID:   "agy-legacy",
		SessionID: "414b3b4d-e378-4651-8f1d-b31ba2f5380d",
		Repo:      "snissn/kpx-work",
		Status:    "working",
		Summary:   "legacy kpx-work turn",
	}); err != nil {
		t.Fatalf("legacy RecordTurn: %v", err)
	}
	if err := cs.RecordEvent(EventInput{
		Tool:      "search_code",
		Repo:      "snissn/kpx-work",
		AgentID:   "agy-legacy",
		SessionID: "414b3b4d-e378-4651-8f1d-b31ba2f5380d",
		Hits:      3,
	}); err != nil {
		t.Fatalf("legacy RecordEvent 1: %v", err)
	}
	if err := cs.RecordEvent(EventInput{
		Tool:      "find_symbol",
		Repo:      "kpx-work",
		AgentID:   "agy-legacy",
		SessionID: "414b3b4d-e378-4651-8f1d-b31ba2f5380d",
		Hits:      2,
	}); err != nil {
		t.Fatalf("legacy RecordEvent 2: %v", err)
	}
	// Seed a legacy mixed-case spelling ("Team/Old") that is NOT returned by
	// RepoAliasesFor (only mapped by canonicalizer) to verify exact-case TreeDB
	// repo index probing discovers all mixed-case repo_usage rows (U9S8).
	if err := cs.RecordEvent(EventInput{
		Tool:      "phrase_search",
		Repo:      "Team/Old",
		AgentID:   "agy-legacy",
		SessionID: "414b3b4d-e378-4651-8f1d-b31ba2f5380d",
		Hits:      1,
	}); err != nil {
		t.Fatalf("legacy RecordEvent mixed-case: %v", err)
	}
	cs.TouchRepo("snissn/kpx-work", "agy-legacy", "search_code")

	// 2. Wire canonicalizer + aliases resolver (kpx-work, snissn/kpx-work -> snissn/astra-work).
	cs.SetRepoCanonicalizer(func(raw string) string {
		trimmed := strings.TrimSpace(raw)
		switch strings.ToLower(trimmed) {
		case "":
			return ""
		case "global":
			return "global"
		case "snissn/astra-work", "astra-work", "snissn/kpx-work", "kpx-work", "team/old":
			return "snissn/astra-work"
		case "snissn/physics", "physics":
			return "snissn/physics"
		default:
			return trimmed
		}
	})
	cs.SetRepoAliasesResolver(func(raw string) []string {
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

	// 3. New writes via aliases normalize to canonical "snissn/astra-work",
	//    and ev.Repos deduplicates canonicalized entries.
	newTurn, err := cs.RecordTurn(ctx, TurnInput{
		AgentID:   "agy-new",
		SessionID: "99999999-aaaa-bbbb-cccc-dddddddddddd",
		Repo:      "kpx-work",
		Status:    "done",
		Summary:   "canonicalized turn",
	})
	if err != nil {
		t.Fatalf("new RecordTurn: %v", err)
	}
	if newTurn.Repo != "snissn/astra-work" {
		t.Fatalf("expected canonical turn repo snissn/astra-work, got %q", newTurn.Repo)
	}
	if err := cs.RecordEvent(EventInput{
		Tool:      "search_code",
		Repos:     []string{"snissn/kpx-work", "kpx-work", "snissn/physics"},
		AgentID:   "agy-new",
		SessionID: "99999999-aaaa-bbbb-cccc-dddddddddddd",
		Hits:      5,
	}); err != nil {
		t.Fatalf("new multi-repo RecordEvent: %v", err)
	}
	if err := cs.RecordEvent(EventInput{
		Tool:      "list_repos",
		Repo:      "",
		AgentID:   "agy-new",
		SessionID: "99999999-aaaa-bbbb-cccc-dddddddddddd",
	}); err != nil {
		t.Fatalf("empty-repo RecordEvent: %v", err)
	}

	now := time.Now().UTC()

	// 4. RepoUsageMap merges legacy snissn/kpx-work + kpx-work + new snissn/astra-work rows.
	usage := cs.RepoUsageMap()
	u, ok := usage["snissn/astra-work"]
	if !ok {
		t.Fatalf("expected merged snissn/astra-work in RepoUsageMap, got %+v", usage)
	}
	if _, legacyLeak := usage["snissn/kpx-work"]; legacyLeak {
		t.Fatalf("expected legacy alias snissn/kpx-work to be merged into canonical key, got %+v", usage)
	}
	// 3 legacy events (snissn/kpx-work + kpx-work + Snissn/KPX-Work) + 1 multi-repo event
	// (deduped across snissn/kpx-work + kpx-work) = 4 total queries
	// (TouchRepo updates LastUsedAt without incrementing TotalQueries).
	if u.TotalQueries != 4 {
		t.Fatalf("expected merged TotalQueries == 4 for snissn/astra-work, got %d (%+v)", u.TotalQueries, u)
	}

	// 5. RepoQueries24h unifies legacy + canonical events under canonical lowercase key.
	q24 := cs.RepoQueries24h(now)
	if q24["snissn/astra-work"] != 4 {
		t.Fatalf("expected RepoQueries24h[snissn/astra-work] == 4, got %+v", q24)
	}
	if q24["snissn/physics"] != 1 {
		t.Fatalf("expected RepoQueries24h[snissn/physics] == 1, got %+v", q24)
	}

	// 6. All filtered queries return unified canonical+legacy records for every spelling.
	for _, filterRepo := range []string{"snissn/astra-work", "snissn/kpx-work", "kpx-work"} {
		turns, err := cs.ListTurns(TurnFilter{Repo: filterRepo, Limit: 20})
		if err != nil {
			t.Fatalf("ListTurns(%q): %v", filterRepo, err)
		}
		if len(turns) != 2 {
			t.Fatalf("ListTurns(%q): expected 2 unified turns, got %d", filterRepo, len(turns))
		}

		events, err := cs.ListEvents(EventFilter{Repo: filterRepo, Limit: 20})
		if err != nil {
			t.Fatalf("ListEvents(%q): %v", filterRepo, err)
		}
		if len(events) != 4 {
			t.Fatalf("ListEvents(%q): expected 4 unified events (including mixed-case legacy), got %d", filterRepo, len(events))
		}
		// Check that multi-repo event has canonical deduplicated Repos.
		for _, ev := range events {
			if len(ev.Repos) > 0 {
				if len(ev.Repos) != 2 || ev.Repos[0] != "snissn/astra-work" || ev.Repos[1] != "snissn/physics" {
					t.Fatalf("expected deduplicated canonical ev.Repos [snissn/astra-work snissn/physics], got %+v", ev.Repos)
				}
			}
		}

		sessions := cs.ListToolCallSessions(now, 24*time.Hour, ToolCallSessionFilter{Repo: filterRepo, Limit: 20})
		if len(sessions) != 2 {
			t.Fatalf("ListToolCallSessions(%q): expected 2 unified tool call sessions, got %d (%+v)", filterRepo, len(sessions), sessions)
		}

		agentSess := cs.AgentSessionSummaries(now, 24*time.Hour, filterRepo)
		if len(agentSess) != 2 {
			t.Fatalf("AgentSessionSummaries(%q): expected 2 unified sessions, got %d (%+v)", filterRepo, len(agentSess), agentSess)
		}
		for _, s := range agentSess {
			if s.Repo != "snissn/astra-work" {
				t.Fatalf("AgentSessionSummaries(%q): expected canonical repo on summary, got %+v", filterRepo, s)
			}
		}

		ov, _, snapSess, snapTurns, snapEvents := cs.DashboardSnapshotFiltered(now, 24*time.Hour, filterRepo, 20, 20)
		if ov.Queries24h != 4 || len(snapSess) != 2 || len(snapTurns) != 2 || len(snapEvents) != 4 {
			t.Fatalf("DashboardSnapshotFiltered(%q): unexpected counts q=%d sess=%d turns=%d events=%d",
				filterRepo, ov.Queries24h, len(snapSess), len(snapTurns), len(snapEvents))
		}
	}
}
