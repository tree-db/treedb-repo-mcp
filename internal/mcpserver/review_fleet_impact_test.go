package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type fleetUnavailableCtrl struct{}

func (fleetUnavailableCtrl) Status() daemon.StatusReport { return daemon.StatusReport{} }

func (fleetUnavailableCtrl) TriggerSync(context.Context, bool, bool, bool) (daemon.SyncResult, error) {
	return daemon.SyncResult{}, nil
}

func (fleetUnavailableCtrl) Engine() *search.Engine { return nil }

func fleetWriteFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fleetRunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var env []string
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		switch strings.ToUpper(kv[:eq]) {
		case "GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_COMMON_DIR",
			"GIT_SUPER_PREFIX",
			"GIT_PREFIX",
			"GIT_NAMESPACE",
			"GIT_CONFIG",
			"GIT_CONFIG_PARAMETERS",
			"GIT_CONFIG_COUNT",
			"GIT_TERMINAL_PROMPT":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func fleetOpenAndSync(t *testing.T, repoDir string) *store.Store {
	t.Helper()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.GitPollInterval = 0
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo(%s): %v", repoDir, err)
	}
	return st
}

func TestHandleReviewContext_FleetImpactCrossRepo(t *testing.T) {
	tmp := t.TempDir()

	// Repo A: exported public API FormatQuote changes signature; unexported helperScale changes body.
	repoA := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoA, "init", "-b", "main")
	fleetWriteFile(t, repoA, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoA, "quote.go", `package provider

func FormatQuote(amount int) string {
	return formatRaw(helperScale(amount))
}

func helperScale(n int) int {
	return n * 10
}

func formatRaw(v int) string {
	return ""
}

func SelfCaller() string {
	return FormatQuote(1)
}
`)
	fleetRunGit(t, repoA, "add", ".")
	fleetRunGit(t, repoA, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoA, "rev-parse", "HEAD")

	fleetWriteFile(t, repoA, "quote.go", `package provider

func FormatQuote(amount int, currency string) string {
	return formatRaw(helperScale(amount)) + currency
}

func helperScale(n int) int {
	return n * 100
}

func formatRaw(v int) string {
	return ""
}

func SelfCaller() string {
	return FormatQuote(1, "USD")
}
`)
	fleetRunGit(t, repoA, "add", ".")
	fleetRunGit(t, repoA, "commit", "-m", "change public api signature")
	headSHA := fleetRunGit(t, repoA, "rev-parse", "HEAD")

	// Repo B: calls provider.FormatQuote and also calls a function named helperScale.
	repoB := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoB, "go.mod", "module example.com/consumer\n\ngo 1.24\n")
	fleetWriteFile(t, repoB, "invoice.go", `package consumer

import "example.com/provider"

func RenderInvoice() string {
	_ = helperScale(2)
	return provider.FormatQuote(42)
}

func helperScale(n int) int {
	return n
}
`)

	// Repo C: registered sibling whose engine is temporarily unavailable (reopen pending).
	repoC := filepath.Join(tmp, "reopening")
	if err := os.MkdirAll(repoC, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoC, "noop.go", "package reopening\n")

	stA := fleetOpenAndSync(t, repoA)
	stB := fleetOpenAndSync(t, repoB)
	stC := fleetOpenAndSync(t, repoC)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stA},
		{Name: "snissn/consumer", Store: stB},
		{Name: "snissn/reopening", Store: stC, Ctrl: fleetUnavailableCtrl{}},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	type wireFleetHit struct {
		Repo             string `json:"repo"`
		Path             string `json:"path"`
		Line             int    `json:"line"`
		CallerName       string `json:"caller_name"`
		TargetSymbol     string `json:"target_symbol"`
		TargetSigChanged bool   `json:"target_sig_changed"`
	}
	type wireFleetSummary struct {
		Hits      []wireFleetHit `json:"hits"`
		Notes     []string       `json:"notes"`
		Truncated bool           `json:"truncated"`
	}
	type wireResp struct {
		ChangedSymbols []search.ChangedSymbolDelta `json:"changed_symbols"`
		FleetImpact    *wireFleetSummary           `json:"fleet_impact"`
	}

	// 1. Multi-repo default (include_fleet_impact omitted -> true): reports consumer hit & skips unavailable sibling.
	start := time.Now()
	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	elapsed := time.Since(start)
	if isErr {
		t.Fatalf("multi-repo review_context failed: %s", txt)
	}
	t.Logf("multi-repo review_context elapsed: %v", elapsed)

	var got wireResp
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal review_context: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact in multi-repo review_context response, got: %s", txt)
	}
	var foundConsumer bool
	for _, h := range got.FleetImpact.Hits {
		if h.Repo == "snissn/provider" {
			t.Fatalf("self repo must be excluded from fleet_impact hits: %+v", got.FleetImpact.Hits)
		}
		if h.TargetSymbol == "helperScale" {
			t.Fatalf("non-public symbol helperScale must not appear in fleet_impact hits: %+v", got.FleetImpact.Hits)
		}
		if h.Repo == "snissn/consumer" &&
			h.Path == "invoice.go" &&
			h.CallerName == "RenderInvoice" &&
			h.TargetSymbol == "FormatQuote" &&
			h.TargetSigChanged &&
			h.Line > 0 {
			foundConsumer = true
		}
	}
	if !foundConsumer {
		t.Fatalf("expected consumer hit for RenderInvoice -> FormatQuote (sig changed), got: %+v", got.FleetImpact)
	}
	var foundSkipNote bool
	for _, n := range got.FleetImpact.Notes {
		if strings.Contains(n, "snissn/reopening") {
			foundSkipNote = true
		}
	}
	if !foundSkipNote {
		t.Fatalf("expected compact skip note for unavailable sibling snissn/reopening, got notes=%v", got.FleetImpact.Notes)
	}

	// 2. include_fleet_impact=false omits fleet_impact.
	txtOff, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":                 "snissn/provider",
		"base_ref":             baseSHA,
		"ref":                  headSHA,
		"include_fleet_impact": false,
	})
	if isErr {
		t.Fatalf("include_fleet_impact=false failed: %s", txtOff)
	}
	if strings.Contains(txtOff, `"fleet_impact"`) {
		t.Fatalf("expected fleet_impact omitted when include_fleet_impact=false, got: %s", txtOff)
	}

	// 3. Invalid include_fleet_impact returns error.
	if _, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":                 "snissn/provider",
		"base_ref":             baseSHA,
		"ref":                  headSHA,
		"include_fleet_impact": "yes",
	}); !isErr {
		t.Fatalf("expected error for non-boolean include_fleet_impact")
	}

	// 4. Single-repo mode is a complete no-op (fleet_impact omitted).
	singleSrv := New(stA, nil)
	txtSingle, isErr := callToolJSON(t, singleSrv, "review_context", map[string]any{
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("single-repo review_context failed: %s", txtSingle)
	}
	if strings.Contains(txtSingle, `"fleet_impact"`) {
		t.Fatalf("expected single-repo mode to omit fleet_impact, got: %s", txtSingle)
	}
}

func TestHandleReviewContext_FleetImpactCapsAndPriority(t *testing.T) {
	// Verify symbol selection prioritizes removed & signature_changed, ignores non-public, deduplicates, and caps at 10.
	var changed []search.ChangedSymbolDelta
	for i := 0; i < 6; i++ {
		changed = append(changed, search.ChangedSymbolDelta{
			Name:        fmt.Sprintf("Mod%d", i),
			Path:        "a.go",
			ChangeKind:  "modified",
			IsPublicAPI: true,
		})
	}
	changed = append(changed,
		search.ChangedSymbolDelta{Name: "privFn", Path: "a.go", ChangeKind: "removed", SignatureChanged: true, IsPublicAPI: false},
		search.ChangedSymbolDelta{Name: "SigOne", Path: "a.go", ChangeKind: "modified", SignatureChanged: true, IsPublicAPI: true},
		search.ChangedSymbolDelta{Name: "SigTwo", Path: "a.go", ChangeKind: "modified", SignatureChanged: true, IsPublicAPI: true},
		search.ChangedSymbolDelta{Name: "RemOne", Path: "a.go", ChangeKind: "removed", IsPublicAPI: true},
		search.ChangedSymbolDelta{Name: "RemOne", Path: "a.go", ChangeKind: "removed", IsPublicAPI: true},
		search.ChangedSymbolDelta{Name: "SigThree", Path: "a.go", ChangeKind: "modified", SignatureChanged: true, IsPublicAPI: true},
		search.ChangedSymbolDelta{Name: "SigFour", Path: "a.go", ChangeKind: "modified", SignatureChanged: true, IsPublicAPI: true},
		search.ChangedSymbolDelta{Name: "SigFive", Path: "a.go", ChangeKind: "modified", SignatureChanged: true, IsPublicAPI: true},
	)
	tmp := t.TempDir()
	// Consumer calls every one of those 6 Sig/Rem symbols plus 5 callers each (> 25 hits total).
	repoConsumer := filepath.Join(tmp, "consumer")
	var b strings.Builder
	b.WriteString("package consumer\n\nimport \"example.com/provider\"\n\n")
	for _, sym := range []string{"RemOne", "SigOne", "SigTwo", "SigThree", "SigFour", "SigFive"} {
		for j := 0; j < 5; j++ {
			fmt.Fprintf(&b, "func Call_%s_%d() { provider.%s() }\n", sym, j, sym)
		}
	}
	fleetWriteFile(t, repoConsumer, "many.go", b.String())
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	// Measure warm fan-out latency.
	targets := []RepoTarget{
		{Name: "snissn/provider"},
		{Name: "snissn/consumer", Store: stConsumer, Engine: search.NewEngine(stConsumer)},
		{Name: "snissn/unavailable"},
	}
	start := time.Now()
	summary := computeFleetImpact(context.Background(), targets, "snissn/provider", changed)
	elapsed := time.Since(start)
	t.Logf("computeFleetImpact elapsed: %v", elapsed)
	if summary == nil {
		t.Fatalf("expected non-nil summary")
	}
	if !summary.Truncated {
		t.Fatalf("expected Truncated=true when >25 hits or >10 public symbols, got %+v", summary)
	}
	if len(summary.Hits) != maxFleetImpactHits {
		t.Fatalf("expected hits capped at %d, got %d", maxFleetImpactHits, len(summary.Hits))
	}
	for _, h := range summary.Hits {
		if h.TargetSymbol == "privFn" {
			t.Fatalf("non-public symbol leaked into fleet hits: %+v", h)
		}
	}
	if len(summary.Notes) != 1 || !strings.Contains(summary.Notes[0], "snissn/unavailable") {
		t.Fatalf("expected single skip note for snissn/unavailable, got %v", summary.Notes)
	}

	// Verify canceled context returns cleanly without failing or hanging.
	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelled := computeFleetImpact(cCtx, targets, "snissn/provider", changed)
	if cancelled != nil && len(cancelled.Hits) > 0 {
		t.Fatalf("expected no hits with canceled context, got %+v", cancelled)
	}
}
