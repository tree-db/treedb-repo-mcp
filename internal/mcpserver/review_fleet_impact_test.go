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
	setFleetImpactTimeoutForTest(t, 5*time.Second)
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
	setFleetImpactTimeoutForTest(t, 5*time.Second)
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
	summary := computeFleetImpact(context.Background(), targets, "snissn/provider", changed, nil)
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
	cancelled := computeFleetImpact(cCtx, targets, "snissn/provider", changed, nil)
	if cancelled != nil && len(cancelled.Hits) > 0 {
		t.Fatalf("expected no hits with canceled context, got %+v", cancelled)
	}
}

func TestHandleReviewContext_FleetImpactMethodReceivers(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	// Provider repo exports (*Client).Close and changes its signature.
	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "client.go", `package provider

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close() error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "client.go", `package provider

import "context"

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close(ctx context.Context) error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change Client.Close signature")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	// Consumer repo with:
	// 1. verified receiver param call (client.Close())
	// 2. verified aliased import receiver param call (c.Close())
	// 3. verified struct field receiver call (s.client.Close())
	// 4. mixed file (p.Close() verified, o.Close() via imported *other.Conn unresolved)
	// 5. unresolved receiver call where provider is imported (u.Close() -> UnresolvedReceiver=true)
	// 6. unrelated package without importing provider (client.Close() rejected)
	// 7. same short package name from a different module path (client.Close() rejected)
	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")
	fleetWriteFile(t, repoConsumer, "use_param.go", `package consumer

import "example.com/provider"

func UseParam(client *provider.Client) error {
	return client.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "use_alias.go", `package consumer

import prov "example.com/provider"

func UseAlias(c *prov.Client) error {
	return c.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "use_field.go", `package consumer

import "example.com/provider"

type Service struct {
	client *provider.Client
}

func (s *Service) Stop() error {
	return s.client.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "use_mixed.go", `package consumer

import (
	"example.com/other"
	"example.com/provider"
)

func UseMixedProvider(p *provider.Client, o *other.Conn) error {
	_ = o.Close()
	return p.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "use_unresolved.go", `package consumer

import "example.com/provider"

func UseUnresolved(get func() *provider.Client) error {
	client := get()
	return client.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "pkgother/use_other.go", `package pkgother

import "example.com/other"

func UseOther(client *other.Client) error {
	return client.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "pkgwrong/use_wrong_module.go", `package pkgwrong

import "example.com/other/provider"

func UseWrongModule(client *provider.Client) error {
	return client.Close()
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact for exported method Client.Close change, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		byCaller[h.Path+":"+h.CallerName] = h
	}

	for _, wantVerified := range []string{
		"use_param.go:UseParam",
		"use_alias.go:UseAlias",
		"use_field.go:Stop",
	} {
		h, ok := byCaller[wantVerified]
		if !ok {
			t.Fatalf("missing verified method caller %s; got hits=%+v", wantVerified, got.FleetImpact.Hits)
		}
		if h.UnresolvedReceiver {
			t.Fatalf("expected %s to be verified (unresolved_receiver=false), got %+v", wantVerified, h)
		}
		if h.TargetSymbol != "Client.Close" || !h.TargetSigChanged {
			t.Fatalf("unexpected target metadata for %s: %+v", wantVerified, h)
		}
	}

	// Mixed file reports p.Close() as verified and o.Close() (*other.Conn,
	// whose imported definition is unknown cross-package) as unresolved.
	var mixedVerified, mixedUnresolved int
	for _, h := range got.FleetImpact.Hits {
		if h.Path == "use_mixed.go" {
			if h.UnresolvedReceiver {
				mixedUnresolved++
			} else {
				mixedVerified++
			}
			if h.TargetSymbol != "Client.Close" || !h.TargetSigChanged {
				t.Fatalf("unexpected target metadata for use_mixed.go: %+v", h)
			}
		}
	}
	if mixedVerified != 1 || mixedUnresolved != 1 {
		t.Fatalf("expected 1 verified (p.Close) and 1 unresolved (o.Close) hit in use_mixed.go, got verified=%d unresolved=%d: %+v", mixedVerified, mixedUnresolved, got.FleetImpact.Hits)
	}

	// Unresolved receiver call in a file importing provider must be retained and marked unresolved.
	unres, ok := byCaller["use_unresolved.go:UseUnresolved"]
	if !ok {
		t.Fatalf("missing unresolved receiver caller use_unresolved.go:UseUnresolved; got hits=%+v", got.FleetImpact.Hits)
	}
	if !unres.UnresolvedReceiver {
		t.Fatalf("expected use_unresolved.go:UseUnresolved to have unresolved_receiver=true, got %+v", unres)
	}

	// Packages not importing the exact provider module must be rejected.
	for _, forbidden := range []string{
		"pkgother/use_other.go:UseOther",
		"pkgwrong/use_wrong_module.go:UseWrongModule",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unrelated caller %s must not be attributed to provider Client.Close: %+v", forbidden, h)
		}
	}
}

func TestHandleReviewContext_FleetImpactCrossFileAndDotImport(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "api.go", `package provider

type Client struct{}

func (c *Client) Close() error { return nil }

func FormatQuote(amount int) string { return "" }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "api.go", `package provider

import "context"

type Client struct{}

func (c *Client) Close(ctx context.Context) error { return nil }

func FormatQuote(amount int, currency string) string { return currency }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change public api")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")

	// (a) Cross-file struct field receiver: types.go imports provider, service.go does not.
	fleetWriteFile(t, repoConsumer, "pkgcross/types.go", `package pkgcross

import "example.com/provider"

type Service struct {
	client *provider.Client
}
`)
	fleetWriteFile(t, repoConsumer, "pkgcross/service.go", `package pkgcross

func (s *Service) Stop() error {
	return s.client.Close()
}
`)

	// (b) Dot-imported unqualified call FormatQuote() plus local shadowing & ambiguity cases.
	fleetWriteFile(t, repoConsumer, "pkgdot/use_dot.go", `package pkgdot

import . "example.com/provider"

func UseDot() string {
	return FormatQuote(10)
}
`)
	fleetWriteFile(t, repoConsumer, "pkgdot/use_dot_shadow.go", `package pkgdot

import . "example.com/provider"

func UseDotShadowLocal() string {
	FormatQuote := func(int) string { return "" }
	return FormatQuote(10)
}
`)
	fleetWriteFile(t, repoConsumer, "pkgdotlocal/local.go", `package pkgdotlocal

func FormatQuote(int) string { return "" }
`)
	fleetWriteFile(t, repoConsumer, "pkgdotlocal/use_dot.go", `package pkgdotlocal

import . "example.com/provider"

func UseDotPkgShadowed() string {
	return FormatQuote(10)
}
`)
	fleetWriteFile(t, repoConsumer, "pkgdotambig/use_dot_ambig.go", `package pkgdotambig

import (
	. "example.com/other"
	. "example.com/provider"
)

func UseDotAmbig() string {
	return FormatQuote(10)
}
`)

	// (c) Unrelated package where NO file in the package directory imports provider.
	fleetWriteFile(t, repoConsumer, "pkgunrelated/types.go", `package pkgunrelated

import "example.com/other"

type UnrelatedService struct {
	client *other.Client
}
`)
	fleetWriteFile(t, repoConsumer, "pkgunrelated/service.go", `package pkgunrelated

func (s *UnrelatedService) Stop() error {
	return s.client.Close()
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		byCaller[h.Path+":"+h.CallerName] = h
	}

	// (a) Cross-file struct field receiver must be verified.
	cross, ok := byCaller["pkgcross/service.go:Stop"]
	if !ok {
		t.Fatalf("missing cross-file method caller pkgcross/service.go:Stop; got hits=%+v", got.FleetImpact.Hits)
	}
	if cross.UnresolvedReceiver {
		t.Fatalf("expected pkgcross/service.go:Stop to be verified (unresolved_receiver=false), got %+v", cross)
	}
	if cross.TargetSymbol != "Client.Close" || !cross.TargetSigChanged {
		t.Fatalf("unexpected metadata for pkgcross/service.go:Stop: %+v", cross)
	}

	// (b) Dot-imported unqualified FormatQuote() must be verified.
	dotHit, ok := byCaller["pkgdot/use_dot.go:UseDot"]
	if !ok {
		t.Fatalf("missing dot-import caller pkgdot/use_dot.go:UseDot; got hits=%+v", got.FleetImpact.Hits)
	}
	if dotHit.UnresolvedReceiver {
		t.Fatalf("expected pkgdot/use_dot.go:UseDot to be verified (unresolved_receiver=false), got %+v", dotHit)
	}
	if dotHit.TargetSymbol != "FormatQuote" || !dotHit.TargetSigChanged {
		t.Fatalf("unexpected metadata for pkgdot/use_dot.go:UseDot: %+v", dotHit)
	}

	// Ambiguous multiple dot imports should be retained as unresolved_receiver=true.
	ambigHit, ok := byCaller["pkgdotambig/use_dot_ambig.go:UseDotAmbig"]
	if !ok {
		t.Fatalf("missing ambiguous dot-import caller pkgdotambig/use_dot_ambig.go:UseDotAmbig; got hits=%+v", got.FleetImpact.Hits)
	}
	if !ambigHit.UnresolvedReceiver {
		t.Fatalf("expected pkgdotambig/use_dot_ambig.go:UseDotAmbig to have unresolved_receiver=true, got %+v", ambigHit)
	}

	// Shadowed dot-import calls and unrelated package without provider import must be rejected.
	for _, forbidden := range []string{
		"pkgdot/use_dot_shadow.go:UseDotShadowLocal",
		"pkgdotlocal/use_dot.go:UseDotPkgShadowed",
		"pkgunrelated/service.go:Stop",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unexpected caller %s leaked into fleet_impact hits: %+v", forbidden, h)
		}
	}
}

func TestFleetImpactTypeAliasesAndExprReceivers(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "api.go", `package provider

import "os"

type Client struct{}

func NewClient() *Client { return &Client{} }

func OpenLog() *os.File { return nil }

func (c *Client) Close() error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "api.go", `package provider

import (
	"context"
	"os"
)

type Client struct{}

func NewClient() *Client { return &Client{} }

func OpenLog() *os.File { return nil }

func (c *Client) Close(ctx context.Context) error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change Close signature")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")

	// (a) Type alias receivers: same-file, cross-file, other-provider alias, and cyclic alias.
	fleetWriteFile(t, repoConsumer, "pkgalias/alias_same.go", `package pkgalias

import (
	"example.com/other"
	"example.com/provider"
)

type Alias = provider.Client
type OtherAlias = other.Client
type CycleA = CycleB
type CycleB = CycleA

func CloseSameAlias(c *Alias) error {
	return c.Close()
}

func CloseOtherAlias(c *OtherAlias) error {
	return c.Close()
}

func CloseCycleAlias(c *CycleA) error {
	return c.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "pkgalias/alias_cross.go", `package pkgalias

func CloseCrossAlias(c *Alias) error {
	return c.Close()
}
`)

	// (b) Expression receivers: provider.NewClient().Close(), other.NewClient().Close(),
	// and unknownHelper().Close() in a file importing provider.
	fleetWriteFile(t, repoConsumer, "pkgexpr/expr.go", `package pkgexpr

import (
	"example.com/other"
	"example.com/provider"
)

func unknownHelper() interface{ Close() error } { return nil }

func CloseProviderExpr() error {
	return provider.NewClient().Close()
}

func CloseOtherExpr() error {
	return other.NewClient().Close()
}

func CloseUnknownExpr() error {
	return unknownHelper().Close()
}
`)

	// Unrelated package expression receiver with no provider import must be rejected.
	fleetWriteFile(t, repoConsumer, "pkgexprother/expr.go", `package pkgexprother

import "example.com/other"

func CloseUnrelatedExpr() error {
	return other.NewClient().Close()
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		byCaller[h.Path+":"+h.CallerName] = h
	}

	// Same-file and cross-file provider type alias callers must be verified.
	for _, verified := range []string{
		"pkgalias/alias_same.go:CloseSameAlias",
		"pkgalias/alias_cross.go:CloseCrossAlias",
	} {
		h, ok := byCaller[verified]
		if !ok {
			t.Fatalf("missing expected verified caller %s; got hits=%+v", verified, got.FleetImpact.Hits)
		}
		if h.UnresolvedReceiver {
			t.Fatalf("expected %s to be verified (unresolved_receiver=false), got %+v", verified, h)
		}
		if h.TargetSymbol != "Client.Close" || !h.TargetSigChanged {
			t.Fatalf("unexpected metadata for %s: %+v", verified, h)
		}
	}

	// Cyclic alias, imported alias without cross-package type info, provider
	// factory expression without return-type evidence, unknown expression
	// receiver, and un-typed call into another imported package in a file
	// importing provider must be retained as unresolved.
	for _, unresolved := range []string{
		"pkgalias/alias_same.go:CloseOtherAlias",
		"pkgalias/alias_same.go:CloseCycleAlias",
		"pkgexpr/expr.go:CloseProviderExpr",
		"pkgexpr/expr.go:CloseOtherExpr",
		"pkgexpr/expr.go:CloseUnknownExpr",
	} {
		h, ok := byCaller[unresolved]
		if !ok {
			t.Fatalf("missing expected unresolved caller %s; got hits=%+v", unresolved, got.FleetImpact.Hits)
		}
		if !h.UnresolvedReceiver {
			t.Fatalf("expected %s to have unresolved_receiver=true, got %+v", unresolved, h)
		}
	}

	// Unrelated expression receiver without a provider import must be rejected.
	for _, forbidden := range []string{
		"pkgexprother/expr.go:CloseUnrelatedExpr",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unexpected caller %s leaked into fleet_impact hits: %+v", forbidden, h)
		}
	}
}

func TestFleetImpactEmbeddedWrappersAndImportShadowing(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "api.go", `package provider

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close() error { return nil }

func Open(dsn string) (*Client, error) { return &Client{}, nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "api.go", `package provider

import "context"

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close(ctx context.Context) error { return nil }

func Open(ctx context.Context, dsn string) (*Client, error) { return &Client{}, nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change Close and Open signatures")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")

	// (a) Promoted methods via embedded wrapper structs (same-file, nested, cross-file, other, cyclic).
	fleetWriteFile(t, repoConsumer, "pkgwrap/wrapper.go", `package pkgwrap

import (
	"example.com/other"
	"example.com/provider"
)

type Wrapper struct {
	*provider.Client
}

type Outer struct {
	*Wrapper
}

type OtherWrapper struct {
	*other.Client
}

type EmbedCycleA struct {
	*EmbedCycleB
}

type EmbedCycleB struct {
	*EmbedCycleA
}

func CloseWrapper(c *Wrapper) error {
	return c.Close()
}

func CloseOuter(c *Outer) error {
	return c.Close()
}

func CloseOtherWrapper(c *OtherWrapper) error {
	return c.Close()
}

func CloseCycleWrapper(c *EmbedCycleA) error {
	return c.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "pkgwrap/use_cross.go", `package pkgwrap

func CloseCrossWrapper(c *Wrapper) error {
	return c.Close()
}
`)

	// (b) Import identifier shadowed by parameters / local variables.
	fleetWriteFile(t, repoConsumer, "pkgshadow/shadow.go", `package pkgshadow

import (
	prov "example.com/provider"
)

type Local struct{}

func (l *Local) Close() error { return nil }

func (l *Local) Open(dsn string) error { return nil }

func UseShadowParam(prov *Local) error {
	return prov.Close()
}

func UseShadowFuncCall(prov *Local) error {
	return prov.Open("x")
}

func unknownClient() interface{ Close() error } { return nil }

func UseShadowLocalUnknown() error {
	prov := unknownClient()
	return prov.Close()
}

func UseShadowProviderParam(prov *prov.Client) error {
	return prov.Close()
}

func UseUnshadowed() error {
	prov, _ := prov.Open("x")
	return prov.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "pkgshadow/shadow_default.go", `package pkgshadow

import "example.com/provider"

func UseDefaultImportShadowParam(provider *Local) error {
	return provider.Close()
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		key := h.Path + ":" + h.CallerName + ":" + h.TargetSymbol
		byCaller[key] = h
	}

	// Verified callers: wrapper, nested wrapper, cross-file wrapper, provider-typed shadow param, unshadowed RHS call.
	for _, verified := range []string{
		"pkgwrap/wrapper.go:CloseWrapper:Client.Close",
		"pkgwrap/wrapper.go:CloseOuter:Client.Close",
		"pkgwrap/use_cross.go:CloseCrossWrapper:Client.Close",
		"pkgshadow/shadow.go:UseShadowProviderParam:Client.Close",
		"pkgshadow/shadow.go:UseUnshadowed:Open",
	} {
		h, ok := byCaller[verified]
		if !ok {
			t.Fatalf("missing expected verified caller %s; got hits=%+v", verified, got.FleetImpact.Hits)
		}
		if h.UnresolvedReceiver {
			t.Fatalf("expected %s to be verified (unresolved_receiver=false), got %+v", verified, h)
		}
		if !h.TargetSigChanged {
			t.Fatalf("expected %s to have TargetSigChanged=true, got %+v", verified, h)
		}
	}

	// Unresolved callers: imported embedded wrapper without cross-package type
	// info, cyclic embedded wrapper, shadowed unknown local variable, and
	// follow-up method call on a provider factory return value without
	// return-type evidence.
	for _, unresolved := range []string{
		"pkgwrap/wrapper.go:CloseOtherWrapper:Client.Close",
		"pkgwrap/wrapper.go:CloseCycleWrapper:Client.Close",
		"pkgshadow/shadow.go:UseShadowLocalUnknown:Client.Close",
		"pkgshadow/shadow.go:UseUnshadowed:Client.Close",
	} {
		h, ok := byCaller[unresolved]
		if !ok {
			t.Fatalf("missing expected unresolved caller %s; got hits=%+v", unresolved, got.FleetImpact.Hits)
		}
		if !h.UnresolvedReceiver {
			t.Fatalf("expected %s to have unresolved_receiver=true, got %+v", unresolved, h)
		}
	}

	// Rejected callers: shadowed imports bound to *Local.
	for _, forbidden := range []string{
		"pkgshadow/shadow.go:UseShadowParam:Client.Close",
		"pkgshadow/shadow.go:UseShadowFuncCall:Open",
		"pkgshadow/shadow_default.go:UseDefaultImportShadowParam:Client.Close",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unexpected caller %s leaked into fleet_impact hits: %+v", forbidden, h)
		}
	}
}

func TestFleetImpactFactoryReturnAndEmbeddedOverride(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "api.go", `package provider

import "os"

type Client struct{}

func NewClient() *Client { return &Client{} }

func OpenLog() *os.File { return nil }

func (c *Client) Close() error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "api.go", `package provider

import (
	"context"
	"os"
)

type Client struct{}

func NewClient() *Client { return &Client{} }

func OpenLog() *os.File { return nil }

func (c *Client) Close(ctx context.Context) error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change Close signature")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")

	// (a) Factory return assigned to a variable: package of factory does not prove return type.
	fleetWriteFile(t, repoConsumer, "pkgfactory/use.go", `package pkgfactory

import (
	"example.com/factory"
	"example.com/provider"
)

var _ *provider.Client

func UseFactoryClient() error {
	c := factory.NewClient()
	return c.Close()
}

func UseFactoryExpr() error {
	return factory.NewClient().Close()
}

func UseProviderOpenLog() error {
	f := provider.OpenLog()
	return f.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "pkgiface/use.go", `package pkgiface

import (
	"io"

	"example.com/provider"
)

var _ *provider.Client

type LocalCloser interface {
	Close() error
}

type EmbeddedIoCloser interface {
	io.Closer
}

func UseAnonInterface(c interface{ Close() error }) error {
	return c.Close()
}

func UseNamedInterface(c LocalCloser) error {
	return c.Close()
}

func UseEmbeddedInterface(c EmbeddedIoCloser) error {
	return c.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "pkgfactoryother/use.go", `package pkgfactoryother

import "example.com/factory"

func UseFactoryNoProvider() error {
	c := factory.NewClient()
	return c.Close()
}
`)

	// (b) Embedded wrapper with local method override (same-file, nested, and cross-file sibling override).
	fleetWriteFile(t, repoConsumer, "pkgoverride/wrapper.go", `package pkgoverride

import "example.com/provider"

type OverrideWrapper struct {
	*provider.Client
}

func (w *OverrideWrapper) Close() error { return nil }

type OuterOverridden struct {
	*OverrideWrapper
}

type SiblingOverrideWrapper struct {
	*provider.Client
}

type NonOverrideWrapper struct {
	*provider.Client
}

func (w *NonOverrideWrapper) Ping() error { return nil }

func CloseOverridden(w *OverrideWrapper) error {
	return w.Close()
}

func CloseOuterOverridden(w *OuterOverridden) error {
	return w.Close()
}

func CloseSiblingOverridden(w *SiblingOverrideWrapper) error {
	return w.Close()
}

func CloseNonOverride(w *NonOverrideWrapper) error {
	return w.Close()
}
`)
	fleetWriteFile(t, repoConsumer, "pkgoverride/sibling_override.go", `package pkgoverride

func (w *SiblingOverrideWrapper) Close() error { return nil }
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		byCaller[h.Path+":"+h.CallerName] = h
	}

	// Wrapper with an unrelated local method must still verify promoted Client.Close.
	h, ok := byCaller["pkgoverride/wrapper.go:CloseNonOverride"]
	if !ok {
		t.Fatalf("missing expected verified caller CloseNonOverride; got hits=%+v", got.FleetImpact.Hits)
	}
	if h.UnresolvedReceiver {
		t.Fatalf("expected CloseNonOverride to be verified, got %+v", h)
	}

	// Factory return values (including provider functions without return-type evidence)
	// and interface receivers in a file importing provider must be retained as unresolved.
	for _, unresolved := range []string{
		"pkgfactory/use.go:UseFactoryClient",
		"pkgfactory/use.go:UseFactoryExpr",
		"pkgfactory/use.go:UseProviderOpenLog",
		"pkgiface/use.go:UseAnonInterface",
		"pkgiface/use.go:UseNamedInterface",
		"pkgiface/use.go:UseEmbeddedInterface",
	} {
		h, ok := byCaller[unresolved]
		if !ok {
			t.Fatalf("missing expected unresolved caller %s; got hits=%+v", unresolved, got.FleetImpact.Hits)
		}
		if !h.UnresolvedReceiver {
			t.Fatalf("expected %s to have unresolved_receiver=true, got %+v", unresolved, h)
		}
	}

	// Overridden wrappers (same-file, outer, sibling-file) and factory calls without provider import must be rejected.
	for _, forbidden := range []string{
		"pkgfactoryother/use.go:UseFactoryNoProvider",
		"pkgoverride/wrapper.go:CloseOverridden",
		"pkgoverride/wrapper.go:CloseOuterOverridden",
		"pkgoverride/wrapper.go:CloseSiblingOverridden",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unexpected caller %s leaked into fleet_impact hits: %+v", forbidden, h)
		}
	}
}

func TestFleetImpactShadowedBindingsAndSiblingLocalClient(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "api.go", `package provider

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close() error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "api.go", `package provider

import "context"

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close(ctx context.Context) error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change Close signature")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")

	// (a) Inner declarations shadowing outer *Local bindings with unknown-origin values.
	fleetWriteFile(t, repoConsumer, "pkgshadowdecl/shadow.go", `package pkgshadowdecl

import (
	"example.com/factory"
	"example.com/provider"
)

var _ *provider.Client

type Local struct{}

func (l *Local) Close() error { return nil }

func UseShortDeclShadow(c *Local) error {
	{
		c := factory.NewClient()
		return c.Close()
	}
}

func UseShortDeclMultiShadow(c *Local) error {
	{
		c, err := factory.NewClient()
		_ = err
		return c.Close()
	}
}

func UseVarDeclShadow(c *Local) error {
	{
		var c = factory.NewClient()
		return c.Close()
	}
}

func UseClosureParamShadow(c *Local) error {
	fn := func(c interface{ Close() error }) error {
		return c.Close()
	}
	return fn(nil)
}

func UseUnshadowedLocal(c *Local) error {
	return c.Close()
}

func UsePlainAssignLocal(c *Local) error {
	c = factory.NewClient()
	return c.Close()
}

func UsePlainAssignProvider(c *provider.Client) error {
	c = factory.NewClient()
	return c.Close()
}
`)

	// (b) Sibling-file local type named Client must not be treated as provider.Client.
	fleetWriteFile(t, repoConsumer, "pkglocalclient/types.go", `package pkglocalclient

type Client struct{}
`)
	fleetWriteFile(t, repoConsumer, "pkglocalclient/use.go", `package pkglocalclient

import "example.com/provider"

var _ *provider.Client

func (c *Client) Close() error { return nil }

func (c *Client) Use() error {
	return c.Close()
}

func UseProviderParam(c *provider.Client) error {
	return c.Close()
}
`)

	// (c) Sibling-file embedded wrapper named Client without local override still verifies.
	fleetWriteFile(t, repoConsumer, "pkglocalembed/types.go", `package pkglocalembed

import "example.com/provider"

type Client struct {
	*provider.Client
}
`)
	fleetWriteFile(t, repoConsumer, "pkglocalembed/use.go", `package pkglocalembed

import "example.com/provider"

var _ *provider.Client

func (c *Client) Use() error {
	return c.Close()
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		byCaller[h.Path+":"+h.CallerName] = h
	}

	// Shadowed unknown-origin declarations must be retained as unresolved_receiver=true.
	for _, unresolved := range []string{
		"pkgshadowdecl/shadow.go:UseShortDeclShadow",
		"pkgshadowdecl/shadow.go:UseShortDeclMultiShadow",
		"pkgshadowdecl/shadow.go:UseVarDeclShadow",
		"pkgshadowdecl/shadow.go:UseClosureParamShadow",
	} {
		h, ok := byCaller[unresolved]
		if !ok {
			t.Fatalf("missing expected unresolved caller %s; got hits=%+v", unresolved, got.FleetImpact.Hits)
		}
		if !h.UnresolvedReceiver {
			t.Fatalf("expected %s to have unresolved_receiver=true, got %+v", unresolved, h)
		}
	}

	// Verified callers: plain assign to *provider.Client, provider param beside sibling local Client,
	// and sibling embedded wrapper named Client without override.
	for _, verified := range []string{
		"pkgshadowdecl/shadow.go:UsePlainAssignProvider",
		"pkglocalclient/use.go:UseProviderParam",
		"pkglocalembed/use.go:Use",
	} {
		h, ok := byCaller[verified]
		if !ok {
			t.Fatalf("missing expected verified caller %s; got hits=%+v", verified, got.FleetImpact.Hits)
		}
		if h.UnresolvedReceiver {
			t.Fatalf("expected %s to be verified (unresolved_receiver=false), got %+v", verified, h)
		}
	}

	// Rejected callers: unshadowed/plain-assigned *Local and sibling-file unrelated Client.Close.
	for _, forbidden := range []string{
		"pkgshadowdecl/shadow.go:UseUnshadowedLocal",
		"pkgshadowdecl/shadow.go:UsePlainAssignLocal",
		"pkglocalclient/use.go:Use",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unexpected caller %s leaked into fleet_impact hits: %+v", forbidden, h)
		}
	}
}

func TestFleetImpactPkgFuncRangeAndImportedInterface(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	// Provider exports both package-level func Close() and method func (*Client) Close().
	// Only Client.Close changes signature.
	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "api.go", `package provider

type Client struct{}

func Close() error { return nil }

func (c *Client) Close() error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "api.go", `package provider

import "context"

type Client struct{}

func Close() error { return nil }

func (c *Client) Close(ctx context.Context) error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change Client.Close signature")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")

	// (1) Package-level function call provider.Close() must not match changed method Client.Close.
	// Shadowed import variable typed *provider.Client must still verify.
	fleetWriteFile(t, repoConsumer, "pkgfunc/use.go", `package pkgfunc

import "example.com/provider"

func UsePkgClose() error {
	return provider.Close()
}

func UseShadowedMethod(provider *provider.Client) error {
	return provider.Close()
}

func UseClientMethod(c *provider.Client) error {
	return c.Close()
}
`)

	// (2) Range loop bindings shadowing an outer *Local must be retained as unresolved.
	fleetWriteFile(t, repoConsumer, "pkgrange/use.go", `package pkgrange

import "example.com/provider"

type Local struct{}

func (l *Local) Close() error { return nil }

func UseRangeValueShadow(c *Local, clients []*provider.Client) error {
	for _, c := range clients {
		_ = c.Close()
	}
	return nil
}

func UseRangeKeyShadow(c *Local, clients map[*provider.Client]int) error {
	for c := range clients {
		_ = c.Close()
	}
	return nil
}

func UseAfterRangeShadow(c *Local, clients []*provider.Client) error {
	for _, c := range clients {
		_ = c
	}
	return c.Close()
}

func UseRangeAssignLocal(c *Local, locals []*Local) error {
	for _, c = range locals {
		_ = c.Close()
	}
	return nil
}
`)

	// (3) Imported interface receivers (e.g. io.Closer) must be retained as unresolved,
	// while local non-interface, non-alias, non-embedding structs are still rejected.
	fleetWriteFile(t, repoConsumer, "pkgimpiface/use.go", `package pkgimpiface

import (
	"io"

	"example.com/provider"
)

var _ *provider.Client

type LocalStruct struct{}

func (l *LocalStruct) Close() error { return nil }

type EmbeddedImported struct {
	io.Closer
}

func UseIOCloser(c io.Closer) error {
	return c.Close()
}

func UseEmbeddedIOCloser(c *EmbeddedImported) error {
	return c.Close()
}

func UseLocalStruct(c *LocalStruct) error {
	return c.Close()
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		byCaller[h.Path+":"+h.CallerName] = h
	}

	// Verified callers: shadowed import parameter typed *provider.Client and direct client param.
	for _, verified := range []string{
		"pkgfunc/use.go:UseShadowedMethod",
		"pkgfunc/use.go:UseClientMethod",
	} {
		h, ok := byCaller[verified]
		if !ok {
			t.Fatalf("missing expected verified caller %s; got hits=%+v", verified, got.FleetImpact.Hits)
		}
		if h.UnresolvedReceiver {
			t.Fatalf("expected %s to be verified (unresolved_receiver=false), got %+v", verified, h)
		}
		if h.TargetSymbol != "Client.Close" || !h.TargetSigChanged {
			t.Fatalf("unexpected target metadata for %s: %+v", verified, h)
		}
	}

	// Unresolved callers: range-loop shadowed bindings and imported interface receivers.
	for _, unresolved := range []string{
		"pkgrange/use.go:UseRangeValueShadow",
		"pkgrange/use.go:UseRangeKeyShadow",
		"pkgimpiface/use.go:UseIOCloser",
		"pkgimpiface/use.go:UseEmbeddedIOCloser",
	} {
		h, ok := byCaller[unresolved]
		if !ok {
			t.Fatalf("missing expected unresolved caller %s; got hits=%+v", unresolved, got.FleetImpact.Hits)
		}
		if !h.UnresolvedReceiver {
			t.Fatalf("expected %s to have unresolved_receiver=true, got %+v", unresolved, h)
		}
	}

	// Rejected callers: unshadowed package-level provider.Close(), unshadowed/assigned *Local, and local concrete struct.
	for _, forbidden := range []string{
		"pkgfunc/use.go:UsePkgClose",
		"pkgrange/use.go:UseAfterRangeShadow",
		"pkgrange/use.go:UseRangeAssignLocal",
		"pkgimpiface/use.go:UseLocalStruct",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unexpected caller %s leaked into fleet_impact hits: %+v", forbidden, h)
		}
	}
}

func fleetLineOf(t *testing.T, src, substr string) int {
	t.Helper()
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		if strings.Contains(line, substr) {
			return i + 1
		}
	}
	t.Fatalf("substring %q not found in source:\n%s", substr, src)
	return 0
}

func TestFleetImpactSwitchAndSelectClauseIsolation(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	// Provider repo: (*Client).Close changes signature.
	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "client.go", `package provider

type Client struct{}

func (c *Client) Close() error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "initial")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "client.go", `package provider

type Client struct{}

func (c *Client) Close(force bool) error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change Close signature")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	// Consumer repo: switch case and select comm clause bindings must not leak into sibling cases.
	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoConsumer, "init", "-b", "main")
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")

	switchSrc := `package pkgswitch

import "example.com/provider"

type Local struct{}

func (l *Local) Close() error { return nil }

func UseSwitchCases(c *provider.Client, x int) {
	switch x {
	case 0:
		c := &Local{}
		c.Close() // case0-local-close
	case 1:
		c.Close() // case1-provider-close
	}
}

func UseSelectCases(c *provider.Client, ch <-chan *Local) {
	select {
	case c := <-ch:
		c.Close() // comm-local-close
	default:
		c.Close() // default-provider-close
	}
}

func UseSwitchImportShadow(x int) {
	switch x {
	case 0:
		provider := &Local{}
		provider.Close() // case0-import-shadow
	case 1:
		var c *provider.Client
		c.Close() // case1-import-ok
	}
}
`
	fleetWriteFile(t, repoConsumer, "pkgswitch/use.go", switchSrc)

	case0LocalLine := fleetLineOf(t, switchSrc, "case0-local-close")
	case1ProviderLine := fleetLineOf(t, switchSrc, "case1-provider-close")
	commLocalLine := fleetLineOf(t, switchSrc, "comm-local-close")
	defaultProviderLine := fleetLineOf(t, switchSrc, "default-provider-close")
	case0ImportShadowLine := fleetLineOf(t, switchSrc, "case0-import-shadow")
	case1ImportOkLine := fleetLineOf(t, switchSrc, "case1-import-ok")

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byLine := make(map[int]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		if h.Path == "pkgswitch/use.go" {
			byLine[h.Line] = h
		}
	}

	for _, wantVerified := range []struct {
		name string
		line int
	}{
		{"case1-provider-close", case1ProviderLine},
		{"default-provider-close", defaultProviderLine},
		{"case1-import-ok", case1ImportOkLine},
	} {
		h, ok := byLine[wantVerified.line]
		if !ok {
			t.Fatalf("missing verified hit for %s at line %d; got hits=%+v", wantVerified.name, wantVerified.line, got.FleetImpact.Hits)
		}
		if h.UnresolvedReceiver {
			t.Fatalf("expected %s (line %d) to be verified, got %+v", wantVerified.name, wantVerified.line, h)
		}
		if h.TargetSymbol != "Client.Close" || !h.TargetSigChanged {
			t.Fatalf("unexpected target metadata for %s: %+v", wantVerified.name, h)
		}
	}

	for _, forbidden := range []struct {
		name string
		line int
	}{
		{"case0-local-close", case0LocalLine},
		{"case0-import-shadow", case0ImportShadowLine},
	} {
		if h, ok := byLine[forbidden.line]; ok {
			t.Fatalf("unexpected hit for %s at line %d: %+v", forbidden.name, forbidden.line, h)
		}
	}

	// comm-local-close receives from <-ch (not *provider.Client), so it must never be verified.
	if h, ok := byLine[commLocalLine]; ok && !h.UnresolvedReceiver {
		t.Fatalf("expected %s (line %d) not to be verified, got %+v", "comm-local-close", commLocalLine, h)
	}
}

func setFleetImpactTimeoutForTest(t *testing.T, d time.Duration) {
	t.Helper()
	prev := fleetImpactTimeout
	fleetImpactTimeout = d
	t.Cleanup(func() { fleetImpactTimeout = prev })
}

func TestFleetImpactNestedGoModuleResolution(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	// Provider repo with root module example.com/root and nested module example.com/client under libs/client.
	repoProvider := filepath.Join(tmp, "root")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/root\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "libs/client/go.mod", "module example.com/client\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "libs/client/client.go", `package client

type Client struct{}

func (c *Client) Close() error { return nil }
`)
	fleetWriteFile(t, repoProvider, "libs/client/sub/sub.go", `package sub

func SubHelper(n int) int { return n }
`)
	fleetWriteFile(t, repoProvider, "libs/other/other.go", `package other

func OtherFormat(n int) int { return n }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "initial")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "libs/client/client.go", `package client

type Client struct{}

func (c *Client) Close(force bool) error { return nil }
`)
	fleetWriteFile(t, repoProvider, "libs/client/sub/sub.go", `package sub

func SubHelper(n int, scale int) int { return n * scale }
`)
	fleetWriteFile(t, repoProvider, "libs/other/other.go", `package other

func OtherFormat(n int, unit string) int { return n }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change nested and root module APIs")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	// Consumer repo: one package imports the true owning modules, another imports the wrong root-prefixed paths.
	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoConsumer, "init", "-b", "main")
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")

	fleetWriteFile(t, repoConsumer, "valid/use.go", `package valid

import (
	"example.com/client"
	"example.com/client/sub"
	"example.com/root/libs/other"
)

func UseNestedClient(c *client.Client) error {
	return c.Close()
}

func UseNestedSub(n int) int {
	return sub.SubHelper(n)
}

func UseRootOther(n int) int {
	return other.OtherFormat(n)
}
`)
	fleetWriteFile(t, repoConsumer, "wrongmod/use.go", `package wrongmod

import (
	"example.com/root/libs/client"
	"example.com/root/libs/client/sub"
)

func UseWrongNestedClient(c *client.Client) error {
	return c.Close()
}

func UseWrongNestedSub(n int) int {
	return sub.SubHelper(n)
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/root", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/root",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		byCaller[h.Path+":"+h.CallerName] = h
	}

	for _, want := range []struct {
		key    string
		target string
	}{
		{"valid/use.go:UseNestedClient", "Client.Close"},
		{"valid/use.go:UseNestedSub", "SubHelper"},
		{"valid/use.go:UseRootOther", "OtherFormat"},
	} {
		h, ok := byCaller[want.key]
		if !ok {
			t.Fatalf("missing expected verified caller %s; got hits=%+v notes=%+v", want.key, got.FleetImpact.Hits, got.FleetImpact.Notes)
		}
		if h.UnresolvedReceiver {
			t.Fatalf("expected %s to be verified, got %+v", want.key, h)
		}
		if h.TargetSymbol != want.target || !h.TargetSigChanged {
			t.Fatalf("unexpected target metadata for %s: %+v", want.key, h)
		}
	}

	for _, forbidden := range []string{
		"wrongmod/use.go:UseWrongNestedClient",
		"wrongmod/use.go:UseWrongNestedSub",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unexpected wrong-module caller %s leaked into fleet_impact hits: %+v", forbidden, h)
		}
	}

	// Unit checks for owning go.mod resolution edge cases (including module boundary with empty go.mod).
	edgeDir := t.TempDir()
	fleetWriteFile(t, edgeDir, "go.mod", "module example.com/root\n")
	fleetWriteFile(t, edgeDir, "libs/client/go.mod", "module example.com/client\n")
	fleetWriteFile(t, edgeDir, "libs/broken/go.mod", "// missing module directive\n")
	root, err := os.OpenRoot(edgeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	cache := make(map[string]goModLookupResult)
	cases := []struct {
		relDir string
		want   string
	}{
		{".", "example.com/root"},
		{"libs/other", "example.com/root/libs/other"},
		{"libs/client", "example.com/client"},
		{"libs/client/sub/deep", "example.com/client/sub/deep"},
		{"libs/broken", ""},
		{"libs/broken/sub", ""},
		{"../escape", ""},
	}
	for _, tc := range cases {
		if gotImp := resolveGoPackageImportPath(root, tc.relDir, cache); gotImp != tc.want {
			t.Fatalf("resolveGoPackageImportPath(%q) = %q, want %q", tc.relDir, gotImp, tc.want)
		}
	}
}

func TestFleetImpactReassignInvalidatesStaleOrigin(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "api.go", `package provider

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close() error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "api.go", `package provider

import "context"

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close(ctx context.Context) error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change Close signature")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")
	fleetWriteFile(t, repoConsumer, "pkgreassign/use.go", `package pkgreassign

import (
	"io"

	"example.com/factory"
	"example.com/provider"
)

var _ *provider.Client

type Local struct{}

func (l *Local) Close() error { return nil }

func UseCloserReassignFactory() error {
	var c io.Closer = &Local{}
	c = factory.NewClient()
	return c.Close()
}

func UseCloserMultiAssignFactory() error {
	var c io.Closer = &Local{}
	var err error
	c, err = factory.NewClient()
	_ = err
	return c.Close()
}

func UseCloserParamReassignFactory(c io.Closer) error {
	c = &Local{}
	c = factory.NewClient()
	return c.Close()
}

func UseCloserKeepLocal() error {
	var c io.Closer = &Local{}
	return c.Close()
}

func UseCloserReassignProvider() error {
	var c io.Closer = &Local{}
	c = &provider.Client{}
	return c.Close()
}

func UseCloserReassignLocal() error {
	var c io.Closer = &provider.Client{}
	c = &Local{}
	return c.Close()
}

func UseInferredVarReassignFactory() error {
	var c = &Local{}
	c = factory.NewClient()
	return c.Close()
}

func UseCloserShadowedConcreteParam(c *Local) error {
	fn := func(c io.Closer) error {
		c = &Local{}
		c = factory.NewClient()
		return c.Close()
	}
	return fn(c)
}

var pkgCloser io.Closer = &Local{}

func UsePkgCloserReassignFactory() error {
	pkgCloser = factory.NewClient()
	return pkgCloser.Close()
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		byCaller[h.Path+":"+h.CallerName] = h
	}

	for _, unresolved := range []string{
		"pkgreassign/use.go:UseCloserReassignFactory",
		"pkgreassign/use.go:UseCloserMultiAssignFactory",
		"pkgreassign/use.go:UseCloserParamReassignFactory",
		"pkgreassign/use.go:UseInferredVarReassignFactory",
		"pkgreassign/use.go:UseCloserShadowedConcreteParam",
		"pkgreassign/use.go:UsePkgCloserReassignFactory",
	} {
		h, ok := byCaller[unresolved]
		if !ok {
			t.Fatalf("missing expected unresolved caller %s; got hits=%+v", unresolved, got.FleetImpact.Hits)
		}
		if !h.UnresolvedReceiver {
			t.Fatalf("expected %s to have unresolved_receiver=true, got %+v", unresolved, h)
		}
	}

	for _, verified := range []string{
		"pkgreassign/use.go:UseCloserReassignProvider",
	} {
		h, ok := byCaller[verified]
		if !ok {
			t.Fatalf("missing expected verified caller %s; got hits=%+v", verified, got.FleetImpact.Hits)
		}
		if h.UnresolvedReceiver {
			t.Fatalf("expected %s to be verified (unresolved_receiver=false), got %+v", verified, h)
		}
	}

	for _, forbidden := range []string{
		"pkgreassign/use.go:UseCloserKeepLocal",
		"pkgreassign/use.go:UseCloserReassignLocal",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unexpected caller %s leaked into fleet_impact hits: %+v", forbidden, h)
		}
	}
}

func TestFleetImpact_CompletedBlockWritesAndParallelAssignSwap(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "api.go", `package provider

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close() error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "api.go", `package provider

import "context"

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close(ctx context.Context) error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change Close signature")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")
	fleetWriteFile(t, repoConsumer, "pkgblocks/use.go", `package pkgblocks

import (
	"io"

	"example.com/provider"
)

var _ *provider.Client

type Local struct{}

func (l *Local) Close() error { return nil }

func UseCloserReassignInIf(flag bool) error {
	var c io.Closer = &Local{}
	if flag {
		c = &provider.Client{}
	}
	return c.Close()
}

func UseCloserReassignInRange(closers []io.Closer) error {
	var c io.Closer = &Local{}
	for _, c = range closers {
		break
	}
	return c.Close()
}

func UseCloserReassignInElseAfterInnerShadow(flag bool) error {
	var c io.Closer = &Local{}
	if flag {
		if flag {
			c := &Local{}
			_ = c
		} else {
			c = &provider.Client{}
		}
	}
	return c.Close()
}

func UseCloserReassignInClosure() error {
	var c io.Closer = &Local{}
	fn := func() {
		c = &provider.Client{}
	}
	fn()
	return c.Close()
}

func UseCloserReassignInSelect(ch <-chan io.Closer) error {
	var c io.Closer = &Local{}
	select {
	case c = <-ch:
	default:
	}
	return c.Close()
}

func UseCloserShadowDefineInIf(flag bool) error {
	var c io.Closer = &Local{}
	if flag {
		c := &provider.Client{}
		_ = c
	}
	return c.Close()
}

func UseCloserShadowVarInIf(flag bool) error {
	var c io.Closer = &Local{}
	if flag {
		var c io.Closer = &Local{}
		c = &provider.Client{}
		_ = c
	}
	return c.Close()
}

func UseCloserShadowInIfInitElse(flag bool) error {
	var c io.Closer = &Local{}
	if c := io.Closer(&Local{}); flag {
		_ = c
	} else {
		c = &provider.Client{}
	}
	return c.Close()
}

func UseCloserShadowInRangeDefine(closers []io.Closer) error {
	var c io.Closer = &Local{}
	for _, c := range closers {
		c = &provider.Client{}
		_ = c
	}
	return c.Close()
}

func UseCloserSwapProviderToOther() error {
	var c io.Closer = &provider.Client{}
	var other io.Closer = &Local{}
	c, other = other, c
	return other.Close()
}

func UseCloserSwapLocalToC() error {
	var c io.Closer = &provider.Client{}
	var other io.Closer = &Local{}
	c, other = other, c
	return c.Close()
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		byCaller[h.Path+":"+h.CallerName] = h
	}

	for _, unresolved := range []string{
		"pkgblocks/use.go:UseCloserReassignInIf",
		"pkgblocks/use.go:UseCloserReassignInRange",
		"pkgblocks/use.go:UseCloserReassignInElseAfterInnerShadow",
		"pkgblocks/use.go:UseCloserReassignInClosure",
		"pkgblocks/use.go:UseCloserReassignInSelect",
	} {
		h, ok := byCaller[unresolved]
		if !ok {
			t.Fatalf("missing expected unresolved caller %s; got hits=%+v", unresolved, got.FleetImpact.Hits)
		}
		if !h.UnresolvedReceiver {
			t.Fatalf("expected %s to have unresolved_receiver=true, got %+v", unresolved, h)
		}
	}

	for _, verified := range []string{
		"pkgblocks/use.go:UseCloserSwapProviderToOther",
	} {
		h, ok := byCaller[verified]
		if !ok {
			t.Fatalf("missing expected verified caller %s; got hits=%+v", verified, got.FleetImpact.Hits)
		}
		if h.UnresolvedReceiver {
			t.Fatalf("expected %s to be verified (unresolved_receiver=false), got %+v", verified, h)
		}
	}

	for _, forbidden := range []string{
		"pkgblocks/use.go:UseCloserShadowDefineInIf",
		"pkgblocks/use.go:UseCloserShadowVarInIf",
		"pkgblocks/use.go:UseCloserShadowInIfInitElse",
		"pkgblocks/use.go:UseCloserShadowInRangeDefine",
		"pkgblocks/use.go:UseCloserSwapLocalToC",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unexpected caller %s leaked into fleet_impact hits: %+v", forbidden, h)
		}
	}
}

func TestFleetImpact_DefinedInterfaceReceiverOriginUnresolved(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/provider\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "api.go", `package provider

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close() error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "api.go", `package provider

import "context"

type Client struct{}

func NewClient() *Client { return &Client{} }

func (c *Client) Close(ctx context.Context) error { return nil }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change Close signature")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	repoConsumer := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(repoConsumer, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")
	fleetWriteFile(t, repoConsumer, "pkgdef/types.go", `package pkgdef

import "io"

type SiblingCloser io.Closer
`)
	fleetWriteFile(t, repoConsumer, "pkgdef/use.go", `package pkgdef

import (
	"io"

	"example.com/provider"
)

var _ *provider.Client

type Closer io.Closer
type ChainedCloser Closer
type MyErr error
type MyAny any

type Local struct{}

func (l *Local) Close() error { return nil }

type MyInt int

func (m MyInt) Close() error { return nil }

type MyIntPlain int

func Use(c Closer) error {
	return c.Close()
}

func UseChained(c ChainedCloser) error {
	return c.Close()
}

func UseSibling(c SiblingCloser) error {
	return c.Close()
}

func UseMyErr(e MyErr) error {
	return e.Close()
}

func UseMyAny(a MyAny) error {
	return a.Close()
}

func UseLocal(l *Local) error {
	return l.Close()
}

func UseMyInt(m MyInt) error {
	return m.Close()
}

func UseMyIntPlain(m MyIntPlain) error {
	return m.Close()
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context failed: %s", txt)
	}

	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact, got: %s", txt)
	}

	byCaller := make(map[string]FleetCallerHit, len(got.FleetImpact.Hits))
	for _, h := range got.FleetImpact.Hits {
		byCaller[h.Path+":"+h.CallerName] = h
	}

	for _, unresolved := range []string{
		"pkgdef/use.go:Use",
		"pkgdef/use.go:UseChained",
		"pkgdef/use.go:UseSibling",
		"pkgdef/use.go:UseMyErr",
		"pkgdef/use.go:UseMyAny",
	} {
		h, ok := byCaller[unresolved]
		if !ok {
			t.Fatalf("missing expected unresolved caller %s; got hits=%+v", unresolved, got.FleetImpact.Hits)
		}
		if !h.UnresolvedReceiver {
			t.Fatalf("expected %s to have unresolved_receiver=true, got %+v", unresolved, h)
		}
	}

	for _, forbidden := range []string{
		"pkgdef/use.go:UseLocal",
		"pkgdef/use.go:UseMyInt",
		"pkgdef/use.go:UseMyIntPlain",
	} {
		if h, ok := byCaller[forbidden]; ok {
			t.Fatalf("unexpected caller %s leaked into fleet_impact hits: %+v", forbidden, h)
		}
	}
}

func TestHandleReviewContext_FleetImpactDeletedNestedModule(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/root\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "root.go", "package root\n\nfunc RootHelper() {}\n")
	fleetWriteFile(t, repoProvider, "libs/client/go.mod", "module example.com/client\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "libs/client/client.go", `package client

func Fetch() string { return "ok" }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base with nested module")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	// Commit 2 modifies Fetch while nested module still exists (tests VerifiedCommit
	// consistency after working tree later deletes the nested module).
	fleetWriteFile(t, repoProvider, "libs/client/client.go", `package client

func Fetch(id string) string { return id }
`)
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "modify nested module")
	modSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	// Commit 3 deletes the nested module completely from the working tree.
	fleetRunGit(t, repoProvider, "rm", "-r", "libs/client")
	fleetRunGit(t, repoProvider, "commit", "-m", "delete nested module")
	delSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	// Consumer importing the true nested module path example.com/client.
	repoConsumer := filepath.Join(tmp, "consumer")
	fleetWriteFile(t, repoConsumer, "go.mod", "module example.com/consumer\n\ngo 1.24\n")
	fleetWriteFile(t, repoConsumer, "use.go", `package consumer

import "example.com/client"

func Run() string {
	return client.Fetch()
}
`)

	// Unrelated repo importing example.com/root/libs/client must NOT match.
	repoWrong := filepath.Join(tmp, "wrongmod")
	fleetWriteFile(t, repoWrong, "go.mod", "module example.com/wrongmod\n\ngo 1.24\n")
	fleetWriteFile(t, repoWrong, "wrong.go", `package wrongmod

import "example.com/root/libs/client"

func RunWrong() string {
	return client.Fetch()
}
`)

	stProvider := fleetOpenAndSync(t, repoProvider)
	stConsumer := fleetOpenAndSync(t, repoConsumer)
	stWrong := fleetOpenAndSync(t, repoWrong)

	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/provider", Store: stProvider},
		{Name: "snissn/consumer", Store: stConsumer},
		{Name: "snissn/wrongmod", Store: stWrong},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	// 1. Deleted nested module (modSHA -> delSHA): removed Fetch must resolve from baseSHA (modSHA).
	txt, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": modSHA,
		"ref":      delSHA,
	})
	if isErr {
		t.Fatalf("review_context delete nested module failed: %s", txt)
	}
	var got struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal: %v\nraw=%s", err, txt)
	}
	if got.FleetImpact == nil {
		t.Fatalf("expected fleet_impact for deleted nested module, got: %s", txt)
	}
	var foundConsumer bool
	for _, h := range got.FleetImpact.Hits {
		if h.Repo == "snissn/wrongmod" {
			t.Fatalf("wrong module consumer leaked into fleet_impact hits: %+v", got.FleetImpact.Hits)
		}
		if h.Repo == "snissn/consumer" && h.Path == "use.go" && h.CallerName == "Run" && h.TargetSymbol == "Fetch" {
			foundConsumer = true
		}
	}
	if !foundConsumer {
		t.Fatalf("expected consumer importing example.com/client to match removed Fetch, got: %+v", got.FleetImpact)
	}

	// 2. Historical modification (baseSHA -> modSHA) reviewed while working tree is at delSHA:
	// VerifiedCommit must resolve libs/client as example.com/client instead of falling back to root.
	txtMod, isErr := callToolJSON(t, multiSrv, "review_context", map[string]any{
		"repo":     "snissn/provider",
		"base_ref": baseSHA,
		"ref":      modSHA,
	})
	if isErr {
		t.Fatalf("review_context historical mod failed: %s", txtMod)
	}
	var gotMod struct {
		FleetImpact *FleetImpactSummary `json:"fleet_impact"`
	}
	if err := json.Unmarshal([]byte(txtMod), &gotMod); err != nil {
		t.Fatalf("unmarshal mod: %v\nraw=%s", err, txtMod)
	}
	if gotMod.FleetImpact == nil {
		t.Fatalf("expected fleet_impact for historical nested module mod, got: %s", txtMod)
	}
	var foundModConsumer bool
	for _, h := range gotMod.FleetImpact.Hits {
		if h.Repo == "snissn/wrongmod" {
			t.Fatalf("wrong module consumer leaked into historical mod hits: %+v", gotMod.FleetImpact.Hits)
		}
		if h.Repo == "snissn/consumer" && h.Path == "use.go" && h.CallerName == "Run" && h.TargetSymbol == "Fetch" {
			foundModConsumer = true
		}
	}
	if !foundModConsumer {
		t.Fatalf("expected consumer importing example.com/client to match modified Fetch at VerifiedCommit, got: %+v", gotMod.FleetImpact)
	}

	// 3. Fallback to working tree when BaseCommit is empty or unavailable.
	targets := []RepoTarget{
		{Name: "snissn/provider", Store: stProvider, Engine: search.NewEngine(stProvider)},
		{Name: "snissn/consumer", Store: stConsumer, Engine: search.NewEngine(stConsumer)},
		{Name: "snissn/wrongmod", Store: stWrong, Engine: search.NewEngine(stWrong)},
	}
	changedRemoved := []search.ChangedSymbolDelta{{
		Name:        "Fetch",
		Kind:        "function",
		Lang:        "go",
		Path:        "libs/client/client.go",
		ChangeKind:  "removed",
		IsPublicAPI: true,
	}}
	// Empty BaseCommit falls back cleanly to working tree (root module example.com/root/libs/client).
	provEmpty := buildFleetProviderIdentity(context.Background(), &targets[0], "snissn/provider", []fleetTargetSymbol{{
		query:      "Fetch",
		changeKind: "removed",
		path:       "libs/client/client.go",
		name:       "Fetch",
		kind:       "function",
	}}, &search.ReviewSnapshot{})
	if gotImp := provEmpty.expectedImportPathFor("libs/client", true); gotImp != "example.com/root/libs/client" {
		t.Fatalf("empty BaseCommit fallback = %q, want example.com/root/libs/client", gotImp)
	}
	// Unavailable full-hex BaseCommit falls back cleanly to working tree.
	provBadSHA := buildFleetProviderIdentity(context.Background(), &targets[0], "snissn/provider", []fleetTargetSymbol{{
		query:      "Fetch",
		changeKind: "removed",
		path:       "libs/client/client.go",
		name:       "Fetch",
		kind:       "function",
	}}, &search.ReviewSnapshot{
		BaseCommit: "0000000000000000000000000000000000000000",
	})
	if gotImp := provBadSHA.expectedImportPathFor("libs/client", true); gotImp != "example.com/root/libs/client" {
		t.Fatalf("unavailable BaseCommit fallback = %q, want example.com/root/libs/client", gotImp)
	}
	// Valid BaseCommit via direct computeFleetImpact matches snissn/consumer only.
	direct := computeFleetImpact(context.Background(), targets, "snissn/provider", changedRemoved, &search.ReviewSnapshot{
		BaseCommit:     modSHA,
		VerifiedCommit: delSHA,
	})
	if direct == nil || len(direct.Hits) != 1 || direct.Hits[0].Repo != "snissn/consumer" {
		t.Fatalf("expected direct computeFleetImpact to match only snissn/consumer, got: %+v", direct)
	}
}

func TestFleetImpactProviderPackageClauseBoundedAndDeadline(t *testing.T) {
	tmp := t.TempDir()

	// Create a valid 128 MiB sparse generated Go file with package clause at the top.
	bigPath := filepath.Join(tmp, "pkg", "a_generated.go")
	if err := os.MkdirAll(filepath.Dir(bigPath), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	header := []byte("package gen\n\nvar Data = []byte{\n")
	if _, err := f.Write(header); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	const hugeSize = 128 << 20
	if err := f.Truncate(hugeSize); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	// Verify prefix read is strictly bounded to maxProviderPkgClauseBytes.
	prefix, ok := readBoundedFilePrefixFromRoot(root, "pkg/a_generated.go", maxProviderPkgClauseBytes)
	if !ok {
		t.Fatalf("expected readBoundedFilePrefixFromRoot to succeed")
	}
	if len(prefix) != maxProviderPkgClauseBytes {
		t.Fatalf("expected bounded prefix len=%d, got %d", maxProviderPkgClauseBytes, len(prefix))
	}

	// Verify package clause parsing reads bounded prefix and completes well under 45ms.
	start := time.Now()
	pkgName := readGoPackageClauseNameFromRoot(context.Background(), root, "pkg")
	elapsed := time.Since(start)
	t.Logf("readGoPackageClauseNameFromRoot(128MiB sparse) elapsed: %v", elapsed)
	if pkgName != "gen" {
		t.Fatalf("expected package name gen, got %q", pkgName)
	}
	if elapsed >= fleetImpactTimeout {
		t.Fatalf("expected bounded provider package clause read under %v, took %v", fleetImpactTimeout, elapsed)
	}

	// Verify a file with >64 KiB of leading comment before `package` is skipped safely
	// and falls through to the next normal file in the directory.
	commentDir := filepath.Join(tmp, "commentpkg")
	if err := os.MkdirAll(commentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hugeComment := "// " + strings.Repeat("x", maxProviderPkgClauseBytes+4096) + "\npackage hidden\n"
	fleetWriteFile(t, tmp, "commentpkg/a_comment.go", hugeComment)
	fleetWriteFile(t, tmp, "commentpkg/b_real.go", "package realpkg\n")
	if got := readGoPackageClauseNameFromRoot(context.Background(), root, "commentpkg"); got != "realpkg" {
		t.Fatalf("expected fallback to realpkg after oversized header, got %q", got)
	}

	// Verify canceled context immediately stops provider package clause reading.
	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := readGoPackageClauseNameFromRoot(cCtx, root, "pkg"); got != "" {
		t.Fatalf("expected empty package name for canceled ctx, got %q", got)
	}

	// Verify git blob prefix read is also bounded to maxProviderPkgClauseBytes.
	gitRepo := filepath.Join(tmp, "gitrepo")
	if err := os.MkdirAll(gitRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, gitRepo, "init", "-b", "main")
	largeContent := "package gitgen\n// " + strings.Repeat("a", maxProviderPkgClauseBytes*4) + "\n"
	fleetWriteFile(t, gitRepo, "big.go", largeContent)
	fleetRunGit(t, gitRepo, "add", ".")
	fleetRunGit(t, gitRepo, "commit", "-m", "large generated file")
	sha := fleetRunGit(t, gitRepo, "rev-parse", "HEAD")

	gitPrefix, found, gErr := readGitBlobPrefixScrubbed(context.Background(), gitRepo, sha, "big.go", maxProviderPkgClauseBytes)
	if gErr != nil || !found {
		t.Fatalf("readGitBlobPrefixScrubbed failed: found=%v err=%v", found, gErr)
	}
	if len(gitPrefix) != maxProviderPkgClauseBytes {
		t.Fatalf("expected git prefix len=%d, got %d", maxProviderPkgClauseBytes, len(gitPrefix))
	}
	gitPkg, gOK := readGoPackageClauseNameFromGit(context.Background(), gitRepo, sha, ".")
	if !gOK || gitPkg != "gitgen" {
		t.Fatalf("readGoPackageClauseNameFromGit = (%q, %v), want (gitgen, true)", gitPkg, gOK)
	}
}

func TestFleetImpact_DeclaredPkgOverridesImportBasename(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	consumerRootDir := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(consumerRootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, consumerRootDir, "app.go", `package app

import (
	"example.com/logging"
	"example.org/logging"
)

func CallUnrelated() {
	logging.Print()
}

func CallProvider() {
	log.Print()
}
`)
	consumerRoot, err := os.OpenRoot(consumerRootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = consumerRoot.Close() }()

	prov := fleetProviderIdentity{
		selfRepo:      "snissn/logging",
		modulePath:    "example.com/logging",
		repoBase:      "logging",
		pkgImportPath: map[string]string{".": "example.com/logging"},
		declaredPkg:   map[string]string{".": "log"},
	}
	sym := fleetTargetSymbol{
		name:       "Print",
		query:      "Print",
		kind:       "function",
		path:       "log.go",
		changeKind: "modified",
	}

	files := make(map[string]*parsedGoConsumerFile)
	pkgs := make(map[goPkgCacheKey]*parsedGoConsumerPkg)

	unrelatedEdge := search.CodeGraphEdgeHit{
		Path:                "app.go",
		Lang:                "go",
		Line:                9,
		CallerName:          "CallUnrelated",
		CalleeName:          "Print",
		CalleeQualifiedName: "logging.Print",
	}
	if got := classifyFleetEdge(context.Background(), unrelatedEdge, prov, sym, consumerRoot, files, pkgs); got != fleetEdgeNoMatch {
		t.Fatalf("expected unrelated logging.Print() to return fleetEdgeNoMatch, got %v", got)
	}

	providerEdge := search.CodeGraphEdgeHit{
		Path:                "app.go",
		Lang:                "go",
		Line:                13,
		CallerName:          "CallProvider",
		CalleeName:          "Print",
		CalleeQualifiedName: "log.Print",
	}
	if got := classifyFleetEdge(context.Background(), providerEdge, prov, sym, consumerRoot, files, pkgs); got != fleetEdgeVerified {
		t.Fatalf("expected provider log.Print() to return fleetEdgeVerified, got %v", got)
	}

	// Verify fallback to import-path basename when declaredPkg is unavailable.
	provNoDeclared := fleetProviderIdentity{
		selfRepo:      "snissn/logging",
		modulePath:    "example.com/logging",
		repoBase:      "logging",
		pkgImportPath: map[string]string{".": "example.com/logging"},
	}
	cf := files["app.go"]
	if cf == nil {
		t.Fatalf("expected app.go to be parsed and cached")
	}
	localNames, hasDot := matchProviderImports(cf, provNoDeclared, ".", sym)
	if hasDot {
		t.Fatalf("did not expect dot import")
	}
	if _, ok := localNames["logging"]; !ok || len(localNames) != 1 {
		t.Fatalf("expected fallback localNames={logging}, got %v", localNames)
	}
}

func TestFleetImpact_AssignRhsCallUsesPreAssignBindings(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	consumerRootDir := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(consumerRootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := `package use

import (
	"io"

	"example.com/provider"
)

type Local struct{ err error }

func (l *Local) Close() error { return nil }

func UseAssignRhsSameLine(p *provider.Client) {
	var c io.Closer = p
	c = &Local{err: c.Close()}
	_ = c
}

func UseAssignRhsMultiLine(p *provider.Client) {
	var c io.Closer = p
	c = &Local{
		err: c.Close(),
	}
	_ = c
}

func UseShadowDefineRhsOuter(p *provider.Client) {
	var c io.Closer = p
	{
		c := &Local{err: c.Close()}
		_ = c
	}
}

func UseAssignRhsClosureShadow(p *provider.Client) {
	var c io.Closer = p
	c = func() io.Closer {
		c := &Local{}
		_ = c.Close()
		return c
	}()
	_ = c
}

func UseAssignRhsClosureNoShadow(p *provider.Client) {
	var c io.Closer = p
	c = func() io.Closer {
		_ = c.Close()
		return &Local{}
	}()
	_ = c
}

func UseIfInitThenCall(p *provider.Client) {
	var c io.Closer = p
	if c = (&Local{}); c.Close() != nil {
		return
	}
	_ = c
}

func UseReassignThenNextLineCall(p *provider.Client) error {
	var c io.Closer = p
	c = &Local{}
	return c.Close()
}

func UseAssignRhsSingleLineClosureShadow(p *provider.Client) {
	var c io.Closer = p
	c = &Local{err: func() error { c = &Local{}; return c.Close() }()}
	_ = c
}
`
	fleetWriteFile(t, consumerRootDir, "use.go", src)
	consumerRoot, err := os.OpenRoot(consumerRootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = consumerRoot.Close() }()

	prov := fleetProviderIdentity{
		selfRepo:      "snissn/provider",
		modulePath:    "example.com/provider",
		repoBase:      "provider",
		pkgImportPath: map[string]string{".": "example.com/provider"},
		declaredPkg:   map[string]string{".": "provider"},
	}
	sym := fleetTargetSymbol{
		name:       "Close",
		query:      "Client.Close",
		kind:       "method",
		path:       "api.go",
		changeKind: "modified",
	}

	cases := []struct {
		caller string
		needle string
		want   fleetEdgeMatch
	}{
		{"UseAssignRhsSameLine", "c = &Local{err: c.Close()}", fleetEdgeVerified},
		{"UseAssignRhsMultiLine", "err: c.Close(),", fleetEdgeVerified},
		{"UseShadowDefineRhsOuter", "c := &Local{err: c.Close()}", fleetEdgeVerified},
		{"UseAssignRhsClosureShadow", "_ = c.Close()\n", fleetEdgeNoMatch},
		{"UseAssignRhsClosureNoShadow", "\t\t_ = c.Close()\n", fleetEdgeVerified},
		{"UseIfInitThenCall", "if c = (&Local{}); c.Close() != nil {", fleetEdgeNoMatch},
		{"UseReassignThenNextLineCall", "return c.Close()", fleetEdgeNoMatch},
		{"UseAssignRhsSingleLineClosureShadow", "func() error { c = &Local{}; return c.Close() }()", fleetEdgeNoMatch},
	}

	// Locate exact lines per function body so duplicate needles resolve accurately.
	lines := strings.Split(src, "\n")
	findLineInFunc := func(funcName, substr string) int {
		inFunc := false
		for i, line := range lines {
			if strings.HasPrefix(line, "func "+funcName+"(") {
				inFunc = true
				continue
			}
			if inFunc && strings.HasPrefix(line, "}") {
				break
			}
			if inFunc && strings.Contains(line, substr) {
				return i + 1
			}
		}
		t.Fatalf("substr %q not found in func %s", substr, funcName)
		return 0
	}

	files := make(map[string]*parsedGoConsumerFile)
	pkgs := make(map[goPkgCacheKey]*parsedGoConsumerPkg)
	for _, tc := range cases {
		edge := search.CodeGraphEdgeHit{
			Path:                "use.go",
			Lang:                "go",
			Line:                findLineInFunc(tc.caller, strings.TrimSpace(tc.needle)),
			CallerName:          tc.caller,
			CalleeName:          "Close",
			CalleeQualifiedName: "c.Close",
		}
		if got := classifyFleetEdge(context.Background(), edge, prov, sym, consumerRoot, files, pkgs); got != tc.want {
			t.Errorf("%s (line %d): classifyFleetEdge = %v, want %v", tc.caller, edge.Line, got, tc.want)
		}
	}
}

func TestFleetImpactDirtyGoModUsesVerifiedCommit(t *testing.T) {
	tmp := t.TempDir()

	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/committed\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "pkg/api.go", "package pkg\n\nfunc Hello(a int) int { return a }\n")
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "pkg/api.go", "package pkg\n\nfunc Hello(a, b int) int { return a + b }\n")
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "change signature")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	stProvider := fleetOpenAndSync(t, repoProvider)

	// Dirty go.mod in the working tree while HEAD remains at headSHA.
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/dirty\n\ngo 1.24\n")

	selfTarget := &RepoTarget{Name: "snissn/provider", Store: stProvider}
	selfTarget.Engine = search.NewEngine(stProvider)
	prov := buildFleetProviderIdentity(
		context.Background(),
		selfTarget,
		"snissn/provider",
		[]fleetTargetSymbol{{name: "Hello", path: "pkg/api.go", changeKind: "modified"}},
		&search.ReviewSnapshot{BaseCommit: baseSHA, VerifiedCommit: headSHA},
	)
	if got := prov.pkgImportPath["pkg"]; got != "example.com/committed/pkg" {
		t.Fatalf("pkgImportPath[pkg] = %q, want %q (must read verified commit when go.mod is dirty)", got, "example.com/committed/pkg")
	}
}

func TestFleetImpact_GoTypesForPostVarInitAndDotImport(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	t.Run("ForPostAndVarInit", func(t *testing.T) {
		tmp := t.TempDir()
		consumerRootDir := filepath.Join(tmp, "consumer")
		if err := os.MkdirAll(consumerRootDir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := `package use

import (
	"io"

	"example.com/provider"
)

type Local struct{ err error }

func (l *Local) Close() error { return nil }

func UseForPostLocal(p *provider.Client, flag bool) {
	var c io.Closer = p
	local := &Local{}
	for ; flag; c = local {
		_ = c.Close()
	}
}

func UseForPostProvider(p *provider.Client, flag bool) {
	var c io.Closer = &Local{}
	for ; flag; c = p {
		_ = c.Close()
	}
}

func UseForPostUnrelatedProvider(p *provider.Client) {
	var c io.Closer = p
	for i := 0; i < 3; i++ {
		_ = c.Close()
	}
}

func UseForPostUnrelatedLocal() {
	var c io.Closer = &Local{}
	for i := 0; i < 3; i++ {
		_ = c.Close()
	}
}

func UseForPostSingleLine(p *provider.Client, flag bool) {
	var c io.Closer = p
	local := &Local{}
	for ; flag; c = local { _ = c.Close() }
}

func UseCallInForPost(p *provider.Client, flag bool) {
	var c io.Closer = p
	var err error
	for ; flag; err = c.Close() {
		_ = err
	}
}

func UseCallInForPostWithBodyWrite(p *provider.Client, flag bool) {
	var c io.Closer = p
	local := &Local{}
	var err error
	for ; flag; err = c.Close() {
		c = local
		_ = err
	}
}

func UseCallInForInit(p *provider.Client, flag bool) {
	var c io.Closer = p
	local := &Local{}
	var err error
	for err = c.Close(); flag; c = local {
		_ = err
	}
}

func UseVarInitShadow(p *provider.Client) {
	var c io.Closer = p
	{
		var c = &Local{err: c.Close()}
		_ = c.Close()
	}
}

func UseVarInitShadowMultiLine(p *provider.Client) {
	var c io.Closer = p
	{
		var c = &Local{
			err: c.Close(),
		}
		_ = c
	}
}

func UseVarInitMultiSpec(p *provider.Client) {
	var c io.Closer = p
	{
		var (
			d = &Local{}
			c = &Local{err: c.Close()}
		)
		_ = d
		_ = c
	}
}

func UseVarInitParallel(p *provider.Client) {
	var c io.Closer = p
	{
		var c, d = &Local{err: c.Close()}, c
		_ = c
		_ = d
	}
}

func UseVarInitClosureOuter(p *provider.Client) {
	var c io.Closer = p
	{
		var c = &Local{err: func() error { return c.Close() }()}
		_ = c
	}
}

func UseVarInitClosureShadow(p *provider.Client) {
	var c io.Closer = p
	{
		var c = &Local{err: func() error { c := &Local{}; return c.Close() }()}
		_ = c
	}
}

func UseVarInitSideEffectReassign(p *provider.Client) {
	var c io.Closer = &Local{}
	var ignored = func() int { c = p; return 0 }()
	_ = ignored
	_ = c.Close()
}

func UseForCondSideEffectReassign(p *provider.Client, flag bool) {
	var c io.Closer = &Local{}
	for func() bool { c = p; return flag }() {
		_ = c.Close()
	}
}

func UseForBodyLaterAssign(p *provider.Client) {
	var c io.Closer = &Local{}
	for i := 0; i < 2; i++ {
		_ = c.Close()
		c = p
	}
}

func UseCallInForPostWithPrevPostWrite(p *provider.Client, flag bool) {
	var c io.Closer = &Local{}
	var err error
	for ; flag; err, c = c.Close(), p {
		_ = err
	}
}

func UseForBodySingleLineTrailingAssign(p *provider.Client) {
	var c io.Closer = p
	for i := 0; i < 2; i++ { c.Close(); c = &Local{} }
}

func UseForBodySingleLineLeadingAssign(p *provider.Client) {
	var c io.Closer = p
	for i := 0; i < 2; i++ { c = &Local{}; c.Close() }
}

func UseForBodySingleLineMultipleCallsTrailingAssign(p *provider.Client) {
	var c io.Closer = p
	for i := 0; i < 2; i++ { c.Close(); c = &Local{}; c.Close() }
}

func UseForBodySingleLineLocalThenProvider(p *provider.Client) {
	var c io.Closer = p
	for i := 0; i < 2; i++ { c = &Local{}; c.Close(); c = p; c.Close() }
}

func UseForBodyLocalThenSameLineProviderAfterLoop(p *provider.Client) {
	var c io.Closer = &Local{}
	for i := 0; i < 2; i++ { c.Close() }; c = p; c.Close()
}

func UseForInitLocalThenSameLineBodyProvider(p *provider.Client, flag bool) {
	var c io.Closer = &Local{}
	for _ = c.Close(); flag; { c = p; c.Close(); break }
}
`
		fleetWriteFile(t, consumerRootDir, "use.go", src)
		consumerRoot, err := os.OpenRoot(consumerRootDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = consumerRoot.Close() }()

		prov := fleetProviderIdentity{
			selfRepo:      "snissn/provider",
			modulePath:    "example.com/provider",
			repoBase:      "provider",
			pkgImportPath: map[string]string{".": "example.com/provider"},
			declaredPkg:   map[string]string{".": "provider"},
		}
		sym := fleetTargetSymbol{
			name:       "Close",
			query:      "Client.Close",
			kind:       "method",
			path:       "api.go",
			changeKind: "modified",
		}

		cases := []struct {
			caller string
			needle string
			want   fleetEdgeMatch
		}{
			{"UseForPostLocal", "_ = c.Close()", fleetEdgeUnresolvedReceiver},
			{"UseForPostProvider", "_ = c.Close()", fleetEdgeUnresolvedReceiver},
			{"UseForPostUnrelatedProvider", "_ = c.Close()", fleetEdgeVerified},
			{"UseForPostUnrelatedLocal", "_ = c.Close()", fleetEdgeNoMatch},
			{"UseForPostSingleLine", "for ; flag; c = local { _ = c.Close() }", fleetEdgeUnresolvedReceiver},
			{"UseCallInForPost", "for ; flag; err = c.Close() {", fleetEdgeVerified},
			{"UseCallInForPostWithBodyWrite", "for ; flag; err = c.Close() {", fleetEdgeUnresolvedReceiver},
			{"UseCallInForInit", "for err = c.Close(); flag; c = local {", fleetEdgeVerified},
			{"UseVarInitShadow", "var c = &Local{err: c.Close()}", fleetEdgeVerified},
			{"UseVarInitShadow", "_ = c.Close()", fleetEdgeNoMatch},
			{"UseVarInitShadowMultiLine", "err: c.Close(),", fleetEdgeVerified},
			{"UseVarInitMultiSpec", "c = &Local{err: c.Close()}", fleetEdgeVerified},
			{"UseVarInitParallel", "var c, d = &Local{err: c.Close()}, c", fleetEdgeVerified},
			{"UseVarInitClosureOuter", "return c.Close()", fleetEdgeVerified},
			{"UseVarInitClosureShadow", "return c.Close()", fleetEdgeNoMatch},
			{"UseVarInitSideEffectReassign", "_ = c.Close()", fleetEdgeUnresolvedReceiver},
			{"UseForCondSideEffectReassign", "_ = c.Close()", fleetEdgeUnresolvedReceiver},
			{"UseForBodyLaterAssign", "_ = c.Close()", fleetEdgeUnresolvedReceiver},
			{"UseCallInForPostWithPrevPostWrite", "err, c = c.Close(), p", fleetEdgeUnresolvedReceiver},
			{"UseForBodySingleLineTrailingAssign", "for i := 0; i < 2; i++ { c.Close(); c = &Local{} }", fleetEdgeUnresolvedReceiver},
			{"UseForBodySingleLineLeadingAssign", "for i := 0; i < 2; i++ { c = &Local{}; c.Close() }", fleetEdgeNoMatch},
			{"UseForBodySingleLineMultipleCallsTrailingAssign", "for i := 0; i < 2; i++ { c.Close(); c = &Local{}; c.Close() }", fleetEdgeUnresolvedReceiver},
			{"UseForBodySingleLineLocalThenProvider", "for i := 0; i < 2; i++ { c = &Local{}; c.Close(); c = p; c.Close() }", fleetEdgeVerified},
			{"UseForBodyLocalThenSameLineProviderAfterLoop", "for i := 0; i < 2; i++ { c.Close() }; c = p; c.Close()", fleetEdgeVerified},
			{"UseForInitLocalThenSameLineBodyProvider", "for _ = c.Close(); flag; { c = p; c.Close(); break }", fleetEdgeVerified},
		}

		lines := strings.Split(src, "\n")
		findLineInFunc := func(funcName, substr string) int {
			inFunc := false
			for i, line := range lines {
				if strings.HasPrefix(line, "func "+funcName+"(") {
					inFunc = true
					continue
				}
				if inFunc && strings.HasPrefix(line, "}") {
					break
				}
				if inFunc && strings.Contains(line, substr) {
					return i + 1
				}
			}
			t.Fatalf("substr %q not found in func %s", substr, funcName)
			return 0
		}

		files := make(map[string]*parsedGoConsumerFile)
		pkgs := make(map[goPkgCacheKey]*parsedGoConsumerPkg)
		for _, tc := range cases {
			edge := search.CodeGraphEdgeHit{
				Path:                "use.go",
				Lang:                "go",
				Line:                findLineInFunc(tc.caller, tc.needle),
				CallerName:          tc.caller,
				CalleeName:          "Close",
				CalleeQualifiedName: "c.Close",
			}
			if got := classifyFleetEdge(context.Background(), edge, prov, sym, consumerRoot, files, pkgs); got != tc.want {
				t.Errorf("%s (%q, line %d): classifyFleetEdge = %v, want %v", tc.caller, tc.needle, edge.Line, got, tc.want)
			}
		}
	})

	t.Run("DotImportDeclScope", func(t *testing.T) {
		tmp := t.TempDir()
		consumerRootDir := filepath.Join(tmp, "consumer")
		if err := os.MkdirAll(consumerRootDir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := `package dotuse

import . "example.com/provider"

func DotShortVarRHS() {
	Fetch := Fetch()
	_ = Fetch
}

func DotShortVarThenCall() {
	Fetch := Fetch()
	_ = Fetch()
}

func DotVarRHS() {
	var Fetch = Fetch()
	_ = Fetch
}

func DotVarThenCall() {
	var Fetch = Fetch()
	_ = Fetch()
}

func DotParamShadow(Fetch func() int) {
	Fetch := Fetch()
	_ = Fetch
}

func DotOuterLocalShadow() {
	Fetch := func() int { return 1 }
	{
		Fetch := Fetch()
		_ = Fetch
	}
}
`
		pkgShadowSrc := `package dotuse

import . "example.com/provider"

var Fetch = func() int { return 1 }

func DotPkgVarShadow() {
	_ = Fetch()
}
`
		fleetWriteFile(t, consumerRootDir, "dotuse/use.go", src)
		fleetWriteFile(t, consumerRootDir, "dotpkg/use.go", pkgShadowSrc)
		consumerRoot, err := os.OpenRoot(consumerRootDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = consumerRoot.Close() }()

		prov := fleetProviderIdentity{
			selfRepo:      "snissn/provider",
			modulePath:    "example.com/provider",
			repoBase:      "provider",
			pkgImportPath: map[string]string{".": "example.com/provider"},
			declaredPkg:   map[string]string{".": "provider"},
		}
		sym := fleetTargetSymbol{
			name:       "Fetch",
			query:      "Fetch",
			kind:       "function",
			path:       "api.go",
			changeKind: "modified",
		}

		cases := []struct {
			file   string
			body   string
			caller string
			needle string
			want   fleetEdgeMatch
		}{
			{"dotuse/use.go", src, "DotShortVarRHS", "Fetch := Fetch()", fleetEdgeVerified},
			{"dotuse/use.go", src, "DotShortVarThenCall", "Fetch := Fetch()", fleetEdgeVerified},
			{"dotuse/use.go", src, "DotShortVarThenCall", "_ = Fetch()", fleetEdgeNoMatch},
			{"dotuse/use.go", src, "DotVarRHS", "var Fetch = Fetch()", fleetEdgeVerified},
			{"dotuse/use.go", src, "DotVarThenCall", "var Fetch = Fetch()", fleetEdgeVerified},
			{"dotuse/use.go", src, "DotVarThenCall", "_ = Fetch()", fleetEdgeNoMatch},
			{"dotuse/use.go", src, "DotParamShadow", "Fetch := Fetch()", fleetEdgeNoMatch},
			{"dotuse/use.go", src, "DotOuterLocalShadow", "Fetch := Fetch()", fleetEdgeNoMatch},
			{"dotpkg/use.go", pkgShadowSrc, "DotPkgVarShadow", "_ = Fetch()", fleetEdgeNoMatch},
		}

		findLineInFunc := func(body, funcName, substr string) int {
			lines := strings.Split(body, "\n")
			inFunc := false
			for i, line := range lines {
				if strings.HasPrefix(line, "func "+funcName+"(") {
					inFunc = true
					continue
				}
				if inFunc && strings.HasPrefix(line, "}") {
					break
				}
				if inFunc && strings.Contains(line, substr) {
					return i + 1
				}
			}
			t.Fatalf("substr %q not found in func %s", substr, funcName)
			return 0
		}

		files := make(map[string]*parsedGoConsumerFile)
		pkgs := make(map[goPkgCacheKey]*parsedGoConsumerPkg)
		for _, tc := range cases {
			edge := search.CodeGraphEdgeHit{
				Path:                tc.file,
				Lang:                "go",
				Line:                findLineInFunc(tc.body, tc.caller, tc.needle),
				CallerName:          tc.caller,
				CalleeName:          "Fetch",
				CalleeQualifiedName: "Fetch",
			}
			if got := classifyFleetEdge(context.Background(), edge, prov, sym, consumerRoot, files, pkgs); got != tc.want {
				t.Errorf("%s (%q, line %d): classifyFleetEdge = %v, want %v", tc.caller, tc.needle, edge.Line, got, tc.want)
			}
		}
	})
}

func TestFleetImpact_ModifiedAPIRetainsBaseIdentity(t *testing.T) {
	setFleetImpactTimeoutForTest(t, 5*time.Second)
	tmp := t.TempDir()

	// Provider renames both module path (old -> new) and declared package (oldpkg -> newpkg)
	// alongside changing Hello's signature.
	repoProvider := filepath.Join(tmp, "provider")
	if err := os.MkdirAll(repoProvider, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetRunGit(t, repoProvider, "init", "-b", "main")
	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/old\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "pkg/api.go", "package oldpkg\n\nfunc Hello(a int) int { return a }\n")
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "base")
	baseSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	fleetWriteFile(t, repoProvider, "go.mod", "module example.com/new\n\ngo 1.24\n")
	fleetWriteFile(t, repoProvider, "pkg/api.go", "package newpkg\n\nfunc Hello(a, b int) int { return a + b }\n")
	fleetRunGit(t, repoProvider, "add", ".")
	fleetRunGit(t, repoProvider, "commit", "-m", "rename module/pkg and modify sig")
	headSHA := fleetRunGit(t, repoProvider, "rev-parse", "HEAD")

	stProvider := fleetOpenAndSync(t, repoProvider)
	selfTarget := &RepoTarget{Name: "snissn/provider", Store: stProvider}
	selfTarget.Engine = search.NewEngine(stProvider)

	symMod := fleetTargetSymbol{name: "Hello", query: "Hello", kind: "function", path: "pkg/api.go", changeKind: "modified"}
	symAdded := fleetTargetSymbol{name: "Added", query: "Added", kind: "function", path: "pkg/api.go", changeKind: "added"}
	symRemoved := fleetTargetSymbol{name: "Hello", query: "Hello", kind: "function", path: "pkg/api.go", changeKind: "removed"}

	prov := buildFleetProviderIdentity(
		context.Background(),
		selfTarget,
		"snissn/provider",
		[]fleetTargetSymbol{symMod, symAdded, symRemoved},
		&search.ReviewSnapshot{BaseCommit: baseSHA, VerifiedCommit: headSHA},
	)
	if prov.pkgImportPath["pkg"] != "example.com/new/pkg" || prov.declaredPkg["pkg"] != "newpkg" {
		t.Fatalf("unexpected head identity: imp=%q pkg=%q", prov.pkgImportPath["pkg"], prov.declaredPkg["pkg"])
	}
	if prov.basePkgImportPath["pkg"] != "example.com/old/pkg" || prov.baseDeclaredPkg["pkg"] != "oldpkg" {
		t.Fatalf("unexpected base identity: imp=%q pkg=%q", prov.basePkgImportPath["pkg"], prov.baseDeclaredPkg["pkg"])
	}

	consumerDir := filepath.Join(tmp, "consumer")
	if err := os.MkdirAll(consumerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fleetWriteFile(t, consumerDir, "old.go", `package c
import "example.com/old/pkg"
func UseOld() { _ = oldpkg.Hello(1) }
`)
	fleetWriteFile(t, consumerDir, "new.go", `package c
import "example.com/new/pkg"
func UseNew() { _ = newpkg.Hello(1, 2) }
`)
	fleetWriteFile(t, consumerDir, "old_alias.go", `package c
import o "example.com/old/pkg"
func UseOldAlias() { _ = o.Hello(1) }
`)
	fleetWriteFile(t, consumerDir, "old_dot.go", `package c
import . "example.com/old/pkg"
func UseOldDot() { _ = Hello(1) }
`)
	fleetWriteFile(t, consumerDir, "unrelated.go", `package c
import "example.com/unrelated/pkg"
func UseUnrelated() { _ = pkg.Hello(1) }
`)
	consumerRoot, err := os.OpenRoot(consumerDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = consumerRoot.Close() }()

	files := make(map[string]*parsedGoConsumerFile)
	pkgs := make(map[goPkgCacheKey]*parsedGoConsumerPkg)
	checks := []struct {
		name string
		edge search.CodeGraphEdgeHit
		sym  fleetTargetSymbol
		want fleetEdgeMatch
	}{
		{"modified-old-module", search.CodeGraphEdgeHit{Path: "old.go", Lang: "go", Line: 3, CallerName: "UseOld", CalleeName: "Hello", CalleeQualifiedName: "oldpkg.Hello"}, symMod, fleetEdgeVerified},
		{"modified-new-module", search.CodeGraphEdgeHit{Path: "new.go", Lang: "go", Line: 3, CallerName: "UseNew", CalleeName: "Hello", CalleeQualifiedName: "newpkg.Hello"}, symMod, fleetEdgeVerified},
		{"modified-old-alias", search.CodeGraphEdgeHit{Path: "old_alias.go", Lang: "go", Line: 3, CallerName: "UseOldAlias", CalleeName: "Hello", CalleeQualifiedName: "o.Hello"}, symMod, fleetEdgeVerified},
		{"modified-old-dot", search.CodeGraphEdgeHit{Path: "old_dot.go", Lang: "go", Line: 3, CallerName: "UseOldDot", CalleeName: "Hello", CalleeQualifiedName: "Hello"}, symMod, fleetEdgeVerified},
		{"modified-unrelated", search.CodeGraphEdgeHit{Path: "unrelated.go", Lang: "go", Line: 3, CallerName: "UseUnrelated", CalleeName: "Hello", CalleeQualifiedName: "pkg.Hello"}, symMod, fleetEdgeNoMatch},
		{"added-rejects-base", search.CodeGraphEdgeHit{Path: "old.go", Lang: "go", Line: 3, CallerName: "UseOld", CalleeName: "Added", CalleeQualifiedName: "oldpkg.Added"}, symAdded, fleetEdgeNoMatch},
		{"removed-accepts-base", search.CodeGraphEdgeHit{Path: "old.go", Lang: "go", Line: 3, CallerName: "UseOld", CalleeName: "Hello", CalleeQualifiedName: "oldpkg.Hello"}, symRemoved, fleetEdgeVerified},
		{"removed-rejects-head", search.CodeGraphEdgeHit{Path: "new.go", Lang: "go", Line: 3, CallerName: "UseNew", CalleeName: "Hello", CalleeQualifiedName: "newpkg.Hello"}, symRemoved, fleetEdgeNoMatch},
	}
	for _, tc := range checks {
		if got := classifyFleetEdge(context.Background(), tc.edge, prov, tc.sym, consumerRoot, files, pkgs); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Same module path with declared package rename (oldpkg -> newpkg), including
	// collision guard when another import claims oldpkg.
	provSameMod := fleetProviderIdentity{
		selfRepo:          "snissn/provider",
		repoBase:          "provider",
		pkgImportPath:     map[string]string{"pkg": "example.com/same/pkg"},
		declaredPkg:       map[string]string{"pkg": "newpkg"},
		basePkgImportPath: map[string]string{"pkg": "example.com/same/pkg"},
		baseDeclaredPkg:   map[string]string{"pkg": "oldpkg"},
	}
	fleetWriteFile(t, consumerDir, "same_old.go", `package c
import "example.com/same/pkg"
func UseSameOld() { _ = oldpkg.Hello(1) }
`)
	fleetWriteFile(t, consumerDir, "same_new.go", `package c
import "example.com/same/pkg"
func UseSameNew() { _ = newpkg.Hello(1, 2) }
`)
	fleetWriteFile(t, consumerDir, "same_collision.go", `package c
import (
	"example.com/same/pkg"
	"example.com/other/oldpkg"
)
func UseCollision() { _ = oldpkg.Hello(1) }
`)
	fleetWriteFile(t, consumerDir, "same_new_collision.go", `package c
import (
	"example.com/same/pkg"
	"example.com/other/newpkg"
)
func UseNewCollision() { _ = newpkg.Hello(1) }
`)
	sameChecks := []struct {
		name string
		edge search.CodeGraphEdgeHit
		want fleetEdgeMatch
	}{
		{"same-mod-oldpkg", search.CodeGraphEdgeHit{Path: "same_old.go", Lang: "go", Line: 3, CallerName: "UseSameOld", CalleeName: "Hello", CalleeQualifiedName: "oldpkg.Hello"}, fleetEdgeVerified},
		{"same-mod-newpkg", search.CodeGraphEdgeHit{Path: "same_new.go", Lang: "go", Line: 3, CallerName: "UseSameNew", CalleeName: "Hello", CalleeQualifiedName: "newpkg.Hello"}, fleetEdgeVerified},
		{"same-mod-oldpkg-collision", search.CodeGraphEdgeHit{Path: "same_collision.go", Lang: "go", Line: 6, CallerName: "UseCollision", CalleeName: "Hello", CalleeQualifiedName: "oldpkg.Hello"}, fleetEdgeNoMatch},
		{"same-mod-newpkg-collision", search.CodeGraphEdgeHit{Path: "same_new_collision.go", Lang: "go", Line: 6, CallerName: "UseNewCollision", CalleeName: "Hello", CalleeQualifiedName: "newpkg.Hello"}, fleetEdgeNoMatch},
	}
	for _, tc := range sameChecks {
		if got := classifyFleetEdge(context.Background(), tc.edge, provSameMod, symMod, consumerRoot, files, pkgs); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
