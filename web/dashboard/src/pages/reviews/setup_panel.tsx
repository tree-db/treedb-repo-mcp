// Collapsible Configure & Runner Setup panel for top-level Reviews view.
import { useEffect, useMemo, useState } from 'react';
import { copyToClipboard } from '../../shared/format';
import {
  AUTO_REVIEW_EFFORTS,
  AUTO_REVIEW_FOLLOWUP_ROUNDS,
  AUTO_REVIEW_MAX_CONCURRENCY,
  AUTO_REVIEW_MODES,
  AUTO_REVIEW_RUNNERS,
  AUTO_REVIEW_SEVERITIES,
  AUTO_REVIEW_STATIC_SANDBOXES,
  AUTO_REVIEW_VERIFY_CMD,
  type AutoReviewDraft,
  type AutoReviewLiveContext,
  type AutoReviewsResponse,
  buildAutoReviewTomlSnippet,
  draftFromAutoReviewsResponse,
  parseAllowlistInput,
  runnerReadinessState,
  validateAutoReviewDraft,
} from '../../rules/review-rules';

export interface SetupPanelProps {
  data: AutoReviewsResponse;
  admin: boolean;
  onClose: () => void;
  onToast: (message: string, tone?: 'ok' | 'warn' | 'danger' | 'info') => void;
}

function liveConfigFingerprint(data: AutoReviewsResponse): string {
  const cmdBin = String(data.runner_bin || '').trim()
    || (data.runner_readiness || []).find((r) => r.runner === 'command')?.binary
    || '';
  return JSON.stringify([
    data.enabled ?? false,
    data.mode || '',
    data.runner || '',
    cmdBin,
    Boolean(data.has_runner_prefix_args),
    Boolean(data.has_runner_args),
    data.runner_provider || '',
    data.runner_model || '',
    data.runner_effort || '',
    data.max_followup_rounds ?? 0,
    data.allowlist || [],
    data.denylist || [],
    data.webhook_secret_env || data.config_summary?.webhook_secret_env || '',
    data.config_summary?.webhook_ready ?? false,
    data.config_summary?.org_discovery ?? false,
    data.config_summary?.min_severity || '',
    data.config_summary?.max_concurrency ?? 0,
    data.config_summary?.static_analysis_enabled ?? false,
    data.config_summary?.static_analysis_sandbox || '',
  ]);
}

export function SetupPanel({ data, admin, onClose, onToast }: SetupPanelProps) {
  const fingerprint = liveConfigFingerprint(data);
  const [draft, setDraft] = useState<AutoReviewDraft>(() => draftFromAutoReviewsResponse(data));
  const [allowlistText, setAllowlistText] = useState<string>(() => draftFromAutoReviewsResponse(data).allowlist.join(', '));
  const [dirty, setDirty] = useState(false);
  const [expandedHintRunner, setExpandedHintRunner] = useState('');

  // Keep builder pre-populated from live daemon config until the operator edits a field.
  useEffect(() => {
    if (dirty) return;
    const next = draftFromAutoReviewsResponse(data);
    setDraft(next);
    setAllowlistText(next.allowlist.join(', '));
  }, [dirty, fingerprint]);

  const updateDraft = (patch: Partial<AutoReviewDraft>) => {
    setDirty(true);
    setDraft((prev) => ({ ...prev, ...patch }));
  };

  const resetDraft = () => {
    const next = draftFromAutoReviewsResponse(data);
    setDraft(next);
    setAllowlistText(next.allowlist.join(', '));
    setDirty(false);
  };

  const readiness = Array.isArray(data.runner_readiness) ? data.runner_readiness : [];
  const warnings = Array.isArray(data.preflight_warnings) ? data.preflight_warnings : [];
  const summary = data.config_summary;
  const liveRunner = String(data.runner || '').trim().toLowerCase();
  const liveContext: AutoReviewLiveContext = useMemo(() => ({
    runner: liveRunner,
    runner_bin: String(data.runner_bin || '').trim()
      || (liveRunner === 'command' ? String(readiness.find((r) => r.runner === 'command')?.binary || '').trim() : ''),
    has_runner_prefix_args: Boolean(data.has_runner_prefix_args),
    has_runner_args: Boolean(data.has_runner_args),
    runner_provider: String(data.runner_provider || '').trim(),
    runner_model: String(data.runner_model || '').trim(),
    runner_effort: String(data.runner_effort || '').trim().toLowerCase(),
    max_concurrency: data.config_summary?.max_concurrency,
    static_analysis_sandbox: String(data.config_summary?.static_analysis_sandbox || '').trim().toLowerCase(),
  }), [data, liveRunner, readiness]);

  const selectRunner = (nextRunner: string) => {
    const norm = nextRunner.trim().toLowerCase();
    const sameAsCurrent = norm === draft.runner;
    if (sameAsCurrent) return;
    const isLive = Boolean(liveRunner && norm === liveRunner);
    const nextBin = isLive
      ? (liveContext.runner_bin || '')
      : '';
    updateDraft({
      runner: norm,
      runner_bin: nextBin,
      has_runner_prefix_args: isLive ? Boolean(liveContext.has_runner_prefix_args) : false,
      has_runner_args: isLive ? Boolean(liveContext.has_runner_args) : false,
      runner_model: isLive ? (liveContext.runner_model || '') : '',
      runner_provider: norm === 'pi' ? (isLive ? (liveContext.runner_provider || '') : '') : '',
    });
  };

  const runnerOptions = useMemo(() => {
    const list: string[] = [...AUTO_REVIEW_RUNNERS, 'command'];
    if (draft.runner && !list.includes(draft.runner)) {
      list.push(draft.runner);
    }
    return list;
  }, [draft.runner]);

  const effortOptions = useMemo(() => {
    const list: string[] = [...AUTO_REVIEW_EFFORTS];
    if (draft.runner_effort && !list.includes(draft.runner_effort)) {
      list.push(draft.runner_effort);
    }
    return list;
  }, [draft.runner_effort]);

  const followupOptions = useMemo(() => {
    const list: number[] = [...AUTO_REVIEW_FOLLOWUP_ROUNDS];
    if (Number.isInteger(draft.max_followup_rounds) && draft.max_followup_rounds >= 0 && !list.includes(draft.max_followup_rounds)) {
      list.push(draft.max_followup_rounds);
    }
    return list;
  }, [draft.max_followup_rounds]);

  const issues = useMemo(
    () => validateAutoReviewDraft(draft, readiness, liveRunner, liveContext),
    [draft, liveContext, liveRunner, readiness],
  );
  const errorCount = issues.filter((i) => i.severity === 'error').length;
  const tomlSnippet = useMemo(
    () => buildAutoReviewTomlSnippet(draft, liveRunner, liveContext),
    [draft, liveContext, liveRunner],
  );

  const handleCopy = async (text: string, okMsg: string) => {
    const ok = await copyToClipboard(text);
    onToast(ok ? okMsg : 'Unable to copy to clipboard', ok ? 'ok' : 'warn');
  };

  const readyCount = readiness.filter((r) => r.ready).length;

  return (
    <section
      className="reviews-setup-panel"
      id="reviewsSetupPanel"
      aria-label="Configure and Runner Setup"
    >
      <div className="reviews-setup-head">
        <div className="reviews-setup-head-left">
          <h3 className="reviews-setup-title">Configure &amp; Runner Setup</h3>
          <span className={data.enabled ? 'badge badge-ok' : 'badge badge-warn'}>
            {data.enabled ? 'Auto Reviews enabled' : 'Auto Reviews disabled'}
          </span>
          {readiness.length > 0 && (
            <span className="badge tabular">
              {`${readyCount}/${readiness.length} runners ready`}
            </span>
          )}
        </div>
        <div className="form-row">
          {dirty && (
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              data-action="reset-setup-draft"
              onClick={resetDraft}
            >
              Reset to live config
            </button>
          )}
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            data-action="close-setup-panel"
            onClick={onClose}
          >
            Collapse
          </button>
        </div>
      </div>

      {warnings.length > 0 && (
        <div className="repos-hint-banner reviews-setup-warnings" role="status" data-preflight-warnings="">
          <div className="reviews-setup-subtitle">Preflight Warnings</div>
          <ul className="reviews-setup-warning-list">
            {warnings.map((w, i) => (
              <li key={`pw-${i}`}>{w}</li>
            ))}
          </ul>
        </div>
      )}

      {summary && (
        <div className="reviews-setup-summary" data-config-summary="">
          <span className="badge mono">{`timeout: ${summary.timeout}`}</span>
          <span className="badge mono">{`poll: ${summary.poll_interval}`}</span>
          <span className="badge mono">{`min_severity: ${summary.min_severity}`}</span>
          <span className="badge mono tabular">{`concurrency: ${summary.max_concurrency}`}</span>
          <span className="badge mono">{`github_auth: ${summary.github_auth_mode}`}</span>
          <span className="badge mono">{`mcp_profile: ${summary.mcp_profile}`}</span>
          <span className={summary.webhook_configured
            ? (summary.webhook_ready === true ? 'badge badge-ok mono' : 'badge badge-warn mono')
            : 'badge mono'}
          >
            {summary.webhook_configured
              ? (summary.webhook_ready === true
                ? 'webhook: ready'
                : summary.webhook_ready === false
                  ? 'webhook: configured (not live)'
                  : 'webhook: configured')
              : 'webhook: polling only'}
          </span>
          <span className={summary.org_discovery ? 'badge badge-info mono' : 'badge mono'}>
            {summary.org_discovery ? 'org_discovery: on' : 'org_discovery: off'}
          </span>
          <span className={summary.static_analysis_enabled ? 'badge badge-info mono' : 'badge mono'}>
            {summary.static_analysis_enabled
              ? `static_analysis: on${summary.static_analysis_sandbox ? ` (${summary.static_analysis_sandbox})` : ''}`
              : 'static_analysis: off'}
          </span>
        </div>
      )}

      <div className="reviews-setup-section" data-setup-section="readiness">
        <div className="reviews-setup-section-head">
          <h4 className="reviews-setup-subtitle">Live Host Runner Readiness</h4>
          <span className="muted repos-subline">
            Read-only daemon host probe (binary + non-secret auth indicators; zero credentials exposed).
          </span>
        </div>
        {readiness.length === 0 ? (
          <p className="muted reviews-setup-empty">Runner readiness data is unavailable from this daemon.</p>
        ) : (
          <div className="reviews-runner-grid">
            {readiness.map((r) => {
              const st = runnerReadinessState(r);
              const isSelected = draft.runner === r.runner;
              const hintOpen = expandedHintRunner === r.runner;
              return (
                <div
                  key={r.runner}
                  className={`reviews-runner-card${isSelected ? ' is-selected' : ''}`}
                  data-runner-readiness={r.runner}
                  title={r.hint || `${r.runner} (${r.auth_source || 'missing'})`}
                >
                  <div className="reviews-runner-card-top">
                    <div className="reviews-runner-name-wrap">
                      <strong className="mono">{r.runner}</strong>
                      {r.binary && r.binary !== r.runner && (
                        <span className="muted mono repos-subline">{`(${r.binary})`}</span>
                      )}
                    </div>
                    <span className={`badge badge-${st.tone}`}>{st.label}</span>
                  </div>
                  <div className="reviews-runner-meta">
                    <span className="mono muted repos-subline">
                      {r.auth_source && r.auth_source !== 'missing' ? r.auth_source : 'no auth detected'}
                    </span>
                    <div className="reviews-runner-actions">
                      {r.hint && (
                        <button
                          type="button"
                          className="btn btn-ghost btn-sm reviews-runner-btn"
                          data-action="toggle-runner-hint"
                          data-runner={r.runner}
                          aria-expanded={hintOpen}
                          onClick={() => setExpandedHintRunner((prev) => (prev === r.runner ? '' : r.runner))}
                        >
                          {hintOpen ? 'Hide hint' : 'Hint'}
                        </button>
                      )}
                      <button
                        type="button"
                        className="btn btn-ghost btn-sm reviews-runner-btn"
                        data-action="select-runner"
                        data-runner={r.runner}
                        onClick={() => selectRunner(r.runner)}
                      >
                        {isSelected ? 'Selected' : 'Use'}
                      </button>
                    </div>
                  </div>
                  {r.hint && hintOpen && (
                    <div className="reviews-runner-hint muted repos-subline" data-runner-hint={r.runner}>
                      {r.hint}
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </div>

      <div className="reviews-setup-section" data-setup-section="builder">
        <div className="reviews-setup-section-head">
          <h4 className="reviews-setup-subtitle">Interactive [auto_review] Config Builder</h4>
          <span className="muted repos-subline">
            Merge generated keys into the existing <code className="mono">[auto_review]</code> table in <code className="mono">~/.config/treedb-mcp/repos.toml</code> (preserving unmanaged keys such as <code className="mono">denylist</code> and <code className="mono">webhook_secret_env</code>) and restart the daemon (no files are modified from the browser).
          </span>
        </div>

        <div className="reviews-builder-layout">
          <div className="reviews-builder-form">
            <label className="repos-check-label reviews-builder-checkbox">
              <input
                id="setupEnabledCheckbox"
                type="checkbox"
                checked={draft.enabled}
                onChange={(ev) => updateDraft({ enabled: ev.target.checked })}
              />
              <span>Enable automated PR reviews (<code className="mono">enabled = {draft.enabled ? 'true' : 'false'}</code>)</span>
            </label>

            <label className="reviews-builder-field">
              <span>Runner</span>
              <select
                id="setupRunnerSelect"
                aria-label="Auto-review runner"
                value={draft.runner}
                onChange={(ev) => selectRunner(ev.target.value)}
              >
                {runnerOptions.map((r) => (
                  <option key={r} value={r}>{r}</option>
                ))}
              </select>
            </label>

            {draft.runner === 'command' && (
              <label className="reviews-builder-field">
                <span>Runner Binary (required for command)</span>
                <input
                  id="setupRunnerBinInput"
                  type="text"
                  aria-label="Command runner binary"
                  placeholder="e.g. /usr/local/bin/my-reviewer"
                  value={draft.runner_bin || ''}
                  onChange={(ev) => updateDraft({ runner_bin: ev.target.value })}
                />
              </label>
            )}

            {draft.runner === 'pi' && (
              <label className="reviews-builder-field">
                <span>Provider (pi only)</span>
                <input
                  id="setupProviderInput"
                  type="text"
                  aria-label="Pi runner provider"
                  placeholder="e.g. openai-codex, anthropic, openrouter"
                  value={draft.runner_provider}
                  onChange={(ev) => updateDraft({ runner_provider: ev.target.value })}
                />
              </label>
            )}

            <label className="reviews-builder-field">
              <span>Model (optional)</span>
              <input
                id="setupModelInput"
                type="text"
                aria-label="Runner model"
                placeholder="e.g. gpt-5.4, claude-opus-4-6"
                value={draft.runner_model}
                onChange={(ev) => updateDraft({ runner_model: ev.target.value })}
              />
            </label>

            <label className="reviews-builder-field">
              <span>Reasoning Effort</span>
              <select
                id="setupEffortSelect"
                aria-label="Runner reasoning effort"
                value={draft.runner_effort}
                onChange={(ev) => updateDraft({ runner_effort: ev.target.value })}
              >
                {effortOptions.map((eff) => (
                  <option key={eff || '__default__'} value={eff}>{eff || 'Default'}</option>
                ))}
              </select>
            </label>

            <label className="reviews-builder-field">
              <span>Mode</span>
              <select
                id="setupModeSelect"
                aria-label="Auto-review mode"
                value={draft.mode}
                onChange={(ev) => updateDraft({ mode: ev.target.value })}
              >
                {AUTO_REVIEW_MODES.map((m) => (
                  <option key={m} value={m}>{m}</option>
                ))}
              </select>
            </label>

            <label className="reviews-builder-field">
              <span>Max Follow-up Rounds</span>
              <select
                id="setupFollowupSelect"
                aria-label="Max follow-up rounds"
                value={String(draft.max_followup_rounds)}
                onChange={(ev) => updateDraft({ max_followup_rounds: Number(ev.target.value) })}
              >
                {followupOptions.map((n) => (
                  <option key={n} value={String(n)}>{String(n)}</option>
                ))}
              </select>
            </label>

            <label className="reviews-builder-field">
              <span>Min Severity</span>
              <select
                id="setupMinSeveritySelect"
                aria-label="Minimum severity"
                value={draft.min_severity}
                onChange={(ev) => updateDraft({ min_severity: ev.target.value })}
              >
                {AUTO_REVIEW_SEVERITIES.map((sev) => (
                  <option key={sev} value={sev}>{sev}</option>
                ))}
              </select>
            </label>

            <label className="reviews-builder-field">
              <span>Max Concurrency</span>
              <input
                id="setupConcurrencyInput"
                type="number"
                min={1}
                max={AUTO_REVIEW_MAX_CONCURRENCY}
                aria-label="Max concurrency"
                value={Number.isFinite(draft.max_concurrency) ? String(draft.max_concurrency) : ''}
                onChange={(ev) => {
                  const raw = ev.target.value.trim();
                  if (raw === '') {
                    updateDraft({ max_concurrency: Number.NaN });
                    return;
                  }
                  const n = Number(raw);
                  updateDraft({ max_concurrency: Number.isFinite(n) ? n : Number.NaN });
                }}
              />
            </label>

            <label className="reviews-builder-field reviews-builder-field-wide">
              <span>Allowlist (comma-separated owner/repo or owner/*)</span>
              <input
                id="setupAllowlistInput"
                type="text"
                aria-label="Auto-review allowlist"
                placeholder="tree-db/*, owner/repo"
                value={allowlistText}
                onChange={(ev) => {
                  const raw = ev.target.value;
                  setAllowlistText(raw);
                  updateDraft({ allowlist: parseAllowlistInput(raw) });
                }}
              />
            </label>

            <label className="repos-check-label reviews-builder-checkbox">
              <input
                id="setupStaticAnalysisCheckbox"
                type="checkbox"
                checked={draft.static_analysis_enabled}
                onChange={(ev) => updateDraft({ static_analysis_enabled: ev.target.checked })}
              />
              <span>Enable static analysis pre-pass (<code className="mono">static_analysis_enabled = {draft.static_analysis_enabled ? 'true' : 'false'}</code>)</span>
            </label>

            {(draft.static_analysis_enabled || Boolean(draft.static_analysis_sandbox)) && (
              <label className="reviews-builder-field">
                <span>Static Analysis Sandbox</span>
                <select
                  id="setupStaticSandboxSelect"
                  aria-label="Static analysis sandbox"
                  value={draft.static_analysis_sandbox || ''}
                  onChange={(ev) => updateDraft({ static_analysis_sandbox: ev.target.value })}
                >
                  {AUTO_REVIEW_STATIC_SANDBOXES.map((sb) => (
                    <option key={sb || '__default__'} value={sb}>{sb || 'Default'}</option>
                  ))}
                </select>
              </label>
            )}
          </div>

          <div className="reviews-builder-output">
            <div className="reviews-builder-output-head">
              <span className="reviews-setup-subtitle">Generated repos.toml Snippet</span>
              <div className="form-row">
                <button
                  type="button"
                  className="btn btn-primary btn-sm"
                  data-action="copy-setup-toml"
                  disabled={errorCount > 0}
                  onClick={() => void handleCopy(tomlSnippet, 'Copied [auto_review] TOML snippet')}
                >
                  Copy TOML
                </button>
                <button
                  type="button"
                  className="btn btn-ghost btn-sm"
                  data-action="copy-verify-cmd"
                  title={`Copy "${AUTO_REVIEW_VERIFY_CMD}"`}
                  onClick={() => void handleCopy(AUTO_REVIEW_VERIFY_CMD, 'Copied verify command')}
                >
                  Copy verify command
                </button>
              </div>
            </div>

            {issues.length > 0 && (
              <ul className="reviews-draft-issues" data-draft-issues="">
                {issues.map((issue, idx) => (
                  <li
                    key={`${issue.field}-${idx}`}
                    className={`reviews-draft-issue is-${issue.severity}`}
                    data-draft-issue={issue.severity}
                  >
                    <strong>{issue.severity === 'error' ? 'Error:' : 'Note:'}</strong> {issue.message}
                  </li>
                ))}
              </ul>
            )}

            <pre className="mono reviews-setup-pre" data-setup-toml="">{tomlSnippet}</pre>
            <div className="muted repos-subline reviews-setup-verify-note">
              Verify before restarting: <code className="mono">{AUTO_REVIEW_VERIFY_CMD}</code>
              {errorCount > 0 ? ` · Resolve ${errorCount} validation error${errorCount === 1 ? '' : 's'} before applying.` : ''}
            </div>
          </div>
        </div>
      </div>

      <div className="reviews-setup-section" data-setup-section="guide">
        <h4 className="reviews-setup-subtitle">Operator Management Guide</h4>
        <div className="reviews-guide-grid">
          <div className="reviews-guide-card">
            <strong>1. Safe Rollout (shadow → comment)</strong>
            <p className="muted repos-subline">
              Start in <code className="mono">mode = &quot;shadow&quot;</code> to inspect findings and noise here without posting to GitHub. Switch to <code className="mono">mode = &quot;comment&quot;</code> once findings match your bar.
            </p>
          </div>
          <div className="reviews-guide-card">
            <strong>2. Queue &amp; Check HEAD Controls</strong>
            <p className="muted repos-subline">
              Open <strong>Active &amp; Queued</strong> to pause/resume dispatching, pin urgent PRs with <strong>Move to Top</strong>, or change priority. Use <strong>Check HEAD</strong> on any review or PR search to queue newer unreviewed commits.
            </p>
          </div>
          <div className="reviews-guide-card">
            <strong>3. Live Admin Actions</strong>
            {admin ? (
              <p className="muted repos-subline">
                <code className="mono">allow_repo_admin = true</code> is active — manual triggers, force retries, and queue actions are enabled.
              </p>
            ) : (
              <p className="muted repos-subline">
                Live actions (manual trigger, retry, queue pause/boost) are currently read-only. Add{' '}
                <code className="mono">allow_repo_admin = true</code> at the top level of <code className="mono">repos.toml</code> and restart to enable them.
              </p>
            )}
          </div>
        </div>
      </div>
    </section>
  );
}
