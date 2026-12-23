import test from 'node:test';
import assert from 'node:assert/strict';

import { runLink } from './agent-rules.js';
import {
  buildRunsQuery, costCell, errorCell, linkWindow, localInput, outcomeNotes, outcomeNumbers, rangeSeconds, runTitle, runsWindow, sourceNotes,
} from './run-rules.js';

const NOW = Math.floor(Date.now() / 1000);
const complete = [{ name: 'agents', state: 'complete' }, { name: 'traces', state: 'complete' }, { name: 'mcp_calls', state: 'complete' }];
const run = (over = {}) => ({
  key: 'session:11111111-aaaa', session_id: '11111111-aaaa-bbbb', agents: [], repos: [], models: [], clients: [],
  traces: 0, trace_errors: 0, mcp_calls: 0, mcp_errors: 0, ...over,
});
const answer = (runs, over = {}) => ({
  runs, total: runs.length, limit: 50, offset: 0, since: '2030-01-01T00:00:00Z', until: '2030-01-02T00:00:00.5Z',
  sources: complete, unlisted_mcp_calls: 0, facets: { repo: [], client: [], model: [], status: [] }, ...over,
});

test('the request follows the window, the filters and the page', () => {
  const q = (state) => new URLSearchParams(buildRunsQuery({ window: '24h', repo: '', search: '', params: {}, ...state }).split('?')[1]);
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
  assert.match(costCell(run({ cost_usd: 1.5, cost_estimated: true }), full).title, /Estimated/);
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
  const state = (window, params = {}) => ({ window, params });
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
  assert.equal(ok.until - ok.since, 3600);
});

test('the time fields show seconds and ISO times of an address', () => {
  const at = Date.parse('2030-01-01T10:05:00Z');
  const local = localInput(String(at / 1000));
  assert.equal(new Date(local).getTime(), at);
  assert.equal(localInput('2030-01-01T10:05:00Z'), local);
  assert.equal(localInput('soon'), '');
});

const outcomeOf = (over = {}, states = {}) => ({
  rated: 0, good: 0, merged_prs: 0, merged_runs: 0, merged_runs_without_cost: 0, text_allowed: true,
  sources: ['pull_requests', 'ratings', 'reviews'].map((name) => ({ name, state: states[name] || 'complete' })), ...over,
});
const numbers = (over, more) => outcomeNumbers(answer([], { outcome: outcomeOf(over), ...more })).map((n) => `${n.label}: ${n.value} (${n.detail})`);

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
  const notes = (over, states) => outcomeNotes(answer([], { outcome: outcomeOf(over, states) }));
  assert.deepEqual(notes(), []);
  assert.match(notes({}, { pull_requests: 'hidden' })[0], /Your access/);
  assert.match(notes({}, { pull_requests: 'partial' })[0], /Not all/);
  assert.match(notes({ repos_without_prs: 1 })[0], /1 repo that/);
  assert.deepEqual(outcomeNotes(answer([])), []);
});
