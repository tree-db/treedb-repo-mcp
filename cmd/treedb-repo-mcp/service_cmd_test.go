package main

import (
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
