import { expect, test } from 'vitest';
import page from '../src/pages/settings';
import { inFrame, later, tick } from './tools';

const t = inFrame(page, { repo: 'org/repo' });
const { $, $$, api, at, button, texts, ui } = t;
const now = Math.floor(Date.now() / 1000);
const rules = [{ rule: 'new_error', on: true }, { rule: 'error_rate', on: true, limit: 10 }, { rule: 'daily_cost', on: false }, { rule: 'other', on: false }];
const alerts = (more = {}) => ({ configured: true, target: 'hooks.example.com', format: 'slack', can_change: true, incomplete: [], rules, active: [], deliveries: [], ...more });
const sent = (more = {}) => ({ id: 'd1', created_at: now - 120, state: 'sent', attempts: 1, items: [], ...more });
const show = async (data: object) => { api.get.mockResolvedValueOnce(data); await page.refresh(t.frame); };
const press = async (name: string) => { button(name).click(); await tick(); };
const status = () => $('[role=status]');

test('where alerts go, and the rules', async () => {
  await show(alerts());
  expect(api.get.mock.calls.map((c) => c[0])).toEqual(['/api/alerts']);
  expect($('.settings-line').textContent).toBe('Messages go to hooks.example.com (Slack).');
  expect(status().hidden).toBe(true);
  expect(texts('.settings-rules tbody td')).toEqual([
    'New errors', 'An error is seen for the first time, or again after it was resolved', 'On',
    'Error rate', '10% or more of the steps of the last hour failed', 'On',
    'Cost per day', 'The cost of a day is high', 'Off',
    'other', '', 'Off',
  ]);
  expect($('[data-row=daily_cost] .badge').title).toBe('Set daily_cost_usd in repos.toml');
  expect(texts('.panel-card > p').slice(2)).toEqual(['Nothing.', 'No message yet.']);
  await show(alerts({ format: 'json' }));
  expect($('.settings-line').textContent).toBe('Messages go to hooks.example.com (JSON).');
});

test('what is active links to its place, for all projects', async () => {
  const active = [{ rule: 'new_error', key: 'a', title: 'timeout', detail: '3 times', path: '?view=issues&issue=00ab&window=24h', since: now }, { rule: 'quiet_run', key: 'a', title: 'No place', since: now }];
  await show(alerts({ active }));
  const link = $<HTMLAnchorElement>('a.settings-title');
  expect([link.textContent, link.getAttribute('href')]).toEqual(['timeout', '?view=issues&issue=00ab&window=24h']);
  link.click();
  expect(ui.navigate).toHaveBeenCalledWith('issues', { subview: '', anchor: '', params: { issue: '00ab' }, window: '24h', repo: '' });
  expect($$('.settings-items li')[0].textContent).toMatch(/^timeout3 timessince ./);
  expect($('span.settings-title').textContent).toBe('No place');
});

test('a link without a time keeps the chosen one', async () => {
  await show(alerts({ active: [{ rule: 'new_error', key: 'a', title: 'timeout', path: '?view=issues', since: now }] }));
  expect($('a.settings-title').getAttribute('href')).toBe('?view=issues&window=7d');
  api.get.mockReturnValueOnce(later().promise);
  void page.refresh(at({ window: '24h' }));
  expect($('a.settings-title').getAttribute('href')).toBe('?view=issues&window=24h');
});

test('the last messages and what became of them', async () => {
  await show(alerts({ deliveries: [
    sent({ id: 'a', test: true }),
    sent({ id: 'b', state: 'failed', attempts: 5, error: 'the target answered 500', items: [{ state: 'firing', title: 'high cost', detail: '$60' }, { state: 'ended', title: 'timeout', path: '?view=issues' }], more: 2 }),
    sent({ id: 'c', state: 'muted', items: [{ title: 'x' }], more: 0 }),
  ] }));
  expect(texts('.settings-log tbody td')).toEqual([
    '2m ago', 'Test message', 'Sent',
    '2m ago', 'high cost$60OvertimeoutAnd 2 more.', 'Failedthe target answered 500, 5 attempts',
    '2m ago', 'x', 'MutedNot sent',
  ]);
  expect($$('.settings-log .badge').map((b) => b.className)).toEqual(['badge badge-ok', 'badge', 'badge badge-danger', 'badge']);
  expect($('.settings-log td span').title).not.toBe('');
});

test('the test message is sent once, and the page tells how it went', async () => {
  await show(alerts());
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  button('Send test message').focus();
  await press('Send test message');
  expect($$('button').map((b) => b.getAttribute('aria-disabled'))).toEqual(['true', 'true', 'true', 'true']);
  await press('Send test message');
  await press('1 hour');
  expect(api.post.mock.calls).toEqual([['/api/alerts/test', {}]]);
  expect(ui.refresh).not.toHaveBeenCalled();
  slow.done({ delivery: { state: 'sent', attempts: 1 } });
  await tick();
  expect(ui.emitToast.mock.calls).toEqual([['Test message sent', 'ok']]);
  expect(ui.refresh).toHaveBeenCalledTimes(1);
  expect($$('[aria-disabled]')).toEqual([]);
  expect(document.activeElement).toBe(button('Send test message'));
  api.post.mockResolvedValueOnce({ delivery: { state: 'failed', attempts: 1, error: 'no answer in time' } });
  await press('Send test message');
  expect(ui.emitToast).toHaveBeenLastCalledWith('Failed: no answer in time', 'danger');
});

test('mute, and end it', async () => {
  await show(alerts());
  expect(button('End mute')).toBe(undefined);
  api.post.mockResolvedValue({});
  await press('1 day');
  await show(alerts({ muted_until: now + 3600 }));
  expect(status().hidden).toBe(false);
  expect(status().textContent).toMatch(/^Muted until .+\. Alerts of this time are listed below, and are not sent later\.$/);
  button('End mute').focus();
  await press('End mute');
  expect(api.post.mock.calls).toEqual([['/api/alerts/mute', { hours: 24 }], ['/api/alerts/mute', { hours: 0 }]]);
  expect(ui.emitToast.mock.calls).toEqual([['Muted for 1 day', 'ok'], ['Alerts are on again', 'ok']]);
  await show(alerts());
  expect(button('End mute')).toBe(undefined);
  expect(document.activeElement).toBe(t.root().firstElementChild);
});

test('a request that fails can be sent again', async () => {
  await show(alerts());
  api.post.mockRejectedValueOnce(new Error('not allowed'));
  await press('1 hour');
  expect(ui.emitToast.mock.calls).toEqual([['not allowed', 'danger']]);
  expect(ui.refresh).toHaveBeenCalledTimes(1);
  api.post.mockResolvedValueOnce({});
  await press('1 hour');
  expect(ui.emitToast).toHaveBeenLastCalledWith('Muted for 1 hour', 'ok');
});

test('no buttons for somebody who may not change it, or when nothing can be sent', async () => {
  await show(alerts({ can_change: false, incomplete: ['error_rate'] }));
  expect($$('button')).toEqual([]);
  expect(status().textContent).toBe('Not checked right now, because the data is not complete: Error rate. Test messages and mute need allow_repo_admin = true in repos.toml.');
  await show(alerts({ problem: 'the address is not set', incomplete: ['error_rate'] }));
  expect($$('button')).toEqual([]);
  expect([$('.settings-problem').textContent, status().hidden]).toEqual(['No alerts are sent: the address is not set.', true]);
  await show(alerts({ problem: 'the address is not set', can_change: false }));
  expect(status().textContent).toBe('');
  await show(alerts());
  expect($('.settings-problem')).toBe(null);
});

test('alerts that are not set up: what to do', async () => {
  await show({ configured: false });
  expect($('h2').textContent).toBe('Alerts are not set up');
  expect($('pre').textContent).toContain('webhook_url_env');
  await show(alerts());
  expect([$('pre'), $$('.panel-card').length]).toEqual([null, 3]);
});

test('a failure: the reason, and later the data that was there', async () => {
  expect($('.settings-view').textContent).toBe('');
  api.get.mockRejectedValueOnce(Object.assign(new Error('Only for admins'), { status: 403 }));
  await page.refresh(t.frame);
  expect([$('.empty-title').textContent, $('.empty-detail').textContent, $('.error-state')]).toEqual(['Alerts are not shown', 'Only for admins', null]);
  api.get.mockRejectedValueOnce(new Error('down'));
  await page.refresh(t.frame);
  expect([$('.error-detail').textContent, $('.empty-state')]).toEqual(['down', null]);
  await press('Retry');
  expect(ui.refresh).toHaveBeenCalledTimes(1);
  await show(alerts());
  expect($('.error-state')).toBe(null);
  api.get.mockRejectedValueOnce(new Error('down'));
  await expect(page.refresh(at({ window: '24h' }))).rejects.toThrow('down'); // the frame tells it
  expect($$('.panel-card').length).toBe(3);
});
