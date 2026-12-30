import assert from 'node:assert/strict';
import { describe, test } from 'vitest';

import { agentFacts, attention, fetchRuns, indexRuns, runOf, statusAge } from '../src/rules/agent-facts';
import {
  buildAgentTree, buildCheckpointsURL, buildInactiveAgentsURL, buildLiveAgentsURL, classifyAgent, cleanAgentTitle, formatTransportBadge,
  headlineForAgent, matchesAgentSearch, shortModel,
} from '../src/rules/agent-rules';
import { axisMax, change, fillSteps, runs } from '../src/rules/chart';
import {
  attentionItems, allClear, beforePeriod, comparable, costRows, coverage, errorsChecked, MEASURES, newErrors, periodFor, previousPeriod,
} from '../src/rules/home-rules';
import { affected, filterCount, FILTERS, isLow, notesFor, paramsFor, placeFrom, showCount, trendSteps } from '../src/rules/issue-rules';
import {
  buildActivityLogURL, buildMemoriesURL, KB_FETCH_LIMIT, memoryTotal, VALID_KINDS, VALID_TIERS, VALID_VERIFICATIONS,
} from '../src/rules/knowledge-rules';
import {
  buildMessagesPath,
  describeSearchScope,
  isMessageInTimeExpiryScope,
  isUnfilteredMessageScope,
  mergeMessagesById,
  parseMessagesPage,
  windowDurationMs,
} from '../src/rules/message-rules';
import { syncLabel } from '../src/rules/repos-rules';

describe('agent-rules and agent-facts', () => {
  test('classifyAgent, headlineForAgent, shortModel, and formatTransportBadge derive clean status without noisy labels', () => {
    assert.equal(classifyAgent({ activity_state: 'working' }).bucket, 'working');
    assert.equal(classifyAgent({ status: 'blocked' }).bucket, 'blocked');
    assert.equal(classifyAgent({ status: 'waiting' }).bucket, 'waiting');
    const idleConn = classifyAgent({ status: 'idle', push_connected: true });
    assert.equal(idleConn.bucket, 'idle');
    assert.equal(idleConn.label, 'Idle / connected');
    assert.notEqual(idleConn.label, 'Presence only');

    assert.equal(headlineForAgent({ lane: 'D4 Agents View', current_work: 'Editing agents.js', agent_id: 'a1' }), 'D4 Agents View');
    assert.equal(headlineForAgent({ current_work: 'Running race tests on host185', agent_id: 'a1' }), 'Running race tests on host185');
    assert.equal(headlineForAgent({ display_name: 'Worker Alpha', agent_id: 'a1' }), 'Worker Alpha');
    assert.equal(headlineForAgent({ agent_id: 'a1' }), 'a1');

    assert.equal(shortModel('claude-sonnet-4-5-20250929'), 'sonnet-4-5');
    assert.equal(shortModel('gpt-5.4'), 'gpt-5.4');

    assert.equal(formatTransportBadge({ watch_connected: true }), 'Live');
    assert.equal(formatTransportBadge({ push_connected: true, push_transports: ['sse'] }), 'Live');
    assert.equal(formatTransportBadge({ delivery_channel: 'piggyback' }), 'On next call');
    assert.equal(formatTransportBadge({}), 'On next call');
  });

  test('cleanAgentTitle removes prompt markup and headlineForAgent falls back to the agent ID', () => {
    assert.equal(cleanAgentTitle('<USER_REQUEST> hi </USER_REQUEST> <ADDITIONAL_METADATA> The cur…'), 'hi');
    assert.equal(cleanAgentTitle('<ADDITIONAL_METADATA>time</ADDITIONAL_METADATA> Fix the <b>cache</b>'), 'Fix the cache');
    assert.equal(cleanAgentTitle('Keep a < b and 3 > 2'), 'Keep a < b and 3 > 2');
    assert.ok(cleanAgentTitle('word '.repeat(40)).length <= 96);
    for (const clipped of ['<ADDITIONAL_META', '<ADDITIONAL_META...', '<ADDITIONAL_META…', '</USER_REQ...']) {
      assert.equal(cleanAgentTitle(`Fix cache ${clipped}`), 'Fix cache');
    }
    assert.equal(cleanAgentTitle('<system-reminder>note</system-reminder> <a href="x">docs</a>'), 'note docs');
    for (const kept of ['Fix Vec<T> inference', 'Check low<value && high>limit', 'Use Map<user_id, Row>', 'Fix low<value', 'Wait for it...', 'Fix cache; keep API stable', 'Why slow? Check v1. Then v2.']) {
      assert.equal(cleanAgentTitle(kept), kept);
    }
    assert.equal(headlineForAgent({ display_name: '<ADDITIONAL_METADATA> only metadata', agent_id: 'a1' }), 'a1');
  });

  test('buildAgentTree nests active subagents under parent and prevents duplicate top-level cards', () => {
    const parent = {
      agent_id: 'coord-1',
      session_id: 'sess-parent-1',
      status: 'working',
      subagent_children: [
        { agent_id: 'sub-1', session_id: 'sess-sub-1', role: 'reviewer' },
        { agent_id: 'sub-link-only', session_id: 'sess-sub-2', role: 'explorer' },
      ],
    };
    const child = {
      agent_id: 'sub-1',
      session_id: 'sess-sub-1',
      parent_agent_id: 'coord-1',
      subagent_role: 'reviewer',
      status: 'working',
    };
    const orphan = {
      agent_id: 'orphan-sub',
      parent_agent_id: 'missing-parent',
      subagent_role: 'worker',
      status: 'idle',
    };

    const tree = buildAgentTree([parent, child, orphan]);
    assert.equal(tree.length, 2);
    assert.equal(tree[0].agent.agent_id, 'coord-1');
    assert.equal(tree[0].children.length, 2);
    assert.equal(tree[0].children[0].agent_id, 'sub-1');
    assert.equal(tree[0].children[1].agent_id, 'sub-link-only');
    assert.equal(tree[1].agent.agent_id, 'orphan-sub');
  });

  test('matchesAgentSearch covers all required agent fields and derived states', () => {
    const agent = {
      agent_id: 'worker-469',
      display_name: 'Dash Worker',
      repo: 'tree-db/treedb-repo-mcp',
      lane: 'Wave 3A D4',
      current_work: 'Building agents view',
      work_summary: 'Added structured measurements',
      next_steps: ['Rebase after PR #480 merges'],
      task_ref: '#469',
      branch: 'feat/dash-d4-agents-view',
      host: 'host185',
      model: 'claude-sonnet-4-5',
      subagent_role: 'implementer',
      status: 'working',
      watch_connected: true,
    };
    for (const term of [
      'worker-469', 'Dash Worker', 'treedb-repo-mcp', 'Wave 3A', 'Building agents',
      'structured measurements', 'PR #480', '#469', 'feat/dash-d4', 'host185',
      'sonnet', 'implementer', 'working', 'watch', 'live',
    ]) {
      assert.equal(matchesAgentSearch(agent, term), true, `expected match for ${term}`);
    }
    assert.equal(matchesAgentSearch({ agent_id: 'a1' }, 'piggyback'), true);
    assert.equal(matchesAgentSearch({ agent_id: 'a1', push_connected: true }, 'sse'), true);
    assert.equal(matchesAgentSearch(agent, 'nonexistent-xyz'), false);
  });

  test('URL builders enforce exact endpoint contracts', () => {
    assert.equal(buildLiveAgentsURL(''), '/api/agents?view=now&limit=300');
    assert.equal(buildLiveAgentsURL('tree-db/treedb'), '/api/agents?view=now&limit=300&repo=tree-db%2Ftreedb');

    assert.equal(buildInactiveAgentsURL('24h', ''), '/api/agents?state=inactive&window=24h&limit=100');
    assert.equal(buildInactiveAgentsURL('7d', 'tree-db/treedb'), '/api/agents?state=inactive&window=7d&limit=100&repo=tree-db%2Ftreedb');

    assert.equal(buildCheckpointsURL('24h', ''), '/api/turns?status=done&limit=101&window=24h');
    assert.equal(buildCheckpointsURL('all', ''), '/api/turns?status=done&limit=101');
    assert.equal(buildCheckpointsURL('all', 'tree-db/treedb'), '/api/turns?status=done&limit=101&repo=tree-db%2Ftreedb');
  });

  test('agentFacts says how long, what failed, what it cost and which pull requests', () => {
    const now = 1_800_000_000;
    const data = { sources: [{ name: 'traces', state: 'partial' }], outcome: { sources: [{ name: 'pull_requests', state: 'complete' }] } };
    const run = {
      registered_at: now - 90_000, first_activity_at: now - 5000, last_activity_at: now - 1500, quiet: true,
      trace_errors: 2, mcp_errors: 1, last_error_at: now - 300, last_error_tool: 'search_code', trace_session_id: 'S-1',
      cost_usd: 7.389, cost_estimated: true,
      links: [
        { repo: 'a/b', number: 5, state: 'merged', certain: true, url: 'https://example.com/5' },
        { repo: 'a/b', number: 9, state: 'open', certain: false, url: 'javascript:alert(1)' },
        { repo: 'a/b', number: 7, state: 'merged', certain: true, url: 'https://example.com/7' },
      ],
    };
    const by = (facts: any[]) => Object.fromEntries(facts.map((f) => [f.id, f]));
    const f = by(agentFacts({ last_tool: 'edit', last_seen_at: now }, run, data, 'ready', now));
    assert.equal(f.running.value, '1 d 1 h');
    assert.deepEqual([f.activity.value, f.activity.note, f.activity.tone], ['25 min ago', 'edit', 'warn']);
    assert.deepEqual([f.errors.value, f.errors.note, f.errors.tone], ['3+', 'Last 5 min ago: search_code failed', 'danger']);
    assert.equal(f.errors.open, null);
    assert.deepEqual(f.errors.links.map((l: any) => [l.text, l.open.subview, l.open.params.status]), [['In traces', 'traces', 'error'], ['In MCP calls', 'traces', 'error']]);
    assert.equal(f.errors.links[1].open.params.client, 'treedb-mcp', 'without records of calls they are in the traces of the server');
    const withCalls = { ...data, sources: [...data.sources, { name: 'mcp_calls', state: 'complete' }] };
    assert.deepEqual(by(agentFacts({}, { ...run, session_id: 'S' }, withCalls, 'ready', now)).errors.links[1].open, { subview: 'sessions', params: { session_id: 'S' } });
    const onlyTraces = by(agentFacts({}, { ...run, mcp_errors: 0 }, data, 'ready', now)).errors;
    assert.deepEqual([onlyTraces.open, onlyTraces.links], [{ subview: 'traces', params: { session_id: 'S-1', status: 'error' } }, null]);
    assert.equal(f.cost.value, '~$7.38+');
    assert.deepEqual(f.prs.prs.map((p: any) => [p.text, p.state, p.url]), [['#9', 'open?', ''], ['#7', 'merged', 'https://example.com/7']]);
    assert.equal(f.prs.note, 'and 1 more');

    const onlyCalls = by(agentFacts({}, { ...run, trace_errors: 0, mcp_session_id: 'M', last_error_at: now - 5000 }, data, 'ready', now));
    assert.deepEqual(onlyCalls.errors.open, { subview: 'sessions', params: { session_id: 'M' } });
    assert.equal(onlyCalls.errors.tone, '', 'an old error is not marked');
    assert.equal(by(agentFacts({}, { ...run, trace_errors: 0, mcp_errors: 0 }, data, 'ready', now)).errors.value, 'None found');
    const errorsWith = (...states: string[]) => by(agentFacts({}, { ...run, trace_errors: 0, mcp_errors: 0 }, { sources: ['traces', 'mcp_calls'].map((name, i) => ({ name, state: states[i] })) }, 'ready', now)).errors.value;
    assert.deepEqual([errorsWith('complete', 'complete'), errorsWith('missing', 'complete'), errorsWith('missing', 'hidden')], ['None', 'None found', '—']);

    const none = by(agentFacts({ last_seen_at: now - 120 }, null, null, 'failed', now));
    assert.deepEqual([none.running.value, none.activity.label, none.activity.value, none.errors.value], ['—', 'Last seen', '2 min ago', '—']);
  });

  test('all pages of runs are read, and an agent without a session is found by name', async () => {
    const all = Array.from({ length: 5 }, (_, i) => ({ key: `session:s-${i}` })).concat({ key: 'agent:worker-x' });
    const urls: string[] = [];
    const api = {
      get: async (url: string) => {
        urls.push(url);
        const offset = Number(new URL(url, 'http://localhost').searchParams.get('offset') || 0);
        return { runs: all.slice(offset, offset + 2), total: all.length, until: '2026-01-01T00:00:00.5Z', sources: [] };
      },
    };
    const data = await fetchRuns(api);
    assert.equal(data.runs.length, 6);
    assert.deepEqual(urls.map((u) => new URL(u, 'http://localhost').searchParams.get('until')), [null, '2026-01-01T00:00:00.5Z', '2026-01-01T00:00:00.5Z']);
    const runsMap = indexRuns(data);
    assert.equal(runOf({ agent_id: 'a', session_id: 'S-3' }, runsMap).key, 'session:s-3');
    assert.equal(runOf({ agent_id: 'Worker-X', session_id: 'default' }, runsMap).key, 'agent:worker-x');
    assert.equal(runOf({ agent_id: 'unknown' }, runsMap), null);
    await assert.rejects(fetchRuns({ get: async (url: string) => { if (url.includes('offset')) throw new Error('busy'); return { runs: [{}], total: 2 }; } }), /busy/);
  });

  test('attention and statusAge name what a person should look at', () => {
    const now = 1_800_000_000;
    const ids = (agent: any, run: any) => attention(agent, run, now).map((r) => r.id);
    assert.deepEqual(ids({ activity_state: 'working' }, { quiet: false }), []);
    assert.deepEqual(ids({ activity_state: 'blocked', urgent_unread_count: 1, stale_lease_count: 1 }, { quiet: true, last_activity_at: now - 900 }), ['blocked', 'quiet', 'urgent', 'lease']);
    assert.equal(attention({}, { quiet: true, last_activity_at: now - 900 }, now)[0].text, 'No activity for 15 min');
    assert.equal(statusAge({}, now), null);
    assert.deepEqual(statusAge({ work_updated_at: now - 120 }, now), { text: 'Written 2 min ago', old: false });
    assert.deepEqual(statusAge({ work_updated_at: now - 18_000 }, now), { text: 'Written 5 h ago, may be out of date', old: true });
  });

  test('buildAgentTree preserves 3-level subagent chains (A -> B -> C) and protects against cycles', () => {
    const a = { agent_id: 'root-a', session_id: 's-a', status: 'working', current_work: 'Coordinating' };
    const b = { agent_id: 'mid-b', session_id: 's-b', parent_agent_id: 'root-a', subagent_role: 'lead', status: 'working', current_work: 'Delegating' };
    const c = { agent_id: 'leaf-c', session_id: 's-c', parent_agent_id: 'mid-b', subagent_role: 'verifier', status: 'working', current_work: 'Running race-detector-xyz' };

    const tree = buildAgentTree([a, b, c]);
    assert.equal(tree.length, 1, 'A -> B -> C must produce a single root A');
    assert.equal(tree[0].agent.agent_id, 'root-a');
    assert.equal(tree[0].children.length, 2, 'Both B and C must be preserved under root A');
    assert.equal(tree[0].children[0].agent_id, 'mid-b');
    assert.equal(tree[0].children[0]._depth, 1);
    assert.equal(tree[0].children[0]._parentId, 'root-a');
    assert.equal(tree[0].children[1].agent_id, 'leaf-c');
    assert.equal(tree[0].children[1]._depth, 2);
    assert.equal(tree[0].children[1]._parentId, 'mid-b');

    const x = { agent_id: 'cyc-x', parent_agent_id: 'cyc-y', status: 'working' };
    const y = { agent_id: 'cyc-y', parent_agent_id: 'cyc-x', status: 'working' };
    const cycTree = buildAgentTree([x, y]);
    const allIds = cycTree.flatMap((n) => [n.agent.agent_id, ...n.children.map((ch) => ch.agent_id)]);
    assert.equal(allIds.includes('cyc-x'), true);
    assert.equal(allIds.includes('cyc-y'), true);
  });

  test('buildAgentTree sorts roots by operational urgency (blocked/stale -> working -> waiting -> idle)', () => {
    const roots = buildAgentTree([
      { agent_id: 'idle-1', status: 'idle' },
      { agent_id: 'wait-1', status: 'waiting' },
      { agent_id: 'work-1', status: 'working' },
      { agent_id: 'stale-1', status: 'working', stale_lease_count: 1 },
      { agent_id: 'failed-1', status: 'failed', activity_state: 'blocked' },
    ]);
    const ids = roots.map((r) => r.agent.agent_id);
    assert.deepEqual(ids.slice(0, 2).sort(), ['failed-1', 'stale-1']);
    assert.deepEqual(ids.slice(2), ['work-1', 'wait-1', 'idle-1']);
  });
});

describe('home-rules and chart', () => {
  const H = 3_600_000;
  const at = (hour: number) => new Date(hour * H).toISOString();
  const values = (steps: { value: number | null }[]) => steps.map((s) => s.value);

  test('the axis ends at a round number that fits every value', () => {
    assert.equal(axisMax([null, 0]), 1);
    assert.equal(axisMax([]), 1);
    for (const [top, want] of [[0.0031, 0.004], [7, 10], [10, 10], [11, 20], [430, 500], [3e9, 4e9]]) {
      assert.ok(Math.abs(axisMax([1e-9, top]) - want) < want * 1e-6, `${top}: ${axisMax([top])}`);
    }
  });

  test('a missing step is a gap, and a step without activity is zero', () => {
    const steps = fillSteps([{ t: at(101), cost_usd: 2 }, { t: at(102), cost_usd: 0 }, { t: at(104), cost_usd: 3 }], 100 * H, 104.5 * H, 'hour', (p) => p.cost_usd);
    assert.deepEqual(values(steps), [null, 2, 0, null, 3]);
    assert.equal(steps[0].t, 100 * H);
    assert.deepEqual(steps.map((s) => s.soFar), [false, false, false, false, true]);
    assert.deepEqual(runs(steps, true), [[1, 2], [4, 4]]);
    assert.deepEqual(runs(steps, false), [[0, 0], [3, 3]]);
    assert.deepEqual(values(fillSteps(undefined, 0, 2 * H, 'hour', () => 1)), [null, null]);
  });

  test('days follow UTC, also for a period that starts during a day', () => {
    const steps = fillSteps([{ t: '2026-12-02T00:00:00Z', spans: 4 }], Date.parse('2026-12-01T13:00:00Z'), Date.parse('2026-12-03T01:00:00Z'), 'day', (p) => p.spans);
    assert.deepEqual(values(steps), [null, 4, null]);
  });

  test('latency has no value when nothing was timed', () => {
    const latency = MEASURES.find((m) => m.id === 'latency')!;
    assert.equal(latency.point({ latency_samples: 0, p95_latency_ms: 0 }), null);
    assert.equal(latency.point({ latency_samples: 3, p95_latency_ms: 0 }), 0);
    assert.equal(latency.total({ latency_samples: 0, p95_latency_ms: 0 }), null);
  });

  test('estimated cost is marked', () => {
    const cost = MEASURES.find((m) => m.id === 'cost')!;
    assert.equal(cost.show(2, { cost_estimated: true }), '~$2.00');
    assert.deepEqual([cost.show(1234.5, {}), cost.show(0.02, {}), cost.show(0, {})], ['$1,234.50', '$0.020', '$0']);
    assert.equal(cost.details({ cost_estimated: true }).length, 1);
    assert.equal(costRows([{ key: 'a', points: [{ cost_usd: 1 }, { cost_usd: 1, cost_estimated: true }] }])[0].estimated, true);
  });

  test('changes are compared with a complete period of the same length', () => {
    assert.equal(change(5, 0), null);
    assert.equal(change(100.2, 100)!.direction, 'same');
    assert.deepEqual(change(150, 100), { direction: 'up', text: '▲ 50%' });
    assert.deepEqual(change(0, 100), { direction: 'down', text: '▼ 100%' });
    assert.equal(change(2500, 100)!.text, '▲ 25×');
    assert.deepEqual(previousPeriod({ complete: true, covered_from: at(100), covered_to: at(124) }), { since: at(76), until: '1970-01-05T03:59:59.999999999Z' });
    assert.equal(previousPeriod({ complete: false, covered_from: at(100), covered_to: at(124) }), null);
    assert.equal(previousPeriod({ complete: true }), null);
    assert.deepEqual(beforePeriod({ since: at(1000) }), { since: at(280), until: '1970-02-11T15:59:59.999999999Z' });
    const previous = { complete: true, total_spans: 5 };
    assert.equal(comparable(previous, { total_spans: 1 }), previous);
    assert.equal(comparable(previous, { total_spans: 0 }), null, 'recording started during that period');
    assert.equal(comparable(previous, null), null);
    assert.equal(comparable({ ...previous, complete: false }, { total_spans: 1 }), null);
  });

  test('short and unlimited windows use the nearest period and say so', () => {
    assert.equal(periodFor('7d').note, '');
    assert.deepEqual([periodFor('1h').window, periodFor('all').window], ['24h', '30d']);
    assert.ok(periodFor('1h').note && periodFor('all').note);
  });

  test('cost rows are ranked, and small groups are added up', () => {
    const series = Array.from({ length: 10 }, (_, i) => ({ key: `m${i}`, points: [{ cost_usd: i }] }));
    const rows = costRows([...series, { key: '', other: true, points: [{ cost_usd: 100 }] }]);
    assert.deepEqual(rows.map((r) => r.key), ['m9', 'm8', 'm7', 'm6', 'm5', 'm4', 'm3', 'm2', '']);
    assert.equal(rows[8].cost, 101);
    assert.ok(Math.abs(rows.reduce((sum, r) => sum + r.share, 0) - 1) < 1e-9);
    assert.equal(costRows([{ key: '', points: [{ cost_usd: 1 }] }])[0].other, false);
    assert.deepEqual(costRows(undefined as any), []);
  });

  test('an error is new only when the period before is known not to have it', () => {
    const now = { top_errors: [{ fingerprint: 'a', count: 1 }, { fingerprint: 'b', count: 2 }, { fingerprint: 'other', count: 9 }] };
    const before = { complete: true, total_spans: 5, top_errors: [{ fingerprint: 'a' }] };
    assert.deepEqual(newErrors(now, before).map((g) => [g.fingerprint, g.certain]), [['b', true]]);
    assert.deepEqual(newErrors(now, null), []);
    const quiet = { complete: true, total_spans: 0, top_errors: [] };
    assert.equal(newErrors(now, comparable(quiet, { total_spans: 1 })).length, 2, 'the first errors after a quiet period');
    assert.deepEqual(newErrors(now, comparable(quiet, { total_spans: 0 })), [], 'recording had not started');
    assert.deepEqual(newErrors(now, comparable({ ...before, complete: false }, { total_spans: 1 })), []);
    const full = { complete: true, total_spans: 5, top_errors: Array.from({ length: 10 }, (_, i) => ({ fingerprint: `x${i}` })) };
    assert.equal(newErrors(now, full)[0].certain, false);
    const withRest = { ...before, top_errors: [{ fingerprint: 'a' }, { fingerprint: 'other' }] };
    assert.equal(newErrors(now, withRest)[0].certain, false, 'the remainder can hold it');
  });

  test('an answer that covers less than the period says so', () => {
    assert.equal(coverage({ complete: true, covered_from: at(1), covered_to: at(2) }), '');
    assert.equal(coverage(null), '');
    assert.match(coverage({ complete: false, covered_from: at(1), covered_to: at(2) }), / to /);
  });

  test('a failed check is not an all-clear', () => {
    const current = { complete: true, error_spans: 3 };
    assert.equal(errorsChecked(null, null), false);
    assert.equal(errorsChecked(current, null), false, 'errors without a period to compare with');
    assert.equal(errorsChecked(current, { complete: true }), true);
    assert.equal(errorsChecked({ complete: true, error_spans: 0 }, null), true, 'no errors at all');
    assert.equal(errorsChecked({ complete: false, error_spans: 0 }, null), false, 'older errors can be missing');
    assert.equal(allClear([]), 'Nothing needs attention.');
    assert.equal(allClear(['agents', 'storage']), 'Could not check agents and storage.');
  });

  test('attention lists blocked agents that are active, storage alerts and new errors', () => {
    const items = attentionItems({
      agents: [{ agent_id: 'a', status: 'blocked', is_active: true }, { agent_id: 'old', status: 'blocked' }, { agent_id: 'b', status: 'working', is_active: true }],
      alerts: [{ target: 'example/engine', message: 'large' }],
      errors: [{ error_type: 'timeout', count: 3, certain: true, fingerprint: 'f1' }],
    });
    assert.deepEqual(items.map((i) => [i.kind, i.name]), [['Blocked agent', 'a'], ['Storage', 'example/engine'], ['New error', 'timeout']]);
    assert.deepEqual(items[2].to, { view: 'issues', params: { issue: 'f1' } });
    assert.deepEqual(attentionItems({}), []);
  });
});

describe('issue-rules', () => {
  const whole = { complete: true, other: 0, first_seen_complete: true, grouped_by: 'message', steps: ['2026-12-01T00:00:00Z'], covered_from: '2026-12-01T00:00:00Z', covered_to: '2026-12-08T01:00:00Z' };

  test('the address keeps the filter, the page and the open issue', () => {
    assert.deepEqual(placeFrom(), { issue: '', filter: 'unresolved', page: 1 });
    for (const place of [{ issue: '', filter: 'unresolved', page: 1 }, { issue: 'f1', filter: 'resolved', page: 3 }, { issue: '', filter: 'all', page: 2 }]) {
      assert.deepEqual(placeFrom(paramsFor(place)), place);
    }
    assert.deepEqual(paramsFor(placeFrom({ state: 'wrong', page: '-2' })), {});
    assert.deepEqual(paramsFor({ filter: 'new' }), { state: 'new' });
  });

  test('each filter shows how many issues it has', () => {
    const counts = { new: 1, returned: 2, open: 4, resolved: 8 };
    assert.deepEqual(FILTERS.map((f) => [f.id, filterCount(counts, f.id)]), [['unresolved', 7], ['new', 1], ['returned', 2], ['open', 4], ['resolved', 8], ['all', 15]]);
    assert.equal(filterCount(undefined, 'all'), 0);
  });

  test('a number that can be too low says so', () => {
    assert.deepEqual([isLow(whole), isLow({ ...whole, complete: false }), isLow({ ...whole, other: 3 })], [false, true, true]);
    assert.deepEqual([showCount(1234, false), showCount(1234, true)], ['1,234', '1,234+']);
    const issue = { agents: { total: 1 }, repos: { total: 2 }, clients: { total: 0 } };
    assert.deepEqual(affected(issue), ['1 agent', '2 repos']);
    assert.deepEqual(affected(issue, true), ['1+ agents', '2+ repos']);
  });

  test('notes tell what the numbers leave out', () => {
    const period = periodFor('7d');
    assert.equal(notesFor(whole, period), '');
    assert.match(notesFor(whole, periodFor('1h')), /last 24 hours/);
    assert.match(notesFor({ ...whole, complete: false }, period), /cover only .* can be higher/);
    assert.match(notesFor({ ...whole, complete: false, steps: [] }, period), /could not be counted/);
    assert.match(notesFor({ ...whole, other: 1200 }, period), /1,200 more errors are not listed/);
    assert.match(notesFor({ ...whole, first_seen_complete: false }, period), /new error can be shown as open/);
    assert.match(notesFor({ ...whole, grouped_by: 'error_type' }, period), /grouped by type/);
  });

  test('the trend has a gap where nothing was counted', () => {
    const data = { ...whole, step: 'day' as const, steps: ['2026-12-06T00:00:00Z', '2026-12-07T00:00:00Z', '2026-12-08T00:00:00Z'], covered_from: '2026-12-06T00:00:00Z' };
    const steps = trendSteps(data, [3, 0, 2], periodFor('7d'));
    assert.deepEqual(steps.map((s) => s.value), [null, null, null, null, null, 3, 0, 2]);
    assert.equal(steps.at(-1)!.soFar, true);
    assert.ok(trendSteps({ ...data, steps: [] }, [], periodFor('7d')).every((s) => s.value === null));
  });
});

describe('knowledge-rules, message-rules, and repos-rules', () => {
  const asked = (path: string) => { const u = new URL(path, 'http://localhost'); return [u.pathname, Object.fromEntries(u.searchParams)] as const; };
  const optionValues = (options: readonly { value: string }[]) => options.map((o) => o.value);

  test('the filters offer what the server knows', () => {
    assert.deepEqual(optionValues(VALID_KINDS), ['architecture', 'invariant', 'decision', 'gotcha', 'runbook', 'preference', 'fact', 'procedure']);
    assert.deepEqual(optionValues(VALID_TIERS), ['', 'semantic', 'episodic', 'procedural', 'handoff'], 'the server finds nothing for "all"');
    assert.deepEqual(optionValues(VALID_VERIFICATIONS), ['', 'owner_confirmed', 'test_verified', 'pr_merged', 'unverified']);
  });

  test('entries are asked for with every filter, and never with a tier that the server does not know', () => {
    assert.deepEqual(asked(buildMemoriesURL({ repo: 'org/one', kind: 'fact', tier: 'semantic', verification: 'pr_merged', staleOnly: true }, ' leaf ')),
      ['/api/memories', { repo: 'org/one', kind: 'fact', tier: 'semantic', verification: 'pr_merged', stale_only: 'true', q: 'leaf', limit: '200' }]);
    for (const tier of optionValues(VALID_TIERS).filter(Boolean)) assert.equal(asked(buildMemoriesURL({ tier }, ''))[1].tier, tier);
    for (const tier of ['', 'all']) assert.deepEqual(asked(buildMemoriesURL({ tier }, '')), ['/api/memories', { limit: '200' }]);
  });

  test('a number of entries that can be too low says so', () => {
    const rows = (n: number) => Array.from({ length: n });
    assert.equal(memoryTotal(rows(25), { total: 100 }, false), 100);
    assert.equal(memoryTotal(rows(25), { total: 100, truncated: true }, false), '100+');
    assert.equal(memoryTotal(rows(3), { total: 100 }, true), 3);
    assert.equal(memoryTotal(rows(3), { total: 100, truncated: true }, true), '3+');
    assert.equal(memoryTotal(rows(KB_FETCH_LIMIT), {}, true), `${KB_FETCH_LIMIT}+`);
  });

  test('the activity log follows the project, the window, the text and its filters', () => {
    const state = { repo: 'org/one', window: '7d', search: ' leaf ' };
    const all = { repo: 'org/one', type: 'embed', status: 'done', agent: 'a', window: '7d', q: 'leaf', limit: '200' };
    assert.deepEqual(asked(buildActivityLogURL({ type: 'embed', status: 'done', agent: 'a' }, state)), ['/api/activity-log', all]);
    assert.deepEqual(asked(buildActivityLogURL({ type: 'embed', status: 'done', agent: 'a' }, state, { csv: true })), ['/api/activity-log', { ...all, format: 'csv' }]);
    assert.deepEqual(asked(buildActivityLogURL({}, { window: 'all' })), ['/api/activity-log', { limit: '200' }]);
    assert.deepEqual(asked(buildActivityLogURL({ type: 'embed' }, { mode: 'memory-serve' })), ['/api/activity-log', { limit: '200' }], 'nothing is embedded there');
  });

  test('the request for messages follows scope, server filters, cursor/offset pagination, and smart include_total', () => {
    const p1 = buildMessagesPath({
      state: { repo: 'tree-db/treedb', window: '24h', search: 'urgent fix' },
    }, {
      channel: '#broadcasts',
      sender: 'worker-a',
      priority: 'urgent',
      includeExpired: true,
    }, 200);
    const u1 = new URL(p1, 'http://localhost');
    assert.equal(u1.pathname, '/api/messages');
    assert.equal(u1.searchParams.get('limit'), '200');
    assert.equal(u1.searchParams.get('offset'), '200');
    assert.equal(u1.searchParams.get('include_total'), 'false');
    assert.equal(u1.searchParams.get('repo'), 'tree-db/treedb');
    assert.equal(u1.searchParams.get('sender'), 'worker-a');
    assert.equal(u1.searchParams.get('priority'), 'urgent');
    assert.equal(u1.searchParams.get('q'), 'urgent fix');
    assert.equal(u1.searchParams.get('window'), '24h');
    assert.equal(u1.searchParams.get('include_expired'), 'true');
    assert.equal(u1.searchParams.has('participant'), false);

    // Keyset cursor pagination omits offset and passes before_created_at/before_id.
    assert.deepEqual(
      asked(buildMessagesPath(
        { state: { repo: '', window: 'all', search: 'needle' } },
        { channel: '#all', priority: 'all', includeExpired: false },
        { beforeCreatedAt: 1700000123, beforeId: 'msg-9' },
      )),
      ['/api/messages', {
        limit: '200',
        before_created_at: '1700000123',
        before_id: 'msg-9',
        q: 'needle',
        include_total: 'false',
      }],
    );

    // Filtered page 0 requests exact total; unfiltered page 0 uses bounded include_total=false.
    assert.deepEqual(
      asked(buildMessagesPath({ state: { repo: '', window: 'all', search: '' } }, { channel: '#all', priority: 'all', includeExpired: false })),
      ['/api/messages', { limit: '200', include_total: 'false' }],
    );
    assert.deepEqual(
      asked(buildMessagesPath({ state: { repo: '', window: 'all', search: '' } }, { channel: 'org/alpha', priority: 'all', includeExpired: false })),
      ['/api/messages', { limit: '200', repo: 'org/alpha', include_total: 'true' }],
    );
    // Bijective special-channel repo encoding (repo:#all / repo:#broadcasts).
    assert.deepEqual(
      asked(buildMessagesPath({ state: { repo: '', window: 'all', search: '' } }, { channel: 'repo:#all' })),
      ['/api/messages', { limit: '200', repo: '#all', include_total: 'true' }],
    );
    assert.deepEqual(
      asked(buildMessagesPath({ state: { repo: '', window: 'all', search: '' } }, { channel: '#broadcasts' })),
      ['/api/messages', { limit: '200', broadcast: 'true', include_total: 'true' }],
    );
    assert.deepEqual(
      asked(buildMessagesPath({ state: { repo: '', window: 'all', search: '' } }, { channel: 'org/alpha', dmAgent: 'worker-b' })),
      ['/api/messages', { limit: '200', participant: 'worker-b', include_total: 'true' }],
    );
    assert.deepEqual(
      asked(buildMessagesPath({ state: { repo: 'org/global', window: 'all', search: '' } }, { channel: 'org/alpha', dmAgent: 'worker-b' })),
      ['/api/messages', { limit: '200', repo: 'org/global', participant: 'worker-b', include_total: 'true' }],
    );

    const parsed = parseMessagesPage({
      messages: [{ id: 'm1' }, { id: 'm2' }],
      total: 5,
      offset: 2,
      limit: 2,
      has_more: true,
      next_before_created_at: 1700000001,
      next_before_id: 'm2',
    }, 2);
    assert.deepEqual(
      {
        total: parsed.total,
        hasExplicitTotal: parsed.hasExplicitTotal,
        offset: parsed.offset,
        limit: parsed.limit,
        hasMore: parsed.hasMore,
        nextOffset: parsed.nextOffset,
        nextBeforeCreatedAt: parsed.nextBeforeCreatedAt,
        nextBeforeId: parsed.nextBeforeId,
      },
      {
        total: 5,
        hasExplicitTotal: true,
        offset: 2,
        limit: 2,
        hasMore: true,
        nextOffset: 4,
        nextBeforeCreatedAt: 1700000001,
        nextBeforeId: 'm2',
      },
    );
    const omittedTotal = parseMessagesPage({ messages: [{ id: 'm1' }], has_more: true });
    assert.deepEqual(
      { total: omittedTotal.total, hasExplicitTotal: omittedTotal.hasExplicitTotal, hasMore: omittedTotal.hasMore },
      { total: 1, hasExplicitTotal: false, hasMore: true },
    );
    assert.deepEqual(
      mergeMessagesById([{ id: 'm1', body: 'fresh' }, { id: 'm2', body: 'two' }], [{ id: 'm2', body: 'stale' }, { id: 'm3', body: 'three' }]),
      [{ id: 'm1', body: 'fresh' }, { id: 'm2', body: 'two' }, { id: 'm3', body: 'three' }],
    );
    assert.equal(isUnfilteredMessageScope('', { channel: '#all', dmAgent: '', sender: '', priority: 'all', includeExpired: true }), true);
    assert.equal(isUnfilteredMessageScope('', { channel: 'repo:#all' }), false);
    assert.equal(isUnfilteredMessageScope('needle', { channel: '#all' }), false);
    assert.equal(isUnfilteredMessageScope('', { channel: 'org/a' }), false);
    assert.match(describeSearchScope('24h', false), /past 24h.*expired excluded/i);
    assert.match(describeSearchScope('all', false), /all time.*expired excluded/i);

    const nowMs = 1_700_000_000_000;
    const nowSec = Math.floor(nowMs / 1000);
    assert.equal(windowDurationMs('all'), 0);
    assert.equal(windowDurationMs('1h'), 3_600_000);
    assert.equal(windowDurationMs('bogus'), 86_400_000);
    assert.equal(isMessageInTimeExpiryScope({ created_at: nowSec - 60, expires_at: nowSec - 1 }, '24h', false, nowMs), false);
    assert.equal(isMessageInTimeExpiryScope({ created_at: nowSec - 60, expires_at: nowSec - 1 }, '24h', true, nowMs), true);
    assert.equal(isMessageInTimeExpiryScope({ created_at: nowSec - 7200 }, '1h', false, nowMs), false);
    assert.equal(isMessageInTimeExpiryScope({ created_at: nowSec - 600 }, '1h', false, nowMs), true);
    assert.equal(isMessageInTimeExpiryScope({ created_at: nowSec - 86400 * 365 }, 'all', false, nowMs), true);
  });

  test('a project is called empty only when nothing else explains it', () => {
    const text = (r: any) => syncLabel(r).text;
    assert.deepEqual(syncLabel({ health: 'ready', files_indexed: 0 }), { text: 'Empty index', tone: 'warn' });
    for (const health of ['syncing', 'backfilling', 'error', 'failed']) assert.equal(text({ health, files_indexed: 0 }), 'up to date', health);
    assert.equal(text({ health: 'ready', files_indexed: 3 }), 'up to date');
    assert.equal(text({ files_indexed: 0, lag_commits: 2 }), '2 behind');
    assert.equal(text({ files_indexed: 0, lag_commits: 2, lag_unknown: true }), 'lag unknown');
  });
});
