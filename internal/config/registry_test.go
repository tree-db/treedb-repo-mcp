package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRegistryTOMLRoundTripAndResolve(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "gomap")
	repoB := filepath.Join(tmp, "physics")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}
	dataA := filepath.Join(tmp, "data-a")
	dataB := filepath.Join(tmp, "data-b")
	sock := filepath.Join(tmp, "multi.sock")

	tomlSrc := `
# Multi-repo configuration
socket_path = "` + sock + `"
http_addr = "127.0.0.1:7337"

[defaults]
disable_github = true
git_poll_interval = "30s"
durability_profile = "command_wal_durable"
include_extensions = ["toml", "yaml"]

[[repos]]
name = "snissn/gomap"
path = '` + repoA + `'
data_dir = "` + dataA + `"
disable_watch = true

[[repos]]
name = "snissn/physics"
path = "` + repoB + `"
data_dir = "` + dataB + `"
disable_github = false
github_repo = "snissn/physics"
`
	regPath := filepath.Join(tmp, "repos.toml")
	if err := os.WriteFile(regPath, []byte(tomlSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	resolved, gotSock, gotHTTP, err := ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
	if gotSock != sock {
		t.Fatalf("socket = %q, want %q", gotSock, sock)
	}
	if gotHTTP != "127.0.0.1:7337" {
		t.Fatalf("http = %q", gotHTTP)
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved count = %d, want 2", len(resolved))
	}
	if resolved[0].Name != "snissn/gomap" || !resolved[0].Config.DisableGitHub || !resolved[0].Config.DisableWatch {
		t.Fatalf("unexpected repo[0]: %+v", resolved[0])
	}
	if resolved[0].Config.GitPollInterval != 30*time.Second {
		t.Fatalf("git_poll_interval = %v, want 30s", resolved[0].Config.GitPollInterval)
	}
	if resolved[0].Config.EffectiveDurabilityProfile() != DurabilityProfileCommandWALDurable {
		t.Fatalf("durability = %q", resolved[0].Config.EffectiveDurabilityProfile())
	}
	if resolved[1].Name != "snissn/physics" || resolved[1].Config.DisableGitHub {
		t.Fatalf("repo[1] override failed: %+v", resolved[1])
	}

	// Round-trip save & reload
	savedPath := filepath.Join(tmp, "saved.toml")
	if err := SaveRegistry(savedPath, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	reg2, err := LoadRegistry(savedPath)
	if err != nil {
		t.Fatalf("LoadRegistry saved: %v", err)
	}
	resolved2, _, _, err := ResolveRepoConfigs(reg2, savedPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs saved: %v", err)
	}
	if len(resolved2) != 2 || resolved2[0].Name != "snissn/gomap" || resolved2[1].Name != "snissn/physics" {
		t.Fatalf("round-trip mismatch: %+v", resolved2)
	}
}

func TestRegistryAddRemoveAndDuplicateRejection(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "alpha")
	repoB := filepath.Join(tmp, "beta")
	_ = os.MkdirAll(repoA, 0o755)
	_ = os.MkdirAll(repoB, 0o755)

	regPath := filepath.Join(tmp, "repos.toml")
	noGH := true
	if _, added, err := AddRepoToRegistry(regPath, RepoEntry{
		Name:         "org/alpha",
		Path:         repoA,
		RepoSettings: RepoSettings{DisableGitHub: &noGH},
	}); err != nil {
		t.Fatalf("AddRepo alpha: %v", err)
	} else if added.Name != "org/alpha" {
		t.Fatalf("unexpected added: %+v", added)
	}

	if _, _, err := AddRepoToRegistry(regPath, RepoEntry{
		Name: "org/beta",
		Path: repoB,
	}); err != nil {
		t.Fatalf("AddRepo beta: %v", err)
	}

	reg, err := LoadRegistry(regPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Repos) != 2 {
		t.Fatalf("want 2 repos, got %d", len(reg.Repos))
	}

	// Duplicate name detection in ResolveRepoConfigs
	dup := reg
	dup.Repos = append(dup.Repos, RepoEntry{Name: "ORG/ALPHA", Path: repoB})
	if _, _, _, err := ResolveRepoConfigs(dup, regPath); err == nil {
		t.Fatal("expected duplicate repo name error")
	}

	regAfter, removed, err := RemoveRepoFromRegistry(regPath, "org/alpha")
	if err != nil {
		t.Fatalf("RemoveRepo: %v", err)
	}
	if removed != "org/alpha" || len(regAfter.Repos) != 1 || regAfter.Repos[0].Name != "org/beta" {
		t.Fatalf("unexpected after remove: removed=%q repos=%+v", removed, regAfter.Repos)
	}
}

func TestRegistryCanonicalSocketAndEmbeddingOverrides(t *testing.T) {
	tmp := t.TempDir()
	dir1 := filepath.Join(tmp, "proj1")
	dir2 := filepath.Join(tmp, "proj2")
	repo1 := filepath.Join(dir1, "r1")
	repo2 := filepath.Join(dir2, "r2")
	_ = os.MkdirAll(repo1, 0o755)
	_ = os.MkdirAll(repo2, 0o755)

	reg1 := filepath.Join(dir1, "repos.toml")
	reg2 := filepath.Join(dir2, "repos.toml")

	// Distinct directories must hash to distinct sockets even when invoked with the same basename.
	s1 := DefaultMultiSocketPath(reg1)
	s2 := DefaultMultiSocketPath(reg2)
	if s1 == s2 {
		t.Fatalf("expected distinct sockets for distinct registry paths, both got %q", s1)
	}
	// Relative and absolute references to the same file must hash identically.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	if err := os.Chdir(dir1); err != nil {
		t.Fatal(err)
	}
	if relSock := DefaultMultiSocketPath("repos.toml"); relSock != s1 {
		t.Fatalf("relative socket %q != abs socket %q", relSock, s1)
	}

	// Broken embedding config (missing dims) must fail ResolveRepoConfigs.
	brokenTOML := `
[[repos]]
name = "r1"
path = "` + repo1 + `"
[repos.embedding]
provider = "openai_compat"
`
	if err := os.WriteFile(reg1, []byte(brokenTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	parsedBroken, err := LoadRegistry(reg1)
	if err != nil {
		t.Fatalf("LoadRegistry broken: %v", err)
	}
	if _, _, _, err := ResolveRepoConfigs(parsedBroken, reg1); err == nil {
		t.Fatal("expected error when embedding provider is set without positive dimensions")
	}

	// Explicit disable override [repos.embedding] provider = "" must survive SaveRegistry -> LoadRegistry.
	overrideTOML := `
[defaults]
include_extensions = [
  "toml",
  "yaml",
]
[defaults.embedding]
provider = "hashing"
dimensions = 64

[[repos]]
name = "r1"
path = "` + repo1 + `"

[[repos]]
name = "r2"
path = "` + repo2 + `"
[repos.embedding]
provider = ""
`
	if err := os.WriteFile(reg1, []byte(overrideTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	parsed, err := LoadRegistry(reg1)
	if err != nil {
		t.Fatalf("LoadRegistry override: %v", err)
	}
	savedPath := filepath.Join(tmp, "resaved.toml")
	if err := SaveRegistry(savedPath, parsed); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	reloaded, err := LoadRegistry(savedPath)
	if err != nil {
		t.Fatalf("LoadRegistry reloaded: %v", err)
	}
	resolved, _, _, err := ResolveRepoConfigs(reloaded, savedPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs reloaded: %v", err)
	}
	if !resolved[0].Config.Embedding.Enabled() {
		t.Fatalf("expected r1 to inherit defaults.embedding")
	}
	if resolved[1].Config.Embedding.Enabled() {
		t.Fatalf("expected r2 explicit disable override to survive SaveRegistry, got %+v", resolved[1].Config.Embedding)
	}

	// Reject malformed TOML single quotes and empty array elements.
	if _, err := ParseRegistryTOML("socket_path = 'a' 'b'\n"); err == nil {
		t.Fatal("expected error for internal single quote")
	}
	if _, err := ParseRegistryTOML("[defaults]\ninclude_extensions = [\"a\", , \"b\"]\n"); err == nil {
		t.Fatal("expected error for empty array element")
	}
}

func TestRegistryAliasesTOMLJSONNormalizationAndAutoDetect(t *testing.T) {
	tmp := t.TempDir()
	repoAstra := filepath.Join(tmp, "astra-work")
	if err := os.MkdirAll(repoAstra, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit(repoAstra, "init", "-b", "main")
	runGit(repoAstra, "remote", "add", "origin", "https://github.com/snissn/kpx-work.git")

	repoManual := filepath.Join(tmp, "manual-repo")
	if err := os.MkdirAll(repoManual, 0o755); err != nil {
		t.Fatal(err)
	}

	tomlSrc := `
[[repos]]
name = "snissn/astra-work"
path = "` + repoAstra + `"
github_repo = "snissn/astra-work"
data_dir = "` + filepath.Join(tmp, "data-astra") + `"
disable_github = true

[[repos]]
name = "snissn/new-name"
path = "` + repoManual + `"
github_repo = "snissn/canonical-gh"
data_dir = "` + filepath.Join(tmp, "data-manual") + `"
aliases = [
  "  snissn/old-name  ",
  "",
  "SNISSN/OLD-NAME",
  "snissn/new-name",
  "SNISSN/CANONICAL-GH",
  "snissn/legacy-v1",
]
`
	regPath := filepath.Join(tmp, "repos.toml")
	if err := os.WriteFile(regPath, []byte(tomlSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry TOML: %v", err)
	}
	resolved, _, _, err := ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs TOML: %v", err)
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved len = %d, want 2", len(resolved))
	}
	// Auto-detected origin "snissn/kpx-work" differs from name & github_repo "snissn/astra-work".
	if !reflect.DeepEqual(resolved[0].Aliases, []string{"snissn/kpx-work"}) {
		t.Fatalf("astra-work aliases = %v, want [snissn/kpx-work]", resolved[0].Aliases)
	}
	// Manual aliases normalized: trimmed, empty dropped, self-alias matching name dropped,
	// differing github_repo kept (deduplicated case-insensitively).
	wantManual := []string{"snissn/old-name", "SNISSN/CANONICAL-GH", "snissn/legacy-v1"}
	if !reflect.DeepEqual(resolved[1].Aliases, wantManual) {
		t.Fatalf("manual aliases = %v, want %v", resolved[1].Aliases, wantManual)
	}

	// FormatRegistryTOML round-trip preserves aliases.
	formatted := FormatRegistryTOML(reg)
	if !strings.Contains(formatted, "aliases = ") {
		t.Fatalf("expected FormatRegistryTOML to emit aliases, got:\n%s", formatted)
	}
	parsedBack, err := ParseRegistryTOML(formatted)
	if err != nil {
		t.Fatalf("ParseRegistryTOML round-trip: %v", err)
	}
	resolvedBack, _, _, err := ResolveRepoConfigs(parsedBack, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs round-trip: %v", err)
	}
	if !reflect.DeepEqual(resolvedBack[0].Aliases, []string{"snissn/kpx-work"}) {
		t.Fatalf("round-trip astra-work aliases = %v", resolvedBack[0].Aliases)
	}
	if len(resolvedBack[1].Aliases) != 3 {
		t.Fatalf("round-trip manual aliases = %v, want 3 entries", resolvedBack[1].Aliases)
	}

	// Regression: RepoEntry with custom name and omitted github_repo must still include
	// the origin-detected GitHubRepo slug ("snissn/kpx-work") in Aliases.
	omitGHReg := RegistryConfig{
		Repos: []RepoEntry{
			{
				Name:    "snissn/astra-work",
				Path:    repoAstra,
				DataDir: filepath.Join(tmp, "data-astra-omit-gh"),
			},
		},
	}
	omitResolved, _, _, err := ResolveRepoConfigs(omitGHReg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs omitted github_repo: %v", err)
	}
	if !reflect.DeepEqual(omitResolved[0].Aliases, []string{"snissn/kpx-work"}) {
		t.Fatalf("omitted github_repo aliases = %v, want [snissn/kpx-work]", omitResolved[0].Aliases)
	}

	// JSON registry parsing with aliases + explicit alias matching auto-detected origin is deduplicated.
	jsonPath := filepath.Join(tmp, "repos.json")
	jsonSrc := `{
  "repos": [
    {
      "name": "snissn/astra-work",
      "path": "` + repoAstra + `",
      "github_repo": "snissn/astra-work",
      "data_dir": "` + filepath.Join(tmp, "data-astra-json") + `",
      "aliases": ["SNISSN/KPX-WORK", "snissn/kpx-legacy"]
    }
  ]
}`
	if err := os.WriteFile(jsonPath, []byte(jsonSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	jsonReg, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	jsonResolved, _, _, err := ResolveRepoConfigs(jsonReg, jsonPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs JSON: %v", err)
	}
	wantJSON := []string{"SNISSN/KPX-WORK", "snissn/kpx-legacy"}
	if !reflect.DeepEqual(jsonResolved[0].Aliases, wantJSON) {
		t.Fatalf("json aliases = %v, want %v (auto-detected origin should be deduped)", jsonResolved[0].Aliases, wantJSON)
	}
}

func TestRegistrySourcesAliasAndPDFCorpusSettings(t *testing.T) {
	tmp := t.TempDir()
	docsDir := filepath.Join(tmp, "papers")
	gitDir := filepath.Join(tmp, "code")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	tomlSrc := `
[defaults]
max_doc_bytes = 67108864
pdf_max_pages = 500
pdf_max_extracted_bytes = 8388608
pdf_chunk_size_runes = 1400
pdf_chunk_overlap_runes = 200

[[sources]]
name = "research-papers"
path = "` + docsDir + `"
data_dir = "` + filepath.Join(tmp, "data-papers") + `"
source_kind = "corpus"
pdf_extractor = "pdftotext"
pdf_ocr = "off"
[sources.embedding]
preset = "embeddinggemma-2"

[[sources]]
name = "code-repo"
path = "` + gitDir + `"
data_dir = "` + filepath.Join(tmp, "data-code") + `"
index_pdfs = true
[sources.embedding]
preset = "embeddinggemma-2"
`
	tomlPath := filepath.Join(tmp, "sources.toml")
	if err := os.WriteFile(tomlPath, []byte(tomlSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadRegistry(tomlPath)
	if err != nil {
		t.Fatalf("LoadRegistry TOML [[sources]]: %v", err)
	}
	resolved, _, _, err := ResolveRepoConfigs(reg, tomlPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs TOML [[sources]]: %v", err)
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved count = %d, want 2", len(resolved))
	}
	papersCfg := resolved[0].Config
	if papersCfg.ResolvedSourceKind() != SourceKindCorpus || !papersCfg.EffectiveIndexPDFs() {
		t.Fatalf("papersCfg source_kind=%q index_pdfs=%v", papersCfg.ResolvedSourceKind(), papersCfg.EffectiveIndexPDFs())
	}
	if papersCfg.MaxDocBytes != 67108864 || papersCfg.PDFMaxPages != 500 || papersCfg.PDFMaxExtractedBytes != 8388608 ||
		papersCfg.PDFChunkSizeRunes != 1400 || papersCfg.PDFChunkOverlapRunes != 200 ||
		papersCfg.PDFExtractor != "pdftotext" || papersCfg.PDFOCR != "off" {
		t.Fatalf("papersCfg PDF settings mismatch: %+v", papersCfg)
	}
	if papersCfg.Embedding.QueryPrefix != "task: search result | query: " {
		t.Fatalf("papersCfg corpus QueryPrefix = %q, want document search prefix", papersCfg.Embedding.QueryPrefix)
	}

	codeCfg := resolved[1].Config
	if codeCfg.ResolvedSourceKind() != SourceKindGitRepo || !codeCfg.EffectiveIndexPDFs() {
		t.Fatalf("codeCfg source_kind=%q index_pdfs=%v", codeCfg.ResolvedSourceKind(), codeCfg.EffectiveIndexPDFs())
	}
	if codeCfg.Embedding.QueryPrefix != "task: code retrieval | query: " {
		t.Fatalf("codeCfg git QueryPrefix = %q, want code retrieval prefix", codeCfg.Embedding.QueryPrefix)
	}

	// Save & reload TOML round-trip preserves all PDF settings.
	resaved := filepath.Join(tmp, "resaved.toml")
	if err := SaveRegistry(resaved, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	reg2, err := LoadRegistry(resaved)
	if err != nil {
		t.Fatalf("LoadRegistry resaved: %v", err)
	}
	resolved2, _, _, err := ResolveRepoConfigs(reg2, resaved)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs resaved: %v", err)
	}
	if resolved2[0].Config.MaxDocBytes != 67108864 || resolved2[0].Config.PDFChunkSizeRunes != 1400 || resolved2[0].Config.PDFExtractor != "pdftotext" {
		t.Fatalf("TOML round-trip lost PDF settings: %+v", resolved2[0].Config)
	}

	// JSON "sources" alias + explicit index_pdfs=false on corpus.
	jsonPath := filepath.Join(tmp, "sources.json")
	jsonSrc := `{
  "sources": [
    {
      "name": "papers-nopdf",
      "path": "` + docsDir + `",
      "data_dir": "` + filepath.Join(tmp, "data-papers-json") + `",
      "source_kind": "corpus",
      "index_pdfs": false,
      "max_doc_bytes": 33554432,
      "pdf_chunk_size_runes": 1200,
      "pdf_chunk_overlap_runes": 180
    }
  ]
}`
	if err := os.WriteFile(jsonPath, []byte(jsonSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	jReg, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON sources: %v", err)
	}
	jRes, _, _, err := ResolveRepoConfigs(jReg, jsonPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs JSON sources: %v", err)
	}
	if len(jRes) != 1 || jRes[0].Config.EffectiveIndexPDFs() {
		t.Fatalf("expected JSON sources entry with index_pdfs=false, got %+v", jRes)
	}
	if jRes[0].Config.MaxDocBytes != 33554432 || jRes[0].Config.PDFChunkSizeRunes != 1200 || jRes[0].Config.PDFChunkOverlapRunes != 180 {
		t.Fatalf("JSON PDF settings mismatch: %+v", jRes[0].Config)
	}

	// Mixed registry where [defaults.embedding] persisted embeddinggemma-2's default code query_prefix:
	// git_repo keeps the code prefix, corpus gets the document search prefix, and an explicit custom
	// query_prefix override wins untouched.
	mixedTOML := `
[defaults.embedding]
preset = "embeddinggemma-2"
provider = "managed_llama"
dimensions = 768
query_prefix = "task: code retrieval | query: "

[[repos]]
name = "git-code"
path = "` + gitDir + `"
data_dir = "` + filepath.Join(tmp, "data-mixed-git") + `"

[[sources]]
name = "local-corpus"
path = "` + docsDir + `"
data_dir = "` + filepath.Join(tmp, "data-mixed-corpus") + `"

[[sources]]
name = "custom-corpus"
path = "` + docsDir + `"
data_dir = "` + filepath.Join(tmp, "data-mixed-custom") + `"
[sources.embedding]
preset = "embeddinggemma-2"
query_prefix = "custom-doc-prefix: "

[[sources]]
name = "explicit-code-prefix-corpus"
path = "` + docsDir + `"
data_dir = "` + filepath.Join(tmp, "data-mixed-explicit-code") + `"
[sources.embedding]
preset = "embeddinggemma-2"
query_prefix = "task: code retrieval | query: "
`
	mixedPath := filepath.Join(tmp, "mixed.toml")
	if err := os.WriteFile(mixedPath, []byte(mixedTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	mixedReg, err := LoadRegistry(mixedPath)
	if err != nil {
		t.Fatalf("LoadRegistry mixed: %v", err)
	}
	mixedRes, _, _, err := ResolveRepoConfigs(mixedReg, mixedPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs mixed: %v", err)
	}
	if len(mixedRes) != 4 {
		t.Fatalf("mixed resolved count = %d, want 4", len(mixedRes))
	}
	if got := mixedRes[0].Config.Embedding.QueryPrefix; got != "task: code retrieval | query: " {
		t.Fatalf("mixed git_repo QueryPrefix = %q, want code retrieval prefix", got)
	}
	if got := mixedRes[1].Config.Embedding.QueryPrefix; got != "task: search result | query: " {
		t.Fatalf("mixed corpus QueryPrefix = %q, want document search prefix", got)
	}
	if got := mixedRes[2].Config.Embedding.QueryPrefix; got != "custom-doc-prefix: " {
		t.Fatalf("mixed custom QueryPrefix = %q, want custom override preserved", got)
	}
	if got := mixedRes[3].Config.Embedding.QueryPrefix; got != "task: code retrieval | query: " {
		t.Fatalf("mixed explicit code-prefix corpus QueryPrefix = %q, want explicit per-source override preserved", got)
	}
}

func TestRegistryPDFOCRValidationAndOverride(t *testing.T) {
	tmp := t.TempDir()
	docsDir := filepath.Join(tmp, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Invalid pdf_ocr mode or mismatched cmd fails ResolveRepoConfigs.
	for name, body := range map[string]string{
		"bogus": `
[[sources]]
name = "d"
path = "` + docsDir + `"
pdf_ocr = "bogus"
`,
		"cmd_missing": `
[[sources]]
name = "d"
path = "` + docsDir + `"
pdf_ocr = "cmd"
`,
		"off_with_cmd": `
[[sources]]
name = "d"
path = "` + docsDir + `"
pdf_ocr = "off"
pdf_ocr_cmd = "my-ocr {image}"
`,
		"neg_timeout": `
[[sources]]
name = "d"
path = "` + docsDir + `"
pdf_ocr_timeout = "-5s"
`,
	} {
		p := filepath.Join(tmp, name+".toml")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		reg, err := LoadRegistry(p)
		if err != nil {
			t.Fatalf("%s LoadRegistry: %v", name, err)
		}
		if _, _, _, err := ResolveRepoConfigs(reg, p); err == nil {
			t.Fatalf("%s expected ResolveRepoConfigs validation error, got nil", name)
		}
	}

	// 2. Repo-level pdf_ocr="off" cleanly overrides defaults pdf_ocr="cmd" + pdf_ocr_cmd.
	overrideTOML := `
[defaults]
pdf_ocr = "cmd"
pdf_ocr_cmd = "default-ocr {image}"

[[sources]]
name = "docs-off"
path = "` + docsDir + `"
pdf_ocr = "off"
`
	ovPath := filepath.Join(tmp, "override.toml")
	if err := os.WriteFile(ovPath, []byte(overrideTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadRegistry(ovPath)
	if err != nil {
		t.Fatalf("LoadRegistry override: %v", err)
	}
	res, _, _, err := ResolveRepoConfigs(reg, ovPath)
	if err != nil || len(res) != 1 {
		t.Fatalf("ResolveRepoConfigs override: err=%v len=%d", err, len(res))
	}
	if res[0].Config.EffectivePDFOCR() != "off" || res[0].Config.EffectivePDFOCRCmd() != "" {
		t.Fatalf("expected pdf_ocr=off with cleared default cmd, got %+v", res[0].Config)
	}

	// 3. Repo-level pdf_ocr_cmd without explicit pdf_ocr overrides [defaults] pdf_ocr="auto" -> "cmd".
	inferCmdTOML := `
[defaults]
pdf_ocr = "auto"

[[sources]]
name = "docs-cmd"
path = "` + docsDir + `"
pdf_ocr_cmd = "custom-ocr {{image}} {{page}}"
`
	inferPath := filepath.Join(tmp, "infer_cmd.toml")
	if err := os.WriteFile(inferPath, []byte(inferCmdTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	regInfer, err := LoadRegistry(inferPath)
	if err != nil {
		t.Fatalf("LoadRegistry infer_cmd: %v", err)
	}
	resInfer, _, _, err := ResolveRepoConfigs(regInfer, inferPath)
	if err != nil || len(resInfer) != 1 {
		t.Fatalf("ResolveRepoConfigs infer_cmd: err=%v len=%d", err, len(resInfer))
	}
	if resInfer[0].Config.EffectivePDFOCR() != "cmd" || resInfer[0].Config.EffectivePDFOCRCmd() != "custom-ocr {{image}} {{page}}" {
		t.Fatalf("expected inferred pdf_ocr=cmd, got %+v", resInfer[0].Config)
	}
}

func TestRichDocRegistryTOMLAndJSONRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	gitDir := filepath.Join(tmp, "gitrepo")
	docsDir := filepath.Join(tmp, "corpus")
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	tomlSrc := `
[defaults]
index_rich_docs = true

[[repos]]
name = "code-with-rich"
path = "` + gitDir + `"
data_dir = "` + filepath.Join(tmp, "d1") + `"

[[sources]]
name = "corpus-no-rich"
path = "` + docsDir + `"
data_dir = "` + filepath.Join(tmp, "d2") + `"
source_kind = "corpus"
index_rich_docs = false
`
	tomlPath := filepath.Join(tmp, "repos.toml")
	if err := os.WriteFile(tomlPath, []byte(tomlSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadRegistry(tomlPath)
	if err != nil {
		t.Fatalf("LoadRegistry TOML: %v", err)
	}
	resolved, _, _, err := ResolveRepoConfigs(reg, tomlPath)
	if err != nil || len(resolved) != 2 {
		t.Fatalf("ResolveRepoConfigs: err=%v len=%d", err, len(resolved))
	}
	if !resolved[0].Config.EffectiveIndexRichDocs() {
		t.Fatalf("expected code-with-rich to inherit index_rich_docs=true from [defaults]")
	}
	if resolved[1].Config.EffectiveIndexRichDocs() {
		t.Fatalf("expected corpus-no-rich to override index_rich_docs=false")
	}

	// FormatRegistryTOML + SaveRegistry round-trip preserves index_rich_docs.
	formatted := FormatRegistryTOML(reg)
	if !strings.Contains(formatted, "index_rich_docs = true") || !strings.Contains(formatted, "index_rich_docs = false") {
		t.Fatalf("FormatRegistryTOML missing index_rich_docs:\n%s", formatted)
	}
	resaved := filepath.Join(tmp, "resaved.toml")
	if err := SaveRegistry(resaved, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	reg2, err := LoadRegistry(resaved)
	if err != nil {
		t.Fatalf("LoadRegistry resaved: %v", err)
	}
	if reg2.Defaults.IndexRichDocs == nil || !*reg2.Defaults.IndexRichDocs {
		t.Fatalf("resaved defaults lost index_rich_docs=true: %+v", reg2.Defaults)
	}
	if reg2.Repos[1].IndexRichDocs == nil || *reg2.Repos[1].IndexRichDocs {
		t.Fatalf("resaved repo[1] lost index_rich_docs=false: %+v", reg2.Repos[1])
	}

	// JSON registry round-trip preserves index_rich_docs.
	jsonPath := filepath.Join(tmp, "repos.json")
	if err := SaveRegistry(jsonPath, reg); err != nil {
		t.Fatalf("SaveRegistry JSON: %v", err)
	}
	regJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	if regJSON.Defaults.IndexRichDocs == nil || !*regJSON.Defaults.IndexRichDocs ||
		regJSON.Repos[1].IndexRichDocs == nil || *regJSON.Repos[1].IndexRichDocs {
		t.Fatalf("JSON round-trip lost index_rich_docs: %+v", regJSON)
	}
}

func TestRegistryOTLPHTTPRoundTripTOMLAndJSON(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo-a")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}

	tomlSrc := `
http_addr = "127.0.0.1:7337"
otlp_http = true

[[repos]]
name = "org/a"
path = "` + repoDir + `"
`
	tomlPath := filepath.Join(tmp, "repos.toml")
	if err := os.WriteFile(tomlPath, []byte(tomlSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadRegistry(tomlPath)
	if err != nil {
		t.Fatalf("LoadRegistry TOML: %v", err)
	}
	if !reg.OTLPHTTP {
		t.Fatalf("expected OTLPHTTP=true from repos.toml")
	}

	// Format + SaveRegistry TOML round-trip preserves otlp_http = true.
	formatted := FormatRegistryTOML(reg)
	if !strings.Contains(formatted, "otlp_http = true") {
		t.Fatalf("FormatRegistryTOML missing otlp_http = true:\n%s", formatted)
	}
	resaved := filepath.Join(tmp, "resaved.toml")
	if err := SaveRegistry(resaved, reg); err != nil {
		t.Fatalf("SaveRegistry TOML: %v", err)
	}
	reg2, err := LoadRegistry(resaved)
	if err != nil {
		t.Fatalf("LoadRegistry resaved TOML: %v", err)
	}
	if !reg2.OTLPHTTP {
		t.Fatalf("resaved TOML lost OTLPHTTP=true")
	}

	// JSON round-trip preserves otlp_http = true.
	jsonPath := filepath.Join(tmp, "repos.json")
	if err := SaveRegistry(jsonPath, reg); err != nil {
		t.Fatalf("SaveRegistry JSON: %v", err)
	}
	regJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	if !regJSON.OTLPHTTP {
		t.Fatalf("JSON round-trip lost OTLPHTTP=true")
	}

	// Explicit otlp_http = false parses cleanly and omits otlp_http when formatted.
	falsePath := filepath.Join(tmp, "repos-false.toml")
	if err := os.WriteFile(falsePath, []byte("otlp_http = false\n\n[[repos]]\nname = \"org/a\"\npath = \""+repoDir+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	regFalse, err := LoadRegistry(falsePath)
	if err != nil {
		t.Fatalf("LoadRegistry false TOML: %v", err)
	}
	if regFalse.OTLPHTTP {
		t.Fatalf("expected OTLPHTTP=false")
	}
	if strings.Contains(FormatRegistryTOML(regFalse), "otlp_http") {
		t.Fatalf("expected FormatRegistryTOML to omit otlp_http when false")
	}
}

func TestAddRepoToRegistryPreservesExistingSettings(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "myrepo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(tmp, "custom-data")
	cfgPath := filepath.Join(tmp, "repos.toml")

	disableWatch := true
	initial := RepoEntry{
		Name:    "org/custom-name",
		Path:    repoDir,
		DataDir: dataDir,
		Aliases: []string{"myrepo-alias"},
		Pinned:  true,
		RepoSettings: RepoSettings{
			DisableWatch:      &disableWatch,
			ChunkSizeRunes:    2000,
			ChunkOverlapRunes: 200,
			IncludeExtensions: []string{".go", ".md"},
			PDFOCR:            "off",
			Embedding: &EmbeddingConfig{
				Provider:   "hashing",
				Dimensions: 32,
			},
		},
	}
	if _, _, err := AddRepoToRegistry(cfgPath, initial); err != nil {
		t.Fatalf("initial AddRepoToRegistry: %v", err)
	}

	// Re-add with only Path and GitPollInterval="0s"; all other settings must survive.
	reg, saved, err := AddRepoToRegistry(cfgPath, RepoEntry{
		Path: repoDir,
		RepoSettings: RepoSettings{
			GitPollInterval: "0s",
		},
	})
	if err != nil {
		t.Fatalf("second AddRepoToRegistry: %v", err)
	}
	if len(reg.Repos) != 1 {
		t.Fatalf("len(reg.Repos) = %d, want 1", len(reg.Repos))
	}
	if saved.Name != "org/custom-name" {
		t.Fatalf("Name = %q, want org/custom-name", saved.Name)
	}
	if saved.DataDir != dataDir {
		t.Fatalf("DataDir = %q, want %q", saved.DataDir, dataDir)
	}
	if len(saved.Aliases) != 1 || saved.Aliases[0] != "myrepo-alias" {
		t.Fatalf("Aliases = %v, want [myrepo-alias]", saved.Aliases)
	}
	if !saved.Pinned {
		t.Fatalf("Pinned = false, want true")
	}
	if saved.ChunkSizeRunes != 2000 || saved.ChunkOverlapRunes != 200 {
		t.Fatalf("chunk settings lost: %d / %d", saved.ChunkSizeRunes, saved.ChunkOverlapRunes)
	}
	if saved.DisableWatch == nil || !*saved.DisableWatch {
		t.Fatalf("DisableWatch lost: %v", saved.DisableWatch)
	}
	if saved.GitPollInterval != "0s" {
		t.Fatalf("GitPollInterval = %q, want 0s", saved.GitPollInterval)
	}
	if len(saved.IncludeExtensions) != 2 || saved.IncludeExtensions[0] != ".go" {
		t.Fatalf("IncludeExtensions lost: %v", saved.IncludeExtensions)
	}
	if saved.PDFOCR != "off" {
		t.Fatalf("PDFOCR = %q, want off", saved.PDFOCR)
	}
	if saved.Embedding == nil || saved.Embedding.Provider != "hashing" || saved.Embedding.Dimensions != 32 {
		t.Fatalf("Embedding lost: %+v", saved.Embedding)
	}

	// Explicit false overrides existing true without dropping other fields.
	reEnableWatch := false
	_, saved2, err := AddRepoToRegistry(cfgPath, RepoEntry{
		Path: repoDir,
		RepoSettings: RepoSettings{
			DisableWatch: &reEnableWatch,
		},
	})
	if err != nil {
		t.Fatalf("third AddRepoToRegistry: %v", err)
	}
	if saved2.DisableWatch == nil || *saved2.DisableWatch {
		t.Fatalf("expected DisableWatch=false, got %v", saved2.DisableWatch)
	}
	if saved2.ChunkSizeRunes != 2000 || saved2.GitPollInterval != "0s" {
		t.Fatalf("existing settings lost on toggle: %+v", saved2)
	}
}

func TestRegistryEmbeddingFailoverTOMLAndJSONRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo-a")
	repoB := filepath.Join(tmp, "repo-b")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}

	// Priority order is intentionally non-alphabetical (zeta before alpha) to prove
	// TOML save/reload does NOT sort base_urls.
	tomlSrc := `
[defaults.embedding]
provider = "openai_compat"
dimensions = 768
model = "nomic-embed"
base_urls = ["http://zeta.local:8089/v1", "http://alpha.local:8089/v1"]
failover_cooldown = "45s"
normalize = true

[[repos]]
name = "org/a"
path = "` + repoA + `"

[[repos]]
name = "org/b"
path = "` + repoB + `"
[repos.embedding]
provider = "openai_compat"
dimensions = 768
model = "nomic-embed"
base_url = "http://zeta.local:8089/v1"
normalize = true
`
	tomlPath := filepath.Join(tmp, "repos.toml")
	if err := os.WriteFile(tomlPath, []byte(tomlSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadRegistry(tomlPath)
	if err != nil {
		t.Fatalf("LoadRegistry TOML: %v", err)
	}
	wantURLs := []string{"http://zeta.local:8089/v1", "http://alpha.local:8089/v1"}
	if reg.Defaults.Embedding == nil || !reflect.DeepEqual(reg.Defaults.Embedding.BaseURLs, wantURLs) {
		t.Fatalf("Defaults.Embedding.BaseURLs = %v, want %v", reg.Defaults.Embedding, wantURLs)
	}
	if reg.Defaults.Embedding.FailoverCooldown != "45s" {
		t.Fatalf("Defaults.Embedding.FailoverCooldown = %q, want 45s", reg.Defaults.Embedding.FailoverCooldown)
	}

	// Save and reload TOML: priority order and cooldown must survive intact.
	savedPath := filepath.Join(tmp, "saved.toml")
	if err := SaveRegistry(savedPath, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	reg2, err := LoadRegistry(savedPath)
	if err != nil {
		t.Fatalf("LoadRegistry saved: %v", err)
	}
	if reg2.Defaults.Embedding == nil || !reflect.DeepEqual(reg2.Defaults.Embedding.BaseURLs, wantURLs) {
		t.Fatalf("round-trip BaseURLs = %v, want %v (must preserve priority order)", reg2.Defaults.Embedding, wantURLs)
	}
	if reg2.Defaults.Embedding.FailoverCooldown != "45s" {
		t.Fatalf("round-trip FailoverCooldown = %q, want 45s", reg2.Defaults.Embedding.FailoverCooldown)
	}

	resolved, _, _, err := ResolveRepoConfigs(reg2, savedPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved len = %d, want 2", len(resolved))
	}
	if !reflect.DeepEqual(resolved[0].Config.Embedding.EffectiveBaseURLs(), wantURLs) {
		t.Fatalf("repo[0] inherited EffectiveBaseURLs = %v, want %v", resolved[0].Config.Embedding.EffectiveBaseURLs(), wantURLs)
	}
	if resolved[0].Config.Embedding.EffectiveFailoverCooldown() != 45*time.Second {
		t.Fatalf("repo[0] inherited cooldown = %v, want 45s", resolved[0].Config.Embedding.EffectiveFailoverCooldown())
	}
	// Fingerprint of multi-URL repo[0] must equal single-URL repo[1] sharing primary URL.
	if resolved[0].Config.Embedding.Fingerprint() != resolved[1].Config.Embedding.Fingerprint() {
		t.Fatalf("fingerprint mismatch between base_urls and base_url: %q vs %q",
			resolved[0].Config.Embedding.Fingerprint(), resolved[1].Config.Embedding.Fingerprint())
	}

	// JSON decoding round-trip.
	jsonSrc := `{
		"defaults": {
			"embedding": {
				"provider": "openai_compat",
				"dimensions": 768,
				"model": "nomic-embed",
				"base_urls": ["http://zeta.local:8089/v1", "http://alpha.local:8089/v1"],
				"failover_cooldown": "20s",
				"normalize": true
			}
		},
		"repos": [{"name": "org/a", "path": "` + filepath.ToSlash(repoA) + `"}]
	}`
	jsonPath := filepath.Join(tmp, "repos.json")
	if err := os.WriteFile(jsonPath, []byte(jsonSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	regJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	if regJSON.Defaults.Embedding == nil || !reflect.DeepEqual(regJSON.Defaults.Embedding.BaseURLs, wantURLs) {
		t.Fatalf("JSON Defaults.Embedding.BaseURLs = %+v, want %v", regJSON.Defaults.Embedding, wantURLs)
	}
	if regJSON.Defaults.Embedding.FailoverCooldown != "20s" {
		t.Fatalf("JSON Defaults.Embedding.FailoverCooldown = %q, want 20s", regJSON.Defaults.Embedding.FailoverCooldown)
	}
}

func m3BoolPtr(v bool) *bool { return &v }

func m3MkRepoDir(t *testing.T, parts ...string) string {
	t.Helper()
	dir := filepath.Join(parts...)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	return dir
}

func TestRegistry_AutoDisablesWatchOnManagedMirrorsOnly(t *testing.T) {
	tmp := t.TempDir()
	regPath := filepath.Join(tmp, "repos.toml")

	mirrorPinned := m3MkRepoDir(t, tmp, "mirrors", "snissn__gomap")
	mirrorManagedCustom := m3MkRepoDir(t, tmp, "custom-mirrors", "tree-db__treedb")
	autoOutsideMirrors := m3MkRepoDir(t, tmp, "auto-clones", "acme__auto")
	localWorkspace := m3MkRepoDir(t, tmp, "workspace", "local-checkout")
	mirrorExplicitWatchOn := m3MkRepoDir(t, tmp, "mirrors", "acme__watched-mirror")

	t.Run("resolve_repo_configs_registry_dir_mirrors_vs_workspace", func(t *testing.T) {
		reg := RegistryConfig{
			Defaults: RepoSettings{
				GitPollInterval: "60s",
			},
			Repos: []RepoEntry{
				{
					Name:    "snissn/gomap",
					Path:    mirrorPinned,
					DataDir: filepath.Join(tmp, "data", "gomap-db"),
					Pinned:  true,
					// AutoManaged intentionally false (manual pinned mirror under <registry_dir>/mirrors/*).
				},
				{
					Name:        "acme/auto",
					Path:        autoOutsideMirrors,
					DataDir:     filepath.Join(tmp, "data", "auto-db"),
					AutoManaged: true,
				},
				{
					Name:    "user/local-checkout",
					Path:    localWorkspace,
					DataDir: filepath.Join(tmp, "data", "local-db"),
					Pinned:  true,
					RepoSettings: RepoSettings{
						GitPollInterval: "45s",
					},
				},
				{
					Name:        "acme/watched-mirror",
					Path:        mirrorExplicitWatchOn,
					DataDir:     filepath.Join(tmp, "data", "watched-mirror-db"),
					AutoManaged: true,
					RepoSettings: RepoSettings{
						DisableWatch: m3BoolPtr(false),
					},
				},
			},
		}

		resolved, _, _, err := ResolveRepoConfigs(reg, regPath)
		if err != nil {
			t.Fatalf("ResolveRepoConfigs: %v", err)
		}
		if len(resolved) != 4 {
			t.Fatalf("len(resolved) = %d, want 4", len(resolved))
		}

		if !resolved[0].Config.DisableWatch {
			t.Fatalf("repo under <registry_dir>/mirrors/* got DisableWatch=false, want true")
		}
		if resolved[0].GitPollIntervalExplicit {
			t.Fatalf("inherited git_poll_interval got GitPollIntervalExplicit=true, want false")
		}

		if !resolved[1].Config.DisableWatch {
			t.Fatalf("AutoManaged repo got DisableWatch=false, want true")
		}

		if resolved[2].Config.DisableWatch {
			t.Fatalf("local user workspace outside mirrors/ got DisableWatch=true, want false")
		}
		if !resolved[2].GitPollIntervalExplicit {
			t.Fatalf("per-repo git_poll_interval override got GitPollIntervalExplicit=false, want true")
		}

		if resolved[3].Config.DisableWatch {
			t.Fatalf("explicit per-repo disable_watch=false on mirror got DisableWatch=true, want false")
		}
	})

	t.Run("resolve_single_entry_managed_mirrors_dir_and_defaults_override", func(t *testing.T) {
		reg := RegistryConfig{
			ManagedMirrorsDir: filepath.Join(tmp, "custom-mirrors"),
		}
		mirrorResolved, err := ResolveSingleRepoEntry(reg, RepoEntry{
			Name:   "tree-db/treedb",
			Path:   mirrorManagedCustom,
			Pinned: true,
		})
		if err != nil {
			t.Fatalf("ResolveSingleRepoEntry(mirror): %v", err)
		}
		if !mirrorResolved.Config.DisableWatch {
			t.Fatalf("repo under ManagedMirrorsDir got DisableWatch=false, want true")
		}

		wsResolved, err := ResolveSingleRepoEntry(reg, RepoEntry{
			Name: "user/local-checkout",
			Path: localWorkspace,
		})
		if err != nil {
			t.Fatalf("ResolveSingleRepoEntry(workspace): %v", err)
		}
		if wsResolved.Config.DisableWatch {
			t.Fatalf("workspace outside ManagedMirrorsDir got DisableWatch=true, want false")
		}

		// Explicit reg.Defaults.DisableWatch = false must also preserve watching
		// because auto-disable applies only when BOTH entry and defaults are nil.
		regExplicitDefaultWatch := RegistryConfig{
			ManagedMirrorsDir: filepath.Join(tmp, "custom-mirrors"),
			Defaults: RepoSettings{
				DisableWatch: m3BoolPtr(false),
			},
		}
		defaultWatchResolved, err := ResolveSingleRepoEntry(regExplicitDefaultWatch, RepoEntry{
			Name:        "tree-db/treedb",
			Path:        mirrorManagedCustom,
			AutoManaged: true,
		})
		if err != nil {
			t.Fatalf("ResolveSingleRepoEntry(defaults disable_watch=false): %v", err)
		}
		if defaultWatchResolved.Config.DisableWatch {
			t.Fatalf("explicit defaults.disable_watch=false got DisableWatch=true, want false")
		}

		// Live ResolveSingleRepoEntryAt with registryPath and empty ManagedMirrorsDir
		// must also auto-disable fsnotify for repos under <registry_dir>/mirrors/*.
		liveAtResolved, err := ResolveSingleRepoEntryAt(RegistryConfig{}, RepoEntry{
			Name:   "snissn/gomap",
			Path:   mirrorPinned,
			Pinned: true,
		}, regPath)
		if err != nil {
			t.Fatalf("ResolveSingleRepoEntryAt(mirrorPinned): %v", err)
		}
		if !liveAtResolved.Config.DisableWatch {
			t.Fatalf("ResolveSingleRepoEntryAt(<registry_dir>/mirrors/*) got DisableWatch=false, want true")
		}
	})
}
