package depresolve

import (
	"fmt"
	"strings"
)

const (
	EcosystemGo    = "go"
	EcosystemNPM   = "npm"
	EcosystemCargo = "cargo"
	EcosystemPyPI  = "pypi"

	// MaxLockfileBytes caps lockfile/manifest reads to 32 MiB to prevent
	// unbounded memory usage on pathological or adversarial inputs.
	MaxLockfileBytes int64 = 32 << 20
)

// Dependency represents a single resolved dependency entry extracted from a
// project lockfile or manifest.
type Dependency struct {
	Ecosystem     string   `json:"ecosystem"`
	Name          string   `json:"name"`
	Version       string   `json:"version"`
	RawVersion    string   `json:"raw_version,omitempty"`
	GitHubRepo    string   `json:"github_repo,omitempty"`
	CandidateTags []string `json:"candidate_tags,omitempty"`
	LockfilePath      string   `json:"lockfile_path,omitempty"`
	Direct            bool     `json:"direct"`
	ResolvedBy        string   `json:"resolved_by,omitempty"`
	HasExplicitSource bool     `json:"-"`
}

// ResolveOptions configures read-only lockfile discovery and dependency
// resolution for a project directory.
type ResolveOptions struct {
	// Dir is the project root directory to scan (defaults to ".").
	Dir string
	// Package optionally filters results to a specific package name.
	Package string
	// Ecosystem optionally restricts scanning to one ecosystem: go, npm, cargo, or pypi.
	Ecosystem string
	// MapOverrides supplies explicit package -> "<owner>/<repo>" overrides.
	MapOverrides map[string]string
}

// ResolveResult summarizes discovered lockfiles and resolved dependencies.
type ResolveResult struct {
	Dir          string       `json:"dir"`
	Lockfiles    []string     `json:"lockfiles,omitempty"`
	Dependencies []Dependency `json:"dependencies"`
}

// NormalizeEcosystem validates and canonicalizes an ecosystem filter.
// An empty string means "all supported ecosystems".
func NormalizeEcosystem(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "":
		return "", nil
	case "go", "golang":
		return EcosystemGo, nil
	case "npm", "js", "ts", "node", "javascript", "typescript", "pnpm", "yarn":
		return EcosystemNPM, nil
	case "cargo", "rust", "crates":
		return EcosystemCargo, nil
	case "pypi", "python", "py", "uv", "poetry", "pip":
		return EcosystemPyPI, nil
	default:
		return "", fmt.Errorf("depresolve: unsupported ecosystem %q (want go, npm, cargo, or pypi)", raw)
	}
}
