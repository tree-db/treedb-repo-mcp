# GitHub App Authentication & Webhook Ingestion (Recommended for Auto-Review)

When running `treedb-repo-mcp` in daemon mode with `[auto_review]` or GitHub organization discovery, authenticating with a dedicated **GitHub App** and enabling **HMAC-verified webhooks** (`POST /webhooks/github`) is the recommended production configuration:

- **Isolated auto-review rate-limit budget:** Auto-review REST discovery, PR hydration, deduplication, and review posting use a dedicated GitHub App installation quota (`5,000+` core req/hr, scaling with org size) instead of sharing your personal `GITHUB_TOKEN` / `gh` CLI quota. *(Note: repository GitHub issue/PR search indexing uses `ingest.NewGitHubClient`, which reads `GITHUB_TOKEN`/`GH_TOKEN`/`gh auth token` separately; set `disable_github = true` per repo or in `[defaults]` for an App-only deployment.)*
- **Scoped identity & fail-closed security:** Mints short-lived RS256-signed installation tokens in memory (cached with a 5-minute refresh margin, PKCS#1 or PKCS#8 PEM keys) and resolves `<app-slug>[bot]` via `GET /app` for comment-mode deduplication — failing closed instead of falling back to personal credentials.
- **Instant triggers with minimal polling:** Receives GitHub `pull_request` webhooks (`opened`, `synchronize`, `reopened`, `ready_for_review`) with zero extra REST calls for PR hydration, letting you slow `poll_interval` down to a safety-net fallback (e.g. `"15m"`–`"30m"`).
- **Built-in quota protection:** Combines token-isolated LRU ETag caching (`304 Not Modified` responses do not consume core quota) with a process-wide quota governor (`throttled_2x` at `<= 40%` remaining, `reserve_paused` at `<= 15%` remaining), exposed live under `github_quota` on `GET /status`.

---

## 1. Create & Install the GitHub App

> GitHub requires creating the App, generating its private key, and installing it via the GitHub web UI.

1. Open **Organization Settings → Developer settings → GitHub Apps → New GitHub App**  
   (`https://github.com/organizations/<ORG>/settings/apps/new`) — or personal **Settings → Developer settings → GitHub Apps**.
2. Fill out the form:
   - **GitHub App name:** e.g. `treedb-autoreview`
   - **Homepage URL:** `https://github.com/tree-db/treedb-repo-mcp` (or your fork)
   - **Identifying and authorizing users:** leave **everything blank / unchecked** (no Redirect URI, no OAuth during installation, no Device Flow)
   - **Post installation:** leave **blank / unchecked**
   - **Webhook:**
     - **Active:** checked
     - **Webhook URL:** `https://<YOUR-PUBLIC-WEBHOOK-HOST>/webhooks/github` (see [Step 2](#2-expose-only-webhooksgithub-over-https))
     - **Secret:** output of `openssl rand -hex 32` (save this exact value for `TREEDB_GITHUB_WEBHOOK_SECRET`)
   - **Repository permissions:**
     - **Contents:** `Read-only`
     - **Pull requests:** `Read and write` *(required for PR hydration and `GET/POST /pulls/{pr}/reviews` as well as PR `GET/POST /issues/{pr}/comments` summaries/deduplication)*
     - **Metadata:** `Read-only` *(auto-selected)*
     - **Issues:** leave at `No access` *(the repo GitHub indexer reads `GITHUB_TOKEN`/`GH_TOKEN`/`gh auth token` separately, not `[github_auth]`; use `disable_github = true` on repos if running App-only without issue indexing)*
     - Leave all other repository, organization, account, and enterprise permissions at `No access`.
   - **Subscribe to events:**
     - Check **Pull request**
     - Leave all other events unchecked.
   - **Where can this GitHub App be installed?:** `Only on this account`
3. Click **Create GitHub App**, then:
   1. Note the **App ID** shown at the top of the App settings page.
   2. Under **Private keys**, click **Generate a private key** (downloads a `.pem` file). *(GitHub requires a private key before allowing installation.)*
   3. Click **Install App** in the left sidebar → **Install** on your org/account → select **All repositories** (or selected repos).
   4. Note the **Installation ID** from the URL (`.../installations/<INSTALLATION_ID>`) — or query it with `gh`:
      ```sh
      gh api orgs/<ORG>/installations --jq '.installations[] | {id, app_id, app_slug, permissions}'
      ```
4. Store the private key and webhook secret with `0600` permissions:
   ```sh
   install -d -m 700 ~/.config/treedb-mcp
   install -m 600 ~/Downloads/treedb-autoreview.*.private-key.pem ~/.config/treedb-mcp/github-app.pem
   umask 077
   printf 'TREEDB_GITHUB_WEBHOOK_SECRET=%s\n' "<YOUR_SECRET>" > ~/.config/treedb-mcp/github-webhook.env
   ```

---

## 2. Expose **Only** `/webhooks/github` Over HTTPS

Never expose `/mcp`, `/dashboard`, `/status`, or `/api/*` directly to the public internet for webhook delivery. Route **only** exact path `^/webhooks/github$` to your daemon HTTP bind (e.g. `http://127.0.0.1:7337`).

### Option A: Cloudflare Tunnel (Recommended)

```sh
cloudflared tunnel create treedb-webhook
cloudflared tunnel route dns treedb-webhook treedb-webhook.example.com
```

Create `~/.config/cloudflared/treedb-webhook.yml`:

```yaml
tunnel: <TUNNEL_UUID>
credentials-file: /path/to/.cloudflared/<TUNNEL_UUID>.json
ingress:
  - hostname: treedb-webhook.example.com
    path: ^/webhooks/github$
    service: http://127.0.0.1:7337
  - service: http_status:404
```

Run it directly or under `systemd --user` (`cloudflared --no-autoupdate --config ~/.config/cloudflared/treedb-webhook.yml tunnel run`).

### Option B: Reverse Proxy / Tailscale Funnel

If you use Caddy, nginx, or Tailscale Funnel, forward only `POST /webhooks/github` to `http://127.0.0.1:7337/webhooks/github` and return `404` for all other paths.

---

## 3. Configure `repos.toml`

Add `[github_auth]` and `webhook_secret_env` to `~/.config/treedb-mcp/repos.toml` (or start from [`examples/pr-review-demo/repos.github-app.example.toml`](../examples/pr-review-demo/repos.github-app.example.toml)):

```toml
http_addr = "127.0.0.1:7337"
# Required if org_discovery = true should auto-mount repositories not already listed below:
allow_repo_admin = true

[github_auth]
mode = "github_app"
app_id = 123456
installation_id = 78901234
private_key_file = "/home/you/.config/treedb-mcp/github-app.pem"
# Or provide the PEM via environment variable instead of a file:
# private_key_env = "TREEDB_GITHUB_APP_KEY"
# Optional GitHub Enterprise API origin (used consistently for token exchange, discovery, and posting):
# api_base = "https://github.example.com/api/v3"

[auto_review]
enabled = true
mode = "comment" # or "shadow" / "dry_run"
allowlist = ["github.com/your-org/*"]
poll_interval = "15m" # slow safety-net fallback; webhooks deliver immediately
webhook_secret_env = "TREEDB_GITHUB_WEBHOOK_SECRET"
max_concurrency = 2
timeout = "8m"
min_severity = "medium"
# Explicit review runner CLI (default is "agy"; supported: pi, codex, codex-alpha, claude, gemini, opencode, agy, command).
# Install and authenticate your chosen runner CLI on the daemon host before enabling comment/shadow mode.
# See docs/codex-code-review.md for the full Codex walkthrough (or set runner = "codex-alpha" for prerelease npx,
# or runner = "pi" with runner_provider = "openai-codex" for correlated Pi/MCP traces in traces-db).
runner = "codex"
runner_effort = "medium"
max_followup_rounds = 2
mcp_profile = "review"
org_discovery = true

# At least one [[repos]] entry is required for daemon startup (or add one via `treedb-repo-mcp repo add <path>`).
[[repos]]
name = "your-org/your-repo"
path = "/path/to/your-repo"
github_repo = "your-org/your-repo"
```

> **Review runner prerequisite:** The daemon spawns the configured `auto_review.runner` subprocess (`agy` by default; also `pi`, `codex`, `codex-alpha`, `claude`, `gemini`, `opencode`, or `command`) to run each PR review. Install and authenticate that CLI on the daemon host before enabling `mode = "comment"` or `"shadow"` — webhook delivery and `github_quota` telemetry can pass even if the runner CLI is missing. Run `treedb-repo-mcp doctor --config ~/.config/treedb-mcp/repos.toml` to verify runner binary and auth readiness before starting the daemon. *(See [`docs/codex-code-review.md`](codex-code-review.md) for Codex setup, `codex login` vs. `OPENAI_API_KEY`, and `codex-alpha` / `pi` alternatives; `codex-alpha` invokes `npx --yes @openai/codex@alpha --no-daemon` and requires Node.js/`npx` on `PATH`.)*

> **Private repository Git prerequisite:** `[github_auth]` supplies installation tokens to **REST API clients** (org discovery, PR hydration, deduplication, and posting). Repository cloning (`ensureGitHubMirrorClone`) and PR-head fetches (`FetchPRHead`) run `gh`/`git` subprocesses using the daemon account's ambient Git credentials — for automatic cloning of newly discovered private repositories (`gh repo clone` with HTTPS fallback), configure authenticated `gh`, an HTTPS Git credential helper (e.g. `gh auth setup-git`), or an explicit `git config --global url."git@github.com:".insteadOf "https://github.com/"` rewrite under the daemon user (SSH keys alone only cover already-cloned SSH checkouts). Otherwise webhook verification and `github_quota` telemetry can succeed while reviews fail during source preparation.

### `[github_auth]` Reference

| Key | Type | Notes |
| --- | --- | --- |
| `mode` | string | `"token"` (default) or `"github_app"`. Automatically defaults to `"github_app"` when both `app_id` and `installation_id` are set. |
| `app_id` | int64 | GitHub App ID (required in `github_app` mode). |
| `installation_id` | int64 | GitHub App installation ID (required in `github_app` mode). |
| `private_key_file` | string | Path to PKCS#1 or PKCS#8 RSA PEM private key file (`0600`). |
| `private_key_env` | string | Environment variable containing the PEM key (literal `\n` escapes are normalized automatically). |
| `api_base` | string | Optional GitHub API base URL (default `https://api.github.com`), applied consistently to JWT exchange, `GET /app`, org discovery, PR hydration, and review posting. |

### `webhook_secret_env` Behavior

- `POST /webhooks/github` is disabled (`404`) unless `auto_review.enabled = true` and `webhook_secret_env` is configured.
- Returns `503` if the named environment variable is empty/unset, `405` for non-POST methods, `413` above `1 MiB`, and `401` on missing/invalid `X-Hub-Signature-256` (constant-time HMAC-SHA256 using the **exact** env var bytes — no whitespace trimming).
- Handles `ping` (`200`) and `pull_request` actions `opened`, `synchronize`, `reopened`, and `ready_for_review` (`202` when queued, `200` when deduplicated/ignored).
- Enforces `allowlist`/`denylist`, `skip_drafts`, `skip_bots`, and `skip_existing_before` / activation cutoff identically to background polling.

---

## 4. Start the Daemon With the Webhook Secret

Source `~/.config/treedb-mcp/github-webhook.env` in your wrapper script or systemd `EnvironmentFile=` before launching `treedb-repo-mcp daemon`:

```sh
set -a
. ~/.config/treedb-mcp/github-webhook.env
set +a
exec treedb-repo-mcp daemon \
  --config ~/.config/treedb-mcp/repos.toml \
  --http 127.0.0.1:7337
```

*(Note: on the `scripts/install.sh` installer, pass `TREEDB_MCP_SKIP_EXEC=0` or run `treedb-repo-mcp setup` as usual; the binary handles `[github_auth]` and `POST /webhooks/github` natively with zero extra dependencies.)*

---

## 5. Verify End-to-End

1. **Check path isolation & HMAC enforcement:**
   ```sh
   SECRET="$(sed -n 's/^TREEDB_GITHUB_WEBHOOK_SECRET=//p' ~/.config/treedb-mcp/github-webhook.env)"
   BODY='{"zen":"verify"}'
   SIG="sha256=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')"

   # Must be 404 (not exposed through tunnel/proxy)
   curl -sS -o /dev/null -w "GET /mcp -> %{http_code}\n" https://treedb-webhook.example.com/mcp
   # Must be 401
   curl -sS -o /dev/null -w "POST bad sig -> %{http_code}\n" \
     -H "Content-Type: application/json" -H "X-GitHub-Event: ping" \
     -H "X-Hub-Signature-256: sha256=$(printf '0%.0s' {1..64})" \
     -d "$BODY" https://treedb-webhook.example.com/webhooks/github
   # Must be 200 {"event":"ping","ok":true}
   curl -sS -w "\nHTTP %{http_code}\n" \
     -H "Content-Type: application/json" -H "X-GitHub-Event: ping" \
     -H "X-Hub-Signature-256: $SIG" \
     -d "$BODY" https://treedb-webhook.example.com/webhooks/github
   ```
   *(If Cloudflare returns `403 error code: 1010`, pass `-A "GitHub-Hookshot/verify"` so Cloudflare treats the probe like GitHub's webhook client.)*

2. **Check live GitHub App quota telemetry on `/status`:**
   ```sh
   curl -sf http://127.0.0.1:7337/status | jq .github_quota
   ```
   Confirm `core_limit` reflects your App installation (typically `5000`–`15000`, e.g. `5450`) and `throttle_state` is `"normal"`.

3. **Verify an actual review runs end-to-end:**
   Open or push to a non-draft PR on a repo in `allowlist` (or run in `mode = "shadow"` first), then confirm the daemon logs `[webhook/github] queued ...` and a completed review (no runner binary/auth error), and that `treedb-autoreview[bot]` posts the review comment on GitHub (in `comment` mode).
