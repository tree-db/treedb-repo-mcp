import { beforeEach, expect, test, vi } from 'vitest';
import page from '../src/pages/compute';
import { inFrame, later, tick } from './tools';

const t = inFrame(page);
const { $, $$, api, at, button, texts, ui } = t;
const now = Math.floor(Date.now() / 1000);
const lease = (id: string, more = {}) => ({ lease_id: id, host_id: 'h1', holder_agent_id: `agent-${id}`, workload: 'go-build', slots: 1, state: 'active', affirm_in_sec: 90, repo: 'org/repo', task_ref: '#1', ...more });
const host = (more = {}, own = {}) => ({ host: { host_id: 'h1', status: 'active', max_slots: 4, cores: 8, os: 'linux', arch: 'amd64', kind: 'lan', ...own }, used_slots: 1, active_leases: [], stale_leases: [], ...more });
const waiter = (id: string, more = {}) => ({ waiter_id: id, agent_id: `agent-${id}`, workload: 'bench', created_at: now - 95, ...more });
const held = (resource: string, more = {}) => ({ resource, repo: 'org/repo', lease_id: `l-${resource}`, fence_token: 3, holder_agent_id: 'worker', state: 'active', expires_in_sec: 420, ...more });
const abandoned = (resource: string, more = {}) => held(resource, { state: 'stale', is_stale: true, stale_for_sec: 640, ...more });
const answer = (compute: object | null, leases: object | null) => ({ results: {
  compute: compute ? { status: 200, body: compute } : { status: 500, body: { error: 'pool down' } },
  leases: leases ? { status: 200, body: leases } : { status: 502 },
} });
const pool = (...hosts: object[]) => ({ hosts, waitlist: [] });
const leasesOf = (...leases: { state: string }[]) => ({ leases, summary: { active_count: leases.filter((l) => l.state === 'active').length, stale_count: leases.filter((l) => l.state === 'stale').length } });
const show = async (compute: object | null = pool(host()), leases: object | null = leasesOf()) => { api.batch.mockResolvedValue(answer(compute, leases)); await page.refresh(t.frame); };
const act = (name: string, n = 0) => $$(`[data-action="${name}"]`)[n] as HTMLButtonElement;
// Buttons wait a moment after they have changed. Tests press them later than that, unless they say otherwise.
let clock = 0;
beforeEach(() => { vi.spyOn(performance, 'now').mockImplementation(() => clock); });
const press = async (name: string, n = 0) => { clock += 1000; act(name, n).click(); await tick(); };
const again = async (name: string, detail = 0) => { act(name).dispatchEvent(new MouseEvent('click', { bubbles: true, detail })); await tick(); };
const paths = () => api.batch.mock.calls.map((c) => c[0].map((r: { path: string }) => r.path));
const leasePath = () => paths().at(-1)![1];
const refused = (result?: object) => Object.assign(new Error('active lease'), { status: 409, body: { result } });
const changed = (current_holder?: object) => refused({ conflict: 'LEASE_CHANGED', current_holder });
const seen = (resource: string) => ({ expected_lease_id: `l-${resource}`, expected_fence_token: 3 });
const type = (css: string, text: string, how: string) => { const field = $<HTMLInputElement>(css); field.focus(); field.value = text; field.dispatchEvent(new Event(how, { bubbles: true })); };
// As typing does it: React sees only a change that did not come from the page itself.
const write = (css: string, text: string) => { const field = $<HTMLInputElement>(css); Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(field, text); field.dispatchEvent(new Event('input', { bubbles: true })); };
const submit = async (css: string) => { $(css).dispatchEvent(new Event('submit', { bubbles: true, cancelable: true })); await tick(); };

test('before the first answer', () => {
  expect($$('.skeleton-stack').length).toBe(3);
  expect(texts('h2')).toEqual(['Compute Pool', 'Waiting for a host', 'Cooperative Leases & Heartbeats']);
  expect(act('toggle-claim-lease')).toBe(undefined);
});

test('one request for everything', async () => {
  await show();
  expect(paths()).toEqual([['/api/compute', '/api/leases?status=open&limit=200']]);
  t.frame = at({ repo: 'org/repo' });
  await show();
  expect(leasePath()).toBe('/api/leases?status=open&limit=200&repo=org%2Frepo');
});

test('a host with its load and its leases', async () => {
  const hs = host({
    effective_state: 'busy', exclusive_held: true, used_slots: 3, recommended_go_p: 4, unleased_load_warning: 'load without a lease', probe_error: 'no route',
    effective_mem_avail_gb: 0, pressure: { mem_avail_gb: 9, load1: 0, swap_pressure: 'warn', observed_at: now - 60 },
    active_leases: [lease('a', { exclusive: true }), lease('b', { slots: 2, state: 'pending_ack', ack_in_sec: 40 }), lease('c', { affirm_in_sec: 0, affirm_deadline: 5 }), lease('d', { affirm_in_sec: 0, expires_in_sec: 3700 }), lease('e', { affirm_in_sec: 0, workload: '', repo: '', task_ref: '' })],
    stale_leases: [lease('f', { state: undefined, stale_for_sec: 390 })],
  }, { tags: ['nvme', 'nvme'], notes: 'a note', mem_total_gb: 64 });
  await show(pool(hs, host({}, { host_id: 'h2', status: 'offline', max_slots: 0 })));
  expect(texts('#computePoolPanel .panel-summary-badges .badge')).toEqual(['2 hosts', '4/4 slots', '5 active', '1 abandoned']);
  const card = $('.host-card');
  expect(card.querySelector('.host-identity')!.textContent).toBe('h1busyEXCLUSIVE LOCK');
  expect(card.querySelector('.host-specs')!.textContent).toBe('8 cores · 64 GiB RAM · linux/amd64 · lan · -p 4');
  expect([$('.slot-meter-label').textContent, $('.slot-meter-fill').className, $('.slot-meter-fill').style.width]).toEqual(['3/4 slots', 'slot-meter-fill is-high', '75%']);
  expect(texts('.host-pressure-row > *')).toEqual(['avail 0.0 GiB', 'load1 0.00', 'swap warn', 'probe 1m ago', 'load without a lease', 'probe err: no route']);
  expect(texts('.compute-lease-row').map((row) => row!.replace(/(Release|Dismiss)$/, ' $1'))).toEqual([
    'go-buildEXCLagent-aorg/repo · #1affirm in 1m 30s Release', 'go-build2sagent-borg/repo · #1offer 40s left Release', 'go-build1sagent-corg/repo · #1affirm overdue Release',
    'go-build1sagent-dorg/repo · #1ttl 1h 1m Release', 'custom1sagent-e—active Release', 'go-build1sagent-forg/repo · #1abandoned 6m 30s Dismiss',
  ]);
  expect($$('.compute-lease-row').map((row) => row.className.replace('compute-lease-row', '').trim())).toEqual(['', 'is-offer', '', '', '', 'is-stale']);
  expect(texts('.host-leases-empty')).toEqual(['No active or stale compute leases on this host.']);
  expect($$('.sdot').map((dot) => dot.className)).toEqual(['sdot ok', 'sdot danger']);
});

test('a host is drained at once, and removed only after a question', async () => {
  await show(pool(host({ active_leases: [lease('a')] })));
  act('toggle-host-status').focus();
  await press('toggle-host-status');
  expect(api.post.mock.calls).toEqual([['/api/compute/hosts/status', { host_id: 'h1', status: 'draining' }]]);
  expect(ui.emitToast.mock.calls).toEqual([['Host h1 set to draining', 'ok']]);
  expect([api.batch.mock.calls.length, ui.refreshOverview.mock.calls.length]).toEqual([2, 1]);
  expect(document.activeElement).toBe(act('toggle-host-status'));
  act('remove-host').focus();
  await press('remove-host');
  expect(api.post).toHaveBeenCalledTimes(1);
  expect($('.confirm-label').textContent).toBe('Remove with 1 active?');
  expect(document.activeElement!.textContent).toBe('Cancel');
  button('Cancel').click();
  await tick();
  expect([$('.confirm-label'), document.activeElement]).toEqual([null, act('remove-host')]);
  document.getElementById('elsewhere')!.focus();
  page.onSearch(at({ search: 'zz' }));
  page.onSearch(at({ search: '' }));
  expect(document.activeElement!.id).toBe('elsewhere');
  await press('remove-host');
  await press('confirm-remove-host');
  expect(api.post.mock.calls[1]).toEqual(['/api/compute/hosts/remove', { host_id: 'h1' }]);
  expect($('.confirm-label')).toBe(null);
  await show(pool(host({}, { status: 'draining' })));
  expect(act('toggle-host-status').textContent).toBe('Activate');
  await press('toggle-host-status');
  expect(api.post.mock.calls[2][1]).toEqual({ host_id: 'h1', status: 'active' });
  await press('remove-host');
  expect($('.confirm-label').textContent).toBe('Remove h1?');
});

test('a lease of a host: an abandoned one goes at once, an active one after a question', async () => {
  await show(pool(host({ active_leases: [lease('a')], stale_leases: [lease('b', { state: 'stale' })] })));
  await press('release-compute-lease', 1);
  expect(api.post.mock.calls).toEqual([['/api/compute/leases/release', { lease_id: 'b', agent_id: 'owner', force: false }]]);
  await press('release-compute-lease');
  expect($('.confirm-label').textContent).toBe('Force release agent-a?');
  await press('confirm-release-compute-lease');
  expect(api.post.mock.calls[1]).toEqual(['/api/compute/leases/release', { lease_id: 'a', agent_id: 'owner', force: true }]);
  expect(ui.emitToast.mock.calls.map((c) => c[0])).toEqual(['Released stale compute lease b', 'Force-released compute lease a']);
});

test('a button does nothing while its request runs, and others work', async () => {
  await show(pool(host({ stale_leases: [lease('a', { state: 'stale' }), lease('b', { state: 'stale' })] })));
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  act('release-compute-lease').click();
  act('release-compute-lease').click();
  await tick();
  await press('release-compute-lease');
  expect([act('release-compute-lease').getAttribute('aria-disabled'), act('release-compute-lease', 1).getAttribute('aria-disabled')]).toEqual(['true', null]);
  await press('release-compute-lease', 1);
  expect(api.post.mock.calls.map((c) => c[1].lease_id)).toEqual(['a', 'b']);
  slow.fail(new Error('not now'));
  await tick();
  expect(ui.emitToast).toHaveBeenLastCalledWith('not now', 'danger');
  await press('release-compute-lease');
  expect(api.post).toHaveBeenCalledTimes(3);
});

test('a refresh keeps an open question, and only one is open', async () => {
  const both = pool(host({ active_leases: [lease('a'), lease('b')] }));
  await show(both);
  await press('release-compute-lease');
  await show(both);
  expect(texts('.confirm-label')).toEqual(['Force release agent-a?']);
  await press('release-compute-lease');
  expect(texts('.confirm-label')).toEqual(['Force release agent-b?']);
});

test('agents that wait, and hosts that are offered to one', async () => {
  const offer = (id: string, more = {}) => lease(id, { state: 'pending_ack', ack_in_sec: 40, ...more });
  await show({
    hosts: [host({ active_leases: [offer('o1', { pending_waiter_id: 'w2' }), offer('o2')] })],
    waitlist: [
      waiter('w1', { host_ids: ['h1', 'h2'], exclude_hosts: ['h3', 'h4'], repo: 'org/repo', exclusive: true }), waiter('w2', { host_id: 'h1' }),
      waiter('w3', { require_tags: ['a', 'b'] }), waiter('w4', { require_any_tags: ['a', 'b'], queue_position: 9 }), waiter('w5', { ack_in_sec: 7 }), waiter('w6'),
    ],
  });
  expect(texts('#computeWaitlistPanel .panel-summary-badges .badge')).toEqual(['6 queued', '2 pending_ack']);
  expect(texts('.waitlist-row')).toEqual([
    'OFFERagent-o2o2h1go-buildorg/repo · #1pending_ack · 40s leftRelease Offer', '#1agent-w1w1h1|h2 (-h3,h4)benchEXCLorg/repowaiting 1m 35sCancel',
    'OFFERagent-w2w2h1bench—pending_ack · 40s leftRelease Offer', '#3agent-w3w3tags:a&bbench—waiting 1m 35sCancel', '#9agent-w4w4any-tag:a|bbench—waiting 1m 35sCancel',
    'OFFERagent-w5w5autobench—pending_ack · 7s left', '#6agent-w6w6autobench—waiting 1m 35sCancel',
  ].map((row) => expect.stringMatching(new RegExp(`^${row.replace(/[()|.*]/g, '\\$&').replace('1m 35s', '1m 3[5-9]s')}$`))));
  await press('release-compute-lease');
  expect(texts('.confirm-label')).toEqual(['Force release agent-o1?']);
  await press('cancel-waiter');
  await press('release-offer', 1);
  expect(texts('.confirm-label')).toEqual(['Release offer o1?']);
  await press('confirm-release-offer');
  expect(api.post.mock.calls).toEqual([['/api/compute/waitlist/cancel', { waiter_id: 'w1' }], ['/api/compute/leases/release', { lease_id: 'o1', agent_id: 'owner', force: true }]]);
});

test('what agents have claimed', async () => {
  await show(pool(), { leases: [
    held('issue:1', { branch: 'b', task_ref: '#1', holder_host: 'h', heartbeat_count: 4, last_heartbeat_at: now - 60, fence_token: 3, summary: 'the work' }), abandoned('issue:2', { repo: '' }),
    held('issue:3', { state: 'released', released_at: now - 120, release_reason: 'done' }), held('issue:4', { state: 'overridden', fence_token: 0 }),
  ], summary: { active_count: 1, stale_count: 2 } });
  expect(texts('#leasesPanel .panel-summary-badges .badge')).toEqual(['1 active', '2 abandoned', '1 open']);
  expect(texts('.coop-lease-row')).toEqual([
    'activeissue:1org/repo#3the workworker · branch:b · #1 · @h · 4 hb · last 1m agoexpires in 7mReleaseOverride',
    'releasedissue:3org/repo#3workerreleased 2m agodone', 'overriddenissue:4org/repoworkeroverridden—',
  ]);
  button('all').click();
  await tick();
  expect(leasePath()).toBe('/api/leases?status=all&limit=200');
  expect($$('[aria-pressed=true]').map((b) => b.textContent)).toEqual(['all']);
  expect($('.coop-lease-row.is-stale').textContent).toBe('abandonedissue:2#3workernot closed cleanly · 10m 40sRetireOverride');
});

test('releasing: my own, one of an agent, and one that is still active', async () => {
  await show(pool(), leasesOf(held('mine', { holder_agent_id: 'owner' }), held('theirs')));
  await press('release-own-lease');
  expect(api.post.mock.calls).toEqual([['/api/leases/release', { resource: 'mine', agent_id: 'owner', lease_id: 'l-mine', reason: 'released via dashboard' }]]);
  api.post.mockRejectedValueOnce(refused());
  act('retire-lease').focus();
  await press('retire-lease');
  const body = { resource: 'theirs', repo: 'org/repo', agent_id: 'owner', reason: 'released via dashboard', release_only: true, ...seen('theirs') };
  expect(api.post.mock.calls[1]).toEqual(['/api/leases/override', { ...body, force: false }]);
  expect([ui.emitToast.mock.calls.length, $('.confirm-label').textContent, document.activeElement!.textContent]).toEqual([1, 'Active lease #3 (worker). Force release?', 'Cancel']);
  await press('confirm-force-retire');
  expect(api.post.mock.calls[2]).toEqual(['/api/leases/override', { ...body, force: true }]);
  expect(ui.emitToast).toHaveBeenLastCalledWith('Force-released lease theirs', 'ok');
  api.post.mockRejectedValueOnce(new Error('down'));
  await press('retire-lease');
  expect([ui.emitToast.mock.lastCall, $('.confirm-label')]).toEqual([['down', 'danger'], null]);
});

test('taking a lease over: a reason, and a question when it is still active', async () => {
  await show(pool(), leasesOf(held('x')));
  act('start-override-lease').focus();
  await press('start-override-lease');
  const field = $<HTMLInputElement>('.override-reason-input');
  expect([field.value, document.activeElement]).toEqual(['override via dashboard', field]);
  write('.override-reason-input', ' ');
  await press('submit-override-lease');
  expect([api.post.mock.calls.length, ui.emitToast.mock.lastCall]).toEqual([0, ['Override reason is required', 'danger']]);
  write('.override-reason-input', ' urgent ');
  await show(pool(), leasesOf(held('x', { expires_in_sec: 5 })));
  expect([$('.override-reason-input'), field.value]).toEqual([field, ' urgent ']);
  api.post.mockRejectedValueOnce(refused());
  await press('submit-override-lease');
  const body = { resource: 'x', repo: 'org/repo', agent_id: 'owner', reason: 'urgent', ...seen('x') };
  expect($('.confirm-label').textContent).toBe('Active lease #3 (worker). Force override?');
  await press('confirm-force-override');
  expect(api.post.mock.calls).toEqual([['/api/leases/override', { ...body, force: false }], ['/api/leases/override', { ...body, force: true }]]);
  expect([$('.confirm-label'), $('.override-reason-input')]).toEqual([null, null]);
  await press('start-override-lease');
  button('Cancel').click();
  await tick();
  expect(document.activeElement).toBe(act('start-override-lease'));
  await press('start-override-lease');
  await press('submit-override-lease');
  expect([ui.emitToast.mock.lastCall, $('.override-reason-input')]).toEqual([['Took over lease x', 'ok'], null]);
});

test('the same issue number in two projects: the question is about one of them', async () => {
  await show(pool(), leasesOf(held('issue:1', { lease_id: '' }), held('issue:1', { lease_id: '', repo: 'org/other' })));
  api.post.mockRejectedValueOnce(refused());
  await press('retire-lease', 1);
  expect($$('.confirm-label').length).toBe(1);
  await show(pool(), leasesOf(held('issue:1', { lease_id: '', repo: 'org/other' }), held('issue:1', { lease_id: '' })));
  await press('start-override-lease');
  expect([$('.confirm-label'), $$('.override-reason-input').length]).toEqual([null, 1]);
  button('Cancel').click();
  await tick();
  api.post.mockRejectedValueOnce(refused());
  await press('retire-lease');
  await show(pool(), leasesOf(held('issue:1', { lease_id: '' }), held('issue:1', { lease_id: '', repo: 'org/other' })));
  await press('confirm-force-retire');
  expect(api.post.mock.lastCall![1].repo).toBe('org/other');
});

test('retiring all abandoned leases, one after the other', async () => {
  await show(pool(), leasesOf(abandoned('a')));
  type('[aria-label="Filter leases by holder"]', ' worker ', 'change');
  await tick();
  const slow = later();
  api.get.mockReturnValueOnce(slow.promise);
  await press('release-all-stale');
  await press('release-all-stale');
  expect([act('release-all-stale').textContent, act('release-all-stale').getAttribute('aria-disabled')]).toEqual(['Retiring…', 'true']);
  expect(api.get.mock.calls).toEqual([['/api/leases?status=stale&limit=500&agent_id=worker']]);
  api.post.mockResolvedValueOnce({}).mockRejectedValueOnce(new Error('held again'));
  slow.done({ leases: [abandoned('a'), held('b'), abandoned('c', { holder_agent_id: 'worker-2' }), abandoned('d')] });
  await tick();
  expect(api.post.mock.calls.map((c) => c[1])).toEqual(['a', 'd'].map((resource) => ({ resource, repo: 'org/repo', agent_id: 'owner', reason: 'stale lease cleanup via dashboard', force: false, release_only: true, ...seen(resource) })));
  expect($('.release-outcome-banner.has-errors span').textContent).toBe('Released 1 of 2 stale leases — failed: d: held again');
  expect(ui.emitToast.mock.lastCall).toEqual(['Released 1 of 2 stale leases (1 failed)', 'danger']);
  expect(api.batch.mock.calls.length).toBe(3); // the first one, the filter, and after the work
  api.get.mockRejectedValueOnce(new Error('down'));
  await press('release-all-stale');
  expect($('.release-outcome-banner')).toBe(null);
  expect(ui.emitToast.mock.lastCall).toEqual(['down', 'danger']);
  api.get.mockResolvedValueOnce({ leases: [abandoned('a')] });
  await press('release-all-stale');
  expect([$('.release-outcome-banner').className, ui.emitToast.mock.lastCall]).toEqual(['release-outcome-banner', ['Released 1 of 1 stale leases', 'ok']]);
  button('Dismiss').click();
  await tick();
  expect($('.release-outcome-banner')).toBe(null);
});

test('a link to abandoned leases goes there once, and its button stands out', async () => {
  const scroll = vi.fn();
  Element.prototype.scrollIntoView = scroll;
  const link = at({ params: { status: ' Stale ' } });
  const highlight = () => act('release-all-stale').dataset.highlight;
  await show(pool(), leasesOf(abandoned('a')));
  expect(leasePath()).toBe('/api/leases?status=stale&limit=200');
  expect([scroll.mock.contexts, highlight()]).toEqual([[$('#leasesPanel')], 'true']);
  await show(pool(), leasesOf(abandoned('a')));
  expect([scroll.mock.calls.length, highlight()]).toEqual([1, 'true']);
  button('active').click();
  await tick();
  expect([leasePath(), highlight()]).toEqual(['/api/leases?status=active&limit=200', 'false']);
  const calls = api.batch.mock.calls.length;
  button('active').click();
  await tick();
  expect(api.batch.mock.calls.length).toBe(calls);
  await page.refresh(link); // the address still has it
  expect(leasePath()).toBe('/api/leases?status=active&limit=200');
  await page.refresh(at({ params: {} }));
  await page.refresh(link);
  expect([leasePath(), scroll.mock.calls.length]).toEqual(['/api/leases?status=stale&limit=200', 2]);
  await page.refresh(at({ params: { status: 'nonsense' } }));
  expect([leasePath(), highlight()]).toEqual(['/api/leases?status=stale&limit=200', 'true']);
  page.unmount();
  page.mount(t.frame);
  await show(pool(), leasesOf(abandoned('a')));
  expect(highlight()).toBe('false');
});

test('filters for the project and the holder', async () => {
  t.frame = at({ repo: 'org/repo' });
  await show();
  type('[aria-label="Filter leases by repository"]', ' org/other ', 'change');
  await tick();
  expect(leasePath()).toBe('/api/leases?status=open&limit=200&repo=org%2Fother');
  type('[aria-label="Filter leases by holder"]', 'worker', 'change');
  await tick();
  expect(leasePath()).toBe('/api/leases?status=open&limit=200&repo=org%2Fother&agent_id=worker');
  page.unmount();
  page.mount(t.frame);
  await show();
  expect(leasePath()).toBe('/api/leases?status=open&limit=200&repo=org%2Frepo');
});

test('the search chooses from all three lists', async () => {
  await show({ hosts: [host({ active_leases: [lease('a')] }), host({}, { host_id: 'h2', tags: ['nvme'] })], waitlist: [waiter('w1', { task_ref: 'A-1' })] }, leasesOf(held('issue:1', { summary: 'agent-a waits' })));
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(4, 4, 'items');
  const calls = api.batch.mock.calls.length;
  page.onSearch(at({ search: ' Agent-A ' }));
  expect([$$('.host-card').length, $$('.waitlist-row').length, $$('.coop-lease-row').length]).toEqual([1, 0, 1]);
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(2, 4, 'items');
  expect(texts('.empty-state')).toEqual(['No matching waitlist entriesNo queued requests matched " Agent-A ".']);
  page.onSearch(at({ search: 'NVME' }));
  expect([texts('.host-id'), texts('.empty-title')]).toEqual([['h2'], ['No matching waitlist entries', 'No matching cooperative leases']]);
  page.onSearch(at({ search: 'zz' }));
  expect($('.empty-title').textContent).toBe('No matching compute hosts');
  expect(api.batch.mock.calls.length).toBe(calls);
});

test('nothing there', async () => {
  await show(pool(), { leases: [abandoned('a')] });
  expect(texts('.empty-title')).toEqual(['No compute hosts registered', 'No agents are waiting.', 'No open cooperative leases']);
  expect(texts('.empty-detail')[2]).toBe('1 abandoned lease excluded from open (auto-clears after 24h). View the abandoned tab to inspect.');
  await show({}, {});
  expect(texts('.empty-detail')[2]).toBe('Agents claim cooperative heartbeat leases to prevent conflicting edits.');
  button('abandoned').click();
  await tick();
  expect(texts('.empty-title')[2]).toBe('No abandoned cooperative leases');
});

test('a failed refresh keeps what is there, but not the leases of another filter', async () => {
  await show(null, null);
  expect(texts('.error-detail')).toEqual(['pool down', 'HTTP 502']);
  expect(texts('.empty-state')).toEqual(['Waitlist unavailablepool down']);
  expect(act('toggle-claim-lease')).not.toBe(undefined);
  $$('.error-state button')[0].click();
  await tick();
  expect(api.batch).toHaveBeenCalledTimes(2);
  await show(pool(host()), leasesOf(held('x')));
  expect($('.compute-error-banner')).toBe(null);
  await show(null, null);
  expect($('.compute-error-text').textContent).toBe('Refresh failed (showing last good snapshot): Compute Pool: pool down · Cooperative Leases: HTTP 502');
  expect([$$('.host-card').length, $$('.coop-lease-row').length]).toEqual([1, 1]);
  api.batch.mockRejectedValue(new Error('no answer'));
  button('released').click();
  await tick();
  expect($('.compute-error-text').textContent).toBe('Refresh failed (showing last good snapshot): Compute Pool: no answer');
  expect([$$('.host-card').length, $$('.coop-lease-row').length, texts('.error-detail')]).toEqual([1, 0, ['no answer']]);
});

test('registering a host', async () => {
  await show();
  await press('toggle-register-host');
  const form = '#computePoolPanel form';
  $<HTMLInputElement>(`${form} [name=host_id]`).value = ' h9 ';
  $<HTMLInputElement>(`${form} [name=tags]`).value = 'nvme, , go';
  await show(); // a refresh keeps what was typed
  $<HTMLInputElement>(`${form} [name=allow_exclusive]`).click();
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit(form);
  await submit(form);
  expect(api.post.mock.calls).toEqual([['/api/compute/hosts', { host_id: 'h9', ssh_target: '', kind: 'lan', os: 'linux', arch: 'amd64', cores: 8, mem_total_gb: 32, max_slots: 2, tags: ['nvme', 'go'], allow_exclusive: false, notes: '' }]]);
  slow.fail(new Error('taken'));
  await tick();
  expect([ui.emitToast.mock.lastCall, $<HTMLInputElement>(`${form} [name=host_id]`).value]).toEqual([['taken', 'danger'], ' h9 ']);
  await submit(form);
  expect([ui.emitToast.mock.lastCall, $(form), ui.refreshOverview.mock.calls.length]).toEqual([['Registered compute host h9', 'ok'], null, 1]);
});

test('claiming a lease', async () => {
  t.frame = at({ repo: 'org/repo' });
  await show();
  await press('toggle-claim-lease');
  const form = '#leasesPanel form';
  $<HTMLInputElement>(`${form} [name=resource]`).value = '  ';
  await submit(form);
  expect([api.post.mock.calls.length, ui.emitToast.mock.lastCall]).toEqual([0, ['resource is required', 'danger']]);
  $<HTMLInputElement>(`${form} [name=resource]`).value = 'issue:9';
  $<HTMLInputElement>(`${form} [name=agent_id]`).value = '';
  await submit(form);
  expect(api.post.mock.calls).toEqual([['/api/leases/acquire', { resource: 'issue:9', repo: 'org/repo', agent_id: 'owner', branch: '', task_ref: '', summary: '', ttl_sec: 300 }]]);
  expect(ui.emitToast.mock.lastCall).toEqual(['Claimed lease on issue:9', 'ok']);
  await press('toggle-claim-lease');
  await press('toggle-claim-lease');
  expect($(form)).toBe(null);
});

test('a form that was closed and opened again stays open when the first one was sent', async () => {
  await show();
  await press('toggle-claim-lease');
  const form = '#leasesPanel form';
  $<HTMLInputElement>(`${form} [name=resource]`).value = 'issue:9';
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise);
  await submit(form);
  await press('toggle-claim-lease');
  await press('toggle-claim-lease');
  slow.done({});
  await tick();
  expect([$(form) !== null, ui.emitToast.mock.lastCall]).toEqual([true, ['Claimed lease on issue:9', 'ok']]);
});

test('what ends after the page was left changes nothing', async () => {
  await show(pool(host()), leasesOf(held('x'), abandoned('y')));
  const slow = [later(), later(), later()];
  for (const s of slow) api.post.mockReturnValueOnce(s.promise);
  api.get.mockResolvedValueOnce({ leases: [abandoned('y'), abandoned('z')] });
  await press('toggle-host-status');
  await press('retire-lease');
  await press('release-all-stale');
  const calls = api.batch.mock.calls.length;
  page.unmount();
  slow[0].done({});
  slow[1].fail(refused());
  slow[2].done({});
  await tick();
  expect([api.post.mock.calls.length, api.batch.mock.calls.length, ui.emitToast.mock.calls, ui.refreshOverview.mock.calls]).toEqual([3, calls, [], []]);
  page.mount(t.frame);
});

test('failures and forms that end after the page was left say nothing', async () => {
  const leave = async (start: () => Promise<void>, slow: ReturnType<typeof later>, how: 'done' | 'fail') => {
    await show(pool(host()), leasesOf(held('x'), abandoned('y')));
    await start();
    page.unmount();
    if (how === 'done') slow.done({ leases: [] });
    else slow.fail(new Error('late'));
    await tick();
    page.mount(t.frame);
  };
  for (const how of ['done', 'fail'] as const) {
    const [post, form, get] = [later(), later(), later()];
    api.post.mockReturnValueOnce(post.promise).mockReturnValueOnce(form.promise);
    api.get.mockReturnValueOnce(get.promise);
    await leave(() => press('toggle-host-status'), post, how);
    await leave(async () => {
      await press('toggle-claim-lease');
      $<HTMLInputElement>('#leasesPanel form [name=resource]').value = 'issue:9';
      await submit('#leasesPanel form');
    }, form, how);
    await leave(() => press('release-all-stale'), get, how);
  }
  expect([api.post.mock.calls.length, api.get.mock.calls.length, ui.emitToast.mock.calls, ui.refreshOverview.mock.calls]).toEqual([4, 2, [], []]);
});

test('pressing twice does not do the opposite', async () => {
  await show(pool(host()));
  api.batch.mockResolvedValue(answer(pool(host({}, { status: 'draining' })), leasesOf()));
  await press('toggle-host-status');
  expect(act('toggle-host-status').textContent).toBe('Activate');
  clock += 800;
  await again('toggle-host-status');
  expect(api.post).toHaveBeenCalledTimes(1);
  clock += 1;
  await again('toggle-host-status');
  expect(api.post.mock.calls.map((c) => c[1].status)).toEqual(['draining', 'active']);
});

test('a double click does not answer the question it opened', async () => {
  await show(pool(host({ active_leases: [lease('a')] })));
  await press('remove-host');
  await again('confirm-remove-host');
  clock += 1000;
  await again('confirm-remove-host', 2);
  button('Cancel').dispatchEvent(new MouseEvent('click', { bubbles: true, detail: 2 }));
  await tick();
  expect(api.post).not.toHaveBeenCalled();
  expect($('.confirm-label')).not.toBe(null);
  await again('confirm-remove-host', 1);
  expect(api.post).toHaveBeenCalledTimes(1);
});

test('only the buttons of the same host or lease wait', async () => {
  await show(pool(), leasesOf(held('x'), held('y')));
  await press('retire-lease');
  act('retire-lease').click();
  act('retire-lease', 1).click();
  await tick();
  expect(api.post.mock.calls.map((c) => c[1].resource)).toEqual(['x', 'y']);
  clock += 1000;
  await again('start-override-lease');
  await again('submit-override-lease');
  expect(api.post).toHaveBeenCalledTimes(3);
});

test('a key that is held down presses a button once', async () => {
  await show();
  await press('toggle-claim-lease');
  const stopped = (css: string, more: object) => {
    const ev = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true, ...more });
    $(css).dispatchEvent(ev);
    return ev.defaultPrevented;
  };
  const toggle = '[data-action="toggle-host-status"]';
  expect([stopped(toggle, { repeat: true }), stopped(toggle, {}), stopped(toggle, { repeat: true, key: 'Tab' })]).toEqual([true, false, false]);
  // In a field, Enter would send the form again. Letters may repeat.
  const field = '#leasesPanel form [name=resource]';
  expect([stopped(field, { repeat: true }), stopped(field, {}), stopped(field, { repeat: true, key: 'a' })]).toEqual([true, false, false]);
});

test('the question names who holds the lease now, and closes when another lease takes its place', async () => {
  await show(pool(), leasesOf(abandoned('x', { holder_agent_id: 'before' })));
  button('all').click();
  await tick();
  api.post.mockRejectedValueOnce(refused({ conflict: 'OVERRIDE_REQUIRES_FORCE', current_holder: held('x', { holder_agent_id: 'later' }) }));
  await press('retire-lease');
  expect(texts('.confirm-label')).toEqual(['Active lease #3 (later). Force release?']);
  await show(pool(), leasesOf(held('x', { lease_id: 'other', holder_agent_id: 'later' })));
  expect($('.confirm-label')).toBe(null);
});

test('a lease that another agent took meanwhile: the question is about that one', async () => {
  await show(pool(), leasesOf(held('x')));
  const ids = () => api.post.mock.calls.map((c) => [c[1].force, c[1].expected_lease_id, c[1].expected_fence_token]);
  const other = (n: number, more = {}) => held('x', { lease_id: `other-${n}`, fence_token: 3 + n, holder_agent_id: `agent-${n}`, ...more });
  // Released, between the question and the answer more than once.
  api.post.mockRejectedValueOnce(refused()).mockRejectedValueOnce(changed(other(1))).mockRejectedValueOnce(changed(other(2, { state: 'stale' })));
  await press('retire-lease');
  await press('confirm-force-retire');
  expect(texts('.confirm-label')).toEqual(['Active lease #4 (agent-1). Force release?']);
  expect(ui.emitToast.mock.calls).toEqual([['active lease', 'danger']]);
  await press('confirm-force-retire');
  expect([$('.confirm-label').textContent, act('confirm-force-retire').textContent]).toEqual(['Abandoned lease #5 (agent-2). Release?', 'Confirm Release']);
  // Its agent is back: the same lease is active again.
  api.post.mockRejectedValueOnce(refused({ conflict: 'OVERRIDE_REQUIRES_FORCE', current_holder: other(2) }));
  act('confirm-force-retire').focus();
  await press('confirm-force-retire');
  expect([$('.confirm-label').textContent, document.activeElement!.textContent]).toEqual(['Active lease #5 (agent-2). Force release?', 'Cancel']);
  await press('confirm-force-retire');
  expect(ids()).toEqual([[false, 'l-x', 3], [true, 'l-x', 3], [true, 'other-1', 4], [false, 'other-2', 5], [true, 'other-2', 5]]);
  expect([$('.confirm-label'), ui.emitToast.mock.lastCall]).toEqual([null, ['Force-released lease x', 'ok']]);
  // Taken over, with the reason that was written.
  api.post.mockClear();
  api.post.mockRejectedValueOnce(changed(other(1))).mockRejectedValueOnce(changed(other(2)));
  await press('start-override-lease');
  write('.override-reason-input', 'urgent');
  await press('submit-override-lease');
  expect(texts('.confirm-label')).toEqual(['Active lease #4 (agent-1). Force override?']);
  await press('confirm-force-override');
  expect(texts('.confirm-label')).toEqual(['Active lease #5 (agent-2). Force override?']);
  await press('confirm-force-override');
  expect(ids()).toEqual([[false, 'l-x', 3], [true, 'other-1', 4], [true, 'other-2', 5]]);
  expect(api.post.mock.calls.map((c) => c[1].reason)).toEqual(['urgent', 'urgent', 'urgent']);
});

test('another question starts on "Cancel", and stays open after a refresh', async () => {
  for (const [first, confirm, text] of [['retire-lease', 'confirm-force-retire', 'Force release?'], ['submit-override-lease', 'confirm-force-override', 'Force override?']]) {
    await show(pool(), leasesOf(held('x')));
    const next = held('x', { lease_id: 'next', fence_token: 4, holder_agent_id: 'next-agent' });
    api.post.mockRejectedValueOnce(refused()).mockRejectedValueOnce(changed(next));
    if (first === 'submit-override-lease') { await press('start-override-lease'); write('.override-reason-input', 'urgent'); }
    await press(first);
    act(confirm).focus();
    await press(confirm);
    expect([$('.confirm-label').textContent, document.activeElement!.textContent]).toEqual([`Active lease #4 (next-agent). ${text}`, 'Cancel']);
    await show(pool(), leasesOf(next, held('y')));
    expect([texts('.confirm-label'), document.activeElement!.textContent]).toEqual([[`Active lease #4 (next-agent). ${text}`], 'Cancel']);
    // Once more, now from the new row, and the same agent has yet another lease: the number tells them apart.
    api.post.mockRejectedValueOnce(changed({ ...next, lease_id: 'last', fence_token: 5, heartbeat_count: 1 }));
    await press(confirm);
    expect(texts('.confirm-label')).toEqual([`Active lease #5 (next-agent). ${text}`]);
    await press(confirm);
    expect(api.post.mock.lastCall![1]).toMatchObject({ expected_lease_id: 'last', expected_fence_token: 5, force: true, reason: first === 'retire-lease' ? 'released via dashboard' : 'urgent' });
    expect($('.confirm-label')).toBe(null);
  }
});

test('a lease that ended after its question moved to a new row, and the list cannot be read', async () => {
  const next = held('x', { lease_id: 'next', fence_token: 4 });
  await show(pool(), leasesOf(held('x')));
  api.post.mockRejectedValueOnce(changed(next)).mockRejectedValueOnce(changed({ ...next, state: 'overridden' }));
  await press('retire-lease');
  await show(pool(), leasesOf(next));
  expect($$('.confirm-label').length).toBe(1);
  api.batch.mockResolvedValue(answer(null, null));
  await press('confirm-force-retire');
  expect([$('.confirm-label'), act('retire-lease').textContent]).toEqual([null, 'Release']);
});

test('an abandoned lease that another agent had: released without force', async () => {
  await show(pool(), leasesOf(held('x')));
  api.post.mockRejectedValueOnce(changed(abandoned('x', { lease_id: 'next' }))).mockResolvedValueOnce({});
  await press('retire-lease');
  await press('confirm-force-retire');
  expect([api.post.mock.lastCall![1].force, ui.emitToast.mock.lastCall]).toEqual([false, ['Released lease x', 'ok']]);
  api.post.mockRejectedValueOnce(changed(abandoned('x', { lease_id: 'next' }))).mockResolvedValueOnce({});
  await press('start-override-lease');
  await press('submit-override-lease');
  expect($('.confirm-label').textContent).toBe('Abandoned lease #3 (worker). Override?');
  await press('confirm-force-override');
  expect([api.post.mock.lastCall![1].force, ui.emitToast.mock.lastCall]).toEqual([false, ['Took over lease x', 'ok']]);
});

test('an action that ends closes its own question, not the one of another row', async () => {
  await show(pool(host({ active_leases: [lease('c')] })), leasesOf(held('a'), held('b')));
  api.post.mockRejectedValueOnce(refused());
  await press('retire-lease', 0);
  const slow = later();
  api.post.mockReturnValueOnce(slow.promise).mockRejectedValueOnce(refused());
  await press('confirm-force-retire');
  await press('retire-lease', 0); // the one of "b": "a" has no such button while its question is open
  expect(texts('.confirm-label').length).toBe(1);
  slow.done({});
  await tick();
  expect([ui.emitToast.mock.lastCall, texts('.confirm-label')]).toEqual([['Force-released lease a', 'ok'], ['Active lease #3 (worker). Force release?']]);
  expect(act('confirm-force-retire').dataset.resource).toBe('b');
});

test('a lease that ended meanwhile: the reason, and the new list', async () => {
  for (const now of [held('x', { state: 'released' }), undefined]) {
    await show(pool(), leasesOf(held('x')));
    api.post.mockRejectedValueOnce(refused()).mockRejectedValueOnce(changed(now));
    await press('retire-lease');
    api.batch.mockResolvedValue(answer(pool(), leasesOf()));
    await press('confirm-force-retire');
    expect([ui.emitToast.mock.lastCall, $('.confirm-label'), act('retire-lease')]).toEqual([['active lease', 'danger'], null, undefined]);
  }
});

test('retiring all: what changed meanwhile is skipped, and is no failure', async () => {
  await show(pool(), leasesOf(abandoned('a')));
  api.get.mockResolvedValueOnce({ leases: [abandoned('a'), abandoned('b'), abandoned('c')] });
  api.post.mockResolvedValueOnce({}).mockRejectedValueOnce(changed(held('b'))).mockRejectedValueOnce(refused());
  button('abandoned').click();
  await tick();
  await press('release-all-stale');
  expect([$('.release-outcome-banner').className, $('.release-outcome-banner span').textContent]).toEqual(['release-outcome-banner', 'Released 1 of 3 stale leases, skipped 2 that changed meanwhile']);
  expect(ui.emitToast.mock.lastCall).toEqual(['Released 1 of 3 stale leases, skipped 2 that changed meanwhile', 'ok']);
});

test('abandoned leases are not retired while the list of a new filter is on its way', async () => {
  await show(pool(), leasesOf(abandoned('a')));
  const slow = later();
  api.batch.mockReturnValueOnce(slow.promise);
  button('all').click();
  await tick();
  expect(act('release-all-stale').getAttribute('aria-disabled')).toBe('true');
  await press('release-all-stale');
  expect(api.get).not.toHaveBeenCalled();
  slow.done(answer(pool(), leasesOf(abandoned('a'))));
  await tick();
  expect(act('release-all-stale').getAttribute('aria-disabled')).toBe(null);
});

test('missing lists and names', async () => {
  await show(pool(), { leases: null, summary: null });
  expect($('#leasesPanel .error-state')).toBe(null);
  await show(pool(), { leases: [held('x', { holder_agent_id: null, repo: null })], summary: null });
  expect($$('[data-action="retire-lease"]').length).toBe(1);
});

test('an impatient second click does not press the button of the next row', async () => {
  const click = async (n: number, x: number, y: number, detail = 1) => { act('cancel-waiter', n).dispatchEvent(new MouseEvent('click', { bubbles: true, detail, clientX: x, clientY: y })); await tick(); };
  const queue = (...ids: string[]) => ({ hosts: [], waitlist: ids.map((id) => waiter(id)) });
  await show(queue('a', 'b', 'c', 'd', 'e'));
  api.batch.mockResolvedValue(answer(queue('b', 'c', 'd', 'e'), leasesOf()));
  const slow = later();
  ui.refreshOverview.mockReturnValueOnce(slow.promise as Promise<void>);
  await click(0, 500, 300);
  await click(0, 503, 302); // the row is gone, but not everything is read again
  slow.done(null);
  await tick();
  Object.defineProperty(window, 'scrollY', { value: 50, configurable: true }); // a message above has moved the page
  await click(0, 503, 302);
  expect(api.post).toHaveBeenCalledTimes(1);
  await click(1, 500, 340);
  await click(2, 500, 340, 0); // the keyboard has no place
  await click(3, 500, 420);
  expect(api.post).toHaveBeenCalledTimes(4);
  await click(0, 500, 340); // still the place of "c", also after others were pressed
  expect(api.post).toHaveBeenCalledTimes(4);
  clock += 1000;
  await click(0, 500, 340);
  expect(api.post.mock.calls.map((c) => c[1].waiter_id)).toEqual(['a', 'c', 'd', 'e', 'b']);
});
