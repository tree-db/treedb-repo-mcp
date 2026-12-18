package main

import (
	"bytes"
	"embed"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

//go:embed codexbridge/install.py codexbridge/bridge.py codexbridge/hook.py
var bridgeFiles embed.FS

func validateBridgeURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/mcp") {
		return fmt.Errorf("--codex-bridge needs a shared http(s)://host[:port]/mcp URL without credentials, query or fragment")
	}
	return nil
}

// Use the installed binary for agent watch. No checkout, pip, or second MCP client required.
func configureCodexBridge(action, endpoint string, dry bool) error {
	if dry {
		if action != "check" {
			fmt.Printf("[dry-run] %s Codex bridge in ~/.codex/treedb-bridge, managed hooks in ~/.codex/hooks.json and LaunchAgent com.treedb.codex-bridge (macOS only)\n", action)
		}
		return nil
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("Codex bridge requires macOS with launchd")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		return fmt.Errorf("Codex bridge needs Python 3.9+: %w", err)
	}
	assets := map[string]string{}
	for _, name := range []string{"install.py", "bridge.py", "hook.py"} {
		data, err := bridgeFiles.ReadFile("codexbridge/" + name)
		if err != nil {
			return err
		}
		assets[name] = string(data)
	}
	installer := assets["install.py"]
	delete(assets, "install.py")
	payload, err := jsoncodec.Marshal(assets)
	if err != nil {
		return err
	}
	cmd := exec.Command(py, "-I", "-c", installer, action, exe, endpoint)
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("Codex bridge %s failed: %w", action, err)
	}
	return nil
}
