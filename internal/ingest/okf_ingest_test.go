package ingest_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/okf"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type testChunkDoc struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Title   string `json:"title"`
	Heading string `json:"heading"`
	Body    string `json:"body"`
	Meta    struct {
		StartLine         int      `json:"start_line"`
		EndLine           int      `json:"end_line"`
		OKFBundle         string   `json:"okf_bundle"`
		OKFType           string   `json:"okf_type"`
		OKFTags           []string `json:"okf_tags"`
		OKFStatus         string   `json:"okf_status"`
		OKFTrust          string   `json:"okf_trust"`
		OKFStaleAfter     int64    `json:"okf_stale_after"`
		OKFStaleMalformed bool     `json:"okf_stale_malformed"`
		OKFSupersededBy   string   `json:"okf_superseded_by"`
		OKFAttested       bool     `json:"okf_attested"`
	} `json:"meta"`
}

func writeTestFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func loadChunksForPath(t *testing.T, st *store.Store, relPath string) []testChunkDoc {
	t.Helper()
	var out []testChunkDoc
	err := doccodec.ForEachJSON(st.RepoChunks, 1024, func(_, raw []byte) error {
		var c testChunkDoc
		if err := json.Unmarshal(raw, &c); err != nil {
			return err
		}
		if c.Path == relPath {
			out = append(out, c)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan repo_chunks: %v", err)
	}
	return out
}

func loadDocEdgesForSource(t *testing.T, st *store.Store, sourcePath string) []ingest.DocEdgeRecord {
	t.Helper()
	var out []ingest.DocEdgeRecord
	err := doccodec.ForEachJSON(st.DocEdges, 1024, func(_, raw []byte) error {
		var e ingest.DocEdgeRecord
		if err := json.Unmarshal(raw, &e); err != nil {
			return err
		}
		if e.SourcePath == sourcePath {
			out = append(out, e)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan doc_edges: %v", err)
	}
	return out
}

func loadOutlineForPath(t *testing.T, st *store.Store, relPath string) (ingest.DocOutlineRecord, bool) {
	t.Helper()
	raw, err := doccodec.GetJSON(st.DocOutlines, []byte(store.EncodeParentID(relPath)))
	if err != nil {
		t.Fatalf("get doc_outline %s: %v", relPath, err)
	}
	if len(raw) == 0 {
		return ingest.DocOutlineRecord{}, false
	}
	var rec ingest.DocOutlineRecord
	if err := ingest.DecodeDocOutlineRecord(raw, &rec); err != nil {
		t.Fatalf("DecodeDocOutlineRecord(%s): %v", relPath, err)
	}
	return rec, true
}

func TestDecodeDocOutlineRecordOKFRoundTrip(t *testing.T) {
	orig := ingest.DocOutlineRecord{
		Path:              "bundles/a/metrics/revenue.md",
		DocTitle:          "Net Revenue",
		PageCount:         0,
		DocIDs:            []string{"arxiv:1706.03762"},
		OKFRole:           string(okf.RoleConcept),
		OKFBundle:         "bundles/a",
		OKFSpecVersion:    "0.3",
		OKFType:           "Attested Computation",
		OKFDescription:    "Recognized net revenue in USD",
		OKFLicense:        "Apache-2.0",
		OKFTags:           []string{"finance", "kpi"},
		OKFStatus:         "deprecated",
		OKFTrust:          string(okf.TrustHumanReviewed),
		OKFStaleAfter:     1767225600,
		OKFStaleMalformed: true,
		OKFSupersededBy:   "bundles/a/metrics/revenue_v2.md",
		OKFAttested:       true,
		OKFFindings: []okf.Finding{
			{
				Path:    "bundles/a/metrics/revenue.md",
				Line:    14,
				Level:   okf.LevelWarning,
				Code:    "W117",
				Message: "target escapes bundle root",
			},
		},
	}

	raw, err := jsoncodec.Marshal(&orig)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var got ingest.DocOutlineRecord
	if err := ingest.DecodeDocOutlineRecord(raw, &got); err != nil {
		t.Fatalf("DecodeDocOutlineRecord: %v", err)
	}
	if !reflect.DeepEqual(got, orig) {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", got, orig)
	}
}

func TestIngestOKFGitRepoMultiBundleLineOffsetsSyncRepoPathsAndLifecycle(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	// Mark as a git_repo (not corpus) to prove OKF works in git repos too.
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Outside target for symlink escape check.
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Bundle A (acme_retail-style)
	writeTestFile(t, repoDir, "bundles/a/index.md", []byte(strings.Join([]string{
		"---",
		`okf_version: "0.3"`,
		"title: Acme Retail A",
		"description: Primary retail knowledge bundle",
		"license: Apache-2.0",
		"---",
		"# Acme Retail A",
		"",
		"See [Net Revenue](metrics/revenue.md) and [Orders](tables/orders.md).",
		"",
	}, "\n")))

	// Multi-line frontmatter with UTF-8 to test exact physical line offsets.
	revenueLines := []string{
		"---",                        // line 1
		"type: Attested Computation", // line 2
		"title: Café Net Revenue",    // line 3
		"description: Net recognized revenue — USD", // line 4
		"tags:",           // line 5
		"  - finance",     // line 6
		"  - kpi",         // line 7
		"runtime: duckdb", // line 8
		"computation: /attesters/sql_equality.py", // line 9
		"attester:",                              // line 10
		"  resource: /attesters/sql_equality.py", // line 11
		"verified:",                              // line 12
		"  - by: human:alice",                    // line 13
		"    at: 2026-01-15T12:00:00Z",           // line 14
		"sources:",                               // line 15
		"  - resource: /tables/orders.md",        // line 16
		"---",                                    // line 17
		"# Café Net Revenue",                     // line 18
		"",                                       // line 19
		"Joins [Orders](/tables/orders.md) and [Arch](/assets/diagram.png).", // line 20
		"Broken [Ghost](/tables/ghost.md) and [Sym](/assets/escape.txt).",    // line 21
		"Escape [Out](../../../main.go) and cites arXiv:1706.03762.",         // line 22
	}
	writeTestFile(t, repoDir, "bundles/a/metrics/revenue.md", []byte(strings.Join(revenueLines, "\n")+"\n"))

	writeTestFile(t, repoDir, "bundles/a/tables/orders.md", []byte(strings.Join([]string{
		"---",
		"type: Table",
		"title: Orders Table A",
		"---",
		"# Orders A",
		"Contains order line items.",
		"",
	}, "\n")))
	writeTestFile(t, repoDir, "bundles/a/attesters/sql_equality.py", []byte("def check():\n    return True\n"))
	// Binary PNG asset skipped by ClassifyRepoFile, must still resolve as TargetMissing=false!
	writeTestFile(t, repoDir, "bundles/a/assets/diagram.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d})
	// Escaping symlink inside bundle assets — must be treated as TargetMissing=true!
	if err := os.Symlink(outsideFile, filepath.Join(repoDir, "bundles/a/assets/escape.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// Empty-body minimal conformant concept (§4.1 / §11)
	writeTestFile(t, repoDir, "bundles/a/concepts/stub.md", []byte(strings.Join([]string{
		"---",
		"type: Concept",
		"title: Minimal Stub",
		"---",
		"",
	}, "\n")))

	// Bundle B with colliding /tables/orders.md
	writeTestFile(t, repoDir, "bundles/b/index.md", []byte(strings.Join([]string{
		"---",
		`okf_version: "0.3"`,
		"title: Bundle B",
		"---",
		"# Bundle B",
		"",
	}, "\n")))
	writeTestFile(t, repoDir, "bundles/b/tables/orders.md", []byte(strings.Join([]string{
		"---",
		"type: Table",
		"title: Orders Table B",
		"---",
		"# Orders B",
		"Bundle B orders.",
		"",
	}, "\n")))
	writeTestFile(t, repoDir, "bundles/b/metrics/rev_b.md", []byte(strings.Join([]string{
		"---",
		"type: Metric",
		"title: Revenue B",
		"---",
		"Uses [Orders B](/tables/orders.md).",
		"",
	}, "\n")))

	// Non-OKF frontmatter markdown outside any bundle (no `type`)
	writeTestFile(t, repoDir, "skills/okf-consume/SKILL.md", []byte(strings.Join([]string{
		"---",
		"name: okf-consume",
		"description: Consume OKF bundles",
		"---",
		"# OKF Consume Skill",
		"Instructions for agents.",
		"",
	}, "\n")))

	// Plain README + Go source outside bundles
	writeTestFile(t, repoDir, "README.md", []byte("# Repo README\nPlain documentation.\n"))
	writeTestFile(t, repoDir, "main.go", []byte("package main\n\nfunc main() {}\n"))

	// Standalone concept outside any bundle (for scenario 6 frontmatter removal)
	writeTestFile(t, repoDir, "notes/standalone_concept.md", []byte(strings.Join([]string{
		"---",
		"type: Concept",
		"title: Standalone Concept",
		"---",
		"Links to [README](/README.md).",
		"",
	}, "\n")))

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "okf-db")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
		Normalize:  true,
	}
	if cfg.IsCorpus() {
		t.Fatalf("expected git_repo config (IsCorpus=false)")
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Full SyncRepo
	stats1, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if stats1.FilesIndexed == 0 || stats1.ChunksWritten == 0 {
		t.Fatalf("unexpected initial sync stats: %+v", stats1)
	}

	// Verify Scenario 2: Line-exact frontmatter stripping & metadata on bundles/a/metrics/revenue.md
	revChunks := loadChunksForPath(t, st, "bundles/a/metrics/revenue.md")
	if len(revChunks) != 1 {
		t.Fatalf("expected 1 chunk for revenue.md, got %d", len(revChunks))
	}
	rc := revChunks[0]
	if strings.Contains(rc.Body, "type: Attested Computation") || strings.Contains(rc.Body, "---") {
		t.Fatalf("frontmatter leaked into chunk Body: %q", rc.Body)
	}
	if rc.Meta.StartLine != 18 || rc.Meta.EndLine != 22 {
		t.Fatalf("revenue.md StartLine..EndLine = %d..%d, want 18..22", rc.Meta.StartLine, rc.Meta.EndLine)
	}
	if rc.Meta.OKFBundle != "bundles/a" || rc.Meta.OKFType != "Attested Computation" || rc.Meta.OKFTrust != string(okf.TrustHumanReviewed) || !rc.Meta.OKFAttested {
		t.Fatalf("unexpected chunk OKF meta: %+v", rc.Meta)
	}
	if utf8.RuneCountInString(rc.Title) > 512 ||
		!strings.Contains(rc.Title, "Café Net Revenue") ||
		!strings.Contains(rc.Title, "Attested Computation") ||
		!strings.Contains(rc.Title, "finance") {
		t.Fatalf("unexpected formatted OKF index title: %q", rc.Title)
	}

	// Verify DocOutlineRecord on revenue.md (clean DocTitle, PageCount==0, Pages==nil, W117 finding for escape)
	revOutline, ok := loadOutlineForPath(t, st, "bundles/a/metrics/revenue.md")
	if !ok {
		t.Fatalf("missing DocOutlineRecord for bundles/a/metrics/revenue.md")
	}
	if revOutline.DocTitle != "Café Net Revenue" {
		t.Fatalf("outline DocTitle = %q, want clean EffectiveTitle", revOutline.DocTitle)
	}
	if revOutline.PageCount != 0 || revOutline.Pages != nil {
		t.Fatalf("expected PageCount=0 and Pages=nil on .md outline, got %d / %v", revOutline.PageCount, revOutline.Pages)
	}
	if revOutline.OKFRole != string(okf.RoleConcept) || revOutline.OKFBundle != "bundles/a" || !revOutline.OKFAttested {
		t.Fatalf("unexpected revenue outline: %+v", revOutline)
	}
	hasW117 := false
	for _, f := range revOutline.OKFFindings {
		if f.Code == "W117" {
			hasW117 = true
		}
	}
	if !hasW117 {
		t.Fatalf("expected W117 finding for escaped bundle link, got %+v", revOutline.OKFFindings)
	}

	// Verify DocEdgeRecords for revenue.md (including binary .png, .py attester, missing ghost.md, escaping symlink, external arXiv, and NO escaped main.go)
	revEdges := loadDocEdgesForSource(t, st, "bundles/a/metrics/revenue.md")
	edgeMap := make(map[string]ingest.DocEdgeRecord, len(revEdges))
	for _, e := range revEdges {
		edgeMap[e.Kind+"|"+e.TargetKey] = e
		if e.TargetKey == "main.go" {
			t.Fatalf("escaped bundle target main.go leaked into doc_edges: %+v", e)
		}
	}
	checkEdge := func(kind, target string, wantMissing bool) {
		t.Helper()
		e, exists := edgeMap[kind+"|"+target]
		if !exists {
			t.Fatalf("missing edge %s -> %s (got edges: %+v)", kind, target, revEdges)
		}
		if e.TargetMissing != wantMissing {
			t.Fatalf("edge %s -> %s TargetMissing=%v, want %v", kind, target, e.TargetMissing, wantMissing)
		}
	}
	checkEdge(okf.EdgeKindLink, "bundles/a/tables/orders.md", false)
	checkEdge(okf.EdgeKindLink, "bundles/a/assets/diagram.png", false)
	checkEdge(okf.EdgeKindLink, "bundles/a/tables/ghost.md", true)
	checkEdge(okf.EdgeKindLink, "bundles/a/assets/escape.txt", true)
	checkEdge(okf.EdgeKindComputation, "bundles/a/attesters/sql_equality.py", false)
	checkEdge(okf.EdgeKindAttester, "bundles/a/attesters/sql_equality.py", false)
	checkEdge(okf.EdgeKindSource, "bundles/a/tables/orders.md", false)
	checkEdge(ingest.DocEdgeKindArXiv, "arxiv:1706.03762", false)

	// Verify index.md emits okf_index_link edges & outline metadata
	idxOutline, ok := loadOutlineForPath(t, st, "bundles/a/index.md")
	if !ok || idxOutline.OKFRole != string(okf.RoleBundleIndex) || idxOutline.OKFSpecVersion != "0.3" || idxOutline.OKFLicense != "Apache-2.0" {
		t.Fatalf("unexpected bundles/a/index.md outline: ok=%v %+v", ok, idxOutline)
	}
	idxEdges := loadDocEdgesForSource(t, st, "bundles/a/index.md")
	foundIndexLink := false
	for _, e := range idxEdges {
		if e.Kind == okf.EdgeKindIndexLink && e.TargetKey == "bundles/a/metrics/revenue.md" && !e.TargetMissing {
			foundIndexLink = true
		}
	}
	if !foundIndexLink {
		t.Fatalf("expected okf_index_link from bundles/a/index.md to revenue.md, got %+v", idxEdges)
	}

	// Verify Bundle B colliding /tables/orders.md resolves inside bundles/b (NOT bundles/a)
	revBEdges := loadDocEdgesForSource(t, st, "bundles/b/metrics/rev_b.md")
	if len(revBEdges) != 1 || revBEdges[0].TargetKey != "bundles/b/tables/orders.md" || revBEdges[0].TargetMissing {
		t.Fatalf("expected bundles/b/metrics/rev_b.md edge to bundles/b/tables/orders.md, got %+v", revBEdges)
	}

	// Verify skills/okf-consume/SKILL.md (frontmatter without type, outside bundle) has no OKF bundle/outline/edges
	skillChunks := loadChunksForPath(t, st, "skills/okf-consume/SKILL.md")
	if len(skillChunks) != 1 || skillChunks[0].Meta.OKFBundle != "" || skillChunks[0].Meta.OKFType != "" {
		t.Fatalf("SKILL.md should not be tagged as OKF concept/bundle: %+v", skillChunks)
	}
	if _, hasOutline := loadOutlineForPath(t, st, "skills/okf-consume/SKILL.md"); hasOutline {
		t.Fatalf("SKILL.md outside bundle should not persist DocOutlineRecord")
	}
	if edges := loadDocEdgesForSource(t, st, "skills/okf-consume/SKILL.md"); len(edges) != 0 {
		t.Fatalf("SKILL.md outside bundle should emit 0 doc_edges, got %+v", edges)
	}

	// Verify main.go has zero OKF metadata, outline, or doc_edges
	if _, hasOutline := loadOutlineForPath(t, st, "main.go"); hasOutline {
		t.Fatalf("main.go should not have DocOutlineRecord")
	}
	if edges := loadDocEdgesForSource(t, st, "main.go"); len(edges) != 0 {
		t.Fatalf("main.go should have 0 doc_edges, got %+v", edges)
	}

	// Verify Scenario 4: Empty-body type: Concept file
	stubChunks := loadChunksForPath(t, st, "bundles/a/concepts/stub.md")
	if len(stubChunks) != 1 {
		t.Fatalf("expected 1 synthesized chunk for empty-body concept, got %d", len(stubChunks))
	}
	if stubChunks[0].Body != "" || stubChunks[0].Meta.StartLine != 4 || stubChunks[0].Meta.EndLine != 4 {
		t.Fatalf("unexpected empty-body concept chunk: %+v", stubChunks[0])
	}
	stubOutline, ok := loadOutlineForPath(t, st, "bundles/a/concepts/stub.md")
	if !ok || stubOutline.OKFRole != string(okf.RoleConcept) || stubOutline.OKFType != "Concept" || stubOutline.DocTitle != "Minimal Stub" {
		t.Fatalf("unexpected empty-body concept outline: ok=%v %+v", ok, stubOutline)
	}

	// Verify Scenario 3: Single-file SyncRepoPaths preserves nested bundle root & / edge resolution
	updatedRevenue := strings.Replace(strings.Join(revenueLines, "\n")+"\n", "Net recognized revenue", "Updated net recognized revenue", 1)
	writeTestFile(t, repoDir, "bundles/a/metrics/revenue.md", []byte(updatedRevenue))
	spStats, err := ingest.SyncRepoPaths(ctx, st, []string{"bundles/a/metrics/revenue.md"}, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepoPaths: %v", err)
	}
	if spStats.FilesIndexed != 1 {
		t.Fatalf("SyncRepoPaths FilesIndexed=%d, want 1", spStats.FilesIndexed)
	}
	revChunksAfter := loadChunksForPath(t, st, "bundles/a/metrics/revenue.md")
	if len(revChunksAfter) != 1 || revChunksAfter[0].Meta.OKFBundle != "bundles/a" {
		t.Fatalf("SyncRepoPaths lost OKFBundle: %+v", revChunksAfter)
	}
	revEdgesAfter := loadDocEdgesForSource(t, st, "bundles/a/metrics/revenue.md")
	foundOrdersAfter := false
	for _, e := range revEdgesAfter {
		if e.Kind == okf.EdgeKindLink && e.TargetKey == "bundles/a/tables/orders.md" && !e.TargetMissing {
			foundOrdersAfter = true
		}
	}
	if !foundOrdersAfter {
		t.Fatalf("SyncRepoPaths broke /-bundle-root resolution: %+v", revEdgesAfter)
	}

	// Verify Scenario 5: Pre-OKF store upgrade (prev.OKFVersion == "")
	// Clear OKFVersion on all RepoFileMeta entries to simulate a pre-OKF store.
	if err := doccodec.ForEachJSON(st.RepoFilesMeta, 1024, func(id, raw []byte) error {
		var m ingest.RepoFileMeta
		if err := ingest.DecodeRepoFileMeta(raw, &m); err != nil {
			return err
		}
		m.OKFVersion = ""
		enc, err := jsoncodec.Marshal(m)
		if err != nil {
			return err
		}
		_, err = doccodec.UpsertJSON(st.RepoFilesMeta, id, enc)
		return err
	}); err != nil {
		t.Fatalf("simulate pre-OKF store: %v", err)
	}

	// Capture IndexedAt for main.go and README.md before upgrade sync.
	readMeta := func(rel string) ingest.RepoFileMeta {
		t.Helper()
		raw, err := doccodec.GetJSON(st.RepoFilesMeta, []byte(store.EncodeParentID(rel)))
		if err != nil || len(raw) == 0 {
			t.Fatalf("missing meta for %s", rel)
		}
		var m ingest.RepoFileMeta
		if err := ingest.DecodeRepoFileMeta(raw, &m); err != nil {
			t.Fatalf("decode meta %s: %v", rel, err)
		}
		return m
	}
	mainMetaBefore := readMeta("main.go")
	readmeMetaBefore := readMeta("README.md")

	upgStats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("upgrade SyncRepo: %v", err)
	}
	// main.go, README.md, and attesters/sql_equality.py must remain unchanged (0 re-embeds)!
	if upgStats.FilesUnchanged < 3 {
		t.Fatalf("expected main.go, README.md, sql_equality.py unchanged on pre-OKF upgrade, got stats=%+v", upgStats)
	}
	if upgStats.FilesIndexed == 0 {
		t.Fatalf("expected OKF files to re-index on pre-OKF upgrade, got stats=%+v", upgStats)
	}
	if !readMeta("main.go").IndexedAt.Equal(mainMetaBefore.IndexedAt) {
		t.Fatalf("main.go was unexpectedly re-indexed on pre-OKF upgrade")
	}
	if !readMeta("README.md").IndexedAt.Equal(readmeMetaBefore.IndexedAt) {
		t.Fatalf("README.md was unexpectedly re-indexed on pre-OKF upgrade")
	}
	if gotVer := readMeta("bundles/a/metrics/revenue.md").OKFVersion; gotVer != okf.ExtractVersion {
		t.Fatalf("revenue.md OKFVersion=%q, want %q", gotVer, okf.ExtractVersion)
	}

	// Subsequent SyncRepo must be 100% unchanged!
	noopStats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("noop SyncRepo: %v", err)
	}
	if noopStats.FilesIndexed != 0 || noopStats.ChunksWritten != 0 {
		t.Fatalf("expected 0 indexed/written on second sync, got %+v", noopStats)
	}

	// Verify Scenario 6: Editing a concept to remove its frontmatter purges ColDocOutlines and ColDocEdges
	if _, hasOutline := loadOutlineForPath(t, st, "notes/standalone_concept.md"); !hasOutline {
		t.Fatalf("expected standalone_concept.md to have DocOutlineRecord before edit")
	}
	if edges := loadDocEdgesForSource(t, st, "notes/standalone_concept.md"); len(edges) == 0 {
		t.Fatalf("expected standalone_concept.md to have DocEdgeRecords before edit")
	}
	writeTestFile(t, repoDir, "notes/standalone_concept.md", []byte("# Plain Note\nNo longer a concept.\n"))
	rmStats, err := ingest.SyncRepoPaths(ctx, st, []string{"notes/standalone_concept.md"}, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepoPaths after frontmatter removal: %v", err)
	}
	if rmStats.FilesIndexed != 1 {
		t.Fatalf("expected 1 file re-indexed after frontmatter removal, got %+v", rmStats)
	}
	if _, hasOutline := loadOutlineForPath(t, st, "notes/standalone_concept.md"); hasOutline {
		t.Fatalf("expected ColDocOutlines record to be purged after removing frontmatter")
	}
	if edges := loadDocEdgesForSource(t, st, "notes/standalone_concept.md"); len(edges) != 0 {
		t.Fatalf("expected ColDocEdges records to be purged after removing frontmatter, got %+v", edges)
	}
	if gotVer := readMeta("notes/standalone_concept.md").OKFVersion; gotVer != "" {
		t.Fatalf("expected OKFVersion=\"\" after removing frontmatter, got %q", gotVer)
	}
}

func TestIngestOKFBundleContextInvalidationOnAncestorIndexChange(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Start WITHOUT bundles/c/index.md so bundles/c/metrics/m.md is standalone.
	writeTestFile(t, repoDir, "bundles/c/tables/t.md", []byte("---\ntype: Table\ntitle: T\n---\n# T\n"))
	writeTestFile(t, repoDir, "bundles/c/metrics/m.md", []byte(strings.Join([]string{
		"---",
		"type: Metric",
		"title: M",
		"sources:",
		"  - resource: tables/t.md", // v0.2 bare root-relative fallback target
		"---",
		"# M",
		"See [T](/tables/t.md).",
		"",
	}, "\n")))

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "okf-ctx-db")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	chunks1 := loadChunksForPath(t, st, "bundles/c/metrics/m.md")
	if len(chunks1) != 1 || chunks1[0].Meta.OKFBundle != "." {
		t.Fatalf("expected standalone bundle '.', got %+v", chunks1)
	}

	// 1. Add ancestor bundles/c/index.md with okf_version: "0.2" WITHOUT touching m.md.
	writeTestFile(t, repoDir, "bundles/c/index.md", []byte("---\nokf_version: \"0.2\"\ntitle: Bundle C\n---\n# Bundle C\n"))
	st2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo after adding index.md: %v", err)
	}
	if st2.FilesIndexed < 3 {
		t.Fatalf("expected index.md + child concepts to re-index, got stats=%+v", st2)
	}
	chunks2 := loadChunksForPath(t, st, "bundles/c/metrics/m.md")
	if len(chunks2) != 1 || chunks2[0].Meta.OKFBundle != "bundles/c" {
		t.Fatalf("expected m.md re-indexed with OKFBundle=bundles/c, got %+v", chunks2)
	}
	edges2 := loadDocEdgesForSource(t, st, "bundles/c/metrics/m.md")
	foundV02Fallback := false
	for _, e := range edges2 {
		if e.Kind == okf.EdgeKindSource && e.TargetKey == "bundles/c/tables/t.md" && !e.TargetMissing {
			foundV02Fallback = true
		}
	}
	if !foundV02Fallback {
		t.Fatalf("expected v0.2 root fallback edge to bundles/c/tables/t.md, got %+v", edges2)
	}

	// 2. Bump bundles/c/index.md from okf_version: "0.2" -> "0.3" WITHOUT touching m.md.
	writeTestFile(t, repoDir, "bundles/c/index.md", []byte("---\nokf_version: \"0.3\"\ntitle: Bundle C\n---\n# Bundle C\n"))
	st3, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo after bumping index.md okf_version: %v", err)
	}
	if st3.FilesIndexed < 3 {
		t.Fatalf("expected child concepts to re-index on okf_version bump, got stats=%+v", st3)
	}
	// Under v0.3, bare `tables/t.md` from `metrics/m.md` no longer falls back to bundle root.
	edges3 := loadDocEdgesForSource(t, st, "bundles/c/metrics/m.md")
	for _, e := range edges3 {
		if e.Kind == okf.EdgeKindSource && e.TargetKey == "bundles/c/tables/t.md" {
			t.Fatalf("v0.3 should not use v0.2 bare root fallback for tables/t.md: %+v", edges3)
		}
	}

	// 3. No-op sync must re-index 0 files.
	stNoop, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("noop SyncRepo: %v", err)
	}
	if stNoop.FilesIndexed != 0 {
		t.Fatalf("expected 0 files indexed on no-op sync, got %+v", stNoop)
	}

	// 4. Remove bundles/c/index.md WITHOUT touching m.md -> m.md must revert to standalone.
	if err := os.Remove(filepath.Join(repoDir, "bundles/c/index.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo after removing index.md: %v", err)
	}
	chunks4 := loadChunksForPath(t, st, "bundles/c/metrics/m.md")
	if len(chunks4) != 1 || chunks4[0].Meta.OKFBundle != "." {
		t.Fatalf("expected m.md reverted to standalone '.', got %+v", chunks4)
	}
}

func TestIngestOKFPreservesFrontmatterExternalCitations(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	writeTestFile(t, repoDir, "bundle/index.md", []byte("---\nokf_version: \"0.3\"\ntitle: Research Bundle\n---\n# Research\n"))
	writeTestFile(t, repoDir, "bundle/tables/orders.md", []byte("---\ntype: Table\ntitle: Orders\n---\n# Orders\n"))
	writeTestFile(t, repoDir, "bundle/metrics/model.md", []byte(strings.Join([]string{
		"---",
		"type: Metric",
		"title: Attribution Model",
		"sources:",
		"  - resource: /tables/orders.md",
		"  - resource: https://arxiv.org/abs/2401.12345",
		"  - resource: https://doi.org/10.1000/fm.99",
		"  - resource: https://arxiv.org/abs/1706.03762",
		"---",
		"# Attribution Model",
		"Uses [Orders](/tables/orders.md) and cites arXiv:1706.03762 in the body too.",
		"",
	}, "\n")))

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "okf-fm-ext-db")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	chunks := loadChunksForPath(t, st, "bundle/metrics/model.md")
	if len(chunks) != 1 || strings.Contains(chunks[0].Body, "2401.12345") {
		t.Fatalf("frontmatter should remain stripped from chunk body: %+v", chunks)
	}

	edges := loadDocEdgesForSource(t, st, "bundle/metrics/model.md")
	counts := make(map[string]int, len(edges))
	for _, e := range edges {
		if e.Kind == ingest.DocEdgeKindPath {
			t.Fatalf("unexpected cites_path edge duplicating OKF edges: %+v", e)
		}
		counts[e.Kind+"|"+e.TargetKey]++
	}
	for _, want := range []string{
		ingest.DocEdgeKindArXiv + "|arxiv:2401.12345",
		ingest.DocEdgeKindDOI + "|doi:10.1000/fm.99",
		ingest.DocEdgeKindArXiv + "|arxiv:1706.03762",
		okf.EdgeKindSource + "|bundle/tables/orders.md",
		okf.EdgeKindLink + "|bundle/tables/orders.md",
	} {
		if counts[want] != 1 {
			t.Fatalf("edge %q count = %d, want 1 (all edges: %+v)", want, counts[want], edges)
		}
	}
}

func TestIngestOKFRefreshesEdgesWhenBundleTargetExistenceChanges(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// v0.2 bundle with:
	// - a missing target /tables/ghost.md (TargetMissing should flip true -> false once added)
	// - a v0.2 bare fallback source `tables/t.md` that initially resolves to bundle/tables/t.md
	//   and should switch to bundle/metrics/tables/t.md once that closer file is added.
	writeTestFile(t, repoDir, "bundle/index.md", []byte("---\nokf_version: \"0.2\"\ntitle: V02 Bundle\n---\n# V02\n"))
	writeTestFile(t, repoDir, "bundle/tables/t.md", []byte("---\ntype: Table\ntitle: Root T\n---\n# Root T\n"))
	writeTestFile(t, repoDir, "bundle/metrics/m.md", []byte(strings.Join([]string{
		"---",
		"type: Metric",
		"title: M",
		"sources:",
		"  - resource: tables/t.md",
		"---",
		"# M",
		"See [Ghost](/tables/ghost.md).",
		"",
	}, "\n")))

	// Unrelated sibling bundle to verify adding files in `bundle/` does NOT re-index `other/`.
	writeTestFile(t, repoDir, "other/index.md", []byte("---\nokf_version: \"0.3\"\ntitle: Other\n---\n# Other\n"))
	writeTestFile(t, repoDir, "other/c.md", []byte("---\ntype: Concept\ntitle: C\n---\n# C\n"))

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "okf-target-exist-db")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	findEdge := func(src, kind, target string) (ingest.DocEdgeRecord, bool) {
		t.Helper()
		for _, e := range loadDocEdgesForSource(t, st, src) {
			if e.Kind == kind && e.TargetKey == target {
				return e, true
			}
		}
		return ingest.DocEdgeRecord{}, false
	}

	// Initial state: ghost.md is missing, tables/t.md resolves to bundle/tables/t.md via v0.2 fallback.
	if e, ok := findEdge("bundle/metrics/m.md", okf.EdgeKindLink, "bundle/tables/ghost.md"); !ok || !e.TargetMissing {
		t.Fatalf("expected ghost.md TargetMissing=true initially, got ok=%v %+v", ok, e)
	}
	if e, ok := findEdge("bundle/metrics/m.md", okf.EdgeKindSource, "bundle/tables/t.md"); !ok || e.TargetMissing {
		t.Fatalf("expected v0.2 fallback to bundle/tables/t.md initially, got ok=%v %+v", ok, e)
	}

	// 1. Add previously missing target bundle/tables/ghost.md WITHOUT modifying m.md.
	writeTestFile(t, repoDir, "bundle/tables/ghost.md", []byte("---\ntype: Table\ntitle: Ghost\n---\n# Ghost\n"))
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo after adding ghost.md: %v", err)
	}
	if e, ok := findEdge("bundle/metrics/m.md", okf.EdgeKindLink, "bundle/tables/ghost.md"); !ok || e.TargetMissing {
		t.Fatalf("expected ghost.md TargetMissing=false after adding target, got ok=%v %+v", ok, e)
	}

	// 2. Add closer bundle/metrics/tables/t.md WITHOUT modifying m.md -> v0.2 fallback must switch!
	writeTestFile(t, repoDir, "bundle/metrics/tables/t.md", []byte("---\ntype: Table\ntitle: Local T\n---\n# Local T\n"))
	st2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo after adding metrics/tables/t.md: %v", err)
	}
	if st2.FilesUnchanged < 2 {
		t.Fatalf("expected sibling bundle files (other/index.md, other/c.md) to stay unchanged, got %+v", st2)
	}
	if e, ok := findEdge("bundle/metrics/m.md", okf.EdgeKindSource, "bundle/metrics/tables/t.md"); !ok || e.TargetMissing {
		t.Fatalf("expected v0.2 source edge switched to bundle/metrics/tables/t.md, got ok=%v %+v (all: %+v)", ok, e, loadDocEdgesForSource(t, st, "bundle/metrics/m.md"))
	}
	if _, stillOld := findEdge("bundle/metrics/m.md", okf.EdgeKindSource, "bundle/tables/t.md"); stillOld {
		t.Fatalf("stale v0.2 fallback edge to bundle/tables/t.md should have been replaced")
	}

	// 3. Subsequent no-op SyncRepo must fast-path skip everything.
	stNoop, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("noop SyncRepo: %v", err)
	}
	if stNoop.FilesIndexed != 0 {
		t.Fatalf("expected 0 files indexed on no-op SyncRepo, got %+v", stNoop)
	}
}
