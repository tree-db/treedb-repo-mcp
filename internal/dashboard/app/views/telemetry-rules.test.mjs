import test from 'node:test';
import assert from 'node:assert/strict';

import { fmtCost } from './telemetry-format.js';
import { buildEventsQuery, buildSessionCallsQuery, buildSessionsQuery, buildTraceRollupsQuery, buildTracesQuery, callTitle, getToolHealthList, summarizeCall } from './telemetry-rules.js';
import { changeFilters, filtersFrom } from './trace-filters.js';

const asked = (path) => { const u = new URL(path, 'http://localhost'); return [u.pathname, Object.fromEntries(u.searchParams)]; };

test('calls and sessions are asked for with every filter, the project and the search text', () => {
  const state = { repo: 'org/one', window: '24h', search: ' leaf ' };
  assert.deepEqual(asked(buildEventsQuery(state, { tool: 't', client_name: 'c', model: 'm', error_type: 'e', agent_id: 'a', min_latency_ms: 50, errors_only: true, zero_hits: true })),
    ['/api/events', { tool: 't', client_name: 'c', model: 'm', error_type: 'e', agent_id: 'a', min_latency_ms: '50', errors_only: 'true', zero_hits: 'true', repo: 'org/one', window: '24h', q: 'leaf', limit: '100' }]);
  assert.deepEqual(asked(buildSessionsQuery(state, { client: 'c', model: 'm', agent_id: 'a' })),
    ['/api/sessions', { client: 'c', model: 'm', agent_id: 'a', repo: 'org/one', q: 'leaf', window: '24h', limit: '50' }]);
  assert.deepEqual(asked(buildSessionCallsQuery(state, 's')), ['/api/sessions/calls', { session_id: 's', window: '24h', repo: 'org/one' }]);
  assert.deepEqual(asked(buildSessionCallsQuery({ window: 'all' }, 's')), ['/api/sessions/calls', { session_id: 's' }]);
});

test('traces are asked for with every filter, in a window that the server knows', () => {
  const windows = (w) => [buildTracesQuery({ window: w }, {}), buildTraceRollupsQuery({ window: w }, {})].map((path) => asked(path)[1].window);
  assert.deepEqual(['15m', '1h', '7d', 'all'].map(windows), [['1h', '1h'], ['1h', '1h'], ['7d', '7d'], ['30d', '30d']]);
  const filters = { client: 'c', model: 'm', status: 'error', tool_name: 't', show_internal: true };
  const state = { repo: 'org/one', window: '24h', search: ' leaf ' };
  assert.deepEqual(asked(buildTracesQuery(state, filters)), ['/api/traces', { client: 'c', tool_name: 't', repo: 'org/one', model: 'm', status: 'error', q: 'leaf', window: '24h', limit: '50' }]);
  assert.deepEqual(asked(buildTraceRollupsQuery(state, filters)), ['/api/traces/rollups', { window: '24h', repo: 'org/one', client: 'c', model: 'm' }]);
  // An agent works in many projects, so the project is left out for it.
  const whose = { agent_id: 'a', session_id: 's' };
  assert.deepEqual(asked(buildTracesQuery({ repo: 'org/one', window: '24h' }, whose)), ['/api/traces', { ...whose, include_internal: '0', window: '24h', limit: '50' }]);
  assert.deepEqual(asked(buildTraceRollupsQuery({ repo: 'org/one', window: '24h' }, whose)), ['/api/traces/rollups', { window: '24h', ...whose }]);
});

test('the filters of the traces are in the address', () => {
  const params = { session_id: 's', agent_id: 'a', client: 'c', model: 'm', status: 'error', tool_name: 't', internals: '1' };
  const { internals, ...rest } = params;
  assert.deepEqual(filtersFrom(params), { ...rest, show_internal: true });
  assert.equal(filtersFrom({}).show_internal, false);
  assert.deepEqual(changeFilters({ ...params, trace_id: 'x', span_id: 'y', tab: 'z' }, { client: '', internals: '' }), { session_id: 's', agent_id: 'a', model: 'm', status: 'error', tool_name: 't' });
});

test('the hover text of a call has the whole error and the whole query', () => {
  const query = `{"query":"${'word '.repeat(80)}"}`;
  assert.equal(callTitle({ is_error: true, error_msg: ' deadline exceeded ', query_preview: query }), `deadline exceeded\n${query}`);
  assert.equal(callTitle({ query_preview: query }), query);
  assert.equal(callTitle({ is_error: true, error_msg: 'boom' }), 'boom', 'not twice');
  assert.equal(callTitle({}), null);
});

test('the list of tools comes from whichever list the server sends', () => {
  const [health, breakdown] = [[{ tool: 'a' }], [{ tool: 'b' }]];
  assert.equal(getToolHealthList({ overview: { tool_health: health, tool_breakdown: breakdown } }), health);
  assert.equal(getToolHealthList({ overview: { tool_health: [], tool_breakdown: breakdown } }), breakdown);
  assert.equal(getToolHealthList({ overview: { tool_breakdown: breakdown } }), breakdown);
  for (const nothing of [null, {}, { overview: 'x' }, { overview: {} }]) assert.deepEqual(getToolHealthList(nothing), []);
});

test('fmtCost shows a dash when no cost was reported', () => {
  for (const missing of [0, undefined, null, '', -1, NaN, Infinity]) {
    assert.equal(fmtCost(missing), '—', String(missing));
  }
  assert.equal(fmtCost(18.28), '$18.280');
  assert.equal(fmtCost(0.0042), '$0.0042');
  assert.equal(fmtCost(1.23, true), '~$1.230');
  assert.equal(fmtCost(0, true), '—');
});

test('summarizeCall gives one short line and never throws', () => {
  const q = (o, extra) => summarizeCall({ query_preview: JSON.stringify(o), ...extra });
  assert.equal(q({ repo: 'example/engine', query: 'leaf  page\ncache', top_k: 5 }), 'leaf page cache');
  assert.equal(q({ repo: 'example/engine', names: ['Open', 'Close'] }), 'Open, Close');
  assert.equal(q({ paths: [{ path: 'a.go', start_line: 1 }, 'b.go'] }), 'a.go, b.go');
  assert.equal(q({ query: '', repo: 'example/engine' }), 'example/engine');
  assert.equal(q({ limit: 5 }), '{"limit":5}');

  const cut = '{"repo":"example/engine","query":"leaf pa';
  assert.equal(summarizeCall({ query_preview: cut }), cut);
  assert.equal(summarizeCall({ query_preview: cut, args_sanitized: '{"query":"leaf page"}' }), 'leaf page');

  assert.equal(q({ query: 'x' }, { is_error: true, error_msg: 'deadline exceeded' }), 'deadline exceeded · x');
  assert.equal(summarizeCall({ is_error: true, error_msg: 'boom' }), 'boom');
  for (const empty of [{}, null, { query_preview: '  ' }, { query_preview: 'null' }.missing]) {
    assert.equal(summarizeCall(empty), '—');
  }
  const long = summarizeCall({ query_preview: 'word '.repeat(80) });
  assert.ok(long.length <= 120 && long.endsWith('…'), long);
});
