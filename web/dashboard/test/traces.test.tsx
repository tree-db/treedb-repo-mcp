import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import page from '../src/pages/telemetry';
import { inFrame, later, tick } from './tools';

const t = inFrame(page as any, { window: '24h', subview: 'calls' });
const { $, $$, api, at, button, texts, ui } = t;
const row = (id: string, more = {}) => ({ trace_id: id, root_op_name: 'chat', status: 'ok', start_ns: Date.now() * 1e6, ...more });
const NAMES = { series: [{ key: 'pi' }, { key: 'codex' }, { key: '' }, { key: 'rest', other: true }] };
const TOTALS = { enabled: true, total_traces: 1200, total_spans: 9, error_spans: 2, p50_latency_ms: 5, p95_latency_ms: 9, input_tokens: 10, output_tokens: 20, cache_hit_pct: 50 };

// What the server says to each address that starts so. A function is called, an Error is thrown.
let server: Record<string, any> = {};
const answer = async (path: string) => {
  const [, said] = Object.entries(server).sort((a, b) => b[0].length - a[0].length).find(([start]) => path.startsWith(start))!;
  const got = typeof said === 'function' ? await said(path) : said;
  if (got instanceof Error) throw got;
  return got;
};
const serve = (answers: Record<string, any>) => { Object.assign(server, answers); };
const show = async (answers: Record<string, any> = {}, change = {}) => {
  serve(answers);
  await page.refresh(at(change));
  await tick();
};
const search = async (text: string) => { page.onSearch(at({ search: text })); await new Promise((r) => setTimeout(r, 250)); };
const asked = (start: string) => [...api.batch.mock.calls.flatMap(([requests]) => requests.map((r: { path: string }) => r.path)), ...api.get.mock.calls.map(([path]) => path)].filter((path: string) => path.startsWith(start));
const list = () => new URL(asked('/api/traces?').at(-1)!, 'http://x').searchParams;
const press = async (what: HTMLElement) => { what.click(); await tick(); };
const field = (label: string) => $<HTMLInputElement>(`[aria-label^="${label}"]`);
const ID = 'Find the traces';
const CLIENT = 'Filter traces by client';
const fill = (node: HTMLInputElement, value: string) => Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(node, value);
const type = async (label: string, value: string, inputType: string | undefined = 'insertText') => {
  fill(field(label), value);
  field(label).dispatchEvent(new InputEvent('input', { bubbles: true, inputType }));
  await tick();
};
const choose = (label: string, value: string) => type(label, value, '');
const done = async (label: string) => { field(label).dispatchEvent(new Event('change', { bubbles: true })); await tick(); };
const find = async () => { $('.traces-find').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true })); await tick(); };
const went = () => ui.navigate.mock.calls.at(-1)?.[1];
const rows = () => texts('tbody tr');

beforeEach(() => {
  Element.prototype.scrollIntoView = vi.fn();
  server = { '/api/traces?': { enabled: true, traces: [row('t-1')] }, '/api/traces/rollups': TOTALS, '/api/traces/timeseries': NAMES, '/api/agents': { agents: [{ agent_id: 'worker-one', lane: 'Lane' }] }, '/api/traces/find': { found: false } };
  api.get.mockImplementation(answer);
  api.batch.mockImplementation(async (requests: { id: string; path: string }[]) => ({
    results: Object.fromEntries(await Promise.all(requests.map(async ({ id, path }) => [id, await answer(path).then((body) => ({ status: 200, body }), (err) => ({ status: 500, body: { error: err.message } }))]))),
  }));
  page.unmount(); // the page asks for names as soon as it is there
  page.mount(at({ subview: 'traces' }));
});
afterEach(() => { vi.restoreAllMocks(); });

test('totals, frequent errors, and a line for each trace', async () => {
  const roll = { ...TOTALS, cost_usd: 1.5, top_errors: [{ count: 1500, sample_message: 'no <b>file</b>', sample_trace_id: 't-9' }, { count: 1 }, {}, { count: 4 }] };
  await show({
    '/api/traces/rollups': roll,
    '/api/traces?': { total_traces: 70, total_partial: true, traces: [
      row('0123456789abcdef01234567', { title: 'Fix it', status: 'error', error_count: 3, error_type: 'timeout', session_agent_id: 'ann', session_repo: 'org/one', client: 'codex', model: 'gpt-5.4', duration_ms: 7200000 }),
      row(''),
    ] },
  });
  expect(asked('/api/traces?')).toEqual(['/api/traces?include_internal=0&window=24h&limit=50']);
  expect(asked('/api/traces/rollups')).toEqual(['/api/traces/rollups?window=24h']);
  expect(texts('.trace-kpi-val')).toEqual(['1,200', '9', '2', '5ms / 9ms', '10 / 20', '50.0%', '$1.500']);
  expect(texts('.trace-error-chip')).toEqual(['1,500 ×no <b>file</b>', '1 ×error', '0 ×error']);
  expect(rows()[0]).toMatch(/Fix itchat · 01234567.*ann.*codex.*org\/one.*3$/);
  expect($('tbody td:nth-child(3)').title).toContain('Taken from the agent registered for this session');
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(2, '70+', 'traces');
  await press($('tbody .link-btn'));
  expect(went()).toEqual({ subview: 'traces', params: { trace_id: '0123456789abcdef01234567' } });
  await press($('.trace-error-chip'));
  expect(went().params).toEqual({ trace_id: 't-9' });
  await press(button('ann'));
  expect(went().params).toEqual({ agent_id: 'ann' });
  await press(button('All errors'));
  expect(ui.navigate).toHaveBeenLastCalledWith('issues');
  expect($$('b')).toEqual([]);
});

test('says when totals or the list are partial, and when the period is shorter', async () => {
  await show({ '/api/traces/rollups': { ...TOTALS, truncated: true, latency_samples: 0 }, '/api/traces?': { traces: [], truncated: true, has_more: true } }, { window: 'all', repo: 'org/one' });
  expect($('.trace-clamp-note').textContent).toBe('Traces window capped to 30d');
  expect($('.trace-partial-note').textContent).toMatch(/newest 9 spans.*newest 0 matching traces.*Partial list.*do not record a project are not included/);
  expect(texts('.trace-kpi-val')[3]).toBe('—');
  expect($('.empty-state').textContent).toMatch(/No traces matched.*show internals, or choose all projects/);
  expect(asked('/api/traces?')).toEqual(['/api/traces?repo=org%2Fone&include_internal=0&window=30d&limit=50']);
});

test('older traces come page by page, and a long trace is listed once', async () => {
  const pages: Record<string, object> = {
    '': { traces: [row('long'), row('a')], older_until: '2024-01-03T00:00:00Z', older_after: 'a' },
    '2024-01-03T00:00:00Z': { traces: [row('b'), row('long')], older_until: '2024-01-02T00:00:00Z' },
    '2024-01-02T00:00:00Z': { traces: [row('long')], older_until: '2024-01-01T00:00:00Z' },
    '2024-01-01T00:00:00Z': { traces: [row('c')] },
  };
  await show({ '/api/traces?': (path: string) => ({ has_more: true, ...pages[new URL(path, 'http://x').searchParams.get('until') || ''] }) });
  expect(rows().length).toBe(2);
  expect([button('Newer').disabled, button('Newest')]).toEqual([true, undefined]);
  expect($('.trace-partial-note')).toBe(null);

  button('Older').click();
  expect($('.pagination-bar').textContent).toContain('Page 2');
  expect([rows(), $('.panel-head [role="status"]').textContent, button('Older').disabled]).toEqual([[], 'Loading…', true]);
  expect(document.activeElement).toBe($('#tracesHeading'));
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(0, null, 'traces');
  await tick();
  expect(list().get('after')).toBe('a');
  expect(rows().length).toBe(1);
  expect($('.panel-card').textContent).not.toMatch(/Showing matches up to|Back to newest/);
  await show();
  expect(list().get('until')).toBe('2024-01-03T00:00:00Z');

  await press(button('Older'));
  expect(list().get('until')).toBe('2024-01-01T00:00:00Z'); // a page with nothing new is passed over
  expect($('.pagination-bar').textContent).toContain('Page 3');
  expect([rows().length, button('Older').disabled, Boolean(button('Newest'))]).toEqual([1, true, true]);
  await press(button('Newer'));
  expect($('.pagination-bar').textContent).toContain('Page 2');
  expect(list().get('until')).toBe('2024-01-03T00:00:00Z');
  await show({}, { params: { client: 'pi' } });
  expect(list().get('until')).toBe(null);
  await show({}, { params: {} });
  expect(list().get('until')).toBe(null);
});

test('a text search marks matches, says what it covered, and goes on with older ones', async () => {
  const found = { has_more: true, truncated: true, traces: [row('t-1', { match_field: 'reply', match_snippet: 'a Cache <img src=x> miss (cache)' })], search: { indexed: true, since_ns: 1734000000000000000, older_until: '2024-12-12T10:39:59.9Z', older_after: 't1' } };
  await show({ '/api/traces?': found }, { search: 'cache (' });
  expect(texts('mark')).toEqual(['Cache', '(', 'cache']);
  expect($('.trace-match').textContent).toBe('In the reply: a Cache <img src=x> miss (cache)');
  expect($('.deeplink-bar').textContent).toContain('Searched back to');
  expect($('.trace-partial-note').textContent).toBe('The totals are for all traces of this period, not only for the ones listed.');
  const slow = later();
  serve({ '/api/traces?': () => slow.promise });
  await press(button('Search older'));
  expect([$('.panel-head [role="status"]').textContent, $('.pagination-bar')]).toEqual(['Loading…', null]);
  slow.done(found);
  await tick();
  serve({ '/api/traces?': found });
  expect([list().get('until'), list().get('after')]).toEqual(['2024-12-12T10:39:59.9Z', 't1']);
  expect($('.deeplink-bar').textContent).toContain('Showing matches up to');
  await show();
  expect(list().get('until')).toBeTruthy();
  await press(button('Back to newest'));
  expect(list().get('until')).toBe(null);

  await press(button('Search older'));
  page.onSearch(at({ search: 'other' }));
  expect(button('Search older')).toBe(undefined); // it belonged to the search before
  await show({ '/api/traces?': { traces: [], search: { indexed: true, recent_spans: 2000 } } });
  expect(list().get('until')).toBe(null);
  expect($('.deeplink-bar').textContent).toMatch(/No matching prompt, reply or error\..*newest 2,000 spans only/);
  await show({ '/api/traces?': found }, { search: 'cache (' });
  expect(list().get('until')).toBe(null);
});

test('rows of another search stay while it loads, those of another filter do not', async () => {
  await show();
  const [ofSearch, ofFilter] = [later(), later()];
  serve({ '/api/traces?': (path: string) => (path.includes('status=error') ? ofFilter : ofSearch).promise });
  await search('x');
  expect([rows().length, $('.panel-head [role="status"]').textContent]).toEqual([1, 'Loading…']);
  void page.refresh(at({ params: { status: 'error' } }));
  await tick();
  expect([rows().length, $$('.skeleton-stack').length]).toEqual([0, 1]);
  ofFilter.done({ traces: [row('a', { title: 'With an error' }), row('b')] });
  await tick();
  expect([rows().length, rows()[0]]).toEqual([2, expect.stringContaining('With an error')]);
  ofSearch.done({ traces: [row('late', { title: 'Of the search' })] }); // nobody waits for it any more
  await tick();
  expect([rows().length, rows()[0]]).toEqual([2, expect.stringContaining('With an error')]);
});

test('a filter that was just applied can be cleared before the address has it', async () => {
  await show();
  field(CLIENT).focus();
  await type(CLIENT, 'codex');
  await done(CLIENT);
  expect(went().params).toEqual({ client: 'codex' });
  await show(); // an ordinary refresh with the address of before
  ui.navigate.mockClear();
  await choose(CLIENT, ''); // its clear button
  expect(ui.navigate).toHaveBeenCalledTimes(1);
  expect(went().params.client || '').toBe('');
});

test('filters are read from the address and written to it', async () => {
  const params = { agent_id: 'agent-1', session_id: 's-1', status: 'error', other: 'x' };
  await show({ '/api/traces?': { traces: [row('t-1', { agent_id: 'agent-1', title: 'Fix it' })] } }, { params, repo: 'org/one' });
  expect(field('Filter traces by errors').value).toBe('error');
  expect($$('#traces-client-values option').map((o) => o.getAttribute('value'))).toEqual(['codex', 'pi']);
  expect(list().get('repo')).toBe(null);
  expect($('.deeplink-bar').textContent).toBe('Traces of agent agent-1, session s-1: Fix itIn all projects, because one agent can work in several.Show all agents');

  field(CLIENT).focus();
  await type(CLIENT, 'pi');
  await show(); // typing survives a refresh and waits for Enter or leaving the field
  expect([field(CLIENT).value, ui.navigate.mock.calls.length]).toEqual(['pi', 0]);
  await done(CLIENT);
  expect(went()).toEqual({ subview: 'traces', params: { ...params, client: 'pi' } });
  await done(CLIENT);
  expect(ui.navigate.mock.calls.length).toBe(1);
  await choose('Filter traces by the exact name of a model', 'codex');
  expect(went().params).toEqual({ ...params, client: 'pi', model: 'codex' }); // both quick changes count

  field(CLIENT).blur();
  await show({}, { params: {} }); // Back
  expect([field(CLIENT).value, field('Filter traces by errors').value, $('.deeplink-bar')]).toEqual(['', '', null]);
  await press($('.check-label input'));
  expect(went().params).toEqual({ internals: '1' });
  await show({}, { params: { session_id: 's-1', tool_name: 'grep', other: 'x' } });
  await press(button('Clear filters'));
  expect(went().params).toEqual({ other: 'x' });
  await show();
  await press(button('Show all agents'));
  expect(went().params).toEqual({ tool_name: 'grep', other: 'x' });
});

test('the names to choose from are read once for each period, and again after a failure', async () => {
  const names = () => $$('#traces-client-values option').length;
  const reads = () => asked('/api/traces/timeseries').filter((path) => path.endsWith('client')).length;
  await show();
  await show();
  expect([names(), reads()]).toEqual([2, 1]);
  await show({ '/api/traces/timeseries': new Error('busy') }, { window: '7d' });
  const failed = reads();
  expect([names(), failed > 1]).toEqual([2, true]);
  await show({ '/api/traces/timeseries': { series: [{ key: 'pi' }] } });
  expect([names(), reads()]).toEqual([1, failed + 1]);
  await show();
  expect(reads()).toBe(failed + 1);
});

test('an ID opens what it names', async () => {
  await show({}, { params: { agent_id: 'before', client: 'pi' } });
  await type(ID, 'nothing-here');
  await find();
  expect($('[role="alert"]').textContent).toBe('No trace, session or agent is called “nothing-here”.');
  serve({ '/api/traces/find': (path: string) => ({ found: true, ...(path.endsWith('worker-one') ? { field: 'agent_id', value: 'Worker-One' } : { field: 'trace_id', value: 'tr-1' }) }) });
  await choose(ID, 'worker-one'); // a suggestion does not wait for Find
  expect(went()).toEqual({ subview: 'traces', search: '', params: { client: 'pi', agent_id: 'Worker-One' } });
  expect([field(ID).value, $('[role="alert"]')]).toEqual(['', null]);
  await show();
  await type(ID, ' tr-1 ');
  await find();
  expect(went().params).toEqual({ agent_id: 'before', client: 'pi', trace_id: 'tr-1' });
});

test('a late answer about an ID is ignored by somebody who typed on or went elsewhere', async () => {
  await show();
  for (const said of [{ found: true, field: 'trace_id', value: 'tr-1' }, { found: false }]) {
    const slow = later();
    serve({ '/api/traces/find': () => slow.promise });
    await type(ID, 'first-id');
    await find();
    expect(button('Looking…')).toBeTruthy();
    await type(ID, 'second-id');
    slow.done(said);
    await tick();
    expect([ui.navigate.mock.calls.length, field(ID).value, $('[role="alert"]')]).toEqual([0, 'second-id', null]);
  }
  const slow = later();
  serve({ '/api/traces/find': () => slow.promise, '/api/events': { events: [] }, '/api/dashboard': {} });
  await find();
  await show({}, { subview: 'calls' });
  slow.done({ found: true, field: 'trace_id', value: 'tr-1' });
  await tick();
  expect(ui.navigate).not.toHaveBeenCalled();
});

test('a late answer about an ID does not leave another project, time or filter', async () => {
  for (const change of [{ repo: 'org/two' }, { window: '7d' }, { search: 'text' }, { params: { status: 'error' } }]) {
    const slow = later();
    await show({ '/api/traces/find': () => slow.promise }, { repo: '', window: '24h', search: '', params: {} });
    await type(ID, 'agent-1');
    await find();
    await show(); // the same address
    await show({}, change);
    ui.navigate.mockClear();
    slow.done({ found: true, field: 'agent_id', value: 'agent-1' });
    await tick();
    expect([change, ui.navigate.mock.calls]).toEqual([change, []]);
  }
});

test('an ID can be looked up again at once after a change, and the newest answer counts', async () => {
  const slow = [later(), later()];
  let n = 0;
  await show({ '/api/traces/find': () => slow[n++].promise });
  await type(ID, 'agent-1');
  await find();
  await find(); // the same again
  expect(n).toBe(1);
  await show({}, { window: '7d' });
  await find();
  expect(n).toBe(2);
  slow[0].done({ found: false });
  await tick();
  expect([$('.traces-find button').textContent, $('.traces-find-error')]).toEqual(['Looking…', null]);
  slow[1].done({ found: true, field: 'agent_id', value: 'agent-1' });
  await tick();
  expect([went().params, $('.traces-find button').textContent]).toEqual([{ agent_id: 'agent-1' }, 'Find']);
});

test('the first of three lookups is not taken for the last, although both ask the same', async () => {
  const slow = [later(), later(), later()];
  let n = 0;
  await show({ '/api/traces/find': () => slow[n++].promise });
  await type(ID, 'agent-1');
  for (const window of ['24h', '7d', '24h']) {
    await show({}, { window });
    await find();
  }
  expect(n).toBe(3);
  slow[0].fail(new Error('too slow'));
  await tick();
  expect($('.traces-find-error')).toBe(null);
  slow[2].done({ found: true, field: 'agent_id', value: 'agent-1' });
  await tick();
  expect(went().params).toEqual({ agent_id: 'agent-1' });
});

test('a filter that is changed elsewhere is put back, and can be applied again', async () => {
  await show();
  await type(CLIENT, 'codex');
  await done(CLIENT);
  await show({}, { params: { client: 'codex' } });
  await show({}, { params: {} }); // Back
  expect(field(CLIENT).value).toBe('');
  ui.navigate.mockClear();
  await type(CLIENT, 'codex');
  await done(CLIENT);
  expect(ui.navigate.mock.calls.map(([, to]) => to.params)).toEqual([{ client: 'codex' }]);

  await show(); // a refresh that does not have it yet puts back the field
  expect(field(CLIENT).value).toBe('');
  await type(CLIENT, 'codex');
  await done(CLIENT);
  expect(ui.navigate).toHaveBeenCalledTimes(2);

  // The same while somebody is in the field, so its text is not put back.
  await show({}, { params: { client: 'codex' } });
  field(CLIENT).focus();
  await show({}, { params: {} });
  expect(field(CLIENT).value).toBe('codex');
  ui.navigate.mockClear();
  await done(CLIENT);
  expect(ui.navigate).toHaveBeenCalledTimes(1);
});

test('a search text that is an ID is offered, and asked for once', async () => {
  const waiting: Record<string, ReturnType<typeof later>> = { 'aaaa-1111': later(), 'bbbb-2222': later() };
  serve({ '/api/traces/find': (path: string) => waiting[path.split('=')[1]].promise });
  await show({}, { params: { agent_id: 'before' } });
  await search('plain words');
  expect(asked('/api/traces/find')).toEqual([]);
  await search('aaaa-1111');
  await search('bbbb-2222');
  waiting['bbbb-2222'].done({ found: true, field: 'session_id', value: 'bbbb-2222-long' });
  waiting['aaaa-1111'].done({ found: true, field: 'agent_id', value: 'aaaa-1111' });
  await tick();
  expect(texts('.deeplink-bar').at(-1)).toBe('bbbb-2222-long is a session.Show its traces');
  await show();
  expect(asked('/api/traces/find').length).toBe(2);
  await press(button('Show its traces'));
  expect(went()).toEqual({ subview: 'traces', search: '', params: { session_id: 'bbbb-2222-long' } });
});

test('an ID that the server did not know yet is looked up again', async () => {
  await show();
  for (const said of [new Error('busy'), { found: false }]) {
    serve({ '/api/traces/find': said });
    const id = said instanceof Error ? 'aaaa-1111' : 'bbbb-2222';
    await search(id);
    expect($('.deeplink-bar')).toBe(null);
    serve({ '/api/traces/find': { found: true, field: 'trace_id', value: id } });
    await show({}, { search: id });
    await new Promise((r) => setTimeout(r, 200));
    expect($('.deeplink-bar').textContent).toBe(`${id} is a trace.Open it`);
  }
});

test('what was typed to find stays, and its error goes with another filter', async () => {
  await show({ '/api/traces?': { traces: [row('t-1', { session_agent_id: 'ann' })] } });
  await type(ID, 'nothing-here');
  await find();
  expect($('[role="alert"]').textContent).toContain('nothing-here');
  await press(button('ann'));
  expect($('[role="alert"]')).toBe(null);
  await show({ '/api/traces?': new Error('busy'), '/api/traces/rollups': new Error('busy') }, { window: '7d' });
  expect(field(ID)).toBe(null);
  await show({ '/api/traces?': { traces: [row('t-1')] } }, { window: '7d' });
  expect(field(ID).value).toBe('nothing-here');
});

test('a slow step to an older page does not disturb the refresh that overtook it', async () => {
  const until = (path: string) => new URL(path, 'http://x').searchParams.get('until') || '';
  const slow = [later(), later()];
  const nothingNew = (next: string) => ({ traces: [row('long')], has_more: true, older_until: next });
  let hold = true;
  await show({ '/api/traces?': (path: string) => {
    if (!until(path)) return { traces: [row('long')], has_more: true, older_until: 'p2' };
    if (until(path) === 'p2') return hold ? slow[0].promise : nothingNew('p3');
    if (until(path) === 'p3') return hold ? slow[1].promise : nothingNew('p4');
    return { traces: [row('new')] };
  } });
  button('Older').click();
  await tick();
  hold = false;
  await show();
  expect(rows().length).toBe(1);
  hold = true;
  slow[0].done(nothingNew('p3'));
  await tick();
  page.onSearch(at({})); // draws the page again
  expect([rows().length, $('.panel-head [role="status"]')]).toEqual([1, null]);
});

test('failures: the list, the totals, or both', async () => {
  await show({ '/api/traces?': new Error('busy'), '/api/traces/rollups': new Error('busy') });
  expect([$('.error-detail').textContent, field(CLIENT)]).toEqual(['busy', null]);
  await show({ '/api/traces/rollups': TOTALS });
  expect([$('.error-detail').textContent, $$('.trace-kpi-item').length]).toEqual(['busy', 7]);
  serve({ '/api/traces?': { traces: [row('a')] } });
  await press(button('Retry'));
  expect(rows().length).toBe(1);
  await show({ '/api/traces?': new Error('down') });
  expect([$('.telemetry-error-banner').textContent, rows().length]).toEqual(['Refresh failed: down — showing last good snapshot.Retry', 1]);
  await show({ '/api/traces?': { traces: [row('a')] }, '/api/traces/rollups': new Error('no totals') });
  expect($('.telemetry-error-banner').textContent).toContain('no totals');
});

test('says how to turn tracing on', async () => {
  await show({ '/api/traces?': { enabled: false } }, { params: { trace_id: 't-1' } });
  expect($('.badge').textContent).toBe('Disabled');
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(0, null, undefined);
});
