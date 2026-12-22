// The filters of the Traces page. They live in the URL, so that a link, the Back button
// and the controls always agree.
import { cleanAgentTitle } from './agents.js';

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

function select(el, name, label, all, value, options, onChange) {
  const known = options.some((o) => o.value === value);
  const node = el('select', { dataset: { filter: `traces-${name}` }, 'aria-label': label, onChange: (ev) => onChange(ev.target.value) },
    el('option', { value: '', selected: !value }, all),
    value && !known ? el('option', { value, selected: true }, value) : null,
    options.map((o) => el('option', { value: o.value, selected: o.value === value }, o.label)),
  );
  node.value = value;
  return node;
}

// find: { text, error, busy }; choices: { clients, models, agents }
export function renderFilters(ctx, filters, choices, find, on) {
  const { el } = ctx.ui;
  const named = (list) => (list || []).map((v) => ({ value: v, label: v }));
  return el('form', { class: 'form-row telemetry-filter-bar traces-filter-bar', onSubmit: (ev) => { ev.preventDefault?.(); on.find(); } },
    el('div', { class: 'traces-find' },
      el('input', {
        type: 'search',
        list: 'tracesAgents',
        placeholder: 'Agent, session or trace ID',
        value: find.text,
        dataset: { filter: 'traces-id' },
        'aria-label': 'Find the traces of an agent or a session, or one trace, by its ID',
        // Choosing a suggestion fills the field without a key press.
        onInput: (ev) => { find.text = ev.target.value; if ((choices.agents || []).some((a) => a.id === find.text)) on.find(); },
      }),
      el('datalist', { id: 'tracesAgents' }, (choices.agents || []).map((a) => el('option', { value: a.id }, a.label))),
      el('button', { type: 'submit', class: 'btn btn-ghost btn-sm', dataset: { action: 'traces-find' }, disabled: find.busy }, find.busy ? 'Looking…' : 'Find'),
    ),
    select(el, 'client', 'Filter traces by client', 'All clients', filters.client, named(choices.clients), (v) => on.change({ client: v })),
    select(el, 'model', 'Filter traces by model', 'All models', filters.model, named(choices.models), (v) => on.change({ model: v })),
    select(el, 'status', 'Filter traces by errors', 'All results', filters.status, [{ value: 'error', label: 'With errors' }], (v) => on.change({ status: v })),
    el('input', {
      type: 'search',
      placeholder: 'Tool name',
      value: filters.tool_name,
      dataset: { filter: 'traces-tool_name' },
      'aria-label': 'Filter traces by the exact name of a tool',
      onChange: (ev) => on.change({ tool_name: ev.target.value.trim() }),
    }),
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
