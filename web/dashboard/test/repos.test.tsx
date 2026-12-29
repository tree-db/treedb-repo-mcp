import { beforeEach, expect, test, vi } from 'vitest';
import page from '../src/pages/repos';
import { inFrame, later, tick } from './tools';

const t = inFrame(page as any);
const { $, $$, api, at, button, texts, ui } = t;
const now = Date.now();
const iso = (minutes: number) => new Date(now - minutes * 60_000).toISOString();
const repo = (name: string, more = {}) => ({ name, health: 'green', files_indexed: 5, symbol_count: 7, ...more });
const listOf = (...repos: object[]) => ({ repos });
const failure = (status: number, text: string) => Object.assign(new Error(text), { status });
const show = async (data: unknown = listOf(repo('org/a'), repo('org/b')), change = {}) => {
  if (data instanceof Error) api.get.mockRejectedValue(data); else api.get.mockResolvedValue(data);
  at(change);
  await page.refresh(t.frame);
};
const REVIEWS = { subview: 'reviews' };
const STORAGE = { subview: 'storage' };
const part = (body: object | null) => (body ? { status: 200, body } : { status: 500, body: { error: 'store down' } });
const showStorage = async (dash: object | null = {}, schema: object | null = {}, change = {}) => {
  api.batch.mockResolvedValue({ results: { dash: part(dash), schema: part(schema) } });
  at({ ...STORAGE, ...change });
  await page.refresh(t.frame);
};
const act = (name: string, of = '') => $<HTMLButtonElement>(`[data-action="${name}"]${of && `[data-repo="${of}"]`}`);
const row = (name: string) => $(`tr[data-row="${name}"]`);
const cells = (name: string) => [...row(name).children].slice(0, 5).map((td) => [...td.children].map((node) => node.textContent).join(' | '));
let clock = 0; // buttons wait a moment after they have changed
beforeEach(() => { vi.spyOn(performance, 'now').mockImplementation(() => clock); });
const press = async (node: HTMLElement) => { clock += 1000; node.click(); await tick(); };
const write = (css: string, text: string) => { $<HTMLInputElement>(css).value = text; };
const valueOf = (css: string) => $<HTMLInputElement>(css).value;
const submit = (form: string) => press($(`${form} [type=submit]`));
const paths = () => api.get.mock.calls.map((c) => c[0]);
const said = () => texts('#reposSection .repos-feedback');
const summary = () => ui.setSearchSummary.mock.calls.at(-1);

test('each tab asks for its own data', async () => {
  expect([$$('.skeleton-row').length, texts('[role=tab]'), $$('.repos-subview-body').length]).toEqual([5, ['Repositories', 'Auto Reviews', 'Embedding & Storage'], 1]);
  await show(listOf({ ...repo('Short'), github_repo: 'org/full' }), { window: '', subview: 'nonsense' });
  await show(undefined, { window: '7d', repo: 'org/a' });
  await show({}, { ...REVIEWS, repo: 'short' });
  expect(paths()).toEqual([
    '/api/dashboard?compact=1&memory=skip&window=24h', '/api/dashboard?compact=1&memory=skip&window=7d&repo=org%2Fa', '/api/auto-reviews?limit=50&repo=short',
  ]);
  await show(listOf({ ...repo('Short'), github_repo: 'org/full' }), { subview: 'list' });
  await show({}, REVIEWS);
  expect(paths().at(-1)).toBe('/api/auto-reviews?limit=50&repo=org%2Ffull');
  page.unmount();
  page.mount(t.frame);
  await show({}, REVIEWS);
  expect(paths().at(-1)).toBe('/api/auto-reviews?limit=50&repo=short');
  await show({}, { repo: '' });
  expect(paths().at(-1)).toBe('/api/auto-reviews?limit=50');
  await show(undefined, { subview: 'list' });
  await show({}, REVIEWS);
  expect($$('[role=tab]').map((tab) => tab.getAttribute('aria-selected'))).toEqual(['false', 'true', 'false']);
  expect($$('.repos-subview-body').map((body) => body.hidden)).toEqual([true, false]);
  await showStorage();
  expect(api.batch.mock.calls[0][0]).toEqual([{ id: 'dash', path: '/api/dashboard?compact=1&memory=skip' }, { id: 'schema', path: '/api/schema-health' }]);
  await press($('[data-subview=storage]'));
  expect(ui.setSubview).not.toHaveBeenCalled();
  await press($('[data-subview=list]'));
  expect(ui.setSubview.mock.calls).toEqual([['list']]);
});

test('nothing is asked in standalone mode', async () => {
  await show({}, { overview: { mode: 'memory-serve' } });
  expect([texts('h2'), $$('[role=tab]').length, paths(), summary()]).toEqual([['Repositories & Storage'], 0, [], [0, null]]);
});

test('a project with all its numbers, and one with hardly any', async () => {
  await show(listOf(
    repo('org/a', { indexed_sha: '1111111122', head_sha: '2222222233', lag_commits: 3, watcher_state: 'watching', last_repo_sync: iso(5), disk_mib: 2, doc_outlines_count: 4, queries_24h: 6, total_queries: 60, idle_days: 1.26, last_used_at: iso(120), health_reason: 'far behind', source_kind: 'corpus', embedding_state: 'failed' }),
    { name: 'org/b', health: 'error', pinned: true, indexed_sha: '3333333344', head_sha: '3333333355', embedding_state: 'ready' },
    repo('org/c', { files_indexed: 0, head_sha: '4444444455', embedding_state: 'disabled' }), repo('org/d', { indexed_sha: '5555555566', embedding_state: 'running' }), repo('org/e', { source_kind: 'corpus', embedding_state: 'disabled' }),
  ));
  expect([cells('org/d').slice(0, 2), cells('org/e')[0]]).toEqual([['org/d | embed: running', '55555555 | up to date · idle · —'], 'org/e | Corpus']);
  expect(cells('org/a')).toEqual(['org/a | Corpusembed: failed | far behind', '11111111 / 22222222 | 3 behind · watching · 5m ago', '2.0 MiB | 5 files · 7 syms | 4 outlines', '6 | 60 total', 'Idle 1.3d | 2h ago']);
  expect(cells('org/b')).toEqual(['org/b', '33333333 | up to date · idle · —', '0 B | 0 files · 0 syms', '0 | 0 total', 'Pinned']);
  expect(cells('org/c').slice(0, 2)).toEqual(['org/c', '44444444 | Empty index · idle · —']);
  expect([$$('.sdot').map((dot) => dot.className), $('.repos-subline .badge').className]).toEqual([['sdot ok', 'sdot danger', 'sdot ok', 'sdot ok', 'sdot ok'], 'badge badge-warn']);
  expect([texts('.repos-head-left .badge'), $('#ocrRuntimePill').title, summary()]).toEqual([['5', 'LightOnOCR-3: sleeping'], 'LightOnOCR-3', [5, 5, 'repos']]);
  await show({ repos: null, ocr_runtime: { state: 'Running', model: 'M', backend: 'b', pid: 3, wake_count: 2, idle_ttl: '5m', ocr_enabled_repos: 0 } });
  expect([texts('.empty-title'), $('#ocrRuntimePill').className, $('#ocrRuntimePill').title]).toEqual([['No repositories mounted'], 'badge badge-ok', 'M · backend: b · pid: 3 · wakes: 2 · idle TTL: 5m · OCR repos: 0']);
});

test('the search chooses from what is there', async () => {
  await show();
  page.onSearch(at({ search: 'ORG/B' }));
  expect([$$('tr[data-row]').map((tr) => tr.dataset.row), summary(), api.get.mock.calls.length]).toEqual([['org/b'], [1, 2, 'repos'], 1]);
  page.onSearch(at({ search: 'zzz' }));
  expect([texts('.empty-title'), summary()]).toEqual([['No repositories match the current filter'], [0, 2, 'repos']]);
  await new Promise((r) => setTimeout(r, 250));
  expect(api.get.mock.calls.length).toBe(1);
  await show(null, REVIEWS); // an empty answer is one, too
  expect([texts('#autoReviewsPanel .empty-title'), summary()]).toEqual([['No auto-review runs recorded yet'], [0, 0, 'reviews']]);
  ui.setSearchSummary.mockClear();
  await showStorage();
  expect(new Set(ui.setSearchSummary.mock.calls.map(([, , unit]) => unit))).toEqual(new Set(['items']));
  expect(summary()).toEqual([0, 0, 'items']);
  await show(undefined, { subview: 'list', search: '' });
  expect(summary()).toEqual([2, 2, 'repos']);
});

test('who may not change projects sees why', async () => {
  const off = () => $$('button').filter((b) => (b as HTMLButtonElement).disabled).map((b) => b.textContent);
  await show({ ...listOf(repo('org/a')), allow_repo_admin: false });
  expect(off()).toEqual(['+ Add GitHub Repo', '+ Mount Local Folder (--dir)', 'Add Repo', 'Mount Folder', 'Pin', 'Remove']);
  expect([...new Set($$('[type=submit]').map((b) => b.title))]).toEqual(['Requires allow_repo_admin = true in repos.toml']);
  expect([act('pin-repo').title, texts('.badge-warn').includes('Read-only')]).toEqual(['Requires allow_repo_admin = true in repos.toml', true]);
  await show({ items: [] }, REVIEWS);
  expect(off().slice(6)).toEqual(['Trigger Manual Review', 'Run Review']);
  await show({ ...listOf(repo('org/a')), allow_repo_admin: false }, { subview: 'list', overview: { allow_repo_admin: true } });
  expect([off(), act('pin-repo').title, act('remove-repo').title]).toEqual([[], 'Pin repository', 'Remove repository']);
});

test('a project is chosen, read again and pinned', async () => {
  await show(listOf(repo('org/a'), repo('org/b', { pinned: true })), { repo: 'org/b' });
  expect([texts('[data-action=scope-repo]'), act('scope-repo', 'org/b').className]).toEqual([['Scope', 'Scoped'], 'btn btn-sm btn-primary']);
  await press(act('scope-repo', 'org/a'));
  await press(act('scope-repo', 'org/b'));
  expect(ui.navigate.mock.calls).toEqual([['repos', { subview: 'list', repo: 'org/a' }], ['repos', { subview: 'list', repo: '' }]]);
  await press(act('sync-repo', 'org/a'));
  expect([said(), paths().length]).toEqual([['Synced org/a'], 2]);
  await press(act('pin-repo', 'org/a'));
  await press(act('pin-repo', 'org/b'));
  expect(api.post.mock.calls).toEqual([['/api/repos/sync', { repo: 'org/a' }], ['/api/repos/pin', { repo: 'org/a', pinned: true }], ['/api/repos/pin', { repo: 'org/b', pinned: false }]]);
  expect(ui.emitToast.mock.calls).toEqual([['Synced org/a', 'ok'], ['Pinned org/a', 'ok'], ['Unpinned org/b', 'ok']]);
  api.post.mockRejectedValueOnce(failure(409, 'already running'));
  await press(act('sync-repo', 'org/a'));
  expect([said(), $('.repos-feedback').getAttribute('role'), ui.emitToast.mock.calls.at(-1), paths().length]).toEqual([['HTTP 409: already running'], 'alert', ['HTTP 409: already running', 'danger'], 4]);
});

test('a project is removed only after a question, with what was checked for it', async () => {
  await show();
  await press(act('remove-repo', 'org/a'));
  await press($('[data-field=force][data-repo="org/a"]'));
  await press(act('remove-repo', 'org/b')); // another question, so nothing is checked
  expect([texts('.remove-confirm-bar > span'), $$('[data-field]').map((box) => (box as HTMLInputElement).checked)]).toEqual([['Remove org/b?'], [false, false]]);
  await press(act('remove-repo', 'org/b'));
  expect($('.remove-confirm-bar')).toBe(null);
  await press(act('remove-repo', 'org/b'));
  await press(act('cancel-remove'));
  expect([$('.remove-confirm-bar'), document.activeElement]).toEqual([null, act('remove-repo', 'org/b')]);
  await press(act('remove-repo', 'org/b'));
  const checked = () => $$('[data-field]').map((box) => (box as HTMLInputElement).checked);
  await press($('[data-field=force]'));
  await press($('[data-field=delete_data]'));
  expect(checked()).toEqual([true, true]);
  await press($('[data-field=force]'));
  expect(checked()).toEqual([false, true]);
  api.del.mockRejectedValueOnce(failure(409, 'in use'));
  await press(act('confirm-remove'));
  expect([said(), $<HTMLInputElement>('[data-field=delete_data]').checked, ui.refreshOverview.mock.calls.length]).toEqual([['HTTP 409: in use'], true, 0]);
  api.get.mockResolvedValue(listOf(repo('org/a')));
  await press(act('confirm-remove'));
  expect(api.del.mock.calls).toEqual([['/api/repos?repo=org%2Fb&force=false&delete_data=true'], ['/api/repos?repo=org%2Fb&force=false&delete_data=true']]);
  expect([said(), $('.remove-confirm-bar'), $$('tr[data-row]').length, ui.refreshOverview.mock.calls.length, ui.emitToast.mock.calls.at(-1)]).toEqual([['Removed org/b'], null, 1, 1, ['Removed org/b', 'ok']]);
  expect(api.post).not.toHaveBeenCalled();
  await show(); // it was added again
  expect($('.remove-confirm-bar')).toBe(null);
});

test('taking away one project leaves the question about another one open', async () => {
  await show();
  await press(act('remove-repo', 'org/a'));
  const slow = later();
  api.del.mockReturnValueOnce(slow.promise);
  await press(act('confirm-remove'));
  await press(act('remove-repo', 'org/b'));
  if (!$('.remove-confirm-bar') || texts('.remove-confirm-bar > span')[0] !== 'Remove org/b?') await press(act('remove-repo', 'org/b'));
  await press($('[data-field=delete_data]'));
  api.get.mockResolvedValue(listOf(repo('org/b')));
  slow.done({});
  await tick();
  expect([texts('.remove-confirm-bar > span'), $$('[data-field]').map((box) => (box as HTMLInputElement).checked)]).toEqual([['Remove org/b?'], [false, true]]);
});

test('an impatient second click does not reach the next project', async () => {
  const click = async (node: HTMLElement, detail = 1) => { node.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true, detail, clientX: 500, clientY: 300 })); await tick(); };
  await show();
  await click(act('remove-repo', 'org/a'));
  await click(act('remove-repo', 'org/a'), 2); // a double click opens the question
  expect($$('.remove-confirm-bar').length).toBe(1);
  api.get.mockResolvedValue(listOf(repo('org/b')));
  await click(act('confirm-remove'));
  await click(act('remove-repo', 'org/b'));
  await click(act('sync-repo', 'org/b'));
  expect([api.del.mock.calls.length, api.post.mock.calls.length, $('.remove-confirm-bar')]).toEqual([1, 0, null]);
  const held = new KeyboardEvent('keydown', { key: 'Enter', repeat: true, bubbles: true, cancelable: true });
  act('sync-repo', 'org/b').dispatchEvent(held);
  expect(held.defaultPrevented).toBe(true);
});

test('a project is added', async () => {
  await show();
  expect($('#addRepoForm').hidden).toBe(true);
  await press(act('toggle-add-repo'));
  await submit('#addRepoForm'); // it is empty
  const sent = new Event('submit', { bubbles: true, cancelable: true });
  $('#addRepoForm').dispatchEvent(sent);
  expect(sent.defaultPrevented).toBe(true); // or the browser would load the page again
  write('#newRepoSlug', '  ');
  await submit('#addRepoForm');
  expect(api.post).not.toHaveBeenCalled();
  write('#newRepoSlug', ' org/new ');
  $('#newRepoPin').click();
  api.post.mockRejectedValueOnce(failure(400, 'HTTP 400 no such project'));
  await submit('#addRepoForm');
  expect([said(), $('#addRepoForm').hidden, valueOf('#newRepoSlug'), ui.refreshOverview.mock.calls.length]).toEqual([['HTTP 400 no such project'], false, ' org/new ', 0]);
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit('#addRepoForm');
  await submit('#addRepoForm');
  expect($('#addRepoForm [type=submit]').getAttribute('aria-disabled')).toBe('true');
  slow.done({});
  await tick();
  expect(api.post.mock.calls).toEqual(Array(2).fill(['/api/repos', { github_repo: 'org/new', pinned: true, wait_lexical_sec: 15 }]));
  expect([said(), $('#addRepoForm').hidden, valueOf('#newRepoSlug'), $<HTMLInputElement>('#newRepoPin').checked, ui.refreshOverview.mock.calls.length]).toEqual([['Added org/new'], true, '', false, 1]);
  expect(ui.emitToast.mock.calls.at(-1)).toEqual(['Added repository org/new', 'ok']);
});

test('what is typed while a project is added stays', async () => {
  await show();
  await press(act('toggle-add-repo'));
  write('#newRepoSlug', 'org/one');
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit('#addRepoForm');
  write('#newRepoSlug', 'org/two');
  slow.done({});
  await tick();
  expect([said(), $('#addRepoForm').hidden, valueOf('#newRepoSlug')]).toEqual([['Added org/one'], false, 'org/two']);
});

test('a form that was opened while the other one is sent stays open', async () => {
  await show();
  for (const [one, field, other, form] of [['toggle-add-repo', '#newRepoSlug', 'toggle-mount-local', '#mountLocalForm'], ['toggle-mount-local', '#mountLocalPath', 'toggle-add-repo', '#addRepoForm']]) {
    await press(act(one));
    write(field, 'x');
    const slow = later();
    api.post.mockReturnValueOnce(slow.promise);
    await press($(field).closest('form')!.querySelector('[type=submit]')!);
    await press(act(other));
    slow.done({});
    await tick();
    expect([$(form).hidden, valueOf(field)]).toEqual([false, '']);
    await press(act(other));
  }
});

test('an option that was changed while a form is sent stays', async () => {
  const sending = async (form: string, change: () => void) => {
    const slow = later();
    api.post.mockReturnValueOnce(slow.promise);
    await submit(form);
    change();
    slow.done({});
    await tick();
  };
  await show();
  await press(act('toggle-add-repo'));
  write('#newRepoSlug', 'org/new');
  await sending('#addRepoForm', () => $('#newRepoPin').click());
  expect([valueOf('#newRepoSlug'), $<HTMLInputElement>('#newRepoPin').checked, $('#addRepoForm').hidden]).toEqual(['org/new', true, false]);
  await show({ items: [] }, { ...REVIEWS, repo: 'org/a' });
  await press(act('toggle-trigger-review'));
  write('#triggerReviewPR', '7');
  await sending('#triggerReviewForm', () => write('#triggerReviewMode', 'shadow'));
  expect([valueOf('#triggerReviewPR'), valueOf('#triggerReviewMode')]).toEqual(['7', 'shadow']);
});

test('what was done stays done when the numbers around the page cannot be read', async () => {
  const lost: unknown[] = [];
  const note = (reason: unknown) => lost.push(reason);
  process.on('unhandledRejection', note);
  let asked = 0; // not a mock, which would handle the error itself
  t.frame = { ...t.frame, ui: { ...t.frame.ui, refreshOverview: async () => { asked += 1; throw new Error('gone'); } } } as typeof t.frame;
  await show();
  await press(act('toggle-add-repo'));
  write('#newRepoSlug', 'org/new');
  await submit('#addRepoForm');
  expect(said()).toEqual(['Added org/new']);
  await press(act('remove-repo', 'org/a'));
  await press(act('confirm-remove'));
  await tick();
  process.off('unhandledRejection', note);
  expect([said(), asked, lost]).toEqual([['Removed org/a'], 2, []]);
});

test('a key that is held in a field sends a form once', async () => {
  await show();
  await press(act('toggle-add-repo'));
  const key = (more: KeyboardEventInit, on = $('#newRepoSlug')) => { const ev = new KeyboardEvent('keydown', { bubbles: true, cancelable: true, ...more }); on.dispatchEvent(ev); return ev.defaultPrevented; };
  expect([key({ key: 'Enter' }), key({ key: 'Enter', repeat: true }), key({ key: ' ', repeat: true }), key({ key: 'a', repeat: true })]).toEqual([false, true, false, false]);
  expect(key({ key: 'Enter', repeat: true }, act('sync-repo'))).toBe(true);
});

test('a folder is mounted, and only one form is open', async () => {
  await show();
  await press(act('toggle-add-repo'));
  await press(act('toggle-mount-local'));
  expect([$('#addRepoForm').hidden, $('#mountLocalForm').hidden]).toEqual([true, false]);
  write('#mountLocalPath', ' ');
  await submit('#mountLocalForm');
  write('#mountLocalPath', '/docs');
  await submit('#mountLocalForm');
  expect([said(), $('#mountLocalForm').hidden, valueOf('#mountLocalPath'), ui.emitToast.mock.calls.at(-1)]).toEqual([['Mounted local folder /docs'], true, '', ['Mounted local corpus /docs', 'ok']]);
  await press(act('toggle-mount-local'));
  write('#mountLocalPath', '/docs');
  write('#mountLocalName', 'papers');
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit('#mountLocalForm');
  write('#mountLocalName', 'others');
  slow.done({});
  await tick();
  const body = { source_kind: 'corpus', index_pdfs: true, index_rich_docs: true, pdf_ocr: 'auto' };
  expect(api.post.mock.calls).toEqual([['/api/repos', { path: '/docs', name: '', ...body }], ['/api/repos', { path: '/docs', name: 'papers', ...body }]]);
  expect([said(), valueOf('#mountLocalName')]).toEqual([['Mounted local folder papers'], 'others']);
  await press($('#mountLocalForm [type=button]'));
  expect($('#mountLocalForm').hidden).toBe(true);
  await press(act('toggle-mount-local'));
  await press(act('toggle-mount-local'));
  expect($('#mountLocalForm').hidden).toBe(true);
});

test('a tab that cannot be read', async () => {
  await show(failure(500, 'store down'));
  expect([texts('.error-detail'), summary()]).toEqual([['HTTP 500: store down'], [0, null]]);
  api.get.mockResolvedValue(listOf(repo('org/a')));
  await press(button('Retry'));
  expect([$$('tr[data-row]').length, $('.error-detail')]).toEqual([1, null]);
  await show(new Error('gone'));
  expect([$$('tr[data-row]').length, texts('.repos-inline-error span')]).toEqual([1, ['gone']]); // the last answer stays
  api.get.mockResolvedValue(listOf(repo('org/a'), repo('org/b')));
  await press(button('Retry'));
  expect([$$('tr[data-row]').length, $('.repos-inline-error')]).toEqual([2, null]);
  await show(new Error('gone'), { repo: 'org/b' }); // but not for another question
  expect([$$('tr[data-row]').length, texts('.error-detail')]).toEqual([0, ['gone']]);
});

const review = (id: string, more = {}) => ({ id, repo: 'org/a', pr_number: 7, status: 'completed', ...more });

test('reviews with all their numbers, and one with hardly any', async () => {
  const trace = '0123456789abcdef0123';
  await show({ items: [
    review('a', { pr_title: 'Better', head_sha: '1234567890', trace_id: trace, mode: 'comment', findings_count: 3, inline_count: 2, removed_count: 1, runner: 'pi', provider: 'p', model: 'm', effort: 'high', turns: 4, tool_calls: 5, followup_rounds: 6, input_tokens: 1000, output_tokens: 500, cache_read_tokens: 2000, reasoning_tokens: 3000, duration_ms: 65000, updated_at_iso: iso(3) }),
    review('b', { repo: 'javascript:alert(1)/x', trace_id: 'x" onclick', status: '', error: '<b>bad</b>', updated_at: 0 }),
    review('c', { repo: '../x', pr_number: 0, inline_count: 0, turns: 0 }),
  ] }, REVIEWS);
  const text = (id: string) => [...row(id).children].map((td) => [...td.childNodes].map((node) => node.textContent).join(' | '));
  expect(text('a')).toEqual(['org/a#7 | Better', '12345678 | Trace 01234567', 'comment', 'completed', '3 | 2 inline · -1 removed', 'pi / p | m · high | 4t · 5 tools · 6 fu', '1.5k tok | cache 2.0k · rsn 3.0k | 1m 5s', '3m ago']);
  expect(text('b').slice(0, 7)).toEqual(['javascript:alert(1)/x#7', '—', '—', 'unknown | <b>bad</b>', '0', '—', '— | —']);
  expect([text('c')[4], text('c')[5]]).toEqual(['0', '—']);
  expect($$('a.pr-link').map((a) => a.getAttribute('href'))).toEqual(['https://github.com/org/a/pull/7']);
  expect([$$('.trace-link').length, $$('td .badge').map((b) => b.className).filter((name) => name !== 'badge')]).toEqual([1, ['badge badge-ok', 'badge badge-neutral', 'badge badge-ok']]);
  await press($('.trace-link'));
  expect(ui.navigate.mock.calls[0].slice(0, 2)).toEqual(['telemetry', expect.objectContaining({ subview: 'traces', params: { trace_id: trace } })]);
  expect(summary()).toEqual([3, 3, 'reviews']);
  page.onSearch(at({ search: 'better' }));
  expect([$$('tr[data-row]').length, summary()]).toEqual([1, [1, 3, 'reviews']]);
  page.onSearch(at({ search: 'zzz' }));
  expect(texts('.empty-title')).toEqual(['No review runs match your filter']);
});

test('how reviews are set up, and their totals', async () => {
  await show({ items: null, rollups: null, allowlist: null }, REVIEWS);
  expect([$('.repos-hint-banner').textContent, texts('.repos-config-strip .badge'), $('#autoReviewRollups'), texts('.empty-title')]).toEqual([
    'Auto Reviews disabled. Enable automated PR reviews by setting [auto_review] enabled = true in repos.toml.', ['Disabled', 'Manager idle'], null, ['No auto-review runs recorded yet'],
  ]);
  const group = { runner: 'pi', model: 'm', total: 9, succeeded: 5, failed: 1, success_rate: 0.833, unique_prs: 1, findings_per_pr: 2, total_findings: 2, total_removed: 3, total_turns: 8, total_input_tokens: 900, total_output_tokens: 100, total_cache_read_tokens: 50, avg_duration_ms: 1500 };
  await show({ enabled: true, running_manager: true, mode: 'shadow', runner: 'pi', runner_model: 'm', skip_existing_before: '2026', allowlist: ['org/*', 'org/*'], denylist: ['org/x'], counts: { total: 9, total_findings: 2 }, rollups: { by_runner_model: [group, group, { unique_prs: 2 }, { findings_per_pr: 4 }] } });
  expect([$('.repos-hint-banner'), texts('.repos-config-strip .badge')]).toEqual([null, ['Enabled', 'Manager active', 'mode: shadow', 'runner: pi / m', 'skip_before: 2026', 'allow: org/*', 'deny: org/x']]);
  expect(texts('.repos-counter')).toEqual(['Total9', 'Running0', 'Completed0', 'Shadow0', 'Dry Run0', 'Skipped0', 'Failed0', 'Findings2']);
  const rows = $$('#autoReviewRollups tbody tr').map((tr) => [...tr.children].map((td) => [...td.childNodes].map((node) => node.textContent).join(' | ')));
  expect(rows).toEqual([...Array(2).fill(['pi / m', '9 | 8t', '83% | 5/6', '2.00 | 2 / 1 PR · -3', '1.0k tok | cache 50', '1.50s']), ['—', '0', '—', '0.00 | 0 / 2 PRs', '—', '—'], ['—', '0', '—', '— | 0 / 0 PRs', '—', '—']]);
});

test('the filters of the reviews', async () => {
  await show({ items: [] }, { ...REVIEWS, repo: 'org/a' });
  expect(valueOf('#autoReviewRepoFilter')).toBe('org/a');
  const field = $<HTMLInputElement>('#autoReviewRepoFilter');
  field.value = ' org/b ';
  field.dispatchEvent(new Event('change', { bubbles: true }));
  await tick();
  const select = $<HTMLSelectElement>('#autoReviewStatusFilter');
  select.value = 'failed';
  select.dispatchEvent(new Event('change', { bubbles: true }));
  await tick();
  expect([paths().slice(1), select.value]).toEqual([['/api/auto-reviews?limit=50&repo=org%2Fb', '/api/auto-reviews?limit=50&repo=org%2Fb&status=failed'], 'failed']);
  await press(act('refresh-reviews'));
  expect(paths().length).toBe(4);
  page.unmount();
  page.mount(t.frame);
  await show({ items: [] });
  expect(paths().at(-1)).toBe('/api/auto-reviews?limit=50&repo=org%2Fa');
  page.onSearch(at({ search: 'timeout' }));
  const fullHistoryLink = $$('a').find((a) => a.textContent === 'Full history') as HTMLAnchorElement;
  expect(fullHistoryLink.getAttribute('href')).toContain('view=reviews');
  expect(fullHistoryLink.getAttribute('href')).toContain('q=timeout');
  fullHistoryLink.click();
  expect(ui.navigate).toHaveBeenLastCalledWith('reviews', expect.objectContaining({ search: 'timeout' }));
});

test('a review is asked for', async () => {
  await show(listOf({ ...repo('short'), github_repo: 'org/full' }), { repo: 'short' });
  await show({ items: [] }, REVIEWS);
  const message = () => [$('#triggerReviewMsg').textContent, $('#triggerReviewMsg').className, $('#triggerReviewMsg').hidden];
  expect([$('#triggerReviewForm').hidden, valueOf('#triggerReviewRepo'), message()]).toEqual([true, 'org/full', ['', 'repos-feedback', true]]);
  await press(act('toggle-trigger-review'));
  write('#triggerReviewPR', '7');
  write('#triggerReviewRepo', '  ');
  await submit('#triggerReviewForm');
  expect([message(), api.post.mock.calls.length]).toEqual([['Enter a valid owner/repo and positive PR number.', 'repos-feedback tone-danger', false], 0]);
  write('#triggerReviewRepo', 'org/b');
  api.post.mockResolvedValueOnce(null);
  await submit('#triggerReviewForm');
  expect([message()[0], valueOf('#triggerReviewPR'), valueOf('#triggerReviewRepo'), $('#triggerReviewForm').hidden, paths().length]).toEqual(['Review queued (queued) for org/b#7 (default).', '', 'org/full', false, 3]);
  write('#triggerReviewPR', '8');
  write('#triggerReviewMode', 'shadow');
  api.post.mockResolvedValueOnce({ status: 'ALREADY_QUEUED', repo: 'org/Full', pr: 8, mode: 'comment' });
  await submit('#triggerReviewForm');
  expect([message()[0], ui.emitToast.mock.calls.at(-1)]).toEqual(['Review already queued for org/Full#8 (comment).', ['Review already queued for org/Full#8 (comment).', 'ok']]);
  expect(api.post.mock.calls).toEqual([['/api/auto-reviews/run', { repo: 'org/b', pr: 7 }], ['/api/auto-reviews/run', { repo: 'org/full', pr: 8, mode: 'shadow' }]]);
  expect($('#triggerReviewMsg').getAttribute('role')).toBe('status');
  write('#triggerReviewPR', '8');
  write('#triggerReviewMode', 'dry_run');
  api.post.mockResolvedValueOnce({ status: 'started' });
  await submit('#triggerReviewForm');
  expect(message()[0]).toBe('Review queued (started) for org/full#8 (dry_run).');
  write('#triggerReviewPR', '9');
  api.post.mockRejectedValueOnce(failure(429, 'too many'));
  await submit('#triggerReviewForm');
  expect([message(), $('#triggerReviewMsg').getAttribute('role'), valueOf('#triggerReviewPR'), ui.emitToast.mock.calls.length]).toEqual([['HTTP 429: too many', 'repos-feedback tone-danger', false], 'alert', '9', 4]);
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit('#triggerReviewForm');
  write('#triggerReviewPR', '10');
  slow.done({});
  await tick();
  expect(valueOf('#triggerReviewPR')).toBe('10');
  await press(button('Close'));
  expect($('#triggerReviewForm').hidden).toBe(true);
});

const day = 86_400_000;

test('what the search by meaning is working on', async () => {
  await showStorage();
  expect([$('#embedTelemetrySection .badge').textContent, $('.embed-card').textContent, $('.embed-chart-head').textContent, $$('#embedTelemetrySection svg > *').length]).toEqual(['Idle · no active GPU embedding backfill', 'Idle · GPU embedding workers are standing by.', 'Throughput (chunks/sec)No samples', 1]);
  await showStorage({ embedding_telemetry: {
    active: [{ repo: 'org/a', stage: 'x', chunks_done: 1, chunks_total: 3, chunks_per_sec: 2.25 }, { chunks_done: 9 }],
    samples: [{ repo: 'org/a', chunks_per_sec: 6 }, { repo: 'org/a', chunks_per_sec: 8, vram_used_mb: 100, vram_total_mb: 900 }, { repo: 'org/b', chunks_per_sec: 4, vram_used_mb: 200 }],
    recent: [{ repo: 'org/a', stage: 'x', chunks: 12, duration_ms: 1500, avg_chunks_per_sec: 8, completed_at_iso: iso(3) }, { error: 'no memory' }],
  } });
  expect($('#embedTelemetrySection .badge').textContent).toBe('2 active backfills · 200 / ? MB VRAM');
  expect(texts('.embed-progress-head')).toEqual(['org/ax1 / 3 (33%)2.3 ch/s · VRAM 100 / 900 MB', 'unknownembed9 / 0 (0%)0.0 ch/s · VRAM 200 / ? MB']);
  expect([$$('.embed-bar-fill').map((bar) => bar.style.width), $('.embed-bar-track').getAttribute('aria-valuenow')]).toEqual([['33%', '0%'], '33']);
  expect($('.embed-chart-head').textContent).toBe('Throughput (chunks/sec)latest 4.0 · peak 8.0 · 200 / ? MB VRAM');
  expect($('#embedTelemetrySection polyline').getAttribute('points')).toBe('4,32 180,6 356,58');
  expect($$('.embed-recent-table tbody tr').map((tr) => [...tr.children].map((td) => td.textContent))).toEqual([['org/a', 'x', '12', '1.50s', '8.0', '3m ago'], ['—', '—no memory', '0', '<1ms', '0.0', '—']]);
});

test('how much room the databases take', async () => {
  const at30 = [40, 20, 3, 0].map((ago, i) => ({ timestamp_unix_ms: now - ago * day, total_disk_bytes: (i + 1) * 1024, unknown_column_segments: i }));
  await showStorage({ storage_history: at30, storage_hygiene: { databases: [{ target: 'old' }], warnings: [{ kind: 'k' }] } }, {
    storage_warnings: [{ target: 'x', message: 'too big' }, { kind: 'files' }],
    storage_hygiene: { databases: [
      { target: 'one', total_bytes: 4096, index_db_bytes: 1024, leaf_vlog_bytes: 2048, value_vlog_bytes: 0, column_assets_bytes: 1024, compact_reclaimable_bytes: 512, reclaimable_column_bytes: 512, background_compaction: { enabled: true, compactions: 1, runs: 2 }, warnings: [{}] },
      { background_compaction: { enabled: false, last_err: 'busy' } }, { target: 'three', warnings: null },
    ] },
  });
  expect(texts('.storage-spark-head')).toEqual(['Total Disk4.0 KiB', 'Column Assets (TCA)0 B', 'Unknown Segments3', 'Unlinked FDs0']);
  expect([$('#storageHygieneSection .repos-subline').textContent, $('.repos-critical-banner').textContent, $$('#storageHygieneSection polyline').length]).toEqual(['2 snapshots (7d)', '2 storage warnings: [x] too big · files', 4]);
  expect($$('.storage-table tbody tr').map((tr) => [...tr.children].map((td) => td.textContent))).toEqual([
    ['one', '4.0 KiB', '1.0 KiB / 2.0 KiB / 0 B / 1.0 KiB', '1.0 KiB', 'On (1/2)', '1 warning'], ['—', '0 B', '0 B / 0 B / 0 B / 0 B', '0 B', 'Offbusy', 'Clean'], ['three', '0 B', '0 B / 0 B / 0 B / 0 B', '0 B', '—', 'Clean'],
  ]);
  await press($('[data-range="30"]'));
  expect([$('#storageHygieneSection .repos-subline').textContent, $$('[data-range]').map((b) => b.getAttribute('aria-pressed')), $('#storageHygieneSection svg').getAttribute('aria-label')]).toEqual(['3 snapshots (30d)', ['false', 'true'], 'Total Disk 30d sparkline']);
  await showStorage({ storage_history: at30.slice(0, 1), storage_hygiene: { databases: [{ target: 'old' }], warnings: [{ kind: 'k' }] } });
  expect([texts('.storage-table td')[0], $('.repos-critical-banner').textContent, $('#storageHygieneSection circle').getAttribute('r'), $$('#storageHygieneSection polyline').length]).toEqual(['old', '1 storage warning: k', '3.5', 0]);
});

test('the schema, and the search in all of it', async () => {
  const schema = { indexed_queries: 5, full_scan_queries: 2, index_hit_rate_pct: 71.44, collections: [{ name: 'spans', document_format: 'template', document_count: 3, indexes: [{ name: 'i', hits: 4 }, { field: 'f' }], text_indexes: ['body'] }, { name: 'org/logs', indexes: null }] };
  await showStorage({ embedding_telemetry: { recent: [{ repo: 'org/a' }] }, storage_hygiene: { databases: [{ target: 'Spans' }] } }, schema);
  expect($('#schemaPanel .repos-subline').textContent).toBe('Indexed: 5 · Full scans: 2 · Hit rate: 71.4%');
  expect($$('.schema-table tbody tr').map((tr) => [...tr.children].map((td) => td.textContent))).toEqual([['spans', 'template', '3', 'i (4)f (0)', 'body'], ['org/logs', 'json', '0', '—', '—']]);
  expect(summary()).toEqual([4, 4, 'items']);
  page.onSearch(at({ search: ' SPANS ' }));
  expect([summary(), $('.embed-recent-table'), $$('.storage-table tbody tr').length, $$('.schema-table tbody tr').length]).toEqual([[2, 4, 'items'], null, 1, 1]);
  page.onSearch(at({ search: 'zzz' }));
  expect(texts('.empty-title')).toEqual(['No storage hygiene data', 'No collection metadata available']);
});

test('a tab that could not be read does not take the count of the open one, and each can be read again', async () => {
  await show(new Error('gone'), { subview: 'list' });
  await showStorage(null, null);
  await show({ items: [review('a')] }, REVIEWS);
  ui.setSearchSummary.mockClear();
  await show({ items: [review('a')] }, REVIEWS);
  expect(new Set(ui.setSearchSummary.mock.calls.map((call) => JSON.stringify(call)))).toEqual(new Set(['[1,1,"reviews"]']));
  at(STORAGE);
  await showStorage(null, null);
  const asked = api.batch.mock.calls.length;
  await press($$('.repos-subview-body').find((body) => !body.hidden)!.querySelector('button')!);
  expect(api.batch.mock.calls.length - asked).toBe(1);
});

test('one of the two sources of the storage cannot be read', async () => {
  await showStorage(null, null);
  expect(texts('.error-detail')).toEqual(['store down']);
  await showStorage({ embedding_telemetry: { recent: [{ repo: 'org/a' }] } }, { indexed_queries: 5 });
  await showStorage(null, { indexed_queries: 6 });
  expect([texts('.repos-inline-error span'), $$('.embed-recent-table tbody tr').length, $('#schemaPanel .repos-subline').textContent!.slice(0, 10)]).toEqual([['store down'], 1, 'Indexed: 6']);
  api.batch.mockResolvedValue({ results: { dash: { status: 500 }, schema: { status: 502, body: { error: 'schema down' } } } });
  await page.refresh(t.frame);
  expect(texts('.repos-inline-error span')).toEqual(['schema down']);
  await showStorage({}, null);
  expect([$('.embed-recent-table'), $('#schemaPanel .repos-subline').textContent!.slice(0, 10)]).toEqual([null, 'Indexed: 6']);
  api.batch.mockResolvedValue({ results: { dash: { status: 200, body: {} } } });
  await page.refresh(t.frame);
  expect(texts('.repos-inline-error span')).toEqual(['Partial storage telemetry error']);
  api.batch.mockResolvedValue({});
  await page.refresh(t.frame);
  expect(texts('.repos-inline-error span')).toEqual(['Failed to load storage telemetry']);
});

test('new numbers for the schema', async () => {
  await showStorage({ embedding_telemetry: { recent: [{ repo: 'org/a' }] } }, { indexed_queries: 5 });
  const slow = later();
  api.get.mockReturnValueOnce(slow.promise);
  await press(act('refresh-schema'));
  await press(act('refresh-schema'));
  expect([paths(), act('refresh-schema').textContent, act('refresh-schema').getAttribute('aria-disabled')]).toEqual([['/api/schema-health?refresh=true'], 'Refreshing…', 'true']);
  slow.done({ indexed_queries: 9 });
  await tick();
  const shown = () => [$('#schemaPanel .repos-subline').textContent!.slice(0, 10), $$('.embed-recent-table tbody tr').length, texts('.repos-inline-error span'), act('refresh-schema').textContent];
  expect([shown(), ui.emitToast.mock.calls]).toEqual([['Indexed: 9', 1, [], 'Refresh Index Stats'], [['Refreshed TreeDB schema & storage hygiene stats', 'ok']]]);
  // A refresh of all the numbers goes on, and brings the others. The schema that was read on its own is newer.
  for (const schema of [{ indexed_queries: 7 }, null]) {
    const all = later();
    api.batch.mockReturnValueOnce(all.promise);
    const refresh = page.refresh(t.frame);
    api.get.mockResolvedValueOnce({ indexed_queries: 9 });
    await press(act('refresh-schema'));
    all.done({ results: { dash: part({ embedding_telemetry: { recent: [{ repo: 'org/a' }, { repo: 'org/b' }] } }), schema: part(schema) } });
    await refresh;
    expect([shown()[0], $$('.embed-recent-table tbody tr').length, $('.repos-inline-error')]).toEqual(['Indexed: 9', 2, null]);
  }
  await showStorage({ embedding_telemetry: { recent: [{ repo: 'org/a' }] } }, { indexed_queries: 8 }); // and this one is newer again
  expect(shown()[0]).toBe('Indexed: 8');
  api.get.mockResolvedValueOnce({ indexed_queries: 9 });
  await press(act('refresh-schema'));
  api.get.mockRejectedValueOnce(failure(503, 'busy'));
  await press(act('refresh-schema'));
  expect([shown(), ui.emitToast.mock.calls.at(-1)]).toEqual([['Indexed: 9', 1, ['HTTP 503: busy'], 'Refresh Index Stats'], ['HTTP 503: busy', 'danger']]);
});

test('nothing is said after the page was left', async () => {
  await showStorage();
  await show(undefined, { subview: 'list' });
  const [stats, sync] = [later(), later()];
  at(STORAGE);
  await showStorage();
  api.get.mockReturnValueOnce(stats.promise);
  await press(act('refresh-schema'));
  api.post.mockReturnValueOnce(sync.promise);
  await press(act('sync-repo', 'org/a'));
  page.unmount();
  stats.done({});
  sync.done({});
  await tick();
  expect(ui.emitToast).not.toHaveBeenCalled();
  page.mount(t.frame);
});

test('the first overview of the frame is used at once, without another request', async () => {
  await show({ items: [] }, REVIEWS);
  expect(act('toggle-trigger-review').disabled).toBe(false);
  page.onOverview(at({ overview: { allow_repo_admin: false } }));
  expect([act('toggle-trigger-review').disabled, paths().length]).toEqual([true, 1]);
  page.onOverview(at({ overview: { allow_repo_admin: true } }));
  expect(act('toggle-trigger-review').disabled).toBe(false);
  // This one changes what has to be asked, and that is done at once. What is typed stays.
  await show({ items: [review('a')] }, { ...REVIEWS, repo: 'short' });
  write('#triggerReviewPR', '7');
  page.onOverview(at({ overview: { allow_repo_admin: false, repos_list: [{ name: 'short', github_repo: 'org/full' }] } }));
  await tick();
  expect([paths().length, valueOf('#triggerReviewRepo'), valueOf('#triggerReviewPR')]).toEqual([3, 'org/full', '7']);
  expect([paths().at(-1), act('toggle-trigger-review').disabled]).toEqual(['/api/auto-reviews?limit=50&repo=org%2Ffull', true]);
  page.unmount();
  page.onOverview(t.frame); // it is too late
  page.mount(t.frame);
});

test('the frame waits for what its first overview has changed, and can stop it', async () => {
  const names = { repos_list: [{ name: 'short', github_repo: 'org/full' }] };
  void page.refresh(at({ ...REVIEWS, repo: 'short' }));
  const read = later();
  api.get.mockReturnValueOnce(read.promise);
  let done = false;
  const all = Promise.resolve(page.onOverview(at({ overview: names }), new AbortController().signal)).then(() => { done = true; });
  await tick();
  expect(done).toBe(false);
  read.done({ items: [review('a')] });
  await all;
  expect($$('tr[data-row]').length).toBe(1);
  page.unmount();
  page.mount(at({ overview: undefined }));
  const stop = new AbortController();
  api.get.mockReturnValueOnce(new Promise(() => {}));
  void page.onOverview(at({ overview: names }), stop.signal);
  stop.abort();
  expect(api.get.mock.calls.at(-1)![1].signal.aborted).toBe(true);
});

test('new numbers for the schema are kept when the tab was left meanwhile', async () => {
  await showStorage({ embedding_telemetry: { recent: [{ repo: 'org/a' }] } }, { indexed_queries: 5 });
  const [schema, reviews] = [later(), later()];
  api.get.mockReturnValueOnce(schema.promise);
  await press(act('refresh-schema'));
  api.get.mockReturnValueOnce(reviews.promise);
  const refresh = page.refresh(at(REVIEWS));
  schema.done({ indexed_queries: 9 });
  await tick();
  reviews.done({ items: [review('a')] });
  await refresh;
  const shown = () => [$('#schemaPanel .repos-subline').textContent!.slice(0, 10), $$('.embed-recent-table tbody tr').length];
  expect([shown(), $$('.reviews-table tbody tr').length]).toEqual([['Indexed: 9', 1], 1]);
  await showStorage({}, { indexed_queries: 7 }); // this one is newer
  await show({ items: [] }, REVIEWS);
  expect(shown()).toEqual(['Indexed: 7', 0]);
  // It counts until a newer one was really read, also when the storage was the last that was shown.
  await showStorage({}, { indexed_queries: 7 });
  const again = later();
  api.get.mockReturnValueOnce(again.promise);
  await press(act('refresh-schema'));
  api.get.mockReturnValueOnce(new Promise(() => {}));
  void page.refresh(at(REVIEWS));
  again.done({ indexed_queries: 9 });
  await tick();
  await showStorage({}, null);
  expect([shown(), texts('.repos-inline-error span')]).toEqual([['Indexed: 9', 0], ['store down']]);
  await showStorage({}, { indexed_queries: 8 });
  expect(shown()).toEqual(['Indexed: 8', 0]);
  // Nothing of it is left when the page is opened again.
  api.get.mockResolvedValueOnce({ indexed_queries: 9 });
  await press(act('refresh-schema'));
  page.unmount();
  page.mount(t.frame);
  api.batch.mockReset();
  await show({ items: [] }, REVIEWS);
  expect($('#schemaPanel')).toBe(null);
  await showStorage({}, null);
  expect(shown()).toEqual(['Indexed: 0', 0]);
});

test('the filters and the form of the reviews stay when these cannot be read', async () => {
  api.get.mockReturnValueOnce(new Promise(() => {}));
  void page.refresh(at({ ...REVIEWS, repo: 'org/a' }));
  expect([valueOf('#autoReviewRepoFilter'), $$('#autoReviewsPanel .skeleton-row').length]).toEqual(['org/a', 5]);
  await show({ items: [review('a')], rollups: { by_runner_model: [{ total: 1 }] } });
  await press(act('toggle-trigger-review'));
  write('#triggerReviewPR', '7');
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit('#triggerReviewForm');
  api.get.mockRejectedValue(failure(400, 'unknown repo'));
  const field = $<HTMLInputElement>('#autoReviewRepoFilter');
  field.value = 'wrong';
  field.dispatchEvent(new Event('change', { bubbles: true }));
  await tick();
  expect([texts('.error-detail'), summary(), $$('tr[data-row]').length, $('#autoReviewRollups'), valueOf('#autoReviewRepoFilter')]).toEqual([['HTTP 400: unknown repo'], [0, null], 0, null, 'wrong']);
  expect($('.repos-inline-error')).toBe(null); // it is told once
  slow.done({}); // and what was sent is answered as usual
  await tick();
  expect([ui.emitToast.mock.calls, valueOf('#triggerReviewPR')]).toEqual([[['Review queued (queued) for org/a#7 (default).', 'ok']], '']);
  const asked = paths().length;
  await press(button('Retry'));
  expect([paths().length - asked, texts('.error-detail')]).toEqual([1, ['HTTP 400: unknown repo']]);
  api.get.mockResolvedValue({ items: [review('a')] });
  $<HTMLInputElement>('#autoReviewRepoFilter').value = 'org/a';
  $('#autoReviewRepoFilter').dispatchEvent(new Event('change', { bubbles: true }));
  await tick();
  expect([$('.error-detail'), $$('tr[data-row]').length]).toEqual([null, 1]);
});

test('the GitHub name of a project is put in when it comes later, and never that of another one', async () => {
  const names = { repos_list: [{ name: 'short', github_repo: 'org/full' }, { name: 'other', github_repo: 'org/other' }] };
  await show({ items: [] }, { ...REVIEWS, repo: 'short', overview: { allow_repo_admin: true } });
  await press(act('toggle-trigger-review'));
  write('#triggerReviewPR', '7');
  expect(valueOf('#triggerReviewRepo')).toBe('short');
  await show({ items: [] }, { overview: { allow_repo_admin: true, ...names } });
  expect(valueOf('#triggerReviewRepo')).toBe('org/full');
  await show({ items: [] }, { repo: 'other' });
  expect(valueOf('#triggerReviewRepo')).toBe('org/full');
  await submit('#triggerReviewForm');
  expect([api.post.mock.calls.map((call) => call[1]), valueOf('#triggerReviewRepo')]).toEqual([[{ repo: 'org/full', pr: 7 }], 'org/other']);
  // It also comes for a draft whose project is not the one of the page any more, and does not go away again.
  await show({ items: [] }, { repo: 'late' });
  write('#triggerReviewPR', '8');
  await show({ items: [] }, { repo: 'other' });
  await show({ items: [] }, { overview: { allow_repo_admin: true, repos_list: [...names.repos_list, { name: 'late', github_repo: 'org/late' }] } });
  expect(valueOf('#triggerReviewRepo')).toBe('org/late');
  await show({ items: [] }, { overview: { allow_repo_admin: true, ...names } });
  expect(valueOf('#triggerReviewRepo')).toBe('org/late');
  // With a number, a GitHub name that is known does not become another one.
  const moved = { allow_repo_admin: true, repos_list: [{ name: 'late', github_repo: 'org/moved' }] };
  await show({ items: [] }, { repo: 'late', overview: moved });
  expect(valueOf('#triggerReviewRepo')).toBe('org/late');
  write('#triggerReviewPR', '');
  await show({ items: [] });
  expect(valueOf('#triggerReviewRepo')).toBe('org/moved');
  // What was typed is not a project of the page, also when it looks like one.
  write('#triggerReviewRepo', 'short');
  await show({ items: [] });
  expect(valueOf('#triggerReviewRepo')).toBe('short');
});

test('an alias in the address stands for its project', async () => {
  const overview = { allow_repo_admin: true, asked_repo: 'old/name', active_repo: 'short', repos_list: [{ name: 'short', github_repo: 'org/full' }] };
  await show({ items: [] }, { ...REVIEWS, repo: 'old/name' });
  await page.onOverview(at({ overview }));
  expect([paths(), valueOf('#triggerReviewRepo')]).toEqual([['/api/auto-reviews?limit=50&repo=old%2Fname', '/api/auto-reviews?limit=50&repo=org%2Ffull'], 'org/full']);
  // Not for another project, while the overview is still the one of before, and not for what was typed.
  await show({ items: [] }, { repo: 'org/b' });
  expect([paths().at(-1), valueOf('#triggerReviewRepo')]).toEqual(['/api/auto-reviews?limit=50&repo=org%2Fb', 'org/b']);
  $<HTMLInputElement>('#autoReviewRepoFilter').value = 'old/name';
  $('#autoReviewRepoFilter').dispatchEvent(new Event('change', { bubbles: true }));
  await tick();
  expect(paths().at(-1)).toBe('/api/auto-reviews?limit=50&repo=old%2Fname');
  // The overview of all projects has no name for "all".
  await show({ items: [] }, { repo: '', overview: { ...overview, asked_repo: '', active_repo: '' } });
  expect(valueOf('#triggerReviewRepo')).toBe('');
});

test('a list that could not be read, or is not waited for, does not take the GitHub names away', async () => {
  await show(listOf({ ...repo('short'), github_repo: 'org/full' }));
  api.get.mockImplementationOnce((_path: string, { signal }: any) => new Promise((_, reject) => { signal.addEventListener('abort', () => reject(new Error('stopped'))); }));
  void page.refresh(at({ window: '30d' }));
  await show({ items: [] }, { ...REVIEWS, repo: 'short' });
  await tick();
  await show({ items: [] });
  expect(paths().at(-1)).toBe('/api/auto-reviews?limit=50&repo=org%2Ffull');
  await show(failure(500, 'gone'), { subview: 'list', window: '24h' });
  await show({ items: [] }, REVIEWS);
  expect([paths().at(-1), valueOf('#triggerReviewRepo')]).toEqual(['/api/auto-reviews?limit=50&repo=org%2Ffull', 'org/full']);
});

test('the forms of the list stay when the projects cannot be read', async () => {
  api.get.mockReturnValueOnce(new Promise(() => {}));
  void page.refresh(at({ overview: { allow_repo_admin: false } }));
  expect([texts('h2'), $$('.skeleton-row').length, $('#reposSection .badge-warn[title]')]).toEqual([['Mounted Repositories'], 5, null]); // the list says it too
  await show(undefined, { overview: { allow_repo_admin: true } });
  await press(act('toggle-add-repo'));
  write('#newRepoSlug', 'org/new');
  write('#mountLocalPath', '/docs');
  await show(failure(500, 'gone'), { repo: 'org/a' });
  expect([texts('.error-detail'), summary(), $$('tr[data-row]').length, $('#reposSection h2 + .badge'), $('.repos-inline-error')]).toEqual([['HTTP 500: gone'], [0, null], 0, null, null]);
  expect([valueOf('#newRepoSlug'), valueOf('#mountLocalPath'), $('#addRepoForm').hidden]).toEqual(['org/new', '/docs', false]);
  const asked = paths().length;
  await press(button('Retry'));
  expect(paths().length - asked).toBe(1);
  await submit('#addRepoForm'); // it also works meanwhile
  expect([said(), valueOf('#newRepoSlug'), texts('.error-detail')]).toEqual([['Added org/new'], '', ['HTTP 500: gone']]);
  await show();
  expect([$('.error-detail'), $$('tr[data-row]').length, valueOf('#mountLocalPath')]).toEqual([null, 2, '/docs']);
});

test('that new numbers for the schema could not be read is still said when the tab was left meanwhile', async () => {
  await showStorage({}, { indexed_queries: 5 });
  const [schema, reviews] = [later(), later()];
  api.get.mockReturnValueOnce(schema.promise);
  await press(act('refresh-schema'));
  api.get.mockReturnValueOnce(reviews.promise);
  const refresh = page.refresh(at(REVIEWS));
  schema.fail(failure(503, 'busy'));
  await tick();
  reviews.done({ items: [review('a')] });
  await refresh;
  expect([texts('.repos-inline-error span'), $$('#autoReviewsPanel tr[data-row]').length]).toEqual([['HTTP 503: busy'], 1]);
  await showStorage({}, { indexed_queries: 6 });
  expect($('.repos-inline-error')).toBe(null);
});

test('new numbers for the schema are shown at once, also when the tab was just opened again', async () => {
  await showStorage({ embedding_telemetry: { recent: [{ repo: 'org/a' }] } }, { indexed_queries: 5 });
  await show({ items: [] }, REVIEWS);
  const read = later();
  api.batch.mockReturnValueOnce(read.promise);
  const refresh = page.refresh(at(STORAGE));
  api.get.mockResolvedValueOnce({ indexed_queries: 9 });
  await press(act('refresh-schema'));
  const shown = () => [$('#schemaPanel .repos-subline').textContent!.slice(0, 10), $$('.embed-recent-table tbody tr').length];
  expect([shown(), api.batch.mock.calls.at(-1)![1].signal.aborted]).toEqual([['Indexed: 9', 1], false]);
  read.done({ results: { dash: part({}), schema: part({ indexed_queries: 6 }) } });
  await refresh;
  expect(shown()).toEqual(['Indexed: 9', 0]);
});

test('a review that was queued leaves the form empty, also when the GitHub name came meanwhile', async () => {
  const names = { allow_repo_admin: true, repos_list: [{ name: 'short', github_repo: 'org/full' }] };
  await show({ items: [] }, { ...REVIEWS, repo: 'short', overview: { allow_repo_admin: true } });
  await press(act('toggle-trigger-review'));
  for (const refused of [true, false]) {
    write('#triggerReviewPR', '7');
    const sent = later();
    api.post.mockReturnValueOnce(sent.promise);
    await submit('#triggerReviewForm');
    await show({ items: [] }, { overview: names });
    if (refused) sent.fail(failure(400, 'no such project')); else sent.done({});
    await tick();
    expect([valueOf('#triggerReviewRepo'), valueOf('#triggerReviewPR')]).toEqual(['org/full', refused ? '7' : '']);
    if (refused) {
      write('#triggerReviewPR', '');
      await show({ items: [] }, { repo: 'other', overview: { allow_repo_admin: true } });
      await show({ items: [] }, { repo: 'short' });
      expect(valueOf('#triggerReviewRepo')).toBe('short');
    }
  }
});

test('what was done on one tab does not start the reading of another one again', async () => {
  await show({ items: [review('a')] }, { ...REVIEWS, repo: 'org/a', overview: { allow_repo_admin: true } });
  await press(act('toggle-trigger-review'));
  write('#triggerReviewPR', '7');
  const [sent, read] = [later(), later()];
  api.post.mockReturnValueOnce(sent.promise);
  await submit('#triggerReviewForm');
  api.batch.mockReturnValueOnce(read.promise);
  const asked = paths().length;
  void page.refresh(at(STORAGE));
  sent.done({});
  await tick();
  expect([api.batch.mock.calls.length, api.batch.mock.calls[0][1].signal.aborted, paths().length - asked]).toEqual([1, false, 0]);
  expect(ui.emitToast.mock.calls).toEqual([['Review queued (queued) for org/a#7 (default).', 'ok']]);
  read.done({ results: { dash: part({}), schema: part({ indexed_queries: 4 }) } });
  await tick();
  expect($('#schemaPanel').textContent).toContain('Indexed: 4');
  // The tab where it was done is read again when it is opened, and at once when it is still open.
  await show({ items: [review('a'), review('b')] }, REVIEWS);
  expect($$('#autoReviewsPanel tr[data-row]').length).toBe(2);
  const before = paths().length;
  write('#triggerReviewPR', '8');
  await submit('#triggerReviewForm');
  expect(paths().length - before).toBe(1);
});

test('a review that was typed stays when the tab is left before the first reviews are there', async () => {
  api.get.mockReturnValueOnce(new Promise(() => {}));
  void page.refresh(at({ ...REVIEWS, repo: 'org/a', overview: { allow_repo_admin: true } }));
  await press(act('toggle-trigger-review'));
  write('#triggerReviewPR', '7');
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit('#triggerReviewForm');
  await show(undefined, { subview: 'list' });
  slow.fail(failure(409, 'busy'));
  await tick();
  expect([valueOf('#triggerReviewPR'), ui.emitToast.mock.calls.length]).toEqual(['7', 1]);
  await submit('#triggerReviewForm');
  expect([valueOf('#triggerReviewPR'), ui.emitToast.mock.calls.at(-1)]).toEqual(['', ['Review queued (queued) for org/a#7 (default).', 'ok']]);
  expect($$('.repos-subview-body').length).toBe(2); // the storage was never opened
});

test('a review is asked for the project that is open, unless something else was typed', async () => {
  const to = async (name: string) => { await show({ items: [] }, { ...REVIEWS, repo: name }); return valueOf('#triggerReviewRepo'); };
  expect([await to('org/a'), await to('org/b')]).toEqual(['org/a', 'org/b']);
  await press(act('toggle-trigger-review'));
  expect(await to('org/a')).toBe('org/a');
  write('#triggerReviewPR', '7'); // now it is a draft
  expect(await to('org/b')).toBe('org/a');
  await submit('#triggerReviewForm');
  expect([api.post.mock.calls.at(-1)![1], valueOf('#triggerReviewRepo')]).toEqual([{ repo: 'org/a', pr: 7 }, 'org/b']);
  expect([await to('org/c'), await to('org/b')]).toEqual(['org/c', 'org/b']);
  // The same after a review was sent.
  write('#triggerReviewPR', '8');
  expect(await to('org/a')).toBe('org/b');
  await submit('#triggerReviewForm');
  expect([api.post.mock.calls.at(-1)![1], valueOf('#triggerReviewRepo')]).toEqual([{ repo: 'org/b', pr: 8 }, 'org/a']);
  expect(await to('org/b')).toBe('org/b');
  // A number that is corrected does not change the project. Without one, the next project counts again.
  write('#triggerReviewPR', '9');
  expect(await to('org/a')).toBe('org/b');
  const number = (text: string) => { write('#triggerReviewPR', text); $('#triggerReviewPR').dispatchEvent(new Event('input', { bubbles: true })); return valueOf('#triggerReviewRepo'); };
  expect([number('10'), number(''), number('11'), await to('org/c'), number('')]).toEqual(['org/b', 'org/a', 'org/a', 'org/a', 'org/c']);
  // The project of the page is there at once after a review was sent, and not when the reviews were read again.
  number('12');
  expect(await to('org/a')).toBe('org/c');
  api.get.mockReturnValueOnce(new Promise(() => {}));
  await submit('#triggerReviewForm');
  expect([api.post.mock.calls.at(-1)![1], valueOf('#triggerReviewRepo')]).toEqual([{ repo: 'org/c', pr: 12 }, 'org/a']);
  write('#triggerReviewRepo', 'org/other');
  expect(await to('org/b')).toBe('org/other');
});
