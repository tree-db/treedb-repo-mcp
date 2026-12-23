import test from 'node:test';
import assert from 'node:assert/strict';

import { axisMax, change, fillSteps, runs } from './chart.js';
import { attentionItems, allClear, beforePeriod, comparable, costRows, coverage, errorsChecked, MEASURES, newErrors, periodFor, previousPeriod } from './home-rules.js';

const H = 3_600_000;
const at = (hour) => new Date(hour * H).toISOString();
const values = (steps) => steps.map((s) => s.value);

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
  const latency = MEASURES.find((m) => m.id === 'latency');
  assert.equal(latency.point({ latency_samples: 0, p95_latency_ms: 0 }), null);
  assert.equal(latency.point({ latency_samples: 3, p95_latency_ms: 0 }), 0);
  assert.equal(latency.total({ latency_samples: 0, p95_latency_ms: 0 }), null);
});

test('estimated cost is marked', () => {
  const cost = MEASURES.find((m) => m.id === 'cost');
  assert.equal(cost.show(2, { cost_estimated: true }), '~$2.00');
  assert.deepEqual([cost.show(1234.5, {}), cost.show(0.02, {}), cost.show(0, {})], ['$1,234.50', '$0.020', '$0']);
  assert.equal(cost.details({ cost_estimated: true }).length, 1);
  assert.equal(costRows([{ key: 'a', points: [{ cost_usd: 1 }, { cost_usd: 1, cost_estimated: true }] }])[0].estimated, true);
});

test('changes are compared with a complete period of the same length', () => {
  assert.equal(change(5, 0), null);
  assert.equal(change(100.2, 100).direction, 'same');
  assert.deepEqual(change(150, 100), { direction: 'up', text: '▲ 50%' });
  assert.deepEqual(change(0, 100), { direction: 'down', text: '▼ 100%' });
  assert.equal(change(2500, 100).text, '▲ 25×');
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
  assert.equal(rows[8].cost, 101); // m1 and the server's own remainder; m0 has no cost
  assert.ok(Math.abs(rows.reduce((sum, r) => sum + r.share, 0) - 1) < 1e-9);
  assert.equal(costRows([{ key: '', points: [{ cost_usd: 1 }] }])[0].other, false); // not recorded, which is not the remainder
  assert.deepEqual(costRows(undefined), []);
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
