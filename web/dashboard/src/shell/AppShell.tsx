import {
  Component,
  type ComponentType,
  type LazyExoticComponent,
  type MouseEvent,
  type ReactNode,
  Suspense,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from 'react';
import { batch, createPollController, del, get, post } from '../api/client';
import { ICON_PATHS, type IconName, copyToClipboard, fmtTokens, relTime } from '../shared/format';
import type { DashboardPage, Frame, Place, ShellRenderer } from '../shared/page';
import { ErrorState, Skeleton } from '../shared/parts';
import { headerModel, pillDestination, showsFleetSummary } from './header-model';
import { LAZY_PAGES, PAGE_LOADERS, type PageLoader, type PageOutletProps, createLazyPage } from './routes';
import {
  type DashboardState,
  type NavId,
  VALID_VIEWS,
  type ViewId,
  activeNavId,
  buildURL,
  createStore,
  historyMode,
  isViewVisibleInMode,
  navTarget,
  normalizeView,
  parseRoute,
  viewHeading,
} from './state';

declare global {
  interface Window {
    __treedbNavigate?: (view?: string, opts?: Record<string, any>) => DashboardState;
  }
}

const PRIMARY_NAV: { id: NavId; label: string; multiOnly?: boolean }[] = [
  { id: 'home', label: 'Overview', multiOnly: true },
  { id: 'agents', label: 'Agents' },
  { id: 'traces', label: 'Traces', multiOnly: true },
  { id: 'issues', label: 'Errors', multiOnly: true },
  { id: 'runs', label: 'Runs' },
  { id: 'compute', label: 'Compute' },
  { id: 'messages', label: 'Messages' },
  { id: 'knowledge', label: 'Knowledge' },
  { id: 'repos', label: 'Repos', multiOnly: true },
  { id: 'reviews', label: 'Reviews', multiOnly: true },
  { id: 'telemetry', label: 'Telemetry', multiOnly: true },
];

const WINDOW_OPTIONS = [
  { value: '15m', label: 'Past 15m' },
  { value: '1h', label: 'Past 1h' },
  { value: '24h', label: 'Past 24h' },
  { value: '7d', label: 'Past 7d' },
  { value: '30d', label: 'Past 30d' },
  { value: 'all', label: 'All time' },
];

interface ToastItem {
  id: number;
  message: string;
  tone: string;
}

interface KpiItem {
  label: string;
  value: string;
  hint: string;
  view: string;
  subview?: string;
  anchor?: string;
  params?: Record<string, string>;
  tone: string;
}

function Icon({ name, size = 16, className }: { name: IconName; size?: number; className?: string }) {
  return (
    <svg
      className={className}
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.8"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d={ICON_PATHS[name]} />
    </svg>
  );
}

// Clones the server-injected TreeDB.ai brand SVG from <template id="brandTemplate"> without innerHTML.
function BrandLogo() {
  const slotRef = useRef<HTMLSpanElement>(null);
  const [hasTemplate, setHasTemplate] = useState(false);

  useLayoutEffect(() => {
    const tpl = document.getElementById('brandTemplate') as HTMLTemplateElement | null;
    if (tpl?.content?.firstElementChild && slotRef.current) {
      slotRef.current.replaceChildren(tpl.content.cloneNode(true));
      setHasTemplate(true);
    }
  }, []);

  return (
    <>
      <span ref={slotRef} style={{ display: 'contents' }} />
      {!hasTemplate && (
        <a className="brand" href="https://treedb.ai/" aria-label="TreeDB.ai home">
          <span>TreeDB<span>.ai</span></span>
        </a>
      )}
    </>
  );
}

// Catches rejected React.lazy route chunk imports or unexpected route errors without unmounting the shell.
class RouteBoundary extends Component<
  { onError: (error: Error) => void; onRetry: () => void; onReload: () => void; children: ReactNode },
  { error: Error | null }
> {
  state = { error: null as Error | null };
  static getDerivedStateFromError(error: Error) { return { error }; }
  componentDidCatch(error: Error) { this.props.onError(error); }
  render() {
    if (this.state.error) {
      return (
        <ErrorState
          message={this.state.error.message || 'Could not load view'}
          retry={this.props.onRetry}
          extraAction={(
            <button type="button" className="btn btn-ghost btn-sm" onClick={this.props.onReload}>
              Reload page
            </button>
          )}
        />
      );
    }
    return this.props.children;
  }
}

export interface AppShellProps {
  pageLoaders?: Partial<Record<ViewId, PageLoader>>;
  onReload?: () => void;
}

export function AppShell({ pageLoaders, onReload }: AppShellProps = {}) {
  const storeRef = useRef<ReturnType<typeof createStore> | null>(null);
  if (!storeRef.current) {
    storeRef.current = createStore(parseRoute(location.pathname, location.search, location.hash));
  }
  const store = storeRef.current;

  const lazyCacheRef = useRef<Partial<Record<ViewId, LazyExoticComponent<ComponentType<PageOutletProps>>>> | null>(null);
  if (!lazyCacheRef.current) {
    lazyCacheRef.current = pageLoaders ? {} : { ...LAZY_PAGES };
  }
  const getLazyPage = (view: ViewId) => {
    const cache = lazyCacheRef.current!;
    if (!cache[view]) {
      const loader = pageLoaders?.[view] ?? PAGE_LOADERS[view];
      cache[view] = createLazyPage(loader);
    }
    return cache[view]!;
  };

  const [state, setState] = useState<DashboardState>(() => store.getState());
  const [searchPlaceholder, setSearchPlaceholder] = useState('Filter agents by ID, focus, task, repo, branch, host, or model…');
  const [searchSummary, setSearchSummaryState] = useState<{ text: string; empty: boolean }>({ text: '', empty: false });
  const [syncText, setSyncText] = useState('Loading…');
  const [syncTitle, setSyncTitle] = useState('');
  const [syncError, setSyncError] = useState(false);
  const [routeLoading, setRouteLoading] = useState(true);
  const [refreshBusy, setRefreshBusy] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [routeRetryNonce, setRouteRetryNonce] = useState(0);
  const [commitTick, setCommitTick] = useState(0);
  const [toasts, setToasts] = useState<ToastItem[]>([]);

  const viewRootRef = useRef<HTMLElement>(null);
  const primaryNavRef = useRef<HTMLElement>(null);
  const globalSearchRef = useRef<HTMLInputElement>(null);

  const activePageRef = useRef<{ mod: DashboardPage; renderInShell: ShellRenderer; hostEl: HTMLElement } | null>(null);
  const activeControllerRef = useRef<AbortController | null>(null);
  const lastUpdatedMsRef = useRef(0);
  const lastElapsedMsRef = useRef(0);
  const refreshPhaseRef = useRef<'idle' | 'loading' | 'error'>('idle');
  const viewLoadedRef = useRef(false);
  const anchorPendingRef = useRef(true);
  const anchorShownRef = useRef(false);
  const renderedRef = useRef(false);
  const manualFreshPendingRef = useRef(false);
  const syncedStateRef = useRef<DashboardState | null>(null);
  const restoringHistoryRef = useRef(false);
  const nextToastIdRef = useRef(1);
  const toastTimersRef = useRef<Map<number, ReturnType<typeof setTimeout>>>(new Map());
  const pollRef = useRef<ReturnType<typeof createPollController> | null>(null);

  const dismissToast = useCallback((id: number) => {
    const timer = toastTimersRef.current.get(id);
    if (timer) {
      clearTimeout(timer);
      toastTimersRef.current.delete(id);
    }
    setToasts((prev) => prev.filter((item) => item.id !== id));
  }, []);

  const emitToast = useCallback((message: string, tone = 'info') => {
    if (!message) return;
    const id = nextToastIdRef.current++;
    setToasts((prev) => [...prev, { id, message, tone }]);
    const timer = setTimeout(() => {
      toastTimersRef.current.delete(id);
      setToasts((prev) => prev.filter((item) => item.id !== id));
    }, 4500);
    toastTimersRef.current.set(id, timer);
  }, []);

  const setSearchSummary = useCallback((shown: number, total: number | string | null, unit = '') => {
    if (total === undefined || total === null || (shown === total && !store.getState().search.trim())) {
      setSearchSummaryState({ text: '', empty: false });
      return;
    }
    const suffix = unit ? ` ${unit}` : '';
    setSearchSummaryState({ text: `Showing ${shown} of ${total}${suffix}`, empty: shown === 0 });
  }, [store]);

  const updateSyncLabel = useCallback(() => {
    if (refreshPhaseRef.current !== 'idle' || !lastUpdatedMsRef.current) return;
    const rel = relTime(lastUpdatedMsRef.current);
    setSyncText(`Updated ${rel}`);
    const local = new Date(lastUpdatedMsRef.current).toLocaleTimeString();
    setSyncTitle(lastElapsedMsRef.current > 0 ? `Updated ${local} · ${Math.round(lastElapsedMsRef.current)}ms` : `Updated ${local}`);
  }, []);

  const scrollToAnchor = useCallback(() => {
    const { anchor } = store.getState();
    const target = anchorPendingRef.current && renderedRef.current && anchor ? document.getElementById(anchor) : null;
    if (!target || !target.getClientRects().length) return;
    anchorPendingRef.current = false;
    anchorShownRef.current = true;
    target.scrollIntoView({ block: 'start' });
  }, [store]);

  const navigate = useCallback((view: string, opts?: Place) => {
    anchorPendingRef.current = true;
    store.navigate(view, opts);
    scrollToAnchor();
  }, [store, scrollToAnchor]);

  const patchRoute = useCallback((view: string, updater: (current: Frame['state']) => Place | null | void) => {
    let applied = false;
    store.patchRoute(view, (current) => {
      const next = updater(current);
      if (next) {
        applied = true;
        anchorPendingRef.current = true;
      }
      return next;
    });
    if (applied) scrollToAnchor();
  }, [store, scrollToAnchor]);

  const buildOverviewPath = useCallback((fresh = false) => {
    const st = store.getState();
    const sp = new URLSearchParams();
    if (st.repo) sp.set('repo', st.repo);
    if (st.window) sp.set('window', st.window);
    if (fresh) sp.set('fresh', '1');
    const qs = sp.toString();
    return '/api/overview' + (qs ? '?' + qs : '');
  }, [store]);

  const buildCtx = useCallback((renderInShell?: ShellRenderer, hostEl?: HTMLElement): Frame => {
    const resolvedHost = hostEl ?? activePageRef.current?.hostEl;
    const rootEl = viewRootRef.current || resolvedHost?.parentElement || resolvedHost!;
    return {
      root: rootEl,
      state: store.getState(),
      api: { get, post, del, batch },
      ui: {
        emitToast,
        setSearchSummary,
        setSubview: (sub) => store.setSubview(sub),
        setSearch: (q) => store.setSearch(q),
        navigate,
        patchRoute,
        setTraceParams: (traceId, patch) => store.setTraceParams(traceId, patch),
        refresh: () => void pollRef.current?.runNow(),
        refreshOverview: () => refreshOverviewRef.current(activeControllerRef.current?.signal),
      },
      renderInShell: renderInShell ?? activePageRef.current?.renderInShell,
      outletHost: resolvedHost,
    };
  }, [store, emitToast, setSearchSummary, navigate, patchRoute]);

  const refreshOverviewRef = useRef<(signal?: AbortSignal, fresh?: boolean) => Promise<unknown>>(async () => null);
  refreshOverviewRef.current = async (signal?: AbortSignal, fresh = false) => {
    const { repo, overview: before } = store.getState();
    const answer = await get(buildOverviewPath(fresh), { signal });
    if (signal?.aborted) return null;
    const ov = { ...answer, asked_repo: repo };
    store.setOverview(ov);
    const scopeChanged = !before
      || before.asked_repo !== repo
      || JSON.stringify(before.repos_list ?? null) !== JSON.stringify(ov.repos_list ?? null);
    if (scopeChanged && activePageRef.current && activePageRef.current.mod.id === store.getState().view) {
      await activePageRef.current.mod.onOverview?.(buildCtx(), signal);
    }
    return ov;
  };

  const refreshActiveView = useCallback(async () => {
    const active = activePageRef.current;
    const st = store.getState();
    if (!active || active.mod.id !== st.view) return;

    activeControllerRef.current?.abort();
    const controller = new AbortController();
    activeControllerRef.current = controller;

    const started = performance.now();
    refreshPhaseRef.current = 'loading';
    setSyncError(false);
    setSyncText(lastUpdatedMsRef.current ? 'Refreshing…' : 'Loading…');
    setRefreshBusy(true);

    try {
      const useFresh = manualFreshPendingRef.current;
      manualFreshPendingRef.current = false;
      const refreshView = async () => {
        await active.mod.refresh(buildCtx(active.renderInShell), controller.signal);
        if (controller.signal.aborted) return;
        renderedRef.current = true;
        setCommitTick((n) => n + 1);
      };
      await Promise.all([refreshOverviewRef.current(controller.signal, useFresh), refreshView()]);

      if (controller.signal.aborted) return;
      viewLoadedRef.current = true;
      setLoadError(null);
      lastUpdatedMsRef.current = Date.now();
      lastElapsedMsRef.current = performance.now() - started;
      refreshPhaseRef.current = 'idle';
      updateSyncLabel();
    } catch (err) {
      if (controller.signal.aborted) return;
      refreshPhaseRef.current = 'error';
      setSyncError(true);
      setSyncText(lastUpdatedMsRef.current
        ? `Refresh failed · last ${relTime(lastUpdatedMsRef.current)}`
        : 'Could not load view');
      if (!viewLoadedRef.current) {
        anchorPendingRef.current ||= anchorShownRef.current;
        setLoadError((err as Error)?.message || 'Request failed');
      }
    } finally {
      if (activeControllerRef.current === controller) {
        setRefreshBusy(false);
      }
    }
  }, [store, buildCtx, scrollToAnchor, updateSyncLabel]);

  const isUserEditing = useCallback(() => {
    const active = document.activeElement;
    if (!active || active === globalSearchRef.current) return false;
    const tag = active.tagName;
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') {
      return Boolean(active.closest('form, .compose-panel'));
    }
    return false;
  }, []);

  const refreshActiveViewRef = useRef<() => Promise<void>>(async () => {});
  refreshActiveViewRef.current = refreshActiveView;
  const isUserEditingRef = useRef<() => boolean>(() => false);
  isUserEditingRef.current = isUserEditing;

  if (!pollRef.current) {
    pollRef.current = createPollController({
      intervalMs: 15000,
      isPaused: () => !store.getState().autoRefresh || document.hidden || isUserEditingRef.current(),
      onTick: async () => { await refreshActiveViewRef.current(); },
    });
  }

  // Poll controller lifecycle for the lifetime of AppShell.
  useEffect(() => {
    const poll = pollRef.current!;
    poll.start();
    const labelTimer = setInterval(updateSyncLabel, 5000);
    return () => {
      poll.stop();
      clearInterval(labelTimer);
      activeControllerRef.current?.abort();
      for (const timer of toastTimersRef.current.values()) clearTimeout(timer);
      toastTimersRef.current.clear();
    };
  }, [updateSyncLabel]);

  // Keep URL, document.title, and active view synced with store changes.
  useEffect(() => {
    const syncURLAndTitle = (st: DashboardState, changed: Record<string, unknown> = {}) => {
      document.title = `${viewHeading(st)} · TreeDB.ai`;
      const targetURL = buildURL(location.pathname, st);
      if (location.pathname + location.search + location.hash !== targetURL) {
        const automatic = restoringHistoryRef.current || 'overview' in changed;
        const mode = automatic ? 'replace' : historyMode(syncedStateRef.current, st);
        if (mode === 'push') history.pushState(null, '', targetURL);
        else history.replaceState(null, '', targetURL);
      }
      syncedStateRef.current = st;
    };

    syncURLAndTitle(store.getState());

    return store.subscribe((st, changed) => {
      setState(st);
      syncURLAndTitle(st, changed);
      const active = activePageRef.current;
      if ('spanParam' in changed && active?.mod.id === st.view && active.mod.onSpanChange) {
        active.mod.onSpanChange(buildCtx(active.renderInShell));
      } else if ('view' in changed) {
        viewLoadedRef.current = false;
        renderedRef.current = false;
        setLoadError(null);
        setSearchSummary(0, null);
        setRouteLoading(active?.mod.id !== st.view);
        activeControllerRef.current?.abort();
        if (active?.mod.id === st.view) {
          void pollRef.current?.runNow();
        }
      } else if ('subview' in changed || 'repo' in changed || 'window' in changed || 'params' in changed || 'spanParam' in changed) {
        renderedRef.current = false;
        activeControllerRef.current?.abort();
        if (active?.mod.id === st.view) {
          void pollRef.current?.runNow();
        }
      } else if ('search' in changed) {
        if (active?.mod.id === st.view) {
          active.mod.onSearch?.(buildCtx(active.renderInShell));
        }
      }
      if ('anchor' in changed) {
        anchorPendingRef.current = true;
        scrollToAnchor();
      }
    });
  }, [store, buildCtx, scrollToAnchor, setSearchSummary]);

  // Browser navigation, anchor scroll cancellation, keyboard shortcuts, and D11 audit hook.
  useEffect(() => {
    const stopAnchor = () => { anchorPendingRef.current = false; anchorShownRef.current = false; };
    const onScrollKey = (ev: KeyboardEvent) => {
      const target = ev.target as HTMLElement | null;
      if (ev.defaultPrevented || target?.closest?.('input, textarea, select')) return;
      if (ev.key === ' ' && target?.closest?.('button, summary')) return;
      if (['ArrowUp', 'ArrowDown', 'PageUp', 'PageDown', 'Home', 'End', ' '].includes(ev.key)) stopAnchor();
    };
    const onPopState = () => {
      restoringHistoryRef.current = true;
      try {
        store.restore(parseRoute(location.pathname, location.search, location.hash));
      } finally {
        restoringHistoryRef.current = false;
      }
    };
    const onGlobalKey = (ev: KeyboardEvent) => {
      if (ev.key === '/' && !ev.metaKey && !ev.ctrlKey && !ev.altKey) {
        const tag = document.activeElement?.tagName;
        if (tag !== 'INPUT' && tag !== 'TEXTAREA' && tag !== 'SELECT') {
          ev.preventDefault();
          globalSearchRef.current?.focus();
        }
      } else if (ev.key === 'Escape' && document.activeElement === globalSearchRef.current && globalSearchRef.current?.value) {
        store.setSearch('');
      }
    };

    window.addEventListener('wheel', stopAnchor, { passive: true });
    window.addEventListener('touchmove', stopAnchor, { passive: true });
    window.addEventListener('keydown', onScrollKey);
    window.addEventListener('popstate', onPopState);
    document.addEventListener('keydown', onGlobalKey);

    window.__treedbNavigate = (view, opts = {}) => {
      if (opts && (opts.theme === 'dark' || opts.theme === 'light')) {
        document.documentElement.dataset.theme = opts.theme;
        try { localStorage.setItem('treedb-theme', opts.theme); } catch {}
      }
      const normalized = view ? normalizeView(view) : '';
      if (normalized && (VALID_VIEWS as readonly string[]).includes(normalized)) {
        store.navigate(normalized, opts);
      }
      return store.getState();
    };

    return () => {
      window.removeEventListener('wheel', stopAnchor);
      window.removeEventListener('touchmove', stopAnchor);
      window.removeEventListener('keydown', onScrollKey);
      window.removeEventListener('popstate', onPopState);
      document.removeEventListener('keydown', onGlobalKey);
      delete window.__treedbNavigate;
    };
  }, [store]);

  // Scroll to a pending section anchor after React commits the updated page DOM.
  useLayoutEffect(() => {
    scrollToAnchor();
  }, [state.anchor, commitTick, scrollToAnchor]);

  // Keep active primary nav link scrolled into view on narrow screens.
  useLayoutEffect(() => {
    const nav = primaryNavRef.current;
    const activeLink = nav?.querySelector<HTMLElement>('.app-nav-link[aria-current="page"]');
    if (!nav || !activeLink || typeof nav.scrollLeft !== 'number' || typeof activeLink.offsetLeft !== 'number') return;
    const left = activeLink.offsetLeft;
    const right = left + (activeLink.offsetWidth || 0);
    if (left < nav.scrollLeft) nav.scrollLeft = left;
    else if (right > nav.scrollLeft + (nav.clientWidth || 0)) {
      nav.scrollLeft = Math.max(0, right - (nav.clientWidth || 0));
    }
  }, [state.view, state.subview]);

  // Called by LazyPage PageOutlet once the lazy page chunk mounts into #viewRoot.
  const handlePageReady = useCallback((mod: DashboardPage, renderInShell: ShellRenderer, hostEl: HTMLElement) => {
    activePageRef.current = { mod, renderInShell, hostEl };
    viewLoadedRef.current = false;
    renderedRef.current = false;
    setLoadError(null);
    setRefreshBusy(true);
    setRouteLoading(false);
    setSearchSummary(0, null);
    if (mod.searchPlaceholder) setSearchPlaceholder(mod.searchPlaceholder);
    mod.mount(buildCtx(renderInShell, hostEl));
    void pollRef.current?.runNow();

    return () => {
      if (activePageRef.current?.mod === mod) {
        activePageRef.current = null;
      }
      activeControllerRef.current?.abort();
      try { mod.unmount(); } catch {}
    };
  }, [buildCtx, setSearchSummary]);

  const standalone = state.mode === 'memory-serve';
  const heading = viewHeading(state);
  const currentNav = activeNavId(state);
  const overview = state.overview;
  const model = useMemo(() => headerModel(overview, state.view, state.mode), [overview, state.view, state.mode]);

  const repoOptions = useMemo(() => {
    const repos: unknown[] = Array.isArray(overview?.repos_list) ? overview.repos_list : [];
    const names = repos
      .map((r) => (typeof r === 'string' ? r : String((r as { name?: string })?.name || '')))
      .filter(Boolean);
    if (state.repo && !names.includes(state.repo)) names.push(state.repo);
    return names;
  }, [overview, state.repo]);

  const kpiItems = useMemo<KpiItem[]>(() => {
    if (!overview) return [];
    const ovStandalone = overview.mode === 'memory-serve';
    const agents = overview.agents || {};
    const compute = overview.compute || {};
    const leases = overview.leases || {};
    const messages = overview.messages || {};
    const staleLeases = Number(leases.stale_count || 0);
    const blockedCount = Number(agents.blocked_count || 0);
    const activeHint = blockedCount > 0
      ? `${blockedCount} blocked · ${agents.working_count || 0} working · ${agents.push_connected_count || 0} live`
      : `${agents.working_count || 0} working · ${agents.push_connected_count || 0} live`;
    const items: KpiItem[] = [
      {
        label: 'Active Agents',
        value: String(agents.active_total_count ?? agents.active_count ?? 0),
        hint: activeHint,
        view: 'agents',
        tone: blockedCount > 0 ? 'danger' : 'ok',
      },
      {
        label: 'Compute Pool',
        value: `${compute.used_slots || 0}/${compute.total_slots || 0}`,
        hint: `${compute.hosts_count || 0} hosts · ${compute.waitlist_count || 0} queued`,
        view: 'compute',
        tone: (compute.waitlist_count || 0) > 0 ? 'info' : 'neutral',
      },
      {
        label: 'Leases',
        value: String(leases.active_count || 0),
        hint: staleLeases > 0 ? `${staleLeases} abandoned (24h) · auto-freed` : 'healthy',
        view: 'compute',
        params: staleLeases > 0 ? { status: 'stale' } : {},
        tone: staleLeases > 0 ? 'neutral' : 'ok',
      },
      {
        label: 'Messages',
        value: String(messages.total_count || 0),
        hint: `${messages.unacked_count || 0} unread`,
        view: 'messages',
        tone: (messages.urgent_count || 0) > 0 ? 'danger' : (messages.unacked_count || 0) > 0 ? 'info' : 'neutral',
      },
    ];
    if (!ovStandalone) {
      const cachePct = Number(agents.token_input_total || 0) > 0
        ? `${Number(agents.token_cache_hit_pct || 0).toFixed(1)}%`
        : '—';
      items.push(
        {
          label: 'Prompt Cache',
          value: cachePct,
          hint: Number(agents.token_cache_read || 0) > 0 ? `${fmtTokens(agents.token_cache_read)} cached` : 'via hooks',
          view: 'telemetry',
          tone: 'neutral',
        },
        {
          label: 'Repos & Health',
          value: String(overview.repo_count || 0),
          hint: model.reposHint,
          view: 'repos',
          tone: model.healthTone,
        },
      );
    }
    return items;
  }, [overview, model]);

  const onNavClick = (id: NavId) => (ev: MouseEvent<HTMLAnchorElement>) => {
    if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
    ev.preventDefault();
    const dest = navTarget(id, store.getState());
    navigate(dest.view, { subview: dest.subview });
  };

  const toggleTheme = () => {
    const next = document.documentElement.dataset.theme === 'light' ? 'dark' : 'light';
    document.documentElement.dataset.theme = next;
    try { localStorage.setItem('treedb-theme', next); } catch {}
  };

  const activeView: ViewId = (state.view as ViewId) in PAGE_LOADERS ? (state.view as ViewId) : 'agents';
  const ActivePage = getLazyPage(activeView);
  const busy = routeLoading || refreshBusy;
  const handleRouteChunkError = useCallback(() => {
    delete lazyCacheRef.current![activeView];
    refreshPhaseRef.current = 'error';
    setRouteLoading(false);
    setRefreshBusy(false);
    setSyncError(true);
    setSyncText(lastUpdatedMsRef.current
      ? `Refresh failed · last ${relTime(lastUpdatedMsRef.current)}`
      : 'Could not load view');
  }, [activeView]);
  const handleRouteChunkRetry = useCallback(() => {
    delete lazyCacheRef.current![activeView];
    setSyncError(false);
    setRouteLoading(true);
    setRouteRetryNonce((n) => n + 1);
  }, [activeView]);
  const handleRouteChunkReload = useCallback(() => {
    if (onReload) onReload();
    else window.location.reload();
  }, [onReload]);
  const pillDest = model.pill ? pillDestination(model.pill.kind) : null;
  const settingsDest = navTarget('settings', state);

  return (
    <>
      <a className="skip skip-link" href="#viewRoot">Skip to workspace</a>

      <header className="app-header">
        <div className="rail topbar app-header-inner">
          <div className="identity app-brand-wrap">
            <BrandLogo />
            <span className="studio-title app-mode-badge" id="modeBadge" hidden={!standalone}>
              {standalone ? 'Memory & Coordination' : 'Control Plane'}
            </span>
            <a
              className={`app-health-pill${model.pill ? ` tone-${model.pill.tone}` : ''}`}
              id="headerHealthPill"
              data-kind={model.pill?.kind}
              href={pillDest ? buildURL(location.pathname, { ...state, ...pillDest }) : '?view=repos'}
              hidden={!model.pill}
              onClick={(ev) => {
                if (!pillDest || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
                ev.preventDefault();
                navigate(pillDest.view, { subview: pillDest.subview, anchor: pillDest.anchor });
              }}
            >
              {model.pill?.text || ''}
            </a>
          </div>

          <nav className="view-switch app-nav" id="primaryNav" ref={primaryNavRef} aria-label="Control plane workspaces">
            {PRIMARY_NAV.map(({ id, label, multiOnly }) => {
              const dest = navTarget(id, state);
              const visible = isViewVisibleInMode(dest.view, state.mode);
              const href = buildURL(location.pathname, { ...state, ...dest, anchor: '', params: {} });
              return (
                <a
                  key={id}
                  className="app-nav-link"
                  data-view={id}
                  data-multi-only={multiOnly ? 'true' : undefined}
                  hidden={!visible}
                  href={href}
                  aria-current={id === currentNav ? 'page' : undefined}
                  onClick={onNavClick(id)}
                >
                  {label}
                </a>
              );
            })}
          </nav>

          <div className="actions app-sync-controls">
            <button
              type="button"
              className="button plain sync-toggle"
              id="autoRefreshToggle"
              aria-pressed={state.autoRefresh}
              title="Refreshes active view every 15s; auto-pauses when tab is hidden or while typing in a form"
              onClick={() => store.toggleAutoRefresh()}
            >
              <span className={state.autoRefresh ? 'sdot ok' : 'sdot warn'} id="autoRefreshDot" aria-hidden="true" />
              <span id="autoRefreshLabel">{state.autoRefresh ? 'Auto: On' : 'Auto: Off'}</span>
            </button>
            <span
              className="sync-stamp"
              id="syncStatus"
              role="status"
              aria-live="polite"
              data-error={syncError ? 'true' : undefined}
              title={syncTitle || undefined}
            >
              {syncText}
            </span>
            <button
              type="button"
              className="button outline btn-sm"
              id="manualRefreshBtn"
              aria-label="Refresh current view"
              title="Refresh now"
              onClick={() => {
                manualFreshPendingRef.current = true;
                void pollRef.current?.runNow();
              }}
            >
              <Icon name="reset" size={15} />
            </button>
            <a
              className="button plain icon-button app-settings-link"
              id="settingsLink"
              data-view="settings"
              data-multi-only="true"
              hidden={!isViewVisibleInMode('settings', state.mode)}
              href={buildURL(location.pathname, { ...state, ...settingsDest, anchor: '', params: {} })}
              aria-current={currentNav === 'settings' ? 'page' : undefined}
              aria-label="Settings"
              title="Settings"
              onClick={onNavClick('settings')}
            >
              <Icon name="sliders" size={18} />
            </a>
            <button
              type="button"
              className="button plain icon-button theme-btn"
              id="themeToggle"
              data-agent-mode=""
              aria-label="Switch color theme"
              title="Switch light / dark theme"
              onClick={toggleTheme}
            >
              <Icon name="sun" size={18} />
              <Icon name="moon" size={18} />
            </button>
          </div>
        </div>
      </header>

      <div className="command-bar">
        <div className="rail command-bar-inner">
          <div className="example-search search-field">
            <Icon name="search" size={16} className="search-icon" />
            <input
              id="globalSearch"
              ref={globalSearchRef}
              type="search"
              autoComplete="off"
              spellCheck={false}
              value={state.search}
              placeholder={searchPlaceholder}
              aria-label="Filter current workspace"
              onChange={(ev) => store.setSearch(ev.target.value)}
            />
            <kbd className="search-kbd" id="searchKbdHint" aria-hidden="true" hidden={Boolean(state.search)}>/</kbd>
            <button
              type="button"
              className="icon-button search-clear"
              id="searchClearBtn"
              aria-label="Clear search"
              hidden={!state.search}
              onClick={() => {
                store.setSearch('');
                globalSearchRef.current?.focus();
              }}
            >
              ×
            </button>
          </div>
          <span
            className="search-summary"
            id="searchSummary"
            data-result-count=""
            data-empty={searchSummary.empty ? 'true' : undefined}
            role="status"
            aria-live="polite"
          >
            {searchSummary.text}
          </span>

          <div className="scope-group">
            <select
              id="globalRepo"
              aria-label="Filter by repository"
              value={state.repo}
              onChange={(ev) => store.setRepo(ev.target.value)}
            >
              <option value="">{repoOptions.length ? `All projects (${repoOptions.length})` : 'All projects'}</option>
              {repoOptions.map((name) => <option key={name} value={name}>{name}</option>)}
            </select>
            <div className="window-wrap" hidden={state.view === 'reviews'}>
              <select
                id="globalWindow"
                aria-label="Time window"
                value={state.window}
                onChange={(ev) => store.setWindow(ev.target.value)}
              >
                {WINDOW_OPTIONS.map((w) => <option key={w.value} value={w.value}>{w.label}</option>)}
              </select>
            </div>
            <button
              type="button"
              className="button plain btn-sm"
              id="clearScopeBtn"
              hidden={state.view === 'reviews' ? !(state.repo || state.search) : !(state.repo || state.window !== '24h' || state.search)}
              onClick={() => store.resetScope()}
            >
              Reset scope
            </button>
            <button
              type="button"
              className="button outline btn-sm"
              id="copyLinkBtn"
              title="Copy shareable link with current view and filters"
              onClick={async () => {
                const ok = await copyToClipboard(location.href);
                emitToast(ok ? 'Copied shareable dashboard link' : 'Copy failed', ok ? 'ok' : 'danger');
              }}
            >
              Copy link
            </button>
          </div>
        </div>
      </div>

      <div className="rail">
        <div className="triage-strip" id="triageStrip" role="status" hidden={!model.showStrip}>
          {model.alerts.map((alert) => (
            <div key={alert.kind} className="triage-item alert-sample">
              <Icon name="warning" size={16} />
              <span>{alert.text}</span>
              <button
                type="button"
                className="button outline btn-sm"
                onClick={() => navigate('repos', { subview: 'storage', anchor: 'storageHygieneSection' })}
              >
                Inspect
              </button>
            </div>
          ))}
        </div>

        <section
          className="swatches kpi-ribbon"
          id="fleetKpiBar"
          aria-label="Fleet summary"
          hidden={!showsFleetSummary(state.view)}
          data-cols={kpiItems.length ? String(kpiItems.length) : undefined}
        >
          {kpiItems.map((k) => {
            const kpiDest = {
              view: k.view,
              subview: k.subview || '',
              anchor: k.anchor || '',
              params: k.params ? { ...k.params } : {},
            };
            const href = buildURL(location.pathname, { ...state, ...kpiDest });
            return (
              <a
                key={k.label}
                className="swatch kpi-card"
                href={href}
                onClick={(ev) => {
                  if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
                  ev.preventDefault();
                  navigate(k.view, { subview: k.subview || '', anchor: k.anchor || '', params: k.params || {} });
                }}
              >
                <span className="kpi-label">{k.label}</span>
                <strong className="kpi-value tabular">{k.value}</strong>
                <span className={`kpi-hint tone-${k.tone || 'neutral'}`}>{k.hint}</span>
              </a>
            );
          })}
        </section>

        <div className="toast-region" id="toastRegion" role="status" aria-live="polite">
          {toasts.map((item) => (
            <div key={item.id} className={`toast toast-${item.tone}`}>
              <span>{item.message}</span>
              <button
                type="button"
                className="toast-close"
                aria-label="Dismiss"
                onClick={() => dismissToast(item.id)}
              >
                ×
              </button>
            </div>
          ))}
        </div>
      </div>

      <h1 className="sr-only" id="viewHeading">{heading}</h1>
      <main id="viewRoot" ref={viewRootRef} tabIndex={-1} className="rail app-main" aria-labelledby="viewHeading" aria-busy={busy ? 'true' : 'false'}>
        <div key={`${activeView}:${routeRetryNonce}`} hidden={Boolean(loadError)}>
          <RouteBoundary
            key={`${activeView}:${routeRetryNonce}`}
            onError={handleRouteChunkError}
            onRetry={handleRouteChunkRetry}
            onReload={handleRouteChunkReload}
          >
            <Suspense fallback={<Skeleton rows={3} />}>
              <ActivePage key={`${activeView}:${routeRetryNonce}`} onReady={handlePageReady} onCommit={scrollToAnchor} />
            </Suspense>
          </RouteBoundary>
        </div>
        {loadError && (
          <ErrorState message={loadError} retry={() => { setLoadError(null); void pollRef.current?.runNow(); }} />
        )}
      </main>
    </>
  );
}
