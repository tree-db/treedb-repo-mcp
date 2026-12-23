// The filters of the Traces page. They live in the URL, so that a link, the Back button
// and the controls always agree.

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

// Why the list is empty, and what to change.
export function emptyHint(ctx, filters, clearable) {
  const reasons = [];
  if (filters.client || filters.model || filters.status || filters.tool_name) reasons.push('clear the filters');
  if (!filters.show_internal) reasons.push('show internals');
  if (ctx.state.repo && !clearable) reasons.push('choose all projects, because many clients do not record a project');
  return `Try a longer time range${reasons.length ? `, or ${reasons.join(', or ')}` : ''}.`;
}
