// Top-level Reviews history view with server-backed pagination, filters, and expandable detail drawer.
import './reviews.css';
import { useEffect, useLayoutEffect, useRef, useState } from 'react';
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
  offset: number;
  limit: number;
}

let now: Frame;

function slugOf({ state }: Frame, name = state.repo): string {
  const { asked_repo, active_repo, repos_list } = state.overview || {};
  return githubSlug(name === asked_repo ? active_repo : name, [repos_list]);
}

function readFilters(frame: Frame): FilterValues {
  const params = frame.state.params || {};
  return {
    repo: frame.state.repo || '',
    q: frame.state.search || '',
    status: String(params.status || '').trim(),
    since: normalizeReviewSince(params.since),
    runner: String(params.runner || '').trim(),
    model: String(params.model || '').trim(),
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
  if (next.offset > 0) params.offset = String(next.offset);
  if (next.limit !== DEFAULT_REVIEW_LIMIT) params.limit = String(next.limit);
  return params;
}

function pathOf(frame: Frame): string {
  const f = readFilters(frame);
  return buildAutoReviewsPath({
    ...f,
    repo: slugOf(frame, f.repo),
  });
}

async function load(frame: Frame, loading: Loading<Part<AutoReviewsResponse>>): Promise<Part<AutoReviewsResponse>> {
  if (isStandalone(frame)) return { path: '', data: {}, error: '' };
  const path = pathOf(frame);
  return readPart<AutoReviewsResponse>(
    path,
    loading.shown?.data,
    async () => ({ data: await frame.api.get(path, { signal: loading.signal }) || {} }),
    formatApiErr,
  );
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
  onUpdate,
}: {
  part?: Part<AutoReviewsResponse>;
  admin: boolean;
  stale?: boolean;
  filters: FilterValues;
  onUpdate: (patch: Partial<FilterValues>, resetOffset?: boolean) => void;
}) {
  const frame = useFrame();
  const { ui } = frame;
  const { act, again, busy } = useActs();
  const [expandedId, setExpandedId] = useState('');
  const [retryingId, setRetryingId] = useState('');
  const [facetRev, setFacetRev] = useState(0);
  const [facetRollups, setFacetRollups] = useState<{ key: string; rev: number; rollups: ReviewRollup[] } | null>(null);
  const facetCacheRef = useRef<Map<string, { rev: number; rollups: ReviewRollup[] }>>(new Map());
  const apiRef = useRef(frame.api);
  apiRef.current = frame.api;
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
  const hasRunnerModelFilter = Boolean(filters.runner || filters.model);
  const facetKey = JSON.stringify([defaultSlug, filters.q.trim(), filters.since]);
  useEffect(() => {
    if (hasRunnerModelFilter) return;
    if (!data || data.rollups_available === false) return;
    const list = data.rollups?.by_runner_model;
    if (!Array.isArray(list)) return;
    const entry = { rev: facetRev, rollups: list };
    facetCacheRef.current.set(facetKey, entry);
    setFacetRollups({ key: facetKey, ...entry });
  }, [hasRunnerModelFilter, data, facetKey, facetRev]);
  useEffect(() => {
    if (!hasRunnerModelFilter) return;
    const cached = facetCacheRef.current.get(facetKey);
    if (cached && cached.rev === facetRev) {
      if (!facetRollups || facetRollups.key !== facetKey || facetRollups.rev !== cached.rev) {
        setFacetRollups({ key: facetKey, ...cached });
      }
      return;
    }
    let cancelled = false;
    const q = new URLSearchParams({ limit: '1' });
    if (defaultSlug) q.set('repo', defaultSlug);
    if (filters.q.trim()) q.set('q', filters.q.trim());
    if (filters.since && filters.since !== 'all') q.set('since', filters.since);
    Promise.resolve(apiRef.current.get(`/api/auto-reviews?${q}`))
      .then((res) => {
        if (cancelled) return;
        if (res?.rollups_available === false) return;
        const list = res?.rollups?.by_runner_model;
        if (!Array.isArray(list)) return;
        const entry = { rev: facetRev, rollups: list };
        facetCacheRef.current.set(facetKey, entry);
        setFacetRollups({ key: facetKey, ...entry });
      })
      .catch(() => {});
    return () => { cancelled = true; };
  }, [hasRunnerModelFilter, defaultSlug, filters.q, filters.since, facetKey, facetRev]);
  const cachedFacet = facetCacheRef.current.get(facetKey)?.rollups
    || (facetRollups?.key === facetKey ? facetRollups.rollups : undefined);
  const runnerOptionSource = hasRunnerModelFilter
    ? (cachedFacet || (data?.rollups_available !== false ? data?.rollups?.by_runner_model : undefined))
    : (data?.rollups_available !== false ? data?.rollups?.by_runner_model : cachedFacet);
  const runnerOptions = reviewRunnerModelOptions(runnerOptionSource, {
    runner: filters.runner,
    model: filters.model,
  });
  const selectedRunnerModel = reviewRunnerModelKey(filters.runner, filters.model);
  const hasActiveFilter = Boolean(filters.repo || filters.status || filters.q || filters.runner || filters.model || filters.since !== 'all');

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
            onClick={() => {
              setFacetRev((n) => n + 1);
              void again();
            }}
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
            const { runner, model } = parseRunnerModelKey(ev.target.value);
            onUpdate({ runner, model }, true);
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
            onClick={() => onUpdate({ repo: '', q: '', status: '', since: 'all', runner: '', model: '' }, true)}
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
                  onUpdate({ offset }, false);
                }}
                onLimit={(limit) => {
                  setExpandedId('');
                  onUpdate({ limit, offset: 0 }, false);
                }}
              />
            </>
          );
        }}
      </Body>
    </section>
  );
}

function ReviewsPage({ loaded }: PageProps<Part<AutoReviewsResponse>>) {
  const frame = useFrame();
  const acts = useNewActs(async () => { await page.refresh(now); });
  if (isStandalone(frame)) return <Standalone />;
  const filters = readFilters(frame);
  const admin = adminAllowed(frame.state, null);

  const onUpdate = (patch: Partial<FilterValues>, resetOffset = true) => {
    const next: FilterValues = {
      ...filters,
      ...patch,
      ...(resetOffset ? { offset: 0 } : {}),
    };
    frame.ui.navigate('reviews', {
      repo: next.repo,
      search: next.q,
      params: buildFilterParams(next),
    });
  };

  return (
    <div className="reviews-view" data-view="reviews" onKeyDown={onlyOnce}>
      <ActsProvider value={acts}>
        <ReviewsContent part={loaded?.data} admin={admin} stale={Boolean(loaded && loaded.key !== pathOf(frame))} filters={filters} onUpdate={onUpdate} />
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
