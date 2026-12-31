package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buger/jsonparser"
	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/skills"
)

type doctorCheck struct {
	Name        string `json:"name"`
	Status      string `json:"status"` // "ok" | "warn" | "fail"
	Summary     string `json:"summary"`
	Remediation string `json:"remediation,omitempty"`
}

type doctorReport struct {
	Version     string        `json:"version"`
	OSArch      string        `json:"os_arch"`
	Overall     string        `json:"overall"` // "ok" | "warn" | "fail"
	Checks      []doctorCheck `json:"checks"`
	HasFailures bool          `json:"has_failures"`
}

func runDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultRegistryPath(), "Path to multi-repo registry file (repos.toml or repos.json)")
	jsonOut := fs.Bool("json", false, "Emit structured JSON report")
	if err := fs.Parse(args); err != nil {
		return err
	}

	home, _ := os.UserHomeDir()
	rep := buildDoctorReport(home, *cfgPath)
	if *jsonOut {
		data, err := jsoncodec.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		fmt.Printf("%s\n", data)
	} else {
		fmt.Printf("treedb-repo-mcp doctor (%s, %s)\n", rep.Version, rep.OSArch)
		for _, c := range rep.Checks {
			tag := "[OK]  "
			switch c.Status {
			case "warn":
				tag = "[WARN]"
			case "fail":
				tag = "[FAIL]"
			}
			fmt.Printf("  %s %-22s %s\n", tag, c.Name, c.Summary)
			if c.Remediation != "" {
				fmt.Printf("         -> Fix: %s\n", c.Remediation)
			}
		}
	}
	if rep.HasFailures {
		return fmt.Errorf("doctor detected one or more failures")
	}
	return nil
}

func buildDoctorReport(home, cfgPath string) doctorReport {
	return buildDoctorReportWithEnv(home, cfgPath, autoreview.PreflightEnv{HomeDir: home})
}

func buildDoctorReportWithEnv(home, cfgPath string, env autoreview.PreflightEnv) doctorReport {
	rep := doctorReport{
		Version: mcpserver.ServerVersion,
		OSArch:  runtime.GOOS + "/" + runtime.GOARCH,
		Overall: "ok",
	}
	add := func(c doctorCheck) {
		rep.Checks = append(rep.Checks, c)
		if c.Status == "fail" {
			rep.HasFailures = true
			rep.Overall = "fail"
		} else if c.Status == "warn" && rep.Overall == "ok" {
			rep.Overall = "warn"
		}
	}

	// 1. Binary on PATH
	if p, err := exec.LookPath("treedb-repo-mcp"); err == nil {
		add(doctorCheck{Name: "binary", Status: "ok", Summary: p})
	} else {
		add(doctorCheck{
			Name:        "binary",
			Status:      "warn",
			Summary:     "treedb-repo-mcp not found on PATH",
			Remediation: "Add ~/.local/bin (or your install directory) to PATH",
		})
	}

	// 2. Preferences
	prefs, pErr := config.LoadPreferences(config.DefaultPreferencesPath())
	if pErr != nil {
		add(doctorCheck{
			Name:        "preferences",
			Status:      "warn",
			Summary:     pErr.Error(),
			Remediation: "Check ~/.config/treedb-mcp/preferences.json or rerun `treedb-repo-mcp setup`",
		})
	} else {
		add(doctorCheck{
			Name:    "preferences",
			Status:  "ok",
			Summary: fmt.Sprintf("profile=%s run_mode=%s bug_reports=%s", prefs.DirectiveProfile, prefs.RunMode, prefs.BugReports),
		})
	}

	// 3. Detected client configs
	detected := detectInstalledSetupClients(home)
	if len(detected) == 0 {
		add(doctorCheck{
			Name:        "clients",
			Status:      "warn",
			Summary:     "no AI coding client directories detected",
			Remediation: "Run `treedb-repo-mcp setup --client <claude|codex|cursor|antigravity|pi>`",
		})
	} else {
		add(doctorCheck{
			Name:    "clients",
			Status:  "ok",
			Summary: "detected " + strings.Join(detected, ", "),
		})
	}

	// 4. Registry config
	resolvedCfg := config.ExpandHomePath(cfgPath)
	reg, regErr := config.LoadRegistry(resolvedCfg)
	if errors.Is(regErr, os.ErrNotExist) {
		add(doctorCheck{
			Name:        "registry",
			Status:      "warn",
			Summary:     fmt.Sprintf("%s not found", resolvedCfg),
			Remediation: "Register a repo with `treedb-repo-mcp repo add \"$(pwd)\"`",
		})
		return rep
	} else if regErr != nil {
		add(doctorCheck{
			Name:        "registry",
			Status:      "fail",
			Summary:     regErr.Error(),
			Remediation: "Fix syntax error in " + resolvedCfg,
		})
		return rep
	}
	add(doctorCheck{
		Name:    "registry",
		Status:  "ok",
		Summary: fmt.Sprintf("%d repo(s) registered in %s", len(reg.Repos), resolvedCfg),
	})

	// 5. GitHub auth / auto_review / webhook checks
	if reg.GitHubAuth != nil && reg.GitHubAuth.EffectiveMode() == config.GitHubAuthModeGitHubApp {
		hasKey := strings.TrimSpace(reg.GitHubAuth.PrivateKeyFile) != "" || strings.TrimSpace(reg.GitHubAuth.PrivateKeyEnv) != ""
		if reg.GitHubAuth.AppID <= 0 || reg.GitHubAuth.InstallationID <= 0 || !hasKey {
			add(doctorCheck{
				Name:        "github_auth",
				Status:      "fail",
				Summary:     "github_app mode missing app_id, installation_id, or private key",
				Remediation: "See docs/github-app-and-webhooks.md",
			})
		} else if kf := strings.TrimSpace(reg.GitHubAuth.PrivateKeyFile); kf != "" {
			if _, err := os.Stat(config.ExpandHomePath(kf)); err != nil {
				add(doctorCheck{
					Name:        "github_auth",
					Status:      "fail",
					Summary:     fmt.Sprintf("private_key_file unreadable: %v", err),
					Remediation: "Verify file path and chmod 600 " + kf,
				})
			} else {
				add(doctorCheck{Name: "github_auth", Status: "ok", Summary: fmt.Sprintf("github_app (app_id=%d, installation_id=%d)", reg.GitHubAuth.AppID, reg.GitHubAuth.InstallationID)})
			}
		} else if os.Getenv(strings.TrimSpace(reg.GitHubAuth.PrivateKeyEnv)) == "" {
			add(doctorCheck{
				Name:        "github_auth",
				Status:      "fail",
				Summary:     fmt.Sprintf("private_key_env %s is unset or empty", strings.TrimSpace(reg.GitHubAuth.PrivateKeyEnv)),
				Remediation: fmt.Sprintf("Export %s before starting the daemon", strings.TrimSpace(reg.GitHubAuth.PrivateKeyEnv)),
			})
		} else {
			add(doctorCheck{Name: "github_auth", Status: "ok", Summary: fmt.Sprintf("github_app via env %s", reg.GitHubAuth.PrivateKeyEnv)})
		}
	} else {
		add(doctorCheck{Name: "github_auth", Status: "ok", Summary: "token mode (GITHUB_TOKEN / GH_TOKEN / gh CLI)"})
	}

	if reg.AutoReview != nil && reg.AutoReview.Enabled {
		if secEnv := strings.TrimSpace(reg.AutoReview.WebhookSecretEnv); secEnv != "" {
			if os.Getenv(secEnv) == "" {
				add(doctorCheck{
					Name:        "webhook",
					Status:      "warn",
					Summary:     fmt.Sprintf("%s is not set in current shell environment", secEnv),
					Remediation: fmt.Sprintf("Source your webhook env file so %s is exported when starting the daemon", secEnv),
				})
			} else {
				add(doctorCheck{Name: "webhook", Status: "ok", Summary: fmt.Sprintf("POST /webhooks/github configured (%s set)", secEnv)})
			}
		}

		pf := autoreview.InspectAutoReviewPreflight(&reg, env)
		if pf.HTTPBlocked {
			add(doctorCheck{
				Name:        "auto_review_http",
				Status:      "fail",
				Summary:     pf.HTTPError,
				Remediation: "Set tls.require_client_cert = false in repos.toml (or run a separate listener without mTLS for auto_review)",
			})
		} else if pf.HTTPAddrSet {
			add(doctorCheck{
				Name:    "auto_review_http",
				Status:  "ok",
				Summary: fmt.Sprintf("http_addr configured (%s)", strings.TrimSpace(reg.HTTPAddr)),
			})
		} else {
			add(doctorCheck{
				Name:        "auto_review_http",
				Status:      "warn",
				Summary:     "http_addr is not set in registry config (auto-review requires an HTTP MCP endpoint)",
				Remediation: `Set http_addr = "127.0.0.1:7337" in repos.toml or pass --http 127.0.0.1:7337 when starting the daemon`,
			})
		}

		ar := pf.ActiveRunner
		if !ar.BinaryFound {
			if autoreview.IsRelativeRunnerBin(ar.Binary) {
				add(doctorCheck{
					Name:        "auto_review_runner",
					Status:      "warn",
					Summary:     fmt.Sprintf("runner %q uses relative runner_bin %q (unverified from current working directory)", ar.Runner, ar.Binary),
					Remediation: ar.Hint,
				})
			} else {
				summary := fmt.Sprintf("runner %q binary %q not found on PATH", ar.Runner, ar.Binary)
				if ar.Binary == "" {
					summary = fmt.Sprintf("runner %q has no binary configured", ar.Runner)
				}
				add(doctorCheck{
					Name:        "auto_review_runner",
					Status:      "fail",
					Summary:     summary,
					Remediation: ar.Hint,
				})
			}
		} else {
			add(doctorCheck{
				Name:    "auto_review_runner",
				Status:  "ok",
				Summary: fmt.Sprintf("runner=%s binary=%s", ar.Runner, ar.Binary),
			})
		}

		if !ar.AuthReady {
			add(doctorCheck{
				Name:        "auto_review_auth",
				Status:      "warn",
				Summary:     fmt.Sprintf("runner=%s credentials not detected (%s)", ar.Runner, ar.AuthSource),
				Remediation: ar.Hint,
			})
		} else {
			add(doctorCheck{
				Name:    "auto_review_auth",
				Status:  "ok",
				Summary: fmt.Sprintf("runner=%s auth=%s", ar.Runner, ar.AuthSource),
			})
		}

		if len(pf.ConfigWarnings) > 0 {
			add(doctorCheck{
				Name:        "auto_review_config",
				Status:      "warn",
				Summary:     strings.Join(pf.ConfigWarnings, "; "),
				Remediation: "Update [auto_review] in " + resolvedCfg,
			})
		} else {
			add(doctorCheck{
				Name:    "auto_review_config",
				Status:  "ok",
				Summary: fmt.Sprintf("mode=%s runner=%s", reg.AutoReview.EffectiveMode(), ar.Runner),
			})
		}
	}

	// 6. Optional HTTP daemon /health probe
	if addr := strings.TrimSpace(reg.HTTPAddr); addr != "" {
		probeHost := addr
		if strings.HasPrefix(probeHost, "0.0.0.0:") {
			probeHost = "127.0.0.1:" + strings.TrimPrefix(probeHost, "0.0.0.0:")
		}
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get("http://" + probeHost + "/health")
		if err != nil {
			add(doctorCheck{
				Name:        "daemon_http",
				Status:      "warn",
				Summary:     fmt.Sprintf("http://%s/health unreachable (%v)", probeHost, err),
				Remediation: fmt.Sprintf("Start daemon: treedb-repo-mcp daemon --config %s --http %s", resolvedCfg, addr),
			})
		} else {
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				add(doctorCheck{Name: "daemon_http", Status: "ok", Summary: fmt.Sprintf("http://%s/health -> %d", probeHost, resp.StatusCode)})
			} else {
				add(doctorCheck{Name: "daemon_http", Status: "warn", Summary: fmt.Sprintf("http://%s/health -> %d", probeHost, resp.StatusCode)})
			}
		}
	} else {
		add(doctorCheck{Name: "daemon_http", Status: "ok", Summary: "Unix socket only (on-demand stdio mode)"})
	}
	return rep
}

func runFeedback(args []string) error {
	action := "status"
	if len(args) > 0 {
		action = strings.ToLower(strings.TrimSpace(args[0]))
	}
	pPath := config.DefaultPreferencesPath()
	prefs, err := config.LoadPreferences(pPath)
	if err != nil {
		return err
	}
	switch action {
	case "status":
		fmt.Printf("bug_reports = %s (file: %s)\n", prefs.BugReports, pPath)
		fmt.Println("Level-1 only: zero automatic uploads. `treedb-repo-mcp bug-report` builds a local redacted bundle and pre-filled GitHub Issue URL.")
		return nil
	case "on", "local", "enable":
		prefs.BugReports = "local"
		if err := config.SavePreferences(pPath, prefs); err != nil {
			return err
		}
		fmt.Println("Enabled Level-1 local bug reports (zero automatic uploads; preview via `treedb-repo-mcp bug-report`).")
		return nil
	case "off", "disable":
		prefs.BugReports = "off"
		if err := config.SavePreferences(pPath, prefs); err != nil {
			return err
		}
		fmt.Println("Disabled bug reports.")
		return nil
	default:
		return fmt.Errorf("usage: treedb-repo-mcp feedback [status|on|off]")
	}
}

var (
	redactTokenRe = regexp.MustCompile(`(?i)\b(ghp_[A-Za-z0-9_]{10,}|gho_[A-Za-z0-9_]{10,}|ghs_[A-Za-z0-9_]{10,}|github_pat_[A-Za-z0-9_]{10,}|sk-[A-Za-z0-9_-]{12,}|bearer\s+[A-Za-z0-9._-]+)\b`)
	redactPEMRe   = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	redactEmailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	redactPathRe  = regexp.MustCompile(`(/(Users|home|tmp|var|opt|mnt)/[^\s"':,]+|[A-Za-z]:\\[^\s"':,]+)`)
)

// redactDiagnosticText strips secrets, PEM blocks, emails, and local file paths
// before any diagnostic bundle or title is printed or placed into a GitHub Issue URL.
func redactDiagnosticText(in string) string {
	out := redactPEMRe.ReplaceAllString(in, "[REDACTED_PRIVATE_KEY]")
	out = redactTokenRe.ReplaceAllString(out, "[REDACTED_TOKEN]")
	out = redactEmailRe.ReplaceAllString(out, "[REDACTED_EMAIL]")
	out = redactPathRe.ReplaceAllString(out, "<PATH>")
	return out
}

// buildBugReportBundle emits strictly allowlisted anonymized status fields —
// never raw executable paths, raw registry errors, repo names, or private keys.
func redactRepoNames(in string, repoNames []string) string {
	out := redactDiagnosticText(in)
	for _, name := range repoNames {
		if name == "" || strings.EqualFold(name, "tree-db/treedb-repo-mcp") {
			continue
		}
		out = strings.ReplaceAll(out, name, "[REDACTED_REPO]")
	}
	return out
}

func buildBugReportBundle(home, cfgPath, note string) string {
	return buildBugReportBundleWithRepos(home, cfgPath, note, nil)
}

func buildBugReportBundleWithRepos(home, cfgPath, note string, repoNames []string) string {
	rep := buildDoctorReport(home, cfgPath)
	var b strings.Builder
	fmt.Fprintf(&b, "### Environment\n")
	fmt.Fprintf(&b, "- treedb-repo-mcp: `%s`\n", rep.Version)
	fmt.Fprintf(&b, "- OS/Arch: `%s`\n", rep.OSArch)
	fmt.Fprintf(&b, "- Overall doctor status: `%s`\n", rep.Overall)
	if strings.TrimSpace(note) != "" {
		fmt.Fprintf(&b, "\n### User Summary\n%s\n", redactRepoNames(strings.TrimSpace(note), repoNames))
	}
	fmt.Fprintf(&b, "\n### Anonymized Doctor Checks\n")
	for _, c := range rep.Checks {
		fmt.Fprintf(&b, "- [%s] `%s`\n", strings.ToUpper(c.Status), c.Name)
	}
	if reg, err := config.LoadRegistry(config.ExpandHomePath(cfgPath)); err == nil {
		mode := "token"
		if reg.GitHubAuth != nil {
			mode = reg.GitHubAuth.EffectiveMode()
		}
		fmt.Fprintf(&b, "\n### Anonymized Config Summary\n")
		fmt.Fprintf(&b, "- Registered repo count: `%d`\n", len(reg.Repos))
		fmt.Fprintf(&b, "- GitHub auth mode: `%s`\n", mode)
		fmt.Fprintf(&b, "- HTTP listener configured: `%t`\n", strings.TrimSpace(reg.HTTPAddr) != "")
	}
	return redactDiagnosticText(b.String())
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func buildGitHubIssueURL(title, body string) string {
	const maxURLLen = 7000
	const base = "https://github.com/tree-db/treedb-repo-mcp/issues/new?"
	safeTitle := truncateUTF8(redactDiagnosticText(strings.TrimSpace(title)), 120)
	if safeTitle == "" {
		safeTitle = "Bug report: treedb-repo-mcp"
	}
	safeBody := redactDiagnosticText(body)

	encode := func(t, b string) string {
		q := url.Values{}
		q.Set("title", t)
		q.Set("body", b)
		return base + q.Encode()
	}
	if full := encode(safeTitle, safeBody); len(full) <= maxURLLen {
		return full
	}
	const suffix = "\n\n_(truncated to fit URL limit; paste full bundle from --out)_"
	lo, hi := 0, len(safeBody)
	best := encode(safeTitle, suffix)
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := truncateUTF8(safeBody, mid) + suffix
		u := encode(safeTitle, cand)
		if len(u) <= maxURLLen {
			best = u
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best
}

func runBugReport(args []string) error {
	fs := flag.NewFlagSet("bug-report", flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultRegistryPath(), "Path to multi-repo registry file")
	note := fs.String("summary", "", "Optional short description of what went wrong (will be secret/path redacted)")
	outFile := fs.String("out", "", "Optional path to save the redacted Markdown diagnostic bundle")
	title := fs.String("title", "Bug report: treedb-repo-mcp", "GitHub Issue title")
	if err := fs.Parse(args); err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	var repoNames []string
	if reg, rErr := config.LoadRegistry(config.ExpandHomePath(*cfgPath)); rErr == nil {
		for _, r := range reg.Repos {
			if n := strings.TrimSpace(r.Name); n != "" {
				repoNames = append(repoNames, n)
			}
			if g := strings.TrimSpace(r.GitHubRepo); g != "" {
				repoNames = append(repoNames, g)
			}
		}
	}
	bundle := buildBugReportBundleWithRepos(home, *cfgPath, *note, repoNames)
	fmt.Println("=== Redacted Level-1 Diagnostic Bundle (nothing sent automatically) ===")
	fmt.Println(bundle)
	if p := strings.TrimSpace(*outFile); p != "" {
		resolvedOut := config.ExpandHomePath(p)
		if err := writePrivateFileAtomic(resolvedOut, []byte(bundle)); err != nil {
			return err
		}
		fmt.Printf("\nSaved redacted bundle to %s (mode 0600)\n", p)
	}
	fmt.Printf("\nPre-filled GitHub Issue URL (review before submitting):\n%s\n", buildGitHubIssueURL(redactRepoNames(*title, repoNames), bundle))
	return nil
}

func removeManagedDirectiveBlock(path string, dryRun bool) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	s := string(raw)
	sIdx := strings.Index(s, setupDirectiveStart)
	if sIdx < 0 {
		return nil
	}
	eRel := strings.Index(s[sIdx:], setupDirectiveEnd)
	if eRel < 0 {
		return nil
	}
	endPos := sIdx + eRel + len(setupDirectiveEnd)
	updated := strings.TrimSpace(s[:sIdx])
	rest := strings.TrimSpace(s[endPos:])
	if rest != "" {
		if updated != "" {
			updated += "\n\n" + rest
		} else {
			updated = rest
		}
	}
	if updated != "" {
		updated += "\n"
	}
	if dryRun {
		fmt.Printf("[dry-run] remove managed directive block from %s\n", path)
		return nil
	}
	if updated == "" {
		return os.Remove(path)
	}
	return writeFileAtomic(path, []byte(updated), 0o644)
}

func removeManagedSkills(skillsDir string, dryRun bool) error {
	bundled := skills.BundledSkills()
	var errs []error
	for name := range bundled {
		dst := filepath.Join(skillsDir, name, "SKILL.md")
		raw, err := os.ReadFile(dst)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !strings.Contains(string(raw), skills.ManagedSkillMarker) {
			fmt.Printf("  preserved custom skill %s\n", dst)
			continue
		}
		if dryRun {
			fmt.Printf("[dry-run] remove managed skill %s\n", dst)
			continue
		}
		if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
		for rel, refContent := range skills.BundledSkillReferences()[name] {
			refDst := filepath.Join(skillsDir, name, filepath.FromSlash(rel))
			refRaw, rErr := os.ReadFile(refDst)
			if os.IsNotExist(rErr) {
				continue
			}
			if rErr != nil {
				errs = append(errs, rErr)
				continue
			}
			if string(refRaw) != refContent && !strings.Contains(string(refRaw), skills.ManagedSkillMarker) {
				fmt.Printf("  preserved custom skill reference %s\n", refDst)
				continue
			}
			if err := os.Remove(refDst); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
			_ = os.Remove(filepath.Dir(refDst))
		}
		_ = os.Remove(filepath.Dir(dst))
	}
	return errors.Join(errs...)
}

func isManagedTreeDBServerEntry(val any) bool {
	m, ok := val.(map[string]any)
	if !ok {
		return false
	}
	if cmd, ok := m["command"].(string); ok {
		base := strings.ToLower(filepath.Base(strings.TrimSpace(cmd)))
		if base == "treedb-repo-mcp" || base == "treedb-repo-mcp.exe" {
			return true
		}
	}
	if rawURL, ok := m["url"].(string); ok {
		if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && u.Host != "" {
			if strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/mcp") &&
				(strings.Contains(strings.ToLower(u.Host), "treedb") || u.Port() == "7337") {
				return true
			}
		}
	}
	return false
}

func removeJSONMCPServerEntry(path, serverName string, dryRun bool) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	root := &orderedJSONObject{}
	if err := jsoncodec.DecodeObject(raw, func(k, v []byte, dt jsonparser.ValueType) error {
		root.set(string(k), jsoncodec.RawValue(v, dt))
		return nil
	}); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	rawServersVal, ok := root.get("mcpServers")
	if !ok {
		return nil
	}
	rawServers, ok := rawServersVal.(jsoncodec.RawMessage)
	if !ok {
		return nil
	}
	servers := &orderedJSONObject{}
	if err := jsoncodec.DecodeObject(rawServers, func(k, v []byte, dt jsonparser.ValueType) error {
		servers.set(string(k), jsoncodec.RawValue(v, dt))
		return nil
	}); err != nil {
		return fmt.Errorf("parse %s mcpServers: %w", path, err)
	}
	rawEntryVal, exists := servers.get(serverName)
	if !exists {
		return nil
	}
	rawEntry, ok := rawEntryVal.(jsoncodec.RawMessage)
	if !ok {
		return nil
	}
	entryAny, err := jsoncodec.DecodeAny(rawEntry)
	if err != nil || !isManagedTreeDBServerEntry(entryAny) {
		fmt.Printf("  preserved custom mcpServers.%s in %s\n", serverName, path)
		return nil
	}
	if dryRun {
		fmt.Printf("[dry-run] remove %q from %s\n", serverName, path)
		return nil
	}
	filtered := &orderedJSONObject{}
	for _, f := range servers.fields {
		if f.Key != serverName {
			filtered.set(f.Key, f.Value)
		}
	}
	root.set("mcpServers", filtered)
	out, err := jsoncodec.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return writeFileAtomic(path, out, 0o644)
}

func stripTOMLHeaderLine(line string) (string, bool) {
	trim := strings.TrimSpace(line)
	if !strings.HasPrefix(trim, "[") {
		return "", false
	}
	isArray := strings.HasPrefix(trim, "[[")
	closeTok := "]"
	if isArray {
		closeTok = "]]"
	}
	start := len(closeTok)
	inSingle, inDouble, escaped := false, false, false
	for i := start; i < len(trim); i++ {
		c := trim[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ']':
			if strings.HasPrefix(trim[i:], closeTok) {
				after := strings.TrimSpace(trim[i+len(closeTok):])
				if after == "" || strings.HasPrefix(after, "#") {
					return strings.TrimSpace(trim[:i+len(closeTok)]), true
				}
				return "", false
			}
		}
	}
	return "", false
}

func isManagedCodexTOMLSection(sectionLines []string) bool {
	for _, raw := range sectionLines[1:] {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := parseTOMLQuotedValue(line[idx+1:])
		if key == "command" && val != "" {
			base := strings.ToLower(filepath.Base(strings.TrimSpace(val)))
			if base == "treedb-repo-mcp" || base == "treedb-repo-mcp.exe" {
				return true
			}
		}
		if key == "url" && val != "" {
			if u, err := url.Parse(strings.TrimSpace(val)); err == nil && u.Host != "" && strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/mcp") {
				if strings.Contains(strings.ToLower(u.Host), "treedb") || u.Port() == "7337" {
					return true
				}
			}
		}
	}
	return false
}

func removeCodexTOMLMCPSection(path, sectionName string, dryRun bool) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	header := "[mcp_servers." + sectionName + "]"
	lines := strings.Split(string(raw), "\n")
	var out []string
	var pending []string
	inTarget := false
	removed := false
	flushPending := func() {
		if !inTarget {
			return
		}
		if isManagedCodexTOMLSection(pending) {
			removed = true
		} else {
			fmt.Printf("  preserved custom %s in %s\n", header, path)
			out = append(out, pending...)
		}
		pending = nil
		inTarget = false
	}
	for _, line := range lines {
		if hdr, ok := stripTOMLHeaderLine(line); ok {
			flushPending()
			if hdr == header {
				inTarget = true
				pending = append(pending, line)
				continue
			}
		}
		if inTarget {
			pending = append(pending, line)
		} else {
			out = append(out, line)
		}
	}
	flushPending()
	if !removed {
		return nil
	}
	if dryRun {
		fmt.Printf("[dry-run] remove %s from %s\n", header, path)
		return nil
	}
	res := strings.TrimSpace(strings.Join(out, "\n"))
	if res != "" {
		res += "\n"
	}
	return writeFileAtomic(path, []byte(res), 0o644)
}

func runSetupUninstall(home string, clients []string, dryRun bool) error {
	var errs []error
	record := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	for _, c := range clients {
		switch c {
		case "antigravity":
			record(removeJSONMCPServerEntry(filepath.Join(home, ".gemini", "config", "mcp_config.json"), "treedb", dryRun))
			record(removeManagedDirectiveBlock(filepath.Join(home, ".gemini", "GEMINI.md"), dryRun))
			record(removeManagedSkills(filepath.Join(home, ".gemini", "skills"), dryRun))
		case "claude":
			record(removeJSONMCPServerEntry(filepath.Join(home, ".claude.json"), "treedb", dryRun))
			record(removeManagedDirectiveBlock(filepath.Join(home, ".claude", "CLAUDE.md"), dryRun))
			record(removeManagedSkills(filepath.Join(home, ".claude", "skills"), dryRun))
		case "codex":
			record(removeCodexTOMLMCPSection(filepath.Join(home, ".codex", "config.toml"), "treedb", dryRun))
			record(removeManagedDirectiveBlock(filepath.Join(home, ".codex", "AGENTS.md"), dryRun))
			record(removeManagedSkills(filepath.Join(home, ".codex", "skills"), dryRun))
		case "cursor":
			record(removeJSONMCPServerEntry(filepath.Join(home, ".cursor", "mcp.json"), "treedb", dryRun))
			record(removeManagedDirectiveBlock(filepath.Join(home, ".cursor", "rules", "treedb.mdc"), dryRun))
		case "pi":
			piDir := resolvePiAgentDir(home)
			record(removeJSONMCPServerEntry(filepath.Join(piDir, "mcp.json"), "treedb", dryRun))
			record(removeManagedDirectiveBlock(filepath.Join(piDir, "AGENTS.md"), dryRun))
			record(removeManagedSkills(filepath.Join(piDir, "skills"), dryRun))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("uninstall completed with errors: %w", err)
	}
	if dryRun {
		fmt.Printf("Dry run complete: would remove TreeDB-managed entries for client(s): %s\n", strings.Join(clients, ", "))
	} else {
		fmt.Printf("Removed TreeDB-managed entries for client(s): %s (custom configs and skills preserved)\n", strings.Join(clients, ", "))
	}
	return nil
}

func writePrivateFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".treedb-report-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func parseTOMLQuotedValue(raw string) string {
	trim := strings.TrimSpace(raw)
	if len(trim) < 2 {
		return ""
	}
	q := trim[0]
	if q != '"' && q != '\'' {
		return ""
	}
	var b strings.Builder
	esc := false
	for i := 1; i < len(trim); i++ {
		c := trim[i]
		if q == '"' && esc {
			b.WriteByte(c)
			esc = false
			continue
		}
		if q == '"' && c == '\\' {
			esc = true
			continue
		}
		if c == q {
			return b.String()
		}
		b.WriteByte(c)
	}
	return ""
}
