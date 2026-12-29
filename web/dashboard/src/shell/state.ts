export const VALID_VIEWS = ['home', 'agents', 'runs', 'compute', 'messages', 'knowledge', 'repos', 'reviews', 'telemetry', 'issues', 'settings'] as const;
export type ViewId = (typeof VALID_VIEWS)[number];
export type NavId = ViewId | 'traces';

export const STANDALONE_HIDDEN_VIEWS = new Set<string>(['home', 'repos', 'reviews', 'telemetry', 'issues', 'settings']);

const VIEW_HEADINGS: Record<string, string> = {
  home: 'Overview',
  agents: 'Agents',
  runs: 'Runs',
  traces: 'Traces',
  issues: 'Errors',
  settings: 'Settings',
  compute: 'Compute & Leases',
  messages: 'Messages',
  knowledge: 'Knowledge',
  repos: 'Repos',
  reviews: 'Reviews',
  telemetry: 'Telemetry',
};

export function normalizeView(raw: string): string {
  const clean = String(raw || '').trim().toLowerCase();
  return clean === 'messages_beta' ? 'messages' : clean;
}

export interface DashboardRoute {
  view: string;
  subview: string;
  repo: string;
  window: string;
  search: string;
  anchor: string;
  params: Record<string, string>;
}

export interface DashboardState extends DashboardRoute {
  mode: string;
  allowRepoAdmin: boolean;
  autoRefresh: boolean;
  overview: any;
}

export interface NavigateOptions {
  subview?: string;
  anchor?: string;
  params?: Record<string, string>;
  repo?: string;
  window?: string;
  search?: string;
}

export type StoreListener = (state: DashboardState, changed: Record<string, unknown>) => void;

export interface DashboardStore {
  getState(): DashboardState;
  update(patch: Partial<DashboardState>): DashboardState;
  navigate(view: string, opts?: NavigateOptions): DashboardState;
  patchRoute(view: string, updater: (current: DashboardRoute) => NavigateOptions | null | void): DashboardState;
  restore(route: DashboardRoute): DashboardState;
  setTraceParams(traceId: string, patch: Record<string, string>): boolean;
  setSubview(subview: string): DashboardState;
  setRepo(repo: string): DashboardState;
  setWindow(win: string): DashboardState;
  setSearch(q: string): DashboardState;
  resetScope(): DashboardState;
  toggleAutoRefresh(): DashboardState;
  setOverview(overview: any): DashboardState;
  subscribe(fn: StoreListener): () => void;
}

// The page heading that screen readers announce for the current view.
export function viewHeading(state: { view: string; subview?: string }): string {
  return VIEW_HEADINGS[activeNavId(state)] || 'Control Plane';
}

export const VALID_WINDOWS = new Set(['15m', '1h', '24h', '7d', '30d', 'all']);

export interface LegacyHashTarget {
  view: ViewId;
  subview?: string;
  anchor?: string;
}

// Maps every legacy operations tab hash and section anchor to { view, subview?, anchor? }.
export const LEGACY_HASH_TO_VIEW: Readonly<Record<string, LegacyHashTarget>> = Object.freeze({
  fleet: { view: 'agents', subview: 'live' },
  agentsSection: { view: 'agents', subview: 'live', anchor: 'agentsSection' },
  sessionsSection: { view: 'agents', subview: 'live', anchor: 'agentsSection' },
  computePanel: { view: 'compute', anchor: 'computePanel' },
  leasesPanel: { view: 'compute', anchor: 'leasesPanel' },
  messages: { view: 'messages' },
  messagesPanel: { view: 'messages', anchor: 'messagesPanel' },
  activity: { view: 'knowledge', subview: 'log' },
  turnsSection: { view: 'knowledge', subview: 'log', anchor: 'turnsSection' },
  memoryPanel: { view: 'knowledge', subview: 'kb', anchor: 'memoryPanel' },
  repos: { view: 'repos', subview: 'list' },
  reposSection: { view: 'repos', subview: 'list', anchor: 'reposSection' },
  autoReviewsPanel: { view: 'repos', subview: 'reviews', anchor: 'autoReviewsPanel' },
  embedTelemetrySection: { view: 'repos', subview: 'storage', anchor: 'embedTelemetrySection' },
  storageHygieneSection: { view: 'repos', subview: 'storage', anchor: 'storageHygieneSection' },
  schemaPanel: { view: 'repos', subview: 'storage', anchor: 'schemaPanel' },
  tools: { view: 'telemetry', subview: 'calls' },
  eventsSection: { view: 'telemetry', subview: 'calls', anchor: 'eventsSection' },
  all: { view: 'agents', subview: 'live' },
});

export function parseRoute(pathname = '/dashboard', search = '', hash = ''): DashboardRoute {
  const sp = new URLSearchParams(search || '');
  const cleanHash = (hash || '').replace(/^#/, '').trim();
  const legacy = cleanHash && Object.hasOwn(LEGACY_HASH_TO_VIEW, cleanHash)
    ? LEGACY_HASH_TO_VIEW[cleanHash]
    : null;

  let view = normalizeView(sp.get('view') || '');
  let subview = (sp.get('subview') || '').trim().toLowerCase();
  let anchor = '';

  if (!(VALID_VIEWS as readonly string[]).includes(view)) {
    if (legacy) {
      view = legacy.view;
      if (!subview && legacy.subview) subview = legacy.subview;
      if (legacy.anchor) anchor = legacy.anchor;
    } else if (pathname && pathname.replace(/\/+$/, '') === '/dashboard/operations') {
      view = 'compute';
    } else {
      view = 'agents';
    }
  } else if (legacy && legacy.view === view) {
    if (!subview && legacy.subview) subview = legacy.subview;
    if (legacy.anchor) anchor = legacy.anchor;
  }

  const rawWin = (sp.get('window') || '24h').trim().toLowerCase();
  const win = VALID_WINDOWS.has(rawWin) ? rawWin : '24h';
  const repo = (sp.get('repo') || '').trim();
  const q = (sp.get('q') || '').trim();

  const params: Record<string, string> = {};
  for (const [k, v] of sp.entries()) {
    if (!['view', 'subview', 'repo', 'window', 'q'].includes(k)) {
      params[k] = v;
    }
  }

  return { view, subview, repo, window: win, search: q, anchor, params };
}

export function buildURL(pathname: string, state: Partial<DashboardRoute>): string {
  const basePath = pathname || '/dashboard';
  const defaultView = basePath.replace(/\/+$/, '').endsWith('/operations') ? 'compute' : 'agents';
  const sp = new URLSearchParams();
  if (state.view && state.view !== defaultView) sp.set('view', state.view);
  if (state.subview) sp.set('subview', state.subview);
  if (state.repo) sp.set('repo', state.repo);
  if (state.window && state.window !== '24h') sp.set('window', state.window);
  if (state.search) sp.set('q', state.search);
  if (state.params && typeof state.params === 'object') {
    for (const [k, v] of Object.entries(state.params)) {
      if (!['view', 'subview', 'repo', 'window', 'q'].includes(k) && v !== undefined && v !== null && String(v) !== '') {
        sp.set(k, String(v));
      }
    }
  }
  const qs = sp.toString();
  return basePath + (qs ? '?' + qs : '') + (state.anchor ? '#' + state.anchor : '');
}

export function isViewVisibleInMode(view: string, mode: string): boolean {
  if (mode === 'memory-serve' && STANDALONE_HIDDEN_VIEWS.has(view)) {
    return false;
  }
  return (VALID_VIEWS as readonly string[]).includes(view);
}

// Traces has its own link in the main menu but lives inside the Telemetry view.
export function activeNavId(state: { view: string; subview?: string }): string {
  return state.view === 'telemetry' && state.subview === 'traces' ? 'traces' : state.view;
}

// Where a main-menu link goes. A link to the current section keeps its sub-tab.
export function navTarget(id: string, state: { view: string; subview?: string }): { view: string; subview: string } {
  if (id === 'traces') return { view: 'telemetry', subview: 'traces' };
  return { view: id, subview: id === activeNavId(state) ? (state.subview || '') : '' };
}

// Moving to another place adds a Back step. Changing a filter does not.
export function historyMode(
  previous: Partial<DashboardRoute> | null | undefined,
  next: Partial<DashboardRoute>,
): 'push' | 'replace' {
  if (!previous) return 'replace';
  const place = (s: Partial<DashboardRoute>) => [s.view, s.subview, s.params?.trace_id, s.params?.span_id, s.params?.issue].map((v) => v || '').join('\n');
  return place(previous) === place(next) ? 'replace' : 'push';
}

function differsOnlyBySpan(current: DashboardRoute, next: DashboardRoute): boolean {
  const rest = ({ span_id: _span, ...params }: Record<string, string>) => JSON.stringify(Object.entries(params).sort());
  const keys = Object.keys(next) as (keyof DashboardRoute)[];
  return keys.every((k) => k === 'params' || next[k] === current[k])
    && rest(current.params) === rest(next.params);
}

export function createStore(initial: Partial<DashboardState> = {}): DashboardStore {
  const listeners = new Set<StoreListener>();
  const initialView = initial.view !== undefined ? normalizeView(initial.view) : 'agents';
  const validInitialView = (VALID_VIEWS as readonly string[]).includes(initialView) ? initialView : 'agents';
  const state: DashboardState = {
    subview: '',
    repo: '',
    window: '24h',
    search: '',
    anchor: '',
    params: {},
    mode: 'multi-repo',
    allowRepoAdmin: false,
    autoRefresh: true,
    overview: null,
    ...initial,
    view: validInitialView,
  };

  function notify(changed: Record<string, unknown>) {
    const snap = getState();
    for (const fn of listeners) fn(snap, changed);
  }

  function getState(): DashboardState {
    return { ...state, params: { ...state.params } };
  }

  function update(patch: Partial<DashboardState>): DashboardState {
    const changed: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(patch)) {
      const key = k as keyof DashboardState;
      if (state[key] !== v) {
        (state as unknown as Record<string, unknown>)[key] = v;
        changed[key] = v;
      }
    }
    if (Object.keys(changed).length) notify(changed);
    return getState();
  }

  function navigate(view: string, opts: NavigateOptions = {}): DashboardState {
    const normalized = normalizeView(view);
    const requested = (VALID_VIEWS as readonly string[]).includes(normalized) ? normalized : 'agents';
    const targetView = isViewVisibleInMode(requested, state.mode) ? requested : 'agents';
    const sameView = targetView === state.view;
    const nextPatch: Partial<DashboardState> = {
      view: targetView,
      subview: targetView === requested ? (opts.subview ?? (sameView ? state.subview : '')) : '',
      anchor: targetView === requested ? (opts.anchor ?? '') : '',
      params: targetView === requested && opts.params ? { ...opts.params } : {},
    };
    if (opts.repo !== undefined) nextPatch.repo = opts.repo;
    if (opts.window !== undefined && VALID_WINDOWS.has(opts.window)) nextPatch.window = opts.window;
    if (opts.search !== undefined) nextPatch.search = opts.search;
    return update(nextPatch);
  }

  function patchRoute(
    view: string,
    updater: (current: DashboardRoute) => NavigateOptions | null | void,
  ): DashboardState {
    const normalized = normalizeView(view);
    if (state.view !== normalized) return getState();
    const next = updater(getState());
    if (!next) return getState();
    return navigate(normalized, next);
  }

  // Follow the address bar after Back or Forward, with a single notification.
  function restore(route: DashboardRoute): DashboardState {
    const normalizedView = normalizeView(route.view);
    const visible = isViewVisibleInMode(normalizedView, state.mode);
    const next: DashboardRoute = visible
      ? { ...route, view: normalizedView }
      : { ...route, view: 'agents', subview: '', anchor: '', params: {} };
    if (next.params.trace_id && differsOnlyBySpan(state, next)) {
      state.params = { ...next.params };
      notify({ spanParam: true });
      return getState();
    }
    return update(next);
  }

  // Record params of the open trace in the URL only. Listeners must not refetch for
  // this change. A page still showing a trace the user has left cannot change the URL.
  function setTraceParams(traceId: string, patch: Record<string, string>): boolean {
    if (state.view !== 'telemetry' || state.subview !== 'traces' || !traceId || state.params.trace_id !== traceId) return false;
    const params = { ...state.params, ...patch };
    for (const key of Object.keys(patch)) if (!params[key]) delete params[key];
    state.params = params;
    notify({ urlParams: true });
    return true;
  }

  function setSubview(subview: string): DashboardState {
    return update({ subview: (subview || '').trim().toLowerCase(), anchor: '' });
  }

  function clearReviewsOffset(): Record<string, string> | undefined {
    if (state.view !== 'reviews' || !state.params.offset) return undefined;
    const { offset: _offset, ...rest } = state.params;
    return rest;
  }

  function setRepo(repo: string): DashboardState {
    const nextParams = clearReviewsOffset();
    return update({ repo: (repo || '').trim(), ...(nextParams ? { params: nextParams } : {}) });
  }

  function setWindow(win: string): DashboardState {
    const w = VALID_WINDOWS.has(win) ? win : '24h';
    return update({ window: w });
  }

  function setSearch(q: string): DashboardState {
    const nextParams = clearReviewsOffset();
    return update({ search: String(q ?? ''), ...(nextParams ? { params: nextParams } : {}) });
  }

  function resetScope(): DashboardState {
    const nextParams = clearReviewsOffset();
    return update({ repo: '', window: '24h', search: '', ...(nextParams ? { params: nextParams } : {}) });
  }

  function toggleAutoRefresh(): DashboardState {
    return update({ autoRefresh: !state.autoRefresh });
  }

  function setOverview(overview: any): DashboardState {
    if (!overview || typeof overview !== 'object') return getState();
    const mode = overview.mode === 'memory-serve' ? 'memory-serve' : 'multi-repo';
    const patch: Partial<DashboardState> = {
      overview,
      mode,
      allowRepoAdmin: Boolean(overview.allow_repo_admin),
    };
    if (!isViewVisibleInMode(state.view, mode)) {
      patch.view = 'agents';
      patch.subview = '';
      patch.anchor = '';
      patch.params = {};
    }
    return update(patch);
  }

  function subscribe(fn: StoreListener): () => void {
    listeners.add(fn);
    return () => { listeners.delete(fn); };
  }

  return {
    getState,
    update,
    navigate,
    patchRoute,
    restore,
    setTraceParams,
    setSubview,
    setRepo,
    setWindow,
    setSearch,
    resetScope,
    toggleAutoRefresh,
    setOverview,
    subscribe,
  };
}
