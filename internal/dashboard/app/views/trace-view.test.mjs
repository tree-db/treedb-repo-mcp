import test from 'node:test';
import assert from 'node:assert/strict';

import { flattenSpanTree } from './trace-rows.js';
import { findShortcuts } from './trace-view.js';

const node = (span_id, fields = {}, children = []) => ({ span: { span_id, status: 'ok', ...fields }, children });

test('findShortcuts picks the first error, the slowest step and the costliest span', () => {
  const flat = flattenSpanTree([
    node('root', { duration_ms: 9000, cost_usd: 0.01 }, [
      node('fast', { duration_ms: 5 }),
      node('slow', { duration_ms: 700, status: 'error' }),
      node('late-error', { duration_ms: 20, status: 'error' }),
    ]),
    node('second', { duration_ms: 300, cost_usd: 0.4 }),
  ]);
  assert.deepEqual(findShortcuts(flat), { error: 'slow', slowest: 'slow', costliest: 'second' });
});

test('the slowest step is never a parent, even below the indent limit', () => {
  let deep = node('leaf', { duration_ms: 10 });
  for (let i = 0; i < 40; i += 1) deep = node(`p${i}`, { duration_ms: 1000 + i }, [deep]);
  assert.equal(findShortcuts(flattenSpanTree([deep])).slowest, 'leaf');
});

test('findShortcuts returns nulls when nothing stands out', () => {
  const none = { error: null, slowest: null, costliest: null };
  assert.deepEqual(findShortcuts([]), none);
  assert.deepEqual(findShortcuts(flattenSpanTree([node('a', { duration_ms: 0 }, [node('b')])])), none);
});
