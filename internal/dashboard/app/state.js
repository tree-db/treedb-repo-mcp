export const VALID_VIEWS = ['home', 'agents', 'runs', 'compute', 'messages', 'knowledge', 'repos', 'telemetry', 'issues', 'settings'];
export const STANDALONE_HIDDEN_VIEWS = new Set(['home', 'repos', 'telemetry', 'issues', 'settings']);
const VIEW_HEADINGS = {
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
  telemetry: 'Telemetry',
};

// The page heading that screen readers announce for the current view.
export function viewHeading(state) {
  return VIEW_HEADINGS[activeNavId(state)] || 'Control Plane';
}

export const VALID_WINDOWS = new Set(['15m', '1h', '24h', '7d', '30d', 'all']);

// Maps every legacy operations tab hash and section anchor to { view, subview?, anchor? }.
export const LEGACY_HASH_TO_VIEW = Object.freeze({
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

export function parseRoute(pathname = '/dashboard', search = '', hash = '') {
  const sp = new URLSearchParams(search || '');
  const cleanHash = (hash || '').replace(/^#/, '').trim();
  const legacy = cleanHash && Object.hasOwn(LEGACY_HASH_TO_VIEW, cleanHash)
    ? LEGACY_HASH_TO_VIEW[cleanHash]
    : null;

  let view = (sp.get('view') || '').trim().toLowerCase();
  let subview = (sp.get('subview') || '').trim().toLowerCase();
  let anchor = '';

  if (!VALID_VIEWS.includes(view)) {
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

  const params = {};
  for (const [k, v] of sp.entries()) {
    if (!['view', 'subview', 'repo', 'window', 'q'].includes(k)) {
      params[k] = v;
    }
  }

  return { view, subview, repo, window: win, search: q, anchor, params };
}

export function buildURL(pathname, state) {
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

export function isViewVisibleInMode(view, mode) {
  if (mode === 'memory-serve' && STANDALONE_HIDDEN_VIEWS.has(view)) {
    return false;
  }
  return VALID_VIEWS.includes(view);
}

// Traces has its own link in the main menu but lives inside the Telemetry view.
export function activeNavId(state) {
  return state.view === 'telemetry' && state.subview === 'traces' ? 'traces' : state.view;
}

// Where a main-menu link goes. A link to the current section keeps its sub-tab.
export function navTarget(id, state) {
  if (id === 'traces') return { view: 'telemetry', subview: 'traces' };
  return { view: id, subview: id === activeNavId(state) ? state.subview : '' };
}

// Moving to another place adds a Back step. Changing a filter does not.
export function historyMode(previous, next) {
  if (!previous) return 'replace';
  const place = (s) => [s.view, s.subview, s.params?.trace_id, s.params?.span_id, s.params?.issue].map((v) => v || '').join('\n');
  return place(previous) === place(next) ? 'replace' : 'push';
}

function differsOnlyBySpan(current, next) {
  const rest = ({ span_id: _span, ...params }) => JSON.stringify(Object.entries(params).sort());
  return Object.keys(next).every((k) => k === 'params' || next[k] === current[k])
    && rest(current.params) === rest(next.params);
}

export function createStore(initial = {}) {
  const listeners = new Set();
  const state = {
    view: 'agents',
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
  };

  function notify(changed) {
    const snap = getState();
    for (const fn of listeners) fn(snap, changed);
  }

  function getState() {
    return { ...state, params: { ...state.params } };
  }

  function update(patch) {
    const changed = {};
    for (const [k, v] of Object.entries(patch)) {
      if (state[k] !== v) {
        state[k] = v;
        changed[k] = v;
      }
    }
    if (Object.keys(changed).length) notify(changed);
    return getState();
  }

  function navigate(view, opts = {}) {
    const requested = VALID_VIEWS.includes(view) ? view : 'agents';
    const targetView = isViewVisibleInMode(requested, state.mode) ? requested : 'agents';
    const sameView = targetView === state.view;
    const nextPatch = {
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

  // Follow the address bar after Back or Forward, with a single notification.
  function restore(route) {
    const visible = isViewVisibleInMode(route.view, state.mode);
    const next = visible ? { ...route } : { ...route, view: 'agents', subview: '', anchor: '', params: {} };
    if (next.params.trace_id && differsOnlyBySpan(state, next)) {
      state.params = { ...next.params };
      notify({ spanParam: true });
      return getState();
    }
    return update(next);
  }

  // Record params of the open trace in the URL only. Listeners must not refetch for
  // this change. A page still showing a trace the user has left cannot change the URL.
  function setTraceParams(traceId, patch) {
    if (state.view !== 'telemetry' || state.subview !== 'traces' || !traceId || state.params.trace_id !== traceId) return false;
    const params = { ...state.params, ...patch };
    for (const key of Object.keys(patch)) if (!params[key]) delete params[key];
    state.params = params;
    notify({ urlParams: true });
    return true;
  }

  function setSubview(subview) {
    return update({ subview: (subview || '').trim().toLowerCase(), anchor: '' });
  }

  function setRepo(repo) {
    return update({ repo: (repo || '').trim() });
  }

  function setWindow(win) {
    const w = VALID_WINDOWS.has(win) ? win : '24h';
    return update({ window: w });
  }

  function setSearch(q) {
    return update({ search: String(q ?? '') });
  }

  function toggleAutoRefresh() {
    return update({ autoRefresh: !state.autoRefresh });
  }

  function setOverview(overview) {
    if (!overview || typeof overview !== 'object') return getState();
    const mode = overview.mode === 'memory-serve' ? 'memory-serve' : 'multi-repo';
    const patch = {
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

  function subscribe(fn) {
    listeners.add(fn);
    return () => listeners.delete(fn);
  }

  return {
    getState,
    update,
    navigate,
    restore,
    setTraceParams,
    setSubview,
    setRepo,
    setWindow,
    setSearch,
    toggleAutoRefresh,
    setOverview,
    subscribe,
  };
}
