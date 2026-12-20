package config

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	GitHubAuthModeToken     = "token"
	GitHubAuthModeGitHubApp = "github_app"
)

// GitHubAuthConfig configures optional GitHub App installation authentication
// in repos.toml ([github_auth]) or repos.json ("github_auth").
type GitHubAuthConfig struct {
	Mode           string `json:"mode,omitempty"`             // "token" (default) | "github_app"
	AppID          int64  `json:"app_id,omitempty"`           // GitHub App ID
	InstallationID int64  `json:"installation_id,omitempty"`  // GitHub App installation ID
	PrivateKeyFile string `json:"private_key_file,omitempty"` // path to PEM RSA private key
	PrivateKeyEnv  string `json:"private_key_env,omitempty"`  // env var containing PEM RSA private key
	APIBase        string `json:"api_base,omitempty"`         // optional override (default https://api.github.com)
}

// EffectiveMode returns the normalized auth mode ("token" or "github_app").
func (g *GitHubAuthConfig) EffectiveMode() string {
	if g == nil {
		return GitHubAuthModeToken
	}
	m := strings.ToLower(strings.TrimSpace(g.Mode))
	if m == "" {
		if g.AppID > 0 && g.InstallationID > 0 {
			return GitHubAuthModeGitHubApp
		}
		return GitHubAuthModeToken
	}
	return m
}

func decodeGitHubAuthConfigJSON(raw []byte) (*GitHubAuthConfig, error) {
	cfg := &GitHubAuthConfig{}
	var scratch []byte
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "mode":
			s, err := jsoncodec.String(val, dt, &scratch)
			if err != nil {
				return fmt.Errorf("github_auth.mode: %w", err)
			}
			cfg.Mode = s
		case "app_id":
			n, err := jsonparser.ParseInt(val)
			if err != nil {
				return fmt.Errorf("github_auth.app_id: %w", err)
			}
			cfg.AppID = n
		case "installation_id":
			n, err := jsonparser.ParseInt(val)
			if err != nil {
				return fmt.Errorf("github_auth.installation_id: %w", err)
			}
			cfg.InstallationID = n
		case "private_key_file":
			s, err := jsoncodec.String(val, dt, &scratch)
			if err != nil {
				return fmt.Errorf("github_auth.private_key_file: %w", err)
			}
			cfg.PrivateKeyFile = s
		case "private_key_env":
			s, err := jsoncodec.String(val, dt, &scratch)
			if err != nil {
				return fmt.Errorf("github_auth.private_key_env: %w", err)
			}
			cfg.PrivateKeyEnv = s
		case "api_base":
			s, err := jsoncodec.String(val, dt, &scratch)
			if err != nil {
				return fmt.Errorf("github_auth.api_base: %w", err)
			}
			cfg.APIBase = s
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

func setGitHubAuthTOMLKey(cfg *GitHubAuthConfig, key, valRaw string) error {
	switch key {
	case "mode":
		s, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("github_auth.mode: %w", err)
		}
		cfg.Mode = s
	case "app_id":
		n, err := strconv.ParseInt(strings.TrimSpace(valRaw), 10, 64)
		if err != nil {
			return fmt.Errorf("github_auth.app_id: %w", err)
		}
		cfg.AppID = n
	case "installation_id":
		n, err := strconv.ParseInt(strings.TrimSpace(valRaw), 10, 64)
		if err != nil {
			return fmt.Errorf("github_auth.installation_id: %w", err)
		}
		cfg.InstallationID = n
	case "private_key_file":
		s, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("github_auth.private_key_file: %w", err)
		}
		cfg.PrivateKeyFile = s
	case "private_key_env":
		s, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("github_auth.private_key_env: %w", err)
		}
		cfg.PrivateKeyEnv = s
	case "api_base":
		s, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("github_auth.api_base: %w", err)
		}
		cfg.APIBase = s
	default:
		return fmt.Errorf("unknown github_auth key %q", key)
	}
	return nil
}

func writeGitHubAuthTOML(b *strings.Builder, g GitHubAuthConfig) {
	if strings.TrimSpace(g.Mode) != "" {
		fmt.Fprintf(b, "mode = %s\n", strconv.Quote(g.Mode))
	}
	if g.AppID > 0 {
		fmt.Fprintf(b, "app_id = %d\n", g.AppID)
	}
	if g.InstallationID > 0 {
		fmt.Fprintf(b, "installation_id = %d\n", g.InstallationID)
	}
	if strings.TrimSpace(g.PrivateKeyFile) != "" {
		fmt.Fprintf(b, "private_key_file = %s\n", strconv.Quote(g.PrivateKeyFile))
	}
	if strings.TrimSpace(g.PrivateKeyEnv) != "" {
		fmt.Fprintf(b, "private_key_env = %s\n", strconv.Quote(g.PrivateKeyEnv))
	}
	if strings.TrimSpace(g.APIBase) != "" {
		fmt.Fprintf(b, "api_base = %s\n", strconv.Quote(g.APIBase))
	}
}
