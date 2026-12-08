package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseGitHubRemoteURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"git@github.com:snissn/physics.git", "snissn/physics"},
		{"https://github.com/snissn/gomap.git", "snissn/gomap"},
		{"https://github.com/snissn/treedb-repo-mcp", "snissn/treedb-repo-mcp"},
	}
	for _, tc := range cases {
		got, err := ParseGitHubRemoteURL(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("ParseGitHubRemoteURL(%q) = %q, %v want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestClassifyRepoFileExcludesNumericAndBinary(t *testing.T) {
	cfg := Config{BotLogins: DefaultBotLogins()}
	include := []string{
		"README.md", "src/main.go", "proofs/Bell.lean", "paper/main.tex", "sim/run.py", "Makefile",
		"sklearn/metrics/_argkmin.pyx.tp", "scipy/linalg/cython_blas.pyx", "scipy/special/loops.c.src",
		"config/flipt.schema.cue", "go.mod", "ui/window.glade", "pkg/BUILD", "defs.bzl", "Comp.svelte",
	}
	for _, p := range include {
		if _, _, ok, reason := cfg.ClassifyRepoFile(p); !ok {
			t.Fatalf("expected %q included, skipped: %s", p, reason)
		}
	}
	exclude := []string{"results.json", "data.json.in", "scan.csv", "data.npz", "out.f64le", "paper.pdf", "plot.png", "run.log", "notes.md.bak-20250918"}
	for _, p := range exclude {
		if _, _, ok, _ := cfg.ClassifyRepoFile(p); ok {
			t.Fatalf("expected %q excluded by default", p)
		}
	}
	if !cfg.IsBotLogin("coderabbitai[bot]") || !cfg.IsBotLogin("chatgpt-codex-connector") || cfg.IsBotLogin("snissn") {
		t.Fatalf("bot login classification mismatch")
	}
}

func TestDefaultConfigEnablesGitPollAndValidatesArgs(t *testing.T) {
	cfg, err := DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	if cfg.GitPollInterval != 60*time.Second {
		t.Fatalf("expected default GitPollInterval=60s, got %s", cfg.GitPollInterval)
	}
	if err := cfg.ValidateGitPoll(); err != nil {
		t.Fatalf("ValidateGitPoll default: %v", err)
	}

	badCases := []Config{
		{GitPollInterval: -1 * time.Second},
		{GitPollInterval: time.Minute, GitRemote: "--upload-pack=evil"},
		{GitPollInterval: time.Minute, GitBranch: "-main"},
		{GitPollInterval: time.Minute, GitRemote: "origin extra"},
		{GitPollInterval: time.Minute, GitBranch: "main\nextra"},
		{GitPollInterval: time.Minute, GitRemote: "ext::sh"},
		{GitPollInterval: time.Minute, GitBranch: "main:refs/heads/other"},
		{GitPollInterval: time.Minute, GitBranch: "main\x00bad"},
	}
	for i, tc := range badCases {
		if err := tc.ValidateGitPoll(); err == nil {
			t.Fatalf("case %d (%+v): expected ValidateGitPoll error, got nil", i, tc)
		}
	}
}

func TestEmbeddingConfigValidationFingerprintAndOptionsMap(t *testing.T) {
	base := EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 768,
		BaseURL:    "http://127.0.0.1:8080/v1",
		Model:      "nomic-embed",
		Normalize:  true,
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("base.Validate(): %v", err)
	}
	if got := base.EffectiveEncodingFormat(); got != EncodingFormatFloat {
		t.Fatalf("default EffectiveEncodingFormat = %q, want %q", got, EncodingFormatFloat)
	}
	if got := base.EffectiveVectorMode(); got != VectorModeQuantizedRerank {
		t.Fatalf("default EffectiveVectorMode = %q, want %q", got, VectorModeQuantizedRerank)
	}

	opts := base.OptionsMap()
	if opts["batch_size"] != "128" {
		t.Fatalf("default openai_compat batch_size = %q, want 128", opts["batch_size"])
	}
	if _, exists := opts["encoding_format"]; exists {
		t.Fatalf("expected encoding_format omitted by default, got %q", opts["encoding_format"])
	}

	withBase64Exact := base
	withBase64Exact.EncodingFormat = EncodingFormatBase64
	withBase64Exact.VectorMode = VectorModeExact
	withBase64Exact.BatchSize = 64
	if err := withBase64Exact.Validate(); err != nil {
		t.Fatalf("withBase64Exact.Validate(): %v", err)
	}
	if withBase64Exact.Fingerprint() != base.Fingerprint() {
		t.Fatalf("EncodingFormat/VectorMode must not change Fingerprint(): got %q vs %q", withBase64Exact.Fingerprint(), base.Fingerprint())
	}
	opts64 := withBase64Exact.OptionsMap()
	if opts64["encoding_format"] != EncodingFormatBase64 {
		t.Fatalf("expected encoding_format=base64 in OptionsMap, got %+v", opts64)
	}
	if opts64["batch_size"] != "64" {
		t.Fatalf("expected explicit batch_size=64, got %q", opts64["batch_size"])
	}

	withFloat := base
	withFloat.ExtraOptions = map[string]string{"encoding_format": EncodingFormatBase64}
	withFloat.EncodingFormat = EncodingFormatFloat
	if err := withFloat.Validate(); err != nil {
		t.Fatalf("withFloat.Validate(): %v", err)
	}
	if _, exists := withFloat.OptionsMap()["encoding_format"]; exists {
		t.Fatalf("expected explicit float encoding_format to override ExtraOptions, got %+v", withFloat.OptionsMap())
	}

	badEncoding := base
	badEncoding.EncodingFormat = "protobuf"
	if err := badEncoding.Validate(); err == nil {
		t.Fatalf("expected error for unsupported encoding_format")
	}

	badVectorMode := base
	badVectorMode.VectorMode = "quantized_only"
	if err := badVectorMode.Validate(); err == nil {
		t.Fatalf("expected error for unsupported vector_mode")
	}

	badMaxTokens := base
	badMaxTokens.MaxContextTokens = -1
	if err := badMaxTokens.Validate(); err == nil {
		t.Fatalf("expected error for negative max_context_tokens")
	}

	withContext := base
	withContext.MaxContextTokens = 512
	if err := withContext.Validate(); err != nil {
		t.Fatalf("withContext.Validate(): %v", err)
	}
	if withContext.Fingerprint() != base.Fingerprint() {
		t.Fatalf("MaxContextTokens must not change Fingerprint(): got %q vs %q", withContext.Fingerprint(), base.Fingerprint())
	}
	if got := withContext.OptionsMap()["max_context_tokens"]; got != "512" {
		t.Fatalf("expected max_context_tokens=512 in OptionsMap, got %q", got)
	}

	withPrefix := base
	withPrefix.QueryPrefix = "Represent this sentence for searching relevant passages: "
	if withPrefix.Fingerprint() == base.Fingerprint() {
		t.Fatalf("QueryPrefix must change Fingerprint(): got identical %q", withPrefix.Fingerprint())
	}
	// Trailing space in QueryPrefix must be significant.
	withPrefixNoSpace := base
	withPrefixNoSpace.QueryPrefix = "Represent this sentence for searching relevant passages:"
	if withPrefix.Fingerprint() == withPrefixNoSpace.Fingerprint() {
		t.Fatalf("QueryPrefix trailing space must be preserved in Fingerprint()")
	}

	hashBase := EmbeddingConfig{Provider: "hashing", Dimensions: 32}
	hashPrefix := EmbeddingConfig{Provider: "hashing", Dimensions: 32, QueryPrefix: "query: "}
	if hashBase.Fingerprint() == hashPrefix.Fingerprint() {
		t.Fatalf("hashing QueryPrefix must change Fingerprint()")
	}

	cfg := Config{ChunkSizeRunes: 1200, ChunkOverlapRunes: 120}
	if got := cfg.ChunkConfigFingerprint(); got != "v2|start|snap:1200:120" {
		t.Fatalf("ChunkConfigFingerprint() = %q, want %q", got, "v2|start|snap:1200:120")
	}
}

func TestSourceKindAutoDetectAndPDFClassification(t *testing.T) {
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	corpusDir := t.TempDir()

	gitCfg, err := DefaultConfig(gitDir)
	if err != nil {
		t.Fatalf("DefaultConfig(gitDir): %v", err)
	}
	if got := gitCfg.ResolvedSourceKind(); got != SourceKindGitRepo {
		t.Fatalf("gitDir ResolvedSourceKind = %q, want %q", got, SourceKindGitRepo)
	}
	if gitCfg.IsCorpus() {
		t.Fatalf("expected gitDir IsCorpus=false")
	}
	if gitCfg.EffectiveIndexPDFs() {
		t.Fatalf("expected gitDir EffectiveIndexPDFs=false by default")
	}
	if _, _, ok, reason := gitCfg.ClassifyRepoFile("papers/test.pdf"); ok || reason != "excluded_default" {
		t.Fatalf("expected gitDir to exclude .pdf by default, got ok=%v reason=%q", ok, reason)
	}
	if got := gitCfg.ChunkConfigFingerprint(); got != "v2|start|snap:3000:300" {
		t.Fatalf("gitDir ChunkConfigFingerprint = %q, want byte-identical v2|start|snap:3000:300", got)
	}
	if gitCfg.EffectiveMaxDocBytes() != DefaultMaxDocBytes {
		t.Fatalf("EffectiveMaxDocBytes = %d, want %d", gitCfg.EffectiveMaxDocBytes(), DefaultMaxDocBytes)
	}
	if gitCfg.EffectivePDFMaxPages() != DefaultPDFMaxPages || gitCfg.EffectivePDFMaxExtractedBytes() != DefaultPDFMaxExtractedBytes {
		t.Fatalf("unexpected default PDF limits: pages=%d bytes=%d", gitCfg.EffectivePDFMaxPages(), gitCfg.EffectivePDFMaxExtractedBytes())
	}
	if gitCfg.EffectivePDFChunkSizeRunes() != DefaultPDFChunkSizeRunes || gitCfg.EffectivePDFChunkOverlapRunes() != DefaultPDFChunkOverlapRunes {
		t.Fatalf("unexpected default PDF chunk sizing: %d/%d", gitCfg.EffectivePDFChunkSizeRunes(), gitCfg.EffectivePDFChunkOverlapRunes())
	}
	if DefaultPDFChunkSizeRunes != 1500 || DefaultPDFChunkOverlapRunes != 220 {
		t.Fatalf("locked PDF chunk defaults drifted: got %d/%d, want 1500/220", DefaultPDFChunkSizeRunes, DefaultPDFChunkOverlapRunes)
	}
	if gitCfg.ChunkSizeRunes != 3000 || gitCfg.ChunkOverlapRunes != 300 {
		t.Fatalf("git repo code chunk defaults must remain 3000/300, got %d/%d", gitCfg.ChunkSizeRunes, gitCfg.ChunkOverlapRunes)
	}

	// Forcing IndexPDFs=true on a git repo enables .pdf and appends PDF chunk sizing to fingerprint.
	gitCfg.SetIndexPDFs(true)
	if !gitCfg.EffectiveIndexPDFs() {
		t.Fatalf("expected EffectiveIndexPDFs=true after SetIndexPDFs(true)")
	}
	if ext, lang, ok, reason := gitCfg.ClassifyRepoFile("papers/test.pdf"); !ok || ext != "pdf" || lang != "pdf" || reason != "" {
		t.Fatalf("expected .pdf included when IndexPDFs=true, got ext=%q lang=%q ok=%v reason=%q", ext, lang, ok, reason)
	}
	if got := gitCfg.ChunkConfigFingerprint(); got != "v2|start|snap:3000:300|pdf:v3:1500:220" {
		t.Fatalf("PDF-enabled ChunkConfigFingerprint = %q, want v2|start|snap:3000:300|pdf:v3:1500:220", got)
	}

	// Non-git corpus dir auto-detects "corpus" and enables PDFs by default.
	corpusCfg, err := DefaultConfig(corpusDir)
	if err != nil {
		t.Fatalf("DefaultConfig(corpusDir): %v", err)
	}
	if got := corpusCfg.ResolvedSourceKind(); got != SourceKindCorpus {
		t.Fatalf("corpusDir ResolvedSourceKind = %q, want %q", got, SourceKindCorpus)
	}
	if !corpusCfg.IsCorpus() {
		t.Fatalf("expected corpusDir IsCorpus=true")
	}
	if !corpusCfg.EffectiveIndexPDFs() {
		t.Fatalf("expected corpusDir EffectiveIndexPDFs=true by default")
	}
	if ext, lang, ok, _ := corpusCfg.ClassifyRepoFile("manual.PDF"); !ok || ext != "pdf" || lang != "pdf" {
		t.Fatalf("expected corpusDir to include manual.PDF, got ext=%q lang=%q ok=%v", ext, lang, ok)
	}
	// Temp download and office lock files must always be ignored.
	for _, tempPath := range []string{"report.pdf.crdownload", "file.download", "draft.tmp", "~$budget.docx", "dir/~$notes.pdf"} {
		if _, _, ok, reason := corpusCfg.ClassifyRepoFile(tempPath); ok || reason != "temp_or_lock" {
			t.Fatalf("expected %q ignored as temp_or_lock, got ok=%v reason=%q", tempPath, ok, reason)
		}
	}
	// Explicit IndexPDFs=false override on a corpus disables PDF indexing and restores git fingerprint parity.
	corpusCfg.SetIndexPDFs(false)
	if corpusCfg.EffectiveIndexPDFs() {
		t.Fatalf("expected EffectiveIndexPDFs=false after SetIndexPDFs(false)")
	}
	if _, _, ok, _ := corpusCfg.ClassifyRepoFile("manual.pdf"); ok {
		t.Fatalf("expected manual.pdf excluded when SetIndexPDFs(false)")
	}
	if got := corpusCfg.ChunkConfigFingerprint(); got != "v2|start|snap:3000:300" {
		t.Fatalf("ChunkConfigFingerprint with IndexPDFs=false = %q, want v2|start|snap:3000:300", got)
	}

	// Explicit SourceKind alias "git" normalizes to "git_repo"; bogus fails validation.
	norm, err := NormalizeSourceKind("git")
	if err != nil || norm != SourceKindGitRepo {
		t.Fatalf("NormalizeSourceKind(git) = %q, %v; want %q", norm, err, SourceKindGitRepo)
	}
	if err := (Config{SourceKind: "invalid_kind"}).ValidateSourceKind(); err == nil {
		t.Fatalf("expected ValidateSourceKind error for invalid_kind")
	}
}

func TestPDFOCRConfigAndRegistrySettings(t *testing.T) {
	corpusDir := t.TempDir()
	cfg, err := DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EffectivePDFOCR() != "auto" {
		t.Fatalf("default EffectivePDFOCR = %q, want auto", cfg.EffectivePDFOCR())
	}
	if cfg.EffectivePDFOCRConcurrency() != DefaultPDFOCRConcurrency || cfg.EffectivePDFOCRConcurrency() != 2 {
		t.Fatalf("default EffectivePDFOCRConcurrency = %d, want 2", cfg.EffectivePDFOCRConcurrency())
	}
	if cfg.EffectivePDFOCRMaxPages() != DefaultPDFOCRMaxPages || cfg.EffectivePDFOCRMaxPages() != 200 {
		t.Fatalf("default EffectivePDFOCRMaxPages = %d, want 200", cfg.EffectivePDFOCRMaxPages())
	}
	if cfg.EffectivePDFOCRTimeout() != DefaultPDFOCRTimeout || cfg.EffectivePDFOCRTimeout() != 60*time.Second {
		t.Fatalf("default EffectivePDFOCRTimeout = %v, want 60s", cfg.EffectivePDFOCRTimeout())
	}

	// Setting PDFOCRCmd without explicit PDFOCR selects "cmd" automatically
	// and changes PDFExtractConfigFingerprint without affecting code files.
	baseFP := cfg.PDFExtractConfigFingerprint()
	cfg.PDFOCRCmd = "my-ocr --img {image}"
	if cfg.EffectivePDFOCR() != "cmd" {
		t.Fatalf("EffectivePDFOCR with PDFOCRCmd = %q, want cmd", cfg.EffectivePDFOCR())
	}
	cmdFP := cfg.PDFExtractConfigFingerprint()
	if cmdFP == baseFP {
		t.Fatalf("PDFExtractConfigFingerprint must change when PDFOCRCmd changes: %q", cmdFP)
	}
	cfg.PDFOCRMaxPages = 50
	if cfg.PDFExtractConfigFingerprint() == cmdFP {
		t.Fatalf("PDFExtractConfigFingerprint must change when PDFOCRMaxPages changes")
	}
	maxPagesFP := cfg.PDFExtractConfigFingerprint()
	cfg.PDFOCRConcurrency = 4
	if cfg.PDFExtractConfigFingerprint() == maxPagesFP {
		t.Fatalf("PDFExtractConfigFingerprint must change when PDFOCRConcurrency changes")
	}

	// Registry TOML round-trip preserves all PDF OCR settings.
	regPath := filepath.Join(t.TempDir(), "repos.toml")
	entry := RepoEntry{
		Name: "docs",
		Path: corpusDir,
		RepoSettings: RepoSettings{
			PDFOCR:            "cmd",
			PDFOCRCmd:         "custom-ocr {image}",
			PDFOCRConcurrency: 3,
			PDFOCRMaxPages:    120,
			PDFOCRTimeout:     "45s",
		},
	}
	if _, _, err := AddRepoToRegistry(regPath, entry); err != nil {
		t.Fatalf("AddRepoToRegistry: %v", err)
	}
	loaded, err := LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	resolved, _, _, err := ResolveRepoConfigs(loaded, regPath)
	if err != nil || len(resolved) != 1 {
		t.Fatalf("ResolveRepoConfigs: err=%v len=%d", err, len(resolved))
	}
	rc := resolved[0].Config
	if rc.EffectivePDFOCR() != "cmd" || rc.EffectivePDFOCRCmd() != "custom-ocr {image}" ||
		rc.EffectivePDFOCRConcurrency() != 3 || rc.EffectivePDFOCRMaxPages() != 120 ||
		rc.EffectivePDFOCRTimeout() != 45*time.Second {
		t.Fatalf("unexpected resolved PDF OCR config: %+v", rc)
	}

	// ValidatePDFOCR rejects invalid modes, cmd mismatches, and negative bounds.
	badCases := []struct {
		name string
		cfg  Config
	}{
		{"bogus_mode", Config{PDFOCR: "bogus"}},
		{"cmd_without_cmd_string", Config{PDFOCR: "cmd"}},
		{"off_with_cmd", Config{PDFOCR: "off", PDFOCRCmd: "my-ocr {image}"}},
		{"auto_with_cmd", Config{PDFOCR: "auto", PDFOCRCmd: "my-ocr {image}"}},
		{"all_with_cmd", Config{PDFOCR: "all", PDFOCRCmd: "my-ocr {image}"}},
		{"neg_concurrency", Config{PDFOCRConcurrency: -1}},
		{"neg_max_pages", Config{PDFOCRMaxPages: -5}},
		{"neg_timeout", Config{PDFOCRTimeout: -1 * time.Second}},
	}
	for _, tc := range badCases {
		if err := tc.cfg.ValidatePDFOCR(); err == nil {
			t.Fatalf("ValidatePDFOCR(%s) expected error, got nil", tc.name)
		}
	}
	// Valid combinations pass ValidatePDFOCR.
	for _, okCfg := range []Config{
		{},
		{PDFOCR: "auto"},
		{PDFOCR: "all"},
		{PDFOCR: "off"},
		{PDFOCR: "cmd", PDFOCRCmd: "my-ocr {image}"},
		{PDFOCRCmd: "my-ocr {image}"},
	} {
		if err := okCfg.ValidatePDFOCR(); err != nil {
			t.Fatalf("ValidatePDFOCR(%+v) unexpected error: %v", okCfg, err)
		}
	}
}

func TestRichDocConfigDefaultsOverridesAndClassification(t *testing.T) {
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	corpusDir := t.TempDir()

	gitCfg, err := DefaultConfig(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	if gitCfg.EffectiveIndexRichDocs() {
		t.Fatalf("expected git_repo EffectiveIndexRichDocs=false by default")
	}
	baseFP := gitCfg.ChunkConfigFingerprint()
	baseRichFP := gitCfg.RichDocExtractConfigFingerprint()
	if !strings.HasPrefix(baseRichFP, "richdoc:v2:") {
		t.Fatalf("RichDocExtractConfigFingerprint = %q, want richdoc:v2:* prefix", baseRichFP)
	}
	// Changing page/byte/chunk settings updates RichDocExtractConfigFingerprint without touching ChunkConfigFingerprint.
	cfgPages := gitCfg
	cfgPages.PDFMaxPages = 100
	if cfgPages.RichDocExtractConfigFingerprint() == baseRichFP || cfgPages.ChunkConfigFingerprint() != baseFP {
		t.Fatalf("PDFMaxPages should change RichDocExtractConfigFingerprint only")
	}
	cfgBytes := gitCfg
	cfgBytes.PDFMaxExtractedBytes = 1 << 20
	if cfgBytes.RichDocExtractConfigFingerprint() == baseRichFP || cfgBytes.ChunkConfigFingerprint() != baseFP {
		t.Fatalf("PDFMaxExtractedBytes should change RichDocExtractConfigFingerprint only")
	}
	cfgChunk := gitCfg
	cfgChunk.PDFChunkSizeRunes = 900
	if cfgChunk.RichDocExtractConfigFingerprint() == baseRichFP || cfgChunk.ChunkConfigFingerprint() != baseFP {
		t.Fatalf("PDFChunkSizeRunes should change RichDocExtractConfigFingerprint only")
	}
	cfgOverlap := gitCfg
	cfgOverlap.PDFChunkOverlapRunes = 100
	if cfgOverlap.RichDocExtractConfigFingerprint() == baseRichFP || cfgOverlap.ChunkConfigFingerprint() != baseFP {
		t.Fatalf("PDFChunkOverlapRunes should change RichDocExtractConfigFingerprint only")
	}
	for _, p := range []string{"a.docx", "b.xlsx", "c.pptx", "d.epub"} {
		if _, _, ok, _ := gitCfg.ClassifyRepoFile(p); ok {
			t.Fatalf("expected %s excluded when EffectiveIndexRichDocs=false", p)
		}
	}
	if ext, lang, ok, _ := gitCfg.ClassifyRepoFile("index.html"); !ok || ext != "html" || lang != "html" {
		t.Fatalf("expected index.html always included as html, got ext=%q lang=%q ok=%v", ext, lang, ok)
	}

	// Enabling IndexRichDocs on git_repo enables rich doc extensions WITHOUT changing ChunkConfigFingerprint!
	gitCfg.SetIndexRichDocs(true)
	if !gitCfg.EffectiveIndexRichDocs() {
		t.Fatalf("expected EffectiveIndexRichDocs=true after SetIndexRichDocs(true)")
	}
	if got := gitCfg.ChunkConfigFingerprint(); got != baseFP {
		t.Fatalf("ChunkConfigFingerprint MUST NOT change when toggling IndexRichDocs: base=%q got=%q", baseFP, got)
	}
	for rel, wantLang := range map[string]string{
		"docs/spec.docx":  "docx",
		"data/sheet.xlsx": "xlsx",
		"deck/talk.pptx":  "pptx",
		"books/book.epub": "epub",
		"web/page.htm":    "html",
	} {
		_, lang, ok, reason := gitCfg.ClassifyRepoFile(rel)
		if !ok || lang != wantLang {
			t.Fatalf("ClassifyRepoFile(%q) = lang=%q ok=%v reason=%q, want lang=%q ok=true", rel, lang, ok, reason, wantLang)
		}
	}

	// ExcludeExtensions MUST take precedence over IndexRichDocs=true.
	gitCfg.ExcludeExtensions = []string{".docx", "pptx"}
	if _, _, ok, reason := gitCfg.ClassifyRepoFile("docs/spec.docx"); ok || reason != "excluded_ext" {
		t.Fatalf("expected .docx excluded by ExcludeExtensions, got ok=%v reason=%q", ok, reason)
	}
	if _, _, ok, reason := gitCfg.ClassifyRepoFile("deck/talk.pptx"); ok || reason != "excluded_ext" {
		t.Fatalf("expected .pptx excluded by ExcludeExtensions, got ok=%v reason=%q", ok, reason)
	}

	// Corpus defaults EffectiveIndexRichDocs=true and allows explicit override to false.
	corpusCfg, err := DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	if !corpusCfg.EffectiveIndexRichDocs() {
		t.Fatalf("expected corpus EffectiveIndexRichDocs=true by default")
	}
	corpusCfg.SetIndexRichDocs(false)
	if corpusCfg.EffectiveIndexRichDocs() {
		t.Fatalf("expected corpus EffectiveIndexRichDocs=false after SetIndexRichDocs(false)")
	}
	if _, _, ok, _ := corpusCfg.ClassifyRepoFile("spec.docx"); ok {
		t.Fatalf("expected spec.docx excluded after SetIndexRichDocs(false)")
	}
}

func TestEmbeddingConfigBaseURLsFailoverCooldownAndFingerprintStability(t *testing.T) {
	single := EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 768,
		BaseURL:    "http://192.168.0.171:8089/v1",
		Model:      "nomic-embed",
		Normalize:  true,
	}
	multiOnly := EmbeddingConfig{
		Provider:         "openai_compat",
		Dimensions:       768,
		BaseURLs:         []string{" http://192.168.0.171:8089/v1 ", "http://192.168.0.185:8089/v1", "http://192.168.0.171:8089/v1", "  "},
		FailoverCooldown: "45s",
		Model:            "nomic-embed",
		Normalize:        true,
	}
	mixed := EmbeddingConfig{
		Provider:         "openai_compat",
		Dimensions:       768,
		BaseURL:          "http://192.168.0.171:8089/v1",
		BaseURLs:         []string{"http://192.168.0.185:8089/v1", "http://192.168.0.111:8089/v1"},
		FailoverCooldown: "15s",
		Model:            "nomic-embed",
		Normalize:        true,
	}

	if err := multiOnly.Validate(); err != nil {
		t.Fatalf("multiOnly.Validate(): %v", err)
	}
	if err := mixed.Validate(); err != nil {
		t.Fatalf("mixed.Validate(): %v", err)
	}

	wantMulti := []string{"http://192.168.0.171:8089/v1", "http://192.168.0.185:8089/v1"}
	if got := multiOnly.EffectiveBaseURLs(); !reflect.DeepEqual(got, wantMulti) {
		t.Fatalf("multiOnly.EffectiveBaseURLs() = %v, want %v", got, wantMulti)
	}
	wantMixed := []string{"http://192.168.0.171:8089/v1", "http://192.168.0.185:8089/v1", "http://192.168.0.111:8089/v1"}
	if got := mixed.EffectiveBaseURLs(); !reflect.DeepEqual(got, wantMixed) {
		t.Fatalf("mixed.EffectiveBaseURLs() = %v, want %v", got, wantMixed)
	}
	if got := (EmbeddingConfig{}).EffectiveBaseURLs(); got != nil {
		t.Fatalf("empty EffectiveBaseURLs() = %v, want nil", got)
	}

	// Fingerprint MUST be identical between single base_url and multi base_urls sharing the same primary.
	if single.Fingerprint() != multiOnly.Fingerprint() {
		t.Fatalf("Fingerprint drifted between base_url and base_urls: %q vs %q", single.Fingerprint(), multiOnly.Fingerprint())
	}
	if single.Fingerprint() != mixed.Fingerprint() {
		t.Fatalf("Fingerprint drifted between base_url and base_url+base_urls: %q vs %q", single.Fingerprint(), mixed.Fingerprint())
	}

	// OptionsMap falls back to EffectiveBaseURLs()[0] when BaseURL is empty.
	opts := multiOnly.OptionsMap()
	if opts["base_url"] != "http://192.168.0.171:8089/v1" {
		t.Fatalf("multiOnly.OptionsMap()[base_url] = %q, want primary URL", opts["base_url"])
	}
	opts2 := multiOnly.OptionsMapForBaseURL("http://192.168.0.185:8089/v1")
	if opts2["base_url"] != "http://192.168.0.185:8089/v1" {
		t.Fatalf("OptionsMapForBaseURL() = %q, want fallback URL", opts2["base_url"])
	}
	if opts["base_url"] != "http://192.168.0.171:8089/v1" {
		t.Fatalf("OptionsMapForBaseURL mutated base OptionsMap")
	}

	// FailoverCooldown parsing & validation.
	if got := single.EffectiveFailoverCooldown(); got != DefaultEmbedFailoverCooldown {
		t.Fatalf("default EffectiveFailoverCooldown = %v, want %v", got, DefaultEmbedFailoverCooldown)
	}
	if got := multiOnly.EffectiveFailoverCooldown(); got != 45*time.Second {
		t.Fatalf("explicit EffectiveFailoverCooldown = %v, want 45s", got)
	}
	zeroCD := single
	zeroCD.FailoverCooldown = "0s"
	if err := zeroCD.Validate(); err != nil {
		t.Fatalf("zero failover_cooldown should be valid: %v", err)
	}
	if got := zeroCD.EffectiveFailoverCooldown(); got != 0 {
		t.Fatalf("zero EffectiveFailoverCooldown = %v, want 0", got)
	}
	badCD := single
	badCD.FailoverCooldown = "not-a-duration"
	if err := badCD.Validate(); err == nil {
		t.Fatalf("expected Validate error for invalid failover_cooldown")
	}
	if got := badCD.EffectiveFailoverCooldown(); got != DefaultEmbedFailoverCooldown {
		t.Fatalf("invalid EffectiveFailoverCooldown = %v, want default %v", got, DefaultEmbedFailoverCooldown)
	}
	negCD := single
	negCD.FailoverCooldown = "-5s"
	if err := negCD.Validate(); err == nil {
		t.Fatalf("expected Validate error for negative failover_cooldown")
	}
	if got := negCD.EffectiveFailoverCooldown(); got != DefaultEmbedFailoverCooldown {
		t.Fatalf("negative EffectiveFailoverCooldown = %v, want default %v", got, DefaultEmbedFailoverCooldown)
	}

	// Preset resolution must NOT inject DefaultBaseURL ahead of explicit BaseURLs.
	presetCfg := EmbeddingConfig{
		Preset:   DefaultEmbedPreset,
		BaseURLs: []string{"http://primary.local:8089/v1", "http://fallback.local:8089/v1"},
	}
	if err := ApplyEmbedPreset(&presetCfg, presetCfg.Preset); err != nil {
		t.Fatalf("ApplyEmbedPreset: %v", err)
	}
	if presetCfg.BaseURL != "" {
		t.Fatalf("ApplyEmbedPreset overwrote empty BaseURL with %q when BaseURLs was set", presetCfg.BaseURL)
	}
	if got := presetCfg.EffectiveBaseURLs(); !reflect.DeepEqual(got, []string{"http://primary.local:8089/v1", "http://fallback.local:8089/v1"}) {
		t.Fatalf("preset EffectiveBaseURLs = %v", got)
	}
}
