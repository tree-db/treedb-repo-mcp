import {
  VALID_VIEWS,
  activeNavId,
  buildURL,
  createStore,
  historyMode,
  isViewVisibleInMode,
  navTarget,
  parseRoute,
  viewHeading,
} from './state.js';
import {
  batch,
  createPollController,
  del,
  get,
  post,
} from './api.js';
import * as components from './components.js';
import { headerModel, pillDestination, showsFleetSummary } from './header-model.js';

const { el, clearAndAppend, fmtTokens, relTime, copyToClipboard, paletteIcon } = components;

// Pages made with React, built from web/dashboard. The others are in views/.
const BUILT_VIEWS = new Set(['agents', 'compute', 'home', 'issues', 'knowledge', 'messages', 'repos', 'runs', 'settings', 'telemetry']);
const loadedViewModules = new Map();
const loadedViewCSS = new Set();

function loadViewCSS(viewId) {
  if (loadedViewCSS.has(viewId)) return;
  loadedViewCSS.add(viewId);
  const link = document.createElement('link');
  link.rel = 'stylesheet';
  link.href = `/dashboard/app/views/${viewId}.css`;
  document.head.appendChild(link);
}

async function loadViewModule(viewId) {
  loadViewCSS(viewId);
  if (loadedViewModules.has(viewId)) return loadedViewModules.get(viewId);
  const mod = await import(BUILT_VIEWS.has(viewId) ? `./built/${viewId}.js` : `./views/${viewId}.js`);
  const def = mod.default || mod;
  loadedViewModules.set(viewId, def);
  return def;
}

function initShell() {
  const initialRoute = parseRoute(location.pathname, location.search, location.hash);
  const store = createStore(initialRoute);

  const viewRoot = document.getElementById('viewRoot');
  const viewHeadingEl = document.getElementById('viewHeading');
  const primaryNav = document.getElementById('primaryNav');
  const modeBadge = document.getElementById('modeBadge');
  const headerHealthPill = document.getElementById('headerHealthPill');
  const autoRefreshToggle = document.getElementById('autoRefreshToggle');
  const autoRefreshDot = document.getElementById('autoRefreshDot');
  const autoRefreshLabel = document.getElementById('autoRefreshLabel');
  const syncStatus = document.getElementById('syncStatus');
  const manualRefreshBtn = document.getElementById('manualRefreshBtn');
  const themeToggle = document.getElementById('themeToggle');
  const settingsLink = document.getElementById('settingsLink');
  const globalSearch = document.getElementById('globalSearch');
  const searchKbdHint = document.getElementById('searchKbdHint');
  const searchClearBtn = document.getElementById('searchClearBtn');
  const searchSummary = document.getElementById('searchSummary');
  const globalRepo = document.getElementById('globalRepo');
  const globalWindow = document.getElementById('globalWindow');
  const clearScopeBtn = document.getElementById('clearScopeBtn');
  const copyLinkBtn = document.getElementById('copyLinkBtn');
  const triageStrip = document.getElementById('triageStrip');
  const fleetKpiBar = document.getElementById('fleetKpiBar');
  const toastRegion = document.getElementById('toastRegion');

  let activeModule = null;
  let activeController = null;
  let lastUpdatedMs = 0;
  let lastElapsedMs = 0;
  let refreshPhase = 'idle';
  let viewLoaded = false;
  let anchorPending = true;
  let anchorShown = false; // the page went to the section, and nobody has scrolled since
  let rendered = false; // the view shows what the address asks for
  let manualFreshPending = false;
  let editPauseDepth = 0;
  let syncedState = null;
  let restoringHistory = false;

  function emitToast(message, tone = 'info') {
    if (!toastRegion || !message) return;
    const item = el('div', { class: `toast toast-${tone}` },
      el('span', null, message),
      el('button', { type: 'button', class: 'toast-close', 'aria-label': 'Dismiss', onClick: () => item.remove() }, '×'),
    );
    toastRegion.appendChild(item);
    setTimeout(() => { if (item.isConnected) item.remove(); }, 4500);
  }

  function isUserEditing() {
    if (editPauseDepth > 0) return true;
    const active = document.activeElement;
    if (!active) return false;
    if (active === globalSearch) return false;
    const tag = active.tagName;
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') {
      return Boolean(active.closest('form, .compose-panel'));
    }
    return false;
  }

  function pauseAutoRefreshWhileEditing(formEl) {
    if (!formEl) return () => {};
    const onFocusIn = () => { editPauseDepth++; };
    const onFocusOut = () => { editPauseDepth = Math.max(0, editPauseDepth - 1); };
    formEl.addEventListener('focusin', onFocusIn);
    formEl.addEventListener('focusout', onFocusOut);
    return () => {
      formEl.removeEventListener('focusin', onFocusIn);
      formEl.removeEventListener('focusout', onFocusOut);
    };
  }

  function setSearchSummary(shown, total, unit = '') {
    if (!searchSummary) return;
    if (total === undefined || total === null || (shown === total && !store.getState().search.trim())) {
      searchSummary.textContent = '';
      delete searchSummary.dataset.empty;
      return;
    }
    const suffix = unit ? ` ${unit}` : '';
    searchSummary.textContent = `Showing ${shown} of ${total}${suffix}`;
    if (shown === 0) searchSummary.dataset.empty = 'true';
    else delete searchSummary.dataset.empty;
  }

  function updateSyncLabel() {
    if (!syncStatus) return;
    if (refreshPhase !== 'idle' || !lastUpdatedMs) return;
    const rel = relTime(lastUpdatedMs);
    syncStatus.textContent = `Updated ${rel}`;
    const local = new Date(lastUpdatedMs).toLocaleTimeString();
    syncStatus.title = lastElapsedMs > 0 ? `Updated ${local} · ${Math.round(lastElapsedMs)}ms` : `Updated ${local}`;
  }

  function syncChromeFromState(st, changed = {}) {
    const standalone = st.mode === 'memory-serve';
    if (modeBadge) {
      modeBadge.textContent = standalone ? 'Memory & Coordination' : 'Control Plane';
      modeBadge.hidden = !standalone; // the full list of page links needs the room
    }
    const heading = viewHeading(st);
    if (viewHeadingEl) viewHeadingEl.textContent = heading;
    document.title = `${heading} · TreeDB.ai`;

    // Nav links (keep href in sync with current scope for Cmd/Ctrl-click new tabs)
    if (primaryNav) {
      for (const a of [...primaryNav.querySelectorAll('.app-nav-link'), ...(settingsLink ? [settingsLink] : [])]) {
        const dest = navTarget(a.dataset.view, st);
        a.hidden = !isViewVisibleInMode(dest.view, st.mode);
        a.href = buildURL(location.pathname, { ...st, ...dest, anchor: '', params: {} });
        if (a.dataset.view === activeNavId(st)) {
          a.setAttribute('aria-current', 'page');
          if (a !== settingsLink && typeof primaryNav.scrollLeft === 'number' && typeof a.offsetLeft === 'number') {
            const left = a.offsetLeft;
            const right = left + (a.offsetWidth || 0);
            if (left < primaryNav.scrollLeft) primaryNav.scrollLeft = left;
            else if (right > primaryNav.scrollLeft + (primaryNav.clientWidth || 0)) {
              primaryNav.scrollLeft = Math.max(0, right - (primaryNav.clientWidth || 0));
            }
          }
        } else {
          a.removeAttribute('aria-current');
        }
      }
    }
    // Follow the view at once, before its data loads, so the summary does not flash.
    if (fleetKpiBar) fleetKpiBar.hidden = !showsFleetSummary(st.view);
    if (triageStrip && !showsFleetSummary(st.view)) triageStrip.hidden = true;
    if (headerHealthPill?.dataset.kind) {
      headerHealthPill.href = buildURL(location.pathname, { ...st, ...pillDestination(headerHealthPill.dataset.kind) });
    }
    if (fleetKpiBar) {
      for (const card of fleetKpiBar.querySelectorAll('.kpi-card')) {
        if (!card.dataset.kpiDest) continue;
        try {
          const dest = JSON.parse(card.dataset.kpiDest);
          card.href = buildURL(location.pathname, { ...st, ...dest });
        } catch {}
      }
    }

    // Live sync control
    if (autoRefreshToggle && autoRefreshDot && autoRefreshLabel) {
      autoRefreshToggle.setAttribute('aria-pressed', String(st.autoRefresh));
      autoRefreshDot.className = st.autoRefresh ? 'sdot ok' : 'sdot warn';
      autoRefreshLabel.textContent = st.autoRefresh ? 'Auto: On' : 'Auto: Off';
    }

    // Search & scope inputs
    if (globalSearch && globalSearch.value !== st.search) {
      globalSearch.value = st.search;
    }
    if (searchClearBtn) searchClearBtn.hidden = !st.search;
    if (searchKbdHint) searchKbdHint.hidden = Boolean(st.search);
    if (globalRepo && globalRepo.value !== st.repo) globalRepo.value = st.repo;
    if (globalWindow && globalWindow.value !== st.window) globalWindow.value = st.window;
    if (clearScopeBtn) {
      clearScopeBtn.hidden = !(st.repo || st.window !== '24h' || st.search);
    }

    // URL sync
    const targetURL = buildURL(location.pathname, st);
    if (location.pathname + location.search + location.hash !== targetURL) {
      // Learning the server's mode can move the page off a hidden view. That is not a step to go Back to.
      const automatic = restoringHistory || 'overview' in changed;
      const mode = automatic ? 'replace' : historyMode(syncedState, st);
      if (mode === 'push') history.pushState(null, '', targetURL);
      else history.replaceState(null, '', targetURL);
    }
    syncedState = st;
  }

  function populateRepoDropdown(overview) {
    if (!globalRepo || !overview) return;
    const repos = Array.isArray(overview.repos_list) ? overview.repos_list : [];
    const current = store.getState().repo;
    const opts = [el('option', { value: '' }, repos.length ? `All projects (${repos.length})` : 'All projects')];
    for (const r of repos) {
      const name = typeof r === 'string' ? r : r.name;
      if (!name) continue;
      opts.push(el('option', { value: name }, name));
    }
    if (current && !repos.some((r) => (typeof r === 'string' ? r : r.name) === current)) {
      opts.push(el('option', { value: current }, current));
    }
    clearAndAppend(globalRepo, opts);
    globalRepo.value = current;
  }

  function renderTriageAndKPIs(overview) {
    if (!overview) return;
    const standalone = overview.mode === 'memory-serve';
    const agents = overview.agents || {};
    const compute = overview.compute || {};
    const leases = overview.leases || {};
    const messages = overview.messages || {};
    const activity = overview.activity || {};
    const staleLeases = Number(leases.stale_count || 0);
    const model = headerModel(overview, store.getState().view);
    const openAlert = () => navigate('repos', { subview: 'storage', anchor: 'storageHygieneSection' });

    if (headerHealthPill) {
      const { pill } = model;
      headerHealthPill.hidden = !pill;
      if (pill) {
        const dest = pillDestination(pill.kind);
        headerHealthPill.dataset.kind = pill.kind;
        headerHealthPill.className = `app-health-pill tone-${pill.tone}`;
        headerHealthPill.textContent = pill.text;
        headerHealthPill.href = buildURL(location.pathname, { ...store.getState(), ...dest });
        headerHealthPill.onclick = (ev) => {
          if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
          ev.preventDefault();
          navigate(dest.view, { subview: dest.subview, anchor: dest.anchor });
        };
      }
    }

    if (triageStrip) {
      triageStrip.hidden = !model.showStrip;
      clearAndAppend(triageStrip, model.alerts.map((a) =>
        el('div', { class: 'triage-item alert-sample' },
          paletteIcon('warning', 16),
          el('span', null, a.text),
          el('button', { type: 'button', class: 'button outline btn-sm', onClick: openAlert }, 'Inspect'),
        ),
      ));
    }

    // Clickable <a class="kpi-card"> ribbon, shown on the Agents view only
    if (fleetKpiBar) {
      fleetKpiBar.hidden = !model.showRibbon;
      const blockedCount = Number(agents.blocked_count || 0);
      const activeHint = blockedCount > 0
        ? `${blockedCount} blocked · ${agents.working_count || 0} working · ${agents.push_connected_count || 0} live`
        : `${agents.working_count || 0} working · ${agents.push_connected_count || 0} live`;
      const kpiItems = [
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
      if (!standalone) {
        const cachePct = Number(agents.token_input_total || 0) > 0
          ? `${Number(agents.token_cache_hit_pct || 0).toFixed(1)}%`
          : '—';
        kpiItems.push(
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
      fleetKpiBar.dataset.cols = String(kpiItems.length);
      const cards = kpiItems.map((k) => {
        const kpiDest = {
          view: k.view,
          subview: k.subview || '',
          anchor: k.anchor || '',
          params: k.params ? { ...k.params } : {},
        };
        const href = buildURL(location.pathname, { ...store.getState(), ...kpiDest });
        return el('a', {
          class: 'swatch kpi-card',
          href,
          'data-kpi-dest': JSON.stringify(kpiDest),
          onClick: (ev) => {
            if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
            ev.preventDefault();
            navigate(k.view, { subview: k.subview || '', anchor: k.anchor || '', params: k.params || {} });
          },
        },
          el('span', { class: 'kpi-label' }, k.label),
          el('strong', { class: 'kpi-value tabular' }, k.value),
          el('span', { class: `kpi-hint tone-${k.tone || 'neutral'}` }, k.hint),
        );
      });
      clearAndAppend(fleetKpiBar, cards);
    }
  }

  function buildOverviewPath(fresh = false) {
    const st = store.getState();
    const sp = new URLSearchParams();
    if (st.repo) sp.set('repo', st.repo);
    if (st.window) sp.set('window', st.window);
    if (fresh) sp.set('fresh', '1');
    const qs = sp.toString();
    return '/api/overview' + (qs ? '?' + qs : '');
  }

  async function refreshOverview(signal, fresh = false) {
    const { repo, overview: before } = store.getState();
    const answer = await get(buildOverviewPath(fresh), { signal });
    if (signal?.aborted) return null;
    const ov = { ...answer, asked_repo: repo }; // the server answers with the newest name of the project
    store.setOverview(ov);
    populateRepoDropdown(ov);
    renderTriageAndKPIs(ov);
    if (!before) await activeModule?.onOverview?.(buildCtx(), signal); // a page can have to ask again
    return ov;
  }

  function buildCtx() {
    return {
      root: viewRoot,
      state: store.getState(),
      api: { get, post, del, batch },
      ui: {
        ...components,
        emitToast,
        setSearchSummary,
        setSubview: (sub) => store.setSubview(sub),
        navigate,
        setTraceParams: (traceId, patch) => store.setTraceParams(traceId, patch),
        refresh: () => void poll.runNow(), // the way for a page to try again: it is cancelled like any other refresh
        refreshOverview: () => refreshOverview(activeController?.signal),
        pauseAutoRefreshWhileEditing,
      },
    };
  }

  // Go to the section that the address names, once it is there. Neither a later refresh
  // nor a late one may pull back somebody who has scrolled.
  function scrollToAnchor() {
    const { anchor } = store.getState();
    const target = anchorPending && rendered && anchor && document.getElementById(anchor);
    if (!target || !target.getClientRects().length) return; // not there yet, or in a hidden tab
    anchorPending = false;
    anchorShown = true;
    target.scrollIntoView({ block: 'start' });
  }

  function navigate(view, opts) {
    anchorPending = true;
    store.navigate(view, opts);
    scrollToAnchor();
  }

  async function activateAndRefresh(isViewChange = false) {
    activeController?.abort();
    const controller = new AbortController();
    activeController = controller;

    const st = store.getState();
    const started = performance.now();
    refreshPhase = 'loading';
    if (syncStatus) {
      syncStatus.removeAttribute('data-error');
      syncStatus.textContent = lastUpdatedMs ? 'Refreshing…' : 'Loading…';
    }
    if (viewRoot) viewRoot.setAttribute('aria-busy', 'true');

    try {
      if (isViewChange || !activeModule || activeModule.id !== st.view) {
        if (activeModule && typeof activeModule.unmount === 'function') {
          try { activeModule.unmount(buildCtx()); } catch {}
        }
        viewLoaded = false;
        setSearchSummary(0, null);
        if (viewRoot) clearAndAppend(viewRoot, components.skeletonRows(3));
        const mod = await loadViewModule(st.view);
        if (controller.signal.aborted) return;
        activeModule = mod;
        if (globalSearch && mod.searchPlaceholder) {
          globalSearch.placeholder = mod.searchPlaceholder;
        }
        if (typeof mod.mount === 'function') {
          await mod.mount(buildCtx());
        }
      }

      if (controller.signal.aborted) return;
      const useFresh = manualFreshPending;
      manualFreshPending = false;
      const refreshView = async () => {
        await activeModule?.refresh?.(buildCtx(), controller.signal);
        if (controller.signal.aborted) return;
        rendered = true;
        scrollToAnchor();
      };
      await Promise.all([refreshOverview(controller.signal, useFresh), refreshView()]);

      if (controller.signal.aborted) return;
      viewLoaded = true;
      lastUpdatedMs = Date.now();
      lastElapsedMs = performance.now() - started;
      refreshPhase = 'idle';
      updateSyncLabel();
    } catch (err) {
      if (controller.signal.aborted) return;
      refreshPhase = 'error';
      if (syncStatus) {
        syncStatus.dataset.error = 'true';
        syncStatus.textContent = lastUpdatedMs
          ? `Refresh failed · last ${relTime(lastUpdatedMs)}`
          : 'Could not load view';
      }
      if (!viewLoaded && viewRoot) {
        if (activeModule && typeof activeModule.unmount === 'function') {
          try { activeModule.unmount(buildCtx()); } catch {}
        }
        activeModule = null;
        anchorPending ||= anchorShown; // the section is gone again
        clearAndAppend(viewRoot, components.errorState(err?.message || 'Request failed', () => poll.runNow()));
      }
    } finally {
      if (activeController === controller && viewRoot) {
        viewRoot.setAttribute('aria-busy', 'false');
      }
    }
  }

  let viewChangedPending = true;
  const poll = createPollController({
    intervalMs: 15000,
    isPaused: () => !store.getState().autoRefresh || document.hidden || isUserEditing(),
    onTick: async () => {
      const isChange = viewChangedPending;
      viewChangedPending = false;
      await activateAndRefresh(isChange);
    },
  });

  store.subscribe((st, changed) => {
    syncChromeFromState(st, changed);
    if ('spanParam' in changed && activeModule?.id === st.view && activeModule.onSpanChange) {
      // The open trace already holds every span, so nothing needs to be fetched.
      activeModule.onSpanChange(buildCtx());
    } else if ('view' in changed) {
      renderTriageAndKPIs(st.overview);
      viewChangedPending = true;
      rendered = false;
      activeController?.abort();
      void poll.runNow();
    } else if ('subview' in changed || 'repo' in changed || 'window' in changed || 'params' in changed || 'spanParam' in changed) {
      rendered = false;
      activeController?.abort();
      void poll.runNow();
    } else if ('search' in changed) {
      if (activeModule && typeof activeModule.onSearch === 'function') {
        activeModule.onSearch(buildCtx(), st.search);
      }
    }
    if ('anchor' in changed) {
      anchorPending = true;
      scrollToAnchor();
    }
  });
  const stopAnchor = () => { anchorPending = false; anchorShown = false; };
  window.addEventListener('wheel', stopAnchor, { passive: true });
  window.addEventListener('touchmove', stopAnchor, { passive: true });
  window.addEventListener('keydown', (ev) => {
    // Only keys that scroll the page: not in a field, and Space not on a button.
    if (ev.defaultPrevented || ev.target.closest?.('input, textarea, select')) return;
    if (ev.key === ' ' && ev.target.closest?.('button, summary')) return;
    if (['ArrowUp', 'ArrowDown', 'PageUp', 'PageDown', 'Home', 'End', ' '].includes(ev.key)) stopAnchor();
  });

  // Wire nav clicks (SPA transitions; allow Cmd/Ctrl-click new tab)
  for (const nav of [primaryNav, settingsLink]) {
    nav?.addEventListener('click', (ev) => {
      const link = ev.target.closest?.('.app-nav-link, .app-settings-link');
      if (!link || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
      ev.preventDefault();
      const dest = navTarget(link.dataset.view, store.getState());
      store.navigate(dest.view, { subview: dest.subview });
    });
  }

  // Back and Forward: the URL is already right, so follow it without adding a step.
  window.addEventListener('popstate', () => {
    restoringHistory = true;
    try {
      store.restore(parseRoute(location.pathname, location.search, location.hash));
    } finally {
      restoringHistory = false;
    }
  });

  // Live-sync toggle & manual refresh (bypasses /api/overview 3s SWR cache)
  autoRefreshToggle?.addEventListener('click', () => store.toggleAutoRefresh());
  manualRefreshBtn?.addEventListener('click', () => {
    manualFreshPending = true;
    void poll.runNow();
  });

  // Theme toggle
  themeToggle?.addEventListener('click', () => {
    const next = document.documentElement.dataset.theme === 'light' ? 'dark' : 'light';
    document.documentElement.dataset.theme = next;
    try { localStorage.setItem('treedb-theme', next); } catch {}
  });

  // Global search + keyboard shortcuts (/ focuses search, Escape clears)
  globalSearch?.addEventListener('input', () => store.setSearch(globalSearch.value));
  searchClearBtn?.addEventListener('click', () => {
    store.setSearch('');
    globalSearch?.focus();
  });
  document.addEventListener('keydown', (ev) => {
    if (ev.key === '/' && !ev.metaKey && !ev.ctrlKey && !ev.altKey) {
      const tag = document.activeElement?.tagName;
      if (tag !== 'INPUT' && tag !== 'TEXTAREA' && tag !== 'SELECT') {
        ev.preventDefault();
        globalSearch?.focus();
      }
    } else if (ev.key === 'Escape' && document.activeElement === globalSearch && globalSearch.value) {
      store.setSearch('');
    }
  });

  // Global scope controls
  globalRepo?.addEventListener('change', () => store.setRepo(globalRepo.value));
  globalWindow?.addEventListener('change', () => store.setWindow(globalWindow.value));
  clearScopeBtn?.addEventListener('click', () => {
    store.update({ repo: '', window: '24h', search: '' });
  });
  copyLinkBtn?.addEventListener('click', async () => {
    const ok = await copyToClipboard(location.href);
    emitToast(ok ? 'Copied shareable dashboard link' : 'Copy failed', ok ? 'ok' : 'danger');
  });

  // Expose read-only navigation hook for D11 automated multi-view / dark+light auditing
  window.__treedbNavigate = (view, opts = {}) => {
    if (opts && (opts.theme === 'dark' || opts.theme === 'light')) {
      document.documentElement.dataset.theme = opts.theme;
      try { localStorage.setItem('treedb-theme', opts.theme); } catch {}
    }
    if (view && VALID_VIEWS.includes(view)) {
      store.navigate(view, opts);
    }
    return store.getState();
  };

  syncChromeFromState(store.getState());
  void poll.runNow();
  poll.start();
  setInterval(updateSyncLabel, 5000);
}

if (typeof document !== 'undefined') {
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', initShell, { once: true });
  } else {
    initShell();
  }
}
