package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderServiceDefinitions_NoInlineSecretsAndProperEscaping(t *testing.T) {
	unit := renderSystemdUserUnit("/home/user/bin/treedb repo mcp", "/home/user/.config/treedb-mcp/repos.toml", "127.0.0.1:7337", "/home/user/.config/treedb-mcp/github-webhook.env")
	if !strings.Contains(unit, `EnvironmentFile=-/home/user/.config/treedb-mcp/github-webhook.env`) {
		t.Fatalf("systemd unit missing EnvironmentFile:\n%s", unit)
	}
	if !strings.Contains(unit, `"/home/user/bin/treedb repo mcp"`) {
		t.Fatalf("systemd unit failed to quote path with spaces:\n%s", unit)
	}

	plist := renderLaunchdPlist("/Applications/TreeDB/treedb-repo-mcp", "/Users/a&b/repos.toml", "127.0.0.1:7337", "/Users/a&b/github-webhook.env", "/Users/a&b/treedb.log")
	if !strings.Contains(plist, "<key>Label</key><string>dev.treedb.repo-mcp</string>") {
		t.Fatalf("plist missing label:\n%s", plist)
	}
	if !strings.Contains(plist, "a&amp;b/repos.toml") {
		t.Fatalf("plist failed to XML-escape path:\n%s", plist)
	}
	if !strings.Contains(plist, "/bin/sh") || !strings.Contains(plist, "a&amp;b/github-webhook.env") {
		t.Fatalf("plist missing runtime env-file wrapper:\n%s", plist)
	}
}

func TestResolveAbsoluteServicePath_ResolvesRelative(t *testing.T) {
	abs, err := resolveAbsoluteServicePath("./repos.toml")
	if err != nil {
		t.Fatalf("resolveAbsoluteServicePath: %v", err)
	}
	if !strings.HasPrefix(abs, "/") {
		t.Fatalf("expected absolute path, got %q", abs)
	}
}

func TestRenderSystemdUserUnit_EscapesPercentSpecifiers(t *testing.T) {
	unit := renderSystemdUserUnit("/opt/%Q/bin/treedb-repo-mcp", "/home/u/%h/repos.toml", "127.0.0.1:7337", "/home/u/%i/secrets.env")
	if !strings.Contains(unit, "/opt/%%Q/bin/treedb-repo-mcp") {
		t.Fatalf("expected %%Q escaped in ExecStart:\n%s", unit)
	}
	if !strings.Contains(unit, "/home/u/%%h/repos.toml") {
		t.Fatalf("expected %%h escaped in ExecStart:\n%s", unit)
	}
	if !strings.Contains(unit, "EnvironmentFile=-/home/u/%%i/secrets.env") {
		t.Fatalf("expected %%i escaped in EnvironmentFile:\n%s", unit)
	}
}

func TestDeactivateAndRemoveService_PreservesOnFailureAndIsIdempotent(t *testing.T) {
	orig := serviceExecRunner
	t.Cleanup(func() { serviceExecRunner = orig })

	dir := t.TempDir()
	svcPath := filepath.Join(dir, "treedb-repo-mcp.service")
	if err := os.WriteFile(svcPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Deactivation failure MUST preserve service file and return error.
	serviceExecRunner = func(name string, args ...string) ([]byte, error) {
		return []byte("Failed to connect to bus: No medium found"), fmt.Errorf("exit 1")
	}
	if err := deactivateAndRemoveService("linux", svcPath); err == nil {
		t.Fatalf("expected error when systemctl disable --now fails")
	}
	if _, err := os.Stat(svcPath); err != nil {
		t.Fatalf("service file must be preserved on deactivation failure: %v", err)
	}

	// 2. Not-loaded unit is treated idempotently and removes file, then daemon-reload runs.
	var calls []string
	serviceExecRunner = func(name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if len(args) >= 2 && args[1] == "disable" {
			return []byte("Unit treedb-repo-mcp.service not loaded."), fmt.Errorf("exit 5")
		}
		return nil, nil
	}
	if err := deactivateAndRemoveService("linux", svcPath); err != nil {
		t.Fatalf("expected idempotent removal for not-loaded unit, got %v", err)
	}
	if _, err := os.Stat(svcPath); !os.IsNotExist(err) {
		t.Fatalf("expected service file removed")
	}
	if len(calls) != 2 || !strings.Contains(calls[1], "daemon-reload") {
		t.Fatalf("expected disable then daemon-reload, got %v", calls)
	}

	// 3. Repeated uninstall when file already gone succeeds idempotently.
	if err := deactivateAndRemoveService("linux", svcPath); err != nil {
		t.Fatalf("expected repeated uninstall to succeed, got %v", err)
	}

	// 4. Bus connection failure preserves the file and returns disable error.
	if err := os.WriteFile(svcPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	serviceExecRunner = func(name string, args ...string) ([]byte, error) {
		return []byte("Failed to connect to bus: No such file or directory"), fmt.Errorf("exit 1")
	}
	err := deactivateAndRemoveService("linux", svcPath)
	if err == nil || !strings.Contains(err.Error(), "disable --now failed") {
		t.Fatalf("expected disable failure on bus error, got %v", err)
	}
	if _, statErr := os.Stat(svcPath); statErr != nil {
		t.Fatalf("expected service file preserved on bus error, got %v", statErr)
	}

	// 5. daemon-reload failure is surfaced.
	serviceExecRunner = func(name string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[1] == "daemon-reload" {
			return []byte("reload failed"), fmt.Errorf("exit 1")
		}
		return nil, nil
	}
	if err := deactivateAndRemoveService("linux", svcPath); err == nil {
		t.Fatalf("expected error when daemon-reload fails")
	}
}
