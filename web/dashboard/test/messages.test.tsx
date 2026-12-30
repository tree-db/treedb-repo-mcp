import { afterEach, expect, test, vi } from 'vitest';
import page from '../src/pages/messages';
import { inFrame, later, tick } from './tools';

const t = inFrame(page as any);
const { $, $$, api, at, button, root, ui } = t;
const NOW = Math.floor(Date.now() / 1000);
const agent = (id: string, more = {}) => ({ agent_id: id, push_connected: true, repo: `org/${id}`, ...more });
const message = (id: string, more = {}) => ({ id, from_agent_id: 'ann', to_agent_id: 'bob', subject: `Subject ${id}`, body: 'text', priority: 'normal', created_at: NOW, ...more });
const answer = (messages: object[] | string, agents: object[] | null = [agent('ann')]) => ({ results: {
  messages: typeof messages === 'string' ? { status: 503, body: { error: messages } } : { status: 200, body: { messages } },
  agents: agents ? { status: 200, body: { agents } } : { status: 503, body: {} },
} });
const show = async (one: object, change = {}) => { api.batch.mockResolvedValueOnce(one); await page.refresh(at(change)); };
const asked = () => api.batch.mock.calls.map(([requests]) => new URL(requests[0].path, 'http://x').searchParams);
const field = (id: string) => $<HTMLInputElement>(`#${id}`);
const values = (...ids: string[]) => ids.map((id) => field(id).value);
const type = async (id: string, value: string, event = 'input') => {
  const node = field(id);
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(node), 'value')!.set!.call(node, value);
  node.dispatchEvent(new Event(event, { bubbles: true }));
  await tick();
};
const send = async () => { $('#messageComposer').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true })); await tick(); };
const press = async (css: string) => { $(css).click(); await tick(); };
const rows = () => $$('tbody tr').map((tr) => tr.dataset.row);
const status = () => [$('#msgComposeStatus').textContent, $('#msgComposeStatus').className];
afterEach(() => { vi.useRealTimers(); });

test('rows show who, what and how it was delivered', async () => {
  expect($('.skeleton-stack')).toBeTruthy();
  const long = 'A'.repeat(200);
  await show(answer([
    message('a', { priority: 'urgent', repo: 'org/one', task_ref: '#12', pushed_live_count: 2, ack_count: 1, ack_by: { bob: 1 } }),
    message('b', { to_agent_id: '*', body: long, delivery_mode: 'piggyback', repo: 'org/one', task_ref: 'some words' }),
    message('c', { subject: '', body: 'one\ntwo', delivered_count: 3 }),
    message('d', { from_agent_id: '', to_agent_id: '' }),
  ]), { repo: 'org/one', window: 'all' });
  expect(api.batch.mock.calls[0][0]).toEqual([
    { id: 'messages', path: '/api/messages?limit=100&include_total=false&repo=org%2Fone' },
    { id: 'agents', path: '/api/agents?view=now&limit=300&repo=org%2Fone' },
  ]);
  const cells = $$('tbody tr').map((tr) => [...tr.children].map((td) => td.textContent));
  expect(cells[0].slice(1)).toEqual(['ann → bob', 'urgentorg/one#12', 'Subject atext', 'live (2) · 1 ack', 'ReplyAckThread']);
  expect(cells[1].slice(1, 5)).toEqual(['ann → ALL (*)', 'normalorg/onesome words', `Subject b${'A'.repeat(160)}…Full message${long}`, 'piggyback · 0 acks']);
  expect(cells[2].slice(3, 5)).toEqual(['one\ntwoFull messageone\ntwo', 'sent (3) · 0 acks']);
  expect(cells[3].slice(1, 5)).toEqual(['unknown → —', 'normal', 'Subject dtext', 'queued0 acks']);
  expect($$('.msg-scope-line a').map((a) => a.getAttribute('href'))).toEqual(['https://github.com/org/one/issues/12']);
  expect($('.msg-delivery-cell').title).toBe('Acked by: bob');
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(4, 4, 'messages');
});

test('text from agents is never read as HTML', async () => {
  const bad = '<img src=x><script>1</script>';
  await show(answer([message('a', { from_agent_id: bad, subject: bad, body: bad, repo: bad, task_ref: bad })], [agent(bad)]));
  expect($$('img, script')).toEqual([]);
  expect($('#messagesFeed').textContent).toContain(bad);
});

test('an agent button sets the recipient, and its project unless one was typed', async () => {
  const many = Array.from({ length: 10 }, (_, i) => agent(`live${i}`, i ? {} : { active_repo: 'org/active' }));
  await show(answer([], [...many, agent('live1'), agent('off', { push_connected: false })]));
  expect($('.msg-composer-title-group').textContent).toBe('Live Push Composer10 live');
  expect($$('.msg-rail-btn').length).toBe(9);
  expect($$('.msg-more-item').map((b) => b.dataset.target)).toEqual(['live8', 'live9', 'off']);
  expect($('.msg-recipient-rail').closest('form')).toBe(null);

  button('+ Compose').click();
  expect(document.activeElement).toBe(field('msgBody'));
  await press('[data-target="live0"]');
  expect(values('msgTo', 'msgRepo')).toEqual(['live0', 'org/active']);
  expect($('[data-target="live0"]').getAttribute('aria-pressed')).toBe('true');
  expect(document.activeElement).toBe(field('msgBody'));
  await press('[data-target="*"]');
  expect(values('msgTo', 'msgRepo')).toEqual(['*', '']);
  await type('msgRepo', 'my/own');
  $<HTMLDetailsElement>('.msg-more-recipients').open = true;
  await press('[data-target="off"]');
  expect(values('msgTo', 'msgRepo')).toEqual(['off', 'my/own']);
  expect($<HTMLDetailsElement>('.msg-more-recipients').open).toBe(false);
  await type('msgRepo', '');
  await press('[data-target="live2"]');
  expect(values('msgTo', 'msgRepo')).toEqual(['live2', 'org/live2']);
  button('Hide composer').click();
  await tick();
  expect($('.msg-composer').hidden).toBe(true);
});

test('sending says what is missing, keeps the draft after an error, and leaves out empty fields', async () => {
  await show(answer([]));
  await send();
  expect(status()).toEqual(['Recipient (To) is required.', 'msg-compose-status tone-danger']);
  await type('msgTo', ' ann ');
  await send();
  expect(status()[0]).toBe('Message body is required.');
  expect(api.post).not.toHaveBeenCalled();

  await type('msgBody', ' secret ');
  await type('msgFrom', ' ');
  api.post.mockRejectedValueOnce(new Error('secret detected'));
  await send();
  expect(api.post.mock.calls).toEqual([['/api/messages', { from_agent_id: 'owner', to_agent_id: 'ann', priority: 'normal', body: 'secret' }]]);
  expect(status()).toEqual(['secret detected', 'msg-compose-status tone-danger']);
  expect(values('msgTo', 'msgBody')).toEqual([' ann ', ' secret ']);

  await type('msgPriority', 'high', 'change');
  await type('msgSubject', 'S');
  await type('msgRepo', 'org/r');
  await type('msgTaskRef', '#1');
  await type('msgThreadId', 'th');
  api.post.mockResolvedValueOnce({ delivery_mode: 'live_push', pushed_live_count: 1 });
  ui.refreshOverview.mockRejectedValueOnce(new Error('down'));
  api.batch.mockResolvedValueOnce(answer([message('new')]));
  await send();
  expect(api.post.mock.lastCall![1]).toEqual({ from_agent_id: 'owner', to_agent_id: 'ann', priority: 'high', body: 'secret', subject: 'S', repo: 'org/r', task_ref: '#1', thread_id: 'th' });
  expect(status()).toEqual(['Sent · live push (1)', 'msg-compose-status tone-ok']);
  expect(ui.emitToast).toHaveBeenLastCalledWith('Sent · live push (1)', 'ok');
  expect(values('msgTo', 'msgSubject', 'msgBody', 'msgRepo')).toEqual([' ann ', '', '', 'org/r']);
  expect(rows()).toEqual(['new']);
});

test('text typed while a message is sent stays, one click sends once, and the feed is the one of the address by then', async () => {
  await show(answer([]));
  await type('msgTo', 'ann');
  await type('msgSubject', 'one');
  await type('msgBody', 'one');
  const post = later();
  api.post.mockReturnValueOnce(post.promise);
  await send();
  await send();
  expect(status()[0]).toBe('Sending…');
  expect(api.post).toHaveBeenCalledTimes(1);
  await type('msgBody', 'two');
  await show(answer([message('x')]), { repo: 'org/next' });
  api.batch.mockResolvedValueOnce(answer([message('y')]));
  post.done({ delivery_mode: 'piggyback' });
  await tick();
  expect(values('msgSubject', 'msgBody')).toEqual(['', 'two']);
  expect(status()[0]).toBe('Sent · piggyback');
  expect(asked().at(-1)!.get('repo')).toBe('org/next');
  expect(rows()).toEqual(['y']);
});

test('nothing happens when an answer comes after the page was left', async () => {
  await show(answer([message('a')]));
  await type('msgTo', 'ann');
  await type('msgBody', 'one');
  const [post, ack] = [later(), later()];
  api.post.mockReturnValueOnce(post.promise).mockReturnValueOnce(ack.promise);
  await send();
  await press('.msg-ack-btn');
  page.unmount();
  post.done({});
  ack.fail(new Error('late'));
  await tick();
  expect(ui.emitToast).not.toHaveBeenCalled();
  expect(api.batch).toHaveBeenCalledTimes(1);
});

test('a refresh leaves the draft, the focus and open messages alone', async () => {
  await show(answer([message('a', { body: 'x\ny' })]));
  button('+ Compose').click();
  await type('msgBody', 'draft');
  $<HTMLDetailsElement>('.msg-full-disclosure').open = true;
  await show(answer([message('b'), message('a', { body: 'x\ny' })], [agent('zoe')]));
  expect(values('msgBody')).toEqual(['draft']);
  expect(document.activeElement).toBe(field('msgBody'));
  expect($<HTMLDetailsElement>('[data-message="a"]').open).toBe(true);
});

test('text in a filter that nobody finished is not used when the page is left', async () => {
  await show(answer([message('a')]));
  const node = field('msgFilterAgent');
  node.value = 'bob';
  // A browser reports the change when it takes the field away.
  const remove = Element.prototype.removeChild;
  Element.prototype.removeChild = function gone(child) { node.dispatchEvent(new Event('change', { bubbles: true })); return remove.call(this, child) as any; };
  try { page.unmount(); } finally { Element.prototype.removeChild = remove; }
  await page.refresh(t.frame);
  page.onSearch(at({ search: 'x' })); // the frame still knows this page while the next one is loading
  await new Promise((r) => setTimeout(r, 250));
  expect(api.batch).toHaveBeenCalledTimes(1);
  page.mount(at({ search: '' }));
});

test('reply fills the form', async () => {
  await show(answer([message('a', { repo: 'org/r', task_ref: '#9' }), message('b', { subject: 'RE: x', thread_id: 'th' }), message('c', { subject: '' })]));
  const reply = async (id: string) => { await press(`[data-reply="${id}"]`); return values('msgTo', 'msgRepo', 'msgTaskRef', 'msgThreadId', 'msgSubject'); };
  expect(await reply('a')).toEqual(['ann', 'org/r', '#9', 'a', 'Re: Subject a']);
  expect(document.activeElement).toBe(field('msgBody'));
  expect(await reply('b')).toEqual(['ann', '', '', 'th', 'RE: x']);
  expect((await reply('c'))[4]).toBe('Re: thread');
});

test('acknowledging is done once per click, for the recipient or the owner', async () => {
  await show(answer([message('a'), message('b', { to_agent_id: '*' })]));
  const post = later();
  api.post.mockReturnValueOnce(post.promise);
  const first = $('[data-ack="a"]');
  first.focus();
  await press('[data-ack="a"]');
  await press('[data-ack="a"]');
  expect(first.getAttribute('aria-disabled')).toBe('true');
  api.batch.mockResolvedValueOnce(answer([message('a', { ack_count: 1 }), message('b')]));
  post.done({});
  await tick();
  expect(first.getAttribute('aria-disabled')).toBe(null);
  expect(document.activeElement).toBe(first);
  expect($('.msg-delivery-cell').textContent).toMatch(/1 ack$/);
  expect(ui.emitToast).toHaveBeenLastCalledWith('Acknowledged message as bob', 'ok');
  expect(ui.refreshOverview).toHaveBeenCalledTimes(1);

  await show(answer([message('b', { to_agent_id: '*' })]));
  api.post.mockRejectedValueOnce(new Error('no'));
  await press('[data-ack="b"]');
  expect(api.post.mock.calls).toEqual([['/api/messages/ack', { agent_id: 'bob', message_id: 'a' }], ['/api/messages/ack', { agent_id: 'owner', message_id: 'b' }]]);
  expect(status()).toEqual(['Ack failed: no', 'msg-compose-status tone-danger']);
  expect(ui.emitToast).toHaveBeenLastCalledWith('no', 'danger');
});

test('filters ask the server and start at the top of the list', async () => {
  const many = Array.from({ length: 45 }, (_, i) => message(`m${i}`));
  await show(answer(many));
  expect(rows().length).toBe(30);
  button('Show more (15 remaining)').click();
  await tick();
  expect(rows().length).toBe(45);
  expect($('.pagination-bar')).toBe(null);
  api.batch.mockResolvedValue(answer(many));
  await type('msgFilterPriority', 'urgent', 'change');
  expect(rows().length).toBe(30);
  await type('msgFilterAgent', ' bob ', 'change');
  await press('#msgIncludeExpired');
  expect(Object.fromEntries(asked().at(-1)!)).toEqual({ limit: '100', include_total: 'false', priority: 'urgent', agent_id: 'bob', window: '7d', include_expired: 'true' });
  api.batch.mockResolvedValue(answer([]));
  await page.refresh(t.frame);
  await press('#messagesFeed .empty-state button');
  expect(Object.fromEntries(asked().at(-1)!)).toEqual({ limit: '100', include_total: 'false', window: '7d' });
  expect(values('msgFilterPriority', 'msgFilterAgent')).toEqual(['all', '']);
  expect(field('msgIncludeExpired').checked).toBe(false);
  expect($('#messagesFeed').textContent).toMatch(/Send a live push message above/);
});

test('a thread keeps the message it began with', async () => {
  const start = message('a', { repo: 'org/one' });
  await show(answer([start, message('r', { thread_id: 'a', repo: 'org/one' })]));
  api.batch.mockResolvedValue(answer([message('r', { thread_id: 'a', repo: 'org/one' })]));
  await press('[data-thread="r"]');
  expect(asked().at(-1)!.get('thread_id')).toBe('a');
  expect(asked().at(-1)!.get('preserve_root')).toBe('true');
  expect([$('#activeThreadBanner').hidden, $('#activeThreadBanner .mono').textContent, values('msgFilterThread')[0]]).toEqual([false, 'a', 'a']);
  expect(rows()).toEqual(['r', 'a']);
  await page.refresh(at({ repo: 'org/two' }));
  expect(rows()).toEqual(['r']);
  await page.refresh(at({ repo: '' }));
  await type('msgFilterThread', 'other', 'change');
  expect(rows()).toEqual(['r']);
  await press('#clearThreadBtn');
  expect($('#activeThreadBanner').hidden).toBe(true);
  expect(asked().at(-1)!.has('thread_id')).toBe(false);
  expect(asked().at(-1)!.has('preserve_root')).toBe(false);
});

test('a link sets the recipient, the thread and the agent once', async () => {
  page.unmount();
  page.mount(at({ params: { to: 'zoe', thread_id: 'th', agent: 'ann' } }));
  expect($('.msg-composer').hidden).toBe(false);
  await show(answer([]));
  expect(values('msgTo', 'msgFilterThread', 'msgFilterAgent')).toEqual(['zoe', 'th', 'ann']);
  expect([asked()[0].get('thread_id'), asked()[0].get('preserve_root'), asked()[0].get('agent_id')]).toEqual(['th', 'true', 'ann']);
  await type('msgTo', 'changed');
  await press('#clearThreadBtn');
  await show(answer([]));
  expect(values('msgTo', 'msgFilterThread')).toEqual(['changed', '']);
  await show(answer([]), { params: { to: 'max', agent_id: 'max' } });
  expect(values('msgTo', 'msgFilterAgent')).toEqual(['max', 'max']);
});

test.each(['7d', 'all'])('the search filters what is there, then asks the server (%s)', async (window) => {
  vi.useFakeTimers();
  await show(answer([message('a', { body: 'Needle' }), message('b')]), { window });
  const next = later();
  api.batch.mockReturnValueOnce(next.promise);
  page.onSearch(at({ search: 'needle' }));
  expect(rows()).toEqual(['a']);
  expect(api.batch).toHaveBeenCalledTimes(1);
  await vi.advanceTimersByTimeAsync(300);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(1, 2, 'messages');
  expect(asked().at(-1)!.get('q')).toBe('needle');
  page.onSearch(at({ search: 'x' }));
  page.unmount();
  await vi.advanceTimersByTimeAsync(300);
  expect(api.batch).toHaveBeenCalledTimes(2);
  page.mount(t.frame);
});

test('a failed refresh keeps the messages of the same address and says so', async () => {
  await show(answer('busy'));
  expect($('.error-state').textContent).toMatch(/busy/);
  expect($$('.msg-rail-btn').length).toBe(2);
  api.batch.mockResolvedValueOnce(answer([message('a')]));
  await press('.error-state button');
  expect(rows()).toEqual(['a']);
  await show(answer('slow', null));
  expect(rows()).toEqual(['a']);
  expect($('.msg-inline-error').textContent).toBe('Refresh failed: slowRetry');
  expect($$('.msg-rail-btn').length).toBe(2);
  api.batch.mockRejectedValueOnce(new Error('offline'));
  await press('.msg-inline-error button');
  expect($('.msg-inline-error').textContent).toMatch(/offline/);
  api.batch.mockResolvedValueOnce(answer([message('b')]));
  await press('.msg-inline-error button');
  expect([rows(), $('.msg-inline-error')]).toEqual([['b'], null]);
  await show(answer('gone'), { repo: 'org/two' });
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(0, null);
  expect([rows(), $('.error-state').textContent]).toEqual([[], expect.stringMatching(/gone/)]);
});

test('a search that fails keeps the messages it chose from', async () => {
  await show(answer([message('apple'), message('pear')]));
  await show(answer('busy'), { search: 'apple' });
  expect([rows(), $('.msg-inline-error').textContent]).toEqual([['apple'], expect.stringContaining('busy')]);
  api.batch.mockRejectedValueOnce(new Error('offline'));
  await page.refresh(at({ search: '' }));
  expect([rows(), $('.msg-inline-error').textContent]).toEqual([['apple', 'pear'], expect.stringContaining('offline')]);
  await show(answer('busy'), { repo: 'org/other' });
  expect([rows(), Boolean($('.error-state'))]).toEqual([[], true]);
});

test('messages and recipients of another project are not offered', async () => {
  const names = () => $$('.msg-rail-btn').map((b) => b.dataset.target);
  await show(answer([message('a')], [agent('ann')]), { repo: 'org/one' });
  await show(answer('busy', null));
  expect([names(), rows()]).toEqual([['*', 'ann'], ['a']]);
  const next = later();
  api.batch.mockReturnValueOnce(next.promise);
  const refreshed = page.refresh(at({ repo: 'org/two' }));
  expect([names(), rows(), $('.msg-inline-error'), Boolean($('.skeleton-stack'))]).toEqual([['*'], [], null, true]);
  next.done(answer([], null));
  await refreshed;
  expect(names()).toEqual(['*']);
  await show(answer([], [agent('bob')]));
  api.batch.mockRejectedValueOnce(new Error('offline'));
  await page.refresh(at({ repo: 'org/three' }));
  expect(names()).toEqual(['*']);
});

test('messages that a new filter may leave out are not shown while it loads', async () => {
  await show(answer([message('a'), message('b')]));
  const next = later();
  api.batch.mockReturnValueOnce(next.promise);
  await type('msgFilterPriority', 'urgent', 'change');
  expect([rows(), Boolean($('.skeleton-stack'))]).toEqual([[], true]);
  next.done(answer([message('c', { priority: 'urgent' })]));
  await tick();
  expect(rows()).toEqual(['c']);
  api.batch.mockReturnValueOnce(later().promise);
  await press('[data-row="c"] .msg-thread-btn');
  expect([rows(), $('.skeleton-stack') === null]).toEqual([[], false]);
});

test('a late answer for the filters before is ignored', async () => {
  const slow = later();
  api.batch.mockReturnValueOnce(slow.promise);
  const first = page.refresh(t.frame);
  api.batch.mockResolvedValueOnce(answer([message('new')]));
  await type('msgFilterPriority', 'high', 'change');
  slow.done(answer([message('old')]));
  await first;
  expect(rows()).toEqual(['new']);
  expect(root().textContent).not.toMatch(/Subject old/);
});
