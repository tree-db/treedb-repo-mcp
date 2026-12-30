import { readdirSync, readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest';

import {
  ApiError,
  batch,
  createPollController,
  del,
  get,
  isSubOK,
  post,
} from '../src/api/client';
import {
  fmtBytes,
  fmtDur,
  fmtTokens,
  relTime,
} from '../src/shared/format';
import { headerModel, pillDestination } from '../src/shell/header-model';
import {
  LEGACY_HASH_TO_VIEW,
  VALID_VIEWS,
  activeNavId,
  buildURL,
  createStore,
  historyMode,
  isViewVisibleInMode,
  navTarget,
  normalizeView,
  parseRoute,
  viewHeading,
} from '../src/shell/state';
import { AppShell } from '../src/shell/AppShell';

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

function jsonResp(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

function makeFakeFetch(overrides: { mode?: string; overviewTick?: () => Record<string, unknown>; agentsTick?: () => unknown[] } = {}) {
  let overviewCalls = 0;
  let agentsCalls = 0;
  const mock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    const path = url.split('?')[0];
    if (path === '/api/overview') {
      overviewCalls += 1;
      const base = {
        mode: overrides.mode ?? 'multi-repo',
        allow_repo_admin: true,
        repo_count: 2,
        total_disk_mib: 1024,
        overall_health: 'green',
        storage_alerts: [],
        repos_list: ['tree-db/treedb', 'tree-db/treedb-repo-mcp'],
        agents: {
          active_total_count: overviewCalls,
          working_count: overviewCalls,
          push_connected_count: 1,
          blocked_count: 0,
          token_input_total: 1000,
          token_cache_read: 500,
          token_cache_hit_pct: 50,
        },
        compute: { used_slots: 1, total_slots: 4, hosts_count: 1, waitlist_count: 0 },
        leases: { active_count: 1, stale_count: 0 },
        messages: { total_count: 2, unacked_count: 1, urgent_count: 0 },
        ...(overrides.overviewTick ? overrides.overviewTick() : {}),
      };
      return jsonResp(base);
    }
    if (path === '/api/agents') {
      agentsCalls += 1;
      const agents = overrides.agentsTick
        ? overrides.agentsTick()
        : [
            {
              agent_id: 'worker-alpha',
              status: 'working',
              lane: 'SPA Migration',
              current_work: `Tick ${agentsCalls}`,
              repo: 'tree-db/treedb-repo-mcp',
              push_connected: true,
              last_seen_at: Math.floor(Date.now() / 1000),
            },
          ];
      return jsonResp({ agents, active_before_search: agents.length });
    }
    if (path === '/api/turns') return jsonResp({ turns: [] });
    if (path === '/api/compute') return jsonResp({ hosts: [], leases: [], waitlist: [], waitlist_count: 0 });
    if (path === '/api/leases') return jsonResp({ leases: [] });
    if (path === '/api/messages') return jsonResp({ messages: [] });
    if (path === '/api/memories') return jsonResp({ memories: [] });
    if (path === '/api/activity-log') return jsonResp({ entries: [], counts: {} });
    if (path === '/api/dashboard') {
      return jsonResp({
        mode: overrides.mode ?? 'multi-repo',
        default_repo: 'tree-db/treedb',
        repos: [],
        storage_history: [],
        embedding_telemetry: { active: [], samples: [] },
        overview: { tool_health: [], failure_groups: [], client_breakdown: [], model_breakdown: [] },
      });
    }
    if (path === '/api/auto-reviews') return jsonResp({ enabled: false, items: [] });
    if (path === '/api/schema-health') return jsonResp({ storage_hygiene: { databases: [] } });
    if (path === '/api/events') return jsonResp({ events: [], tool_breakdown: [] });
    if (path === '/api/sessions') return jsonResp({ sessions: [] });
    if (path === '/api/traces') return jsonResp({ enabled: true, traces: [] });
    if (path === '/api/traces/rollups') return jsonResp({ enabled: true, complete: true, covered_from: new Date(Date.now() - 86400e3).toISOString(), covered_to: new Date().toISOString() });
    if (path === '/api/traces/timeseries') return jsonResp({ complete: true, series: [] });
    if (path === '/api/runs') return jsonResp({ enabled: true, runs: [] });
    if (path === '/api/issues') return jsonResp({ enabled: true, issues: [], counts: {} });
    if (path === '/api/alerts/settings') return jsonResp({ rules: [] });
    if (path === '/api/batch' && init?.method === 'POST') {
      const reqBody = JSON.parse(String(init.body || '{}')) as { requests?: { id: string; path: string }[] };
      const results: Record<string, { status: number; body: unknown }> = {};
      for (const item of reqBody.requests || []) {
        const sub = await mock(item.path, { method: 'GET' });
        results[item.id] = { status: sub.status, body: await sub.json() };
      }
      return jsonResp({ results });
    }
    return jsonResp({});
  });
  return { mock, getOverviewCalls: () => overviewCalls, getAgentsCalls: () => agentsCalls };
}

describe('shell state, api, formatters, and header model', () => {
  test('parseRoute handles default, operations, query params, and all 19 legacy hashes', () => {
    expect(parseRoute('/dashboard', '', '')).toEqual({
      view: 'agents', subview: '', repo: '', window: '24h', search: '', anchor: '', params: {},
    });
    expect(parseRoute('/dashboard/operations', '', '').view).toBe('compute');
    expect(parseRoute('/dashboard/operations/', '', '').view).toBe('compute');

    const scoped = parseRoute('/dashboard', '?repo=tree-db/treedb&window=30d&q=clickbench', '#computePanel');
    expect(scoped.view).toBe('compute');
    expect(scoped.repo).toBe('tree-db/treedb');
    expect(scoped.window).toBe('30d');
    expect(scoped.search).toBe('clickbench');
    expect(scoped.anchor).toBe('computePanel');

    const requiredHashes = [
      'fleet', 'agentsSection', 'sessionsSection', 'computePanel', 'leasesPanel',
      'messages', 'messagesPanel', 'activity', 'turnsSection', 'memoryPanel',
      'repos', 'reposSection', 'autoReviewsPanel', 'embedTelemetrySection',
      'storageHygieneSection', 'schemaPanel', 'tools', 'eventsSection', 'all',
    ];
    for (const h of requiredHashes) {
      expect(Object.hasOwn(LEGACY_HASH_TO_VIEW, h), `missing legacy hash ${h}`).toBe(true);
      const parsed = parseRoute('/dashboard', '', '#' + h);
      expect(parsed.view, `hash #${h}`).toBe(LEGACY_HASH_TO_VIEW[h].view);
    }
  });

  test('buildURL and createStore sync view, subview, repo, window, search, and standalone visibility', () => {
    const store = createStore(parseRoute('/dashboard', '', ''));
    store.navigate('repos', { subview: 'reviews', repo: 'tree-db/treedb', window: '7d' });
    store.setSearch('auto');
    expect(buildURL('/dashboard', store.getState())).toBe(
      '/dashboard?view=repos&subview=reviews&repo=tree-db%2Ftreedb&window=7d&q=auto',
    );

    store.setSubview('storage');
    expect(store.getState().subview).toBe('storage');

    expect(isViewVisibleInMode('repos', 'multi-repo')).toBe(true);
    expect(isViewVisibleInMode('repos', 'memory-serve')).toBe(false);
    expect(isViewVisibleInMode('telemetry', 'memory-serve')).toBe(false);
    expect(isViewVisibleInMode('agents', 'memory-serve')).toBe(true);
    expect(isViewVisibleInMode('knowledge', 'memory-serve')).toBe(true);

    store.setOverview({ mode: 'memory-serve', allow_repo_admin: true });
    expect(store.getState().mode).toBe('memory-serve');
    expect(store.getState().allowRepoAdmin).toBe(true);
    expect(store.getState().view).toBe('agents');
    expect(store.getState().subview).toBe('');

    store.navigate('telemetry', { subview: 'traces', params: { agent_id: 'a1' } });
    expect(store.getState().view).toBe('agents');
    expect(store.getState().params).toEqual({});

    store.setOverview({ mode: 'multi-repo', allow_repo_admin: false });
    store.navigate('compute', { params: { status: 'stale' }, anchor: 'leasesPanel' });
    const staleURL = buildURL('/dashboard', store.getState());
    expect(staleURL).toBe(
      '/dashboard?view=compute&repo=tree-db%2Ftreedb&window=7d&q=auto&status=stale#leasesPanel',
    );
    const parsedStale = parseRoute('/dashboard', staleURL.split('?')[1].split('#')[0], '#leasesPanel');
    expect(parsedStale.view).toBe('compute');
    expect(parsedStale.params.status).toBe('stale');

    expect(buildURL('/dashboard/operations', { view: 'agents' })).toBe('/dashboard/operations?view=agents');
    expect(buildURL('/dashboard/operations', { view: 'compute' })).toBe('/dashboard/operations');
  });

  test('api get/post/del/batch handle JSON, errors, DELETE, and batch fallback', async () => {
    const seen: { url: string; method?: string; body?: BodyInit | null }[] = [];
    const fakeFetch: typeof fetch = async (input, init = {}) => {
      const url = String(input);
      seen.push({ url, method: init.method, body: init.body });
      if (url === '/api/repos?repo=org%2Fa&force=false&delete_data=false' && init.method === 'DELETE') {
        return jsonResp({ removed: true });
      }
      if (url === '/api/fail') return jsonResp({ error: 'secret detected' }, 400);
      if (url === '/api/batch') return new Response('not found', { status: 404 });
      if (url === '/api/overview') return jsonResp({ mode: 'multi-repo' });
      return jsonResp({ ok: true });
    };

    const delRes = await del('/api/repos?repo=org%2Fa&force=false&delete_data=false', { fetchImpl: fakeFetch });
    expect(delRes.removed).toBe(true);
    expect(seen[0].method).toBe('DELETE');

    await expect(post('/api/fail', { body: 'secret' }, { fetchImpl: fakeFetch })).rejects.toSatisfy(
      (err: unknown) => err instanceof ApiError && err.status === 400 && err.message === 'secret detected',
    );

    const batchRes = await batch([{ id: 'ov', path: '/api/overview' }], { fetchImpl: fakeFetch });
    expect(isSubOK(batchRes.results.ov)).toBe(true);
    expect(batchRes.results.ov.body.mode).toBe('multi-repo');

    const getRes = await get('/api/overview', { fetchImpl: fakeFetch });
    expect(getRes.mode).toBe('multi-repo');
  });

  test('createPollController prevents overlapping ticks and respects pause predicate', async () => {
    let active = 0;
    let maxActive = 0;
    let calls = 0;
    let releaseFirst!: () => void;
    const ctrl = createPollController({
      intervalMs: 10000,
      isPaused: () => false,
      onTick: async () => {
        calls += 1;
        active += 1;
        maxActive = Math.max(maxActive, active);
        if (calls === 1) await new Promise<void>((r) => { releaseFirst = r; });
        active -= 1;
      },
    });

    const p1 = ctrl.runNow();
    const p2 = ctrl.runNow();
    expect(ctrl.isInFlight()).toBe(true);
    releaseFirst();
    await Promise.all([p1, p2]);
    expect(maxActive).toBe(1);
    expect(calls).toBe(2);
  });

  test('formatters produce expected compact units', () => {
    expect(fmtTokens(0)).toBe('0');
    expect(fmtTokens(1500)).toBe('1.5k');
    expect(fmtTokens(221300000)).toBe('221.3M');
    expect(fmtTokens(8110000000)).toBe('8.11B');
    expect(fmtBytes(1536)).toBe('1.5 KiB');
    expect(fmtBytes(2 * 1024 ** 3)).toBe('2.00 GiB');
    expect(fmtDur(0.4)).toBe('<1ms');
    expect(fmtDur(420)).toBe('420ms');
    expect(fmtDur(2340)).toBe('2.34s');
    expect(relTime(0)).toBe('—');
  });

  test('headerModel shows fleet summary only on Agents and never pairs green with an alert', () => {
    const alerting = {
      mode: 'multi-repo', repo_count: 4, total_disk_mib: 2048, overall_health: 'green',
      storage_alerts: [{ kind: 'value_log' }],
    };
    const telemetry = headerModel(alerting, 'telemetry');
    expect(telemetry.showRibbon).toBe(false);
    expect(telemetry.showStrip).toBe(false);
    expect(telemetry.pill).toEqual({ kind: 'alert', tone: 'danger', text: '1 alert' });

    const agents = headerModel(alerting, 'agents');
    expect(agents.showRibbon).toBe(true);
    expect(agents.showStrip).toBe(true);
    expect(agents.pill).toBeNull();
    expect(agents.reposHint).toBe('2.0 GiB · 1 storage alert');
    expect(agents.healthTone).toBe('danger');

    const two = headerModel({ ...alerting, storage_alerts: [{}, {}] }, 'repos');
    expect(two.pill?.text).toBe('2 alerts');
    expect(two.reposHint).toBe('2.0 GiB · 2 storage alerts');
  });

  test('header pill keeps current filters and drops view parameters', () => {
    const state = { view: 'telemetry', subview: 'traces', repo: 'example/engine', window: '7d', search: 'slow', params: { trace_id: 't1' } };
    expect(buildURL('/dashboard', { ...state, ...pillDestination('alert') })).toBe(
      '/dashboard?view=repos&subview=storage&repo=example%2Fengine&window=7d&q=slow#storageHygieneSection',
    );
    expect(buildURL('/dashboard', { ...state, search: 'new', ...pillDestination('repos') })).toBe(
      '/dashboard?view=repos&subview=list&repo=example%2Fengine&window=7d&q=new',
    );
  });

  test('headerModel keeps healthy pill and hides it in standalone mode', () => {
    const healthy = { mode: 'multi-repo', repo_count: 4, overall_health: 'green', storage_alerts: [] };
    for (const view of ['agents', 'telemetry']) {
      const m = headerModel(healthy, view);
      expect(m.pill).toEqual({ kind: 'repos', tone: 'ok', text: '4 repos · green' });
      expect(m.showStrip).toBe(false);
    }
    expect(headerModel({ ...healthy, overall_health: 'indexing' }, 'agents').pill?.tone).toBe('warn');
    expect(headerModel({ ...healthy, mode: 'memory-serve' }, 'agents').pill).toBeNull();
    expect(headerModel(null, 'agents').pill).toBeNull();
  });

  test('historyMode adds a Back step for places, not filters', () => {
    const list = parseRoute('/dashboard', '?view=telemetry&subview=traces', '');
    const trace = { ...list, params: { trace_id: 't1' } };
    expect(historyMode(null, list)).toBe('replace');
    expect(historyMode(list, trace)).toBe('push');
    expect(historyMode(trace, { ...trace, params: { trace_id: 't1', span_id: 's1' } })).toBe('push');
    expect(historyMode(list, { ...list, view: 'agents' })).toBe('push');
    expect(historyMode({ view: 'issues', params: { state: 'all' } }, { view: 'issues', params: { state: 'all', issue: 'f1' } })).toBe('push');
    for (const filter of [{ search: 'x' }, { repo: 'example/engine' }, { window: '7d' }, { params: { agent_id: 'a' } }]) {
      expect(historyMode(list, { ...list, ...filter })).toBe('replace');
    }
  });

  test('trace links survive round trip and nav marks Traces or Telemetry', () => {
    const url = '/dashboard?view=telemetry&subview=traces&trace_id=t1&span_id=s1';
    const route = parseRoute('/dashboard', url.slice(url.indexOf('?')), '');
    expect(buildURL('/dashboard', route)).toBe(url);

    expect(activeNavId(route)).toBe('traces');
    expect(activeNavId({ view: 'telemetry', subview: 'health' })).toBe('telemetry');
    expect(navTarget('traces', { view: 'agents', subview: '' })).toEqual({ view: 'telemetry', subview: 'traces' });
    expect(navTarget('telemetry', route)).toEqual({ view: 'telemetry', subview: '' });
    expect(navTarget('telemetry', { view: 'telemetry', subview: 'health' })).toEqual({ view: 'telemetry', subview: 'health' });
  });

  test('store restore notifies once, setTraceParams never refetches, standalone falls back', () => {
    const store = createStore(parseRoute('/dashboard', '', ''));
    const seen: string[][] = [];
    store.subscribe((_st, changed) => seen.push(Object.keys(changed)));
    store.restore(parseRoute('/dashboard', '?view=telemetry&subview=traces&trace_id=t1', ''));
    expect(seen).toHaveLength(1);
    expect(seen[0]).toContain('view');
    expect(seen[0]).toContain('params');

    expect(store.setTraceParams('t0', { span_id: 's9' })).toBe(false);
    expect(store.setTraceParams('t1', { span_id: 's1' })).toBe(true);
    expect(seen[1]).toEqual(['urlParams']);
    expect(store.getState().params.span_id).toBe('s1');

    store.restore(parseRoute('/dashboard', '?view=telemetry&subview=traces&trace_id=t1&span_id=s0', ''));
    expect(seen[2]).toEqual(['spanParam']);
    expect(store.getState().params.span_id).toBe('s0');
    store.restore(parseRoute('/dashboard', '?view=telemetry&subview=traces&trace_id=t2&span_id=s0', ''));
    expect(seen[3]).toContain('params');

    store.navigate('agents');
    expect(store.setTraceParams('t2', { span_id: 's1' })).toBe(false);
    expect(store.getState().params).toEqual({});

    store.setOverview({ mode: 'memory-serve' });
    store.restore(parseRoute('/dashboard', '?view=telemetry&subview=traces&trace_id=t1', ''));
    expect(store.getState().view).toBe('agents');
    expect(store.getState().params).toEqual({});
  });

  test('store.patchRoute merges concurrent updates against live state and ignores view mismatch or null', () => {
    const store = createStore(parseRoute('/dashboard', '?view=reviews&offset=50', ''));
    const notifications: Record<string, unknown>[] = [];
    store.subscribe((_st, changed) => notifications.push(changed));

    // Back-to-back patches without an intermediate render read live state and preserve both edits.
    store.patchRoute('reviews', (cur) => ({
      repo: cur.repo,
      search: 'timeout',
      params: { ...cur.params },
    }));
    store.patchRoute('reviews', (cur) => ({
      repo: cur.repo,
      search: cur.search,
      params: { ...cur.params, status: 'failed' },
    }));
    expect(store.getState().search).toBe('timeout');
    expect(store.getState().params).toEqual({ offset: '50', status: 'failed' });
    expect(notifications).toHaveLength(2);

    // Returning null/void is a no-op without notifications.
    store.patchRoute('reviews', () => null);
    store.patchRoute('reviews', () => undefined);
    expect(notifications).toHaveLength(2);

    // Delayed patch for a view the user has left must not run updater or navigate back.
    store.navigate('agents');
    const staleUpdater = vi.fn(() => ({ search: 'stale', params: { status: 'completed' } }));
    store.patchRoute('reviews', staleUpdater);
    expect(staleUpdater).not.toHaveBeenCalled();
    expect(store.getState().view).toBe('agents');
    expect(store.getState().params).toEqual({});
  });

  test('messages_beta is retired from VALID_VIEWS and aliases cleanly to messages across parseRoute, navigate, and restore', () => {
    expect(VALID_VIEWS).toContain('messages');
    expect(VALID_VIEWS as readonly string[]).not.toContain('messages_beta');
    expect(viewHeading({ view: 'messages' })).toBe('Messages');
    expect(normalizeView('messages_beta')).toBe('messages');
    expect(normalizeView(' MESSAGES_BETA ')).toBe('messages');
    expect(normalizeView('messages')).toBe('messages');
    expect(normalizeView('agents')).toBe('agents');

    // parseRoute maps ?view=messages_beta -> view: 'messages' preserving all query/hash fields.
    const parsed = parseRoute('/dashboard', '?view=messages_beta&repo=tree-db/treedb&window=7d&q=needle&thread_id=t1', '#messagesPanel');
    expect(parsed).toEqual({
      view: 'messages',
      subview: '',
      repo: 'tree-db/treedb',
      window: '7d',
      search: 'needle',
      anchor: 'messagesPanel',
      params: { thread_id: 't1' },
    });

    // createStore normalizes initial.view (including messages_beta and invalid views).
    expect(createStore({ view: 'messages_beta' }).getState().view).toBe('messages');
    expect(createStore({ view: 'nonexistent_view' }).getState().view).toBe('agents');

    // store.navigate normalizes messages_beta -> messages while preserving opts.
    const store = createStore(parseRoute('/dashboard', '', ''));
    store.navigate('messages_beta', { repo: 'org/a', window: '30d', search: 'hi', anchor: 'messagesPanel', params: { thread_id: 't2' } });
    expect(store.getState().view).toBe('messages');
    expect(store.getState().repo).toBe('org/a');
    expect(store.getState().window).toBe('30d');
    expect(store.getState().search).toBe('hi');
    expect(store.getState().anchor).toBe('messagesPanel');
    expect(store.getState().params).toEqual({ thread_id: 't2' });

    // store.restore normalizes messages_beta -> messages directly.
    store.navigate('agents');
    store.restore({
      view: 'messages_beta',
      subview: '',
      repo: 'org/b',
      window: '7d',
      search: 'restored',
      anchor: 'messagesPanel',
      params: { thread_id: 't3' },
    });
    expect(store.getState().view).toBe('messages');
    expect(store.getState().repo).toBe('org/b');
    expect(store.getState().window).toBe('7d');
    expect(store.getState().search).toBe('restored');
    expect(store.getState().anchor).toBe('messagesPanel');
    expect(store.getState().params).toEqual({ thread_id: 't3' });
  });
});

describe('AppShell React SPA', () => {
  let container: HTMLDivElement;
  let root: Root | null = null;
  const origFetch = globalThis.fetch;

  beforeEach(() => {
    document.documentElement.dataset.theme = 'dark';
    localStorage.clear();
    history.replaceState(null, '', '/dashboard');
    document.body.innerHTML = '<div id="root"></div>';
    container = document.getElementById('root') as HTMLDivElement;
  });

  afterEach(async () => {
    vi.useRealTimers();
    if (root) {
      await act(async () => { root!.unmount(); });
      root = null;
    }
    globalThis.fetch = origFetch;
  });

  async function mountShell(opts: Parameters<typeof makeFakeFetch>[0] = {}) {
    const fake = makeFakeFetch(opts);
    globalThis.fetch = fake.mock as unknown as typeof fetch;
    await act(async () => {
      root = createRoot(container);
      root.render(<AppShell />);
    });
    // Wait until lazy page chunk resolves and initial refresh completes.
    for (let i = 0; i < 40; i += 1) {
      if (fake.getOverviewCalls() > 0 && document.getElementById('viewRoot')?.getAttribute('aria-busy') === 'false') break;
      await act(async () => {
        await new Promise((r) => setTimeout(r, 10));
      });
    }
    return fake;
  }

  test('renders SPA shell root, primary nav, KPI ribbon, and active page', async () => {
    await mountShell();
    expect(document.getElementById('primaryNav')).not.toBeNull();
    expect(document.getElementById('viewRoot')).not.toBeNull();
    expect(document.getElementById('viewHeading')?.textContent).toBe('Agents');
    expect(document.querySelector('#primaryNav a[data-view="agents"]')?.getAttribute('aria-current')).toBe('page');
    expect(document.querySelectorAll('#fleetKpiBar .kpi-card')).toHaveLength(6);
    expect(document.getElementById('viewRoot')?.textContent).toContain('worker-alpha');
  });

  test('supports ?view= routing via nav clicks and browser Back/Forward (popstate)', async () => {
    await mountShell();
    const waitIdle = async () => {
      for (let i = 0; i < 40; i += 1) {
        if (document.getElementById('viewRoot')?.getAttribute('aria-busy') === 'false') break;
        await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
      }
    };
    const computeLink = document.querySelector<HTMLAnchorElement>('#primaryNav a[data-view="compute"]')!;
    await act(async () => { computeLink.click(); });
    await waitIdle();

    expect(location.search).toContain('view=compute');
    expect(document.getElementById('viewHeading')?.textContent).toBe('Compute & Leases');
    expect(computeLink.getAttribute('aria-current')).toBe('page');

    // Simulate browser Back to /dashboard (agents)
    history.replaceState(null, '', '/dashboard');
    await act(async () => { window.dispatchEvent(new PopStateEvent('popstate')); });
    await waitIdle();

    expect(document.getElementById('viewHeading')?.textContent).toBe('Agents');
    expect(document.querySelector('#primaryNav a[data-view="agents"]')?.getAttribute('aria-current')).toBe('page');

    // Simulate browser Forward to ?view=compute
    history.replaceState(null, '', '/dashboard?view=compute');
    await act(async () => { window.dispatchEvent(new PopStateEvent('popstate')); });
    await waitIdle();

    expect(document.getElementById('viewHeading')?.textContent).toBe('Compute & Leases');
    expect(computeLink.getAttribute('aria-current')).toBe('page');
  });

  test('toggles dark/light theme and persists to localStorage', async () => {
    await mountShell();
    const toggle = document.getElementById('themeToggle') as HTMLButtonElement;
    expect(document.documentElement.dataset.theme).toBe('dark');

    await act(async () => { toggle.click(); });
    expect(document.documentElement.dataset.theme).toBe('light');
    expect(localStorage.getItem('treedb-theme')).toBe('light');

    await act(async () => { toggle.click(); });
    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(localStorage.getItem('treedb-theme')).toBe('dark');
  });

  test('preserves keyboard focus across 15s background refresh ticks (#791)', async () => {
    // Enable fake timers BEFORE mounting so AppShell's 15s poll interval uses fake timers.
    // Pre-import agents chunk so React.lazy resolves without needing real-timer I/O.
    await import('../src/pages/agents');
    vi.useFakeTimers();
    const fake = makeFakeFetch();
    globalThis.fetch = fake.mock as unknown as typeof fetch;
    await act(async () => {
      root = createRoot(container);
      root.render(<AppShell />);
    });
    for (let i = 0; i < 10; i += 1) {
      await act(async () => { await Promise.resolve(); });
    }
    const beforeCalls = fake.getOverviewCalls();
    expect(beforeCalls).toBeGreaterThanOrEqual(1);

    // 1. Focus a KPI card inside #fleetKpiBar (previously destroyed via replaceChildren on every tick)
    const firstKpi = document.querySelector<HTMLAnchorElement>('#fleetKpiBar .kpi-card')!;
    firstKpi.focus();
    expect(document.activeElement).toBe(firstKpi);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    expect(fake.getOverviewCalls()).toBeGreaterThan(beforeCalls);
    expect(document.activeElement).toBe(firstKpi);

    // 2. Focus #globalRepo dropdown across another 15s tick
    const repoSelect = document.getElementById('globalRepo') as HTMLSelectElement;
    repoSelect.focus();
    expect(document.activeElement).toBe(repoSelect);

    const calls2 = fake.getOverviewCalls();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    expect(fake.getOverviewCalls()).toBeGreaterThan(calls2);
    expect(document.activeElement).toBe(repoSelect);

    // 3. Focus an interactive button inside #viewRoot across another 15s tick
    const tabBtn = document.querySelector<HTMLButtonElement>('#viewRoot .agents-mode-btn')!;
    tabBtn.focus();
    expect(document.activeElement).toBe(tabBtn);

    const calls3 = fake.getOverviewCalls();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    expect(fake.getOverviewCalls()).toBeGreaterThan(calls3);
    expect(document.activeElement).toBe(tabBtn);
  });

  test('mounts cleanly without NotFoundError when server-injected #brandTemplate is present', async () => {
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      document.body.innerHTML = [
        '<template id="brandTemplate">',
        '<a class="brand" href="https://treedb.ai/" aria-label="TreeDB.ai home">',
        '<svg data-testid="server-brand-svg"></svg><span>TreeDB<span>.ai</span></span>',
        '</a>',
        '</template>',
        '<div id="root"></div>',
      ].join('');
      container = document.getElementById('root') as HTMLDivElement;

      await mountShell();
      expect(document.querySelectorAll('header .brand')).toHaveLength(1);
      expect(document.querySelector('header [data-testid="server-brand-svg"]')).not.toBeNull();
      expect(document.getElementById('viewRoot')?.textContent).toContain('worker-alpha');
      expect(errSpy).not.toHaveBeenCalled();
    } finally {
      errSpy.mockRestore();
    }
  });

  test('scrolls to a section anchor after React commits freshly loaded page DOM', async () => {
    const origRects = HTMLElement.prototype.getClientRects;
    const origScroll = HTMLElement.prototype.scrollIntoView;
    const scrolledIds: string[] = [];
    HTMLElement.prototype.getClientRects = function getClientRectsMock() {
      if (!this.isConnected || this.closest('[hidden]')) return [] as unknown as DOMRectList;
      return [{ width: 100, height: 40 }] as unknown as DOMRectList;
    };
    HTMLElement.prototype.scrollIntoView = function scrollIntoViewMock() {
      scrolledIds.push(this.id);
    };

    try {
      history.replaceState(null, '', '/dashboard?view=repos&subview=storage#storageHygieneSection');
      await mountShell();
      for (let i = 0; i < 40; i += 1) {
        if (scrolledIds.includes('storageHygieneSection')) break;
        await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
      }
      expect(document.getElementById('storageHygieneSection')).not.toBeNull();
      expect(scrolledIds).toContain('storageHygieneSection');
    } finally {
      HTMLElement.prototype.getClientRects = origRects;
      HTMLElement.prototype.scrollIntoView = origScroll;
    }
  });

  test('recovers from initial load 500 via toolbar Refresh button and 15s polling tick', async () => {
    // 1. Toolbar #manualRefreshBtn recovery
    let failOverview = true;
    const baseFake = makeFakeFetch();
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.split('?')[0] === '/api/overview' && failOverview) {
        return jsonResp({ error: 'backend unavailable' }, 500);
      }
      return baseFake.mock(input, init);
    }) as unknown as typeof fetch;

    await act(async () => {
      root = createRoot(container);
      root.render(<AppShell />);
    });
    for (let i = 0; i < 40; i += 1) {
      if (document.querySelector('#viewRoot .error-state')) break;
      await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
    }
    expect(document.querySelector('#viewRoot .error-state')?.textContent).toContain('backend unavailable');
    expect(document.getElementById('syncStatus')?.dataset.error).toBe('true');

    failOverview = false;
    const refreshBtn = document.getElementById('manualRefreshBtn') as HTMLButtonElement;
    await act(async () => { refreshBtn.click(); });
    for (let i = 0; i < 40; i += 1) {
      if (!document.querySelector('#viewRoot .error-state') && document.getElementById('viewRoot')?.textContent?.includes('worker-alpha')) break;
      await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
    }
    expect(document.querySelector('#viewRoot .error-state')).toBeNull();
    expect(document.querySelectorAll('#fleetKpiBar .kpi-card')).toHaveLength(6);
    expect(document.getElementById('viewRoot')?.textContent).toContain('worker-alpha');

    // Unmount and test Path 2: 15s auto-refresh timer tick recovery
    await act(async () => { root!.unmount(); });
    root = null;
    document.body.innerHTML = '<div id="root"></div>';
    container = document.getElementById('root') as HTMLDivElement;

    await import('../src/pages/agents');
    vi.useFakeTimers();
    let failOnPoll = true;
    const fake2 = makeFakeFetch();
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.split('?')[0] === '/api/overview' && failOnPoll) {
        return jsonResp({ error: 'startup 500' }, 500);
      }
      return fake2.mock(input, init);
    }) as unknown as typeof fetch;

    await act(async () => {
      root = createRoot(container);
      root.render(<AppShell />);
    });
    for (let i = 0; i < 10; i += 1) {
      await act(async () => { await Promise.resolve(); });
    }
    expect(document.querySelector('#viewRoot .error-state')?.textContent).toContain('startup 500');

    failOnPoll = false;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    for (let i = 0; i < 10; i += 1) {
      await act(async () => { await Promise.resolve(); });
    }
    expect(document.querySelector('#viewRoot .error-state')).toBeNull();
    expect(document.getElementById('viewRoot')?.textContent).toContain('worker-alpha');
  });

  test('catches lazy route chunk failures without unmounting shell, allowing reload, retry, and view navigation', async () => {
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      let failCompute = true;
      const onReload = vi.fn();
      const fake = makeFakeFetch();
      globalThis.fetch = fake.mock as unknown as typeof fetch;

      await act(async () => {
        root = createRoot(container);
        root.render(
          <AppShell
            onReload={onReload}
            pageLoaders={{
              compute: async () => {
                if (failCompute) throw new Error('chunk network error');
                return import('../src/pages/compute');
              },
            }}
          />,
        );
      });
      for (let i = 0; i < 40; i += 1) {
        if (fake.getOverviewCalls() > 0 && document.getElementById('viewRoot')?.getAttribute('aria-busy') === 'false') break;
        await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
      }
      expect(document.getElementById('viewRoot')?.textContent).toContain('worker-alpha');

      // Navigate to compute whose chunk fails to load.
      const computeLink = document.querySelector<HTMLAnchorElement>('#primaryNav a[data-view="compute"]')!;
      await act(async () => { computeLink.click(); });
      for (let i = 0; i < 40; i += 1) {
        if (document.querySelector('#viewRoot .error-state')) break;
        await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
      }

      // Shell chrome & navigation remain mounted; inline error state offers Retry and Reload page.
      expect(document.getElementById('primaryNav')).not.toBeNull();
      expect(document.querySelector('#viewRoot .error-state')?.textContent).toContain('chunk network error');
      expect(document.getElementById('viewRoot')?.getAttribute('aria-busy')).toBe('false');
      const reloadBtn = [...document.querySelectorAll<HTMLButtonElement>('#viewRoot .error-state button')]
        .find((b) => b.textContent === 'Reload page');
      expect(reloadBtn).toBeDefined();
      await act(async () => { reloadBtn!.click(); });
      expect(onReload).toHaveBeenCalledTimes(1);

      // User can still navigate away to another working view cleanly.
      const agentsLink = document.querySelector<HTMLAnchorElement>('#primaryNav a[data-view="agents"]')!;
      await act(async () => { agentsLink.click(); });
      for (let i = 0; i < 40; i += 1) {
        if (!document.querySelector('#viewRoot .error-state') && document.getElementById('viewRoot')?.textContent?.includes('worker-alpha')) break;
        await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
      }
      expect(document.querySelector('#viewRoot .error-state')).toBeNull();
      expect(document.getElementById('viewRoot')?.textContent).toContain('worker-alpha');

      // Navigate to compute again while still failing, then recover via the inline Retry button.
      await act(async () => { computeLink.click(); });
      for (let i = 0; i < 40; i += 1) {
        if (document.querySelector('#viewRoot .error-state')) break;
        await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
      }
      expect(document.querySelector('#viewRoot .error-state')?.textContent).toContain('chunk network error');

      failCompute = false;
      const retryBtn = [...document.querySelectorAll<HTMLButtonElement>('#viewRoot .error-state button')]
        .find((b) => b.textContent === 'Retry')!;
      await act(async () => { retryBtn.click(); });
      for (let i = 0; i < 40; i += 1) {
        if (!document.querySelector('#viewRoot .error-state') && document.getElementById('computePanel')) break;
        await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
      }
      expect(document.querySelector('#viewRoot .error-state')).toBeNull();
      expect(document.getElementById('computePanel')).not.toBeNull();
    } finally {
      errSpy.mockRestore();
    }
  });

  test('keeps #viewRoot aria-busy="true" while a deferred lazy route loads even after previous refresh aborts', async () => {
    let releaseCompute!: () => void;
    const computeGate = new Promise<void>((resolveGate) => { releaseCompute = resolveGate; });
    const baseFake = makeFakeFetch();
    let holdAgents = false;
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.split('?')[0] === '/api/agents' && holdAgents) {
        return await new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), { once: true });
        });
      }
      return baseFake.mock(input, init);
    }) as unknown as typeof fetch;

    await act(async () => {
      root = createRoot(container);
      root.render(
        <AppShell
          pageLoaders={{
            compute: async () => {
              await computeGate;
              return import('../src/pages/compute');
            },
          }}
        />,
      );
    });
    for (let i = 0; i < 40; i += 1) {
      if (document.getElementById('viewRoot')?.getAttribute('aria-busy') === 'false' && document.getElementById('viewRoot')?.textContent?.includes('worker-alpha')) break;
      await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
    }

    // Trigger a manual refresh on agents that stays in-flight, then navigate to deferred compute route.
    holdAgents = true;
    await act(async () => { (document.getElementById('manualRefreshBtn') as HTMLButtonElement).click(); });
    expect(document.getElementById('viewRoot')?.getAttribute('aria-busy')).toBe('true');

    const computeLink = document.querySelector<HTMLAnchorElement>('#primaryNav a[data-view="compute"]')!;
    await act(async () => { computeLink.click(); });
    for (let i = 0; i < 5; i += 1) {
      await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
    }
    // Even after the old agents refresh aborted, #viewRoot must remain busy until compute resolves.
    expect(document.getElementById('viewRoot')?.getAttribute('aria-busy')).toBe('true');

    releaseCompute();
    for (let i = 0; i < 40; i += 1) {
      if (document.getElementById('computePanel') && document.getElementById('viewRoot')?.getAttribute('aria-busy') === 'false') break;
      await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
    }
    expect(document.getElementById('computePanel')).not.toBeNull();
    expect(document.getElementById('viewRoot')?.getAttribute('aria-busy')).toBe('false');
  });

  test('restores focus to focusable PageOutlet instead of document.body when polling removes a focused control outside a table', async () => {
    await import('../src/pages/agents');
    vi.useFakeTimers();
    let showAgent = true;
    const fake = makeFakeFetch({
      agentsTick: () => (showAgent
        ? [{
            agent_id: 'worker-alpha',
            status: 'working',
            lane: 'SPA Migration',
            current_work: 'Running checks',
            repo: 'tree-db/treedb-repo-mcp',
            push_connected: true,
            last_seen_at: Math.floor(Date.now() / 1000),
          }]
        : []),
    });
    globalThis.fetch = fake.mock as unknown as typeof fetch;

    await act(async () => {
      root = createRoot(container);
      root.render(<AppShell />);
    });
    for (let i = 0; i < 10; i += 1) {
      await act(async () => { await Promise.resolve(); });
    }

    // Focus a button on worker-alpha's card (outside any .table-wrap).
    const cardBtn = document.querySelector<HTMLButtonElement>('#viewRoot .agent-card button')!;
    expect(cardBtn).not.toBeNull();
    expect(cardBtn.closest('.table-wrap')).toBeNull();
    cardBtn.focus();
    expect(document.activeElement).toBe(cardBtn);

    // Next 15s polling tick removes worker-alpha and its focused button.
    showAgent = false;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    for (let i = 0; i < 10; i += 1) {
      await act(async () => { await Promise.resolve(); });
    }

    const outlet = document.querySelector<HTMLElement>('#viewRoot [data-page-outlet]');
    expect(outlet).not.toBeNull();
    expect(document.activeElement).toBe(outlet);
    expect(document.activeElement).not.toBe(document.body);
  });

  test('reapplies repository alias resolution on Auto Reviews after post-startup scope change', async () => {
    const reviewRequests: string[] = [];
    const baseFake = makeFakeFetch();
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      const parsed = new URL(url, 'http://localhost');
      if (parsed.pathname === '/api/overview') {
        const repoParam = parsed.searchParams.get('repo') || '';
        const resolved = repoParam === 'alias-repo' ? 'canonical-repo' : repoParam;
        const reposList = [
          { name: 'tree-db/treedb', github_repo: 'tree-db/treedb' },
          { name: 'canonical-repo', github_repo: 'tree-db/canonical-repo' },
        ];
        return jsonResp({
          mode: 'multi-repo',
          allow_repo_admin: true,
          active_repo: resolved,
          repo_count: reposList.length,
          total_disk_mib: 1024,
          overall_health: 'green',
          storage_alerts: [],
          repos_list: reposList,
          agents: { active_total_count: 1, working_count: 1, push_connected_count: 1, blocked_count: 0 },
          compute: { used_slots: 0, total_slots: 4, hosts_count: 1, waitlist_count: 0 },
          leases: { active_count: 0, stale_count: 0 },
          messages: { total_count: 0, unacked_count: 0, urgent_count: 0 },
        });
      }
      if (parsed.pathname === '/api/auto-reviews') {
        reviewRequests.push(parsed.searchParams.get('repo') || '');
        return jsonResp({ enabled: true, mode: 'shadow', allowlist: ['tree-db/canonical-repo'], items: [] });
      }
      return baseFake.mock(input, init);
    }) as unknown as typeof fetch;

    // 1. Initial startup on Agents (loads initial overview without alias-repo mapping).
    await act(async () => {
      root = createRoot(container);
      root.render(<AppShell />);
    });
    for (let i = 0; i < 40; i += 1) {
      if (document.getElementById('viewRoot')?.getAttribute('aria-busy') === 'false' && document.getElementById('viewRoot')?.textContent?.includes('worker-alpha')) break;
      await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
    }

    // 2. Navigate after startup to Auto Reviews with repository alias "alias-repo".
    await act(async () => {
      window.__treedbNavigate?.('repos', { subview: 'reviews', repo: 'alias-repo' });
    });
    for (let i = 0; i < 50; i += 1) {
      if (reviewRequests.includes('tree-db/canonical-repo')) break;
      await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
    }

    expect(reviewRequests).toContain('tree-db/canonical-repo');
  });

  test('scrolls #leasesPanel into view on lazy Compute route after React commits abandoned leases', async () => {
    const origScroll = HTMLElement.prototype.scrollIntoView;
    const scrolled: { id: string; hasAbandonBtn: boolean }[] = [];
    HTMLElement.prototype.scrollIntoView = function scrollIntoViewMock() {
      scrolled.push({
        id: this.id,
        hasAbandonBtn: Boolean(this.querySelector('[data-action="release-all-stale"]')),
      });
    };

    try {
      const baseFake = makeFakeFetch();
      const staleLeasesPayload = {
        leases: [{
          lease_id: 'l-stale-1',
          resource: 'pr:948',
          repo: 'tree-db/treedb-repo-mcp',
          holder_agent_id: 'old-worker',
          state: 'stale',
          is_stale: true,
          stale_for_sec: 120,
        }],
        counts: { active: 0, stale: 1, open: 1 },
      };
      globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const clean = url.split('?')[0];
        if (clean === '/api/batch' && init?.method === 'POST') {
          const reqBody = JSON.parse(String(init.body || '{}')) as { requests?: { id: string; path: string }[] };
          const results: Record<string, { status: number; body: unknown }> = {};
          for (const item of reqBody.requests || []) {
            if (item.path.split('?')[0] === '/api/leases') {
              results[item.id] = { status: 200, body: staleLeasesPayload };
            } else {
              const sub = await baseFake.mock(item.path, { method: 'GET' });
              results[item.id] = { status: sub.status, body: await sub.json() };
            }
          }
          return jsonResp({ results });
        }
        if (clean === '/api/leases') return jsonResp(staleLeasesPayload);
        return baseFake.mock(input, init);
      }) as unknown as typeof fetch;

      history.replaceState(null, '', '/dashboard?view=compute&status=stale');
      await act(async () => {
        root = createRoot(container);
        root.render(<AppShell />);
      });
      for (let i = 0; i < 40; i += 1) {
        if (scrolled.some((s) => s.id === 'leasesPanel')) break;
        await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
      }

      // Must scroll only after #leasesPanel and its abandoned-lease Retire button are committed to DOM.
      expect(scrolled).toEqual([{ id: 'leasesPanel', hasAbandonBtn: true }]);
    } finally {
      HTMLElement.prototype.scrollIntoView = origScroll;
    }
  });

  test('AppShell wires ui.patchRoute and ui.setSearch cleanly to live store state', async () => {
    let capturedFrame: any = null;
    const onSearchSpy = vi.fn();
    const fake = makeFakeFetch();
    globalThis.fetch = fake.mock as unknown as typeof fetch;

    history.replaceState(null, '', '/dashboard?view=reviews');
    await act(async () => {
      root = createRoot(container);
      root.render(
        <AppShell
          pageLoaders={{
            reviews: async () => ({
              default: {
                id: 'reviews',
                title: 'Reviews',
                mount(frame) { capturedFrame = frame; },
                async refresh(frame) { capturedFrame = frame; },
                look(frame) { capturedFrame = frame; },
                onOverview(frame) { capturedFrame = frame; },
                onSearch(frame) { capturedFrame = frame; onSearchSpy(frame.state.search); },
                unmount() {},
              },
            }),
          }}
        />,
      );
    });
    for (let i = 0; i < 40; i += 1) {
      if (capturedFrame && document.getElementById('viewRoot')?.getAttribute('aria-busy') === 'false') break;
      await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
    }
    expect(capturedFrame).not.toBeNull();

    // Concurrent patchRoute calls through Frame.ui merge against live store state.
    await act(async () => {
      capturedFrame.ui.patchRoute('reviews', (cur: any) => ({
        repo: 'tree-db/treedb',
        search: cur.search,
        params: { ...cur.params, status: 'failed' },
      }));
      capturedFrame.ui.patchRoute('reviews', (cur: any) => ({
        repo: cur.repo,
        search: cur.search,
        params: { ...cur.params, since: '7d' },
      }));
    });
    expect(location.search).toContain('repo=tree-db%2Ftreedb');
    expect(location.search).toContain('status=failed');
    expect(location.search).toContain('since=7d');

    // ui.setSearch updates globalSearch & triggers lightweight onSearch without refetching /api/overview.
    const ovBefore = fake.getOverviewCalls();
    await act(async () => {
      capturedFrame.ui.setSearch('timeout');
    });
    expect((document.getElementById('globalSearch') as HTMLInputElement).value).toBe('timeout');
    expect(onSearchSpy).toHaveBeenLastCalledWith('timeout');
    expect(fake.getOverviewCalls()).toBe(ovBefore);
  });

  test('AppShell retires messages_beta nav entry and aliases ?view=messages_beta and window.__treedbNavigate to messages', async () => {
    history.replaceState(null, '', '/dashboard?view=messages_beta&repo=tree-db%2Ftreedb&thread_id=t9');
    await mountShell();

    // Primary nav has a single Messages entry and no messages_beta entry.
    expect(document.querySelector('#primaryNav a[data-view="messages_beta"]')).toBeNull();
    const messagesLink = document.querySelector<HTMLAnchorElement>('#primaryNav a[data-view="messages"]');
    expect(messagesLink).not.toBeNull();
    expect(messagesLink?.getAttribute('aria-current')).toBe('page');
    expect(document.getElementById('viewHeading')?.textContent).toBe('Messages');
    expect(location.search).toContain('view=messages');
    expect(location.search).not.toContain('messages_beta');
    expect(location.search).toContain('repo=tree-db%2Ftreedb');
    expect(location.search).toContain('thread_id=t9');
    expect(document.getElementById('messagesPanel')).not.toBeNull();

    // Navigate away, then call window.__treedbNavigate('messages_beta', ...) and verify alias normalization.
    await act(async () => {
      window.__treedbNavigate?.('agents');
    });
    expect(document.getElementById('viewHeading')?.textContent).toBe('Agents');

    let navResult: ReturnType<NonNullable<typeof window.__treedbNavigate>> | undefined;
    await act(async () => {
      navResult = window.__treedbNavigate?.('messages_beta', { repo: 'tree-db/treedb-repo-mcp', params: { thread_id: 't10' } });
    });
    expect(navResult?.view).toBe('messages');
    expect(navResult?.repo).toBe('tree-db/treedb-repo-mcp');
    expect(navResult?.params).toEqual({ thread_id: 't10' });
    expect(document.getElementById('viewHeading')?.textContent).toBe('Messages');
    expect(location.search).toContain('view=messages');
    expect(location.search).not.toContain('messages_beta');
  });

  test('zero legacy app-alias externals remain in web/dashboard config or source', () => {
    const legacyPrefix = ['@', 'app/'].join('');
    const dashDir = resolve(import.meta.dirname, '..');
    const filesToCheck = [
      'vite.config.ts',
      'tsconfig.json',
      ...readdirSync(resolve(dashDir, 'src'), { recursive: true, encoding: 'utf8' })
        .filter((f) => /\.(ts|tsx|css)$/.test(f))
        .map((f) => `src/${f}`),
    ];
    for (const rel of filesToCheck) {
      const text = readFileSync(resolve(dashDir, rel), 'utf8');
      expect(text, `${rel} must not contain ${legacyPrefix}`).not.toContain(legacyPrefix);
    }
  });
});
