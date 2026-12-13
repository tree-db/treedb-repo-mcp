package daemon

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

func TestMultiDaemonDynamicRegisterBackfillAndRemove(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	repoB := filepath.Join(tmp, "repoB")
	_ = os.MkdirAll(repoA, 0o755)
	_ = os.MkdirAll(repoB, 0o755)
	_ = os.WriteFile(filepath.Join(repoA, "a.go"), []byte("package a\nfunc AlphaFunc() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoB, "b.go"), []byte("package b\nfunc BetaDynamicFunc() {}\n"), 0o644)

	noGH := true
	noWatch := true
	lexFirst := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:           filepath.Join(tmp, "multi.sock"),
		DefaultRepo:          "org/alpha",
		ManagedMirrorsDir:    filepath.Join(tmp, "mirrors"),
		ManagedDataDir:       filepath.Join(tmp, "data"),
		ControlDBDir:         filepath.Join(tmp, "control-db"),
		AllowRepoAdmin:       true,
		RepoIdleTTL:          "14d",
		LexicalFirstBackfill: &lexFirst,
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
			Embedding: &config.EmbeddingConfig{
				Provider:   "hashing",
				Dimensions: 64,
				Normalize:  true,
			},
		},
		Repos: []config.RepoEntry{
			{
				Name:    "org/alpha",
				Path:    repoA,
				DataDir: filepath.Join(tmp, "data", "alpha-db"),
				Pinned:  true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}

	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	waitBG := md.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	// Dynamically register repoB
	res, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:           "org/beta",
		Path:           repoB,
		Pinned:         false,
		AddedBy:        "test-agent",
		WaitLexicalSec: 15,
	})
	if err != nil {
		t.Fatalf("RegisterRepo: %v", err)
	}
	if res.Name != "org/beta" || !res.LexicalReady {
		t.Fatalf("unexpected RegisterRepo result: %+v", res)
	}

	// Wait briefly for background hashing backfill to complete
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mr, err := md.GetRepo("org/beta")
		if err == nil {
			state, _, _, _, _ := mr.EmbedStatus.Snapshot()
			if state == "ready" {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	mrB, err := md.GetRepo("org/beta")
	if err != nil {
		t.Fatalf("GetRepo beta: %v", err)
	}
	if state, _, _, _, lastErr := mrB.EmbedStatus.Snapshot(); state != "ready" {
		t.Fatalf("expected beta embedding_state=ready, got %q (err=%q)", state, lastErr)
	}

	// Pinned repo cannot be removed without force
	if err := md.RemoveRepo(ctx, "org/alpha", false, false); err == nil {
		t.Fatal("expected pinned repo removal to fail without force")
	}

	// Unpinned repoB can be removed and its managed data dir deleted
	if err := md.RemoveRepo(ctx, "org/beta", false, true); err != nil {
		t.Fatalf("RemoveRepo beta: %v", err)
	}
	if _, err := md.GetRepo("org/beta"); err == nil {
		t.Fatal("expected org/beta to be unmounted after RemoveRepo")
	}
	if _, err := os.Stat(res.DataDir); !os.IsNotExist(err) {
		t.Fatalf("expected managed data dir %q to be deleted, stat err=%v", res.DataDir, err)
	}
}

func TestMultiDaemonRegisterRepoAliasesIncludeExtAndConcurrency(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	repoB := filepath.Join(tmp, "repoB")
	repoOther := filepath.Join(tmp, "repoOther")
	for _, d := range []string{repoA, repoB, repoOther} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(repoA, "a.go"), []byte("package a\nfunc AlphaFunc() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoB, "b.go"), []byte("package b\nfunc BetaFunc() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoB, "config.json"), []byte(`{"marker":"json_ext_token_901"}`+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoB, "data.csv"), []byte("col\ncsv_ext_token_902\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoOther, "o.go"), []byte("package o\n"), 0o644)

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	// Note: repos[0] intentionally leaves Name == "" so we verify registry matching via GitHubRepo / canonical Path.
	reg := config.RegistryConfig{
		SocketPath:        filepath.Join(tmp, "multi.sock"),
		ManagedMirrorsDir: filepath.Join(tmp, "mirrors"),
		ManagedDataDir:    filepath.Join(tmp, "data"),
		AllowRepoAdmin:    true,
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
		},
		Repos: []config.RepoEntry{
			{
				Name:       "",
				Path:       repoA,
				GitHubRepo: "org/alpha",
				DataDir:    filepath.Join(tmp, "data", "alpha-db"),
				Pinned:     true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	waitBG := md.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	// 1. Register new repoB with aliases and include_extensions.
	res, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:              "org/beta",
		Path:              repoB,
		Aliases:           []string{" org/beta-alias ", "BETA-ALIAS2", "org/beta-alias", "org/beta"},
		IncludeExtensions: []string{".JSON", "csv", "json"},
		WaitLexicalSec:    15,
	})
	if err != nil {
		t.Fatalf("RegisterRepo beta: %v", err)
	}
	wantAliases := []string{"org/beta-alias", "BETA-ALIAS2"}
	if !reflect.DeepEqual(res.Aliases, wantAliases) {
		t.Fatalf("RegisterRepo aliases = %v, want %v", res.Aliases, wantAliases)
	}
	wantExts := []string{"csv", "json"}
	if !reflect.DeepEqual(res.IncludeExtensions, wantExts) {
		t.Fatalf("RegisterRepo include_extensions = %v, want %v", res.IncludeExtensions, wantExts)
	}
	if !res.LexicalReady {
		t.Fatalf("expected LexicalReady=true, got %+v", res)
	}

	// Verify .json and .csv files were indexed because of include_extensions.
	mrB, err := md.GetRepo("org/beta-alias")
	if err != nil || mrB.Name != "org/beta" {
		t.Fatalf("GetRepo alias = (%v, %v), want org/beta", mrB, err)
	}
	for _, tok := range []string{"json_ext_token_901", "csv_ext_token_902"} {
		sRes, sErr := mrB.ActiveEngine().SearchCode(ctx, search.CodeOptions{Query: tok})
		if sErr != nil || len(sRes.Hits) == 0 {
			t.Fatalf("expected %s indexed via include_extensions, got res=%+v err=%v", tok, sRes, sErr)
		}
	}

	// Verify repos.toml persisted aliases and include_extensions.
	loadedReg, err := config.LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if len(loadedReg.Repos) != 2 {
		t.Fatalf("expected 2 repos in repos.toml, got %d", len(loadedReg.Repos))
	}
	if len(loadedReg.Repos[1].Aliases) != 2 || !reflect.DeepEqual(loadedReg.Repos[1].IncludeExtensions, []string{"csv", "json"}) {
		t.Fatalf("unexpected persisted repos[1]: %+v", loadedReg.Repos[1])
	}

	// 2. Fail-closed on conflicting include_extensions for already-mounted repo.
	if _, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:              "org/beta",
		Path:              repoB,
		IncludeExtensions: []string{"xml"},
	}); err == nil || !strings.Contains(err.Error(), "include_extensions") {
		t.Fatalf("expected fail-closed include_extensions mismatch error, got %v", err)
	}

	// Normalized equivalent include_extensions on already-mounted repo succeeds.
	reRes, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Path:              repoB,
		IncludeExtensions: []string{"CSV", ".json"},
		Aliases:           []string{"org/beta-extra"},
	})
	if err != nil {
		t.Fatalf("RegisterRepo equivalent include_extensions failed: %v", err)
	}
	if !reRes.AlreadyMounted || !reflect.DeepEqual(reRes.IncludeExtensions, wantExts) {
		t.Fatalf("unexpected re-register result: %+v", reRes)
	}

	// 3. Primary-name match on req.Aliases merges aliases without mounting duplicate.
	aliasMatchRes, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:    "beta-alias-name",
		Path:    repoOther,
		Aliases: []string{"org/beta", "org/beta-third"},
	})
	if err != nil {
		t.Fatalf("RegisterRepo primary-name alias match: %v", err)
	}
	if !aliasMatchRes.AlreadyMounted || aliasMatchRes.Name != "org/beta" {
		t.Fatalf("expected AlreadyMounted org/beta via alias primary match, got %+v", aliasMatchRes)
	}
	if _, err := md.GetRepo("beta-alias-name"); err != nil {
		t.Fatalf("expected merged Name alias beta-alias-name to resolve: %v", err)
	}
	if _, err := md.GetRepo("org/beta-third"); err != nil {
		t.Fatalf("expected merged alias org/beta-third to resolve: %v", err)
	}
	if len(md.Repos()) != 2 {
		t.Fatalf("expected still 2 mounted repos, got %d", len(md.Repos()))
	}

	// 4. Match already-mounted repoA by canonical path + merge aliases into r.Name == "" entry in repos.toml.
	alphaRes, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:    "alpha-custom-alias",
		Path:    repoA,
		Aliases: []string{"org/alpha-extra", "ORG/ALPHA-EXTRA"},
	})
	if err != nil {
		t.Fatalf("RegisterRepo alpha canonical path match: %v", err)
	}
	if !alphaRes.AlreadyMounted || alphaRes.Name != "org/alpha" {
		t.Fatalf("expected AlreadyMounted org/alpha via canonical path, got %+v", alphaRes)
	}
	if err := md.SetRepoPinned("org/alpha", false); err != nil {
		t.Fatalf("SetRepoPinned(r.Name==''): %v", err)
	}
	loadedReg, err = config.LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry after alpha alias merge: %v", err)
	}
	if loadedReg.Repos[0].Pinned {
		t.Fatalf("expected repos[0].Pinned=false persisted even with Name==''")
	}
	if !reflect.DeepEqual(loadedReg.Repos[0].Aliases, []string{"alpha-custom-alias", "org/alpha-extra"}) {
		t.Fatalf("expected repos[0].Aliases persisted even with Name=='', got %v", loadedReg.Repos[0].Aliases)
	}

	// 5. Concurrent MultiStatus(), SnapshotAliases(), and AddRepoAliases() under -race.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				_ = md.MultiStatus()
				for _, mr := range md.Repos() {
					_ = mr.SnapshotAliases()
				}
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = md.AddRepoAliases("org/alpha", []string{"race-alias-1", "race-alias-2"})
	}()
	wg.Wait()

	// 6. No-op persistence when registryPath == "".
	cfgNoReg, err := config.DefaultConfig(repoOther)
	if err != nil {
		t.Fatal(err)
	}
	cfgNoReg.DataDir = filepath.Join(tmp, "data-noreg")
	cfgNoReg.DisableGitHub = true
	cfgNoReg.DisableWatch = true
	cfgNoReg.GitPollInterval = 0
	mdNoReg, err := NewMulti([]config.NamedRepoConfig{{Name: "org/other", Config: cfgNoReg}}, "", "", Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMulti without registry: %v", err)
	}
	defer mdNoReg.Close()
	if err := mdNoReg.AddRepoAliases("org/other", []string{"noreg-alias"}); err != nil {
		t.Fatalf("AddRepoAliases without registry: %v", err)
	}
	if mr, err := mdNoReg.GetRepo("noreg-alias"); err != nil || mr.Name != "org/other" {
		t.Fatalf("GetRepo noreg-alias = (%v, %v), want org/other", mr, err)
	}
}

func TestMultiDaemonRegisterRepoInheritedDefaultIncludeExtensions(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	repoB := filepath.Join(tmp, "repoB")
	for _, d := range []string{repoA, repoB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(repoA, "a.csv"), []byte("col\nalpha_csv_tok\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoB, "b.csv"), []byte("col\nbeta_csv_tok\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoB, "b.json"), []byte(`{"k":"beta_json_tok"}`+"\n"), 0o644)

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:        filepath.Join(tmp, "multi.sock"),
		ManagedMirrorsDir: filepath.Join(tmp, "mirrors"),
		ManagedDataDir:    filepath.Join(tmp, "data"),
		AllowRepoAdmin:    true,
		Defaults: config.RepoSettings{
			DisableGitHub:     &noGH,
			DisableWatch:      &noWatch,
			IncludeExtensions: []string{".CSV"},
		},
		Repos: []config.RepoEntry{
			{
				Name:    "org/alpha",
				Path:    repoA,
				DataDir: filepath.Join(tmp, "data", "alpha-db"),
				Pinned:  true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	waitBG := md.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	// Initial mount passes only ".json", inheriting ".CSV" from reg.Defaults -> effective ["csv", "json"].
	res1, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:              "org/beta",
		Path:              repoB,
		IncludeExtensions: []string{".json"},
		WaitLexicalSec:    15,
	})
	if err != nil {
		t.Fatalf("initial RegisterRepo: %v", err)
	}
	wantExts := []string{"csv", "json"}
	if !reflect.DeepEqual(res1.IncludeExtensions, wantExts) {
		t.Fatalf("initial IncludeExtensions = %v, want %v", res1.IncludeExtensions, wantExts)
	}

	// Idempotent re-registration passing only ["json"] (plus new alias) must match inherited effective extensions.
	res2, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:              "org/beta",
		Path:              repoB,
		IncludeExtensions: []string{"json"},
		Aliases:           []string{"beta-inherited-ok"},
	})
	if err != nil {
		t.Fatalf("idempotent re-RegisterRepo with inherited defaults failed: %v", err)
	}
	if !res2.AlreadyMounted || !reflect.DeepEqual(res2.IncludeExtensions, wantExts) {
		t.Fatalf("unexpected re-register result: %+v", res2)
	}
	if !reflect.DeepEqual(res2.Aliases, []string{"beta-inherited-ok"}) {
		t.Fatalf("expected merged alias on re-register, got %v", res2.Aliases)
	}

	// Conflicting extension ["yaml"] -> effective ["csv", "yaml"] != ["csv", "json"] must still fail closed.
	if _, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:              "org/beta",
		Path:              repoB,
		IncludeExtensions: []string{"yaml"},
	}); err == nil || !strings.Contains(err.Error(), "include_extensions") {
		t.Fatalf("expected fail-closed conflict error for [csv yaml] vs [csv json], got %v", err)
	}
}

func TestMultiDaemonBackfillWorkerRequeuesWhenActiveStoreNil(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	repoEmb := filepath.Join(tmp, "repo-emb")
	repoLex := filepath.Join(tmp, "repo-lex")
	for _, d := range []string{repoEmb, repoLex} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoEmb, "a.go"), []byte("package a\nfunc AlphaBackfillTarget() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoLex, "b.go"), []byte("package b\nfunc LexOnlyFunc() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	makeCfg := func(repoDir, dataDir string, withEmbedder bool) config.Config {
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = dataDir
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		cfg.GitPollInterval = 0
		cfg.MaintainInterval = 0
		if withEmbedder {
			cfg.Embedding = config.EmbeddingConfig{
				Provider:   "hashing",
				Dimensions: 64,
				Normalize:  true,
			}
		}
		return cfg
	}

	md, err := NewMulti([]config.NamedRepoConfig{
		{Name: "org/emb", Config: makeCfg(repoEmb, filepath.Join(tmp, "data-emb"), true)},
		{Name: "org/lex", Config: makeCfg(repoLex, filepath.Join(tmp, "data-lex"), false)},
	}, "", "", Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}
	md.backfillRequeueDelay = 10 * time.Millisecond

	mrEmb, err := md.GetRepo("org/emb")
	if err != nil {
		_ = md.Close()
		t.Fatalf("GetRepo org/emb: %v", err)
	}

	// Simulate transient ActiveStore() == nil window (e.g. during recoverStoreLocked).
	mrEmb.Daemon.storeMu.Lock()
	savedRT := mrEmb.Daemon.runtime
	mrEmb.Daemon.runtime = &daemonRuntime{}
	mrEmb.Daemon.storeMu.Unlock()

	var restored sync.Once
	restoreRuntime := func() {
		restored.Do(func() {
			mrEmb.Daemon.storeMu.Lock()
			if !mrEmb.Daemon.closed {
				mrEmb.Daemon.runtime = savedRT
			} else if savedRT != nil && savedRT.store != nil {
				_ = savedRT.store.Close()
			}
			mrEmb.Daemon.storeMu.Unlock()
		})
	}
	t.Cleanup(func() {
		restoreRuntime()
		_ = md.Close()
	})

	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		md.runBackfillWorker(ctx)
	}()
	defer func() {
		cancel()
		<-workerDone
	}()

	mrEmb.EmbedStatus.SetState("pending", "")
	md.enqueueBackfill("org/lex")
	md.enqueueBackfill("org/emb")

	// Wait across multiple requeue cycles: org/lex (HasEmbedder()==false) should be skipped/dropped,
	// while org/emb (ActiveStore()==nil) must remain queued and not move out of pending.
	time.Sleep(60 * time.Millisecond)
	q := md.BackfillQueueSnapshot()
	if len(q) != 1 || q[0] != "org/emb" {
		t.Fatalf("expected queue=[org/emb] during transient nil store, got %v", q)
	}
	if st, _, _, _, _ := mrEmb.EmbedStatus.Snapshot(); st != "pending" {
		t.Fatalf("expected org/emb EmbedStatus=pending while store is nil, got %q", st)
	}

	// Restore active store: worker must pick up the requeued repo and complete backfill.
	restoreRuntime()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		st, _, _, _, errMsg := mrEmb.EmbedStatus.Snapshot()
		if st == "error" {
			t.Fatalf("unexpected backfill error after store restored: %s", errMsg)
		}
		if st == "ready" && len(md.BackfillQueueSnapshot()) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, _, _, _, errMsg := mrEmb.EmbedStatus.Snapshot()
	t.Fatalf("timed out waiting for requeued backfill to finish (status=%q err=%q queue=%v)", st, errMsg, md.BackfillQueueSnapshot())
}

func TestMultiDaemonRegisterLocalPDFCorpusAndValidation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "base")
	if err := os.MkdirAll(filepath.Join(baseDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	corpusDir := filepath.Join(tmp, "papers")
	if err := os.MkdirAll(corpusDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corpusDir, "overview.md"), []byte("# Papers\n\ncorpus_dynamic_mount_token\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	regPath := filepath.Join(tmp, "repos.toml")
	disableGH := true
	reg := config.RegistryConfig{
		SocketPath:        filepath.Join(tmp, "multi.sock"),
		AllowRepoAdmin:    true,
		ManagedDataDir:    filepath.Join(tmp, "data"),
		ManagedMirrorsDir: filepath.Join(tmp, "mirrors"),
		ControlDBDir:      filepath.Join(tmp, "control"),
		Repos: []config.RepoEntry{
			{
				Name:         "base",
				Path:         baseDir,
				DataDir:      filepath.Join(tmp, "data", "base"),
				Pinned:       true,
				RepoSettings: config.RepoSettings{DisableGitHub: &disableGH},
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sockPath, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sockPath, httpAddr, Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer md.Close()

	// Invalid source_kind / pdf_ocr / max_doc_bytes must fail closed.
	if _, err := md.RegisterRepo(ctx, RegisterRepoRequest{Path: corpusDir, SourceKind: "invalid"}); err == nil {
		t.Fatalf("expected error for invalid source_kind")
	}
	if _, err := md.RegisterRepo(ctx, RegisterRepoRequest{Path: corpusDir, PDFOCR: "bogus"}); err == nil {
		t.Fatalf("expected error for invalid pdf_ocr")
	}
	if _, err := md.RegisterRepo(ctx, RegisterRepoRequest{Path: corpusDir, MaxDocBytes: -1}); err == nil {
		t.Fatalf("expected error for negative max_doc_bytes")
	}

	// Valid dynamic corpus registration persists to repos.toml and mounts with PDF config applied.
	wantPDFs := true
	res, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Path:           corpusDir,
		Name:           "local-papers",
		SourceKind:     "corpus",
		IndexPDFs:      &wantPDFs,
		MaxDocBytes:    32 << 20,
		PDFOCR:         "off",
		WaitLexicalSec: 10,
	})
	if err != nil {
		t.Fatalf("RegisterRepo corpus: %v", err)
	}
	if res.SourceKind != config.SourceKindCorpus || !res.IndexPDFs || !res.LexicalReady {
		t.Fatalf("unexpected RegisterRepoResult: %+v", res)
	}

	mr, err := md.GetRepo("local-papers")
	if err != nil {
		t.Fatalf("GetRepo local-papers: %v", err)
	}
	activeCfg := mr.ActiveConfig()
	if !activeCfg.IsCorpus() || !activeCfg.EffectiveIndexPDFs() || activeCfg.MaxDocBytes != 32<<20 || activeCfg.PDFOCR != "off" {
		t.Fatalf("unexpected active config: %+v", activeCfg)
	}

	loaded, err := config.LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	var entry *config.RepoEntry
	for i := range loaded.Repos {
		if loaded.Repos[i].Name == "local-papers" {
			entry = &loaded.Repos[i]
			break
		}
	}
	if entry == nil {
		t.Fatalf("local-papers missing from persisted repos.toml")
	}
	if entry.SourceKind != config.SourceKindCorpus || entry.IndexPDFs == nil || !*entry.IndexPDFs || entry.MaxDocBytes != 32<<20 || entry.PDFOCR != "off" {
		t.Fatalf("persisted entry mismatch: %+v", entry)
	}

	// Re-registering an already-mounted repo with conflicting PDF/corpus settings must return an error.
	falseVal := false
	for name, conflictReq := range map[string]RegisterRepoRequest{
		"source_kind":   {Path: corpusDir, SourceKind: "git_repo"},
		"index_pdfs":    {Path: corpusDir, IndexPDFs: &falseVal},
		"max_doc_bytes": {Path: corpusDir, MaxDocBytes: 64 << 20},
		"pdf_ocr":       {Path: corpusDir, PDFOCR: "all"},
	} {
		if _, err := md.RegisterRepo(ctx, conflictReq); err == nil || !strings.Contains(err.Error(), "conflicts") {
			t.Fatalf("expected conflict error for %s re-registration, got %v", name, err)
		}
	}

	// Dynamic RegisterRepo MUST reject pdf_ocr="cmd" and pdf_ocr_cmd (local CLI/repos.toml only),
	// as well as bogus modes and negative bounds.
	for name, badReq := range map[string]RegisterRepoRequest{
		"cmd_mode_rejected": {Path: corpusDir, Name: "bad-cmd-1", PDFOCR: "cmd", PDFOCRCmd: "echo hi {image}"},
		"cmd_only_rejected": {Path: corpusDir, Name: "bad-cmd-2", PDFOCRCmd: "echo hi {image}"},
		"bogus_mode":        {Path: corpusDir, Name: "bad-1", PDFOCR: "bogus"},
		"cmd_without_cmd":   {Path: corpusDir, Name: "bad-2", PDFOCR: "cmd"},
		"off_with_cmd":      {Path: corpusDir, Name: "bad-3", PDFOCR: "off", PDFOCRCmd: "my-ocr {image}"},
		"neg_concurrency":   {Path: corpusDir, Name: "bad-4", PDFOCRConcurrency: -1},
		"neg_max_pages":     {Path: corpusDir, Name: "bad-5", PDFOCRMaxPages: -1},
		"neg_timeout":       {Path: corpusDir, Name: "bad-6", PDFOCRTimeout: "-2s"},
	} {
		if _, err := md.RegisterRepo(ctx, badReq); err == nil {
			t.Fatalf("expected RegisterRepo validation error for %s, got nil", name)
		}
	}
}

func TestMultiDaemonCloseParallel(t *testing.T) {
	const (
		repoCount = 4
		sleepDur  = 120 * time.Millisecond
		maxTotal  = 350 * time.Millisecond
	)

	var (
		cancelledCount atomic.Int32
		waitCount      atomic.Int32
		sawAllCanceled atomic.Int32
	)

	repos := make([]*MountedRepo, 0, repoCount)
	byLower := make(map[string]*MountedRepo, repoCount)
	for i := 0; i < repoCount; i++ {
		name := "org/slow-" + string(rune('a'+i))
		mr := &MountedRepo{
			Name: name,
			cancel: func() {
				cancelledCount.Add(1)
			},
			wait: func() {
				if cancelledCount.Load() == repoCount {
					sawAllCanceled.Add(1)
				}
				time.Sleep(sleepDur)
				waitCount.Add(1)
			},
		}
		repos = append(repos, mr)
		byLower[strings.ToLower(name)] = mr
	}

	md := &MultiDaemon{
		repos:        repos,
		byLower:      byLower,
		aliasToRepos: make(map[string][]*MountedRepo),
	}

	start := time.Now()
	if err := md.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	elapsed := time.Since(start)

	if got := cancelledCount.Load(); got != repoCount {
		t.Fatalf("expected %d cancel calls, got %d", repoCount, got)
	}
	if got := waitCount.Load(); got != repoCount {
		t.Fatalf("expected %d wait calls, got %d", repoCount, got)
	}
	if got := sawAllCanceled.Load(); got != repoCount {
		t.Fatalf("expected all %d repos to be cancelled before any wait started, got %d", repoCount, got)
	}
	if elapsed >= maxTotal {
		t.Fatalf("expected parallel Close() of %d repos (%v each) to finish in <%v, took %v", repoCount, sleepDur, maxTotal, elapsed)
	}
	if remaining := md.Repos(); len(remaining) != 0 {
		t.Fatalf("expected 0 remaining repos after Close, got %d", len(remaining))
	}
}
