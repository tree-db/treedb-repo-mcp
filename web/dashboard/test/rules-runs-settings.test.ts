import assert from 'node:assert/strict';
import { describe, test } from 'vitest';

import { runLink } from '../src/rules/agent-rules';
import {
  buildRunsQuery, costCell, errorCell, linkWindow, localInput, outcomeNotes, outcomeNumbers, rangeSeconds, runTitle, runsWindow, sourceNotes,
} from '../src/rules/run-rules';
import { notesFor, outcomeOf, placeOf, RULES } from '../src/rules/settings-rules';
import { fmtCost } from '../src/rules/telemetry-format';
import {
  buildEventsQuery, buildSessionCallsQuery, buildSessionsQuery, buildTraceRollupsQuery, buildTracesQuery, callTitle, getToolHealthList, summarizeCall,
} from '../src/rules/telemetry-rules';
import { changeFilters, filtersFrom } from '../src/rules/trace-filters';

describe('run-rules', () => {
  const NOW = Math.floor(Date.now() / 1000);
  const complete = [{ name: 'agents', state: 'complete' }, { name: 'traces', state: 'complete' }, { name: 'mcp_calls', state: 'complete' }];
  const run = (over: Record<string, any> = {}) => ({
    key: 'session:11111111-aaaa', session_id: '11111111-aaaa-bbbb', agents: [], repos: [], models: [], clients: [],
    traces: 0, trace_errors: 0, mcp_calls: 0, mcp_errors: 0, ...over,
  });
  const answer = (runsList: any[], over: Record<string, any> = {}) => ({
    runs: runsList, total: runsList.length, limit: 50, offset: 0, since: '2030-01-01T00:00:00Z', until: '2030-01-02T00:00:00.5Z',
    sources: complete, unlisted_mcp_calls: 0, facets: { repo: [], client: [], model: [], status: [] }, ...over,
  });

  test('the request follows the window, the filters and the page', () => {
    const q = (state: Record<string, any>) => new URLSearchParams(buildRunsQuery({ window: '24h', repo: '', search: '', params: {}, ...state }).split('?')[1]);
    assert.equal(q({}).toString(), 'window=24h&limit=50');
    assert.equal(q({ window: 'all' }).get('window'), '30d');
    assert.equal(q({ window: '15m' }).get('window'), '1h');
    assert.match(runsWindow('all').note, /30d/);
    const all = q({ repo: 'example/one', search: ' x ', params: { client: 'c', model: 'm', agent: 'a', status: 'none', page: '3', end: 'E' } });
    assert.equal(all.toString(), 'window=24h&until=E&repo=example%2Fone&client=c&model=m&agent=a&status=none&q=x&limit=50&offset=100');
    const custom = q({ params: { since: '10', until: '20', page: '2' } });
    assert.deepEqual([custom.get('window'), custom.get('since'), custom.get('until'), custom.get('offset')], [null, '10', '20', '50']);
    assert.equal(q({ params: { page: 'x' } }).get('offset'), null);
  });

  test('a run always has a title', () => {
    assert.equal(runTitle(run({ title: '<user_query>Fix it</user_query>' })), 'Fix it');
    assert.equal(runTitle(run()), 'Session 11111111-aaaa…');
    assert.equal(runTitle(run({ session_id: undefined, agents: [{ agent_id: 'a1', registered: true }] })), 'a1');
    assert.equal(runTitle(run({ session_id: undefined, trace_id: 'abc' })), 'Trace abc');
    assert.equal(runTitle(run({ session_id: undefined, mcp_session_id: 't-1' })), 'MCP session t-1');
  });

  test('costs and errors say when they are unknown or can be too low', () => {
    const full = answer([]);
    const part = answer([], { sources: [{ name: 'traces', state: 'partial' }] });
    assert.equal(costCell(run(), full).text, '—');
    assert.equal(costCell(run({ cost_usd: 0 }), full).text, '$0.00');
    assert.equal(costCell(run({ cost_usd: 1.5, cost_estimated: true }), full).text, '~$1.500');
    assert.match(costCell(run({ cost_usd: 1.5, cost_estimated: true }), full).title!, /Estimated/);
    assert.equal(costCell(run({ cost_usd: 1.5 }), part).text, '$1.500+');
    const errors = errorCell(run({ trace_errors: 2, mcp_errors: 1 }), full);
    assert.deepEqual([errors.text, errors.title], ['3', '2 trace errors, 1 failed MCP call']);
    assert.equal(errorCell(run(), part).text, '0+');
  });

  test('notes name each source that is not complete', () => {
    const notes = sourceNotes(answer([], {
      unlisted_mcp_calls: 1,
      sources: [{ name: 'agents', state: 'hidden' }, { name: 'traces', state: 'partial', complete_since: 'T' }, { name: 'mcp_calls', state: 'missing' }],
    }), (t) => `<${t}>`);
    assert.equal(notes.length, 4);
    assert.match(notes[0], /before <T> were read/);
    assert.match(notes[1], /not recorded/);
    assert.match(notes[2], /Your access/);
    assert.equal(notes[3], '1 MCP call names no session and is not listed.');
    assert.deepEqual(sourceNotes(answer([]), String), []);
  });

  test('links open a window that holds the run', () => {
    const state = (window: string, params: Record<string, string> = {}) => ({ window, params });
    assert.equal(linkWindow(run({ first_activity_at: NOW - 60 }), state('24h'), NOW), '24h');
    assert.equal(linkWindow(run({ first_activity_at: NOW - 2 * 86400 }), state('24h'), NOW), '7d');
    assert.equal(linkWindow(run({ first_activity_at: NOW - 90 * 86400 }), state('24h'), NOW), '30d');
    assert.equal(linkWindow(run({ first_activity_at: NOW - 60 }), state('30d', { since: '1', until: '2' }), NOW), '1h');
    assert.deepEqual(runLink({ agent_id: 'a', session_id: '11111111-aaaa-bbbb', last_seen_at: NOW - 90000 }, '1h', NOW),
      { repo: '', search: '11111111-aaaa-bbbb', window: '7d', params: { agent: 'a' } });
    assert.equal(runLink({ agent_id: 'a', session_id: 'default' }, '24h', NOW).search, '');
  });

  test('a custom range needs two times in order', () => {
    assert.ok(rangeSeconds('', '2030-01-01T10:00').error);
    assert.ok(rangeSeconds('2030-01-01T10:00', '2030-01-01T10:00').error);
    const ok = rangeSeconds('2030-01-01T10:00', '2030-01-01T11:00');
    assert.equal(ok.until! - ok.since!, 3600);
  });

  test('the time fields show seconds and ISO times of an address', () => {
    const at = Date.parse('2030-01-01T10:05:00Z');
    const local = localInput(String(at / 1000));
    assert.equal(new Date(local).getTime(), at);
    assert.equal(localInput('2030-01-01T10:05:00Z'), local);
    assert.equal(localInput('soon'), '');
  });

  const makeOutcome = (over: Record<string, any> = {}, states: Record<string, string> = {}) => ({
    rated: 0, good: 0, merged_prs: 0, merged_runs: 0, merged_runs_without_cost: 0, text_allowed: true,
    sources: ['pull_requests', 'ratings', 'reviews'].map((name) => ({ name, state: states[name] || 'complete' })), ...over,
  });
  const numbers = (over: Record<string, any>, more?: Record<string, any>) =>
    outcomeNumbers(answer([], { outcome: makeOutcome(over), ...more })).map((n) => `${n.label}: ${n.value} (${n.detail})`);

  test('numbers show what they count and are never more exact than known', () => {
    assert.deepEqual(numbers({}), []);
    assert.deepEqual(numbers({ rated: 3, good: 2 }), ['Success rate: 66.7% (2 good of 3 rated runs)']);
    assert.deepEqual(numbers({ rated: 1 }, { total_partial: true }), ['Success rate: 0% (0 good of 1 rated run. Not all runs were read.)']);
    assert.deepEqual(numbers({ merged_prs: 2, merged_runs: 3, merged_cost_usd: 3 }), ['Cost per merged pull request: $1.500 (2 pull requests, 3 runs)']);
    assert.deepEqual(numbers({ merged_prs: 1, merged_runs: 1, merged_cost_usd: 0 }), ['Cost per merged pull request: $0.00 (1 pull request, 1 run)']);
    assert.deepEqual(numbers({ merged_prs: 1, merged_runs: 1, merged_runs_without_cost: 1, partial: true }), ['Cost per merged pull request: Not known (1 pull request, 1 run)']);
    assert.deepEqual(numbers({ merged_prs: 1, merged_runs: 2, merged_runs_without_cost: 1, merged_cost_usd: 1, cost_estimated: true, partial: true }),
      ['Cost per merged pull request: ~$1.000 (1 pull request, 2 runs. Estimated. Partial, the real number can differ. 1 run has no known cost)']);
  });

  test('notes say why links or ratings are missing', () => {
    const notes = (over: Record<string, any> = {}, states: Record<string, string> = {}) => outcomeNotes(answer([], { outcome: makeOutcome(over, states) }));
    assert.deepEqual(notes(), []);
    assert.match(notes({}, { pull_requests: 'hidden' })[0], /Your access/);
    assert.match(notes({}, { pull_requests: 'partial' })[0], /Not all/);
    assert.match(notes({ repos_without_prs: 1 })[0], /1 repo that/);
    assert.deepEqual(outcomeNotes(answer([])), []);
  });
});

describe('settings-rules', () => {
  test('an alert opens its page inside the dashboard', () => {
    assert.deepEqual(placeOf('?issue=00ab&view=issues'), { view: 'issues', subview: '', window: undefined, repo: '', params: { issue: '00ab' } });
    assert.deepEqual(placeOf('?view=home&window=24h'), { view: 'home', subview: '', window: '24h', repo: '', params: {} });
    assert.equal(placeOf(''), null);
    assert.equal(placeOf(undefined), null);
  });

  test('the log says what became of a message', () => {
    const at = 1_800_000_000;
    assert.deepEqual(outcomeOf({ state: 'sent', attempts: 1 }).detail, '');
    assert.equal(outcomeOf({ state: 'sent', attempts: 3 }).detail, 'after 3 attempts');
    assert.equal(outcomeOf({ state: 'failed', attempts: 5, error: 'the target answered 500' }).detail, 'the target answered 500, 5 attempts');
    assert.equal(outcomeOf({ state: 'pending', attempts: 1, error: 'no answer in time', next_at: at + 300 }, at * 1000).detail, 'no answer in time, next attempt in 5 minutes');
    assert.equal(outcomeOf({ state: 'pending', attempts: 1, error: 'no answer in time', next_at: at }, at * 1000).detail, 'no answer in time, next attempt soon');
    assert.equal(outcomeOf({ state: 'pending', attempts: 0, next_at: at }, at * 1000).detail, '');
    assert.equal(outcomeOf({ state: 'muted', attempts: 0 }).label, 'Muted');
  });

  test('a rule that could not be checked is named', () => {
    assert.equal(notesFor({ configured: true, incomplete: [] }), '');
    assert.match(notesFor({ configured: true, incomplete: ['new_error', 'daily_cost'] }), /New errors, Cost per day\.$/);
    assert.equal(notesFor({ configured: true, problem: 'no address', incomplete: ['new_error'] }), '');
  });

  test('rules name their limit when they are on', () => {
    assert.match(RULES.error_rate.about({ on: true, limit: 12.5 }), /^12\.5% or more/);
    assert.match(RULES.daily_cost.about({ on: true, limit: 1500 }), /\$1,500$/);
    assert.doesNotMatch(RULES.daily_cost.about({ on: false }), /undefined|NaN/);
  });
});

describe('telemetry-rules and telemetry-format', () => {
  const asked = (path: string) => { const u = new URL(path, 'http://localhost'); return [u.pathname, Object.fromEntries(u.searchParams)] as const; };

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
    const windows = (w: string) => [buildTracesQuery({ window: w }, {}), buildTraceRollupsQuery({ window: w }, {})].map((path) => asked(path)[1].window);
    assert.deepEqual(['15m', '1h', '7d', 'all'].map(windows), [['1h', '1h'], ['1h', '1h'], ['7d', '7d'], ['30d', '30d']]);
    const filters = { client: 'c', model: 'm', status: 'error', tool_name: 't', show_internal: true };
    const state = { repo: 'org/one', window: '24h', search: ' leaf ' };
    assert.deepEqual(asked(buildTracesQuery(state, filters)), ['/api/traces', { client: 'c', tool_name: 't', repo: 'org/one', model: 'm', status: 'error', q: 'leaf', window: '24h', limit: '50' }]);
    assert.deepEqual(asked(buildTraceRollupsQuery(state, filters)), ['/api/traces/rollups', { window: '24h', repo: 'org/one', client: 'c', model: 'm' }]);
    const whose = { agent_id: 'a', session_id: 's' };
    assert.deepEqual(asked(buildTracesQuery({ repo: 'org/one', window: '24h' }, whose)), ['/api/traces', { ...whose, include_internal: '0', window: '24h', limit: '50' }]);
    assert.deepEqual(asked(buildTraceRollupsQuery({ repo: 'org/one', window: '24h' }, whose)), ['/api/traces/rollups', { window: '24h', ...whose }]);
  });

  test('the filters of the traces are in the address', () => {
    const params = { session_id: 's', agent_id: 'a', client: 'c', model: 'm', status: 'error', tool_name: 't', internals: '1' };
    const { internals: _internals, ...rest } = params;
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
    const q = (o: Record<string, any>, extra?: Record<string, any>) => summarizeCall({ query_preview: JSON.stringify(o), ...extra });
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
    for (const empty of [{}, null, { query_preview: '  ' }, undefined]) {
      assert.equal(summarizeCall(empty), '—');
    }
    const long = summarizeCall({ query_preview: 'word '.repeat(80) });
    assert.ok(long.length <= 120 && long.endsWith('…'), long);
  });
});
