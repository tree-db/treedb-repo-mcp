package daemon

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const maxGitHubWebhookBodyBytes = 1 << 20 // 1 MiB

type githubWebhookPRPayload struct {
	Action     string `json:"action"`
	Number     int    `json:"number"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	PullRequest struct {
		Number    int    `json:"number"`
		Title     string `json:"title"`
		Body      string `json:"body"`
		HTMLURL   string `json:"html_url"`
		Draft     bool   `json:"draft"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		Head      struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
		User struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"user"`
	} `json:"pull_request"`
}

func verifyGitHubWebhookSignature(secret string, body []byte, sigHeader string) bool {
	sigHeader = strings.TrimSpace(sigHeader)
	if !strings.HasPrefix(sigHeader, "sha256=") {
		return false
	}
	sigHex := strings.TrimPrefix(sigHeader, "sha256=")
	gotMAC, err := hex.DecodeString(sigHex)
	if err != nil || len(gotMAC) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	expectedMAC := mac.Sum(nil)
	return hmac.Equal(gotMAC, expectedMAC)
}

func isActionableWebhookPRAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "opened", "synchronize", "reopened", "ready_for_review":
		return true
	default:
		return false
	}
}

func writeWebhookJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsoncodec.NewEncoder(w).Encode(v)
}

// handleGitHubWebhook receives optional GitHub pull_request webhooks verified
// via HMAC-SHA256 (X-Hub-Signature-256) and enqueues qualifying PR candidates
// directly into the auto-review Manager with zero additional GitHub REST calls.
func (m *MultiDaemon) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeWebhookJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	cfg := m.AutoReviewConfig()
	secretEnv := strings.TrimSpace(cfg.WebhookSecretEnv)
	if !cfg.Enabled || secretEnv == "" {
		writeWebhookJSON(w, http.StatusNotFound, map[string]string{"error": "github webhook receiver is disabled"})
		return
	}
	secret := strings.TrimSpace(os.Getenv(secretEnv))
	if secret == "" {
		writeWebhookJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "github webhook secret env var is empty"})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxGitHubWebhookBodyBytes+1))
	if err != nil {
		writeWebhookJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read webhook body"})
		return
	}
	if len(body) > maxGitHubWebhookBodyBytes {
		writeWebhookJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "webhook payload too large"})
		return
	}

	if !verifyGitHubWebhookSignature(secret, body, r.Header.Get("X-Hub-Signature-256")) {
		writeWebhookJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid webhook signature"})
		return
	}

	event := strings.ToLower(strings.TrimSpace(r.Header.Get("X-GitHub-Event")))
	switch event {
	case "ping":
		writeWebhookJSON(w, http.StatusOK, map[string]any{"ok": true, "event": "ping"})
		return
	case "pull_request":
		// handled below
	default:
		writeWebhookJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": true, "event": event})
		return
	}

	var payload githubWebhookPRPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		writeWebhookJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pull_request JSON payload"})
		return
	}
	if !isActionableWebhookPRAction(payload.Action) {
		writeWebhookJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": true, "reason": "action", "action": payload.Action})
		return
	}

	normRepo := autoreview.NormalizeRepoPattern(payload.Repository.FullName)
	prNumber := payload.Number
	if prNumber <= 0 {
		prNumber = payload.PullRequest.Number
	}
	headSHA := strings.TrimSpace(payload.PullRequest.Head.SHA)
	baseSHA := strings.TrimSpace(payload.PullRequest.Base.SHA)
	if normRepo == "" || !strings.Contains(normRepo, "/") || prNumber <= 0 || headSHA == "" {
		writeWebhookJSON(w, http.StatusBadRequest, map[string]string{"error": "pull_request payload missing repo, number, or head.sha"})
		return
	}

	if (len(cfg.Allowlist) > 0 || len(cfg.Denylist) > 0) && !autoreview.MatchAllowlist(normRepo, cfg.Allowlist, cfg.Denylist) {
		writeWebhookJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": true, "reason": "allowlist", "repo": normRepo})
		return
	}

	author := strings.TrimSpace(payload.PullRequest.User.Login)
	isBot := strings.EqualFold(strings.TrimSpace(payload.PullRequest.User.Type), "Bot") ||
		strings.HasSuffix(strings.ToLower(author), "[bot]")

	cand := autoreview.PRCandidate{
		Repo:     normRepo,
		PRNumber: prNumber,
		BaseSHA:  baseSHA,
		HeadSHA:  headSHA,
		PRTitle:  strings.TrimSpace(payload.PullRequest.Title),
		PRBody:   payload.PullRequest.Body,
		PRAuthor: author,
		PRURL:    strings.TrimSpace(payload.PullRequest.HTMLURL),
		IsDraft:  payload.PullRequest.Draft,
		IsBot:    isBot,
	}
	if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(payload.PullRequest.CreatedAt)); err == nil {
		cand.CreatedAt = ts
	}
	if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(payload.PullRequest.UpdatedAt)); err == nil {
		cand.UpdatedAt = ts
	}

	if (cfg.EffectiveSkipDrafts() && cand.IsDraft) || (cfg.EffectiveSkipBots() && cand.IsBot) {
		writeWebhookJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": true, "reason": "filtered", "repo": normRepo, "pr": prNumber})
		return
	}

	mgr := m.AutoReviewManager()
	if mgr == nil {
		writeWebhookJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "auto-review manager unavailable"})
		return
	}
	if m.autoReviewShouldSkipPoll(cand, cfg) {
		writeWebhookJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "already_reviewed", "repo": normRepo, "pr": prNumber, "head_sha": headSHA})
		return
	}

	subRes, _ := mgr.TrySubmit(cand)
	switch subRes {
	case autoreview.SubmitQueued:
		if m.logf != nil {
			m.logf("[webhook/github] queued %s#%d (%s) via pull_request.%s", normRepo, prNumber, headSHA[:min(8, len(headSHA))], payload.Action)
		}
		writeWebhookJSON(w, http.StatusAccepted, map[string]any{"ok": true, "status": "queued", "repo": normRepo, "pr": prNumber, "head_sha": headSHA})
	case autoreview.SubmitDuplicate:
		writeWebhookJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "already_queued", "repo": normRepo, "pr": prNumber, "head_sha": headSHA})
	case autoreview.SubmitQueueFull:
		writeWebhookJSON(w, http.StatusTooManyRequests, map[string]string{"error": "auto-review queue is full"})
	case autoreview.SubmitClosed:
		writeWebhookJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "auto-review manager closed"})
	default:
		writeWebhookJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pull request candidate"})
	}
}
