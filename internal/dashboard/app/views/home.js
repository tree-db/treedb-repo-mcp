// The older Overview page. The one in use is web/dashboard/src/pages/home.tsx; this one is loaded when
// 'home' is taken out of BUILT_VIEWS in ../shell.js.

import { isSubOK } from '../api.js';
import { clearAndAppend, el, emptyState, errorState } from '../components.js';
import { change, createChart, fillSteps } from './chart.js';
import { allClear, attentionItems, beforePeriod, comparable, costRows, coverage, errorsChecked, GROUPS, MAX_ATTENTION, MEASURES, money, newErrors, periodFor, previousPeriod, tracePath } from './home-rules.js';
import { costTitle } from './telemetry-format.js';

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
