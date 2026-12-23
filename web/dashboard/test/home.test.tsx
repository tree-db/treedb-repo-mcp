import { expect, test } from 'vitest';
import page from '../src/pages/home';
import { inFrame, later, tick } from './tools';

const t = inFrame(page, { repo: 'org/repo' });
const { $, $$, api, at, button, texts, ui } = t;
const H = 3_600_000;
const to = Date.UTC(2026, 11, 8);
const time = (hoursAgo: number) => new Date(to - hoursAgo * H).toISOString();
const totals = (more = {}) => ({
  enabled: true, complete: true, covered_from: time(168), covered_to: time(0), total_spans: 9, total_traces: 4, cost_usd: 12,
  input_tokens: 900, output_tokens: 100, error_spans: 2, latency_samples: 3, p95_latency_ms: 1500, top_errors: [], ...more,
});
const cost = (...groups: [string, number][]) => ({ complete: true, series: groups.map(([key, cost_usd]) => ({ key, points: [{ t: time(24), cost_usd }] })) });
const points = [{ t: time(2), cost_usd: 3, cost_estimated: true, input_tokens: 1, output_tokens: 1, traces: 1, spans: 5, error_spans: 1, latency_samples: 1, p95_latency_ms: 9, p50_latency_ms: 4 }];
const first = (more = {}) => ({
  rollups: totals(), series: { complete: true, series: [{ points }] },
  client: cost(['cli', 9], ['ide', 3]), model: cost(['m1', 12]), repo: cost(['org/repo', 12]),
  agents: { agents: [] }, overview: { storage_alerts: [] }, ...more,
});
// An answer to a batch. A name without a body failed.
const answers = (bodies: Record<string, unknown>) => ({ results: Object.fromEntries(Object.entries(bodies).map(([id, body]) => [id, body ? { status: 200, body } : { status: 500, body: { error: 'down' } }])) });
const past = (more = {}) => answers({ previous: totals({ cost_usd: 6, error_spans: 1 }), earlier: { total_spans: 1 }, ...more });
const show = async (one = first(), two = past()) => { api.batch.mockReset().mockResolvedValueOnce(answers(one)).mockResolvedValueOnce(two); await page.refresh(t.frame); };
const paths = (call: number) => Object.fromEntries(api.batch.mock.calls[call][0].map((r: { id: string; path: string }) => [r.id, r.path]));
const blocked = (id: string) => ({ agent_id: id, status: 'blocked', is_active: true, current_work: `work of ${id}` });

test('it asks for the period, its charts and the period before', async () => {
  await show();
  expect(paths(0)).toEqual({
    rollups: '/api/traces/rollups?window=7d&repo=org%2Frepo',
    series: '/api/traces/timeseries?window=7d&step=hour&repo=org%2Frepo',
    ...Object.fromEntries(['client', 'model', 'repo'].map((by) => [by, `/api/traces/timeseries?window=7d&step=day&group_by=${by}&top_by=cost&repo=org%2Frepo`])),
    agents: '/api/agents?repo=org%2Frepo',
    overview: '/api/overview?window=7d&repo=org%2Frepo',
  });
  const range = (path: string) => [...new URLSearchParams(path.split('?')[1])].map(([name, value]) => `${name} ${value.slice(0, 16)}`);
  expect(range(paths(1).previous)).toEqual([`since ${time(336).slice(0, 16)}`, 'until 2026-11-30T23:59', 'repo org/repo']);
  expect(range(paths(1).earlier)).toEqual([`since ${time(336 + 720).slice(0, 16)}`, 'until 2026-11-23T23:59', 'repo org/repo']);
  expect(api.batch).toHaveBeenCalledTimes(2);
});

test('totals are shown at once, and compared when the period before is there', async () => {
  const slow = later();
  api.batch.mockResolvedValueOnce(answers(first())).mockReturnValueOnce(slow.promise);
  const pending = page.refresh(t.frame);
  expect($('.home-body').classList).toContain('is-stale');
  expect(texts('.home-value')).toEqual(['—', '—', '—', '—', '—']);
  expect($('.chart-plot').getAttribute('aria-label')).toBe('Cost: loading');
  await tick();
  expect(texts('.home-value')).toEqual(['$12.00', '1.0k', '4', '2', '1.50s']);
  expect($('.home-delta').textContent).toBe('');
  expect($('[aria-label="Needs attention"] .home-list').textContent).toBe('');
  slow.done(past());
  await pending;
  expect(texts('.home-delta').slice(0, 4)).toEqual(['▲ 100% from the previous 7 days', 'No change from the previous 7 days', 'No change from the previous 7 days', '▲ 100% from the previous 7 days']);
  expect($$('.is-worse').length).toBe(1);
  expect($('.home-body').classList).not.toContain('is-stale');
  expect($('.home-clear').textContent).toBe('Nothing needs attention.');
});

test('a refresh keeps the comparison and the attention list until there are new ones', async () => {
  await show(first({ agents: { agents: [blocked('ann'), blocked('bob')] } }));
  const link = $$('.attention-name')[1];
  link.focus();
  const slow = later();
  api.batch.mockResolvedValueOnce(answers(first({ rollups: totals({ cost_usd: 13 }), agents: { agents: [blocked('bob')] } }))).mockReturnValueOnce(slow.promise);
  const pending = page.refresh(t.frame);
  await tick();
  expect($('.home-value').textContent).toBe('$13.00');
  expect($('.home-delta').textContent).toMatch(/^▲ 100%/);
  expect(texts('.attention-name')).toEqual(['ann', 'bob']);
  expect($('.home-body').classList).not.toContain('is-stale');
  slow.done(past());
  await pending;
  expect(texts('.attention-name')).toEqual(['bob']);
  expect(document.activeElement).toBe(link);
});

test('a period that was recorded only in part is neither compared nor hidden', async () => {
  const errors = { top_errors: [{ fingerprint: 'f1', error_type: 'x', count: 1 }] };
  await show(first({ rollups: totals(errors) }), past({ earlier: { total_spans: 0 } }));
  expect(texts('.home-delta')).toEqual(['', '', '', '', '']);
  expect($('.home-clear').textContent).toBe('Could not check errors.');
  await show(first({ rollups: totals({ complete: false }) }));
  expect($('.home-note').textContent).toMatch(/^Totals cover only .* to .*\.$/);
  expect(api.batch).toHaveBeenCalledOnce();
});

test('leaving the page cancels both parts', async () => {
  const stop = new AbortController();
  api.batch.mockResolvedValueOnce(answers(first())).mockResolvedValueOnce(past());
  await page.refresh(t.frame, stop.signal);
  const stopped = () => api.batch.mock.calls.map(([, opts]) => opts.signal.aborted);
  expect(stopped()).toEqual([false, false]);
  stop.abort();
  expect(stopped()).toEqual([true, true]);
});

test('another project is marked as on its way until all of it is there', async () => {
  await show();
  const slow = later();
  api.batch.mockResolvedValueOnce(answers(first())).mockReturnValueOnce(slow.promise);
  const pending = page.refresh(at({ repo: 'org/other' }));
  expect($('.home-body').classList).toContain('is-stale');
  await tick();
  expect($('.home-body').classList).toContain('is-stale');
  slow.done(past());
  await pending;
  expect($('.home-body').classList).not.toContain('is-stale');
});

test('links of old rows keep the project and window that they are of', async () => {
  const hrefs = () => [...new Set($$('.home-costs a, .attention-name').map((a) => a.getAttribute('href')!.replace(/^.*&(repo=.*)$/, '$1')))];
  const busy = first({ agents: { agents: [blocked('ann')] } });
  at({ repo: '' });
  await show(busy);
  expect($('.attention-name').getAttribute('href')).toBe('?view=agents&window=7d');
  at({ repo: 'org/one' });
  await show(busy);
  expect(hrefs()).toEqual(['repo=org%2Fone&window=7d']);

  const [one, two] = [later(), later()];
  api.batch.mockReset().mockReturnValueOnce(one.promise).mockReturnValueOnce(two.promise);
  const pending = page.refresh(at({ repo: 'org/two', window: '24h' }));
  expect(hrefs()).toEqual(['repo=org%2Fone&window=7d']);
  one.done(answers(busy));
  await tick();
  expect($('.home-costs a').getAttribute('href')).toMatch(/repo=org%2Ftwo&window=24h$/);
  expect($('.attention-name').getAttribute('href')).toMatch(/repo=org%2Fone&window=7d$/);
  $('.attention-name').click();
  expect(ui.navigate).toHaveBeenLastCalledWith('agents', expect.objectContaining({ repo: 'org/one', window: '7d' }));
  two.done(past());
  await pending;
  expect(hrefs()).toEqual(['repo=org%2Ftwo&window=24h']);
});

test('an answer for the address before is ignored, also its second part', async () => {
  const [one, two] = [later(), later()];
  api.batch.mockResolvedValueOnce(answers(first({ rollups: totals({ cost_usd: 1 }) }))).mockReturnValueOnce(one.promise);
  const old = page.refresh(t.frame);
  await tick();
  api.batch.mockReturnValueOnce(two.promise).mockResolvedValueOnce(past());
  const now = page.refresh(at({ repo: 'org/other' }));
  one.done(past());
  await old;
  expect($('.home-delta').textContent).toBe('');
  two.done(answers(first({ rollups: totals({ cost_usd: 7 }) })));
  await now;
  expect($('.home-value').textContent).toBe('$7.00');
});

test('costs link to their traces, and repos and the remainder do not', async () => {
  at({ window: '1h' });
  await show(first({ client: { complete: true, series: [{ key: 'cli', points: [{ cost_usd: 9 }] }, { key: '', points: [{ cost_usd: 1, cost_estimated: true }] }, { key: '', other: true, points: [{ cost_usd: 2 }] }] } }));
  expect($('.home-note').textContent).toMatch(/last 24 hours, the shortest/);
  const clients = $$('[aria-label="Cost by client"] li');
  expect(clients.map((li) => li.textContent)).toEqual(['cli$9.0075%', 'Not recorded~$1.008.3%', 'Everything else$2.0017%']);
  expect($$('.home-costs a').map((a) => a.getAttribute('href'))).toEqual(['cli', 'm1'].map((name, i) => `?view=telemetry&subview=traces&${i ? 'model' : 'client'}=${name}&repo=org%2Frepo&window=24h`));
  $('.home-costs a').click();
  expect(ui.navigate).toHaveBeenLastCalledWith('telemetry', expect.objectContaining({ subview: 'traces', params: { client: 'cli' }, window: '24h' }));
});

test('attention lists five, counts the rest and says what could not be checked', async () => {
  const alerts = [{ target: 'org/repo', message: 'large' }, { target: 'org/repo', message: 'old' }];
  await show(first({ agents: { agents: ['a', 'b', 'c', 'd'].map(blocked) }, overview: { storage_alerts: alerts } }), past({ previous: null }));
  expect(texts('.attention-name')).toEqual(['a', 'b', 'c', 'd', 'org/repo']);
  expect($('[aria-label="Needs attention"]').textContent).toMatch(/And 1 more\.Could not check errors\.$/);
  $$('.attention-name')[4].click();
  expect(ui.navigate).toHaveBeenLastCalledWith('repos', expect.objectContaining({ subview: 'storage', anchor: 'storageHygieneSection' }));
});

test('a new error leads to the error, and its text is text', async () => {
  await show(first({ rollups: totals({ top_errors: [{ fingerprint: 'f1', error_type: '<b>x</b>', count: 2, sample_message: '<img src=x>' }] }) }));
  expect($('.attention-rows').textContent).toBe('New error<b>x</b>2× <img src=x>');
  expect($('.attention-name').getAttribute('href')).toBe('?view=issues&issue=f1&repo=org%2Frepo&window=7d');
});

test('parts that fail say so, and the rest stays', async () => {
  await show(first({ series: null, model: null, agents: null }));
  expect($('.home-note').textContent).toBe('Some charts could not be loaded.');
  expect($('[aria-label="Cost by model"]').textContent).toMatch(/Not available$/);
  expect($('.home-clear').textContent).toBe('Could not check agents.');
  expect($('.home-value').textContent).toBe('$12.00');
});

test('without totals the reason stands in for everything that needs them', async () => {
  await show(first({ rollups: null }));
  expect($('.error-state').textContent).toMatch(/down/);
  expect($$('.home-card').map((card) => card.hidden)).toEqual([true, true, true, true, true, false]);
  expect($('.home-costs').hidden).toBe(true);
  button('Retry').click();
  expect(ui.refresh).toHaveBeenCalledOnce();
  await show(first({ rollups: { enabled: false } }));
  expect($('.empty-title').textContent).toBe('Tracing is off');
  expect($('.home-clear').textContent).toBe('Nothing needs attention.');
  await show();
  expect($('.home-costs').hidden).toBe(false);
  expect($('.empty-state')).toBeNull();
});

test('a chart tells more about one step', async () => {
  await show();
  const plot = $('.chart-plot');
  plot.dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true }));
  await tick();
  expect($('.chart-tip').textContent).toMatch(/^No data/);
  plot.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', bubbles: true }));
  await tick();
  expect($('.chart-tip').textContent).toMatch(/^\$3\.00includes estimates/);
  expect($('.chart-table').textContent).toMatch(/includes estimates/);
});

test('when the second part fails, the first stays and the frame is told', async () => {
  await show();
  api.batch.mockResolvedValueOnce(answers(first({ rollups: totals({ cost_usd: 13 }) }))).mockRejectedValueOnce(new Error('down'));
  await expect(page.refresh(t.frame)).rejects.toThrow('down');
  expect($('.home-value').textContent).toBe('$13.00');
});
