import { cleanAgentTitle, shortModel } from './agents.js';
import { openRating, outcomeCell, outcomeNotes, outcomeSummary, ratingCell } from './run-outcomes.js';
import { costTitle, fmtCost } from './telemetry-format.js';

const PAGE_SIZE = 50;
const WINDOWS = { '1h': 3600, '24h': 86400, '7d': 7 * 86400, '30d': 30 * 86400 };
const STATUS = {
  working: ['Working', 'badge badge-ok'],
  blocked: ['Blocked', 'badge badge-danger'],
  done: ['Done', 'badge'],
  idle: ['Idle', 'badge'],
  inactive: ['Inactive', 'badge'],
};
const NO_AGENT = 'No agent registered';
const FILTERS = ['client', 'model', 'agent', 'status'];

// The API lists runs for 1 hour to 30 days.
export function runsWindow(raw) {
  if (raw === 'all') return { window: '30d', note: 'Runs window capped to 30d' };
  if (raw === '15m') return { window: '1h', note: 'Runs window widened to 1h' };
  return { window: WINDOWS[raw] ? raw : '24h', note: '' };
}

const pageOf = (params) => Math.max(1, Math.floor(Number(params?.page)) || 1);
const isCustom = (params) => Boolean(params?.since && params?.until);

export function buildRunsQuery(state) {
  const p = state.params || {};
  const page = pageOf(p);
  const sp = new URLSearchParams();
  if (isCustom(p)) {
    sp.set('since', p.since);
    sp.set('until', p.until);
  } else {
    sp.set('window', runsWindow(state.window).window);
    // Later pages end where the first one did, so that new runs do not move them.
    if (page > 1 && p.end) sp.set('until', p.end);
  }
  if (state.repo) sp.set('repo', state.repo);
  for (const f of FILTERS) if (p[f]) sp.set(f, p[f]);
  if (state.search?.trim()) sp.set('q', state.search.trim());
  sp.set('limit', String(PAGE_SIZE));
  if (page > 1) sp.set('offset', String((page - 1) * PAGE_SIZE));
  return `/api/runs?${sp}`;
}

const shortID = (id) => (id.length > 13 ? `${id.slice(0, 13)}…` : id);

export function runTitle(run) {
  const title = cleanAgentTitle(run.title);
  if (title) return title;
  if (run.session_id) return `Session ${shortID(run.session_id)}`;
  if (run.agents?.[0]?.registered) return run.agents[0].agent_id;
  if (run.mcp_session_id) return `MCP session ${shortID(run.mcp_session_id)}`;
  return `Trace ${shortID(run.trace_id || '')}`;
}

// The window to open a linked page with: the current one if it goes back far enough.
export function linkWindow(run, state, nowSec = Date.now() / 1000) {
  const from = run.first_activity_at || run.last_seen_at || nowSec;
  const { window: current } = runsWindow(state.window);
  if (!isCustom(state.params) && !state.params?.end && WINDOWS[current] >= nowSec - from) return current;
  return Object.keys(WINDOWS).find((w) => WINDOWS[w] >= nowSec - from) || '30d';
}

const plural = (n, one, many = `${one}s`) => `${Number(n).toLocaleString('en-US')} ${n === 1 ? one : many}`;

// What the list may be missing, one sentence per source.
export function sourceNotes(data, fmtTime) {
  const notes = [];
  const add = (name, texts) => {
    const src = data.sources?.find((s) => s.name === name);
    const text = texts[src?.state];
    if (text) notes.push(text.replace('{time}', fmtTime(src.complete_since)));
  };
  add('traces', {
    partial: 'Partial data: not all traces before {time} were read. Runs can be missing, and costs and errors can be too low.',
    failed: 'Traces could not be read. Runs, costs and errors are missing.',
    missing: 'Traces are not set up on this server, so costs, tokens and trace errors are not known.',
  });
  add('mcp_calls', {
    partial: 'Partial data: not all MCP calls before {time} were read. Runs can be missing, and errors can be too low.',
    failed: 'MCP calls could not be read. Runs and errors are missing.',
    missing: 'MCP calls are not recorded on this server.',
    hidden: 'Your access does not include MCP calls.',
  });
  add('agents', {
    partial: 'Agents last seen before {time} are not included.',
    failed: 'Agents could not be read, so titles and statuses are missing.',
    missing: 'Coordination is not set up on this server, so no agent or status is known.',
    hidden: 'Your access does not include agents and their statuses.',
  });
  if (data.unlisted_mcp_calls > 0) notes.push(`${plural(data.unlisted_mcp_calls, 'MCP call names', 'MCP calls name')} no session and ${data.unlisted_mcp_calls === 1 ? 'is' : 'are'} not listed.`);
  return notes;
}

const stateOf = (data, name) => data.sources?.find((s) => s.name === name)?.state;
const mayBeLow = (state) => state === 'partial' || state === 'failed';

// The sum of both kinds of errors, with a "+" when it can be too low.
export function errorCell(run, data) {
  const trace = Number(run.trace_errors || 0);
  const mcp = Number(run.mcp_errors || 0);
  const low = mayBeLow(stateOf(data, 'traces')) || mayBeLow(stateOf(data, 'mcp_calls'));
  return {
    count: trace + mcp,
    text: `${trace + mcp}${low ? '+' : ''}`,
    title: `${plural(trace, 'trace error')}, ${plural(mcp, 'failed MCP call')}${low ? '. Not everything was read, so there can be more.' : ''}`,
  };
}

export function costCell(run, data) {
  const low = mayBeLow(stateOf(data, 'traces'));
  if (run.cost_usd === undefined) return { text: '—', title: costTitle(0) };
  const text = run.cost_usd > 0 ? fmtCost(run.cost_usd, run.cost_estimated) : '$0.00';
  return {
    text: low ? `${text}+` : text,
    title: [run.cost_usd > 0 ? costTitle(run.cost_usd, run.cost_estimated) : 'Reported as zero', low && 'Not everything was read, so it can be more.'].filter(Boolean).join(' ') || null,
  };
}

const vs = {};
// Counts on when the page is opened again, so that a late answer for the page before
// is not taken for a new one.
let generation = 0;

function scopeOf(state) {
  const { page: _page, end: _end, ...filters } = state.params || {};
  return JSON.stringify([state.repo, state.window, state.search, Object.entries(filters).sort()]);
}

// Changes parameters of this page. Every change but a page turn starts at page 1.
function go(ctx, params, opts = {}) {
  const { page: _page, end: _end, ...rest } = ctx.state.params || {};
  ctx.ui.navigate('runs', { ...opts, params: { ...rest, ...params } });
}

async function load(ctx, signal) {
  vs.ctx = ctx;
  const scope = scopeOf(ctx.state);
  const params = ctx.state.params || {};
  const windowChanged = vs.window !== undefined && vs.window !== ctx.state.window;
  const scopeChanged = vs.scope !== undefined && vs.scope !== scope;
  vs.window = ctx.state.window;
  vs.scope = scope;
  // A change in the page header knows nothing about this page's parameters.
  if (windowChanged && isCustom(params) && vs.range === params.since + params.until) {
    vs.scope = undefined;
    go(ctx, { since: '', until: '' });
    return;
  }
  vs.range = isCustom(params) ? params.since + params.until : '';
  if (scopeChanged && pageOf(params) > 1 && vs.end === params.end) {
    go(ctx, {});
    return;
  }
  vs.end = params.end;
  drawFilters(ctx);

  const gen = ++generation;
  const query = buildRunsQuery(ctx.state);
  try {
    const data = await ctx.api.get(query, { signal });
    if (!vs.mounted || gen !== generation) return;
    Object.assign(vs, { data, dataQuery: query, error: '' });
  } catch (err) {
    if (!vs.mounted || gen !== generation || signal?.aborted) return;
    vs.error = err?.message || 'Failed to load runs';
  }
  drawFilters(ctx);
  drawList(ctx, query);
}

function button(el, text, action, attrs = {}) {
  return el('button', { type: 'button', class: 'btn btn-ghost btn-sm', dataset: { action }, ...attrs }, text);
}

function buildFilters(ctx) {
  const { el } = ctx.ui;
  const select = (name, label, set) => {
    const node = el('select', { 'aria-label': label, dataset: { filter: name }, onChange: (ev) => set(ev.target.value) });
    vs.selects[name] = node;
    return node;
  };
  const set = (name) => (value) => go(vs.ctx, { [name]: value.trim() });
  vs.agentInput = el('input', { type: 'text', placeholder: 'Agent ID', 'aria-label': 'Filter runs by agent ID', onChange: (ev) => set('agent')(ev.target.value) });
  vs.since = el('input', { type: 'datetime-local', id: 'runsSince' });
  vs.until = el('input', { type: 'datetime-local', id: 'runsUntil' });
  vs.rangeError = el('span', { id: 'runsRangeError', class: 'runs-range-error', role: 'alert' });
  vs.windowButtons = Object.keys(WINDOWS).map((w) => el('button', {
    type: 'button', class: 'btn btn-ghost btn-sm', dataset: { window: w },
    onClick: () => go(vs.ctx, { since: '', until: '' }, { window: w }),
  }, w));
  vs.customButton = el('button', {
    type: 'button', class: 'btn btn-ghost btn-sm', 'aria-controls': 'runsRange', 'aria-expanded': 'false',
    onClick: () => showRange(vs.rangeRow.hidden),
  }, 'Custom');
  vs.rangeRow = el('form', {
    id: 'runsRange', class: 'form-row runs-range', hidden: true,
    onSubmit: (ev) => { ev.preventDefault(); applyRange(); },
  },
    el('label', { for: 'runsSince' }, 'From'), vs.since,
    el('label', { for: 'runsUntil' }, 'To'), vs.until,
    el('button', { type: 'submit', class: 'btn btn-primary btn-sm' }, 'Apply'),
    vs.rangeError,
  );
  vs.clearButton = button(el, 'Clear filters', 'clear-filters', {
    onClick: () => vs.ctx.ui.navigate('runs', { repo: '', search: '', params: keepRange(vs.ctx.state.params) }),
  });
  return [
    el('div', { class: 'runs-windows', role: 'group', 'aria-label': 'Time range' }, vs.windowButtons, vs.customButton),
    vs.rangeRow,
    el('form', { class: 'form-row runs-filters', onSubmit: (ev) => ev.preventDefault() },
      select('repo', 'Filter runs by repo', (repo) => go(vs.ctx, {}, { repo })),
      select('client', 'Filter runs by client', set('client')),
      select('model', 'Filter runs by model', set('model')),
      vs.agentInput,
      select('status', 'Filter runs by status', set('status')),
      vs.clearButton,
    ),
  ];
}

const keepRange = (params) => (isCustom(params) ? { since: params.since, until: params.until } : {});

function showRange(open) {
  vs.rangeRow.hidden = !open;
  vs.customButton.setAttribute('aria-expanded', String(open));
}

export function rangeSeconds(from, to) {
  const [since, until] = [Date.parse(from), Date.parse(to)].map((ms) => Math.floor(ms / 1000));
  if (!Number.isFinite(since) || !Number.isFinite(until)) return { error: 'Enter both times.' };
  if (since >= until) return { error: 'The start must be before the end.' };
  return { since, until };
}

function applyRange() {
  const { error, since, until } = rangeSeconds(vs.since.value, vs.until.value);
  vs.rangeError.textContent = error || '';
  if (!error) go(vs.ctx, { since: String(since), until: String(until) });
}

// The value a datetime-local field needs: local time without a zone. An address has
// Unix seconds or an ISO time, as the API does.
export function localInput(time) {
  const d = new Date(/^\d+$/.test(time) ? time * 1000 : time);
  if (Number.isNaN(d.getTime())) return '';
  const two = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${two(d.getMonth() + 1)}-${two(d.getDate())}T${two(d.getHours())}:${two(d.getMinutes())}`;
}

// The controls stay in the page. A refresh only updates them, so it does not take the
// focus or what somebody is typing.
function drawFilters(ctx) {
  const { el, clearAndAppend } = ctx.ui;
  const params = ctx.state.params || {};
  const custom = isCustom(params);
  const { window: current, note } = runsWindow(ctx.state.window);
  for (const b of vs.windowButtons) b.setAttribute('aria-pressed', String(!custom && b.dataset.window === current));
  vs.customButton.setAttribute('aria-pressed', String(custom));
  if (custom && vs.shownRange !== vs.range) {
    vs.since.value = localInput(params.since);
    vs.until.value = localInput(params.until);
    showRange(true);
  }
  vs.shownRange = vs.range;
  vs.clampEl.textContent = custom ? '' : note;
  vs.clampEl.hidden = custom || !note;

  const wanted = { repo: ctx.state.repo, client: params.client, model: params.model, status: params.status };
  const labels = { repo: 'All repos', client: 'All clients', model: 'All models', status: 'All statuses' };
  const name = (key, value) => (key !== 'status' ? value : value === 'none' ? NO_AGENT : STATUS[value]?.[0] || value);
  for (const [key, node] of Object.entries(vs.selects)) {
    const value = String(wanted[key] || '');
    const options = vs.data?.facets?.[key] || [];
    const same = options.find((o) => o.value.toLowerCase() === value.toLowerCase());
    clearAndAppend(node,
      el('option', { value: '' }, labels[key]),
      value && !same ? el('option', { value }, name(key, value)) : null,
      options.map((o) => el('option', { value: o.value }, `${name(key, o.value)} (${o.count})`)),
    );
    node.value = same ? same.value : value;
  }
  if (document.activeElement !== vs.agentInput) vs.agentInput.value = params.agent || '';
  vs.clearButton.hidden = !(ctx.state.repo || ctx.state.search || FILTERS.some((f) => params[f]));
}

function linkButton(el, text, title, target, onClick) {
  return el('button', { type: 'button', class: 'runs-link', dataset: { target }, 'aria-label': `${text}, ${title}`, onClick }, text);
}

function renderRow(ctx, run, data) {
  const { el, relTime, fmtLocalTime, fmtTokens } = ctx.ui;
  const title = runTitle(run);
  const open = (view, opts) => () => vs.ctx.ui.navigate(view, { repo: '', search: '', window: linkWindow(run, vs.ctx.state), ...opts });
  const links = [];
  if (run.traces > 0) {
    const params = run.trace_session_id ? { session_id: run.trace_session_id } : { trace_id: run.trace_id };
    links.push(linkButton(el, plural(run.traces, 'trace'), title, 'traces', open('telemetry', { subview: 'traces', params })));
  }
  if (run.mcp_session_id) {
    links.push(linkButton(el, plural(run.mcp_calls, 'MCP call'), title, 'calls', open('telemetry', { subview: 'sessions', params: { session_id: run.mcp_session_id } })));
  }

  const [agent, ...others] = run.agents || [];
  const more = (list, shown = 1) => (list.length > shown ? el('div', { class: 'muted runs-sub' }, list.slice(shown).join(', ')) : null);
  const agentName = agent && (agent.registered
    ? linkButton(el, agent.agent_id, 'open agent', 'agent', open('agents', { search: agent.agent_id }))
    : el('span', { title: 'Named by a trace or an MCP call. No agent registered with this ID.' }, agent.agent_id));

  const cost = costCell(run, data);
  const tokens = Number(run.input_tokens || 0) + Number(run.output_tokens || 0);
  const errors = errorCell(run, data);
  const seen = run.last_activity_at || run.last_seen_at;
  const times = [
    run.first_activity_at && `First activity ${fmtLocalTime(run.first_activity_at)}`,
    run.last_activity_at && `Last activity ${fmtLocalTime(run.last_activity_at)}`,
    run.last_seen_at && `Agent last seen ${fmtLocalTime(run.last_seen_at)}`,
  ].filter(Boolean).join('\n');

  return el('tr', { class: run.status === 'blocked' ? 'row-error' : '', dataset: { row: run.key } },
    el('td', { class: 'runs-title' },
      el('div', null, title),
      links.length ? el('div', { class: 'runs-sub runs-links' }, links) : null,
    ),
    el('td', { class: 'mono' }, agentName || '—', more(others.map((a) => a.agent_id), 0)),
    el('td', { class: 'mono' }, run.repos[0] || '—', more(run.repos)),
    el('td', { class: 'mono' }, shortModel(run.models[0]) || '—', more(run.models.map(shortModel))),
    el('td', null, renderStatus(ctx, run, data)),
    el('td', { class: 'tabular', title: times }, relTime(seen), run.last_activity_at || !run.last_seen_at ? null : el('div', { class: 'muted runs-sub' }, 'agent seen')),
    el('td', { class: 'num tabular', title: cost.title }, cost.text, tokens ? el('div', { class: 'muted runs-sub' }, `${fmtTokens(tokens)} tokens`) : null),
    el('td', { class: 'num tabular', title: errors.title }, errors.count > 0 ? el('span', { class: 'badge badge-danger' }, errors.text) : errors.text),
    el('td', null, outcomeCell(el, run, data)),
    el('td', null, ratingCell(el, run, data, title, () => rate(run, title))),
  );
}

function rate(run, title) {
  openRating(vs.ctx, {
    host: vs.dialogEl, run, title, data: vs.data, drafts: vs.drafts,
    onSaved: () => { if (vs.mounted) void load(vs.ctx); },
    // The browser gives the focus back to the button that opened the form. A refresh
    // may have replaced it.
    onClosed: () => {
      const row = [...vs.listEl.querySelectorAll('tr')].find((tr) => tr.dataset.row === run.key);
      row?.querySelector('[data-target="rate"]')?.focus();
    },
  });
}

function renderStatus(ctx, run, data) {
  const { el, relTime } = ctx.ui;
  if (!run.status) {
    return stateOf(data, 'agents') === 'complete' || stateOf(data, 'agents') === 'partial'
      ? el('span', { class: 'muted' }, NO_AGENT)
      : '—';
  }
  const [label, cls] = STATUS[run.status] || [run.status, 'badge'];
  const nodes = [el('span', { class: cls }, label)];
  if (run.quiet) {
    nodes.push(' ', el('span', { class: 'badge badge-info' }, 'Quiet'),
      el('div', { class: 'muted runs-sub' }, `Last model or tool event ${relTime(run.last_activity_at)}`));
  } else if (run.status === 'working' && !run.last_activity_at) {
    nodes.push(el('div', { class: 'muted runs-sub' }, 'Activity not known'));
  }
  return nodes;
}

function drawList(ctx, query) {
  const { el, clearAndAppend, emptyState, errorState, fmtLocalTime, setSearchSummary, tableArea } = ctx.ui;
  // Rows of other filters must not stand under the new ones.
  const data = vs.data && (vs.dataQuery === query || !vs.error) ? vs.data : null;
  if (!data) {
    setSearchSummary(0, null);
    clearAndAppend(vs.notesEl);
    clearAndAppend(vs.listEl, errorState(vs.error, () => void load(vs.ctx)));
    return;
  }
  const notes = [...sourceNotes(data, fmtLocalTime), ...outcomeNotes(data)];
  clearAndAppend(vs.notesEl,
    vs.error ? el('div', { class: 'runs-note runs-note-error', role: 'alert' }, `${vs.error} The list is from the last successful refresh.`) : null,
    notes.length ? el('div', { class: 'runs-note', role: 'status' }, notes.map((n) => el('div', null, n))) : null,
    outcomeSummary(el, data),
  );
  const total = data.total_partial ? `${data.total}+` : data.total;
  setSearchSummary(data.runs.length, total, 'runs');

  const page = pageOf(ctx.state.params);
  const turn = (to) => () => go(vs.ctx, to > 1 ? { page: String(to), end: isCustom(vs.ctx.state.params) ? '' : data.until } : {});
  const pager = [
    button(el, 'Newer', 'newer', { disabled: page <= 1, onClick: turn(page - 1) }),
    el('span', { class: 'muted tabular' }, data.runs.length
      ? `${data.offset + 1}–${data.offset + data.runs.length} of ${total}${page > 1 ? `, up to ${fmtLocalTime(data.until)}` : ''}`
      : `0 of ${total}`),
    button(el, 'Older', 'older', { disabled: data.offset + data.runs.length >= data.total, onClick: turn(page + 1) }),
  ];
  let body;
  if (data.runs.length === 0) {
    body = data.total > 0
      ? emptyState('This page is empty', 'Go back to newer runs.', { label: 'First page', onClick: turn(1) })
      : vs.clearButton.hidden
        ? emptyState('No runs in this period', 'Try a longer time range.')
        : emptyState('No runs match these filters', 'Try a longer time range or clear the filters.');
  } else {
    body = el('div', tableArea('Runs'),
      el('table', { class: 'data-table runs-table' },
        el('thead', null, el('tr', null,
          el('th', { scope: 'col' }, 'Title'),
          el('th', { scope: 'col' }, 'Agent'),
          el('th', { scope: 'col' }, 'Repo'),
          el('th', { scope: 'col' }, 'Model'),
          el('th', { scope: 'col' }, 'Status'),
          el('th', { scope: 'col' }, 'Last activity'),
          el('th', { scope: 'col', class: 'num' }, 'Cost'),
          el('th', { scope: 'col', class: 'num' }, 'Errors'),
          el('th', { scope: 'col' }, 'Outcome'),
          el('th', { scope: 'col' }, 'Rating'),
        )),
        el('tbody', null, data.runs.map((run) => renderRow(ctx, run, data))),
      ),
    );
  }
  clearAndAppend(vs.listEl, body, data.total > 0 ? el('div', { class: 'runs-pager', role: 'group', 'aria-label': 'Pages' }, pager) : null);
}

export default {
  id: 'runs',
  title: 'Runs',
  searchPlaceholder: 'Search runs by title, agent or session ID…',

  mount(ctx) {
    const { el, clearAndAppend, skeletonRows } = ctx.ui;
    for (const key of Object.keys(vs)) delete vs[key];
    Object.assign(vs, { ctx, mounted: true, selects: {}, data: null, error: '', drafts: new Map() });
    vs.clampEl = el('div', { class: 'runs-note', role: 'status', hidden: true });
    vs.notesEl = el('div', { class: 'runs-notes' });
    vs.dialogEl = el('div');
    vs.listEl = el('div', { class: 'runs-list' }, skeletonRows(5));
    clearAndAppend(ctx.root, el('section', { class: 'panel-card runs-view', 'data-view': 'runs' },
      buildFilters(ctx), vs.clampEl, vs.notesEl, vs.listEl, vs.dialogEl));
  },

  refresh(ctx, signal) {
    clearTimeout(vs.searchTimer);
    return load(ctx, signal);
  },

  onSearch(ctx) {
    vs.ctx = ctx;
    clearTimeout(vs.searchTimer);
    vs.searchTimer = setTimeout(() => { if (vs.mounted) void load(ctx); }, 200);
  },

  unmount() {
    clearTimeout(vs.searchTimer);
    vs.mounted = false;
  },
};
