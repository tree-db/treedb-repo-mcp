package autoreview

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// StaticSandboxConfig configures optional OS-level sandboxing (currently Linux
// bubblewrap `bwrap`) for static analyzer subprocesses.
//
// When Mode == "bwrap", the analyzer command runs inside an isolated mount,
// PID, and network namespace (`--unshare-net --unshare-pid --die-with-parent
// --new-session`) with read-only system roots, read-only worktree mount,
// read-only tool directory mount, and explicit RW binds only for designated
// temporary output/scratch paths. Host `/home`, `/etc/shadow`, and arbitrary
// filesystem paths are not mounted into the sandbox.
type StaticSandboxConfig struct {
	Mode     string // "" / "none" or "bwrap"
	BwrapBin string // optional override; defaults to "bwrap"
}

func (c StaticSandboxConfig) enabled() bool {
	return strings.EqualFold(strings.TrimSpace(c.Mode), "bwrap")
}

// buildBwrapCommand wraps (binPath, args) in a strict bubblewrap invocation.
// roExtra binds additional read-only host files/dirs (e.g., trusted config or
// file-list temp files); rwExtra binds writable temp output dirs (e.g., Cargo
// target dir or dotnet ArtifactsPath).
func buildBwrapCommand(
	cfg StaticSandboxConfig,
	binPath string,
	args []string,
	worktreeRoot string,
	roExtra []string,
	rwExtra []string,
) (string, []string, error) {
	bwrapName := "bwrap"
	if strings.TrimSpace(cfg.BwrapBin) != "" {
		bwrapName = strings.TrimSpace(cfg.BwrapBin)
	}
	bwrapBin, err := exec.LookPath(bwrapName)
	if err != nil {
		return "", nil, fmt.Errorf("bwrap sandbox requested but %q not found in PATH: %w", bwrapName, err)
	}
	if strings.TrimSpace(worktreeRoot) == "" {
		return "", nil, fmt.Errorf("bwrap sandbox requires non-empty worktreeRoot")
	}

	bArgs := []string{
		"--unshare-net",
		"--unshare-pid",
		"--die-with-parent",
		"--new-session",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
	}

	seenRO := make(map[string]struct{})
	addRO := func(p string) {
		p = filepath.Clean(strings.TrimSpace(p))
		if p == "" || p == "/" {
			return
		}
		if _, ok := seenRO[p]; ok {
			return
		}
		if _, err := os.Stat(p); err != nil {
			return
		}
		seenRO[p] = struct{}{}
		bArgs = append(bArgs, "--ro-bind", p, p)
	}

	// Standard read-only system runtime dirs (NO /home, NO /root, NO /etc/shadow).
	for _, sysDir := range []string{"/usr", "/lib", "/lib64", "/bin", "/sbin", "/snap"} {
		addRO(sysDir)
	}
	// Minimal /etc files needed by Java/TLS/DNS/locale/glibc without exposing host secrets
	// (specifically NEVER bind /etc/ssl as a whole because it contains /etc/ssl/private).
	for _, etcPath := range []string{
		"/etc/alternatives",
		"/etc/ca-certificates",
		"/etc/ssl/certs",
		"/etc/ssl/openssl.cnf",
		"/etc/java-11-openjdk",
		"/etc/java-8-openjdk",
		"/etc/php",
		"/etc/ld.so.cache",
		"/etc/ld.so.conf",
		"/etc/ld.so.conf.d",
		"/etc/localtime",
		"/etc/nsswitch.conf",
	} {
		addRO(etcPath)
	}

	// Bind only the tool binary, its immediate directory, and a sibling `opt/`
	// directory (never the parent directory itself, which could be $HOME or
	// $HOME/.cargo containing SSH keys or registry credentials).
	if absBin, err := filepath.Abs(binPath); err == nil {
		addRO(absBin)
		binDir := filepath.Dir(absBin)
		if !strings.HasPrefix(binDir, "/usr/") && binDir != "/usr" && binDir != "/bin" {
			addRO(binDir)
			if filepath.Base(binDir) == "bin" {
				optDir := filepath.Join(filepath.Dir(binDir), "opt")
				if info, sErr := os.Stat(optDir); sErr == nil && info.IsDir() {
					addRO(optDir)
				}
			}
		}
		if resolved, rErr := filepath.EvalSymlinks(absBin); rErr == nil && resolved != absBin {
			addRO(resolved)
			addRO(filepath.Dir(resolved))
		}
	}

	// Mount the PR worktree read-only and set it as working directory.
	cleanWT := filepath.Clean(worktreeRoot)
	addRO(cleanWT)
	if resolvedWT, err := filepath.EvalSymlinks(cleanWT); err == nil && resolvedWT != cleanWT {
		addRO(resolvedWT)
	}

	for _, p := range roExtra {
		addRO(p)
	}

	seenRW := make(map[string]struct{})
	for _, p := range rwExtra {
		p = filepath.Clean(strings.TrimSpace(p))
		if p == "" || p == "/" {
			continue
		}
		if _, ok := seenRW[p]; ok {
			continue
		}
		if _, err := os.Stat(p); err != nil {
			continue
		}
		seenRW[p] = struct{}{}
		bArgs = append(bArgs, "--bind", p, p)
	}

	bArgs = append(bArgs, "--chdir", cleanWT, "--", binPath)
	bArgs = append(bArgs, args...)
	return bwrapBin, bArgs, nil
}
