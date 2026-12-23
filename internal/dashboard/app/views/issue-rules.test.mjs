import test from 'node:test';
import assert from 'node:assert/strict';

import { periodFor } from './home-rules.js';
import { affected, filterCount, FILTERS, isLow, notesFor, paramsFor, placeFrom, showCount, trendSteps } from './issue-rules.js';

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
  const data = { ...whole, step: 'day', steps: ['2026-12-06T00:00:00Z', '2026-12-07T00:00:00Z', '2026-12-08T00:00:00Z'], covered_from: '2026-12-06T00:00:00Z' };
  const steps = trendSteps(data, [3, 0, 2], periodFor('7d'));
  assert.deepEqual(steps.map((s) => s.value), [null, null, null, null, null, 3, 0, 2]);
  assert.equal(steps.at(-1).soFar, true);
  assert.ok(trendSteps({ ...data, steps: [] }, [], periodFor('7d')).every((s) => s.value === null));
});
