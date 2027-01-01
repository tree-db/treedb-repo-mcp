// Shared types, constants, and pure helpers for Auto Reviews.
export const SAFE_TRACE_ID = /^[0-9a-f]{16,64}$/i;

export const REVIEW_STATUSES = ['running', 'completed', 'shadow', 'dry_run', 'skipped', 'skipped_already_posted', 'failed'] as const;
export type ReviewStatus = (typeof REVIEW_STATUSES)[number];

export const REVIEW_PRIORITIES = ['high', 'normal', 'low'] as const;
export type ReviewPriority = (typeof REVIEW_PRIORITIES)[number];

export interface RunningItem {
  id: string;
  repo: string;
  pr_number: number;
  head_sha?: string;
  pr_title?: string;
  pr_url?: string;
  mode?: string;
  priority?: ReviewPriority | string;
  pinned_top?: boolean;
  runner_model?: string;
  started_at?: string | number;
  elapsed_ms?: number;
  sync_indeterminate?: boolean;
}

export interface QueueItem {
  id: string;
  repo: string;
  pr_number: number;
  head_sha?: string;
  pr_title?: string;
  pr_author?: string;
  pr_url?: string;
  position: number;
  wait_ms?: number;
  eta_ms?: number;
  wait_reason?: string;
  source?: string;
  priority?: ReviewPriority | string;
  priority_override?: boolean;
  pinned_top?: boolean;
  pin_seq?: number;
  enqueue_seq?: number;
  mode?: string;
  force?: boolean;
  force_retry?: boolean;
  deferred_until?: string | number;
  enqueued_at?: string | number;
  sync_indeterminate?: boolean;
}

export interface QueueCounts {
  queued_total?: number;
  queued_pinned?: number;
  queued_high?: number;
  queued_normal?: number;
  queued_low?: number;
  deferred_count?: number;
  deferred_omitted_count?: number;
  deferred_truncated?: boolean;
  parked_count?: number;
  indeterminate_count?: number;
}

export interface QueueSnapshotResponse {
  paused?: boolean;
  pause_sync_indeterminate?: boolean;
  quota_paused?: boolean;
  quota_cooldown_until?: string | number;
  last_quota_error?: string;
  max_concurrency?: number;
  low_max_concurrency?: number;
  queue_cap?: number;
  low_pending_cap?: number;
  running_count?: number;
  running_low?: number;
  wait_p50_ms?: number;
  wait_p95_ms?: number;
  wait_sample_count?: number;
  completed_per_hour?: number;
  worker_utilization?: number;
  running?: RunningItem[];
  queued?: QueueItem[];
  parked?: QueueItem[];
  indeterminate?: QueueItem[];
  counts?: QueueCounts;
}

export interface CheckHeadResponse {
  repo: string;
  pr: number;
  pr_state: 'open' | 'closed' | 'merged' | string;
  head_sha: string;
  latest_reviewed_sha?: string;
  latest_review_status?: string;
  head_status?: string;
  queued_position: number;
  running: boolean;
  up_to_date: boolean;
  deferred_retry?: boolean;
  wait_reason?: string;
  deferred_until?: string | number;
}

export const LONG_WAIT_THRESHOLD_MS = 15 * 60 * 1000;

export const REVIEW_COUNTERS: readonly [string, string, string][] = [
  ['Total', 'total', 'neutral'],
  ['Running', 'running', 'info'],
  ['Completed', 'completed', 'ok'],
  ['Shadow', 'shadow', 'warn'],
  ['Dry Run', 'dry_run', 'warn'],
  ['Skipped', 'skipped', 'neutral'],
  ['Failed', 'failed', 'danger'],
  ['Findings', 'total_findings', 'neutral'],
];

export const REVIEW_TIME_WINDOWS = [
  { value: '24h', label: '24h' },
  { value: '7d', label: '7d' },
  { value: '30d', label: '30d' },
  { value: 'all', label: 'All time' },
] as const;

export const REVIEW_PAGE_SIZES = [50, 100, 200] as const;
export const DEFAULT_REVIEW_LIMIT = 50;

export interface ReviewItem {
  id: string;
  repo: string;
  pr_number: number;
  pr_title?: string;
  pr_url?: string;
  head_sha?: string;
  trace_id?: string;
  mode?: string;
  status?: string;
  error?: string;
  summary?: string;
  findings_count?: number;
  inline_count?: number;
  removed_count?: number;
  retry_count?: number;
  retry_after?: number | string;
  next_retry_at?: number;
  next_retry_at_iso?: string;
  runner?: string;
  provider?: string;
  model?: string;
  effort?: string;
  turns?: number;
  tool_calls?: number;
  followup_rounds?: number;
  input_tokens?: number;
  output_tokens?: number;
  cache_read_tokens?: number;
  reasoning_tokens?: number;
  duration_ms?: number;
  updated_at?: number;
  updated_at_iso?: string;
}

export interface ReviewRollup {
  runner?: string;
  provider?: string;
  model?: string;
  effort?: string;
  total?: number;
  succeeded?: number;
  failed?: number;
  success_rate?: number;
  unique_prs?: number;
  findings_per_pr?: number;
  total_findings?: number;
  total_removed?: number;
  total_turns?: number;
  total_tool_calls?: number;
  total_followup_rounds?: number;
  total_input_tokens?: number;
  total_output_tokens?: number;
  total_cache_read_tokens?: number;
  total_reasoning_tokens?: number;
  avg_duration_ms?: number;
}

export interface RunnerReadiness {
  runner: string;
  binary: string;
  binary_found: boolean;
  auth_ready: boolean;
  auth_source: string;
  ready: boolean;
  hint?: string;
}

export interface AutoReviewConfigSummary {
  timeout: string;
  poll_interval: string;
  min_severity: string;
  max_concurrency: number;
  static_analysis_enabled: boolean;
  static_analysis_sandbox: string;
  org_discovery: boolean;
  github_auth_mode: string;
  webhook_configured: boolean;
  webhook_ready?: boolean;
  webhook_secret_env?: string;
  mcp_profile: string;
}

export interface AutoReviewsResponse {
  enabled?: boolean;
  running_manager?: boolean;
  paused?: boolean;
  quota_paused?: boolean;
  quota_cooldown_until?: string | number;
  mode?: string;
  allowlist?: string[];
  denylist?: string[];
  high_priority_repos?: string[];
  low_priority_repos?: string[];
  low_priority_max_concurrency?: number;
  queued_high?: number;
  queued_normal?: number;
  queued_low?: number;
  running_low?: number;
  queue_paused?: boolean;
  queued_pinned?: number;
  deferred_count?: number;
  queued_total?: number;
  queue_cap?: number;
  low_pending_cap?: number;
  parked_count?: number;
  indeterminate_count?: number;
  queue_matches?: QueueItem[];
  runner?: string;
  runner_bin?: string;
  runner_prefix_args?: string[];
  runner_args?: string[];
  runner_provider?: string;
  runner_model?: string;
  runner_effort?: string;
  webhook_secret_env?: string;
  max_followup_rounds?: number;
  skip_existing_before?: string;
  runner_readiness?: RunnerReadiness[];
  preflight_warnings?: string[];
  config_summary?: AutoReviewConfigSummary;
  counts?: Record<string, number>;
  rollups?: { by_runner_model?: ReviewRollup[] };
  rollups_available?: boolean;
  rollups_error?: string;
  items?: ReviewItem[];
  total?: number;
  offset?: number;
  limit?: number;
  has_more?: boolean;
}

export interface ReviewFilter {
  repo: string;
  status: string;
  q?: string;
  since?: string;
  runner?: string;
  model?: string;
  emptyModel?: boolean;
  offset?: number;
  limit?: number;
}

export interface ReviewPagination {
  total: number;
  offset: number;
  limit: number;
  hasMore: boolean;
  start: number;
  end: number;
  label: string;
}

export function safeHttpUrl(raw: unknown): string {
  const s = String(raw || '').trim();
  if (!s) return '';
  try {
    const parsed = new URL(s);
    if (parsed.protocol === 'https:' || parsed.protocol === 'http:') return parsed.href;
  } catch {
    return '';
  }
  return '';
}

export function reviewStatusTone(status: unknown): string {
  const s = String(status || '').toLowerCase();
  if (s === 'completed') return 'ok';
  if (s === 'running' || s === 'queued' || s === 'already_queued') return 'info';
  if (s === 'shadow' || s === 'dry_run') return 'warn';
  if (s === 'failed' || s === 'error') return 'danger';
  return 'neutral';
}

export function filterReviews(items: any[], search: unknown): any[] {
  const q = String(search || '').trim().toLowerCase();
  if (!q) return items;
  // Match each field individually to stay identical to autoreview.Store.matches.
  return items.filter((r) => [
    r.repo,
    r.pr_number ? String(r.pr_number) : '',
    r.pr_number ? `#${r.pr_number}` : '',
    r.pr_title,
    r.head_sha,
    r.base_sha,
    r.mode,
    r.status,
    r.runner,
    r.provider,
    r.model,
    r.effort,
    r.trace_id,
    r.error,
    r.summary,
  ].some((v) => v && String(v).toLowerCase().includes(q)));
}

export function normalizeReviewLimit(raw: unknown): number {
  const n = Number(raw);
  if ((REVIEW_PAGE_SIZES as readonly number[]).includes(n)) return n;
  return DEFAULT_REVIEW_LIMIT;
}

export function normalizeReviewOffset(raw: unknown): number {
  const n = Number(raw);
  if (!Number.isFinite(n) || n < 0) return 0;
  return Math.floor(n);
}

export function normalizeReviewSince(raw: unknown): string {
  const s = String(raw || '').trim().toLowerCase();
  if (s === '24h' || s === '7d' || s === '30d' || s === 'all') return s;
  return 'all';
}

export function resolveReviewSearchFilter(
  rawRepo?: string,
  rawQ?: string,
): { repo: string; pr?: number; q: string; repoConflict: boolean } {
  const repo = String(rawRepo || '').trim();
  const q = String(rawQ || '').trim();
  const parsed = parsePRSearchQuery(q);
  if (!parsed?.repo) {
    return { repo, q, repoConflict: false };
  }
  if (repo && repo.toLowerCase() !== parsed.repo.toLowerCase()) {
    return { repo, pr: parsed.pr, q: `${parsed.repo}#${parsed.pr}`, repoConflict: true };
  }
  return { repo: repo || parsed.repo, pr: parsed.pr, q: '', repoConflict: false };
}

export function buildAutoReviewsPath(filter: Partial<ReviewFilter>): string {
  const limit = normalizeReviewLimit(filter.limit);
  const offset = normalizeReviewOffset(filter.offset);
  const query = new URLSearchParams({ limit: String(limit) });
  if (offset > 0) query.set('offset', String(offset));
  const resolved = resolveReviewSearchFilter(filter.repo, filter.q);
  if (resolved.repo) query.set('repo', resolved.repo);
  if (typeof resolved.pr === 'number' && resolved.pr > 0) query.set('pr', String(resolved.pr));
  if (filter.status?.trim()) query.set('status', filter.status.trim());
  if (resolved.q) query.set('q', resolved.q);
  const since = filter.since?.trim().toLowerCase();
  if (since && since !== 'all') query.set('since', since);
  if (filter.runner?.trim()) query.set('runner', filter.runner.trim());
  const model = filter.model?.trim();
  if (model) query.set('model', model);
  else if (filter.emptyModel) query.set('empty_model', '1');
  return `/api/auto-reviews?${query}`;
}

export function reviewRunnerModelKey(runner?: string, model?: string, emptyModel = false): string {
  const r = String(runner || '').trim();
  const m = String(model || '').trim();
  if (m) return `${r}::${m}`;
  if (emptyModel) return `${r}::`;
  if (r) return r;
  return '';
}

export function parseRunnerModelKey(key: string): { runner: string; model: string; emptyModel: boolean } {
  const raw = String(key || '').trim();
  if (!raw) return { runner: '', model: '', emptyModel: false };
  const idx = raw.indexOf('::');
  if (idx < 0) return { runner: raw, model: '', emptyModel: false };
  const runner = raw.slice(0, idx).trim();
  const model = raw.slice(idx + 2).trim();
  return { runner, model, emptyModel: !model };
}

export interface RunnerModelOption {
  value: string;
  runner: string;
  model: string;
  emptyModel: boolean;
  label: string;
}

export function reviewRunnerModelOptions(
  rollups: ReviewRollup[] | undefined,
  current?: { runner?: string; model?: string; emptyModel?: boolean },
): RunnerModelOption[] {
  const seen = new Set<string>();
  const out: RunnerModelOption[] = [];
  const add = (runner?: string, model?: string, emptyModel = false) => {
    const r = String(runner || '').trim();
    const m = String(model || '').trim();
    const isEmptyModel = !m && emptyModel;
    const value = reviewRunnerModelKey(r, m, isEmptyModel);
    if (!value || seen.has(value)) return;
    seen.add(value);
    let label: string;
    if (m) label = `${r || '—'} / ${m}`;
    else if (isEmptyModel) label = r ? `${r} / (no model)` : 'All runners / (no model)';
    else label = `${r} (all models)`;
    out.push({ value, runner: r, model: m, emptyModel: isEmptyModel, label });
  };
  let hasBlankModel = false;
  for (const g of rollups || []) {
    const hasModel = Boolean(String(g.model || '').trim());
    if (!hasModel) hasBlankModel = true;
    add(g.runner, g.model, !hasModel);
  }
  for (const g of rollups || []) {
    const r = String(g.runner || '').trim();
    if (r) add(r, '', false);
  }
  if (hasBlankModel) add('', '', true);
  if (current?.runner?.trim() || current?.model?.trim() || current?.emptyModel) {
    add(current.runner, current.model, Boolean(current.emptyModel));
  }
  return out;
}

export function describeAutoReviewRunResult(
  answer: {
    id?: string;
    queue_id?: string;
    status?: string;
    repo?: string;
    pr?: number;
    mode?: string;
    position?: number;
    priority?: string;
    pinned_top?: boolean;
    wait_reason?: string;
  } | null | undefined,
  fallbackRepo: string,
  fallbackPR: number,
  fallbackMode = '',
  isRetry = false,
): { tone: 'ok' | 'warn'; text: string; resetForm: boolean } {
  const status = String(answer?.status || '').trim().toLowerCase();
  const what = `${answer?.repo || fallbackRepo}#${answer?.pr || fallbackPR} (${answer?.mode || fallbackMode || 'default'})`;
  const pos = typeof answer?.position === 'number' && Number.isFinite(answer.position) && answer.position > 0
    ? Math.floor(answer.position)
    : 0;
  const details = [
    answer?.priority ? String(answer.priority).trim().toLowerCase() : '',
    answer?.pinned_top ? 'pinned' : '',
    formatWaitReason(answer?.wait_reason),
  ].filter(Boolean);
  const queueSuffix = `${pos > 0 ? ` at #${pos}` : ''}${details.length > 0 ? ` (${details.join(', ')})` : ''}`;
  if (!status || status === 'queued' || status === 'started') {
    return {
      tone: 'ok',
      text: isRetry
        ? `Review re-run queued (${status || 'queued'}) for ${what}${queueSuffix}.`
        : `Review queued (${status || 'queued'}) for ${what}${queueSuffix}.`,
      resetForm: true,
    };
  }
  if (status === 'already_queued') {
    return { tone: 'ok', text: `Review already queued for ${what}${queueSuffix}.`, resetForm: true };
  }
  return {
    tone: 'warn',
    text: `Existing review returned (${status}) for ${what}; no new run was queued.`,
    resetForm: false,
  };
}

const WAIT_REASON_LABELS: Record<string, string> = {
  concurrency_cap: 'concurrency cap',
  'concurrency cap': 'concurrency cap',
  low_priority_cap: 'low-priority cap',
  'low-priority cap': 'low-priority cap',
  low_cap: 'low-priority cap',
  quota_cooldown: 'quota cooldown',
  'quota cooldown': 'quota cooldown',
  retry_backoff: 'retry backoff',
  'retry backoff': 'retry backoff',
  retry_timer_capacity: 'retry timer cap',
  store_sync_indeterminate: 'sync indeterminate',
  credentials_blocked: 'credentials blocked',
  queue_paused: 'queue paused',
  'queue paused': 'queue paused',
  paused: 'queue paused',
};

export function isDeferredQueueItem(item?: { wait_reason?: string } | null): boolean {
  const reason = String(item?.wait_reason || '').trim().toLowerCase();
  return reason === 'retry_backoff' || reason === 'retry_timer_capacity';
}

export function formatWaitReason(reason?: string): string {
  const raw = String(reason || '').trim();
  if (!raw) return '';
  const low = raw.toLowerCase();
  if (WAIT_REASON_LABELS[low]) return WAIT_REASON_LABELS[low];
  return low.replace(/_/g, ' ');
}

function formatCompactDuration(ms: number): string {
  if (ms < 1000) return '<1s';
  const totalSec = Math.round(ms / 1000);
  if (totalSec < 60) return `${totalSec}s`;
  const totalMin = Math.floor(totalSec / 60);
  const remSec = totalSec % 60;
  if (totalMin < 60) return remSec > 0 ? `${totalMin}m ${remSec}s` : `${totalMin}m`;
  const hours = Math.floor(totalMin / 60);
  const remMin = totalMin % 60;
  return remMin > 0 ? `${hours}h ${remMin}m` : `${hours}h`;
}

export function formatQueueEta(etaMs?: number): string {
  if (typeof etaMs !== 'number' || !Number.isFinite(etaMs) || etaMs <= 0) return '—';
  return `~${formatCompactDuration(etaMs)}`;
}

export function formatWaitAge(waitMs?: number): string {
  if (typeof waitMs !== 'number' || !Number.isFinite(waitMs) || waitMs < 0) return '—';
  if (waitMs === 0) return '0s';
  return formatCompactDuration(waitMs);
}

export function priorityTone(priority?: string): string {
  const p = String(priority || '').trim().toLowerCase();
  if (p === 'high') return 'warn';
  if (p === 'normal') return 'info';
  return 'neutral';
}

export function formatLowSlots(runningLow?: number, lowMax?: number): string {
  if (typeof lowMax !== 'number' || !Number.isFinite(lowMax) || lowMax <= 0) return '';
  const used = typeof runningLow === 'number' && Number.isFinite(runningLow) && runningLow > 0
    ? Math.floor(runningLow)
    : 0;
  const cap = Math.floor(lowMax);
  return used > cap ? `low slots: ${used}/${cap} (pinned)` : `low slots: ${used}/${cap}`;
}

export function extractQueueCounts(data?: AutoReviewsResponse | null): {
  total: number;
  high: number;
  normal: number;
  low: number;
  pinned: number;
  deferred: number;
} {
  const num = (v?: number) => (typeof v === 'number' && Number.isFinite(v) && v >= 0 ? Math.floor(v) : 0);
  const high = num(data?.queued_high);
  const normal = num(data?.queued_normal);
  const low = num(data?.queued_low);
  const total = typeof data?.queued_total === 'number' && Number.isFinite(data.queued_total) && data.queued_total >= 0
    ? Math.floor(data.queued_total)
    : high + normal + low;
  return {
    total,
    high,
    normal,
    low,
    pinned: num(data?.queued_pinned),
    deferred: num(data?.deferred_count),
  };
}

export function parsePRSearchQuery(raw?: string): { repo?: string; pr: number } | null {
  const s = String(raw || '').trim();
  if (!s) return null;
  const full = /^([a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+)#(\d+)$/i.exec(s);
  if (full) {
    const pr = Number(full[2]);
    if (Number.isInteger(pr) && pr > 0) return { repo: full[1], pr };
  }
  const urlMatch = /^(?:https?:\/\/[^/]+\/)?([a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+)\/pull\/(\d+)\/?$/i.exec(s);
  if (urlMatch) {
    const pr = Number(urlMatch[2]);
    if (Number.isInteger(pr) && pr > 0) return { repo: urlMatch[1], pr };
  }
  const bare = /^#?(\d+)$/.exec(s);
  if (bare) {
    const pr = Number(bare[1]);
    if (Number.isInteger(pr) && pr > 0) return { pr };
  }
  return null;
}

export function formatQueueMatchSummary(item: QueueItem): string {
  const sha = item.head_sha ? `@${item.head_sha.slice(0, 8)}` : '';
  const pos = item.position > 0 ? ` at #${item.position}` : '';
  const reason = formatWaitReason(item.wait_reason);
  const waiting = typeof item.wait_ms === 'number' && Number.isFinite(item.wait_ms) && item.wait_ms >= 0
    ? `waiting ${formatWaitAge(item.wait_ms)}`
    : '';
  const details = [
    item.pinned_top ? 'pinned' : '',
    reason,
    waiting,
  ].filter(Boolean);
  return `${item.repo}#${item.pr_number}${sha} is queued${pos}${details.length > 0 ? ` (${details.join(', ')})` : ''}`;
}

export function buildCheckHeadPath(repo: string, pr: number): string {
  const sp = new URLSearchParams({ repo: repo.trim(), pr: String(Math.floor(pr)) });
  return `/api/auto-reviews/check-head?${sp}`;
}

export function describeCheckHead(res: CheckHeadResponse): {
  tone: 'ok' | 'info' | 'warn';
  text: string;
  needsReview: boolean;
  needsRetry?: boolean;
} {
  const headShort = (res.head_sha || '').slice(0, 8) || 'unknown';
  const prevShort = (res.latest_reviewed_sha || '').slice(0, 8);
  if (res.up_to_date) {
    return { tone: 'ok', text: 'Up to date (head reviewed)', needsReview: false };
  }
  if (res.running) {
    return { tone: 'info', text: `Running for HEAD ${headShort}`, needsReview: false };
  }
  if (res.queued_position > 0) {
    return { tone: 'info', text: `Queued at #${res.queued_position} for HEAD ${headShort}`, needsReview: false };
  }
  if (res.deferred_retry) {
    const reason = formatWaitReason(res.wait_reason) || 'retry backoff';
    return { tone: 'info', text: `Retry scheduled (${reason}) for HEAD ${headShort}`, needsReview: false };
  }
  const state = String(res.pr_state || '').trim().toLowerCase();
  if (state === 'merged' || state === 'closed') {
    return { tone: 'info', text: `PR is ${state} (HEAD ${headShort})`, needsReview: false };
  }
  const headStatus = String(res.head_status || '').trim().toLowerCase();
  if (headStatus === 'failed' || headStatus === 'skipped') {
    const prevPart = prevShort ? ` (last reviewed ${prevShort})` : '';
    return {
      tone: 'warn',
      text: `HEAD ${headShort} ${headStatus}${prevPart}`,
      needsReview: false,
      needsRetry: true,
    };
  }
  const prevPart = prevShort ? ` (last reviewed ${prevShort})` : '';
  return {
    tone: 'warn',
    text: `Newer unreviewed commit ${headShort}${prevPart}`,
    needsReview: true,
  };
}

export function formatHealthWait(ms?: number, sampleCount?: number): string {
  if (typeof sampleCount !== 'number' || !Number.isFinite(sampleCount) || sampleCount <= 0) return '—';
  if (typeof ms !== 'number' || !Number.isFinite(ms) || ms < 0) return '—';
  if (ms === 0) return '0s';
  return formatCompactDuration(ms);
}

export function findLongWaitQueueItems(queued?: QueueItem[]): QueueItem[] {
  if (!Array.isArray(queued)) return [];
  return queued.filter((item) => {
    if (isDeferredQueueItem(item)) return false;
    const pri = String(item.priority || '').trim().toLowerCase();
    if (pri !== 'high' && pri !== 'normal') return false;
    return typeof item.wait_ms === 'number' && Number.isFinite(item.wait_ms) && item.wait_ms >= LONG_WAIT_THRESHOLD_MS;
  });
}

export function isLowPendingCapReached(snapshot?: QueueSnapshotResponse | null): boolean {
  const cap = snapshot?.low_pending_cap ?? 0;
  const qLow = snapshot?.counts?.queued_low ?? 0;
  return typeof cap === 'number' && Number.isFinite(cap) && cap > 0 && qLow >= cap;
}

export function isMoveTopConflict(err: unknown): boolean {
  if (!err || typeof err !== 'object') return false;
  const status = (err as { status?: unknown }).status;
  if (typeof status === 'number') return status === 409;
  const msg = String((err as { message?: unknown }).message || '').toLowerCase();
  return /\b409\b/.test(msg) || msg.includes('already running');
}

export function reviewPagination(
  data: AutoReviewsResponse,
  requestedOffset = 0,
  requestedLimit = DEFAULT_REVIEW_LIMIT,
): ReviewPagination {
  const items = Array.isArray(data.items) ? data.items : [];
  const offset = typeof data.offset === 'number' && Number.isFinite(data.offset) && data.offset >= 0
    ? Math.floor(data.offset)
    : normalizeReviewOffset(requestedOffset);
  const limit = typeof data.limit === 'number' && Number.isFinite(data.limit) && data.limit > 0
    ? Math.floor(data.limit)
    : normalizeReviewLimit(requestedLimit);
  const total = typeof data.total === 'number' && Number.isFinite(data.total) && data.total >= 0
    ? Math.floor(data.total)
    : (offset > 0 ? offset + items.length : items.length);
  const hasMore = typeof data.has_more === 'boolean'
    ? data.has_more
    : offset + items.length < total;
  const start = items.length > 0 ? offset + 1 : 0;
  const end = items.length > 0 ? offset + items.length : 0;
  const label = items.length > 0 ? `${start}–${end} of ${total}` : `0 of ${total}`;
  return { total, offset, limit, hasMore, start, end, label };
}

// Formats only values strictly above zero, joining with a middle dot.
export function counted(
  ...items: [number | undefined, (text: string) => string, ((n: number) => string)?][]
): string {
  return items
    .flatMap(([n, say, format = String]) => ((n || 0) > 0 ? [say(format(n!))] : []))
    .join(' · ');
}

export function workSummary(turns?: number, tools?: number, followups?: number): string {
  return counted(
    [turns, (n) => `${n}t`],
    [tools, (n) => `${n} tools`],
    [followups, (n) => `${n} fu`],
  );
}

export const AUTO_REVIEW_RUNNERS = [
  'codex',
  'pi',
  'claude',
  'gemini',
  'opencode',
  'agy',
  'codex-alpha',
] as const;

export const AUTO_REVIEW_MODES = ['shadow', 'comment', 'dry_run'] as const;
export const AUTO_REVIEW_EFFORTS = ['', 'low', 'medium', 'high', 'xhigh'] as const;
export const AUTO_REVIEW_SEVERITIES = ['critical', 'high', 'medium', 'low'] as const;
export const AUTO_REVIEW_FOLLOWUP_ROUNDS = [0, 1, 2] as const;
export const AUTO_REVIEW_STATIC_SANDBOXES = ['', 'none', 'bwrap'] as const;
export const AUTO_REVIEW_VERIFY_CMD = 'treedb-repo-mcp doctor';
export const AUTO_REVIEW_MAX_CONCURRENCY = 32;

const SUPPORTED_RUNNERS = new Set<string>([...AUTO_REVIEW_RUNNERS, 'command']);
const SUPPORTED_MODES = new Set<string>(AUTO_REVIEW_MODES);
const SUPPORTED_EFFORTS = new Set<string>(['', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']);
const SUPPORTED_SEVERITIES = new Set<string>(AUTO_REVIEW_SEVERITIES);
const SUPPORTED_SANDBOXES = new Set<string>(AUTO_REVIEW_STATIC_SANDBOXES);

export function isValidAutoReviewConcurrency(value: unknown): value is number {
  return (
    typeof value === 'number' &&
    Number.isInteger(value) &&
    Number.isSafeInteger(value) &&
    value >= 1 &&
    value <= AUTO_REVIEW_MAX_CONCURRENCY
  );
}

export interface AutoReviewLiveContext {
  runner?: string;
  runner_bin?: string;
  runner_prefix_args?: string[];
  runner_args?: string[];
  runner_provider?: string;
  runner_model?: string;
  runner_effort?: string;
  static_analysis_sandbox?: string;
}

export interface AutoReviewDraft {
  enabled: boolean;
  runner: string;
  runner_bin?: string;
  runner_prefix_args?: string[];
  runner_args?: string[];
  runner_provider: string;
  runner_model: string;
  runner_effort: string;
  mode: string;
  max_followup_rounds: number;
  min_severity: string;
  max_concurrency: number;
  static_analysis_enabled: boolean;
  static_analysis_sandbox?: string;
  allowlist: string[];
  denylist?: string[];
  org_discovery?: boolean;
  webhook_secret_env?: string;
}

export interface AutoReviewDraftIssue {
  field: string;
  severity: 'error' | 'warn';
  message: string;
}

export function runnerReadinessState(r: RunnerReadiness): { tone: 'ok' | 'warn' | 'danger'; label: string } {
  if (r.ready) return { tone: 'ok', label: 'Ready' };
  if (r.binary_found) return { tone: 'warn', label: 'Needs auth' };
  return { tone: 'danger', label: 'Missing binary' };
}

export function parseAllowlistInput(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of String(raw || '').split(/[\n,]/)) {
    const trimmed = part.trim();
    if (!trimmed || seen.has(trimmed)) continue;
    seen.add(trimmed);
    out.push(trimmed);
  }
  return out;
}

export function draftFromAutoReviewsResponse(data?: AutoReviewsResponse | null): AutoReviewDraft {
  const rawRunner = String(data?.runner || '').trim().toLowerCase();
  let runner = rawRunner;
  if (!runner) {
    const firstReady = (data?.runner_readiness || []).find((r) => r.ready);
    runner = firstReady?.runner || 'codex';
  }
  const explicitRunnerBin = String(data?.runner_bin || '').trim();
  const commandEntry = runner === 'command'
    ? (data?.runner_readiness || []).find((r) => r.runner === 'command')
    : undefined;
  const runnerBin = explicitRunnerBin || (commandEntry ? String(commandEntry.binary || '').trim() : '');
  const rawMode = String(data?.mode || '').trim().toLowerCase();
  const mode = SUPPORTED_MODES.has(rawMode) ? rawMode : 'shadow';
  const rawSev = String(data?.config_summary?.min_severity || '').trim().toLowerCase();
  const minSeverity = SUPPORTED_SEVERITIES.has(rawSev) ? rawSev : 'medium';
  const rawConc = data?.config_summary?.max_concurrency;
  const maxConcurrency = isValidAutoReviewConcurrency(rawConc) ? rawConc : 2;
  const rawFollowups = data?.max_followup_rounds;
  const maxFollowups = typeof rawFollowups === 'number' && Number.isInteger(rawFollowups) && rawFollowups >= 0 ? rawFollowups : 0;
  const rawSandbox = String(data?.config_summary?.static_analysis_sandbox || '').trim().toLowerCase();
  const staticAnalysisSandbox = SUPPORTED_SANDBOXES.has(rawSandbox) ? rawSandbox : '';
  const denylist = Array.isArray(data?.denylist)
    ? data!.denylist.map((s) => String(s || '').trim()).filter(Boolean)
    : undefined;
  const webhookSecretEnv = String(data?.webhook_secret_env || data?.config_summary?.webhook_secret_env || '').trim();
  const prefixArgs = Array.isArray(data?.runner_prefix_args) && data!.runner_prefix_args.length > 0
    ? [...data!.runner_prefix_args]
    : undefined;
  const runnerArgs = Array.isArray(data?.runner_args) && data!.runner_args.length > 0
    ? [...data!.runner_args]
    : undefined;
  return {
    enabled: Boolean(data?.enabled),
    runner,
    runner_bin: runnerBin,
    runner_prefix_args: prefixArgs,
    runner_args: runnerArgs,
    runner_provider: String(data?.runner_provider || '').trim(),
    runner_model: String(data?.runner_model || '').trim(),
    runner_effort: String(data?.runner_effort || '').trim().toLowerCase(),
    mode,
    max_followup_rounds: maxFollowups,
    min_severity: minSeverity,
    max_concurrency: maxConcurrency,
    static_analysis_enabled: Boolean(data?.config_summary?.static_analysis_enabled),
    static_analysis_sandbox: staticAnalysisSandbox,
    allowlist: Array.isArray(data?.allowlist)
      ? data!.allowlist.map((s) => String(s || '').trim()).filter(Boolean)
      : [],
    denylist,
    org_discovery: typeof data?.config_summary?.org_discovery === 'boolean'
      ? data!.config_summary!.org_discovery
      : undefined,
    webhook_secret_env: webhookSecretEnv || undefined,
  };
}

export function tomlQuote(value: string): string {
  let out = '"';
  for (let i = 0; i < value.length; i += 1) {
    const ch = value[i];
    const code = value.charCodeAt(i);
    if (ch === '\\') out += '\\\\';
    else if (ch === '"') out += '\\"';
    else if (ch === '\b') out += '\\b';
    else if (ch === '\f') out += '\\f';
    else if (ch === '\n') out += '\\n';
    else if (ch === '\r') out += '\\r';
    else if (ch === '\t') out += '\\t';
    else if (code < 0x20 || code === 0x7f) out += `\\u${code.toString(16).padStart(4, '0')}`;
    else out += ch;
  }
  out += '"';
  return out;
}

function normalizeAutoReviewPattern(raw: string): string {
  let s = String(raw || '').trim().toLowerCase();
  for (const prefix of [
    'https://',
    'http://',
    'ssh://git@',
    'git@github.com:',
    'www.github.com/',
    'github.com/',
  ]) {
    if (s.startsWith(prefix)) s = s.slice(prefix.length);
  }
  s = s.replace(/^\/+/, '');
  while (true) {
    const prev = s;
    s = s.replace(/\/+$/, '');
    if (s.endsWith('.git')) s = s.slice(0, -4);
    if (s === prev) break;
  }
  return s;
}

// Mirrors Go stdlib path.Match syntax checks (balanced character classes & escapes).
function isValidPathMatchSyntax(pattern: string): boolean {
  let i = 0;
  const n = pattern.length;
  while (i < n) {
    const c = pattern[i];
    if (c === '\\') {
      if (i + 1 >= n) return false;
      i += 2;
      continue;
    }
    if (c === '[') {
      i += 1;
      if (i < n && pattern[i] === '^') i += 1;
      let nrange = 0;
      let closed = false;
      while (i < n) {
        if (pattern[i] === ']' && nrange > 0) {
          i += 1;
          closed = true;
          break;
        }
        if (pattern[i] === '-' || pattern[i] === ']') return false;
        if (pattern[i] === '\\') {
          i += 1;
          if (i >= n) return false;
        }
        i += 1;
        nrange += 1;
        if (i < n && pattern[i] === '-') {
          i += 1;
          if (i >= n || pattern[i] === '-' || pattern[i] === ']') return false;
          if (pattern[i] === '\\') {
            i += 1;
            if (i >= n) return false;
          }
          i += 1;
        }
      }
      if (!closed) return false;
      continue;
    }
    i += 1;
  }
  return true;
}

function isValidRepoGlobPattern(raw: string): boolean {
  const norm = normalizeAutoReviewPattern(raw);
  const slash = norm.indexOf('/');
  if (slash <= 0) return false;
  const owner = norm.slice(0, slash);
  const repo = norm.slice(slash + 1);
  if (!owner || !repo || repo.includes('/')) return false;
  return isValidPathMatchSyntax(norm);
}

export function buildAutoReviewTomlSnippet(
  draft: AutoReviewDraft,
  liveRunner?: string,
  live?: AutoReviewLiveContext,
): string {
  const runner = String(draft.runner || '').trim().toLowerCase() || 'codex';
  const runnerBin = String(draft.runner_bin || '').trim();
  const mode = String(draft.mode || '').trim().toLowerCase() || 'shadow';
  const minSeverity = String(draft.min_severity || '').trim().toLowerCase() || 'medium';
  const provider = String(draft.runner_provider || '').trim();
  const model = String(draft.runner_model || '').trim();
  const effort = String(draft.runner_effort || '').trim().toLowerCase();
  const sandbox = String(draft.static_analysis_sandbox || '').trim().toLowerCase();
  const maxConc = isValidAutoReviewConcurrency(draft.max_concurrency) ? draft.max_concurrency : 2;
  const maxFollowups = Number.isInteger(draft.max_followup_rounds) && draft.max_followup_rounds >= 0
    ? draft.max_followup_rounds
    : 0;
  const allowlist = (draft.allowlist || []).map((s) => String(s || '').trim()).filter(Boolean);
  const denylist = (draft.denylist || []).map((s) => String(s || '').trim()).filter(Boolean);
  const webhookSecretEnv = String(draft.webhook_secret_env || '').trim();
  const prevRunner = String(liveRunner || live?.runner || '').trim().toLowerCase();
  const runnerChanged = Boolean(prevRunner && prevRunner !== runner);
  const liveModel = String(live?.runner_model || '').trim();
  const liveEffort = String(live?.runner_effort || '').trim().toLowerCase();
  const liveSandbox = String(live?.static_analysis_sandbox || '').trim().toLowerCase();
  const liveBin = String(live?.runner_bin || '').trim();

  const lines: string[] = [
    '# Merge these keys into your existing [auto_review] table (do not add a duplicate header). Preserve unmanaged keys such as denylist and webhook_secret_env.',
    '[auto_review]',
  ];
  if (runnerChanged) {
    lines.push('# Note: when merging into an existing [auto_review] block after changing runner, remove any old runner_bin / runner_prefix_args / runner_args lines.');
  }
  lines.push(
    `enabled = ${draft.enabled ? 'true' : 'false'}`,
    `mode = ${tomlQuote(mode)}`,
    `allowlist = [${allowlist.map(tomlQuote).join(', ')}]`,
  );
  if (denylist.length > 0) {
    lines.push(`denylist = [${denylist.map(tomlQuote).join(', ')}]`);
  }
  if (draft.org_discovery === true) {
    lines.push('org_discovery = true');
  }
  if (webhookSecretEnv) {
    lines.push(`webhook_secret_env = ${tomlQuote(webhookSecretEnv)}`);
  }
  lines.push(`runner = ${tomlQuote(runner)}`);
  if (runnerBin) {
    lines.push(`runner_bin = ${tomlQuote(runnerBin)}`);
  } else if (liveBin && !runnerChanged) {
    lines.push('runner_bin = ""');
  }
  if (!runnerChanged) {
    const prefixArgs = Array.isArray(draft.runner_prefix_args) ? draft.runner_prefix_args : [];
    const runnerArgs = Array.isArray(draft.runner_args) ? draft.runner_args : [];
    const hasRedacted = (list: string[]) => list.some((arg) => arg.includes('[redacted]'));
    if (prefixArgs.length > 0) {
      if (hasRedacted(prefixArgs)) {
        lines.push('# Preserve your existing runner_prefix_args (some values were redacted in the API response).');
      } else {
        lines.push(`runner_prefix_args = [${prefixArgs.map(tomlQuote).join(', ')}]`);
      }
    }
    if (runnerArgs.length > 0) {
      if (hasRedacted(runnerArgs)) {
        lines.push('# Preserve your existing runner_args (some values were redacted in the API response).');
      } else {
        lines.push(`runner_args = [${runnerArgs.map(tomlQuote).join(', ')}]`);
      }
    }
  }
  if (runner === 'pi' && provider) {
    lines.push(`runner_provider = ${tomlQuote(provider)}`);
  }
  if (model) {
    lines.push(`runner_model = ${tomlQuote(model)}`);
  } else if (liveModel) {
    lines.push('runner_model = ""');
  }
  if (effort) {
    lines.push(`runner_effort = ${tomlQuote(effort)}`);
  } else if (liveEffort) {
    lines.push('runner_effort = ""');
  }
  lines.push(`max_followup_rounds = ${maxFollowups}`);
  lines.push(`min_severity = ${tomlQuote(minSeverity)}`);
  lines.push(`max_concurrency = ${maxConc}`);
  lines.push(`static_analysis_enabled = ${draft.static_analysis_enabled ? 'true' : 'false'}`);
  if (sandbox) {
    lines.push(`static_analysis_sandbox = ${tomlQuote(sandbox)}`);
  } else if (liveSandbox) {
    lines.push('static_analysis_sandbox = ""');
  }
  return `${lines.join('\n')}\n`;
}

export function validateAutoReviewDraft(
  draft: AutoReviewDraft,
  readiness?: RunnerReadiness[],
  liveRunner?: string,
  live?: AutoReviewLiveContext,
): AutoReviewDraftIssue[] {
  const issues: AutoReviewDraftIssue[] = [];
  const runner = String(draft.runner || '').trim().toLowerCase();
  const runnerBin = String(draft.runner_bin || '').trim();
  if (!SUPPORTED_RUNNERS.has(runner)) {
    issues.push({
      field: 'runner',
      severity: 'error',
      message: `Unsupported runner "${draft.runner || ''}".`,
    });
  }
  if (runner === 'command' && !runnerBin) {
    issues.push({
      field: 'runner_bin',
      severity: 'error',
      message: 'runner_bin is required when runner = "command".',
    });
  }
  const mode = String(draft.mode || '').trim().toLowerCase();
  if (!SUPPORTED_MODES.has(mode)) {
    issues.push({
      field: 'mode',
      severity: 'error',
      message: `Unsupported mode "${draft.mode || ''}" (want shadow, comment, or dry_run).`,
    });
  }
  const effort = String(draft.runner_effort || '').trim().toLowerCase();
  if (!SUPPORTED_EFFORTS.has(effort)) {
    issues.push({
      field: 'runner_effort',
      severity: 'error',
      message: `Unsupported runner_effort "${draft.runner_effort || ''}" (want low, medium, high, or xhigh).`,
    });
  }
  const minSev = String(draft.min_severity || '').trim().toLowerCase();
  if (!SUPPORTED_SEVERITIES.has(minSev)) {
    issues.push({
      field: 'min_severity',
      severity: 'error',
      message: `Unsupported min_severity "${draft.min_severity || ''}" (want critical, high, medium, or low).`,
    });
  }
  const sandbox = String(draft.static_analysis_sandbox || '').trim().toLowerCase();
  if (!SUPPORTED_SANDBOXES.has(sandbox)) {
    issues.push({
      field: 'static_analysis_sandbox',
      severity: 'error',
      message: `Unsupported static_analysis_sandbox "${draft.static_analysis_sandbox || ''}" (want "", "none", or "bwrap").`,
    });
  }
  if (!Number.isInteger(draft.max_followup_rounds) || draft.max_followup_rounds < 0) {
    issues.push({
      field: 'max_followup_rounds',
      severity: 'error',
      message: 'max_followup_rounds must be a non-negative integer (0, 1, or 2).',
    });
  }
  if (!isValidAutoReviewConcurrency(draft.max_concurrency)) {
    issues.push({
      field: 'max_concurrency',
      severity: 'error',
      message: `max_concurrency must be a safe integer between 1 and ${AUTO_REVIEW_MAX_CONCURRENCY}.`,
    });
  }
  const allowlist = (draft.allowlist || []).map((s) => String(s || '').trim()).filter(Boolean);
  if (draft.enabled && allowlist.length === 0) {
    issues.push({
      field: 'allowlist',
      severity: 'error',
      message: 'allowlist must contain at least one owner/repo or owner/* pattern when enabled = true.',
    });
  }
  for (const pat of allowlist) {
    if (!isValidRepoGlobPattern(pat)) {
      issues.push({
        field: 'allowlist',
        severity: 'error',
        message: `Invalid allowlist pattern "${pat}" (expected valid "owner/repo" or "owner/*" glob pattern).`,
      });
    }
  }
  if (String(draft.runner_provider || '').trim() && runner !== 'pi') {
    issues.push({
      field: 'runner_provider',
      severity: 'warn',
      message: `runner_provider is only used when runner = "pi" and is omitted from the generated snippet for runner = "${runner || 'codex'}".`,
    });
  }
  const prevRunner = String(liveRunner || live?.runner || '').trim().toLowerCase();
  if (prevRunner && runner && prevRunner !== runner) {
    issues.push({
      field: 'runner',
      severity: 'warn',
      message: `Switching runner from "${prevRunner}" to "${runner}": remove any old runner_bin, runner_prefix_args, or runner_args keys when merging into an existing [auto_review] block.`,
    });
  }
  if (mode === 'comment') {
    issues.push({
      field: 'mode',
      severity: 'warn',
      message: 'comment mode posts review comments directly to GitHub PRs; start with shadow mode first to verify finding quality.',
    });
  }
  if (Array.isArray(readiness) && runner) {
    const match = readiness.find((r) => r.runner === runner);
    const liveBin = String(live?.runner_bin || '').trim();
    const liveProvider = String(live?.runner_provider || '').trim().toLowerCase();
    const draftProvider = String(draft.runner_provider || '').trim().toLowerCase();
    const binMatchesProbe = !runnerBin
      ? (!liveBin || runner !== prevRunner)
      : (match ? match.binary === runnerBin : false);
    const providerMatchesProbe = runner !== 'pi'
      ? true
      : (runner === prevRunner ? draftProvider === liveProvider : draftProvider === '');
    if (match && (!binMatchesProbe || !providerMatchesProbe)) {
      issues.push({
        field: 'runner',
        severity: 'warn',
        message: `Draft settings for "${runner}" differ from the live host probe; run "${AUTO_REVIEW_VERIFY_CMD}" after updating repos.toml to verify readiness.`,
      });
    } else if (match && !match.ready) {
      issues.push({
        field: 'runner',
        severity: 'warn',
        message: match.hint || `Runner "${runner}" is not ready on this daemon host.`,
      });
    }
  }
  return issues;
}
