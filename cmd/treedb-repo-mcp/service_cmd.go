package main

import (
	"flag"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

const (
	launchdServiceLabel = "dev.treedb.repo-mcp"
	systemdUnitName     = "treedb-repo-mcp.service"
)

// serviceExecRunner allows unit tests to stub launchctl / systemctl calls.
var serviceExecRunner = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

func serviceFilePath(goos, home string) string {
	switch goos {
	case "darwin":
		return filepath.Join(home, "Library", "LaunchAgents", launchdServiceLabel+".plist")
	default:
		return filepath.Join(home, ".config", "systemd", "user", systemdUnitName)
	}
}

// escapeSystemdSpecifiers escapes literal % characters as %% so systemd does
// not treat path segments (e.g. %Q, %h) as unit specifiers.
func escapeSystemdSpecifiers(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

func renderSystemdUserUnit(binPath, cfgPath, httpAddr, envFile string) string {
	execArgs := []string{quoteSystemdArg(binPath), "daemon", "--config", quoteSystemdArg(cfgPath)}
	if strings.TrimSpace(httpAddr) != "" {
		execArgs = append(execArgs, "--http", quoteSystemdArg(strings.TrimSpace(httpAddr)))
	}
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=TreeDB for Agents MCP Daemon\n")
	b.WriteString("After=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	if strings.TrimSpace(envFile) != "" {
		fmt.Fprintf(&b, "EnvironmentFile=-%s\n", escapeSystemdSpecifiers(strings.TrimSpace(envFile)))
	}
	fmt.Fprintf(&b, "ExecStart=%s\n", strings.Join(execArgs, " "))
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=3\n\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return b.String()
}

func quoteSystemdArg(s string) string {
	s = escapeSystemdSpecifiers(s)
	if !strings.ContainsAny(s, " \t\"\\") {
		return s
	}
	esc := strings.ReplaceAll(s, "\\", "\\\\")
	esc = strings.ReplaceAll(esc, "\"", "\\\"")
	return "\"" + esc + "\""
}

func renderLaunchdPlist(binPath, cfgPath, httpAddr, envFile, logPath string) string {
	args := []string{binPath, "daemon", "--config", cfgPath}
	if strings.TrimSpace(httpAddr) != "" {
		args = append(args, "--http", strings.TrimSpace(httpAddr))
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0"><dict>` + "\n")
	fmt.Fprintf(&b, "  <key>Label</key><string>%s</string>\n", html.EscapeString(launchdServiceLabel))
	b.WriteString("  <key>ProgramArguments</key><array>\n")
	if strings.TrimSpace(envFile) != "" {
		// Load secrets at runtime from the 0600 env file instead of inlining them in the plist.
		wrapper := "set -a; [ -f \"$1\" ] && . \"$1\"; set +a; shift; exec \"$@\""
		fmt.Fprintf(&b, "    <string>/bin/sh</string>\n")
		fmt.Fprintf(&b, "    <string>-c</string>\n")
		fmt.Fprintf(&b, "    <string>%s</string>\n", html.EscapeString(wrapper))
		fmt.Fprintf(&b, "    <string>treedb-service</string>\n")
		fmt.Fprintf(&b, "    <string>%s</string>\n", html.EscapeString(strings.TrimSpace(envFile)))
	}
	for _, a := range args {
		fmt.Fprintf(&b, "    <string>%s</string>\n", html.EscapeString(a))
	}
	b.WriteString("  </array>\n")
	b.WriteString("  <key>RunAtLoad</key><true/>\n")
	b.WriteString("  <key>KeepAlive</key><true/>\n")
	if strings.TrimSpace(logPath) != "" {
		fmt.Fprintf(&b, "  <key>StandardOutPath</key><string>%s</string>\n", html.EscapeString(logPath))
		fmt.Fprintf(&b, "  <key>StandardErrorPath</key><string>%s</string>\n", html.EscapeString(logPath))
	}
	b.WriteString("</dict></plist>\n")
	return b.String()
}

func isServiceNotLoadedMessage(goos, out string) bool {
	low := strings.ToLower(out)
	if goos == "darwin" {
		return strings.Contains(low, "could not find specified service") ||
			strings.Contains(low, "no such process") ||
			strings.Contains(low, "not loaded")
	}
	if strings.Contains(low, "failed to connect to bus") || strings.Contains(low, "failed to connect to scope") {
		return false
	}
	return strings.Contains(low, "not loaded") ||
		strings.Contains(low, "does not exist") ||
		strings.Contains(low, "not found") ||
		strings.Contains(low, "no such file or directory")
}

func deactivateAndRemoveService(goos, svcPath string) error {
	if goos == "darwin" {
		if out, err := serviceExecRunner("launchctl", "unload", "-w", svcPath); err != nil {
			if !isServiceNotLoadedMessage(goos, string(out)) {
				return fmt.Errorf("launchctl unload failed (service file preserved at %s): %w: %s", svcPath, err, strings.TrimSpace(string(out)))
			}
		}
		if err := os.Remove(svcPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if out, err := serviceExecRunner("systemctl", "--user", "disable", "--now", systemdUnitName); err != nil {
		if !isServiceNotLoadedMessage(goos, string(out)) {
			return fmt.Errorf("systemctl --user disable --now failed (service file preserved at %s): %w: %s", svcPath, err, strings.TrimSpace(string(out)))
		}
	}
	if err := os.Remove(svcPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if out, err := serviceExecRunner("systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("service file removed, but systemctl --user daemon-reload failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runServiceCommand(args []string) error {
	sub := "status"
	subArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		subArgs = args[1:]
	}
	fs := flag.NewFlagSet("service "+sub, flag.ContinueOnError)
	cfgPath := fs.String("config", config.DefaultRegistryPath(), "Path to multi-repo registry file")
	httpAddr := fs.String("http", "", "Optional HTTP/dashboard bind address override (empty preserves repos.toml http_addr)")
	envFile := fs.String("env-file", "", "Optional 0600 env file sourced at daemon startup (secrets are never inlined)")
	dryRun := fs.Bool("dry-run", false, "Print generated service definition without writing files")
	if err := fs.Parse(subArgs); err != nil {
		return err
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	svcPath := serviceFilePath(runtime.GOOS, home)

	switch sub {
	case "status":
		if _, err := os.Stat(svcPath); os.IsNotExist(err) {
			fmt.Printf("Service: not installed (%s)\n", svcPath)
			return nil
		}
		fmt.Printf("Service: installed (%s)\n", svcPath)
		return nil

	case "install":
		binPath, err := os.Executable()
		if err != nil {
			if lp, lErr := exec.LookPath("treedb-repo-mcp"); lErr == nil {
				binPath = lp
			} else {
				return fmt.Errorf("resolve treedb-repo-mcp binary path: %w", err)
			}
		}
		resolvedCfg, err := resolveAbsoluteServicePath(*cfgPath)
		if err != nil {
			return fmt.Errorf("resolve --config path: %w", err)
		}
		resolvedEnv := ""
		if strings.TrimSpace(*envFile) != "" {
			resolvedEnv, err = resolveAbsoluteServicePath(*envFile)
			if err != nil {
				return fmt.Errorf("resolve --env-file path: %w", err)
			}
		}
		var content string
		if runtime.GOOS == "darwin" {
			logPath := filepath.Join(home, "Library", "Logs", "treedb-repo-mcp.log")
			content = renderLaunchdPlist(binPath, resolvedCfg, *httpAddr, resolvedEnv, logPath)
		} else {
			content = renderSystemdUserUnit(binPath, resolvedCfg, *httpAddr, resolvedEnv)
		}
		if *dryRun {
			fmt.Printf("[dry-run] would write %s:\n%s", svcPath, content)
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
			return err
		}
		if err := writeFileAtomic(svcPath, []byte(content), 0o644); err != nil {
			return err
		}
		fmt.Printf("Installed user login service at %s\n", svcPath)
		if runtime.GOOS == "darwin" {
			fmt.Printf("Activate with: launchctl load -w %q\n", svcPath)
		} else {
			fmt.Printf("Activate with: systemctl --user daemon-reload && systemctl --user enable --now %s\n", systemdUnitName)
		}
		return nil

	case "uninstall", "remove":
		if *dryRun {
			fmt.Printf("[dry-run] would deactivate and remove %s\n", svcPath)
			return nil
		}
		if err := deactivateAndRemoveService(runtime.GOOS, svcPath); err != nil {
			return err
		}
		fmt.Printf("Deactivated and removed user login service %s\n", svcPath)
		return nil

	default:
		return fmt.Errorf("usage: treedb-repo-mcp service [status|install|uninstall] [--config path] [--http addr] [--env-file path] [--dry-run]")
	}
}

func resolveAbsoluteServicePath(raw string) (string, error) {
	expanded := config.ExpandHomePath(strings.TrimSpace(raw))
	if expanded == "" {
		return "", nil
	}
	return filepath.Abs(expanded)
}
