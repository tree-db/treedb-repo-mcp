package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestDeriveAutoReviewMCPBaseURL(t *testing.T) {
	cases := []struct {
		addr    string
		tls     bool
		profile string
		want    string
		wantErr bool
	}{
		{"", false, "review", "", true},
		{"0.0.0.0:7337", false, "review", "http://127.0.0.1:7337/mcp?profile=review", false},
		{"[::]:7337", false, "", "http://127.0.0.1:7337/mcp?profile=review", false},
		{":8080", true, "review", "https://127.0.0.1:8080/mcp?profile=review", false},
		{"127.0.0.1:41234", false, "full", "http://127.0.0.1:41234/mcp", false},
	}
	for _, tc := range cases {
		got, err := DeriveAutoReviewMCPBaseURL(tc.addr, tc.tls, tc.profile)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("DeriveAutoReviewMCPBaseURL(%q) = %q, want error", tc.addr, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("DeriveAutoReviewMCPBaseURL(%q, %v, %q) = (%q, %v), want (%q, nil)", tc.addr, tc.tls, tc.profile, got, err, tc.want)
		}
	}
}

type fakeAutoReviewRunner struct {
	calls atomic.Int32
}

func (f *fakeAutoReviewRunner) Review(_ context.Context, req autoreview.ReviewRequest) (autoreview.ReviewOutput, error) {
	f.calls.Add(1)
	if req.Repo != "tree-db/demo" || req.PRNumber != 42 || !strings.Contains(req.MCPURL, "profile=review") {
		return autoreview.ReviewOutput{}, fmt.Errorf("unexpected review request: %+v", req)
	}
	return autoreview.ReviewOutput{
		Summary: "Verified org-discovered PR cleanly.",
		Findings: []autoreview.ReviewFinding{
			{Path: "main.go", Line: 3, Severity: "high", Title: "Demo finding", Body: "Details"},
		},
		InputTokens:  120,
		OutputTokens: 45,
		DurationMs:   25,
	}, nil
}

func TestMultiDaemon_OrgDiscoveryHydrationAndAutoReviewRun(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "demo-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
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
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	runGit("checkout", "-b", "pr-1")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {\n\tprintln(1)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "pr head")
	headSHA := runGit("rev-parse", "HEAD")
	runGit("update-ref", "refs/pull/42/head", headSHA)
	runGit("checkout", "main")
	runGit("remote", "add", "origin", repoDir)

	var searchHits, prHits atomic.Int32
	nowISO := time.Now().UTC().Format(time.RFC3339)
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/search/issues":
			searchHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"items":[{"number":42,"repository_url":"https://api.github.com/repos/tree-db/demo","created_at":%q,"updated_at":%q}]}`, nowISO, nowISO)
		case r.URL.Path == "/repos/tree-db/demo/pulls/42":
			prHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"number":42,"title":"Demo PR","body":"Body","html_url":"https://github.com/tree-db/demo/pull/42","draft":false,"created_at":%q,"updated_at":%q,"head":{"sha":%q},"base":{"sha":%q},"user":{"login":"alice","type":"User"}}`, nowISO, nowISO, headSHA, baseSHA)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ghSrv.Close()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "repo-data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.GitHubRepo = "tree-db/demo"

	orgDisc := true
	reg := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "control-db"),
		DisableTracesDB: true,
		AllowRepoAdmin:  true,
		AutoReview: &config.AutoReviewConfig{
			Enabled:            true,
			Mode:               config.AutoReviewModeShadow,
			Allowlist:          []string{"github.com/tree-db/*"},
			PollInterval:       "1h",
			MaxConcurrency:     1,
			Timeout:            "30s",
			SkipExistingBefore: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
			OrgDiscovery:       &orgDisc,
		},
	}

	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{{Name: "tree-db/demo", Config: cfg}}, "", "127.0.0.1:0", Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()

	// Fail closed before HTTP binds.
	if err := md.StartAutoReview(context.Background()); err == nil {
		t.Fatalf("expected StartAutoReview to fail closed when boundHTTPAddr is empty")
	}

	runner := &fakeAutoReviewRunner{}
	md.SetAutoReviewTestHooks(ghSrv.URL, ghSrv.Client(), runner, nil)
	md.mu.Lock()
	md.boundHTTPAddr = "127.0.0.1:47337"
	md.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := md.StartAutoReview(ctx); err != nil {
		t.Fatalf("StartAutoReview: %v", err)
	}

	submitted := md.PollAutoReviewOnce(ctx)
	if submitted != 1 {
		t.Fatalf("expected 1 submitted org-discovered PR, got %d (searchHits=%d prHits=%d)", submitted, searchHits.Load(), prHits.Load())
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		recs, err := md.AutoReviewStore().List(autoreview.ListFilter{Repo: "tree-db/demo", Limit: 10})
		if err == nil && len(recs) == 1 && recs[0].Status == autoreview.StatusShadow {
			if recs[0].FindingsCount != 1 || recs[0].HeadSHA != headSHA {
				t.Fatalf("unexpected shadow review record: %+v", recs[0])
			}
			// Second poll must neither re-hydrate unchanged PR via REST nor re-enqueue completed record.
			if sub2 := md.PollAutoReviewOnce(ctx); sub2 != 0 {
				t.Fatalf("expected 0 submissions on second poll for completed PR, got %d", sub2)
			}
			if gotHits := prHits.Load(); gotHits != 1 {
				t.Fatalf("expected hydration cache to keep REST prHits=1, got %d", gotHits)
			}
			// Simulate a previously dropped/unreviewed PR still in hydration cache
			// (no store record for its head SHA): next poll must retry it WITHOUT
			// issuing another REST hydration call.
			md.autoReviewMu.Lock()
			cached := md.autoReviewHydrated["tree-db/demo#42"]
			cached.cand.HeadSHA = baseSHA
			md.autoReviewHydrated["tree-db/demo#42"] = cached
			md.autoReviewMu.Unlock()
			if sub3 := md.PollAutoReviewOnce(ctx); sub3 != 1 {
				t.Fatalf("expected cached unreviewed PR to retry on next poll (submitted=1), got %d", sub3)
			}
			if gotHits := prHits.Load(); gotHits != 1 {
				t.Fatalf("expected cached retry to avoid repeat REST hydration (prHits=1), got %d", gotHits)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	recs, _ := md.AutoReviewStore().List(autoreview.ListFilter{Limit: 10})
	t.Fatalf("timed out waiting for shadow auto-review completion; runnerCalls=%d recs=%+v", runner.calls.Load(), recs)
}

func TestMultiDaemon_DoGitHubGET_ETagConditional304(t *testing.T) {
	var sawIfNoneMatch atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"org-etag-1"` {
			sawIfNoneMatch.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"org-etag-1"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()

	md := &MultiDaemon{
		autoReviewAPIBase:    srv.URL,
		autoReviewHTTPClient: srv.Client(),
	}
	target := srv.URL + "/search/issues?q=is:pr+is:open+org:tree-db"
	b1, s1, err := md.doGitHubGET(context.Background(), target)
	if err != nil || s1 != http.StatusOK || string(b1) != `{"items":[]}` {
		t.Fatalf("1st doGitHubGET failed: s=%d body=%q err=%v", s1, string(b1), err)
	}
	b2, s2, err := md.doGitHubGET(context.Background(), target)
	if err != nil || s2 != http.StatusOK || string(b2) != `{"items":[]}` {
		t.Fatalf("2nd doGitHubGET (304) failed: s=%d body=%q err=%v", s2, string(b2), err)
	}
	if sawIfNoneMatch.Load() != 1 {
		t.Fatalf("expected 1 conditional 304 hit, got %d", sawIfNoneMatch.Load())
	}
}

func TestMultiDaemon_AutoReviewShouldSkipPoll_InfraRetryBackoff(t *testing.T) {
	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	md := &MultiDaemon{autoReviewStore: st}
	cfg := config.AutoReviewConfig{Enabled: true, Allowlist: []string{"tree-db/*"}}
	headSHA := strings.Repeat("a", 40)
	baseSHA := strings.Repeat("b", 40)
	cand := autoreview.PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 99,
		BaseSHA:  baseSHA,
		HeadSHA:  headSHA,
	}

	outcome, err := st.TryClaim(cand.Repo, cand.PRNumber, cand.HeadSHA, autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeShadow,
		Runner:  config.AutoReviewRunnerPi,
	})
	if err != nil || !outcome.Claimed {
		t.Fatalf("TryClaim: claimed=%v err=%v", outcome.Claimed, err)
	}

	// Future RetryAfter must be skipped by daemon admission check.
	if _, err := st.MarkResult(outcome.Record.ID, autoreview.ResultUpdate{
		Status:     autoreview.StatusFailed,
		Error:      "autoreview: retryable runner error: opaque disconnect",
		RetryCount: 1,
		RetryAfter: time.Now().UTC().Add(10 * time.Minute).Unix(),
	}); err != nil {
		t.Fatalf("MarkResult future: %v", err)
	}
	if !md.autoReviewShouldSkipPoll(cand, cfg) {
		t.Fatal("expected autoReviewShouldSkipPoll=true before RetryAfter expires")
	}

	// Elapsed RetryAfter must be admitted for retry.
	if _, err := st.MarkResult(outcome.Record.ID, autoreview.ResultUpdate{
		Status:     autoreview.StatusFailed,
		Error:      "autoreview: retryable runner error: opaque disconnect",
		RetryCount: 1,
		RetryAfter: time.Now().UTC().Add(-5 * time.Second).Unix(),
	}); err != nil {
		t.Fatalf("MarkResult due: %v", err)
	}
	if md.autoReviewShouldSkipPoll(cand, cfg) {
		t.Fatal("expected autoReviewShouldSkipPoll=false once RetryAfter has elapsed")
	}

	// Terminal failed record (RetryAfter == 0) must stay skipped.
	if _, err := st.MarkResult(outcome.Record.ID, autoreview.ResultUpdate{
		Status:     autoreview.StatusFailed,
		Error:      "exhausted",
		RetryCount: 3,
		RetryAfter: 0,
	}); err != nil {
		t.Fatalf("MarkResult terminal: %v", err)
	}
	if !md.autoReviewShouldSkipPoll(cand, cfg) {
		t.Fatal("expected autoReviewShouldSkipPoll=true for terminal exhausted failure")
	}
}

func TestMultiDaemon_TriggerAutoReview_OmitsDefaultModeOverride(t *testing.T) {
	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	baseSHA := strings.Repeat("1", 40)
	headSHA := strings.Repeat("2", 40)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"title":"t","body":"b","html_url":"https://github.com/tree-db/demo/pull/77","state":"open","draft":false,"user":{"login":"dev","type":"User"},"base":{"sha":%q},"head":{"sha":%q}}`, baseSHA, headSHA)
	}))
	defer srv.Close()

	cfg := config.AutoReviewConfig{
		Enabled:   true,
		Mode:      config.AutoReviewModeComment,
		Allowlist: []string{"tree-db/*"},
	}
	mgr, err := autoreview.NewManager(autoreview.ManagerConfig{
		Store:           st,
		Config:          cfg,
		RepoDirResolver: func(context.Context, string) (string, error) { return "", nil },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	md := &MultiDaemon{
		regConfig:            config.RegistryConfig{AutoReview: &cfg},
		autoReviewStore:      st,
		autoReviewMgr:        mgr,
		autoReviewAPIBase:    srv.URL,
		autoReviewHTTPClient: srv.Client(),
	}

	// Pre-seed a due failed dry_run record.
	outcome, err := st.TryClaim("tree-db/demo", 77, headSHA, autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeDryRun,
		Runner:  config.AutoReviewRunnerPi,
	})
	if err != nil || !outcome.Claimed {
		t.Fatalf("TryClaim: claimed=%v err=%v", outcome.Claimed, err)
	}
	if _, err := st.MarkResult(outcome.Record.ID, autoreview.ResultUpdate{
		Status:     autoreview.StatusFailed,
		Mode:       config.AutoReviewModeDryRun,
		Error:      "autoreview: retryable runner error: transient",
		RetryCount: 1,
		RetryAfter: time.Now().UTC().Add(-5 * time.Second).Unix(),
	}); err != nil {
		t.Fatalf("MarkResult: %v", err)
	}

	// Trigger without modeOverride -> response reports the effective retry mode (dry_run),
	// and stored record retains dry_run.
	queuedRec, statusCode, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 77, "")
	if err != nil || statusCode != http.StatusAccepted {
		t.Fatalf("TriggerAutoReview: status=%d err=%v", statusCode, err)
	}
	if queuedRec.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("expected queued response mode=dry_run, got %q", queuedRec.Mode)
	}
	dupRec, dupStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 77, "")
	if err != nil || dupStatus != http.StatusAccepted || dupRec.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("expected duplicate response mode=dry_run status=202, got status=%d mode=%q err=%v", dupStatus, dupRec.Mode, err)
	}
	dupExplicit, dupExplicitStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 77, config.AutoReviewModeComment)
	if err != nil || dupExplicitStatus != http.StatusAccepted || dupExplicit.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("expected implicit-first retained mode=dry_run on explicit dup, got status=%d mode=%q err=%v", dupExplicitStatus, dupExplicit.Mode, err)
	}

	// Explicit-first comment trigger on a due dry_run failure retains "comment" for subsequent implicit duplicates.
	headSHA2 := strings.Repeat("3", 40)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"title":"t","body":"b","html_url":"https://github.com/tree-db/demo/pull/78","state":"open","draft":false,"user":{"login":"dev","type":"User"},"base":{"sha":%q},"head":{"sha":%q}}`, baseSHA, headSHA2)
	}))
	defer srv2.Close()
	md.autoReviewAPIBase = srv2.URL
	outcome2, err := st.TryClaim("tree-db/demo", 78, headSHA2, autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeDryRun,
		Runner:  config.AutoReviewRunnerPi,
	})
	if err != nil || !outcome2.Claimed {
		t.Fatalf("TryClaim #78: claimed=%v err=%v", outcome2.Claimed, err)
	}
	if _, err := st.MarkResult(outcome2.Record.ID, autoreview.ResultUpdate{
		Status:     autoreview.StatusFailed,
		Mode:       config.AutoReviewModeDryRun,
		Error:      "autoreview: retryable runner error: transient",
		RetryCount: 1,
		RetryAfter: time.Now().UTC().Add(-5 * time.Second).Unix(),
	}); err != nil {
		t.Fatalf("MarkResult #78: %v", err)
	}
	expRec, expStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 78, config.AutoReviewModeComment)
	if err != nil || expStatus != http.StatusAccepted || expRec.Mode != config.AutoReviewModeComment {
		t.Fatalf("expected explicit-first queued mode=comment status=202, got status=%d mode=%q err=%v", expStatus, expRec.Mode, err)
	}
	impDupRec, impDupStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 78, "")
	if err != nil || impDupStatus != http.StatusAccepted || impDupRec.Mode != config.AutoReviewModeComment {
		t.Fatalf("expected explicit-first retained mode=comment on implicit dup, got status=%d mode=%q err=%v", impDupStatus, impDupRec.Mode, err)
	}
	got, found, err := st.Get(outcome.Record.ID)
	if err != nil || !found || got.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("expected stored record to retain mode=dry_run, found=%v rec=%+v err=%v", found, got, err)
	}

	// Background-first submission of a due dry_run failure under comment-mode config
	// must record dry_run as the retained display mode for subsequent duplicate triggers.
	headSHA3 := strings.Repeat("4", 40)
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"title":"t","body":"b","html_url":"https://github.com/tree-db/demo/pull/79","state":"open","draft":false,"user":{"login":"dev","type":"User"},"base":{"sha":%q},"head":{"sha":%q}}`, baseSHA, headSHA3)
	}))
	defer srv3.Close()
	md.autoReviewAPIBase = srv3.URL
	cand3 := autoreview.PRCandidate{Repo: "tree-db/demo", PRNumber: 79, BaseSHA: baseSHA, HeadSHA: headSHA3}
	outcome3, err := st.TryClaim(cand3.Repo, cand3.PRNumber, cand3.HeadSHA, autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeDryRun,
		Runner:  config.AutoReviewRunnerPi,
	})
	if err != nil || !outcome3.Claimed {
		t.Fatalf("TryClaim #79: claimed=%v err=%v", outcome3.Claimed, err)
	}
	if _, err := st.MarkResult(outcome3.Record.ID, autoreview.ResultUpdate{
		Status:     autoreview.StatusFailed,
		Mode:       config.AutoReviewModeDryRun,
		Error:      "autoreview: retryable runner error: transient",
		RetryCount: 1,
		RetryAfter: time.Now().UTC().Add(-5 * time.Second).Unix(),
	}); err != nil {
		t.Fatalf("MarkResult #79: %v", err)
	}
	if res, _ := mgr.TrySubmitWithDisplayMode(cand3, md.resolveBackgroundDisplayMode(cand3, cfg)); res != autoreview.SubmitQueued {
		t.Fatalf("expected background submit queued, got %q", res)
	}
	bgDupRec, bgDupStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 79, config.AutoReviewModeComment)
	if err != nil || bgDupStatus != http.StatusAccepted || bgDupRec.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("expected background-first retained mode=dry_run on dup trigger, got status=%d mode=%q err=%v", bgDupStatus, bgDupRec.Mode, err)
	}
}
