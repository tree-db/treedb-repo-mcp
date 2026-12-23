// The filters of the Traces page. They live in the URL, so that a link, the Back button
// and the controls always agree.
import { cleanAgentTitle } from './agent-rules.js';

const KEYS = ['session_id', 'agent_id', 'client', 'model', 'status', 'tool_name'];

export function filtersFrom(params) {
  const f = Object.fromEntries(KEYS.map((k) => [k, String(params?.[k] || '').trim()]));
  f.show_internal = params?.internals === '1';
  return f;
}

// The parameters with some filters changed. An empty value removes one.
export function changeFilters(params, patch) {
  const next = { ...(params || {}), ...patch };
  for (const k of ['trace_id', 'span_id', 'tab']) delete next[k];
  for (const k of Object.keys(next)) if (!next[k]) delete next[k];
  return next;
}

export const NO_FILTERS = Object.fromEntries(KEYS.map((k) => [k, '']));

export const hasFilters = (filters) => KEYS.some((k) => filters[k]);

// An agent works in many repos, and most clients do not record which.
export const ignoresRepo = (filters) => Boolean(filters.session_id || filters.agent_id);

// Whether a search text can be an ID: one word with a digit or a dash in it.
export const looksLikeId = (text) => /^(?=.*[\d-])[\w.:-]{8,}$/.test(String(text || '').trim());

export const shortId = (id) => (/^[0-9a-f-]{20,}$/i.test(id || '') ? id.slice(0, 8) : id || '');

// Where a found ID leads: an open trace, or the list of one session or agent.
export function placeOf(found, params) {
  return found.field === 'trace_id'
    ? { ...changeFilters(params, {}), trace_id: found.value }
    : changeFilters(params, { session_id: '', agent_id: '', [found.field]: found.value });
}

// Choosing a suggestion fills the field without typing, and so does its clear button.
const isTyped = (ev) => Boolean(ev.inputType) && ev.inputType !== 'insertReplacementText';

let redrawing = false;

// A text field that takes any value and suggests some. The server names only the largest.
function valueField(el, name, label, placeholder, value, suggestions, apply) {
  const list = suggestions?.length ? `traces-${name}-values` : null;
  let applied = value;
  const set = (ev) => {
    const next = ev.target.value.trim();
    // A browser reports a change when a redraw removes a field that somebody types in.
    if (redrawing || next === applied) return;
    applied = next;
    apply(next);
  };
  return [
    el('input', {
      type: 'search',
      list,
      placeholder,
      value,
      dataset: { filter: `traces-${name}`, applied: value },
      'aria-label': label,
      onInput: (ev) => { if (!isTyped(ev)) set(ev); },
      onChange: set,
      // After a redraw the browser does not see the kept text as a change.
      onBlur: set,
      onKeydown: (ev) => { if (ev.key === 'Enter') set(ev); },
    }),
    list ? el('datalist', { id: list }, suggestions.map((v) => el('option', { value: v }))) : null,
  ];
}

// Redraws, and keeps the field that has the focus and what was typed in it. Without
// this, a request that finishes late would interrupt somebody who types.
export function keepField(root, redraw) {
  const old = typeof document === 'undefined' ? null : document.activeElement;
  const name = old?.dataset?.filter;
  const held = name?.startsWith('traces-') && root.contains?.(old);
  const typed = held && old.dataset.applied !== undefined && old.value !== old.dataset.applied ? old.value : null;
  const caret = held && old.type === 'search' ? [old.selectionStart, old.selectionEnd] : null;
  redrawing = true;
  try { redraw(); } finally { redrawing = false; }
  const now = held ? root.querySelector(`[data-filter="${name}"]`) : null;
  if (!now) return;
  if (typed !== null) now.value = typed;
  if (caret && now.value !== old.value) return; // the page changed it, so the typing is done
  now.focus({ preventScroll: true });
  if (caret) now.setSelectionRange?.(...caret);
}

// find: { text, error, busy }; choices: { clients, models, agents }
export function renderFilters(ctx, filters, choices, find, on) {
  const { el } = ctx.ui;
  const status = el('select', { dataset: { filter: 'traces-status' }, 'aria-label': 'Filter traces by errors', onChange: (ev) => on.change({ status: ev.target.value }) },
    el('option', { value: '' }, 'All results'),
    el('option', { value: 'error' }, 'With errors'),
    ['', 'error'].includes(filters.status) ? null : el('option', { value: filters.status }, filters.status),
  );
  status.value = filters.status;
  return el('div', { class: 'form-row telemetry-filter-bar traces-filter-bar', role: 'search', 'aria-label': 'Trace filters' },
    el('form', { class: 'traces-find', onSubmit: (ev) => { ev.preventDefault?.(); on.find(); } },
      el('input', {
        type: 'search',
        list: 'traces-agents',
        placeholder: 'Agent, session or trace ID',
        value: find.text,
        dataset: { filter: 'traces-id' },
        'aria-label': 'Find the traces of an agent or a session, or one trace, by its ID',
        onInput: (ev) => {
          find.text = ev.target.value;
          if (!isTyped(ev) && (choices.agents || []).some((a) => a.id === find.text)) on.find();
        },
      }),
      el('datalist', { id: 'traces-agents' }, (choices.agents || []).map((a) => el('option', { value: a.id }, a.label))),
      el('button', { type: 'submit', class: 'btn btn-ghost btn-sm', dataset: { action: 'traces-find' }, disabled: find.busy }, find.busy ? 'Looking…' : 'Find'),
    ),
    valueField(el, 'client', 'Filter traces by client', 'All clients', filters.client, choices.clients, (v) => on.change({ client: v })),
    valueField(el, 'model', 'Filter traces by the exact name of a model', 'All models', filters.model, choices.models, (v) => on.change({ model: v })),
    status,
    valueField(el, 'tool_name', 'Filter traces by the exact name of a tool', 'Tool name', filters.tool_name, null, (v) => on.change({ tool_name: v })),
    el('label', { class: 'check-label', title: 'Client traces with no model, tokens, errors or tool calls' },
      el('input', {
        type: 'checkbox',
        checked: filters.show_internal,
        dataset: { filter: 'traces-show_internal' },
        onChange: (ev) => on.change({ internals: ev.target.checked ? '1' : '' }),
      }),
      'Show internals',
    ),
    hasFilters(filters)
      ? el('button', { type: 'button', class: 'btn btn-ghost btn-sm', dataset: { action: 'clear-traces-filters' } }, 'Clear filters')
      : null,
    find.error ? el('p', { class: 'traces-find-error', role: 'alert' }, find.error) : null,
  );
}

// Says whose traces the list shows, in words.
export function renderScope(ctx, filters, traces) {
  if (!ignoresRepo(filters)) return null;
  const { el } = ctx.ui;
  const row = traces.find((t) => t.title);
  const title = filters.session_id && row ? cleanAgentTitle(row.title) : '';
  return el('div', { class: 'deeplink-bar', role: 'status' },
    el('span', null, 'Traces of ',
      filters.agent_id ? ['agent ', el('strong', null, filters.agent_id)] : null,
      filters.agent_id && filters.session_id ? ', ' : null,
      filters.session_id ? ['session ', el('strong', { class: 'mono', title: filters.session_id }, shortId(filters.session_id))] : null,
      title ? `: ${title}` : null,
    ),
    ctx.state.repo ? el('span', { class: 'muted' }, 'In all projects, because one agent can work in several.') : null,
    el('button', { type: 'button', class: 'btn btn-ghost btn-sm', dataset: { action: 'clear-trace-deeplink' } }, 'Show all agents'),
  );
}

// Why the list is empty, and what to change.
export function emptyHint(ctx, filters, clearable) {
  const reasons = [];
  if (filters.client || filters.model || filters.status || filters.tool_name) reasons.push('clear the filters');
  if (!filters.show_internal) reasons.push('show internals');
  if (ctx.state.repo && !clearable) reasons.push('choose all projects, because many clients do not record a project');
  return `Try a longer time range${reasons.length ? `, or ${reasons.join(', or ')}` : ''}.`;
}
