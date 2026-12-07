package mcpserver_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"
	backenddb "github.com/snissn/gomap/TreeDB/db"
	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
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

func copyDirSkipLock(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				// Transient temp/compaction files can vanish during a live DB snapshot.
				return nil
			}
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		name := d.Name()
		if name == "LOCK" || strings.HasSuffix(name, ".tmp") || strings.Contains(name, ".tmp.") || strings.HasPrefix(name, ".tmp") {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		in, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		defer in.Close()
		out, err := os.Create(target)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			_ = os.Remove(target)
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		return out.Close()
	})
	if err != nil {
		t.Fatalf("copyDirSkipLock(%q -> %q): %v", src, dst, err)
	}
}

func TestServerMemoryCompat_LeanSchemaCrashDurabilityAndFullModeInterop(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "sm-lean-wal")
	cfg := config.Config{
		DataDir:           dataDir,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}
	st, err := store.OpenForMemory(cfg, false, true)
	if err != nil {
		t.Fatalf("OpenForMemory(compat=true): %v", err)
	}
	if st.RepoChunks != nil || st.GHItems != nil || st.AgentMemories == nil || st.MemoryEdges == nil {
		_ = st.Close()
		t.Fatalf("expected only memory collections to be opened in OpenForMemory")
	}

	// Verify only agent_memories and memory_edges were created.
	cols, err := st.Manager().ListCollections()
	if err != nil {
		_ = st.Close()
		t.Fatalf("ListCollections: %v", err)
	}
	colNames := make([]string, 0, len(cols))
	for _, c := range cols {
		colNames = append(colNames, c.Name)
	}
	slices.Sort(colNames)
	if !slices.Equal(colNames, []string{store.ColAgentMemories, store.ColMemoryEdges}) {
		_ = st.Close()
		t.Fatalf("collections = %v, want [%s %s]", colNames, store.ColAgentMemories, store.ColMemoryEdges)
	}

	// Verify lean agent_memories schema: only namespace index + sm_trigrams text index.
	meta := st.AgentMemories.Meta()
	if len(meta.Indexes) != 1 || meta.Indexes[0].Name != "namespace" {
		_ = st.Close()
		t.Fatalf("lean agent_memories indexes = %+v, want only [namespace]", meta.Indexes)
	}
	if len(meta.TextIndexes) != 1 || meta.TextIndexes[0].Name != store.SMTrigramTextIndexName {
		_ = st.Close()
		t.Fatalf("lean agent_memories text indexes = %+v, want only [%s]", meta.TextIndexes, store.SMTrigramTextIndexName)
	}

	srv := mcpserver.NewServerMemoryCompat(st, memory.NewService(st))
	if txt, isErr := callMCPTool(t, srv, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": "Alpha", "entityType": "Service", "observations": []string{"initial observation"}},
			{"name": "Beta", "entityType": "Service", "observations": []string{"secondary service"}},
		},
	}); isErr {
		_ = st.Close()
		t.Fatalf("create_entities: %s", txt)
	}
	if txt, isErr := callMCPTool(t, srv, "create_relations", map[string]any{
		"relations": []map[string]any{
			{"from": "Alpha", "to": "Beta", "relationType": "calls"},
		},
	}); isErr {
		_ = st.Close()
		t.Fatalf("create_relations: %s", txt)
	}
	if txt, isErr := callMCPTool(t, srv, "add_observations", map[string]any{
		"observations": []map[string]any{
			{"entityName": "Alpha", "contents": []string{"crash-durable-token-99"}},
		},
	}); isErr {
		_ = st.Close()
		t.Fatalf("add_observations: %s", txt)
	}

	// Verify immediate read-after-write visibility before Close/FlushAll.
	if txt, isErr := callMCPTool(t, srv, "open_nodes", map[string]any{"names": []string{"Alpha"}}); isErr {
		_ = st.Close()
		t.Fatalf("open_nodes: %s", txt)
	} else {
		var g testSMGraph
		if err := json.Unmarshal([]byte(txt), &g); err != nil {
			_ = st.Close()
			t.Fatalf("decode open_nodes: %v", err)
		}
		if len(g.Entities) != 1 || !slices.Contains(g.Entities[0].Observations, "crash-durable-token-99") {
			_ = st.Close()
			t.Fatalf("immediate read-after-write missing observation: %+v", g.Entities)
		}
	}

	// Simulate crash BEFORE Close()/FlushAll(): snapshot DB dir on disk right after SyncDurable().
	crashDir := filepath.Join(t.TempDir(), "sm-crash-copy")
	copyDirSkipLock(t, dataDir, crashDir)
	// Rebind durable-root physical identities for the copied snapshot directory so
	// reopening a file-copied DB does not fail with a stable resource conflict on
	// leaf_vlog/value_vlog segments that already have a durable manifest entry.
	crashTreeDBDir := filepath.Join(crashDir, "treedb")
	if _, statErr := os.Stat(filepath.Join(crashTreeDBDir, "index.db")); statErr == nil {
		if err := backenddb.RebindDurableRootSnapshotV1(crashTreeDBDir); err != nil {
			_ = st.Close()
			t.Fatalf("RebindDurableRootSnapshotV1(crash snapshot): %v", err)
		}
	} else if _, statErr := os.Stat(filepath.Join(crashTreeDBDir, "primary.db")); statErr == nil {
		if err := backenddb.RebindDurableRootSnapshotV1(crashTreeDBDir); err != nil {
			_ = st.Close()
			t.Fatalf("RebindDurableRootSnapshotV1(crash snapshot): %v", err)
		}
	}

	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// Reopen crash snapshot and verify WAL-synced observation survived without FlushAll/Checkpoint.
	stCrash, err := store.OpenForMemory(config.Config{
		DataDir:       crashDir,
		DisableGitHub: true,
		DisableWatch:  true,
	}, false, true)
	if err != nil {
		t.Fatalf("OpenForMemory(crash snapshot): %v", err)
	}
	srvCrash := mcpserver.NewServerMemoryCompat(stCrash, memory.NewService(stCrash))
	txtCrash, isErr := callMCPTool(t, srvCrash, "search_nodes", map[string]any{"query": "crash-durable-token-99"})
	if isErr {
		_ = stCrash.Close()
		t.Fatalf("search_nodes on crash snapshot: %s", txtCrash)
	}
	var gCrash testSMGraph
	if err := json.Unmarshal([]byte(txtCrash), &gCrash); err != nil {
		_ = stCrash.Close()
		t.Fatalf("decode crash search_nodes: %v", err)
	}
	if len(gCrash.Entities) != 1 || gCrash.Entities[0].Name != "Alpha" || !slices.Contains(gCrash.Entities[0].Observations, "crash-durable-token-99") {
		_ = stCrash.Close()
		t.Fatalf("crash snapshot missing WAL-synced observation: %+v", gCrash.Entities)
	}
	if err := stCrash.Close(); err != nil {
		t.Fatalf("stCrash.Close: %v", err)
	}

	// Reopen original lean compat DB in full agentmemory mode and verify Recall works seamlessly.
	stFull, err := store.OpenForMemory(config.Config{
		DataDir:       dataDir,
		DisableGitHub: true,
		DisableWatch:  true,
	}, false, false)
	if err != nil {
		t.Fatalf("OpenForMemory(full mode reopen): %v", err)
	}
	defer stFull.Close()
	memSvc := memory.NewService(stFull)
	recall, err := memSvc.Recall(context.Background(), memory.RecallOptions{
		Query: "crash-durable-token-99",
	})
	if err != nil || len(recall.Memories) == 0 {
		t.Fatalf("full-mode Recall on lean compat DB failed: resp=%+v err=%v", recall, err)
	}

	// Also verify no_wal_fast lean compat DB auto-backfills full indexes + lexical on full-mode reopen.
	noWALDir := filepath.Join(t.TempDir(), "sm-lean-nowal")
	stNoWAL, err := store.OpenForMemory(config.Config{
		DataDir:           noWALDir,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileNoWALFast,
	}, false, true)
	if err != nil {
		t.Fatalf("OpenForMemory(no_wal_fast compat): %v", err)
	}
	if err := stNoWAL.Close(); err != nil {
		t.Fatalf("stNoWAL.Close: %v", err)
	}
	stNoWALFull, err := store.OpenForMemory(config.Config{
		DataDir:           noWALDir,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileNoWALFast,
	}, false, false)
	if err != nil {
		t.Fatalf("OpenForMemory(no_wal_fast full reopen): %v", err)
	}
	defer stNoWALFull.Close()
	fullMeta := stNoWALFull.AgentMemories.Meta()
	if len(fullMeta.Indexes) < 10 {
		t.Fatalf("expected full secondary indexes backfilled on no_wal_fast reopen, got %d", len(fullMeta.Indexes))
	}
	hasLex := false
	for _, ti := range fullMeta.TextIndexes {
		if ti.Name == store.TextIndexName {
			hasLex = true
		}
	}
	if !hasLex {
		t.Fatalf("expected %q text index backfilled on no_wal_fast reopen, got %+v", store.TextIndexName, fullMeta.TextIndexes)
	}
}

func TestServerMemoryCompat_TrigramSchemaNoBoilerplateAndLegacyCompat(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "sm-trigram-schema")
	cfg := config.Config{
		DataDir:           dataDir,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}
	st, err := store.OpenForMemory(cfg, false, true)
	if err != nil {
		t.Fatalf("OpenForMemory: %v", err)
	}
	defer st.Close()

	// Verify sm_trigrams indexes ["title", "tags_text", "observations"].
	meta := st.AgentMemories.Meta()
	var trigramFields []string
	for _, ti := range meta.TextIndexes {
		if ti.Name == store.SMTrigramTextIndexName {
			for _, f := range ti.Fields {
				trigramFields = append(trigramFields, f.Field)
			}
		}
	}
	wantFields := []string{"title", "tags_text", "observations"}
	if !slices.Equal(trigramFields, wantFields) {
		t.Fatalf("sm_trigrams fields = %v, want %v", trigramFields, wantFields)
	}

	srv := mcpserver.NewServerMemoryCompat(st, memory.NewService(st))
	if txt, isErr := callMCPTool(t, srv, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": "Alpha", "entityType": "Service", "observations": []string{"handles grpc traffic", "low latency"}},
			{"name": "EmptyObs", "entityType": "Marker", "observations": []string{}},
			{"name": "JSONObs", "entityType": "Config", "observations": []string{`{"mode":"strict"}`}},
		},
	}); isErr {
		t.Fatalf("create_entities: %s", txt)
	}

	// Verify sm_trigrams contains ZERO JSON-syntax boilerplate trigrams (e.g. "entityType").
	res, err := st.AgentMemories.SearchText(collections.TextSearchOptions{
		IndexName:      store.SMTrigramTextIndexName,
		Query:          "entityType",
		QueryMode:      collections.TextSearchQueryModeLiteral,
		Operator:       collections.TextSearchOperatorAND,
		TopK:           100,
		CandidateLimit: 100,
		ResultMode:     collections.TextSearchResultModeScoreOnly,
	})
	if err != nil {
		t.Fatalf("SearchText(entityType): %v", err)
	}
	if len(res.Results) != 0 {
		t.Fatalf("expected 0 sm_trigrams hits for JSON boilerplate 'entityType', got %d", len(res.Results))
	}

	// Verify search_nodes("entityType") returns 0 entities and search_nodes("grpc") finds Alpha.
	if txt, isErr := callMCPTool(t, srv, "search_nodes", map[string]any{"query": "entityType"}); isErr {
		t.Fatalf("search_nodes(entityType): %s", txt)
	} else {
		var g testSMGraph
		if err := json.Unmarshal([]byte(txt), &g); err != nil {
			t.Fatalf("decode search_nodes(entityType): %v", err)
		}
		if len(g.Entities) != 0 {
			t.Fatalf("search_nodes(entityType) = %+v, want 0 entities", g.Entities)
		}
	}

	// Verify EmptyObs and JSONObs round-trip via open_nodes.
	if txt, isErr := callMCPTool(t, srv, "open_nodes", map[string]any{"names": []string{"EmptyObs", "JSONObs"}}); isErr {
		t.Fatalf("open_nodes: %s", txt)
	} else {
		var g testSMGraph
		if err := json.Unmarshal([]byte(txt), &g); err != nil {
			t.Fatalf("decode open_nodes: %v", err)
		}
		if len(g.Entities) != 2 {
			t.Fatalf("open_nodes len = %d, want 2: %+v", len(g.Entities), g.Entities)
		}
		if g.Entities[0].Name != "EmptyObs" || len(g.Entities[0].Observations) != 0 {
			t.Fatalf("unexpected EmptyObs: %+v", g.Entities[0])
		}
		if g.Entities[1].Name != "JSONObs" || !slices.Equal(g.Entities[1].Observations, []string{`{"mode":"strict"}`}) {
			t.Fatalf("unexpected JSONObs: %+v", g.Entities[1])
		}
	}

	// Verify backward-compatible decoding of a legacy pre-Wave-9 MemoryRecord whose
	// Body holds JSON-encoded serverMemoryEntity and Observations is absent.
	legacySum := sha256.Sum256([]byte("ent\x00LegacyNode"))
	legacyID := "sm_ent_" + hex.EncodeToString(legacySum[:12])
	legacyRec := memory.MemoryRecord{
		ID:        legacyID,
		Namespace: "server_memory",
		Kind:      "fact",
		Tier:      "semantic",
		Title:     "LegacyNode",
		Body:      `{"name":"LegacyNode","entityType":"LegacyType","observations":["legacy-obs-1","legacy-obs-2"]}`,
		TagsText:  "LegacyType",
		Version:   1,
		Active:    true,
	}
	legacyRaw, err := json.Marshal(&legacyRec)
	if err != nil {
		t.Fatalf("marshal legacy record: %v", err)
	}
	if _, err := doccodec.InsertJSON(st.AgentMemories, []byte(legacyID), legacyRaw); err != nil {
		t.Fatalf("InsertJSON legacy record: %v", err)
	}
	if txt, isErr := callMCPTool(t, srv, "open_nodes", map[string]any{"names": []string{"LegacyNode"}}); isErr {
		t.Fatalf("open_nodes(LegacyNode): %s", txt)
	} else {
		var g testSMGraph
		if err := json.Unmarshal([]byte(txt), &g); err != nil {
			t.Fatalf("decode open_nodes(LegacyNode): %v", err)
		}
		if len(g.Entities) != 1 || g.Entities[0].Name != "LegacyNode" || g.Entities[0].EntityType != "LegacyType" ||
			!slices.Equal(g.Entities[0].Observations, []string{"legacy-obs-1", "legacy-obs-2"}) {
			t.Fatalf("unexpected legacy entity decode: %+v", g.Entities)
		}
	}

	// Verify reopening a pre-trigram store with legacy JSON-Body records backfills
	// sm_trigrams over body so search_nodes finds observation-only queries on both
	// legacy and newly created Wave-9 records.
	legacyDir := filepath.Join(t.TempDir(), "sm-legacy-backfill")
	legacyCfg := config.Config{
		DataDir:           legacyDir,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileNoWALFast,
	}
	stPre, err := store.OpenForMemory(legacyCfg, false, true)
	if err != nil {
		t.Fatalf("OpenForMemory(pre-trigram): %v", err)
	}
	if _, err := stPre.AgentMemories.DropTextIndex(store.SMTrigramTextIndexName); err != nil {
		_ = stPre.Close()
		t.Fatalf("DropTextIndex(%s): %v", store.SMTrigramTextIndexName, err)
	}
	if _, err := doccodec.InsertJSON(stPre.AgentMemories, []byte(legacyID), legacyRaw); err != nil {
		_ = stPre.Close()
		t.Fatalf("InsertJSON(pre-trigram legacy): %v", err)
	}
	if err := stPre.Close(); err != nil {
		t.Fatalf("stPre.Close: %v", err)
	}

	stReopen, err := store.OpenForMemory(legacyCfg, false, true)
	if err != nil {
		t.Fatalf("OpenForMemory(reopen backfill): %v", err)
	}
	defer stReopen.Close()
	if !stReopen.HasSMTrigramIndex() {
		t.Fatalf("expected sm_trigrams to be backfilled on reopen")
	}
	srvReopen := mcpserver.NewServerMemoryCompat(stReopen, memory.NewService(stReopen))
	if txt, isErr := callMCPTool(t, srvReopen, "search_nodes", map[string]any{"query": "legacy-obs-2"}); isErr {
		t.Fatalf("search_nodes(legacy-obs-2): %s", txt)
	} else {
		var g testSMGraph
		if err := json.Unmarshal([]byte(txt), &g); err != nil {
			t.Fatalf("decode search_nodes(legacy-obs-2): %v", err)
		}
		if len(g.Entities) != 1 || g.Entities[0].Name != "LegacyNode" {
			t.Fatalf("search_nodes(legacy-obs-2) = %+v, want [LegacyNode]", g.Entities)
		}
	}
	if txt, isErr := callMCPTool(t, srvReopen, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": "Wave9Node", "entityType": "Service", "observations": []string{"wave9-post-backfill-obs"}},
		},
	}); isErr {
		t.Fatalf("create_entities(Wave9Node): %s", txt)
	}
	if txt, isErr := callMCPTool(t, srvReopen, "search_nodes", map[string]any{"query": "wave9-post-backfill-obs"}); isErr {
		t.Fatalf("search_nodes(wave9-post-backfill-obs): %s", txt)
	} else {
		var g testSMGraph
		if err := json.Unmarshal([]byte(txt), &g); err != nil {
			t.Fatalf("decode search_nodes(wave9-post-backfill-obs): %v", err)
		}
		if len(g.Entities) != 1 || g.Entities[0].Name != "Wave9Node" {
			t.Fatalf("search_nodes(wave9-post-backfill-obs) = %+v, want [Wave9Node]", g.Entities)
		}
	}
}

func TestServerMemoryCompatNaturalKeysAndLegacyFallback(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sm-natural-keys")
	cfg := config.Config{
		DataDir:           dir,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileNoWALFast,
	}
	st, err := store.OpenForMemory(cfg, false, true)
	if err != nil {
		t.Fatalf("OpenForMemory: %v", err)
	}
	defer st.Close()
	srv := mcpserver.NewServerMemoryCompat(st, memory.NewService(st))

	longName := strings.Repeat("a", 181)
	hPrefixedName := "h_prefixed_entity"

	// 1. Create normal (unsorted), >180-byte, and h_-prefixed entities.
	txt, isErr := callMCPTool(t, srv, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": "service-000002", "entityType": "Service", "observations": []string{"obs-2"}},
			{"name": "service-000001", "entityType": "Service", "observations": []string{"obs-1"}},
			{"name": longName, "entityType": "LongType", "observations": []string{"obs-long"}},
			{"name": hPrefixedName, "entityType": "PrefixedType", "observations": []string{"obs-h"}},
		},
	})
	if isErr {
		t.Fatalf("create_entities: %s", txt)
	}
	var createdEnts []testSMEntity
	if err := json.Unmarshal([]byte(txt), &createdEnts); err != nil {
		t.Fatalf("decode create_entities: %v", err)
	}
	if len(createdEnts) != 4 || createdEnts[0].Name != "service-000002" || createdEnts[1].Name != "service-000001" {
		t.Fatalf("unexpected create_entities response order: %+v", createdEnts)
	}

	// Verify exact stored document IDs: natural for normal names, hashed for >180B and h_-prefixed.
	for _, wantID := range []string{"sm_ent_service-000001", "sm_ent_service-000002"} {
		if raw, err := doccodec.GetJSON(st.AgentMemories, []byte(wantID)); err != nil || len(raw) == 0 {
			t.Fatalf("expected natural entity doc %q to exist (err=%v len=%d)", wantID, err, len(raw))
		}
	}
	longSum := sha256.Sum256([]byte("ent\x00" + longName))
	longID := "sm_ent_h_" + hex.EncodeToString(longSum[:12])
	if raw, err := doccodec.GetJSON(st.AgentMemories, []byte(longID)); err != nil || len(raw) == 0 {
		t.Fatalf("expected hashed entity doc %q for >180-byte name (err=%v len=%d)", longID, err, len(raw))
	}
	hSum := sha256.Sum256([]byte("ent\x00" + hPrefixedName))
	hID := "sm_ent_h_" + hex.EncodeToString(hSum[:12])
	if raw, err := doccodec.GetJSON(st.AgentMemories, []byte(hID)); err != nil || len(raw) == 0 {
		t.Fatalf("expected hashed entity doc %q for h_-prefixed name (err=%v len=%d)", hID, err, len(raw))
	}

	// Names with trailing/leading whitespace route to the hashed branch so ID
	// consumers that trim whitespace cannot confuse "Alpha" and "Alpha ".
	wsName := "service-000001 "
	if txt, isErr := callMCPTool(t, srv, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": wsName, "entityType": "Service", "observations": []string{"obs-ws"}},
		},
	}); isErr {
		t.Fatalf("create_entities(wsName): %s", txt)
	}
	wsSum := sha256.Sum256([]byte("ent\x00" + wsName))
	wsID := "sm_ent_h_" + hex.EncodeToString(wsSum[:12])
	if raw, err := doccodec.GetJSON(st.AgentMemories, []byte(wsID)); err != nil || len(raw) == 0 {
		t.Fatalf("expected hashed entity doc %q for trailing-whitespace name (err=%v len=%d)", wsID, err, len(raw))
	}

	// 2. Create normal and hashed relations.
	txt, isErr = callMCPTool(t, srv, "create_relations", map[string]any{
		"relations": []map[string]any{
			{"from": "service-000001", "relationType": "calls", "to": "service-000002"},
			{"from": hPrefixedName, "relationType": "owns", "to": "service-000001"},
		},
	})
	if isErr {
		t.Fatalf("create_relations: %s", txt)
	}
	wantNaturalRelID := "sm_rel_service-000001\x1fcalls\x1fservice-000002"
	if raw, err := doccodec.GetJSON(st.MemoryEdges, []byte(wantNaturalRelID)); err != nil || len(raw) == 0 {
		t.Fatalf("expected natural relation doc %q to exist (err=%v len=%d)", wantNaturalRelID, err, len(raw))
	}
	hRelSum := sha256.Sum256([]byte("rel\x00" + hPrefixedName + "\x00owns\x00service-000001"))
	wantHashedRelID := "sm_rel_h_" + hex.EncodeToString(hRelSum[:12])
	if raw, err := doccodec.GetJSON(st.MemoryEdges, []byte(wantHashedRelID)); err != nil || len(raw) == 0 {
		t.Fatalf("expected hashed relation doc %q to exist (err=%v len=%d)", wantHashedRelID, err, len(raw))
	}

	// 3. Insert legacy pre-Wave-9.2 SHA-256 entity & relation records directly.
	legAName := "LegacyAlpha"
	legBName := "LegacyBeta"
	legASum := sha256.Sum256([]byte("ent\x00" + legAName))
	legAID := "sm_ent_" + hex.EncodeToString(legASum[:12])
	legBSum := sha256.Sum256([]byte("ent\x00" + legBName))
	legBID := "sm_ent_" + hex.EncodeToString(legBSum[:12])

	for _, item := range []struct {
		id   string
		name string
		obs  []string
	}{
		{legAID, legAName, []string{"alpha-init"}},
		{legBID, legBName, []string{"beta-init"}},
	} {
		rec := memory.MemoryRecord{
			ID:           item.id,
			Namespace:    "server_memory",
			Kind:         "fact",
			Tier:         "semantic",
			Title:        item.name,
			Body:         strings.Join(item.obs, "\n"),
			Observations: item.obs,
			Tags:         []string{"LegacySvc"},
			TagsText:     "LegacySvc",
			Entities:     []string{item.name},
			LinkedText:   item.name + " LegacySvc",
			Version:      1,
			Active:       true,
		}
		raw, err := json.Marshal(&rec)
		if err != nil {
			t.Fatalf("marshal legacy entity %s: %v", item.name, err)
		}
		if _, err := doccodec.InsertJSON(st.AgentMemories, []byte(item.id), raw); err != nil {
			t.Fatalf("InsertJSON legacy entity %s: %v", item.name, err)
		}
	}

	legRelSum := sha256.Sum256([]byte("rel\x00" + legAName + "\x00depends_on\x00" + legBName))
	legRelID := "sm_rel_" + hex.EncodeToString(legRelSum[:12])
	legEdge := memory.EdgeRecord{
		ID:         legRelID,
		SrcEntity:  strings.ToLower(legAName),
		SrcLabel:   legAName,
		Relation:   "depends_on",
		DstEntity:  strings.ToLower(legBName),
		DstLabel:   legBName,
		Namespace:  "server_memory",
		Confidence: 1.0,
		Active:     true,
	}
	legEdgeRaw, err := json.Marshal(&legEdge)
	if err != nil {
		t.Fatalf("marshal legacy edge: %v", err)
	}
	if _, err := doccodec.InsertJSON(st.MemoryEdges, []byte(legRelID), legEdgeRaw); err != nil {
		t.Fatalf("InsertJSON legacy edge: %v", err)
	}

	// open_nodes finds legacy entities and their legacy relation.
	txt, isErr = callMCPTool(t, srv, "open_nodes", map[string]any{"names": []string{legAName, legBName}})
	if isErr {
		t.Fatalf("open_nodes(legacy): %s", txt)
	}
	var legGraph testSMGraph
	if err := json.Unmarshal([]byte(txt), &legGraph); err != nil {
		t.Fatalf("decode open_nodes(legacy): %v", err)
	}
	if len(legGraph.Entities) != 2 || len(legGraph.Relations) != 1 ||
		legGraph.Relations[0].From != legAName || legGraph.Relations[0].To != legBName || legGraph.Relations[0].RelationType != "depends_on" {
		t.Fatalf("unexpected open_nodes(legacy) graph: %+v", legGraph)
	}

	// An entity whose literal name matches a legacy 24-hex hash suffix must use the
	// hashed sm_ent_h_ namespace so it coexists cleanly with the legacy record.
	collidingHexName := hex.EncodeToString(legASum[:12])
	txt, isErr = callMCPTool(t, srv, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": collidingHexName, "entityType": "HexName", "observations": []string{"hex-obs"}},
		},
	})
	if isErr {
		t.Fatalf("create_entities(collidingHexName): %s", txt)
	}
	hexNameSum := sha256.Sum256([]byte("ent\x00" + collidingHexName))
	hexNameID := "sm_ent_h_" + hex.EncodeToString(hexNameSum[:12])
	if raw, err := doccodec.GetJSON(st.AgentMemories, []byte(hexNameID)); err != nil || len(raw) == 0 {
		t.Fatalf("expected hashed entity doc %q for 24-hex name (err=%v len=%d)", hexNameID, err, len(raw))
	}
	txt, isErr = callMCPTool(t, srv, "open_nodes", map[string]any{"names": []string{legAName, collidingHexName}})
	if isErr {
		t.Fatalf("open_nodes(legacy + collidingHexName): %s", txt)
	}
	var coexistGraph testSMGraph
	if err := json.Unmarshal([]byte(txt), &coexistGraph); err != nil {
		t.Fatalf("decode open_nodes(coexist): %v", err)
	}
	if len(coexistGraph.Entities) != 2 {
		t.Fatalf("expected both LegacyAlpha and %s to coexist, got %+v", collidingHexName, coexistGraph.Entities)
	}

	// Duplicate create_entities ignores legacy entity without creating a natural-key duplicate.
	txt, isErr = callMCPTool(t, srv, "create_entities", map[string]any{
		"entities": []map[string]any{
			{"name": legAName, "entityType": "LegacySvc", "observations": []string{"dup-ignored"}},
		},
	})
	if isErr {
		t.Fatalf("create_entities(legacy dup): %s", txt)
	}
	var dupEnts []testSMEntity
	if err := json.Unmarshal([]byte(txt), &dupEnts); err != nil {
		t.Fatalf("decode create_entities(legacy dup): %v", err)
	}
	if len(dupEnts) != 0 {
		t.Fatalf("expected 0 created entities for legacy duplicate, got %+v", dupEnts)
	}
	if raw, err := doccodec.GetJSON(st.AgentMemories, []byte("sm_ent_"+legAName)); err == nil && len(raw) > 0 {
		t.Fatalf("unexpected natural-key duplicate created for legacy entity %s", legAName)
	}

	// Duplicate create_relations ignores legacy relation without creating a natural-key duplicate.
	txt, isErr = callMCPTool(t, srv, "create_relations", map[string]any{
		"relations": []map[string]any{
			{"from": legAName, "relationType": "depends_on", "to": legBName},
		},
	})
	if isErr {
		t.Fatalf("create_relations(legacy dup): %s", txt)
	}
	var dupRels []testSMRelation
	if err := json.Unmarshal([]byte(txt), &dupRels); err != nil {
		t.Fatalf("decode create_relations(legacy dup): %v", err)
	}
	if len(dupRels) != 0 {
		t.Fatalf("expected 0 created relations for legacy duplicate, got %+v", dupRels)
	}

	// add_observations updates the legacy entity in-place.
	txt, isErr = callMCPTool(t, srv, "add_observations", map[string]any{
		"observations": []map[string]any{
			{"entityName": legAName, "contents": []string{"alpha-added"}},
		},
	})
	if isErr {
		t.Fatalf("add_observations(legacy): %s", txt)
	}
	txt, isErr = callMCPTool(t, srv, "open_nodes", map[string]any{"names": []string{legAName}})
	if isErr {
		t.Fatalf("open_nodes(legacy after add): %s", txt)
	}
	legGraph = testSMGraph{}
	if err := json.Unmarshal([]byte(txt), &legGraph); err != nil {
		t.Fatalf("decode open_nodes(legacy after add): %v", err)
	}
	if len(legGraph.Entities) != 1 || !slices.Equal(legGraph.Entities[0].Observations, []string{"alpha-init", "alpha-added"}) {
		t.Fatalf("unexpected legacy observations after add: %+v", legGraph.Entities)
	}

	// delete_observations updates the legacy entity in-place.
	if txt, isErr := callMCPTool(t, srv, "delete_observations", map[string]any{
		"deletions": []map[string]any{
			{"entityName": legAName, "observations": []string{"alpha-init"}},
		},
	}); isErr {
		t.Fatalf("delete_observations(legacy): %s", txt)
	}
	txt, isErr = callMCPTool(t, srv, "open_nodes", map[string]any{"names": []string{legAName}})
	if isErr {
		t.Fatalf("open_nodes(legacy after delete_observations): %s", txt)
	}
	legGraph = testSMGraph{}
	if err := json.Unmarshal([]byte(txt), &legGraph); err != nil {
		t.Fatalf("decode open_nodes(legacy after delete_observations): %v", err)
	}
	if len(legGraph.Entities) != 1 || !slices.Equal(legGraph.Entities[0].Observations, []string{"alpha-added"}) {
		t.Fatalf("unexpected legacy observations after delete: %+v", legGraph.Entities)
	}

	// delete_relations removes the legacy relation.
	if txt, isErr := callMCPTool(t, srv, "delete_relations", map[string]any{
		"relations": []map[string]any{
			{"from": legAName, "relationType": "depends_on", "to": legBName},
		},
	}); isErr {
		t.Fatalf("delete_relations(legacy): %s", txt)
	}
	if raw, err := doccodec.GetJSON(st.MemoryEdges, []byte(legRelID)); err == nil && len(raw) > 0 {
		t.Fatalf("expected legacy relation %q to be deleted", legRelID)
	}

	// delete_entities removes both legacy entities.
	if txt, isErr := callMCPTool(t, srv, "delete_entities", map[string]any{
		"entityNames": []string{legAName, legBName},
	}); isErr {
		t.Fatalf("delete_entities(legacy): %s", txt)
	}
	for _, id := range []string{legAID, legBID} {
		if raw, err := doccodec.GetJSON(st.AgentMemories, []byte(id)); err == nil && len(raw) > 0 {
			t.Fatalf("expected legacy entity %q to be deleted", id)
		}
	}
}
