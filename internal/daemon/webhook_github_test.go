package daemon

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func signWebhookPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestHandleGitHubWebhook(t *testing.T) {
	const secretEnv = "TREEDB_TEST_GH_WEBHOOK_SECRET"
	const secretVal = "super-secret-webhook-key"
	t.Setenv(secretEnv, secretVal)

	arCfg := config.AutoReviewConfig{
		Enabled:          true,
		Mode:             config.AutoReviewModeShadow,
		Allowlist:        []string{"tree-db/*"},
		WebhookSecretEnv: secretEnv,
	}
	store, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("autoreview.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	mgr, err := autoreview.NewManager(autoreview.ManagerConfig{
		Store:           store,
		Config:          arCfg,
		RepoDirResolver: func(context.Context, string) (string, error) { return t.TempDir(), nil },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	md := &MultiDaemon{
		regConfig: config.RegistryConfig{
			AutoReview: &arCfg,
		},
		autoReviewMgr: mgr,
	}

	makePRBody := func(action, repo string, number int, headSHA, baseSHA string, draft bool, userType, login string) []byte {
		payload := map[string]any{
			"action": action,
			"number": number,
			"repository": map[string]any{
				"full_name": repo,
			},
			"pull_request": map[string]any{
				"number":   number,
				"title":    "Fix rate limiter",
				"html_url": "https://github.com/" + repo + "/pull/42",
				"draft":    draft,
				"head":     map[string]any{"sha": headSHA},
				"base":     map[string]any{"sha": baseSHA},
				"user":     map[string]any{"login": login, "type": userType},
			},
		}
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		return b
	}

	t.Run("disabled when unconfigured", func(t *testing.T) {
		disabled := &MultiDaemon{}
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader([]byte(`{}`)))
		rec := httptest.NewRecorder()
		disabled.handleGitHubWebhook(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("got status %d, want 404", rec.Code)
		}
	})

	t.Run("method not allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/webhooks/github", nil)
		rec := httptest.NewRecorder()
		md.handleGitHubWebhook(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("got status %d, want 405", rec.Code)
		}
	})

	t.Run("rejects missing or invalid HMAC signature", func(t *testing.T) {
		body := []byte(`{"zen":"keep it logically awesome"}`)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "ping")
		req.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
		rec := httptest.NewRecorder()
		md.handleGitHubWebhook(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("got status %d, want 401", rec.Code)
		}
	})

	t.Run("accepts signed ping", func(t *testing.T) {
		body := []byte(`{"zen":"keep it logically awesome"}`)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "ping")
		req.Header.Set("X-Hub-Signature-256", signWebhookPayload(secretVal, body))
		rec := httptest.NewRecorder()
		md.handleGitHubWebhook(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("got status %d, want 200: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("enqueues valid pull_request opened and deduplicates repeat", func(t *testing.T) {
		body := makePRBody("opened", "tree-db/treedb-repo-mcp", 42, "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222", false, "User", "mikers")
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", signWebhookPayload(secretVal, body))
		rec := httptest.NewRecorder()
		md.handleGitHubWebhook(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("got status %d, want 202: %s", rec.Code, rec.Body.String())
		}

		// Repeat delivery of same head SHA returns 200 already_queued.
		req2 := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
		req2.Header.Set("X-GitHub-Event", "pull_request")
		req2.Header.Set("X-Hub-Signature-256", signWebhookPayload(secretVal, body))
		rec2 := httptest.NewRecorder()
		md.handleGitHubWebhook(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("repeat got status %d, want 200: %s", rec2.Code, rec2.Body.String())
		}
	})

	t.Run("ignores non-actionable action", func(t *testing.T) {
		body := makePRBody("labeled", "tree-db/treedb-repo-mcp", 43, "3333333333333333333333333333333333333333", "2222222222222222222222222222222222222222", false, "User", "mikers")
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", signWebhookPayload(secretVal, body))
		rec := httptest.NewRecorder()
		md.handleGitHubWebhook(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("got status %d, want 200: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("ignores repo outside allowlist", func(t *testing.T) {
		body := makePRBody("opened", "other-org/other-repo", 44, "4444444444444444444444444444444444444444", "2222222222222222222222222222222222222222", false, "User", "mikers")
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", signWebhookPayload(secretVal, body))
		rec := httptest.NewRecorder()
		md.handleGitHubWebhook(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("got status %d, want 200: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("ignores draft and bot PRs", func(t *testing.T) {
		draftBody := makePRBody("opened", "tree-db/treedb-repo-mcp", 45, "5555555555555555555555555555555555555555", "2222222222222222222222222222222222222222", true, "User", "mikers")
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(draftBody))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", signWebhookPayload(secretVal, draftBody))
		rec := httptest.NewRecorder()
		md.handleGitHubWebhook(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("draft got status %d, want 200: %s", rec.Code, rec.Body.String())
		}

		botBody := makePRBody("opened", "tree-db/treedb-repo-mcp", 46, "6666666666666666666666666666666666666666", "2222222222222222222222222222222222222222", false, "Bot", "dependabot[bot]")
		req2 := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(botBody))
		req2.Header.Set("X-GitHub-Event", "pull_request")
		req2.Header.Set("X-Hub-Signature-256", signWebhookPayload(secretVal, botBody))
		rec2 := httptest.NewRecorder()
		md.handleGitHubWebhook(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("bot got status %d, want 200: %s", rec2.Code, rec2.Body.String())
		}
	})
}

func TestHandleGitHubWebhook_CutoffAndWhitespaceSecret(t *testing.T) {
	const secretEnv = "TREEDB_TEST_GH_WEBHOOK_SECRET_WS"
	const secretVal = "  secret-with-spaces  "
	t.Setenv(secretEnv, secretVal)

	arCfg := config.AutoReviewConfig{
		Enabled:            true,
		Mode:               config.AutoReviewModeShadow,
		Allowlist:          []string{"tree-db/*"},
		WebhookSecretEnv:   secretEnv,
		SkipExistingBefore: "2026-06-01T00:00:00Z",
	}
	store, err := autoreview.Open(t.TempDir())
	if err != nil {
		t.Fatalf("autoreview.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	mgr, err := autoreview.NewManager(autoreview.ManagerConfig{
		Store:           store,
		Config:          arCfg,
		RepoDirResolver: func(context.Context, string) (string, error) { return t.TempDir(), nil },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	md := &MultiDaemon{
		regConfig: config.RegistryConfig{
			AutoReview: &arCfg,
		},
		autoReviewStore: store,
		autoReviewMgr:   mgr,
	}

	makeBody := func(number int, sha, updatedAt string) []byte {
		b, _ := json.Marshal(map[string]any{
			"action":     "opened",
			"number":     number,
			"repository": map[string]any{"full_name": "tree-db/treedb-repo-mcp"},
			"pull_request": map[string]any{
				"number":     number,
				"title":      "Test PR",
				"updated_at": updatedAt,
				"head":       map[string]any{"sha": sha},
				"base":       map[string]any{"sha": "2222222222222222222222222222222222222222"},
				"user":       map[string]any{"login": "mikers", "type": "User"},
			},
		})
		return b
	}

	// Historical PR predating skip_existing_before is ignored (200), signed with whitespace secret.
	oldBody := makeBody(100, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "2026-05-01T00:00:00Z")
	reqOld := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(oldBody))
	reqOld.Header.Set("X-GitHub-Event", "pull_request")
	reqOld.Header.Set("X-Hub-Signature-256", signWebhookPayload(secretVal, oldBody))
	recOld := httptest.NewRecorder()
	md.handleGitHubWebhook(recOld, reqOld)
	if recOld.Code != http.StatusOK {
		t.Fatalf("old PR got status %d, want 200 (ignored): %s", recOld.Code, recOld.Body.String())
	}

	// Fresh PR after skip_existing_before is queued (202), proving whitespace secret verified cleanly.
	newBody := makeBody(101, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "2026-06-15T00:00:00Z")
	reqNew := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(newBody))
	reqNew.Header.Set("X-GitHub-Event", "pull_request")
	reqNew.Header.Set("X-Hub-Signature-256", signWebhookPayload(secretVal, newBody))
	recNew := httptest.NewRecorder()
	md.handleGitHubWebhook(recNew, reqNew)
	if recNew.Code != http.StatusAccepted {
		t.Fatalf("new PR got status %d, want 202: %s", recNew.Code, recNew.Body.String())
	}
}
