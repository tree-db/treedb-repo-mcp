package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/buger/jsonparser"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// Preferences stores user-level onboarding and feedback preferences separately
// from repos.toml so repo registries stay strictly scoped to repositories and
// daemon settings.
type Preferences struct {
	DirectiveProfile string `json:"directive_profile,omitempty"` // "solo" (default) | "fleet"
	BugReports       string `json:"bug_reports,omitempty"`       // "off" (default) | "local" (Level-1 preview + GitHub Issue URL)
	RunMode          string `json:"run_mode,omitempty"`          // "stdio" (default) | "http_daemon" | "remote"
}

// DefaultPreferencesPath returns ~/.config/treedb-mcp/preferences.json.
func DefaultPreferencesPath() string {
	return filepath.Join(filepath.Dir(DefaultRegistryPath()), "preferences.json")
}

// Normalized fills defaults cleanly without mutating the receiver.
func (p Preferences) Normalized() Preferences {
	switch strings.ToLower(strings.TrimSpace(p.DirectiveProfile)) {
	case "fleet":
		p.DirectiveProfile = "fleet"
	default:
		p.DirectiveProfile = "solo"
	}
	switch strings.ToLower(strings.TrimSpace(p.BugReports)) {
	case "local", "on", "level1", "github_issue":
		p.BugReports = "local"
	default:
		p.BugReports = "off"
	}
	switch strings.ToLower(strings.TrimSpace(p.RunMode)) {
	case "http_daemon", "daemon", "http":
		p.RunMode = "http_daemon"
	case "remote", "shared":
		p.RunMode = "remote"
	default:
		p.RunMode = "stdio"
	}
	return p
}

// LoadPreferences reads preferences from path, returning defaults when the file
// does not exist yet.
func LoadPreferences(path string) (Preferences, error) {
	if strings.TrimSpace(path) == "" {
		path = DefaultPreferencesPath()
	}
	path = ExpandHomePath(path)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return (Preferences{}).Normalized(), nil
	}
	if err != nil {
		return Preferences{}, fmt.Errorf("read preferences %s: %w", path, err)
	}
	var p Preferences
	var scratch []byte
	if err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "directive_profile":
			p.DirectiveProfile, fErr = jsoncodec.String(val, dt, &scratch)
		case "bug_reports":
			p.BugReports, fErr = jsoncodec.String(val, dt, &scratch)
		case "run_mode":
			p.RunMode, fErr = jsoncodec.String(val, dt, &scratch)
		}
		return fErr
	}); err != nil {
		return Preferences{}, fmt.Errorf("parse preferences %s: %w", path, err)
	}
	return p.Normalized(), nil
}

// SavePreferences atomically writes preferences to path with 0600 permissions.
func SavePreferences(path string, p Preferences) error {
	if strings.TrimSpace(path) == "" {
		path = DefaultPreferencesPath()
	}
	path = ExpandHomePath(path)
	p = p.Normalized()
	data, err := jsoncodec.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("encode preferences: %w", err)
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".preferences-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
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
