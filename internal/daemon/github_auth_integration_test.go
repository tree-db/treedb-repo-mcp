package daemon

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestMultiDaemon_GitHubAppAuth_UsesConfiguredAPIBaseAndDoesNotFallbackToPAT(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(priv),
	})
	t.Setenv("TEST_DAEMON_GH_APP_KEY", string(pemBytes))
	t.Setenv("GITHUB_TOKEN", "personal-pat-must-not-be-used")

	var sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/999/access_tokens":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_enterprise_install_tok","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/1":
			sawAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"number":1}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	md := &MultiDaemon{
		regConfig: config.RegistryConfig{
			GitHubAuth: &config.GitHubAuthConfig{
				Mode:           config.GitHubAuthModeGitHubApp,
				AppID:          111,
				InstallationID: 999,
				PrivateKeyEnv:  "TEST_DAEMON_GH_APP_KEY",
				APIBase:        srv.URL,
			},
		},
	}

	if got := md.effectiveGitHubAPIBase(); got != srv.URL {
		t.Fatalf("effectiveGitHubAPIBase=%q, want %q", got, srv.URL)
	}
	body, status, err := md.doGitHubGET(context.Background(), srv.URL+"/repos/acme/app/pulls/1")
	if err != nil || status != http.StatusOK || !strings.Contains(string(body), `"number":1`) {
		t.Fatalf("doGitHubGET failed: status=%d err=%v body=%s", status, err, string(body))
	}
	if sawAuth != "Bearer ghs_enterprise_install_tok" {
		t.Fatalf("got Authorization=%q, want Bearer ghs_enterprise_install_tok", sawAuth)
	}

	// Now verify failure in github_app mode propagates error and NEVER falls back to GITHUB_TOKEN.
	mdBad := &MultiDaemon{
		regConfig: config.RegistryConfig{
			GitHubAuth: &config.GitHubAuthConfig{
				Mode:           config.GitHubAuthModeGitHubApp,
				AppID:          111,
				InstallationID: 999,
				PrivateKeyEnv:  "MISSING_KEY_ENV_VAR",
				APIBase:        srv.URL,
			},
		},
	}
	_, _, err = mdBad.doGitHubGET(context.Background(), srv.URL+"/repos/acme/app/pulls/1")
	if err == nil {
		t.Fatalf("expected error when github_app key is missing; must not fall back to GITHUB_TOKEN")
	}
}
