package search_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	treedb "github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestCodeAnalyzerRetrievalEval(t *testing.T) {
	ctx := context.Background()

	type corpusDoc struct {
		id    string
		path  string
		title string
		lang  string
		ext   string
		body  string
	}
	docs := []corpusDoc{
		{
			id:    "ui/hooks.ts#0",
			path:  "ui/hooks.ts",
			title: "hooks.ts",
			lang:  "typescript",
			ext:   ".ts",
			body:  "export function useEffectEvent<T extends Function>(cb: T): T {\n  return cb;\n}\n",
		},
		{
			id:    "storage/backend.py#0",
			path:  "storage/backend.py",
			title: "backend.py",
			lang:  "python",
			ext:   ".py",
			body:  "def open_backend_cached(path: str, readonly: bool = False):\n    return (path, readonly)\n",
		},
		{
			id:    "net/config.go#0",
			path:  "net/config.go",
			title: "config.go",
			lang:  "go",
			ext:   ".go",
			body:  "package netcfg\n\ntype HTTPServerConfig struct {\n\tAddr string\n\tReadTimeoutMS int\n}\n",
		},
		{
			id:    "cmd/loader.go#0",
			path:  "cmd/loader.go",
			title: "loader.go",
			lang:  "go",
			ext:   ".go",
			body:  "package loader\n\nimport treedb \"github.com/snissn/gomap/TreeDB\"\n\nvar _ = treedb.Open\n",
		},
		{
			id:    "pkg/noise_alpha.go#0",
			path:  "pkg/noise_alpha.go",
			title: "noise_alpha.go",
			lang:  "go",
			ext:   ".go",
			body:  "package noise\n\nfunc HandleMetrics(x int) int { return x + 1 }\n",
		},
		{
			id:    "pkg/noise_beta.py#0",
			path:  "pkg/noise_beta.py",
			title: "noise_beta.py",
			lang:  "python",
			ext:   ".py",
			body:  "def parse_manifest_header(raw: bytes) -> int:\n    return len(raw)\n",
		},
	}

	ids := make([][]byte, 0, len(docs))
	raws := make([][]byte, 0, len(docs))
	for _, d := range docs {
		raw, err := jsoncodec.Marshal(map[string]any{
			"path":          d.path,
			"title":         d.title,
			"heading":       d.title,
			"body":          d.body,
			"chunk_parent":  d.path,
			"chunk_ordinal": 0,
			"meta": map[string]any{
				"top_dir":     strings.Split(d.path, "/")[0],
				"ext":         d.ext,
				"lang":        d.lang,
				"start_line":  1,
				"end_line":    5,
				"chunk_count": 1,
			},
		})
		if err != nil {
			t.Fatalf("marshal %s: %v", d.path, err)
		}
		ids = append(ids, []byte(d.id))
		raws = append(raws, raw)
	}

	// 1. Production store using collections.TextAnalyzerCode.
	codeRepoDir := t.TempDir()
	codeCfg, err := config.DefaultConfig(codeRepoDir)
	if err != nil {
		t.Fatalf("DefaultConfig(code): %v", err)
	}
	codeCfg.DataDir = t.TempDir()
	codeStore, err := store.Open(codeCfg, false)
	if err != nil {
		t.Fatalf("store.Open(code): %v", err)
	}
	t.Cleanup(func() { _ = codeStore.Close() })
	if _, err := doccodec.InsertBatchJSON(codeStore.RepoChunks, ids, raws); err != nil {
		t.Fatalf("InsertBatchJSON(code): %v", err)
	}

	// 2. Legacy store using collections.TextAnalyzerSimple.
	simpleRepoDir := t.TempDir()
	simpleCfg, err := config.DefaultConfig(simpleRepoDir)
	if err != nil {
		t.Fatalf("DefaultConfig(simple): %v", err)
	}
	simpleCfg.DataDir = t.TempDir()
	simpleDBDir := simpleCfg.DBDir()
	if err := os.MkdirAll(simpleDBDir, 0o755); err != nil {
		t.Fatalf("mkdir simple db dir: %v", err)
	}
	legacyOpts := treedb.OptionsFor(treedb.ProfileNoWALFast, simpleDBDir)
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(legacyOpts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	simpleAnalyzerOpts := &collections.TextAnalyzerOptions{StopWords: store.ConservativeStopWords}
	createSimpleCol := func(meta *collections.CollectionMeta) *collections.Collection {
		t.Helper()
		if _, err := mgr.CreateCollection(meta); err != nil {
			t.Fatalf("CreateCollection(%s): %v", meta.Name, err)
		}
		col, err := mgr.OpenCollection(meta.Name)
		if err != nil {
			t.Fatalf("OpenCollection(%s): %v", meta.Name, err)
		}
		return col
	}
	simpleRepoCol := createSimpleCol(&collections.CollectionMeta{
		Name: store.ColRepoChunks,
		Options: collections.CollectionOptions{
			DocumentFormat: collections.DocumentFormatJSON,
		},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:            store.TextIndexName,
			Version:         collections.TextIndexVersionV2,
			Analyzer:        collections.TextAnalyzerSimple,
			AnalyzerOptions: simpleAnalyzerOpts,
			StorePositions:  true,
			Fields: []collections.TextIndexField{
				{Field: "title", Weight: 3.0},
				{Field: "heading", Weight: 2.5},
				{Field: "path", Weight: 2.0},
				{Field: "body", Weight: 1.0},
			},
		}},
	})
	_ = createSimpleCol(&collections.CollectionMeta{Name: store.ColRepoFilesMeta, Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON}})
	_ = createSimpleCol(&collections.CollectionMeta{
		Name:    store.ColGHItems,
		Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:            store.TextIndexName,
			Version:         collections.TextIndexVersionV2,
			Analyzer:        collections.TextAnalyzerSimple,
			AnalyzerOptions: simpleAnalyzerOpts,
			StorePositions:  true,
			Fields:          []collections.TextIndexField{{Field: "title", Weight: 3.5}, {Field: "body", Weight: 1.0}},
		}},
	})
	_ = createSimpleCol(&collections.CollectionMeta{
		Name:    store.ColGHComments,
		Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:            store.TextIndexName,
			Version:         collections.TextIndexVersionV2,
			Analyzer:        collections.TextAnalyzerSimple,
			AnalyzerOptions: simpleAnalyzerOpts,
			StorePositions:  true,
			Fields:          []collections.TextIndexField{{Field: "body", Weight: 1.0}},
		}},
	})
	_ = createSimpleCol(&collections.CollectionMeta{Name: store.ColSyncState, Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON}})

	if _, err := simpleRepoCol.InsertBatch(ids, raws); err != nil {
		t.Fatalf("simpleRepoCol.InsertBatch: %v", err)
	}
	if err := mgr.FlushAll(); err != nil {
		t.Fatalf("mgr.FlushAll: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("closeFn: %v", err)
	}

	simpleStore, err := store.Open(simpleCfg, true)
	if err != nil {
		t.Fatalf("store.Open(simple RO): %v", err)
	}
	t.Cleanup(func() { _ = simpleStore.Close() })

	codeEng := search.NewEngine(codeStore)
	simpleEng := search.NewEngine(simpleStore)

	type evalCase struct {
		name      string
		query     string
		wantPath  string
		splitOnly bool
	}
	cases := []evalCase{
		{name: "camelCase", query: "effect event", wantPath: "ui/hooks.ts", splitOnly: true},
		{name: "snake_case", query: "backend cached", wantPath: "storage/backend.py", splitOnly: false},
		{name: "acronym", query: "http server", wantPath: "net/config.go", splitOnly: true},
		{name: "package_path_segment", query: "treedb", wantPath: "cmd/loader.go", splitOnly: false},
		{name: "package_path_camel", query: "tree db", wantPath: "cmd/loader.go", splitOnly: true},
	}

	evalEngine := func(eng *search.Engine) (recallAt1 float64, mrr float64, ranks map[string]int) {
		ranks = make(map[string]int, len(cases))
		var hits1 int
		var rrSum float64
		for _, tc := range cases {
			resp, err := eng.SearchCode(ctx, search.CodeOptions{
				Query: tc.query,
				Mode:  "lexical",
				Fuzzy: "off",
				TopK:  5,
			})
			if err != nil {
				t.Fatalf("SearchCode(%s, %q): %v", tc.name, tc.query, err)
			}
			rank := 0
			for i, h := range resp.Hits {
				if h.Path == tc.wantPath {
					rank = i + 1
					break
				}
			}
			ranks[tc.name] = rank
			if rank == 1 {
				hits1++
			}
			if rank > 0 {
				rrSum += 1.0 / float64(rank)
			}
		}
		return float64(hits1) / float64(len(cases)), rrSum / float64(len(cases)), ranks
	}

	codeRecall1, codeMRR, codeRanks := evalEngine(codeEng)
	simpleRecall1, simpleMRR, simpleRanks := evalEngine(simpleEng)

	t.Logf("TextAnalyzerCode:   Recall@1=%.2f MRR=%.2f ranks=%v", codeRecall1, codeMRR, codeRanks)
	t.Logf("TextAnalyzerSimple: Recall@1=%.2f MRR=%.2f ranks=%v", simpleRecall1, simpleMRR, simpleRanks)

	if codeRecall1 != 1.0 || codeMRR != 1.0 {
		t.Fatalf("expected TextAnalyzerCode Recall@1=1.00 and MRR=1.00, got Recall@1=%.2f MRR=%.2f ranks=%v",
			codeRecall1, codeMRR, codeRanks)
	}
	for _, tc := range cases {
		if tc.splitOnly && simpleRanks[tc.name] != 0 {
			t.Fatalf("expected legacy TextAnalyzerSimple to miss split-token query %s (%q), got rank=%d",
				tc.name, tc.query, simpleRanks[tc.name])
		}
	}
	if simpleRecall1 >= codeRecall1 || simpleMRR >= codeMRR {
		t.Fatalf("expected TextAnalyzerCode (R@1=%.2f, MRR=%.2f) to outperform TextAnalyzerSimple (R@1=%.2f, MRR=%.2f)",
			codeRecall1, codeMRR, simpleRecall1, simpleMRR)
	}
}

func BenchmarkCodeAnalyzer(b *testing.B) {
	opts := store.TextAnalyzerOptions()
	chunks := []struct {
		name string
		text string
	}{
		{
			name: "Go",
			text: `package releasepack

import (
	"context"
	"github.com/snissn/gomap/TreeDB/collections"
)

type HTTPServerConfig struct {
	ListenAddr       string
	MaxUnpackedBytes int64
	ReadTimeoutMS    int
}

func PackPhysicalStore(ctx context.Context, cfg HTTPServerConfig) error {
	fingerprint := TextAnalyzerFingerprintFor(collections.TextAnalyzerCode, nil)
	if cfg.MaxUnpackedBytes <= 0 || fingerprint == "" {
		return ctx.Err()
	}
	return nil
}
`,
		},
		{
			name: "TypeScript",
			text: `import { useCallback, useLayoutEffect, useRef } from "react";

export interface StreamableMCPClientOptions {
  baseURL: string;
  reconnectBackoffMs: number;
  maxRetries: number;
}

export function useEffectEvent<T extends (...args: unknown[]) => unknown>(handler: T): T {
  const handlerRef = useRef<T>(handler);
  useLayoutEffect(() => {
    handlerRef.current = handler;
  });
  return useCallback(((...args: unknown[]) => handlerRef.current(...args)) as T, []);
}
`,
		},
		{
			name: "Python",
			text: `from dataclasses import dataclass
from pathlib import Path

@dataclass(frozen=True)
class CacheBackendConfig:
    data_dir: Path
    read_only: bool = True
    max_frame_cache_bytes: int = 64 * 1024 * 1024

def open_backend_cached(config: CacheBackendConfig, segment_prefix: str = "value-l0") -> tuple[str, bool]:
    manifest_path = config.data_dir / "treedb-index-manifest.json"
    return (f"{manifest_path}:{segment_prefix}", config.read_only)
`,
		},
	}

	var combined strings.Builder
	for _, c := range chunks {
		combined.WriteString(c.text)
		combined.WriteByte('\n')
	}
	allText := combined.String()

	for _, c := range chunks {
		c := c
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(c.text)))
			b.ResetTimer()
			var sink int
			for i := 0; i < b.N; i++ {
				toks, err := collections.AnalyzeTextWithOptions(store.TextAnalyzer, opts, c.text)
				if err != nil {
					b.Fatal(err)
				}
				sink += len(toks)
			}
			_ = sink
		})
	}

	b.Run("Combined", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(allText)))
		b.ResetTimer()
		var sink int
		for i := 0; i < b.N; i++ {
			toks, err := collections.AnalyzeTextWithOptions(store.TextAnalyzer, opts, allText)
			if err != nil {
				b.Fatal(err)
			}
			sink += len(toks)
		}
		_ = sink
	})
}

func TestCIEmbedPresetsAndScriptsContract(t *testing.T) {
	repoRoot := findRepoRootForEval(t)

	actionPath := filepath.Join(repoRoot, "action.yml")
	rawAction, err := os.ReadFile(actionPath)
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	actionText := string(rawAction)

	if !strings.Contains(actionText, "embed-preset:") {
		t.Fatalf("action.yml missing embed-preset input")
	}
	if !strings.Contains(actionText, `default: "embeddinggemma-2"`) {
		t.Fatalf("action.yml embed-preset default mismatch (want embeddinggemma-2)")
	}
	for _, requiredPreset := range []string{"lexical", "embeddinggemma-2-256", "jina-code-v2-onnx"} {
		if !strings.Contains(actionText, requiredPreset) {
			t.Fatalf("action.yml missing required embed-preset option %q", requiredPreset)
		}
	}
	for _, requiredScript := range []string{"scripts/ci_embed_llama.sh", "scripts/ci_embed_onnx.py"} {
		if !strings.Contains(actionText, requiredScript) {
			t.Fatalf("action.yml missing script reference %q", requiredScript)
		}
	}

	// Validate shell script syntax with `sh -n`.
	llamaScript := filepath.Join(repoRoot, "scripts", "ci_embed_llama.sh")
	shCmd := exec.Command("sh", "-n", llamaScript)
	if out, err := shCmd.CombinedOutput(); err != nil {
		t.Fatalf("sh -n %s failed: %v\n%s", llamaScript, err, string(out))
	}

	// Validate Python ONNX embedder script syntax with `python3 -m py_compile` if python3 is present.
	if pyBin, err := exec.LookPath("python3"); err == nil {
		onnxScript := filepath.Join(repoRoot, "scripts", "ci_embed_onnx.py")
		pyCmd := exec.Command(pyBin, "-m", "py_compile", onnxScript)
		pyCmd.Env = append(os.Environ(), "PYTHONPYCACHEPREFIX="+t.TempDir())
		if out, err := pyCmd.CombinedOutput(); err != nil {
			t.Fatalf("python3 -m py_compile %s failed: %v\n%s", onnxScript, err, string(out))
		}
	}
}

func findRepoRootForEval(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate go.mod walking up from %q", dir)
		}
		dir = parent
	}
}
