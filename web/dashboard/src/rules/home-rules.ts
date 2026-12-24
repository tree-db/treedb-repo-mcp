// The rules of the Overview page: its periods, how it compares and ranks the numbers, and what needs
// attention. The page itself is web/dashboard/src/pages/home.tsx.

import { fmtDur, fmtLocalTime, fmtTokens } from '../shared/format';
import { classifyAgent } from './agent-rules';
import { STEP_MS } from './chart';
import { fmtCost } from './telemetry-format';

const DAY = STEP_MS.day;
const PERIODS = {
  '24h': { ms: DAY, step: 'hour' as const, name: '24 hours' },
  '7d': { ms: 7 * DAY, step: 'hour' as const, name: '7 days' },
  '30d': { ms: 30 * DAY, step: 'day' as const, name: '30 days' },
};
export const GROUPS = [
  { by: 'client', title: 'Cost by client' },
  { by: 'model', title: 'Cost by model' },
  { by: 'repo', title: 'Cost by repo' },
];
const MAX_ROWS = 8;
export const MAX_ATTENTION = 5;
const MAX_ERROR_GROUPS = 10; // the server returns no more than this
const OTHER_ERRORS = 'other';

// Charts need whole hours, so shorter windows show a day. Traces are kept 30 days.
export function periodFor(window: string) {
  if (window === 'all') return { window: '30d', ...PERIODS['30d'], note: 'Showing the last 30 days, the longest period available here.' };
  if (window === '24h' || window === '7d' || window === '30d') return { window, ...PERIODS[window], note: '' };
  return { window: '24h', ...PERIODS['24h'], note: 'Showing the last 24 hours, the shortest period available here.' };
}

// Cents are enough from one dollar up.
export function money(usd: number, estimated = false): string {
  if (!(usd > 0)) return '$0';
  if (usd < 1) return fmtCost(usd, estimated);
  return `${estimated ? '~' : ''}$${Number(usd).toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`;
}

const count = (n: unknown) => Number(n || 0).toLocaleString('en-US');
const tokens = (x: any) => Number(x?.input_tokens || 0) + Number(x?.output_tokens || 0);

export interface MeasureDef {
  id: string;
  title: string;
  total: (r: any) => number | null;
  point: (p: any) => number | null;
  show: (v: number, x?: any) => string;
  details: (p: any) => string[];
}

export const MEASURES: MeasureDef[] = [
  { id: 'cost', title: 'Cost', total: (r) => r.cost_usd, point: (p) => p.cost_usd,
    show: (v, x) => money(v, x?.cost_estimated),
    details: (p) => (p.cost_estimated ? ['includes estimates'] : []) },
  { id: 'tokens', title: 'Tokens', total: tokens, point: tokens, show: (v) => fmtTokens(v),
    details: (p) => [`${fmtTokens(p.input_tokens)} in, ${fmtTokens(p.output_tokens)} out`] },
  { id: 'traces', title: 'Traces', total: (r) => r.total_traces, point: (p) => p.traces, show: count, details: () => [] },
  { id: 'errors', title: 'Errors', total: (r) => r.error_spans, point: (p) => p.error_spans, show: count,
    details: (p) => [`of ${count(p.spans)} steps`] },
  { id: 'latency', title: 'Slow steps (P95)', total: (r) => (r.latency_samples === 0 ? null : r.p95_latency_ms),
    // Nothing was timed in this step, which is not the same as zero.
    point: (p) => (p.latency_samples > 0 ? p.p95_latency_ms : null), show: (v) => fmtDur(v),
    details: (p) => (p.latency_samples > 0 ? [`half took under ${fmtDur(p.p50_latency_ms)}`] : []) },
];

// The last nanosecond before a time. An end that is earlier than that leaves out a
// part of the last hour, which then cannot come from the hourly totals.
const justBefore = (ms: number) => new Date(ms - 1).toISOString().replace('Z', '999999Z');

// The same length of time, right before the covered one.
export function previousPeriod(rollups: any): { since: string; until: string } | null {
  const from = Date.parse(rollups?.covered_from);
  const to = Date.parse(rollups?.covered_to);
  if (!rollups?.complete || !(to > from)) return null;
  return { since: new Date(2 * from - to).toISOString(), until: justBefore(from) };
}

// The 30 days before a period, to see whether recording had started by then.
export function beforePeriod({ since }: { since: string }): { since: string; until: string } {
  const from = Date.parse(since);
  return { since: new Date(from - 30 * DAY).toISOString(), until: justBefore(from) };
}

// Totals are compared only with a period that was recorded from its start.
export function comparable(previous: any, earlier: any): any {
  return previous?.complete && earlier?.total_spans > 0 ? previous : null;
}

// Says which part of the period an answer covers, if not all of it.
export function coverage(data: any): string {
  return data?.complete === false ? `${fmtLocalTime(data.covered_from)} to ${fmtLocalTime(data.covered_to)}` : '';
}

// Cost of each group, largest first. Groups without a cost are left out.
export function costRows(series: any[]) {
  const all = (series || []).map((s) => ({
    key: s.key || '',
    other: Boolean(s.other),
    cost: s.points.reduce((sum: number, p: any) => sum + Number(p.cost_usd || 0), 0),
    estimated: s.points.some((p: any) => p.cost_estimated),
  })).filter((r) => r.cost > 0).sort((a, b) => Number(a.other) - Number(b.other) || b.cost - a.cost);
  const total = all.reduce((sum, r) => sum + r.cost, 0);
  const named = all.filter((r) => !r.other);
  const rows = named.slice(0, MAX_ROWS);
  const rest = [...named.slice(MAX_ROWS), ...all.filter((r) => r.other)];
  if (rest.length > 0) {
    rows.push({ key: '', other: true, cost: rest.reduce((sum, r) => sum + r.cost, 0), estimated: rest.some((r) => r.estimated) });
  }
  const top = Math.max(0, ...rows.map((r) => r.cost));
  return rows.map((r) => ({ ...r, share: r.cost / total, width: r.cost / top }));
}

// Error groups that the period before did not have. previous comes from comparable:
// it is null when it is not known, and then nothing can be called new. A quiet
// period without any span is known.
export function newErrors(current: any, previous: any): any[] {
  if (!previous) return [];
  const before: any[] = previous.top_errors || [];
  const known = new Set(before.map((g) => g.fingerprint));
  // A full list, or one with a remainder, may leave out the error in question.
  const certain = before.length < MAX_ERROR_GROUPS && !known.has(OTHER_ERRORS);
  return (current?.top_errors || [])
    .filter((g: any) => g.fingerprint && g.fingerprint !== OTHER_ERRORS && !known.has(g.fingerprint))
    .map((g: any) => ({ ...g, certain }));
}

// Whether newErrors could tell. Without any error there is nothing to compare.
export function errorsChecked(current: any, previous: any): boolean {
  return Boolean(current) && (Boolean(previous) || (current.complete && !(current.error_spans > 0)));
}

export interface AttentionItem {
  kind: string;
  name: string;
  detail: string;
  to: { view: string; subview?: string; anchor?: string; params?: Record<string, string> };
}

export function attentionItems({ agents, alerts, errors }: { agents?: any[]; alerts?: any[]; errors?: any[] }): AttentionItem[] {
  const items: AttentionItem[] = [];
  for (const a of agents || []) {
    if (!a.is_active || classifyAgent(a).bucket !== 'blocked') continue;
    items.push({ kind: 'Blocked agent', name: a.agent_id || 'unnamed agent', detail: a.current_work || a.lane || '', to: { view: 'agents' } });
  }
  for (const w of alerts || []) {
    items.push({ kind: 'Storage', name: w.target || w.repo || 'storage', detail: w.message || w.kind || '', to: { view: 'repos', subview: 'storage', anchor: 'storageHygieneSection' } });
  }
  for (const g of errors || []) {
    items.push({
      kind: g.certain ? 'New error' : 'Error not in the last top 10',
      name: g.error_type || 'error',
      detail: `${count(g.count)}×${g.sample_message ? ` ${g.sample_message}` : ''}`,
      to: { view: 'issues', params: { issue: g.fingerprint } },
    });
  }
  return items;
}

// What the attention panel says when it has no rows.
export function allClear(unchecked: string[]): string {
  return unchecked.length === 0 ? 'Nothing needs attention.' : `Could not check ${unchecked.join(' and ')}.`;
}

export function tracePath(route: string, state: { repo?: string }, params: Record<string, string>): string {
  const sp = new URLSearchParams(params);
  if (state.repo) sp.set('repo', state.repo);
  return `${route}?${sp}`;
}
