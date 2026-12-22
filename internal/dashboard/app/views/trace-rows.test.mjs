import test from 'node:test';
import assert from 'node:assert/strict';

import {
  barBox, expandTo, findSpans, flattenSpanTree, fmtTick, keyAction, stepMatch, timeWindow, visibleRange, visibleRows,
} from './trace-rows.js';

const node = (span_id, fields = {}, children = []) => ({ span: { span_id, status: 'ok', ...fields }, children });
const ids = (rows) => rows.map((r) => r.id);

// a > (b > c, d), e
const tree = () => flattenSpanTree([
  node('a', { op_name: 'chat', model: 'model-x' }, [
    node('b', { op_name: 'execute_tool', tool_name: 'Bash' }, [node('c', { status: 'error' })]),
    node('d', { op_name: 'execute_tool', tool_name: 'Read' }),
  ]),
  node('e', { op_name: 'chat' }),
]);

test('visibleRange covers the view plus 20 rows either side, at the top, middle and end', () => {
  assert.deepEqual(visibleRange(0, 360, 36, 1000), { start: 0, end: 30 });
  assert.deepEqual(visibleRange(3600, 360, 36, 1000), { start: 80, end: 130 });
  assert.deepEqual(visibleRange(1000 * 36 - 360, 360, 36, 1000), { start: 970, end: 1000 });
  assert.deepEqual(visibleRange(0, 360, 36, 0), { start: 0, end: 0 });
  assert.deepEqual(visibleRange(-50, 360, 36, 5), { start: 0, end: 5 });
  assert.equal(visibleRange(99999, 360, 36, 5).end, 5);
});

test('rows know their place in the tree, and collapsing hides every descendant', () => {
  const rows = tree();
  assert.deepEqual(rows.map((r) => [r.id, r.depth, r.pos, r.setSize, r.end]),
    [['a', 0, 1, 2, 4], ['b', 1, 1, 2, 3], ['c', 2, 1, 1, 3], ['d', 1, 2, 2, 4], ['e', 0, 2, 2, 5]]);
  assert.deepEqual(ids(visibleRows(rows, new Set(['b']))), ['a', 'b', 'd', 'e']);
  assert.deepEqual(ids(visibleRows(rows, new Set(['a', 'b']))), ['a', 'e']);

  const collapsed = new Set(['a', 'b', 'd']);
  expandTo(rows, collapsed, 'c');
  assert.deepEqual([...collapsed], ['d']);
});

test('search looks at operation, tool, model and status, and next goes round', () => {
  const rows = tree();
  assert.deepEqual(ids(findSpans(rows, ' BASH ')), ['b']);
  assert.deepEqual(ids(findSpans(rows, 'model-x')), ['a']);
  assert.deepEqual(ids(findSpans(rows, 'error')), ['c']);
  assert.deepEqual(findSpans(rows, '  '), []);

  const chats = findSpans(rows, 'chat');
  assert.equal(stepMatch(rows, chats, '', 1), 'a');
  assert.equal(stepMatch(rows, chats, 'c', 1), 'e');
  assert.equal(stepMatch(rows, chats, 'e', 1), 'a');
  assert.equal(stepMatch(rows, chats, 'a', -1), 'e');
  assert.equal(stepMatch(rows, [], 'a', 1), '');
});

test('arrow keys move, collapse and expand', () => {
  const rows = tree();
  const open = new Set();
  assert.deepEqual(keyAction(rows, open, '', 'ArrowDown'), { select: 'a' });
  assert.deepEqual(keyAction(rows, open, 'a', 'ArrowDown'), { select: 'b' });
  assert.deepEqual(keyAction(rows, open, 'd', 'ArrowUp'), { select: 'c' });
  assert.deepEqual(keyAction(rows, open, 'b', 'ArrowLeft'), { collapse: 'b' });
  assert.deepEqual(keyAction(rows, open, 'c', 'ArrowLeft'), { select: 'b' });
  assert.deepEqual(keyAction(rows, open, 'a', 'ArrowRight'), { select: 'b' });
  assert.deepEqual(keyAction(rows, new Set(['b']), 'b', 'ArrowRight'), { expand: 'b' });
  assert.deepEqual(keyAction(rows, new Set(['b']), 'b', 'ArrowDown'), { select: 'd' });
  assert.deepEqual(keyAction(rows, open, 'a', 'End'), { select: 'e' });
  for (const [id, key] of [['e', 'ArrowDown'], ['a', 'ArrowUp'], ['a', 'Home'], ['e', 'ArrowRight'], ['a', 'x']]) {
    assert.equal(keyAction(rows, open, id, key), null, `${id} ${key}`);
  }
  assert.equal(keyAction([], open, '', 'ArrowDown'), null);
});

test('marks on a short ruler can be told apart', () => {
  const marks = (ms) => [0, 0.25, 0.5, 0.75, 1].map((f) => fmtTick(ms * f, ms, (v) => `${Math.round(v)}ms`));
  assert.deepEqual(marks(1), ['0', '0.25ms', '0.5ms', '0.75ms', '1ms']);
  assert.deepEqual(marks(400), ['0', '100ms', '200ms', '300ms', '400ms']);
});

test('a very deep trace is flattened in order', () => {
  const depth = 50000;
  let chain = null;
  for (let i = depth - 1; i >= 0; i -= 1) chain = node(`d${i}`, {}, chain ? [chain] : []);
  const rows = flattenSpanTree([chain, node('after')]);
  assert.equal(rows.length, depth + 1);
  assert.deepEqual([rows[0].end, rows[0].setSize, rows[depth - 1].depth, rows[depth - 1].parent], [depth, 2, depth - 1, depth - 2]);
  assert.deepEqual([rows[depth].id, rows[depth].depth, rows[depth].parent, rows[depth].pos], ['after', 0, -1, 2]);
});

test('zoom changes the time window, and bars outside it are not drawn', () => {
  const ms = 1e6;
  const rows = flattenSpanTree([
    node('all', { start_ns: 0, duration_ms: 1000 }, [
      node('early', { start_ns: 100 * ms, duration_ms: 50 }),
      node('late', { start_ns: 500 * ms, duration_ms: 200 }),
    ]),
  ]);
  const data = { start_ns: 0, end_ns: 1000 * ms };
  const span = (id) => rows.find((r) => r.id === id).span;

  const whole = timeWindow(data, rows, '');
  assert.equal(whole.zoomed, false);
  assert.deepEqual(barBox(span('late'), whole), { left: 50, width: 20 });

  const zoomed = timeWindow(data, rows, 'late');
  assert.deepEqual(zoomed, { startNs: 500 * ms, durNs: 200 * ms, offsetMs: 500, zoomed: true });
  assert.deepEqual(barBox(span('late'), zoomed), { left: 0, width: 100 });
  assert.deepEqual(barBox(span('all'), zoomed), { left: 0, width: 100 });
  assert.equal(barBox(span('early'), zoomed), null);
  assert.equal(timeWindow(data, rows, 'gone').zoomed, false);
});
