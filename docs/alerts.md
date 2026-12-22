# Alerts

The server can send alerts to Slack or another webhook. The **Settings** page of the dashboard shows the rules, what is active, and the last 50 messages.

## Setup

1. Put the webhook address into an environment variable of the server, for example `TREEDB_ALERT_WEBHOOK_URL`. The address is a secret, so `repos.toml` only has the name of the variable.
2. Add this to `repos.toml` and restart the server:

   ```toml
   [alerts]
   webhook_url_env = "TREEDB_ALERT_WEBHOOK_URL"
   dashboard_url = "https://treedb.example.com/dashboard"
   error_rate_percent = 10
   daily_cost_usd = 50
   quiet_runs = true
   ```

3. Open Settings and choose **Send test message**. This button and mute need `allow_repo_admin = true`.

| Key | Default | Meaning |
| --- | --- | --- |
| `webhook_url_env` | – | Name of the variable that holds the address |
| `format` | `slack` | `slack`, or `json` for the format below |
| `dashboard_url` | – | Address of the dashboard, for links in messages |
| `new_errors` | `true` | Alert on new and returned errors |
| `error_rate_percent` | 0 (off) | Alert when this share of the steps of the last hour failed |
| `daily_cost_usd` | 0 (off) | Alert when the cost of a day (UTC) reaches this |
| `quiet_runs` | `false` | Alert when a working agent has had no model or tool event for 10 minutes |
| `include_messages` | `false` | Also send the text of an error, which can hold private data |
| `allow_private_targets` | `false` | Allow plain HTTP and targets in private networks |

## Rules

- The rules are checked once a minute. Everything that begins or ends in one check goes into one message, with at most 10 lines.
- **New errors:** once for each error, and again when it returns after it was resolved. Errors from before the first check are not sent. After a restart, the check waits until the older hours were counted. It also waits while the last 24 hours have more than 1,000 different errors.
- **Error rate:** needs at least 50 steps in the last hour. It ends below 80% of the limit.
- **Cost per day:** once a day. Estimated cost counts, and the message then says "about".
- **Quiet agents:** ends when the agent has an event again or is no longer working. On a very busy server only the newest events are read. If they cover less than 10 minutes, the rule is not checked.
- When the data of a rule is not complete, nothing begins or ends for it. Settings says so.

## Messages

- A failed message is tried up to 5 times: after 1, 5, 15 and 60 minutes, or later if the target asks for it with `Retry-After`. Answers such as 404, and redirects, are not tried again.
- Waiting messages survive a restart. A crash can send a message twice, so each one has an `id`.
- **Mute:** alerts are listed but not sent, also not later. Messages that wait for another attempt are dropped, too.
- HTTPS only. Redirects and proxies are not used. The address is checked after the name was looked up, and private, loopback, link-local and reserved networks are refused.
- The API and the log only have the host name of the target.
- The state is in `alerts/state.json` in the directory of the control database. The text of an error is removed from it as soon as its message is sent or given up.

`format = "json"` sends:

```json
{
  "version": 1,
  "id": "4QHZ7M2K9XW3R5T8VBNC6DFGJL",
  "test": false,
  "created_at": "2026-01-02T15:04:05Z",
  "alerts": [
    {
      "rule": "error_rate",
      "state": "firing",
      "title": "Error rate is above 10%",
      "detail": "14.2% of 812 steps failed in the last hour",
      "url": "https://treedb.example.com/dashboard?view=issues&window=24h"
    }
  ],
  "more": 0
}
```

`rule` is `new_error`, `error_rate`, `daily_cost` or `quiet_run`. `state` is `firing` or `ended`. `more` counts the alerts that did not fit.

## API

- `GET /api/alerts`: rules, target host, active alerts and messages.
- `POST /api/alerts/test`: sends a test message, at most one every 10 seconds.
- `POST /api/alerts/mute` with `{"hours": 8}`: 0 to 168, and 0 ends it.

Callers with limited access cannot use these, because alerts cover all data of the server.
