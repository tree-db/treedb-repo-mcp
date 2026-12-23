import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import page from '../src/pages/issues';
import type { Frame } from '../src/shared/page';

const DAY = 86_400_000;
const end = Date.UTC(2026, 11, 8, 1);
const steps = [2, 1, 0].map((n) => new Date(Date.UTC(2026, 11, 8) - n * DAY).toISOString());
const names = (...top: [string, number][]) => ({ total: top.length, top: top.map(([name, count]) => ({ name, count })) });
const issue = (fingerprint: string, more = {}) => ({
  fingerprint, error_type: `type ${fingerprint}`, error_types: ['a'], count: 3, state: 'open', trend: [1, 0, 2],
  first_seen: steps[0], last_seen: steps[2], sample_trace_id: 't1', sample_message: `text of ${fingerprint}`,
  agents: names(['ann', 2], ['', 1]), repos: names(['org/repo', 3]), clients: names(), ...more,
});
const counted = { enabled: true, step: 'day', steps, covered_from: steps[0], covered_to: new Date(end).toISOString(), complete: true, first_seen_complete: true, grouped_by: 'message', can_resolve: true, other: 0 };
const list = (issues: object[], more = {}) => ({ ...counted, total: issues.length, offset: 0, counts: { open: issues.length }, issues, ...more });
const detail = (one: object, more = {}) => ({ ...counted, issue: one, samples: [{ trace_id: 't1', seen: steps[2], message: 'hello' }], ...more });

let frame: Frame;
let get: ReturnType<typeof vi.fn>;
let post: ReturnType<typeof vi.fn>;
let log: ReturnType<typeof vi.spyOn>; // React reports mistakes there, such as two rows with the same key
const root = () => frame.root;
const at = (params: Record<string, string> = {}) => { frame = { ...frame, state: { ...frame.state, params } }; return frame; };
const show = async (params: Record<string, string>, answer: unknown) => { get.mockResolvedValueOnce(answer); await page.refresh(at(params)); };
const $ = (css: string) => root().querySelector<HTMLElement>(css)!;
const button = (name: string) => [...root().querySelectorAll('button')].find((b) => b.textContent === name)!;
const later = () => { let done!: (v: unknown) => void; const promise = new Promise((r) => { done = r; }); return { promise, done }; };
const tick = () => new Promise((r) => setTimeout(r));

beforeEach(() => {
  log = vi.spyOn(console, 'error');
  document.body.innerHTML = '<a id="elsewhere" href="#x">x</a><main></main>';
  get = vi.fn();
  post = vi.fn();
  frame = {
    root: document.querySelector('main')!,
    state: { repo: 'org/repo', window: '7d', params: {} },
    api: { get, post },
    ui: { navigate: vi.fn(), refresh: vi.fn(), emitToast: vi.fn() },
  } as unknown as Frame;
  page.mount(frame);
});
afterEach(() => {
  page.unmount();
  const reported = log.mock.calls;
  log.mockRestore();
  expect(reported).toEqual([]);
});

test('the list shows each error, and its links keep the filter, project and window', async () => {
  expect($('.skeleton-stack')).toBeTruthy();
  await show({ state: 'all' }, list([issue('f1'), issue('f2', { state: 'new' })]));
  expect(get.mock.calls[0][0]).toBe('/api/issues?window=7d&step=day&repo=org%2Frepo&limit=50&offset=0');
  expect($('.issue-table tbody tr').textContent).toMatch(/^type f1text of f1Open3.*2 agents, 1 repo/);
  expect($('.issue-name').getAttribute('href')).toBe('?view=issues&state=all&issue=f1&repo=org%2Frepo&window=7d');
  expect($('[data-filter="open"]').textContent).toBe('Open 2');
  expect($('[data-filter="all"]').getAttribute('aria-pressed')).toBe('true');
  expect($('.issue-spark').getAttribute('aria-label')).toBe('Errors by day, highest 2');
  expect($('.issue-note').hidden).toBe(true);
  $('.issue-name').click();
  expect(frame.ui.navigate).toHaveBeenLastCalledWith('issues', expect.objectContaining({ params: { state: 'all', issue: 'f1' } }));
  $('[data-filter="new"]').click();
  expect(frame.ui.navigate).toHaveBeenLastCalledWith('issues', { params: { state: 'new' } });
});

test('text of errors is text, not HTML', async () => {
  await show({}, list([issue('f1', { error_type: '<img src=x>', sample_message: '<b>x</b>' })]));
  expect(root().querySelector('img, b')).toBeNull();
  expect($('.issue-name').textContent).toBe('<img src=x>');
});

test('a refresh changes the numbers and leaves the focus and the table alone', async () => {
  await show({}, list([issue('f1'), issue('f2')]));
  const link = $('[data-row="f2"] a');
  link.focus();
  await show({}, list([issue('f3'), issue('f2', { count: 1234 }), issue('f1')], { complete: false, covered_from: steps[1] }));
  expect(document.activeElement).toBe(link);
  expect($('[data-row="f2"] .num').textContent).toBe('1,234+');
  expect($('.issue-note').textContent).toMatch(/can be higher/);
});

test('when a refresh removes what has the focus, the focus stays close', async () => {
  await show({}, list([issue('f1'), issue('f2')]));
  $('[data-row="f2"] a').focus();
  await show({}, list([issue('f1')]));
  expect(document.activeElement).toBe($('[aria-label="Errors"]'));
  await show({}, list([]));
  expect(document.activeElement).toBe(root().firstElementChild);

  await show({ issue: 'f1' }, detail(issue('f1')));
  $('.issue-samples a').focus();
  await show({ issue: 'f1' }, detail(issue('f1'), { samples: [{ trace_id: 't2', seen: steps[2] }] }));
  expect(document.activeElement).toBe($('[aria-label="Traces"]'));

  document.getElementById('elsewhere')!.focus();
  await show({ issue: 'f1' }, detail(issue('f1'), { samples: [] }));
  expect(document.activeElement!.id).toBe('elsewhere');
});

test('opening an error moves the focus to it, and closing it moves it back', async () => {
  await show({}, list([issue('f1'), issue('f2')]));
  $('[data-row="f2"] a').focus();
  await show({ issue: 'f2' }, detail(issue('f2')));
  expect(document.activeElement).toBe($('h2'));
  expect($('h2').textContent).toBe('type f2');
  expect($('.issue-table')).toBeNull();
  await show({}, list([issue('f1'), issue('f2')]));
  expect(document.activeElement).toBe($('[data-row="f2"] a'));

  document.getElementById('elsewhere')!.focus();
  await show({ issue: 'f1' }, detail(issue('f1')));
  expect(document.activeElement!.id).toBe('elsewhere');
});

test('the page itself counts as inside, for example after a click on plain text or a retry', async () => {
  root().tabIndex = -1;
  await show({ issue: 'f1' }, detail(issue('f1')));
  root().focus();
  await show({}, list([issue('f1')]));
  expect(document.activeElement).toBe($('[data-row="f1"] a'));

  get.mockRejectedValueOnce(new Error('down'));
  await page.refresh(at({ issue: 'f1' }));
  button('Retry').focus();
  await show({ issue: 'f1' }, detail(issue('f1')));
  expect(root().contains(document.activeElement)).toBe(true);
  await show({}, list([issue('f1')]));
  expect(document.activeElement).toBe($('[data-row="f1"] a'));
});

test('names that differ only in case are different names', async () => {
  const agents = (...top: [string, number][]) => show({ issue: 'f1' }, detail(issue('f1', { agents: names(...top) })));
  const shown = () => [...root().querySelectorAll('[aria-label="Agents"] tbody tr')].map((tr) => tr.textContent);
  await agents(['Ann', 5], ['ann', 4]);
  expect(shown()).toEqual(['Ann5', 'ann4']);
  await agents(['bob', 9]);
  expect(shown()).toEqual(['bob9']);
});

test('closing an error that the list no longer has moves the focus to the filter', async () => {
  await show({ issue: 'f9', state: 'new' }, detail(issue('f9')));
  await show({ state: 'new' }, list([]));
  expect(document.activeElement).toBe($('[data-filter="new"]'));
  expect($('.empty-title').textContent).toBe('No new errors in this period');
});

test('what is shown is marked until the wanted page is there, and late answers are ignored', async () => {
  await show({}, list([issue('f1')]));
  const [slow, fast] = [later(), later()];
  get.mockReturnValueOnce(slow.promise).mockReturnValueOnce(fast.promise);
  const first = page.refresh(at({ state: 'new' }));
  expect($('[data-filter="new"]').getAttribute('aria-pressed')).toBe('true');
  expect(root().querySelector('.is-stale')).toBeTruthy();
  const second = page.refresh(at({ state: 'all' }));
  fast.done(list([issue('all')]));
  await second;
  expect(root().querySelector('.is-stale')).toBeNull();
  slow.done(list([issue('late')]));
  await first;
  expect($('.issue-name').textContent).toBe('type all');
});

test('a failed refresh keeps the numbers and tells the frame; without numbers it offers a retry', async () => {
  await show({}, list([issue('f1')]));
  get.mockRejectedValueOnce(new Error('down'));
  await expect(page.refresh(frame)).rejects.toThrow('down');
  expect($('.issue-name').textContent).toBe('type f1');

  get.mockRejectedValueOnce(new Error('down'));
  await page.refresh(at({ state: 'new' }));
  expect($('[role="alert"]').textContent).toMatch(/down/);
  button('Retry').click();
  expect(frame.ui.refresh).toHaveBeenCalledOnce();
  await show({ state: 'new' }, list([issue('f2')]));
  expect($('.issue-name').textContent).toBe('type f2');
});

test('a cancelled refresh changes nothing', async () => {
  await show({}, list([issue('f1')]));
  const cancel = new AbortController();
  get.mockImplementationOnce(async () => { cancel.abort(); throw new Error('aborted'); });
  await page.refresh(at({ state: 'new' }), cancel.signal);
  expect(root().querySelector('[role="alert"]')).toBeNull();
});

test('an error that is not in the period says so, also when it was shown before', async () => {
  await show({ issue: 'f1', state: 'all' }, detail(issue('f1')));
  get.mockRejectedValueOnce(Object.assign(new Error('not found'), { status: 404 }));
  await page.refresh(frame);
  expect($('.empty-title').textContent).toBe('This error is not in this period');
  button('All errors').click();
  expect(frame.ui.navigate).toHaveBeenLastCalledWith('issues', { params: { state: 'all' } });
});

test('tracing that is off is explained', async () => {
  await show({}, { enabled: false, issues: [] });
  expect($('.empty-title').textContent).toBe('Tracing is off');
});

test('pages: the buttons stop at the ends, and a list that got shorter goes to its last page', async () => {
  const many = Array.from({ length: 50 }, (_, i) => issue(`f${i}`));
  await show({}, list(many, { total: 60 }));
  expect($('.pagination-bar').textContent).toMatch(/^1 to 50 of 60/);
  button('Previous').click();
  expect(frame.ui.navigate).not.toHaveBeenCalled();
  button('Next').click();
  expect(frame.ui.navigate).toHaveBeenLastCalledWith('issues', { params: { page: '2' } });
  await show({ page: '5' }, list([], { total: 60 }));
  expect(frame.ui.navigate).toHaveBeenLastCalledWith('issues', { params: { page: '2' } });
  expect($('.issue-name').textContent).toBe('type f0');
});

test('an open error shows its facts, traces and names', async () => {
  await show({ issue: 'f1', state: 'all' }, detail(issue('f1', { first_seen_partial: true, error_types: ['a', 'b'], agents: { total: 9, top: [{ name: 'ann', count: 2 }] } })));
  expect($('.def-grid').textContent).toMatch(/or earlier.*Typesa, b/);
  expect($('.issue-back a').getAttribute('href')).toBe('?view=issues&state=all&repo=org%2Frepo&window=7d');
  expect($('.issue-samples a').getAttribute('href')).toBe('?view=telemetry&subview=traces&trace_id=t1&repo=org%2Frepo&window=7d');
  expect($('[aria-label="Agents"] a').getAttribute('href')).toBe('?view=telemetry&subview=traces&agent_id=ann&repo=org%2Frepo&window=7d');
  expect($('section[aria-label="Agents"]').textContent).toMatch(/And 8 more\./);
  expect($('section[aria-label="Repos"] a')).toBeNull();
  await show({ issue: 'f1' }, detail(issue('f1'), { can_resolve: false }));
  expect(button('Resolve')).toBeUndefined();
});

test('resolving shows the new state, and an older answer does not undo it', async () => {
  await show({ issue: 'f1' }, detail(issue('f1')));
  const [refresh, saved] = [later(), later()];
  get.mockReturnValueOnce(refresh.promise);
  post.mockReturnValueOnce(saved.promise);
  const pending = page.refresh(frame);
  button('Resolve').focus();
  button('Resolve').click();
  await tick();
  button('Resolve').click();
  expect(post.mock.calls).toEqual([['/api/issues/f1?window=7d&step=hour&repo=org%2Frepo', { action: 'resolve' }]]);
  expect(button('Resolve').getAttribute('aria-disabled')).toBe('true');
  saved.done(detail(issue('f1', { state: 'resolved' })));
  await tick();
  expect(get.mock.calls.at(-1)![1].signal.aborted).toBe(true);
  refresh.done(detail(issue('f1')));
  await pending;
  expect($('.badge').textContent).toBe('Resolved');
  expect(document.activeElement).toBe(button('Reopen'));
  expect(frame.ui.emitToast).toHaveBeenLastCalledWith('Marked as resolved', 'ok');

  post.mockRejectedValueOnce(new Error('no'));
  button('Reopen').click();
  await tick();
  expect(frame.ui.emitToast).toHaveBeenLastCalledWith('Could not reopen this error: no', 'danger');
  expect(button('Reopen').hasAttribute('aria-disabled')).toBe(false);
});

test('an error that is being saved cannot be changed again, also after going back to the list', async () => {
  await show({ issue: 'f1' }, detail(issue('f1')));
  const saved = later();
  post.mockReturnValueOnce(saved.promise);
  button('Resolve').click();
  await show({}, list([issue('f1')]));
  await show({ issue: 'f1' }, detail(issue('f1', { state: 'resolved' })));
  expect(button('Reopen').getAttribute('aria-disabled')).toBe('true');
  button('Reopen').click();
  expect(post).toHaveBeenCalledOnce();
  saved.done(detail(issue('f1', { state: 'resolved' })));
  await tick();
  post.mockResolvedValueOnce(detail(issue('f1')));
  button('Reopen').click();
  await tick();
  expect($('.badge').textContent).toBe('Open');
});

test('an answer to resolving is dropped when another error was opened meanwhile', async () => {
  await show({ issue: 'f1' }, detail(issue('f1')));
  const saved = later();
  post.mockReturnValueOnce(saved.promise);
  button('Resolve').click();
  await show({ issue: 'f2' }, detail(issue('f2')));
  saved.done(detail(issue('f1', { state: 'resolved' })));
  await tick();
  expect($('h2').textContent).toBe('type f2');
});

test('an answer to resolving is dropped when the page was left and opened again meanwhile', async () => {
  await show({ issue: 'f1' }, detail(issue('f1')));
  const [saved, refresh] = [later(), later()];
  post.mockReturnValueOnce(saved.promise);
  button('Resolve').click();
  page.unmount();
  page.mount(frame);
  await show({ issue: 'f1' }, detail(issue('f1', { count: 5 })));
  get.mockReturnValueOnce(refresh.promise);
  const pending = page.refresh(frame);
  saved.done(detail(issue('f1', { state: 'resolved' })));
  await tick();
  expect($('.badge').textContent).toBe('Open');
  refresh.done(detail(issue('f1', { count: 7 })));
  await pending;
  expect($('.def-grid dd').textContent).toBe('7');
});

test('the chart can be read with the keyboard and as a table', async () => {
  await show({ issue: 'f1' }, detail(issue('f1')));
  const plot = $('.chart-plot');
  const press = async (key: string) => { plot.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true })); await tick(); };
  expect(plot.getAttribute('aria-label')).toMatch(/^Errors by day, highest 2\./);
  await press('End');
  expect($('.chart-tip').textContent).toMatch(/^2so far/);
  await press('ArrowRight');
  await press('ArrowLeft');
  expect($('.chart-tip').textContent).toMatch(/^0/);
  await press('Home');
  expect($('.chart-tip').textContent).toMatch(/^No data/);
  expect(root().querySelectorAll('.chart-table tbody tr')).toHaveLength(8);
});

test('a mistake while drawing is shown, and the next refresh recovers', async () => {
  log.mockImplementation(() => {});
  await show({}, list([issue('f1', { agents: null, trend: null })]));
  expect($('[role="alert"]')).toBeTruthy();
  await show({}, list([issue('f1')]));
  expect($('.issue-name').textContent).toBe('type f1');
  expect(log).toHaveBeenCalled();
  log.mockClear();
});

test('a late answer changes the address no more once the page was left', async () => {
  const slow = later();
  get.mockReturnValueOnce(slow.promise);
  const pending = page.refresh(at({ page: '9' }));
  page.unmount();
  slow.done(list([], { total: 60 }));
  await pending;
  expect(frame.ui.navigate).not.toHaveBeenCalled();
});

test('leaving the page empties it, and an answer that comes later is ignored', async () => {
  const slow = later();
  get.mockReturnValueOnce(slow.promise);
  const pending = page.refresh(frame);
  page.unmount();
  slow.done(list([issue('f1')]));
  await pending;
  expect(root().textContent).toBe('');
});
