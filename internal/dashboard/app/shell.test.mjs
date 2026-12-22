import test from 'node:test';
import assert from 'node:assert/strict';

import {
  LEGACY_HASH_TO_VIEW,
  activeNavId,
  buildURL,
  createStore,
  historyMode,
  isViewVisibleInMode,
  navTarget,
  parseRoute,
} from './state.js';
import { headerModel, pillDestination } from './header-model.js';
import {
  ApiError,
  batch,
  createPollController,
  del,
  get,
  isSubOK,
  post,
} from './api.js';
import {
  fmtBytes,
  fmtDur,
  fmtTokens,
  relTime,
} from './components.js';

test('parseRoute handles default, operations, query params, and all 19 legacy hashes', () => {
  assert.deepEqual(parseRoute('/dashboard', '', ''), {
    view: 'agents', subview: '', repo: '', window: '24h', search: '', anchor: '', params: {},
  });
  assert.equal(parseRoute('/dashboard/operations', '', '').view, 'compute');
  assert.equal(parseRoute('/dashboard/operations/', '', '').view, 'compute');

  const scoped = parseRoute('/dashboard', '?repo=tree-db/treedb&window=30d&q=clickbench', '#computePanel');
  assert.equal(scoped.view, 'compute');
  assert.equal(scoped.repo, 'tree-db/treedb');
  assert.equal(scoped.window, '30d');
  assert.equal(scoped.search, 'clickbench');
  assert.equal(scoped.anchor, 'computePanel');

  // Verify every required legacy hash resolves to a valid view.
  const requiredHashes = [
    'fleet', 'agentsSection', 'sessionsSection', 'computePanel', 'leasesPanel',
    'messages', 'messagesPanel', 'activity', 'turnsSection', 'memoryPanel',
    'repos', 'reposSection', 'autoReviewsPanel', 'embedTelemetrySection',
    'storageHygieneSection', 'schemaPanel', 'tools', 'eventsSection', 'all',
  ];
  for (const h of requiredHashes) {
    assert.ok(Object.hasOwn(LEGACY_HASH_TO_VIEW, h), `missing legacy hash ${h}`);
    const parsed = parseRoute('/dashboard', '', '#' + h);
    assert.equal(parsed.view, LEGACY_HASH_TO_VIEW[h].view, `hash #${h}`);
  }
});

test('buildURL and createStore sync view, subview, repo, window, search, and standalone visibility', () => {
  const store = createStore(parseRoute('/dashboard', '', ''));
  store.navigate('repos', { subview: 'reviews', repo: 'tree-db/treedb', window: '7d' });
  store.setSearch('auto');
  assert.equal(
    buildURL('/dashboard', store.getState()),
    '/dashboard?view=repos&subview=reviews&repo=tree-db%2Ftreedb&window=7d&q=auto',
  );

  store.setSubview('storage');
  assert.equal(store.getState().subview, 'storage');

  assert.equal(isViewVisibleInMode('repos', 'multi-repo'), true);
  assert.equal(isViewVisibleInMode('repos', 'memory-serve'), false);
  assert.equal(isViewVisibleInMode('telemetry', 'memory-serve'), false);
  assert.equal(isViewVisibleInMode('agents', 'memory-serve'), true);
  assert.equal(isViewVisibleInMode('knowledge', 'memory-serve'), true);

  store.setOverview({ mode: 'memory-serve', allow_repo_admin: true });
  assert.equal(store.getState().mode, 'memory-serve');
  assert.equal(store.getState().allowRepoAdmin, true);
  // Unsupported multi-repo view redirects cleanly to agents in standalone mode.
  assert.equal(store.getState().view, 'agents');
  assert.equal(store.getState().subview, '');

  // Navigating to a hidden view in standalone mode stays on agents.
  store.navigate('telemetry', { subview: 'traces', params: { agent_id: 'a1' } });
  assert.equal(store.getState().view, 'agents');
  assert.deepEqual(store.getState().params, {});

  // View-specific params (e.g. status=stale) round-trip through buildURL & parseRoute.
  store.setOverview({ mode: 'multi-repo', allow_repo_admin: false });
  store.navigate('compute', { params: { status: 'stale' }, anchor: 'leasesPanel' });
  const staleURL = buildURL('/dashboard', store.getState());
  assert.equal(
    staleURL,
    '/dashboard?view=compute&repo=tree-db%2Ftreedb&window=7d&q=auto&status=stale#leasesPanel',
  );
  const parsedStale = parseRoute('/dashboard', staleURL.split('?')[1].split('#')[0], '#leasesPanel');
  assert.equal(parsedStale.view, 'compute');
  assert.equal(parsedStale.params.status, 'stale');

  // On /dashboard/operations (default view = compute), navigating to agents preserves ?view=agents.
  assert.equal(buildURL('/dashboard/operations', { view: 'agents' }), '/dashboard/operations?view=agents');
  assert.equal(buildURL('/dashboard/operations', { view: 'compute' }), '/dashboard/operations');
});

test('api get/post/del/batch handle JSON, errors, DELETE, and batch fallback', async () => {
  const seen = [];
  const fakeFetch = async (url, init) => {
    seen.push({ url, method: init.method, body: init.body, ct: init.headers?.['Content-Type'] });
    if (url === '/api/repos?repo=org%2Fa&force=false&delete_data=false' && init.method === 'DELETE') {
      return new Response(JSON.stringify({ removed: true }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      });
    }
    if (url === '/api/fail') {
      return new Response(JSON.stringify({ error: 'secret detected' }), {
        status: 400,
        headers: { 'content-type': 'application/json' },
      });
    }
    if (url === '/api/batch') {
      return new Response('not found', { status: 404 });
    }
    if (url === '/api/overview') {
      return new Response(JSON.stringify({ mode: 'multi-repo' }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      });
    }
    return new Response(JSON.stringify({ ok: true }), {
      status: 200,
      headers: { 'content-type': 'application/json' },
    });
  };

  const delRes = await del('/api/repos?repo=org%2Fa&force=false&delete_data=false', { fetchImpl: fakeFetch });
  assert.equal(delRes.removed, true);
  assert.equal(seen[0].method, 'DELETE');

  await assert.rejects(
    () => post('/api/fail', { body: 'secret' }, { fetchImpl: fakeFetch }),
    (err) => err instanceof ApiError && err.status === 400 && err.message === 'secret detected',
  );

  // Batch fallback when /api/batch returns 404
  const batchRes = await batch([{ id: 'ov', path: '/api/overview' }], { fetchImpl: fakeFetch });
  assert.equal(isSubOK(batchRes.results.ov), true);
  assert.equal(batchRes.results.ov.body.mode, 'multi-repo');

  const getRes = await get('/api/overview', { fetchImpl: fakeFetch });
  assert.equal(getRes.mode, 'multi-repo');
});

test('createPollController prevents overlapping ticks and respects pause predicate', async () => {
  let active = 0;
  let maxActive = 0;
  let calls = 0;
  let releaseFirst;
  const ctrl = createPollController({
    intervalMs: 10000,
    isPaused: () => false,
    onTick: async () => {
      calls++;
      active++;
      maxActive = Math.max(maxActive, active);
      if (calls === 1) {
        await new Promise((r) => { releaseFirst = r; });
      }
      active--;
    },
  });

  const p1 = ctrl.runNow();
  const p2 = ctrl.runNow();
  assert.equal(ctrl.isInFlight(), true);
  releaseFirst();
  await Promise.all([p1, p2]);
  assert.equal(maxActive, 1);
  assert.equal(calls, 2);
});

test('components formatters produce expected compact units', () => {
  assert.equal(fmtTokens(0), '0');
  assert.equal(fmtTokens(1500), '1.5k');
  assert.equal(fmtTokens(221300000), '221.3M');
  assert.equal(fmtTokens(8110000000), '8.11B');
  assert.equal(fmtBytes(1536), '1.5 KiB');
  assert.equal(fmtBytes(2 * 1024 ** 3), '2.00 GiB');
  assert.equal(fmtDur(0.4), '<1ms');
  assert.equal(fmtDur(420), '420ms');
  assert.equal(fmtDur(2340), '2.34s');
  assert.equal(relTime(0), '—');
});

test('headerModel shows the fleet summary only on Agents and never pairs green with an alert', () => {
  const alerting = {
    mode: 'multi-repo', repo_count: 4, total_disk_mib: 2048, overall_health: 'green',
    storage_alerts: [{ kind: 'value_log' }],
  };
  const telemetry = headerModel(alerting, 'telemetry');
  assert.equal(telemetry.showRibbon, false);
  assert.equal(telemetry.showStrip, false);
  assert.deepEqual(telemetry.pill, { kind: 'alert', tone: 'danger', text: '1 alert' });

  const agents = headerModel(alerting, 'agents');
  assert.equal(agents.showRibbon, true);
  assert.equal(agents.showStrip, true);
  assert.equal(agents.pill, null);
  assert.equal(agents.reposHint, '2.0 GiB · 1 storage alert');
  assert.equal(agents.healthTone, 'danger');

  const two = headerModel({ ...alerting, storage_alerts: [{}, {}] }, 'repos');
  assert.equal(two.pill.text, '2 alerts');
  assert.equal(two.reposHint, '2.0 GiB · 2 storage alerts');
});

test('the header pill link keeps the current filters and drops view parameters', () => {
  const state = { view: 'telemetry', subview: 'traces', repo: 'example/engine', window: '7d', search: 'slow', params: { trace_id: 't1' } };
  assert.equal(buildURL('/dashboard', { ...state, ...pillDestination('alert') }),
    '/dashboard?view=repos&subview=storage&repo=example%2Fengine&window=7d&q=slow#storageHygieneSection');
  assert.equal(buildURL('/dashboard', { ...state, search: 'new', ...pillDestination('repos') }),
    '/dashboard?view=repos&subview=list&repo=example%2Fengine&window=7d&q=new');
});

test('headerModel keeps the healthy pill and hides it in standalone mode', () => {
  const healthy = { mode: 'multi-repo', repo_count: 4, overall_health: 'green', storage_alerts: [] };
  for (const view of ['agents', 'telemetry']) {
    const m = headerModel(healthy, view);
    assert.deepEqual(m.pill, { kind: 'repos', tone: 'ok', text: '4 repos · green' });
    assert.equal(m.showStrip, false);
  }
  assert.equal(headerModel({ ...healthy, overall_health: 'indexing' }, 'agents').pill.tone, 'warn');
  assert.equal(headerModel({ ...healthy, mode: 'memory-serve' }, 'agents').pill, null);
  assert.equal(headerModel(null, 'agents').pill, null);
});

test('historyMode adds a Back step for places, not filters', () => {
  const list = parseRoute('/dashboard', '?view=telemetry&subview=traces', '');
  const trace = { ...list, params: { trace_id: 't1' } };
  assert.equal(historyMode(null, list), 'replace');
  assert.equal(historyMode(list, trace), 'push');
  assert.equal(historyMode(trace, { ...trace, params: { trace_id: 't1', span_id: 's1' } }), 'push');
  assert.equal(historyMode(list, { ...list, view: 'agents' }), 'push');
  assert.equal(historyMode({ view: 'issues', params: { state: 'all' } }, { view: 'issues', params: { state: 'all', issue: 'f1' } }), 'push');
  for (const filter of [{ search: 'x' }, { repo: 'example/engine' }, { window: '7d' }, { params: { agent_id: 'a' } }]) {
    assert.equal(historyMode(list, { ...list, ...filter }), 'replace');
  }
});

test('trace links survive a round trip, and the menu marks Traces or Telemetry', () => {
  const url = '/dashboard?view=telemetry&subview=traces&trace_id=t1&span_id=s1';
  const route = parseRoute('/dashboard', url.slice(url.indexOf('?')), '');
  assert.equal(buildURL('/dashboard', route), url);

  assert.equal(activeNavId(route), 'traces');
  assert.equal(activeNavId({ view: 'telemetry', subview: 'health' }), 'telemetry');
  assert.deepEqual(navTarget('traces', { view: 'agents', subview: '' }), { view: 'telemetry', subview: 'traces' });
  assert.deepEqual(navTarget('telemetry', route), { view: 'telemetry', subview: '' });
  assert.deepEqual(navTarget('telemetry', { view: 'telemetry', subview: 'health' }), { view: 'telemetry', subview: 'health' });
});

test('store restore notifies once, setTraceParams never asks for a refetch, standalone falls back', () => {
  const store = createStore(parseRoute('/dashboard', '', ''));
  const seen = [];
  store.subscribe((_st, changed) => seen.push(Object.keys(changed)));
  store.restore(parseRoute('/dashboard', '?view=telemetry&subview=traces&trace_id=t1', ''));
  assert.equal(seen.length, 1);
  assert.ok(seen[0].includes('view') && seen[0].includes('params'));

  assert.equal(store.setTraceParams('t0', { span_id: 's9' }), false, 'a page showing another trace is ignored');
  assert.equal(store.setTraceParams('t1', { span_id: 's1' }), true);
  assert.deepEqual(seen[1], ['urlParams']);
  assert.equal(store.getState().params.span_id, 's1');

  store.restore(parseRoute('/dashboard', '?view=telemetry&subview=traces&trace_id=t1&span_id=s0', ''));
  assert.deepEqual(seen[2], ['spanParam'], 'another span of the open trace needs no refetch');
  assert.equal(store.getState().params.span_id, 's0');
  store.restore(parseRoute('/dashboard', '?view=telemetry&subview=traces&trace_id=t2&span_id=s0', ''));
  assert.ok(seen[3].includes('params'), 'another trace does');

  store.navigate('agents');
  assert.equal(store.setTraceParams('t2', { span_id: 's1' }), false, 'so is a page the user has left');
  assert.deepEqual(store.getState().params, {});

  store.setOverview({ mode: 'memory-serve' });
  store.restore(parseRoute('/dashboard', '?view=telemetry&subview=traces&trace_id=t1', ''));
  assert.equal(store.getState().view, 'agents');
  assert.deepEqual(store.getState().params, {});
});
