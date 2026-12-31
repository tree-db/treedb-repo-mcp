// Top-level Reviews history view with server-backed pagination, filters, and expandable detail drawer.
import './reviews.css';
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { ADMIN_DISABLED_TIP, adminAllowed, formatApiErr, githubSlug, isStandalone } from '../rules/repos-rules';
import {
  type AutoReviewsResponse,
  buildAutoReviewsPath,
  buildCheckHeadPath,
  type CheckHeadResponse,
  DEFAULT_REVIEW_LIMIT,
  describeAutoReviewRunResult,
  extractQueueCounts,
  formatQueueMatchSummary,
  isDeferredQueueItem,
  isMoveTopConflict,
  normalizeReviewLimit,
  normalizeReviewOffset,
  normalizeReviewSince,
  parsePRSearchQuery,
  parseRunnerModelKey,
  type QueueItem,
  type QueueSnapshotResponse,
  resolveReviewSearchFilter,
  REVIEW_STATUSES,
  REVIEW_TIME_WINDOWS,
  type ReviewItem,
  type ReviewPriority,
  type ReviewRollup,
  reviewPagination,
  reviewRunnerModelKey,
  reviewRunnerModelOptions,
} from '../rules/review-rules';
import { ActsProvider, onlyOnce, useActs, useHere, useNewActs } from '../shared/act';
import { definePage, type Frame, type Loading, type PageProps, useFrame } from '../shared/page';
import { EmptyState, TextFilter } from '../shared/parts';
import { Body, type Part, readPart } from '../shared/tabs';
import { Feedback, type Said, SlideForm } from './repos/forms';
import {
  CheckHeadControl,
  type CheckHeadEntry,
  checkHeadKey,
  ReviewPager,
  ReviewRollups,
  ReviewSetup,
  ReviewsTable,
} from './reviews/components';
import { ActiveQueuePanel } from './reviews/queue';
import { SetupPanel } from './reviews/setup_panel';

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
let reviewsFetchEpoch = 0;

type ReviewsPart = Part<AutoReviewsResponse> & {
  facetKey?: string;
  facetRollups?: ReviewRollup[];
  facetFetchedAt?: number;
  fetchedEpoch?: number;
};

function facetKeyOf(repoSlug: string, q: string, since: string): string {
  const resolved = resolveReviewSearchFilter(repoSlug, q);
  return JSON.stringify([resolved.repo, resolved.pr || 0, resolved.q, since]);
}

function facetPathOf(repoSlug: string, q: string, since: string): string {
  const sp = new URLSearchParams({ rollups_only: 'true' });
  const resolved = resolveReviewSearchFilter(repoSlug, q);
  if (resolved.repo) sp.set('repo', resolved.repo);
  if (typeof resolved.pr === 'number' && resolved.pr > 0) sp.set('pr', String(resolved.pr));
  if (resolved.q) sp.set('q', resolved.q);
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
  const fetchMain = async () => {
    const part = await readPart<AutoReviewsResponse>(
      path,
      loading.shown?.data,
      async () => ({ data: await frame.api.get(path, { signal: loading.signal }) || {} }),
      formatApiErr,
    );
    return { ...part, fetchedEpoch: ++reviewsFetchEpoch };
  };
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

const QUEUE_POLL_MS = 5_000;

interface SubmittedQueueRef {
  id: string;
  repo: string;
  pr: number;
  position: number;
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
  const here = useHere();
  const [expandedId, setExpandedId] = useState('');
  const [retryingId, setRetryingId] = useState('');
  const [open, setOpen] = useState(false);
  const [setupOpenOverride, setSetupOpenOverride] = useState<boolean | null>(null);
  const [said, setSaid] = useState<Said | null>(null);
  const [lastSubmittedQueue, setLastSubmittedQueue] = useState<SubmittedQueueRef | null>(null);
  const [queueOpen, setQueueOpen] = useState(false);
  const [queueSnapshot, setQueueSnapshot] = useState<QueueSnapshotResponse | null>(null);
  const [queueSnapshotEpoch, setQueueSnapshotEpoch] = useState(0);
  const [queueLoading, setQueueLoading] = useState(false);
  const [queueError, setQueueError] = useState('');
  const [queueBusyId, setQueueBusyId] = useState('');
  const [autoRefreshOverride, setAutoRefreshOverride] = useState<boolean | null>(null);
  const [checkHeadByKey, setCheckHeadByKey] = useState<Record<string, CheckHeadEntry>>({});
  const queueBusyRef = useRef('');
  const queueReqSeq = useRef(0);
  const queueInFlightRef = useRef(false);
  const queueAbortRef = useRef<AbortController | null>(null);
  const lastPRQueueFetchRef = useRef('');
  const checkHeadAbortRef = useRef<Map<string, AbortController>>(new Map());
  const checkHeadSeqRef = useRef<Map<string, number>>(new Map());
  const target = useRef<HTMLInputElement>(null);
  const number = useRef<HTMLInputElement>(null);
  const defaultSlug = slugOf(frame, filters.repo);
  const offeredSlug = useRef(defaultSlug);
  const offeredFilterRepo = useRef(filters.repo);
  const sending = busy.has('review');
  const retryInFlight = busy.has('review-retry');

  const fetchQueue = useCallback(async (opts?: { background?: boolean }) => {
    if (opts?.background && queueInFlightRef.current) return;
    if (!opts?.background && queueAbortRef.current) {
      queueAbortRef.current.abort();
    }
    const ctrl = typeof AbortController !== 'undefined' ? new AbortController() : null;
    queueAbortRef.current = ctrl;
    queueInFlightRef.current = true;
    const seq = ++queueReqSeq.current;
    setQueueLoading(true);
    try {
      const res = ctrl
        ? await frame.api.get('/api/auto-reviews/queue', { signal: ctrl.signal })
        : await frame.api.get('/api/auto-reviews/queue');
      if (!here.current || seq !== queueReqSeq.current) return;
      setQueueSnapshot((res || {}) as QueueSnapshotResponse);
      setQueueSnapshotEpoch(++reviewsFetchEpoch);
      setQueueError('');
    } catch (err) {
      if (!here.current || seq !== queueReqSeq.current) return;
      if (ctrl?.signal.aborted) return;
      setQueueError(formatApiErr(err as Error));
    } finally {
      if (seq === queueReqSeq.current) {
        queueInFlightRef.current = false;
        if (queueAbortRef.current === ctrl) queueAbortRef.current = null;
        if (here.current) setQueueLoading(false);
      }
    }
  }, [frame.api, here]);

  useEffect(() => () => {
    queueAbortRef.current?.abort();
    for (const ctrl of checkHeadAbortRef.current.values()) ctrl.abort();
    checkHeadAbortRef.current.clear();
  }, []);

  const queueMutate = useCallback(async (
    busyKey: string,
    path: string,
    body: object,
    successText: string,
    onSuccess?: () => void,
  ) => {
    if (queueBusyRef.current) return;
    queueBusyRef.current = busyKey;
    setQueueBusyId(busyKey);
    try {
      await frame.api.post(path, body);
      if (!here.current) return;
      onSuccess?.();
      ui.emitToast(successText, 'ok');
      await Promise.all([fetchQueue(), again()]);
    } catch (err) {
      if (!here.current) return;
      const reason = formatApiErr(err as Error);
      ui.emitToast(reason, 'danger');
      await fetchQueue();
    } finally {
      if (here.current) {
        queueBusyRef.current = '';
        setQueueBusyId('');
      }
    }
  }, [again, fetchQueue, frame.api, here, ui]);

  const moveToTop = useCallback((item: { id: string; repo?: string; pr_number?: number; pr?: number }, clearSubmitted = false) => {
    const prNum = item.pr_number ?? item.pr;
    const label = item.repo && prNum ? `${item.repo}#${prNum}` : item.id;
    void queueMutate(
      item.id,
      '/api/auto-reviews/queue/move-top',
      { id: item.id },
      `Moved ${label} to top of queue.`,
      clearSubmitted ? () => setLastSubmittedQueue(null) : undefined,
    );
  }, [queueMutate]);

  const changePriority = useCallback((item: QueueItem, priority: ReviewPriority) => {
    void queueMutate(
      item.id,
      '/api/auto-reviews/queue/priority',
      { id: item.id, priority },
      `Updated priority for ${item.repo}#${item.pr_number} to ${priority}.`,
    );
  }, [queueMutate]);

  const cancelQueueItem = useCallback((item: QueueItem) => {
    void queueMutate(
      item.id,
      '/api/auto-reviews/queue/cancel',
      { id: item.id },
      `Cancelled queued review for ${item.repo}#${item.pr_number}.`,
    );
  }, [queueMutate]);

  const pauseQueue = useCallback(() => {
    void queueMutate('__pause__', '/api/auto-reviews/queue/pause', {}, 'Queue paused.');
  }, [queueMutate]);

  const resumeQueue = useCallback(() => {
    void queueMutate('__resume__', '/api/auto-reviews/queue/resume', {}, 'Queue resumed.');
  }, [queueMutate]);

  const checkHead = useCallback(async (repo: string, pr: number) => {
    const key = checkHeadKey(repo, pr);
    checkHeadAbortRef.current.get(key)?.abort();
    const ctrl = typeof AbortController !== 'undefined' ? new AbortController() : null;
    if (ctrl) checkHeadAbortRef.current.set(key, ctrl);
    const seq = (checkHeadSeqRef.current.get(key) || 0) + 1;
    checkHeadSeqRef.current.set(key, seq);
    setCheckHeadByKey((prev) => ({
      ...prev,
      [key]: { ...prev[key], loading: true, error: '' },
    }));
    try {
      const path = buildCheckHeadPath(repo, pr);
      const res = ctrl
        ? await frame.api.get(path, { signal: ctrl.signal })
        : await frame.api.get(path);
      if (!here.current || checkHeadSeqRef.current.get(key) !== seq) return;
      setCheckHeadByKey((prev) => ({
        ...prev,
        [key]: { loading: false, error: '', result: res as CheckHeadResponse },
      }));
    } catch (err) {
      if (!here.current || checkHeadSeqRef.current.get(key) !== seq) return;
      if (ctrl?.signal.aborted) return;
      setCheckHeadByKey((prev) => ({
        ...prev,
        [key]: { loading: false, error: formatApiErr(err as Error) },
      }));
    } finally {
      if (ctrl && checkHeadAbortRef.current.get(key) === ctrl) {
        checkHeadAbortRef.current.delete(key);
      }
    }
  }, [frame.api, here]);

  const queueHead = useCallback(async (repo: string, pr: number, moveTopAfter: boolean, force = false) => {
    const key = checkHeadKey(repo, pr);
    if (!admin || queueBusyRef.current) return;
    queueBusyRef.current = key;
    setQueueBusyId(key);
    try {
      const body = force ? { repo, pr, force: true } : { repo, pr };
      const answer = await frame.api.post('/api/auto-reviews/run', body);
      if (!here.current) return;
      const statusLow = String(answer?.status || '').trim().toLowerCase();
      const queueId = String(answer?.id || answer?.queue_id || '').trim();
      if (moveTopAfter && queueId && (statusLow === 'queued' || statusLow === 'already_queued') && !isDeferredQueueItem(answer)) {
        try {
          await frame.api.post('/api/auto-reviews/queue/move-top', { id: queueId });
          if (!here.current) return;
          const msg = `Queued ${repo}#${pr} and moved to top of queue.`;
          setSaid({ tone: 'ok', text: msg });
          ui.emitToast(msg, 'ok');
        } catch (moveErr) {
          if (!here.current) return;
          if (isMoveTopConflict(moveErr)) {
            const msg = 'Queued and already started running';
            setSaid({ tone: 'ok', text: msg });
            ui.emitToast(msg, 'ok');
          } else {
            const reason = formatApiErr(moveErr as Error);
            setSaid({ tone: 'danger', text: reason });
            ui.emitToast(reason, 'danger');
          }
        }
      } else {
        const out = describeAutoReviewRunResult(answer, repo, pr, '', false);
        setSaid({ tone: out.tone, text: out.text });
        ui.emitToast(out.text, out.tone);
      }
      await Promise.all([fetchQueue(), again(), checkHead(repo, pr)]);
    } catch (err) {
      if (!here.current) return;
      const reason = formatApiErr(err as Error);
      setSaid({ tone: 'danger', text: reason });
      ui.emitToast(reason, 'danger');
    } finally {
      if (here.current) {
        queueBusyRef.current = '';
        setQueueBusyId('');
      }
    }
  }, [admin, again, checkHead, fetchQueue, frame.api, here, ui]);

  const toggleQueuePanel = useCallback(() => {
    setQueueOpen((prev) => {
      const next = !prev;
      if (next) void fetchQueue();
      return next;
    });
  }, [fetchQueue]);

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
  const setupOpen = setupOpenOverride ?? (data?.enabled === false);
  const preflightWarningCount = Array.isArray(data?.preflight_warnings) ? data!.preflight_warnings!.length : 0;
  const pager = data ? reviewPagination(data, filters.offset, filters.limit) : null;
  const qCounts = extractQueueCounts(data);
  const hasQueueActivity = qCounts.total > 0
    || (data?.counts?.running || 0) > 0
    || (queueSnapshot?.running?.length || 0) > 0
    || (queueSnapshot?.queued?.length || 0) > 0;
  const autoRefresh = autoRefreshOverride ?? hasQueueActivity;
  const prQuery = parsePRSearchQuery(filters.q);
  const selectedRepo = defaultSlug.trim().toLowerCase();
  const queryRepo = prQuery?.repo?.trim().toLowerCase() || '';
  const prRepoConflict = Boolean(selectedRepo && queryRepo && selectedRepo !== queryRepo);
  const prScopeRepo = queryRepo || selectedRepo;
  const matchesPRScope = (item: { repo?: string; pr_number?: number }) => (
    !prRepoConflict
    && Boolean(prQuery)
    && item.pr_number === prQuery!.pr
    && (!prScopeRepo || String(item.repo || '').trim().toLowerCase() === prScopeRepo)
  );
  const hasServerQueueMatches = Array.isArray(data?.queue_matches);
  const serverQueueMatches = hasServerQueueMatches ? (data?.queue_matches || []).filter(matchesPRScope) : [];
  const hasLiveRunning = Array.isArray(queueSnapshot?.running);
  const hasLiveQueued = Array.isArray(queueSnapshot?.queued);
  const liveSnapshotTruncated = Boolean(queueSnapshot?.counts?.deferred_truncated);
  const partEpoch = part?.fetchedEpoch || 0;
  const snapshotIsFresh = queueSnapshotEpoch >= partEpoch && queueSnapshotEpoch > 0;
  const runningPRMatch = prQuery && !prRepoConflict
    ? (hasLiveRunning
      ? queueSnapshot!.running!.find(matchesPRScope)
      : items.find((r) => String(r.status || '').toLowerCase() === 'running' && matchesPRScope(r)))
    : undefined;
  const liveQueuedMatches = prQuery && !prRepoConflict && hasLiveQueued
    ? queueSnapshot!.queued!.filter(matchesPRScope)
    : [];
  const queueMatches = !prQuery || prRepoConflict
    ? []
    : (hasLiveQueued && snapshotIsFresh
      ? (liveQueuedMatches.length > 0 ? liveQueuedMatches : (liveSnapshotTruncated ? serverQueueMatches : []))
      : serverQueueMatches);
  const canShowNotQueuedBanner = Boolean(
    prQuery
    && (prRepoConflict
      || (hasLiveRunning
        && snapshotIsFresh
        && ((hasLiveQueued && !liveSnapshotTruncated) || hasServerQueueMatches))),
  );
  const prSearchKey = prQuery && !prRepoConflict ? `${prScopeRepo}#${prQuery.pr}` : '';
  const unambiguousItemRepo = (() => {
    if (!prQuery || prRepoConflict) return '';
    const repos = new Set(
      items
        .filter((r) => r.pr_number === prQuery.pr && r.repo)
        .map((r) => String(r.repo).trim()),
    );
    return repos.size === 1 ? [...repos][0] : '';
  })();
  const searchCheckRepo = prQuery && !prRepoConflict
    ? (prQuery.repo || defaultSlug || queueMatches[0]?.repo || runningPRMatch?.repo || unambiguousItemRepo || '')
    : '';

  useEffect(() => {
    if (!prSearchKey) {
      lastPRQueueFetchRef.current = '';
      return;
    }
    if (stale || data?.enabled === false) return;
    const token = `${prSearchKey}@${partEpoch}`;
    if (lastPRQueueFetchRef.current === token) return;
    lastPRQueueFetchRef.current = token;
    void fetchQueue({ background: true });
  }, [data?.enabled, fetchQueue, partEpoch, prSearchKey, stale]);

  useEffect(() => {
    if (!autoRefresh || (!queueOpen && !hasQueueActivity)) return undefined;
    const timer = window.setInterval(() => {
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
      void fetchQueue({ background: true });
    }, QUEUE_POLL_MS);
    return () => window.clearInterval(timer);
  }, [autoRefresh, fetchQueue, hasQueueActivity, queueOpen]);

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
        const statusLow = String(answer?.status || '').trim().toLowerCase();
        const queueId = String(answer?.id || answer?.queue_id || '').trim();
        const pos = typeof answer?.position === 'number' && Number.isFinite(answer.position)
          ? Math.floor(answer.position)
          : 0;
        if (queueId && (statusLow === 'queued' || statusLow === 'already_queued') && pos > 1) {
          setLastSubmittedQueue({ id: queueId, repo: answer?.repo || repo, pr: answer?.pr || pr, position: pos });
        } else {
          setLastSubmittedQueue(null);
        }
        if (queueOpen) void fetchQueue();
        if (out.resetForm && unchanged()) {
          form.reset();
          if (target.current) {
            target.current.value = defaultSlug;
            offeredSlug.current = defaultSlug;
            offeredFilterRepo.current = filters.repo;
          }
        }
      },
      onError: (reason) => {
        setLastSubmittedQueue(null);
        setSaid({ tone: 'danger', text: reason });
      },
    });
  };

  const renderFeedback = (id: string) => (
    <div className="reviews-feedback-row" hidden={!said}>
      <Feedback id={id} said={said} />
      {lastSubmittedQueue && (
        <button
          type="button"
          className="btn btn-ghost btn-sm"
          data-action="submit-move-top"
          data-queue-id={lastSubmittedQueue.id}
          disabled={!admin || Boolean(queueBusyId)}
          title={admin ? `Move ${lastSubmittedQueue.repo}#${lastSubmittedQueue.pr} to top of queue` : ADMIN_DISABLED_TIP}
          onClick={() => moveToTop(lastSubmittedQueue, true)}
        >
          Move to Top
        </button>
      )}
    </div>
  );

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
        const statusLow = String(answer?.status || '').trim().toLowerCase();
        const queueId = String(answer?.id || answer?.queue_id || '').trim();
        const pos = typeof answer?.position === 'number' && Number.isFinite(answer.position)
          ? Math.floor(answer.position)
          : 0;
        if (queueId && (statusLow === 'queued' || statusLow === 'already_queued') && pos > 1 && !isDeferredQueueItem(answer)) {
          setLastSubmittedQueue({ id: queueId, repo: answer?.repo || review.repo, pr: answer?.pr || review.pr_number, position: pos });
        } else {
          setLastSubmittedQueue(null);
        }
        if (queueOpen) void fetchQueue();
      },
      onError: (reason) => {
        setRetryingId('');
        setLastSubmittedQueue(null);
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
            className={`btn btn-ghost btn-sm reviews-setup-toggle${setupOpen ? ' is-active' : ''}`}
            data-action="toggle-setup-panel"
            aria-expanded={setupOpen}
            aria-controls="reviewsSetupPanel"
            onClick={() => setSetupOpenOverride(!setupOpen)}
          >
            <span>Configure &amp; Setup</span>
            {preflightWarningCount > 0 && (
              <span
                className="badge badge-warn tabular reviews-setup-warn-badge"
                data-preflight-warning-badge=""
                title={`${preflightWarningCount} preflight warning${preflightWarningCount === 1 ? '' : 's'}`}
              >
                {preflightWarningCount}
              </span>
            )}
          </button>
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            data-action="refresh-reviews"
            onClick={() => {
              void again();
              if (queueOpen) void fetchQueue();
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
          onOpenQueue={toggleQueuePanel}
          onResumeQueue={resumeQueue}
          admin={admin}
          queueOpen={queueOpen}
          queueBusy={Boolean(queueBusyId)}
          hideDisabledBanner
        />
      )}

      {data && setupOpen && (
        <SetupPanel
          data={data}
          admin={admin}
          onClose={() => setSetupOpenOverride(false)}
          onToast={ui.emitToast}
        />
      )}

      <ActiveQueuePanel
        open={queueOpen}
        onToggleOpen={toggleQueuePanel}
        snapshot={queueSnapshot}
        summary={data}
        loading={queueLoading}
        error={queueError}
        admin={admin}
        busyActionId={queueBusyId}
        autoRefresh={autoRefresh}
        onToggleAutoRefresh={setAutoRefreshOverride}
        onRefresh={() => void fetchQueue()}
        onMoveTop={(item) => moveToTop(item)}
        onSetPriority={changePriority}
        onCancel={cancelQueueItem}
        onPause={pauseQueue}
        onResume={resumeQueue}
      />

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
        below={renderFeedback('reviewsTriggerMsg')}
      >
        <span className="badge badge-info">Manual Review</span>
        <input ref={target} id="reviewsTriggerRepo" type="text" placeholder="owner/repo" defaultValue={defaultSlug} onBlur={syncTargetRepo} required />
        <input ref={number} id="reviewsTriggerPR" type="number" min="1" placeholder="PR #" onInput={syncTargetRepo} required />
        <select id="reviewsTriggerMode" aria-label="Review mode">
          <option value="">Default mode</option>
          {['shadow', 'comment', 'dry_run'].map((mode) => <option key={mode} value={mode}>{mode}</option>)}
        </select>
      </SlideForm>
      {!open && renderFeedback('reviewsActionMsg')}

      {Boolean(data && prQuery && !stale) && (
        runningPRMatch ? (
          <div className="repos-hint-banner reviews-queue-match-banner" role="status" data-queue-search-banner="running">
            <span>{`${runningPRMatch.repo}#${runningPRMatch.pr_number}${runningPRMatch.head_sha ? `@${runningPRMatch.head_sha.slice(0, 8)}` : ''} is currently running.`}</span>
            {searchCheckRepo && (
              <CheckHeadControl
                entry={checkHeadByKey[checkHeadKey(searchCheckRepo, prQuery!.pr)]}
                repo={searchCheckRepo}
                pr={prQuery!.pr}
                admin={admin}
                busy={Boolean(queueBusyId)}
                onCheck={(r, p) => void checkHead(r, p)}
                onQueueHead={(r, p, force) => void queueHead(r, p, false, force)}
                onQueueHeadMoveTop={(r, p, force) => void queueHead(r, p, true, force)}
              />
            )}
          </div>
        ) : queueMatches.length > 0 ? (
          <div className="repos-hint-banner reviews-queue-match-banner" role="status" data-queue-search-banner="matched">
            {queueMatches.map((match) => {
              const isTopPinned = match.position === 1 && Boolean(match.pinned_top);
              const isDeferredRetry = isDeferredQueueItem(match);
              return (
                <div key={match.id} className="reviews-queue-match-row">
                  <span>{formatQueueMatchSummary(match)}</span>
                  <button
                    type="button"
                    className="btn btn-ghost btn-sm"
                    data-action="search-match-move-top"
                    data-queue-id={match.id}
                    disabled={!admin || isTopPinned || isDeferredRetry || Boolean(queueBusyId)}
                    title={!admin ? ADMIN_DISABLED_TIP : (isDeferredRetry ? 'Retry-backoff entries cannot be moved to top' : (isTopPinned ? 'Already pinned at #1' : `Move ${match.repo}#${match.pr_number} to top of queue`))}
                    onClick={() => moveToTop(match)}
                  >
                    Move to Top
                  </button>
                </div>
              );
            })}
            {searchCheckRepo && (
              <CheckHeadControl
                entry={checkHeadByKey[checkHeadKey(searchCheckRepo, prQuery!.pr)]}
                repo={searchCheckRepo}
                pr={prQuery!.pr}
                admin={admin}
                busy={Boolean(queueBusyId)}
                onCheck={(r, p) => void checkHead(r, p)}
                onQueueHead={(r, p, force) => void queueHead(r, p, false, force)}
                onQueueHeadMoveTop={(r, p, force) => void queueHead(r, p, true, force)}
              />
            )}
          </div>
        ) : canShowNotQueuedBanner ? (
          <div className="repos-hint-banner reviews-queue-match-banner is-empty" role="status" data-queue-search-banner="none">
            <span>Not currently queued or running.</span>
            {searchCheckRepo && (
              <CheckHeadControl
                entry={checkHeadByKey[checkHeadKey(searchCheckRepo, prQuery!.pr)]}
                repo={searchCheckRepo}
                pr={prQuery!.pr}
                admin={admin}
                busy={Boolean(queueBusyId)}
                onCheck={(r, p) => void checkHead(r, p)}
                onQueueHead={(r, p, force) => void queueHead(r, p, false, force)}
                onQueueHeadMoveTop={(r, p, force) => void queueHead(r, p, true, force)}
              />
            )}
          </div>
        ) : null
      )}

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
                  checkHeadByKey={checkHeadByKey}
                  checkHeadBusyKey={queueBusyId}
                  onCheckHead={(r, p) => void checkHead(r, p)}
                  onQueueHead={(r, p) => void queueHead(r, p, false)}
                  onQueueHeadMoveTop={(r, p) => void queueHead(r, p, true)}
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
