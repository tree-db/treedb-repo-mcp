import test from 'node:test';
import assert from 'node:assert/strict';

import * as components from '../components.js';
import { createStore, parseRoute, buildURL } from '../state.js';
import { runLink } from './agents.js';
import runsView, {
  buildRunsQuery, costCell, errorCell, linkWindow, localInput, rangeSeconds, runTitle, runsWindow, sourceNotes,
} from './runs.js';
import { outcomeNotes, outcomeNumbers } from './run-outcomes.js';

class FakeNode {
  constructor() { this.childNodes = []; }
  appendChild(child) { this.childNodes.push(child); return child; }
  replaceChildren(...nodes) { this.childNodes = nodes; }
  get textContent() { return this.text ?? this.childNodes.map((c) => c.textContent).join(''); }
  set textContent(v) { this.childNodes = v ? [new FakeText(v)] : []; }
  all() { return this.childNodes.flatMap((c) => [c, ...c.all()]); }
  querySelectorAll() { return []; }
  contains() { return false; }
}
class FakeText extends FakeNode {
  constructor(text) { super(); this.text = String(text); }
}
class FakeElement extends FakeNode {
  constructor(tag) {
    super();
    Object.assign(this, { tagName: tag, attrs: {}, dataset: {}, listeners: {}, className: '', value: '', hidden: false });
  }
  setAttribute(k, v) { this.attrs[k] = v; if (k === 'hidden') this.hidden = true; if (k === 'value') this.value = v; }
  getAttribute(k) { return this.attrs[k] ?? null; }
  addEventListener(type, fn) { this.listeners[type] = fn; }
  fire(type, extra = {}) { return this.listeners[type]({ target: this, preventDefault() {}, ...extra }); }
}
globalThis.Node = FakeNode;
globalThis.document = {
  activeElement: null,
  createElement: (tag) => new FakeElement(tag),
  createTextNode: (text) => new FakeText(text),
};

const NOW = Math.floor(Date.now() / 1000);
const complete = [{ name: 'agents', state: 'complete' }, { name: 'traces', state: 'complete' }, { name: 'mcp_calls', state: 'complete' }];
const run = (over = {}) => ({
  key: 'session:11111111-aaaa', session_id: '11111111-aaaa-bbbb', agents: [], repos: [], models: [], clients: [],
  traces: 0, trace_errors: 0, mcp_calls: 0, mcp_errors: 0, ...over,
});
const answer = (runs, over = {}) => ({
  runs, total: runs.length, limit: 50, offset: 0, since: '2030-01-01T00:00:00Z', until: '2030-01-02T00:00:00.5Z',
  sources: complete, unlisted_mcp_calls: 0, facets: { repo: [], client: [], model: [], status: [] }, ...over,
});

// Connects the view to the real store, as the shell does.
function start(url, reply, save = async () => ({})) {
  const store = createStore(parseRoute('/dashboard', url));
  const root = new FakeElement('div');
  const requests = [];
  const left = [];
  const posts = [];
  let summary = '';
  let done = Promise.resolve();
  const ctx = () => ({
    root,
    state: store.getState(),
    api: { get: async (path) => { requests.push(path); return reply(path); }, post: async (path, body) => { posts.push([path, body]); return save(body); } },
    ui: {
      ...components,
      setSearchSummary: (shown, total) => { summary = `${shown}/${total}`; },
      navigate: (view, opts) => { if (view === 'runs') store.navigate(view, opts); else left.push([view, opts]); },
    },
  });
  store.subscribe((_st, changed) => {
    if (Object.keys(changed).some((k) => ['repo', 'window', 'params'].includes(k))) done = runsView.refresh(ctx());
    else if ('search' in changed) runsView.onSearch(ctx());
  });
  runsView.mount(ctx());
  done = runsView.refresh(ctx());
  const settle = async () => { let last; do { last = done; await last; } while (last !== done); };
  const button = (text) => root.all().find((n) => n.tagName === 'button' && n.textContent === text);
  const filter = (name) => root.all().find((n) => n.dataset?.filter === name);
  return { store, root, requests, left, posts, refresh: () => { done = runsView.refresh(ctx()); return done; }, settle, button, filter, summary: () => summary, url: () => buildURL('/dashboard', store.getState()) };
}

test('the request follows the window, the filters and the page', () => {
  const q = (state) => new URLSearchParams(buildRunsQuery({ window: '24h', repo: '', search: '', params: {}, ...state }).split('?')[1]);
  assert.equal(q({}).toString(), 'window=24h&limit=50');
  assert.equal(q({ window: 'all' }).get('window'), '30d');
  assert.equal(q({ window: '15m' }).get('window'), '1h');
  assert.match(runsWindow('all').note, /30d/);
  const all = q({ repo: 'example/one', search: ' x ', params: { client: 'c', model: 'm', agent: 'a', status: 'none', page: '3', end: 'E' } });
  assert.equal(all.toString(), 'window=24h&until=E&repo=example%2Fone&client=c&model=m&agent=a&status=none&q=x&limit=50&offset=100');
  const custom = q({ params: { since: '10', until: '20', page: '2' } });
  assert.deepEqual([custom.get('window'), custom.get('since'), custom.get('until'), custom.get('offset')], [null, '10', '20', '50']);
  assert.equal(q({ params: { page: 'x' } }).get('offset'), null);
});

test('a run always has a title', () => {
  assert.equal(runTitle(run({ title: '<user_query>Fix it</user_query>' })), 'Fix it');
  assert.equal(runTitle(run()), 'Session 11111111-aaaa…');
  assert.equal(runTitle(run({ session_id: undefined, agents: [{ agent_id: 'a1', registered: true }] })), 'a1');
  assert.equal(runTitle(run({ session_id: undefined, trace_id: 'abc' })), 'Trace abc');
  assert.equal(runTitle(run({ session_id: undefined, mcp_session_id: 't-1' })), 'MCP session t-1');
});

test('costs and errors say when they are unknown or can be too low', () => {
  const full = answer([]);
  const part = answer([], { sources: [{ name: 'traces', state: 'partial' }] });
  assert.equal(costCell(run(), full).text, '—');
  assert.equal(costCell(run({ cost_usd: 0 }), full).text, '$0.00');
  assert.equal(costCell(run({ cost_usd: 1.5, cost_estimated: true }), full).text, '~$1.500');
  assert.match(costCell(run({ cost_usd: 1.5, cost_estimated: true }), full).title, /Estimated/);
  assert.equal(costCell(run({ cost_usd: 1.5 }), part).text, '$1.500+');
  const errors = errorCell(run({ trace_errors: 2, mcp_errors: 1 }), full);
  assert.deepEqual([errors.text, errors.title], ['3', '2 trace errors, 1 failed MCP call']);
  assert.equal(errorCell(run(), part).text, '0+');
});

test('notes name each source that is not complete', () => {
  const notes = sourceNotes(answer([], {
    unlisted_mcp_calls: 1,
    sources: [{ name: 'agents', state: 'hidden' }, { name: 'traces', state: 'partial', complete_since: 'T' }, { name: 'mcp_calls', state: 'missing' }],
  }), (t) => `<${t}>`);
  assert.equal(notes.length, 4);
  assert.match(notes[0], /before <T> were read/);
  assert.match(notes[1], /not recorded/);
  assert.match(notes[2], /Your access/);
  assert.equal(notes[3], '1 MCP call names no session and is not listed.');
  assert.deepEqual(sourceNotes(answer([]), String), []);
});

test('links open a window that holds the run', () => {
  const state = (window, params = {}) => ({ window, params });
  assert.equal(linkWindow(run({ first_activity_at: NOW - 60 }), state('24h'), NOW), '24h');
  assert.equal(linkWindow(run({ first_activity_at: NOW - 2 * 86400 }), state('24h'), NOW), '7d');
  assert.equal(linkWindow(run({ first_activity_at: NOW - 90 * 86400 }), state('24h'), NOW), '30d');
  assert.equal(linkWindow(run({ first_activity_at: NOW - 60 }), state('30d', { since: '1', until: '2' }), NOW), '1h');
  assert.deepEqual(runLink({ agent_id: 'a', session_id: '11111111-aaaa-bbbb', last_seen_at: NOW - 90000 }, '1h', NOW),
    { repo: '', search: '11111111-aaaa-bbbb', window: '7d', params: { agent: 'a' } });
  assert.equal(runLink({ agent_id: 'a', session_id: 'default' }, '24h', NOW).search, '');
});

test('a custom range needs two times in order', () => {
  assert.ok(rangeSeconds('', '2030-01-01T10:00').error);
  assert.ok(rangeSeconds('2030-01-01T10:00', '2030-01-01T10:00').error);
  const ok = rangeSeconds('2030-01-01T10:00', '2030-01-01T11:00');
  assert.equal(ok.until - ok.since, 3600);
});

test('rows show the status, quiet runs and links', async () => {
  const rows = [
    run({ title: 'Quiet one', status: 'working', quiet: true, last_activity_at: NOW - 900, last_seen_at: NOW, first_activity_at: NOW - 1000, traces: 2, trace_session_id: 'Stored-ID', mcp_session_id: 'call-id', mcp_calls: 1, agents: [{ agent_id: 'a1', registered: true }, { agent_id: 'a2' }], repos: ['example/one', 'example/two'] }),
    run({ title: 'Heartbeat only', status: 'working', last_seen_at: NOW }),
    run({ title: 'Trace only', session_id: undefined, trace_id: 't9', traces: 1, last_activity_at: NOW }),
  ];
  const page = start('?view=runs', () => answer(rows));
  await page.settle();
  const [quiet, heartbeat, trace] = page.root.all().filter((n) => n.tagName === 'tr').slice(1).map((n) => n.textContent);
  assert.match(quiet, /WorkingQuiet|Working Quiet/);
  assert.match(quiet, /Last model or tool event/);
  assert.match(quiet, /example\/oneexample\/two/);
  assert.match(quiet, /a1a2/);
  assert.match(heartbeat, /Activity not known/);
  assert.doesNotMatch(heartbeat, /Quiet/);
  assert.match(trace, /No agent registered/);
  assert.equal(page.summary(), '3/3');
  for (const row of page.root.all().filter((n) => n.tagName === 'tr').slice(1)) {
    assert.ok(row.dataset.row, 'a refresh finds the focused control by its row');
    const targets = row.all().filter((n) => n.tagName === 'button').map((n) => n.dataset.target);
    assert.equal(new Set(targets).size, targets.length);
    assert.ok(targets.every(Boolean));
  }

  page.button('2 traces').fire('click');
  page.button('1 MCP call').fire('click');
  page.button('a1').fire('click');
  page.button('1 trace').fire('click');
  assert.deepEqual(page.left.map(([view, o]) => [view, o.subview, o.params, o.search]), [
    ['telemetry', 'traces', { session_id: 'Stored-ID' }, ''],
    ['telemetry', 'sessions', { session_id: 'call-id' }, ''],
    ['agents', undefined, undefined, 'a1'],
    ['telemetry', 'traces', { trace_id: 't9' }, ''],
  ]);
});

test('without agent data a missing status is not called unregistered', async () => {
  const page = start('?view=runs', () => answer([run({ traces: 1 })], { sources: [{ name: 'agents', state: 'hidden' }, ...complete.slice(1)] }));
  await page.settle();
  assert.doesNotMatch(page.root.textContent, /No agent registered/);
});

test('pages keep the end of the first one, and a filter goes back to page 1', async () => {
  const page = start('?view=runs', (path) => {
    const offset = Number(new URLSearchParams(path.split('?')[1]).get('offset') || 0);
    return answer([run()], { total: 120, total_partial: true, offset, facets: { repo: [], client: [], model: [{ value: 'm1', count: 4 }], status: [{ value: 'none', count: 2 }] } });
  });
  await page.settle();
  assert.match(page.root.textContent, /1–1 of 120\+/);
  page.button('Older').fire('click');
  await page.settle();
  assert.match(page.requests.at(-1), /until=2030-01-02T00%3A00%3A00\.5Z.*offset=50/);
  assert.match(page.url(), /page=2&end=2030/);

  assert.match(page.filter('model').textContent, /m1 \(4\)/);
  assert.match(page.filter('status').textContent, /No agent registered \(2\)/);
  page.filter('model').value = 'm1';
  page.filter('model').fire('change');
  await page.settle();
  assert.match(page.requests.at(-1), /model=m1&limit=50$/);
  assert.doesNotMatch(page.url(), /page=|end=/);
  assert.equal(page.filter('model').value, 'm1');

  // The header changes the repo without knowing about pages.
  page.button('Older').fire('click');
  await page.settle();
  page.store.setRepo('example/one');
  await page.settle();
  assert.match(page.requests.at(-1), /repo=example%2Fone&model=m1&limit=50$/);
});

test('a link to a later page is opened as it is', async () => {
  const page = start('?view=runs&page=2&end=E&status=none', () => answer([run()], { offset: 50, total: 51 }));
  await page.settle();
  assert.deepEqual(page.requests, ['/api/runs?window=24h&until=E&status=none&limit=50&offset=50']);
});

test('a custom range is used until a window is chosen', async () => {
  const page = start('?view=runs&since=100&until=200', () => answer([run()]));
  await page.settle();
  assert.match(page.requests.at(-1), /^\/api\/runs\?since=100&until=200&/);
  assert.equal(page.button('Custom').attrs['aria-pressed'], 'true');
  page.button('24h').fire('click');
  await page.settle();
  assert.match(page.requests.at(-1), /window=24h/);
  assert.equal(page.button('24h').attrs['aria-pressed'], 'true');

  const other = start('?view=runs&since=100&until=200', () => answer([run()]));
  await other.settle();
  other.store.setWindow('7d'); // in the page header
  await other.settle();
  assert.match(other.requests.at(-1), /window=7d/);
  assert.doesNotMatch(other.url(), /since/);
});

test('the time fields show seconds and ISO times of an address', () => {
  const at = Date.parse('2030-01-01T10:05:00Z');
  const local = localInput(String(at / 1000));
  assert.equal(new Date(local).getTime(), at);
  assert.equal(localInput('2030-01-01T10:05:00Z'), local);
  assert.equal(localInput('soon'), '');
});

test('empty, failed and stale lists say so', async () => {
  let reply = () => answer([]);
  const page = start('?view=runs', () => reply());
  await page.settle();
  assert.match(page.root.textContent, /No runs in this period/);
  page.store.navigate('runs', { params: { model: 'x' } });
  await page.settle();
  assert.match(page.root.textContent, /No runs match these filters/);

  reply = () => answer([run({ title: 'Kept row' })]);
  page.store.navigate('runs', { params: { model: 'x' } });
  await page.settle();
  reply = () => { throw new Error('Server is busy'); };
  page.store.navigate('runs', { params: { model: 'x' } });
  await page.settle();
  assert.match(page.root.textContent, /Server is busy The list is from the last successful refresh.*Kept row|Server is busy.*Kept row/);
  page.store.navigate('runs', { params: { model: 'y' } });
  await page.settle();
  assert.match(page.root.textContent, /Unable to load this section/);
  assert.doesNotMatch(page.root.textContent, /Kept row/);
});

test('a late answer does not replace a newer one', async () => {
  const waiting = [];
  const page = start('?view=runs', () => new Promise((resolve) => { waiting.push(resolve); }));
  page.store.navigate('runs', { params: { model: 'new' } });
  waiting[1](answer([run({ title: 'Second answer' })]));
  waiting[0](answer([run({ title: 'First answer' })]));
  await page.settle();
  await new Promise((resolve) => { setTimeout(resolve, 5); });
  assert.match(page.root.textContent, /Second answer/);
  assert.doesNotMatch(page.root.textContent, /First answer/);
});

const outcomeOf = (over = {}, states = {}) => ({
  rated: 0, good: 0, merged_prs: 0, merged_runs: 0, merged_runs_without_cost: 0, text_allowed: true,
  sources: ['pull_requests', 'ratings', 'reviews'].map((name) => ({ name, state: states[name] || 'complete' })), ...over,
});
const numbers = (over, more) => outcomeNumbers(answer([], { outcome: outcomeOf(over), ...more })).map((n) => `${n.label}: ${n.value} (${n.detail})`);

test('numbers show what they count and are never more exact than known', () => {
  assert.deepEqual(numbers({}), []);
  assert.deepEqual(numbers({ rated: 3, good: 2 }), ['Success rate: 66.7% (2 good of 3 rated runs)']);
  assert.deepEqual(numbers({ rated: 1 }, { total_partial: true }), ['Success rate: 0% (0 good of 1 rated run. Not all runs were read.)']);
  assert.deepEqual(numbers({ merged_prs: 2, merged_runs: 3, merged_cost_usd: 3 }), ['Cost per merged pull request: $1.500 (2 pull requests, 3 runs)']);
  assert.deepEqual(numbers({ merged_prs: 1, merged_runs: 1, merged_cost_usd: 0 }), ['Cost per merged pull request: $0.00 (1 pull request, 1 run)']);
  assert.deepEqual(numbers({ merged_prs: 1, merged_runs: 1, merged_runs_without_cost: 1, partial: true }), ['Cost per merged pull request: Not known (1 pull request, 1 run)']);
  assert.deepEqual(numbers({ merged_prs: 1, merged_runs: 2, merged_runs_without_cost: 1, merged_cost_usd: 1, cost_estimated: true, partial: true }),
    ['Cost per merged pull request: ~$1.000 (1 pull request, 2 runs. Estimated. Partial, the real number can differ. 1 run has no known cost)']);
});

test('notes say why links or ratings are missing', () => {
  const notes = (over, states) => outcomeNotes(answer([], { outcome: outcomeOf(over, states) }));
  assert.deepEqual(notes(), []);
  assert.match(notes({}, { pull_requests: 'hidden' })[0], /Your access/);
  assert.match(notes({}, { pull_requests: 'partial' })[0], /Not all/);
  assert.match(notes({ repos_without_prs: 1 })[0], /1 repo that/);
  assert.deepEqual(outcomeNotes(answer([])), []);
});

test('a row shows links with their state, and uncertain ones as uncertain', async () => {
  const link = (number, over) => ({ repo: 'example/one', number, url: `https://github.com/example/one/pull/${number}`, state: 'merged', certain: true, ...over });
  const page = start('?view=runs', () => answer([
    run({ key: 'a', links: [link(1, { findings: 2, findings_outdated: true }), link(2, { state: 'open', certain: false, reason: 'task_ref_only' }), link(3, { findings: 0, url: 'javascript:alert(1)' }), link(4)] }),
    run({ key: 'b' }),
  ], { outcome: outcomeOf() }));
  await page.settle();
  const [a, b] = page.root.all().filter((n) => n.tagName === 'tr').slice(1);
  assert.match(a.textContent, /#1 Merged2 findings \(older commit\), CI not known#2 OpenUncertain linkNo review, CI not known#3 MergedNo findings, CI not knownand 1 more/);
  assert.deepEqual(a.all().filter((n) => n.tagName === 'a').map((n) => n.attrs.href), ['https://github.com/example/one/pull/1', 'https://github.com/example/one/pull/2']);
  assert.match(b.textContent, /No link known/);
});

test('the rating form keeps what is typed over a refresh, an error and closing it by accident', async () => {
  let rating;
  let save = async () => { throw new Error('Server is busy'); };
  const page = start('?view=runs', () => answer([run({ rating })], { outcome: outcomeOf() }), (body) => save(body));
  const field = (id) => page.root.all().find((n) => n.attrs?.id === id);
  const type = (id, value) => { field(id).value = value; field(id).fire('input'); };
  const choose = (value) => page.root.all().find((n) => n.dataset?.rating === value).fire('change');
  const submit = async () => { field('runNote') && page.root.all().find((n) => n.tagName === 'dialog').childNodes[0].fire('submit'); await new Promise((r) => { setTimeout(r); }); await page.settle(); };
  await page.settle();
  page.button('Rate').fire('click');
  choose('good');
  type('runLabels', ' fast, , docs ');
  type('runNote', 'Typed text');
  const before = field('runNote');
  await page.refresh();
  assert.equal(field('runNote'), before, 'a refresh must not rebuild the form');

  await submit();
  assert.match(page.root.textContent, /Not saved: Server is busy/);
  assert.equal(field('runNote').value, 'Typed text');
  page.root.all().find((n) => n.tagName === 'dialog').fire('close'); // the Escape key
  assert.equal(field('runNote'), undefined);
  page.button('Rate').fire('click');
  assert.equal(field('runNote').value, 'Typed text');

  save = async (body) => { rating = { rating: body.rating, labels: body.labels, note: body.note }; };
  await submit();
  assert.deepEqual(page.posts.at(-1), ['/api/runs/rating', {
    key: 'session:11111111-aaaa', since: '2030-01-01T00:00:00Z', until: '2030-01-02T00:00:00.5Z', rating: 'good', labels: ['fast', 'docs'], note: 'Typed text',
  }]);
  assert.equal(field('runNote'), undefined);
  assert.match(page.root.textContent, /Goodfast, docsTyped textEdit/);

  page.button('Edit').fire('click');
  type('runNote', 'Other');
  page.button('Cancel').fire('click');
  page.button('Edit').fire('click');
  assert.equal(field('runNote').value, 'Typed text', 'Cancel drops the change');
  save = async () => { rating = undefined; };
  page.button('Remove').fire('click');
  await new Promise((r) => { setTimeout(r); });
  await page.settle();
  assert.deepEqual(Object.keys(page.posts.at(-1)[1]), ['key', 'since', 'until']);
  assert.ok(page.button('Rate'));
});

test('one save is sent, and a caller without access to text cannot send any', async () => {
  let finish;
  const page = start('?view=runs', () => answer([run({ rating: { rating: 'bad', note_hidden: true } })], { outcome: outcomeOf({ text_allowed: false }) }),
    () => new Promise((resolve) => { finish = resolve; }));
  await page.settle();
  assert.match(page.root.textContent, /Has text you cannot see/);
  page.button('Edit').fire('click');
  assert.match(page.root.textContent, /stay as they are/);
  const form = page.root.all().find((n) => n.tagName === 'dialog').childNodes[0];
  form.fire('submit');
  form.fire('submit');
  assert.equal(page.posts.length, 1);
  assert.deepEqual(Object.keys(page.posts[0][1]), ['key', 'since', 'until', 'rating']);
  assert.equal(page.button('Save').attrs['aria-disabled'], 'true');
  assert.equal(page.button('Save').attrs.disabled, undefined);
  finish({});
  await new Promise((r) => { setTimeout(r); });
});

test('without a store for ratings nothing can be rated', async () => {
  const page = start('?view=runs', () => answer([run()], { outcome: outcomeOf({}, { ratings: 'missing', pull_requests: 'missing' }) }));
  await page.settle();
  assert.equal(page.button('Rate'), undefined);
  assert.doesNotMatch(page.root.textContent, /No link known/);
});

test('an answer for the page before it was left does not fill the new one', async () => {
  const waiting = [];
  start('?view=runs', () => new Promise((resolve) => { waiting.push(resolve); }));
  runsView.unmount();
  const page = start('?view=runs', async () => answer([run({ title: 'New page' })]));
  await page.settle();
  waiting[0](answer([run({ title: 'Page before' })]));
  await new Promise((resolve) => { setTimeout(resolve, 5); });
  assert.match(page.root.textContent, /New page/);
  assert.doesNotMatch(page.root.textContent, /Page before/);
});
