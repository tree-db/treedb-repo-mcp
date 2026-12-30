package daemon

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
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

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/githubauth"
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
	queuedRec, statusCode, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 77, "", false)
	if err != nil || statusCode != http.StatusAccepted {
		t.Fatalf("TriggerAutoReview: status=%d err=%v", statusCode, err)
	}
	if queuedRec.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("expected queued response mode=dry_run, got %q", queuedRec.Mode)
	}
	dupRec, dupStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 77, "", false)
	if err != nil || dupStatus != http.StatusAccepted || dupRec.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("expected duplicate response mode=dry_run status=202, got status=%d mode=%q err=%v", dupStatus, dupRec.Mode, err)
	}
	dupExplicit, dupExplicitStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 77, config.AutoReviewModeComment, false)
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
	expRec, expStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 78, config.AutoReviewModeComment, false)
	if err != nil || expStatus != http.StatusAccepted || expRec.Mode != config.AutoReviewModeComment {
		t.Fatalf("expected explicit-first queued mode=comment status=202, got status=%d mode=%q err=%v", expStatus, expRec.Mode, err)
	}
	impDupRec, impDupStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 78, "", false)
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
	bgDupRec, bgDupStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 79, config.AutoReviewModeComment, false)
	if err != nil || bgDupStatus != http.StatusAccepted || bgDupRec.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("expected background-first retained mode=dry_run on dup trigger, got status=%d mode=%q err=%v", bgDupStatus, bgDupRec.Mode, err)
	}

	// Manual trigger omitting mode override against a persisted retry whose explicit mode
	// differs from the configured default must report the effective mode retained by the manager.
	headSHA4 := strings.Repeat("5", 40)
	srv4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"title":"t","body":"b","html_url":"https://github.com/tree-db/demo/pull/80","state":"open","draft":false,"user":{"login":"dev","type":"User"},"base":{"sha":%q},"head":{"sha":%q}}`, baseSHA, headSHA4)
	}))
	defer srv4.Close()
	md.autoReviewAPIBase = srv4.URL
	md.regMu.Lock()
	md.regConfig.AutoReview.Mode = config.AutoReviewModeDryRun
	md.regMu.Unlock()
	recID80 := autoreview.ReviewRecordID("tree-db/demo", 80, headSHA4)
	if _, err := st.UpsertQueueItem(autoreview.QueueItem{
		ID:               recID80,
		Repo:             "tree-db/demo",
		PRNumber:         80,
		BaseSHA:          baseSHA,
		HeadSHA:          headSHA4,
		Mode:             config.AutoReviewModeComment,
		Priority:         autoreview.ReviewPriorityNormal,
		EnqueueSeq:       99,
		EnqueuedAt:       time.Now().UTC().Unix(),
		IsPersistedRetry: true,
		DeferredUntil:    time.Now().UTC().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("UpsertQueueItem #80: %v", err)
	}
	persistedRec, persistedStatus, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 80, "", false)
	if err != nil || persistedStatus != http.StatusAccepted || persistedRec.Status != "queued" || persistedRec.Mode != config.AutoReviewModeComment {
		t.Fatalf("expected manual trigger without override to report persisted retry explicit mode=comment, got status=%d rec=%+v err=%v", persistedStatus, persistedRec, err)
	}
}

func TestMultiDaemon_TriggerAutoReview_ForceRetry(t *testing.T) {
	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	baseSHA := strings.Repeat("a", 40)
	shaMap := map[string]string{
		"/repos/tree-db/demo/pulls/10": strings.Repeat("1", 40),
		"/repos/tree-db/demo/pulls/11": strings.Repeat("2", 40),
		"/repos/tree-db/demo/pulls/12": strings.Repeat("3", 40),
		"/repos/tree-db/demo/pulls/13": strings.Repeat("4", 40),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headSHA, ok := shaMap[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"title":"t","body":"b","html_url":"https://github.com/tree-db/demo/pull/1","state":"open","draft":false,"user":{"login":"dev","type":"User"},"base":{"sha":%q},"head":{"sha":%q}}`, baseSHA, headSHA)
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

	// #10: exhausted terminal failed record (RetryCount=3, RetryAfter=0, shadow mode).
	out10, err := st.TryClaim("tree-db/demo", 10, shaMap["/repos/tree-db/demo/pulls/10"], autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeShadow,
		Runner:  config.AutoReviewRunnerPi,
	})
	if err != nil || !out10.Claimed {
		t.Fatalf("TryClaim #10: claimed=%v err=%v", out10.Claimed, err)
	}
	if _, err := st.MarkResult(out10.Record.ID, autoreview.ResultUpdate{
		Status:     autoreview.StatusFailed,
		Mode:       config.AutoReviewModeShadow,
		Error:      "terminal failure",
		RetryCount: 3,
		RetryAfter: 0,
	}); err != nil {
		t.Fatalf("MarkResult #10: %v", err)
	}
	// force=false remains blocked (returns 200 existing failed record).
	recNoForce, stNoForce, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 10, "", false)
	if err != nil || stNoForce != http.StatusOK || recNoForce.Status != autoreview.StatusFailed {
		t.Fatalf("expected force=false to return 200 failed, got status=%d recStatus=%q err=%v", stNoForce, recNoForce.Status, err)
	}
	// force=true bypasses skip and queues while retaining more restrictive mode (shadow < comment).
	recForce, stForce, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 10, "", true)
	if err != nil || stForce != http.StatusAccepted || recForce.Status != "queued" || recForce.Mode != config.AutoReviewModeShadow {
		t.Fatalf("expected force=true to queue shadow, got status=%d rec=%+v err=%v", stForce, recForce, err)
	}

	// #11: skipped record can be forced.
	out11, err := st.TryClaim("tree-db/demo", 11, shaMap["/repos/tree-db/demo/pulls/11"], autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeShadow,
	})
	if err != nil || !out11.Claimed {
		t.Fatalf("TryClaim #11: claimed=%v err=%v", out11.Claimed, err)
	}
	if _, err := st.MarkResult(out11.Record.ID, autoreview.ResultUpdate{
		Status: autoreview.StatusSkipped,
		Mode:   config.AutoReviewModeShadow,
		Error:  "superseded",
	}); err != nil {
		t.Fatalf("MarkResult #11: %v", err)
	}
	recSkipNoForce, stSkipNoForce, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 11, "", false)
	if err != nil || stSkipNoForce != http.StatusOK || recSkipNoForce.Status != autoreview.StatusSkipped {
		t.Fatalf("expected force=false on skipped to return 200 skipped, got status=%d rec=%+v err=%v", stSkipNoForce, recSkipNoForce, err)
	}
	recSkipForce, stSkipForce, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 11, "", true)
	if err != nil || stSkipForce != http.StatusAccepted || recSkipForce.Status != "queued" {
		t.Fatalf("expected force=true on skipped to queue, got status=%d rec=%+v err=%v", stSkipForce, recSkipForce, err)
	}

	// #12: active non-stale running record is NEVER stolen even with force=true.
	out12, err := st.TryClaim("tree-db/demo", 12, shaMap["/repos/tree-db/demo/pulls/12"], autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeShadow,
	})
	if err != nil || !out12.Claimed {
		t.Fatalf("TryClaim #12: claimed=%v err=%v", out12.Claimed, err)
	}
	recRunForce, stRunForce, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 12, "", true)
	if err != nil || stRunForce != http.StatusOK || recRunForce.Status != autoreview.StatusRunning {
		t.Fatalf("expected force=true on active running to return 200 running, got status=%d rec=%+v err=%v", stRunForce, recRunForce, err)
	}

	// #13: completed record is NOT overwritten even with force=true.
	out13, err := st.TryClaim("tree-db/demo", 13, shaMap["/repos/tree-db/demo/pulls/13"], autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeComment,
	})
	if err != nil || !out13.Claimed {
		t.Fatalf("TryClaim #13: claimed=%v err=%v", out13.Claimed, err)
	}
	if _, err := st.MarkResult(out13.Record.ID, autoreview.ResultUpdate{
		Status: autoreview.StatusCompleted,
		Mode:   config.AutoReviewModeComment,
	}); err != nil {
		t.Fatalf("MarkResult #13: %v", err)
	}
	recDoneForce, stDoneForce, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 13, "", true)
	if err != nil || stDoneForce != http.StatusOK || recDoneForce.Status != autoreview.StatusCompleted {
		t.Fatalf("expected force=true on completed to return 200 completed, got status=%d rec=%+v err=%v", stDoneForce, recDoneForce, err)
	}

	// #14: duplicate force=true while a non-forced candidate is queued preserves
	// ForceRetryFailed without changing the retained display mode.
	head14 := strings.Repeat("5", 40)
	cand14 := autoreview.PRCandidate{Repo: "tree-db/demo", PRNumber: 14, BaseSHA: baseSHA, HeadSHA: head14}
	out14, err := st.TryClaim(cand14.Repo, cand14.PRNumber, cand14.HeadSHA, autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeShadow,
	})
	if err != nil || !out14.Claimed {
		t.Fatalf("TryClaim #14: claimed=%v err=%v", out14.Claimed, err)
	}
	if _, err := st.MarkResult(out14.Record.ID, autoreview.ResultUpdate{
		Status:     autoreview.StatusFailed,
		Mode:       config.AutoReviewModeShadow,
		RetryCount: 1,
		RetryAfter: time.Now().UTC().Add(10 * time.Minute).Unix(),
	}); err != nil {
		t.Fatalf("MarkResult #14: %v", err)
	}
	if res, _ := mgr.TrySubmitWithDisplayMode(cand14, config.AutoReviewModeShadow); res != autoreview.SubmitQueued {
		t.Fatalf("expected initial non-forced submit queued, got %q", res)
	}
	cand14Force := cand14
	cand14Force.ForceRetryFailed = true
	if res, retained := mgr.TrySubmitWithDisplayMode(cand14Force, config.AutoReviewModeComment); res != autoreview.SubmitDuplicate || retained != config.AutoReviewModeShadow {
		t.Fatalf("expected duplicate retaining shadow mode, got res=%q retained=%q", res, retained)
	}
}

func TestMultiDaemon_IsManagedAutoReviewMirror(t *testing.T) {
	tmp := t.TempDir()
	registryPath := filepath.Join(tmp, "etc", "repos.toml")
	defaultMirrors := filepath.Join(tmp, "etc", "mirrors")
	explicitMirrors := filepath.Join(tmp, "custom-mirrors")
	outsideDir := filepath.Join(tmp, "user-checkout")

	managedDefaultRepo := filepath.Join(defaultMirrors, "tree-db__demo")
	unmanagedInsideMirrors := filepath.Join(defaultMirrors, "tree-db__manual")
	managedExplicitRepo := filepath.Join(explicitMirrors, "tree-db__explicit")
	symlinkEscape := filepath.Join(defaultMirrors, "tree-db__escape")

	for _, dir := range []string{managedDefaultRepo, unmanagedInsideMirrors, managedExplicitRepo, outsideDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.Symlink(outsideDir, symlinkEscape); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	makeCfg := func(repoDir, ghRepo string) config.Config {
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatalf("DefaultConfig(%s): %v", repoDir, err)
		}
		cfg.DataDir = filepath.Join(tmp, "data", filepath.Base(repoDir))
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		cfg.GitHubRepo = ghRepo
		return cfg
	}

	// 1. Default managed_mirrors_dir fallback (<registryDir>/mirrors).
	mdDefault, err := NewMultiWithRegistry(registryPath, config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl-default"),
		DisableTracesDB: true,
	}, []config.NamedRepoConfig{
		{
			Name:        "tree-db/demo",
			Aliases:     []string{"snissn/demo"},
			AutoManaged: true,
			Config:      makeCfg(managedDefaultRepo, "tree-db/demo"),
		},
		{
			Name:        "tree-db/manual",
			AutoManaged: false,
			Config:      makeCfg(unmanagedInsideMirrors, "tree-db/manual"),
		},
		{
			Name:        "tree-db/escape",
			AutoManaged: true,
			Config:      makeCfg(symlinkEscape, "tree-db/escape"),
		},
	}, "", "127.0.0.1:0", Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry(default): %v", err)
	}
	defer func() { _ = mdDefault.Close() }()

	if !mdDefault.isManagedAutoReviewMirror("tree-db/demo", managedDefaultRepo) {
		t.Fatalf("expected managed mirror under default mirrors dir to return true")
	}
	if !mdDefault.isManagedAutoReviewMirror("snissn/demo", managedDefaultRepo) {
		t.Fatalf("expected alias match on managed mirror to return true")
	}
	if mdDefault.isManagedAutoReviewMirror("", managedDefaultRepo) {
		t.Fatalf("expected empty rawRepo to fail closed (false)")
	}
	if mdDefault.isManagedAutoReviewMirror("tree-db/other", managedDefaultRepo) {
		t.Fatalf("expected mismatched repo slug to return false")
	}
	if mdDefault.isManagedAutoReviewMirror("tree-db/manual", unmanagedInsideMirrors) {
		t.Fatalf("expected AutoManaged=false checkout inside mirrors dir to return false")
	}
	if mdDefault.isManagedAutoReviewMirror("tree-db/escape", symlinkEscape) {
		t.Fatalf("expected symlink escaping outside mirrors dir to return false")
	}

	// 2. Explicit managed_mirrors_dir configuration.
	mdExplicit, err := NewMultiWithRegistry(registryPath, config.RegistryConfig{
		ControlDBDir:      filepath.Join(tmp, "ctrl-explicit"),
		ManagedMirrorsDir: explicitMirrors,
		DisableTracesDB:   true,
	}, []config.NamedRepoConfig{
		{
			Name:        "tree-db/explicit",
			AutoManaged: true,
			Config:      makeCfg(managedExplicitRepo, "tree-db/explicit"),
		},
	}, "", "127.0.0.1:0", Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry(explicit): %v", err)
	}
	defer func() { _ = mdExplicit.Close() }()

	if !mdExplicit.isManagedAutoReviewMirror("tree-db/explicit", managedExplicitRepo) {
		t.Fatalf("expected managed mirror under explicit managed_mirrors_dir to return true")
	}
	if mdExplicit.isManagedAutoReviewMirror("tree-db/explicit", managedDefaultRepo) {
		t.Fatalf("expected path outside explicit managed_mirrors_dir to return false")
	}
}

func TestMultiDaemon_TriggerAutoReviewPausedRetryClosedAndModeRetention(t *testing.T) {
	t.Parallel()
	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("autoreview.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	var liveState atomic.Value
	liveState.Store("closed")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/tree-db/demo/pulls/42" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		stVal, _ := liveState.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"title":"closed retry","body":"b","html_url":"https://github.com/tree-db/demo/pull/42","state":%q,"draft":false,"user":{"login":"dev","type":"User"},"base":{"sha":%q},"head":{"sha":%q}}`, stVal, baseSHA, headSHA)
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

	out, err := st.TryClaim("tree-db/demo", 42, headSHA, autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeShadow,
	})
	if err != nil || !out.Claimed {
		t.Fatalf("TryClaim #42: claimed=%v err=%v", out.Claimed, err)
	}
	if _, err := st.MarkResult(out.Record.ID, autoreview.ResultUpdate{
		ExpectedClaimToken: out.Record.ClaimToken,
		Status:             autoreview.StatusFailed,
		Mode:               config.AutoReviewModeShadow,
		Error:              autoreview.ClosedPausedRetryError,
		RetryCount:         1,
		RetryAfter:         0,
	}); err != nil {
		t.Fatalf("MarkResult #42: %v", err)
	}

	// 1. Non-force manual run while PR is still closed MUST keep the retry paused (200 OK, not queued).
	recClosed, stClosed, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 42, "", false)
	if err != nil || stClosed != http.StatusOK || recClosed.Status != autoreview.StatusFailed {
		t.Fatalf("non-force manual run on still-closed paused retry = (status=%d rec=%+v err=%v), want 200 failed", stClosed, recClosed, err)
	}
	if snap := mgr.QueueSnapshot(); len(snap.Queued) != 0 {
		t.Fatalf("still-closed paused retry should not be queued: queued=%+v", snap.Queued)
	}

	// 2. Once PR reopens, non-force manual run queues AND reports retained restrictive mode (shadow < comment).
	liveState.Store("open")
	recOpen, stOpen, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 42, "", false)
	if err != nil || stOpen != http.StatusAccepted || recOpen.Status != "queued" || recOpen.Mode != config.AutoReviewModeShadow {
		t.Fatalf("non-force manual run on reopened paused retry = (status=%d rec=%+v err=%v), want 202 queued shadow", stOpen, recOpen, err)
	}
	if qItem, found, gErr := st.GetQueueItem(out.Record.ID); gErr != nil || !found || qItem.Mode != "" {
		t.Fatalf("persisted QueueItem.Mode should remain unset (no explicit override): found=%v item=%+v err=%v", found, qItem, gErr)
	}
}

type blockingInFlightPoster struct {
	entered chan struct{}
	release chan struct{}
}

func (p *blockingInFlightPoster) HasPostedReview(ctx context.Context, _ string, _ int, _ string) (bool, error) {
	select {
	case <-p.entered:
	default:
		close(p.entered)
	}
	select {
	case <-p.release:
		return false, fmt.Errorf("released")
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (p *blockingInFlightPoster) PostReview(context.Context, autoreview.PostRequest) (autoreview.PostResult, error) {
	return autoreview.PostResult{}, nil
}

func TestMultiDaemon_TriggerAutoReview_OmittedOverrideDoesNotInheritInFlightExplicitMode(t *testing.T) {
	st, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"number":43,"state":"open","draft":false,"title":"In-flight mode isolation","html_url":"https://github.com/tree-db/demo/pull/43","user":{"login":"alice"},"base":{"ref":"main","sha":%q},"head":{"sha":%q}}`, baseSHA, headSHA)
	}))
	defer srv.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	cfg := config.AutoReviewConfig{
		Enabled:        true,
		Mode:           config.AutoReviewModeDryRun,
		Allowlist:      []string{"tree-db/*"},
		MaxConcurrency: 1,
	}
	// Block comment-mode preflight HasPostedReview so the explicit comment request stays in flight
	// with its durable row still on disk while a new TriggerAutoReview with omitted override arrives
	// under dry_run default.
	mgr, err := autoreview.NewManager(autoreview.ManagerConfig{
		Store:           st,
		Config:          cfg,
		RepoDirResolver: func(context.Context, string) (string, error) { return "", fmt.Errorf("unused") },
		Poster:          &blockingInFlightPoster{entered: entered, release: release},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	mgr.Start(ctx)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		cancel()
		mgr.Close()
	}()

	md := &MultiDaemon{
		regConfig:            config.RegistryConfig{AutoReview: &cfg},
		autoReviewStore:      st,
		autoReviewMgr:        mgr,
		autoReviewAPIBase:    srv.URL,
		autoReviewHTTPClient: srv.Client(),
	}

	// 1. Trigger an explicit comment review and wait until worker has it in flight.
	rec1, st1, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 43, config.AutoReviewModeComment, false)
	if err != nil || st1 != http.StatusAccepted || rec1.Mode != config.AutoReviewModeComment {
		t.Fatalf("TriggerAutoReview(explicit comment) = (status=%d rec=%+v err=%v)", st1, rec1, err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for explicit comment review to enter worker")
	}

	// 2. Trigger a new request with omitted mode override while the explicit comment request is in flight.
	rec2, st2, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 43, "", false)
	if err != nil || st2 != http.StatusAccepted || rec2.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("TriggerAutoReview(omitted override) = (status=%d rec=%+v err=%v), want 202 dry_run", st2, rec2, err)
	}
	recID := autoreview.ReviewRecordID("tree-db/demo", 43, headSHA)
	if qItem, found, gErr := st.GetQueueItem(recID); gErr != nil || !found || qItem.Mode != "" {
		t.Fatalf("new queued request inherited in-flight explicit comment mode: found=%v mode=%q err=%v", found, qItem.Mode, gErr)
	}
}

func TestMultiDaemon_TriggerAutoReview_SyncIndeterminateReturnsRecordIDAndSnapshotExposure(t *testing.T) {
	baseSHA := "1111111111111111111111111111111111111111"
	headSHA := "2222222222222222222222222222222222222222"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/tree-db/demo/pulls/44" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"number":44,"title":"indeterminate test","state":"open","draft":false,"html_url":"https://github.com/tree-db/demo/pull/44","user":{"login":"alice"},"base":{"ref":"main","sha":%q},"head":{"sha":%q}}`, baseSHA, headSHA)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	var failSync atomic.Bool
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, filepath.Join(t.TempDir(), "db"))
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog: %v", err)
	}
	defer func() { _ = closeDB() }()
	cm := collections.NewCollectionManager(backend)
	defer func() { _ = cm.Close() }()
	st, err := autoreview.OpenOnManager(cm, func() error {
		if failSync.Load() {
			return errors.New("injected durability sync failure")
		}
		if err := cm.FlushAll(); err != nil {
			return err
		}
		return backend.Checkpoint()
	}, nil)
	if err != nil {
		t.Fatalf("OpenOnManager: %v", err)
	}
	defer func() { _ = st.Close() }()

	cfg := config.AutoReviewConfig{
		Enabled:        true,
		Mode:           config.AutoReviewModeShadow,
		Allowlist:      []string{"tree-db/*"},
		MaxConcurrency: 1,
	}
	mgr, err := autoreview.NewManager(autoreview.ManagerConfig{
		Store:           st,
		Config:          cfg,
		RepoDirResolver: func(context.Context, string) (string, error) { return "", fmt.Errorf("unused") },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	mgr.Start(ctx)
	defer func() {
		cancel()
		mgr.Close()
	}()

	md := &MultiDaemon{
		regConfig:            config.RegistryConfig{AutoReview: &cfg},
		autoReviewStore:      st,
		autoReviewMgr:        mgr,
		autoReviewAPIBase:    srv.URL,
		autoReviewHTTPClient: srv.Client(),
	}

	failSync.Store(true)
	rec, status, err := md.TriggerAutoReview(context.Background(), "tree-db/demo", 44, config.AutoReviewModeShadow, false)
	failSync.Store(false)
	wantID := autoreview.ReviewRecordID("tree-db/demo", 44, headSHA)
	if status != http.StatusServiceUnavailable || !errors.Is(err, autoreview.ErrQueueSyncIndeterminate) {
		t.Fatalf("TriggerAutoReview(sync fail) = (status=%d err=%v), want 503 ErrQueueSyncIndeterminate", status, err)
	}
	if rec.ID != wantID || rec.Status != string(autoreview.SubmitSyncIndeterminate) {
		t.Fatalf("expected structured indeterminate record with ID=%q status=%q, got %+v", wantID, autoreview.SubmitSyncIndeterminate, rec)
	}
	snap := mgr.QueueSnapshot()
	if len(snap.Queued) != 0 {
		t.Fatalf("indeterminate submission must not appear in Queued: %+v", snap.Queued)
	}
	if len(snap.Indeterminate) != 1 || snap.Indeterminate[0].ID != wantID {
		t.Fatalf("expected %q in QueueSnapshot().Indeterminate, got %+v", wantID, snap.Indeterminate)
	}
	if err := mgr.CancelQueued(rec.ID); err != nil {
		t.Fatalf("CancelQueued(%s): %v", rec.ID, err)
	}
	if snapAfter := mgr.QueueSnapshot(); len(snapAfter.Indeterminate) != 0 {
		t.Fatalf("expected empty Indeterminate after cancel, got %+v", snapAfter.Indeterminate)
	}
}

func TestDoGitHubGET_AppModeRefreshesRevokedTokenOnce(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	var tokenMints atomic.Int32
	var getCalls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app/installations/99/access_tokens" && r.Method == http.MethodPost {
			n := tokenMints.Add(1)
			w.Header().Set("Content-Type", "application/json")
			exp := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
			_, _ = fmt.Fprintf(w, `{"token":"app-tok-%d","expires_at":%q}`, n, exp)
			return
		}
		if r.URL.Path == "/repos/tree-db/demo/pulls/1" {
			getCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer app-tok-2" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"number":1,"state":"open"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	prov, err := githubauth.NewAppTokenProvider(githubauth.AppTokenConfig{
		AppID:          123,
		InstallationID: 99,
		PrivateKey:     key,
		APIBase:        srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAppTokenProvider: %v", err)
	}
	cfg := config.AutoReviewConfig{
		Enabled: true,
	}
	md := &MultiDaemon{
		regConfig: config.RegistryConfig{
			AutoReview: &cfg,
			GitHubAuth: &config.GitHubAuthConfig{
				Mode:           config.GitHubAuthModeGitHubApp,
				AppID:          123,
				InstallationID: 99,
			},
		},
		autoReviewAPIBase:    srv.URL,
		autoReviewHTTPClient: srv.Client(),
		githubAppProvider:    prov,
	}

	body, status, err := md.doGitHubGET(context.Background(), srv.URL+"/repos/tree-db/demo/pulls/1")
	if err != nil || status != http.StatusOK || !strings.Contains(string(body), `"number":1`) {
		t.Fatalf("doGitHubGET(app mode) = (status=%d body=%q err=%v), want 200 after 401 refresh", status, string(body), err)
	}
	if tokenMints.Load() != 2 || getCalls.Load() != 2 {
		t.Fatalf("expected 2 token mints and 2 GET calls, got mints=%d gets=%d", tokenMints.Load(), getCalls.Load())
	}

	// Static token mode must NOT retry on 401.
	t.Setenv("GITHUB_TOKEN", "static-bad-token")
	var staticGets atomic.Int32
	srvStatic := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		staticGets.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srvStatic.Close()
	mdStatic := &MultiDaemon{
		regConfig:            config.RegistryConfig{AutoReview: &config.AutoReviewConfig{Enabled: true}},
		autoReviewAPIBase:    srvStatic.URL,
		autoReviewHTTPClient: srvStatic.Client(),
	}
	if _, st, err := mdStatic.doGitHubGET(context.Background(), srvStatic.URL+"/repos/tree-db/demo/pulls/1"); err == nil || st != http.StatusUnauthorized || staticGets.Load() != 1 {
		t.Fatalf("static mode should fail immediately on 401 without retry: status=%d gets=%d err=%v", st, staticGets.Load(), err)
	}
}

func TestDoGitHubGET_AppModeTokenExchangeRateLimitUpdatesGovernor(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	var tokenMints atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app/installations/99/access_tokens" && r.Method == http.MethodPost {
			n := tokenMints.Add(1)
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				exp := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
				_, _ = fmt.Fprintf(w, `{"token":"app-tok-1","expires_at":%q}`, exp)
				return
			}
			// Refresh after 401 hits rate limit 429 with Retry-After: 120!
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
			return
		}
		// Reject app-tok-1 with 401 to force invalidation + refresh exchange!
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	prov, err := githubauth.NewAppTokenProvider(githubauth.AppTokenConfig{
		AppID:          123,
		InstallationID: 99,
		PrivateKey:     key,
		APIBase:        srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAppTokenProvider: %v", err)
	}
	cfg := config.AutoReviewConfig{Enabled: true}
	md := &MultiDaemon{
		regConfig: config.RegistryConfig{
			AutoReview: &cfg,
			GitHubAuth: &config.GitHubAuthConfig{
				Mode:           config.GitHubAuthModeGitHubApp,
				AppID:          123,
				InstallationID: 99,
			},
		},
		autoReviewAPIBase:    srv.URL,
		autoReviewHTTPClient: srv.Client(),
		githubAppProvider:    prov,
	}

	_, status, err := md.doGitHubGET(context.Background(), srv.URL+"/repos/tree-db/demo/pulls/1")
	if err == nil || status != http.StatusTooManyRequests {
		t.Fatalf("doGitHubGET after 401->429 refresh = (status=%d err=%v), want 429", status, err)
	}
	if _, limited := md.GitHubQuotaGovernor().BackoffUntil(); !limited {
		t.Fatal("expected shared quota governor backoff active after 429 token exchange")
	}
	// Second GET MUST short-circuit on shared governor without attempting another token exchange!
	_, status2, err2 := md.doGitHubGET(context.Background(), srv.URL+"/repos/tree-db/demo/pulls/1")
	if err2 == nil || status2 != http.StatusTooManyRequests || tokenMints.Load() != 2 {
		t.Fatalf("expected 2nd doGitHubGET to short-circuit on backoff (mints=2): status=%d mints=%d err=%v", status2, tokenMints.Load(), err2)
	}
}
