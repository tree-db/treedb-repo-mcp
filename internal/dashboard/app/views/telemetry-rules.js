// Rules of the Telemetry page: what it asks the server, and how it words a call. Both versions of the page use them.

import { ignoresRepo } from './trace-filters.js';

const VALID_SUBVIEWS = ['calls', 'health', 'failures', 'clients', 'sessions', 'traces'];
export const CORE_SUBVIEWS = new Set(['calls', 'health', 'failures', 'clients']);
const TRACE_VALID_WINDOWS = new Set(['1h', '24h', '7d', '30d']);
export const CALLS_PAGE_SIZE = 30;
const CALL_SUMMARY_KEYS = ['query', 'phrase', 'name', 'names', 'symbols', 'path', 'paths', 'trace_id', 'repo'];
const CALL_SUMMARY_MAX = 120;
export const FROM_SESSION = 'Taken from the agent registered for this session. The trace itself does not record it.';
export const MAX_TOP_ERRORS = 3;
export const MAX_EMPTY_PAGES = 10;

export function normalizeSubview(raw) {
  const s = String(raw || '').trim().toLowerCase();
  return VALID_SUBVIEWS.includes(s) ? s : 'calls';
}

export function clampTraceWindow(raw) {
  const w = String(raw || '24h').trim().toLowerCase();
  if (w === 'all') {
    return { window: '30d', clamped: true, note: 'Traces window capped to 30d' };
  }
  if (w === '15m') {
    return { window: '1h', clamped: true, note: 'Traces window capped to 1h' };
  }
  if (TRACE_VALID_WINDOWS.has(w)) {
    return { window: w, clamped: false, note: '' };
  }
  return { window: '24h', clamped: false, note: '' };
}

export function getToolHealthList(dashboard) {
  const ov = dashboard?.overview;
  if (!ov || typeof ov !== 'object') return [];
  if (Array.isArray(ov.tool_health) && ov.tool_health.length > 0) return ov.tool_health;
  if (Array.isArray(ov.tool_breakdown)) return ov.tool_breakdown;
  if (Array.isArray(ov.tool_health)) return ov.tool_health;
  return [];
}

export function buildEventsQuery(state, filters, extra = {}) {
  const sp = new URLSearchParams();
  if (filters.tool) sp.set('tool', filters.tool);
  if (filters.client_name) sp.set('client_name', filters.client_name);
  if (filters.model) sp.set('model', filters.model);
  if (filters.error_type) sp.set('error_type', filters.error_type);
  if (filters.agent_id) sp.set('agent_id', filters.agent_id);
  if (filters.min_latency_ms) sp.set('min_latency_ms', String(filters.min_latency_ms));
  if (filters.errors_only) sp.set('errors_only', 'true');
  if (filters.zero_hits) sp.set('zero_hits', 'true');
  if (state.repo) sp.set('repo', state.repo);
  if (state.window) sp.set('window', state.window);
  if (state.search && state.search.trim()) sp.set('q', state.search.trim());
  sp.set('limit', String(extra.limit || 100));
  if (extra.format) sp.set('format', extra.format);
  return '/api/events?' + sp.toString();
}

export function buildDashboardQuery(state) {
  const sp = new URLSearchParams();
  sp.set('compact', '1');
  sp.set('memory', 'skip');
  if (state.window) sp.set('window', state.window);
  if (state.repo) sp.set('repo', state.repo);
  return '/api/dashboard?' + sp.toString();
}

export function buildSessionsQuery(state, filters) {
  const sp = new URLSearchParams();
  if (filters.client) sp.set('client', filters.client);
  if (filters.model) sp.set('model', filters.model);
  if (filters.agent_id) sp.set('agent_id', filters.agent_id);
  if (state.repo) sp.set('repo', state.repo);
  if (state.search && state.search.trim()) sp.set('q', state.search.trim());
  if (state.window) sp.set('window', state.window);
  sp.set('limit', '50');
  return '/api/sessions?' + sp.toString();
}

export function buildSessionCallsQuery(state, sessionId) {
  const sp = new URLSearchParams();
  sp.set('session_id', sessionId);
  if (state?.window && state.window !== 'all') {
    sp.set('window', state.window);
  }
  if (state?.repo) {
    sp.set('repo', state.repo);
  }
  return '/api/sessions/calls?' + sp.toString();
}

// older: { until, after } continues a text search with older matches.
export function buildTracesQuery(state, filters, older = null) {
  const { window: win } = clampTraceWindow(state.window);
  const sp = new URLSearchParams();
  if (filters.client) sp.set('client', filters.client);
  if (filters.tool_name) sp.set('tool_name', filters.tool_name);
  if (filters.agent_id) sp.set('agent_id', filters.agent_id);
  if (filters.session_id) sp.set('session_id', filters.session_id);
  if (state.repo && !ignoresRepo(filters)) sp.set('repo', state.repo);
  if (filters.model) sp.set('model', filters.model);
  if (filters.status) sp.set('status', filters.status);
  if (state.search && state.search.trim()) sp.set('q', state.search.trim());
  if (!filters.show_internal) sp.set('include_internal', '0');
  sp.set('window', win);
  if (older?.until) sp.set('until', older.until);
  if (older?.after) sp.set('after', older.after);
  sp.set('limit', '50');
  return '/api/traces?' + sp.toString();
}

export function buildTraceRollupsQuery(state, filters) {
  const { window: win } = clampTraceWindow(state.window);
  const sp = new URLSearchParams();
  sp.set('window', win);
  if (state.repo && !ignoresRepo(filters)) sp.set('repo', state.repo);
  if (filters.client) sp.set('client', filters.client);
  if (filters.model) sp.set('model', filters.model);
  if (filters.agent_id) sp.set('agent_id', filters.agent_id);
  if (filters.session_id) sp.set('session_id', filters.session_id);
  return '/api/traces/rollups?' + sp.toString();
}

export function fmtPct(v) {
  const n = Number(v || 0);
  if (!Number.isFinite(n) || n <= 0) return '0%';
  return `${n.toFixed(1)}%`;
}

function callArgsObject(raw) {
  const text = String(raw || '').trim();
  if (!text.startsWith('{')) return null;
  try {
    return JSON.parse(text);
  } catch {
    return null; // Previews are often cut off mid-object.
  }
}

function callArgText(value) {
  if (Array.isArray(value)) return value.map(callArgText).filter(Boolean).join(', ');
  if (value && typeof value === 'object') return callArgText(value.path ?? value.name ?? '');
  return value === undefined || value === null ? '' : String(value).trim();
}

// The text a row stood for before it was shortened. Inspect still shows it.
function callRawText(ev) {
  return String(ev?.query_preview || ev?.error_msg || ev?.args_sanitized || '');
}

// Hover text for a shortened row: the whole error, then the whole query.
export function callTitle(ev) {
  const error = ev?.is_error ? String(ev.error_msg || '').trim() : '';
  const raw = callRawText(ev).trim();
  return [error, raw === error ? '' : raw].filter(Boolean).join('\n') || null;
}

// One short line saying what a call asked for, with any error first.
export function summarizeCall(ev) {
  const raw = callRawText(ev);
  const args = callArgsObject(ev?.query_preview) || callArgsObject(ev?.args_sanitized);
  let text = '';
  for (const key of args ? CALL_SUMMARY_KEYS : []) {
    text = callArgText(args[key]);
    if (text) break;
  }
  text = text || raw;
  const error = ev?.is_error ? String(ev.error_msg || '').trim() : '';
  if (error) text = text && text !== error ? `${error} · ${text}` : error;
  text = text.replace(/\s+/g, ' ').trim();
  if (!text) return '—';
  return text.length > CALL_SUMMARY_MAX ? `${text.slice(0, CALL_SUMMARY_MAX - 1).trimEnd()}…` : text;
}

// Totals and lists stop at a scan limit. Say so instead of looking complete.
export function partialDataNote(roll, list) {
  const notes = [];
  if (roll?.truncated) {
    const n = Number(roll.total_spans || 0).toLocaleString('en-US');
    notes.push(`Partial data: totals cover the newest ${n} spans scanned, not the full window.`);
  }
  // A text search explains its own coverage next to its results.
  if (list?.has_more && !list.search && !list.older_until) {
    notes.push(`The list shows the newest ${list.traces?.length || 0} matching traces. Older ones exist.`);
  }
  if (list?.truncated && !list.search) {
    notes.push(list.older_until
      ? 'Not all steps were read, so the numbers of long traces may be too low.'
      : 'Partial list: the scan stopped early, so traces may be missing and row totals may be low.');
  }
  return notes.join(' ');
}

export function nsToMs(ns) {
  const v = Number(ns || 0);
  if (!Number.isFinite(v) || v <= 0) return 0;
  return v / 1e6;
}

// A long trace has spans in the time of several pages. It is listed on the first.
export function newOnPage(list, page) {
  const traces = Array.isArray(list?.traces) ? list.traces : [];
  return page?.seen ? traces.filter((t) => !page.seen.has(t.trace_id)) : traces;
}
