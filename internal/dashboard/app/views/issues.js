// Errors: groups of equal errors, their history, and whether they are resolved.
// The functions at the top hold the rules; the rest draws them.

import { ApiError } from '../api.js';
import { clearAndAppend, el, emptyState, errorState, fmtLocalTime, relTime, skeletonRows, tableArea } from '../components.js';
import { axisMax, createChart, fillSteps, runs } from './chart.js';
import { link, periodFor } from './home.js';

const PAGE = 50;
const SPARK_HEIGHT = 28;
const SVG_NS = 'http://www.w3.org/2000/svg';

export const FILTERS = [
  { id: 'unresolved', label: 'Unresolved', none: 'No unresolved errors in this period' },
  { id: 'new', label: 'New', none: 'No new errors in this period' },
  { id: 'returned', label: 'Returned', none: 'No resolved error came back in this period' },
  { id: 'open', label: 'Open', none: 'No open errors in this period' },
  { id: 'resolved', label: 'Resolved', none: 'No resolved errors in this period' },
  { id: 'all', label: 'All', none: 'No errors in this period' },
];
const STATES = {
  new: { label: 'New', badge: 'badge-danger', about: 'Seen for the first time in this period' },
  returned: { label: 'Returned', badge: 'badge-danger', about: 'Seen again after it was resolved' },
  open: { label: 'Open', badge: '', about: 'Not resolved' },
  resolved: { label: 'Resolved', badge: 'badge-ok', about: 'Not seen since it was resolved' },
};
const NAMES = [
  { key: 'agents', one: 'agent', title: 'Agents', param: 'agent_id' },
  // The page's own repo filter is a list of known repos, so repos are not links.
  { key: 'repos', one: 'repo', title: 'Repos', param: '' },
  { key: 'clients', one: 'client', title: 'Clients', param: 'client' },
];

const count = (n) => Number(n || 0).toLocaleString('en-US');

// What the address asks for. An open issue keeps the filter and page of the list.
export function placeFrom(params = {}) {
  const page = Number(params.page);
  return {
    issue: String(params.issue || ''),
    filter: FILTERS.some((f) => f.id === params.state) ? params.state : 'unresolved',
    page: Number.isInteger(page) && page > 1 ? page : 1,
  };
}

export function paramsFor({ issue = '', filter = 'unresolved', page = 1 }) {
  return {
    ...(filter === 'unresolved' ? {} : { state: filter }),
    ...(page > 1 ? { page: String(page) } : {}),
    ...(issue ? { issue } : {}),
  };
}

// The number of issues that each filter shows.
export function filterCount(counts, id) {
  const all = ['new', 'returned', 'open', 'resolved'];
  const states = { unresolved: all.slice(0, 3), all }[id] || [id];
  return states.reduce((sum, s) => sum + Number(counts?.[s] || 0), 0);
}

// Counts can be too low when a part of the period or some errors are left out.
export const isLow = (data) => !data.complete || data.other > 0;
export const showCount = (n, low) => `${count(n)}${low ? '+' : ''}`;

export function notesFor(data, period) {
  const notes = [period.note];
  if (!data.complete) {
    notes.push(data.steps?.length > 0
      ? `Numbers cover only ${fmtLocalTime(data.covered_from)} to ${fmtLocalTime(data.covered_to)}.`
      : 'This period could not be counted yet.');
  }
  if (data.other > 0) notes.push(`${count(data.other)} more errors are not listed, because there are too many different ones.`);
  if (isLow(data)) notes.push('A number with + can be higher.');
  if (!data.first_seen_complete) notes.push('Older data was not checked completely, so a new error can be shown as open.');
  if (data.grouped_by === 'error_type') notes.push('Message text is hidden for you, so errors are grouped by type.');
  return notes.filter(Boolean).join(' ');
}

// The trend with a gap for each step that was not covered.
export function trendSteps(data, trend, period) {
  const to = Date.parse(data.covered_to);
  const points = (data.steps || []).map((t, i) => ({ t, count: trend[i] }));
  return fillSteps(points, to - period.ms, to, data.step, (p) => p.count);
}

export function affected(issue, low = false) {
  return NAMES.filter(({ key }) => issue[key]?.total > 0)
    .map(({ key, one }) => `${showCount(issue[key].total, low)} ${one}${issue[key].total === 1 && !low ? '' : 's'}`);
}

const orEarlier = (issue, text) => `${text}${issue.first_seen_partial ? ' or earlier' : ''}`;

let view = null; // what is on the page
let turn = 0; // the newest request; older answers are ignored

function apiPath(state, period, place, step) {
  const sp = new URLSearchParams({ window: period.window, step });
  if (state.repo) sp.set('repo', state.repo);
  if (place.issue) return `/api/issues/${encodeURIComponent(place.issue)}?${sp}`;
  if (place.filter !== 'all') sp.set('state', place.filter);
  sp.set('limit', String(PAGE));
  sp.set('offset', String((place.page - 1) * PAGE));
  return `/api/issues?${sp}`;
}

const go = (place) => view.ctx.ui.navigate('issues', { params: paramsFor(place) });

function mount(ctx) {
  const pills = FILTERS.map((f) => el('button', { type: 'button', class: 'filter-pill', dataset: { filter: f.id }, onClick: () => go({ filter: f.id }) }, f.label));
  const step = (by) => el('button', { type: 'button', class: 'btn btn-ghost btn-sm', onClick: (ev) => {
    if (ev.currentTarget.getAttribute('aria-disabled') !== 'true') go({ ...view.place, page: view.place.page + by });
  } }, by < 0 ? 'Previous' : 'Next');
  const pager = { text: el('span', { class: 'muted tabular' }), previous: step(-1), next: step(1) };
  pager.node = el('div', { class: 'pagination-bar', hidden: true }, pager.text, el('span', { class: 'issue-pages' }, pager.previous, pager.next));
  const rows = el('div', { class: 'issue-list' });
  const list = el('section', { class: 'panel-card', 'aria-label': 'Error list', hidden: true },
    el('div', { class: 'filter-strip', role: 'group', 'aria-label': 'State' }, pills), rows, pager.node);

  const back = el('div', { class: 'issue-back' });
  const title = el('h2', { class: 'panel-title', tabindex: '-1' });
  const badge = el('span', { class: 'badge' });
  const button = el('button', { type: 'button', class: 'btn', hidden: true, onClick: () => void changeState() });
  const text = el('pre', { class: 'issue-message', tabindex: '0', role: 'region', 'aria-label': 'Message' });
  const facts = el('div');
  const chart = createChart({ title: 'Errors', format: (v) => count(v) });
  const names = NAMES.map((n) => ({ ...n, box: el('div') }));
  const samples = el('div');
  const detail = el('div', { hidden: true }, back,
    el('section', { class: 'panel-card', 'aria-label': 'Error' },
      el('div', { class: 'panel-head' }, el('div', { class: 'issue-title' }, title, badge), button), text, facts),
    el('section', { class: 'panel-card', 'aria-label': 'Errors over time' }, el('h2', { class: 'panel-title' }, 'Errors over time'), chart.node),
    el('section', { class: 'panel-card', 'aria-label': 'Recent traces' }, el('h2', { class: 'panel-title' }, 'Recent traces'), samples),
    el('div', { class: 'issue-names' }, names.map((n) => el('section', { class: 'panel-card', 'aria-label': n.title }, el('h2', { class: 'panel-title' }, n.title), n.box))),
  );
  const note = el('p', { class: 'issue-note', role: 'status', hidden: true });
  const message = el('div', { tabindex: '-1' }, skeletonRows(4));
  view = { ctx, pills, pager, rows, list, back, title, badge, button, text, facts, chart, names, samples, detail, note, message, place: placeFrom(ctx.state.params), wanted: '', drawn: '', data: null, saving: false };
  clearAndAppend(ctx.root, el('section', { class: 'issues-view', 'data-view': 'issues' }, note, message, list, detail));
}

// Shows one part of the page. Opening or closing an issue moves the focus along,
// unless it is on something outside of this view.
function show(part, wanted) {
  const before = view.shownIssue;
  const held = document.activeElement;
  const inside = !held || held === document.body || view.ctx.root.contains(held);
  for (const name of ['message', 'list', 'detail']) view[name].hidden = name !== part;
  view.list.classList.remove('is-stale');
  view.detail.classList.remove('is-stale');
  view.drawn = wanted;
  view.shownIssue = view.place.issue;
  if (before === undefined || before === view.shownIssue || !inside) return;
  const row = part === 'list' ? [...view.rows.querySelectorAll('tr')].find((tr) => tr.dataset.row === before) : null;
  const target = { message: view.message, detail: view.title, list: row?.querySelector('a') || view.pills.find((p) => p.dataset.filter === view.place.filter) }[part];
  target.focus();
}

function setNote(text) {
  if (view.note.textContent !== text) view.note.textContent = text;
  view.note.hidden = !text;
}

function showMessage(wanted, node) {
  setNote('');
  clearAndAppend(view.message, node);
  show('message', wanted);
}

function setBadge(badge, state) {
  const s = STATES[state] || { label: state, badge: '', about: '' };
  badge.className = `badge ${s.badge}`;
  badge.textContent = s.label;
  badge.title = s.about;
  return badge;
}

function sparkline(steps, unit, low) {
  const svg = document.createElementNS(SVG_NS, 'svg');
  const max = axisMax(steps.map((s) => s.value));
  const highest = Math.max(0, ...steps.map((s) => s.value || 0));
  for (const [k, v] of Object.entries({ class: 'issue-spark', height: SPARK_HEIGHT, role: 'img', 'aria-label': `Errors by ${unit}, highest ${showCount(highest, low)}` })) svg.setAttribute(k, String(v));
  const width = 100 / steps.length;
  const bar = (cls, i, n, height) => {
    const rect = document.createElementNS(SVG_NS, 'rect');
    for (const [k, v] of Object.entries({ class: cls, x: `${i * width}%`, width: `${n * width}%`, y: SPARK_HEIGHT - height, height })) rect.setAttribute(k, String(v));
    svg.appendChild(rect);
  };
  for (const [a, b] of runs(steps, false)) bar('chart-gap', a, b - a + 1, SPARK_HEIGHT);
  steps.forEach((s, i) => { if (s.value > 0) bar('chart-bar', i + 0.1, 0.8, Math.max(2, (s.value / max) * SPARK_HEIGHT)); });
  return svg;
}

function when(at, text = relTime(at)) {
  return el('span', { title: fmtLocalTime(at) }, text);
}

function drawList(ctx, data, period) {
  const low = isLow(data);
  const { place } = view;
  for (const [i, f] of FILTERS.entries()) view.pills[i].textContent = `${f.label} ${showCount(filterCount(data.counts, f.id), low)}`;
  const row = (issue) => el('tr', { dataset: { row: issue.fingerprint } },
    el('td', null,
      link(ctx, { view: 'issues', params: paramsFor({ ...place, issue: issue.fingerprint }) }, { class: 'issue-name' }, issue.error_type || 'error'),
      el('span', { class: 'issue-text', title: issue.sample_message || '' }, issue.sample_message || (issue.sample_trace_id ? '' : 'The trace was deleted.'))),
    el('td', null, setBadge(el('span'), issue.state)),
    el('td', { class: 'num' }, showCount(issue.count, low)),
    el('td', null, sparkline(trendSteps(data, issue.trend, period), data.step, low)),
    el('td', null, affected(issue, low).join(', ') || el('span', { class: 'muted' }, 'Not recorded')),
    el('td', null, when(issue.first_seen, orEarlier(issue, relTime(issue.first_seen)))),
    el('td', null, when(issue.last_seen)),
  );
  clearAndAppend(view.rows, data.issues.length === 0
    ? emptyState(FILTERS.find((f) => f.id === place.filter).none, data.complete ? '' : 'Only a part of the period was counted.')
    : el('div', tableArea('Errors'), el('table', { class: 'data-table issue-table' },
      el('thead', null, el('tr', null,
        el('th', { scope: 'col' }, 'Error'),
        el('th', { scope: 'col', class: 'issue-col-state' }, 'State'),
        el('th', { scope: 'col', class: 'num issue-col-count' }, 'Count'),
        el('th', { scope: 'col', class: 'issue-col-trend' }, 'Trend'),
        el('th', { scope: 'col', class: 'issue-col-names' }, 'Affects'),
        el('th', { scope: 'col', class: 'issue-col-time' }, 'First seen'),
        el('th', { scope: 'col', class: 'issue-col-time' }, 'Last seen'),
      )),
      el('tbody', null, data.issues.map(row)))));
  const { pager } = view;
  pager.node.hidden = data.total <= PAGE;
  pager.text.textContent = `${data.offset + 1} to ${data.offset + data.issues.length} of ${showCount(data.total, low)}`;
  pager.previous.setAttribute('aria-disabled', String(place.page <= 1));
  pager.next.setAttribute('aria-disabled', String(place.page * PAGE >= data.total));
}

function nameTable(ctx, { key, title, param }, issue, low) {
  const { top, total } = issue[key];
  if (top.length === 0) return el('p', { class: 'muted' }, 'No errors in this period.');
  const shown = top.filter((n) => n.name).length;
  return [
    el('div', tableArea(title), el('table', { class: 'data-table issue-name-table' },
      el('thead', null, el('tr', null, el('th', { scope: 'col' }, 'Name'), el('th', { scope: 'col', class: 'num issue-col-count' }, 'Errors'))),
      el('tbody', null, top.map((n) => el('tr', { dataset: { row: n.name || '-' } },
        el('td', null, n.name && param
          ? link(ctx, { view: 'telemetry', subview: 'traces', params: { [param]: n.name } }, null, n.name)
          : n.name || el('span', { class: 'muted' }, 'Not recorded')),
        el('td', { class: 'num' }, showCount(n.count, low)),
      ))))),
    total > shown ? el('p', { class: 'muted' }, `And ${showCount(total - shown, low)} more.`) : null,
  ];
}

function drawDetail(ctx, data, period) {
  const { issue, samples } = data;
  const low = isLow(data);
  view.data = data;
  clearAndAppendIfNew(view.back, [ctx.state.repo, ctx.state.window, ctx.state.params], () => link(ctx, { view: 'issues', params: paramsFor({ ...view.place, issue: '' }) }, null, '‹ All errors'));
  view.title.textContent = issue.error_type || 'Error without a type in this period';
  setBadge(view.badge, issue.state);
  view.button.hidden = !data.can_resolve;
  view.button.textContent = issue.state === 'resolved' ? 'Reopen' : 'Resolve';
  view.button.title = issue.state === 'resolved' ? 'Show it as open again' : 'It returns by itself when it is seen again';
  const text = issue.sample_message || '';
  if (view.text.textContent !== text) view.text.textContent = text;
  view.text.hidden = !text;
  const facts = [
    { label: 'Errors in this period', value: showCount(issue.count, low) },
    { label: 'First seen', value: orEarlier(issue, fmtLocalTime(issue.first_seen)) },
    { label: 'Last seen', value: `${fmtLocalTime(issue.last_seen)} (${relTime(issue.last_seen)})` },
    { label: 'Resolved', value: fmtLocalTime(issue.resolved_at) },
    { label: 'Types', value: issue.error_types.length > 1 ? issue.error_types.join(', ') : '' },
  ].filter((f) => f.value);
  clearAndAppend(view.facts, el('dl', { class: 'def-grid' }, facts.map((f) => el('div', null, el('dt', null, f.label), el('dd', null, f.value)))));
  view.chart.update(trendSteps(data, issue.trend, period), data.step);
  for (const n of view.names) clearAndAppend(n.box, nameTable(ctx, n, issue, low));
  clearAndAppend(view.samples, samples.length === 0
    ? el('p', { class: 'muted' }, issue.count > 0 ? 'The traces of this error were deleted. The numbers stay.' : 'No errors in this period.')
    : el('div', tableArea('Traces'), el('table', { class: 'data-table issue-samples' },
      el('thead', null, el('tr', null, el('th', { scope: 'col', class: 'issue-col-trace' }, 'Trace'), el('th', { scope: 'col', class: 'issue-col-time' }, 'Seen'), el('th', { scope: 'col' }, 'Message'))),
      el('tbody', null, samples.map((s) => el('tr', { dataset: { row: s.trace_id } },
        el('td', { class: 'mono' }, link(ctx, { view: 'telemetry', subview: 'traces', params: { trace_id: s.trace_id } }, null, s.trace_id)),
        el('td', null, when(s.seen)),
        el('td', null, el('span', { class: 'issue-text', title: s.message || '' }, s.message || '')),
      ))))));
}

// Replaces nodes only when they changed, so that a refresh does not take the focus.
function clearAndAppendIfNew(box, data, draw) {
  const key = JSON.stringify(data);
  if (box.dataset.key === key) return;
  box.dataset.key = key;
  clearAndAppend(box, draw());
}

// Resolves or reopens the open issue. The button stays usable for the focus.
async function changeState() {
  const v = view;
  if (v.saving || v.drawn !== v.wanted) return; // another error is on its way
  const { ctx, place, wanted } = v;
  const action = v.data.issue.state === 'resolved' ? 'reopen' : 'resolve';
  const period = periodFor(ctx.state.window);
  v.saving = true;
  v.button.setAttribute('aria-disabled', 'true');
  try {
    const data = await ctx.api.post(apiPath(ctx.state, period, place, period.step), { action });
    if (view === v && v.wanted === wanted) {
      turn += 1; // an answer still on its way can be older
      setNote(notesFor(data, period));
      drawDetail(v.ctx, data, period);
      v.detail.classList.remove('is-stale');
    }
    ctx.ui.emitToast(action === 'resolve' ? 'Marked as resolved' : 'Opened again', 'ok');
  } catch (err) {
    ctx.ui.emitToast(`Could not ${action} this error: ${err?.message || 'request failed'}`, 'danger');
  } finally {
    v.saving = false;
    v.button.removeAttribute('aria-disabled');
  }
}

async function refresh(ctx, signal) {
  if (!view) mount(ctx);
  const mine = ++turn;
  const { state } = ctx;
  const period = periodFor(state.window);
  const place = placeFrom(state.params);
  const wanted = JSON.stringify([state.repo, period.window, place.issue || [place.filter, place.page]]);
  Object.assign(view, { ctx, place, wanted });
  for (const p of view.pills) p.setAttribute('aria-pressed', String(p.dataset.filter === place.filter));
  for (const part of [view.list, view.detail]) part.classList.toggle('is-stale', view.drawn !== wanted); // still shows another place
  const current = () => view && turn === mine && !signal?.aborted;

  let data;
  try {
    // Hours of a week are too fine for the small charts of the list.
    const step = place.issue || period.window === '24h' ? period.step : 'day';
    data = await ctx.api.get(apiPath(state, period, place, step), { signal });
  } catch (err) {
    if (!current()) return;
    if (err instanceof ApiError && err.status === 404 && place.issue) {
      showMessage(wanted, emptyState('This error is not in this period', 'It may be older, or its data may be deleted. Try a longer time window.', { label: 'All errors', onClick: () => go({ ...view.place, issue: '' }) }));
      return;
    }
    if (view.drawn === wanted && view.message.hidden) throw err; // keep the numbers; the page header says that the refresh failed
    showMessage(wanted, errorState(err?.message, () => void refresh(view.ctx)));
    return;
  }
  if (!current()) return;
  if (data.enabled === false) {
    showMessage(wanted, emptyState('Tracing is off', 'Turn on trace collection on the server to see errors here.'));
    return;
  }
  if (!place.issue && data.issues.length === 0 && data.total > 0) {
    go({ ...place, page: Math.ceil(data.total / PAGE) }); // the list got shorter
    return;
  }
  setNote(notesFor(data, period));
  if (place.issue) drawDetail(ctx, data, period);
  else drawList(ctx, data, period);
  show(place.issue ? 'detail' : 'list', wanted);
}

export default {
  id: 'issues',
  title: 'Errors',
  searchPlaceholder: 'Search has no effect on this page',
  mount,
  refresh,
  unmount() { view = null; },
};
