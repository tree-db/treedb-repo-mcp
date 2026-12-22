// Overview: totals over time, what needs attention, and where the cost goes.
// The functions at the top hold the rules; the rest draws them.

import { isSubOK } from '../api.js';
import { clearAndAppend, el, emptyState, errorState, fmtDur, fmtLocalTime, fmtTokens } from '../components.js';
import { classifyAgent } from './agents.js';
import { change, createChart, fillSteps, STEP_MS } from './chart.js';
import { costTitle, fmtCost } from './telemetry-format.js';

const DAY = STEP_MS.day;
const PERIODS = {
  '24h': { ms: DAY, step: 'hour', name: '24 hours' },
  '7d': { ms: 7 * DAY, step: 'hour', name: '7 days' },
  '30d': { ms: 30 * DAY, step: 'day', name: '30 days' },
};
const GROUPS = [
  { by: 'client', title: 'Cost by client' },
  { by: 'model', title: 'Cost by model' },
  { by: 'repo', title: 'Cost by repo' },
];
const MAX_ROWS = 8;
const MAX_ATTENTION = 5;
const MAX_ERROR_GROUPS = 10; // the server returns no more than this
const OTHER_ERRORS = 'other';

// Charts need whole hours, so shorter windows show a day. Traces are kept 30 days.
export function periodFor(window) {
  if (window === 'all') return { window: '30d', ...PERIODS['30d'], note: 'Showing the last 30 days, the longest period available here.' };
  if (PERIODS[window]) return { window, ...PERIODS[window], note: '' };
  return { window: '24h', ...PERIODS['24h'], note: 'Showing the last 24 hours, the shortest period available here.' };
}

// Cents are enough from one dollar up.
function money(usd, estimated = false) {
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

function tracePath(route, state, params) {
  const sp = new URLSearchParams(params);
  if (state.repo) sp.set('repo', state.repo);
  return `${route}?${sp}`;
}

let view = null; // what is on the page

// A link to another place of the dashboard. It keeps the repo and the time window;
// to.window and to.repo override them.
export function link(ctx, to, attrs, ...children) {
  const sp = new URLSearchParams({ view: to.view, ...(to.subview ? { subview: to.subview } : {}), ...to.params });
  const repo = to.repo ?? ctx.state.repo;
  if (repo) sp.set('repo', repo);
  const window = to.window || ctx.state.window;
  if (window) sp.set('window', window);
  return el('a', {
    ...attrs,
    href: `?${sp}`,
    onClick: (ev) => {
      if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
      ev.preventDefault();
      ctx.ui.navigate(to.view, { subview: to.subview || '', anchor: to.anchor || '', params: to.params || {}, window: to.window, repo: to.repo });
    },
  }, ...children);
}

// Replaces a list only when it changed, so that a refresh does not take the focus.
export function replaceIfNew(box, data, draw) {
  const key = JSON.stringify(data);
  if (box.dataset.key === key) return;
  box.dataset.key = key;
  clearAndAppend(box, draw());
}

function mount(ctx) {
  const cards = MEASURES.map((m) => {
    const value = el('strong', { class: 'home-value' }, '—');
    const delta = el('span', { class: 'home-delta' });
    const chart = createChart({ title: m.title, format: (v) => m.show(v), details: m.details });
    const node = el('section', { class: 'panel-card home-card', 'aria-label': m.title },
      el('h2', { class: 'home-label' }, m.title),
      el('div', { class: 'home-headline' }, value, delta),
      chart.node,
    );
    return { m, node, value, delta, chart };
  });
  const attention = el('div', { class: 'home-list' });
  const costs = GROUPS.map((g) => ({ g, box: el('div', { class: 'home-list' }) }));
  const note = el('p', { class: 'home-note', role: 'status', hidden: true });
  const message = el('div', { hidden: true });
  const costGrid = el('div', { class: 'home-costs' }, costs.map(({ g, box }) => el('section', { class: 'panel-card', 'aria-label': g.title }, el('h2', { class: 'panel-title' }, g.title), box)));
  const body = el('div', { class: 'home-body' },
    el('div', { class: 'home-cards' },
      cards.map((c) => c.node),
      el('section', { class: 'panel-card home-card', 'aria-label': 'Needs attention' }, el('h2', { class: 'panel-title' }, 'Needs attention'), attention),
    ),
    costGrid,
  );
  view = { ctx, cards, attention, costs, note, message, body, fromTraces: [...cards.map((c) => c.node), costGrid], scope: '' };
  clearAndAppend(ctx.root, el('section', { class: 'home-view', 'data-view': 'home' }, note, message, body));
}

// Shows a message in place of everything that comes from traces, or nothing.
function showMessage(node) {
  clearAndAppend(view.message, node);
  view.message.hidden = !node;
  for (const part of view.fromTraces) part.hidden = Boolean(node);
}

function drawDelta(card, period, current, previous) {
  const now = card.m.total(current);
  const diff = previous && now !== null ? change(now, card.m.total(previous)) : null;
  card.delta.textContent = diff ? `${diff.text} from the previous ${period.name}` : '';
  card.delta.classList.toggle('is-worse', card.m.id === 'errors' && diff?.direction === 'up');
}

function drawTotals(period, current, series) {
  const to = Date.parse(current.covered_to) || Date.now();
  for (const card of view.cards) {
    const total = card.m.total(current);
    card.value.textContent = total === null || total === undefined ? '—' : card.m.show(total, current);
    if (card.m.id === 'cost') card.value.title = costTitle(total, current.cost_estimated) || '';
    card.chart.update(fillSteps(series?.series?.[0]?.points, to - period.ms, to, period.step, card.m.point), period.step);
  }
}

function costList(ctx, by, rows, period, covered) {
  const note = covered ? el('p', { class: 'home-note' }, `Covers only ${covered}.`) : null;
  if (rows.length === 0) return [note, emptyState(covered ? 'No cost recorded in that part' : 'No cost recorded in this period')];
  return [note, el('ul', { class: 'cost-rows' }, rows.map((r) => {
    const name = r.other ? 'Everything else' : r.key || 'Not recorded';
    // The page's own repo filter is a list of known repos, so repos are not links.
    const label = !r.other && r.key && by !== 'repo'
      ? link(ctx, { view: 'telemetry', subview: 'traces', params: { [by]: r.key }, window: period.window }, { class: 'cost-name' }, name)
      : el('span', { class: 'cost-name' }, name);
    const bar = el('span', { class: 'cost-bar', 'aria-hidden': 'true' });
    bar.style.width = `${Math.max(0.5, r.width * 100)}%`;
    return el('li', null, label,
      el('span', { class: 'cost-value tabular', title: costTitle(r.cost, r.estimated) }, money(r.cost, r.estimated)),
      el('span', { class: 'cost-share muted tabular' }, `${(r.share * 100).toFixed(r.share < 0.1 ? 1 : 0)}%`),
      el('span', { class: 'cost-track' }, bar),
    );
  }))];
}

function attentionList(ctx, items, unchecked) {
  if (items.length === 0) return el('p', { class: 'home-clear' }, allClear(unchecked));
  return [
    el('ul', { class: 'attention-rows' }, items.slice(0, MAX_ATTENTION).map((it) => el('li', null,
      el('span', { class: 'badge badge-danger' }, it.kind),
      link(ctx, it.to, { class: 'attention-name' }, it.name),
      el('span', { class: 'attention-detail', title: it.detail }, it.detail),
    ))),
    items.length > MAX_ATTENTION ? el('p', { class: 'muted' }, `And ${items.length - MAX_ATTENTION} more.`) : null,
    unchecked.length > 0 ? el('p', { class: 'home-clear' }, allClear(unchecked)) : null,
  ];
}

async function refresh(ctx, signal) {
  if (!view) mount(ctx);
  view.ctx = ctx;
  const { state, api } = ctx;
  const period = periodFor(state.window);
  const scope = `${period.window}\n${state.repo}`;
  view.body.classList.toggle('is-stale', view.scope !== scope); // still shows the old scope

  const series = (extra) => tracePath('/api/traces/timeseries', state, { window: period.window, step: period.step, ...extra });
  const overview = new URLSearchParams({ window: state.window || '24h', ...(state.repo ? { repo: state.repo } : {}) });
  const { results } = await api.batch([
    { id: 'rollups', path: tracePath('/api/traces/rollups', state, { window: period.window }) },
    { id: 'series', path: series({}) },
    ...GROUPS.map((g) => ({ id: g.by, path: series({ group_by: g.by, top_by: 'cost', step: 'day' }) })),
    { id: 'agents', path: `/api/agents${state.repo ? `?${new URLSearchParams({ repo: state.repo })}` : ''}` },
    { id: 'overview', path: `/api/overview?${overview}` },
  ], { signal });
  if (signal?.aborted || !view) return;

  const ok = (id) => (isSubOK(results[id]) ? results[id].body : null);
  const answer = ok('rollups');
  const current = answer && answer.enabled !== false ? answer : null;
  if (!answer) showMessage(errorState(results.rollups?.body?.error || 'Totals could not be loaded', () => view?.ctx.ui.refresh()));
  else if (!current) showMessage(emptyState('Tracing is off', 'Turn on trace collection on the server to see cost, tokens and errors here.'));
  else showMessage(null);

  const notes = [];
  if (current) {
    drawTotals(period, current, ok('series'));
    notes.push(period.note);
    if (coverage(current)) notes.push(`Totals cover only ${coverage(current)}.`);
    else if (coverage(ok('series'))) notes.push(`The charts cover only ${coverage(ok('series'))}.`);
    if (['series', ...GROUPS.map((g) => g.by)].some((id) => !ok(id))) notes.push('Some charts could not be loaded.');
    for (const { g, box } of view.costs) {
      const data = ok(g.by);
      const rows = costRows(data?.series);
      const covered = coverage(data);
      replaceIfNew(box, [state.repo, state.window, data ? rows : null, covered], () => (data ? costList(ctx, g.by, rows, period, covered) : emptyState('Not available')));
    }
  }
  view.note.textContent = notes.filter(Boolean).join(' ');
  view.note.hidden = !view.note.textContent;

  const before = previousPeriod(current);
  let previous = null; // the page is useful without a comparison
  if (before) {
    const past = await api.batch([
      { id: 'previous', path: tracePath('/api/traces/rollups', state, before) },
      { id: 'earlier', path: tracePath('/api/traces/rollups', state, beforePeriod(before)) },
    ], { signal });
    if (signal?.aborted || !view) return;
    previous = comparable(...['previous', 'earlier'].map((id) => (isSubOK(past.results[id]) ? past.results[id].body : null)));
  }
  if (current) for (const card of view.cards) drawDelta(card, period, current, previous);
  const items = attentionItems({ agents: ok('agents')?.agents, alerts: ok('overview')?.storage_alerts, errors: newErrors(current, previous) });
  const unchecked = [[ok('agents'), 'agents'], [ok('overview'), 'storage'], [answer?.enabled === false || errorsChecked(current, previous), 'errors']].filter(([checked]) => !checked).map(([, name]) => name);
  replaceIfNew(view.attention, [state.repo, state.window, items, unchecked], () => attentionList(ctx, items, unchecked));
  view.scope = scope;
  view.body.classList.remove('is-stale');
}

export default {
  id: 'home',
  title: 'Overview',
  searchPlaceholder: 'Search has no effect on this page',
  mount,
  refresh,
  unmount() { view = null; },
};
