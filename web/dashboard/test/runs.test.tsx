import { afterEach, expect, test, vi } from 'vitest';
import page from '../src/pages/runs';
import type { Frame } from '../src/shared/page';
import { inFrame, later, tick } from './tools';

const t = inFrame(page as any, { window: '24h' });
const { $, $$, api, at, button, root, texts, ui } = t;
const NOW = Math.floor(Date.now() / 1000);
const complete = ['agents', 'traces', 'mcp_calls'].map((name) => ({ name, state: 'complete' }));
const run = (key: string, more = {}) => ({ key, title: `Title ${key}`, session_id: `s-${key}`, agents: [], repos: [], models: [], clients: [], traces: 0, trace_errors: 0, mcp_calls: 0, mcp_errors: 0, ...more });
const answer = (runs: object[], more = {}) => ({
  runs, total: runs.length, limit: 50, offset: 0, since: 'S', until: '2030-01-02T00:00:00.5Z', sources: complete, unlisted_mcp_calls: 0,
  facets: { repo: [{ value: 'org/repo', count: 3 }], client: [], model: [{ value: 'm1', count: 4 }], status: [{ value: 'none', count: 2 }] }, ...more,
});
const outcome = (more = {}, states: Record<string, string> = {}) => ({
  rated: 0, good: 0, merged_prs: 0, merged_runs: 0, merged_runs_without_cost: 0, text_allowed: true,
  sources: ['pull_requests', 'ratings', 'reviews'].map((name) => ({ name, state: states[name] || 'complete' })), ...more,
});
const show = async (one: unknown, change: Partial<Frame['state']> = {}) => { api.get.mockResolvedValueOnce(one); await page.refresh(at(change)); };
const asked = () => api.get.mock.calls.map(([path]) => path);
const set = async (node: HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement, value: string, event = 'change') => {
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(node), 'value')!.set!.call(node, value);
  node.dispatchEvent(new Event(event, { bubbles: true }));
  await tick();
};
const search = (page as unknown as { onSearch(frame: Frame): void }).onSearch;
afterEach(() => { vi.useRealTimers(); });

test('rows show the status, quiet runs and links', async () => {
  expect($('.skeleton-stack')).toBeTruthy();
  await show(answer([
    run('q', { status: 'working', quiet: true, last_activity_at: NOW - 900, last_seen_at: NOW, first_activity_at: NOW - 1000, traces: 2, trace_session_id: 'Stored-ID', mcp_session_id: 'call-id', mcp_calls: 1, agents: [{ agent_id: 'a1', registered: true }, { agent_id: 'a2' }], repos: ['org/one', 'org/two'], cost_usd: 1.5, input_tokens: 1200 }),
    run('h', { status: 'working', last_seen_at: NOW }),
    run('t', { trace_id: 't9', traces: 1, last_activity_at: NOW, trace_errors: 2, status: undefined }),
  ]));
  const [quiet, heartbeat, trace] = texts('tbody tr');
  expect(quiet).toMatch(/^Title q2 traces1 MCP calla1a2org\/oneorg\/two—Working QuietLast model or tool event 15m ago15m ago\$1\.5001\.2k tokens0——$/);
  expect(heartbeat).toMatch(/WorkingActivity not known.*agent seen/);
  expect(heartbeat).not.toMatch(/Quiet/);
  expect(trace).toMatch(/No agent registered/);
  expect($$('tbody tr').map((tr) => tr.dataset.row)).toEqual(['q', 'h', 't']);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(3, 3, 'runs');

  for (const name of ['2 traces', '1 MCP call', 'a1', '1 trace']) button(name).click();
  expect(ui.navigate.mock.calls.map(([view, to]) => [view, to.subview, to.params, to.search])).toEqual([
    ['telemetry', 'traces', { session_id: 'Stored-ID' }, ''],
    ['telemetry', 'sessions', { session_id: 'call-id' }, ''],
    ['agents', undefined, undefined, 'a1'],
    ['telemetry', 'traces', { trace_id: 't9' }, ''],
  ]);
});

test('without agent data a missing status is not called unregistered', async () => {
  await show(answer([run('a', { traces: 1 })], { sources: [{ name: 'agents', state: 'hidden' }, ...complete.slice(1)] }));
  expect($('tbody').textContent).not.toMatch(/No agent registered/);
  expect($('.runs-notes').textContent).toMatch(/Your access does not include agents/);
});

test('the page buttons wait for the list of a new filter, and not for that of another page', async () => {
  const click = (name: string) => { button(name).click(); return ui.navigate.mock.lastCall?.[1].params.page; };
  await show(answer([run('a')], { total: 120, offset: 50 }), { params: { page: '2', end: 'E' } });
  const changes: Partial<Frame['state']>[] = [{ params: { client: 'x' } }, { params: {}, repo: 'org/new' }, { params: {}, window: '7d' }];
  for (const change of changes) {
    const before = t.frame.state;
    api.get.mockReturnValueOnce(later().promise);
    void page.refresh(at(change));
    expect([click('Older'), click('Newer')]).toEqual([undefined, undefined]);
    expect(button('Older').getAttribute('aria-disabled')).toBe('true');
    await show(answer([run('a')], { total: 120, offset: 50 }), before);
  }
  api.get.mockReturnValueOnce(later().promise);
  void page.refresh(at({ params: { page: '1' } }));
  expect(click('Older')).toBe('3');

  await show(answer([run('a')], { total: 120 }), { params: {} });
  ui.navigate.mockReset();
  search(at({ search: 'x' }));
  expect(click('Older')).toBe(undefined);
  await show(answer([], { total: 120, offset: 200 }), { params: { page: '5', end: 'E' }, search: '' });
  ui.navigate.mockReset();
  api.get.mockReturnValueOnce(later().promise);
  void page.refresh(at({ params: {}, repo: 'org/new' }));
  click('First page');
  expect(ui.navigate).not.toHaveBeenCalled();
});

test('a search on a later page goes back to page 1', async () => {
  vi.useFakeTimers();
  await show(answer([run('a')], { total: 120, offset: 50 }), { params: { page: '2', end: 'E', client: 'x' } });
  search(at({ search: 'word' }));
  await vi.advanceTimersByTimeAsync(300);
  expect(ui.navigate.mock.calls).toEqual([['runs', { params: { client: 'x' } }]]);
  expect(api.get).toHaveBeenCalledTimes(1);
});

test('pages keep the end of the first one, and a filter goes back to page 1', async () => {
  await show(answer([run('a')], { total: 120, total_partial: true }));
  expect($('.runs-pager').textContent).toBe('Newer1–1 of 120+Older');
  expect(button('Newer').disabled).toBe(true);
  button('Older').click();
  const end = '2030-01-02T00:00:00.5Z';
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', { params: { page: '2', end } });

  const slow = later();
  api.get.mockReturnValueOnce(slow.promise);
  const pending = page.refresh(at({ params: { page: '2', end } }));
  button('Older').click(); // still the rows of page 1
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', { params: { page: '2', end } });
  slow.done(answer([run('b')], { total: 120, offset: 50, until: end }));
  await pending;
  expect($('.runs-pager').textContent).toMatch(/51–51 of 120, up to /);

  const model = $<HTMLSelectElement>('[data-filter="model"]');
  expect(texts('[data-filter="model"] option')).toEqual(['All models', 'm1 (4)']);
  expect(texts('[data-filter="status"] option')).toEqual(['All statuses', 'No agent registered (2)']);
  await set(model, 'm1');
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', { params: { model: 'm1' } });
  await set($('[data-filter="repo"]'), 'org/repo');
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', { repo: 'org/repo', params: {} });
});

test('a change in the page header starts at page 1 and ends a custom range', async () => {
  await show(answer([run('a')]), { params: { page: '2', end: 'E', model: 'm1' } });
  expect(asked()).toEqual(['/api/runs?window=24h&until=E&model=m1&limit=50&offset=50']); // a link to a later page
  await page.refresh(at({ repo: 'org/repo' }));
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', { params: { model: 'm1' } });
  expect(api.get).toHaveBeenCalledOnce();

  await show(answer([run('a')]), { params: { since: '100', until: '200' } });
  expect(asked().at(-1)).toMatch(/^\/api\/runs\?since=100&until=200&/);
  await page.refresh(at({ window: '7d' }));
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', { params: { since: '', until: '' } });
  expect(api.get).toHaveBeenCalledTimes(2);
});

test('a custom range is shown, checked and used until a window is chosen', async () => {
  await show(answer([]));
  expect($('#runsRange').hidden).toBe(true);
  button('Custom').click();
  await tick();
  expect($('#runsRange').hidden).toBe(false);
  button('Apply').click();
  await tick();
  expect($('#runsRangeError').textContent).toBe('Enter both times.');
  $<HTMLInputElement>('#runsSince').value = '2030-01-01T10:00';
  $<HTMLInputElement>('#runsUntil').value = '2030-01-01T11:00';
  await show(answer([])); // a refresh leaves what is being typed
  expect($<HTMLInputElement>('#runsSince').value).toBe('2030-01-01T10:00');
  button('Apply').click();
  const { since, until } = ui.navigate.mock.lastCall![1].params;
  expect(Number(until) - Number(since)).toBe(3600);
  await tick();
  expect($('#runsRangeError').textContent).toBe('');

  $<HTMLInputElement>('#runsSince').value = '';
  await show(answer([]), { params: { since, until } });
  expect($<HTMLInputElement>('#runsSince').value).toBe('2030-01-01T10:00');
  expect(button('Custom').getAttribute('aria-pressed')).toBe('true');
  button('7d').click();
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', { window: '7d', params: { since: '', until: '' } });
});

test('a filter for an agent waits until it is typed, and a refresh does not take it away', async () => {
  await show(answer([]), { params: { agent: 'old', client: 'gone' } });
  expect(texts('[data-filter="client"] option')).toEqual(['All clients', 'gone']);
  const field = $<HTMLInputElement>('[aria-label="Filter runs by agent ID"]');
  expect(field.value).toBe('old');
  field.focus();
  await set(field, ' ann ', 'input');
  await show(answer([]));
  expect(field.value).toBe(' ann ');
  expect(ui.navigate).not.toHaveBeenCalled();
  await set(field, ' ann ');
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', { params: { agent: 'ann', client: 'gone' } });
  field.blur();
  await show(answer([]), { params: {} });
  expect(field.value).toBe('');
});

test('filters are cleared together, but not a custom range', async () => {
  await show(answer([]));
  expect(button('Clear filters').hidden).toBe(true);
  expect($('.empty-title').textContent).toBe('No runs in this period');
  await show(answer([]), { search: 'x', params: { model: 'm1', since: '1', until: '2' } });
  expect($('.empty-title').textContent).toBe('No runs match these filters');
  button('Clear filters').click();
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', { repo: '', search: '', params: { since: '1', until: '2' } });
});

test('a page past the end leads back', async () => {
  await show(answer([], { total: 3, offset: 50 }), { params: { page: '2', end: 'E' } });
  expect($('.runs-pager').textContent).toMatch(/0 of 3/);
  button('First page').click();
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', { params: {} });
});

test('after a failed refresh the list stays and says so, but not under other filters', async () => {
  await show(answer([run('a')]));
  api.get.mockRejectedValueOnce(new Error('Server is busy'));
  await page.refresh(t.frame);
  expect($('[role="alert"].runs-note').textContent).toBe('Server is busy The list is from the last successful refresh.');
  expect(texts('.runs-title')).toEqual(['Title a']);
  api.get.mockRejectedValueOnce(new Error('Server is busy'));
  await page.refresh(at({ params: { model: 'y' } }));
  expect($('.error-state').textContent).toMatch(/Server is busy/);
  expect($$('.runs-title')).toEqual([]);
  expect(texts('[data-filter="model"] option')).toEqual(['All models', 'y', 'm1 (4)']);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(0, null);
  button('Retry').click();
  expect(ui.refresh).toHaveBeenCalledOnce();
});

test('the newest search wins, and nothing is asked for after the page was left', async () => {
  await show(answer([run('a')]));
  vi.useFakeTimers();
  const waiting: ((v: unknown) => void)[] = [];
  api.get.mockImplementation(() => new Promise((done) => { waiting.push(done); }));
  search(at({ search: 'f' }));
  search(at({ search: 'fo' }));
  vi.advanceTimersByTime(200);
  search(at({ search: 'foo' }));
  vi.advanceTimersByTime(200);
  expect(asked().slice(1)).toEqual(['/api/runs?window=24h&q=fo&limit=50', '/api/runs?window=24h&q=foo&limit=50']);
  waiting[1](answer([run('new')]));
  waiting[0](answer([run('old')]));
  await vi.runAllTimersAsync();
  expect(texts('.runs-title')).toEqual(['Title new']);
  search(at({ search: 'bar' }));
  page.unmount();
  await vi.advanceTimersByTimeAsync(200);
  expect(api.get).toHaveBeenCalledTimes(3);
  expect(ui.emitToast).not.toHaveBeenCalled();
});

test('a row shows links with their state, and uncertain ones as uncertain', async () => {
  const link = (number: number, more = {}) => ({ repo: 'org/one', number, url: `https://github.com/org/one/pull/${number}`, state: 'merged', certain: true, ...more });
  await show(answer([
    run('a', { links: [link(1, { findings: 2, findings_outdated: true }), link(2, { state: 'open', certain: false, reason: 'task_ref_only' }), link(3, { findings: 0, url: 'javascript:alert(1)' }), link(4)] }),
    run('b'),
  ], { outcome: outcome({ rated: 3, good: 2 }) }));
  const [a, b] = texts('tbody tr');
  expect(a).toMatch(/#1 Merged2 findings \(older commit\), CI not known#2 OpenUncertain linkNo review, CI not known#3 MergedNo findings, CI not knownand 1 more/);
  expect($$('tbody a').map((x) => x.getAttribute('href'))).toEqual([1, 2].map((n) => `https://github.com/org/one/pull/${n}`));
  expect(b).toMatch(/No link known/);
  expect($('.runs-numbers').textContent).toBe('Success rate66.7% 2 good of 3 rated runs');
});

const field = (id: string) => $<HTMLInputElement>(`#${id}`);
const submit = async () => { button('Save').click(); await tick(); };
const press = async (name: string) => { button(name).click(); await tick(); };

test('the rating form keeps what is typed over a refresh, an error and closing it by accident', async () => {
  await show(answer([run('a')], { outcome: outcome() }));
  await press('Rate');
  $('[data-rating="good"]').click();
  await set(field('runLabels'), ' fast, , docs ', 'input');
  await set(field('runNote'), 'Typed text', 'input');
  const note = field('runNote');
  await show(answer([run('a')], { outcome: outcome(), since: 'later' }));
  expect(field('runNote')).toBe(note);

  api.post.mockRejectedValueOnce(new Error('Server is busy'));
  await submit();
  expect($('.runs-form-error').textContent).toBe('Not saved: Server is busy');
  expect(note.value).toBe('Typed text');
  $('dialog').dispatchEvent(new Event('close')); // the Escape key
  await tick();
  expect($('dialog')).toBeNull();
  expect(document.activeElement).toBe(button('Rate'));
  await press('Rate');
  expect(field('runNote').value).toBe('Typed text');

  api.post.mockResolvedValueOnce({});
  await submit();
  expect(api.post).toHaveBeenLastCalledWith('/api/runs/rating', { key: 'a', since: 'later', until: '2030-01-02T00:00:00.5Z', rating: 'good', labels: ['fast', 'docs'], note: 'Typed text' });
  expect($('dialog')).toBeNull();
  expect(ui.refresh).toHaveBeenCalledOnce();

  await show(answer([run('a', { rating: { rating: 'good', labels: ['fast', 'docs'], note: 'Typed text' } })], { outcome: outcome() }));
  expect($('tbody tr').textContent).toMatch(/Goodfast, docsTyped textEdit$/);
  await press('Edit');
  await set(field('runNote'), 'Other', 'input');
  await press('Cancel');
  await press('Edit');
  expect(field('runNote').value).toBe('Typed text');
  api.post.mockResolvedValueOnce({});
  await press('Remove');
  expect(Object.keys(api.post.mock.lastCall![1])).toEqual(['key', 'since', 'until']);
});

test('closing the form gives the focus to the button of its run, also when that is a new one', async () => {
  // While a browser shows a modal dialog, nothing outside it can have the focus.
  let modal: HTMLElement | null = null;
  const proto = HTMLDialogElement.prototype;
  const { showModal, close } = proto;
  const focus = HTMLElement.prototype.focus;
  proto.showModal = function open() { modal = this; };
  proto.close = function shut() { modal = null; };
  HTMLElement.prototype.focus = function set(...args) { if (!modal || modal.contains(this)) focus.apply(this, args); };
  try {
    await show(answer([run('b'), run('a')], { outcome: outcome() }));
    const rate = () => $('[data-row="a"] [data-target="rate"]');
    const open = async () => { document.body.focus(); (document.activeElement as HTMLElement).blur(); rate().click(); await tick(); };
    await open();
    await press('Cancel');
    expect(document.activeElement).toBe(rate());
    await open();
    api.post.mockResolvedValueOnce({});
    await submit();
    expect(document.activeElement).toBe(rate());
    await open();
    await show(answer([run('a')], { outcome: outcome({}, { ratings: 'failed' }) }));
    await show(answer([run('a')], { outcome: outcome() }));
    await press('Cancel');
    expect(document.activeElement).toBe(rate());
  } finally {
    Object.assign(proto, { showModal, close });
    HTMLElement.prototype.focus = focus;
  }
});

test('one save is sent, and a caller without access to text cannot send any', async () => {
  await show(answer([run('a', { rating: { rating: 'bad', note_hidden: true } })], { outcome: outcome({ text_allowed: false }) }));
  expect($('tbody tr').textContent).toMatch(/Has text you cannot see/);
  await press('Edit');
  expect($('dialog').textContent).toMatch(/stay as they are/);
  const saved = later();
  api.post.mockReturnValueOnce(saved.promise);
  button('Save').click();
  button('Save').click();
  await tick();
  expect(api.post).toHaveBeenCalledOnce();
  expect(Object.keys(api.post.mock.lastCall![1])).toEqual(['key', 'since', 'until', 'rating']);
  expect(button('Save').getAttribute('aria-disabled')).toBe('true');
  await press('Cancel');
  expect($('dialog')).toBeTruthy();
  const cancel = new Event('cancel', { cancelable: true });
  $('dialog').dispatchEvent(cancel);
  expect(cancel.defaultPrevented).toBe(true);
  saved.done({});
  await tick();
  expect($('dialog')).toBeNull();
});

test('a save that ends after the page was left refreshes nothing', async () => {
  await show(answer([run('a')], { outcome: outcome() }));
  await press('Rate');
  const saved = later();
  api.post.mockReturnValueOnce(saved.promise);
  await submit();
  page.unmount();
  saved.done({});
  await tick();
  expect(ui.refresh).not.toHaveBeenCalled();
});

test('a save that ends after the form was closed closes no other form', async () => {
  await show(answer([run('a'), run('b')], { outcome: outcome() }));
  await press('Rate');
  const saved = later();
  api.post.mockReturnValueOnce(saved.promise);
  await submit();
  $('dialog').dispatchEvent(new Event('close')); // a browser closes it on the second Escape
  await tick();
  $('[data-row="b"] [data-target="rate"]').click();
  await tick();
  saved.done({});
  await tick();
  expect($('dialog p').textContent).toBe('Title b');
  expect(ui.refresh).toHaveBeenCalledOnce();
});

test('without a store for ratings nothing can be rated', async () => {
  await show(answer([run('a')], { outcome: outcome({}, { ratings: 'missing', pull_requests: 'missing' }) }));
  expect(button('Rate')).toBeUndefined();
  expect($('tbody').textContent).not.toMatch(/No link known/);
});

test('text of runs is text, not HTML', async () => {
  await show(answer([run('a', { title: '<img src=x>', agents: [{ agent_id: '<b>x</b>' }], rating: { note: '<i>n</i>' } })], { outcome: outcome() }));
  expect(root().querySelector('img, b, i')).toBeNull();
  expect($('.runs-title').textContent).toBe('<img src=x>');
});
