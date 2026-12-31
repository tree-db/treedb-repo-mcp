// Shared UI components for Auto Reviews (used by both the top-level Reviews view and Repos > Auto Reviews).
import { Fragment, type ReactNode } from 'react';
import { fmtDur, fmtLocalTime, fmtTokens, relTime } from '../../shared/format';
import { Facts, Link, namesOf, TableArea } from '../../shared/parts';
import { ADMIN_DISABLED_TIP, pullRequest } from '../../rules/repos-rules';
import {
  type AutoReviewsResponse,
  type CheckHeadResponse,
  counted,
  describeCheckHead,
  extractQueueCounts,
  formatLowSlots,
  REVIEW_COUNTERS,
  REVIEW_PAGE_SIZES,
  type ReviewItem,
  type ReviewRollup,
  reviewStatusTone,
  SAFE_TRACE_ID,
  safeHttpUrl,
  workSummary,
} from '../../rules/review-rules';

export interface CheckHeadEntry {
  loading: boolean;
  error?: string;
  result?: CheckHeadResponse;
}

export function checkHeadKey(repo: string, pr: number): string {
  return `${repo.trim().toLowerCase()}#${Math.floor(pr)}`;
}

export function CheckHeadControl({
  entry,
  repo,
  pr,
  admin,
  busy = false,
  onCheck,
  onQueueHead,
  onQueueHeadMoveTop,
}: {
  entry?: CheckHeadEntry;
  repo: string;
  pr: number;
  admin: boolean;
  busy?: boolean;
  onCheck: (repo: string, pr: number) => void;
  onQueueHead: (repo: string, pr: number, force?: boolean) => void;
  onQueueHeadMoveTop: (repo: string, pr: number, force?: boolean) => void;
}) {
  const { label } = pullRequest(repo, pr);
  const desc = entry?.result ? describeCheckHead(entry.result) : null;
  const prState = entry?.result?.pr_state || '';
  return (
    <div className="reviews-check-head" data-check-head={checkHeadKey(repo, pr)}>
      <button
        type="button"
        className="btn btn-ghost btn-sm"
        data-action="check-head"
        data-repo={repo}
        data-pr={String(pr)}
        disabled={Boolean(entry?.loading)}
        title={`Check current GitHub HEAD SHA for ${label}`}
        onClick={() => onCheck(repo, pr)}
      >
        {entry?.loading ? 'Checking…' : 'Check HEAD'}
      </button>
      {entry?.error && (
        <span className="badge badge-danger" data-check-head-error="">{entry.error}</span>
      )}
      {desc && (
        <span className={`badge badge-${desc.tone}`} data-check-head-status={desc.tone}>{desc.text}</span>
      )}
      {prState && (
        <span className="badge" data-check-head-state={prState}>{prState}</span>
      )}
      {(desc?.needsReview || desc?.needsRetry) && (
        <>
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            data-action="queue-head"
            data-repo={repo}
            data-pr={String(pr)}
            disabled={!admin || busy}
            title={admin
              ? (desc.needsRetry ? `Force retry auto-review for HEAD of ${label}` : `Queue auto-review for HEAD of ${label}`)
              : ADMIN_DISABLED_TIP}
            onClick={() => onQueueHead(repo, pr, Boolean(desc.needsRetry))}
          >
            {desc.needsRetry ? 'Retry HEAD' : 'Queue HEAD'}
          </button>
          <button
            type="button"
            className="btn btn-primary btn-sm"
            data-action="queue-head-move-top"
            data-repo={repo}
            data-pr={String(pr)}
            disabled={!admin || busy}
            title={admin
              ? (desc.needsRetry ? `Force retry HEAD of ${label} and pin to top of queue` : `Queue HEAD of ${label} and pin to top of queue`)
              : ADMIN_DISABLED_TIP}
            onClick={() => onQueueHeadMoveTop(repo, pr, Boolean(desc.needsRetry))}
          >
            {desc.needsRetry ? 'Retry & Move to Top' : 'Queue & Move to Top'}
          </button>
        </>
      )}
    </div>
  );
}

const extraTokens = (cached?: number, reasoning?: number) =>
  counted(
    [cached, (n) => `cache ${n}`, fmtTokens],
    [reasoning, (n) => `rsn ${n}`, fmtTokens],
  );

const Sub = ({ children, more = '' }: { children: ReactNode; more?: string }) =>
  children ? <div className={`muted repos-subline ${more}`.trim()}>{children}</div> : null;

export function ReviewSetup({
  data,
  activeStatus,
  onStatus,
  onOpenQueue,
  onResumeQueue,
  admin = true,
  queueOpen = false,
  queueBusy = false,
  hideDisabledBanner = false,
}: {
  data: AutoReviewsResponse;
  activeStatus?: string;
  onStatus?: (status: string) => void;
  onOpenQueue?: () => void;
  onResumeQueue?: () => void;
  admin?: boolean;
  queueOpen?: boolean;
  queueBusy?: boolean;
  hideDisabledBanner?: boolean;
}) {
  const runnerParts = [data.runner, data.runner_provider, data.runner_model, data.runner_effort].filter(Boolean);
  const runnerLabel = runnerParts.length > 0
    ? (data.runner_provider || data.runner_effort
      ? `runner: ${runnerParts.join(' / ')}`
      : `runner: ${data.runner}${data.runner_model ? ` / ${data.runner_model}` : ''}`)
    : '';
  const cooldownLabel = data.quota_cooldown_until
    ? `until ${fmtLocalTime(data.quota_cooldown_until) || String(data.quota_cooldown_until)}`
    : '';
  const qCounts = extractQueueCounts(data);
  const showQueuedChip = Boolean(onOpenQueue) || [
    data.queued_total,
    data.queued_high,
    data.queued_normal,
    data.queued_low,
    data.queued_pinned,
    data.deferred_count,
  ].some((v) => typeof v === 'number');
  const tierLabel = `H ${qCounts.high} / N ${qCounts.normal} / L ${qCounts.low}`;
  const lowSlotsText = formatLowSlots(data.running_low, data.low_priority_max_concurrency);
  const lowOverCap = typeof data.low_priority_max_concurrency === 'number'
    && data.low_priority_max_concurrency > 0
    && (data.running_low || 0) > data.low_priority_max_concurrency;
  const queuedTitle = [
    `${qCounts.total} queued`,
    `high: ${qCounts.high}, normal: ${qCounts.normal}, low: ${qCounts.low}`,
    qCounts.pinned > 0 ? `pinned: ${qCounts.pinned}` : '',
    qCounts.deferred > 0 ? `deferred: ${qCounts.deferred}` : '',
  ].filter(Boolean).join(' · ');

  const renderQueuedChip = (interactive: boolean) => {
    if (interactive && onOpenQueue) {
      return (
        <button
          key="queued"
          type="button"
          className={`reviews-status-chip reviews-queued-chip tone-info${queueOpen ? ' is-active' : ''}`}
          data-queue-chip=""
          aria-expanded={queueOpen}
          title={queuedTitle}
          onClick={onOpenQueue}
        >
          <span className="repos-counter-label">Queued</span>
          <strong className="repos-counter-val tabular">{qCounts.total}</strong>
          <span className="reviews-tier-summary mono tabular">{tierLabel}</span>
        </button>
      );
    }
    return (
      <div
        key="queued"
        className="repos-counter reviews-queued-counter tone-info"
        data-queue-chip=""
        title={queuedTitle}
      >
        <span className="repos-counter-label">Queued</span>
        <strong className="repos-counter-val tabular">{qCounts.total}</strong>
        <span className="reviews-tier-summary mono tabular">{tierLabel}</span>
      </div>
    );
  };

  return (
    <>
      {!hideDisabledBanner && !data.enabled && (
        <div className="repos-hint-banner">
          <strong>Auto Reviews disabled.</strong> Enable automated PR reviews by setting{' '}
          <code className="mono">[auto_review] enabled = true</code> in <code className="mono">repos.toml</code>.
        </div>
      )}
      {(data.queue_paused || data.paused) && (
        <div className="repos-hint-banner reviews-queue-paused-banner" role="status">
          <span>
            <strong>Auto Reviews queue paused.</strong> Pending PR reviews remain queued until resumed.
          </span>
          {onResumeQueue && (
            <button
              type="button"
              className="btn btn-primary btn-sm"
              data-action="resume-queue-banner"
              disabled={!admin || queueBusy}
              title={admin ? 'Resume dispatching queued reviews' : ADMIN_DISABLED_TIP}
              onClick={onResumeQueue}
            >
              Resume Queue
            </button>
          )}
        </div>
      )}
      {data.quota_paused && (
        <div className="repos-hint-banner reviews-quota-banner" role="status">
          <strong>Auto Reviews quota paused.</strong>{' '}
          {cooldownLabel ? `Cooling down ${cooldownLabel}.` : 'Waiting for quota cooldown to clear.'}
        </div>
      )}
      <div className="repos-config-strip">
        <span className={data.enabled ? 'badge badge-ok' : 'badge'}>
          {data.enabled ? 'Enabled' : 'Disabled'}
        </span>
        <span className={data.running_manager ? 'badge badge-info' : 'badge'}>
          {data.running_manager ? 'Manager active' : 'Manager idle'}
        </span>
        {(data.queue_paused || data.paused) && (
          <span className="badge badge-warn">Queue paused</span>
        )}
        {data.quota_paused && (
          <span className="badge badge-warn">
            {cooldownLabel ? `Quota paused (${cooldownLabel})` : 'Quota paused'}
          </span>
        )}
        {lowSlotsText && (
          <span className={lowOverCap ? 'badge badge-warn tabular' : 'badge tabular'}>
            {lowSlotsText}
          </span>
        )}
        {data.mode && <span className="badge">{`mode: ${data.mode}`}</span>}
        {runnerLabel && <span className="badge">{runnerLabel}</span>}
        {typeof data.max_followup_rounds === 'number' && data.max_followup_rounds > 0 && (
          <span className="badge">{`max_followups: ${data.max_followup_rounds}`}</span>
        )}
        {data.skip_existing_before && <span className="badge">{`skip_before: ${data.skip_existing_before}`}</span>}
        {[...new Set(data.high_priority_repos)].map((name) => (
          <span key={`hi-${name}`} className="badge badge-warn">{`high: ${name}`}</span>
        ))}
        {[...new Set(data.low_priority_repos)].map((name) => (
          <span key={`lo-${name}`} className="badge">{`low: ${name}`}</span>
        ))}
        {[...new Set(data.allowlist)].map((name) => (
          <span key={`+${name}`} className="badge badge-ok">{`allow: ${name}`}</span>
        ))}
        {[...new Set(data.denylist)].map((name) => (
          <span key={`-${name}`} className="badge badge-danger">{`deny: ${name}`}</span>
        ))}
      </div>
      {data.rollups_available === false && (
        <div className="repos-hint-banner" role="status">
          <strong>Review rollup counts unavailable.</strong>{' '}
          {data.rollups_error || 'Showing matching review rows without summary totals.'}
        </div>
      )}
      {onStatus ? (
        <div className="repos-counters-bar reviews-status-chips" role="group" aria-label="Filter reviews by status">
          {REVIEW_COUNTERS.flatMap(([label, name, tone]) => {
            const unavailable = data.rollups_available === false;
            const count = unavailable ? '—' : (data.counts?.[name] ?? 0);
            const countTitle = unavailable ? (data.rollups_error || 'Counts unavailable') : undefined;
            if (name === 'total_findings' || name === 'skipped') {
              const title = countTitle || (name === 'skipped' ? 'Counts both skipped and skipped_already_posted records' : undefined);
              return [(
                <div key={name} className={`repos-counter tone-${tone}`} title={title}>
                  <span className="repos-counter-label">{label}</span>
                  <strong className="repos-counter-val tabular">{count}</strong>
                </div>
              )];
            }
            const chipValue = name === 'total' ? '' : name;
            const selected = (activeStatus || '') === chipValue;
            const el = (
              <button
                key={name}
                type="button"
                className={`reviews-status-chip tone-${tone}${selected ? ' is-active' : ''}`}
                data-status-chip={name === 'total' ? 'all' : name}
                aria-pressed={selected}
                title={countTitle}
                onClick={() => onStatus(chipValue)}
              >
                <span className="repos-counter-label">{label === 'Total' ? 'All' : label}</span>
                <strong className="repos-counter-val tabular">{count}</strong>
              </button>
            );
            return name === 'running' && showQueuedChip ? [el, renderQueuedChip(Boolean(onOpenQueue))] : [el];
          })}
        </div>
      ) : (
        <div className="repos-counters-bar">
          {REVIEW_COUNTERS.flatMap(([label, name, tone]) => {
            const unavailable = data.rollups_available === false;
            const count = unavailable ? '—' : (data.counts?.[name] ?? 0);
            const el = (
              <div key={name} className={`repos-counter tone-${tone}`} title={unavailable ? (data.rollups_error || 'Counts unavailable') : undefined}>
                <span className="repos-counter-label">{label}</span>
                <strong className="repos-counter-val tabular">{count}</strong>
              </div>
            );
            return name === 'running' && showQueuedChip ? [el, renderQueuedChip(Boolean(onOpenQueue))] : [el];
          })}
        </div>
      )}
    </>
  );
}

export function ReviewRollups({ rollups }: { rollups: ReviewRollup[] }) {
  if (rollups.length === 0) return null;
  const labels = rollups.map((g) => [g.runner || '—', g.provider, g.model, g.effort].filter(Boolean).join(' / '));
  const names = namesOf(labels, String);
  return (
    <TableArea label="Review totals" className="repos-rollups-wrap" id="autoReviewRollups">
      <table className="data-table reviews-rollups-table">
        <thead>
          <tr>
            <th scope="col">Runner / Provider / Model</th>
            <th scope="col" className="num">Runs</th>
            <th scope="col" className="num">Success</th>
            <th scope="col" className="num">Findings / PR</th>
            <th scope="col" className="num">Tokens</th>
            <th scope="col" className="num">Avg Duration</th>
          </tr>
        </thead>
        <tbody>
          {rollups.map((g, i) => {
            const ended = (g.succeeded || 0) + (g.failed || 0);
            const tokens = (g.total_input_tokens || 0) + (g.total_output_tokens || 0);
            return (
              <tr key={names[i]}>
                <td className="mono">{labels[i]}</td>
                <td className="num tabular">
                  <div>{g.total || 0}</div>
                  <Sub>{workSummary(g.total_turns, g.total_tool_calls, g.total_followup_rounds)}</Sub>
                </td>
                <td className="num tabular">
                  <div>{ended > 0 ? `${Math.round((g.success_rate || 0) * 100)}%` : '—'}</div>
                  <Sub>{ended > 0 && `${g.succeeded || 0}/${ended}`}</Sub>
                </td>
                <td className="num tabular">
                  <div>{(g.unique_prs || 0) > 0 ? (g.findings_per_pr || 0).toFixed(2) : '—'}</div>
                  <Sub>{`${g.total_findings || 0} / ${g.unique_prs || 0} PR${g.unique_prs === 1 ? '' : 's'}${(g.total_removed || 0) > 0 ? ` · -${g.total_removed}` : ''}`}</Sub>
                </td>
                <td className="num tabular">
                  <div>{tokens > 0 ? `${fmtTokens(tokens)} tok` : '—'}</div>
                  <Sub>{extraTokens(g.total_cache_read_tokens, g.total_reasoning_tokens)}</Sub>
                </td>
                <td className="num tabular">{g.avg_duration_ms ? fmtDur(g.avg_duration_ms) : '—'}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </TableArea>
  );
}

export function ReviewDetail({
  review: r,
  admin,
  retrying = false,
  retryDisabled = false,
  onRetry,
  checkHeadEntry,
  checkHeadBusy = false,
  onCheckHead,
  onQueueHead,
  onQueueHeadMoveTop,
}: {
  review: ReviewItem;
  admin: boolean;
  retrying?: boolean;
  retryDisabled?: boolean;
  onRetry?: (review: ReviewItem) => void;
  checkHeadEntry?: CheckHeadEntry;
  checkHeadBusy?: boolean;
  onCheckHead?: (repo: string, pr: number) => void;
  onQueueHead?: (repo: string, pr: number, force?: boolean) => void;
  onQueueHeadMoveTop?: (repo: string, pr: number, force?: boolean) => void;
}) {
  const { label, href } = pullRequest(r.repo, r.pr_number);
  const prHref = safeHttpUrl(r.pr_url) || href;
  const trace = (r.trace_id || '').trim();
  const hasTrace = SAFE_TRACE_ID.test(trace);
  const inputTok = r.input_tokens || 0;
  const outputTok = r.output_tokens || 0;
  const cacheTok = r.cache_read_tokens || 0;
  const reasonTok = r.reasoning_tokens || 0;
  const totalTok = inputTok + outputTok;
  const nextRetry = r.next_retry_at_iso || r.next_retry_at;
  const retryAfterNum = typeof r.retry_after === 'number'
    ? r.retry_after
    : (typeof r.retry_after === 'string' && /^\d+$/.test(r.retry_after.trim()) ? Number(r.retry_after.trim()) : NaN);
  const retryAfterFormatted = Number.isFinite(retryAfterNum) && retryAfterNum > 0
    ? `retry after ${fmtLocalTime(retryAfterNum) || String(retryAfterNum)}`
    : (r.retry_after ? `retry after ${String(r.retry_after)}` : '');
  const retryText = r.retry_count || nextRetry || retryAfterFormatted
    ? [
      typeof r.retry_count === 'number' ? `${r.retry_count} retr${r.retry_count === 1 ? 'y' : 'ies'}` : '',
      nextRetry ? `after ${fmtLocalTime(nextRetry) || String(nextRetry)}` : '',
      retryAfterFormatted,
    ].filter(Boolean).join(' · ')
    : '';
  const updatedIso = r.updated_at_iso || r.updated_at;
  const statusLow = String(r.status || '').toLowerCase();
  const canRetry = Boolean(
    onRetry
    && r.repo
    && Number.isInteger(r.pr_number)
    && r.pr_number > 0
    && (statusLow === 'failed' || statusLow === 'skipped'),
  );

  return (
    <div className="review-detail-panel" id={`review-detail-${r.id}`}>
      <div className="review-detail-head">
        <div className="review-detail-links">
          {prHref ? (
            <a className="btn btn-ghost btn-sm" href={prHref} target="_blank" rel="noreferrer noopener">
              {`Open PR ${label}`}
            </a>
          ) : (
            <span className="muted mono">{label}</span>
          )}
          {hasTrace && (
            <Link
              className="btn btn-ghost btn-sm"
              view="telemetry"
              to={{ subview: 'traces', params: { trace_id: trace } }}
            >
              {`Open Trace ${trace.slice(0, 8)}`}
            </Link>
          )}
          {onCheckHead && onQueueHead && onQueueHeadMoveTop && r.repo && Number.isInteger(r.pr_number) && r.pr_number > 0 && (
            <CheckHeadControl
              entry={checkHeadEntry}
              repo={r.repo}
              pr={r.pr_number}
              admin={admin}
              busy={checkHeadBusy}
              onCheck={onCheckHead}
              onQueueHead={onQueueHead}
              onQueueHeadMoveTop={onQueueHeadMoveTop}
            />
          )}
        </div>
        {canRetry && (
          <button
            type="button"
            className="btn btn-primary btn-sm"
            data-action="retry-review"
            data-review-id={r.id}
            disabled={!admin || retrying || retryDisabled}
            title={admin ? `Force retry the current PR head for ${label}` : ADMIN_DISABLED_TIP}
            onClick={() => onRetry?.(r)}
          >
            {retrying ? 'Queueing…' : 'Force Retry PR Head'}
          </button>
        )}
      </div>
      {r.error && (
        <div className="review-detail-section review-detail-error" role="note">
          <div className="review-detail-label">Error</div>
          <pre className="mono review-detail-pre">{r.error}</pre>
        </div>
      )}
      {r.summary && (
        <div className="review-detail-section">
          <div className="review-detail-label">Summary</div>
          <div className="review-detail-summary">{r.summary}</div>
        </div>
      )}
      <div className="review-detail-grid">
        <Facts
          items={[
            { label: 'Review ID', value: r.id, mono: true },
            { label: 'Head SHA', value: r.head_sha || '—', mono: true },
            { label: 'Mode', value: r.mode || '—', mono: true },
            { label: 'Runner', value: r.runner || '—', mono: true },
            { label: 'Provider', value: r.provider || '', mono: true },
            { label: 'Model', value: r.model || '', mono: true },
            { label: 'Effort', value: r.effort || '', mono: true },
            { label: 'Work', value: workSummary(r.turns, r.tool_calls, r.followup_rounds) || '—' },
            { label: 'Retries', value: retryText },
            { label: 'Duration', value: r.duration_ms ? fmtDur(r.duration_ms) : '—' },
            { label: 'Updated', value: updatedIso ? `${fmtLocalTime(updatedIso)} (${relTime(updatedIso)})` : '—' },
          ]}
        />
        <div className="review-token-grid">
          <div className="review-detail-label">Token Breakdown</div>
          <dl className="def-grid">
            <dt>Input</dt><dd className="mono tabular">{fmtTokens(inputTok)}</dd>
            <dt>Output</dt><dd className="mono tabular">{fmtTokens(outputTok)}</dd>
            <dt>Cache read</dt><dd className="mono tabular">{fmtTokens(cacheTok)}</dd>
            <dt>Reasoning</dt><dd className="mono tabular">{fmtTokens(reasonTok)}</dd>
            <dt>Total (in+out)</dt><dd className="mono tabular">{fmtTokens(totalTok)}</dd>
          </dl>
        </div>
      </div>
    </div>
  );
}

export function ReviewsTable({
  reviews,
  admin = true,
  expandable = false,
  expandedId = '',
  onToggleExpand,
  onRetry,
  retryingId = '',
  retryBusy = false,
  checkHeadByKey,
  checkHeadBusyKey = '',
  onCheckHead,
  onQueueHead,
  onQueueHeadMoveTop,
}: {
  reviews: ReviewItem[];
  admin?: boolean;
  expandable?: boolean;
  expandedId?: string;
  onToggleExpand?: (id: string) => void;
  onRetry?: (review: ReviewItem) => void;
  retryingId?: string;
  retryBusy?: boolean;
  checkHeadByKey?: Record<string, CheckHeadEntry>;
  checkHeadBusyKey?: string;
  onCheckHead?: (repo: string, pr: number) => void;
  onQueueHead?: (repo: string, pr: number, force?: boolean) => void;
  onQueueHeadMoveTop?: (repo: string, pr: number, force?: boolean) => void;
}) {
  const names = namesOf(reviews, (r) => r.id);
  const colCount = expandable ? 9 : 8;
  return (
    <TableArea label="Auto reviews">
      <table className="data-table reviews-table">
        <colgroup>
          {expandable && <col className="col-expand" />}
          {['pr', 'sha', 'mode', 'status', 'findings', 'runner', 'tokens', 'updated'].map((col) => (
            <col key={col} className={`col-${col}`} />
          ))}
        </colgroup>
        <thead>
          <tr>
            {expandable && <th scope="col" className="review-expand-col"><span className="sr-only">Details</span></th>}
            <th scope="col">Repo / PR</th>
            <th scope="col">Head SHA</th>
            <th scope="col">Mode</th>
            <th scope="col">Status</th>
            <th scope="col" className="num">Findings</th>
            <th scope="col">Runner / Model</th>
            <th scope="col" className="num">Tokens / Duration</th>
            <th scope="col">Updated</th>
          </tr>
        </thead>
        <tbody>
          {reviews.map((r, i) => {
            const { label, href } = pullRequest(r.repo, r.pr_number);
            const prHref = safeHttpUrl(r.pr_url) || href;
            const trace = (r.trace_id || '').trim();
            const tokens = (r.input_tokens || 0) + (r.output_tokens || 0);
            const isExpanded = expandable && expandedId === r.id;
            return (
              <Fragment key={names[i]}>
                <tr data-row={r.id} className={isExpanded ? 'is-expanded' : undefined}>
                  {expandable && (
                    <td className="review-expand-cell">
                      <button
                        type="button"
                        className="btn btn-ghost btn-sm review-expand-btn"
                        data-action="toggle-review-detail"
                        data-review-id={r.id}
                        aria-expanded={isExpanded}
                        aria-controls={`review-detail-${r.id}`}
                        aria-label={`${isExpanded ? 'Collapse' : 'Expand'} details for ${label}`}
                        onClick={() => onToggleExpand?.(r.id)}
                      >
                        {isExpanded ? '▾' : '▸'}
                      </button>
                    </td>
                  )}
                  <td>
                    {prHref ? (
                      <a className="pr-link ref-link mono" href={prHref} target="_blank" rel="noreferrer noopener">{label}</a>
                    ) : (
                      <span className="ref-text mono">{label}</span>
                    )}
                    <Sub>{r.pr_title}</Sub>
                  </td>
                  <td className="mono">
                    <div>{(r.head_sha || '').slice(0, 8) || '—'}</div>
                    {SAFE_TRACE_ID.test(trace) && (
                      <Link
                        className="trace-link repos-subline"
                        view="telemetry"
                        to={{ subview: 'traces', params: { trace_id: trace } }}
                      >
                        {`Trace ${trace.slice(0, 8)}`}
                      </Link>
                    )}
                  </td>
                  <td><span className="badge">{r.mode || '—'}</span></td>
                  <td>
                    <span className={`badge badge-${reviewStatusTone(r.status)}`}>{r.status || 'unknown'}</span>
                    {r.error && <div className="repos-err-text repos-subline">{r.error}</div>}
                  </td>
                  <td className="num tabular">
                    {r.findings_count || 0}
                    <Sub>{counted([r.inline_count, (n) => `${n} inline`], [r.removed_count, (n) => `-${n} removed`])}</Sub>
                  </td>
                  <td>
                    <div className="mono repos-subline">{[r.runner || '—', r.provider].filter(Boolean).join(' / ')}</div>
                    <Sub more="mono">{[r.model, r.effort].filter(Boolean).join(' · ')}</Sub>
                    <Sub>{workSummary(r.turns, r.tool_calls, r.followup_rounds)}</Sub>
                  </td>
                  <td className="num tabular">
                    <div>{tokens > 0 ? `${fmtTokens(tokens)} tok` : '—'}</div>
                    <Sub>{extraTokens(r.cache_read_tokens, r.reasoning_tokens)}</Sub>
                    <Sub>{r.duration_ms ? fmtDur(r.duration_ms) : '—'}</Sub>
                  </td>
                  <td className="muted">{relTime(r.updated_at_iso || r.updated_at)}</td>
                </tr>
                {isExpanded && (
                  <tr className="review-detail-row" data-detail-for={r.id}>
                    <td colSpan={colCount}>
                      <ReviewDetail
                        review={r}
                        admin={admin}
                        retrying={retryingId === r.id}
                        retryDisabled={retryBusy || Boolean(retryingId)}
                        onRetry={onRetry}
                        checkHeadEntry={checkHeadByKey?.[checkHeadKey(r.repo, r.pr_number)]}
                        checkHeadBusy={Boolean(checkHeadBusyKey)}
                        onCheckHead={onCheckHead}
                        onQueueHead={onQueueHead}
                        onQueueHeadMoveTop={onQueueHeadMoveTop}
                      />
                    </td>
                  </tr>
                )}
              </Fragment>
            );
          })}
        </tbody>
      </table>
    </TableArea>
  );
}

export function ReviewPager({
  offset,
  limit,
  total,
  label,
  hasMore,
  disabled = false,
  onPage,
  onLimit,
}: {
  offset: number;
  limit: number;
  total: number;
  label: string;
  hasMore: boolean;
  disabled?: boolean;
  onPage: (nextOffset: number) => void;
  onLimit: (nextLimit: number) => void;
}) {
  const canPrev = offset > 0;
  return (
    <div className="pagination-bar reviews-pager" aria-label="Review history pagination">
      <div className="reviews-pager-info">
        <span className="muted tabular" data-review-range="">{label}</span>
        {total > 0 && (
          <label className="reviews-pager-size">
            <span className="muted">Per page</span>
            <select
              id="reviewsPageSize"
              aria-label="Reviews per page"
              value={String(limit)}
              disabled={disabled}
              onChange={(ev) => onLimit(Number(ev.target.value))}
            >
              {REVIEW_PAGE_SIZES.map((size) => (
                <option key={size} value={size}>{size}</option>
              ))}
            </select>
          </label>
        )}
      </div>
      <div className="form-row">
        <button
          type="button"
          className="btn btn-ghost btn-sm"
          data-action="reviews-prev"
          disabled={disabled || !canPrev}
          onClick={() => onPage(Math.max(0, offset - limit))}
        >
          Prev
        </button>
        <button
          type="button"
          className="btn btn-ghost btn-sm"
          data-action="reviews-next"
          disabled={disabled || !hasMore}
          onClick={() => onPage(offset + limit)}
        >
          Next
        </button>
      </div>
    </div>
  );
}
