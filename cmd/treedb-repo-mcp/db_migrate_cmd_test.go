package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/dashboard"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func seedMigrationRepoFixture(t *testing.T, withVectors bool) (config.Config, string) {
	t.Helper()
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "repo-data")

	files := map[string]string{
		"pkg/engine.go": `package pkg

// WaveguideSolver computes photonic dispersion.
func WaveguideSolver(x int) int {
	return HelperScale(x) + 1
}

func HelperScale(v int) int {
	return v * 2
}
`,
		"docs/design.md": "# Architecture\n\nTreeDB uses TemplateV1 slotted binary storage for compact collections.\n",
	}
	for rel, body := range files {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.GitHubRepo = "acme/migrate-demo"
	cfg.DisableGitHub = true
	if withVectors {
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 32,
		}
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("SyncRepo: %v", err)
	}

	// Seed agent_memories + memory_edges via memory.Service.
	memSvc := memory.NewService(st)
	if _, err := memSvc.Retain(ctx, memory.RetainInput{
		Namespace:     "repo:acme/migrate-demo",
		Kind:          "decision",
		Title:         "TemplateV1 migration invariant",
		Body:          "WaveguideSolver relies on HelperScale for dispersion normalization.",
		LinkedPaths:   []string{"pkg/engine.go"},
		LinkedSymbols: []string{"WaveguideSolver"},
		Entities:      []string{"WaveguideSolver", "HelperScale"},
		Relations: []memory.RelationInput{
			{Src: "WaveguideSolver", Relation: "calls", Dst: "HelperScale"},
		},
	}); err != nil {
		_ = st.Close()
		t.Fatalf("memory Retain: %v", err)
	}

	if _, err := st.Maintain(ctx, true, false); err != nil {
		_ = st.Close()
		t.Fatalf("Maintain: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return cfg, cfg.DBDir()
}

func TestDBMigrateFormat_RepoStoreWithVectorsAndBSON(t *testing.T) {
	ctx := context.Background()
	cfg, dbDir := seedMigrationRepoFixture(t, true)

	// Step 1: Convert eligible collections to legacy DocumentFormatJSON so we
	// test migrating a real legacy JSON + BSON + ColumnStore vector DB.
	var downOut, downErr bytes.Buffer
	if err := execDBMigrateFormat([]string{
		"--db", dbDir,
		"--target-format", "json",
		"--preserve-bson=true",
	}, &downOut, &downErr); err != nil {
		t.Fatalf("downgrade to legacy json: %v (stderr=%s)", err, downErr.String())
	}

	// Verify legacy JSON backward compatibility: open, read, search, vector search, write.
	stLegacy, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open legacy json vector store: %v", err)
	}
	if got := stLegacy.RepoSymbols.Meta().Options.DocumentFormat; got != "" && got != collections.DocumentFormatJSON {
		t.Fatalf("expected legacy repo_symbols=json (or default empty), got %q", got)
	}
	if got := stLegacy.CodeGraphAdj.Meta().Options.DocumentFormat; got != collections.DocumentFormatBSON {
		t.Fatalf("expected code_graph_adj=bson, got %q", got)
	}
	engLegacy := search.NewEngine(stLegacy)
	if res, err := engLegacy.SearchCode(ctx, search.CodeOptions{Query: "WaveguideSolver", Mode: "hybrid", TopK: 5}); err != nil || len(res.Hits) == 0 {
		t.Fatalf("legacy hybrid SearchCode failed: hits=%d err=%v", len(res.Hits), err)
	}
	if res, err := engLegacy.SearchSymbols(ctx, search.SymbolOptions{Name: "WaveguideSolver", DefsOnly: true, TopK: 5}); err != nil || len(res.Hits) == 0 {
		t.Fatalf("legacy SearchSymbols failed: hits=%d err=%v", len(res.Hits), err)
	}
	if res, err := engLegacy.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "HelperScale", Mode: "callers", TopK: 5}); err != nil || len(res.Callers) == 0 {
		t.Fatalf("legacy CodeGraph failed: callers=%d err=%v", len(res.Callers), err)
	}
	if err := stLegacy.Close(); err != nil {
		t.Fatalf("close legacy store: %v", err)
	}

	// Step 2: Run `db migrate-format --target-format template-v1` (via parent DataDir resolution too).
	backupRoot := filepath.Join(t.TempDir(), "backups")
	// Note: backupRoot may be on same /tmp fs; test default sibling backup path on srcDir's fs.
	_ = backupRoot
	var migOut, migErr bytes.Buffer
	if err := execDBMigrateFormat([]string{
		"--db", cfg.DataDir,
		"--target-format", "template-v1",
		"--compression", "zstd",
	}, &migOut, &migErr); err != nil {
		t.Fatalf("migrate-format to template-v1: %v (stderr=%s)", err, migErr.String())
	}

	var summary dbMigrateSummary
	if err := json.Unmarshal(migOut.Bytes(), &summary); err != nil {
		t.Fatalf("parse migrate summary: %v (raw=%s)", err, migOut.String())
	}
	if summary.BackupDir == "" {
		t.Fatalf("expected backup_dir in summary")
	}
	if _, err := os.Stat(summary.BackupDir); err != nil {
		t.Fatalf("expected backup dir %q to exist: %v", summary.BackupDir, err)
	}
	if summary.Documents == 0 || summary.SHA256 == "" {
		t.Fatalf("unexpected empty summary: %+v", summary)
	}

	// Verify exact 12-collection format policy for vector-enabled repo store:
	// all 11 non-BSON collections migrate to template-v1, only code_graph_adj stays bson.
	wantFormats := map[string]string{
		store.ColRepoChunks:    "template-v1",
		store.ColGHItems:       "template-v1",
		store.ColGHComments:    "template-v1",
		store.ColAgentMemories: "template-v1",
		store.ColCodeGraphAdj:  "bson", // BSON preserved!
		store.ColRepoSymbols:   "template-v1",
		store.ColRepoEdges:     "template-v1",
		store.ColRepoFilesMeta: "template-v1",
		store.ColDocOutlines:   "template-v1",
		store.ColDocEdges:      "template-v1",
		store.ColMemoryEdges:   "template-v1",
		store.ColFacts:         "template-v1",
		store.ColFactsMeta:     "template-v1",
		store.ColSyncState:     "template-v1",
	}
	if len(summary.CollectionFormatsAfter) != len(wantFormats) {
		t.Fatalf("migrated collection count=%d, want %d (all=%+v)", len(summary.CollectionFormatsAfter), len(wantFormats), summary.CollectionFormatsAfter)
	}
	for colName, wantFmt := range wantFormats {
		if got := summary.CollectionFormatsAfter[colName]; got != wantFmt {
			t.Fatalf("migrated %s format=%q, want %q (all=%+v)", colName, got, wantFmt, summary.CollectionFormatsAfter)
		}
	}

	// Step 3: Reopen migrated store and verify ColumnStore encoding, search, vectors, symbols, code graph, memory, and new writes!
	stAfter, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen migrated vector store: %v", err)
	}
	defer stAfter.Close()

	for _, col := range []*collections.Collection{stAfter.RepoChunks, stAfter.GHItems, stAfter.GHComments, stAfter.AgentMemories} {
		meta := col.Meta()
		if meta.Options.DocumentFormat != collections.DocumentFormatTemplateV1 {
			t.Fatalf("post-migration %s DocumentFormat=%q, want template-v1", meta.Name, meta.Options.DocumentFormat)
		}
		if cs := meta.Options.ColumnStore; cs == nil || !cs.Enabled || cs.RetainedPayloadEncoding != collections.ColumnRetainedPayloadEncodingTemplateV1 {
			t.Fatalf("post-migration %s ColumnStore=%+v, want RetainedPayloadEncoding=template-v1", meta.Name, cs)
		}
		if len(meta.VectorIndexes) == 0 || meta.VectorIndexes[0].OnlineDeltaMaxVectors != store.DefaultOnlineDeltaMaxVectors {
			t.Fatalf("post-migration %s VectorIndexes=%+v, want OnlineDeltaMaxVectors=%d", meta.Name, meta.VectorIndexes, store.DefaultOnlineDeltaMaxVectors)
		}
	}

	engAfter := search.NewEngine(stAfter)
	if res, err := engAfter.SearchCode(ctx, search.CodeOptions{Query: "WaveguideSolver", Mode: "vector", TopK: 5}); err != nil || len(res.Hits) == 0 {
		t.Fatalf("post-migration vector SearchCode failed: hits=%d err=%v", len(res.Hits), err)
	}
	if res, err := engAfter.SearchCode(ctx, search.CodeOptions{Query: "photonic dispersion", Mode: "hybrid", TopK: 5}); err != nil || len(res.Hits) == 0 {
		t.Fatalf("post-migration hybrid SearchCode failed: hits=%d err=%v", len(res.Hits), err)
	}
	if res, err := engAfter.SearchSymbols(ctx, search.SymbolOptions{Name: "WaveguideSolver", DefsOnly: true, TopK: 5}); err != nil || len(res.Hits) == 0 {
		t.Fatalf("post-migration SearchSymbols failed: hits=%d err=%v", len(res.Hits), err)
	}
	if res, err := engAfter.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "HelperScale", Mode: "callers", TopK: 5}); err != nil || len(res.Callers) == 0 {
		t.Fatalf("post-migration CodeGraph failed: callers=%d err=%v", len(res.Callers), err)
	}
	memAfter := memory.NewService(stAfter)
	if rec, err := memAfter.Recall(ctx, memory.RecallOptions{Query: "dispersion normalization", TopK: 5, GraphHops: 1}); err != nil || len(rec.Memories) == 0 {
		t.Fatalf("post-migration memory Recall failed: len=%d err=%v", len(rec.Memories), err)
	}
	if gr, err := memAfter.QueryGraph(ctx, memory.GraphQueryOptions{Entity: "WaveguideSolver", Hops: 1, IncludeMemories: true}); err != nil || len(gr.Edges) == 0 {
		t.Fatalf("post-migration memory QueryGraph failed: edges=%d err=%v", len(gr.Edges), err)
	}
}

func TestDBMigrateFormat_LexicalRepoStoreAllEligibleUpgraded(t *testing.T) {
	ctx := context.Background()
	cfg, dbDir := seedMigrationRepoFixture(t, false)

	// Downgrade to legacy JSON first, then migrate to TemplateV1.
	var downOut, downErr bytes.Buffer
	if err := execDBMigrateFormat([]string{
		"--db", dbDir,
		"--target-format", "json",
	}, &downOut, &downErr); err != nil {
		t.Fatalf("downgrade lexical store to json: %v (stderr=%s)", err, downErr.String())
	}

	var migOut, migErr bytes.Buffer
	if err := execDBMigrateFormat([]string{
		"--db", dbDir,
		"--target-format", "template-v1",
	}, &migOut, &migErr); err != nil {
		t.Fatalf("migrate lexical store to template-v1: %v (stderr=%s)", err, migErr.String())
	}
	var summary dbMigrateSummary
	if err := json.Unmarshal(migOut.Bytes(), &summary); err != nil {
		t.Fatalf("parse summary: %v", err)
	}

	// Verify exact 12-collection format policy for lexical repo store:
	// all 11 non-BSON collections -> template-v1, code_graph_adj -> bson.
	wantFormats := map[string]string{
		store.ColRepoChunks:    "template-v1",
		store.ColGHItems:       "template-v1",
		store.ColGHComments:    "template-v1",
		store.ColAgentMemories: "template-v1",
		store.ColCodeGraphAdj:  "bson",
		store.ColRepoSymbols:   "template-v1",
		store.ColRepoEdges:     "template-v1",
		store.ColRepoFilesMeta: "template-v1",
		store.ColDocOutlines:   "template-v1",
		store.ColDocEdges:      "template-v1",
		store.ColMemoryEdges:   "template-v1",
		store.ColFacts:         "template-v1",
		store.ColFactsMeta:     "template-v1",
		store.ColSyncState:     "template-v1",
	}
	if len(summary.CollectionFormatsAfter) != len(wantFormats) {
		t.Fatalf("lexical migrated collection count=%d, want %d (all=%+v)", len(summary.CollectionFormatsAfter), len(wantFormats), summary.CollectionFormatsAfter)
	}
	for colName, wantFmt := range wantFormats {
		if gotFmt := summary.CollectionFormatsAfter[colName]; gotFmt != wantFmt {
			t.Fatalf("lexical migrated %s format=%q, want %q (all=%+v)", colName, gotFmt, wantFmt, summary.CollectionFormatsAfter)
		}
	}

	stAfter, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen migrated lexical store: %v", err)
	}
	defer stAfter.Close()

	eng := search.NewEngine(stAfter)
	if res, err := eng.SearchCode(ctx, search.CodeOptions{Query: "WaveguideSolver", Ext: "go", TopK: 5}); err != nil || len(res.Hits) == 0 {
		t.Fatalf("lexical post-migration filtered SearchCode failed: hits=%d err=%v", len(res.Hits), err)
	}
	if res, err := eng.PhraseSearch(ctx, search.PhraseOptions{Phrase: "slotted binary storage", TopK: 5}); err != nil || len(res.Hits) == 0 {
		t.Fatalf("lexical post-migration PhraseSearch failed: hits=%d err=%v", len(res.Hits), err)
	}
	if res, err := eng.SearchSymbols(ctx, search.SymbolOptions{Name: "HelperScale", DefsOnly: true, TopK: 5}); err != nil || len(res.Hits) == 0 {
		t.Fatalf("lexical post-migration SearchSymbols failed: hits=%d err=%v", len(res.Hits), err)
	}
	if res, err := eng.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "HelperScale", Mode: "callers", TopK: 5}); err != nil || len(res.Callers) == 0 {
		t.Fatalf("lexical post-migration CodeGraph failed: callers=%d err=%v", len(res.Callers), err)
	}
	memAfter := memory.NewService(stAfter)
	if rec, err := memAfter.Recall(ctx, memory.RecallOptions{Query: "WaveguideSolver", TopK: 5, GraphHops: 1}); err != nil || len(rec.Memories) == 0 {
		t.Fatalf("lexical post-migration memory Recall failed: len=%d err=%v", len(rec.Memories), err)
	}
}

func TestDBMigrateFormat_ControlDBWithDottedKeysAndDashboardParity(t *testing.T) {
	ctx := context.Background()
	ctrlDir := filepath.Join(t.TempDir(), "control")

	// Seed a rich control.db with all 7 collections, including dotted agent_id keys
	// in AckBy and DeliveredBy ("codex-5.4", "agent@host.local").
	cs, err := telemetry.OpenControlStore(ctrlDir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	for i := 0; i < 6; i++ {
		if _, err := cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID:   fmt.Sprintf("codex-5.%d", i%2),
			SessionID: fmt.Sprintf("sess-%d", i%3),
			Host:      "host.local",
			Repo:      "snissn/treedb-repo-mcp",
			TaskRef:   fmt.Sprintf("#15%d", i),
			Status:    "in_progress",
			Summary:   fmt.Sprintf("turn summary %d for migration verification", i),
		}); err != nil {
			t.Fatalf("RecordTurn %d: %v", i, err)
		}
	}
	for i := 0; i < 15; i++ {
		if err := cs.RecordEvent(telemetry.EventInput{
			Tool:          "search_code",
			Repo:          "snissn/treedb-repo-mcp",
			AgentID:       "codex-5.4",
			SessionID:     "sess-0",
			Host:          "host.local",
			ClientName:    "codex",
			Model:         "gpt-5.4",
			LatencyMs:     int64(4 + i%5),
			Hits:          3,
			RequestBytes:  128,
			ResponseBytes: 2048,
		}); err != nil {
			t.Fatalf("RecordEvent %d: %v", i, err)
		}
	}
	msg, err := cs.Coord().SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "coordinator-1.0",
		ToAgentID:   "*",
		Subject:     "template-v1 cutover",
		Body:        "Verify dotted AckBy and DeliveredBy map keys survive JSONL migration.",
		Repo:        "snissn/treedb-repo-mcp",
		Priority:    "high",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	// Trigger DeliveredBy + AckBy with dotted agent IDs!
	cs.Coord().MarkDelivered(ctx, "agent@host.local", []string{msg.ID}, "live_push")
	if _, err := cs.Coord().AckMessages(ctx, coord.AckInput{AgentID: "codex-5.4", MessageIDs: []string{msg.ID}}); err != nil {
		t.Fatalf("AckMessages dotted key: %v", err)
	}
	if _, err := cs.Coord().AcquireLease(ctx, coord.AcquireLeaseInput{
		Resource: "repo:snissn/treedb-repo-mcp#156",
		AgentID:  "codex-5.4",
		Repo:     "snissn/treedb-repo-mcp",
		TaskRef:  "#156",
		TTLSec:   300,
	}); err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	if _, err := cs.Coord().RecordTurn(ctx, coord.TurnInput{
		AgentID:   "codex-5.4",
		SessionID: "sess-0",
		Repo:      "snissn/treedb-repo-mcp",
		TaskRef:   "#156",
		Status:    "in_progress",
		Summary:   "coord turn verification",
	}); err != nil {
		t.Fatalf("Coord RecordTurn: %v", err)
	}
	if _, err := cs.Coord().TouchPresence(ctx, coord.TouchPresenceInput{
		AgentID: "codex-5.4",
		Host:    "host.local",
		Repo:    "snissn/treedb-repo-mcp",
		Status:  "active",
		Summary: "running migration test",
	}); err != nil {
		t.Fatalf("TouchPresence: %v", err)
	}
	if err := cs.Close(); err != nil {
		t.Fatalf("Close control store: %v", err)
	}

	// Downgrade control.db to legacy DocumentFormatJSON so we test legacy compat + upgrade.
	var downOut, downErr bytes.Buffer
	if err := execDBMigrateFormat([]string{
		"--db", ctrlDir,
		"--target-format", "json",
	}, &downOut, &downErr); err != nil {
		t.Fatalf("downgrade control.db to json: %v (stderr=%s)", err, downErr.String())
	}

	// Open legacy JSON control.db, verify backward compatibility (write/ack dotted key + /api/schema-health + /api/dashboard).
	csLegacy, err := telemetry.OpenControlStore(ctrlDir)
	if err != nil {
		t.Fatalf("reopen legacy json control.db: %v", err)
	}
	if _, err := csLegacy.Coord().AckMessages(ctx, coord.AckInput{AgentID: "agent@host.local", MessageIDs: []string{msg.ID}}); err != nil {
		t.Fatalf("legacy json AckMessages dotted key: %v", err)
	}
	beforeHealth := csLegacy.SchemaHealth()
	if len(beforeHealth.Collections) != 7 {
		t.Fatalf("expected 7 control collections, got %d", len(beforeHealth.Collections))
	}
	for _, col := range beforeHealth.Collections {
		if col.DocumentFormat != "json" {
			t.Fatalf("expected legacy %s format=json, got %q", col.Name, col.DocumentFormat)
		}
	}
	beforeOverview, _, _, _, _ := csLegacy.DashboardSnapshotFiltered(time.Now().UTC(), 24*time.Hour, "", 20, 20)
	if err := csLegacy.Close(); err != nil {
		t.Fatalf("close legacy control.db: %v", err)
	}

	// Migrate control.db -> template-v1!
	var migOut, migErr bytes.Buffer
	if err := execDBMigrateFormat([]string{
		"--db", ctrlDir,
		"--target-format", "template-v1",
		"--compression", "zstd",
	}, &migOut, &migErr); err != nil {
		t.Fatalf("migrate control.db to template-v1: %v (stderr=%s)", err, migErr.String())
	}

	// Mount MultiDaemon + dashboard HTTP handler over the migrated ControlStore!
	repoDir := t.TempDir()
	noGH := true
	noWatch := true
	regPath := filepath.Join(t.TempDir(), "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "snissn/treedb-repo-mcp",
		ControlDBDir: ctrlDir,
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "snissn/treedb-repo-mcp",
			Path:    repoDir,
			DataDir: filepath.Join(t.TempDir(), "repo-data"),
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry over migrated control.db: %v", err)
	}
	defer md.Close()
	csAfter := md.ControlStore()
	dashHandler := dashboard.New(md)

	reqHealth := httptest.NewRequest(http.MethodGet, "/api/schema-health", nil)
	recHealth := httptest.NewRecorder()
	dashHandler.ServeHTTP(recHealth, reqHealth)
	if recHealth.Code != http.StatusOK {
		t.Fatalf("/api/schema-health status=%d body=%s", recHealth.Code, recHealth.Body.String())
	}
	var afterHealth telemetry.SchemaHealthReport
	if err := json.Unmarshal(recHealth.Body.Bytes(), &afterHealth); err != nil {
		t.Fatalf("unmarshal /api/schema-health: %v", err)
	}
	if len(afterHealth.Collections) != 7 {
		t.Fatalf("expected 7 control collections after migration, got %d", len(afterHealth.Collections))
	}
	beforeCounts := make(map[string]int, len(beforeHealth.Collections))
	for _, c := range beforeHealth.Collections {
		beforeCounts[c.Name] = c.DocumentCount
	}
	for _, c := range afterHealth.Collections {
		if c.DocumentFormat != "template-v1" {
			t.Fatalf("/api/schema-health %s format=%q, want template-v1", c.Name, c.DocumentFormat)
		}
		if c.DocumentCount != beforeCounts[c.Name] {
			t.Fatalf("/api/schema-health %s count=%d, want %d", c.Name, c.DocumentCount, beforeCounts[c.Name])
		}
	}

	reqDash := httptest.NewRequest(http.MethodGet, "/api/dashboard?window=24h", nil)
	recDash := httptest.NewRecorder()
	dashHandler.ServeHTTP(recDash, reqDash)
	if recDash.Code != http.StatusOK {
		t.Fatalf("/api/dashboard status=%d body=%s", recDash.Code, recDash.Body.String())
	}
	var dashBody struct {
		Overview telemetry.DashboardOverview `json:"overview"`
	}
	if err := json.Unmarshal(recDash.Body.Bytes(), &dashBody); err != nil {
		t.Fatalf("unmarshal /api/dashboard: %v", err)
	}
	if dashBody.Overview.Turns24h != beforeOverview.Turns24h || dashBody.Overview.Queries24h != beforeOverview.Queries24h {
		t.Fatalf("/api/dashboard KPI mismatch: got turns=%d queries=%d, want turns=%d queries=%d",
			dashBody.Overview.Turns24h, dashBody.Overview.Queries24h, beforeOverview.Turns24h, beforeOverview.Queries24h)
	}

	// Verify dotted keys in AckBy & DeliveredBy survived migration cleanly AND new dotted acks work.
	msgs := csAfter.Coord().ListMessages(ctx, coord.MessageListOptions{Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message after migration, got %d", len(msgs))
	}
	if msgs[0].AckBy["codex-5.4"] == 0 || msgs[0].AckBy["agent@host.local"] == 0 {
		t.Fatalf("dotted AckBy keys lost across migration: %+v", msgs[0].AckBy)
	}
	if msgs[0].DeliveredBy["agent@host.local"] == 0 {
		t.Fatalf("dotted DeliveredBy key lost across migration: %+v", msgs[0].DeliveredBy)
	}
	if _, err := csAfter.Coord().AckMessages(ctx, coord.AckInput{AgentID: "gemini-3.1.pro", MessageIDs: []string{msg.ID}}); err != nil {
		t.Fatalf("post-migration AckMessages with dotted key failed: %v", err)
	}
}

func TestDBExportImportJSONL_RoundTripAndFormatOverride(t *testing.T) {
	_, dbDir := seedMigrationRepoFixture(t, false)
	tmpDir := t.TempDir()

	for _, tc := range []struct {
		name string
		ext  string
		comp string
	}{
		{name: "zstd", ext: ".jsonl.zst", comp: "zstd"},
		{name: "gzip", ext: ".jsonl.gz", comp: "gzip"},
		{name: "none", ext: ".jsonl", comp: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jsonlFile := filepath.Join(tmpDir, "dump-"+tc.name+tc.ext)
			var expOut, expErr bytes.Buffer
			if err := execDBExportJSONL([]string{
				"--db", dbDir,
				"--out", jsonlFile,
				"--compression", tc.comp,
			}, &expOut, &expErr); err != nil {
				t.Fatalf("export-jsonl (%s): %v (stderr=%s)", tc.name, err, expErr.String())
			}
			var expSum dbExportSummary
			if err := json.Unmarshal(expOut.Bytes(), &expSum); err != nil {
				t.Fatalf("parse export summary: %v", err)
			}
			fi, err := os.Stat(jsonlFile)
			if err != nil {
				t.Fatalf("stat exported file: %v", err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Fatalf("exported file %s mode=%04o, want 0600", jsonlFile, perm)
			}

			dstDir := filepath.Join(tmpDir, "imported-"+tc.name)
			var impOut, impErr bytes.Buffer
			if err := execDBImportJSONL([]string{
				"--db", dstDir,
				"--in", jsonlFile,
				"--target-format", "template-v1",
				"--format-override", "sync_state=json",
			}, strings.NewReader(""), &impOut, &impErr); err != nil {
				t.Fatalf("import-jsonl (%s): %v (stderr=%s)", tc.name, err, impErr.String())
			}
			var impSum dbImportSummary
			if err := json.Unmarshal(impOut.Bytes(), &impSum); err != nil {
				t.Fatalf("parse import summary: %v", err)
			}
			if impSum.SHA256 != expSum.SHA256 || impSum.Documents != expSum.Documents || impSum.Collections != expSum.Collections {
				t.Fatalf("round-trip mismatch: exp=%+v imp=%+v", expSum, impSum)
			}
			if impSum.CollectionFormats[store.ColSyncState] != "json" {
				t.Fatalf("expected --format-override sync_state=json, got %q", impSum.CollectionFormats[store.ColSyncState])
			}
			if impSum.CollectionFormats[store.ColCodeGraphAdj] != "bson" {
				t.Fatalf("expected code_graph_adj preserved as bson, got %q", impSum.CollectionFormats[store.ColCodeGraphAdj])
			}
		})
	}
}

func TestDBMigrateFormat_BackupPreservationAndRollbackSafety(t *testing.T) {
	cfg, dbDir := seedMigrationRepoFixture(t, false)
	beforeSize := dirSizeBytes(dbDir)

	// 1. Invalid --target-format must fail cleanly without touching original DB.
	var out, errBuf bytes.Buffer
	if err := execDBMigrateFormat([]string{
		"--db", dbDir,
		"--target-format", "invalid-format",
	}, &out, &errBuf); err == nil {
		t.Fatalf("expected invalid --target-format to fail")
	}
	if after := dirSizeBytes(dbDir); after != beforeSize {
		t.Fatalf("original DB modified on invalid format error: before=%d after=%d", beforeSize, after)
	}

	// 2. Corrupt JSONL import into a fresh non-existent target must fail cleanly
	// without creating a partial target directory or leaving stray staging dirs.
	corruptFile := filepath.Join(t.TempDir(), "corrupt.jsonl")
	if err := os.WriteFile(corruptFile, []byte("{\"type\":\"header\",\"version\":1}\n{not valid json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	corruptParent := t.TempDir()
	corruptTarget := filepath.Join(corruptParent, "corrupt-target")
	out.Reset()
	errBuf.Reset()
	if err := execDBImportJSONL([]string{
		"--db", corruptTarget,
		"--in", corruptFile,
		"--target-format", "template-v1",
	}, strings.NewReader(""), &out, &errBuf); err == nil {
		t.Fatalf("expected corrupt JSONL import to fail")
	}
	if _, err := os.Stat(corruptTarget); !os.IsNotExist(err) {
		t.Fatalf("expected failed fresh import not to leave partial target dir %q (stat err=%v)", corruptTarget, err)
	}
	if leftovers, err := os.ReadDir(corruptParent); err != nil || len(leftovers) != 0 {
		t.Fatalf("expected no stray staging dirs in %q, got %v (err=%v)", corruptParent, leftovers, err)
	}

	// 3. --keep-jsonl inside source DB directory must be rejected.
	out.Reset()
	errBuf.Reset()
	if err := execDBMigrateFormat([]string{
		"--db", dbDir,
		"--target-format", "template-v1",
		"--keep-jsonl", filepath.Join(dbDir, "export.jsonl.zst"),
	}, &out, &errBuf); err == nil {
		t.Fatalf("expected --keep-jsonl inside source DB dir to be rejected")
	}

	// 4. Symlinked --db path must resolve cleanly for migrate-format.
	symlinkPath := filepath.Join(t.TempDir(), "db-link")
	if err := os.Symlink(dbDir, symlinkPath); err != nil {
		t.Fatalf("symlink dbDir: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if err := execDBMigrateFormat([]string{
		"--db", symlinkPath,
		"--target-format", "template-v1",
	}, &out, &errBuf); err != nil {
		t.Fatalf("migrate-format via symlink %q failed: %v (stderr=%s)", symlinkPath, err, errBuf.String())
	}
	var symSum dbMigrateSummary
	if err := json.Unmarshal(out.Bytes(), &symSum); err != nil {
		t.Fatalf("parse symlink migration summary: %v", err)
	}
	if symSum.CollectionFormatsAfter[store.ColRepoSymbols] != "template-v1" || symSum.CollectionFormatsAfter[store.ColCodeGraphAdj] != "bson" {
		t.Fatalf("unexpected formats after symlink migration: %+v", symSum.CollectionFormatsAfter)
	}

	// 5. No stray .migrating. directories left next to dbDir and original DB still opens cleanly.
	entries, err := os.ReadDir(filepath.Dir(dbDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".migrating.") {
			t.Fatalf("stray staging dir left behind: %s", e.Name())
		}
	}
	st, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("original DB should still open cleanly after failed attempts: %v", err)
	}
	_ = st.Close()
}

func TestDBMigrateFormat_DiskSize(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping disk-size measurement in -short mode")
	}
	ctx := context.Background()

	// 1. Realistic control.db (800 MCP events + 120 turns + 60 messages + 40 leases + 30 presence).
	ctrlDir := filepath.Join(t.TempDir(), "control")
	cs, err := telemetry.OpenControlStore(ctrlDir)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	tools := []string{"search_code", "find_symbol", "get_file_context", "memory_pack", "register_turn", "phrase_search"}
	for i := 0; i < 800; i++ {
		if err := cs.RecordEvent(telemetry.EventInput{
			Tool:            tools[i%len(tools)],
			Repo:            fmt.Sprintf("snissn/repo-%d", i%8),
			AgentID:         fmt.Sprintf("agy-worker-%02d", i%20),
			SessionID:       fmt.Sprintf("sess-%02d", i%25),
			Host:            "host185.local",
			ClientName:      "antigravity",
			Harness:         "antigravity",
			Model:           "gemini-4-neon-medium",
			Mode:            "hybrid",
			QueryPreview:    fmt.Sprintf("query sample %d for storage measurement", i),
			ArgsSanitized:   `{"query":"find_symbol ControlStore DashboardSnapshotFiltered","repo":"snissn/repo-0","top_k":12}`,
			ResponsePreview: `{"hits":[{"path":"internal/telemetry/control_store.go","score":12.4}]}`,
			RequestBytes:    256,
			ResponseBytes:   4096,
			LatencyMs:       int64(3 + i%12),
			Hits:            5,
		}); err != nil {
			t.Fatalf("RecordEvent %d: %v", i, err)
		}
	}
	for i := 0; i < 120; i++ {
		if _, err := cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID:    fmt.Sprintf("agy-worker-%02d", i%20),
			SessionID:  fmt.Sprintf("sess-%02d", i%25),
			Host:       "host185.local",
			Repo:       fmt.Sprintf("snissn/repo-%d", i%8),
			Branch:     "main",
			TaskRef:    fmt.Sprintf("#%d", 100+i),
			Status:     "in_progress",
			Summary:    fmt.Sprintf("Completed turn %d verifying TemplateV1 storage layout and query parity", i),
			NextAction: "Run verification suite",
		}); err != nil {
			t.Fatalf("RecordTurn %d: %v", i, err)
		}
	}
	for i := 0; i < 60; i++ {
		m, err := cs.Coord().SendMessage(ctx, coord.SendMessageInput{
			FromAgentID: fmt.Sprintf("agy-worker-%02d", i%10),
			ToAgentID:   "*",
			Subject:     fmt.Sprintf("Coordination update %d", i),
			Body:        fmt.Sprintf("Status checkpoint %d for snissn/repo-%d migration", i, i%8),
			Repo:        fmt.Sprintf("snissn/repo-%d", i%8),
			Priority:    "normal",
		})
		if err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		_, _ = cs.Coord().AckMessages(ctx, coord.AckInput{AgentID: "codex-5.4", MessageIDs: []string{m.ID}})
	}
	for i := 0; i < 40; i++ {
		_, _ = cs.Coord().AcquireLease(ctx, coord.AcquireLeaseInput{
			Resource: fmt.Sprintf("repo:snissn/repo-%d/pkg/mod_%d.go", i%8, i),
			AgentID:  fmt.Sprintf("agy-worker-%02d", i%20),
			Repo:     fmt.Sprintf("snissn/repo-%d", i%8),
			TaskRef:  fmt.Sprintf("#%d", 200+i),
			TTLSec:   300,
		})
	}
	for i := 0; i < 30; i++ {
		_, _ = cs.Coord().TouchPresence(ctx, coord.TouchPresenceInput{
			AgentID: fmt.Sprintf("agy-worker-%02d", i),
			Host:    "host185.local",
			Repo:    fmt.Sprintf("snissn/repo-%d", i%8),
			Status:  "active",
			Summary: "active worker",
		})
	}
	if err := cs.Close(); err != nil {
		t.Fatalf("close control store: %v", err)
	}

	var out, errBuf bytes.Buffer
	if err := execDBMigrateFormat([]string{"--db", ctrlDir, "--target-format", "json"}, &out, &errBuf); err != nil {
		t.Fatalf("control -> json: %v (%s)", err, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if err := execDBMigrateFormat([]string{"--db", ctrlDir, "--target-format", "template-v1"}, &out, &errBuf); err != nil {
		t.Fatalf("control json -> template-v1: %v (%s)", err, errBuf.String())
	}
	var ctrlSum dbMigrateSummary
	if err := json.Unmarshal(out.Bytes(), &ctrlSum); err != nil {
		t.Fatalf("unmarshal control summary: %v", err)
	}
	t.Logf("DISK_CONTROL_DB docs=%d json_bytes=%d (%.3f MiB) template_v1_bytes=%d (%.3f MiB) saved_bytes=%d (%.2f%%)",
		ctrlSum.Documents, ctrlSum.BeforeBytes, float64(ctrlSum.BeforeBytes)/(1024*1024),
		ctrlSum.AfterBytes, float64(ctrlSum.AfterBytes)/(1024*1024),
		ctrlSum.SavedBytes, ctrlSum.SavedPct)

	// 2. Realistic lexical repo store (indexing this repository checkout!).
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	repoCfg, err := config.DefaultConfig(repoRoot)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	repoCfg.DataDir = filepath.Join(t.TempDir(), "repo-data")
	repoCfg.GitHubRepo = "snissn/treedb-repo-mcp"
	repoCfg.DisableGitHub = true

	st, err := store.Open(repoCfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("SyncRepo: %v", err)
	}
	if _, err := st.Maintain(ctx, true, true); err != nil {
		_ = st.Close()
		t.Fatalf("Maintain: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close repo store: %v", err)
	}

	out.Reset()
	errBuf.Reset()
	if err := execDBMigrateFormat([]string{"--db", repoCfg.DataDir, "--target-format", "json"}, &out, &errBuf); err != nil {
		t.Fatalf("repo -> json: %v (%s)", err, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if err := execDBMigrateFormat([]string{"--db", repoCfg.DataDir, "--target-format", "template-v1"}, &out, &errBuf); err != nil {
		t.Fatalf("repo json -> template-v1: %v (%s)", err, errBuf.String())
	}
	var repoSum dbMigrateSummary
	if err := json.Unmarshal(out.Bytes(), &repoSum); err != nil {
		t.Fatalf("unmarshal repo summary: %v", err)
	}
	t.Logf("DISK_REPO_LEXICAL docs=%d json_bytes=%d (%.3f MiB) template_v1_bytes=%d (%.3f MiB) saved_bytes=%d (%.2f%%)",
		repoSum.Documents, repoSum.BeforeBytes, float64(repoSum.BeforeBytes)/(1024*1024),
		repoSum.AfterBytes, float64(repoSum.AfterBytes)/(1024*1024),
		repoSum.SavedBytes, repoSum.SavedPct)
}

func TestMeasureDBDiskBreakdown(t *testing.T) {
	root := t.TempDir()
	files := map[string]int{
		"maindb/index.db":                  1000,
		"maindb/leaf_vlog/value-0001.log":  2000,
		"maindb/value_vlog/value-0001.log": 3000,
		"maindb/wal/commit-0001.log":       400,
		"maindb/commitlog-0002.log":        100,
		"column_assets/col/seg-0001.bin":   500,
		"durability_profile.json":          50,
	}
	for rel, sz := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, bytes.Repeat([]byte("a"), sz), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	got := measureDBDiskBreakdown(root)
	if got.IndexDBBytes != 1000 {
		t.Fatalf("IndexDBBytes=%d want 1000", got.IndexDBBytes)
	}
	if got.LeafVlogBytes != 2000 {
		t.Fatalf("LeafVlogBytes=%d want 2000", got.LeafVlogBytes)
	}
	if got.ValueVlogBytes != 3000 {
		t.Fatalf("ValueVlogBytes=%d want 3000", got.ValueVlogBytes)
	}
	if got.WALBytes != 500 {
		t.Fatalf("WALBytes=%d want 500", got.WALBytes)
	}
	if got.ColumnAssetsBytes != 500 {
		t.Fatalf("ColumnAssetsBytes=%d want 500", got.ColumnAssetsBytes)
	}
	if got.OtherBytes != 50 {
		t.Fatalf("OtherBytes=%d want 50", got.OtherBytes)
	}
	if got.TotalBytes != 7050 {
		t.Fatalf("TotalBytes=%d want 7050", got.TotalBytes)
	}
	if got.WALExcludedBytes != 6550 {
		t.Fatalf("WALExcludedBytes=%d want 6550", got.WALExcludedBytes)
	}
}

func TestDBCompact_JSONHumanAndMaintain(t *testing.T) {
	ctx := context.Background()
	cfg, dbDir := seedMigrationRepoFixture(t, false)

	// 1. JSON mode via parent DataDir resolution.
	var jsonOut, jsonErr bytes.Buffer
	if err := execDBCompact([]string{"--db", cfg.DataDir, "--json"}, &jsonOut, &jsonErr); err != nil {
		t.Fatalf("db compact --json: %v (stderr=%s)", err, jsonErr.String())
	}
	var sum dbCompactSummary
	if err := json.Unmarshal(jsonOut.Bytes(), &sum); err != nil {
		t.Fatalf("unmarshal db compact json: %v (raw=%s)", err, jsonOut.String())
	}
	if sum.Mode != "compact-storage" {
		t.Fatalf("mode=%q want compact-storage", sum.Mode)
	}
	if sum.Before.TotalBytes <= 0 || sum.After.TotalBytes <= 0 {
		t.Fatalf("expected positive before/after bytes: %+v", sum)
	}
	if actualAfter := dirSizeBytes(dbDir); sum.After.TotalBytes != actualAfter {
		t.Fatalf("after.total_bytes=%d want actual disk bytes %d", sum.After.TotalBytes, actualAfter)
	}
	if sum.After.WALExcludedBytes != sum.After.TotalBytes-sum.After.WALBytes {
		t.Fatalf("wal_excluded_bytes mismatch: %+v", sum.After)
	}
	bucketSum := sum.After.IndexDBBytes + sum.After.LeafVlogBytes + sum.After.ValueVlogBytes +
		sum.After.WALBytes + sum.After.ColumnAssetsBytes + sum.After.OtherBytes
	if bucketSum != sum.After.TotalBytes {
		t.Fatalf("bucket sum=%d != total_bytes=%d (%+v)", bucketSum, sum.After.TotalBytes, sum.After)
	}
	if sum.SavedBytes != sum.Before.TotalBytes-sum.After.TotalBytes {
		t.Fatalf("saved_bytes=%d want %d", sum.SavedBytes, sum.Before.TotalBytes-sum.After.TotalBytes)
	}
	if sum.ElapsedMs < 0 {
		t.Fatalf("elapsed_ms=%v want >= 0", sum.ElapsedMs)
	}

	// 2. Human-readable mode via direct dbDir.
	var humanOut, humanErr bytes.Buffer
	if err := execDBCompact([]string{"--db", dbDir}, &humanOut, &humanErr); err != nil {
		t.Fatalf("db compact human: %v (stderr=%s)", err, humanErr.String())
	}
	humanText := humanOut.String()
	for _, want := range []string{"TreeDB Compact (compact-storage):", "Total", "WAL-Excluded", "index.db", "leaf_vlog", "value_vlog"} {
		if !strings.Contains(humanText, want) {
			t.Fatalf("human output missing %q:\n%s", want, humanText)
		}
	}

	// 3. --maintain mode with --json.
	var maintOut, maintErr bytes.Buffer
	if err := execDBCompact([]string{"--db", dbDir, "--maintain", "--json"}, &maintOut, &maintErr); err != nil {
		t.Fatalf("db compact --maintain --json: %v (stderr=%s)", err, maintErr.String())
	}
	var maintSum dbCompactSummary
	if err := json.Unmarshal(maintOut.Bytes(), &maintSum); err != nil {
		t.Fatalf("unmarshal maintain json: %v (raw=%s)", err, maintOut.String())
	}
	if maintSum.Mode != "maintain" {
		t.Fatalf("mode=%q want maintain", maintSum.Mode)
	}
	if actualAfter := dirSizeBytes(dbDir); maintSum.After.TotalBytes != actualAfter {
		t.Fatalf("maintain after.total_bytes=%d want %d", maintSum.After.TotalBytes, actualAfter)
	}

	// 4. Verify DB still opens cleanly and returns search hits after compaction.
	stAfter, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen after db compact: %v", err)
	}
	defer stAfter.Close()
	eng := search.NewEngine(stAfter)
	if res, err := eng.SearchCode(ctx, search.CodeOptions{Query: "WaveguideSolver", TopK: 5}); err != nil || len(res.Hits) == 0 {
		t.Fatalf("post-compact SearchCode failed: hits=%d err=%v", len(res.Hits), err)
	}

	// 5. Reject empty / non-TreeDB directory.
	var badOut, badErr bytes.Buffer
	if err := execDBCompact([]string{"--db", t.TempDir()}, &badOut, &badErr); err == nil {
		t.Fatalf("expected non-TreeDB dir to fail")
	}
}

func TestDBCompact_EncryptedAtRest(t *testing.T) {
	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "tier3.key")
	keyBytes := bytes.Repeat([]byte{0x42}, 32)
	if err := os.WriteFile(keyPath, keyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	keyRing, err := resolveEncryptionKeyRing(true, keyPath, "")
	if err != nil {
		t.Fatalf("resolveEncryptionKeyRing: %v", err)
	}

	tracesDir := filepath.Join(tmp, "traces-db")
	ts, err := traces.OpenTraceStore(tracesDir, traces.TraceStoreOptions{
		EncryptionKeyRing: keyRing,
		EnableBM25:        false,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	now := time.Now().UTC().UnixNano()
	var spans []traces.SpanRecord
	for i := 0; i < 64; i++ {
		spans = append(spans, traces.SpanRecord{
			TraceID:    fmt.Sprintf("trace-%04d", i),
			SpanID:     fmt.Sprintf("span-%04d", i),
			AgentID:    "agy-enc-test",
			StartNs:    now + int64(i),
			InputText:  strings.Repeat("encrypted trace payload sample ", 40),
			OutputText: strings.Repeat("encrypted response payload ", 40),
		})
	}
	if _, err := ts.WriteSpans(context.Background(), spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if err := ts.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	t.Setenv("TREEDB_ENCRYPT_AT_REST", "1")
	t.Setenv("TREEDB_ENCRYPT_KEY_FILE", keyPath)
	t.Setenv("TREEDB_ENCRYPT_KEY_ENV", "SOME_UNUSED_ENV")
	var out, errBuf bytes.Buffer
	if err := execDBCompact([]string{"--db", tracesDir, "--encrypt-at-rest", "--encrypt-key-file", keyPath, "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("execDBCompact encrypted: %v (stderr=%s)", err, errBuf.String())
	}
	var sum dbCompactSummary
	if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
		t.Fatalf("unmarshal json: %v (raw=%s)", err, out.String())
	}
	if sum.After.TotalBytes <= 0 {
		t.Fatalf("expected positive after bytes, got %+v", sum.After)
	}

	// Verify inherited TREEDB_ENCRYPT_* env vars do NOT implicitly enable
	// encryption or cause flag conflicts when compacting a plaintext DB.
	plainDir := filepath.Join(t.TempDir(), "plain-db")
	plainTS, err := traces.OpenTraceStore(plainDir, traces.TraceStoreOptions{EnableBM25: false})
	if err != nil {
		t.Fatalf("OpenTraceStore plaintext: %v", err)
	}
	if _, err := plainTS.WriteSpans(context.Background(), spans[:2]); err != nil {
		t.Fatalf("WriteSpans plaintext: %v", err)
	}
	if err := plainTS.Close(); err != nil {
		t.Fatalf("Close plaintext: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if err := execDBCompact([]string{"--db", plainDir, "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("execDBCompact plaintext with inherited TREEDB_ENCRYPT_* env failed: %v (stderr=%s)", err, errBuf.String())
	}
}

func TestBuildMigrationRWOptions_DisablesBackgroundStorageCompaction(t *testing.T) {
	opts := buildMigrationRWOptions(treedb.ProfileDurable, t.TempDir())
	if opts.BackgroundStorageCompactionInterval >= 0 {
		t.Fatalf("BackgroundStorageCompactionInterval=%v want < 0 so offline db compact never races bgStorageMaintainWorker", opts.BackgroundStorageCompactionInterval)
	}
	if opts.BackgroundCheckpointInterval >= 0 {
		t.Fatalf("BackgroundCheckpointInterval=%v want < 0", opts.BackgroundCheckpointInterval)
	}
	if opts.BackgroundIndexVacuumInterval >= 0 {
		t.Fatalf("BackgroundIndexVacuumInterval=%v want < 0", opts.BackgroundIndexVacuumInterval)
	}
}

func assertNoStrayImportStagingDirs(t *testing.T, parentDir string) {
	t.Helper()
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		t.Fatalf("readdir %q: %v", parentDir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".treedb-import-") {
			t.Fatalf("stray import staging dir left behind in %q: %s", parentDir, e.Name())
		}
	}
}

func TestDBImportJSONL_AutoDurabilityRetriesColumnStore(t *testing.T) {
	ctx := context.Background()

	exportDB := func(t *testing.T, srcDir, outPath string) dbExportSummary {
		t.Helper()
		var expOut, expErr bytes.Buffer
		if err := execDBExportJSONL([]string{
			"--db", srcDir,
			"--out", outPath,
		}, &expOut, &expErr); err != nil {
			t.Fatalf("export-jsonl %q: %v (stderr=%s)", srcDir, err, expErr.String())
		}
		var sum dbExportSummary
		if err := json.Unmarshal(expOut.Bytes(), &sum); err != nil {
			t.Fatalf("unmarshal export summary: %v (raw=%s)", err, expOut.String())
		}
		return sum
	}

	assertPersistedDurable := func(t *testing.T, dbDir string) {
		t.Helper()
		persisted, hasPersisted, err := backenddb.LoadPersistedDurabilityProfile(dbDir)
		if err != nil {
			t.Fatalf("LoadPersistedDurabilityProfile(%q): %v", dbDir, err)
		}
		if !hasPersisted || string(persisted) != string(treedb.ProfileCommandWALDurable) {
			t.Fatalf("persisted durability profile=%q (has=%v), want %q", persisted, hasPersisted, treedb.ProfileCommandWALDurable)
		}
	}

	// 1. Memory DB (agent_memories with column_store): both 0-doc empty and populated.
	for _, populated := range []bool{false, true} {
		name := "memory_empty_0doc"
		if populated {
			name = "memory_populated"
		}
		t.Run(name, func(t *testing.T) {
			srcDataDir := filepath.Join(t.TempDir(), "mem-src")
			srcCfg := config.Config{
				DataDir:       srcDataDir,
				DisableGitHub: true,
				DisableWatch:  true,
				Embedding: config.EmbeddingConfig{
					Provider:   "hashing",
					Model:      "hashing-test",
					Dimensions: 32,
				},
			}
			st, err := store.OpenForMemory(srcCfg, false, false)
			if err != nil {
				t.Fatalf("OpenForMemory src: %v", err)
			}
			if cs := st.AgentMemories.Meta().Options.ColumnStore; cs == nil || !cs.Enabled {
				_ = st.Close()
				t.Fatalf("expected agent_memories to have column_store enabled, got %+v", cs)
			}
			var retainedID string
			if populated {
				memSvc := memory.NewService(st)
				rec, err := memSvc.Retain(ctx, memory.RetainInput{
					Namespace:     "repo:acme/import-929",
					Kind:          "decision",
					Title:         "ColumnStore auto-retry invariant",
					Body:          "Auto durability profile must retry with command_wal_durable for column_store exports.",
					LinkedPaths:   []string{"cmd/treedb-repo-mcp/db_migrate_cmd.go"},
					LinkedSymbols: []string{"execDBImportJSONL"},
				})
				if err != nil {
					_ = st.Close()
					t.Fatalf("memory Retain: %v", err)
				}
				retainedID = rec.ID
			}
			if err := st.Close(); err != nil {
				t.Fatalf("Close src memory store: %v", err)
			}

			jsonlPath := filepath.Join(t.TempDir(), name+".jsonl")
			expSum := exportDB(t, srcCfg.DBDir(), jsonlPath)
			if populated && expSum.Documents == 0 {
				t.Fatalf("expected populated export to have documents, got %+v", expSum)
			}
			if !populated && expSum.Documents != 0 {
				t.Fatalf("expected empty export to have 0 documents, got %+v", expSum)
			}

			// Sub-cases: fresh target, existing empty dir (writable and read-only parent),
			// and --allow-overwrite on both.
			cases := []struct {
				sub            string
				preCreateEmpty bool
				readOnlyParent bool
				allowOverwrite bool
			}{
				{sub: "fresh_target", preCreateEmpty: false, allowOverwrite: false},
				{sub: "existing_empty_dir", preCreateEmpty: true, allowOverwrite: false},
				{sub: "existing_empty_readonly_parent", preCreateEmpty: true, readOnlyParent: true, allowOverwrite: false},
				{sub: "fresh_allow_overwrite", preCreateEmpty: false, allowOverwrite: true},
				{sub: "existing_empty_allow_overwrite", preCreateEmpty: true, allowOverwrite: true},
				{sub: "existing_empty_readonly_parent_allow_overwrite", preCreateEmpty: true, readOnlyParent: true, allowOverwrite: true},
			}
			for _, tc := range cases {
				t.Run(tc.sub, func(t *testing.T) {
					parentDir := t.TempDir()
					dstDataDir := filepath.Join(parentDir, "mem-dst")
					dstCfg := srcCfg
					dstCfg.DataDir = dstDataDir
					dstDBDir := dstCfg.DBDir()
					var beforeInfo os.FileInfo
					if tc.preCreateEmpty {
						if err := os.MkdirAll(dstDBDir, 0o755); err != nil {
							t.Fatalf("mkdir empty dstDBDir: %v", err)
						}
						if err := os.Chmod(dstDBDir, 0o755); err != nil {
							t.Fatalf("chmod empty dstDBDir: %v", err)
						}
						var err error
						beforeInfo, err = os.Stat(dstDBDir)
						if err != nil {
							t.Fatalf("stat empty dstDBDir: %v", err)
						}
						if tc.readOnlyParent {
							roParent := filepath.Dir(dstDBDir)
							if err := os.Chmod(roParent, 0o555); err != nil {
								t.Fatalf("chmod readonly parent %q: %v", roParent, err)
							}
							t.Cleanup(func() { _ = os.Chmod(roParent, 0o755) })
						}
					}

					args := []string{
						"--db", dstDBDir,
						"--in", jsonlPath,
					}
					if tc.allowOverwrite {
						args = append(args, "--allow-overwrite")
					}
					var impOut, impErr bytes.Buffer
					if err := execDBImportJSONL(args, strings.NewReader(""), &impOut, &impErr); err != nil {
						t.Fatalf("import-jsonl (%s): %v (stderr=%s)", tc.sub, err, impErr.String())
					}
					assertNoStrayImportStagingDirs(t, filepath.Dir(dstDBDir))
					assertNoStrayImportStagingDirs(t, dstDBDir)
					if tc.preCreateEmpty {
						afterInfo, err := os.Stat(dstDBDir)
						if err != nil {
							t.Fatalf("stat dstDBDir after import: %v", err)
						}
						if !os.SameFile(beforeInfo, afterInfo) {
							t.Fatalf("expected existing empty dstDBDir %q to keep same inode after import", dstDBDir)
						}
						if gotPerm := afterInfo.Mode().Perm(); gotPerm != 0o755 {
							t.Fatalf("existing empty dstDBDir mode=%04o after import, want 0755", gotPerm)
						}
					}

					var impSum dbImportSummary
					if err := json.Unmarshal(impOut.Bytes(), &impSum); err != nil {
						t.Fatalf("unmarshal import summary: %v (raw=%s)", err, impOut.String())
					}
					if impSum.DurabilityProfile != string(treedb.ProfileCommandWALDurable) {
						t.Fatalf("durability_profile=%q, want %q", impSum.DurabilityProfile, treedb.ProfileCommandWALDurable)
					}
					if impSum.SHA256 != expSum.SHA256 || impSum.Collections != expSum.Collections || impSum.Documents != expSum.Documents {
						t.Fatalf("summary mismatch: exp=%+v imp=%+v", expSum, impSum)
					}
					assertPersistedDurable(t, dstDBDir)

					// Reopen under store.OpenForMemory and verify schema + docs preserved.
					reopened, err := store.OpenForMemory(dstCfg, false, false)
					if err != nil {
						t.Fatalf("reopen imported memory store: %v", err)
					}
					reopenedClosed := false
					defer func() {
						if !reopenedClosed {
							_ = reopened.Close()
						}
					}()
					if cs := reopened.AgentMemories.Meta().Options.ColumnStore; cs == nil || !cs.Enabled {
						t.Fatalf("reopened agent_memories lost column_store metadata: %+v", cs)
					}
					if populated {
						memAfter := memory.NewService(reopened)
						rec, err := memAfter.Recall(ctx, memory.RecallOptions{
							Namespace: "repo:acme/import-929",
							Query:     "command_wal_durable column_store",
							TopK:      5,
						})
						if err != nil || len(rec.Memories) == 0 || rec.Memories[0].ID != retainedID {
							t.Fatalf("reopened memory recall mismatch: id=%q got=%+v err=%v", retainedID, rec.Memories, err)
						}
					}
					if err := reopened.Close(); err != nil {
						t.Fatalf("close reopened memory store: %v", err)
					}
					reopenedClosed = true

					// When --allow-overwrite is set, re-importing into the now non-empty
					// command_wal_durable target must succeed cleanly (including under a
					// 0555 read-only parent) AND preserve its existing directory inode
					// and custom permissions (0755).
					if tc.allowOverwrite && (tc.sub == "fresh_allow_overwrite" || tc.sub == "existing_empty_readonly_parent_allow_overwrite") {
						if err := os.Chmod(dstDBDir, 0o755); err != nil {
							t.Fatalf("chmod non-empty dstDBDir: %v", err)
						}
						beforeOverwriteInfo, err := os.Stat(dstDBDir)
						if err != nil {
							t.Fatalf("stat non-empty dstDBDir: %v", err)
						}
						impOut.Reset()
						impErr.Reset()
						if err := execDBImportJSONL(args, strings.NewReader(""), &impOut, &impErr); err != nil {
							t.Fatalf("re-import into non-empty durable target (%s): %v (stderr=%s)", tc.sub, err, impErr.String())
						}
						assertNoStrayImportStagingDirs(t, filepath.Dir(dstDBDir))
						assertNoStrayImportStagingDirs(t, dstDBDir)
						afterOverwriteInfo, err := os.Stat(dstDBDir)
						if err != nil {
							t.Fatalf("stat non-empty dstDBDir after overwrite: %v", err)
						}
						if !os.SameFile(beforeOverwriteInfo, afterOverwriteInfo) {
							t.Fatalf("expected non-empty dstDBDir %q to keep same inode after --allow-overwrite", dstDBDir)
						}
						if gotPerm := afterOverwriteInfo.Mode().Perm(); gotPerm != 0o755 {
							t.Fatalf("non-empty dstDBDir mode=%04o after --allow-overwrite, want 0755", gotPerm)
						}
					}
				})
			}

			// Explicit --durability-profile no_wal_fast must fail closed with zero partial artifacts.
			t.Run("explicit_no_wal_fast_fails_closed", func(t *testing.T) {
				parentDir := t.TempDir()
				dstDBDir := filepath.Join(parentDir, "no-wal-dst")
				var impOut, impErr bytes.Buffer
				err := execDBImportJSONL([]string{
					"--db", dstDBDir,
					"--in", jsonlPath,
					"--durability-profile", config.DurabilityProfileNoWALFast,
				}, strings.NewReader(""), &impOut, &impErr)
				if err == nil {
					t.Fatalf("expected explicit --durability-profile no_wal_fast to fail closed on column_store export")
				}
				if _, statErr := os.Stat(dstDBDir); !os.IsNotExist(statErr) {
					t.Fatalf("expected no partial target dir %q after failed no_wal_fast import (statErr=%v)", dstDBDir, statErr)
				}
				assertNoStrayImportStagingDirs(t, parentDir)

				// Existing empty directory (even under a read-only parent) must remain
				// empty with its inode and permissions preserved on fail-closed no_wal_fast.
				roParent := filepath.Join(parentDir, "ro-parent")
				emptyTarget := filepath.Join(roParent, "no-wal-empty-dst")
				if err := os.MkdirAll(emptyTarget, 0o755); err != nil {
					t.Fatalf("mkdir emptyTarget: %v", err)
				}
				if err := os.Chmod(emptyTarget, 0o755); err != nil {
					t.Fatalf("chmod emptyTarget: %v", err)
				}
				beforeEmptyInfo, err := os.Stat(emptyTarget)
				if err != nil {
					t.Fatalf("stat emptyTarget: %v", err)
				}
				if err := os.Chmod(roParent, 0o555); err != nil {
					t.Fatalf("chmod roParent: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(roParent, 0o755) })
				impOut.Reset()
				impErr.Reset()
				if err := execDBImportJSONL([]string{
					"--db", emptyTarget,
					"--in", jsonlPath,
					"--durability-profile", config.DurabilityProfileNoWALFast,
				}, strings.NewReader(""), &impOut, &impErr); err == nil {
					t.Fatalf("expected explicit --durability-profile no_wal_fast on existing empty dir to fail closed")
				}
				afterEmptyInfo, err := os.Stat(emptyTarget)
				if err != nil {
					t.Fatalf("stat emptyTarget after failed import: %v", err)
				}
				if !os.SameFile(beforeEmptyInfo, afterEmptyInfo) || afterEmptyInfo.Mode().Perm() != 0o755 {
					t.Fatalf("expected emptyTarget inode and 0755 mode preserved, got mode=%04o", afterEmptyInfo.Mode().Perm())
				}
				if entries, err := os.ReadDir(emptyTarget); err != nil || len(entries) != 0 {
					t.Fatalf("expected existing empty target %q to remain empty after failed import, got %v (err=%v)", emptyTarget, entries, err)
				}
				assertNoStrayImportStagingDirs(t, parentDir)
			})

			// Stdin with auto durability profile cannot rewind on retry and emits an actionable hint.
			t.Run("stdin_auto_emits_actionable_hint", func(t *testing.T) {
				rawJSONL, err := os.ReadFile(jsonlPath)
				if err != nil {
					t.Fatalf("read exported jsonl: %v", err)
				}
				parentDir := t.TempDir()
				dstDBDir := filepath.Join(parentDir, "stdin-dst")
				var impOut, impErr bytes.Buffer
				err = execDBImportJSONL([]string{
					"--db", dstDBDir,
					"--in", "-",
				}, bytes.NewReader(rawJSONL), &impOut, &impErr)
				if err == nil {
					t.Fatalf("expected stdin auto import of column_store to fail without rewind")
				}
				if !strings.Contains(err.Error(), "--durability-profile command_wal_durable") {
					t.Fatalf("expected actionable stdin hint in error, got: %v", err)
				}
				if _, statErr := os.Stat(dstDBDir); !os.IsNotExist(statErr) {
					t.Fatalf("expected no partial target dir %q after failed stdin import", dstDBDir)
				}
				assertNoStrayImportStagingDirs(t, parentDir)

				// Stdin into an existing empty dir also emits the actionable hint.
				existingEmpty := filepath.Join(parentDir, "stdin-existing-empty")
				if err := os.MkdirAll(existingEmpty, 0o755); err != nil {
					t.Fatalf("mkdir existingEmpty: %v", err)
				}
				impOut.Reset()
				impErr.Reset()
				err = execDBImportJSONL([]string{
					"--db", existingEmpty,
					"--in", "-",
				}, bytes.NewReader(rawJSONL), &impOut, &impErr)
				if err == nil {
					t.Fatalf("expected stdin auto import into existing empty dir to fail without rewind")
				}
				if !strings.Contains(err.Error(), "--durability-profile command_wal_durable") {
					t.Fatalf("expected actionable stdin hint for existing empty dir, got: %v", err)
				}
			})

			// Non-regular FIFO input cannot be rewound on retry and must fail fast
			// with an actionable hint instead of blocking/reopening the FIFO.
			t.Run("fifo_non_replayable_auto_fails_fast_with_hint", func(t *testing.T) {
				if runtime.GOOS == "windows" {
					t.Skip("mkfifo not available on windows")
				}
				if _, err := exec.LookPath("mkfifo"); err != nil {
					t.Skip("mkfifo command unavailable")
				}
				rawJSONL, err := os.ReadFile(jsonlPath)
				if err != nil {
					t.Fatalf("read exported jsonl: %v", err)
				}
				fifoDir := t.TempDir()
				fifoPath := filepath.Join(fifoDir, "import.fifo")
				if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
					t.Fatalf("mkfifo %q: %v (%s)", fifoPath, err, string(out))
				}

				writerDone := make(chan struct{})
				go func() {
					defer close(writerDone)
					wf, wErr := os.OpenFile(fifoPath, os.O_WRONLY, 0)
					if wErr != nil {
						return
					}
					_, _ = wf.Write(rawJSONL)
					_ = wf.Close()
				}()

				parentDir := t.TempDir()
				dstDBDir := filepath.Join(parentDir, "fifo-dst")
				impRes := make(chan error, 1)
				go func() {
					var impOut, impErr bytes.Buffer
					impRes <- execDBImportJSONL([]string{
						"--db", dstDBDir,
						"--in", fifoPath,
					}, strings.NewReader(""), &impOut, &impErr)
				}()

				select {
				case err := <-impRes:
					if err == nil {
						t.Fatalf("expected FIFO auto import of column_store to fail fast without retry")
					}
					if !strings.Contains(err.Error(), "--durability-profile command_wal_durable") {
						t.Fatalf("expected actionable hint in FIFO error, got: %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("FIFO auto import hung (attempted to reopen/block on non-replayable FIFO)")
				}
				select {
				case <-writerDone:
				case <-time.After(2 * time.Second):
					t.Fatalf("FIFO writer goroutine did not unblock after import returned")
				}
				if _, statErr := os.Stat(dstDBDir); !os.IsNotExist(statErr) {
					t.Fatalf("expected no partial target dir %q after failed FIFO import", dstDBDir)
				}
				assertNoStrayImportStagingDirs(t, parentDir)
			})

			// Existing empty target failure isolation (truncated stream and tampered
			// trailer SHA-256 via both file and stdin, under a 0555 read-only parent):
			// failed imports must leave 0 entries in dstDir so a subsequent valid
			// import into the same directory succeeds without --allow-overwrite.
			if populated {
				t.Run("existing_empty_dir_failure_isolation", func(t *testing.T) {
					rawJSONL, err := os.ReadFile(jsonlPath)
					if err != nil {
						t.Fatalf("read exported jsonl: %v", err)
					}
					lines := strings.Split(strings.TrimSuffix(string(rawJSONL), "\n"), "\n")
					if len(lines) < 3 {
						t.Fatalf("expected at least header+collection+doc+trailer lines, got %d", len(lines))
					}
					// 1. Truncated stream: drop the trailer line so collections & docs precede EOF.
					truncatedBytes := []byte(strings.Join(lines[:len(lines)-1], "\n") + "\n")
					// 2. Tampered trailer SHA-256 checksum.
					badSHA := "0000000000000000000000000000000000000000000000000000000000000000"
					if expSum.SHA256 == badSHA {
						badSHA = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
					}
					tamperedTrailer := strings.Replace(lines[len(lines)-1], expSum.SHA256, badSHA, 1)
					if tamperedTrailer == lines[len(lines)-1] {
						t.Fatalf("failed to tamper trailer sha256 %q in %q", expSum.SHA256, lines[len(lines)-1])
					}
					tamperedBytes := []byte(strings.Join(append(append([]string(nil), lines[:len(lines)-1]...), tamperedTrailer), "\n") + "\n")

					for _, tc := range []struct {
						sub      string
						useStdin bool
						payload  []byte
					}{
						{sub: "file_truncated", useStdin: false, payload: truncatedBytes},
						{sub: "file_tampered_sha256", useStdin: false, payload: tamperedBytes},
						{sub: "stdin_truncated", useStdin: true, payload: truncatedBytes},
						{sub: "stdin_tampered_sha256", useStdin: true, payload: tamperedBytes},
					} {
						t.Run(tc.sub, func(t *testing.T) {
							parentDir := t.TempDir()
							dstDataDir := filepath.Join(parentDir, "mem-iso")
							dstCfg := srcCfg
							dstCfg.DataDir = dstDataDir
							dstDBDir := dstCfg.DBDir()
							if err := os.MkdirAll(dstDBDir, 0o755); err != nil {
								t.Fatalf("mkdir empty dstDBDir: %v", err)
							}
							if err := os.Chmod(dstDBDir, 0o755); err != nil {
								t.Fatalf("chmod empty dstDBDir: %v", err)
							}
							beforeInfo, err := os.Stat(dstDBDir)
							if err != nil {
								t.Fatalf("stat empty dstDBDir: %v", err)
							}
							roParent := filepath.Dir(dstDBDir)
							if err := os.Chmod(roParent, 0o555); err != nil {
								t.Fatalf("chmod readonly parent %q: %v", roParent, err)
							}
							t.Cleanup(func() { _ = os.Chmod(roParent, 0o755) })

							var badArgs []string
							var badStdin bytes.Reader
							if tc.useStdin {
								badArgs = []string{
									"--db", dstDBDir,
									"--in", "-",
									"--durability-profile", config.DurabilityProfileCommandWALDurable,
								}
								badStdin = *bytes.NewReader(tc.payload)
							} else {
								badFile := filepath.Join(t.TempDir(), tc.sub+".jsonl")
								if err := os.WriteFile(badFile, tc.payload, 0o600); err != nil {
									t.Fatal(err)
								}
								badArgs = []string{
									"--db", dstDBDir,
									"--in", badFile,
								}
							}
							var out, errBuf bytes.Buffer
							if err := execDBImportJSONL(badArgs, &badStdin, &out, &errBuf); err == nil {
								t.Fatalf("expected %s import into existing empty dir to fail", tc.sub)
							}
							entries, err := os.ReadDir(dstDBDir)
							if err != nil || len(entries) != 0 {
								t.Fatalf("expected 0 entries left in %q after failed %s import, got %v (err=%v)", dstDBDir, tc.sub, entries, err)
							}
							afterFailInfo, err := os.Stat(dstDBDir)
							if err != nil {
								t.Fatalf("stat dstDBDir after failed import: %v", err)
							}
							if !os.SameFile(beforeInfo, afterFailInfo) || afterFailInfo.Mode().Perm() != 0o755 {
								t.Fatalf("expected dstDBDir inode and 0755 mode preserved after failure, got mode=%04o", afterFailInfo.Mode().Perm())
							}

							// Retrying into the exact same dstDBDir without --allow-overwrite
							// with the valid export must now succeed cleanly.
							out.Reset()
							errBuf.Reset()
							var retryArgs []string
							var retryStdin bytes.Reader
							if tc.useStdin {
								retryArgs = []string{
									"--db", dstDBDir,
									"--in", "-",
									"--durability-profile", config.DurabilityProfileCommandWALDurable,
								}
								retryStdin = *bytes.NewReader(rawJSONL)
							} else {
								retryArgs = []string{
									"--db", dstDBDir,
									"--in", jsonlPath,
								}
							}
							if err := execDBImportJSONL(retryArgs, &retryStdin, &out, &errBuf); err != nil {
								t.Fatalf("valid retry into previously-failed empty dir (%s): %v (stderr=%s)", tc.sub, err, errBuf.String())
							}
							afterRetryInfo, err := os.Stat(dstDBDir)
							if err != nil {
								t.Fatalf("stat dstDBDir after retry: %v", err)
							}
							if !os.SameFile(beforeInfo, afterRetryInfo) || afterRetryInfo.Mode().Perm() != 0o755 {
								t.Fatalf("expected dstDBDir inode and 0755 mode preserved after valid retry, got mode=%04o", afterRetryInfo.Mode().Perm())
							}
							var impSum dbImportSummary
							if err := json.Unmarshal(out.Bytes(), &impSum); err != nil {
								t.Fatalf("unmarshal retry summary: %v (raw=%s)", err, out.String())
							}
							if impSum.SHA256 != expSum.SHA256 || impSum.Documents != expSum.Documents {
								t.Fatalf("retry summary mismatch: exp=%+v imp=%+v", expSum, impSum)
							}
							reopened, err := store.OpenForMemory(dstCfg, false, false)
							if err != nil {
								t.Fatalf("reopen after retry (%s): %v", tc.sub, err)
							}
							defer reopened.Close()
							rec, err := memory.NewService(reopened).Recall(ctx, memory.RecallOptions{
								Namespace: "repo:acme/import-929",
								Query:     "command_wal_durable column_store",
								TopK:      5,
							})
							if err != nil || len(rec.Memories) == 0 || rec.Memories[0].ID != retainedID {
								t.Fatalf("reopened memory recall after retry (%s): id=%q got=%+v err=%v", tc.sub, retainedID, rec.Memories, err)
							}
						})
					}
				})
			}
		})
	}

	// 2. Traces DB (spans with column_store): both 0-doc empty and populated.
	for _, populated := range []bool{false, true} {
		name := "traces_spans_empty_0doc"
		if populated {
			name = "traces_spans_populated"
		}
		t.Run(name, func(t *testing.T) {
			srcTracesDir := filepath.Join(t.TempDir(), "traces-src")
			ts, err := traces.OpenTraceStore(srcTracesDir, traces.TraceStoreOptions{EnableBM25: false})
			if err != nil {
				t.Fatalf("OpenTraceStore src: %v", err)
			}
			now := time.Now().UTC().UnixNano()
			if populated {
				if _, err := ts.WriteSpans(ctx, []traces.SpanRecord{
					{
						TraceID:    "trace-929-a",
						SpanID:     "span-929-1",
						AgentID:    "w1-mcp-929",
						OpName:     "chat",
						StartNs:    now,
						InputText:  "test column_store span input",
						OutputText: "test column_store span output",
					},
				}); err != nil {
					_ = ts.Close()
					t.Fatalf("WriteSpans: %v", err)
				}
			}
			if err := ts.Close(); err != nil {
				t.Fatalf("Close src traces store: %v", err)
			}

			jsonlPath := filepath.Join(t.TempDir(), name+".jsonl.zst")
			expSum := exportDB(t, srcTracesDir, jsonlPath)

			for _, preCreateEmpty := range []bool{false, true} {
				subName := "fresh"
				if preCreateEmpty {
					subName = "existing_empty_readonly_parent"
				}
				t.Run(subName, func(t *testing.T) {
					parentDir := t.TempDir()
					dstTracesDir := filepath.Join(parentDir, "traces-dst")
					dstTracesDBDir := filepath.Join(dstTracesDir, "db")
					var beforeInfo os.FileInfo
					if preCreateEmpty {
						if err := os.MkdirAll(dstTracesDBDir, 0o755); err != nil {
							t.Fatalf("mkdir empty dstTracesDBDir: %v", err)
						}
						if err := os.Chmod(dstTracesDBDir, 0o755); err != nil {
							t.Fatalf("chmod dstTracesDBDir: %v", err)
						}
						var err error
						beforeInfo, err = os.Stat(dstTracesDBDir)
						if err != nil {
							t.Fatalf("stat dstTracesDBDir: %v", err)
						}
						if err := os.Chmod(dstTracesDir, 0o555); err != nil {
							t.Fatalf("chmod readonly dstTracesDir: %v", err)
						}
						t.Cleanup(func() { _ = os.Chmod(dstTracesDir, 0o755) })
					}

					var impOut, impErr bytes.Buffer
					if err := execDBImportJSONL([]string{
						"--db", dstTracesDBDir,
						"--in", jsonlPath,
					}, strings.NewReader(""), &impOut, &impErr); err != nil {
						t.Fatalf("import-jsonl traces (%s/%s): %v (stderr=%s)", name, subName, err, impErr.String())
					}
					assertNoStrayImportStagingDirs(t, dstTracesDir)
					assertNoStrayImportStagingDirs(t, dstTracesDBDir)
					if preCreateEmpty {
						afterInfo, err := os.Stat(dstTracesDBDir)
						if err != nil {
							t.Fatalf("stat dstTracesDBDir after import: %v", err)
						}
						if !os.SameFile(beforeInfo, afterInfo) || afterInfo.Mode().Perm() != 0o755 {
							t.Fatalf("traces dstTracesDBDir inode/mode changed: mode=%04o", afterInfo.Mode().Perm())
						}
						// Restore parent write bit before OpenTraceStore creates its dir lockfile.
						if err := os.Chmod(dstTracesDir, 0o755); err != nil {
							t.Fatalf("restore dstTracesDir mode: %v", err)
						}
					}

					var impSum dbImportSummary
					if err := json.Unmarshal(impOut.Bytes(), &impSum); err != nil {
						t.Fatalf("unmarshal import summary: %v (raw=%s)", err, impOut.String())
					}
					if impSum.DurabilityProfile != string(treedb.ProfileCommandWALDurable) {
						t.Fatalf("durability_profile=%q, want %q", impSum.DurabilityProfile, treedb.ProfileCommandWALDurable)
					}
					if impSum.SHA256 != expSum.SHA256 || impSum.Collections != expSum.Collections || impSum.Documents != expSum.Documents {
						t.Fatalf("traces summary mismatch: exp=%+v imp=%+v", expSum, impSum)
					}
					assertPersistedDurable(t, dstTracesDBDir)

					reopened, err := traces.OpenTraceStore(dstTracesDir, traces.TraceStoreOptions{EnableBM25: false})
					if err != nil {
						t.Fatalf("reopen imported traces store: %v", err)
					}
					defer reopened.Close()
					if populated {
						span, ok, err := reopened.GetSpan(ctx, "trace-929-a", "span-929-1")
						if err != nil || !ok {
							t.Fatalf("GetSpan after import: ok=%v err=%v", ok, err)
						}
						if span.AgentID != "w1-mcp-929" || span.OpName != "chat" || span.OutputText != "test column_store span output" {
							t.Fatalf("reopened span data mismatch: %+v", span)
						}
					}
				})
			}
		})
	}

	// 3. renameDirNoReplace must fail closed with os.ErrExist against both an
	// existing regular file and an existing empty directory without replacing
	// either, and succeed when dst does not exist.
	t.Run("rename_dir_no_replace_fails_closed", func(t *testing.T) {
		t.Run("existing_file", func(t *testing.T) {
			root := t.TempDir()
			srcDir := filepath.Join(root, "staged")
			if err := os.MkdirAll(srcDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(srcDir, "marker"), []byte("staged"), 0o600); err != nil {
				t.Fatal(err)
			}
			dstFile := filepath.Join(root, "existing-file")
			if err := os.WriteFile(dstFile, []byte("do-not-overwrite"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := renameDirNoReplace(srcDir, dstFile); !errors.Is(err, os.ErrExist) {
				t.Fatalf("renameDirNoReplace(dir, existingFile) = %v, want os.ErrExist", err)
			}
			got, err := os.ReadFile(dstFile)
			if err != nil || string(got) != "do-not-overwrite" {
				t.Fatalf("existing file damaged: data=%q err=%v", string(got), err)
			}
			if _, err := os.Stat(filepath.Join(srcDir, "marker")); err != nil {
				t.Fatalf("expected srcDir to remain intact after rejected rename: %v", err)
			}
		})

		t.Run("existing_empty_dir", func(t *testing.T) {
			root := t.TempDir()
			srcDir := filepath.Join(root, "staged")
			if err := os.MkdirAll(srcDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(srcDir, "marker"), []byte("staged"), 0o600); err != nil {
				t.Fatal(err)
			}
			dstDir := filepath.Join(root, "existing-empty-dir")
			if err := os.MkdirAll(dstDir, 0o755); err != nil {
				t.Fatal(err)
			}
			beforeInfo, err := os.Stat(dstDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := renameDirNoReplace(srcDir, dstDir); !errors.Is(err, os.ErrExist) {
				t.Fatalf("renameDirNoReplace(dir, existingEmptyDir) = %v, want os.ErrExist", err)
			}
			afterInfo, err := os.Stat(dstDir)
			if err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(beforeInfo, afterInfo) {
				t.Fatalf("existing empty dir inode changed after rejected rename")
			}
			if entries, err := os.ReadDir(dstDir); err != nil || len(entries) != 0 {
				t.Fatalf("existing empty dir should remain empty, got %v (err=%v)", entries, err)
			}
			if _, err := os.Stat(filepath.Join(srcDir, "marker")); err != nil {
				t.Fatalf("expected srcDir to remain intact after rejected rename: %v", err)
			}
		})

		t.Run("missing_target_succeeds", func(t *testing.T) {
			root := t.TempDir()
			srcDir := filepath.Join(root, "staged")
			if err := os.MkdirAll(srcDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(srcDir, "marker"), []byte("published"), 0o600); err != nil {
				t.Fatal(err)
			}
			dstDir := filepath.Join(root, "published-db")
			if err := renameDirNoReplace(srcDir, dstDir); err != nil {
				t.Fatalf("renameDirNoReplace(dir, missingDst): %v", err)
			}
			got, err := os.ReadFile(filepath.Join(dstDir, "marker"))
			if err != nil || string(got) != "published" {
				t.Fatalf("published marker mismatch: data=%q err=%v", string(got), err)
			}
			if _, err := os.Stat(srcDir); !os.IsNotExist(err) {
				t.Fatalf("expected srcDir to be moved away, stat err=%v", err)
			}
		})
	})

	// 3. Unit coverage of isCommandWALRequiredErr.
	t.Run("predicate_matches_durable_backend_errors", func(t *testing.T) {
		for _, tc := range []struct {
			err  error
			want bool
		}{
			{nil, false},
			{errors.New("unrelated io error"), false},
			{errors.New(`collections: unsupported column profile support "bogus"`), false},
			{errors.New(`collections: typed-column benchmark codec/granule policy requires column_store profile_support="benchmark-relaxed" (got "durable-only")`), false},
			{errors.New("column-store writes require command WAL"), true},
			{errors.New("commandwal required"), true},
			{errors.New("command_wal_v1 required"), true},
			{errors.New(`collections: JSONL line 2 collection "agent_memories": create collection: treedb: command kind has no native semantic preparation: collections: column_store profile support "durable-only" requires durable backend for create (durability=fast)`), true},
			{errors.New("column-store writes require durable DB durability mode with command WAL enabled"), true},
			{errors.New("collections: unsupported backend durability mode fast for column_store create"), true},
		} {
			if got := isCommandWALRequiredErr(tc.err); got != tc.want {
				t.Fatalf("isCommandWALRequiredErr(%v) = %v, want %v", tc.err, got, tc.want)
			}
		}
	})
}

func TestWrapDBOpenError_StableResourceConflictHint(t *testing.T) {
	sentinel := errors.New(`treedb: no recoverable durable meta: slot 0: dependency metadata: admit durable dependency manifest: stable resource conflict: dependency kind="value-log" path="value_vlog/value-l0-000001.log" physical identity`)
	wrapped := wrapDBOpenError("open db", "/tmp/pre-v02310.db", sentinel)
	if wrapped == nil {
		t.Fatal("expected non-nil wrapped error")
	}
	if !errors.Is(wrapped, sentinel) {
		t.Fatalf("wrapDBOpenError broke errors.Is unwrapping: %v", wrapped)
	}
	msg := wrapped.Error()
	for _, want := range []string{
		`open db "/tmp/pre-v02310.db"`,
		"stable resource conflict",
		"pre-v0.23.10",
		"Preserve or move the original directory aside first",
		"agent_memories",
		"If the prior treedb-repo-mcp binary can still open the store",
		"db export-jsonl",
		"db import-jsonl",
		"treedb-repo-mcp sync",
		"#441",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected wrapped open error to contain %q, got:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "remove the index directory") {
		t.Fatalf("hint must not advise deleting repo directories that may hold agent_memories:\n%s", msg)
	}

	// Case-insensitive match.
	upperErr := errors.New("STABLE RESOURCE CONFLICT on value-log")
	if !isStableResourceConflictErr(upperErr) {
		t.Fatal("expected case-insensitive match for stable resource conflict")
	}

	// Unrelated errors must not receive the #441 hint and must keep errors.Is wrapping.
	unrelated := errors.New("permission denied")
	wrappedUnrelated := wrapDBOpenError("open source db", "/tmp/other.db", unrelated)
	if !errors.Is(wrappedUnrelated, unrelated) {
		t.Fatalf("unrelated wrapDBOpenError broke errors.Is: %v", wrappedUnrelated)
	}
	if strings.Contains(wrappedUnrelated.Error(), "hint:") || strings.Contains(wrappedUnrelated.Error(), "#441") {
		t.Fatalf("unexpected #441 hint on unrelated error: %v", wrappedUnrelated)
	}
	if wrapDBOpenError("open db", "/tmp/nil.db", nil) != nil {
		t.Fatal("expected nil error to remain nil")
	}
}
