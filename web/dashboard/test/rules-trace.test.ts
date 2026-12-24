import assert from 'node:assert/strict';
import { describe, test } from 'vitest';

import { diffLineKind, looksLikeDiff, plainText, renderDiff, renderInline, renderRich, safeLink } from '../src/rules/rich-text';
import {
  barBox, expandTo, findSpans, flattenSpanTree, fmtTick, keyAction, stepMatch, timeWindow, visibleRange, visibleRows,
} from '../src/rules/trace-rows';
import { findShortcuts, spanCost } from '../src/rules/trace-view';
import {
  MAX_INNER_STEPS, closeOverflow, firstWindow, missingText, moveWindow, shownSteps, renderArgs, stepParts, stepText, transcriptSteps, withMergedText,
} from '../src/rules/transcript';

const node = (span_id: string, fields: Record<string, any> = {}, children: any[] = [], extra: Record<string, any> = {}) => ({
  span: { span_id, status: 'ok', ...fields }, children, has_payload: true, ...extra,
});

describe('trace-rows and trace-view', () => {
  const ids = (rows: { id: string }[]) => rows.map((r) => r.id);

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
    const open = new Set<string>();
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
    const marks = (ms: number) => [0, 0.25, 0.5, 0.75, 1].map((f) => fmtTick(ms * f, ms, (v) => `${Math.round(v)}ms`));
    assert.deepEqual(marks(1), ['0', '0.25ms', '0.5ms', '0.75ms', '1ms']);
    assert.deepEqual(marks(400), ['0', '100ms', '200ms', '300ms', '400ms']);
  });

  test('a very deep trace is flattened in order', () => {
    const depth = 50000;
    let chain: any = null;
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
    const span = (id: string) => rows.find((r) => r.id === id)!.span;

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

  test('a reported cost of zero is shown, an unknown cost is not', () => {
    assert.equal(spanCost({ cost_source: 'reported' }), '$0.00');
    assert.equal(spanCost({ cost_source: 'reported', cost_usd: 0 }), '$0.00');
    assert.equal(spanCost({}), '');
    assert.match(spanCost({ cost_source: 'estimated', cost_usd: 0.25 }), /0\.25/);
  });
});

describe('rich-text and transcript', () => {
  const el = (tag: string, attrs: Record<string, any> | null, ...children: any[]) => ({
    tag, attrs: attrs || {}, children: children.flat(Infinity).filter((c) => c !== null && c !== undefined && c !== false),
  });
  const walk = (nodes: any): any[] => [nodes].flat(Infinity).flatMap((n) => (typeof n === 'string' ? [] : [n, ...walk(n.children)]));
  const text = (nodes: any): string => [nodes].flat(Infinity).map((n) => (typeof n === 'string' ? n : text(n.children))).join('');
  const tags = (raw: string) => walk(renderRich(el, raw)).map((n) => n.tag);

  test('hostile text stays text, and only http links work', () => {
    const raw = '<script>x()</script> <img src=x onerror=x()> ![pic](https://example.com/p.png)\n[a](javascript:x()) [b](data:text/html,x) [c](//example.com) [d](https://example.com/ok)';
    const nodes = walk(renderRich(el, raw));
    assert.deepEqual([...new Set(nodes.map((n) => n.tag))].sort(), ['a', 'p']);
    assert.deepEqual(nodes.filter((n) => n.tag === 'a').map((n) => n.attrs.href), ['https://example.com/p.png', 'https://example.com/ok']);
    for (const a of nodes.filter((n) => n.tag === 'a')) assert.equal(a.attrs.rel, 'noopener noreferrer');
    assert.ok(text(renderRich(el, raw)).includes('<script>x()</script>'));
    for (const bad of ['javascript:x()', ' JaVaScRiPt:x()', 'data:text/html,x', 'file:///etc/hosts', 'nonsense']) assert.equal(safeLink(bad), '', bad);
  });

  test('links keep balanced brackets and drop trailing punctuation', () => {
    const hrefs = (raw: string) => renderInline(el, raw).filter((n) => n.tag === 'a').map((n) => n.attrs.href);
    assert.deepEqual(hrefs('see https://example.com/a_(b), then (https://example.com/c).'), ['https://example.com/a_(b)', 'https://example.com/c']);
    assert.deepEqual(hrefs('[x](https://example.com/a_(b))'), ['https://example.com/a_(b)']);
  });

  test('Markdown blocks become elements and lose no text', () => {
    assert.deepEqual(tags('# Title\n\npara **bold** `code`\n\n- a\n- b\n\n3. c\n\n> q\n\n| a |\n| - |'), ['p', 'p', 'strong', 'code', 'ul', 'li', 'li', 'ol', 'li', 'blockquote', 'pre']);
    assert.equal(renderRich(el, '3. c')[0].attrs.start, '3');
    const inline = renderRich(el, '```foo``` is inline\nand this is prose');
    assert.ok(inline.every((n) => n.tag !== 'pre'), 'inline code does not open a block');
    assert.match(text(inline), /foo.*and this is prose/s);
    const fenced = renderRich(el, '```js\n# not a heading\n```\nafter');
    assert.deepEqual(fenced.map((n) => [n.tag, text(n)]), [['pre', '# not a heading'], ['p', 'after']]);
    assert.equal(text(renderRich(el, '```\nnever closed')), 'never closed');
  });

  test('very long and awkward input is handled quickly', () => {
    const started = performance.now();
    for (const raw of ['x'.repeat(5e6), '`'.repeat(1e5), '['.repeat(1e5), '**a'.repeat(3e4), '[a]('.repeat(25000), 'https://a('.repeat(1e4), '> '.repeat(5e4), '-\n'.repeat(5e4), '\x1b]'.repeat(5e4)]) renderRich(el, raw);
    const ms = performance.now() - started;
    assert.ok(ms < 3000, `${Math.round(ms)} ms`);
    assert.deepEqual(tags('x'.repeat(100001)), ['pre']);
  });

  test('terminal codes are removed, and reordering characters are made visible', () => {
    assert.equal(plainText('\x1b[1;32mok\x1b[0m\r\n\x1b]0;title\x07done\x00\t.'), 'ok\ndone\t.');
    assert.equal(plainText('a\u202eb'), 'a\ufffdb');
  });

  test('diffs are recognised by their headers only', () => {
    assert.ok(looksLikeDiff('diff --git a/x b/x\n+y'));
    assert.ok(looksLikeDiff('@@ -1,2 +1 @@\n-y'));
    assert.ok(!looksLikeDiff('- a list\n+ a plus'));
    assert.deepEqual(['+a', '-a', '+++ b/x', '--- a/x', '@@ -1 +1 @@', ' a'].map(diffLineKind), ['add', 'del', 'meta', 'meta', 'meta', '']);
  });

  const rows = () => flattenSpanTree([
    node('u', { op_name: 'user_input' }),
    node('a', { op_name: 'chat' }, [
      node('t', { op_name: 'execute_tool', tool_name: 'Task' }, [
        node('wrap', { op_name: 'internal' }, [node('sub', { op_name: 'chat' }, [node('subtool', { tool_name: 'Read' })])]),
      ]),
      node('t2', { op_name: 'execute_tool', tool_name: 'Bash' }),
    ]),
    node('view-1', { op_name: 'Turn 1' }, [node('p', { op_name: 'log_event' }, [], { label: 'user_prompt' })]),
    node('noise', { op_name: 'log_event' }),
    node('boom', { op_name: 'log_event', status: 'error' }),
  ]);

  test('steps keep their order, and work inside a tool is grouped under it', () => {
    const { steps, skipped } = transcriptSteps(rows());
    assert.deepEqual(steps.map((s) => [s.id, s.role]), [['u', 'user'], ['a', 'agent'], ['t', 'tool'], ['t2', 'tool'], ['p', 'user'], ['boom', 'error']]);
    assert.deepEqual(steps[2].inner.map((s) => s.id), ['sub', 'subtool']);
    assert.equal(skipped, 2, 'internal and noise, but not the Turn heading');
    const win = { start: 1, end: 4 };
    assert.deepEqual(shownSteps(steps, win, new Set()).map((s) => s.id), ['a', 't', 't2']);
    assert.deepEqual(shownSteps(steps, win, new Set(['t'])).map((s) => s.id), ['a', 't', 'sub', 'subtool', 't2']);
    assert.deepEqual(firstWindow(steps, 'subtool'), { start: 2, end: 6 });
    assert.deepEqual(firstWindow(steps, 'gone'), { start: 0, end: 6 });
  });

  test('long numbers are shown and copied exactly', () => {
    for (const args of ['{"id":9007199254740993}', '{"x":[0.12345678901234567]}', '{"x":1e400}', '{"x":-1234567890123456789}']) {
      const shown = renderArgs(el, args);
      assert.deepEqual([shown.tag, text(shown)], ['pre', args]);
      assert.ok(stepText('tool', { tool_args_json: args }).includes(args));
    }
    for (const args of ['{"id":"9007199254740993","note":"a \\"9007199254740993\\" b"}', '{"n":123456789012345,"x":1.5e10}']) assert.equal(renderArgs(el, args).tag, 'dl');
  });

  test('arguments that cannot be formatted are shown as they were sent', () => {
    const saved = JSON.stringify;
    const args = '{"a":{"b":1}}';
    JSON.stringify = () => { throw new RangeError('too deep'); };
    try {
      const shown = renderArgs(el, args);
      assert.deepEqual([shown.tag, text(shown)], ['pre', args]);
    } finally { JSON.stringify = saved; }
    const deep = `{"a":${'['.repeat(2900)}${']'.repeat(2900)}}`;
    assert.equal(text(renderArgs(el, deep)), deep);
    assert.equal(stepText('tool', { tool_args_json: deep }), `Arguments:\n${deep}`);
    assert.equal(renderArgs(el, '{"code":"[[[[{{{{","a":[[1]]}').tag, 'dl');
  });

  test('a large diff or argument list stays a small number of elements', () => {
    const small = renderDiff(el, '@@ -1 +1 @@\n-a\n-b\n+c\n d');
    assert.deepEqual(small.children.map((n: any) => (typeof n === 'string' ? n : [n.attrs.class, text(n)])), [['rt-meta', '@@ -1 +1 @@\n'], ['rt-del', '-a\n-b\n'], ['rt-add', '+c\n'], ' d\n']);
    const lines = '+a\n-b\n'.repeat(20000);
    assert.deepEqual(renderDiff(el, lines).children, [lines]);
    const step = (count: number) => {
      const args = JSON.stringify(Object.fromEntries(Array.from({ length: count }, (_, i) => [`k${i}`, 1])));
      return renderArgs(el, args);
    };
    assert.deepEqual([step(3), step(5000)].map((n) => n.tag), ['dl', 'pre']);
  });

  test('steps of different branches are in time order', () => {
    const at = (id: string, start: number, extra: Record<string, any>, children: any[] = []) => { const n = node(id, { start_ns: start, ...extra }); n.children = children; return n; };
    const { steps } = transcriptSteps(flattenSpanTree([
      at('chat-10', 10, { op_name: 'chat' }, [at('tool-30', 30, { op_name: 'execute_tool' }, [
        at('sub-31', 31, { op_name: 'chat' }, [at('read-35', 35, { op_name: 'execute_tool' })]), at('sub-33', 33, { op_name: 'chat' }),
      ])]),
      at('chat-20', 20, { op_name: 'chat' }),
    ]));
    assert.deepEqual(steps.map((s) => s.id), ['chat-10', 'chat-20', 'tool-30']);
    assert.deepEqual(steps[2].inner.map((s) => s.id), ['sub-31', 'sub-33', 'read-35']);
  });

  test('the wrapper of a review is shown only when it failed', () => {
    const roles = (status: string) => transcriptSteps(flattenSpanTree([node('w', { op_name: 'autoreview', model: 'm', status })])).steps.map((s) => s.role);
    assert.deepEqual([roles('ok'), roles('error')], [[], ['error']]);
  });

  test('model calls are found under any name', () => {
    const { steps, skipped } = transcriptSteps(flattenSpanTree([
      node('a', { op_name: 'agent.turn', model: 'm' }), node('b', { op_name: 'llm.chat', output_tokens: 5 }), node('c', { op_name: 'http.get' }),
    ]));
    assert.deepEqual(steps.map((s) => [s.id, s.role]), [['a', 'agent'], ['b', 'agent']]);
    assert.equal(skipped, 1);
  });

  test('a step keeps text that only its merged event has', () => {
    const result = { client: 'claude-code', output_text: 'claude_code.tool_result', tool_result_text: 'done' };
    const decision = { output_text: 'claude_code.tool_decision', tool_args_json: '{"command":"ls"}', tool_result_text: 'other' };
    assert.equal(stepText('tool', withMergedText(result, [decision])), 'Arguments:\n{\n  "command": "ls"\n}\n\nResult:\ndone');
    assert.deepEqual(withMergedText(result, []), result);
    assert.equal(stepText('tool', { input_text: 'ls -l', output_text: 'a.txt' }), 'Arguments:\nls -l\n\na.txt');
  });

  test('a long subagent call is paged like the transcript itself', () => {
    const tool: any = { id: 't', span: { span_id: 't', tool_name: 'Task', op_name: 'execute_tool' }, parent: -1, index: 0, end: 1001, label: '' };
    const inner: any[] = Array.from({ length: 1000 }, (_, i) => ({ id: `s${i}`, span: { span_id: `s${i}`, op_name: 'chat' }, parent: 0, index: i + 1, end: i + 2, label: '' }));
    const { steps } = transcriptSteps([tool, ...inner]);
    const shown = () => shownSteps(steps, { start: 0, end: 1 }, new Set(['t'])).length;
    assert.equal(shown(), 21);
    for (let i = 0; i < 60; i += 1) steps[0].win = moveWindow(steps[0].win, 1000, 'later', MAX_INNER_STEPS);
    assert.equal(shown(), 61);
    assert.equal(steps[0].win.end, 1000, 'every step can be reached');
  });

  test('opening many tool calls keeps the page within 200 steps', () => {
    const list: any[] = [];
    for (let c = 0; c < 20; c += 1) {
      const at = list.length;
      list.push({ id: `t${c}`, span: { op_name: 'execute_tool' }, parent: -1, index: at, end: at + 21, label: '' });
      for (let i = 1; i <= 20; i += 1) list.push({ id: `t${c}-${i}`, span: { op_name: 'chat' }, parent: at, index: at + i, end: at + i + 1, label: '' });
    }
    const { steps } = transcriptSteps(list);
    assert.equal(steps.length, 20, 'a tool call without a name is still a tool call');
    const win = { start: 0, end: 20 };
    const open = new Set(['t3|0']);
    for (const step of steps) {
      open.add(step.id);
      closeOverflow(steps, win, open, step.id);
      assert.ok(open.has(step.id) && shownSteps(steps, win, open).length <= 200);
    }
    assert.deepEqual([...open], ['t3|0', ...steps.slice(-9).map((s) => s.id)], 'the calls opened first are closed');
  });

  test('paging covers every step and leaves room for an open tool call', () => {
    let win = moveWindow({ start: 0, end: 0 }, 1000, 'first');
    assert.deepEqual(win, { start: 0, end: 20 });
    for (let i = 0; i < 60; i += 1) {
      const next = moveWindow(win, 1000, 'later');
      assert.ok(next.start <= win.end && next.end - next.start <= 140);
      win = next;
    }
    assert.deepEqual(win, { start: 860, end: 1000 });
    assert.deepEqual(moveWindow(win, 1000, 'earlier'), { start: 840, end: 980 });
    assert.deepEqual(moveWindow(win, 1000, 'last'), { start: 980, end: 1000 });
    assert.deepEqual(moveWindow({ start: 0, end: 5 }, 5, 'later'), { start: 0, end: 5 });
  });

  test('a step shows only text the client sent, and says when there is none', () => {
    assert.deepEqual(stepParts('tool', { output_text: 'claude_code.tool_result' }), []);
    assert.deepEqual(stepParts('agent', { input_text: 'in', output_text: 'out' }).map((p) => p.as), ['closed', 'rich']);
    assert.deepEqual(stepParts('agent', { client: 'pi', input_text: 'in', output_text: 'out' }).map((p) => [p.label, p.as]), [['User', 'rich'], ['', 'rich']]);
    assert.deepEqual(stepParts('tool', { tool_args_json: '{}', tool_result_text: 'r', output_text: 'r', error_message: 'e' }).map((p) => p.label), ['Arguments', 'Result', 'Error']);
    assert.match(missingText('user', { client: 'claude-code' }), /OTEL_LOG_USER_PROMPTS=1/);
    assert.match(missingText('user', { client: 'claude-code', payload_stripped: true }), /^The text of this step is not available/);
    assert.match(missingText('agent', { client: 'agy' }), /No reply text/);
    assert.equal(stepText('tool', { tool_args_json: '{"a":1}', tool_result_text: 'ok' }), 'Arguments:\n{\n  "a": 1\n}\n\nResult:\nok');
  });
});
