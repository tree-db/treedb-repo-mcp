// Collapsible Active & Queued panel for Auto Reviews.
import { fmtDur, fmtLocalTime, relTime } from '../../shared/format';
import { TableArea } from '../../shared/parts';
import { ADMIN_DISABLED_TIP, pullRequest } from '../../rules/repos-rules';
import {
  type AutoReviewsResponse,
  extractQueueCounts,
  findLongWaitQueueItems,
  formatHealthWait,
  formatLowSlots,
  formatQueueEta,
  formatWaitAge,
  formatWaitReason,
  isDeferredQueueItem,
  isLowPendingCapReached,
  priorityTone,
  type QueueItem,
  type QueueSnapshotResponse,
  REVIEW_PRIORITIES,
  type ReviewPriority,
  safeHttpUrl,
} from '../../rules/review-rules';

export interface ActiveQueuePanelProps {
  open: boolean;
  onToggleOpen: () => void;
  snapshot: QueueSnapshotResponse | null;
  summary?: AutoReviewsResponse;
  loading: boolean;
  error: string;
  admin: boolean;
  busyActionId?: string;
  autoRefresh: boolean;
  onToggleAutoRefresh: (next: boolean) => void;
  onRefresh: () => void;
  onMoveTop: (item: QueueItem) => void;
  onSetPriority: (item: QueueItem, priority: ReviewPriority) => void;
  onCancel: (item: QueueItem) => void;
  onPause: () => void;
  onResume: () => void;
}

function badgeClass(tone: string): string {
  return tone && tone !== 'neutral' ? `badge badge-${tone}` : 'badge';
}

function normalizePriority(raw?: string): ReviewPriority {
  const low = String(raw || '').trim().toLowerCase();
  if (low === 'high' || low === 'low') return low;
  return 'normal';
}

export function ActiveQueuePanel({
  open,
  onToggleOpen,
  snapshot,
  summary,
  loading,
  error,
  admin,
  busyActionId = '',
  autoRefresh,
  onToggleAutoRefresh,
  onRefresh,
  onMoveTop,
  onSetPriority,
  onCancel,
  onPause,
  onResume,
}: ActiveQueuePanelProps) {
  const running = snapshot?.running || [];
  const queued = snapshot?.queued || [];
  const parked = snapshot?.parked || [];
  const indeterminate = snapshot?.indeterminate || [];
  const counts = snapshot?.counts;
  const fallbackCounts = extractQueueCounts(summary);
  const runningCount = snapshot
    ? (typeof snapshot.running_count === 'number' ? snapshot.running_count : running.length)
    : (summary?.counts?.running ?? 0);
  const queuedTotal = snapshot
    ? (typeof counts?.queued_total === 'number' ? counts.queued_total : queued.length)
    : fallbackCounts.total;
  const qHigh = snapshot ? (counts?.queued_high ?? 0) : fallbackCounts.high;
  const qNormal = snapshot ? (counts?.queued_normal ?? 0) : fallbackCounts.normal;
  const qLow = snapshot ? (counts?.queued_low ?? 0) : fallbackCounts.low;
  const deferredCount = snapshot ? (counts?.deferred_count ?? 0) : fallbackCounts.deferred;
  const parkedCount = snapshot
    ? (counts?.parked_count ?? (snapshot.parked?.length || 0))
    : (summary?.parked_count ?? 0);
  const indeterminateCount = snapshot
    ? (counts?.indeterminate_count ?? (snapshot.indeterminate?.length || 0))
    : (summary?.indeterminate_count ?? 0);
  const paused = snapshot ? Boolean(snapshot.paused) : Boolean(summary?.queue_paused || summary?.paused);
  const quotaPaused = snapshot ? Boolean(snapshot.quota_paused) : Boolean(summary?.quota_paused);
  const runningLow = snapshot ? snapshot.running_low : summary?.running_low;
  const lowMaxConc = snapshot ? snapshot.low_max_concurrency : summary?.low_priority_max_concurrency;
  const lowSlotsText = formatLowSlots(runningLow, lowMaxConc);
  const runningLabel = typeof snapshot?.max_concurrency === 'number' && snapshot.max_concurrency > 0
    ? `running: ${runningCount}/${snapshot.max_concurrency}`
    : `running: ${runningCount}`;
  const effQueueCap = snapshot ? snapshot.queue_cap : summary?.queue_cap;
  const queuedLabel = typeof effQueueCap === 'number' && effQueueCap > 0
    ? `queued: ${queuedTotal}/${effQueueCap}`
    : `queued: ${queuedTotal}`;
  const cooldownRaw = snapshot ? snapshot.quota_cooldown_until : summary?.quota_cooldown_until;
  const cooldownLabel = cooldownRaw
    ? `until ${fmtLocalTime(cooldownRaw) || String(cooldownRaw)}`
    : '';
  const anyBusy = Boolean(busyActionId);
  const lowCapReached = isLowPendingCapReached(snapshot);
  const lowCap = snapshot?.low_pending_cap ?? 0;
  const longWaitItems = findLongWaitQueueItems(queued);
  const longestWait = longWaitItems.length > 0
    ? [...longWaitItems].sort((a, b) => (b.wait_ms || 0) - (a.wait_ms || 0))[0]
    : null;
  const runningLowVal = runningLow ?? 0;
  const lowMaxVal = lowMaxConc ?? 0;
  const activeSlotsText = typeof snapshot?.max_concurrency === 'number' && snapshot.max_concurrency > 0
    ? `${runningCount} / ${snapshot.max_concurrency}`
    : String(runningCount);
  const lowHealthText = lowMaxVal > 0
    ? `low: ${runningLowVal} / ${lowMaxVal}${runningLowVal > lowMaxVal ? ' pinned' : ''}`
    : '';
  const completedPerHrText = typeof snapshot?.completed_per_hour === 'number' && Number.isFinite(snapshot.completed_per_hour)
    ? String(snapshot.completed_per_hour)
    : '—';

  return (
    <section className="reviews-queue-panel" id="reviewsQueuePanel" aria-label="Active and queued reviews">
      <div className="reviews-queue-head">
        <button
          type="button"
          className="reviews-queue-toggle"
          data-action="toggle-queue-panel"
          aria-expanded={open}
          aria-controls="reviewsQueueBody"
          onClick={onToggleOpen}
        >
          <span className="reviews-queue-caret" aria-hidden="true">{open ? '▾' : '▸'}</span>
          <strong className="reviews-queue-title">Active &amp; Queued</strong>
          <span className="badge badge-info tabular">{runningLabel}</span>
          <span className="badge tabular">{queuedLabel}</span>
          <span className="badge tabular" data-queue-tiers="">{`H ${qHigh} / N ${qNormal} / L ${qLow}`}</span>
          {lowSlotsText && (
            <span className={(runningLow || 0) > (lowMaxConc || 0) ? 'badge badge-warn tabular' : 'badge tabular'}>
              {lowSlotsText}
            </span>
          )}
          {paused && <span className="badge badge-warn">Queue paused</span>}
          {snapshot?.pause_sync_indeterminate && <span className="badge badge-warn">Pause sync pending</span>}
          {quotaPaused && <span className="badge badge-warn">Quota paused</span>}
          {parkedCount > 0 && <span className="badge badge-warn tabular">{`parked: ${parkedCount}`}</span>}
          {indeterminateCount > 0 && <span className="badge badge-warn tabular">{`sync pending: ${indeterminateCount}`}</span>}
        </button>

        <div className="form-row reviews-queue-controls">
          <label className="repos-check-label reviews-queue-autorefresh">
            <input
              id="reviewsQueueAutoRefresh"
              type="checkbox"
              checked={autoRefresh}
              onChange={(ev) => onToggleAutoRefresh(ev.target.checked)}
            />
            <span>Auto-refresh (5s)</span>
          </label>
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            data-action="refresh-queue"
            disabled={loading}
            onClick={onRefresh}
          >
            Refresh Queue
          </button>
          {paused ? (
            <button
              type="button"
              className="btn btn-primary btn-sm"
              data-action="resume-queue"
              disabled={!admin || anyBusy}
              title={admin ? 'Resume dispatching queued reviews' : ADMIN_DISABLED_TIP}
              onClick={onResume}
            >
              Resume Queue
            </button>
          ) : (
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              data-action="pause-queue"
              disabled={!admin || anyBusy}
              title={admin ? 'Pause dispatching new queued reviews' : ADMIN_DISABLED_TIP}
              onClick={onPause}
            >
              Pause Queue
            </button>
          )}
        </div>
      </div>

      <div className="reviews-queue-body" id="reviewsQueueBody" hidden={!open}>
        {paused && (
          <div className="repos-hint-banner reviews-queue-paused-banner" role="status">
            <span>
              <strong>Queue paused.</strong> Pending PR reviews remain queued until resumed.
            </span>
            <button
              type="button"
              className="btn btn-primary btn-sm"
              data-action="resume-queue-inline"
              disabled={!admin || anyBusy}
              title={admin ? 'Resume dispatching queued reviews' : ADMIN_DISABLED_TIP}
              onClick={onResume}
            >
              Resume Queue
            </button>
          </div>
        )}

        {quotaPaused && (
          <div className="repos-hint-banner reviews-quota-banner" role="status">
            <span>
              <strong>Quota paused.</strong>{' '}
              {cooldownLabel ? `Cooling down ${cooldownLabel}.` : 'Waiting for quota cooldown to clear.'}
              {snapshot?.last_quota_error ? ` ${snapshot.last_quota_error}` : ''}
            </span>
          </div>
        )}

        {error && (
          <div className="repos-inline-error" role="alert">
            <span>{error}</span>
            <button type="button" className="btn btn-ghost btn-sm" onClick={onRefresh}>Retry</button>
          </div>
        )}

        {loading && !snapshot && (
          <div className="muted reviews-queue-empty">Loading queue snapshot…</div>
        )}

        {snapshot && (
          <>
            <div className="reviews-queue-health" data-queue-health="" role="region" aria-label="Queue health metrics">
              <div className="reviews-health-item">
                <span className="reviews-health-label">Wait p50 / p95</span>
                <strong className="reviews-health-val tabular mono">
                  {`${formatHealthWait(snapshot.wait_p50_ms, snapshot.wait_sample_count)} / ${formatHealthWait(snapshot.wait_p95_ms, snapshot.wait_sample_count)}`}
                </strong>
              </div>
              <div className="reviews-health-item">
                <span className="reviews-health-label">Completed/hr</span>
                <strong className="reviews-health-val tabular mono">{completedPerHrText}</strong>
              </div>
              <div className="reviews-health-item">
                <span className="reviews-health-label">Active slots</span>
                <strong className="reviews-health-val tabular mono">
                  {activeSlotsText}
                  {lowHealthText && (
                    <span className={runningLowVal > lowMaxVal ? 'reviews-health-sub is-warn' : 'reviews-health-sub'}>
                      {` (${lowHealthText})`}
                    </span>
                  )}
                </strong>
              </div>
            </div>

            {lowCapReached && (
              <div className="repos-hint-banner reviews-queue-warning-banner" role="status" data-queue-warning="low-cap">
                <span>
                  <strong>Low-priority queue at capacity ({qLow}/{lowCap}).</strong>{' '}
                  Excess low-priority submissions may return 429 queue_full while high and normal tiers retain reserved headroom.
                </span>
              </div>
            )}

            {longestWait && (
              <div className="repos-hint-banner reviews-queue-warning-banner" role="status" data-queue-warning="long-wait">
                <span>
                  <strong>Long wait detected.</strong>{' '}
                  {`${longestWait.repo}#${longestWait.pr_number} (${normalizePriority(longestWait.priority)}) waiting ${formatWaitAge(longestWait.wait_ms)}`}
                  {longWaitItems.length > 1 ? ` (+${longWaitItems.length - 1} more)` : ''}.
                </span>
                <button
                  type="button"
                  className="btn btn-ghost btn-sm"
                  data-action="long-wait-move-top"
                  data-queue-id={longestWait.id}
                  disabled={!admin || anyBusy || isDeferredQueueItem(longestWait) || (longestWait.position === 1 && Boolean(longestWait.pinned_top))}
                  title={admin ? (isDeferredQueueItem(longestWait) ? 'Retry-backoff entries cannot be moved to top' : `Move ${longestWait.repo}#${longestWait.pr_number} to top of queue`) : ADMIN_DISABLED_TIP}
                  onClick={() => onMoveTop(longestWait)}
                >
                  Move to Top
                </button>
              </div>
            )}

            <div className="reviews-queue-section" data-queue-section="running">
              <div className="reviews-queue-subhead">
                <h3 className="reviews-queue-subtitle">Running</h3>
                <span className="badge tabular">{running.length}</span>
              </div>
              {running.length === 0 ? (
                <p className="muted reviews-queue-empty">No reviews currently running.</p>
              ) : (
                <TableArea label="Running auto-reviews" className="reviews-queue-table-wrap">
                  <table className="data-table reviews-queue-table" data-queue-running-table="">
                    <thead>
                      <tr>
                        <th scope="col">Repo / PR</th>
                        <th scope="col">Head SHA</th>
                        <th scope="col">Priority</th>
                        <th scope="col">Mode</th>
                        <th scope="col">Runner / Model</th>
                        <th scope="col" className="num">Elapsed</th>
                      </tr>
                    </thead>
                    <tbody>
                      {running.map((item) => {
                        const { label, href } = pullRequest(item.repo, item.pr_number);
                        const prHref = safeHttpUrl(item.pr_url) || href;
                        const pri = normalizePriority(item.priority);
                        const elapsed = typeof item.elapsed_ms === 'number' && item.elapsed_ms > 0
                          ? fmtDur(item.elapsed_ms)
                          : (item.started_at ? relTime(item.started_at) : '—');
                        return (
                          <tr key={item.id} data-running-id={item.id}>
                            <td>
                              {prHref ? (
                                <a className="pr-link ref-link mono" href={prHref} target="_blank" rel="noreferrer noopener">{label}</a>
                              ) : (
                                <span className="ref-text mono">{label}</span>
                              )}
                              {item.pr_title && <div className="muted repos-subline">{item.pr_title}</div>}
                            </td>
                            <td className="mono">{(item.head_sha || '').slice(0, 8) || '—'}</td>
                            <td>
                              <div className="reviews-badge-group">
                                <span className={badgeClass(priorityTone(pri))}>{pri}</span>
                                {item.pinned_top && <span className="badge badge-warn">pinned</span>}
                              </div>
                            </td>
                            <td><span className="badge">{item.mode || '—'}</span></td>
                            <td className="mono">{item.runner_model || '—'}</td>
                            <td className="num tabular muted">{elapsed}</td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </TableArea>
              )}
            </div>

            <div className="reviews-queue-section" data-queue-section="queued">
              <div className="reviews-queue-subhead">
                <h3 className="reviews-queue-subtitle">Queued</h3>
                <span className="badge tabular">{queued.length}</span>
                {deferredCount > 0 && <span className="badge badge-warn tabular">{`deferred: ${deferredCount}`}</span>}
              </div>
              {queued.length === 0 ? (
                <p className="muted reviews-queue-empty">Queue is empty.</p>
              ) : (
                <TableArea label="Queued auto-reviews" className="reviews-queue-table-wrap">
                  <table className="data-table reviews-queue-table" data-queue-queued-table="">
                    <thead>
                      <tr>
                        <th scope="col">Pos</th>
                        <th scope="col">Repo / PR</th>
                        <th scope="col">Head SHA</th>
                        <th scope="col">Priority</th>
                        <th scope="col">Source</th>
                        <th scope="col" className="num">Wait / ETA</th>
                        <th scope="col">Reason</th>
                        <th scope="col">Actions</th>
                      </tr>
                    </thead>
                    <tbody>
                      {queued.map((item) => {
                        const { label, href } = pullRequest(item.repo, item.pr_number);
                        const prHref = safeHttpUrl(item.pr_url) || href;
                        const pri = normalizePriority(item.priority);
                        const isTopPinned = item.position === 1 && Boolean(item.pinned_top);
                        const isDeferredRetry = isDeferredQueueItem(item);
                        const reasonText = formatWaitReason(item.wait_reason);
                        const deferredText = item.deferred_until
                          ? `after ${fmtLocalTime(item.deferred_until) || String(item.deferred_until)}`
                          : '';
                        return (
                          <tr key={item.id} data-queue-id={item.id}>
                            <td className="tabular mono">
                              <div className="reviews-badge-group">
                                <strong>{`#${item.position}`}</strong>
                                {item.pinned_top && <span className="badge badge-warn">Pinned</span>}
                              </div>
                            </td>
                            <td>
                              {prHref ? (
                                <a className="pr-link ref-link mono" href={prHref} target="_blank" rel="noreferrer noopener">{label}</a>
                              ) : (
                                <span className="ref-text mono">{label}</span>
                              )}
                              {item.pr_title && <div className="muted repos-subline">{item.pr_title}</div>}
                              {item.pr_author && <div className="muted repos-subline">{`@${item.pr_author}`}</div>}
                            </td>
                            <td className="mono">{(item.head_sha || '').slice(0, 8) || '—'}</td>
                            <td>
                              <div className="reviews-badge-group">
                                <span className={badgeClass(priorityTone(pri))}>{pri}</span>
                                {item.priority_override && <span className="badge">override</span>}
                              </div>
                            </td>
                            <td>
                              <span className="badge">{item.source || '—'}</span>
                            </td>
                            <td className="num tabular">
                              <div>{formatWaitAge(item.wait_ms)}</div>
                              <div className="muted repos-subline">{`ETA ${formatQueueEta(item.eta_ms)}`}</div>
                            </td>
                            <td>
                              {reasonText ? (
                                <span className="badge badge-info reviews-wait-pill">{reasonText}</span>
                              ) : (
                                <span className="muted">—</span>
                              )}
                              {deferredText && <div className="muted repos-subline">{deferredText}</div>}
                            </td>
                            <td>
                              <div className="reviews-queue-row-actions">
                                <button
                                  type="button"
                                  className="btn btn-ghost btn-sm"
                                  data-action="queue-move-top"
                                  data-queue-id={item.id}
                                  disabled={!admin || anyBusy || isTopPinned || isDeferredRetry}
                                  title={!admin ? ADMIN_DISABLED_TIP : (isDeferredRetry ? 'Retry-backoff entries cannot be moved to top' : (isTopPinned ? 'Already pinned at #1' : `Move ${label} to top of queue`))}
                                  onClick={() => onMoveTop(item)}
                                >
                                  Move to Top
                                </button>
                                <select
                                  className="reviews-priority-select"
                                  data-action="queue-priority"
                                  data-queue-id={item.id}
                                  aria-label={`Priority for ${label}`}
                                  value={pri}
                                  disabled={!admin || anyBusy || isDeferredRetry}
                                  title={!admin ? ADMIN_DISABLED_TIP : (isDeferredRetry ? 'Retry-backoff entries cannot be reprioritized' : `Set priority for ${label}`)}
                                  onChange={(ev) => onSetPriority(item, ev.target.value as ReviewPriority)}
                                >
                                  {REVIEW_PRIORITIES.map((p) => (
                                    <option key={p} value={p}>{p}</option>
                                  ))}
                                </select>
                                <button
                                  type="button"
                                  className="btn btn-ghost btn-sm"
                                  data-action="queue-cancel"
                                  data-queue-id={item.id}
                                  disabled={!admin || anyBusy}
                                  title={admin ? `Cancel queued review for ${label}` : ADMIN_DISABLED_TIP}
                                  onClick={() => onCancel(item)}
                                >
                                  Cancel
                                </button>
                              </div>
                            </td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </TableArea>
              )}
            </div>

            {(parked.length > 0 || indeterminate.length > 0) && (
              <div className="reviews-queue-section" data-queue-section="attention">
                <div className="reviews-queue-subhead">
                  <h3 className="reviews-queue-subtitle">Parked &amp; Sync Pending</h3>
                  <span className="badge badge-warn tabular">{parked.length + indeterminate.length}</span>
                </div>
                <TableArea label="Parked and sync-pending auto-reviews" className="reviews-queue-table-wrap">
                  <table className="data-table reviews-queue-table" data-queue-attention-table="">
                    <thead>
                      <tr>
                        <th scope="col">State</th>
                        <th scope="col">Repo / PR</th>
                        <th scope="col">Head SHA</th>
                        <th scope="col">Reason</th>
                        <th scope="col">Actions</th>
                      </tr>
                    </thead>
                    <tbody>
                      {[
                        ...parked.map((item) => ({ item, kind: 'parked' as const })),
                        ...indeterminate.map((item) => ({ item, kind: 'indeterminate' as const })),
                      ].map(({ item, kind }) => {
                        const { label, href } = pullRequest(item.repo, item.pr_number);
                        const prHref = safeHttpUrl(item.pr_url) || href;
                        const reasonText = formatWaitReason(item.wait_reason) || (kind === 'parked' ? 'credentials blocked' : 'sync indeterminate');
                        return (
                          <tr key={`${kind}:${item.id}`} data-queue-attention-id={item.id}>
                            <td>
                              <span className="badge badge-warn">{kind === 'parked' ? 'Parked' : 'Sync pending'}</span>
                            </td>
                            <td>
                              {prHref ? (
                                <a className="pr-link ref-link mono" href={prHref} target="_blank" rel="noreferrer noopener">{label}</a>
                              ) : (
                                <span className="ref-text mono">{label}</span>
                              )}
                            </td>
                            <td className="mono">{(item.head_sha || '').slice(0, 8) || '—'}</td>
                            <td><span className="badge badge-info reviews-wait-pill">{reasonText}</span></td>
                            <td>
                              <button
                                type="button"
                                className="btn btn-ghost btn-sm"
                                data-action="queue-cancel"
                                data-queue-id={item.id}
                                disabled={!admin || anyBusy || kind !== 'parked'}
                                title={!admin
                                  ? ADMIN_DISABLED_TIP
                                  : (kind === 'parked' ? `Cancel parked review for ${label}` : 'Sync-indeterminate entries require reconciliation')}
                                onClick={() => onCancel(item)}
                              >
                                Cancel
                              </button>
                            </td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </TableArea>
              </div>
            )}
          </>
        )}
      </div>
    </section>
  );
}
