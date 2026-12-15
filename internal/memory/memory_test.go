package memory_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestSecretScanningGate(t *testing.T) {
	bad := []string{
		"token is ghp_1234567890abcdef1234567890abcdef1234",
		"aws key AKIAIOSFODNN7EXAMPLE",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA\n-----END RSA PRIVATE KEY-----",
		"api_key = \"sk-proj-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789\"",
		"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U",
		"password = \"Xy7!kL9mQp2vRz8W\"",
		`{"api_key": "Xy7!kL9mQp2vRz8W"}`,
	}
	for _, s := range bad {
		if err := memory.ScanSecrets(s); err == nil {
			t.Fatalf("expected secret gate to reject %q", s)
		}
	}

	ok := []string{
		"Use TreeDB CommandWAL profile for vector column stores.",
		"Set api_key = \"YOUR_API_KEY_EXAMPLE\" in local dev config.",
		"shrink_folio_list in mm/vmscan.c manages page reclamation.",
	}
	for _, s := range ok {
		if err := memory.ScanSecrets(s); err != nil {
			t.Fatalf("unexpected secret rejection for benign text %q: %v", s, err)
		}
	}
}

func TestRedactSecrets_PreservesPromptText(t *testing.T) {
	longPrefix := strings.Repeat("Analyze the B+Tree page split invariants in TreeDB. ", 12) // > 600 runes
	longSuffix := strings.Repeat("Summarize compaction debt and value-log reachability. ", 12)

	cases := []struct {
		name       string
		input      string
		wantSecret string
		wantChange bool
	}{
		{
			name:       "github_token_in_long_prompt",
			input:      longPrefix + "token=ghp_1234567890abcdef1234567890abcdef1234 " + longSuffix,
			wantSecret: "ghp_1234567890abcdef1234567890abcdef1234",
			wantChange: true,
		},
		{
			name:       "openai_key_in_json_args",
			input:      `{"prompt": "` + longPrefix + `", "key": "sk-proj-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789", "tail": "` + longSuffix + `"}`,
			wantSecret: "sk-proj-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789",
			wantChange: true,
		},
		{
			name:       "pem_private_key_block",
			input:      longPrefix + "\n-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA1234567890SECRETBODY\n-----END RSA PRIVATE KEY-----\n" + longSuffix,
			wantSecret: "MIIEpAIBAAKCAQEA1234567890SECRETBODY",
			wantChange: true,
		},
		{
			name:       "generic_high_entropy_password",
			input:      longPrefix + `password = "Xy7!kL9mQp2vRz8W" ` + longSuffix,
			wantSecret: "Xy7!kL9mQp2vRz8W",
			wantChange: true,
		},
		{
			name:       "placeholder_preserved_unchanged",
			input:      longPrefix + `api_key = "YOUR_API_KEY_EXAMPLE" ` + longSuffix,
			wantSecret: "",
			wantChange: false,
		},
		{
			name:       "benign_long_prompt_unchanged",
			input:      longPrefix + longSuffix,
			wantSecret: "",
			wantChange: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := memory.RedactSecrets(tc.input)
			if changed != tc.wantChange {
				t.Fatalf("changed = %v, want %v (got=%q)", changed, tc.wantChange, got)
			}
			if !strings.Contains(got, longPrefix) {
				t.Fatalf("long prefix was truncated or altered")
			}
			if !strings.Contains(got, longSuffix) {
				t.Fatalf("long suffix was truncated or altered")
			}
			if tc.wantChange {
				if !strings.Contains(got, "[REDACTED]") {
					t.Fatalf("expected [REDACTED] marker in output")
				}
				if tc.wantSecret != "" && strings.Contains(got, tc.wantSecret) {
					t.Fatalf("raw secret %q leaked into redacted output", tc.wantSecret)
				}
				if err := memory.ScanSecrets(got); err != nil {
					t.Fatalf("redacted output still triggered ScanSecrets: %v", err)
				}
			} else if got != tc.input {
				t.Fatalf("expected unchanged text when changed=false")
			}
		})
	}
}

func TestRedactSecrets_UnicodeIncompletePEMAndQuotedPassphrases(t *testing.T) {
	// 1. Unicode case-folding keywords (U+212A Kelvin sign 'K', U+017F long s 'ſ')
	// must not bypass mayContainGenericSecretKeyword prefilter.
	unicodeCases := []struct {
		name   string
		input  string
		secret string
	}{
		{
			name:   "kelvin_sign_api_key",
			input:  "api_\u212aey = \"Xy7!kL9mQp2vRz8W\"",
			secret: "Xy7!kL9mQp2vRz8W",
		},
		{
			name:   "long_s_password",
			input:  "pa\u017f\u017fword = \"Xy7!kL9mQp2vRz8W\"",
			secret: "Xy7!kL9mQp2vRz8W",
		},
	}
	for _, tc := range unicodeCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := memory.ScanSecrets(tc.input); err == nil {
				t.Fatalf("ScanSecrets bypassed on Unicode case-fold input %q", tc.input)
			}
			got, changed := memory.RedactSecrets(tc.input)
			if !changed || strings.Contains(got, tc.secret) || !strings.Contains(got, "[REDACTED]") {
				t.Fatalf("RedactSecrets(%q) = (%q, %v), expected secret redacted", tc.input, got, changed)
			}
		})
	}

	// 2. Incomplete PEM private-key block without END footer must redact header
	// AND key body bytes completely.
	t.Run("incomplete_pem_private_key_block", func(t *testing.T) {
		body := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC99887766"
		input := "prefix context\n-----BEGIN RSA PRIVATE KEY-----\n" + body + "\nmoreKeyBytes123456"
		got, changed := memory.RedactSecrets(input)
		if !changed {
			t.Fatalf("expected incomplete PEM block to be redacted")
		}
		if !strings.HasPrefix(got, "prefix context\n") {
			t.Fatalf("expected prefix preserved, got %q", got)
		}
		if strings.Contains(got, body) || strings.Contains(got, "moreKeyBytes123456") || strings.Contains(got, "BEGIN RSA PRIVATE KEY") {
			t.Fatalf("incomplete PEM key body leaked into output: %q", got)
		}
		if !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] marker in output: %q", got)
		}
		if err := memory.ScanSecrets(got); err != nil {
			t.Fatalf("redacted incomplete PEM still triggered ScanSecrets: %v", err)
		}
	})

	// 3. Complete quoted credential values with spaces (including first word < 16 chars)
	// must be completely redacted while preserving surrounding JSON and placeholders.
	t.Run("quoted_passphrase_with_spaces", func(t *testing.T) {
		input := `{"user": "alice", "password": "my secret pass phrase", "note": "keep this"}`
		got, changed := memory.RedactSecrets(input)
		want := `{"user": "alice", "password": "[REDACTED]", "note": "keep this"}`
		if !changed || got != want {
			t.Fatalf("RedactSecrets = (%q, %v), want (%q, true)", got, changed, want)
		}
	})

	t.Run("quoted_placeholders_preserved", func(t *testing.T) {
		placeholders := []string{
			`{"password": "<redacted>", "user": "alice"}`,
			`{"api_key": "your-api-key", "env": "dev"}`,
			`api_key = "YOUR_API_KEY_EXAMPLE"`,
		}
		for _, in := range placeholders {
			got, changed := memory.RedactSecrets(in)
			if changed || got != in {
				t.Fatalf("placeholder %q was unexpectedly modified: (%q, %v)", in, got, changed)
			}
		}
	})
}

func TestAgentMemoryRetainRecallDriftVersioningAndReopen(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "wal.go"), []byte("package wal\nfunc SyncWAL() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "stable.go"), []byte("package wal\nfunc Stable() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "initial")
	baseSHA := runGit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	svc := memory.NewService(st)
	ctx := context.Background()

	// 1. Secret scanning rejects secret before persistence
	if _, err := svc.Retain(ctx, memory.RetainInput{
		Title: "Bad secret",
		Body:  "Do not store ghp_1234567890abcdef1234567890abcdef1234",
	}); err == nil {
		t.Fatal("expected Retain to reject GitHub token")
	}

	// 2. Retain a code-linked memory at baseSHA (auto-captures HEAD)
	m1, err := svc.Retain(ctx, memory.RetainInput{
		Kind:          "gotcha",
		Title:         "WAL sync lock ordering",
		Body:          "Always acquire gitPollMu before syncMu when invoking SyncWAL to avoid deadlock.",
		Tags:          []string{"concurrency", "wal"},
		LinkedPaths:   []string{"wal.go", "stable.go"},
		LinkedSymbols: []string{"SyncWAL"},
	})
	if err != nil {
		t.Fatalf("Retain m1: %v", err)
	}
	if m1.Version != 1 || !m1.Active || m1.LinkedCommitSHA != baseSHA {
		t.Fatalf("unexpected m1: %+v", m1)
	}

	// 3. Recall at baseSHA -> no drift warning
	rec1, err := svc.Recall(ctx, memory.RecallOptions{
		Query: "gitPollMu SyncWAL",
		Ref:   baseSHA,
	})
	if err != nil {
		t.Fatalf("Recall baseSHA: %v", err)
	}
	if len(rec1.Memories) != 1 || rec1.Memories[0].ID != m1.ID || rec1.Memories[0].StaleCodeWarning {
		t.Fatalf("unexpected recall at baseSHA: %+v", rec1.Memories)
	}

	// 4. Modify wal.go in a new commit -> Recall MUST trigger stale_code_warning on wal.go only
	if err := os.WriteFile(filepath.Join(repoDir, "wal.go"), []byte("package wal\nfunc SyncWAL() { /* refactored */ }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "refactor wal.go")
	headSHA := runGit(t, repoDir, "rev-parse", "HEAD")

	recDrift, err := svc.Recall(ctx, memory.RecallOptions{
		Query: "SyncWAL",
		Ref:   headSHA,
	})
	if err != nil {
		t.Fatalf("Recall headSHA: %v", err)
	}
	if len(recDrift.Memories) != 1 || !recDrift.Memories[0].StaleCodeWarning {
		t.Fatalf("expected stale_code_warning=true after wal.go changed, got %+v", recDrift.Memories)
	}
	if len(recDrift.Memories[0].ChangedPaths) != 1 || recDrift.Memories[0].ChangedPaths[0] != "wal.go" {
		t.Fatalf("expected changed_paths=[wal.go], got %+v", recDrift.Memories[0].ChangedPaths)
	}

	// 5. Supersede m1 with v2 -> m1 becomes inactive with SupersededBy=m2.ID
	m2, err := svc.Retain(ctx, memory.RetainInput{
		Kind:            "gotcha",
		Title:           "WAL sync lock ordering v2",
		Body:            "Refactored SyncWAL uses a single mutex now; gitPollMu ordering still applies.",
		Tags:            []string{"concurrency", "wal"},
		LinkedPaths:     []string{"wal.go"},
		LinkedCommitSHA: headSHA,
		SupersedesID:    m1.ID,
	})
	if err != nil {
		t.Fatalf("Retain m2: %v", err)
	}
	if m2.Version != 2 || m2.SupersedesID != m1.ID {
		t.Fatalf("unexpected m2: %+v", m2)
	}

	// Active recall returns only m2 (no drift at headSHA)
	recActive, err := svc.Recall(ctx, memory.RecallOptions{Query: "SyncWAL", Ref: headSHA})
	if err != nil {
		t.Fatal(err)
	}
	if len(recActive.Memories) != 1 || recActive.Memories[0].ID != m2.ID || recActive.Memories[0].StaleCodeWarning {
		t.Fatalf("expected only m2 active without drift, got %+v", recActive.Memories)
	}

	// IncludeInactive returns both versions (preserving audit history)
	recAll, err := svc.Recall(ctx, memory.RecallOptions{
		LinkedPath:      "wal.go",
		IncludeInactive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(recAll.Memories) != 2 {
		t.Fatalf("expected 2 versions with IncludeInactive, got %d", len(recAll.Memories))
	}

	// 6. Close and reopen store -> memories persist cleanly
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	svc2 := memory.NewService(st2)

	reopened, err := svc2.Recall(ctx, memory.RecallOptions{Tag: "wal"})
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.Memories) != 1 || reopened.Memories[0].ID != m2.ID {
		t.Fatalf("expected m2 persisted across reopen, got %+v", reopened.Memories)
	}

	// 7. Invalidate m2 -> active recall returns 0
	inv, err := svc2.Invalidate(ctx, memory.InvalidateInput{ID: m2.ID, Reason: "no longer applicable"})
	if err != nil {
		t.Fatalf("Invalidate: %v", err)
	}
	if inv.Active || inv.InvalidatedReason != "no longer applicable" {
		t.Fatalf("unexpected invalidated view: %+v", inv)
	}
	afterInv, err := svc2.Recall(ctx, memory.RecallOptions{Tag: "wal"})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterInv.Memories) != 0 {
		t.Fatalf("expected 0 active memories after invalidate, got %+v", afterInv.Memories)
	}

	// 8. Additional security & filter correctness regressions:
	// - Secret in namespace rejected (both lowercase and case-sensitive tokens)
	if _, err := svc2.Retain(ctx, memory.RetainInput{
		Namespace: "ghp_1234567890abcdef1234567890abcdef1234",
		Body:      "benign body",
	}); err == nil {
		t.Fatal("expected secret in namespace to be rejected")
	}
	if _, err := svc2.Retain(ctx, memory.RetainInput{
		Namespace: "AKIAIOSFODNN7EXAMPLE",
		Body:      "benign body",
	}); err == nil {
		t.Fatal("expected case-sensitive AWS key in namespace to be rejected")
	}
	// - Case-sensitive secret in tags rejected before lowercasing
	if _, err := svc2.Retain(ctx, memory.RetainInput{
		Body: "benign body",
		Tags: []string{"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"},
	}); err == nil {
		t.Fatal("expected case-sensitive JWT in tags to be rejected")
	}
	// - Invalid git range in linked_commit_sha rejected fail-closed
	if _, err := svc2.Retain(ctx, memory.RetainInput{
		Body:            "benign body",
		LinkedPaths:     []string{"wal.go"},
		LinkedCommitSHA: "HEAD..HEAD",
	}); err == nil {
		t.Fatal("expected invalid linked_commit_sha range to be rejected")
	}
	// - Traversal / absolute linked_paths rejected on Retain and Recall
	if _, err := svc2.Retain(ctx, memory.RetainInput{
		Body:        "benign body",
		LinkedPaths: []string{"../etc/passwd"},
	}); err == nil {
		t.Fatal("expected traversal linked_path to be rejected")
	}
	if _, err := svc2.Recall(ctx, memory.RecallOptions{LinkedPath: "//etc/passwd"}); err == nil {
		t.Fatal("expected absolute linked_path filter to be rejected")
	}
	// - Case-insensitive namespace consistency between Retain and metadata-only Recall
	nsMem, err := svc2.Retain(ctx, memory.RetainInput{
		Namespace: "repo:Acme/Project",
		Body:      "mixed case namespace recall check",
	})
	if err != nil {
		t.Fatalf("Retain mixed-case ns: %v", err)
	}
	nsRec, err := svc2.Recall(ctx, memory.RecallOptions{Namespace: "repo:acme/project"})
	if err != nil {
		t.Fatalf("Recall lowercase ns: %v", err)
	}
	if len(nsRec.Memories) != 1 || nsRec.Memories[0].ID != nsMem.ID {
		t.Fatalf("expected mixed-case namespace recall hit, got %+v", nsRec.Memories)
	}
	// - Scalar pre-filtering in lexical Recall: 70 inactive versions must NOT crowd out active memory
	var prevID string
	for i := 0; i < 70; i++ {
		m, err := svc2.Retain(ctx, memory.RetainInput{
			Namespace:    "crowdtest",
			Body:         "crowded_token_shared invariant detail",
			SupersedesID: prevID,
		})
		if err != nil {
			t.Fatalf("crowdtest retain %d: %v", i, err)
		}
		prevID = m.ID
	}
	crowdRec, err := svc2.Recall(ctx, memory.RecallOptions{
		Namespace: "crowdtest",
		Query:     "crowded_token_shared",
		TopK:      5,
	})
	if err != nil {
		t.Fatalf("crowdtest Recall: %v", err)
	}
	if len(crowdRec.Memories) != 1 || crowdRec.Memories[0].ID != prevID || crowdRec.Memories[0].Version != 70 {
		t.Fatalf("expected active v70 memory despite 69 inactive predecessors, got %+v", crowdRec.Memories)
	}
}

func TestMemoryPack_ChangedPathsDeterministic(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "a.go"), []byte("package pkg\nfunc A() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "b.go"), []byte("package pkg\nfunc B() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "c.go"), []byte("package pkg\nfunc C() int { return 3 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := memory.NewService(st)

	mA, err := svc.Retain(ctx, memory.RetainInput{
		Kind:            "fact",
		Title:           "Invariant A",
		Body:            "A must stay positive",
		LinkedPaths:     []string{"pkg/a.go"},
		LinkedCommitSHA: baseSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	mB, err := svc.Retain(ctx, memory.RetainInput{
		Kind:            "gotcha",
		Title:           "Gotcha B",
		Body:            "B relies on A",
		LinkedPaths:     []string{"pkg/b.go"},
		LinkedCommitSHA: baseSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Retain(ctx, memory.RetainInput{
		Kind:            "fact",
		Title:           "Unrelated C",
		Body:            "C is unrelated",
		LinkedPaths:     []string{"pkg/c.go"},
		LinkedCommitSHA: baseSHA,
	}); err != nil {
		t.Fatal(err)
	}

	// Modify pkg/a.go at headSHA so mA triggers [STALE CODE] while mB stays fresh.
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "a.go"), []byte("package pkg\nfunc A() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "pkg/a.go")
	runGit("commit", "-m", "edit a")
	headSHA := runGit("rev-parse", "HEAD")

	includeHandoff := false
	pack, err := svc.Pack(ctx, memory.PackOptions{
		ChangedPaths:   []string{"pkg/a.go", "pkg/b.go"},
		Ref:            headSHA,
		IncludeHandoff: &includeHandoff,
		MaxTokens:      2000,
	})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	if len(pack.Memories) != 2 {
		t.Fatalf("expected exactly 2 path-linked memories (a.go and b.go), got %d: %+v", len(pack.Memories), pack.Memories)
	}
	byID := make(map[string]memory.MemoryView, 2)
	for _, mv := range pack.Memories {
		byID[mv.ID] = mv
	}
	if !byID[mA.ID].StaleCodeWarning {
		t.Fatalf("expected StaleCodeWarning=true for modified pkg/a.go memory, got %+v", byID[mA.ID])
	}
	if byID[mB.ID].StaleCodeWarning {
		t.Fatalf("expected StaleCodeWarning=false for unmodified pkg/b.go memory, got %+v", byID[mB.ID])
	}
}

func TestRecall_SkipDriftCheckUnreachableCacheAndHandoffScan(t *testing.T) {
	ctx := context.Background()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}

	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")
	head1 := runGit(t, repoDir, "rev-parse", "HEAD")

	// Create a commit on a temporary branch, retain a memory linked to it, then
	// delete & GC the branch so the commit becomes genuinely unreachable (like a
	// rebased/squashed PR).
	runGit(t, repoDir, "checkout", "-b", "tmp-rebased")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() { _ = 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "main.go")
	runGit(t, repoDir, "commit", "-m", "temporary commit")
	unreachableSHA := runGit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := memory.NewService(st)

	if _, err := svc.Retain(ctx, memory.RetainInput{
		Kind:            "fact",
		Title:           "Squashed commit note",
		Body:            "Linked to main.go at unreachable commit",
		LinkedPaths:     []string{"main.go"},
		LinkedCommitSHA: unreachableSHA,
		DedupeMode:      "off",
	}); err != nil {
		t.Fatalf("Retain: %v", err)
	}

	// Switch back to main and prune tmp-rebased so unreachableSHA is gone from git.
	runGit(t, repoDir, "checkout", "main")
	runGit(t, repoDir, "branch", "-D", "tmp-rebased")
	runGit(t, repoDir, "reflog", "expire", "--expire=now", "--all")
	runGit(t, repoDir, "gc", "--prune=now")

	// Install a tiny git wrapper in PATH AFTER fixture setup to count `git diff-tree` calls.
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(tmp, "diff_tree.log")
	wrapper := fmt.Sprintf("#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"diff-tree\" ]; then\n    echo 1 >> %q\n    break\n  fi\ndone\nexec %q \"$@\"\n", logFile, realGit)
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	countDiffTree := func() int {
		b, err := os.ReadFile(logFile)
		if err != nil {
			return 0
		}
		n := 0
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if strings.TrimSpace(line) != "" {
				n++
			}
		}
		return n
	}

	// 1. First Recall spawns git diff-tree once and marks StaleCodeWarning=true.
	r1, err := svc.Recall(ctx, memory.RecallOptions{TopK: 10})
	if err != nil {
		t.Fatalf("Recall 1: %v", err)
	}
	if r1.CheckedCommitSHA != head1 || len(r1.Memories) != 1 || !r1.Memories[0].StaleCodeWarning {
		t.Fatalf("Recall 1 unexpected: sha=%q mems=%+v", r1.CheckedCommitSHA, r1.Memories)
	}
	if got := countDiffTree(); got != 1 {
		t.Fatalf("expected 1 git diff-tree call after Recall 1, got %d", got)
	}

	// 2. Second Recall within 60s TTL hits negative cache (still 1 git diff-tree call).
	r2, err := svc.Recall(ctx, memory.RecallOptions{TopK: 10})
	if err != nil {
		t.Fatalf("Recall 2: %v", err)
	}
	if len(r2.Memories) != 1 || !r2.Memories[0].StaleCodeWarning {
		t.Fatalf("Recall 2 unexpected: %+v", r2.Memories)
	}
	if got := countDiffTree(); got != 1 {
		t.Fatalf("expected negative cache hit (still 1 git diff-tree call), got %d", got)
	}

	// 3. SkipDriftCheck=true skips HEAD resolution and all drift checks.
	rSkip, err := svc.Recall(ctx, memory.RecallOptions{TopK: 10, SkipDriftCheck: true})
	if err != nil {
		t.Fatalf("Recall SkipDriftCheck: %v", err)
	}
	if rSkip.CheckedCommitSHA != "" || len(rSkip.Memories) != 1 || rSkip.Memories[0].StaleCodeWarning {
		t.Fatalf("SkipDriftCheck unexpected: sha=%q mems=%+v", rSkip.CheckedCommitSHA, rSkip.Memories)
	}
	if got := countDiffTree(); got != 1 {
		t.Fatalf("expected SkipDriftCheck to avoid git diff-tree (still 1), got %d", got)
	}

	// 4. Advancing HEAD invalidates negative cache automatically.
	if err := os.WriteFile(filepath.Join(repoDir, "extra.txt"), []byte("advance head\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "extra.txt")
	runGit(t, repoDir, "commit", "-m", "advance")
	head2 := runGit(t, repoDir, "rev-parse", "HEAD")
	if head2 == head1 {
		t.Fatalf("expected HEAD to advance")
	}
	r3, err := svc.Recall(ctx, memory.RecallOptions{TopK: 10})
	if err != nil {
		t.Fatalf("Recall 3 after HEAD advance: %v", err)
	}
	if r3.CheckedCommitSHA != head2 || len(r3.Memories) != 1 || !r3.Memories[0].StaleCodeWarning {
		t.Fatalf("Recall 3 unexpected: sha=%q mems=%+v", r3.CheckedCommitSHA, r3.Memories)
	}
	if got := countDiffTree(); got != 2 {
		t.Fatalf("expected HEAD advance to invalidate negative cache (2 git diff-tree calls), got %d", got)
	}

	// 5. Bounded handoff scan respects TopK and SinceUnix.
	for i := 0; i < 15; i++ {
		if _, err := svc.Handoff(ctx, memory.HandoffInput{
			Branch:        fmt.Sprintf("feat/h-%02d", i),
			TaskRef:       fmt.Sprintf("T-%d", i),
			Summary:       fmt.Sprintf("Handoff #%d", i),
			SourceAgentID: "agy-test",
		}); err != nil {
			t.Fatalf("Handoff %d: %v", i, err)
		}
	}
	hTop, err := svc.Recall(ctx, memory.RecallOptions{
		Tier:            "handoff",
		IncludeInactive: true,
		SkipDriftCheck:  true,
		TopK:            5,
	})
	if err != nil {
		t.Fatalf("Recall handoffs TopK=5: %v", err)
	}
	if len(hTop.Memories) != 5 {
		t.Fatalf("expected 5 handoffs, got %d", len(hTop.Memories))
	}
	hFuture, err := svc.Recall(ctx, memory.RecallOptions{
		Tier:            "handoff",
		IncludeInactive: true,
		SkipDriftCheck:  true,
		SinceUnix:       time.Now().UTC().Add(1 * time.Hour).Unix(),
		TopK:            5,
	})
	if err != nil {
		t.Fatalf("Recall handoffs future SinceUnix: %v", err)
	}
	if len(hFuture.Memories) != 0 {
		t.Fatalf("expected 0 handoffs for future SinceUnix, got %d", len(hFuture.Memories))
	}
}

func BenchmarkRecall_UnreachableDriftAndHandoffs(b *testing.B) {
	ctx := context.Background()

	b.Run("UnreachableDrift", func(b *testing.B) {
		tmp := b.TempDir()
		repoDir := filepath.Join(tmp, "repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			b.Fatal(err)
		}
		runGit := func(args ...string) string {
			b.Helper()
			cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				b.Fatalf("git %v: %v\n%s", args, err, string(out))
			}
			return strings.TrimSpace(string(out))
		}
		runGit("init", "-b", "main")
		if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
			b.Fatal(err)
		}
		runGit("add", ".")
		runGit("commit", "-m", "init")

		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			b.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, "data")
		cfg.DisableGitHub = true
		st, err := store.Open(cfg, false)
		if err != nil {
			b.Fatal(err)
		}
		defer st.Close()
		svc := memory.NewService(st)

		// 12 memories each linked to a distinct commit on a temporary branch that is
		// then deleted & pruned (mirroring rebased/squashed PR commits in production).
		runGit("checkout", "-b", "tmp-squash")
		for i := 0; i < 12; i++ {
			if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte(fmt.Sprintf("package main\nfunc main() { _ = %d }\n", i)), 0o644); err != nil {
				b.Fatal(err)
			}
			runGit("add", "main.go")
			runGit("commit", "-m", fmt.Sprintf("squash-%d", i))
			sha := runGit("rev-parse", "HEAD")
			if _, err := svc.Retain(ctx, memory.RetainInput{
				Kind:            "fact",
				Title:           fmt.Sprintf("Unreachable invariant %d", i),
				Body:            fmt.Sprintf("Fact %d referencing main.go from squashed commit", i),
				LinkedPaths:     []string{"main.go"},
				LinkedCommitSHA: sha,
				DedupeMode:      "off",
			}); err != nil {
				b.Fatalf("Retain %d: %v", i, err)
			}
		}
		runGit("checkout", "main")
		runGit("branch", "-D", "tmp-squash")
		runGit("reflog", "expire", "--expire=now", "--all")
		runGit("gc", "--prune=now")

		// Warm one call so reachable/subdir setup is outside timed loop.
		if _, err := svc.Recall(ctx, memory.RecallOptions{TopK: 20}); err != nil {
			b.Fatalf("warmup Recall: %v", err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := svc.Recall(ctx, memory.RecallOptions{TopK: 20})
			if err != nil {
				b.Fatalf("Recall: %v", err)
			}
			if len(res.Memories) != 12 {
				b.Fatalf("expected 12 memories, got %d", len(res.Memories))
			}
		}
	})

	b.Run("HandoffScan", func(b *testing.B) {
		tmp := b.TempDir()
		cfg := config.Config{
			DataDir:       filepath.Join(tmp, "data"),
			DisableGitHub: true,
			DisableWatch:  true,
		}
		st, err := store.Open(cfg, false)
		if err != nil {
			b.Fatal(err)
		}
		defer st.Close()
		svc := memory.NewService(st)

		// Populate 400 historical handoffs quickly via Retain(Tier:"handoff", DedupeMode:"off").
		for i := 0; i < 400; i++ {
			if _, err := svc.Retain(ctx, memory.RetainInput{
				Kind:          "fact",
				Tier:          "handoff",
				Title:         fmt.Sprintf("Handoff #%d", i),
				Body:          fmt.Sprintf("Handoff checkpoint #%d with context notes", i),
				Tags:          []string{fmt.Sprintf("branch:feat/branch-%03d", i%10), fmt.Sprintf("task:ISSUE#%d", i)},
				SourceAgentID: fmt.Sprintf("agent-%02d", i%4),
				DedupeMode:    "off",
			}); err != nil {
				b.Fatalf("Retain handoff %d: %v", i, err)
			}
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := svc.Recall(ctx, memory.RecallOptions{
				Tier:            "handoff",
				IncludeInactive: true,
				TopK:            20,
			})
			if err != nil {
				b.Fatalf("Recall handoffs: %v", err)
			}
			if len(res.Memories) != 20 {
				b.Fatalf("expected 20 handoffs, got %d", len(res.Memories))
			}
		}
	})
}
