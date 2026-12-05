package mcpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/snissn/gomap/TreeDB"
	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/mcpserver"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

type testSMEntity struct {
	Name         string   `json:"name"`
	EntityType   string   `json:"entityType"`
	Observations []string `json:"observations"`
}

type testSMRelation struct {
	From         string `json:"from"`
	To           string `json:"to"`
	RelationType string `json:"relationType"`
}

type testSMGraph struct {
	Entities  []testSMEntity   `json:"entities"`
	Relations []testSMRelation `json:"relations"`
}

func openCompatTestStore(t *testing.T, dataDir string, withVectors, readOnly bool) *store.Store {
	t.Helper()
	cfg := config.Config{
		DataDir:       dataDir,
		DisableGitHub: true,
		DisableWatch:  true,
	}
	if withVectors {
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 64,
		}
	}
	st, err := store.Open(cfg, readOnly)
	if err != nil {
		t.Fatalf("store.Open(readOnly=%v): %v", readOnly, err)
	}
	return st
}

func TestNormalizeMemoryCompat(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", mcpserver.MemoryCompatTreeDB, false},
		{"treedb", mcpserver.MemoryCompatTreeDB, false},
		{" TreeDB ", mcpserver.MemoryCompatTreeDB, false},
		{"server-memory", mcpserver.MemoryCompatServerMemory, false},
		{" SERVER-MEMORY ", mcpserver.MemoryCompatServerMemory, false},
		{"mem0", "", true},
		{"invalid", "", true},
	} {
		got, err := mcpserver.NormalizeMemoryCompat(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeMemoryCompat(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeMemoryCompat(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("NormalizeMemoryCompat(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDefaultMCPUnchangedByServerMemoryCompat(t *testing.T) {
	st := openCompatTestStore(t, filepath.Join(t.TempDir(), "db"), false, false)
	defer st.Close()

	defaultSrv := mcpserver.New(st, nil)
	if err := defaultSrv.SetMemoryCompat(mcpserver.MemoryCompatServerMemory); err == nil {
		t.Fatalf("expected SetMemoryCompat(server-memory) to fail on default mcp server")
	}

	rawList, err := defaultSrv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var listEnv struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawList, &listEnv); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	compatNames := []string{
		"create_entities", "create_relations", "add_observations",
		"delete_entities", "delete_observations", "delete_relations",
		"read_graph", "search_nodes", "open_nodes",
	}
	for _, tool := range listEnv.Result.Tools {
		if slices.Contains(compatNames, tool.Name) {
			t.Fatalf("default mcp tools/list must not contain server-memory compat tool %q", tool.Name)
		}
	}
}

func TestServerMemoryCompat_All9ToolsAndReopen(t *testing.T) {
	for _, withVectors := range []bool{false, true} {
		name := "lexical"
		if withVectors {
			name = "with_vectors"
		}
		t.Run(name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "sm-db")
			st := openCompatTestStore(t, dataDir, withVectors, false)
			srv := mcpserver.NewServerMemoryCompat(st, memory.NewService(st))

			// 0. initialize returns non-empty instructions.
			rawInit, err := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`))
			if err != nil {
				t.Fatalf("initialize: %v", err)
			}
			var initEnv struct {
				Result struct {
					Instructions string `json:"instructions"`
				} `json:"result"`
			}
			if err := json.Unmarshal(rawInit, &initEnv); err != nil || !strings.Contains(initEnv.Result.Instructions, "create_entities") {
				t.Fatalf("unexpected initialize response: %s err=%v", string(rawInit), err)
			}

			// 1. tools/list returns exactly the 9 @modelcontextprotocol/server-memory tools.
			rawList, err := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			if err != nil {
				t.Fatalf("tools/list: %v", err)
			}
			var listEnv struct {
				Result struct {
					Tools []struct {
						Name string `json:"name"`
					} `json:"tools"`
				} `json:"result"`
			}
			if err := json.Unmarshal(rawList, &listEnv); err != nil {
				t.Fatalf("decode tools/list: %v", err)
			}
			wantTools := []string{
				"create_entities", "create_relations", "add_observations",
				"delete_entities", "delete_observations", "delete_relations",
				"read_graph", "search_nodes", "open_nodes",
			}
			gotTools := make([]string, 0, len(listEnv.Result.Tools))
			for _, td := range listEnv.Result.Tools {
				gotTools = append(gotTools, td.Name)
			}
			if !slices.Equal(gotTools, wantTools) {
				t.Fatalf("tools/list = %v, want %v", gotTools, wantTools)
			}

			// Non-compat tools are cleanly rejected.
			if txt, isErr := callMCPTool(t, srv, "memory_retain", map[string]any{"body": "x"}); !isErr {
				t.Fatalf("expected memory_retain to be rejected in server-memory compat mode, got: %s", txt)
			}
			if txt, isErr := callMCPTool(t, srv, "search_code", map[string]any{"query": "x"}); !isErr {
				t.Fatalf("expected search_code to be rejected in server-memory compat mode, got: %s", txt)
			}

			// 2. create_entities (with duplicate in batch and subsequent duplicate ignored).
			txt, isErr := callMCPTool(t, srv, "create_entities", map[string]any{
				"entities": []map[string]any{
					{"name": "Alice", "entityType": "Person", "observations": []string{"Works on TreeDB", "Works on TreeDB", "Lives in Hawaii"}},
					{"name": "Bob", "entityType": "Person", "observations": []string{"Reviews PRs"}},
					{"name": "TreeDB", "entityType": "Project", "observations": []string{"Embedded Go storage engine"}},
					{"name": "Alice", "entityType": "Duplicate", "observations": []string{"Should be ignored"}},
				},
			})
			if isErr {
				t.Fatalf("create_entities: %s", txt)
			}
			var createdEnts []testSMEntity
			if err := json.Unmarshal([]byte(txt), &createdEnts); err != nil {
				t.Fatalf("decode create_entities: %v (%s)", err, txt)
			}
			if len(createdEnts) != 3 {
				t.Fatalf("expected 3 created entities, got %d: %+v", len(createdEnts), createdEnts)
			}
			if len(createdEnts[0].Observations) != 2 {
				t.Fatalf("expected deduplicated observations for Alice, got %+v", createdEnts[0].Observations)
			}

			// Second create_entities with existing name returns empty list.
			txt, isErr = callMCPTool(t, srv, "create_entities", map[string]any{
				"entities": []map[string]any{
					{"name": "Alice", "entityType": "Other", "observations": []string{"Ignored"}},
				},
			})
			if isErr || txt != "[]" {
				t.Fatalf("expected [] for duplicate entity, got txt=%s isErr=%v", txt, isErr)
			}

			// 3. create_relations (with duplicate ignored).
			txt, isErr = callMCPTool(t, srv, "create_relations", map[string]any{
				"relations": []map[string]any{
					{"from": "Alice", "to": "TreeDB", "relationType": "maintains"},
					{"from": "Alice", "to": "Bob", "relationType": "collaborates_with"},
					{"from": "Bob", "to": "TreeDB", "relationType": "reviews"},
					{"from": "Alice", "to": "TreeDB", "relationType": "maintains"},
				},
			})
			if isErr {
				t.Fatalf("create_relations: %s", txt)
			}
			var createdRels []testSMRelation
			if err := json.Unmarshal([]byte(txt), &createdRels); err != nil || len(createdRels) != 3 {
				t.Fatalf("expected 3 created relations, got %s err=%v", txt, err)
			}
			txt, isErr = callMCPTool(t, srv, "create_relations", map[string]any{
				"relations": []map[string]any{
					{"from": "Alice", "to": "TreeDB", "relationType": "maintains"},
				},
			})
			if isErr || txt != "[]" {
				t.Fatalf("expected [] for duplicate relation, got txt=%s isErr=%v", txt, isErr)
			}

			// 4. add_observations (adds new, skips duplicates, errors on missing entity).
			txt, isErr = callMCPTool(t, srv, "add_observations", map[string]any{
				"observations": []map[string]any{
					{"entityName": "Alice", "contents": []string{"Works on TreeDB", "Prefers Go 1.26"}},
				},
			})
			if isErr {
				t.Fatalf("add_observations: %s", txt)
			}
			var addedRes []struct {
				EntityName        string   `json:"entityName"`
				AddedObservations []string `json:"addedObservations"`
			}
			if err := json.Unmarshal([]byte(txt), &addedRes); err != nil || len(addedRes) != 1 || !slices.Equal(addedRes[0].AddedObservations, []string{"Prefers Go 1.26"}) {
				t.Fatalf("unexpected add_observations output: %s err=%v", txt, err)
			}

			// Missing entity returns error.
			if txt, isErr := callMCPTool(t, srv, "add_observations", map[string]any{
				"observations": []map[string]any{
					{"entityName": "Ghost", "contents": []string{"boo"}},
				},
			}); !isErr || !strings.Contains(txt, "Ghost") {
				t.Fatalf("expected not-found error for Ghost, got txt=%s isErr=%v", txt, isErr)
			}

			// 5. read_graph returns all 3 entities and 3 relations.
			txt, isErr = callMCPTool(t, srv, "read_graph", map[string]any{})
			if isErr {
				t.Fatalf("read_graph: %s", txt)
			}
			var g testSMGraph
			if err := json.Unmarshal([]byte(txt), &g); err != nil {
				t.Fatalf("decode read_graph: %v", err)
			}
			if len(g.Entities) != 3 || len(g.Relations) != 3 {
				t.Fatalf("expected 3 entities and 3 relations, got %+v", g)
			}

			// 6. search_nodes filters entities and restricts relations to matched nodes.
			txt, isErr = callMCPTool(t, srv, "search_nodes", map[string]any{"query": "person"})
			if isErr {
				t.Fatalf("search_nodes: %s", txt)
			}
			var sg testSMGraph
			if err := json.Unmarshal([]byte(txt), &sg); err != nil {
				t.Fatalf("decode search_nodes: %v", err)
			}
			if len(sg.Entities) != 2 {
				t.Fatalf("expected 2 Person entities, got %+v", sg.Entities)
			}
			if len(sg.Relations) != 1 || sg.Relations[0].From != "Alice" || sg.Relations[0].To != "Bob" {
				t.Fatalf("expected only Alice->Bob relation between matched Persons, got %+v", sg.Relations)
			}

			// 7. open_nodes retrieves requested entities and relations between them.
			txt, isErr = callMCPTool(t, srv, "open_nodes", map[string]any{"names": []string{"Alice", "TreeDB", "Missing"}})
			if isErr {
				t.Fatalf("open_nodes: %s", txt)
			}
			var og testSMGraph
			if err := json.Unmarshal([]byte(txt), &og); err != nil {
				t.Fatalf("decode open_nodes: %v", err)
			}
			if len(og.Entities) != 2 || len(og.Relations) != 1 || og.Relations[0].RelationType != "maintains" {
				t.Fatalf("unexpected open_nodes result: %+v", og)
			}

			// 8. delete_observations removes targeted observation only.
			txt, isErr = callMCPTool(t, srv, "delete_observations", map[string]any{
				"deletions": []map[string]any{
					{"entityName": "Alice", "observations": []string{"Lives in Hawaii", "nonexistent"}},
				},
			})
			if isErr {
				t.Fatalf("delete_observations: %s", txt)
			}
			txt, isErr = callMCPTool(t, srv, "open_nodes", map[string]any{"names": []string{"Alice"}})
			if isErr {
				t.Fatalf("open_nodes(Alice): %s", txt)
			}
			if err := json.Unmarshal([]byte(txt), &og); err != nil || len(og.Entities) != 1 {
				t.Fatalf("decode Alice: %s err=%v", txt, err)
			}
			if !slices.Equal(og.Entities[0].Observations, []string{"Works on TreeDB", "Prefers Go 1.26"}) {
				t.Fatalf("unexpected Alice observations after delete: %+v", og.Entities[0].Observations)
			}

			// 9. delete_relations removes targeted relation.
			txt, isErr = callMCPTool(t, srv, "delete_relations", map[string]any{
				"relations": []map[string]any{
					{"from": "Alice", "to": "Bob", "relationType": "collaborates_with"},
				},
			})
			if isErr {
				t.Fatalf("delete_relations: %s", txt)
			}

			// 10. delete_entities cascades relation deletion for Bob.
			txt, isErr = callMCPTool(t, srv, "delete_entities", map[string]any{
				"entityNames": []string{"Bob"},
			})
			if isErr {
				t.Fatalf("delete_entities: %s", txt)
			}

			// Close and reopen store to verify full TreeDB durability!
			if err := st.Close(); err != nil {
				t.Fatalf("st.Close: %v", err)
			}
			st2 := openCompatTestStore(t, dataDir, withVectors, false)
			defer st2.Close()
			srv2 := mcpserver.NewServerMemoryCompat(st2, memory.NewService(st2))

			txt, isErr = callMCPTool(t, srv2, "read_graph", map[string]any{})
			if isErr {
				t.Fatalf("read_graph after reopen: %s", txt)
			}
			var g2 testSMGraph
			if err := json.Unmarshal([]byte(txt), &g2); err != nil {
				t.Fatalf("decode read_graph after reopen: %v", err)
			}
			if len(g2.Entities) != 2 {
				t.Fatalf("expected 2 entities after reopen (Alice, TreeDB), got %+v", g2.Entities)
			}
			if len(g2.Relations) != 1 || g2.Relations[0].From != "Alice" || g2.Relations[0].To != "TreeDB" {
				t.Fatalf("expected 1 surviving relation Alice->TreeDB after reopen, got %+v", g2.Relations)
			}

			// Verify read-only store allows reads and rejects writes.
			if err := st2.Close(); err != nil {
				t.Fatalf("st2.Close: %v", err)
			}
			stRO := openCompatTestStore(t, dataDir, withVectors, true)
			defer stRO.Close()
			srvRO := mcpserver.NewServerMemoryCompat(stRO, memory.NewService(stRO))
			if txt, isErr := callMCPTool(t, srvRO, "read_graph", map[string]any{}); isErr || !strings.Contains(txt, "Alice") {
				t.Fatalf("expected read_graph to succeed on read-only store, got txt=%s isErr=%v", txt, isErr)
			}
			if txt, isErr := callMCPTool(t, srvRO, "create_entities", map[string]any{
				"entities": []map[string]any{{"name": "RO", "entityType": "X", "observations": []string{"a"}}},
			}); !isErr {
				t.Fatalf("expected create_entities to fail on read-only store, got: %s", txt)
			}
		})
	}
}

func TestServerMemoryCompat_ConcurrentRace(t *testing.T) {
	st := openCompatTestStore(t, filepath.Join(t.TempDir(), "race-db"), false, false)
	defer st.Close()
	srv := mcpserver.NewServerMemoryCompat(st, memory.NewService(st))

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("Entity-%d", i)
			txt, isErr := callMCPTool(t, srv, "create_entities", map[string]any{
				"entities": []map[string]any{
					{"name": name, "entityType": "Node", "observations": []string{"init"}},
				},
			})
			if isErr {
				t.Errorf("create_entities(%s): %s", name, txt)
				return
			}
			if txt, isErr := callMCPTool(t, srv, "add_observations", map[string]any{
				"observations": []map[string]any{
					{"entityName": name, "contents": []string{"obs-1"}},
				},
			}); isErr {
				t.Errorf("add_observations(%s): %s", name, txt)
			}
			if txt, isErr := callMCPTool(t, srv, "search_nodes", map[string]any{"query": "obs-1"}); isErr {
				t.Errorf("search_nodes: %s", txt)
			}
		}()
	}
	wg.Wait()

	txt, isErr := callMCPTool(t, srv, "read_graph", map[string]any{})
	if isErr {
		t.Fatalf("read_graph: %s", txt)
	}
	var g testSMGraph
	if err := json.Unmarshal([]byte(txt), &g); err != nil {
		t.Fatalf("decode read_graph: %v", err)
	}
	if len(g.Entities) != 6 {
		t.Fatalf("expected 6 entities after concurrent writes, got %d", len(g.Entities))
	}
}

func TestServerMemoryCompat_SubstringParity(t *testing.T) {
	st := openCompatTestStore(t, filepath.Join(t.TempDir(), "sub-db"), false, false)
	defer st.Close()
	srv := mcpserver.NewServerMemoryCompat(st, memory.NewService(st))
	if txt, isErr := callMCPTool(t, srv, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": "cat", "entityType": "Animal", "observations": []string{"feline"}},
			{"name": "concatenate", "entityType": "Operation", "observations": []string{"joins strings"}},
			{"name": "dog", "entityType": "Animal", "observations": []string{"canine"}},
		},
	}); isErr {
		t.Fatalf("create_entities: %s", txt)
	}

	assertSearchNames := func(query string, want []string) {
		t.Helper()
		txt, isErr := callMCPTool(t, srv, "search_nodes", map[string]any{"query": query})
		if isErr {
			t.Fatalf("search_nodes(%q): %s", query, txt)
		}
		var g testSMGraph
		if err := json.Unmarshal([]byte(txt), &g); err != nil {
			t.Fatalf("decode search_nodes(%q): %v", query, err)
		}
		if len(g.Entities) != len(want) {
			t.Fatalf("search_nodes(%q): got %d entities (%+v), want %v", query, len(g.Entities), g.Entities, want)
		}
		for i, w := range want {
			if g.Entities[i].Name != w {
				t.Fatalf("search_nodes(%q)[%d]: got %q, want %q", query, i, g.Entities[i].Name, w)
			}
		}
	}

	// Exact token + substring match must return BOTH "cat" and "concatenate".
	assertSearchNames("cat", []string{"cat", "concatenate"})
	// Short (<3 byte) substring query must also return both.
	assertSearchNames("ca", []string{"cat", "concatenate", "dog"}) // "canine" contains "ca"
	// Incremental update via add_observations must be reflected immediately.
	if txt, isErr := callMCPTool(t, srv, "add_observations", map[string]any{
		"observations": []map[string]any{
			{"entityName": "dog", "contents": []string{"chases caterpillar"}},
		},
	}); isErr {
		t.Fatalf("add_observations: %s", txt)
	}
	assertSearchNames("cat", []string{"cat", "concatenate", "dog"})
	// delete_observations removes the match from the index.
	if txt, isErr := callMCPTool(t, srv, "delete_observations", map[string]any{
		"deletions": []map[string]any{
			{"entityName": "dog", "observations": []string{"chases caterpillar"}},
		},
	}); isErr {
		t.Fatalf("delete_observations: %s", txt)
	}
	assertSearchNames("cat", []string{"cat", "concatenate"})

	// Unicode, Kelvin-sign ASCII case-folding, & escaped quote queries must match accurately.
	if txt, isErr := callMCPTool(t, srv, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": "Café", "entityType": "Place", "observations": []string{`serves "espresso"`}},
			{"name": "\u212aelvin", "entityType": "Unit", "observations": []string{"temperature"}},
		},
	}); isErr {
		t.Fatalf("create_entities(unicode): %s", txt)
	}
	assertSearchNames("café", []string{"Café"})
	assertSearchNames(`"espresso"`, []string{"Café"})
	assertSearchNames("kelvin", []string{"\u212aelvin"})
}

func TestServerMemoryCompat_TrigramFastPathAndFallback(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "sm-trigram")
	st := openCompatTestStore(t, dataDir, false, false)
	defer st.Close()

	if !st.HasSMTrigramIndex() {
		t.Fatalf("expected AgentMemories to have native sm_trigrams index")
	}

	srv := mcpserver.NewServerMemoryCompat(st, memory.NewService(st))
	if txt, isErr := callMCPTool(t, srv, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": "cat", "entityType": "Animal", "observations": []string{"feline"}},
			{"name": "concatenate", "entityType": "Op", "observations": []string{"join strings"}},
			{"name": "CAFÉ", "entityType": "Place", "observations": []string{"serves foo-bar latte"}},
			{"name": "kelvin", "entityType": "Unit", "observations": []string{"SI temperature"}},
			{"name": "ai-core", "entityType": "System", "observations": []string{"x marks the spot"}},
		},
	}); isErr {
		t.Fatalf("create_entities: %s", txt)
	}

	assertSearch := func(query string, want []string) {
		t.Helper()
		txt, isErr := callMCPTool(t, srv, "search_nodes", map[string]any{"query": query})
		if isErr {
			t.Fatalf("search_nodes(%q): %s", query, txt)
		}
		var g testSMGraph
		if err := json.Unmarshal([]byte(txt), &g); err != nil {
			t.Fatalf("decode search_nodes(%q): %v", query, err)
		}
		got := make([]string, 0, len(g.Entities))
		for _, e := range g.Entities {
			got = append(got, e.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("search_nodes(%q) = %v, want %v", query, got, want)
		}
	}

	// Trigram fast path (>= 3 runes):
	assertSearch("cat", []string{"cat", "concatenate"})
	assertSearch("café", []string{"CAFÉ"})
	assertSearch("\u212aelvin", []string{"kelvin"})
	assertSearch("foo-bar", []string{"CAFÉ"})
	// 1-2 rune fallback:
	assertSearch("ai", []string{"ai-core"})
	assertSearch("x", []string{"ai-core"})
}

func TestServerMemoryCompat_CommandWALDurableReopen(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "sm-wal-durable")
	cfg := config.Config{
		DataDir:           dataDir,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if st.DurabilityProfile() != treedb.ProfileCommandWALDurable {
		_ = st.Close()
		t.Fatalf("DurabilityProfile = %q, want %q", st.DurabilityProfile(), treedb.ProfileCommandWALDurable)
	}
	srv := mcpserver.NewServerMemoryCompat(st, memory.NewService(st))
	if txt, isErr := callMCPTool(t, srv, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": "Alpha", "entityType": "Service", "observations": []string{"initial observation"}},
		},
	}); isErr {
		_ = st.Close()
		t.Fatalf("create_entities: %s", txt)
	}
	if txt, isErr := callMCPTool(t, srv, "add_observations", map[string]any{
		"observations": []map[string]any{
			{"entityName": "Alpha", "contents": []string{"wal-synced observation"}},
		},
	}); isErr {
		_ = st.Close()
		t.Fatalf("add_observations: %s", txt)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// Reopen and verify WAL-synced writes persisted without explicit Checkpoint().
	st2, err := store.Open(config.Config{
		DataDir:       dataDir,
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("reopen store.Open: %v", err)
	}
	defer st2.Close()
	if st2.DurabilityProfile() != treedb.ProfileCommandWALDurable {
		t.Fatalf("reopened DurabilityProfile = %q, want %q", st2.DurabilityProfile(), treedb.ProfileCommandWALDurable)
	}
	srv2 := mcpserver.NewServerMemoryCompat(st2, memory.NewService(st2))
	txt, isErr := callMCPTool(t, srv2, "search_nodes", map[string]any{"query": "wal-synced"})
	if isErr {
		t.Fatalf("search_nodes after reopen: %s", txt)
	}
	var g testSMGraph
	if err := json.Unmarshal([]byte(txt), &g); err != nil {
		t.Fatalf("decode search_nodes: %v", err)
	}
	if len(g.Entities) != 1 || g.Entities[0].Name != "Alpha" || !slices.Contains(g.Entities[0].Observations, "wal-synced observation") {
		t.Fatalf("unexpected reopened entity: %+v", g.Entities)
	}
}
