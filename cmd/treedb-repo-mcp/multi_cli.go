package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/dashboard"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func runRepoCommand(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: treedb-repo-mcp repo <add|remove|list|status> [flags]")
	}
	sub := args[0]
	subArgs := args[1:]
	switch sub {
	case "add":
		return runRepoAdd(subArgs)
	case "remove", "rm":
		return runRepoRemove(subArgs)
	case "list", "ls", "status":
		return runReposStatus(subArgs)
	default:
		return fmt.Errorf("unknown repo subcommand %q (want add, remove, list, status)", sub)
	}
}

func runReposCommand(args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return runReposStatus(args)
	}
	switch args[0] {
	case "status", "list", "ls":
		return runReposStatus(args[1:])
	case "add":
		return runRepoAdd(args[1:])
	case "remove", "rm":
		return runRepoRemove(args[1:])
	default:
		return fmt.Errorf("unknown repos subcommand %q (want status, list, add, remove)", args[0])
	}
}

// parseFlagsInterspersed parses flags even when positional operands appear before
// flags (e.g. `repo add /path --config custom.toml --no-github`), matching standard
// POSIX/CLI ergonomics instead of Go's default stop-at-first-positional behavior.
func parseFlagsInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	cur := args
	for len(cur) > 0 {
		if err := fs.Parse(cur); err != nil {
			return nil, err
		}
		rem := fs.Args()
		if len(rem) == 0 {
			break
		}
		if rem[0] == "--" {
			positional = append(positional, rem[1:]...)
			break
		}
		positional = append(positional, rem[0])
		cur = rem[1:]
	}
	return positional, nil
}

func runRepoAdd(args []string) error {
	fs := flag.NewFlagSet("repo add", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultRegistryPath(), "Path to multi-repo registry file (repos.toml or repos.json)")
	name := fs.String("name", "", "Canonical repository name (defaults to GitHub owner/repo or directory basename)")
	ghRepo := fs.String("github-repo", "", "Optional GitHub owner/repo override")
	dataDir := fs.String("data-dir", "", "Optional TreeDB data directory override")
	noGitHub := fs.Bool("no-github", false, "Disable GitHub indexing for this repo")
	noWatch := fs.Bool("no-watch", false, "Disable fsnotify watching for this repo")
	gitPoll := fs.String("git-poll", "", "Optional git poll interval override (e.g. 60s, 0s)")
	httpBind := fs.String("http", "", "Opt-in HTTP/dashboard bind address to persist in repos.toml (e.g. 127.0.0.1:7337); omit for private 0600 Unix socket only")
	noHTTP := fs.Bool("no-http", false, "Clear http_addr in repos.toml so the daemon listens only on its private 0600 Unix socket")
	embedPreset := fs.String("embed-preset", "", "Optional default embedding preset for a new registry (e.g. auto, embeddinggemma-2, jina-code-v2, lexical)")
	embedManaged := fs.Bool("embed-managed", false, "Enable managed local llama-server embeddings in [defaults.embedding]")
	lexicalOnly := fs.Bool("lexical-only", false, "Disable automatic Apple Silicon Metal embeddings when creating a new registry")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: treedb-repo-mcp repo add <path> [--name owner/repo] [--config path]")
	}
	if !*noHTTP {
		if addr := strings.TrimSpace(*httpBind); addr != "" {
			if err := validateDashboardBindAddr(addr); err != nil {
				return err
			}
		}
	}
	resolvedCfgPath := config.ExpandHomePath(*cfgPath)
	_, statErr := os.Stat(resolvedCfgPath)
	isNewRegistry := os.IsNotExist(statErr)

	explicitFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicitFlags[f.Name] = true
	})

	entry := config.RepoEntry{
		Name:       strings.TrimSpace(*name),
		Path:       pos[0],
		GitHubRepo: strings.TrimSpace(*ghRepo),
		DataDir:    strings.TrimSpace(*dataDir),
	}
	if explicitFlags["no-github"] {
		v := *noGitHub
		entry.DisableGitHub = &v
	}
	if explicitFlags["no-watch"] {
		v := *noWatch
		entry.DisableWatch = &v
	}
	if strings.TrimSpace(*gitPoll) != "" {
		entry.GitPollInterval = strings.TrimSpace(*gitPoll)
	}
	reg, added, err := config.AddRepoToRegistry(*cfgPath, entry)
	if err != nil {
		return err
	}
	autoEnabledAppleMetal := false
	enabledDashboardAddr := ""
	needSave := false
	if *noHTTP {
		if strings.TrimSpace(reg.HTTPAddr) != "" {
			reg.HTTPAddr = ""
			needSave = true
		}
	} else if addr := strings.TrimSpace(*httpBind); addr != "" {
		reg.HTTPAddr = addr
		enabledDashboardAddr = addr
		needSave = true
	}
	if isNewRegistry && reg.Defaults.Embedding == nil {
		preset := strings.TrimSpace(*embedPreset)
		if !*lexicalOnly && preset == "" && !*embedManaged &&
			runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" &&
			!envBool("TREEDB_MCP_DISABLE_AUTO_EMBED", false) {
			preset = config.DefaultEmbedPreset
			*embedManaged = true
			autoEnabledAppleMetal = true
		}
		if preset != "" || *embedManaged {
			if preset == "" {
				preset = config.DefaultEmbedPreset
			}
			emb := config.EmbeddingConfig{
				Preset:    preset,
				Managed:   *embedManaged,
				IdleTTL:   "5m",
				Normalize: true,
			}
			if err := config.ApplyEmbedPreset(&emb, preset); err != nil {
				return err
			}
			if emb.Enabled() {
				// Leave QueryPrefix unset in shared [defaults.embedding] so each
				// resolved git_repo or corpus entry selects its source-kind prefix.
				if strings.TrimSpace(emb.Preset) != "" {
					emb.QueryPrefix = ""
				}
				reg.Defaults.Embedding = &emb
				needSave = true
			}
		}
	}
	if needSave {
		if err := config.SaveRegistry(*cfgPath, reg); err != nil {
			return err
		}
	}
	fmt.Printf("Registered %q (%s) in %s (%d repo(s) total)\n", added.Name, added.Path, *cfgPath, len(reg.Repos))
	if enabledDashboardAddr != "" {
		fmt.Printf("Enabled web dashboard & Memory Explorer at http://%s/dashboard (unauthenticated TCP listener; pass --no-http to disable)\n", enabledDashboardAddr)
	}
	if autoEnabledAppleMetal {
		fmt.Printf("Enabled Apple Silicon Metal embeddings by default (preset=%s, idle_ttl=5m; pass --lexical-only to disable)\n", config.DefaultEmbedPreset)
	}
	return nil
}

func runRepoRemove(args []string) error {
	fs := flag.NewFlagSet("repo remove", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultRegistryPath(), "Path to multi-repo registry file")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: treedb-repo-mcp repo remove <name-or-path> [--config path]")
	}
	reg, removed, err := config.RemoveRepoFromRegistry(*cfgPath, pos[0])
	if err != nil {
		return err
	}
	fmt.Printf("Removed %q from %s (%d repo(s) remaining)\n", removed, *cfgPath, len(reg.Repos))
	return nil
}

const defaultDashboardHTTPAddr = "127.0.0.1:7337"

func validateDashboardBindAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("invalid dashboard bind address %q (expected host:port, e.g. %s): %w", addr, defaultDashboardHTTPAddr, err)
	}
	if strings.TrimSpace(portStr) == "" {
		return fmt.Errorf("invalid dashboard bind address %q: port is required", addr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid dashboard bind address %q: port must be 1..65535", addr)
	}
	_ = host
	return nil
}

func runDashboardCommand(args []string) error {
	sub := "status"
	subArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		subArgs = args[1:]
	}

	fs := flag.NewFlagSet("dashboard "+sub, flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultRegistryPath(), "Path to multi-repo registry file (repos.toml or repos.json)")
	addrFlag := fs.String("addr", "", "HTTP/dashboard bind address (default 127.0.0.1:7337)")
	httpFlag := fs.String("http", "", "Alias for --addr")
	pos, err := parseFlagsInterspersed(fs, subArgs)
	if err != nil {
		return err
	}

	switch sub {
	case "on", "enable":
		addr := strings.TrimSpace(*addrFlag)
		if addr == "" {
			addr = strings.TrimSpace(*httpFlag)
		}
		if addr == "" && len(pos) > 0 {
			addr = strings.TrimSpace(pos[0])
			pos = pos[1:]
		}
		if len(pos) > 0 {
			return errors.New("usage: treedb-repo-mcp dashboard on [--addr 127.0.0.1:7337] [--config path]")
		}
		if addr == "" {
			addr = defaultDashboardHTTPAddr
		}
		if err := validateDashboardBindAddr(addr); err != nil {
			return err
		}
		reg, err := config.LoadRegistry(*cfgPath)
		if err != nil {
			return err
		}
		reg.HTTPAddr = addr
		if err := config.SaveRegistry(*cfgPath, reg); err != nil {
			return err
		}
		fmt.Printf("Enabled web dashboard & Memory Explorer at http://%s/dashboard in %s (restart daemon if running)\n", addr, *cfgPath)
		return nil

	case "off", "disable":
		if len(pos) > 0 {
			return errors.New("usage: treedb-repo-mcp dashboard off [--config path]")
		}
		reg, err := config.LoadRegistry(*cfgPath)
		if err != nil {
			return err
		}
		if strings.TrimSpace(reg.HTTPAddr) != "" {
			reg.HTTPAddr = ""
			if err := config.SaveRegistry(*cfgPath, reg); err != nil {
				return err
			}
		}
		fmt.Printf("Disabled web dashboard (cleared http_addr) in %s (restart daemon if running)\n", *cfgPath)
		return nil

	case "status":
		if len(pos) > 0 {
			return errors.New("usage: treedb-repo-mcp dashboard [status|on|off] [--addr host:port] [--config path]")
		}
		reg, err := config.LoadRegistry(*cfgPath)
		if err != nil {
			return err
		}
		if addr := strings.TrimSpace(reg.HTTPAddr); addr != "" {
			fmt.Printf("Dashboard: enabled (http://%s/dashboard) in %s\n", addr, *cfgPath)
		} else {
			fmt.Printf("Dashboard: disabled (Unix socket only) in %s\n", *cfgPath)
		}
		return nil

	default:
		return fmt.Errorf("unknown dashboard subcommand %q (want on, off, status)", sub)
	}
}

func runReposStatus(args []string) error {
	fs := flag.NewFlagSet("repos status", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultRegistryPath(), "Path to multi-repo registry file")
	socketOverride := fs.String("socket", "", "Optional Unix socket path override for live multi-repo daemon")
	asJSON := fs.Bool("json", false, "Emit full JSON status report instead of table")
	_ = fs.Parse(args)

	reg, err := config.LoadRegistry(*cfgPath)
	if err != nil {
		return err
	}
	resolved, sockPath, httpAddr, err := config.ResolveRepoConfigs(reg, *cfgPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*socketOverride) != "" {
		sockPath = config.ExpandHomePath(*socketOverride)
	}

	var report daemon.MultiStatusReport
	live := false
	if sockPath != "" {
		if st, err := daemon.FetchMultiStatusOverUnix(context.Background(), sockPath); err == nil {
			report = st
			live = true
		}
	}
	if !live {
		report = buildOfflineMultiStatus(resolved, sockPath, httpAddr)
	}
	if *asJSON {
		b, _ := jsoncodec.MarshalIndent(report, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	printMultiStatusTable(report, live)
	return nil
}

func dbDirExists(cfg config.Config) bool {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return false
	}
	dbDir := filepath.Clean(cfg.DBDir())
	if _, err := os.Lstat(dbDir); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return true
		}
		// Walk ancestors to catch a dangling symlink at DataDir (or any
		// intermediate component), which causes Lstat(dbDir) to return ENOENT.
		for cur := filepath.Dir(dbDir); ; {
			info, lerr := os.Lstat(cur)
			if lerr == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					_, serr := os.Stat(cur)
					return serr != nil
				}
				return false
			}
			if !errors.Is(lerr, os.ErrNotExist) {
				return true
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				return false
			}
			cur = parent
		}
	}
	return true
}

func buildOfflineMultiStatus(resolved []config.NamedRepoConfig, sockPath, httpAddr string) daemon.MultiStatusReport {
	summaries := make([]daemon.RepoSummary, 0, len(resolved))
	reposMap := make(map[string]daemon.StatusReport, len(resolved))
	order := map[string]int{"green": 0, "syncing": 1, "stale": 2, "error": 3}
	overall := "green"

	for _, item := range resolved {
		st, err := store.Open(item.Config, true)
		if err != nil {
			health := "stale"
			reason := "store not initialized yet (" + err.Error() + ")"
			if dbDirExists(item.Config) {
				health = "error"
				reason = "failed to open index: " + err.Error()
			}
			sm := daemon.RepoSummary{
				Name:         item.Name,
				RepoDir:      item.Config.RepoDir,
				GitHubRepo:   item.Config.GitHubRepo,
				HeadSHA:      ingest.GitHeadSHA(item.Config.RepoDir),
				WatcherState: "stopped",
				Health:       health,
				HealthReason: reason,
			}
			summaries = append(summaries, sm)
			if order[sm.Health] > order[overall] {
				overall = sm.Health
			}
			continue
		}
		rep := daemon.BuildStatusReport(st, nil)
		_ = st.Close()
		sm := daemon.ComputeRepoSummary(item.Name, rep)
		summaries = append(summaries, sm)
		reposMap[item.Name] = rep
		if order[sm.Health] > order[overall] {
			overall = sm.Health
		}
	}
	return daemon.MultiStatusReport{
		MultiRepo:     true,
		SocketPath:    sockPath,
		HTTPAddr:      httpAddr,
		RepoCount:     len(resolved),
		OverallHealth: overall,
		Summaries:     summaries,
		Repos:         reposMap,
	}
}

func printMultiStatusTable(rep daemon.MultiStatusReport, live bool) {
	mode := "offline (RO)"
	if live {
		mode = "daemon live"
	}
	fmt.Printf("TreeDB Multi-Repo Status [%s] — %d repo(s), overall=%s\n", mode, rep.RepoCount, rep.OverallHealth)
	if rep.SocketPath != "" {
		fmt.Printf("Socket: %s\n", rep.SocketPath)
	}
	if rep.HTTPAddr != "" {
		fmt.Printf("HTTP:   %s\n", rep.HTTPAddr)
	}
	fmt.Println()
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "REPO\tHEALTH\tHEAD\tINDEXED\tLAG\tWATCH\tFILES\tSYMBOLS\tDISK(MiB)")
	hasErrors := false
	for _, s := range rep.Summaries {
		lagStr := fmt.Sprintf("%d", s.LagCommits)
		if s.LagUnknown {
			lagStr = "?"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%.2f\n",
			s.Name,
			s.Health,
			shortCommit(s.HeadSHA),
			shortCommit(s.IndexedSHA),
			lagStr,
			s.WatcherState,
			s.FilesIndexed,
			s.SymbolCount,
			s.DiskMiB,
		)
		if s.Health == "error" && strings.TrimSpace(s.HealthReason) != "" {
			hasErrors = true
		}
	}
	_ = tw.Flush()
	if hasErrors {
		fmt.Println()
		fmt.Println("Errors:")
		for _, s := range rep.Summaries {
			if s.Health == "error" && strings.TrimSpace(s.HealthReason) != "" {
				fmt.Printf("  %s: %s\n", s.Name, s.HealthReason)
			}
		}
	}
}

func shortCommit(sha string) string {
	if sha == "" {
		return "-"
	}
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func runMultiDaemon(parentCtx context.Context, registryPath, sockOverride, httpOverride string, skipInitialSync, httpBestEffort, disableTracesDB, enablePprof, pprofExplicit bool, profile string, otlpCfg daemon.OTLPConfig) error {
	reg, err := config.LoadRegistry(registryPath)
	if err != nil {
		return err
	}
	resolved, sockPath, httpAddr, err := config.ResolveRepoConfigs(reg, registryPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(sockOverride) != "" {
		sockPath = config.ExpandHomePath(sockOverride)
	}
	if strings.TrimSpace(httpOverride) != "" {
		httpAddr = strings.TrimSpace(httpOverride)
	}

	if !otlpCfg.Explicit && reg.OTLPHTTP {
		otlpCfg.Enabled = true
	}

	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	pprofEnabled := reg.EnablePprof
	if pprofExplicit {
		pprofEnabled = enablePprof
	}
	md, err := daemon.NewMultiWithRegistryOTLP(registryPath, reg, resolved, sockPath, httpAddr, daemon.Options{
		Logf:                log.Printf,
		DisableTracesDB:     disableTracesDB,
		EnablePprof:         pprofEnabled,
		EnablePprofExplicit: pprofExplicit,
	}, otlpCfg)
	if err != nil {
		return err
	}
	defer md.Close()
	dash := dashboard.New(md)
	md.SetDashboardHandler(dash)
	md.SetHTTPBestEffort(httpBestEffort)

	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		return err
	}
	if err := srv.SetProfile(profile); err != nil {
		return err
	}
	waitBG := md.StartBackgroundSync(ctx)
	waitAlerts := dash.StartAlerts(ctx, log.Printf)
	var waitProber func()
	var waitSweeper func()
	if cs := md.ControlStore(); cs != nil && cs.Coord() != nil {
		waitProber = coord.StartComputePressureProber(ctx, cs.Coord(), coord.ComputeProberConfig{
			Logf: log.Printf,
		})
		waitSweeper = coord.StartComputeWaitlistSweeper(ctx, cs.Coord(), coord.ComputeWaitlistSweeperConfig{
			Logf: log.Printf,
		})
	}
	var waitInit func()
	serveErr := md.ServeWithReady(ctx, srv, func() {
		if !skipInitialSync {
			waitInit = md.StartInitialSync(ctx)
		}
	})
	cancel()
	waitAlerts()
	if waitInit != nil {
		waitInit()
	}
	if waitSweeper != nil {
		waitSweeper()
	}
	if waitProber != nil {
		waitProber()
	}
	waitBG()
	return serveErr
}

func runMultiSync(ctx context.Context, registryPath string, fromCacheOnly, skipRepo, noMaintain bool) error {
	return runMultiSyncWithFormat(ctx, registryPath, fromCacheOnly, skipRepo, noMaintain, false)
}

func syncOneMultiRepo(ctx context.Context, item config.NamedRepoConfig, fromCacheOnly, skipRepo, noMaintain bool, logf func(string, ...any)) error {
	st, err := store.Open(item.Config, false)
	if err != nil {
		return fmt.Errorf("%s: open store: %w", item.Name, err)
	}
	var incomplete error // reported at the end: everything else is still synced
	if !skipRepo {
		rStats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{Logf: logf})
		if err != nil {
			_ = st.Close()
			return fmt.Errorf("%s: sync repo: %w", item.Name, err)
		}
		if err := rStats.IncompleteError(); err != nil {
			incomplete = fmt.Errorf("%s: sync repo: %w", item.Name, err)
		}
		logf("[sync:%s] repo: seen=%d indexed=%d unchanged=%d deleted=%d chunks=%d head=%s",
			item.Name, rStats.TotalSeen, rStats.FilesIndexed, rStats.FilesUnchanged,
			rStats.FilesDeleted, rStats.ChunksWritten, rStats.HeadSHA)
	}
	if !item.Config.IsCorpus() && !item.Config.DisableGitHub && item.Config.GitHubRepo != "" {
		var client *ingest.GitHubClient
		if !fromCacheOnly {
			client, err = ingest.NewGitHubClient("")
			if err != nil {
				_ = st.Close()
				return fmt.Errorf("%s: github client: %w", item.Name, err)
			}
			client.Logf = logf
		}
		gStats, err := ingest.SyncGitHub(ctx, st, client, fromCacheOnly)
		if err != nil {
			_ = st.Close()
			return fmt.Errorf("%s: sync github: %w", item.Name, err)
		}
		logf("[sync:%s] github (%s): issues=%d prs=%d comments=%d",
			item.Name, item.Config.GitHubRepo, gStats.IssuesFetched, gStats.PRsFetched, gStats.CommentsFetched)
	}
	if !noMaintain {
		if _, err := st.Maintain(ctx, true, true); err != nil {
			_ = st.Close()
			return fmt.Errorf("%s: maintain: %w", item.Name, err)
		}
	}
	if err := st.Close(); err != nil {
		return fmt.Errorf("%s: close store: %w", item.Name, err)
	}
	return incomplete
}

func runMultiSyncWithFormat(ctx context.Context, registryPath string, fromCacheOnly, skipRepo, noMaintain, asJSON bool) error {
	reg, err := config.LoadRegistry(registryPath)
	if err != nil {
		return err
	}
	resolved, sockPath, httpAddr, err := config.ResolveRepoConfigs(reg, registryPath)
	if err != nil {
		return err
	}
	logf := func(format string, a ...any) {
		log.Printf(format, a...)
	}
	var repoErrs []error
	failedByName := make(map[string]error)
	for _, item := range resolved {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := syncOneMultiRepo(ctx, item, fromCacheOnly, skipRepo, noMaintain, logf); err != nil {
			if ctx.Err() != nil {
				return err
			}
			logf("[sync:%s] ERROR: %v", item.Name, err)
			failedByName[item.Name] = err
			repoErrs = append(repoErrs, err)
		}
	}
	rep := buildOfflineMultiStatus(resolved, sockPath, httpAddr)
	if len(failedByName) > 0 {
		rep.OverallHealth = "error"
		for i := range rep.Summaries {
			if syncErr, failed := failedByName[rep.Summaries[i].Name]; failed {
				rep.Summaries[i].Health = "error"
				rep.Summaries[i].HealthReason = syncErr.Error()
			}
		}
	}
	if asJSON {
		b, _ := jsoncodec.MarshalIndent(rep, "", "  ")
		fmt.Println(string(b))
	} else {
		for _, s := range rep.Summaries {
			verb := "Synced"
			if failedByName[s.Name] != nil {
				verb = "Failed"
			}
			fmt.Printf("%s %-24s health=%-6s files=%d syms=%d disk=%.1fMiB\n", verb, s.Name, s.Health, s.FilesIndexed, s.SymbolCount, s.DiskMiB)
		}
	}
	if len(repoErrs) > 0 {
		return errors.Join(repoErrs...)
	}
	return nil
}

func runMultiMCP(ctx context.Context, registryPath, sockOverride, httpOverride string, readOnly, noAutoStart bool, profile string) error {
	reg, err := config.LoadRegistry(registryPath)
	if err != nil {
		return err
	}
	resolved, sockPath, httpAddr, err := config.ResolveRepoConfigs(reg, registryPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(sockOverride) != "" {
		sockPath = config.ExpandHomePath(sockOverride)
	}
	if strings.TrimSpace(httpOverride) != "" {
		httpAddr = strings.TrimSpace(httpOverride)
	}

	if readOnly {
		targets := make([]mcpserver.RepoTarget, 0, len(resolved))
		var opened []*store.Store
		closeAll := func() {
			for _, st := range opened {
				_ = st.Close()
			}
		}
		defer closeAll()
		for _, item := range resolved {
			st, err := store.Open(item.Config, true)
			if err != nil {
				return fmt.Errorf("open RO store for %q: %w", item.Name, err)
			}
			opened = append(opened, st)
			targets = append(targets, mcpserver.RepoTarget{
				Name:  item.Name,
				Store: st,
			})
		}
		srv, err := mcpserver.NewMulti(targets, nil)
		if err != nil {
			return err
		}
		if err := srv.SetProfile(profile); err != nil {
			return err
		}
		return srv.ServeStdio(ctx, os.Stdin, os.Stdout)
	}

	var autoArgs []string
	if !noAutoStart {
		autoArgs = []string{"daemon", "--config", config.CanonicalPath(registryPath), "--socket", sockPath}
		if httpAddr != "" {
			autoArgs = append(autoArgs, "--http", httpAddr, "--http-best-effort")
		}
	}
	return mcpserver.RunStdioProxyWithProfile(ctx, sockPath, autoArgs, os.Stdin, os.Stdout, profile)
}
