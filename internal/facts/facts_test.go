package facts_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/facts"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestSyncFacts_CSVIncrementalDiffAndWithdrawal(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	eng := search.NewEngine(st)

	csvPath := filepath.Join(t.TempDir(), "services.csv")
	initial := "\xef\xbb\xbfservice,owner,latency_ms,note\n" +
		"auth,alice,12.5,critical\n" +
		"billing,bob,45.0,stable\n" +
		"search,carol,8.25,fast\n"
	if err := os.WriteFile(csvPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Initial sync with KeyColumn="service".
	s1, err := facts.SyncFacts(ctx, st, facts.SyncOptions{
		Path:      csvPath,
		Namespace: "prod",
		KeyColumn: "service",
	})
	if err != nil {
		t.Fatalf("SyncFacts initial: %v", err)
	}
	if s1.Skipped || s1.RowsRead != 3 || s1.RowsChanged != 3 || s1.FactsWritten != 12 {
		t.Fatalf("unexpected initial stats: %+v", s1)
	}

	// Verify non-numeric facts did NOT pollute value_num with 0.0!
	zero := 0.0
	zeroResp, err := eng.QueryFacts(ctx, search.FactQueryOptions{
		Namespace: "prod",
		MinNum:    &zero,
		MaxNum:    &zero,
	})
	if err != nil {
		t.Fatalf("QueryFacts zero range: %v", err)
	}
	if len(zeroResp.Hits) != 0 {
		t.Fatalf("expected 0 hits at value_num==0.0 (non-numeric values must omit value_num), got %+v", zeroResp.Hits)
	}

	// 2. Unchanged re-sync skips via file SHA-256.
	s2, err := facts.SyncFacts(ctx, st, facts.SyncOptions{
		Path:      csvPath,
		Namespace: "prod",
		KeyColumn: "service",
	})
	if err != nil {
		t.Fatalf("SyncFacts skip: %v", err)
	}
	if !s2.Skipped || s2.FactsWritten != 0 || s2.FactsDeleted != 0 {
		t.Fatalf("expected SHA-256 skip, got %+v", s2)
	}

	// 3. Edit 1 row (auth: latency_ms changed, note blanked/removed), delete 1 row (search), keep 1 row (billing).
	updated := "service,owner,latency_ms,note\n" +
		"auth,alice,15.0,\n" +
		"billing,bob,45.0,stable\n"
	if err := os.WriteFile(csvPath, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	s3, err := facts.SyncFacts(ctx, st, facts.SyncOptions{
		Path:      csvPath,
		Namespace: "prod",
		KeyColumn: "service",
	})
	if err != nil {
		t.Fatalf("SyncFacts incremental: %v", err)
	}
	if s3.Skipped || s3.RowsRead != 2 || s3.RowsChanged != 1 || s3.RowsUnchanged != 1 || s3.RowsDeleted != 1 {
		t.Fatalf("unexpected incremental stats: %+v", s3)
	}
	if s3.FactsWritten != 3 || s3.FactsDeleted != 8 {
		t.Fatalf("expected 3 facts written (auth without note) and 8 deleted (4 old auth + 4 deleted search), got %+v", s3)
	}

	// Verify deleted row ("search") is completely gone and auth's stale "note" is gone.
	delResp, err := eng.QueryFacts(ctx, search.FactQueryOptions{SubjectID: "search"})
	if err != nil {
		t.Fatal(err)
	}
	if len(delResp.Hits) != 0 {
		t.Fatalf("expected deleted subject 'search' to have 0 facts, got %+v", delResp.Hits)
	}
	authResp, err := eng.QueryFacts(ctx, search.FactQueryOptions{SubjectID: "auth"})
	if err != nil {
		t.Fatal(err)
	}
	if len(authResp.Hits) != 3 {
		t.Fatalf("expected 3 facts for updated 'auth' (stale note withdrawn), got %+v", authResp.Hits)
	}
	for _, h := range authResp.Hits {
		if h.Attr == "note" {
			t.Fatalf("stale attribute 'note' was not withdrawn: %+v", h)
		}
		if h.Attr == "latency_ms" && (h.Value != "15.0" || h.ValueNum == nil || *h.ValueNum != 15.0) {
			t.Fatalf("expected updated latency_ms=15.0, got %+v", h)
		}
	}
}

func TestSyncFacts_TSVDefaultSubjectIDsAndJSONL(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	eng := search.NewEngine(st)

	// TSV without KeyColumn -> subject_id defaults to row_1, row_2.
	tsvPath := filepath.Join(t.TempDir(), "bench.tsv")
	tsvData := "metric\tvalue\nthroughput\t120000\np99_ms\t3.5\n"
	if err := os.WriteFile(tsvPath, []byte(tsvData), 0o600); err != nil {
		t.Fatal(err)
	}
	sTSV, err := facts.SyncFacts(ctx, st, facts.SyncOptions{Path: tsvPath, Namespace: "bench"})
	if err != nil {
		t.Fatalf("SyncFacts TSV: %v", err)
	}
	if sTSV.RowsRead != 2 || sTSV.FactsWritten != 4 {
		t.Fatalf("unexpected TSV stats: %+v", sTSV)
	}
	r1, err := eng.QueryFacts(ctx, search.FactQueryOptions{Namespace: "bench", SubjectID: "row_1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r1.Hits) != 2 {
		t.Fatalf("expected 2 facts for row_1, got %+v", r1.Hits)
	}

	// JSONL with escaped strings, numbers, bools, and nulls.
	jsonlPath := filepath.Join(t.TempDir(), "nodes.jsonl")
	jsonlData := `{"node":"n1","cores":16,"active":true,"empty":null,"note":"line1\nline2"}` + "\n" +
		`{"node":"n2","cores":64,"active":false}` + "\n"
	if err := os.WriteFile(jsonlPath, []byte(jsonlData), 0o600); err != nil {
		t.Fatal(err)
	}
	sJSONL, err := facts.SyncFacts(ctx, st, facts.SyncOptions{
		Path:      jsonlPath,
		Namespace: "cluster",
		KeyColumn: "node",
	})
	if err != nil {
		t.Fatalf("SyncFacts JSONL: %v", err)
	}
	if sJSONL.RowsRead != 2 || sJSONL.FactsWritten != 7 {
		t.Fatalf("unexpected JSONL stats: %+v", sJSONL)
	}
	minCores := 32.0
	bigNodes, err := eng.QueryFacts(ctx, search.FactQueryOptions{
		Namespace: "cluster",
		Attr:      "cores",
		MinNum:    &minCores,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bigNodes.Hits) != 1 || bigNodes.Hits[0].SubjectID != "n2" {
		t.Fatalf("expected n2 with cores>=32, got %+v", bigNodes.Hits)
	}
}

func TestSyncFacts_XLSXSheetSelectionAndAlignment(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	eng := search.NewEngine(st)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := map[string]string{
		"xl/workbook.xml": `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets>
    <sheet name="IgnoreMe" sheetId="1" r:id="rId1"/>
    <sheet name="Inventory" sheetId="2" r:id="rId2"/>
  </sheets>
</workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/>
</Relationships>`,
		"xl/sharedStrings.xml": `<?xml version="1.0" encoding="UTF-8"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="5" uniqueCount="5">
  <si><t>sku</t></si>
  <si><t>memo</t></si>
  <si><t>price</t></si>
  <si><t>W-100</t></si>
  <si><t>W-200</t></si>
</sst>`,
		"xl/worksheets/sheet1.xml": `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData></worksheet>`,
		"xl/worksheets/sheet2.xml": `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1">
      <c r="A1" t="s"><v>0</v></c>
      <c r="B1" t="s"><v>1</v></c>
      <c r="C1" t="s"><v>2</v></c>
    </row>
    <row r="2">
      <c r="A2" t="s"><v>3</v></c>
      <c r="C2"><v>19.95</v></c>
    </row>
    <row r="3">
      <c r="A3" t="s"><v>4</v></c>
      <c r="B3" t="inlineStr"><is><t>on sale</t></is></c>
      <c r="C3"><v>9.50</v></c>
    </row>
  </sheetData>
</worksheet>`,
	}
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	xlsxPath := filepath.Join(t.TempDir(), "catalog.xlsx")
	if err := os.WriteFile(xlsxPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := facts.SyncFacts(ctx, st, facts.SyncOptions{
		Path:      xlsxPath,
		Namespace: "shop",
		Table:     "Inventory",
		KeyColumn: "sku",
	})
	if err != nil {
		t.Fatalf("SyncFacts XLSX: %v", err)
	}
	if s.RowsRead != 2 || s.FactsWritten != 5 {
		t.Fatalf("unexpected XLSX stats: %+v", s)
	}

	resp, err := eng.QueryFacts(ctx, search.FactQueryOptions{
		Namespace: "shop",
		SubjectID: "W-100",
		Attr:      "price",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Hits) != 1 || resp.Hits[0].Value != "19.95" || resp.Hits[0].ValueNum == nil || *resp.Hits[0].ValueNum != 19.95 {
		t.Fatalf("expected W-100 price=19.95 (exact column alignment past blank memo), got %+v", resp.Hits)
	}
}

func TestSyncFacts_SQLDumpInsertCopyAndSecurityBlocks(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	eng := search.NewEngine(st)

	sqlDump := `-- Safe SQL dump with INSERT and PostgreSQL COPY
CREATE TABLE public.planets (
    name TEXT PRIMARY KEY,
    mass_earth DOUBLE PRECISION,
    ringed TEXT
);
INSERT INTO public.planets (name, mass_earth, ringed) VALUES
    ('Earth', 1.0, 'no'),
    ('Saturn', 95.16, 'yes');
INSERT INTO planets VALUES ('Mars', 0.107, NULL);

COPY public.moons (moon, planet, radius_km) FROM stdin;
Europa	Jupiter	1560.8
Titan	Saturn	2574.7
\.
`
	sqlPath := filepath.Join(t.TempDir(), "astro.sql")
	if err := os.WriteFile(sqlPath, []byte(sqlDump), 0o600); err != nil {
		t.Fatal(err)
	}

	// Ingest only planets table.
	s1, err := facts.SyncFacts(ctx, st, facts.SyncOptions{
		Path:      sqlPath,
		Namespace: "astro",
		Table:     "planets",
		KeyColumn: "name",
	})
	if err != nil {
		t.Fatalf("SyncFacts SQL planets: %v", err)
	}
	if s1.RowsRead != 3 {
		t.Fatalf("expected 3 planet rows, got %+v", s1)
	}

	// Ingest moons table via COPY FROM stdin.
	s2, err := facts.SyncFacts(ctx, st, facts.SyncOptions{
		Path:      sqlPath,
		Namespace: "moons",
		Table:     "moons",
		KeyColumn: "moon",
	})
	if err != nil {
		t.Fatalf("SyncFacts SQL moons: %v", err)
	}
	if s2.RowsRead != 2 || s2.FactsWritten != 6 {
		t.Fatalf("expected 2 moon rows / 6 facts, got %+v", s2)
	}

	minR := 2000.0
	resp, err := eng.QueryFacts(ctx, search.FactQueryOptions{
		Namespace: "moons",
		Attr:      "radius_km",
		MinNum:    &minR,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Hits) != 1 || resp.Hits[0].SubjectID != "Titan" {
		t.Fatalf("expected Titan with radius_km>=2000, got %+v", resp.Hits)
	}

	// Verify dangerous SQL statements are explicitly blocked.
	dangerous := []struct {
		name string
		sql  string
	}{
		{"ATTACH", "ATTACH DATABASE '/etc/passwd' AS p;"},
		{"DETACH", "DETACH DATABASE p;"},
		{"PRAGMA", "PRAGMA writable_schema = ON;"},
		{"VACUUM", "VACUUM INTO '/tmp/pwn.db';"},
		{"COPY_TO_PROGRAM", "COPY planets TO PROGRAM 'id';"},
		{"COPY_FROM_PROGRAM", "COPY planets FROM PROGRAM 'id';"},
	}
	for _, tc := range dangerous {
		t.Run("block_"+tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), strings.ToLower(tc.name)+".sql")
			if err := os.WriteFile(p, []byte(tc.sql+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := facts.SyncFacts(ctx, st, facts.SyncOptions{Path: p})
			if !errors.Is(err, facts.ErrUnsafeSQL) {
				t.Fatalf("expected ErrUnsafeSQL for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestSyncFacts_SQLiteStubError(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	dbPath := filepath.Join(t.TempDir(), "sample.sqlite")
	if err := os.WriteFile(dbPath, []byte("SQLite format 3\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := facts.SyncFacts(ctx, st, facts.SyncOptions{Path: dbPath})
	if err == nil || !strings.Contains(err.Error(), "-tags facts_sqlite") {
		t.Fatalf("expected actionable -tags facts_sqlite error, got %v", err)
	}
}

func TestSyncFacts_FailedParsePreservesExistingFacts(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	p := filepath.Join(t.TempDir(), "items.jsonl")
	orig := `{"id":"row1","name":"alpha","score":10}
{"id":"row2","name":"beta","score":20}
`
	if err := os.WriteFile(p, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := facts.SyncFacts(ctx, st, facts.SyncOptions{Path: p, Namespace: "ns1", Source: "items.jsonl", KeyColumn: "id"}); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	// Modify row1 and append malformed JSONL on line 2; SyncFacts must fail
	// without withdrawing row1 or corrupting stored facts.
	broken := `{"id":"row1","name":"alpha-modified","score":99}
{"id":"row2", broken_json
`
	if err := os.WriteFile(p, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := facts.SyncFacts(ctx, st, facts.SyncOptions{Path: p, Namespace: "ns1", Source: "items.jsonl", KeyColumn: "id"}); err == nil {
		t.Fatalf("expected parse error for malformed JSONL")
	}

	// Verify row1 still has its original value and was not withdrawn.
	eng := search.NewEngine(st)
	resp, err := eng.QueryFacts(ctx, search.FactQueryOptions{
		Namespace: "ns1",
		Source:    "items.jsonl",
		SubjectID: "row1",
		Attr:      "name",
	})
	if err != nil {
		t.Fatalf("QueryFacts: %v", err)
	}
	if len(resp.Hits) != 1 || resp.Hits[0].Value != "alpha" {
		t.Fatalf("expected preserved original row1 fact alpha, got %+v", resp.Hits)
	}
}

func TestQueryFacts_FilteredLexicalFallback(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Write 250 rows in ns_noise containing "latency" plus 1 row in ns_target
	// containing "latency" so global lexical top-K oversampling is exceeded.
	var sb strings.Builder
	sb.WriteString("id,note,ms\n")
	for i := 0; i < 250; i++ {
		sb.WriteString(fmt.Sprintf("n%03d,latency spike latency spike,%d\n", i, 100+i))
	}
	pNoise := filepath.Join(t.TempDir(), "noise.csv")
	if err := os.WriteFile(pNoise, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := facts.SyncFacts(ctx, st, facts.SyncOptions{Path: pNoise, Namespace: "ns_noise", KeyColumn: "id"}); err != nil {
		t.Fatalf("sync noise: %v", err)
	}

	pTarget := filepath.Join(t.TempDir(), "target.csv")
	if err := os.WriteFile(pTarget, []byte("id,note,ms\nt1,rare latency reading,42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := facts.SyncFacts(ctx, st, facts.SyncOptions{Path: pTarget, Namespace: "ns_target", KeyColumn: "id"}); err != nil {
		t.Fatalf("sync target: %v", err)
	}

	eng := search.NewEngine(st)
	resp, err := eng.QueryFacts(ctx, search.FactQueryOptions{
		Query:     "latency",
		Namespace: "ns_target",
		TopK:      5,
	})
	if err != nil {
		t.Fatalf("QueryFacts filtered lexical: %v", err)
	}
	if len(resp.Hits) != 1 || resp.Hits[0].SubjectID != "t1" {
		t.Fatalf("expected 1 hit t1 in ns_target, got %+v", resp.Hits)
	}
}
