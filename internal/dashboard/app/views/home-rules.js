// The rules of the Overview page: its periods, how it compares and ranks the numbers, and what needs
// attention. The page itself is web/dashboard/src/pages/home.tsx; home.js is the older one.

import { fmtDur, fmtLocalTime, fmtTokens } from '../components.js';
import { classifyAgent } from './agent-rules.js';
import { STEP_MS } from './chart.js';
import { fmtCost } from './telemetry-format.js';

const DAY = STEP_MS.day;
const PERIODS = {
  '24h': { ms: DAY, step: 'hour', name: '24 hours' },
  '7d': { ms: 7 * DAY, step: 'hour', name: '7 days' },
  '30d': { ms: 30 * DAY, step: 'day', name: '30 days' },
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
export function periodFor(window) {
  if (window === 'all') return { window: '30d', ...PERIODS['30d'], note: 'Showing the last 30 days, the longest period available here.' };
  if (PERIODS[window]) return { window, ...PERIODS[window], note: '' };
  return { window: '24h', ...PERIODS['24h'], note: 'Showing the last 24 hours, the shortest period available here.' };
}

// Cents are enough from one dollar up.
export function money(usd, estimated = false) {
  if (!(usd > 0)) return '$0';
  if (usd < 1) return fmtCost(usd, estimated);
  return `${estimated ? '~' : ''}$${Number(usd).toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`;
}

const count = (n) => Number(n || 0).toLocaleString('en-US');
const tokens = (x) => Number(x?.input_tokens || 0) + Number(x?.output_tokens || 0);

export const MEASURES = [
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
const justBefore = (ms) => new Date(ms - 1).toISOString().replace('Z', '999999Z');

// The same length of time, right before the covered one.
export function previousPeriod(rollups) {
  const from = Date.parse(rollups?.covered_from);
  const to = Date.parse(rollups?.covered_to);
  if (!rollups?.complete || !(to > from)) return null;
  return { since: new Date(2 * from - to).toISOString(), until: justBefore(from) };
}

// The 30 days before a period, to see whether recording had started by then.
export function beforePeriod({ since }) {
  const from = Date.parse(since);
  return { since: new Date(from - 30 * DAY).toISOString(), until: justBefore(from) };
}

// Totals are compared only with a period that was recorded from its start.
export function comparable(previous, earlier) {
  return previous?.complete && earlier?.total_spans > 0 ? previous : null;
}

// Says which part of the period an answer covers, if not all of it.
export function coverage(data) {
  return data?.complete === false ? `${fmtLocalTime(data.covered_from)} to ${fmtLocalTime(data.covered_to)}` : '';
}

// Cost of each group, largest first. Groups without a cost are left out.
export function costRows(series) {
  const all = (series || []).map((s) => ({
    key: s.key || '',
    other: Boolean(s.other),
    cost: s.points.reduce((sum, p) => sum + Number(p.cost_usd || 0), 0),
    estimated: s.points.some((p) => p.cost_estimated),
  })).filter((r) => r.cost > 0).sort((a, b) => a.other - b.other || b.cost - a.cost);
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
export function newErrors(current, previous) {
  if (!previous) return [];
  const before = previous.top_errors || [];
  const known = new Set(before.map((g) => g.fingerprint));
  // A full list, or one with a remainder, may leave out the error in question.
  const certain = before.length < MAX_ERROR_GROUPS && !known.has(OTHER_ERRORS);
  return (current?.top_errors || [])
    .filter((g) => g.fingerprint && g.fingerprint !== OTHER_ERRORS && !known.has(g.fingerprint))
    .map((g) => ({ ...g, certain }));
}

// Whether newErrors could tell. Without any error there is nothing to compare.
export function errorsChecked(current, previous) {
  return Boolean(current) && (Boolean(previous) || (current.complete && !(current.error_spans > 0)));
}

export function attentionItems({ agents, alerts, errors }) {
  const items = [];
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
export function allClear(unchecked) {
  return unchecked.length === 0 ? 'Nothing needs attention.' : `Could not check ${unchecked.join(' and ')}.`;
}

export function tracePath(route, state, params) {
  const sp = new URLSearchParams(params);
  if (state.repo) sp.set('repo', state.repo);
  return `${route}?${sp}`;
}
