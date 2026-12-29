// Top-level Reviews history view with server-backed pagination, filters, and expandable detail drawer.
import './reviews.css';
import { useLayoutEffect, useRef, useState } from 'react';
import { ADMIN_DISABLED_TIP, adminAllowed, formatApiErr, githubSlug, isStandalone } from '../rules/repos-rules';
import {
  type AutoReviewsResponse,
  buildAutoReviewsPath,
  DEFAULT_REVIEW_LIMIT,
  describeAutoReviewRunResult,
  normalizeReviewLimit,
  normalizeReviewOffset,
  normalizeReviewSince,
  parseRunnerModelKey,
  REVIEW_STATUSES,
  REVIEW_TIME_WINDOWS,
  type ReviewItem,
  type ReviewRollup,
  reviewPagination,
  reviewRunnerModelKey,
  reviewRunnerModelOptions,
} from '../rules/review-rules';
import { ActsProvider, onlyOnce, useActs, useNewActs } from '../shared/act';
import { definePage, type Frame, type Loading, type PageProps, useFrame } from '../shared/page';
import { EmptyState, TextFilter } from '../shared/parts';
import { Body, type Part, readPart } from '../shared/tabs';
import { Feedback, type Said, SlideForm } from './repos/forms';
import { ReviewPager, ReviewRollups, ReviewSetup, ReviewsTable } from './reviews/components';

interface FilterValues {
  repo: string;
  q: string;
  status: string;
  since: string;
  runner: string;
  model: string;
  emptyModel: boolean;
  offset: number;
  limit: number;
}

let now: Frame;

function slugOf({ state }: Frame, name = state.repo): string {
  const { asked_repo, active_repo, repos_list } = state.overview || {};
  return githubSlug(name === asked_repo ? active_repo : name, [repos_list]);
}

function readFilters(state: Frame['state']): FilterValues {
  const params = state.params || {};
  const model = String(params.model || '').trim();
  const rawEmpty = String(params.empty_model || '').trim().toLowerCase();
  const emptyModel = !model && (rawEmpty === '1' || rawEmpty === 'true');
  return {
    repo: state.repo || '',
    q: state.search || '',
    status: String(params.status || '').trim(),
    since: normalizeReviewSince(params.since),
    runner: String(params.runner || '').trim(),
    model,
    emptyModel,
    offset: normalizeReviewOffset(params.offset),
    limit: normalizeReviewLimit(params.limit),
  };
}

function buildFilterParams(next: FilterValues): Record<string, string> {
  const params: Record<string, string> = {};
  if (next.status) params.status = next.status;
  if (next.since && next.since !== 'all') params.since = next.since;
  if (next.runner) params.runner = next.runner;
  if (next.model) params.model = next.model;
  else if (next.emptyModel) params.empty_model = '1';
  if (next.offset > 0) params.offset = String(next.offset);
  if (next.limit !== DEFAULT_REVIEW_LIMIT) params.limit = String(next.limit);
  return params;
}

function sameFilters(a: FilterValues, b: FilterValues): boolean {
  return a.repo === b.repo
    && a.q === b.q
    && a.status === b.status
    && a.since === b.since
    && a.runner === b.runner
    && a.model === b.model
    && a.emptyModel === b.emptyModel
    && a.offset === b.offset
    && a.limit === b.limit;
}

function pathOf(frame: Frame): string {
  const f = readFilters(frame.state);
  return buildAutoReviewsPath({
    ...f,
    repo: slugOf(frame, f.repo),
  });
}

const FACET_CACHE_TTL_MS = 60_000;

type ReviewsPart = Part<AutoReviewsResponse> & {
  facetKey?: string;
  facetRollups?: ReviewRollup[];
  facetFetchedAt?: number;
};

function facetKeyOf(repoSlug: string, q: string, since: string): string {
  return JSON.stringify([repoSlug, q.trim(), since]);
}

function facetPathOf(repoSlug: string, q: string, since: string): string {
  const sp = new URLSearchParams({ rollups_only: 'true' });
  if (repoSlug) sp.set('repo', repoSlug);
  if (q.trim()) sp.set('q', q.trim());
  if (since && since !== 'all') sp.set('since', since);
  return `/api/auto-reviews?${sp}`;
}

async function load(frame: Frame, loading: Loading<ReviewsPart>): Promise<ReviewsPart> {
  if (isStandalone(frame)) return { path: '', data: {}, error: '' };
  const f = readFilters(frame.state);
  const repoSlug = slugOf(frame, f.repo);
  const path = buildAutoReviewsPath({ ...f, repo: repoSlug });
  const facetKey = facetKeyOf(repoSlug, f.q, f.since);
  const prevFacet = loading.shown?.data?.facetKey === facetKey ? loading.shown.data.facetRollups : undefined;
  const prevFacetAt = loading.shown?.data?.facetKey === facetKey ? (loading.shown.data.facetFetchedAt || 0) : 0;
  const fetchMain = () => readPart<AutoReviewsResponse>(
    path,
    loading.shown?.data,
    async () => ({ data: await frame.api.get(path, { signal: loading.signal }) || {} }),
    formatApiErr,
  );
  // Seed runner/model options from the main response when no runner/model filter is active;
  // otherwise reuse same-scope options for a bounded TTL and refresh off the critical path.
  if (!f.runner && !f.model && !f.emptyModel) {
    const part = await fetchMain();
    const fresh = part.error || part.data?.rollups_available === false
      ? undefined
      : part.data?.rollups?.by_runner_model;
    const hasFresh = Array.isArray(fresh);
    return {
      ...part,
      facetKey,
      facetRollups: hasFresh ? fresh : prevFacet,
      facetFetchedAt: hasFresh ? Date.now() : prevFacetAt,
    };
  }
  const facetIsFresh = Boolean(prevFacet && prevFacetAt > 0 && Date.now() - prevFacetAt < FACET_CACHE_TTL_MS);
  if (facetIsFresh) {
    const part = await fetchMain();
    return {
      ...part,
      facetKey,
      facetRollups: prevFacet,
      facetFetchedAt: prevFacetAt,
    };
  }
  // Attach .catch() immediately so a fast failure or abort never produces an unhandled rejection.
  const facetPromise = Promise.resolve(frame.api.get(facetPathOf(repoSlug, f.q, f.since), { signal: loading.signal }))
    .catch(() => null);
  const part = await fetchMain();
  const initial: ReviewsPart = {
    ...part,
    facetKey,
    facetRollups: prevFacet,
    facetFetchedAt: prevFacetAt,
  };
  if (!loading.signal?.aborted) {
    // Update the dropdown after load() returns without holding open the shell refresh cycle.
    // Deferring via queueMicrotask ensures a pre-resolved facet never gets overwritten by load()'s return.
    void facetPromise.then((res) => {
      if (loading.signal?.aborted) return;
      if (!res || res.rollups_available === false || !Array.isArray(res.rollups?.by_runner_model)) return;
      const updated: ReviewsPart = {
        ...part,
        facetKey,
        facetRollups: res.rollups.by_runner_model,
        facetFetchedAt: Date.now(),
      };
      queueMicrotask(() => {
        if (!loading.signal?.aborted) loading.show(updated);
      });
    });
  }
  return initial;
}

function Standalone() {
  const { ui } = useFrame();
  useLayoutEffect(() => { ui.setSearchSummary(0, null); });
  return (
    <section className="panel-card repos-standalone-notice" id="reviewsPage">
      <div className="panel-head">
        <h2 className="panel-title">Reviews</h2>
        <span className="badge">memory-serve</span>
      </div>
      <p className="muted">
        Auto Reviews history is disabled in standalone memory-serve mode. Switch to multi-repo daemon mode to view and manage PR reviews.
      </p>
    </section>
  );
}

function ReviewsContent({
  part,
  admin,
  stale = false,
  filters,
  renderedFilters,
  onUpdate,
}: {
  part?: ReviewsPart;
  admin: boolean;
  stale?: boolean;
  filters: FilterValues;
  renderedFilters: FilterValues;
  onUpdate: (patch: Partial<FilterValues>, resetOffset?: boolean, expected?: FilterValues) => void;
}) {
  const frame = useFrame();
  const { ui } = frame;
  const { act, again, busy } = useActs();
  const [expandedId, setExpandedId] = useState('');
  const [retryingId, setRetryingId] = useState('');
  const [open, setOpen] = useState(false);
  const [said, setSaid] = useState<Said | null>(null);
  const target = useRef<HTMLInputElement>(null);
  const number = useRef<HTMLInputElement>(null);
  const defaultSlug = slugOf(frame, filters.repo);
  const offeredSlug = useRef(defaultSlug);
  const offeredFilterRepo = useRef(filters.repo);
  const sending = busy.has('review');
  const retryInFlight = busy.has('review-retry');

  const syncTargetRepo = () => {
    if (sending || !target.current || document.activeElement === target.current) return;
    const sameFilter = offeredFilterRepo.current === filters.repo;
    const hasPR = Boolean(number.current?.value.trim());
    // Preserve manually typed repositories and populated drafts when switching repo filters,
    // while still allowing late alias resolution for the same filter.
    if (!sameFilter && hasPR) return;
    if (target.current.value === offeredSlug.current) {
      target.current.value = defaultSlug;
      offeredSlug.current = defaultSlug;
      offeredFilterRepo.current = filters.repo;
    }
  };

  useLayoutEffect(syncTargetRepo, [defaultSlug, filters.repo, sending]);

  useLayoutEffect(() => {
    if (!retryInFlight && retryingId) setRetryingId('');
  }, [retryInFlight, retryingId]);

  const data = part?.data || undefined;
  const items = data?.items || [];
  const pager = data ? reviewPagination(data, filters.offset, filters.limit) : null;
  const facetKey = facetKeyOf(defaultSlug, filters.q, filters.since);
  const runnerOptionSource = part?.facetKey === facetKey && Array.isArray(part.facetRollups)
    ? part.facetRollups
    : (data?.rollups_available !== false ? data?.rollups?.by_runner_model : undefined);
  const runnerOptions = reviewRunnerModelOptions(runnerOptionSource, {
    runner: filters.runner,
    model: filters.model,
    emptyModel: filters.emptyModel,
  });
  const selectedRunnerModel = reviewRunnerModelKey(filters.runner, filters.model, filters.emptyModel);
  const hasActiveFilter = Boolean(filters.repo || filters.status || filters.q || filters.runner || filters.model || filters.emptyModel || filters.since !== 'all');

  useLayoutEffect(() => {
    if (pager) ui.setSearchSummary(items.length, pager.total, 'reviews');
    else if (part && !part.data) ui.setSearchSummary(0, null);
  });

  const runManual = (text: (field: string) => string, form: HTMLFormElement, unchanged: () => boolean) => {
    const [repo, mode, pr] = [text('reviewsTriggerRepo'), text('reviewsTriggerMode'), Number(text('reviewsTriggerPR'))];
    if (!repo || !Number.isInteger(pr) || pr <= 0) {
      return setSaid({ tone: 'danger', text: 'Enter a valid owner/repo and positive PR number.' });
    }
    void act({
      about: 'review',
      path: '/api/auto-reviews/run',
      body: { repo, pr, ...(mode && { mode }) },
      failed: formatApiErr,
      after: (answer) => {
        const out = describeAutoReviewRunResult(answer, repo, pr, mode, false);
        setSaid({ tone: out.tone, text: out.text });
        ui.emitToast(out.text, out.tone);
        if (out.resetForm && unchanged()) {
          form.reset();
          if (target.current) {
            target.current.value = defaultSlug;
            offeredSlug.current = defaultSlug;
            offeredFilterRepo.current = filters.repo;
          }
        }
      },
      onError: (reason) => setSaid({ tone: 'danger', text: reason }),
    });
  };

  const retryReview = (review: ReviewItem) => {
    if (!admin || retryInFlight || retryingId || !review.repo || !Number.isInteger(review.pr_number) || review.pr_number <= 0) return;
    if (typeof window !== 'undefined' && typeof window.confirm === 'function') {
      const ok = window.confirm(
        `Force retry ${review.repo}#${review.pr_number}?\n\nThis targets the current PR head (not necessarily the displayed SHA) and may post a GitHub comment or review if comment mode is active.`,
      );
      if (!ok) return;
    }
    setRetryingId(review.id);
    void act({
      about: 'review-retry',
      path: '/api/auto-reviews/run',
      body: { repo: review.repo, pr: review.pr_number, force: true },
      failed: formatApiErr,
      after: (answer) => {
        const out = describeAutoReviewRunResult(answer, review.repo, review.pr_number, '', true);
        setSaid({ tone: out.tone, text: out.text });
        ui.emitToast(out.text, out.tone);
      },
      onError: (reason) => {
        setRetryingId('');
        setSaid({ tone: 'danger', text: reason });
      },
    });
  };

  return (
    <section className="panel-card" id="reviewsPage">
      <div className="panel-head">
        <div className="repos-head-left">
          <h2 className="panel-title">Reviews</h2>
          {pager && <span className="badge tabular">{pager.label}</span>}
        </div>
        <div className="form-row">
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            data-action="refresh-reviews"
            onClick={() => void again()}
          >
            Refresh
          </button>
          <button
            type="button"
            className="btn btn-primary btn-sm"
            data-action="toggle-trigger-review"
            disabled={!admin}
            title={admin ? 'Trigger a manual PR auto-review' : ADMIN_DISABLED_TIP}
            onClick={() => setOpen((prev) => !prev)}
          >
            Trigger Manual Review
          </button>
        </div>
      </div>

      {data && (
        <ReviewSetup
          data={data}
          activeStatus={filters.status}
          onStatus={(status) => onUpdate({ status }, true)}
        />
      )}

      <div className="reviews-filter-bar" role="search" aria-label="Filter review history">
        <TextFilter
          id="reviewsSearchInput"
          type="search"
          className="reviews-search-input"
          aria-label="Search reviews"
          placeholder="Search PR #, title, repo, SHA, error, summary…"
          value={filters.q}
          onDone={(q) => onUpdate({ q }, true)}
        />
        <TextFilter
          id="reviewsRepoFilter"
          className="repos-review-repo-input"
          aria-label="Filter reviews by repository"
          placeholder="owner/repo"
          value={filters.repo}
          onDone={(repo) => onUpdate({ repo }, true)}
        />
        <select
          id="reviewsStatusFilter"
          aria-label="Filter reviews by status"
          value={filters.status}
          onChange={(ev) => onUpdate({ status: ev.target.value }, true)}
        >
          <option value="">All statuses</option>
          {REVIEW_STATUSES.map((status) => (
            <option key={status} value={status}>{status}</option>
          ))}
        </select>
        <select
          id="reviewsRunnerFilter"
          aria-label="Filter reviews by runner and model"
          value={selectedRunnerModel}
          onChange={(ev) => {
            const { runner, model, emptyModel } = parseRunnerModelKey(ev.target.value);
            onUpdate({ runner, model, emptyModel }, true);
          }}
        >
          <option value="">All runners / models</option>
          {runnerOptions.map((opt) => (
            <option key={opt.value} value={opt.value}>{opt.label}</option>
          ))}
        </select>
        <select
          id="reviewsSinceFilter"
          aria-label="Filter reviews by time window"
          value={filters.since}
          onChange={(ev) => onUpdate({ since: ev.target.value }, true)}
        >
          {REVIEW_TIME_WINDOWS.map((win) => (
            <option key={win.value} value={win.value}>{win.label}</option>
          ))}
        </select>
        {hasActiveFilter && (
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            data-action="clear-review-filters"
            onClick={() => onUpdate({ repo: '', q: '', status: '', since: 'all', runner: '', model: '', emptyModel: false }, true)}
          >
            Clear filters
          </button>
        )}
      </div>

      <SlideForm
        id="reviewsTriggerForm"
        about="review"
        open={open}
        admin={admin}
        submit="Run Review"
        close="Close"
        onClose={() => setOpen(false)}
        onSend={runManual}
        below={<Feedback id="reviewsTriggerMsg" said={said} />}
      >
        <span className="badge badge-info">Manual Review</span>
        <input ref={target} id="reviewsTriggerRepo" type="text" placeholder="owner/repo" defaultValue={defaultSlug} onBlur={syncTargetRepo} required />
        <input ref={number} id="reviewsTriggerPR" type="number" min="1" placeholder="PR #" onInput={syncTargetRepo} required />
        <select id="reviewsTriggerMode" aria-label="Review mode">
          <option value="">Default mode</option>
          {['shadow', 'comment', 'dry_run'].map((mode) => <option key={mode} value={mode}>{mode}</option>)}
        </select>
      </SlideForm>
      {!open && <Feedback id="reviewsActionMsg" said={said} />}

      {Boolean(part?.data) && part?.error && (
        <div className="repos-inline-error" role="alert">
          <span>{part.error}</span>
          <button type="button" className="btn btn-ghost btn-sm" onClick={() => void again()}>Retry</button>
        </div>
      )}

      <ReviewRollups rollups={data?.rollups?.by_runner_model || []} />

      <Body part={part} active retry={() => void again()}>
        {(loaded) => {
          const rows = loaded.items || [];
          const p = reviewPagination(loaded, filters.offset, filters.limit);
          return (
            <>
              {rows.length === 0 && !hasActiveFilter && (
                <EmptyState title="No auto-review runs recorded yet">
                  Trigger a manual review or enable [auto_review] in repos.toml to review allowlisted PRs automatically.
                </EmptyState>
              )}
              {rows.length === 0 && hasActiveFilter && (
                <EmptyState title="No review runs match your filter">
                  Adjust the search, repository, runner/model, time window, or status filter to view other runs.
                </EmptyState>
              )}
              {rows.length > 0 && (
                <ReviewsTable
                  reviews={rows}
                  admin={admin}
                  expandable
                  expandedId={expandedId}
                  onToggleExpand={(id) => setExpandedId((prev) => (prev === id ? '' : id))}
                  onRetry={retryReview}
                  retryingId={retryingId}
                  retryBusy={retryInFlight || Boolean(retryingId) || stale}
                />
              )}
              <ReviewPager
                offset={p.offset}
                limit={p.limit}
                total={p.total}
                label={p.label}
                hasMore={p.hasMore}
                disabled={stale}
                onPage={(offset) => {
                  setExpandedId('');
                  onUpdate({ offset }, false, renderedFilters);
                }}
                onLimit={(limit) => {
                  setExpandedId('');
                  onUpdate({ limit, offset: 0 }, false, renderedFilters);
                }}
              />
            </>
          );
        }}
      </Body>
    </section>
  );
}

function ReviewsPage({ loaded }: PageProps<ReviewsPart>) {
  const frame = useFrame();
  const acts = useNewActs(async () => { await page.refresh(now); });
  if (isStandalone(frame)) return <Standalone />;
  const filters = readFilters(frame.state);
  const renderedFilters = loaded ? readFilters(loaded.frame.state) : filters;
  const admin = adminAllowed(frame.state, null);

  const onUpdate = (patch: Partial<FilterValues>, resetOffset = true, expected?: FilterValues) => {
    frame.ui.patchRoute('reviews', (cur) => {
      const live = readFilters(cur);
      if (expected && !sameFilters(live, expected)) return null;
      const next: FilterValues = {
        ...live,
        ...patch,
        ...(resetOffset ? { offset: 0 } : {}),
      };
      return {
        repo: next.repo,
        search: next.q,
        params: buildFilterParams(next),
      };
    });
  };

  return (
    <div className="reviews-view" data-view="reviews" onKeyDown={onlyOnce}>
      <ActsProvider value={acts}>
        <ReviewsContent
          part={loaded?.data}
          admin={admin}
          stale={Boolean(loaded && loaded.key !== pathOf(frame))}
          filters={filters}
          renderedFilters={renderedFilters}
          onUpdate={onUpdate}
        />
      </ActsProvider>
    </div>
  );
}

const page = definePage<Part<AutoReviewsResponse>>({
  id: 'reviews',
  title: 'Reviews',
  searchPlaceholder: 'Filter reviews by PR #, title, repo, SHA, error, or summary…',
  Page: ReviewsPage,
  keyOf: pathOf,
  load,
  searches: () => true,
});

export default {
  ...page,
  mount(frame: Frame) {
    now = frame;
    page.mount(frame);
  },
  refresh(frame: Frame, signal?: AbortSignal) {
    now = frame;
    return page.refresh(frame, signal);
  },
  onSearch(frame: Frame) {
    now = frame;
    page.onSearch(frame);
  },
  onOverview(frame: Frame, signal?: AbortSignal) {
    const same = pathOf(now) === pathOf(frame);
    now = frame;
    return same ? page.onOverview(frame) : page.refresh(frame, signal);
  },
};
