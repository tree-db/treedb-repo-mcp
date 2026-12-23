import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import page from '../src/pages/telemetry';
import { inFrame, later, tick } from './tools';

const t = inFrame(page as any, { window: '24h', subview: 'calls' });
const { $, $$, api, at, button, texts, ui } = t;
const BAD = '<img src=x><script>1</script>';
const node = (id: string, more: Record<string, any> = {}, extra = {}) => ({ span: { span_id: id, op_name: 'chat', status: 'ok', start_ns: 1, duration_ms: 5, ...more }, ...extra });
const copied = vi.fn(async (_: string) => {});

// What the server says to each address that ends so. A function is called, an Error is thrown.
let server: Record<string, any> = {};
const answer = async (path: string) => {
  const said = Object.entries(server).find(([end]) => path.endsWith(end))?.[1] ?? { enabled: true, traces: [] };
  const got = typeof said === 'function' ? await said(path) : said;
  if (got instanceof Error) throw got;
  return got;
};
const TREE = '/api/traces/t?payloads=0&view=turns';
const asked = (part: string) => api.get.mock.calls.map(([path]) => path as string).filter((path) => path.includes(part));
const steps = () => asked('/spans/').map((path) => path.split('/spans/')[1]);
const show = async (answers: Record<string, any> = {}, change = {}) => {
  Object.assign(server, answers);
  await page.refresh(at({ subview: 'traces', ...change }));
  await tick();
};
const open = (roots: object[], params = {}, tree = {}) => show({ [TREE]: { trace_id: 't', roots, ...tree } }, { params: { trace_id: 't', ...params } });
// Back, Forward or a link to another step: the frame does not refresh for it.
const go = (params: Record<string, string>) => page.onSpanChange(at({ params: { trace_id: 't', ...params } }));
const inAddress = () => t.frame.state.params!;
const press = async (what: HTMLElement) => { what.click(); await tick(); };
const shown = (el: HTMLElement) => !el.closest('[style*="display: none"]');
const row = (id: string) => $$('.waterfall-row').find((r) => r.dataset.spanId === id && shown(r));
const step = (id: string) => $$('[data-step]').find((s) => s.dataset.step === id && shown(s));
const selected = () => $$('.waterfall-row[aria-selected="true"]').map((r) => r.dataset.spanId);
const details = () => $('.span-inspector').textContent;
const key = async (name: string, on = document.activeElement!, type = 'keydown', more = {}) => {
  const ev = new KeyboardEvent(type, { key: name, bubbles: true, cancelable: true, ...more });
  on.dispatchEvent(ev);
  await tick();
  return ev.defaultPrevented;
};
const find = async (text: string) => {
  const field = $<HTMLInputElement>('.trace-find');
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(field, text);
  field.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
};
// Where scrollIntoView went.
const went = () => (Element.prototype.scrollIntoView as any).mock.contexts.map((el: HTMLElement) => el.dataset.step || el.className) as string[];
const twoFrames = () => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => requestAnimationFrame(r))));
const focused = () => { const at = document.activeElement as HTMLElement; return [at.closest<HTMLElement>('[data-step]')?.dataset.step || '', at.dataset.spanId || at.textContent!.slice(0, 20)]; };
const wait = (ms: number) => new Promise((r) => setTimeout(r, ms));

beforeEach(() => {
  server = {};
  Element.prototype.scrollIntoView = vi.fn();
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: copied } });
  copied.mockClear();
  api.get.mockImplementation(answer);
  api.batch.mockImplementation(async (requests: { id: string; path: string }[]) => ({
    results: Object.fromEntries(await Promise.all(requests.map(async ({ id, path }) => [id, await answer(path).then((body) => ({ status: 200, body }), (err) => ({ status: 500, body: { error: err.message } }))]))),
  }));
  // The frame puts the step in the address without a refresh.
  ui.setTraceParams.mockImplementation((trace: string, patch: Record<string, string>) => {
    if (inAddress().trace_id !== trace) return false;
    at({ params: Object.fromEntries(Object.entries({ ...inAddress(), ...patch }).filter(([, v]) => v)) });
    return true;
  });
});
afterEach(() => { vi.useRealTimers(); });

test('the totals of a trace, its rows and the details of one', async () => {
  const child: any = node('child', { parent_span_id: 'root', op_name: 'execute_tool', tool_name: 'search_code', status: 'error', duration_ms: 45, tool_args_json: '{"q":"x"}', error_message: BAD }, { children: [] });
  const root = node('root', { model: 'gpt-5.4', duration_ms: 200, start_ns: 0, cost_usd: 0.5, cost_source: 'estimated' }, { children: [child] });
  child.children.push(root); // a circle
  await open([root], {}, { span_count: 2, start_ns: 0, end_ns: 2e8, duration_ms: 200, input_tokens: 1000, output_tokens: 500, cost_usd: 0.5, cost_estimated: true, error_count: 1, has_cycles: true });
  expect(asked('/api/traces/t')).toEqual([TREE]);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(0, null, undefined);
  expect($('.waterfall-summary').textContent).toBe('2 spans200ms1.0k in / 500 out~$0.5001 errorscycle-safe prunedFirst errorSlowest stepCostliest');
  expect($$('.waterfall-row').map((r) => [r.dataset.spanId, r.getAttribute('aria-level'), r.getAttribute('aria-expanded'), r.tabIndex])).toEqual([['root', '1', 'true', 0], ['child', '2', null, -1]]);
  expect(texts('.waterfall-op')).toEqual(['chat', 'execute_tool:search_code']);
  expect($('.waterfall-hint')).toBeTruthy();
  await press(row('child')!);
  expect(details()).toMatch(/Span Inspector · execute_tool.*Parent Spanroot.*Toolsearch_code.*Statuserror.*Duration45ms.*Error Message<img src=x>.*Tool Arguments{\s+"q": "x"/s);
  expect($$('img, script')).toEqual([]);
  expect(inAddress().span_id).toBe('child');
  await press(button('Costliest'));
  expect([selected(), details().match(/Cost \(estimate\)~\$0\.500/)?.length]).toEqual([['root'], 1]);
  await show();
  await show();
  expect(asked('/api/traces/t')).toEqual([TREE]);
  await press(button('Back to traces'));
  expect(ui.navigate).toHaveBeenLastCalledWith('telemetry', { subview: 'traces', params: {} });
});

test('an unknown trace, one without steps, and tracing that is off', async () => {
  await show({ [TREE]: new Error('trace not found') }, { params: { trace_id: 't' } });
  expect($('.waterfall-panel .error-detail').textContent).toBe('trace not found');
  server[TREE] = { roots: [] };
  await press(button('Retry'));
  expect($('.waterfall-panel .empty-title').textContent).toBe('No spans found in this trace');
  await show({ '&limit=50': { enabled: false } });
  expect($('.waterfall-panel')).toBe(null);
  expect($$('.empty-title').filter(shown).map((e) => e.textContent)).toEqual(['OpenTelemetry trace storage is not enabled on this daemon']);
});

test('a trace stays while its list fails, and the list is as it was after it', async () => {
  await show({ '&limit=50': { traces: [{ trace_id: 't', root_op_name: 'chat' }] } }, { params: {} });
  const list = $('.traces-table');
  await open([node('a')]);
  expect([shown(list), $$('.waterfall-row').length]).toEqual([false, 1]);
  await show({ '&limit=50': new Error('busy') });
  expect([$$('.waterfall-row').length, $$('.error-state, .skeleton-stack').filter(shown).length]).toEqual([1, 0]);
  await show({ '&limit=50': { traces: [{ trace_id: 't', root_op_name: 'chat' }] } }, { params: {} });
  expect([$('.waterfall-panel'), $('.traces-table') === list && shown(list)]).toEqual([null, true]);
});

test('Back between steps asks for nothing, also while the trace loads', async () => {
  const slow = later();
  await show({ [TREE]: () => slow.promise }, { params: { trace_id: 't', span_id: 'b' } });
  go({ span_id: 'a' });
  slow.done({ roots: [node('a'), node('b')] });
  await tick();
  expect(selected()).toEqual(['a']);
  const before = api.get.mock.calls.length;
  go({ span_id: 'b' });
  expect(selected()).toEqual(['b']);
  go({});
  expect(selected()).toEqual([]);
  expect(api.get.mock.calls.length).toBe(before);
});

test('an answer and another address that come together: the address wins', async () => {
  const slow = later();
  await show({ [TREE]: () => slow.promise }, { params: { trace_id: 't', span_id: 'b' } });
  await show({}, { subview: 'calls' });
  slow.done({ roots: [node('a'), node('b')] }); // it is drawn when the trace is shown again
  await tick();
  await show({}, { params: { trace_id: 't', span_id: 'a' } });
  expect(selected()).toEqual(['a']);
});

test('the same for the tab: a step of the conversation is put on the page', async () => {
  const slow = later();
  await show({ [TREE]: () => slow.promise }, { params: { trace_id: 't', span_id: 's1' } });
  await show({}, { subview: 'calls' });
  slow.done({ roots: talk(60).map((s) => ({ ...s, has_payload: false })) });
  await tick();
  await show({}, { params: { trace_id: 't', span_id: 's45', tab: 'transcript' } });
  expect([Boolean(step('s45')), $('.step-selected').dataset.step]).toEqual([true, 's45']);
});

test('a held key at the end of the list, a click and leaving the trace end a move', async () => {
  await open(['a', 'b', 'c'].map((id) => node(id)), { span_id: 'b' });
  const written = () => ui.setTraceParams.mock.calls.length;
  row('b')!.focus();
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  const down = (repeat = false) => document.activeElement!.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true, cancelable: true, repeat }));
  const later1 = (ms: number) => vi.advanceTimersByTimeAsync(ms);
  down();
  await later1(1000);
  down(true); // still held, and there is nothing below
  await later1(1000);
  expect([selected(), inAddress().span_id]).toEqual([['c'], 'b']);
  await later1(600); // the release was missed
  expect(inAddress().span_id).toBe('c');

  row('b')!.focus();
  down();
  await later1(10);
  row('a')!.click();
  const after = written();
  await later1(2000);
  expect([selected(), inAddress().span_id, written()]).toEqual([['a'], 'a', after]);

  row('a')!.focus();
  down();
  await later1(10);
  void page.refresh(at({ params: { trace_id: 'other' } }));
  await later1(2000);
  expect(written()).toBe(after);
});

test('the chosen row comes to the middle, and a move by key scrolls just enough', async () => {
  await open(Array.from({ length: 100 }, (_, i) => node(`r${i}`, i === 50 ? { duration_ms: 900 } : {})));
  const top = () => $('.waterfall-list').scrollTop;
  await press(button('Slowest step'));
  expect([selected(), top()]).toEqual([['r50'], 1531]); // 50 rows of 36, less half of what else fits
  row('r50')!.focus();
  for (let i = 0; i < 7; i += 1) await key('ArrowDown');
  expect(top()).toBe(1531);
  await key('ArrowDown');
  expect([selected(), top()]).toEqual([['r58'], 1550]);
  for (let i = 0; i < 14; i += 1) await key('ArrowUp');
  expect(top()).toBe(1550);
  await key('ArrowUp');
  expect([selected(), top()]).toEqual([['r43'], 1548]);
  await press(row('r45')!); // it is in sight already
  expect(top()).toBe(1548);
});

test('a taller window shows more rows, and an opened trace starts at its top', async () => {
  let grow: (() => void) | undefined;
  vi.stubGlobal('ResizeObserver', class { constructor(readonly told: () => void) {} observe() { grow = this.told; } disconnect() {} });
  const rect = vi.spyOn(Element.prototype, 'getBoundingClientRect').mockReturnValue({ top: -100 } as DOMRect);
  await open(Array.from({ length: 200 }, (_, i) => node(`r${i}`)));
  rect.mockRestore();
  expect(went().some((name) => name.includes('waterfall-panel'))).toBe(true);
  const before = $$('.waterfall-row').length;
  Object.defineProperty($('.waterfall-list'), 'clientHeight', { value: 1800 });
  await vi.waitFor(() => grow!()); // once, as soon as the page listens
  await vi.waitFor(() => expect($$('.waterfall-row').length).toBeGreaterThan(before + 20));
  vi.unstubAllGlobals();
});

test('keys move, and only where they stop is loaded and put in the address', async () => {
  await open(['a', 'b', 'c'].map((id) => node(id, {}, { has_payload: true })), { span_id: 'a' });
  row('a')!.focus();
  const before = steps().length;
  expect(await key('ArrowDown')).toBe(true);
  expect(await key('ArrowDown')).toBe(true);
  expect([selected(), document.activeElement === row('c'), details().includes('Loading span details…')]).toEqual([['c'], true, true]);
  expect(await key('ArrowDown')).toBe(true); // nowhere to go, but the page must not scroll
  expect(await key('x')).toBe(false);
  expect(await key('ArrowUp', undefined, 'keydown', { altKey: true })).toBe(false);
  await show(); // a refresh leaves the move alone
  expect([selected(), inAddress().span_id, steps().length]).toEqual([['c'], 'a', before]);
  await wait(260);
  expect(inAddress().span_id).toBe('a'); // a held key can still repeat
  await key('ArrowDown', undefined, 'keyup');
  await wait(260);
  expect([inAddress().span_id, steps().slice(before)]).toEqual(['c', ['c']]);

  await key('ArrowUp');
  go({ span_id: 'a' }); // Back during a move wins
  await key('ArrowUp', undefined, 'keyup');
  await wait(260);
  expect([selected(), inAddress().span_id]).toEqual([['a'], 'a']);

  row('a')!.focus();
  await key('ArrowDown');
  await press(button('Transcript')); // puts b in the address
  await press(button('Timeline'));
  row('b')!.focus();
  await key('ArrowDown');
  await show();
  expect([inAddress().span_id, selected()]).toEqual(['b', ['c']]);
});

test('texts load for the chosen step, late ones are ignored, and errors can be tried again', async () => {
  const waiting: Record<string, ReturnType<typeof later>> = {};
  for (const id of ['a', 'b']) server[`/spans/${id}`] = () => (waiting[id] = later()).promise;
  await open([node('a', {}, { has_payload: true }), node('b', {}, { has_payload: true }), node('bare')]);
  expect(steps()).toEqual([]);
  await press(row('a')!);
  await press(row('b')!);
  waiting.a.done({ span: { output_text: 'late text' } });
  await tick();
  expect(details()).not.toContain('late text');
  waiting.b.done({ span: { output_text: 'text of b' } });
  await tick();
  expect(details()).toContain('text of b');
  await press(row('bare')!);
  expect(details()).toContain('No payload fields');
  await press(row('b')!);
  expect([details().includes('text of b'), steps()]).toEqual([true, ['a', 'b']]);
  await press(row('a')!);
  waiting.a.fail(new Error('step failed'));
  await tick();
  expect($('.span-inspector .error-detail').textContent).toBe('step failed');
  await press(button('Retry'));
  waiting.a.done({ span: { output_text: 'text of a' } });
  await tick();
  expect([details().includes('text of a'), steps()]).toEqual([true, ['a', 'b', 'a', 'a']]);
});

test('a row can stand for two events, and a link to either finds it', async () => {
  server['/spans/late'] = { span: { span_id: 'late', duration_ms: 0, output_text: 'end text' } };
  server['/spans/early'] = { span: { span_id: 'early', attributes_json: '{"hook":"start text"}' } };
  await open([node('late', { duration_ms: 2000 }, { label: 'Stop', decision: 'accept', has_payload: true, merged_span_ids: ['early'] })], { span_id: 'early' });
  expect(selected()).toEqual(['late']);
  go({});
  go({ span_id: 'early' });
  await tick();
  expect(selected()).toEqual(['late']);
  expect(details()).toMatch(/· Stop.*Permissionaccept.*Duration2\.00s/);
  expect(details()).toMatch(/end text.*earlier event in this step \(early\).*start text/s);
});

test('10,000 steps are few rows, and find, collapse and keys still reach the others', async () => {
  const roots = Array.from({ length: 1000 }, (_, i) => node(`p${i}`, { duration_ms: 90 }, {
    children: Array.from({ length: 9 }, (__, j) => node(`p${i}c${j}`, { op_name: 'execute_tool', status: i === 900 && j === 4 ? 'error' : 'ok' })),
  }));
  await open(roots);
  const drawn = () => $$('.waterfall-row').length;
  expect(drawn()).toBeGreaterThan(10);
  expect(drawn()).toBeLessThan(150);
  expect([row('p900c4'), ['level', 'posinset', 'setsize'].map((n) => row('p0c3')!.getAttribute(`aria-${n}`))]).toEqual([undefined, ['2', '4', '9']]);
  await press(button('Collapse all'));
  expect([row('p0c3'), row('p0')!.getAttribute('aria-expanded'), row('p0')!.textContent!.includes('+9')]).toEqual([undefined, 'false', true]);
  await find('error');
  expect($('.trace-find-count').textContent).toBe('1 match');
  await key('Enter', $('.trace-find'));
  expect([selected(), $('.trace-find-count').textContent, drawn() < 150]).toEqual([['p900c4'], '1 of 1', true]);
  expect(row('p900c4')!.className).toContain('is-match');
  await find('nothing like it');
  expect($('.trace-find-count').textContent).toBe('No matches');

  await press(row('p900')!.querySelector('[data-toggle-span]')!);
  expect([row('p900')!.getAttribute('aria-expanded'), row('p900c4')]).toEqual(['false', undefined]);
  row('p900')!.focus(); // the chosen row is hidden, so keys act on the one with the focus
  await key('ArrowRight');
  expect(row('p900')!.getAttribute('aria-expanded')).toBe('true');
  await key('ArrowUp');
  expect([selected(), document.activeElement === row('p899'), inAddress().span_id]).toEqual([['p899'], true, 'p900c4']);
  $('.waterfall-list').scrollTop = 0;
  $('.waterfall-list').dispatchEvent(new Event('scroll'));
  await wait(40);
  expect([Boolean(row('p5')), document.activeElement === row('p899'), row('p899')!.tabIndex]).toEqual([true, true, 0]);
  row('p5')!.focus(); // not the chosen one, but the next key starts from it
  $('.waterfall-list').scrollTop = 20_000;
  $('.waterfall-list').dispatchEvent(new Event('scroll'));
  await wait(40);
  expect([document.activeElement === row('p5'), row('p6'), row('p899')!.tabIndex]).toEqual([true, undefined, 0]);
  await press(button('Transcript')); // the address gets the step that the keys had reached
  expect(inAddress()).toEqual({ trace_id: 't', span_id: 'p899', tab: 'transcript' });
  await press(button('Timeline'));
  await press(button('Expand all'));
  expect($<HTMLInputElement>('.trace-find').value).toBe('nothing like it');
});

test('Enter goes to the next match and Shift and Enter to the one before', async () => {
  await open(['a', 'b', 'c'].map((id) => node(id)));
  await find('chat');
  const at = async (more = {}) => { await key('Enter', $('.trace-find'), 'keydown', more); return selected()[0]; };
  expect([await at(), await at(), await at({ shiftKey: true }), await at({ shiftKey: true })]).toEqual(['a', 'b', 'a', 'c']);
  await press($('[aria-label="Next match"]'));
  expect([selected(), $('.trace-find-count').textContent]).toEqual([['a'], '1 of 3']);
  await press($('[aria-label="Previous match"]'));
  expect(selected()).toEqual(['c']);
});

test('the details of the last 20 steps are kept, and a trace is not read again after another tab', async () => {
  const ids = Array.from({ length: 21 }, (_, i) => `k${i}`);
  for (const id of ids) server[`/spans/${id}`] = { span: { span_id: id } };
  await open(ids.map((id) => node(id, {}, { has_payload: true })));
  await find('chat');
  for (const id of ids) await press(row(id)!);
  await press(row('k20')!);
  await press(row('k1')!);
  expect(steps()).toEqual(ids);
  await press(row('k0')!);
  expect(steps()).toEqual([...ids, 'k0']);
  await show({}, { subview: 'calls' });
  expect(row('k0')).toBe(undefined);
  await show();
  expect([selected(), $<HTMLInputElement>('.trace-find').value, asked('?payloads=0')]).toEqual([['k0'], 'chat', [TREE]]);
});

test('on a narrow page a chosen step brings its details into view', async () => {
  await open([node('a'), node('b')]);
  const seen = () => (Element.prototype.scrollIntoView as any).mock.contexts.filter((el: HTMLElement) => el.matches('.span-inspector')).length;
  const rect = vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function below(this: Element) {
    return { left: 0, right: 300, top: this.matches('.span-inspector') ? 2000 : 0, bottom: this.matches('.span-inspector') ? 2400 : 400 } as DOMRect;
  });
  await press(row('b')!);
  expect(seen()).toBe(1);
  row('b')!.focus();
  await key('ArrowUp'); // would pull the page away from the list
  expect([selected(), seen()]).toEqual([['a'], 1]);
  await key('ArrowUp', undefined, 'keyup');
  await wait(260);
  go({ span_id: 'b' }); // Back: now, and once the browser has put back the scroll position
  expect(seen()).toBe(2);
  await twoFrames();
  expect(seen()).toBe(3);
  go({ span_id: 'a' });
  go({ span_id: 'b' }); // two at once, and only the last one again
  await twoFrames();
  expect(seen()).toBe(6);
  rect.mockRestore();
});

test('zoom to a step and back', async () => {
  await open([node('a', { start_ns: 0, duration_ms: 1000 }), node('b', { start_ns: 9e8, duration_ms: 100 })], {}, { start_ns: 0, end_ns: 1e9 });
  expect($$('.waterfall-bar').length).toBe(2);
  await press(row('b')!);
  await press(button('Zoom to span'));
  expect($('.waterfall-ruler').textContent).toMatch(/^Zoomed, from 900ms0.*100ms$/);
  button('Reset zoom').focus();
  await press(button('Reset zoom'));
  expect([$('.waterfall-ruler').textContent!.startsWith('Zoomed'), document.activeElement]).toEqual([false, button('Zoom to span')]);
});

const talk = (n: number, more = {}) => Array.from({ length: n }, (_, i) => node(`s${i}`, { start_ns: i + 1, ...more }, { has_payload: true }));

test('a conversation: what was said, by whom, and what a step leaves out', async () => {
  const text = (id: string, span: object) => { server[`/spans/${id}`] = { span }; };
  text('user', { input_text: `**Fix** ${BAD} [a](javascript:x) https://treedb.ai` });
  text('reply', { input_text: 'the whole prompt', output_text: 'A reply', tool_args_json: 'claude_code.api_request' });
  text('tool', { tool_args_json: '{"cmd":"ls\\n-la","n":2}', tool_result_text: 'x'.repeat(7000) });
  await open([
    node('user', { op_name: 'user_input', start_ns: 1 }, { has_payload: true }),
    node('reply', { model: 'gpt-5.4', start_ns: 2, input_tokens: 1500, output_tokens: 20, cost_usd: 0.5, status: 'error' }, { has_payload: true }),
    node('tool', { op_name: 'execute_tool', tool_name: 'Bash', start_ns: 3 }, { has_payload: true, decision: 'accept', children: [node('inner', { start_ns: 4, client: 'claude-code' })] }),
    node('internal', { op_name: 'fs.read_file' }),
  ], { tab: 'transcript' });
  await wait(80);
  expect(texts('.step-head strong')).toEqual(['User', 'Agent · gpt-5.4', 'Tool · Bash']);
  expect($('.waterfall-summary + .subtab-bar + .transcript-pane .waterfall-summary').textContent).toBe('Steps 1–3 of 31 client event is only in the timeline.');
  expect([step('user')!.querySelector('strong + *') !== null, $$('.rich-text strong').map((b) => b.textContent), $$('.rich-text a').map((a) => a.getAttribute('href'))]).toEqual([true, ['Fix'], ['https://treedb.ai/']]);
  expect($$('img, script')).toEqual([]);
  expect(step('reply')!.textContent).toMatch(/error1\.5k in · 20 out · 5ms · \$0\.500/);
  expect(step('reply')!.textContent).not.toMatch(/the whole prompt|claude_code/);
  await press(button('Show the prompt sent to the model'));
  expect(step('reply')!.textContent).toMatch(/the whole prompt.*A reply/);
  expect([...step('tool')!.querySelectorAll('dt, dd')].map((d) => d.textContent)).toEqual(['cmd', 'ls\n-la', 'n', '2']);
  expect(step('tool')!.textContent).toMatch(/permission: accept/);
  await press(button('Show all 7,000 characters'));
  expect(step('tool')!.textContent).toContain('x'.repeat(7000));
  await press(button('Show 1 step inside this call'));
  expect(step('inner')!.textContent).toContain('Claude Code did not send this reply.');

  const act = (id: string, name: string) => press([...step(id)!.querySelectorAll('button')].find((b) => b.textContent === name)!);
  await act('tool', 'Copy text');
  expect(copied).toHaveBeenLastCalledWith(`Arguments:\n{\n  "cmd": "ls\\n-la",\n  "n": 2\n}\n\nResult:\n${'x'.repeat(7000)}`);
  await act('tool', 'Copy link');
  expect(copied.mock.calls.at(-1)![0]).toMatch(/\?tab=transcript&span_id=tool$/);
  expect(ui.emitToast).toHaveBeenLastCalledWith('Copied a link to this step', 'ok');
  await act('reply', 'Details');
  expect([selected(), inAddress()]).toEqual([['reply'], { trace_id: 't', span_id: 'reply' }]);
  expect($$('.transcript-pane').filter(shown)).toEqual([]);
});

test('a step that the conversation leaves out opens on the timeline', async () => {
  await open([node('reply'), node('internal', { op_name: 'fs.read_file', duration_ms: 900 })], { tab: 'transcript' });
  await press(button('Slowest step'));
  expect([inAddress(), details().includes('fs.read_file')]).toEqual([{ trace_id: 't', span_id: 'internal' }, true]);
  await press(button('Transcript'));
  expect($$('.transcript-pane').filter(shown).length).toBe(1);
  go({ span_id: 'reply' }); // Back also changes the tab
  expect([selected(), shown($('.transcript-pane'))]).toEqual([['reply'], false]);
});

test('texts of a conversation load five at a time, for the steps on the page', async () => {
  const waiting: ReturnType<typeof later>[] = [];
  for (let i = 0; i < 50; i += 1) server[`/spans/s${i}`] = () => { const one = later(); waiting.push(one); return one.promise; };
  await open(talk(50), { tab: 'transcript' });
  expect(steps()).toEqual(['s0', 's1', 's2', 's3', 's4']);
  waiting[0].done({ span: { output_text: 'first text' } });
  waiting[1].fail(new Error('no text'));
  await tick();
  expect(steps().length).toBe(7);
  await wait(80);
  expect(step('s0')!.textContent).toContain('first text');
  expect(step('s1')!.textContent).toContain('no text');
  await press(button('Timeline'));
  waiting[2].done({ span: {} });
  await tick();
  expect(steps().length).toBe(7); // nothing more while it is not shown
  await press(button('Transcript'));
  expect(steps().length).toBe(8);
  for (let i = 3; i < waiting.length; i += 1) { waiting[i].done({ span: {} }); await tick(); }
  await wait(80);
  expect(new Set(steps()).size).toBe(20);
  await press(button('Retry'));
  expect(steps().at(-1)).toBe('s1');
});

test('Back goes to a step again after the browser has put back the old scroll position', async () => {
  await open(talk(60).map((s) => ({ ...s, has_payload: false })), { tab: 'transcript', span_id: 's8' });
  await press(button('Show earlier'));
  go({ tab: 'transcript', span_id: 's59' });
  await twoFrames();
  const times = (id: string) => went().filter((name) => name === id).length;
  const before = times('s8');
  go({ tab: 'transcript', span_id: 's8' }); // its steps have to be put on the page
  expect(times('s8')).toBe(before + 1);
  await twoFrames();
  expect(times('s8')).toBe(before + 2);
  go({ tab: 'transcript', span_id: 's9' }); // it is there, so the reader finds the page as it was
  await twoFrames();
  expect(times('s9')).toBe(1);
  go({ tab: 'transcript', span_id: 's40' });
  go({ tab: 'transcript', span_id: 's8' }); // only the last one counts
  await twoFrames();
  expect(times('s40')).toBe(1);

  await press(button('Slowest step')); // nothing is put back after a click
  await twoFrames();
  const slowest = selected()[0] || $('.step-selected').dataset.step!;
  expect(times(slowest)).toBe(1);
});

test('the focus stays near a button that goes away', async () => {
  const text = { span: { output_text: 'x'.repeat(7000) } };
  for (let i = 0; i < 60; i += 1) server[`/spans/s${i}`] = i === 1 ? new Error('no text') : text;
  await open(talk(60, { duration_ms: 5 }), { tab: 'transcript' });
  await wait(80);
  const use = async (what: HTMLElement) => { what.focus(); await press(what); return focused(); };
  const inStep = (id: string, name: string) => [...step(id)!.querySelectorAll('button')].find((b) => b.textContent!.startsWith(name))!;
  expect(await use(inStep('s0', 'Show all'))).toEqual(['s0', 'Copy text']);
  expect(await use(inStep('s1', 'Retry'))).toEqual(['s1', 'Copy link']);
  expect(await use(button('Latest'))).toEqual(['', 'First']);
  expect(await use(button('First'))).toEqual(['', 'Latest']);
  expect(await use(inStep('s2', 'Details'))).toEqual(['', 'Zoom to span']);
  expect(selected()).toEqual(['s2']);
  go({ tab: 'transcript', span_id: 's2' }); // Back
  expect(focused()).toEqual(['', 'Latest']);
  document.querySelector<HTMLElement>('#elsewhere')!.focus();
  await press(button('Latest'));
  expect(document.activeElement!.id).toBe('elsewhere'); // nobody was in the page

  await press(button('Timeline'));
  await press(row('s1')!);
  expect(await use(button('Retry'))).toEqual(['', 's1']);
});

test('never more than 200 steps, however many calls are opened', async () => {
  const calls = Array.from({ length: 15 }, (_, i) => node(`c${i}`, { op_name: 'execute_tool', start_ns: i * 1000 }, {
    children: Array.from({ length: 70 }, (__, j) => node(`c${i}x${j}`, { start_ns: i * 1000 + j + 1 })),
  }));
  await open(calls, { tab: 'transcript' });
  const count = () => $$('[data-step]').length;
  const toggle = (i: number) => step(`c${i}`)!.querySelector<HTMLElement>('.step-inner button')!;
  for (let i = 0; i < 9; i += 1) await press(toggle(i));
  expect(count()).toBe(195);
  await press(toggle(9));
  expect([count(), toggle(0).textContent, Boolean(step('c9x0'))]).toEqual([195, 'Show 70 steps inside this call', true]);
  const more = () => [...step('c9')!.querySelectorAll<HTMLElement>('.step-inner button')].find((b) => b.textContent === 'Show more')!;
  await press(more());
  expect([count() <= 200, Boolean(step('c9x25')), step('c1x0')]).toEqual([true, true, undefined]);
  go({ tab: 'transcript', span_id: 'c12x3' });
  expect([count() <= 200, Boolean(step('c12x3'))]).toEqual([true, true]);
});

test('the steps of a long conversation come part by part', async () => {
  await open(talk(250).map((s) => ({ ...s, has_payload: false })), { tab: 'transcript' });
  const range = () => $('.transcript-pane [role="status"]').textContent;
  expect([range(), $$('[data-step]').length]).toEqual(['Steps 1–20 of 250', 20]);
  await press(button('Show more'));
  expect(range()).toBe('Steps 1–40 of 250');
  await press(button('Latest'));
  expect([range(), button('Show more')]).toEqual(['Steps 231–250 of 250', undefined]);
  await press(button('Show earlier'));
  expect([range(), $('.transcript').getAttribute('start')]).toEqual(['Steps 211–250 of 250', '211']);
  go({ tab: 'transcript', span_id: 's100' });
  expect([range(), step('s100')!.className]).toEqual(['Steps 101–120 of 250', 'step step-agent step-selected']);
  expect((Element.prototype.scrollIntoView as any).mock.contexts.at(-1)).toBe(step('s100'));
  await press(button('First'));
  expect(range()).toBe('Steps 1–20 of 250');
});

test('the texts of the last 400 steps are kept', async () => {
  for (let i = 0; i < 460; i += 1) server[`/spans/s${i}`] = { span: { span_id: `s${i}` } };
  await open(talk(460), { tab: 'transcript' });
  for (let i = 0; i < 460; i += 20) { go({ tab: 'transcript', span_id: `s${i}` }); await wait(10); }
  expect(steps().length).toBe(460);
  go({ tab: 'transcript', span_id: 's440' });
  await wait(10);
  expect(steps().length).toBe(460);
  go({ tab: 'transcript', span_id: 's0' });
  await wait(10);
  expect(steps().slice(460)).toEqual(Array.from({ length: 20 }, (_, i) => `s${i}`));
});

test('a link to a step inside a tool call opens the call at that step', async () => {
  const call = node('tool', { op_name: 'execute_tool' }, { children: Array.from({ length: 70 }, (_, i) => node(`in${i}`, { start_ns: i + 2 })) });
  await open([call], { tab: 'transcript', span_id: 'in30' });
  expect([Boolean(step('in30')), step('in29'), texts('.step-inner [role="status"]')]).toEqual([true, undefined, ['Steps 31–50 of 70']]);
  await press([...step('tool')!.querySelectorAll<HTMLElement>('.step-inner button')].find((b) => b.textContent === 'Show more')!);
  expect(texts('.step-inner [role="status"]')).toEqual(['Steps 31–70 of 70']);
  await press(button('Hide 70 steps inside this call'));
  expect($$('[data-step]').length).toBe(1);
});

test('text that comes above the reader does not move the page', async () => {
  const slow = later();
  for (const id of ['s0', 's1', 's2']) server[`/spans/${id}`] = id === 's0' ? () => slow.promise : { span: {} };
  await open(talk(3), { tab: 'transcript' });
  await wait(80);
  const by = vi.spyOn(window, 'scrollBy').mockImplementation(() => {});
  const rect = vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function top(this: Element) {
    const at = Number((this as HTMLElement).dataset.step?.slice(1) || 0);
    return { top: at === 0 ? -50 : at * 100 + (step('s0')!.textContent!.includes('long text') ? 70 : 0) } as DOMRect;
  });
  slow.done({ span: { output_text: 'long text' } });
  await wait(80);
  expect(by.mock.calls).toEqual([[0, 70]]);
  rect.mockRestore();
  by.mockRestore();
});

test('a trace without a conversation says so', async () => {
  await open([node('internal', { op_name: 'fs.read_file' })], { tab: 'transcript' });
  expect($('.empty-title').textContent).toBe('No prompts, replies or tool calls in this trace');
});
