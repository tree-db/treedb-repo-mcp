import { afterEach, expect, test, vi } from 'vitest';
import page from '../src/pages/telemetry';
import { inFrame, later, tick } from './tools';

const t = inFrame(page as any, { window: '24h', subview: 'calls' });
const { $, $$, api, at, texts, ui } = t;
const NOW = Math.floor(Date.now() / 1000);
const call = (id: string, more = {}) => ({ id, tool: 'search_code', created_at: NOW - 60, hits: 2, latency_ms: 12, repo: 'org/one', query_preview: `{"query":"about ${id}"}`, ...more });
const calls = (...events: object[]) => ({ '/api/events': { events } });
const SUMMARY = {
  tool_descriptions: { search_code: 'Finds code', find_symbol: 'Finds names' },
  overview: {
    tool_health: [
      { tool: 'find_symbol', count: 30, errors: 3, error_rate_pct: 10, p50_ms: 9, p95_ms: 40, total_req_tokens: 10, total_resp_tokens: 20 },
      { tool: 'search_code', count: 80, errors: 0, error_rate_pct: 0, zero_hits: 3, p50_ms: 15, p95_ms: 85, total_req_tokens: 1, total_resp_tokens: 2 },
    ],
    failure_groups: [{ error_type: 'timeout', tool: 'find_symbol', count: 3, last_seen_at: NOW, sample_error: 'deadline <b>exceeded</b>' }],
    client_breakdown: [{ client_name: 'codex', harness: 'cli', count: 5, errors: 1, error_rate_pct: 20 }, { client_name: 'codex', harness: 'app', count: 2 }],
    model_breakdown: [],
  },
};
const SESSIONS = { sessions: [{ session_id: 'S-1', agent_id: 'ann', client_name: 'codex', repos: ['org/one'], call_count: 2, error_count: 1 }, { session_id: 'S-2', call_count: 1 }] };

// What the server says to each address that starts so. A function is called, an Error is thrown.
let server: Record<string, any> = {};
const answer = async (path: string) => {
  const [, said] = Object.entries(server).sort((a, b) => b[0].length - a[0].length).find(([start]) => path.startsWith(start))!;
  const got = typeof said === 'function' ? await said(path) : said;
  if (got instanceof Error) throw got;
  return got;
};
const serve = (answers: Record<string, any>) => {
  server = { '/api/events': { events: [] }, '/api/dashboard': SUMMARY, '/api/sessions': SESSIONS, ...server, ...answers };
  api.get.mockImplementation(answer);
  api.batch.mockImplementation(async (requests: { id: string; path: string }[]) => ({
    results: Object.fromEntries(await Promise.all(requests.map(async ({ id, path }) => [id, await answer(path).then((body) => ({ status: 200, body }), (err) => ({ status: 500, body: { error: err.message } }))]))),
  }));
};
const show = async (answers: Record<string, any> = {}, change = {}) => {
  serve(answers);
  await page.refresh(at(change));
  await tick();
};
const asked = (start = '/api') => [...api.batch.mock.calls.flatMap(([requests]) => requests.map((r: { path: string }) => r.path)), ...api.get.mock.calls.map(([path]) => path)].filter((path) => path.startsWith(start));
const press = async (what: HTMLElement) => { what.click(); await tick(); };
const type = async (label: string, value: string) => {
  const node = $<HTMLInputElement>(`input[aria-label="${label}"]`);
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(node, value);
  node.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
};
const typed = (label: string) => $<HTMLInputElement>(`input[aria-label="${label}"]`).value;
// What can be seen: a tab that is not shown stays in the page, hidden.
const seen = (css: string) => $$(css).filter((node) => !node.closest('[style*="display: none"]'));
const button = (name: string) => seen('button').find((b) => b.textContent === name)!;
const parts = () => seen('.telemetry-body > *');
const rows = () => seen('tbody tr').map((row) => row.textContent);
afterEach(() => { server = {}; });

test('calls: the most used tools, a line for each call, and what was kept of it', async () => {
  const bad = call('bad', { is_error: true, error_type: 'timeout', error_msg: 'too <i>late</i>', args_sanitized: '{"a":12345678901234567890}', response_preview: 'plain', fallback_note: 'second try' });
  await show(calls(bad, call('none', { zero_hits: true, hits: 0, model: 'm-1', client_name: 'codex', agent_id: 'ann' })));
  expect(asked()).toEqual(['/api/events?window=24h&limit=100', '/api/dashboard?compact=1&memory=skip&window=24h']);
  expect(texts('.tool-card-name')).toEqual(['search_code', 'find_symbol']);
  expect(rows()[0]).toMatch(/search_code.*org\/one.*too <i>late<\/i> · about bad.*12ms.*timeout/);
  expect(rows()[1]).toMatch(/about none.*codex · ann.*m-1.*0 hits/);
  expect(texts('[role="tab"]')[2]).toBe('Failure Groups1');
  expect($('a[download]').getAttribute('href')).toBe('/api/events?window=24h&limit=500&format=csv');
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(2, 2, 'calls');

  await press(button('Inspect'));
  expect(texts('.inspector-label')).toEqual(['Arguments', 'Query', 'Response Preview', 'Fallback Note', 'Error (timeout)']);
  expect($('pre').textContent).toBe('{"a":12345678901234567890}');
  const pre = $('pre');
  await show(calls(call('new'), bad));
  expect($('pre')).toBe(pre);
  expect($$('i, b')).toEqual([]);
});

test('a long text can be scrolled with the keyboard', async () => {
  const height = vi.spyOn(HTMLElement.prototype, 'scrollHeight', 'get').mockImplementation(function (this: HTMLElement) { return this.textContent!.length; });
  await show(calls(call('a', { args_sanitized: 'long', response_preview: '' })));
  await press(button('Inspect'));
  expect($$('pre').map((node) => node.tabIndex)).toEqual([0, 0]);
  height.mockReturnValue(0);
  await press(button('Hide'));
  await press(button('Inspect'));
  expect($$('pre').map((node) => node.tabIndex)).toEqual([-1, -1]);
  height.mockRestore();
});

test('calls: 30 at first, and a note when the server had more', async () => {
  await show(calls(...Array.from({ length: 100 }, (_, i) => call(`c${i}`))));
  expect(rows().length).toBe(30);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(30, 100, 'calls');
  for (let i = 0; i < 3; i++) await press(button(`Show more (${70 - 30 * i} remaining)`));
  expect(rows().length).toBe(100);
  expect($('.pagination-bar').textContent).toContain('Showing latest 100 matching calls');
  await press($('.tool-summary-card'));
  expect(rows().length).toBe(30);
});

test('filters are asked for when applied, and typing survives a refresh', async () => {
  await show(calls(call('a')));
  await type('Filter by agent ID', ' ann ');
  await show();
  expect(typed('Filter by agent ID')).toBe(' ann ');
  expect(asked('/api/events').at(-1)).not.toContain('agent_id');
  await press($('input[type="checkbox"]'));
  $('form').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  expect(asked('/api/events').at(-1)).toBe('/api/events?agent_id=ann&errors_only=true&window=24h&limit=100');
  expect(typed('Filter by agent ID')).toBe('ann');

  await press($('.tool-summary-card'));
  expect(asked('/api/events').at(-1)).toContain('tool=search_code');
  expect([typed('Filter by tool'), $('.tool-summary-card').className]).toEqual(['search_code', 'tool-summary-card is-active']);
  await press($('.tool-summary-card'));
  expect(asked('/api/events').at(-1)).not.toContain('tool=');
  await press(button('Clear filters'));
  expect(asked('/api/events').at(-1)).toBe('/api/events?window=24h&limit=100');
  expect(typed('Filter by agent ID')).toBe('');
  expect(button('Clear filters')).toBe(undefined);
});

test('calls of other filters or another project do not stay, those of another search do', async () => {
  await show(calls(call('a')));
  const next = later();
  serve({ '/api/events': () => next.promise });
  (page as any).onSearch(at({ search: 'x' }));
  await new Promise((r) => setTimeout(r, 250));
  expect(asked('/api/events').at(-1)).toBe('/api/events?window=24h&q=x&limit=100');
  expect(rows().length).toBe(1);
  void page.refresh(at({ repo: 'org/two' }));
  await tick();
  expect([rows(), $$('.tool-summary-card'), seen('.skeleton-stack').length]).toEqual([[], [], 1]);
  expect(typed('Filter by tool')).toBe(''); // the filters can be used meanwhile
  next.done({ events: [call('b'), call('c')] });
  await tick();
  expect(rows().length).toBe(2);
});

test('an answer that comes late does not replace a newer one', async () => {
  const [first, second] = [later(), later()];
  serve({ '/api/events': (path: string) => (path.includes('tool=') ? second.promise : first.promise) });
  const old = page.refresh(at({}));
  await tick();
  second.done({ events: [call('new')] });
  await type('Filter by tool', 'search_code');
  await press(button('Apply'));
  expect(rows()[0]).toContain('about new');
  first.done({ events: [call('old')] });
  await old;
  expect(rows()[0]).toContain('about new');
});

test('a tab does not ask again for what is there, and leads to its calls', async () => {
  await show(calls(call('a')));
  await press(button('Inspect'));
  const before = asked().length;
  await press(button('Tool Health'));
  expect(ui.setSubview).toHaveBeenLastCalledWith('health');
  await show({}, { subview: 'health' });
  expect(rows()).toEqual([expect.stringMatching(/^search_codeFinds code800.*0%3/), expect.stringMatching(/^find_symbolFinds names30310\.0%/)]);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(2, 2, 'tools');
  await press(button('Tool'));
  expect(rows()[0]).toContain('find_symbol');
  await press(button('Tool ↑'));
  expect(rows()[0]).toContain('search_code');
  (page as any).onSearch(at({ search: 'names' }));
  expect(rows().length).toBe(1);
  await show({}, { subview: 'failures', search: 'deadline' });
  expect(rows()).toEqual([expect.stringContaining('deadline <b>exceeded</b>')]);
  await show({}, { subview: 'clients', search: '' });
  expect(rows().length).toBe(2);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(2, 2, 'entries');
  await show({}, { subview: 'calls' });
  expect(seen('.call-inspector-box').length).toBe(1);
  expect(asked().length).toBe(before);
  await show();
  expect(asked().length).toBe(before + 2); // the regular refresh

  await show({}, { subview: 'failures' });
  await press(button('Inspect calls'));
  expect(ui.setSubview).toHaveBeenLastCalledWith('calls');
  await show({}, { subview: 'calls' });
  expect(asked('/api/events').at(-1)).toBe('/api/events?tool=find_symbol&error_type=timeout&errors_only=true&window=24h&limit=100');
  await show({}, { subview: 'clients' });
  await press(seen('.link-btn')[0]);
  await show({}, { subview: 'calls' });
  expect(asked('/api/events').at(-1)).toContain('client_name=codex');
  await show({}, { subview: 'clients' });
  await press(button('Open Overview'));
  expect(ui.navigate).toHaveBeenLastCalledWith('home');
});

test('the keyboard keeps a place when what had the focus goes away', async () => {
  const host = () => t.root().firstElementChild;
  const use = async (name: string) => { button(name).focus(); await press(button(name)); };
  await show(calls(...Array.from({ length: 31 }, (_, i) => call(`c${i}`))));
  await use('Inspect');
  expect(document.activeElement).toBe(button('Hide'));
  await use('Show more (1 remaining)');
  expect(document.activeElement).toBe(host());
  await show({}, { subview: 'health' });
  await use('find_symbol');
  await show({}, { subview: 'calls' });
  expect(document.activeElement).toBe(host());
  await show({ '/api/sessions/calls': { calls: [] } }, { subview: 'sessions' });
  await press(button('S-1'));
  await use('Close');
  expect(document.activeElement).toBe(host());
});

test('a failed refresh keeps what is there and says so', async () => {
  await show({ '/api/events': new Error('busy'), '/api/dashboard': new Error('busy') });
  expect($('.error-state').textContent).toContain('busy');
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(0, null, undefined);
  serve({ ...calls(call('a')), '/api/dashboard': SUMMARY });
  await press(button('Retry'));
  expect(rows().length).toBe(1);

  await show({ '/api/events': new Error('busy') });
  expect($('.telemetry-error-banner').textContent).toContain('Refresh failed: busy — showing last good snapshot.');
  expect(rows().length).toBe(1);
  await show({}, { search: 'x' }); // the tools are known, the calls of this search are not
  expect([rows(), seen('.error-state').length, $$('.tool-summary-card').length]).toEqual([[], 1, 2]);
  await show({ '/api/dashboard': new Error('down') }, { subview: 'health', search: '' });
  await show();
  expect(seen('.telemetry-error-banner')[0].textContent).toContain('down');
  expect(rows().length).toBe(2);
  api.batch.mockRejectedValueOnce(new Error('offline'));
  await page.refresh(at({ window: '7d' }));
  expect(seen('.error-state')[0].textContent).toContain('offline');
});

test('sessions: the calls of one open below the list, those of a link above it', async () => {
  const of = later();
  await show({ '/api/sessions/calls': () => of.promise }, { subview: 'sessions' });
  expect(asked()).toEqual(['/api/sessions?window=24h&limit=50']);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(2, 2, 'sessions');
  await press(button('S-1'));
  expect($('.row-selected').textContent).toContain('S-1');
  expect(parts().map((node) => node.className)).toEqual(['panel-card', 'panel-card session-drawer']);
  of.done({ calls: Array.from({ length: 200 }, (_, i) => call(`s${i}`)) });
  await tick();
  expect($('.session-drawer').textContent).toContain('The newest 200 calls.');
  await press($('.session-drawer td button'));
  await show();
  expect($$('.session-drawer .call-inspector-box').length).toBe(1);
  expect(asked('/api/sessions/calls')).toEqual(['/api/sessions/calls?session_id=S-1&window=24h']);
  await press(button('S-1'));
  expect(asked('/api/sessions/calls').length).toBe(2);
  await press(button('Close'));
  expect($('.session-drawer')).toBe(null);

  await show({ '/api/sessions/calls': { calls: [] } }, { params: { session_id: 'S-9' } });
  expect(parts().map((node) => node.dataset.drawerSession)).toEqual(['S-9', undefined]);
  expect($('.session-drawer').textContent).toContain('No calls recorded');
  await press(button('Close'));
  await show();
  expect($('.session-drawer')).toBe(null);
});

test('a linked session shows when the list fails, and its calls can be tried again', async () => {
  await show({ '/api/sessions': new Error('no list'), '/api/sessions/calls': new Error('no calls') }, { subview: 'sessions', params: { session_id: 'S-1' } });
  expect(texts('.error-detail')).toEqual(['no calls', 'no list']);
  serve({ '/api/sessions/calls': { calls: [call('a')] } });
  await press($('.session-drawer .error-state button'));
  expect(rows().length).toBe(1);
});

test('sessions: filters, and the calls of another project are read again', async () => {
  await show({ '/api/sessions/calls': { calls: [call('a')] } }, { subview: 'sessions' });
  await type('Filter sessions by client', 'codex');
  await show();
  await press(button('Apply'));
  expect(asked('/api/sessions?').at(-1)).toBe('/api/sessions?client=codex&window=24h&limit=50');
  await press(button('S-1'));
  await show({}, { repo: 'org/two' });
  expect(asked('/api/sessions/calls').at(-1)).toBe('/api/sessions/calls?session_id=S-1&window=24h&repo=org%2Ftwo');
  await show({}, { subview: 'calls' });
  await show({}, { subview: 'sessions' });
  expect(asked('/api/sessions/calls').length).toBe(2);
  expect(seen('.session-drawer').length).toBe(1);
  await press(button('Clear filters'));
  expect(asked('/api/sessions?').at(-1)).toBe('/api/sessions?repo=org%2Ftwo&window=24h&limit=50');
});

test('a server that only serves memory is not asked', async () => {
  await show({}, { overview: { mode: 'memory-serve' } });
  (page as any).onSearch(at({ search: 'x' }));
  await new Promise((r) => setTimeout(r, 250));
  expect($('.badge').textContent).toBe('Standalone Mode');
  expect(asked()).toEqual([]);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(0, null, undefined);
});
