package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	treedbAgentsSiteURL = "https://treedb.ai"
	treedbEngineSiteURL = "https://treedb.dev"
)

type setupQuestionOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Default     bool   `json:"default,omitempty"`
}

type setupQuestion struct {
	ID          string                `json:"id"`
	Prompt      string                `json:"prompt"`
	Type        string                `json:"type"` // "single" | "multi" | "confirm" | "text"
	Default     string                `json:"default,omitempty"`
	Description string                `json:"description,omitempty"`
	Options     []setupQuestionOption `json:"options,omitempty"`
}

type setupQuestionSchema struct {
	SchemaVersion int             `json:"schema_version"`
	Workflow      string          `json:"workflow"`
	Websites      []string        `json:"websites"`
	Questions     []setupQuestion `json:"questions"`
	Detected      struct {
		OSArch       string   `json:"os_arch"`
		Clients      []string `json:"detected_clients"`
		IsGitRepo    bool     `json:"is_git_repo"`
		AppleSilicon bool     `json:"apple_silicon"`
	} `json:"detected"`
}

func buildSetupQuestionSchema(home, cwd string) setupQuestionSchema {
	detected := detectInstalledSetupClients(home)
	isGit := false
	if cwd != "" {
		if _, err := os.Stat(filepath.Join(cwd, ".git")); err == nil {
			isGit = true
		}
	}
	var s setupQuestionSchema
	s.SchemaVersion = 1
	s.Workflow = "Discover -> Ask Once -> Preview -> Apply -> Verify"
	s.Websites = []string{treedbAgentsSiteURL, treedbEngineSiteURL}
	s.Detected.OSArch = runtime.GOOS + "/" + runtime.GOARCH
	s.Detected.Clients = detected
	s.Detected.IsGitRepo = isGit
	s.Detected.AppleSilicon = runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"

	s.Questions = []setupQuestion{
		{
			ID:          "clients",
			Prompt:      "Which AI coding clients should TreeDB configure?",
			Type:        "multi",
			Default:     strings.Join(detected, ","),
			Description: "Updates MCP config, bundled skills, and client instructions only for selected clients.",
			Options: []setupQuestionOption{
				{Value: "claude", Label: "Claude Code"},
				{Value: "codex", Label: "OpenAI Codex CLI"},
				{Value: "cursor", Label: "Cursor"},
				{Value: "antigravity", Label: "Antigravity (Gemini)"},
				{Value: "pi", Label: "Pi Coding Agent"},
			},
		},
		{
			ID:          "directive_profile",
			Prompt:      "Which instruction profile fits how you work?",
			Type:        "single",
			Default:     "solo",
			Description: "Solo keeps your global CLAUDE.md/AGENTS.md compact; Fleet adds multi-agent coordination, leases, compute pool, and trace rules.",
			Options: []setupQuestionOption{
				{Value: "solo", Label: "Solo (Recommended)", Description: "Lean code search, AST call graphs, and drift-checked memory only.", Default: true},
				{Value: "fleet", Label: "Team / Fleet", Description: "Adds peer messaging, turn tracking, file leases, compute leasing, and trace search."},
			},
		},
		{
			ID:          "run_mode",
			Prompt:      "How should TreeDB run on this machine?",
			Type:        "single",
			Default:     "stdio",
			Description: "You can switch anytime with `treedb-repo-mcp dashboard on` or `setup --url ...`.",
			Options: []setupQuestionOption{
				{Value: "stdio", Label: "Local on-demand (Recommended for solo laptops)", Description: "No background service to manage; editors start TreeDB automatically over a private Unix socket.", Default: true},
				{Value: "http_daemon", Label: "Local HTTP daemon + /dashboard UI", Description: "Listens on 127.0.0.1:7337 to share one index across editors and browse the web dashboard."},
				{Value: "remote", Label: "Connect to an existing shared server", Description: "Point clients at a team or LAN Streamable HTTP MCP URL (verifies /health before saving)."},
			},
		},
		{
			ID:          "open_browser",
			Prompt:      "Open the TreeDB quickstart / dashboard in your browser?",
			Type:        "confirm",
			Default:     "no",
			Description: "Shows https://treedb.ai (interactive walkthrough) and https://treedb.dev (engine & benchmarks), plus /dashboard when HTTP is enabled.",
		},
		{
			ID:          "bug_reports",
			Prompt:      "Opt in to Level-1 local bug reports? (strictly off by default)",
			Type:        "single",
			Default:     "off",
			Description: "No source code, prompts, file paths, repo names, or tokens ever leave your machine. Level-1 only generates a previewable, secret-redacted diagnostic bundle and pre-filled GitHub Issue URL when you run `treedb-repo-mcp bug-report`.",
			Options: []setupQuestionOption{
				{Value: "off", Label: "Off (default)", Description: "Do not enable diagnostic bug-report hints.", Default: true},
				{Value: "local", Label: "Local redacted bundles (Level 1)", Description: "Zero automatic uploads; preview and submit via GitHub Issue URL only. Change anytime with `treedb-repo-mcp feedback off`."},
			},
		},
		{
			ID:          "extras",
			Prompt:      "Configure any optional extras?",
			Type:        "multi",
			Default:     "",
			Description: "Skip for the fastest setup; each can be enabled later.",
			Options: []setupQuestionOption{
				{Value: "apple_metal_embed", Label: "Apple Silicon local Metal embeddings (~168 MB download, darwin/arm64 only)"},
				{Value: "github_app_autoreview", Label: "PR auto-review with dedicated GitHub App + HMAC webhooks (docs/github-app-and-webhooks.md)"},
				{Value: "doc_corpus", Label: "Local PDF & rich-document corpus indexing (--profile=docs)"},
				{Value: "otlp_traces", Label: "Local OTLP agent trace capture (--emit-otlp)"},
			},
		},
	}
	return s
}

func detectInstalledSetupClients(home string) []string {
	var detected []string
	if pathExists(filepath.Join(home, ".gemini")) {
		detected = append(detected, "antigravity")
	}
	if pathExists(filepath.Join(home, ".codex")) {
		detected = append(detected, "codex")
	}
	if pathExists(filepath.Join(home, ".claude")) || pathExists(filepath.Join(home, ".claude.json")) {
		detected = append(detected, "claude")
	}
	if pathExists(filepath.Join(home, ".cursor")) {
		detected = append(detected, "cursor")
	}
	if pathExists(resolvePiAgentDir(home)) || pathExists(filepath.Join(home, ".pi")) {
		detected = append(detected, "pi")
	}
	return detected
}

type interactiveSetupAnswers struct {
	clients          []string
	directiveProfile string
	runMode          string
	httpURL          string
	bugReports       string
	openWebsite      bool
	confirmed        bool
}

func isValidHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")
}

func runInteractiveSetupWizard(in io.Reader, out io.Writer, home, regArg string) (interactiveSetupAnswers, error) {
	reader := bufio.NewReader(in)
	prompt := func(q, def string) (string, error) {
		if def != "" {
			fmt.Fprintf(out, "%s [%s]: ", q, def)
		} else {
			fmt.Fprintf(out, "%s: ", q)
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && line == "" {
				return "", io.EOF
			}
			if !errors.Is(err, io.EOF) {
				return "", err
			}
		}
		ans := strings.TrimSpace(line)
		if ans == "" {
			return def, nil
		}
		return ans, nil
	}
	confirm := func(q string, defYes bool) (bool, error) {
		defLabel := "y/N"
		if defYes {
			defLabel = "Y/n"
		}
		ans, err := prompt(fmt.Sprintf("%s (%s)", q, defLabel), "")
		if err != nil {
			return false, err
		}
		switch strings.ToLower(strings.TrimSpace(ans)) {
		case "":
			return defYes, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			return defYes, nil
		}
	}

	fmt.Fprintln(out, "TreeDB for Agents — Interactive Setup")
	fmt.Fprintf(out, "  Learn more: %s  |  Engine & benchmarks: %s\n\n", treedbAgentsSiteURL, treedbEngineSiteURL)

	detected := detectInstalledSetupClients(home)
	allClients := []string{"claude", "codex", "cursor", "antigravity", "pi"}
	var ans interactiveSetupAnswers
	if len(detected) > 0 {
		raw, err := prompt("1) Clients to configure (comma-separated: "+strings.Join(allClients, ",")+")", strings.Join(detected, ","))
		if err != nil {
			return ans, err
		}
		ans.clients, err = resolveSetupClients(home, raw)
		if err != nil {
			return ans, err
		}
	} else {
		fmt.Fprintln(out, "1) No AI coding client directories detected automatically.")
		raw, err := prompt("   Enter client(s) to configure (comma-separated: "+strings.Join(allClients, ",")+", or leave blank to cancel)", "")
		if err != nil {
			return ans, err
		}
		if strings.TrimSpace(raw) == "" {
			return ans, nil
		}
		ans.clients, err = resolveSetupClients(home, raw)
		if err != nil {
			return ans, err
		}
	}

	profRaw, err := prompt("2) Instruction profile — solo (lean default) or fleet (multi-agent/leases/compute)", "solo")
	if err != nil {
		return ans, err
	}
	if strings.EqualFold(strings.TrimSpace(profRaw), "fleet") {
		ans.directiveProfile = "fleet"
	} else {
		ans.directiveProfile = "solo"
	}

	fmt.Fprintln(out, "3) Run mode:")
	fmt.Fprintln(out, "   1. Local on-demand (recommended for solo laptops — private Unix socket, no background service)")
	fmt.Fprintln(out, "   2. Local HTTP daemon + /dashboard UI (127.0.0.1:7337, shared across editors)")
	fmt.Fprintln(out, "   3. Connect to an existing shared server URL")
	modeRaw, err := prompt("   Choose 1, 2, or 3", "1")
	if err != nil {
		return ans, err
	}
	switch strings.TrimSpace(modeRaw) {
	case "2", "http_daemon", "daemon":
		ans.runMode = "http_daemon"
		ans.httpURL = "http://127.0.0.1:7337/mcp"
		fmt.Fprintf(out, "   Tip: enable on login later or start with `treedb-repo-mcp daemon --config %s --http 127.0.0.1:7337`\n", regArg)
	case "3", "remote":
		ans.runMode = "remote"
		u, err := prompt("   Shared MCP URL (e.g. http://host:7337/mcp)", "")
		if err != nil {
			return ans, err
		}
		u = strings.TrimSpace(u)
		if !isValidHTTPURL(u) {
			return ans, fmt.Errorf("invalid remote MCP URL %q (expected http(s)://host[:port]/mcp)", u)
		}
		ans.httpURL = u
		if ok := probeHealthEndpoint(ans.httpURL); ok {
			fmt.Fprintln(out, "   Verified /health OK.")
		} else {
			keep, cErr := confirm("   Could not reach /health right now — save this URL anyway?", false)
			if cErr != nil {
				return ans, cErr
			}
			if !keep {
				return interactiveSetupAnswers{}, nil
			}
		}
	default:
		ans.runMode = "stdio"
	}

	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		fmt.Fprintln(out, "   Apple Silicon note: `repo add` offers optional local Metal embeddings (~168 MB); pass `--lexical-only` to skip.")
	}
	fmt.Fprintf(out, "   Optional PR auto-review (GitHub App + HMAC webhooks): see docs/github-app-and-webhooks.md\n")

	bugYes, err := confirm("4) Help improve TreeDB with Level-1 local bug reports? (no source/prompts/paths/tokens ever leave your machine; off by default)", false)
	if err != nil {
		return ans, err
	}
	if bugYes {
		ans.bugReports = "local"
	} else {
		ans.bugReports = "off"
	}

	browserTarget := treedbAgentsSiteURL
	if ans.runMode == "remote" && ans.httpURL != "" {
		if d := deriveEndpointURL(ans.httpURL, "/dashboard"); d != "" {
			browserTarget = d
		}
	}
	openWeb, err := confirm("5) Open "+browserTarget+" in your browser?", false)
	if err != nil {
		return ans, err
	}
	ans.openWebsite = openWeb

	ans.confirmed = true
	return ans, nil
}

func deriveEndpointURL(rawMCPURL, suffix string) string {
	u, err := url.Parse(strings.TrimSpace(rawMCPURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	trimmedPath := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/mcp")
	u.Path = trimmedPath + suffix
	return u.String()
}

func probeHealthEndpoint(mcpURL string) bool {
	healthURL := deriveEndpointURL(mcpURL, "/health")
	if healthURL == "" {
		return false
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(healthURL)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func openURLInBrowser(rawURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "linux":
		cmd = exec.Command("xdg-open", rawURL)
	default:
		return fmt.Errorf("unsupported OS %s for browser open", runtime.GOOS)
	}
	return cmd.Start()
}

func printSetupQuestionsJSON(w io.Writer, home, cwd string) error {
	schema := buildSetupQuestionSchema(home, cwd)
	data, err := jsoncodec.MarshalIndent(schema, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", data)
	return err
}

func printFirst60SecondsSummary(w io.Writer, cfgPath, httpURL, runMode string) {
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "First 60 Seconds — try TreeDB:")
	resolved := config.ExpandHomePath(cfgPath)
	if httpURL == "" || runMode == "http_daemon" {
		if _, err := os.Stat(resolved); os.IsNotExist(err) {
			fmt.Fprintln(w, "  1. treedb-repo-mcp repo add \"$(pwd)\"")
			fmt.Fprintln(w, "  2. treedb-repo-mcp sync")
			if runMode == "http_daemon" {
				fmt.Fprintf(w, "  3. treedb-repo-mcp daemon --config %s --http 127.0.0.1:7337\n", cfgPath)
			}
		} else {
			fmt.Fprintln(w, "  1. treedb-repo-mcp repos status")
		}
	}
	if httpURL != "" {
		if dashURL := deriveEndpointURL(httpURL, "/dashboard"); dashURL != "" {
			fmt.Fprintf(w, "  Dashboard: %s\n", dashURL)
		}
	}
	fmt.Fprintln(w, "  Try asking your coding agent:")
	fmt.Fprintln(w, "    - \"Use treedb to find the main entry point and trace its callers.\"")
	fmt.Fprintln(w, "    - \"Search for error handling around config loading with phrase_search.\"")
	fmt.Fprintln(w, "    - \"Save the key architecture invariant you found with memory_retain.\"")
	fmt.Fprintf(w, "  Docs & walkthrough: %s  |  Engine: %s\n", treedbAgentsSiteURL, treedbEngineSiteURL)
}
