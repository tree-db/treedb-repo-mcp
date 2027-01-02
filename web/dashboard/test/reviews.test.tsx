import { renderToStaticMarkup } from 'react-dom/server';
import { beforeEach, describe, expect, test, vi } from 'vitest';
import page from '../src/pages/reviews';
import { ReviewSetup } from '../src/pages/reviews/components';
import {
  type AutoReviewDraft,
  buildAutoReviewsPath,
  buildAutoReviewTomlSnippet,
  buildCheckHeadPath,
  describeAutoReviewRunResult,
  describeCheckHead,
  draftFromAutoReviewsResponse,
  extractQueueCounts,
  filterReviews,
  findLongWaitQueueItems,
  formatHealthWait,
  formatLowSlots,
  formatQueueEta,
  formatQueueMatchSummary,
  formatWaitAge,
  formatWaitReason,
  isLowPendingCapReached,
  isMoveTopConflict,
  LONG_WAIT_THRESHOLD_MS,
  normalizeReviewLimit,
  normalizeReviewOffset,
  normalizeReviewSince,
  parsePRSearchQuery,
  parseRunnerModelKey,
  priorityTone,
  reviewPagination,
  reviewRunnerModelKey,
  reviewRunnerModelOptions,
  reviewStatusTone,
  safeHttpUrl,
  validateAutoReviewDraft,
} from '../src/rules/review-rules';
import { createStore } from '../src/shell/state';
import { inFrame, tick } from './tools';

const t = inFrame(page as any);
const { $, $$, api, at, texts, ui } = t;
const now = Date.now();
const iso = (minutes: number) => new Date(now - minutes * 60_000).toISOString();

const show = async (data: unknown = {}, change: Record<string, unknown> = {}) => {
  if (data instanceof Error) api.get.mockRejectedValue(data);
  else api.get.mockResolvedValue(data);
  at(change);
  await page.refresh(t.frame);
};

let clock = 0;
beforeEach(() => {
  vi.spyOn(performance, 'now').mockImplementation(() => clock);
  vi.spyOn(window, 'confirm').mockReturnValue(true);
});

const press = async (node: HTMLElement) => {
  clock += 1000;
  node.click();
  await tick();
};

const review = (id: string, more = {}) => ({
  id,
  repo: 'tree-db/treedb',
  pr_number: 42,
  status: 'completed',
  ...more,
});

describe('review-rules helpers', () => {
  test('buildAutoReviewsPath omits defaults and empty values', () => {
    expect(buildAutoReviewsPath({})).toBe('/api/auto-reviews?limit=50');
    expect(buildAutoReviewsPath({
      repo: ' org/repo ',
      status: 'failed',
      q: 'timeout',
      since: '7d',
      runner: 'pi',
      model: 'gpt-5',
      offset: 100,
      limit: 100,
    })).toBe('/api/auto-reviews?limit=100&offset=100&repo=org%2Frepo&status=failed&q=timeout&since=7d&runner=pi&model=gpt-5');
    expect(buildAutoReviewsPath({ since: 'all', offset: 0, limit: 999 })).toBe('/api/auto-reviews?limit=50');
    expect(buildAutoReviewsPath({ runner: 'pi', emptyModel: true })).toBe('/api/auto-reviews?limit=50&runner=pi&empty_model=1');
    expect(buildAutoReviewsPath({ emptyModel: true })).toBe('/api/auto-reviews?limit=50&empty_model=1');
    expect(buildAutoReviewsPath({ runner: 'pi', model: 'gpt-5', emptyModel: true })).toBe('/api/auto-reviews?limit=50&runner=pi&model=gpt-5');
    expect(buildAutoReviewsPath({ q: 'https://github.com/tree-db/treedb/pull/1933' })).toBe('/api/auto-reviews?limit=50&repo=tree-db%2Ftreedb&pr=1933');
    expect(buildAutoReviewsPath({ q: 'tree-db/treedb#1933' })).toBe('/api/auto-reviews?limit=50&repo=tree-db%2Ftreedb&pr=1933');
    expect(buildAutoReviewsPath({ repo: 'tree-db/other', q: 'https://github.com/tree-db/treedb/pull/1933' })).toBe('/api/auto-reviews?limit=50&repo=tree-db%2Fother&pr=1933&q=tree-db%2Ftreedb%231933');
  });

  test('normalize helpers clamp invalid inputs', () => {
    expect([normalizeReviewLimit(50), normalizeReviewLimit(100), normalizeReviewLimit(200), normalizeReviewLimit(12)]).toEqual([50, 100, 200, 50]);
    expect([normalizeReviewOffset(-5), normalizeReviewOffset('abc'), normalizeReviewOffset(50.9)]).toEqual([0, 0, 50]);
    expect([normalizeReviewSince('24h'), normalizeReviewSince('7d'), normalizeReviewSince('30d'), normalizeReviewSince('bogus')]).toEqual(['24h', '7d', '30d', 'all']);
  });

  test('reviewPagination falls back gracefully when backend omits total/has_more', () => {
    expect(reviewPagination({ items: [review('1'), review('2')] }, 0, 50)).toEqual({
      total: 2, offset: 0, limit: 50, hasMore: false, start: 1, end: 2, label: '1–2 of 2',
    });
    expect(reviewPagination({ items: [review('1')], total: 120, offset: 50, limit: 50, has_more: true }, 0, 50)).toEqual({
      total: 120, offset: 50, limit: 50, hasMore: true, start: 51, end: 51, label: '51–51 of 120',
    });
    expect(reviewPagination({ items: [] }, 0, 50)).toEqual({
      total: 0, offset: 0, limit: 50, hasMore: false, start: 0, end: 0, label: '0 of 0',
    });
  });

  test('runner/model key helpers and filterReviews include summary', () => {
    const key = reviewRunnerModelKey('pi', 'claude-opus');
    expect(key).toBe('pi::claude-opus');
    expect(parseRunnerModelKey(key)).toEqual({ runner: 'pi', model: 'claude-opus', emptyModel: false });
    expect(parseRunnerModelKey('')).toEqual({ runner: '', model: '', emptyModel: false });
    expect(reviewRunnerModelKey('pi', '', true)).toBe('pi::');
    expect(parseRunnerModelKey('pi::')).toEqual({ runner: 'pi', model: '', emptyModel: true });
    expect(reviewRunnerModelKey('', '', true)).toBe('::');
    expect(parseRunnerModelKey('::')).toEqual({ runner: '', model: '', emptyModel: true });
    expect(reviewRunnerModelKey('pi', '', false)).toBe('pi');
    expect(parseRunnerModelKey('pi')).toEqual({ runner: 'pi', model: '', emptyModel: false });
    expect(reviewRunnerModelKey('', '', false)).toBe('');

    const opts = reviewRunnerModelOptions(
      [
        { runner: 'pi', model: 'gpt-6.2-sol' },
        { runner: 'pi', model: 'gpt-6.2-sol' },
        { runner: 'pi', model: '' },
        { runner: '', model: '' },
        { runner: 'codex', model: 'm2' },
      ],
      { runner: 'custom', model: 'm3' },
    );
    expect(opts).toEqual([
      { value: 'pi::gpt-6.2-sol', runner: 'pi', model: 'gpt-6.2-sol', emptyModel: false, label: 'pi / gpt-6.2-sol' },
      { value: 'pi::', runner: 'pi', model: '', emptyModel: true, label: 'pi / (no model)' },
      { value: '::', runner: '', model: '', emptyModel: true, label: 'All runners / (no model)' },
      { value: 'codex::m2', runner: 'codex', model: 'm2', emptyModel: false, label: 'codex / m2' },
      { value: 'pi', runner: 'pi', model: '', emptyModel: false, label: 'pi (all models)' },
      { value: 'codex', runner: 'codex', model: '', emptyModel: false, label: 'codex (all models)' },
      { value: 'custom::m3', runner: 'custom', model: 'm3', emptyModel: false, label: 'custom / m3' },
    ]);

    const runnerOnlyOpts = reviewRunnerModelOptions(
      [{ runner: 'pi', model: 'opus' }, { runner: 'pi', model: '' }, { runner: '', model: '' }],
    );
    expect(runnerOnlyOpts).toEqual([
      { value: 'pi::opus', runner: 'pi', model: 'opus', emptyModel: false, label: 'pi / opus' },
      { value: 'pi::', runner: 'pi', model: '', emptyModel: true, label: 'pi / (no model)' },
      { value: '::', runner: '', model: '', emptyModel: true, label: 'All runners / (no model)' },
      { value: 'pi', runner: 'pi', model: '', emptyModel: false, label: 'pi (all models)' },
    ]);

    // Named-runner blank-model rollups without a blank-runner rollup still offer one deduplicated
    // 'All runners / (no model)' option so ?empty_model=1 without runner is selectable.
    const namedBlankModelOpts = reviewRunnerModelOptions([
      { runner: 'pi', model: 'opus' },
      { runner: 'pi', model: '' },
      { runner: 'codex-alpha', model: '' },
    ]);
    expect(namedBlankModelOpts).toEqual([
      { value: 'pi::opus', runner: 'pi', model: 'opus', emptyModel: false, label: 'pi / opus' },
      { value: 'pi::', runner: 'pi', model: '', emptyModel: true, label: 'pi / (no model)' },
      { value: 'codex-alpha::', runner: 'codex-alpha', model: '', emptyModel: true, label: 'codex-alpha / (no model)' },
      { value: 'pi', runner: 'pi', model: '', emptyModel: false, label: 'pi (all models)' },
      { value: 'codex-alpha', runner: 'codex-alpha', model: '', emptyModel: false, label: 'codex-alpha (all models)' },
      { value: '::', runner: '', model: '', emptyModel: true, label: 'All runners / (no model)' },
    ]);
    expect(namedBlankModelOpts.filter((o) => o.value === '::')).toHaveLength(1);

    const missingEmptyOpts = reviewRunnerModelOptions(
      [{ runner: 'pi', model: 'm1' }],
      { runner: '', model: '', emptyModel: true },
    );
    expect(missingEmptyOpts.map((o) => [o.value, o.label, o.emptyModel])).toEqual([
      ['pi::m1', 'pi / m1', false],
      ['pi', 'pi (all models)', false],
      ['::', 'All runners / (no model)', true],
    ]);

    expect(reviewStatusTone('completed')).toBe('ok');
    expect(reviewStatusTone('failed')).toBe('danger');
    expect(reviewStatusTone('shadow')).toBe('warn');
    expect(reviewStatusTone('running')).toBe('info');
    expect(filterReviews([review('a', { summary: 'Found race condition' }), review('b')], 'race').map((r) => r.id)).toEqual(['a']);
  });
});

describe('top-level Reviews page', () => {
  test('renders status chips, quota banner, rollups, pager, and syncs filter params', async () => {
    await show({
      enabled: true,
      running_manager: true,
      paused: true,
      quota_paused: true,
      quota_cooldown_until: iso(-10),
      mode: 'shadow',
      runner: 'pi',
      runner_provider: 'anthropic',
      runner_model: 'opus',
      runner_effort: 'high',
      max_followup_rounds: 2,
      counts: { total: 120, running: 1, completed: 100, shadow: 5, dry_run: 2, skipped: 4, failed: 8, total_findings: 33 },
      rollups: { by_runner_model: [{ runner: 'pi', model: 'opus', total: 120, succeeded: 100, failed: 8, success_rate: 0.925, unique_prs: 50, findings_per_pr: 0.66, total_findings: 33 }] },
      items: [review('r1', { pr_title: 'Fix race', head_sha: 'abcdef123456', status: 'failed' })],
      total: 120,
      offset: 50,
      limit: 50,
      has_more: true,
    }, { repo: '', search: '', params: { offset: '50' } });

    expect(t.root().textContent).toContain('Auto Reviews queue paused.');
    expect($('.reviews-quota-banner').textContent).toContain('quota paused');
    expect($('[data-status-chip="failed"]').textContent).toBe('Failed8');
    expect(t.root().querySelector('[data-status-chip="skipped"]')).toBeNull();
    expect($('[data-status-chip="all"]').getAttribute('aria-pressed')).toBe('true');
    expect($('[data-review-range]').textContent).toBe('51–51 of 120');
    expect($$('[data-action="reviews-prev"]')[0].hasAttribute('disabled')).toBe(false);
    expect($$('[data-action="reviews-next"]')[0].hasAttribute('disabled')).toBe(false);

    await press($('[data-status-chip="failed"]'));
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', { repo: '', search: '', params: { status: 'failed' } });

    at({ repo: '', search: '', params: {} });
    const runnerSelect = $<HTMLSelectElement>('#reviewsRunnerFilter');
    runnerSelect.value = reviewRunnerModelKey('pi', 'opus');
    runnerSelect.dispatchEvent(new Event('change', { bubbles: true }));
    await tick();
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', { repo: '', search: '', params: { runner: 'pi', model: 'opus' } });

    at({ repo: '', search: '', params: {} });
    const sinceSelect = $<HTMLSelectElement>('#reviewsSinceFilter');
    sinceSelect.value = '7d';
    sinceSelect.dispatchEvent(new Event('change', { bubbles: true }));
    await tick();
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', { repo: '', search: '', params: { since: '7d' } });

    at({ repo: '', search: '', params: { offset: '50' } });
    const pageSize = $<HTMLSelectElement>('#reviewsPageSize');
    pageSize.value = '100';
    pageSize.dispatchEvent(new Event('change', { bubbles: true }));
    await tick();
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', { repo: '', search: '', params: { limit: '100' } });

    at({ repo: '', search: '', params: { offset: '50' } });
    await press($('[data-action="reviews-next"]'));
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', { repo: '', search: '', params: { offset: '100' } });

    at({ repo: '', search: '', params: { offset: '50' } });
    await press($('[data-action="reviews-prev"]'));
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', { repo: '', search: '', params: {} });

    await show({ items: [], total: 0 }, { repo: 'org/a', search: 'foo', params: { status: 'failed', since: '7d' } });
    await press($('[data-action="clear-review-filters"]'));
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', { repo: '', search: '', params: {} });
  });

  test('ignores stale pager clicks and page-size changes after a filter commits before refresh starts', async () => {
    await show({
      enabled: true,
      counts: { total: 200, completed: 190, failed: 10 },
      rollups: { by_runner_model: [{ runner: 'pi', model: 'opus', total: 200 }] },
      items: [review('r1', { status: 'completed' })],
      total: 200,
      offset: 50,
      limit: 50,
      has_more: true,
    }, { repo: '', search: '', params: { offset: '50' } });

    // Commit a text filter into live route state while the old page (offset=50, q='') is still
    // rendered and enabled (simulating a refresh already in flight / queued in the poll controller).
    const searchInput = $<HTMLInputElement>('#reviewsSearchInput');
    searchInput.value = 'timeout';
    searchInput.dispatchEvent(new Event('change', { bubbles: true }));
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', { repo: '', search: 'timeout', params: {} });
    expect(t.frame.state.search).toBe('timeout');
    expect(t.frame.state.params).toEqual({});

    ui.navigate.mockClear();
    await press($('[data-action="reviews-next"]'));
    await press($('[data-action="reviews-prev"]'));
    const pageSize = $<HTMLSelectElement>('#reviewsPageSize');
    pageSize.value = '100';
    pageSize.dispatchEvent(new Event('change', { bubbles: true }));
    await tick();

    // All stale pager actions must no-op (patchRoute returns null) so the new filter keeps offset=0.
    expect(ui.navigate).not.toHaveBeenCalled();
    expect(t.frame.state.search).toBe('timeout');
    expect(t.frame.state.params).toEqual({});
  });

  test('merges back-to-back filter commits against live route state before rerender', async () => {
    await show({
      enabled: true,
      counts: { total: 10, completed: 8, failed: 2 },
      rollups: { by_runner_model: [{ runner: 'pi', model: 'opus', total: 10 }] },
      items: [review('r1', { status: 'failed' })],
      total: 10,
      offset: 50,
      limit: 50,
      has_more: false,
    }, { repo: '', search: '', params: { offset: '50' } });

    // Simulate editing search input (blur/change) immediately followed by clicking a status chip
    // before React rerenders with the first navigation result.
    const searchInput = $<HTMLInputElement>('#reviewsSearchInput');
    searchInput.value = 'timeout';
    searchInput.dispatchEvent(new Event('change', { bubbles: true }));

    const failedChip = $('[data-status-chip="failed"]');
    await press(failedChip);

    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', {
      repo: '',
      search: 'timeout',
      params: { status: 'failed' },
    });
    expect(t.frame.state.search).toBe('timeout');
    expect(t.frame.state.params).toEqual({ status: 'failed' });
  });

  test('handles blank-model selection (pi:: -> empty_model=1), :: without seeding facets, and runner-only URL', async () => {
    api.get.mockImplementation(async (url: string) => {
      if (url.includes('rollups_only=true')) {
        return {
          items: [],
          total: 3,
          offset: 0,
          limit: 0,
          has_more: false,
          rollups_available: true,
          rollups: {
            by_runner_model: [
              { runner: 'pi', model: 'opus', total: 1 },
              { runner: 'pi', model: '', total: 1 },
              { runner: '', model: '', total: 1 },
            ],
          },
        };
      }
      if (url.includes('empty_model=1')) {
        return {
          items: [review('r-blank', { runner: '', model: '' })],
          total: 1,
          offset: 0,
          limit: 50,
          has_more: false,
          rollups_available: true,
          rollups: { by_runner_model: [{ runner: '', model: '', total: 1 }] },
        };
      }
      return {
        items: [review('r-all', { runner: 'pi', model: 'opus' })],
        total: 3,
        offset: 0,
        limit: 50,
        has_more: false,
        rollups_available: true,
        rollups: {
          by_runner_model: [
            { runner: 'pi', model: 'opus', total: 1 },
            { runner: 'pi', model: '', total: 1 },
            { runner: '', model: '', total: 1 },
          ],
        },
      };
    });

    // 1. Selecting pi:: persists runner=pi & empty_model=1 (not blank model=),
    // selecting "All runners / (no model)" (::) persists empty_model=1 with empty runner/model,
    // and selecting "pi (all models)" (pi) persists runner=pi with neither model nor empty_model.
    at({ overview: { allow_repo_admin: true }, repo: '', search: '', params: {} });
    await page.refresh(t.frame);
    const runnerSelect = $<HTMLSelectElement>('#reviewsRunnerFilter');
    const optionPairs = [...runnerSelect.options].map((o) => [o.value, o.textContent]);
    expect(optionPairs).toContainEqual(['pi::opus', 'pi / opus']);
    expect(optionPairs).toContainEqual(['pi::', 'pi / (no model)']);
    expect(optionPairs).toContainEqual(['::', 'All runners / (no model)']);
    expect(optionPairs).toContainEqual(['pi', 'pi (all models)']);
    expect(optionPairs.filter(([v]) => v === 'pi')).toHaveLength(1);

    runnerSelect.value = 'pi::';
    runnerSelect.dispatchEvent(new Event('change', { bubbles: true }));
    await tick();
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', {
      repo: '',
      search: '',
      params: { runner: 'pi', empty_model: '1' },
    });

    runnerSelect.value = '::';
    runnerSelect.dispatchEvent(new Event('change', { bubbles: true }));
    await tick();
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', {
      repo: '',
      search: '',
      params: { empty_model: '1' },
    });

    runnerSelect.value = 'pi';
    runnerSelect.dispatchEvent(new Event('change', { bubbles: true }));
    await tick();
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', {
      repo: '',
      search: '',
      params: { runner: 'pi' },
    });

    // 2. Loading with empty_model=1 and empty runner (::) does NOT overwrite facets with filtered rollups,
    // fetches rollups_only=true, keeps other options, and exposes Clear filters.
    api.get.mockClear();
    // Use a new scope (since=7d) so prevFacet is uncached and load() must decide whether to seed facets.
    at({ overview: { allow_repo_admin: true }, repo: '', search: '', params: { empty_model: '1', since: '7d' } });
    await page.refresh(t.frame);
    await tick();
    await tick();
    expect(api.get.mock.calls.some(([u]) => String(u).includes('empty_model=1'))).toBe(true);
    expect(api.get.mock.calls.some(([u]) => String(u).includes('rollups_only=true'))).toBe(true);
    const optsWithEmpty = $$('#reviewsRunnerFilter option').map((o) => (o as HTMLOptionElement).value);
    expect(optsWithEmpty).toContain('::');
    expect(optsWithEmpty).toContain('pi::opus');
    expect(optsWithEmpty).toContain('pi::');
    expect($<HTMLSelectElement>('#reviewsRunnerFilter').value).toBe('::');
    expect(t.root().querySelector('[data-action="clear-review-filters"]')).not.toBeNull();
    await press($('[data-action="clear-review-filters"]'));
    expect(ui.navigate).toHaveBeenLastCalledWith('reviews', { repo: '', search: '', params: {} });

    // 3. Runner-only URL (?runner=pi) preserves 'pi (all models)' distinct from 'pi / (no model)'.
    at({ overview: { allow_repo_admin: true }, repo: '', search: '', params: { runner: 'pi' } });
    await page.refresh(t.frame);
    await tick();
    await tick();
    const runnerOnlySelect = $<HTMLSelectElement>('#reviewsRunnerFilter');
    expect(runnerOnlySelect.value).toBe('pi');
    const runnerOnlyLabels = [...runnerOnlySelect.options].map((o) => [o.value, o.textContent]);
    expect(runnerOnlyLabels).toContainEqual(['pi', 'pi (all models)']);
    expect(runnerOnlyLabels).toContainEqual(['pi::', 'pi / (no model)']);
  });

  test('expands row detail drawer with full error, summary, tokens, links, and force retry', async () => {
    const trace = '0123456789abcdef0123';
    await show({
      enabled: true,
      items: [review('r1', {
        pr_title: 'Promote reviews view',
        head_sha: '1234567890abcdef',
        trace_id: trace,
        mode: 'comment',
        status: 'failed',
        error: 'Rate limit exceeded: retry later',
        summary: 'Reviewed 4 changed files before hitting limit.',
        retry_count: 2,
        retry_after: 1798500000,
        pr_url: 'https://ghe.example.com/tree-db/treedb/pull/42',
        runner: 'pi',
        provider: 'anthropic',
        model: 'opus',
        effort: 'high',
        turns: 5,
        tool_calls: 12,
        followup_rounds: 1,
        input_tokens: 12000,
        output_tokens: 3000,
        cache_read_tokens: 45000,
        reasoning_tokens: 1500,
        duration_ms: 42000,
        updated_at_iso: iso(4),
      })],
      total: 1,
      offset: 0,
      limit: 50,
      has_more: false,
    }, { overview: { allow_repo_admin: true }, params: {} });

    const toggle = $<HTMLButtonElement>('[data-action="toggle-review-detail"][data-review-id="r1"]');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    await press(toggle);
    expect(toggle.getAttribute('aria-expanded')).toBe('true');

    const detail = $('#review-detail-r1');
    expect(detail.textContent).toContain('Rate limit exceeded: retry later');
    expect(detail.textContent).toContain('Reviewed 4 changed files before hitting limit.');
    expect(detail.textContent).toContain('2 retries');
    expect(detail.textContent).toContain('retry after ');
    expect(detail.textContent).not.toContain('1798500000');
    const prLink = $<HTMLAnchorElement>('.review-detail-links a');
    expect(prLink.getAttribute('href')).toBe('https://ghe.example.com/tree-db/treedb/pull/42');
    expect(detail.textContent).toContain('12.0k');
    expect(detail.textContent).toContain('3.0k');
    expect(detail.textContent).toContain('45.0k');
    expect(detail.textContent).toContain('1.5k');
    expect(detail.textContent).toContain('Open Trace 01234567');

    api.post.mockResolvedValueOnce({ status: 'queued', repo: 'tree-db/treedb', pr: 42 });
    await press($('[data-action="retry-review"][data-review-id="r1"]'));
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/run', { repo: 'tree-db/treedb', pr: 42, force: true });
    expect(ui.emitToast).toHaveBeenCalledWith('Review re-run queued (queued) for tree-db/treedb#42 (default).', 'ok');
    expect(t.root().innerHTML).not.toContain('onclick=');
  });

  test('reports existing record without claiming a new run was queued', async () => {
    await show({ items: [review('r1', { status: 'failed' })], total: 1 }, { overview: { allow_repo_admin: true }, params: {} });
    await press($('[data-action="toggle-review-detail"][data-review-id="r1"]'));
    api.post.mockResolvedValueOnce({ status: 'failed', repo: 'tree-db/treedb', pr: 42, mode: 'comment' });
    await press($('[data-action="retry-review"][data-review-id="r1"]'));
    expect(ui.emitToast).toHaveBeenCalledWith('Existing review returned (failed) for tree-db/treedb#42 (comment); no new run was queued.', 'warn');
  });

  test('hides Force Retry on completed reviews', async () => {
    await show({ items: [review('r1', { status: 'completed' })], total: 1 }, { overview: { allow_repo_admin: true }, params: {} });
    await press($('[data-action="toggle-review-detail"][data-review-id="r1"]'));
    expect(t.root().querySelector('[data-action="retry-review"]')).toBeNull();
  });

  test('disables trigger and retry actions when allow_repo_admin is false', async () => {
    await show({ enabled: true, items: [review('r1', { status: 'failed' })], total: 1 }, { overview: { allow_repo_admin: false }, params: {} });
    expect($<HTMLButtonElement>('[data-action="toggle-trigger-review"]').disabled).toBe(true);
    await press($('[data-action="toggle-review-detail"][data-review-id="r1"]'));
    const retryBtn = $<HTMLButtonElement>('[data-action="retry-review"][data-review-id="r1"]');
    expect(retryBtn.disabled).toBe(true);
    expect(retryBtn.title).toContain('allow_repo_admin = true');
  });

  test('shows unavailable state for rollup counts when rollups_available is false', async () => {
    await show({
      rollups_available: false,
      rollups_error: 'rollup decode failed',
      counts: { total: 0, completed: 0, failed: 0 },
      items: [review('r1', { status: 'completed' })],
      total: 1,
      offset: 0,
      limit: 50,
      has_more: false,
    }, { overview: { allow_repo_admin: true }, params: {} });

    expect(t.root().textContent).toContain('Review rollup counts unavailable.');
    expect(t.root().textContent).toContain('rollup decode failed');
    const allChip = $('[data-status-chip="all"]');
    expect(allChip.textContent).toContain('—');
    expect(allChip.textContent).not.toContain('0');
  });

  test('preserves draft repository after a PR number is entered when filter changes', async () => {
    await show({ items: [review('r1')], total: 1 }, { overview: { allow_repo_admin: true }, repo: 'tree-db/treedb', params: {} });
    await press($('[data-action="toggle-trigger-review"]'));
    const repoInput = $<HTMLInputElement>('#reviewsTriggerRepo');
    const prInput = $<HTMLInputElement>('#reviewsTriggerPR');
    expect(repoInput.value).toBe('tree-db/treedb');
    prInput.value = '42';
    prInput.dispatchEvent(new Event('input', { bubbles: true }));

    await show({ items: [review('r1')], total: 1 }, { overview: { allow_repo_admin: true }, repo: 'tree-db/other', params: {} });
    expect(repoInput.value).toBe('tree-db/treedb');

    // Clearing the PR draft resumes following the active repository filter when repo wasn't manually edited.
    prInput.value = '';
    prInput.dispatchEvent(new Event('input', { bubbles: true }));
    expect(repoInput.value).toBe('tree-db/other');
  });

  test('allows late overview alias resolution for the same filter even with a PR number', async () => {
    await show({ items: [review('r1')], total: 1 }, { overview: { allow_repo_admin: true }, repo: 'treedb', params: {} });
    await press($('[data-action="toggle-trigger-review"]'));
    const repoInput = $<HTMLInputElement>('#reviewsTriggerRepo');
    const prInput = $<HTMLInputElement>('#reviewsTriggerPR');
    const modeSelect = $<HTMLSelectElement>('#reviewsTriggerMode');
    expect(modeSelect.getAttribute('aria-label')).toBe('Review mode');
    expect(repoInput.value).toBe('treedb');
    prInput.value = '99';
    prInput.dispatchEvent(new Event('input', { bubbles: true }));

    await show({ items: [review('r1')], total: 1 }, {
      overview: { allow_repo_admin: true, asked_repo: 'treedb', active_repo: 'tree-db/treedb' },
      repo: 'treedb',
      params: {},
    });
    expect(repoInput.value).toBe('tree-db/treedb');
  });

  test('emits only one error toast when retry fails', async () => {
    await show({ items: [review('r1', { status: 'failed' })], total: 1 }, { overview: { allow_repo_admin: true }, params: {} });
    await press($('[data-action="toggle-review-detail"][data-review-id="r1"]'));
    ui.emitToast.mockClear();
    api.post.mockRejectedValueOnce(new Error('HTTP 503: retry later'));
    await press($('[data-action="retry-review"][data-review-id="r1"]'));
    expect(ui.emitToast).toHaveBeenCalledTimes(1);
    expect(ui.emitToast).toHaveBeenCalledWith('HTTP 503: retry later', 'danger');
  });

  test('disables pager controls while a filtered response is stale', async () => {
    await show({
      items: [review('r1')],
      total: 200,
      offset: 100,
      limit: 50,
      has_more: true,
    }, { overview: { allow_repo_admin: true }, params: { offset: '100' } });
    expect($<HTMLButtonElement>('[data-action="reviews-prev"]').disabled).toBe(false);
    expect($<HTMLButtonElement>('[data-action="reviews-next"]').disabled).toBe(false);

    // Start a new filter load that stays pending so stale data remains rendered.
    api.get.mockImplementationOnce(() => new Promise(() => {}));
    at({
      overview: { allow_repo_admin: true },
      params: { status: 'failed' },
    });
    void page.refresh(t.frame);
    await tick();
    expect($<HTMLButtonElement>('[data-action="reviews-prev"]').disabled).toBe(true);
    expect($<HTMLButtonElement>('[data-action="reviews-next"]').disabled).toBe(true);
    expect($<HTMLSelectElement>('#reviewsPageSize').disabled).toBe(true);
  });

  test('skips API requests in standalone memory-serve mode', async () => {
    api.get.mockClear();
    await show({}, { overview: { mode: 'memory-serve' } });
    expect(texts('h2')).toEqual(['Reviews']);
    expect(api.get).not.toHaveBeenCalled();
  });

  test('cancels retry when user declines confirmation', async () => {
    vi.spyOn(window, 'confirm').mockReturnValueOnce(false);
    await show({ items: [review('r1', { status: 'failed' })], total: 1 }, { overview: { allow_repo_admin: true }, params: {} });
    await press($('[data-action="toggle-review-detail"][data-review-id="r1"]'));
    api.post.mockClear();
    await press($('[data-action="retry-review"][data-review-id="r1"]'));
    expect(api.post).not.toHaveBeenCalled();
  });

  test('safeHttpUrl allows only http/https and resetScope clears reviews offset', () => {
    expect(safeHttpUrl('https://ghe.example.com/org/repo/pull/7')).toBe('https://ghe.example.com/org/repo/pull/7');
    expect(safeHttpUrl('javascript:alert(1)')).toBe('');
    expect(safeHttpUrl('not a url')).toBe('');

    const store = createStore({ view: 'reviews', repo: 'org/repo', search: 'timeout', params: { offset: '100', status: 'failed' } });
    store.resetScope();
    expect(store.getState().repo).toBe('');
    expect(store.getState().search).toBe('');
    expect(store.getState().params.offset).toBeUndefined();
    expect(store.getState().params.status).toBe('failed');
  });

  test('keeps other runner/model options available when one pair is selected', async () => {
    api.get.mockImplementation(async (url: string) => {
      if (url.includes('rollups_only=true')) {
        return {
          items: [],
          rollups: {
            by_runner_model: [
              { runner: 'pi', model: 'opus', total: 10 },
              { runner: 'codex', model: 'gpt-6', total: 5 },
            ],
          },
        };
      }
      return {
        items: [review('r1', { runner: 'pi', model: 'opus' })],
        total: 1,
        offset: 0,
        limit: 50,
        has_more: false,
        rollups: { by_runner_model: [{ runner: 'pi', model: 'opus', total: 1 }] },
      };
    });
    at({ overview: { allow_repo_admin: true }, repo: '', search: '', params: { runner: 'pi', model: 'opus' } });
    await page.refresh(t.frame);
    await tick();
    await tick();
    const opts = $$('#reviewsRunnerFilter option').map((o) => (o as HTMLOptionElement).value);
    expect(opts).toContain(reviewRunnerModelKey('pi', 'opus'));
    expect(opts).toContain(reviewRunnerModelKey('codex', 'gpt-6'));

    // Switching status via dropdown includes skipped and skipped_already_posted.
    const statusSelect = $<HTMLSelectElement>('#reviewsStatusFilter');
    const statusOpts = [...statusSelect.options].map((o) => o.value);
    expect(statusOpts).toContain('skipped');
    expect(statusOpts).toContain('skipped_already_posted');

    // Immediate refresh within the 60s TTL reuses cached options without a second facet scan.
    api.get.mockClear();
    await page.refresh(t.frame);
    const optsAfter = $$('#reviewsRunnerFilter option').map((o) => (o as HTMLOptionElement).value);
    expect(optsAfter).toContain(reviewRunnerModelKey('codex', 'gpt-6'));
    expect(api.get.mock.calls.filter(([u]) => String(u).includes('rollups_only=true'))).toHaveLength(0);
  });

  test('preserves cached runner/model options when facet response has rollups_available: false', async () => {
    let failFacet = false;
    let fakeNow = 1_700_000_000_000;
    vi.spyOn(Date, 'now').mockImplementation(() => fakeNow);
    api.get.mockImplementation(async (url: string) => {
      if (url.includes('rollups_only=true')) {
        return failFacet
          ? { items: [], rollups_available: false, rollups: { by_runner_model: [] } }
          : { items: [], rollups_available: true, rollups: { by_runner_model: [{ runner: 'pi', model: 'opus', total: 4 }, { runner: 'codex', model: 'gpt-6', total: 2 }] } };
      }
      return { items: [review('r1', { runner: 'pi', model: 'opus' })], total: 1, offset: 0, limit: 50, has_more: false, rollups_available: true, rollups: { by_runner_model: [{ runner: 'pi', model: 'opus', total: 1 }] } };
    });
    at({ overview: { allow_repo_admin: true }, repo: '', search: '', params: { runner: 'pi', model: 'opus' } });
    await page.refresh(t.frame);
    await tick();
    expect($$('#reviewsRunnerFilter option').map((o) => (o as HTMLOptionElement).value)).toContain(reviewRunnerModelKey('codex', 'gpt-6'));

    // After the TTL expires, re-running with rollups_available: false must NOT wipe previous options for this scope.
    fakeNow += 61_000;
    failFacet = true;
    await page.refresh(t.frame);
    await tick();
    expect($$('#reviewsRunnerFilter option').map((o) => (o as HTMLOptionElement).value)).toContain(reviewRunnerModelKey('codex', 'gpt-6'));
    vi.restoreAllMocks();
  });

  test('publishes main rows immediately without waiting on the runner/model facet request', async () => {
    let resolveFacet!: (v: unknown) => void;
    api.get.mockImplementation((url: string) => {
      if (url.includes('rollups_only=true')) {
        return new Promise((resolve) => { resolveFacet = resolve; });
      }
      return Promise.resolve({
        items: [review('r-fast', { runner: 'pi', model: 'opus', pr_title: 'Instant row' })],
        total: 1,
        offset: 0,
        limit: 50,
        has_more: false,
        rollups_available: true,
        rollups: { by_runner_model: [{ runner: 'pi', model: 'opus', total: 1 }] },
      });
    });
    at({ overview: { allow_repo_admin: true }, repo: '', search: '', params: { runner: 'pi', model: 'opus' } });
    // Main refresh resolves immediately while the optional facet request is still in flight.
    await page.refresh(t.frame);
    expect(t.root().textContent).toContain('Instant row');

    resolveFacet({
      items: [],
      rollups_available: true,
      rollups: { by_runner_model: [{ runner: 'pi', model: 'opus', total: 1 }, { runner: 'codex', model: 'gpt-6', total: 3 }] },
    });
    await tick();
    expect($$('#reviewsRunnerFilter option').map((o) => (o as HTMLOptionElement).value)).toContain(reviewRunnerModelKey('codex', 'gpt-6'));
  });

  test('filterReviews matches per field like Store.matches (no cross-field join hits)', () => {
    const list = [{ repo: 'org/a', pr_number: 123, pr_title: 'Fix pagination', summary: 'ok' }];
    expect(filterReviews(list, '#123')).toHaveLength(1);
    expect(filterReviews(list, 'Fix pagination')).toHaveLength(1);
    expect(filterReviews(list, '#123 Fix')).toHaveLength(0);
  });

  test('handles a fast facet rejection before main list resolves without unhandled error', async () => {
    api.get.mockImplementation((url: string) => {
      if (url.includes('rollups_only=true')) {
        return Promise.reject(new Error('facet failed early'));
      }
      return new Promise((resolve) => setTimeout(() => resolve({
        items: [review('r-ok', { runner: 'pi', model: 'opus' })],
        total: 1,
        offset: 0,
        limit: 50,
        has_more: false,
      }), 5));
    });
    at({ overview: { allow_repo_admin: true }, repo: '', search: '', params: { runner: 'pi', model: 'opus' } });
    await page.refresh(t.frame);
    await tick();
    expect(t.root().querySelector('[data-row="r-ok"]')).toBeTruthy();
  });
});

describe('queue helpers and UI (#1082)', () => {
  const queueSnapshot = (overrides = {}) => ({
    paused: false,
    quota_paused: false,
    max_concurrency: 2,
    low_max_concurrency: 1,
    queue_cap: 50,
    running_count: 2,
    running_low: 2,
    counts: { queued_total: 3, queued_pinned: 1, queued_high: 1, queued_normal: 1, queued_low: 1, deferred_count: 1 },
    running: [
      {
        id: 'run-1',
        repo: 'tree-db/treedb',
        pr_number: 101,
        head_sha: '111122223333',
        pr_title: 'Running PR',
        mode: 'shadow',
        priority: 'low',
        pinned_top: true,
        runner_model: 'pi / opus',
        elapsed_ms: 45_000,
      },
    ],
    queued: [
      {
        id: 'q-1',
        repo: 'tree-db/treedb',
        pr_number: 201,
        head_sha: 'aaaa1111bbbb',
        pr_title: 'Top pinned PR',
        pr_author: 'alice',
        position: 1,
        wait_ms: 60_000,
        eta_ms: 0,
        wait_reason: 'concurrency_cap',
        source: 'manual',
        priority: 'high',
        pinned_top: true,
        mode: 'comment',
      },
      {
        id: 'q-2',
        repo: 'tree-db/treedb',
        pr_number: 202,
        head_sha: 'cccc2222dddd',
        pr_title: 'Waiting low PR',
        position: 2,
        wait_ms: 240_000,
        eta_ms: 150_000,
        wait_reason: 'low_priority_cap',
        source: 'webhook',
        priority: 'low',
        priority_override: true,
        mode: 'shadow',
        deferred_until: iso(-5),
      },
    ],
    ...overrides,
  });

  test('queue pure helpers format wait reasons, eta, low slots, PR queries, and run results', () => {
    expect(formatWaitReason('low_priority_cap')).toBe('low-priority cap');
    expect(formatWaitReason('concurrency_cap')).toBe('concurrency cap');
    expect(formatWaitReason('quota_cooldown')).toBe('quota cooldown');
    expect(formatWaitReason('retry_backoff')).toBe('retry backoff');
    expect(formatWaitReason('queue_paused')).toBe('queue paused');
    expect(formatWaitReason('custom_reason')).toBe('custom reason');
    expect(formatWaitReason('')).toBe('');

    expect(formatQueueEta(0)).toBe('—');
    expect(formatQueueEta(undefined)).toBe('—');
    expect(formatQueueEta(150_000)).toBe('~2m 30s');
    expect(formatWaitAge(0)).toBe('0s');
    expect(formatWaitAge(240_000)).toBe('4m');
    expect(formatWaitAge(undefined)).toBe('—');

    expect(priorityTone('high')).toBe('warn');
    expect(priorityTone('normal')).toBe('info');
    expect(priorityTone('low')).toBe('neutral');

    expect(formatLowSlots(2, 1)).toBe('low slots: 2/1 (pinned)');
    expect(formatLowSlots(1, 2)).toBe('low slots: 1/2');
    expect(formatLowSlots(0, 0)).toBe('');

    expect(extractQueueCounts({ queued_high: 1, queued_normal: 2, queued_low: 3 })).toEqual({
      total: 6, high: 1, normal: 2, low: 3, pinned: 0, deferred: 0,
    });
    expect(extractQueueCounts({ queued_total: 10, queued_high: 1, queued_normal: 2, queued_low: 3, queued_pinned: 2, deferred_count: 1 })).toEqual({
      total: 10, high: 1, normal: 2, low: 3, pinned: 2, deferred: 1,
    });

    expect(parsePRSearchQuery('#1933')).toEqual({ pr: 1933 });
    expect(parsePRSearchQuery('1933')).toEqual({ pr: 1933 });
    expect(parsePRSearchQuery('tree-db/treedb#1933')).toEqual({ repo: 'tree-db/treedb', pr: 1933 });
    expect(parsePRSearchQuery('https://github.com/tree-db/treedb/pull/1933')).toEqual({ repo: 'tree-db/treedb', pr: 1933 });
    expect(parsePRSearchQuery('timeout')).toBeNull();

    expect(formatQueueMatchSummary({
      id: 'q-3',
      repo: 'tree-db/treedb',
      pr_number: 1933,
      head_sha: '455c85129999',
      position: 3,
      wait_ms: 240_000,
      wait_reason: 'low_priority_cap',
    })).toBe('tree-db/treedb#1933@455c8512 is queued at #3 (low-priority cap, waiting 4m)');

    expect(describeAutoReviewRunResult(
      { status: 'queued', repo: 'tree-db/treedb', pr: 77, mode: 'shadow', position: 4, priority: 'low', wait_reason: 'low_priority_cap' },
      'tree-db/treedb',
      77,
    ).text).toBe('Review queued (queued) for tree-db/treedb#77 (shadow) at #4 (low, low-priority cap).');
  });

  test('renders ActiveQueuePanel with running/queued rows, low slots over cap, paused banner, and controls', async () => {
    const snap = queueSnapshot({ paused: true });
    api.get.mockImplementation(async (url: string) => {
      if (url === '/api/auto-reviews/queue') return snap;
      return {
        enabled: true,
        running_manager: true,
        queue_paused: true,
        low_priority_max_concurrency: 1,
        running_low: 2,
        queued_total: 3,
        queued_high: 1,
        queued_normal: 1,
        queued_low: 1,
        high_priority_repos: ['tree-db/treedb'],
        low_priority_repos: ['tree-db/sandbox'],
        counts: { total: 10, running: 2, completed: 8 },
        items: [review('r1')],
        total: 10,
      };
    });
    api.post.mockResolvedValue({ ok: true });

    await page.refresh(at({ overview: { allow_repo_admin: true }, params: {} }));
    expect($('#reviewsQueueBody .reviews-queue-paused-banner').textContent).toContain('Queue paused.');
    expect(t.root().textContent).toContain('low slots: 2/1 (pinned)');
    expect($('[data-queue-chip]').tagName).toBe('BUTTON');
    expect($('[data-queue-chip]').textContent).toContain('Queued3');
    expect($('[data-queue-chip]').textContent).toContain('H 1 / N 1 / L 1');

    // Open Active & Queued panel via the Queued chip.
    await press($('[data-queue-chip]'));
    await tick();
    expect(api.get).toHaveBeenCalledWith('/api/auto-reviews/queue', { signal: expect.any(AbortSignal) });
    expect($('#reviewsQueueBody').hidden).toBe(false);
    expect($('[data-queue-running-table]').textContent).toContain('tree-db/treedb#101');
    expect($('[data-queue-running-table]').textContent).toContain('pi / opus');
    expect($('[data-queue-queued-table]').textContent).toContain('concurrency cap');
    expect($('[data-queue-queued-table]').textContent).toContain('low-priority cap');
    expect($('[data-queue-queued-table]').textContent).toContain('ETA —');
    expect($('[data-queue-queued-table]').textContent).toContain('ETA ~2m 30s');
    expect($('[data-queue-queued-table]').textContent).toContain('Pinned');
    expect($('[data-queue-queued-table]').textContent).toContain('override');

    // #1 pinned item has Move to Top disabled; #2 is enabled.
    expect($<HTMLButtonElement>('[data-action="queue-move-top"][data-queue-id="q-1"]').disabled).toBe(true);
    const moveBtn = $<HTMLButtonElement>('[data-action="queue-move-top"][data-queue-id="q-2"]');
    expect(moveBtn.disabled).toBe(false);

    await press(moveBtn);
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/queue/move-top', { id: 'q-2' });

    const priSelect = $<HTMLSelectElement>('[data-action="queue-priority"][data-queue-id="q-2"]');
    priSelect.value = 'high';
    priSelect.dispatchEvent(new Event('change', { bubbles: true }));
    await tick();
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/queue/priority', { id: 'q-2', priority: 'high' });

    await press($('[data-action="queue-cancel"][data-queue-id="q-2"]'));
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/queue/cancel', { id: 'q-2' });

    await press($('[data-action="resume-queue"]'));
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/queue/resume', {});

    // 409 conflict emits a single error toast and refreshes the queue snapshot.
    ui.emitToast.mockClear();
    api.post.mockRejectedValueOnce(Object.assign(new Error('already running'), { status: 409 }));
    await press($('[data-action="queue-cancel"][data-queue-id="q-2"]'));
    expect(ui.emitToast).toHaveBeenCalledWith('HTTP 409: already running', 'danger');
    expect(ui.emitToast).toHaveBeenCalledTimes(1);

    // Pause action when snapshot is not paused.
    snap.paused = false;
    await press($('[data-action="refresh-queue"]'));
    await tick();
    await press($('[data-action="pause-queue"]'));
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/queue/pause', {});
  });

  test('disables queue controls cleanly with ADMIN_DISABLED_TIP when allow_repo_admin is false', async () => {
    api.get.mockImplementation(async (url: string) => {
      if (url === '/api/auto-reviews/queue') return queueSnapshot({ paused: true });
      return { enabled: true, queue_paused: true, queued_total: 2, items: [review('r1')], total: 1 };
    });
    await page.refresh(at({ overview: { allow_repo_admin: false }, params: {} }));
    await press($('[data-queue-chip]'));
    await tick();

    for (const selector of [
      '[data-action="resume-queue-banner"]',
      '[data-action="resume-queue"]',
      '[data-action="queue-move-top"][data-queue-id="q-2"]',
      '[data-action="queue-priority"][data-queue-id="q-2"]',
      '[data-action="queue-cancel"][data-queue-id="q-2"]',
    ]) {
      const el = $<HTMLButtonElement | HTMLSelectElement>(selector);
      expect(el.disabled).toBe(true);
      expect(el.title).toContain('allow_repo_admin = true');
    }
  });

  test('shared ReviewSetup without onOpenQueue renders non-interactive Queued counter', () => {
    const html = renderToStaticMarkup(ReviewSetup({
      data: {
        enabled: true,
        queued_total: 4,
        queued_high: 1,
        queued_normal: 2,
        queued_low: 1,
        counts: { total: 5, running: 1, completed: 4 },
      },
    }));
    const wrap = document.createElement('div');
    wrap.innerHTML = html;
    const chip = wrap.querySelector('[data-queue-chip]');
    expect(chip).not.toBeNull();
    expect(chip?.tagName).toBe('DIV');
    expect(chip?.textContent).toContain('Queued');
    expect(chip?.textContent).toContain('4');
    expect(chip?.textContent).toContain('H 1 / N 2 / L 1');
  });

  test('shows inline PR-search queued banner with Move to Top and empty note when unmatched', async () => {
    api.post.mockResolvedValue({ ok: true });
    let snap = queueSnapshot({
      running: [],
      queued: [{
        id: 'q-1933',
        repo: 'tree-db/treedb',
        pr_number: 1933,
        head_sha: '455c8512abcd',
        position: 3,
        wait_ms: 240_000,
        wait_reason: 'low_priority_cap',
      }],
    });
    api.get.mockImplementation(async (url: string) => {
      if (url === '/api/auto-reviews/queue') return snap;
      return {
        enabled: true,
        items: [],
        total: 0,
        queue_matches: [{
          id: 'q-1933',
          repo: 'tree-db/treedb',
          pr_number: 1933,
          head_sha: '455c8512abcd',
          position: 3,
          wait_ms: 240_000,
          wait_reason: 'low_priority_cap',
        }],
      };
    });
    await page.refresh(at({ overview: { allow_repo_admin: true }, search: 'https://github.com/tree-db/treedb/pull/1933', params: {} }));
    await tick();

    // URL search was translated into structured repo + pr filters for both history and queue matching.
    expect(api.get).toHaveBeenCalledWith('/api/auto-reviews?limit=50&repo=tree-db%2Ftreedb&pr=1933', { signal: expect.any(AbortSignal) });
    const matched = $('[data-queue-search-banner="matched"]');
    expect(matched.textContent).toContain('tree-db/treedb#1933@455c8512 is queued at #3 (low-priority cap, waiting 4m)');
    await press($('[data-action="search-match-move-top"]'));
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/queue/move-top', { id: 'q-1933' });

    // Refreshed queue snapshot moving #1933 from queued -> running updates the banner immediately.
    snap = queueSnapshot({
      running: [{ id: 'run-1933', repo: 'tree-db/treedb', pr_number: 1933, head_sha: '455c8512abcd' }],
      queued: [],
    });
    await press($('[data-queue-chip]'));
    await tick();
    expect($('[data-queue-search-banner="running"]').textContent).toContain('tree-db/treedb#1933@455c8512 is currently running.');

    // Selected repository scope suppresses cross-repo running matches on bare #PR searches.
    api.get.mockImplementation(async (url: string) => {
      if (url === '/api/auto-reviews/queue') {
        return queueSnapshot({
          running: [{ id: 'run-1933', repo: 'tree-db/treedb', pr_number: 1933, head_sha: '455c8512abcd' }],
          queued: [],
        });
      }
      return { enabled: true, items: [], total: 0, queue_matches: [] };
    });
    await page.refresh(at({ overview: { allow_repo_admin: true }, repo: 'tree-db/other', search: '#1933', params: {} }));
    await tick();
    expect($('[data-queue-search-banner="running"]')).toBeNull();
    expect($('[data-queue-search-banner="none"]').textContent).toContain('Not currently queued or running.');

    // Truncated deferred snapshot without server queue_matches suppresses false-negative "none" banner.
    api.get.mockImplementation(async (url: string) => {
      if (url === '/api/auto-reviews/queue') {
        return queueSnapshot({ running: [], queued: [], counts: { deferred_truncated: true } });
      }
      return { enabled: true, items: [], total: 0 };
    });
    await page.refresh(at({ overview: { allow_repo_admin: true }, repo: '', search: '#9999', params: {} }));
    await tick();
    expect($('[data-queue-search-banner="none"]')).toBeNull();

    // Deferred retry_backoff rows disable Move to Top and Priority but keep Cancel enabled.
    api.get.mockImplementation(async (url: string) => {
      if (url === '/api/auto-reviews/queue') {
        return queueSnapshot({
          queued: [{
            id: 'q-def',
            repo: 'tree-db/treedb',
            pr_number: 204,
            head_sha: 'def123456789',
            mode: 'enforce',
            priority: 'normal',
            state: 'queued',
            wait_ms: 45_000,
            wait_reason: 'retry_backoff',
          }],
        });
      }
      return {
        enabled: true,
        queued_total: 1,
        items: [],
        total: 0,
        queue_matches: [{
          id: 'q-def',
          repo: 'tree-db/treedb',
          pr_number: 204,
          head_sha: 'def123456789',
          position: 0,
          wait_ms: 45_000,
          wait_reason: 'retry_backoff',
        }],
      };
    });
    await page.refresh(at({ overview: { allow_repo_admin: true }, repo: '', search: '#204', params: {} }));
    await tick();
    expect($<HTMLButtonElement>('[data-action="search-match-move-top"]').disabled).toBe(true);
    await press($('[data-queue-chip]'));
    await tick();
    expect($<HTMLButtonElement>('[data-action="queue-move-top"][data-queue-id="q-def"]').disabled).toBe(true);
    expect($<HTMLSelectElement>('[data-action="queue-priority"][data-queue-id="q-def"]').disabled).toBe(true);
    expect($<HTMLButtonElement>('[data-action="queue-cancel"][data-queue-id="q-def"]').disabled).toBe(false);
  });

  test('manual submit toast shows queue position/reason and exposes Move to Top button', async () => {
    api.get.mockImplementation(async (url: string) => {
      if (url === '/api/auto-reviews/queue') return queueSnapshot();
      return { enabled: true, items: [review('r1')], total: 1 };
    });
    await page.refresh(at({ overview: { allow_repo_admin: true }, repo: 'tree-db/treedb', params: {} }));
    await press($('[data-action="toggle-trigger-review"]'));

    $<HTMLInputElement>('#reviewsTriggerPR').value = '555';
    api.post.mockResolvedValueOnce({
      id: 'q-555',
      status: 'queued',
      repo: 'tree-db/treedb',
      pr: 555,
      mode: 'shadow',
      position: 3,
      priority: 'low',
      wait_reason: 'low_priority_cap',
    });
    $('#reviewsTriggerForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await tick();
    expect(ui.emitToast).toHaveBeenCalledWith(
      'Review queued (queued) for tree-db/treedb#555 (shadow) at #3 (low, low-priority cap).',
      'ok',
    );
    const boostBtn = $<HTMLButtonElement>('[data-action="submit-move-top"]');
    expect(boostBtn).toBeTruthy();

    api.post.mockResolvedValueOnce({ ok: true });
    await press(boostBtn);
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/queue/move-top', { id: 'q-555' });
  });

  test('auto-refresh polls /api/auto-reviews/queue only when visible and stops when toggled off', async () => {
    vi.useFakeTimers();
    const visSpy = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
    try {
      api.get.mockImplementation(async (url: string) => {
        if (url === '/api/auto-reviews/queue') return queueSnapshot();
        return { enabled: true, queued_total: 2, items: [review('r1')], total: 1 };
      });
      await page.refresh(at({ overview: { allow_repo_admin: true }, params: {} }));
      const autoCheck = $<HTMLInputElement>('#reviewsQueueAutoRefresh');
      expect(autoCheck.checked).toBe(true);

      const beforeCount = api.get.mock.calls.filter(([u]) => u === '/api/auto-reviews/queue').length;
      await vi.advanceTimersByTimeAsync(5_000);
      expect(api.get.mock.calls.filter(([u]) => u === '/api/auto-reviews/queue').length).toBe(beforeCount + 1);

      // Hidden tab pauses polling.
      visSpy.mockReturnValue('hidden');
      await vi.advanceTimersByTimeAsync(5_000);
      expect(api.get.mock.calls.filter(([u]) => u === '/api/auto-reviews/queue').length).toBe(beforeCount + 1);

      // Turning toggle off stops polling even when visible.
      visSpy.mockReturnValue('visible');
      autoCheck.click();
      await vi.advanceTimersByTimeAsync(5_000);
      expect(autoCheck.checked).toBe(false);
      expect(api.get.mock.calls.filter(([u]) => u === '/api/auto-reviews/queue').length).toBe(beforeCount + 1);
    } finally {
      visSpy.mockRestore();
      vi.useRealTimers();
    }
  });

  test('check-head and health pure helpers cover status wording, thresholds, and 409 detection', () => {
    expect(buildCheckHeadPath('tree-db/treedb', 42)).toBe('/api/auto-reviews/check-head?repo=tree-db%2Ftreedb&pr=42');
    expect(describeCheckHead({
      repo: 'tree-db/treedb', pr: 42, pr_state: 'open', head_sha: 'aaaa1111bbbb',
      queued_position: 0, running: false, up_to_date: true,
    })).toEqual({ tone: 'ok', text: 'Up to date (head reviewed)', needsReview: false });
    expect(describeCheckHead({
      repo: 'tree-db/treedb', pr: 42, pr_state: 'open', head_sha: 'aaaa1111bbbb',
      queued_position: 0, running: true, up_to_date: false,
    })).toEqual({ tone: 'info', text: 'Running for HEAD aaaa1111', needsReview: false });
    expect(describeCheckHead({
      repo: 'tree-db/treedb', pr: 42, pr_state: 'open', head_sha: 'aaaa1111bbbb',
      queued_position: 3, running: false, up_to_date: false,
    })).toEqual({ tone: 'info', text: 'Queued at #3 for HEAD aaaa1111', needsReview: false });
    expect(describeCheckHead({
      repo: 'tree-db/treedb', pr: 42, pr_state: 'open', head_sha: 'bbbb2222cccc',
      latest_reviewed_sha: 'aaaa1111dddd', queued_position: 0, running: false, up_to_date: false,
    })).toEqual({ tone: 'warn', text: 'Newer unreviewed commit bbbb2222 (last reviewed aaaa1111)', needsReview: true });

    expect(formatHealthWait(120_000, 0)).toBe('—');
    expect(formatHealthWait(120_000, 4)).toBe('2m');
    expect(formatHealthWait(0, 2)).toBe('0s');

    expect(findLongWaitQueueItems([
      { id: '1', repo: 'a/b', pr_number: 1, position: 1, priority: 'high', wait_ms: LONG_WAIT_THRESHOLD_MS },
      { id: '2', repo: 'a/b', pr_number: 2, position: 2, priority: 'normal', wait_ms: LONG_WAIT_THRESHOLD_MS + 1000 },
      { id: '3', repo: 'a/b', pr_number: 3, position: 3, priority: 'low', wait_ms: LONG_WAIT_THRESHOLD_MS + 60_000 },
      { id: '4', repo: 'a/b', pr_number: 4, position: 4, priority: 'high', wait_ms: LONG_WAIT_THRESHOLD_MS - 1 },
    ]).map((i) => i.id)).toEqual(['1', '2']);

    expect(isLowPendingCapReached({ low_pending_cap: 10, counts: { queued_low: 10 } })).toBe(true);
    expect(isLowPendingCapReached({ low_pending_cap: 10, counts: { queued_low: 9 } })).toBe(false);
    expect(isLowPendingCapReached({ low_pending_cap: 0, counts: { queued_low: 99 } })).toBe(false);

    expect(isMoveTopConflict(Object.assign(new Error('conflict'), { status: 409 }))).toBe(true);
    expect(isMoveTopConflict(new Error('HTTP 409: already running'))).toBe(true);
    expect(isMoveTopConflict(Object.assign(new Error('boom'), { status: 500 }))).toBe(false);
    expect(isMoveTopConflict(Object.assign(new Error('PR #409 failed'), { status: 500 }))).toBe(false);
    expect(describeCheckHead({
      repo: 'tree-db/treedb',
      pr: 42,
      pr_state: 'merged',
      head_sha: 'deadbeef1234',
      queued_position: 0,
      running: false,
      up_to_date: false,
    })).toEqual({ tone: 'info', text: 'PR is merged (HEAD deadbeef)', needsReview: false });
    expect(findLongWaitQueueItems([
      { id: 'q-def', repo: 'tree-db/treedb', pr_number: 1, position: 0, priority: 'high', wait_ms: 30 * 60_000, wait_reason: 'retry_backoff' },
    ])).toEqual([]);
  });

  test('Check HEAD shows stale SHA actions, invokes Queue HEAD / Queue & Move to Top, and handles 409 gracefully', async () => {
    api.get.mockImplementation(async (url: string) => {
      if (url.startsWith('/api/auto-reviews/check-head?')) {
        return {
          repo: 'tree-db/treedb',
          pr: 1933,
          pr_state: 'open',
          head_sha: 'newsha1234567890',
          latest_reviewed_sha: 'oldsha1234567890',
          latest_review_status: 'completed',
          queued_position: 0,
          running: false,
          up_to_date: false,
        };
      }
      if (url === '/api/auto-reviews/queue') return queueSnapshot();
      return { enabled: true, items: [], total: 0, queue_matches: [] };
    });

    await page.refresh(at({ overview: { allow_repo_admin: true }, search: 'tree-db/treedb#1933', params: {} }));
    await tick();
    await press($('[data-action="check-head"]'));
    await tick();

    expect(api.get).toHaveBeenCalledWith('/api/auto-reviews/check-head?repo=tree-db%2Ftreedb&pr=1933', { signal: expect.any(AbortSignal) });
    expect($('[data-check-head-status="warn"]').textContent).toBe('Newer unreviewed commit newsha12 (last reviewed oldsha12)');
    expect($('[data-check-head-state="open"]').textContent).toBe('open');

    // Queue HEAD calls POST /api/auto-reviews/run only.
    api.post.mockResolvedValueOnce({ id: 'q-1933', status: 'queued', repo: 'tree-db/treedb', pr: 1933, position: 2 });
    await press($('[data-action="queue-head"]'));
    await tick();
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/run', { repo: 'tree-db/treedb', pr: 1933 });

    // Queue & Move to Top calls run then move-top; 409 Conflict shows friendly toast instead of error.
    api.post.mockClear();
    ui.emitToast.mockClear();
    api.post
      .mockResolvedValueOnce({ id: 'q-1933', status: 'queued', repo: 'tree-db/treedb', pr: 1933, position: 2 })
      .mockRejectedValueOnce(Object.assign(new Error('item already running'), { status: 409 }));
    await press($('[data-action="queue-head-move-top"]'));
    await tick();
    expect(api.post).toHaveBeenNthCalledWith(1, '/api/auto-reviews/run', { repo: 'tree-db/treedb', pr: 1933 });
    expect(api.post).toHaveBeenNthCalledWith(2, '/api/auto-reviews/queue/move-top', { id: 'q-1933' });
    expect(ui.emitToast).toHaveBeenCalledWith('Queued and already started running', 'ok');
  });

  test('Check HEAD inside ReviewDetail gates Queue buttons cleanly when allow_repo_admin is false', async () => {
    api.get.mockImplementation(async (url: string) => {
      if (url.startsWith('/api/auto-reviews/check-head?')) {
        return {
          repo: 'tree-db/treedb',
          pr: 42,
          pr_state: 'open',
          head_sha: 'deadbeef1234',
          latest_reviewed_sha: 'cafebabe1234',
          latest_review_status: 'completed',
          queued_position: 0,
          running: false,
          up_to_date: false,
        };
      }
      return { enabled: true, items: [review('r1', { pr_number: 42 })], total: 1 };
    });
    await page.refresh(at({ overview: { allow_repo_admin: false }, params: {} }));
    await press($('[data-action="toggle-review-detail"][data-review-id="r1"]'));
    await press($('[data-action="check-head"]'));
    await tick();

    expect($('[data-check-head-status="warn"]').textContent).toContain('Newer unreviewed commit deadbeef');
    expect($('[data-check-head-state="open"]').textContent).toBe('open');
    for (const sel of ['[data-action="queue-head"]', '[data-action="queue-head-move-top"]']) {
      const btn = $<HTMLButtonElement>(sel);
      expect(btn.disabled).toBe(true);
      expect(btn.title).toContain('allow_repo_admin = true');
    }
  });

  test('renders Queue Health strip and capacity/long-wait banners only when thresholds are exceeded', async () => {
    const healthy = queueSnapshot({
      wait_sample_count: 0,
      wait_p50_ms: 0,
      wait_p95_ms: 0,
      completed_per_hour: 7,
      running_count: 1,
      max_concurrency: 4,
      running_low: 1,
      low_max_concurrency: 2,
      low_pending_cap: 10,
      counts: { queued_total: 2, queued_high: 1, queued_normal: 0, queued_low: 1, queued_pinned: 0, deferred_count: 0 },
    });
    let currentSnap = healthy;
    api.get.mockImplementation(async (url: string) => {
      if (url === '/api/auto-reviews/queue') return currentSnap;
      return { enabled: true, queued_total: 2, items: [review('r1')], total: 1 };
    });
    await page.refresh(at({ overview: { allow_repo_admin: true }, params: {} }));
    await press($('[data-queue-chip]'));
    await tick();

    const health = $('[data-queue-health]');
    expect(health.textContent).toContain('— / —');
    expect(health.textContent).toContain('7');
    expect(health.textContent).toContain('1 / 4');
    expect(health.textContent).toContain('low: 1 / 2');
    expect(t.root().querySelector('[data-queue-warning="low-cap"]')).toBeNull();
    expect(t.root().querySelector('[data-queue-warning="long-wait"]')).toBeNull();

    // Exceed low cap, long-wait threshold, and pin over low concurrency cap.
    currentSnap = queueSnapshot({
      wait_sample_count: 5,
      wait_p50_ms: 120_000,
      wait_p95_ms: 960_000,
      completed_per_hour: 12,
      running_count: 2,
      max_concurrency: 2,
      running_low: 2,
      low_max_concurrency: 1,
      low_pending_cap: 4,
      counts: { queued_total: 5, queued_high: 1, queued_normal: 0, queued_low: 4, queued_pinned: 0, deferred_count: 0 },
      queued: [
        {
          id: 'q-slow',
          repo: 'tree-db/treedb',
          pr_number: 777,
          position: 1,
          priority: 'high',
          wait_ms: 20 * 60_000,
          wait_reason: 'concurrency_cap',
        },
      ],
    });
    await press($('[data-action="refresh-queue"]'));
    await tick();

    expect($('[data-queue-health]').textContent).toContain('2m / 16m');
    expect($('[data-queue-health]').textContent).toContain('12');
    expect($('[data-queue-health]').textContent).toContain('low: 2 / 1 pinned');
    expect($('[data-queue-warning="low-cap"]').textContent).toContain('4/4');
    expect($('[data-queue-warning="long-wait"]').textContent).toContain('tree-db/treedb#777 (high) waiting 20m');

    api.post.mockResolvedValueOnce({ ok: true });
    await press($('[data-action="long-wait-move-top"]'));
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/queue/move-top', { id: 'q-slow' });
  });

  test('renders Parked & Sync Pending section with Cancel enabled only for parked rows (#1093)', async () => {
    api.get.mockImplementation(async (url: string) => {
      if (url === '/api/auto-reviews/queue') {
        return queueSnapshot({
          parked: [{
            id: 'q-parked',
            repo: 'tree-db/treedb',
            pr_number: 801,
            head_sha: 'aaaa11112222',
            position: 0,
            wait_reason: 'credentials_blocked',
          }],
          indeterminate: [{
            id: 'q-indet',
            repo: 'tree-db/treedb',
            pr_number: 802,
            head_sha: 'bbbb33334444',
            position: 0,
            wait_reason: 'store_sync_indeterminate',
          }],
        });
      }
      return { enabled: true, queued_total: 0, items: [], total: 0 };
    });
    api.post.mockResolvedValueOnce({ ok: true });
    await page.refresh(at({ overview: { allow_repo_admin: true }, params: {} }));
    await press($('[data-queue-chip]'));
    await tick();

    const attn = $('[data-queue-attention-table]');
    expect(attn.textContent).toContain('tree-db/treedb#801');
    expect(attn.textContent).toContain('Parked');
    expect(attn.textContent).toContain('tree-db/treedb#802');
    expect(attn.textContent).toContain('Sync pending');
    expect($<HTMLButtonElement>('[data-queue-attention-id="q-parked"] [data-action="queue-cancel"]').disabled).toBe(false);
    expect($<HTMLButtonElement>('[data-queue-attention-id="q-indet"] [data-action="queue-cancel"]').disabled).toBe(true);
    await press($('[data-queue-attention-id="q-parked"] [data-action="queue-cancel"]'));
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/queue/cancel', { id: 'q-parked' });
  });

  test('Check HEAD distinguishes deferred_retry and routes failed HEAD to force retry (#1093)', async () => {
    let mode: 'deferred' | 'failed' = 'deferred';
    api.get.mockImplementation(async (url: string) => {
      if (url.startsWith('/api/auto-reviews/check-head?')) {
        if (mode === 'deferred') {
          return {
            repo: 'tree-db/treedb',
            pr: 901,
            pr_state: 'open',
            head_sha: 'cccc55556666',
            queued_position: 0,
            running: false,
            up_to_date: false,
            deferred_retry: true,
            wait_reason: 'retry_backoff',
          };
        }
        return {
          repo: 'tree-db/treedb',
          pr: 901,
          pr_state: 'open',
          head_sha: 'cccc55556666',
          head_status: 'failed',
          latest_reviewed_sha: 'dddd77778888',
          latest_review_status: 'completed',
          queued_position: 0,
          running: false,
          up_to_date: false,
        };
      }
      if (url === '/api/auto-reviews/queue') return queueSnapshot();
      return { enabled: true, items: [], total: 0, queue_matches: [] };
    });

    await page.refresh(at({ overview: { allow_repo_admin: true }, search: 'tree-db/treedb#901', params: {} }));
    await tick();
    await press($('[data-action="check-head"]'));
    await tick();
    expect($('[data-check-head-status="info"]').textContent).toBe('Retry scheduled (retry backoff) for HEAD cccc5555');
    expect(t.root().querySelector('[data-action="queue-head"]')).toBeNull();

    mode = 'failed';
    await press($('[data-action="check-head"]'));
    await tick();
    expect($('[data-check-head-status="warn"]').textContent).toBe('HEAD cccc5555 failed (last reviewed dddd7777)');
    expect($('[data-action="queue-head"]').textContent).toBe('Retry HEAD');
    api.post.mockResolvedValueOnce({ id: 'q-901', status: 'queued', repo: 'tree-db/treedb', pr: 901, position: 2 });
    await press($('[data-action="queue-head"]'));
    await tick();
    expect(api.post).toHaveBeenCalledWith('/api/auto-reviews/run', { repo: 'tree-db/treedb', pr: 901, force: true });
  });
});

describe('Configure & Runner Setup panel (#1122)', () => {
  const sampleReadiness = [
    {
      runner: 'codex',
      binary: 'codex',
      binary_found: true,
      auth_ready: true,
      auth_source: 'codex_oauth_file',
      ready: true,
    },
    {
      runner: 'pi',
      binary: 'pi',
      binary_found: true,
      auth_ready: false,
      auth_source: 'missing',
      ready: false,
      hint: "Run 'pi' to sign in (~/.pi/agent/auth.json) or export a provider API key",
    },
    {
      runner: 'claude',
      binary: 'claude',
      binary_found: false,
      auth_ready: false,
      auth_source: 'missing',
      ready: false,
      hint: "Install Claude Code CLI ('claude' on PATH) or set auto_review.runner_bin",
    },
    {
      runner: 'gemini',
      binary: 'gemini',
      binary_found: true,
      auth_ready: true,
      auth_source: 'env:GEMINI_API_KEY',
      ready: true,
    },
    {
      runner: 'opencode',
      binary: 'opencode',
      binary_found: false,
      auth_ready: false,
      auth_source: 'missing',
      ready: false,
      hint: "Install OpenCode CLI ('opencode' on PATH)",
    },
    {
      runner: 'agy',
      binary: 'agy',
      binary_found: false,
      auth_ready: false,
      auth_source: 'missing',
      ready: false,
      hint: "Install Antigravity CLI ('agy' on PATH)",
    },
    {
      runner: 'codex-alpha',
      binary: 'npx',
      binary_found: true,
      auth_ready: true,
      auth_source: 'codex_oauth_file',
      ready: true,
    },
  ];

  test('buildAutoReviewTomlSnippet quotes strings, formats allowlist arrays, and emits runner_provider only for pi', () => {
    const baseDraft: AutoReviewDraft = {
      enabled: true,
      runner: 'codex',
      runner_provider: 'openai-codex',
      runner_model: 'gpt-5.4',
      runner_effort: 'high',
      mode: 'shadow',
      max_followup_rounds: 1,
      min_severity: 'medium',
      max_concurrency: 2,
      static_analysis_enabled: false,
      allowlist: ['tree-db/*', 'org/"quoted"'],
    };
    const codexToml = buildAutoReviewTomlSnippet(baseDraft);
    expect(codexToml).toContain('[auto_review]');
    expect(codexToml).toContain('enabled = true');
    expect(codexToml).toContain('mode = "shadow"');
    expect(codexToml).toContain('allowlist = ["tree-db/*", "org/\\"quoted\\""]');
    expect(codexToml).toContain('runner = "codex"');
    expect(codexToml).not.toContain('runner_provider');
    expect(codexToml).toContain('runner_model = "gpt-5.4"');
    expect(codexToml).toContain('runner_effort = "high"');
    expect(codexToml).toContain('max_followup_rounds = 1');
    expect(codexToml).toContain('min_severity = "medium"');
    expect(codexToml).toContain('max_concurrency = 2');
    expect(codexToml).toContain('static_analysis_enabled = false');
    expect(codexToml).not.toContain('static_analysis_sandbox');

    const piToml = buildAutoReviewTomlSnippet({
      ...baseDraft,
      runner: 'pi',
      runner_provider: 'anthropic',
      static_analysis_enabled: true,
      static_analysis_sandbox: 'bwrap',
    }, 'codex');
    expect(piToml).toContain('runner = "pi"');
    expect(piToml).toContain('runner_provider = "anthropic"');
    expect(piToml).toContain('static_analysis_enabled = true');
    expect(piToml).toContain('static_analysis_sandbox = "bwrap"');
    expect(piToml).toContain('remove any old runner_bin');

    const cmdToml = buildAutoReviewTomlSnippet({
      ...baseDraft,
      runner: 'command',
      runner_bin: '/usr/local/bin/my-reviewer',
    });
    expect(cmdToml).toContain('runner = "command"');
    expect(cmdToml).toContain('runner_bin = "/usr/local/bin/my-reviewer"');
  });

  test('validateAutoReviewDraft flags errors and warnings cleanly', () => {
    const issues = validateAutoReviewDraft({
      enabled: true,
      runner: 'codex',
      runner_provider: 'anthropic',
      runner_model: '',
      runner_effort: 'bogus',
      mode: 'comment',
      max_followup_rounds: -1,
      min_severity: 'medium',
      max_concurrency: 0,
      static_analysis_enabled: false,
      allowlist: [],
    }, sampleReadiness);
    expect(issues.some((i) => i.field === 'allowlist' && i.severity === 'error')).toBe(true);
    expect(issues.some((i) => i.field === 'runner_effort' && i.severity === 'error')).toBe(true);
    expect(issues.some((i) => i.field === 'max_followup_rounds' && i.severity === 'error')).toBe(true);
    expect(issues.some((i) => i.field === 'max_concurrency' && i.severity === 'error')).toBe(true);
    expect(issues.some((i) => i.field === 'runner_provider' && i.severity === 'warn')).toBe(true);
    expect(issues.some((i) => i.field === 'mode' && i.severity === 'warn')).toBe(true);

    const invalidGlob = validateAutoReviewDraft({
      enabled: true,
      runner: 'pi',
      runner_provider: 'anthropic',
      runner_model: '',
      runner_effort: 'high',
      mode: 'shadow',
      max_followup_rounds: 0,
      min_severity: 'high',
      max_concurrency: 2,
      static_analysis_enabled: false,
      allowlist: ['not-a-repo'],
    }, sampleReadiness);
    expect(invalidGlob.some((i) => i.field === 'allowlist' && i.severity === 'error')).toBe(true);
    expect(invalidGlob.some((i) => i.field === 'runner' && i.severity === 'warn')).toBe(true);

    // Malformed path.Match bracket expressions & trailing backslash are rejected; valid globs pass.
    for (const badPat of ['org/repo[', 'org/repo[]', 'org/repo[^]', 'org/repo[a-]', 'org/repo\\']) {
      const badIssues = validateAutoReviewDraft({
        enabled: true,
        runner: 'codex',
        runner_provider: '',
        runner_model: '',
        runner_effort: 'high',
        mode: 'shadow',
        max_followup_rounds: 0,
        min_severity: 'medium',
        max_concurrency: 2,
        static_analysis_enabled: false,
        allowlist: [badPat],
      });
      expect(badIssues.some((i) => i.field === 'allowlist' && i.severity === 'error'), `expected error for ${badPat}`).toBe(true);
    }
    const validGlobIssues = validateAutoReviewDraft({
      enabled: true,
      runner: 'codex',
      runner_provider: '',
      runner_model: '',
      runner_effort: 'high',
      mode: 'shadow',
      max_followup_rounds: 0,
      min_severity: 'medium',
      max_concurrency: 2,
      static_analysis_enabled: false,
      allowlist: ['org/repo-[a-z]', 'org/repo-\\[1\\]'],
    });
    expect(validGlobIssues.filter((i) => i.field === 'allowlist')).toEqual([]);

    // Command runner requires non-empty runner_bin; switching live runner emits override warning.
    const cmdMissingBin = validateAutoReviewDraft({
      enabled: true,
      runner: 'command',
      runner_bin: '  ',
      runner_provider: '',
      runner_model: '',
      runner_effort: '',
      mode: 'shadow',
      max_followup_rounds: 0,
      min_severity: 'medium',
      max_concurrency: 2,
      static_analysis_enabled: false,
      allowlist: ['tree-db/*'],
    }, sampleReadiness, 'codex-alpha');
    expect(cmdMissingBin.some((i) => i.field === 'runner_bin' && i.severity === 'error')).toBe(true);
    expect(cmdMissingBin.some((i) => i.field === 'runner' && i.severity === 'warn' && i.message.includes('runner_prefix_args'))).toBe(true);

    // draftFromAutoReviewsResponse preserves live enabled=false, command runner_bin, and static_analysis_sandbox.
    const liveDisabledDraft = draftFromAutoReviewsResponse({
      enabled: false,
      runner: 'command',
      mode: 'comment',
      allowlist: ['tree-db/*'],
      runner_readiness: [
        ...sampleReadiness,
        { runner: 'command', binary: '/opt/bin/custom-review', binary_found: true, auth_ready: true, auth_source: 'custom', ready: true },
      ],
      config_summary: {
        timeout: '8m0s',
        poll_interval: '1m0s',
        min_severity: 'high',
        max_concurrency: 2,
        static_analysis_enabled: true,
        static_analysis_sandbox: 'bwrap',
        org_discovery: false,
        github_auth_mode: 'token',
        webhook_configured: false,
        mcp_profile: 'review',
      },
    });
    expect(liveDisabledDraft.enabled).toBe(false);
    expect(liveDisabledDraft.runner).toBe('command');
    expect(liveDisabledDraft.runner_bin).toBe('/opt/bin/custom-review');
    expect(liveDisabledDraft.static_analysis_sandbox).toBe('bwrap');
  });

  test('ReviewSetup preserves default disabled banner and hides it when hideDisabledBanner=true', () => {
    const defaultHtml = renderToStaticMarkup(<ReviewSetup data={{ enabled: false }} />);
    expect(defaultHtml).toContain('Auto Reviews disabled.');
    expect(defaultHtml).toContain('Enable automated PR reviews by setting');

    const hiddenHtml = renderToStaticMarkup(<ReviewSetup data={{ enabled: false }} hideDisabledBanner />);
    expect(hiddenHtml).not.toContain('Auto Reviews disabled.');
  });

  test('auto-expands SetupPanel when enabled=false, renders readiness, updates TOML, and copies snippets', async () => {
    const writeText = vi.fn(async () => {});
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });

    await show({
      enabled: false,
      running_manager: false,
      mode: 'shadow',
      runner: 'codex',
      allowlist: [],
      runner_readiness: sampleReadiness,
      preflight_warnings: [],
      config_summary: {
        timeout: '8m0s',
        poll_interval: '1m0s',
        min_severity: 'medium',
        max_concurrency: 2,
        static_analysis_enabled: false,
        static_analysis_sandbox: '',
        org_discovery: false,
        github_auth_mode: 'token',
        webhook_configured: false,
        mcp_profile: 'review',
      },
      items: [],
      total: 0,
    }, { overview: { allow_repo_admin: false }, params: {} });

    // Legacy 1-sentence disabled banner is suppressed in top-level Reviews view.
    expect(t.root().textContent).not.toContain('Enable automated PR reviews by setting');

    // Setup panel is auto-expanded when enabled=false.
    const panel = $('#reviewsSetupPanel');
    expect(panel).toBeTruthy();
    expect($('[data-action="toggle-setup-panel"]').getAttribute('aria-expanded')).toBe('true');

    // Host runner readiness badges reflect Ready / Needs auth / Missing binary + auth source.
    expect($('[data-runner-readiness="codex"]').textContent).toContain('Ready');
    expect($('[data-runner-readiness="codex"]').textContent).toContain('codex_oauth_file');
    expect($('[data-runner-readiness="pi"]').textContent).toContain('Needs auth');
    expect($('[data-runner-readiness="claude"]').textContent).toContain('Missing binary');

    // Provider input is hidden for codex, shown when switched to pi.
    expect(t.root().querySelector('#setupProviderInput')).toBeNull();
    const runnerSel = $<HTMLSelectElement>('#setupRunnerSelect');
    runnerSel.value = 'pi';
    runnerSel.dispatchEvent(new Event('change', { bubbles: true }));
    await tick();

    const setInputValue = (el: HTMLInputElement, val: string) => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(el, val);
      el.dispatchEvent(new Event('input', { bubbles: true }));
    };

    const providerInput = $<HTMLInputElement>('#setupProviderInput');
    expect(providerInput).toBeTruthy();
    setInputValue(providerInput, 'anthropic');

    const allowInput = $<HTMLInputElement>('#setupAllowlistInput');
    setInputValue(allowInput, 'tree-db/*');
    await tick();

    // Explicit enabled toggle starts unchecked matching live enabled=false, and can be toggled on.
    const enabledCheck = $<HTMLInputElement>('#setupEnabledCheckbox');
    expect(enabledCheck.checked).toBe(false);
    expect($('[data-setup-toml]').textContent).toContain('enabled = false');
    enabledCheck.click();
    await tick();
    expect(enabledCheck.checked).toBe(true);
    expect($('[data-setup-toml]').textContent).toContain('enabled = true');

    const tomlPreview = $('[data-setup-toml]').textContent || '';
    expect(tomlPreview).toContain('runner = "pi"');
    expect(tomlPreview).toContain('runner_provider = "anthropic"');
    expect(tomlPreview).toContain('allowlist = ["tree-db/*"]');
    expect(tomlPreview).toContain('static_analysis_enabled = false');
    expect(tomlPreview).toContain('remove any old runner_bin');

    // Reset to live config restores enabled = false faithfully.
    await press($('[data-action="reset-setup-draft"]'));
    expect($<HTMLInputElement>('#setupEnabledCheckbox').checked).toBe(false);
    expect($('[data-setup-toml]').textContent).toContain('enabled = false');

    // Shows allow_repo_admin = true guidance when admin is disabled.
    expect(panel.textContent).toContain('allow_repo_admin = true');

    // Copy TOML and Copy verify command buttons write to clipboard and emit toasts.
    await press($('[data-action="copy-setup-toml"]'));
    expect(writeText).toHaveBeenLastCalledWith(expect.stringContaining('[auto_review]'));
    expect(ui.emitToast).toHaveBeenCalledWith('Copied [auto_review] TOML snippet', 'ok');

    await press($('[data-action="copy-verify-cmd"]'));
    expect(writeText).toHaveBeenLastCalledWith('treedb-repo-mcp doctor');
    expect(ui.emitToast).toHaveBeenCalledWith('Copied verify command', 'ok');
  });

  test('keeps SetupPanel collapsed by default when enabled=true, shows warning badge, and toggles open/closed', async () => {
    await show({
      enabled: true,
      running_manager: true,
      mode: 'shadow',
      runner: 'codex',
      allowlist: ['tree-db/*'],
      runner_readiness: sampleReadiness,
      preflight_warnings: ['org_discovery is enabled without allow_repo_admin = true'],
      config_summary: {
        timeout: '8m0s',
        poll_interval: '1m0s',
        min_severity: 'high',
        max_concurrency: 3,
        static_analysis_enabled: true,
        static_analysis_sandbox: 'bwrap',
        org_discovery: true,
        github_auth_mode: 'github_app',
        webhook_configured: true,
        mcp_profile: 'review',
      },
      items: [review('r1')],
      total: 1,
    }, { overview: { allow_repo_admin: true }, params: {} });

    const toggleBtn = $('[data-action="toggle-setup-panel"]');
    expect(toggleBtn.getAttribute('aria-expanded')).toBe('false');
    expect($('[data-preflight-warning-badge]').textContent).toBe('1');
    expect(t.root().querySelector('#reviewsSetupPanel')).toBeNull();

    // Expand panel via header button.
    await press(toggleBtn);
    expect(toggleBtn.getAttribute('aria-expanded')).toBe('true');
    const panel = $('#reviewsSetupPanel');
    expect(panel).toBeTruthy();
    expect($('[data-preflight-warnings]').textContent).toContain('org_discovery is enabled without allow_repo_admin = true');
    expect($('[data-setup-toml]').textContent).toContain('min_severity = "high"');
    expect($('[data-setup-toml]').textContent).toContain('max_concurrency = 3');
    expect($('[data-setup-toml]').textContent).toContain('static_analysis_enabled = true');
    expect($('[data-setup-toml]').textContent).toContain('static_analysis_sandbox = "bwrap"');
    expect($<HTMLSelectElement>('#setupStaticSandboxSelect').value).toBe('bwrap');

    // Unchecking static analysis explicitly emits static_analysis_enabled = false while preserving sandbox choice.
    $<HTMLInputElement>('#setupStaticAnalysisCheckbox').click();
    await tick();
    expect($('[data-setup-toml]').textContent).toContain('static_analysis_enabled = false');
    expect($('[data-setup-toml]').textContent).toContain('static_analysis_sandbox = "bwrap"');

    // Collapse again.
    await press(toggleBtn);
    expect(toggleBtn.getAttribute('aria-expanded')).toBe('false');
    expect(t.root().querySelector('#reviewsSetupPanel')).toBeNull();
  });

  test('preserves and validates runner_bin for live command runner in SetupPanel', async () => {
    await show({
      enabled: false,
      running_manager: false,
      mode: 'shadow',
      runner: 'command',
      allowlist: ['tree-db/*'],
      runner_readiness: [
        ...sampleReadiness,
        {
          runner: 'command',
          binary: '/usr/local/bin/custom-reviewer',
          binary_found: true,
          auth_ready: true,
          auth_source: 'custom',
          ready: true,
        },
      ],
      preflight_warnings: [],
      items: [],
      total: 0,
    }, { overview: { allow_repo_admin: true }, params: {} });

    const binInput = $<HTMLInputElement>('#setupRunnerBinInput');
    expect(binInput.value).toBe('/usr/local/bin/custom-reviewer');
    expect($('[data-setup-toml]').textContent).toContain('runner = "command"');
    expect($('[data-setup-toml]').textContent).toContain('runner_bin = "/usr/local/bin/custom-reviewer"');

    // Clearing runner_bin triggers validation error.
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(binInput, '');
    binInput.dispatchEvent(new Event('input', { bubbles: true }));
    await tick();
    expect($('[data-draft-issues]').textContent).toContain('runner_bin is required when runner = "command"');
  });

  test('preserves denylist, org_discovery, webhook_secret_env, custom runner_bin/args, clears optional fields, and guards concurrency', () => {
    const liveDraft: AutoReviewDraft = {
      enabled: true,
      runner: 'codex',
      runner_bin: '/opt/bin/codex-wrapper',
      has_runner_prefix_args: true,
      has_runner_args: true,
      runner_provider: '',
      runner_model: '',
      runner_effort: '',
      mode: 'shadow',
      max_followup_rounds: 1,
      min_severity: 'medium',
      max_concurrency: 64,
      static_analysis_enabled: false,
      static_analysis_sandbox: '',
      allowlist: ['tree-db/*'],
      denylist: ['tree-db/private-skip'],
      org_discovery: true,
      webhook_secret_env: 'TREEDB_GITHUB_WEBHOOK_SECRET',
    };
    const toml = buildAutoReviewTomlSnippet(liveDraft, 'codex', {
      runner: 'codex',
      runner_bin: '/opt/bin/codex-wrapper',
      runner_model: 'gpt-5.4',
      runner_effort: 'high',
      max_concurrency: 64,
      static_analysis_sandbox: 'bwrap',
    });
    expect(toml).toContain('Merge these keys into your existing [auto_review] table');
    expect(toml).toContain('denylist = ["tree-db/private-skip"]');
    expect(toml).toContain('org_discovery = true');
    expect(toml).toContain('webhook_secret_env = "TREEDB_GITHUB_WEBHOOK_SECRET"');
    expect(toml).toContain('runner_bin = "/opt/bin/codex-wrapper"');
    expect(toml).toContain('Preserve your existing runner_prefix_args');
    expect(toml).toContain('Preserve your existing runner_args');
    expect(toml).toContain('max_concurrency = 64');
    expect(toml).toContain('runner_model = ""');
    expect(toml).toContain('runner_effort = ""');
    expect(toml).toContain('static_analysis_sandbox = ""');

    // Preserves valid live max_concurrency > 32 during hydration and validation.
    const hydratedHigh = draftFromAutoReviewsResponse({
      enabled: true,
      runner: 'codex',
      config_summary: {
        timeout: '12m',
        poll_interval: '5m',
        min_severity: 'medium',
        max_concurrency: 64,
        static_analysis_enabled: false,
        static_analysis_sandbox: '',
        org_discovery: false,
        github_auth_mode: 'token',
        webhook_configured: false,
        mcp_profile: 'review',
      },
    });
    expect(hydratedHigh.max_concurrency).toBe(64);
    expect(validateAutoReviewDraft(hydratedHigh, undefined, 'codex', { max_concurrency: 64 }).some((i) => i.field === 'max_concurrency')).toBe(false);

    // Reject unsafe/out-of-range concurrency (e.g. 1e21, 33, float).
    for (const badConc of [1e21, 33, 0, 1.5, Number.NaN]) {
      const concIssues = validateAutoReviewDraft({ ...liveDraft, max_concurrency: badConc });
      expect(concIssues.some((i) => i.field === 'max_concurrency' && i.severity === 'error')).toBe(true);
    }
    const unsafeToml = buildAutoReviewTomlSnippet({ ...liveDraft, max_concurrency: 1e21 });
    expect(unsafeToml).toContain('max_concurrency = 2');
    expect(unsafeToml).not.toContain('1e+21');

    // Mismatched Pi provider does not reuse unrelated probe readiness.
    const piIssues = validateAutoReviewDraft(
      { ...liveDraft, runner: 'pi', runner_bin: '', runner_provider: 'openai-codex' },
      [{ runner: 'pi', binary: 'pi', binary_found: true, auth_ready: true, auth_source: 'env:ANTHROPIC_API_KEY', ready: true }],
      'pi',
      { runner: 'pi', runner_provider: 'anthropic' },
    );
    expect(piIssues.some((i) => i.field === 'runner' && i.severity === 'warn' && i.message.includes('differ from the live host probe'))).toBe(true);
  });

  test('SetupPanel offers command runner, resets model on runner switch, distinguishes webhook readiness, and gates Copy TOML on errors', async () => {
    await show({
      enabled: true,
      running_manager: true,
      mode: 'shadow',
      runner: 'codex',
      runner_model: 'gpt-5.4',
      allowlist: ['tree-db/*'],
      config_summary: {
        timeout: '12m',
        poll_interval: '5m',
        min_severity: 'medium',
        max_concurrency: 2,
        static_analysis_enabled: false,
        static_analysis_sandbox: '',
        org_discovery: false,
        github_auth_mode: 'pat',
        webhook_configured: true,
        webhook_ready: false,
        webhook_secret_env: 'TREEDB_WEBHOOK_SECRET',
        mcp_profile: 'review',
      },
      runner_readiness: sampleReadiness,
      preflight_warnings: [],
      items: [],
      total: 0,
    }, { overview: { allow_repo_admin: true }, params: {} });

    await press($('[data-action="toggle-setup-panel"]'));
    expect($('[data-config-summary]').textContent).toContain('webhook: configured (not live)');

    // Switch runner to command -> offered in selector, resets model, requires binary, disables Copy TOML.
    const sel = $<HTMLSelectElement>('#setupRunnerSelect');
    expect(Array.from(sel.options).some((o) => o.value === 'command')).toBe(true);
    Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value')!.set!.call(sel, 'command');
    sel.dispatchEvent(new Event('change', { bubbles: true }));
    await tick();

    expect($<HTMLInputElement>('#setupModelInput').value).toBe('');
    expect($<HTMLButtonElement>('[data-action="copy-setup-toml"]').disabled).toBe(true);
    expect($('[data-setup-toml]').textContent).toContain('webhook_secret_env = "TREEDB_WEBHOOK_SECRET"');

    // Clearing max concurrency keeps input empty instead of snapping to "0".
    const concInput = $<HTMLInputElement>('#setupConcurrencyInput');
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(concInput, '');
    concInput.dispatchEvent(new Event('input', { bubbles: true }));
    await tick();
    expect(concInput.value).toBe('');

    // Boolean presence flags emit preservation comments without exposing arg values.
    const argsNoteToml = buildAutoReviewTomlSnippet({
      enabled: true,
      runner: 'codex',
      has_runner_args: true,
      runner_provider: '',
      runner_model: '',
      runner_effort: '',
      mode: 'shadow',
      max_followup_rounds: 0,
      min_severity: 'medium',
      max_concurrency: 2,
      static_analysis_enabled: false,
      allowlist: ['tree-db/*'],
    }, 'codex');
    expect(argsNoteToml).not.toContain('runner_args =');
    expect(argsNoteToml).toContain('Preserve your existing runner_args');
  });
});
