import { beforeEach, expect, test, vi } from 'vitest';
import page from '../src/pages/knowledge';
import { inFrame, later, tick } from './tools';

const t = inFrame(page);
const { $, $$, api, at, button, texts, ui } = t;
const now = Math.floor(Date.now() / 1000);
let clock = 0;
beforeEach(() => { vi.spyOn(performance, 'now').mockImplementation(() => clock); });

const memory = (id: string, more = {}) => ({ id, repo: 'org/repo', title: `Title ${id}`, body: `Body ${id}`, kind: 'gotcha', tier: 'semantic', verification_status: 'unverified', updated_at: now - 120, ...more });
const entry = (id: string, more = {}) => ({ id, type: 'checkpoint', status: 'done', agent_id: `agent-${id}`, repo: 'org/repo', branch: 'main', task_ref: '#7', title: `Did ${id}`, summary: 'a summary', created_at: now - 120, ...more });
const many = <T,>(n: number, make: (id: string) => T) => Array.from({ length: n }, (_, i) => make(`m${i}`));
const answer = (...memories: object[]) => ({ memories, summary: { total: memories.length, verified_count: 1, unverified_count: 2, stale_count: 3, global_count: 4 } });
const show = async (body: unknown) => { api.get.mockResolvedValue(body); await page.refresh(t.frame); };
const showLog = (...entries: object[]) => { at({ subview: 'log' }); return show({ entries, counts: { total: 9, checkpoint: 1, handoff: 2, lease: 3, embed: 4 } }); };
const asked = () => api.get.mock.calls.at(-1)![0];
const data = (name: string, value?: string) => $<HTMLButtonElement>(value === undefined ? `[data-${name}]` : `[data-${name}="${value}"]`);
const press = async (node: HTMLElement) => { clock += 1000; node.click(); await tick(); };
const choose = async (node: HTMLElement, value: string) => { (node as HTMLSelectElement).value = value; node.dispatchEvent(new Event('change', { bubbles: true })); await tick(); };
const write = (node: HTMLElement, text: string) => { Object.getOwnPropertyDescriptor(Object.getPrototypeOf(node), 'value')!.set!.call(node, text); node.dispatchEvent(new Event('input', { bubbles: true })); };
// As Enter in a field does it: the browser presses the button that sends the form.
const submit = async (css: string) => { clock += 1000; $(`${css} [type=submit]`).click(); await tick(); };
const action = (name: string) => data('kb-action', name);

test('each tab asks only for its own list, and keeps it while the other one is open', async () => {
  expect([$$('.kb-body .skeleton-row').length, $('#memoryPanel').hidden, $('#turnsSection').hidden]).toEqual([5, false, true]);
  await show(answer(memory('a')));
  expect(asked()).toBe('/api/memories?limit=200');
  await press(data('subtab', 'log'));
  expect(ui.setSubview.mock.calls).toEqual([['log']]);
  await press(data('subtab', 'kb'));
  expect(ui.setSubview).toHaveBeenCalledTimes(1);
  await showLog(entry('x'));
  expect(asked()).toBe('/api/activity-log?window=7d&limit=200');
  expect([$('#memoryPanel').hidden, $('#turnsSection').hidden, data('subtab', 'log').getAttribute('aria-selected')]).toEqual([true, false, 'true']);
  expect(texts('#memoryPanel .kb-title-text')).toEqual(['Title a']);
  expect(ui.setSearchSummary.mock.calls.at(-1)).toEqual([1, 1, 'entries']);
  expect(ui.setSearchSummary.mock.calls.slice(1).some(([, , unit]) => unit === 'memories')).toBe(false);
  at({ subview: '' });
  await show(answer(memory('a')));
  expect(ui.setSearchSummary.mock.calls.at(-1)).toEqual([1, 1, 'memories']);
});

test('a memory with everything', async () => {
  const linked_commit_sha = '0123456789abcdef0123456789abcdef01234567';
  const m = memory('a', {
    namespace: 'team', stale_code_warning: true, stale_code_reason: 'moved', changed_paths: ['x.go', 'x.go'], linked_paths: ['y.go'], linked_symbols: ['Run'], linked_commit_sha,
    tags: ['one', 'two'], source_agent_id: 'worker', version: 3, injection_warning: true, injection_signals: ['ignore'], body: `<b>${'long '.repeat(60)}`,
  });
  await show({ ...answer(m, memory('b', { verification_status: 'owner_confirmed', repo: '', kind: '', tier: '', title: '', namespace: 'global', stale_code_warning: true }), memory('c', { verification_status: '', stale_code_warning: true, changed_paths: ['z.go'] })), summary: { total: 3, injection_flagged_count: 1 } });
  expect(texts('#memoryPanel .kb-summary-strip .badge')).toEqual(['Total 3', 'Verified 0', 'Unverified 0', 'Linked code changed 0', 'Global 0', 'Injection flagged 1']);
  expect(texts('.kb-drift summary')).toEqual(['Linked code changed (2 files)', 'Linked code changed', 'Linked code changed (1 file)']);
  expect(texts('.kb-drift-reason, .kb-drift .kb-chip')).toEqual(['moved', 'x.go', 'x.go', 'z.go']);
  expect($('.kb-body-preview').textContent).toMatch(/^<b>long .*…$/);
  expect($('.kb-title-row .badge').title).toBe('ignore');
  expect($$('tbody tr')[1].textContent).toBe('bDetailsBody bLinked code changedglobalfactsemanticowner_confirmed2m agoConfirmedInvalidate');
  expect(texts('.kb-scope-ns')).toEqual(['team']);
  expect($$('.sdot').map((dot) => dot.className)).toEqual(['sdot warn', 'sdot ok', 'sdot warn']);
  expect(texts('.kb-ver-stack .status-inline-text')).toEqual(['unverified', 'owner_confirmed', 'unverified']);
  await press(data('kb-expand', 'a'));
  expect([data('kb-expand', 'a').textContent, data('kb-expand', 'a').getAttribute('aria-expanded'), $$('.kb-body-preview').length]).toEqual(['Hide', 'true', 2]);
  expect(texts('.kb-full-body')).toEqual([m.body]);
  expect(texts('.kb-detail-group')).toEqual(['Linked filesy.go', 'SymbolsRun', 'Injection signalsignore']);
  expect(texts('.kb-meta-row > *')).toEqual(['id: a', 'commit: 01234567', 'by: worker', 'v3', 'tags: one, two']);
  expect($<HTMLAnchorElement>('.kb-meta-row a').href).toBe(`https://github.com/org/repo/commit/${linked_commit_sha}`);
  await show(answer(m));
  expect($$('.kb-full-body').length).toBe(1);
  expect(texts('#memoryPanel .kb-summary-strip .badge').length).toBe(5);
});

test('filters of the knowledge base', async () => {
  at({ overview: { repos_list: ['org/repo', { name: 'org/other' }, 'global'] } });
  await show(answer(memory('a')));
  const field = (name: string) => data('kb-filter', name);
  expect(texts('[data-kb-filter="repo"] option')).toEqual(['All Repos & Global', 'global', 'org/repo', 'org/other']);
  expect([$$('[data-kb-filter="kind"] option').length, $$('[data-kb-filter="tier"] option').length, $$('[data-kb-filter="verification"] option').length]).toEqual([9, 5, 5]);
  await choose(field('repo'), 'org/other');
  await choose(field('kind'), 'gotcha');
  await choose(field('tier'), 'handoff');
  await choose(field('verification'), 'unverified');
  await press(field('stale'));
  expect(asked()).toBe('/api/memories?repo=org%2Fother&kind=gotcha&tier=handoff&verification=unverified&stale_only=true&limit=200');
  expect(field('stale').getAttribute('aria-pressed')).toBe('true');
  at({ repo: 'org/new' });
  await show({ memories: [], summary: { total: 5 } });
  expect(asked()).toContain('repo=org%2Fnew&kind=gotcha');
  expect([(field('repo') as unknown as HTMLSelectElement).value, texts('[data-kb-filter="repo"] option').at(-1), $('.empty-title').textContent]).toEqual(['org/new', 'org/new', 'No memories match the current filters']);
  expect(ui.setSearchSummary.mock.calls.at(-1)).toEqual([0, 0, 'memories']);
  await choose(field('repo'), '');
  await show(answer());
  expect(asked()).not.toContain('repo=');
  page.unmount();
  page.mount(t.frame); // starts again with the project of the dashboard
  await show({ memories: [], summary: { total: 5 } });
  expect(asked()).toBe('/api/memories?repo=org%2Fnew&limit=200');
  expect(ui.setSearchSummary.mock.calls.at(-1)).toEqual([0, 0, 'memories']);
});

test('verifying once, and marking as wrong with a reason that a refresh does not take away', async () => {
  await show(answer(memory('a'), memory('b', { repo: '' })));
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await press(data('kb-verify', 'a'));
  await press(data('kb-verify', 'a'));
  expect(api.post.mock.calls).toEqual([['/api/memories/verify', { repo: 'org/repo', id: 'a', verification_status: 'owner_confirmed' }]]);
  slow.done({});
  await tick();
  expect([ui.emitToast.mock.calls, api.get.mock.calls.length]).toEqual([[['Memory marked owner_confirmed', 'ok']], 2]);
  await press(data('kb-invalidate', 'b'));
  expect(data('kb-invalidate', 'b').textContent).toBe('Cancel');
  write(data('kb-invalidate-reason', 'b'), ' old ');
  await show(answer(memory('b', { repo: '' }), memory('a')));
  expect((data('kb-invalidate-reason', 'b') as unknown as HTMLInputElement).value).toBe(' old ');
  api.post.mockRejectedValueOnce(new Error('not now'));
  await submit('.kb-invalidate-form');
  expect([ui.emitToast.mock.calls.at(-1), $$('.kb-invalidate-form').length]).toEqual([['not now', 'danger'], 1]);
  await submit('.kb-invalidate-form');
  expect(api.post.mock.calls.at(-1)).toEqual(['/api/memories/invalidate', { repo: 'global', id: 'b', reason: 'old' }]);
  expect([ui.emitToast.mock.calls.at(-1), $('.kb-invalidate-form')]).toEqual([['Memory invalidated', 'ok'], null]);
  await press(data('kb-invalidate', 'a'));
  await submit('.kb-invalidate-form');
  expect(api.post.mock.calls.at(-1)![1].reason).toBe('invalidated_via_dashboard');
  await press(data('kb-invalidate', 'a'));
  await press(data('kb-invalidate', 'a'));
  expect($('.kb-invalidate-form')).toBe(null);
});

test('adding a memory keeps the draft until it is saved', async () => {
  at({ repo: 'org/repo' });
  await show(answer());
  const form = $<HTMLFormElement>('.kb-add-form');
  const field = (name: string) => form.elements.namedItem(name) as HTMLInputElement;
  const error = () => ($('.kb-form-error').hidden ? '' : $('.kb-form-error').textContent);
  expect([form.hidden, field('kind').value]).toEqual([true, 'invariant']);
  await press(action('toggle-add'));
  expect([form.hidden, field('repo').value]).toEqual([false, 'org/repo']);
  await submit('.kb-add-form');
  expect([error(), api.post.mock.calls.length]).toEqual(['Body is required.', 0]);
  field('title').value = 'T';
  field('linked_paths').value = 'a.go, ,b.go';
  field('body').value = ' text ';
  await choose(field('repo'), 'global');
  await show(answer(memory('a')));
  await press(button('Cancel'));
  expect([form.hidden, field('body').value]).toEqual([true, ' text ']);
  await press(action('toggle-add'));
  expect(field('repo').value).toBe('global');
  api.post.mockRejectedValueOnce(new Error('looks like a secret'));
  await submit('.kb-add-form');
  expect([error(), field('body').value, form.hidden]).toEqual(['looks like a secret', ' text ', false]);
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit('.kb-add-form');
  await submit('.kb-add-form');
  expect([error(), button('Save Knowledge').getAttribute('aria-disabled'), api.post.mock.calls.length]).toEqual(['', 'true', 2]);
  const reads = api.get.mock.calls.length;
  slow.done({});
  await tick();
  expect(api.post.mock.calls[1]).toEqual(['/api/memories/retain', { repo: 'global', kind: 'invariant', title: 'T', linked_paths: ['a.go', 'b.go'], body: 'text' }]);
  expect([form.hidden, field('title').value, field('linked_paths').value, field('body').value, api.get.mock.calls.length - reads]).toEqual([true, '', '', '', 1]);
  expect(ui.emitToast.mock.calls).toEqual([['Knowledge entry saved', 'ok']]);
});

test('consolidating: a look first, then for real, once at a time', async () => {
  at({ repo: 'org/repo' });
  await show(answer());
  const banner = () => $('[data-kb-consolidate-banner]');
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await press(action('consolidate-dry'));
  await press(action('consolidate-live'));
  expect(api.post.mock.calls).toEqual([['/api/memories/consolidate', { repo: 'org/repo', dry_run: true }]]);
  expect(action('consolidate-live').getAttribute('aria-disabled')).toBe('true');
  slow.done({ scanned: 9, duplicates_archived: 1, promotion_candidates: [1, 2], elapsed_ms: 12, actions: many(7, (id) => ({ action: 'archive', memory_id: id, reason: 'same' })) });
  await tick();
  expect($('.kb-banner-title').textContent).toBe('Dry-Run Preview (org/repo): scanned 9, duplicates archived 1, stale decayed 0, promotion candidates 2 · 12ms');
  expect([banner().className, $$('.kb-banner-actions li').length, $('.kb-banner-actions li').textContent, api.get.mock.calls.length]).toEqual(['kb-banner kb-banner-info', 5, 'archive: m0 (same)', 1]);
  api.post.mockResolvedValueOnce(null);
  await press(action('consolidate-live'));
  expect([banner().className, banner().textContent, api.get.mock.calls.length]).toEqual(['kb-banner kb-banner-ok', 'Consolidation Complete (org/repo): scanned 0, duplicates archived 0, stale decayed 0, promotion candidates 0×', 2]);
  api.post.mockRejectedValueOnce(new Error('busy'));
  await press(action('consolidate-live'));
  expect([banner().className, banner().textContent]).toEqual(['kb-banner kb-banner-danger', 'Consolidation failed: busy×']);
  expect(api.post.mock.calls.map((c) => c[1].dry_run)).toEqual([true, false, false]);
  expect(ui.emitToast.mock.calls).toEqual([['Consolidation complete', 'ok'], ['busy', 'danger']]);
  await press(button('×'));
  expect(banner()).toBe(null);
});

test('the activity log, its filters and its export', async () => {
  at({ search: 'word' });
  await showLog(entry('x', { next_action: 'more', files_touched: ['a.go', 'a.go'] }), entry('y', { type: '', status: '', agent_id: '', repo: '', branch: '', task_ref: ' ', title: '', summary: '' }), entry('z', { repo: '', branch: '', task_ref: 'a task' }));
  expect(texts('#turnsSection .kb-summary-strip .badge')).toEqual(['Total 9', 'Checkpoints 1', 'Handoffs 2', 'Leases 3', 'Embed 4']);
  expect(texts('#turnsSection tbody tr')).toEqual(['2m agocheckpointagent-xorg/repomain#7doneDid xa summaryNext: moreFiles touched (2)', '2m agoevent———', '2m agocheckpointagent-za taskdoneDid za summary']);
  expect($('#turnsSection .sdot').className).toBe('sdot ok');
  await press(data('log-files', 'x'));
  expect([data('log-files', 'x').textContent, data('log-files', 'x').getAttribute('aria-expanded'), $('.log-files-chips').textContent]).toEqual(['Hide files (2)', 'true', 'a.goa.go']);
  await choose(data('log-filter', 'type'), 'embed');
  await choose(data('log-filter', 'status'), 'done');
  data('log-filter', 'agent').focus();
  await choose(data('log-filter', 'agent'), ' me ');
  expect(asked()).toBe('/api/activity-log?type=embed&status=done&agent=me&window=7d&q=word&limit=200');
  expect(data('log-export-csv').getAttribute('href')).toBe('/api/activity-log?type=embed&status=done&agent=me&window=7d&q=word&limit=200&format=csv');
  at({ overview: { mode: 'memory-serve' }, window: 'all' });
  await showLog();
  expect(asked()).toBe('/api/activity-log?status=done&agent=me&q=word&limit=200');
  expect((data('log-filter', 'type') as unknown as HTMLSelectElement).value).toBe('');
  expect([$$('[data-log-filter="type"] option').length, $$('#turnsSection .kb-summary-strip .badge').length, $('#turnsSection .empty-title').textContent]).toEqual([4, 4, 'No activity entries in this window']);
  page.unmount();
  page.mount(t.frame);
  await showLog();
  expect(asked()).toBe('/api/activity-log?q=word&limit=200');
});

test('a refresh that fails keeps the rows, but rows of another filter are not shown as the answer', async () => {
  for (const [subview, body, css, text] of [['', answer(memory('a')), '#memoryPanel', 'Title a'], ['log', { entries: [entry('x')] }, '#turnsSection', 'Did x']] as const) {
    at({ subview });
    await show(body);
    api.get.mockRejectedValueOnce(new Error('down'));
    await page.refresh(t.frame);
    expect([$(`${css} .kb-inline-err-text`).textContent, $(css).textContent!.includes(text)]).toEqual(['down', true]);
    await press(button('Retry'));
    expect($(`${css} .kb-banner`)).toBe(null);
    api.get.mockRejectedValueOnce(new Error(''));
    at({ search: `other${subview}` });
    await page.refresh(t.frame);
    expect([$(`${css} .error-detail`).textContent, $(css).textContent!.includes(text)]).toEqual([subview ? 'Failed to load activity log' : 'Failed to load knowledge base', false]);
    expect(ui.setSearchSummary.mock.calls.at(-1)).toEqual([0, null]);
    await press(button('Retry'));
    expect($(css).textContent).toContain(text);
    expect(ui.setSearchSummary.mock.calls.at(-1)!.slice(0, 2)).toEqual([1, 1]);
  }
});

test('more rows on demand, and a note when the server has more', async () => {
  await show({ memories: many(60, memory), summary: { total: 70 } });
  expect([$$('#memoryPanel tbody tr').length, texts('#memoryPanel .pagination-bar')]).toEqual([25, ['Showing 25 of 60Show more (35 remaining)', 'Loaded the first 60 of 70 memories. Search or filter to find the rest.']]);
  expect(ui.setSearchSummary.mock.calls.at(-1)).toEqual([25, 70, 'memories']);
  await press(data('kb-filter', 'stale'));
  expect(ui.setSearchSummary.mock.calls.at(-1)).toEqual([25, 60, 'memories']);
  await press(data('kb-filter', 'stale'));
  at({ search: 'word' });
  await page.refresh(t.frame);
  expect(ui.setSearchSummary.mock.calls.at(-1)).toEqual([25, 60, 'memories']);
  await press(button('Show more (35 remaining)'));
  await page.refresh(t.frame);
  expect($$('#memoryPanel tbody tr').length).toBe(50);
  await choose(data('kb-filter', 'kind'), 'gotcha');
  expect([$$('#memoryPanel tbody tr').length, $$('#memoryPanel .pagination-bar').length]).toEqual([25, 1]);
  await choose(data('kb-filter', 'kind'), '');
  expect($$('#memoryPanel tbody tr').length).toBe(25);
  await showLog(...many(40, entry));
  expect($$('#turnsSection tbody tr').length).toBe(30);
  await press($('#turnsSection .pagination-bar button'));
  expect($$('#turnsSection tbody tr').length).toBe(40);
});

test('a search asks the server once the typing stops', async () => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  try {
    page.onSearch(at({ search: 'a' }));
    page.onSearch(at({ search: 'ab' }));
    expect(api.get).not.toHaveBeenCalled();
    api.get.mockResolvedValue(answer());
    vi.advanceTimersByTime(200);
    expect(api.get.mock.calls.map((c) => c[0])).toEqual(['/api/memories?q=ab&limit=200']);
  } finally { vi.useRealTimers(); }
});

test('nothing is said or asked after the page was left', async () => {
  for (const how of ['done', 'fail'] as const) {
    await show(answer(memory('a')));
    const all = [later(), later(), later()];
    for (const one of all) api.post.mockReturnValueOnce(one.promise);
    await press(data('kb-verify', 'a'));
    await press(action('consolidate-live'));
    ($<HTMLFormElement>('.kb-add-form').elements.namedItem('body') as HTMLInputElement).value = 'x';
    await submit('.kb-add-form');
    const reads = api.get.mock.calls.length;
    page.unmount();
    for (const one of all) if (how === 'done') one.done({}); else one.fail(new Error('late'));
    await tick();
    page.mount(t.frame);
    expect([api.get.mock.calls.length - reads, ui.emitToast.mock.calls]).toEqual([0, []]);
  }
  expect(api.post).toHaveBeenCalledTimes(6);
});

test('a key that is held down saves only once', async () => {
  await show(answer());
  await press(action('toggle-add'));
  const held = new KeyboardEvent('keydown', { key: 'Enter', repeat: true, bubbles: true, cancelable: true });
  button('Save Knowledge').dispatchEvent(held);
  expect(held.defaultPrevented).toBe(true);
});

test('what is open or typed in a row comes back with the row, and not after the page was left', async () => {
  const all = answer(memory('a', { stale_code_warning: true }), memory('b'));
  await show(all);
  await press(data('kb-expand', 'a'));
  await press(data('kb-invalidate', 'a'));
  write(data('kb-invalidate-reason', 'a'), 'wrong');
  const drift = $<HTMLDetailsElement>('.kb-drift');
  drift.open = true;
  drift.dispatchEvent(new Event('toggle'));
  await tick();
  await show(answer(memory('b')));
  expect([$('.kb-invalidate-form'), $('.kb-full-body')]).toEqual([null, null]);
  all.memories.push(memory('c', { stale_code_warning: true })); // a new row starts closed
  await show(all);
  const seen = () => [$$('.kb-invalidate-input').map((node) => (node as HTMLInputElement).value).join(), $$('.kb-full-body').length, $$('.kb-drift').filter((node) => (node as HTMLDetailsElement).open).length];
  expect(seen()).toEqual(['wrong', 1, 1]);
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit('.kb-invalidate-form');
  await show(answer(memory('b')));
  await show(all); // another row than the one that was sent
  expect(seen()).toEqual(['wrong', 1, 1]);
  api.get.mockRejectedValueOnce(new Error('down')); // so the list stays as it is
  slow.done({});
  await tick();
  expect(seen()).toEqual(['', 1, 1]);
  await show(all);
  expect(seen()).toEqual(['', 1, 1]);
  await showLog(entry('x', { files_touched: ['a.go'] }));
  await press(data('log-files', 'x'));
  await showLog();
  await showLog(entry('x', { files_touched: ['a.go'] }));
  expect($$('.log-files-chips').length).toBe(1);
  api.get.mockRejectedValueOnce(new Error('down'));
  at({ search: 'word' });
  await page.refresh(t.frame);
  at({ subview: '', search: '' });
  await show(all);
  expect([seen(), ui.setSearchSummary.mock.calls.at(-1)]).toEqual([['', 1, 1], [3, 3, 'memories']]);
  page.unmount();
  page.mount(t.frame);
  await show(all);
  expect(seen()).toEqual(['', 0, 0]);
});

test('an impatient second press does nothing', async () => {
  await show(answer(memory('a'), memory('b')));
  const click = async (node: HTMLElement, detail: number) => { node.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true, detail, clientX: 500, clientY: 300 })); await tick(); };
  clock += 1000;
  await click(action('consolidate-live'), 0);
  await click(action('consolidate-live'), 0);
  expect(api.post).toHaveBeenCalledTimes(1);
  await press(data('kb-invalidate', 'a'));
  await press(data('kb-invalidate', 'b'));
  await click(data('kb-invalidate-confirm', 'b'), 2); // the second half of a double click
  expect(api.post).toHaveBeenCalledTimes(1);
  await click(data('kb-invalidate-confirm', 'a'), 1);
  await click(data('kb-verify', 'b'), 1); // it is where the one before was
  await click(data('kb-invalidate-confirm', 'b'), 1);
  expect(api.post.mock.calls.slice(1).map((c) => [c[0], c[1].id])).toEqual([['/api/memories/invalidate', 'a']]);
  clock += 1000;
  await click(data('kb-verify', 'b'), 1);
  expect(api.post).toHaveBeenCalledTimes(3);
});

test('the focus stays on its row when another one comes above it', async () => {
  await show(answer(memory('a'), memory('b')));
  data('kb-verify', 'b').focus();
  await show(answer(memory('new'), memory('a'), memory('b')));
  expect(document.activeElement).toBe(data('kb-verify', 'b'));
});

test('an entry that is written while another one is saved stays', async () => {
  await show(answer());
  await press(action('toggle-add'));
  const [body, form] = [$<HTMLTextAreaElement>('[name=body]'), $('.kb-add-form')];
  for (const failed of [false, true]) {
    body.value = 'first';
    const slow = later();
    api.post.mockReturnValueOnce(slow.promise);
    await submit('.kb-add-form');
    body.value = 'second';
    const before = api.get.mock.calls.length;
    if (failed) slow.fail(new Error('disk full')); else slow.done({});
    await tick();
    expect([body.value, form.hidden, $('.kb-form-error').hidden, ui.emitToast.mock.calls.at(-1), api.get.mock.calls.length - before]).toEqual(['second', false, true, failed ? ['disk full', 'danger'] : ['Knowledge entry saved', 'ok'], failed ? 0 : 1]);
  }
});

test('a failed save is told also when the form was closed meanwhile', async () => {
  await show(answer());
  await press(action('toggle-add'));
  $<HTMLTextAreaElement>('[name=body]').value = 'text';
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit('.kb-add-form');
  await press(button('Cancel'));
  slow.fail(new Error('disk full'));
  await tick();
  expect(ui.emitToast.mock.calls).toEqual([['disk full', 'danger']]);
  await press(action('toggle-add'));
  expect([$<HTMLTextAreaElement>('[name=body]').value, $('.kb-form-error').textContent, $('.kb-form-error').hidden]).toEqual(['text', 'disk full', false]);
});

test('an entry stays when its project or kind was changed while it was saved', async () => {
  at({ overview: { repos_list: ['org/a'] } });
  await show(answer());
  await press(action('toggle-add'));
  const field = (name: string) => $<HTMLSelectElement>(`.kb-add-form [name=${name}]`);
  for (const [name, value] of [['repo', 'org/a'], ['kind', 'gotcha']]) {
    field('body').value = 'text';
    const slow = later();
    api.post.mockReturnValueOnce(slow.promise);
    await submit('.kb-add-form');
    await choose(field(name), value);
    slow.done({});
    await tick();
    expect([field('body').value, field(name).value, $('.kb-add-form').hidden]).toEqual(['text', value, false]);
  }
  expect(api.post.mock.calls.map(([, body]) => [body.repo, body.kind])).toEqual([['global', 'invariant'], ['org/a', 'invariant']]);
});

test('a draft keeps its project, and a new one takes that of the page', async () => {
  at({ overview: { repos_list: ['org/a'] } });
  await show(answer());
  const field = (name: string) => $<HTMLSelectElement>(`.kb-add-form [name=${name}]`);
  const toggle = () => press(action('toggle-add'));
  await toggle();
  await choose(field('repo'), 'org/a');
  field('body').value = 'text';
  await toggle();
  await toggle();
  expect([field('repo').value, field('body').value]).toEqual(['org/a', 'text']);
  await submit('.kb-add-form'); // it is saved, so the next one is new
  expect($('.kb-add-form').hidden).toBe(true);
  await toggle();
  expect(field('repo').value).toBe('global');
  await toggle();
  await choose(data('kb-filter', 'repo'), 'org/a');
  await toggle();
  expect(field('repo').value).toBe('org/a');
  await choose(data('kb-filter', 'repo'), ''); // not while it is open
  expect(field('repo').value).toBe('org/a');
});

test('a request that nobody waits for any more is stopped', async () => {
  const signals: AbortSignal[] = [];
  const stopped = () => signals.map((signal) => signal.aborted);
  api.get.mockImplementation((_: string, opts: { signal: AbortSignal }) => { signals.push(opts.signal); return new Promise(() => {}); });
  const frame = new AbortController();
  void page.refresh(t.frame, frame.signal);
  await choose(data('kb-filter', 'kind'), 'gotcha');
  expect(stopped()).toEqual([true, false]);
  void page.refresh(t.frame, frame.signal);
  frame.abort();
  expect(stopped()).toEqual([true, true, true]);
  void page.refresh(t.frame, frame.signal); // the frame has given up already
  expect(stopped().at(-1)).toBe(true);
  void page.refresh(t.frame);
  page.unmount();
  expect(stopped()).toEqual([true, true, true, true, true]);
  page.mount(t.frame);
});
