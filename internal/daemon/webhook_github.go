package daemon

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const maxGitHubWebhookBodyBytes = 1 << 20 // 1 MiB

type githubWebhookPRPayload struct {
	Action   string
	Number   int
	RepoFull string
	PRNumber int
	Title    string
	Body     string
	HTMLURL  string
	Draft    bool
	Created  string
	Updated  string
	HeadSHA  string
	BaseSHA  string
	BaseRef  string
	Author   string
	UserType string
}

func decodeGitHubWebhookPRPayload(body []byte) (githubWebhookPRPayload, error) {
	var p githubWebhookPRPayload
	var scratch []byte
	err := jsoncodec.DecodeObject(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "action":
			p.Action, fErr = jsoncodec.String(val, dt, &scratch)
		case "number":
			p.Number, fErr = jsoncodec.Int(val, dt)
		case "repository":
			if dt == jsonparser.Object {
				if fullName, gErr := jsonparser.GetString(val, "full_name"); gErr == nil {
					p.RepoFull = fullName
				}
			}
		case "pull_request":
			if dt == jsonparser.Object {
				fErr = jsoncodec.DecodeObject(val, func(pk, pv []byte, pdt jsonparser.ValueType) error {
					var pErr error
					switch string(pk) {
					case "number":
						p.PRNumber, pErr = jsoncodec.Int(pv, pdt)
					case "title":
						p.Title, pErr = jsoncodec.String(pv, pdt, &scratch)
					case "body":
						if pdt != jsonparser.Null {
							p.Body, pErr = jsoncodec.String(pv, pdt, &scratch)
						}
					case "html_url":
						p.HTMLURL, pErr = jsoncodec.String(pv, pdt, &scratch)
					case "draft":
						p.Draft, pErr = jsoncodec.Bool(pv, pdt)
					case "created_at":
						if pdt != jsonparser.Null {
							p.Created, pErr = jsoncodec.String(pv, pdt, &scratch)
						}
					case "updated_at":
						if pdt != jsonparser.Null {
							p.Updated, pErr = jsoncodec.String(pv, pdt, &scratch)
						}
					case "head":
						if pdt == jsonparser.Object {
							if sha, gErr := jsonparser.GetString(pv, "sha"); gErr == nil {
								p.HeadSHA = sha
							}
						}
					case "base":
						if pdt == jsonparser.Object {
							if sha, gErr := jsonparser.GetString(pv, "sha"); gErr == nil {
								p.BaseSHA = sha
							}
							if ref, gErr := jsonparser.GetString(pv, "ref"); gErr == nil {
								p.BaseRef = ref
							}
						}
					case "user":
						if pdt == jsonparser.Object {
							if login, gErr := jsonparser.GetString(pv, "login"); gErr == nil {
								p.Author = login
							}
							if utype, gErr := jsonparser.GetString(pv, "type"); gErr == nil {
								p.UserType = utype
							}
						}
					}
					return pErr
				})
			}
		}
		return fErr
	})
	return p, err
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
	secret := os.Getenv(secretEnv)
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

	payload, err := decodeGitHubWebhookPRPayload(body)
	if err != nil {
		writeWebhookJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pull_request JSON payload"})
		return
	}
	if !isActionableWebhookPRAction(payload.Action) {
		writeWebhookJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": true, "reason": "action", "action": payload.Action})
		return
	}

	normRepo := autoreview.NormalizeRepoPattern(payload.RepoFull)
	prNumber := payload.Number
	if prNumber <= 0 {
		prNumber = payload.PRNumber
	}
	headSHA := strings.TrimSpace(payload.HeadSHA)
	baseSHA := strings.TrimSpace(payload.BaseSHA)
	if normRepo == "" || !strings.Contains(normRepo, "/") || prNumber <= 0 || headSHA == "" {
		writeWebhookJSON(w, http.StatusBadRequest, map[string]string{"error": "pull_request payload missing repo, number, or head.sha"})
		return
	}

	if (len(cfg.Allowlist) > 0 || len(cfg.Denylist) > 0) && !autoreview.MatchAllowlist(normRepo, cfg.Allowlist, cfg.Denylist) {
		writeWebhookJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": true, "reason": "allowlist", "repo": normRepo})
		return
	}

	author := strings.TrimSpace(payload.Author)
	isBot := strings.EqualFold(strings.TrimSpace(payload.UserType), "Bot") ||
		strings.HasSuffix(strings.ToLower(author), "[bot]")

	cand := autoreview.PRCandidate{
		Repo:     normRepo,
		PRNumber: prNumber,
		BaseSHA:  baseSHA,
		BaseRef:  strings.TrimSpace(payload.BaseRef),
		HeadSHA:  headSHA,
		PRTitle:  strings.TrimSpace(payload.Title),
		PRBody:   payload.Body,
		PRAuthor: author,
		PRURL:    strings.TrimSpace(payload.HTMLURL),
		IsDraft:  payload.Draft,
		IsBot:    isBot,
	}
	if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(payload.Created)); err == nil {
		cand.CreatedAt = ts
	}
	if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(payload.Updated)); err == nil {
		cand.UpdatedAt = ts
	}

	var skipBefore time.Time
	if cfg.SkipExistingBefore != "" || m.AutoReviewStore() != nil {
		sb, sbErr := m.effectiveAutoReviewSkipBefore(cfg)
		if sbErr != nil {
			writeWebhookJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "auto-review cutoff unavailable"})
			return
		}
		skipBefore = sb
	}
	if !candidatePassesFilters(cand, cfg, skipBefore) {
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

	subRes, _ := mgr.TrySubmitWithSource(cand, m.resolveBackgroundDisplayMode(cand, cfg), "webhook")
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
	case autoreview.SubmitStoreError:
		writeWebhookJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "queue storage error"})
	case autoreview.SubmitSyncIndeterminate:
		writeWebhookJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "indeterminate", "error": "queue durability sync failed; submission status is indeterminate"})
	case autoreview.SubmitClosed:
		writeWebhookJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "auto-review manager closed"})
	default:
		writeWebhookJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pull request candidate"})
	}
}
