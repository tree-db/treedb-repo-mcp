// Telemetry View — 6-tab MCP Analytics Suite & Interactive Span Waterfall Trace Explorer.
// Safe DOM construction only; all interactions use delegated addEventListener.

import { tableArea } from '../components.js';
import { costTitle, fmtCost, markMatches, prettyPayload } from './telemetry-format.js';
import {
  expandTo, findSpans, flattenSpanTree, hasChildren, highlightRows, keyAction, redrawRows, rowIdFor, showRow, stepMatch,
} from './trace-rows.js';
import { cleanAgentTitle, shortModel } from './agent-rules.js';
import { duration } from './agent-facts.js';
import { NO_FILTERS, changeFilters, emptyHint, filtersFrom, ignoresRepo, keepField, looksLikeId, placeOf, renderFilters, renderScope, shortId } from './trace-filters.js';
import { matchLabel, renderTracePanel, revealInspector } from './trace-view.js';
import { MAX_INNER_STEPS, closeOverflow, firstWindow, moveWindow, shownSteps, stepText, transcriptSteps, withMergedText } from './transcript.js';

export { flattenSpanTree } from './trace-rows.js';
export { fmtCost };

const VALID_SUBVIEWS = ['calls', 'health', 'failures', 'clients', 'sessions', 'traces'];
const CORE_SUBVIEWS = new Set(['calls', 'health', 'failures', 'clients']);
const TRACE_VALID_WINDOWS = new Set(['1h', '24h', '7d', '30d']);
const CALLS_PAGE_SIZE = 30;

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

function fmtPct(v) {
  const n = Number(v || 0);
  if (!Number.isFinite(n) || n <= 0) return '0%';
  return `${n.toFixed(1)}%`;
}

// Totals and lists stop at a scan limit. Say so instead of looking complete.
function partialDataNote(roll, list) {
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

function nsToMs(ns) {
  const v = Number(ns || 0);
  if (!Number.isFinite(v) || v <= 0) return 0;
  return v / 1e6;
}

function isSubOK(sub) {
  return Boolean(sub && sub.status >= 200 && sub.status < 300 && sub.body && typeof sub.body === 'object');
}

async function fetchBatchOrParallel(api, requests, signal) {
  if (typeof api.batch === 'function') {
    return api.batch(requests, { signal });
  }
  const results = {};
  await Promise.all(requests.map(async (req) => {
    try {
      const body = await api.get(req.path, { signal });
      results[req.id] = { status: 200, body };
    } catch (err) {
      if (signal?.aborted) throw err;
      results[req.id] = { status: err?.status || 500, body: { error: err?.message || 'Request failed' } };
    }
  }));
  return { results };
}

function createInitialState() {
  return {
    mounted: false,
    ctx: null,
    sectionEl: null,
    subtabBarEl: null,
    bodyEl: null,
    onClickBound: null,
    searchTimer: null,
    activeSub: 'calls',
    linkedSessionId: '', // from the URL
    prevSub: '',
    // Monotonic per-loader request generation counters
    coreReqGen: 0,
    sessionsReqGen: 0,
    tracesReqGen: 0,
    sessionDrawerGen: 0,
    traceDetailGen: 0,
    // Core batch cache (calls / health / failures / clients)
    coreLoaded: false,
    coreKey: '',
    coreError: '',
    eventsKey: '',
    eventsError: '',
    eventsData: null,
    dashKey: '',
    dashError: '',
    dashboardData: null,
    callsLimitShown: CALLS_PAGE_SIZE,
    expandedEvents: new Set(),
    callsFilters: {
      tool: '',
      client_name: '',
      model: '',
      error_type: '',
      agent_id: '',
      min_latency_ms: '',
      errors_only: false,
      zero_hits: false,
    },
    healthSort: { col: 'count', dir: 'desc' },
    // Sessions cache
    sessionsLoaded: false,
    sessionsKey: '',
    sessionsError: '',
    sessionsData: null,
    sessionsFilters: {
      client: '',
      model: '',
      agent_id: '',
    },
    activeSessionId: '',
    sessionCallsLoading: false,
    sessionCallsError: '',
    sessionCallsData: null,
    expandedSessionCalls: new Set(),
    // Traces cache
    tracesLoaded: false,
    tracesKey: '',
    tracesError: '',
    tracesData: null,
    rollupsKey: '',
    rollupsError: '',
    rollupsData: null,
    tracesFilters: filtersFrom({}),
    traceChoices: { clients: [], models: [], agents: [], key: '' },
    nextParams: null, // from a change until the page is refreshed with it
    traceFindId: { text: '', error: '', busy: false },
    idMatchGen: 0,
    idMatch: null, // what the search text identifies
    deepLinkTraceId: '',
    activeTraceId: '',
    traceTreeLoading: false,
    traceTreeError: '',
    traceTreeData: null,
    selectedSpanId: '',
    spanCache: new Map(),
    spanSettleTimer: null,
    urlSpanId: '',
    traceRows: [],
    tracesOlder: null,
    traceCollapsed: new Set(),
    traceFind: '',
    traceZoomId: '',
    spanRequest: null,
    traceTab: 'timeline',
    transcript: null,
    traceScrollTop: 0,
  };
}

let st = createInitialState();

function isStandaloneMode(ctx) {
  return ctx?.state?.overview?.mode === 'memory-serve' || ctx?.state?.mode === 'memory-serve';
}

function coreCacheKey(state, filters) {
  return JSON.stringify([
    state.repo || '',
    state.window || '24h',
    (state.search || '').trim(),
    filters.tool,
    filters.client_name,
    filters.model,
    filters.error_type,
    filters.agent_id,
    filters.min_latency_ms,
    filters.errors_only,
    filters.zero_hits,
  ]);
}

function dashScopeKey(state) {
  return JSON.stringify([state.repo || '', state.window || '24h']);
}

function sessionsScopeKey(state, filters) {
  return buildSessionsQuery(state, filters);
}

// An older page belongs to one list. Changing the text or a filter starts at the newest again.
// It holds { scope, until, after }, and in a list without a text search also the number of
// the page, the traces of the pages before, and the page before.
function olderPage(state, filters) {
  if (st.tracesOlder && st.tracesOlder.scope !== buildTracesQuery(state, filters)) st.tracesOlder = null;
  return st.tracesOlder;
}

function tracesScopeKey(state, filters) {
  return buildTracesQuery(state, filters, olderPage(state, filters));
}

function rollupsScopeKey(state, filters) {
  return buildTraceRollupsQuery(state, filters);
}

function renderStandaloneNotice(ctx) {
  const { el, clearAndAppend, emptyState } = ctx.ui;
  clearAndAppend(ctx.root, [
    el('section', { id: 'eventsSection', class: 'panel-card telemetry-view', 'data-view': 'telemetry' },
      el('div', { class: 'panel-head' },
        el('h2', { class: 'panel-title' }, 'Telemetry & Traces'),
        el('span', { class: 'badge' }, 'Standalone Mode'),
      ),
      emptyState(
        'Telemetry is disabled in standalone memory-serve mode',
        'Multi-repo MCP tool analytics, session call logs, and OpenTelemetry trace exploration require the full multi-repo daemon.',
      ),
    ),
  ]);
  ctx.ui.setSearchSummary(0, null);
}

function renderInlineErrorBanner(ctx, message) {
  const { el } = ctx.ui;
  return el('div', { class: 'telemetry-error-banner', role: 'alert' },
    el('span', { class: 'telemetry-error-text' }, `Refresh failed: ${message || 'Unexpected error'} — showing last good snapshot.`),
    el('button', { type: 'button', class: 'btn btn-ghost btn-sm', dataset: { action: 'retry-active' } }, 'Retry'),
  );
}

function renderSubtabBar(ctx) {
  if (!st.subtabBarEl) return;
  const { el, clearAndAppend } = ctx.ui;
  const failureCount = Array.isArray(st.dashboardData?.overview?.failure_groups)
    ? st.dashboardData.overview.failure_groups.length
    : 0;

  const tabs = [
    { id: 'calls', label: 'Call Log' },
    { id: 'health', label: 'Tool Health' },
    { id: 'failures', label: 'Failure Groups', badge: failureCount > 0 ? String(failureCount) : '' },
    { id: 'clients', label: 'Clients & Models' },
    { id: 'sessions', label: 'Sessions' },
    { id: 'traces', label: 'Traces' },
  ];

  const nodes = tabs.map((t) => {
    const selected = st.activeSub === t.id;
    return el('button', {
      type: 'button',
      role: 'tab',
      class: 'subtab-btn',
      'aria-selected': String(selected),
      dataset: { subview: t.id },
    },
      t.label,
      t.badge ? el('span', { class: 'badge badge-danger' }, t.badge) : null,
    );
  });
  clearAndAppend(st.subtabBarEl, nodes);
}

const CALL_SUMMARY_KEYS = ['query', 'phrase', 'name', 'names', 'symbols', 'path', 'paths', 'trace_id', 'repo'];
const CALL_SUMMARY_MAX = 120;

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
function callTitle(ev) {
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

function renderCallInspectorBlock(ctx, ev) {
  const { el } = ctx.ui;
  const parts = [];
  if (ev.args_sanitized) {
    parts.push(el('div', { class: 'inspector-field' },
      el('div', { class: 'inspector-label' }, 'Arguments'),
      el('pre', { class: 'json-pre', role: 'group', 'aria-label': 'Arguments', dataset: { payload: 'arguments' } }, prettyPayload(ev.args_sanitized)),
    ));
  }
  if (ev.query_preview && !String(ev.args_sanitized || '').startsWith(ev.query_preview)) {
    parts.push(el('div', { class: 'inspector-field' },
      el('div', { class: 'inspector-label' }, 'Query'),
      el('pre', { class: 'json-pre', role: 'group', 'aria-label': 'Query', dataset: { payload: 'query' } }, prettyPayload(ev.query_preview)),
    ));
  }
  if (ev.response_preview) {
    parts.push(el('div', { class: 'inspector-field' },
      el('div', { class: 'inspector-label' }, 'Response Preview'),
      el('pre', { class: 'json-pre', role: 'group', 'aria-label': 'Response preview', dataset: { payload: 'response' } }, prettyPayload(ev.response_preview)),
    ));
  }
  if (ev.fallback_note) {
    parts.push(el('div', { class: 'inspector-field' },
      el('div', { class: 'inspector-label' }, 'Fallback Note'),
      el('pre', { class: 'json-pre', role: 'group', 'aria-label': 'Fallback note', dataset: { payload: 'note' } }, String(ev.fallback_note)),
    ));
  }
  if (ev.is_error || ev.error_msg || ev.error_type) {
    parts.push(el('div', { class: 'inspector-field' },
      el('div', { class: 'inspector-label' }, `Error${ev.error_type ? ` (${ev.error_type})` : ''}`),
      el('pre', { class: 'json-pre json-pre-danger', role: 'group', 'aria-label': 'Error', dataset: { payload: 'error' } }, String(ev.error_msg || ev.error_type || 'Unknown error')),
    ));
  }
  if (parts.length === 0) {
    parts.push(el('div', { class: 'muted' }, 'No payload preview captured for this call.'));
  }
  return el('div', { class: 'call-inspector-box' }, parts);
}

function renderCallsTab(ctx) {
  const { el, clearAndAppend, fmtDur, fmtTokens, relTime, fmtLocalTime, emptyState, errorState, renderPagination } = ctx.ui;
  const nodes = [];
  const evScope = coreCacheKey(ctx.state, st.callsFilters);
  const dbScope = dashScopeKey(ctx.state);
  const hasEventsForScope = Boolean(st.eventsData && st.eventsKey === evScope);
  const hasDashForScope = Boolean(st.dashboardData && st.dashKey === dbScope);

  if (st.eventsError && !hasEventsForScope && !hasDashForScope) {
    ctx.ui.setSearchSummary(0, null);
    clearAndAppend(st.bodyEl, errorState(st.eventsError, () => void loadCoreBatch(ctx)));
    return;
  }

  if (st.eventsError && hasEventsForScope) {
    nodes.push(renderInlineErrorBanner(ctx, st.eventsError));
  } else if (st.dashError) {
    nodes.push(renderInlineErrorBanner(ctx, st.dashError));
  }

  // Calm top-6 clickable tool summary cards from authoritative server-computed tool_health / tool_breakdown
  const toolHealth = hasDashForScope
    ? [...getToolHealthList(st.dashboardData)].sort((a, b) => Number(b.count || 0) - Number(a.count || 0))
    : [];
  const top6 = toolHealth.slice(0, 6);
  if (top6.length > 0) {
    nodes.push(el('div', { class: 'panel-card' },
      el('div', { class: 'panel-head' },
        el('h3', { class: 'panel-title' }, 'Top Tools'),
        el('button', {
          type: 'button',
          class: 'btn btn-ghost btn-sm',
          dataset: { action: 'view-all-tools' },
        }, `View all tools (${toolHealth.length})`),
      ),
      el('div', { class: 'tool-summary-grid' },
        top6.map((t) => {
          const active = st.callsFilters.tool === t.tool;
          const hasErr = Number(t.errors || 0) > 0;
          return el('button', {
            type: 'button',
            class: `tool-summary-card${active ? ' is-active' : ''}`,
            dataset: { tool: t.tool },
          },
            el('div', { class: 'tool-card-head' },
              el('span', { class: 'mono tool-card-name' }, t.tool),
              hasErr
                ? el('span', { class: 'badge badge-danger' }, `${t.errors} err`)
                : el('span', { class: 'badge badge-ok' }, 'ok'),
            ),
            el('div', { class: 'tool-card-metrics tabular' },
              el('span', null, `${t.count || 0} calls`),
              el('span', { class: 'muted' }, `p50 ${fmtDur(t.p50_ms)} · p95 ${fmtDur(t.p95_ms)}`),
            ),
          );
        }),
      ),
    ));
  }

  // Filter bar + Export CSV link
  const events = Array.isArray(st.eventsData?.events) ? st.eventsData.events : [];
  const csvHref = buildEventsQuery(ctx.state, st.callsFilters, { format: 'csv', limit: 500 });
  const hasAnyFilter = Boolean(
    st.callsFilters.tool || st.callsFilters.client_name || st.callsFilters.model ||
    st.callsFilters.error_type || st.callsFilters.agent_id || st.callsFilters.min_latency_ms ||
    st.callsFilters.errors_only || st.callsFilters.zero_hits,
  );

  nodes.push(el('div', { class: 'panel-card' },
    el('div', { class: 'panel-head' },
      el('h3', { class: 'panel-title' }, 'MCP Call Log'),
      el('div', { class: 'panel-actions' },
        hasAnyFilter
          ? el('button', { type: 'button', class: 'btn btn-ghost btn-sm', dataset: { action: 'clear-calls-filters' } }, 'Clear filters')
          : null,
        el('a', {
          class: 'btn btn-ghost btn-sm',
          href: csvHref,
          download: 'treedb-mcp-events.csv',
        }, 'Export CSV'),
      ),
    ),
    el('form', { class: 'form-row telemetry-filter-bar', onSubmit: (ev) => ev.preventDefault() },
      el('input', {
        type: 'text',
        placeholder: 'Tool (e.g. search_code)',
        value: st.callsFilters.tool,
        dataset: { filter: 'calls-tool' },
        'aria-label': 'Filter by tool',
      }),
      el('input', {
        type: 'text',
        placeholder: 'Client (e.g. claude-code)',
        value: st.callsFilters.client_name,
        dataset: { filter: 'calls-client_name' },
        'aria-label': 'Filter by client',
      }),
      el('input', {
        type: 'text',
        placeholder: 'Model',
        value: st.callsFilters.model,
        dataset: { filter: 'calls-model' },
        'aria-label': 'Filter by model',
      }),
      el('input', {
        type: 'text',
        placeholder: 'Error type',
        value: st.callsFilters.error_type,
        dataset: { filter: 'calls-error_type' },
        'aria-label': 'Filter by error type',
      }),
      el('input', {
        type: 'text',
        placeholder: 'Agent ID',
        value: st.callsFilters.agent_id,
        dataset: { filter: 'calls-agent_id' },
        'aria-label': 'Filter by agent ID',
      }),
      el('input', {
        type: 'number',
        placeholder: 'Min ms',
        min: '0',
        value: st.callsFilters.min_latency_ms,
        dataset: { filter: 'calls-min_latency_ms' },
        class: 'input-narrow',
        'aria-label': 'Minimum latency ms',
      }),
      el('label', { class: 'check-inline' },
        el('input', {
          type: 'checkbox',
          checked: st.callsFilters.errors_only || false,
          dataset: { filter: 'calls-errors_only' },
        }),
        'Errors only',
      ),
      el('label', { class: 'check-inline' },
        el('input', {
          type: 'checkbox',
          checked: st.callsFilters.zero_hits || false,
          dataset: { filter: 'calls-zero_hits' },
        }),
        'Zero hits',
      ),
      el('button', {
        type: 'button',
        class: 'btn btn-primary btn-sm',
        dataset: { action: 'apply-calls-filters' },
      }, 'Apply'),
    ),
    renderCallsTable(ctx),
  ));

  if (st.eventsError && !hasEventsForScope) {
    ctx.ui.setSearchSummary(0, null);
  } else {
    const shown = Math.min(events.length, st.callsLimitShown);
    ctx.ui.setSearchSummary(shown, events.length, 'calls');
  }
  clearAndAppend(st.bodyEl, nodes);

  function renderCallsTable() {
    if (st.eventsError && !hasEventsForScope) {
      return errorState(st.eventsError, () => void loadCoreBatch(ctx));
    }
    if (events.length === 0) {
      return emptyState('No MCP calls match the current filters', 'Try widening the time window or clearing filters.');
    }
    const visible = events.slice(0, st.callsLimitShown);
    const tbodyRows = [];
    for (let i = 0; i < visible.length; i++) {
      const ev = visible[i];
      const key = ev.id || `ev-${i}`;
      const expanded = st.expandedEvents.has(key);
      const repoLabel = ev.repo || (Array.isArray(ev.repos) ? ev.repos.join(', ') : '') || '—';
      const clientLabel = [ev.client_name, ev.agent_id].filter(Boolean).join(' · ') || '—';
      const totalTokens = Number(ev.est_req_tokens || 0) + Number(ev.est_resp_tokens || 0);

      tbodyRows.push(el('tr', { class: ev.is_error ? 'row-error' : '', dataset: { row: ev.id } },
        el('td', { class: 'mono col-time', title: fmtLocalTime(ev.created_at_iso || ev.created_at) }, relTime(ev.created_at_iso || ev.created_at)),
        el('td', { class: 'mono col-tool' },
          el('button', { type: 'button', class: 'link-btn mono', dataset: { tool: ev.tool || '' } }, ev.tool || '—'),
        ),
        el('td', { class: 'mono col-repo' }, repoLabel),
        el('td', { class: 'col-query' },
          el('div', { class: 'query-cell-wrap' },
            el('span', { class: 'query-preview-text mono', title: callTitle(ev) }, summarizeCall(ev)),
            el('button', {
              type: 'button',
              class: 'btn btn-ghost btn-sm',
              dataset: { toggleEvent: key },
              'aria-expanded': String(expanded),
            }, expanded ? 'Hide' : 'Inspect'),
          ),
          expanded ? renderCallInspectorBlock(ctx, ev) : null,
        ),
        el('td', { class: 'col-client' },
          el('div', null, clientLabel),
          ev.model ? el('div', { class: 'muted mono text-xs' }, ev.model) : null,
        ),
        el('td', { class: 'num tabular col-hits' }, String(ev.hits ?? 0)),
        el('td', { class: 'num tabular col-tokens' }, fmtTokens(totalTokens)),
        el('td', { class: 'num tabular col-lat' }, fmtDur(ev.latency_ms)),
        el('td', { class: 'col-status' },
          ev.is_error
            ? el('span', { class: 'badge badge-danger' }, ev.error_type || 'error')
            : (ev.zero_hits
              ? el('span', { class: 'badge badge-warn' }, '0 hits')
              : el('span', { class: 'badge badge-ok' }, 'ok')),
        ),
      ));
    }

    const pager = renderPagination(visible.length, events.length, () => {
      st.callsLimitShown += CALLS_PAGE_SIZE;
      renderActiveTab(ctx);
    });
    const limitCaption = !pager && events.length >= 100
      ? el('div', { class: 'pagination-bar muted text-xs' }, 'Showing latest 100 matching calls — refine filters or Export CSV for more.')
      : null;

    return el('div', null,
      el('div', tableArea('Calls'),
        el('table', { class: 'data-table calls-table' },
          el('thead', null,
            el('tr', null,
              el('th', { scope: 'col', class: 'col-time' }, 'Time'),
              el('th', { scope: 'col', class: 'col-tool' }, 'Tool'),
              el('th', { scope: 'col', class: 'col-repo' }, 'Repo'),
              el('th', { scope: 'col', class: 'col-query' }, 'Query / Call Inspector'),
              el('th', { scope: 'col', class: 'col-client' }, 'Client / Agent'),
              el('th', { scope: 'col', class: 'num col-hits' }, 'Hits'),
              el('th', { scope: 'col', class: 'num col-tokens' }, 'Tokens'),
              el('th', { scope: 'col', class: 'num col-lat' }, 'Latency'),
              el('th', { scope: 'col', class: 'col-status' }, 'Status'),
            ),
          ),
          el('tbody', null, tbodyRows),
        ),
      ),
      pager,
      limitCaption,
    );
  }
}

function renderHealthTab(ctx) {
  const { el, clearAndAppend, fmtDur, fmtTokens, emptyState, errorState } = ctx.ui;
  const nodes = [];
  const dbScope = dashScopeKey(ctx.state);
  const hasDashForScope = Boolean(st.dashboardData && st.dashKey === dbScope);

  if (st.dashError && !hasDashForScope) {
    ctx.ui.setSearchSummary(0, null);
    clearAndAppend(st.bodyEl, errorState(st.dashError, () => void loadCoreBatch(ctx)));
    return;
  }
  if (st.dashError && hasDashForScope) {
    nodes.push(renderInlineErrorBanner(ctx, st.dashError));
  }

  const allTools = getToolHealthList(st.dashboardData);
  const descs = st.dashboardData?.tool_descriptions || {};
  const q = (ctx.state.search || '').trim().toLowerCase();
  const filtered = allTools.filter((t) => {
    if (!q) return true;
    const name = String(t.tool || '').toLowerCase();
    const desc = String(descs[t.tool] || '').toLowerCase();
    return name.includes(q) || desc.includes(q);
  });

  const { col, dir } = st.healthSort;
  const mult = dir === 'asc' ? 1 : -1;
  const sorted = [...filtered].sort((a, b) => {
    if (col === 'tool') return String(a.tool || '').localeCompare(String(b.tool || '')) * mult;
    const va = col === 'tokens'
      ? Number(a.total_req_tokens || 0) + Number(a.total_resp_tokens || 0)
      : Number(a[col] || 0);
    const vb = col === 'tokens'
      ? Number(b.total_req_tokens || 0) + Number(b.total_resp_tokens || 0)
      : Number(b[col] || 0);
    return (va - vb) * mult;
  });

  const sortHeader = (id, label, isNum = true) => {
    const arrow = col === id ? (dir === 'asc' ? ' ↑' : ' ↓') : '';
    return el('th', { scope: 'col', class: isNum ? 'num' : '' },
      el('button', { type: 'button', class: 'sort-btn', dataset: { sortCol: id } }, `${label}${arrow}`),
    );
  };

  let content;
  if (sorted.length === 0) {
    content = emptyState('No tool metrics recorded in this window', 'Invoke MCP tools or widen the global window to populate tool health.');
  } else {
    content = el('div', tableArea('Tool health'),
      el('table', { class: 'data-table health-table' },
        el('thead', null,
          el('tr', { dataset: { row: 'headings' } },
            sortHeader('tool', 'Tool', false),
            el('th', { scope: 'col', class: 'col-desc' }, 'Description'),
            sortHeader('count', 'Calls'),
            sortHeader('errors', 'Errors'),
            sortHeader('error_rate_pct', 'Error %'),
            sortHeader('zero_hits', 'Zero Hits'),
            sortHeader('p50_ms', 'P50'),
            sortHeader('p95_ms', 'P95'),
            sortHeader('tokens', 'Tokens'),
          ),
        ),
        el('tbody', null,
          sorted.map((t) => {
            const totalTok = Number(t.total_req_tokens || 0) + Number(t.total_resp_tokens || 0);
            const errRate = Number(t.error_rate_pct || 0);
            return el('tr', { dataset: { row: t.tool } },
              el('td', { class: 'mono' },
                el('button', { type: 'button', class: 'link-btn mono', dataset: { tool: t.tool || '' } }, t.tool || '—'),
              ),
              el('td', { class: 'muted col-desc' }, descs[t.tool] || '—'),
              el('td', { class: 'num tabular' }, String(t.count || 0)),
              el('td', { class: 'num tabular' },
                Number(t.errors || 0) > 0
                  ? el('span', { class: 'badge badge-danger' }, String(t.errors))
                  : '0',
              ),
              el('td', { class: 'num tabular' },
                errRate >= 5
                  ? el('span', { class: 'badge badge-danger' }, fmtPct(errRate))
                  : fmtPct(errRate),
              ),
              el('td', { class: 'num tabular' }, String(t.zero_hits || 0)),
              el('td', { class: 'num tabular' }, fmtDur(t.p50_ms)),
              el('td', { class: 'num tabular' }, fmtDur(t.p95_ms)),
              el('td', { class: 'num tabular' }, fmtTokens(totalTok)),
            );
          }),
        ),
      ),
    );
  }

  nodes.push(el('div', { class: 'panel-card' },
    el('div', { class: 'panel-head' },
      el('h3', { class: 'panel-title' }, 'Tool Health & Latency'),
      el('span', { class: 'muted text-xs' }, 'Click any tool to filter the Call Log'),
    ),
    content,
  ));

  ctx.ui.setSearchSummary(sorted.length, allTools.length, 'tools');
  clearAndAppend(st.bodyEl, nodes);
}

function renderFailuresTab(ctx) {
  const { el, clearAndAppend, relTime, fmtLocalTime, emptyState, errorState } = ctx.ui;
  const nodes = [];
  const dbScope = dashScopeKey(ctx.state);
  const hasDashForScope = Boolean(st.dashboardData && st.dashKey === dbScope);

  if (st.dashError && !hasDashForScope) {
    ctx.ui.setSearchSummary(0, null);
    clearAndAppend(st.bodyEl, errorState(st.dashError, () => void loadCoreBatch(ctx)));
    return;
  }
  if (st.dashError && hasDashForScope) {
    nodes.push(renderInlineErrorBanner(ctx, st.dashError));
  }

  const allGroups = Array.isArray(st.dashboardData?.overview?.failure_groups)
    ? st.dashboardData.overview.failure_groups
    : [];
  const q = (ctx.state.search || '').trim().toLowerCase();
  const filtered = allGroups.filter((g) => {
    if (!q) return true;
    return (
      String(g.error_type || '').toLowerCase().includes(q) ||
      String(g.tool || '').toLowerCase().includes(q) ||
      String(g.sample_error || '').toLowerCase().includes(q)
    );
  });

  let content;
  if (filtered.length === 0) {
    content = emptyState('No failure groups in this window', 'All recorded MCP tool calls succeeded or no errors matched your search.');
  } else {
    content = el('div', tableArea('Failure groups'),
      el('table', { class: 'data-table failures-table' },
        el('thead', null,
          el('tr', null,
            el('th', { scope: 'col', class: 'col-err-type' }, 'Error Type'),
            el('th', { scope: 'col', class: 'col-tool' }, 'Affected Tool'),
            el('th', { scope: 'col', class: 'num col-count' }, 'Count'),
            el('th', { scope: 'col', class: 'col-sample' }, 'Sample Message'),
            el('th', { scope: 'col', class: 'col-time' }, 'Last Seen'),
            el('th', { scope: 'col', class: 'col-action' }, 'Action'),
          ),
        ),
        el('tbody', null,
          filtered.map((g) => el('tr', { dataset: { row: `${g.error_type} ${g.tool}` } },
            el('td', null, el('span', { class: 'badge badge-danger' }, g.error_type || 'error')),
            el('td', { class: 'mono' }, g.tool || '—'),
            el('td', { class: 'num tabular' }, String(g.count || 0)),
            el('td', { class: 'mono col-sample' }, g.sample_error || '—'),
            el('td', { class: 'mono col-time', title: fmtLocalTime(g.last_seen_iso || g.last_seen_at) }, relTime(g.last_seen_iso || g.last_seen_at)),
            el('td', { class: 'col-action' },
              el('button', {
                type: 'button',
                class: 'btn btn-ghost btn-sm',
                dataset: { errorType: g.error_type || '', errorTool: g.tool || '' },
              }, 'Inspect calls'),
            ),
          )),
        ),
      ),
    );
  }

  nodes.push(el('div', { class: 'panel-card' },
    el('div', { class: 'panel-head' },
      el('h3', { class: 'panel-title' }, 'Failure Groups'),
      el('span', { class: 'muted text-xs' }, `${allGroups.length} distinct failure groups`),
    ),
    content,
  ));

  ctx.ui.setSearchSummary(filtered.length, allGroups.length, 'failure groups');
  clearAndAppend(st.bodyEl, nodes);
}

function renderClientsTab(ctx) {
  const { el, clearAndAppend, fmtDur, fmtTokens, emptyState, errorState } = ctx.ui;
  const nodes = [];
  const dbScope = dashScopeKey(ctx.state);
  const hasDashForScope = Boolean(st.dashboardData && st.dashKey === dbScope);

  if (st.dashError && !hasDashForScope) {
    ctx.ui.setSearchSummary(0, null);
    clearAndAppend(st.bodyEl, errorState(st.dashError, () => void loadCoreBatch(ctx)));
    return;
  }
  if (st.dashError && hasDashForScope) {
    nodes.push(renderInlineErrorBanner(ctx, st.dashError));
  }

  const allClients = Array.isArray(st.dashboardData?.overview?.client_breakdown)
    ? st.dashboardData.overview.client_breakdown
    : [];
  const allModels = Array.isArray(st.dashboardData?.overview?.model_breakdown)
    ? st.dashboardData.overview.model_breakdown
    : [];

  const q = (ctx.state.search || '').trim().toLowerCase();
  const clients = allClients.filter((c) => !q || String(c.client_name || '').toLowerCase().includes(q) || String(c.harness || '').toLowerCase().includes(q));
  const models = allModels.filter((m) => !q || String(m.model || '').toLowerCase().includes(q));

  const clientCard = el('div', { class: 'panel-card' },
    el('div', { class: 'panel-head' },
      el('h3', { class: 'panel-title' }, 'Clients & Harnesses'),
      el('span', { class: 'badge' }, String(clients.length)),
    ),
    clients.length === 0
      ? emptyState('No client metrics recorded')
      : el('div', tableArea('Clients'),
        el('table', { class: 'data-table breakdown-table' },
          el('thead', null,
            el('tr', null,
              el('th', { scope: 'col' }, 'Client'),
              el('th', { scope: 'col', class: 'num' }, 'Calls'),
              el('th', { scope: 'col', class: 'num' }, 'Errors'),
              el('th', { scope: 'col', class: 'num' }, 'P50 / P95'),
              el('th', { scope: 'col', class: 'num' }, 'Tokens'),
            ),
          ),
          el('tbody', null,
            clients.map((c) => {
              const totalTok = Number(c.total_req_tokens || 0) + Number(c.total_resp_tokens || 0);
              return el('tr', { dataset: { row: `${c.client_name} ${c.harness || ''}` } },
                el('td', null,
                  el('button', { type: 'button', class: 'link-btn mono', dataset: { clientFilter: c.client_name || '' } }, c.client_name || 'unknown'),
                  c.harness ? el('div', { class: 'muted text-xs' }, c.harness) : null,
                ),
                el('td', { class: 'num tabular' }, String(c.count || 0)),
                el('td', { class: 'num tabular' },
                  Number(c.errors || 0) > 0
                    ? el('span', { class: 'badge badge-danger' }, `${c.errors} (${fmtPct(c.error_rate_pct)})`)
                    : '0',
                ),
                el('td', { class: 'num tabular' }, `${fmtDur(c.p50_ms)} / ${fmtDur(c.p95_ms)}`),
                el('td', { class: 'num tabular' }, fmtTokens(totalTok)),
              );
            }),
          ),
        ),
      ),
  );

  const modelCard = el('div', { class: 'panel-card' },
    el('div', { class: 'panel-head' },
      el('h3', { class: 'panel-title' }, 'Models'),
      el('span', { class: 'badge' }, String(models.length)),
    ),
    models.length === 0
      ? emptyState('No models here', 'MCP calls do not name a model. The Overview page shows cost by model from traces.',
        { label: 'Open Overview', onClick: () => ctx.ui.navigate('home') })
      : el('div', tableArea('Models'),
        el('table', { class: 'data-table breakdown-table' },
          el('thead', null,
            el('tr', null,
              el('th', { scope: 'col' }, 'Model'),
              el('th', { scope: 'col', class: 'num' }, 'Calls'),
              el('th', { scope: 'col', class: 'num' }, 'Errors'),
              el('th', { scope: 'col', class: 'num' }, 'P50 / P95'),
              el('th', { scope: 'col', class: 'num' }, 'Tokens'),
            ),
          ),
          el('tbody', null,
            models.map((m) => {
              const totalTok = Number(m.total_req_tokens || 0) + Number(m.total_resp_tokens || 0);
              return el('tr', { dataset: { row: m.model } },
                el('td', { class: 'mono' },
                  el('button', { type: 'button', class: 'link-btn mono', dataset: { modelFilter: m.model || '' } }, m.model || 'unknown'),
                ),
                el('td', { class: 'num tabular' }, String(m.count || 0)),
                el('td', { class: 'num tabular' },
                  Number(m.errors || 0) > 0
                    ? el('span', { class: 'badge badge-danger' }, `${m.errors} (${fmtPct(m.error_rate_pct)})`)
                    : '0',
                ),
                el('td', { class: 'num tabular' }, `${fmtDur(m.p50_ms)} / ${fmtDur(m.p95_ms)}`),
                el('td', { class: 'num tabular' }, fmtTokens(totalTok)),
              );
            }),
          ),
        ),
      ),
  );

  nodes.push(el('div', { class: 'clients-models-grid' }, clientCard, modelCard));
  ctx.ui.setSearchSummary(clients.length + models.length, allClients.length + allModels.length, 'entries');
  clearAndAppend(st.bodyEl, nodes);
}

function renderSessionDrawer(ctx) {
  if (!st.activeSessionId) return null;
  const { el, fmtDur, relTime, fmtLocalTime, skeletonRows, errorState, emptyState } = ctx.ui;

  let body;
  if (st.sessionCallsLoading) {
    body = skeletonRows(4);
  } else if (st.sessionCallsError) {
    body = errorState(st.sessionCallsError, () => void loadSessionCalls(ctx, st.activeSessionId));
  } else {
    const calls = Array.isArray(st.sessionCallsData?.calls) ? st.sessionCallsData.calls : [];
    if (calls.length === 0) {
      body = emptyState('No calls recorded for this session');
    } else {
      const cut = calls.length >= 200; // as many as the server sends
      body = [cut ? el('p', { class: 'muted' }, `The newest ${calls.length} calls.`) : null, el('div', tableArea('Calls in this session'),
        el('table', { class: 'data-table calls-table' },
          el('thead', null,
            el('tr', null,
              el('th', { scope: 'col', class: 'col-time' }, 'Time'),
              el('th', { scope: 'col', class: 'col-tool' }, 'Tool'),
              el('th', { scope: 'col', class: 'col-repo' }, 'Repo'),
              el('th', { scope: 'col', class: 'col-query' }, 'Query / Payload'),
              el('th', { scope: 'col', class: 'num col-hits' }, 'Hits'),
              el('th', { scope: 'col', class: 'num col-lat' }, 'Latency'),
              el('th', { scope: 'col', class: 'col-status' }, 'Status'),
            ),
          ),
          el('tbody', null,
            calls.map((c, idx) => {
              const key = `sess-${c.id || idx}`;
              const expanded = st.expandedSessionCalls.has(key);
              return el('tr', { class: c.is_error ? 'row-error' : '', dataset: { row: c.id } },
                el('td', { class: 'mono col-time', title: fmtLocalTime(c.created_at_iso || c.created_at) }, relTime(c.created_at_iso || c.created_at)),
                el('td', { class: 'mono col-tool' }, c.tool || '—'),
                el('td', { class: 'mono col-repo' }, c.repo || '—'),
                el('td', { class: 'col-query' },
                  el('div', { class: 'query-cell-wrap' },
                    el('span', { class: 'query-preview-text mono', title: callTitle(c) }, summarizeCall(c)),
                    el('button', {
                      type: 'button',
                      class: 'btn btn-ghost btn-sm',
                      dataset: { toggleSessionCall: key },
                      'aria-expanded': String(expanded),
                    }, expanded ? 'Hide' : 'Inspect'),
                  ),
                  expanded ? renderCallInspectorBlock(ctx, c) : null,
                ),
                el('td', { class: 'num tabular col-hits' }, String(c.hits ?? 0)),
                el('td', { class: 'num tabular col-lat' }, fmtDur(c.latency_ms)),
                el('td', { class: 'col-status' },
                  c.is_error
                    ? el('span', { class: 'badge badge-danger' }, c.error_type || 'error')
                    : el('span', { class: 'badge badge-ok' }, 'ok'),
                ),
              );
            }),
          ),
        ),
      )];
    }
  }

  return el('div', { class: 'panel-card session-drawer', 'data-drawer-session': st.activeSessionId },
    el('div', { class: 'panel-head' },
      el('div', { class: 'drawer-head-title' },
        el('h3', { class: 'panel-title' }, 'Session Trace Drawer'),
        el('span', { class: 'badge mono' }, st.activeSessionId),
      ),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        dataset: { action: 'close-session-drawer' },
      }, 'Close'),
    ),
    body,
  );
}

function renderSessionsTab(ctx) {
  const { el, clearAndAppend, fmtDur, fmtTokens, relTime, fmtLocalTime, emptyState, errorState } = ctx.ui;
  const nodes = [];
  const sessScope = sessionsScopeKey(ctx.state, st.sessionsFilters);
  const hasSessForScope = Boolean(st.sessionsData && st.sessionsKey === sessScope);

  if (st.sessionsError && !hasSessForScope) {
    ctx.ui.setSearchSummary(0, null);
    // The calls of a linked session do not need the list.
    const linked = st.activeSessionId === st.linkedSessionId ? renderSessionDrawer(ctx) : null;
    clearAndAppend(st.bodyEl, [linked, errorState(st.sessionsError, () => void loadSessions(ctx))]);
    return;
  }
  if (st.sessionsError && hasSessForScope) {
    nodes.push(renderInlineErrorBanner(ctx, st.sessionsError));
  }

  const sessions = Array.isArray(st.sessionsData?.sessions) ? st.sessionsData.sessions : [];
  const hasFilter = Boolean(st.sessionsFilters.client || st.sessionsFilters.model || st.sessionsFilters.agent_id);

  nodes.push(el('div', { class: 'panel-card' },
    el('div', { class: 'panel-head' },
      el('h3', { class: 'panel-title' }, 'Call-by-Call Sessions'),
      hasFilter
        ? el('button', { type: 'button', class: 'btn btn-ghost btn-sm', dataset: { action: 'clear-sessions-filters' } }, 'Clear filters')
        : null,
    ),
    el('form', { class: 'form-row telemetry-filter-bar', onSubmit: (ev) => ev.preventDefault() },
      el('input', {
        type: 'text',
        placeholder: 'Client (e.g. claude-code)',
        value: st.sessionsFilters.client,
        dataset: { filter: 'sessions-client' },
        'aria-label': 'Filter sessions by client',
      }),
      el('input', {
        type: 'text',
        placeholder: 'Model',
        value: st.sessionsFilters.model,
        dataset: { filter: 'sessions-model' },
        'aria-label': 'Filter sessions by model',
      }),
      el('input', {
        type: 'text',
        placeholder: 'Agent ID',
        value: st.sessionsFilters.agent_id,
        dataset: { filter: 'sessions-agent_id' },
        'aria-label': 'Filter sessions by agent ID',
      }),
      el('button', {
        type: 'button',
        class: 'btn btn-primary btn-sm',
        dataset: { action: 'apply-sessions-filters' },
      }, 'Apply'),
    ),
    sessions.length === 0
      ? emptyState('No sessions found in this window', 'Try widening the global window or clearing filters.')
      : el('div', tableArea('Sessions'),
        el('table', { class: 'data-table sessions-table' },
          el('thead', null,
            el('tr', null,
              el('th', { scope: 'col' }, 'Session'),
              el('th', { scope: 'col' }, 'Agent / Client'),
              el('th', { scope: 'col' }, 'Model'),
              el('th', { scope: 'col' }, 'Repos'),
              el('th', { scope: 'col', class: 'num' }, 'Calls'),
              el('th', { scope: 'col', class: 'num' }, 'Errors'),
              el('th', { scope: 'col', class: 'num' }, 'Duration'),
              el('th', { scope: 'col', class: 'num' }, 'Tokens'),
              el('th', { scope: 'col' }, 'Last Seen'),
            ),
          ),
          el('tbody', null,
            sessions.map((s) => {
              const sid = s.session_id || '';
              const active = st.activeSessionId === sid;
              const totalTok = Number(s.total_req_tokens || 0) + Number(s.total_resp_tokens || 0);
              return el('tr', { class: active ? 'row-selected' : '', dataset: { row: sid } },
                el('td', { class: 'mono' },
                  el('button', {
                    type: 'button',
                    class: 'link-btn mono',
                    dataset: { sessionId: sid },
                  }, sid || '—'),
                ),
                el('td', null, [s.agent_id, s.client_name].filter(Boolean).join(' · ') || '—'),
                el('td', { class: 'mono' }, s.model || '—'),
                el('td', { class: 'mono' }, Array.isArray(s.repos) && s.repos.length ? s.repos.join(', ') : '—'),
                el('td', { class: 'num tabular' }, String(s.call_count || 0)),
                el('td', { class: 'num tabular' },
                  Number(s.error_count || 0) > 0
                    ? el('span', { class: 'badge badge-danger' }, String(s.error_count))
                    : '0',
                ),
                el('td', { class: 'num tabular' }, fmtDur(s.total_duration_ms)),
                el('td', { class: 'num tabular' }, fmtTokens(totalTok)),
                el('td', { class: 'mono', title: fmtLocalTime(s.last_seen_iso || s.last_seen_at) }, relTime(s.last_seen_iso || s.last_seen_at)),
              );
            }),
          ),
        ),
      ),
  ));

  // A linked session comes first. The list below it can be long.
  const drawer = renderSessionDrawer(ctx);
  if (drawer && st.activeSessionId === st.linkedSessionId) nodes.unshift(drawer);
  else if (drawer) nodes.push(drawer);

  ctx.ui.setSearchSummary(sessions.length, sessions.length, 'sessions');
  clearAndAppend(st.bodyEl, nodes);
}

// The tree comes without payload text. Load it for the selected span, keep the
// last few, and ignore replies for a span that is no longer selected.
const SPAN_CACHE_MAX = 20;

function spanDetail(ctx) {
  const id = st.selectedSpanId;
  if (!id || !st.traceTreeData) return null;
  if (st.spanCache.has(id)) return st.spanCache.get(id);
  if (!st.traceRows.some((row) => row.id === id && row.hasPayload)) return null;
  if (st.spanSettleTimer) return { loading: true };
  if (st.spanRequest?.id !== id) void loadSpan(ctx, id);
  return { loading: !st.spanRequest.error, error: st.spanRequest.error, onRetry: () => void loadSpan(ctx, id, true) };
}

// A row's stored span, and any earlier event merged into it.
async function fetchRowSpans(ctx, id) {
  const mergedIds = st.traceRows.find((row) => row.id === id)?.mergedIds || [];
  const base = `/api/traces/${encodeURIComponent(st.activeTraceId)}/spans/`;
  const [span, ...merged] = await Promise.all([id, ...mergedIds].map(async (spanId) => {
    const data = await ctx.api.get(base + encodeURIComponent(spanId));
    if (!data?.span) throw new Error('Span details unavailable');
    return data.span;
  }));
  return { span, merged };
}

async function loadSpan(ctx, id, redraw = false) {
  const stateRef = st;
  const request = { id, error: '' };
  // A reply for a span that is no longer selected is dropped, so choosing that
  // span again has to ask again.
  const current = () => {
    if (st !== stateRef || !st.mounted || st.spanRequest !== request) return false;
    if (st.selectedSpanId === id) return true;
    st.spanRequest = null;
    return false;
  };
  st.spanRequest = request;
  if (redraw) renderActiveTab(ctx);
  try {
    const loaded = await fetchRowSpans(ctx, id);
    if (!current()) return;
    st.spanCache.set(id, loaded);
    if (st.spanCache.size > SPAN_CACHE_MAX) st.spanCache.delete(st.spanCache.keys().next().value);
  } catch (err) {
    if (!current()) return;
    request.error = err?.message || 'Failed to load span details';
  }
  if (st.activeSub === 'traces') renderActiveTab(ctx);
}

// The transcript shows many steps, so their texts load a few at a time, and only
// for steps on the page.
const STEP_LOADS = 5;
const STEP_TEXTS_MAX = 400;

function openTranscript() {
  if (!st.transcript) {
    const { steps, skipped } = transcriptSteps(st.traceRows);
    st.transcript = {
      steps,
      skipped,
      win: firstWindow(steps, st.selectedSpanId),
      texts: new Map(), // step id -> { span } or { error }
      loading: new Set(),
      open: new Set(),
      full: new Set(),
      changed: true,
      timer: null,
    };
  }
  return st.transcript;
}

const transcriptOpen = (t) => st.transcript === t && st.mounted && st.activeSub === 'traces' && st.traceTab === 'transcript';

function redrawTranscript(ctx) {
  if (!st.transcript) return;
  st.transcript.changed = true;
  renderActiveTab(ctx);
}

function loadSteps(ctx) {
  const t = st.transcript;
  const shown = shownSteps(t.steps, t.win, t.open);
  if (t.texts.size > STEP_TEXTS_MAX) {
    const keep = new Set(shown.map((s) => s.id));
    for (const id of t.texts.keys()) if (!keep.has(id)) t.texts.delete(id);
  }
  for (const step of shown) {
    if (t.loading.size >= STEP_LOADS) return;
    if (step.loads && !t.texts.has(step.id) && !t.loading.has(step.id)) void loadStep(ctx, t, step.id);
  }
}

async function loadStep(ctx, t, id) {
  t.loading.add(id);
  let result;
  try {
    const { span, merged } = await fetchRowSpans(ctx, id);
    result = { span: withMergedText(span, merged) };
  } catch (err) {
    result = { error: err?.message || 'Failed to load this step' };
  }
  t.loading.delete(id);
  t.texts.set(id, result);
  if (!transcriptOpen(t)) return;
  loadSteps(ctx);
  // Replies that arrive together are drawn once.
  t.changed = true;
  t.timer ??= setTimeout(() => {
    t.timer = null;
    if (transcriptOpen(t)) renderActiveTab(ctx);
  }, 60);
}

function setTraceTab(ctx, tab) {
  if (tab === st.traceTab) return;
  stopSettling();
  st.traceTab = tab;
  const params = { ...(ctx.state?.params || {}) };
  if (tab === 'transcript') params.tab = tab;
  else delete params.tab;
  // The arrow keys may have moved the selection just before.
  if (st.selectedSpanId) params.span_id = st.urlSpanId = st.selectedSpanId;
  if (ctx.state) ctx.state.params = params;
  ctx.ui.setTraceParams?.(st.activeTraceId, { tab: params.tab || '', span_id: params.span_id });
  showSpan(ctx, st.selectedSpanId);
}

// Draw the step and bring it into view. Steps inside a tool open with it.
function showStep(ctx, id) {
  const t = openTranscript();
  const at = t.steps.findIndex((s) => s.id === id || s.inner.some((x) => x.id === id));
  if (at >= 0) {
    if (at < t.win.start || at >= t.win.end) t.win = firstWindow(t.steps, id);
    const step = t.steps[at];
    if (step.id !== id) {
      t.open.add(step.id);
      if (!step.inner.slice(step.win.start, step.win.end).some((x) => x.id === id)) step.win = firstWindow(step.inner, id);
    }
    closeOverflow(t.steps, t.win, t.open, step.id);
  }
  redrawTranscript(ctx);
  if (at >= 0) st.bodyEl.querySelector(`[data-step="${CSS.escape(id)}"]`)?.scrollIntoView?.({ block: 'start' });
}

function handleStepClick(ctx, target) {
  const t = st.transcript;
  const data = target.closest('.transcript-pane button')?.dataset;
  if (!t || !data) return false;
  const flip = (set, key) => { if (!set.delete(key)) set.add(key); };
  if (data.stepMove) {
    const [move, ...tool] = data.stepMove.split('|');
    const step = tool.length > 0 ? t.steps.find((s) => s.id === tool.join('|')) : null;
    if (step) step.win = moveWindow(step.win, step.inner.length, move, MAX_INNER_STEPS);
    else t.win = moveWindow(t.win, t.steps.length, move);
    closeOverflow(t.steps, t.win, t.open, step?.id);
  } else if (data.stepToggle) {
    flip(t.open, data.stepToggle);
    closeOverflow(t.steps, t.win, t.open, data.stepToggle);
  }
  else if (data.stepFull) t.full.add(data.stepFull);
  else if (data.stepDetails) {
    st.selectedSpanId = data.stepDetails;
    rememberSpan(ctx, st.selectedSpanId);
    setTraceTab(ctx, 'timeline');
    return true;
  } else if (data.stepCopy) {
    const step = shownSteps(t.steps, t.win, t.open).find((s) => s.id === data.stepCopy);
    if (step) void copyStep(ctx, stepText(step.role, t.texts.get(step.id)?.span || {}), 'Copied the step');
    return true;
  } else if (data.stepLink) {
    const url = new URL(location.href);
    url.searchParams.set('tab', 'transcript');
    url.searchParams.set('span_id', data.stepLink);
    void copyStep(ctx, url.href, 'Copied a link to this step');
    return true;
  } else return false;
  redrawTranscript(ctx);
  return true;
}

async function copyStep(ctx, text, done) {
  const ok = await ctx.ui.copyToClipboard(text);
  ctx.ui.emitToast?.(ok ? done : 'Nothing was copied', ok ? 'ok' : 'warn');
}

// Buttons keep keyboard focus when the page redraws. Each is found again by the
// attribute that says what it does.
const FOCUS_KEYS = ['data-span-id', 'data-jump-kind', 'data-action', 'data-trace-tab', 'data-step-toggle', 'data-step-full',
  'data-step-move', 'data-step-copy', 'data-step-link', 'data-step-details'];

function focusSelector(node) {
  if (!node) return '';
  for (const key of FOCUS_KEYS) {
    const value = node.getAttribute(key);
    if (value) return `${key === 'data-span-id' ? '.waterfall-row' : ''}[${key}="${CSS.escape(value)}"]`;
  }
  return '.trace-find';
}

// The first step on screen, so that text arriving above it does not move the page.
function topStep() {
  for (const node of st.bodyEl.querySelectorAll('[data-step]')) {
    const top = node.getBoundingClientRect?.().top;
    if (top >= 0) return { id: node.dataset.step, top };
  }
  return null;
}

function renderTracePage(ctx) {
  const transcript = st.traceTab === 'transcript' && st.traceRows.length > 0 ? openTranscript() : null;
  if (transcript) {
    loadSteps(ctx);
    // Redrawing would drop the reader's text selection, so do it only for a change.
    if (!transcript.changed && st.bodyEl.querySelector('.transcript-pane')) return;
    transcript.changed = false;
  }
  const anchor = transcript ? topStep() : null;
  const oldList = st.bodyEl.querySelector('.waterfall-list');
  const oldInspector = st.bodyEl.querySelector('.span-inspector');
  if (oldList) st.traceScrollTop = oldList.scrollTop || 0;
  const inspectorTop = oldInspector?.dataset.inspectSpan === st.selectedSpanId ? oldInspector.scrollTop : 0;
  const focused = document.activeElement?.closest?.('.waterfall-panel button, .trace-find');
  const focusSel = focusSelector(focused);
  const focusStep = focused?.closest('[data-step]')?.dataset.step;
  const caret = focused?.selectionStart;

  ctx.ui.setSearchSummary(0, null);
  ctx.ui.clearAndAppend(st.bodyEl, renderTracePanel(ctx, {
    traceId: st.activeTraceId,
    tree: st.traceTreeData,
    rows: st.traceRows,
    collapsed: st.traceCollapsed,
    query: st.traceFind,
    zoomId: st.traceZoomId,
    scrollTop: st.traceScrollTop,
    loading: st.traceTreeLoading,
    error: st.traceTreeError,
    selectedSpanId: st.selectedSpanId,
    onRetry: () => void loadTraceTree(ctx, st.activeTraceId, st.selectedSpanId),
    detail: transcript ? null : spanDetail(ctx),
    transcript: transcript && {
      ...transcript,
      selectedId: st.selectedSpanId,
      onRetry: (id) => {
        transcript.texts.delete(id);
        redrawTranscript(ctx);
      },
    },
    onKey: (ev) => handleRowKey(ctx, ev),
    onKeyUp: () => { if (st.spanSettleTimer) settleSoon(ctx, SPAN_SETTLE_MS); },
    onFind: (ev) => findInTrace(ev.target.value),
    onFindKey: (ev) => {
      if (ev.key !== 'Enter') return;
      ev.preventDefault();
      goToMatch(ctx, ev.shiftKey ? -1 : 1);
    },
  }));

  const list = st.bodyEl.querySelector('.waterfall-list');
  if (list) {
    list.scrollTop = st.traceScrollTop;
    redrawRows(st.bodyEl);
  }
  const inspector = st.bodyEl.querySelector('.span-inspector');
  if (inspector && inspectorTop) inspector.scrollTop = inspectorTop;
  if (focusSel) {
    // Reset zoom goes away once used, so fall back to the button beside it.
    const again = st.bodyEl.querySelector(focusSel) || st.bodyEl.querySelector('[data-action="trace-zoom"]')
      || (focusStep && st.bodyEl.querySelector(`[data-step="${CSS.escape(focusStep)}"] button`))
      || st.bodyEl.querySelector('[data-step-move]');
    again?.focus?.({ preventScroll: true });
    if (again && typeof caret === 'number') again.setSelectionRange?.(caret, caret);
  }
  if (anchor) {
    const now = st.bodyEl.querySelector(`[data-step="${CSS.escape(anchor.id)}"]`)?.getBoundingClientRect?.().top;
    if (typeof now === 'number' && Math.abs(now - anchor.top) > 1) globalThis.scrollBy?.(0, now - anchor.top);
  }
}

function findInTrace(query) {
  st.traceFind = query;
  highlightRows(st.bodyEl, query);
  const count = st.bodyEl.querySelector('.trace-find-count');
  if (count) count.textContent = matchLabel(st.traceRows, query, st.selectedSpanId);
}

function goToMatch(ctx, step) {
  const id = stepMatch(st.traceRows, findSpans(st.traceRows, st.traceFind), st.selectedSpanId, step);
  if (id) selectSpan(ctx, id);
}

// Holding an arrow key passes many spans. Load one and record it in the URL only
// once the keys stop.
const SPAN_SETTLE_MS = 200;
// Longer than the pause before a held key starts to repeat. It also ends a move whose
// key release was missed, for example because the window lost focus.
const KEY_HELD_MS = 1500;

const ROW_KEYS = new Set(['ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'Home', 'End']);

function handleRowKey(ctx, ev) {
  if (ev.altKey || ev.ctrlKey || ev.metaKey) return;
  // The focused row can differ from the selected one, whose row may be hidden.
  const at = ev.target?.dataset?.spanId || st.selectedSpanId || '';
  const action = keyAction(st.traceRows, st.traceCollapsed, at, ev.key);
  // At the end of the list too, or the browser would scroll away from the row.
  if (ROW_KEYS.has(ev.key)) ev.preventDefault();
  if (!action) {
    if (ev.repeat && st.spanSettleTimer) settleSoon(ctx, KEY_HELD_MS); // held at the end of the list
    return;
  }
  if (action.collapse) st.traceCollapsed.add(action.collapse);
  if (action.expand) st.traceCollapsed.delete(action.expand);
  if (action.select) {
    st.selectedSpanId = action.select;
    settleSoon(ctx, KEY_HELD_MS);
  }
  renderActiveTab(ctx);
  const id = action.select || at;
  showRow(st.bodyEl, id, { centre: false });
  st.bodyEl.querySelector(`.waterfall-row[data-span-id="${CSS.escape(id)}"]`)?.focus?.({ preventScroll: true });
}

// Load the span and record it in the URL once the keys have been still for a moment.
function settleSoon(ctx, delay) {
  clearTimeout(st.spanSettleTimer);
  const stateRef = st;
  st.spanSettleTimer = setTimeout(() => {
    if (st !== stateRef || !st.mounted) return;
    st.spanSettleTimer = null;
    rememberSpan(ctx, st.selectedSpanId);
    if (st.activeSub === 'traces') renderActiveTab(ctx);
  }, delay);
}

function stopSettling() {
  clearTimeout(st.spanSettleTimer);
  st.spanSettleTimer = null;
}

const FROM_SESSION = 'Taken from the agent registered for this session. The trace itself does not record it.';

const MAX_TOP_ERRORS = 3;
const MAX_EMPTY_PAGES = 10;

function agentCell(ctx, tr) {
  const name = tr.agent_id || tr.session_agent_id;
  if (!name) return '—';
  if (st.tracesFilters.agent_id || st.tracesFilters.session_id) return name;
  return ctx.ui.el('button', { type: 'button', class: 'link-btn', dataset: { traceAgent: name }, 'aria-label': `Show only traces of ${name}` }, name);
}

function setTraceFilters(ctx, patch) {
  st.traceFindId.error = '';
  goToTraces(ctx, changeFilters(currentParams(ctx), patch));
}

// The parameters after the last change, which the page may not have been drawn with yet.
const currentParams = (ctx) => st.nextParams || (st.ctx || ctx).state?.params;

function goToTraces(ctx, params, opts) {
  st.nextParams = params;
  (st.ctx || ctx).ui.navigate('telemetry', { subview: 'traces', ...opts, params });
}

// Opens what the ID field names.
async function findId(ctx) {
  const find = st.traceFindId;
  const text = find.text.trim();
  if (!text || find.busy) return;
  find.busy = true;
  find.error = '';
  renderActiveTab(ctx);
  const { activeTraceId } = st;
  let found = null;
  let error = '';
  try {
    found = await ctx.api.get(`/api/traces/find?id=${encodeURIComponent(text)}`);
    if (!found?.found) error = `No trace, session or agent is called “${text}”.`;
  } catch (err) {
    error = err?.message || 'The ID could not be looked up';
  }
  find.busy = false;
  if (!st.mounted || st.traceFindId !== find) return;
  // Someone who types on or goes elsewhere no longer waits for this answer.
  const waiting = find.text.trim() === text && st.activeSub === 'traces' && st.activeTraceId === activeTraceId;
  if (waiting) find.error = error;
  if (waiting && found?.found) {
    find.text = '';
    goToTraces(ctx, placeOf(found, currentParams(ctx)), { search: '' });
  } else renderActiveTab(st.ctx || ctx);
}

// Says so when the search text is an ID, because a text search looks at texts first.
async function matchSearchId(ctx, signal) {
  const text = String(ctx.state.search || '').trim();
  const stateRef = st;
  if (!looksLikeId(text) || st.idMatch?.text === text) return;
  st.idMatch = null;
  const gen = ++st.idMatchGen;
  try {
    const found = await ctx.api.get(`/api/traces/find?id=${encodeURIComponent(text)}`, { signal });
    if (st !== stateRef || !st.mounted || gen !== st.idMatchGen || !found?.found) return;
    st.idMatch = { text, field: found.field, value: found.value };
    if (st.tracesLoaded && st.activeSub === 'traces') renderActiveTab(st.ctx || ctx);
  } catch { /* The text search still runs. */ }
}

// The clients, models and agents to choose from.
async function loadTraceChoices(ctx, signal) {
  const { window: win } = clampTraceWindow(ctx.state.window);
  const stateRef = st;
  if (st.traceChoices.key === win) return;
  st.traceChoices.key = win;
  const series = (by) => `/api/traces/timeseries?window=${win}&step=day&group_by=${by}`;
  try {
    const res = await fetchBatchOrParallel(ctx.api, [
      { id: 'clients', path: series('client') },
      { id: 'models', path: series('model') },
      { id: 'agents', path: '/api/agents?view=now&limit=300' },
    ], signal);
    if (st !== stateRef || !st.mounted) return;
    const body = (id) => (isSubOK(res?.results?.[id]) ? res.results[id].body : null);
    const keys = (id) => body(id)?.series?.filter((x) => x.key && !x.other).map((x) => x.key).sort();
    const agents = body('agents')?.agents?.filter((a) => a.agent_id).map((a) => ({ id: a.agent_id, label: cleanAgentTitle(a.lane || a.display_name) }));
    const old = st.traceChoices;
    // What failed keeps its old values, and the next refresh asks again.
    st.traceChoices = {
      key: body('clients') && body('models') && body('agents') ? win : '',
      clients: keys('clients') || old.clients,
      models: keys('models') || old.models,
      agents: agents || old.agents,
    };
    if (st.tracesLoaded && st.activeSub === 'traces' && !st.activeTraceId) renderActiveTab(st.ctx || ctx);
  } catch {
    if (st === stateRef) st.traceChoices.key = '';
  }
}

function renderTracesTab(ctx) {
  // With tracing off, fall through to the setup notice instead of an empty trace.
  if (st.activeTraceId && st.traceTreeData?.enabled !== false) {
    renderTracePage(ctx);
    return;
  }
  const { el, clearAndAppend, fmtDur, fmtTokens, relTime, fmtLocalTime, emptyState, errorState, skeletonRows } = ctx.ui;
  const nodes = [];
  const trScope = tracesScopeKey(ctx.state, st.tracesFilters);
  const roScope = rollupsScopeKey(ctx.state, st.tracesFilters);
  const hasTracesForScope = Boolean(st.tracesData && st.tracesKey === trScope);
  const hasRollupsForScope = Boolean(st.rollupsData && st.rollupsKey === roScope);

  if (st.tracesError && !hasTracesForScope && !hasRollupsForScope) {
    ctx.ui.setSearchSummary(0, null);
    clearAndAppend(st.bodyEl, errorState(st.tracesError, () => void loadTraces(ctx)));
    return;
  }

  if (st.tracesError && hasTracesForScope) {
    nodes.push(renderInlineErrorBanner(ctx, st.tracesError));
  } else if (st.rollupsError) {
    nodes.push(renderInlineErrorBanner(ctx, st.rollupsError));
  }

  // Disabled state (enabled === false)
  if (st.tracesData && st.tracesData.enabled === false) {
    nodes.push(el('div', { class: 'panel-card' },
      el('div', { class: 'panel-head' },
        el('h3', { class: 'panel-title' }, 'Trace Explorer'),
        el('span', { class: 'badge' }, 'Disabled'),
      ),
      emptyState(
        'OpenTelemetry trace storage is not enabled on this daemon',
        'Start treedb-repo-mcp with --traces-db <dir> (and optionally --otel-http-addr :4318 or --otel-grpc-addr :4317) to capture and explore span waterfalls.',
      ),
    ));
    ctx.ui.setSearchSummary(0, null);
    clearAndAppend(st.bodyEl, nodes);
    return;
  }

  // Inline window clamping note when global window is 'all' or '15m'
  const clamp = clampTraceWindow(ctx.state.window);
  if (clamp.clamped) {
    nodes.push(el('div', { class: 'trace-clamp-note', role: 'status' }, clamp.note));
  }

  const traces = newOnPage(st.tracesData, olderPage(ctx.state, st.tracesFilters));
  const filters = st.tracesFilters;
  nodes.push(renderFilters(ctx, filters, st.traceChoices, st.traceFindId, {
    find: () => void findId(ctx),
    change: (patch) => setTraceFilters(ctx, patch),
  }));
  nodes.push(renderScope(ctx, filters, hasTracesForScope ? traces : []));
  if (st.idMatch && st.idMatch.text === String(ctx.state.search || '').trim()) {
    const kind = { trace_id: 'a trace', session_id: 'a session', agent_id: 'an agent' }[st.idMatch.field];
    nodes.push(el('div', { class: 'deeplink-bar', role: 'status' },
      el('span', null, el('strong', null, st.idMatch.value), ` is ${kind}.`),
      el('button', { type: 'button', class: 'btn btn-primary btn-sm', dataset: { action: 'traces-open-match' } }, st.idMatch.field === 'trace_id' ? 'Open it' : 'Show its traces'),
    ));
  }

  // Compact Trace KPI Strip from /api/traces/rollups (strictly scoped to current query)
  const roll = hasRollupsForScope ? st.rollupsData : null;
  const partialNote = partialDataNote(roll, hasTracesForScope ? st.tracesData : null);
  const narrowed = filters.status || filters.tool_name || String(ctx.state.search || '').trim();
  const listNotes = [
    partialNote,
    roll && narrowed ? 'The totals are for all traces of this period, not only for the ones listed.' : '',
    ctx.state.repo && !ignoresRepo(filters) ? 'Traces that do not record a project are not included.' : '',
  ].filter(Boolean);
  if (listNotes.length) {
    nodes.push(el('div', { class: 'trace-partial-note', role: 'status' }, listNotes.join(' ')));
  }
  if (roll) {
    nodes.push(el('div', { class: 'trace-kpi-strip' },
      el('div', { class: 'trace-kpi-item' },
        el('span', { class: 'kpi-label' }, 'Traces'),
        el('strong', { class: 'trace-kpi-val tabular' }, Number(roll.total_traces || 0).toLocaleString('en-US')),
      ),
      el('div', { class: 'trace-kpi-item' },
        el('span', { class: 'kpi-label' }, 'Steps'),
        el('strong', { class: 'trace-kpi-val tabular' }, Number(roll.total_spans || 0).toLocaleString('en-US')),
      ),
      el('div', { class: 'trace-kpi-item' },
        el('span', { class: 'kpi-label' }, 'Errors'),
        el('strong', { class: `trace-kpi-val tabular${Number(roll.error_spans || 0) > 0 ? ' text-danger' : ''}` }, Number(roll.error_spans || 0).toLocaleString('en-US')),
      ),
      el('div', { class: 'trace-kpi-item' },
        el('span', { class: 'kpi-label' }, 'P50 / P95'),
        // Older servers do not send latency_samples.
        roll.latency_samples === 0
          ? el('strong', { class: 'trace-kpi-val tabular', title: 'No span in this window has a duration' }, '—')
          : el('strong', { class: 'trace-kpi-val tabular' }, `${fmtDur(roll.p50_latency_ms)} / ${fmtDur(roll.p95_latency_ms)}`),
      ),
      el('div', { class: 'trace-kpi-item' },
        el('span', { class: 'kpi-label' }, 'Tokens (In / Out)'),
        el('strong', { class: 'trace-kpi-val tabular' }, `${fmtTokens(roll.input_tokens)} / ${fmtTokens(roll.output_tokens)}`),
      ),
      el('div', { class: 'trace-kpi-item' },
        el('span', { class: 'kpi-label' }, 'Cache hits'),
        el('strong', { class: 'trace-kpi-val tabular' }, fmtPct(roll.cache_hit_pct)),
      ),
      el('div', { class: 'trace-kpi-item' },
        el('span', { class: 'kpi-label' }, 'Cost'),
        el('strong', { class: 'trace-kpi-val tabular', title: costTitle(roll.cost_usd, roll.cost_estimated) }, fmtCost(roll.cost_usd, roll.cost_estimated)),
      ),
    ));
  }

  // Clickable Error Groups strip
  const topErrors = Array.isArray(roll?.top_errors) ? roll.top_errors : [];
  if (topErrors.length > 0) {
    nodes.push(el('div', { class: 'trace-errors-strip' },
      el('span', { class: 'kpi-label' }, 'Most frequent errors'),
      topErrors.slice(0, MAX_TOP_ERRORS).map((eg) => el('button', {
        type: 'button',
        class: 'trace-error-chip',
        dataset: { traceId: eg.sample_trace_id || '' },
        title: `${eg.sample_message || eg.error_type || 'error'}\nOpen an example`,
      },
        el('strong', { class: 'tabular' }, `${Number(eg.count || 0).toLocaleString('en-US')} ×`),
        el('span', { class: 'trace-error-msg' }, eg.sample_message || eg.error_type || 'error'),
      )),
      el('button', { type: 'button', class: 'link-btn', onClick: () => ctx.ui.navigate('issues') }, 'All errors'),
    ));
  }

  nodes.push(el('div', { class: 'panel-card' },
    el('div', { class: 'panel-head' },
      el('h3', { class: 'panel-title', id: 'tracesHeading', tabindex: '-1' }, 'Traces'),
      !hasTracesForScope && !st.tracesError ? el('span', { class: 'muted', role: 'status' }, 'Loading…') : null,
    ),
    renderSearchCoverage(ctx, hasTracesForScope ? st.tracesData : null),
    (st.tracesError && !hasTracesForScope)
      ? errorState(st.tracesError, () => void loadTraces(ctx))
      : traces.length === 0
      ? (hasTracesForScope
        ? emptyState(ignoresRepo(filters) ? 'No traces of this agent or session in this period' : 'No traces matched in this window', emptyHint(ctx, filters, ignoresRepo(filters)))
        : skeletonRows(3))
      : el('div', tableArea('Traces'),
        el('table', { class: 'data-table traces-table' },
          el('thead', null,
            el('tr', null,
              el('th', { scope: 'col', class: 'col-time' }, 'Started'),
              el('th', { scope: 'col', class: 'col-trace' }, 'Trace'),
              el('th', { scope: 'col', class: 'col-agent' }, 'Agent'),
              el('th', { scope: 'col', class: 'col-model' }, 'Client and model'),
              el('th', { scope: 'col', class: 'col-repo' }, 'Project'),
              el('th', { scope: 'col', class: 'num col-spans' }, 'Steps'),
              el('th', { scope: 'col', class: 'num col-tokens' }, 'Tokens'),
              el('th', { scope: 'col', class: 'num col-dur' }, 'Duration'),
              el('th', { scope: 'col', class: 'num col-cost' }, 'Cost'),
              el('th', { scope: 'col', class: 'col-status' }, 'Errors'),
            ),
          ),
          el('tbody', null,
            traces.map((tr) => {
              const tid = tr.trace_id || '';
              const title = cleanAgentTitle(tr.title);
              const startMs = nsToMs(tr.start_ns);
              const totalTok = Number(tr.input_tokens || 0) + Number(tr.output_tokens || 0);
              return el('tr', { class: tr.status === 'error' ? 'row-error' : '', dataset: { row: tid } },
                el('td', { class: 'mono col-time', title: fmtLocalTime(startMs) }, relTime(startMs)),
                el('td', null,
                  el('button', {
                    type: 'button',
                    class: title ? 'link-btn' : 'link-btn mono',
                    dataset: { traceId: tid },
                  }, title || tr.root_op_name || tid || '—'),
                  el('div', { class: 'muted mono text-xs', title: tid }, [title && tr.root_op_name, shortId(tid)].filter(Boolean).join(' · ')),
                  tr.match_snippet
                    ? el('div', { class: 'trace-match text-xs' }, el('span', { class: 'muted' }, `In the ${tr.match_field}: `), markMatches(el, tr.match_snippet, ctx.state.search))
                    : null,
                ),
                el('td', { title: !tr.agent_id && tr.session_agent_id ? FROM_SESSION : null }, agentCell(ctx, tr)),
                el('td', null, tr.client || '—', tr.model ? el('div', { class: 'muted text-xs' }, shortModel(tr.model)) : null),
                el('td', { title: !tr.repo && tr.session_repo ? FROM_SESSION : null }, tr.repo || tr.session_repo || '—'),
                el('td', { class: 'num tabular' }, String(tr.span_count || 0)),
                el('td', { class: 'num tabular' }, fmtTokens(totalTok)),
                el('td', { class: 'num tabular' }, tr.duration_ms >= 3_600_000 ? duration(tr.duration_ms / 1000) : fmtDur(tr.duration_ms)),
                el('td', { class: 'num tabular', title: costTitle(tr.cost_usd, tr.cost_estimated) }, fmtCost(tr.cost_usd, tr.cost_estimated)),
                el('td', null,
                  tr.status === 'error' || Number(tr.error_count || 0) > 0
                    ? el('span', { class: 'badge badge-danger', title: tr.error_type || null }, String(tr.error_count || 1))
                    : el('span', { class: 'muted' }, 'None'),
                ),
              );
            }),
          ),
        ),
      ),
    renderTracePager(ctx, hasTracesForScope ? st.tracesData : null),
  ));

  // Where the list has pages, the server does not count the traces on the others.
  const paged = olderPage(ctx.state, st.tracesFilters)?.number || st.tracesData?.older_until;
  const total = hasTracesForScope && !paged ? Number(st.tracesData?.total_traces ?? traces.length) : null;
  ctx.ui.setSearchSummary(traces.length, total !== null && st.tracesData?.total_partial ? `${total}+` : total, 'traces');
  clearAndAppend(st.bodyEl, nodes);
}

// What a text search looked at, so a short or empty list is not read as complete.
function renderSearchCoverage(ctx, list) {
  const { el, fmtLocalTime } = ctx.ui;
  const page = olderPage(ctx.state, st.tracesFilters);
  if (page?.number) return null; // the page buttons below the list say it
  const until = page?.until;
  const info = list?.search;
  if (!info && !until) return null;
  const notes = [];
  if (until) notes.push(`Showing matches up to ${fmtLocalTime(Date.parse(until))}.`);
  if (info?.since_ns) notes.push(`Searched back to ${fmtLocalTime(nsToMs(info.since_ns))}.`);
  if (info?.recent_spans) {
    const n = Number(info.recent_spans).toLocaleString('en-US');
    notes.push(info.indexed
      ? `No matching prompt, reply or error${info.since_ns ? ' in that time' : ''}. IDs, names and tool data were checked in the newest ${n} spans only.`
      : `Only the newest ${n} spans were searched, because the text index could not be used.`);
  }
  if (notes.length === 0 && !info?.older_until) return null;
  const button = (action, text) => el('button', { type: 'button', class: 'btn btn-ghost btn-sm', dataset: { action } }, text);
  return el('div', { class: 'deeplink-bar' },
    el('span', { class: 'muted text-xs', role: 'status' }, notes.join(' ')),
    info?.older_until ? button('traces-search-older', 'Search older') : null,
    until ? button('traces-search-newest', 'Back to newest') : null,
  );
}

// A long trace has spans in the time of several pages. It is listed on the first.
function newOnPage(list, page) {
  const traces = Array.isArray(list?.traces) ? list.traces : [];
  return page?.seen ? traces.filter((t) => !page.seen.has(t.trace_id)) : traces;
}

function renderTracePager(ctx, list) {
  const { el, fmtLocalTime } = ctx.ui;
  const page = olderPage(ctx.state, st.tracesFilters);
  if (list?.search || (!page && !list?.older_until)) return null;
  const button = (action, text, off) => el('button', { type: 'button', class: 'btn btn-ghost btn-sm', dataset: { action }, disabled: off }, text);
  return el('nav', { class: 'pagination-bar', 'aria-label': 'Pages of traces' },
    el('span', { class: 'muted' }, page ? `Page ${page.number}, up to ${fmtLocalTime(Date.parse(page.until))}` : 'Page 1, newest traces'),
    el('span', { class: 'traces-pager-buttons' },
      page?.number > 2 ? button('traces-newest', 'Newest') : null,
      button('traces-newer', 'Newer', !page),
      button('traces-older', 'Older', !list?.older_until),
    ),
  );
}

// Goes to another page of the list and starts reading at its top.
async function openTracePage(ctx, page) {
  st.tracesOlder = page;
  st.tracesData = null; // its rows would be shown under the number of the new page
  renderActiveTab(ctx); // says that it is loading
  await loadTraces(ctx);
  const focused = globalThis.document?.activeElement;
  if (focused && focused !== globalThis.document.body) return; // someone went on elsewhere
  const heading = st.bodyEl?.querySelector?.('#tracesHeading');
  heading?.focus?.({ preventScroll: true });
  heading?.scrollIntoView?.({ block: 'nearest' });
}

function renderActiveTab(ctx) {
  renderSubtabBar(ctx);
  switch (st.activeSub) {
    case 'health':
      renderHealthTab(ctx);
      break;
    case 'failures':
      renderFailuresTab(ctx);
      break;
    case 'clients':
      renderClientsTab(ctx);
      break;
    case 'sessions':
      renderSessionsTab(ctx);
      break;
    case 'traces':
      keepField(st.bodyEl, () => renderTracesTab(ctx));
      break;
    case 'calls':
    default:
      renderCallsTab(ctx);
      break;
  }
}

async function loadCoreBatch(ctx, signal) {
  const { clearAndAppend, skeletonRows } = ctx.ui;
  const stateRef = st;
  const gen = ++st.coreReqGen;
  const evScope = coreCacheKey(ctx.state, st.callsFilters);
  const dbScope = dashScopeKey(ctx.state);
  if (!st.coreLoaded && st.bodyEl) {
    clearAndAppend(st.bodyEl, skeletonRows(5));
  }
  try {
    const res = await fetchBatchOrParallel(ctx.api, [
      { id: 'events', path: buildEventsQuery(ctx.state, st.callsFilters) },
      { id: 'dashboard', path: buildDashboardQuery(ctx.state) },
    ], signal);
    if (st !== stateRef || !st.mounted || signal?.aborted || gen !== st.coreReqGen) return;

    const evSub = res?.results?.events;
    const dbSub = res?.results?.dashboard;
    if (isSubOK(evSub)) {
      st.eventsData = evSub.body;
      st.eventsKey = evScope;
      st.eventsError = '';
    } else {
      st.eventsError = evSub?.body?.error || 'Failed to load MCP call events';
    }
    if (isSubOK(dbSub)) {
      st.dashboardData = dbSub.body;
      st.dashKey = dbScope;
      st.dashError = '';
    } else {
      st.dashError = dbSub?.body?.error || 'Failed to load telemetry summary';
    }

    if (isSubOK(evSub) || isSubOK(dbSub)) {
      st.coreLoaded = true;
      st.coreKey = evScope;
    }
    st.coreError = st.eventsError || st.dashError || '';
    renderActiveTab(st.ctx || ctx);
  } catch (err) {
    if (st !== stateRef || !st.mounted || signal?.aborted || gen !== st.coreReqGen) return;
    const msg = err?.message || 'Failed to load telemetry';
    st.coreError = msg;
    st.eventsError = msg;
    st.dashError = msg;
    renderActiveTab(st.ctx || ctx);
  }
}

async function loadSessions(ctx, signal) {
  const { clearAndAppend, skeletonRows } = ctx.ui;
  const stateRef = st;
  const gen = ++st.sessionsReqGen;
  const sessScope = sessionsScopeKey(ctx.state, st.sessionsFilters);
  if (!st.sessionsLoaded && st.bodyEl) {
    clearAndAppend(st.bodyEl, skeletonRows(5));
  }
  try {
    const data = await ctx.api.get(buildSessionsQuery(ctx.state, st.sessionsFilters), { signal });
    if (st !== stateRef || !st.mounted || signal?.aborted || gen !== st.sessionsReqGen) return;
    st.sessionsData = data;
    st.sessionsKey = sessScope;
    st.sessionsLoaded = true;
    st.sessionsError = '';
    renderActiveTab(ctx);
  } catch (err) {
    if (st !== stateRef || !st.mounted || signal?.aborted || gen !== st.sessionsReqGen) return;
    st.sessionsError = err?.message || 'Failed to load sessions';
    renderActiveTab(ctx);
  }
}

async function loadSessionCalls(ctx, sessionId) {
  const stateRef = st;
  const gen = ++st.sessionDrawerGen;
  st.activeSessionId = sessionId;
  st.sessionCallsLoading = true;
  st.sessionCallsError = '';
  st.expandedSessionCalls.clear();
  renderActiveTab(ctx);
  try {
    const data = await ctx.api.get(buildSessionCallsQuery(ctx.state, sessionId));
    if (st !== stateRef || !st.mounted || gen !== st.sessionDrawerGen || st.activeSessionId !== sessionId) return;
    st.sessionCallsData = data;
    st.sessionCallsLoading = false;
    renderActiveTab(ctx);
  } catch (err) {
    if (st !== stateRef || !st.mounted || gen !== st.sessionDrawerGen || st.activeSessionId !== sessionId) return;
    st.sessionCallsLoading = false;
    st.sessionCallsError = err?.message || 'Failed to load session calls';
    renderActiveTab(ctx);
  }
}

async function loadTraces(ctx, signal, skipped = 0) {
  const { clearAndAppend, skeletonRows } = ctx.ui;
  const stateRef = st;
  const gen = ++st.tracesReqGen;
  const trScope = tracesScopeKey(ctx.state, st.tracesFilters);
  const roScope = rollupsScopeKey(ctx.state, st.tracesFilters);
  if (!st.tracesLoaded && !st.activeTraceId && st.bodyEl) {
    clearAndAppend(st.bodyEl, skeletonRows(5));
  }
  try {
    const res = await fetchBatchOrParallel(ctx.api, [
      { id: 'traces', path: trScope },
      { id: 'rollups', path: buildTraceRollupsQuery(ctx.state, st.tracesFilters) },
    ], signal);
    if (st !== stateRef || !st.mounted || signal?.aborted || gen !== st.tracesReqGen) return;

    const trSub = res?.results?.traces;
    const roSub = res?.results?.rollups;
    if (isSubOK(trSub)) {
      const page = olderPage(ctx.state, st.tracesFilters);
      const { older_until: until, older_after: after } = trSub.body;
      // Only long traces that are listed already. What is older comes after them.
      if (page?.seen && until && newOnPage(trSub.body, page).length === 0 && skipped < MAX_EMPTY_PAGES) {
        Object.assign(page, { until, after });
        await loadTraces(ctx, signal, skipped + 1);
        return;
      }
      st.tracesData = trSub.body;
      st.tracesKey = trScope;
      st.tracesError = '';
    } else {
      st.tracesError = trSub?.body?.error || 'Failed to load traces';
    }
    if (isSubOK(roSub)) {
      st.rollupsData = roSub.body;
      st.rollupsKey = roScope;
      st.rollupsError = '';
    } else {
      st.rollupsError = roSub?.body?.error || 'Failed to load trace rollups';
    }
    if (isSubOK(trSub) || isSubOK(roSub)) {
      st.tracesLoaded = true;
    }
    renderActiveTab(ctx);
  } catch (err) {
    if (st !== stateRef || !st.mounted || signal?.aborted || gen !== st.tracesReqGen) return;
    const msg = err?.message || 'Failed to load traces';
    st.tracesError = msg;
    st.rollupsError = msg;
    renderActiveTab(ctx);
  }
}

// The list may have been scrolled far down, and the page grows once spans arrive.
function showTraceHeading() {
  const panel = st.bodyEl?.querySelector('.waterfall-panel');
  const top = panel?.getBoundingClientRect?.().top;
  if (top < 0 || top > globalThis.innerHeight / 2) panel.scrollIntoView({ block: 'start' });
}

async function loadTraceTree(ctx, traceId, spanId = '') {
  const stateRef = st;
  const gen = ++st.traceDetailGen;
  st.activeTraceId = traceId;
  st.traceTreeLoading = true;
  st.traceTreeError = '';
  st.traceTreeData = null;
  st.spanCache.clear();
  st.spanRequest = null;
  st.transcript = null;
  stopSettling();
  st.traceRows = [];
  st.traceCollapsed = new Set();
  st.traceFind = '';
  st.traceZoomId = '';
  st.selectedSpanId = spanId;
  st.traceScrollTop = 0;
  renderActiveTab(ctx);
  showTraceHeading();
  try {
    const data = await ctx.api.get(`/api/traces/${encodeURIComponent(traceId)}?payloads=0&view=turns`);
    if (st !== stateRef || !st.mounted || gen !== st.traceDetailGen || st.activeTraceId !== traceId) return;
    st.traceTreeData = data;
    st.traceRows = flattenSpanTree(data?.roots);
    st.selectedSpanId = rowIdFor(st.traceRows, st.selectedSpanId);
    st.traceTreeLoading = false;
    renderActiveTab(ctx);
    // Back or Forward may have chosen another span while this loaded.
    if (st.traceTab === 'transcript' && st.selectedSpanId) {
      showStep(ctx, st.selectedSpanId);
      return;
    }
    if (st.selectedSpanId) showRow(st.bodyEl, st.selectedSpanId);
    showTraceHeading();
  } catch (err) {
    if (st !== stateRef || !st.mounted || gen !== st.traceDetailGen || st.activeTraceId !== traceId) return;
    st.traceTreeLoading = false;
    st.traceTreeError = err?.message || 'Failed to load trace tree';
    renderActiveTab(ctx);
  }
}

function readCallsFilterInputs() {
  if (!st.bodyEl) return;
  const val = (k) => String(st.bodyEl.querySelector(`[data-filter="${k}"]`)?.value ?? '').trim();
  const chk = (k) => Boolean(st.bodyEl.querySelector(`[data-filter="${k}"]`)?.checked);
  st.callsFilters = {
    tool: val('calls-tool'),
    client_name: val('calls-client_name'),
    model: val('calls-model'),
    error_type: val('calls-error_type'),
    agent_id: val('calls-agent_id'),
    min_latency_ms: val('calls-min_latency_ms'),
    errors_only: chk('calls-errors_only'),
    zero_hits: chk('calls-zero_hits'),
  };
}

function readSessionsFilterInputs() {
  if (!st.bodyEl) return;
  const val = (k) => String(st.bodyEl.querySelector(`[data-filter="${k}"]`)?.value ?? '').trim();
  st.sessionsFilters = {
    client: val('sessions-client'),
    model: val('sessions-model'),
    agent_id: val('sessions-agent_id'),
  };
}

function applyDeepLinkParams(ctx) {
  st.nextParams = null;
  st.tracesFilters = filtersFrom(ctx.state?.params);
  const tid = String(ctx.state?.params?.trace_id || '').trim();
  const spanId = String(ctx.state?.params?.span_id || '').trim();
  const tab = ctx.state?.params?.tab === 'transcript' ? 'transcript' : 'timeline';
  const tabChanged = tab !== st.traceTab;
  st.traceTab = tab;
  if (tid && tid !== st.deepLinkTraceId) {
    if (st.activeSub === 'traces' && st.bodyEl) {
      st.deepLinkTraceId = tid;
      void loadTraceTree(ctx, tid, spanId);
    }
  } else if (tid && (tabChanged
      || (rowIdFor(st.traceRows, spanId) !== st.selectedSpanId && (spanId !== st.urlSpanId || !st.spanSettleTimer)))) {
    // Back or Forward between spans of the open trace. It also ends a keyboard move
    // that has not reached the URL yet; an ordinary refresh during one does not.
    showSpan(ctx, spanId);
  } else if (!tid && st.deepLinkTraceId) {
    closeTrace();
  }
  st.urlSpanId = spanId;
}

// The URL's trace_id decides which trace is open. These two change the URL only.
function openTrace(ctx, traceId) {
  const params = { ...(ctx.state?.params || {}), trace_id: traceId };
  delete params.span_id;
  delete params.tab;
  ctx.ui.navigate('telemetry', { subview: 'traces', params });
}

function showSpan(ctx, requestedId) {
  stopSettling();
  const spanId = rowIdFor(st.traceRows, requestedId);
  st.selectedSpanId = spanId;
  expandTo(st.traceRows, st.traceCollapsed, spanId);
  if (st.activeSub !== 'traces' || !st.bodyEl) return;
  if (st.traceTab === 'transcript' && st.traceRows.length > 0) {
    showStep(ctx, spanId);
    return;
  }
  renderActiveTab(ctx);
  if (spanId) showRow(st.bodyEl, spanId);
  revealInspector(st.bodyEl);
}

// The transcript leaves out client internals, so those are shown in the timeline.
function selectSpan(ctx, spanId) {
  if (st.traceTab === 'transcript' && st.traceRows.some((r) => r.id === spanId)
      && !openTranscript().steps.some((s) => s.id === spanId || s.inner.some((x) => x.id === spanId))) {
    st.selectedSpanId = spanId;
    setTraceTab(ctx, 'timeline');
  } else showSpan(ctx, spanId);
  rememberSpan(ctx, spanId);
}

// Selecting a span needs no page refresh, so only the address bar changes.
function rememberSpan(ctx, spanId) {
  if (!ctx.state || ctx.ui.setTraceParams?.(st.activeTraceId, { span_id: spanId }) === false) return;
  st.urlSpanId = spanId;
  ctx.state.params = { ...(ctx.state.params || {}), span_id: spanId };
}

function leaveTrace(ctx) {
  const params = { ...(ctx.state?.params || {}) };
  delete params.trace_id;
  delete params.span_id;
  delete params.tab;
  ctx.ui.navigate('telemetry', { subview: 'traces', params });
}

function closeTrace() {
  stopSettling();
  st.traceDetailGen += 1;
  st.deepLinkTraceId = '';
  st.activeTraceId = '';
  st.traceTreeLoading = false;
  st.traceTreeData = null;
  st.traceRows = [];
  st.transcript = null;
  st.traceTreeError = '';
  st.selectedSpanId = '';
  if (st.activeSub === 'traces' && st.bodyEl) renderActiveTab(st.ctx);
}

function handleDelegatedClick(ev) {
  const ctx = st.ctx;
  if (!ctx) return;
  const target = ev.target;
  if (!target || typeof target.closest !== 'function') return;

  // Sub-tab switch
  const subBtn = target.closest('[data-subview]');
  if (subBtn) {
    const nextSub = normalizeSubview(subBtn.dataset.subview);
    if (nextSub !== st.activeSub) {
      ctx.ui.setSubview(nextSub);
    }
    return;
  }

  // Action buttons
  const actionBtn = target.closest('[data-action]');
  if (actionBtn) {
    const act = actionBtn.dataset.action;
    if (act === 'view-all-tools') {
      ctx.ui.setSubview('health');
      return;
    }
    if (act === 'apply-calls-filters') {
      readCallsFilterInputs();
      st.callsLimitShown = CALLS_PAGE_SIZE;
      void loadCoreBatch(ctx);
      return;
    }
    if (act === 'clear-calls-filters') {
      st.callsFilters = { tool: '', client_name: '', model: '', error_type: '', agent_id: '', min_latency_ms: '', errors_only: false, zero_hits: false };
      st.callsLimitShown = CALLS_PAGE_SIZE;
      void loadCoreBatch(ctx);
      return;
    }
    if (act === 'apply-sessions-filters') {
      readSessionsFilterInputs();
      void loadSessions(ctx);
      return;
    }
    if (act === 'clear-sessions-filters') {
      st.sessionsFilters = { client: '', model: '', agent_id: '' };
      void loadSessions(ctx);
      return;
    }
    if (act === 'close-session-drawer') {
      st.sessionDrawerGen += 1;
      st.activeSessionId = '';
      st.sessionCallsData = null;
      st.sessionCallsError = '';
      renderActiveTab(ctx);
      return;
    }
    if (act === 'clear-traces-filters') {
      setTraceFilters(ctx, NO_FILTERS);
      return;
    }
    if (act === 'traces-open-match') {
      goToTraces(ctx, placeOf(st.idMatch, currentParams(ctx)), { search: '' });
      return;
    }
    if (act === 'traces-newest' || act === 'traces-newer') {
      void openTracePage(ctx, (act === 'traces-newer' && st.tracesOlder?.before) || null);
      return;
    }
    if (act === 'traces-older') {
      const before = olderPage(ctx.state, st.tracesFilters);
      const list = st.tracesData;
      if (st.tracesKey !== tracesScopeKey(ctx.state, st.tracesFilters) || !list?.older_until) return;
      void openTracePage(ctx, {
        scope: buildTracesQuery(ctx.state, st.tracesFilters),
        until: list.older_until,
        after: list.older_after,
        number: (before?.number || 1) + 1,
        seen: new Set([...(before?.seen || []), ...list.traces.map((t) => t.trace_id)]),
        before,
      });
      return;
    }
    if (act === 'traces-search-older' || act === 'traces-search-newest') {
      // The list can still be that of the search before.
      const current = st.tracesKey === tracesScopeKey(ctx.state, st.tracesFilters);
      const { older_until: until, older_after: after } = (act === 'traces-search-older' && current && st.tracesData?.search) || {};
      st.tracesOlder = until ? { scope: buildTracesQuery(ctx.state, st.tracesFilters), until, after } : null;
      void loadTraces(ctx);
      return;
    }
    if (act === 'clear-trace-deeplink') {
      setTraceFilters(ctx, { session_id: '', agent_id: '' });
      return;
    }
    if (act.startsWith('trace-')) {
      if (act === 'trace-find-next') goToMatch(ctx, 1);
      else if (act === 'trace-find-prev') goToMatch(ctx, -1);
      else {
        if (act === 'trace-collapse-all') st.traceCollapsed = new Set(st.traceRows.filter(hasChildren).map((r) => r.id));
        else if (act === 'trace-expand-all') st.traceCollapsed.clear();
        else if (act === 'trace-zoom') st.traceZoomId = st.selectedSpanId;
        else if (act === 'trace-zoom-reset') st.traceZoomId = '';
        renderActiveTab(ctx);
      }
      return;
    }
    if (act === 'close-waterfall') {
      leaveTrace(ctx);
      return;
    }
    if (act === 'retry-active') {
      if (CORE_SUBVIEWS.has(st.activeSub)) void loadCoreBatch(ctx);
      else if (st.activeSub === 'sessions') void loadSessions(ctx);
      else if (st.activeSub === 'traces') void loadTraces(ctx);
      return;
    }
  }

  // Sort Tool Health
  const sortBtn = target.closest('[data-sort-col]');
  if (sortBtn) {
    const col = sortBtn.dataset.sortCol;
    if (st.healthSort.col === col) {
      st.healthSort.dir = st.healthSort.dir === 'asc' ? 'desc' : 'asc';
    } else {
      st.healthSort = { col, dir: col === 'tool' ? 'asc' : 'desc' };
    }
    renderActiveTab(ctx);
    return;
  }

  // Failure group -> Inspect calls
  const errBtn = target.closest('[data-error-type]');
  if (errBtn) {
    st.callsFilters.error_type = errBtn.dataset.errorType || '';
    if (errBtn.dataset.errorTool) st.callsFilters.tool = errBtn.dataset.errorTool;
    st.callsFilters.errors_only = true;
    st.callsLimitShown = CALLS_PAGE_SIZE;
    st.activeSub = 'calls';
    st.prevSub = 'calls';
    ctx.ui.setSubview('calls');
    void loadCoreBatch(ctx);
    return;
  }

  // Tool click (from summary card, Call Log, or Tool Health)
  const toolBtn = target.closest('[data-tool]');
  if (toolBtn) {
    const toolName = toolBtn.dataset.tool || '';
    if (st.activeSub === 'calls' && st.callsFilters.tool === toolName) {
      st.callsFilters.tool = '';
    } else {
      st.callsFilters.tool = toolName;
    }
    st.callsLimitShown = CALLS_PAGE_SIZE;
    if (st.activeSub !== 'calls') {
      st.activeSub = 'calls';
      st.prevSub = 'calls';
      ctx.ui.setSubview('calls');
    }
    void loadCoreBatch(ctx);
    return;
  }

  // Client breakdown click -> filter Call Log
  const clientBtn = target.closest('[data-client-filter]');
  if (clientBtn) {
    st.callsFilters.client_name = clientBtn.dataset.clientFilter || '';
    st.callsLimitShown = CALLS_PAGE_SIZE;
    st.activeSub = 'calls';
    st.prevSub = 'calls';
    ctx.ui.setSubview('calls');
    void loadCoreBatch(ctx);
    return;
  }

  // Model breakdown click -> filter Call Log
  const modelBtn = target.closest('[data-model-filter]');
  if (modelBtn) {
    st.callsFilters.model = modelBtn.dataset.modelFilter || '';
    st.callsLimitShown = CALLS_PAGE_SIZE;
    st.activeSub = 'calls';
    st.prevSub = 'calls';
    ctx.ui.setSubview('calls');
    void loadCoreBatch(ctx);
    return;
  }

  // Toggle Call Log inspector
  const toggleEvBtn = target.closest('[data-toggle-event]');
  if (toggleEvBtn) {
    const key = toggleEvBtn.dataset.toggleEvent;
    if (st.expandedEvents.has(key)) st.expandedEvents.delete(key);
    else st.expandedEvents.add(key);
    renderActiveTab(ctx);
    return;
  }

  // Toggle Session Drawer call inspector
  const toggleSessCallBtn = target.closest('[data-toggle-session-call]');
  if (toggleSessCallBtn) {
    const key = toggleSessCallBtn.dataset.toggleSessionCall;
    if (st.expandedSessionCalls.has(key)) st.expandedSessionCalls.delete(key);
    else st.expandedSessionCalls.add(key);
    renderActiveTab(ctx);
    return;
  }

  // Session row -> Session Trace Drawer
  const sessBtn = target.closest('[data-session-id]');
  if (sessBtn && sessBtn.dataset.sessionId) {
    void loadSessionCalls(ctx, sessBtn.dataset.sessionId);
    return;
  }

  const traceTab = target.closest('[data-trace-tab]')?.dataset.traceTab;
  if (traceTab) {
    setTraceTab(ctx, traceTab);
    return;
  }
  if (handleStepClick(ctx, target)) return;

  // Shortcut -> select that span and bring its row into view
  const jumpBtn = target.closest('[data-jump-span]');
  if (jumpBtn && jumpBtn.dataset.jumpSpan) {
    selectSpan(ctx, jumpBtn.dataset.jumpSpan);
    return;
  }

  // Arrow beside a parent span -> hide or show its children
  const toggleSpan = target.closest('[data-toggle-span]')?.dataset.toggleSpan;
  if (toggleSpan) {
    if (!st.traceCollapsed.delete(toggleSpan)) st.traceCollapsed.add(toggleSpan);
    renderActiveTab(ctx);
    return;
  }

  // Span row -> Span Payload Inspector (check before traceId in case nested)
  const spanBtn = target.closest('[data-span-id]');
  if (spanBtn && spanBtn.dataset.spanId) {
    stopSettling();
    st.selectedSpanId = spanBtn.dataset.spanId;
    renderActiveTab(ctx);
    revealInspector(st.bodyEl);
    rememberSpan(ctx, st.selectedSpanId);
    return;
  }

  const agentName = target.closest('[data-trace-agent]')?.dataset.traceAgent;
  if (agentName) {
    setTraceFilters(ctx, { agent_id: agentName });
    return;
  }

  // Trace row or Error Group chip -> trace page
  const traceBtn = target.closest('[data-trace-id]');
  if (traceBtn && traceBtn.dataset.traceId) {
    openTrace(ctx, traceBtn.dataset.traceId);
  }
}

export default {
  id: 'telemetry',
  title: 'Telemetry',
  searchPlaceholder: 'Filter tools, calls, errors, sessions, or traces…',

  mount(ctx) {
    st = createInitialState();
    st.mounted = true;
    st.ctx = ctx;

    if (isStandaloneMode(ctx)) {
      renderStandaloneNotice(ctx);
      return;
    }

    const { el, clearAndAppend, skeletonRows } = ctx.ui;
    st.activeSub = normalizeSubview(ctx.state?.subview);
    applyDeepLinkParams(ctx);

    st.subtabBarEl = el('div', { class: 'subtab-bar', role: 'tablist', 'aria-label': 'Telemetry sections' });
    st.bodyEl = el('div', { class: 'telemetry-body' }, skeletonRows(5));
    st.sectionEl = el('section', { id: 'eventsSection', class: 'telemetry-view', 'data-view': 'telemetry' },
      st.subtabBarEl,
      st.bodyEl,
    );

    st.onClickBound = (ev) => handleDelegatedClick(ev);
    st.sectionEl.addEventListener('click', st.onClickBound);

    clearAndAppend(ctx.root, st.sectionEl);
    renderSubtabBar(ctx);
  },

  async refresh(ctx, signal) {
    st.ctx = ctx;
    // A refresh reads the current search, so a delayed search from before it is out of date.
    clearTimeout(st.searchTimer);
    st.searchTimer = null;
    if (isStandaloneMode(ctx)) {
      renderStandaloneNotice(ctx);
      return;
    }

    // If mount happened while overview was still loading in standalone mode, rebuild shell
    if (!st.sectionEl) {
      this.mount(ctx);
    }

    const nextSub = normalizeSubview(ctx.state?.subview);
    const prevSub = st.prevSub;
    st.activeSub = nextSub;
    applyDeepLinkParams(ctx);

    if (CORE_SUBVIEWS.has(nextSub)) {
      const nextKey = coreCacheKey(ctx.state, st.callsFilters);
      const dbScope = dashScopeKey(ctx.state);
      const targetReady = nextSub === 'calls'
        ? Boolean(st.eventsData && st.eventsKey === nextKey && !st.eventsError)
        : Boolean(st.dashboardData && st.dashKey === dbScope && !st.dashError);
      if (st.coreLoaded && st.coreKey === nextKey && targetReady && prevSub && CORE_SUBVIEWS.has(prevSub) && prevSub !== nextSub) {
        st.prevSub = nextSub;
        renderActiveTab(ctx);
        return;
      }
      st.prevSub = nextSub;
      await loadCoreBatch(ctx, signal);
      return;
    }

    st.prevSub = nextSub;
    if (nextSub === 'sessions') {
      await loadSessions(ctx, signal);
      const linked = String(ctx.state?.params?.session_id || '').trim();
      if (!signal?.aborted && linked !== st.linkedSessionId) {
        st.linkedSessionId = linked;
        if (linked) await loadSessionCalls(ctx, linked);
      }
      return;
    }
    if (nextSub === 'traces') {
      void loadTraceChoices(ctx, signal);
      void matchSearchId(ctx, signal);
      await loadTraces(ctx, signal);
    }
  },

  onSpanChange(ctx) {
    st.ctx = ctx;
    if (!isStandaloneMode(ctx)) applyDeepLinkParams(ctx);
  },

  onSearch(ctx, _q) {
    st.ctx = ctx;
    if (isStandaloneMode(ctx)) return;
    if (st.activeSub === 'health' || st.activeSub === 'failures' || st.activeSub === 'clients') {
      if (st.coreLoaded) renderActiveTab(ctx);
      return;
    }
    if (st.searchTimer) clearTimeout(st.searchTimer);
    st.searchTimer = setTimeout(() => {
      st.searchTimer = null;
      if (!st.mounted) return;
      if (st.activeSub === 'calls') void loadCoreBatch(ctx);
      else if (st.activeSub === 'sessions') void loadSessions(ctx);
      else if (st.activeSub === 'traces') {
        void matchSearchId(ctx);
        void loadTraces(ctx);
      }
    }, 150);
  },

  unmount() {
    st.mounted = false;
    stopSettling();
    if (st.searchTimer) {
      clearTimeout(st.searchTimer);
      st.searchTimer = null;
    }
    if (st.sectionEl && st.onClickBound) {
      st.sectionEl.removeEventListener('click', st.onClickBound);
    }
    st = createInitialState();
  },
};
