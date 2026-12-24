// The filters of the Traces page. They live in the URL, so that a link, the Back button
// and the controls always agree.

const KEYS = ['session_id', 'agent_id', 'client', 'model', 'status', 'tool_name'] as const;

export interface TraceFilters {
  session_id: string;
  agent_id: string;
  client: string;
  model: string;
  status: string;
  tool_name: string;
  show_internal: boolean;
  [key: string]: string | boolean;
}

export function filtersFrom(params?: Record<string, string>): TraceFilters {
  const f: Record<string, string | boolean> = Object.fromEntries(KEYS.map((k) => [k, String(params?.[k] || '').trim()]));
  f.show_internal = params?.internals === '1';
  return f as TraceFilters;
}

// The parameters with some filters changed. An empty value removes one.
export function changeFilters(params: Record<string, string> | undefined, patch: Record<string, string>): Record<string, string> {
  const next: Record<string, string> = { ...(params || {}), ...patch };
  for (const k of ['trace_id', 'span_id', 'tab']) delete next[k];
  for (const k of Object.keys(next)) if (!next[k]) delete next[k];
  return next;
}

export const NO_FILTERS: Record<string, string> = Object.fromEntries(KEYS.map((k) => [k, '']));

export const hasFilters = (filters: Record<string, unknown>) => KEYS.some((k) => Boolean(filters[k]));

// An agent works in many repos, and most clients do not record which.
export const ignoresRepo = (filters: { session_id?: string; agent_id?: string }) => Boolean(filters.session_id || filters.agent_id);

// Whether a search text can be an ID: one word with a digit or a dash in it.
export const looksLikeId = (text: unknown) => /^(?=.*[\d-])[\w.:-]{8,}$/.test(String(text || '').trim());

export const shortId = (id: string | null | undefined) => (/^[0-9a-f-]{20,}$/i.test(id || '') ? (id || '').slice(0, 8) : id || '');

// Where a found ID leads: an open trace, or the list of one session or agent.
export function placeOf(found: { field: string; value: string }, params?: Record<string, string>): Record<string, string> {
  return found.field === 'trace_id'
    ? { ...changeFilters(params, {}), trace_id: found.value }
    : changeFilters(params, { session_id: '', agent_id: '', [found.field]: found.value });
}

// Why the list is empty, and what to change.
export function emptyHint(ctx: { state: { repo?: string } }, filters: TraceFilters, clearable: boolean): string {
  const reasons: string[] = [];
  if (filters.client || filters.model || filters.status || filters.tool_name) reasons.push('clear the filters');
  if (!filters.show_internal) reasons.push('show internals');
  if (ctx.state.repo && !clearable) reasons.push('choose all projects, because many clients do not record a project');
  return `Try a longer time range${reasons.length ? `, or ${reasons.join(', or ')}` : ''}.`;
}
