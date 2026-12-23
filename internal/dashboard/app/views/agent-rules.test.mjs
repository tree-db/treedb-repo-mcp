import test from 'node:test';
import assert from 'node:assert/strict';

import { agentFacts, attention, fetchRuns, indexRuns, runOf, statusAge } from './agent-facts.js';
import {
  buildAgentTree, buildCheckpointsURL, buildInactiveAgentsURL, buildLiveAgentsURL, classifyAgent, cleanAgentTitle, formatTransportBadge,
  headlineForAgent, matchesAgentSearch, shortModel,
} from './agent-rules.js';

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
  const by = (facts) => Object.fromEntries(facts.map((f) => [f.id, f]));
  const f = by(agentFacts({ last_tool: 'edit', last_seen_at: now }, run, data, 'ready', now));
  assert.equal(f.running.value, '1 d 1 h');
  assert.deepEqual([f.activity.value, f.activity.note, f.activity.tone], ['25 min ago', 'edit', 'warn']);
  assert.deepEqual([f.errors.value, f.errors.note, f.errors.tone], ['3+', 'Last 5 min ago: search_code failed', 'danger']);
  assert.equal(f.errors.open, null);
  assert.deepEqual(f.errors.links.map((l) => [l.text, l.open.subview, l.open.params.status]), [['In traces', 'traces', 'error'], ['In MCP calls', 'traces', 'error']]);
  assert.equal(f.errors.links[1].open.params.client, 'treedb-mcp', 'without records of calls they are in the traces of the server');
  const withCalls = { ...data, sources: [...data.sources, { name: 'mcp_calls', state: 'complete' }] };
  assert.deepEqual(by(agentFacts({}, { ...run, session_id: 'S' }, withCalls, 'ready', now)).errors.links[1].open, { subview: 'sessions', params: { session_id: 'S' } });
  const onlyTraces = by(agentFacts({}, { ...run, mcp_errors: 0 }, data, 'ready', now)).errors;
  assert.deepEqual([onlyTraces.open, onlyTraces.links], [{ subview: 'traces', params: { session_id: 'S-1', status: 'error' } }, null]);
  assert.equal(f.cost.value, '~$7.38+');
  assert.deepEqual(f.prs.prs.map((p) => [p.text, p.state, p.url]), [['#9', 'open?', ''], ['#7', 'merged', 'https://example.com/7']]);
  assert.equal(f.prs.note, 'and 1 more');

  const onlyCalls = by(agentFacts({}, { ...run, trace_errors: 0, mcp_session_id: 'M', last_error_at: now - 5000 }, data, 'ready', now));
  assert.deepEqual(onlyCalls.errors.open, { subview: 'sessions', params: { session_id: 'M' } });
  assert.equal(onlyCalls.errors.tone, '', 'an old error is not marked');
  assert.equal(by(agentFacts({}, { ...run, trace_errors: 0, mcp_errors: 0 }, data, 'ready', now)).errors.value, 'None found');
  const errorsWith = (...states) => by(agentFacts({}, { ...run, trace_errors: 0, mcp_errors: 0 }, { sources: ['traces', 'mcp_calls'].map((name, i) => ({ name, state: states[i] })) }, 'ready', now)).errors.value;
  assert.deepEqual([errorsWith('complete', 'complete'), errorsWith('missing', 'complete'), errorsWith('missing', 'hidden')], ['None', 'None found', '—']);

  const none = by(agentFacts({ last_seen_at: now - 120 }, null, null, 'failed', now));
  assert.deepEqual([none.running.value, none.activity.label, none.activity.value, none.errors.value], ['—', 'Last seen', '2 min ago', '—']);
});

test('all pages of runs are read, and an agent without a session is found by name', async () => {
  const all = Array.from({ length: 5 }, (_, i) => ({ key: `session:s-${i}` })).concat({ key: 'agent:worker-x' });
  const urls = [];
  const api = { get: async (url) => {
    urls.push(url);
    const offset = Number(new URL(url, 'http://localhost').searchParams.get('offset') || 0);
    return { runs: all.slice(offset, offset + 2), total: all.length, until: '2026-01-01T00:00:00.5Z', sources: [] };
  } };
  const data = await fetchRuns(api);
  assert.equal(data.runs.length, 6);
  assert.deepEqual(urls.map((u) => new URL(u, 'http://localhost').searchParams.get('until')), [null, '2026-01-01T00:00:00.5Z', '2026-01-01T00:00:00.5Z']);
  const runs = indexRuns(data);
  assert.equal(runOf({ agent_id: 'a', session_id: 'S-3' }, runs).key, 'session:s-3');
  assert.equal(runOf({ agent_id: 'Worker-X', session_id: 'default' }, runs).key, 'agent:worker-x');
  assert.equal(runOf({ agent_id: 'unknown' }, runs), null);
  await assert.rejects(fetchRuns({ get: async (url) => { if (url.includes('offset')) throw new Error('busy'); return { runs: [{}], total: 2 }; } }), /busy/);
});

test('attention and statusAge name what a person should look at', () => {
  const now = 1_800_000_000;
  const ids = (agent, run) => attention(agent, run, now).map((r) => r.id);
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

  // Cycle protection: X -> Y -> X must not hang or drop agents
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
