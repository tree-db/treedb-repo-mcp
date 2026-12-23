import { afterEach, expect, test, vi } from 'vitest';
import page from '../src/pages/agents';
import { inFrame, later, tick } from './tools';

const t = inFrame(page as any, { window: '24h' });
const { $, $$, api, at, button, root, texts, ui } = t;
const NOW = Math.floor(Date.now() / 1000);
const agent = (id: string, more = {}) => ({ agent_id: id, session_id: `S-${id}`, status: 'working', last_seen_at: NOW, ...more });
const NO_RUNS = { runs: [], sources: [] };

// What the server says to each address that starts so. A function is called, an Error is thrown.
let server: Record<string, any> = {};
const show = async (answers: Record<string, any>, change = {}) => {
  server = { '/api/runs': NO_RUNS, ...server, ...answers };
  api.get.mockImplementation(async (path: string) => {
    const [, answer] = Object.entries(server).sort((a, b) => b[0].length - a[0].length).find(([start]) => path.startsWith(start))!;
    const got = typeof answer === 'function' ? await answer(path) : answer;
    if (got instanceof Error) throw got;
    return got;
  });
  await page.refresh(at(change));
  await tick();
};
const live = (...agents: object[]) => ({ '/api/agents?view=now': { agents } });
const asked = (start: string) => api.get.mock.calls.map(([path]) => path as string).filter((path) => path.startsWith(start));
const press = async (what: HTMLElement) => { what.click(); await tick(); };
const type = async (node: HTMLElement, value: string) => {
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(node), 'value')!.set!.call(node, value);
  node.dispatchEvent(new Event(node.tagName === 'SELECT' ? 'change' : 'input', { bubbles: true }));
  await tick();
};
const submit = async () => { $('form').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true })); await tick(); };
const search = (text: string) => (page as any).onSearch(at({ search: text }));
const cards = () => $$('.agent-card').map((c) => c.dataset.agentId);
afterEach(() => { server = {}; vi.useRealTimers(); vi.unstubAllGlobals(); });

test('the cards do not wait for the runs, and keep what is internal in the details', async () => {
  expect($('.skeleton-stack')).toBeTruthy();
  const runs = later();
  const main = agent('main', {
    lane: 'KV Compression', current_work: 'Measuring pages', repo: 'org/one', branch: 'feat/x', model: 'gpt-5.4', host: 'host-a', last_tool: 'search_code',
    active_lease_count: 2, stale_lease_count: 1, token_total: 1500000, token_cache_hit_pct: 87.4, resume_command: 'codex resume 1', work_summary: 'Done a lot.', next_steps: ['Run it'],
  });
  await show({ ...live(main, agent('child', { parent_agent_id: 'main', subagent_role: 'reviewer' })), '/api/runs': () => runs.promise });
  expect(api.get.mock.calls.map(([path]) => path)).toEqual(['/api/agents?view=now&limit=300', '/api/runs?window=24h&status=registered&limit=200']);
  expect(cards()).toEqual(['main']);
  expect($('[data-fact="errors"]').textContent).toContain('…');
  expect($('.agent-card').textContent).toMatch(/KV Compression.*Lease expired.*Measuring pages.*main.*org\/one.*feat\/x.*gpt-5\.4.*1 active subagent/);
  expect($('.agent-card').textContent).not.toMatch(/host-a|1\.5M|2 leases/);
  runs.done(NO_RUNS);
  await tick();
  expect($('[data-fact="errors"]').textContent).not.toContain('…');

  await press($('.btn-details-toggle'));
  await press($('.subagent-toggle-btn'));
  const panel = $('.agent-details-panel');
  expect(panel.textContent).toMatch(/Done a lot\..*Run it.*host-a.*1\.5M.*2 · 1 expired/);
  expect($('.subagent-row').textContent).toMatch(/child.*reviewer/);
  await show({});
  expect($('.agent-details-panel')).toBe(panel);
  expect(asked('/api/runs').length).toBe(1);
  await press(button('Open run'));
  expect(ui.navigate).toHaveBeenLastCalledWith('runs', expect.objectContaining({ params: expect.anything() }));
  await press(button('Show only this repo'));
  expect(ui.navigate).toHaveBeenLastCalledWith('agents', { repo: 'org/one' });
});

test('an agent that needs attention comes first, and its errors and traces open without a project', async () => {
  const run = { key: 'session:s-stuck', session_id: 'S-stuck', status: 'working', quiet: true, last_activity_at: NOW - 1200, trace_errors: 4, mcp_errors: 0, trace_session_id: 'S-stuck' };
  await show({ ...live(agent('busy'), agent('stuck', { latest_prompt_preview: '<USER_REQUEST>fix it</USER_REQUEST>' })), '/api/runs': { runs: [run], sources: [] } }, { repo: 'org/one' });
  expect(cards()).toEqual(['stuck', 'busy']);
  expect($('.agent-card').textContent).toMatch(/No activity for 20 min.*Last prompt: fix it/);
  await press($('[data-fact="errors"] button'));
  expect(ui.navigate).toHaveBeenLastCalledWith('telemetry', { repo: '', search: '', window: '24h', subview: 'traces', params: { session_id: 'S-stuck', status: 'error' } });
  await press(button('Traces'));
  expect(ui.navigate).toHaveBeenLastCalledWith('telemetry', { subview: 'traces', repo: '', search: '', params: { session_id: '', agent_id: 'stuck' } });
  await press(button('Needs attention (1)'));
  expect(cards()).toEqual(['stuck']);
});

test('runs that cannot be read are said to be missing, and are asked for again', async () => {
  await show({ ...live(agent('a')), '/api/runs': new Error('busy') });
  expect($('.agents-note').textContent).toContain('could not be read');
  await show({ '/api/runs': NO_RUNS });
  expect($('.agents-note')).toBe(null);
  expect(asked('/api/runs').length).toBe(2);
});

test('runs are read also when the agents cannot be refreshed', async () => {
  vi.useFakeTimers({ toFake: ['Date'] });
  await show(live(agent('ann')));
  vi.setSystemTime(Date.now() + 31_000);
  await show({ '/api/agents?view=now': new Error('down') });
  expect([cards(), asked('/api/runs').length]).toEqual([['ann'], 2]);
});

test('a card stays while somebody writes in it, also when it no longer matches the filter', async () => {
  const quiet = { key: 'session:s-ann', session_id: 'S-ann', quiet: true, last_activity_at: NOW - 1200 };
  const message = (id: string) => $$(`[data-agent-id="${id}"] button`).find((b) => b.textContent === 'Message')!;
  vi.useFakeTimers({ toFake: ['Date'] });
  await show({ ...live(agent('ann'), agent('bob', { status: 'blocked' }), agent('cat', { status: 'blocked' })), '/api/runs': { runs: [quiet], sources: [] } });
  await press(button('Needs attention (3)'));
  await press(message('ann'));
  const body = $('[name="body"]');
  body.focus();
  await type(body, 'half a sen');
  vi.setSystemTime(Date.now() + 31_000);
  await show({ ...live(agent('ann'), agent('bob'), agent('cat', { status: 'blocked' })), '/api/runs': NO_RUNS });
  expect([cards().sort(), document.activeElement === body]).toEqual([['ann', 'cat'], true]);
  await press(button('Cancel'));
  expect(cards()).toEqual(['cat']);

  await press(message('cat'));
  await press(button('Working (2)')); // another filter is a choice to see other cards
  expect(cards()).toEqual(['ann', 'bob']);
});

test('a search and a filter only choose from what is there', async () => {
  await show(live(agent('ann'), agent('bob', { status: 'blocked' }), agent('kid', { parent_agent_id: 'ann' })));
  expect(texts('.agents-status-filters button')).toEqual(['All active (2)', 'Needs attention (1)', 'Working (1)', 'Blocked (1)']);
  const before = api.get.mock.calls.length;
  search('kid');
  expect(cards()).toEqual(['ann']);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(1, 2, 'agents');
  await press(button('Blocked (1)'));
  expect($('.empty-state').textContent).toContain('No agents match the current filter');
  await press(button('Show all active'));
  expect(cards()).toEqual(['ann']);
  await new Promise((r) => setTimeout(r, 250));
  expect(api.get.mock.calls.length).toBe(before);
});

test('a message goes to the agent of the card, and a failed one stays', async () => {
  await show(live(agent('ann', { repo: 'org/one', task_ref: '#7' })));
  await press(button('Message'));
  await submit();
  expect($('.compose-feedback').textContent).toBe('Message body is required.');
  await type($('[name="priority"]'), 'high');
  await type($('[name="subject"]'), 'Hi');
  await type($('[name="body"]'), ' text ');
  api.post.mockRejectedValueOnce(new Error('secret detected'));
  await submit();
  expect($('.compose-feedback').textContent).toBe('secret detected');
  expect($<HTMLTextAreaElement>('[name="body"]').value).toBe(' text ');

  const sent = later();
  api.post.mockReturnValueOnce(sent.promise);
  await submit();
  await submit(); // does nothing while the first is on its way
  expect(api.post.mock.calls.slice(1)).toEqual([['/api/messages', { from_agent_id: 'owner', to_agent_id: 'ann', priority: 'high', repo: 'org/one', task_ref: '#7', subject: 'Hi', body: 'text' }]]);
  await type($('[name="body"]'), 'the next one');
  await show({}); // a refresh leaves the form alone
  sent.done({ id: 'm1', pushed_live_count: 1 });
  await tick();
  expect($('.compose-feedback').textContent).toBe('Delivered to ann via live push (m1)');
  expect(ui.emitToast).toHaveBeenLastCalledWith('Delivered to ann via live push (m1)', 'ok');
  expect([$<HTMLInputElement>('[name="subject"]').value, $<HTMLTextAreaElement>('[name="body"]').value]).toEqual(['', 'the next one']);

  search('nobody');
  search('');
  expect($<HTMLTextAreaElement>('[name="body"]').value).toBe('the next one');
  await press(button('Cancel'));
  expect($('form')).toBe(null);
  expect(document.activeElement).toBe(button('Message'));
});

test('a message to all agents says when it was only queued or cut', async () => {
  await show(live(agent('ann')), { repo: 'org/two' });
  await press(button('+ Broadcast (*)'));
  await type($('[name="body"]'), 'x');
  api.post.mockResolvedValueOnce({ id: 'm2', truncated: true });
  await submit();
  expect(api.post.mock.calls[0][1]).toMatchObject({ to_agent_id: '*', repo: 'org/two' });
  expect(texts('.compose-feedback')).toEqual(['Delivered to * via inbox queued (m2)', 'Message was truncated to fit backend size limit.']);
  expect(ui.emitToast).toHaveBeenLastCalledWith(expect.stringContaining('truncated'), 'warn');
  await press(button('Close'));
  expect(document.activeElement).toBe(button('+ Broadcast (*)'));
});

test('a message goes to the project that it was started for', async () => {
  const body = () => $<HTMLTextAreaElement>('[name="body"]');
  await show(live(agent('ann', { repo: 'org/one' })), { repo: 'org/one' });
  await press(button('+ Broadcast (*)'));
  await type(body(), 'for one');
  await show(live(), { repo: 'org/two' });
  expect(body()).toBe(null);
  await press(button('+ Broadcast (*)'));
  expect(body().value).toBe('');
  await press(button('Close'));
  await show(live(agent('ann', { repo: 'org/one' })), { repo: 'org/one' });
  await press(button('+ Broadcast (*)'));
  expect(body().value).toBe('for one');
  await submit();
  await press(button('Close'));

  await press(button('Message'));
  await type(body(), 'about one');
  await show(live(agent('ann', { repo: 'org/two' })), { repo: 'org/two' });
  expect(body()).toBe(null);
  await show(live(agent('ann', { repo: 'org/one' })), { repo: 'org/one' });
  expect(body().value).toBe('about one');
  expect($('.compose-head').textContent).toBe('Quick Push → annClose');
  await show(live(agent('ann', { repo: 'org/two' }))); // the agent went on to another project
  expect(body().value).toBe('about one');
  expect($('.compose-head').textContent).toBe('Quick Push → ann · for org/oneClose');
  await submit();
  expect(api.post.mock.calls.map(([, sent]) => [sent.to_agent_id, sent.repo, sent.body])).toEqual([['*', 'org/one', 'for one'], ['ann', 'org/one', 'about one']]);
});

test('an agent can have any name', async () => {
  await show(live(agent('constructor')));
  expect($('form')).toBe(null);
  await press(button('Message'));
  expect($<HTMLTextAreaElement>('[name="body"]').value).toBe('');
});

test('closing a form while its message is on the way does not open it again', async () => {
  await show(live(agent('ann')));
  await press(button('Message'));
  await type($('[name="body"]'), 'x');
  const sent = later();
  api.post.mockReturnValueOnce(sent.promise);
  await submit();
  await press(button('Close message'));
  sent.done({ id: 'm' });
  await tick();
  expect($('form')).toBe(null);
  expect(ui.emitToast).toHaveBeenCalledTimes(1);
});

test('the answer to a message is only for the form that sent it', async () => {
  await show(live(agent('ann')));
  const compose = async (text: string) => { await press(button('Message')); await type($('[name="body"]'), text); };
  const [first, second, third] = [later(), later(), later()];
  api.post.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise).mockReturnValueOnce(third.promise);
  await compose('first');
  await submit();
  await press(button('Close message'));
  await compose('second');
  first.done({ id: 'A' });
  await tick();
  expect([texts('.compose-feedback'), $<HTMLTextAreaElement>('[name="body"]').value]).toEqual([[], 'second']);
  await submit();
  await press(button('Close message'));
  await compose('third');
  await submit();
  second.fail(new Error('refused'));
  await tick();
  expect([texts('.compose-feedback'), Boolean(button('Sending…'))]).toEqual([[], true]);
  third.done({ id: 'C' });
  await tick();
  expect(texts('.compose-feedback')).toEqual(['Delivered to ann via inbox queued (C)']);
  expect(api.post.mock.calls.map(([, sent]) => sent.body)).toEqual(['first', 'second', 'third']);
});

test('slow runs are not asked for again before they are there', async () => {
  const runs = later();
  await show({ ...live(agent('ann')), '/api/runs': () => runs.promise });
  await show({});
  await show({});
  expect(asked('/api/runs').length).toBe(1);
  runs.done(NO_RUNS);
  await tick();
  expect($('[data-fact="errors"]').textContent).not.toContain('…');
});

test('checkpoints stay open when a filter hides them, and a filter keeps the focus when its number changes', async () => {
  const turn = (i: number, more = '') => ({ id: `t${i}`, status: 'done', repo: 'org/one', created_at: NOW - i, work_summary: `Result ${i}.${more}` });
  const turns = [turn(1), turn(2, ' Reads (~175.8 → ~151.1 ns/op).')];
  await show({ '/api/turns': { turns } }, { subview: 'checkpoints' });
  await press($$('.checkpoint-card button')[0]);
  const open = $('.checkpoint-details').textContent;
  search('Result 2');
  expect([$$('.checkpoint-card').length, $('.checkpoint-details')]).toEqual([1, null]);
  search('');
  expect($('.checkpoint-details').textContent).toBe(open);
  await press(button('With measurements (1)'));
  expect($('.checkpoint-details')).toBe(null);
  await press(button('With measurements (1)'));
  expect($('.checkpoint-details').textContent).toBe(open);

  const filter = button('With measurements (1)');
  filter.focus();
  await show({ '/api/turns': { turns: [...turns, turn(3, ' Writes (~20.1 → ~10.2 ns/op).')] } });
  expect([filter.textContent, document.activeElement === filter]).toEqual(['With measurements (2)', true]);
});

test('a failed refresh keeps the cards, but not those of another project', async () => {
  await show({ '/api/agents?view=now': new Error('down') });
  expect($('.error-state').textContent).toContain('down');
  await show(live(agent('ann')));
  await show({ '/api/agents?view=now': new Error('down again') });
  expect([cards(), $('.inline-error-bar span').textContent]).toEqual([['ann'], 'Refresh failed: down again']);
  await press(button('Retry'));
  expect(ui.refresh).toHaveBeenCalledTimes(1);
  const other = later();
  const refreshed = show({ '/api/agents?view=now': () => other.promise }, { repo: 'org/two' });
  expect([cards(), Boolean($('.live-fleet-pane .skeleton-stack')), $('.inline-error-bar')]).toEqual([[], true, null]);
  other.fail(new Error('down'));
  await refreshed;
  expect([cards(), Boolean($('.error-state'))]).toEqual([[], true]);
});

test('the inactive agents are read when somebody opens them, once for each project and time', async () => {
  const list = later();
  await show({ ...live(), '/api/agents?state=inactive': () => list.promise }, { repo: 'org/one', window: '7d' });
  expect(asked('/api/agents?state')).toEqual([]);
  await press($('.inactive-drawer-toggle'));
  expect(asked('/api/agents?state')).toEqual(['/api/agents?state=inactive&window=7d&limit=100&repo=org%2Fone']);
  list.fail(new Error('503 busy'));
  await tick();
  expect($('.inactive-drawer-body').textContent).toContain('503 busy');
  await show({}); // tries again
  await vi.waitFor(() => expect(asked('/api/agents?state').length).toBe(2));
  await tick();
  server['/api/agents?state=inactive'] = { agents: [agent('old', { resume_command: 'resume me' }), agent('old')] };
  await press($('.inactive-drawer-body .error-state button'));
  expect([texts('.inactive-main code'), $('.inactive-drawer-toggle').textContent]).toEqual([['old', 'old'], '▾ Inactive / Recent (2)']);
  await show({});
  expect(asked('/api/agents?state').length).toBe(3);

  const other = later();
  await show({ '/api/agents?state=inactive': () => other.promise }, { repo: 'org/two' });
  expect([texts('.inactive-main code'), Boolean($('.inactive-drawer-body .skeleton-stack'))]).toEqual([[], true]);
  other.done({ agents: [] });
  await tick();
  expect($('.inactive-drawer-body').textContent).toContain('No inactive agents in this window');
});

test('each tab keeps what was opened and written in it', async () => {
  await show(live(agent('ann')));
  await press(button('Message'));
  await type($('[name="body"]'), 'draft');
  await press(button('Completed Checkpoints'));
  expect(ui.setSubview).toHaveBeenLastCalledWith('checkpoints');
  const turn = { status: 'done', repo: 'org/one', agent_id: 'ann', created_at: NOW, work_summary: 'Did it.' };
  await show({ '/api/turns': { turns: [turn] } }, { subview: 'checkpoints' });
  expect(asked('/api/agents').length).toBe(1);
  expect([$$('[role="tab"]').map((b) => b.getAttribute('aria-selected')), button('Live Fleet (1)') !== undefined]).toEqual([['false', 'true'], true]);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(1, 1, 'checkpoints');
  await press($('.checkpoint-card button'));
  await show({}, { subview: '' });
  expect($<HTMLTextAreaElement>('[name="body"]').value).toBe('draft');
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(1, 1, 'agents');
  await show({}, { subview: 'checkpoints' });
  expect($('.checkpoint-details')).toBeTruthy();
  // The number of another project is not this one's.
  const counts = (repo: string, n: number) => ({ overview: { asked_repo: repo, agents: { active_total_count: n } } });
  await show({}, { repo: 'org/two', ...counts('', 3) });
  expect($('[role="tab"]').textContent).toBe('Live Fleet');
  await show({}, counts('org/two', 5));
  expect($('[role="tab"]').textContent).toBe('Live Fleet (5)');
});

test('a subsystem that is no longer there is not chosen again when it comes back', async () => {
  const turn = (file: string) => ({ status: 'done', repo: 'tree-db/treedb', agent_id: file, created_at: NOW, files_touched: [file], work_summary: 'Done.' });
  const [kv, sql] = [turn('engine/kv/api.go'), turn('engine/sql/plan.go')];
  const chosen = () => $$('.subsystem-filter-group button').filter((b) => b.getAttribute('aria-pressed') === 'true').map((b) => b.textContent);
  await show({ '/api/turns': { turns: [kv, sql] } }, { subview: 'checkpoints' });
  await press($$('.subsystem-filter-group button')[1]);
  expect([chosen()[0], $$('.checkpoint-card').length]).toEqual([expect.stringMatching(/\(1\)$/), 1]);
  const kept = $('.checkpoint-card').textContent;
  await show({ '/api/turns': new Error('busy') });
  expect($('.checkpoint-card').textContent).toBe(kept);
  await show({ '/api/turns': { turns: [kept.includes('kv') ? sql : kv] } });
  expect(chosen()).toEqual(['All subsystems (1)']);
  await show({ '/api/turns': { turns: [kv, sql] } });
  expect(chosen()).toEqual(['All subsystems (2)']);
});

test('checkpoints of another time do not stay while the right ones load', async () => {
  const turn = { status: 'done', repo: 'org/one', agent_id: 'ann', created_at: NOW, work_summary: 'Done.' };
  await show({ '/api/turns': { turns: [turn] } }, { subview: 'checkpoints' });
  expect($$('.checkpoint-card').length).toBe(1);
  const next = later();
  const reading = show({ '/api/turns': () => next.promise }, { window: '7d' });
  await tick();
  expect($$('.checkpoint-card').length).toBe(0);
  expect($$('.skeleton-stack').filter((node) => !node.closest('[style*="display: none"]')).length).toBe(1);
  next.done({ turns: [turn, { ...turn, agent_id: 'bob' }] });
  await reading;
  expect($$('.checkpoint-card').length).toBe(2);
});

test('checkpoints are grouped by project, filtered, and show their measurements', async () => {
  const bad = '<img src=x>';
  const turns = [
    { status: 'done', repo: 'snissn/JSONBench', agent_id: bad, task_ref: '#15', head_sha: 'abcdef1234567890abcdef1234567890abcdef12', created_at: NOW - 60, files_touched: ['engine/kv/api.go'], work_summary: `Ordered reads (~175.8 → ~151.1 ns/op). ${bad}`, next_steps: ['More'] },
    { status: 'done', repo: 'tree-db/treedb', agent_id: 'kv', created_at: NOW, files_touched: ['engine/kv/api.go'], work_summary: 'Cleaned up.' },
  ];
  await show({ '/api/turns': { turns } }, { subview: 'checkpoints' });
  expect(api.get.mock.calls.map(([path]) => path)).toEqual(['/api/turns?status=done&limit=101&window=24h']);
  expect(texts('.measurement-delta')).toEqual(['~175.8 → ~151.1 ns/op']);
  expect($$('img')).toEqual([]);
  expect(texts('.checkpoint-project-name').sort()).toEqual(['tree-db/JSONBench', 'tree-db/treedb']);
  await press(button('With measurements (1)'));
  expect(texts('.checkpoint-project-name')).toEqual(['tree-db/JSONBench']);
  await press($('.checkpoint-project-btn'));
  expect(ui.navigate).toHaveBeenLastCalledWith('agents', { subview: 'checkpoints', repo: 'tree-db/JSONBench' });
  await press($('.checkpoint-card button'));
  expect($('.checkpoint-details').textContent).toMatch(/Ordered reads.*More.*engine\/kv\/api\.go/);
  expect($$('.checkpoint-meta a').length).toBe(2); // the links stay in the first line
  expect($$('.checkpoint-details a').length).toBe(2);
  search('nothing like it');
  expect($('.empty-state').textContent).toContain('No checkpoints match');
  await press(button('Reset filters'));
  expect($('.measurements-toggle-btn').getAttribute('aria-pressed')).toBe('false');
  search('');
  await show({ '/api/turns': new Error('down') });
  expect([$$('.checkpoint-card').length, $('.inline-error-bar span').textContent]).toEqual([2, 'Background refresh failed: down']);
});

test('more than 100 turns', async () => {
  const turns = Array.from({ length: 101 }, (_, i) => ({ status: 'done', repo: 'org/one', created_at: NOW, work_summary: `Result ${i}.` }));
  await show({ '/api/turns': { turns } }, { subview: 'checkpoints' });
  expect([$$('.checkpoint-card').length, $('.badge-info').textContent]).toEqual([100, 'Latest 100 turns']);
});

test('subagents without a name, and names that are not text for a page', async () => {
  const bad = '<script>1</script>';
  await show(live(agent(bad, { lane: bad, branch: bad, current_work: `${bad}!` }), ...['', ''].map(() => ({ parent_agent_id: bad, status: 'working', last_seen_at: NOW }))));
  await press($('.subagent-toggle-btn'));
  expect(texts('.subagent-row code').every((name) => name === 'subagent')).toBe(true);
  expect([$$('script'), $('.agent-headline').textContent]).toEqual([[], bad]);
});

test('leaving the page cancels what is on its way', async () => {
  const signals: AbortSignal[] = [];
  const waits = later();
  api.get.mockImplementation((path: string, opts: { signal: AbortSignal }) => {
    if (path.startsWith('/api/agents?view=now')) return Promise.resolve({ agents: [agent('ann')] });
    signals.push(opts.signal);
    return waits.promise;
  });
  await page.refresh(t.frame);
  await tick();
  await press($('.inactive-drawer-toggle'));
  await press(button('Message'));
  await type($('[name="body"]'), 'x');
  const sent = later();
  api.post.mockReturnValueOnce(sent.promise);
  await submit();
  page.unmount();
  root().innerHTML = '<p>Another page</p>';
  waits.done({ agents: [agent('late')], runs: [] });
  sent.done({ id: 'm' });
  await tick();
  expect(signals.map((s) => s.aborted)).toEqual([true, true]);
  expect(root().innerHTML).toBe('<p>Another page</p>');
  expect(ui.emitToast).not.toHaveBeenCalled();
  page.mount(t.frame);
});

test('the first steps are only for a server that never recorded anything', async () => {
  const overview = (inactive: number, queries: number) => ({ repo_count: 1, agents: { active_total_count: 0, inactive_count: inactive }, activity: { turns_window: 0, sessions_count: 0, queries_window: queries } });
  const seen = [];
  for (const o of [overview(0, 0), overview(3, 0), overview(0, 12), null]) {
    await show(live(), { overview: o });
    seen.push(Boolean($('.onboarding-checklist')));
  }
  expect(seen).toEqual([true, false, false, false]);
  expect($('.empty-state').textContent).toContain('No active agents right now');
});

test('the commands that connect an agent can be copied', async () => {
  const writeText = vi.fn(async () => {});
  vi.stubGlobal('navigator', Object.assign(Object.create(navigator), { clipboard: { writeText } }));
  await show(live(), { repo: 'org/one' });
  await press($('.connect-drawer-toggle'));
  expect(texts('.snippet-pre')[1]).toMatch(/^curl -N "http.*\/api\/messages\/stream\?agent_id=my-agent&repo=org%2Fone&transport=sse"$/);
  await press(button('Copy'));
  expect(writeText).toHaveBeenCalledWith(expect.stringContaining('watch_messages.py'));
  expect(ui.emitToast).toHaveBeenLastCalledWith('Copied watch_messages.py (zero-token wakeups)', 'ok');
});
