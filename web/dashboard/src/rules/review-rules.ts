// Shared types, constants, and pure helpers for Auto Reviews.
export const SAFE_TRACE_ID = /^[0-9a-f]{16,64}$/i;

export const REVIEW_STATUSES = ['running', 'completed', 'shadow', 'dry_run', 'skipped', 'skipped_already_posted', 'failed'] as const;
export type ReviewStatus = (typeof REVIEW_STATUSES)[number];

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

export interface AutoReviewsResponse {
  enabled?: boolean;
  running_manager?: boolean;
  paused?: boolean;
  quota_paused?: boolean;
  quota_cooldown_until?: string | number;
  mode?: string;
  allowlist?: string[];
  denylist?: string[];
  runner?: string;
  runner_provider?: string;
  runner_model?: string;
  runner_effort?: string;
  max_followup_rounds?: number;
  skip_existing_before?: string;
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

export function buildAutoReviewsPath(filter: Partial<ReviewFilter>): string {
  const limit = normalizeReviewLimit(filter.limit);
  const offset = normalizeReviewOffset(filter.offset);
  const query = new URLSearchParams({ limit: String(limit) });
  if (offset > 0) query.set('offset', String(offset));
  if (filter.repo?.trim()) query.set('repo', filter.repo.trim());
  if (filter.status?.trim()) query.set('status', filter.status.trim());
  if (filter.q?.trim()) query.set('q', filter.q.trim());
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
  answer: { status?: string; repo?: string; pr?: number; mode?: string } | null | undefined,
  fallbackRepo: string,
  fallbackPR: number,
  fallbackMode = '',
  isRetry = false,
): { tone: 'ok' | 'warn'; text: string; resetForm: boolean } {
  const status = String(answer?.status || '').trim().toLowerCase();
  const what = `${answer?.repo || fallbackRepo}#${answer?.pr || fallbackPR} (${answer?.mode || fallbackMode || 'default'})`;
  if (!status || status === 'queued' || status === 'started') {
    return {
      tone: 'ok',
      text: isRetry ? `Review re-run queued (${status || 'queued'}) for ${what}.` : `Review queued (${status || 'queued'}) for ${what}.`,
      resetForm: true,
    };
  }
  if (status === 'already_queued') {
    return { tone: 'ok', text: `Review already queued for ${what}.`, resetForm: true };
  }
  return {
    tone: 'warn',
    text: `Existing review returned (${status}) for ${what}; no new run was queued.`,
    resetForm: false,
  };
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
