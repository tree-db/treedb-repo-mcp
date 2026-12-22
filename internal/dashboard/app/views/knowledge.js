// Knowledge & Activity View (Wave 3D / D7 #472)
// Sub-tab 1: Evergreen Knowledge Base & [STALE CODE] Drift Explorer (#memoryPanel)
// Sub-tab 2: Unified Activity Log (#turnsSection)

import { tableArea } from '../components.js';

const KB_PAGE_SIZE = 25;
const KB_FETCH_LIMIT = 200;
const LOG_PAGE_SIZE = 30;

const VALID_KINDS = Object.freeze([
  { value: 'architecture', label: 'Architecture' },
  { value: 'invariant', label: 'Invariant' },
  { value: 'decision', label: 'Decision' },
  { value: 'gotcha', label: 'Gotcha' },
  { value: 'runbook', label: 'Runbook' },
  { value: 'preference', label: 'Preference' },
  { value: 'fact', label: 'Fact' },
  { value: 'procedure', label: 'Procedure' },
]);

// Backend Recall() rejects tier="all" and silently returns empty.
// Empty string means evergreen KB (excluding handoffs).
const VALID_TIERS = Object.freeze([
  { value: '', label: 'Evergreen KB (Excl. Handoffs)' },
  { value: 'semantic', label: 'Semantic' },
  { value: 'episodic', label: 'Episodic' },
  { value: 'procedural', label: 'Procedural' },
  { value: 'handoff', label: 'Handoff' },
]);

const VALID_TIER_SET = new Set(['semantic', 'episodic', 'procedural', 'handoff']);

const VALID_VERIFICATIONS = Object.freeze([
  { value: '', label: 'All Verification' },
  { value: 'owner_confirmed', label: 'Owner Confirmed' },
  { value: 'test_verified', label: 'Test Verified' },
  { value: 'pr_merged', label: 'PR Merged' },
  { value: 'unverified', label: 'Unverified' },
]);

const LOG_TYPES_FULL = Object.freeze([
  { value: '', label: 'All Types' },
  { value: 'checkpoint', label: 'Checkpoint' },
  { value: 'handoff', label: 'Handoff' },
  { value: 'lease', label: 'Lease' },
  { value: 'embed', label: 'Embed' },
]);

const LOG_STATUSES = Object.freeze([
  { value: '', label: 'All Statuses' },
  { value: 'working', label: 'working' },
  { value: 'done', label: 'done' },
  { value: 'blocked', label: 'blocked' },
  { value: 'idle', label: 'idle' },
  { value: 'failed', label: 'failed' },
  { value: 'active', label: 'active' },
  { value: 'stale', label: 'stale' },
  { value: 'overridden', label: 'overridden' },
  { value: 'released', label: 'released' },
]);

function isStandaloneMode(state) {
  return state?.mode === 'memory-serve' || state?.overview?.mode === 'memory-serve';
}

function getRepoNames(overview) {
  const list = Array.isArray(overview?.repos_list) ? overview.repos_list : [];
  const names = [];
  const seen = new Set();
  for (const item of list) {
    const name = typeof item === 'string' ? item.trim() : String(item?.name || '').trim();
    if (!name || name === 'global' || seen.has(name)) continue;
    seen.add(name);
    names.push(name);
  }
  return names;
}

function verificationTone(status) {
  switch (String(status || '').toLowerCase()) {
    case 'owner_confirmed':
    case 'pr_merged':
    case 'test_verified':
      return 'ok';
    case 'unverified':
    case '':
      return 'warn';
    default:
      return 'neutral';
  }
}

function logStatusTone(status) {
  switch (String(status || '').toLowerCase()) {
    case 'done':
    case 'active':
    case 'released':
      return 'ok';
    case 'working':
      return 'info';
    case 'stale':
    case 'idle':
    case 'overridden':
      return 'warn';
    case 'blocked':
    case 'failed':
      return 'danger';
    default:
      return 'neutral';
  }
}

function logTypeBadgeClass(type) {
  switch (String(type || '').toLowerCase()) {
    case 'checkpoint':
      return 'badge badge-info';
    case 'handoff':
      return 'badge badge-warn';
    case 'lease':
      return 'badge badge-ok';
    case 'embed':
      return 'badge';
    default:
      return 'badge';
  }
}

// The request is capped, and so is each memory store, so show "+" for a minimum.
function memoryTotal(rows, summary, filtered) {
  const total = filtered ? rows.length : Math.max(rows.length, Number(summary?.total) || 0);
  const more = summary?.truncated || (filtered && rows.length >= KB_FETCH_LIMIT);
  return more ? `${total}+` : total;
}

function buildMemoriesURL(kbFilters, search) {
  const sp = new URLSearchParams();
  if (kbFilters.repo) sp.set('repo', kbFilters.repo);
  if (kbFilters.kind) sp.set('kind', kbFilters.kind);
  if (kbFilters.tier && VALID_TIER_SET.has(kbFilters.tier)) {
    sp.set('tier', kbFilters.tier);
  }
  if (kbFilters.verification) sp.set('verification', kbFilters.verification);
  if (kbFilters.staleOnly) sp.set('stale_only', 'true');
  const q = String(search || '').trim();
  if (q) sp.set('q', q);
  sp.set('limit', String(KB_FETCH_LIMIT));
  const qs = sp.toString();
  return '/api/memories' + (qs ? '?' + qs : '');
}

function buildActivityLogURL(logFilters, state, { csv = false } = {}) {
  const sp = new URLSearchParams();
  const repo = String(state?.repo || '').trim();
  if (repo) sp.set('repo', repo);

  const standalone = isStandaloneMode(state);
  const type = String(logFilters.type || '').trim().toLowerCase();
  if (type && !(standalone && type === 'embed')) {
    sp.set('type', type);
  }
  const status = String(logFilters.status || '').trim().toLowerCase();
  if (status) sp.set('status', status);

  // Exact backend query param is agent= (never agent_id=).
  const agent = String(logFilters.agent || '').trim();
  if (agent) sp.set('agent', agent);

  const win = String(state?.window || '').trim().toLowerCase();
  if (win && win !== 'all') {
    sp.set('window', win);
  }

  const q = String(state?.search || '').trim();
  if (q) sp.set('q', q);

  sp.set('limit', '200');
  if (csv) {
    sp.set('format', 'csv');
  }
  const qs = sp.toString();
  return '/api/activity-log' + (qs ? '?' + qs : '');
}

function previewText(str, maxLen = 180) {
  const clean = String(str || '').replace(/\s+/g, ' ').trim();
  if (clean.length <= maxLen) return clean;
  return clean.slice(0, maxLen - 1) + '…';
}

function createViewInstance() {
  let ctxRef = null;
  let activeTab = 'kb';
  let localController = null;
  let mountGen = 0;
  let searchTimer = null;
  let lastGlobalRepo = '';
  const cleanups = [];

  // Knowledge Base state
  const kbFilters = {
    repo: '',
    kind: '',
    tier: '',
    verification: '',
    staleOnly: false,
  };
  let kbData = null; // { memories, summary }
  let kbVisibleCount = KB_PAGE_SIZE;
  const kbExpanded = new Set();
  const kbDriftOpen = new Set();
  const kbInvalidating = new Map(); // memory ID -> the reason typed so far
  let kbAddOpen = false;
  let kbConsolidateResult = null;
  let kbConsolidateError = '';

  // Activity Log state
  const logFilters = {
    type: '',
    status: '',
    agent: '',
  };
  let logData = null; // { entries, counts }
  let logVisibleCount = LOG_PAGE_SIZE;
  const logExpandedFiles = new Set();

  // DOM references
  let dom = null;

  function resolveTabFromState(state) {
    return String(state?.subview || '').trim().toLowerCase() === 'log' ? 'log' : 'kb';
  }

  function abortInFlight() {
    if (localController) {
      localController.abort();
      localController = null;
    }
  }

  function createRequestSignal(outerSignal) {
    abortInFlight();
    const ctrl = new AbortController();
    localController = ctrl;
    let onOuterAbort = null;
    if (outerSignal) {
      if (outerSignal.aborted) {
        ctrl.abort(outerSignal.reason);
      } else {
        onOuterAbort = () => ctrl.abort(outerSignal.reason);
        outerSignal.addEventListener('abort', onOuterAbort, { once: true });
      }
    }
    const release = () => {
      if (outerSignal && onOuterAbort) {
        outerSignal.removeEventListener('abort', onOuterAbort);
      }
      if (localController === ctrl) localController = null;
    };
    return { signal: ctrl.signal, release };
  }

  function syncTabDOM() {
    if (!dom) return;
    const isKB = activeTab === 'kb';
    dom.tabKB.setAttribute('aria-selected', String(isKB));
    dom.tabLog.setAttribute('aria-selected', String(!isKB));
    dom.kbPanel.hidden = !isKB;
    dom.logPanel.hidden = isKB;
  }

  function populateKBRepoOptions() {
    if (!dom || !ctxRef) return;
    const { el, clearAndAppend } = ctxRef.ui;
    const repos = getRepoNames(ctxRef.state.overview);

    // Filter scope dropdown: All Repos & Global, global, + mounted repos
    const curFilter = kbFilters.repo;
    const filterOpts = [
      el('option', { value: '' }, 'All Repos & Global'),
      el('option', { value: 'global' }, 'global'),
      ...repos.map((r) => el('option', { value: r }, r)),
    ];
    if (curFilter && curFilter !== 'global' && !repos.includes(curFilter)) {
      filterOpts.push(el('option', { value: curFilter }, curFilter));
    }
    clearAndAppend(dom.kbRepoSelect, filterOpts);
    dom.kbRepoSelect.value = curFilter;

    // Add Knowledge form repo dropdown: global + mounted repos
    const curAdd = dom.addRepoSelect.value || kbFilters.repo || 'global';
    const addOpts = [
      el('option', { value: 'global' }, 'global'),
      ...repos.map((r) => el('option', { value: r }, r)),
    ];
    if (curAdd && curAdd !== 'global' && !repos.includes(curAdd)) {
      addOpts.push(el('option', { value: curAdd }, curAdd));
    }
    clearAndAppend(dom.addRepoSelect, addOpts);
    dom.addRepoSelect.value = curAdd;
  }

  function syncLogTypeOptions() {
    if (!dom || !ctxRef) return;
    const { el, clearAndAppend } = ctxRef.ui;
    const standalone = isStandaloneMode(ctxRef.state);
    if (standalone && logFilters.type === 'embed') {
      logFilters.type = '';
    }
    const opts = LOG_TYPES_FULL
      .filter((t) => !(standalone && t.value === 'embed'))
      .map((t) => el('option', { value: t.value }, t.label));
    clearAndAppend(dom.logTypeSelect, opts);
    dom.logTypeSelect.value = logFilters.type;
  }

  function updateCSVExportHref() {
    if (!dom || !ctxRef) return;
    dom.logCsvLink.href = buildActivityLogURL(logFilters, ctxRef.state, { csv: true });
  }

  function showKBErrorBanner(msg) {
    if (!dom || !ctxRef) return;
    const { el, clearAndAppend } = ctxRef.ui;
    if (!msg) {
      dom.kbErrorBanner.hidden = true;
      clearAndAppend(dom.kbErrorBanner);
      return;
    }
    dom.kbErrorBanner.hidden = false;
    clearAndAppend(
      dom.kbErrorBanner,
      el('span', { class: 'kb-inline-err-text' }, msg),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        'data-kb-retry': 'true',
        onClick: () => { void fetchActiveTab(ctxRef); },
      }, 'Retry'),
    );
  }

  function showLogErrorBanner(msg) {
    if (!dom || !ctxRef) return;
    const { el, clearAndAppend } = ctxRef.ui;
    if (!msg) {
      dom.logErrorBanner.hidden = true;
      clearAndAppend(dom.logErrorBanner);
      return;
    }
    dom.logErrorBanner.hidden = false;
    clearAndAppend(
      dom.logErrorBanner,
      el('span', { class: 'kb-inline-err-text' }, msg),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        'data-log-retry': 'true',
        onClick: () => { void fetchActiveTab(ctxRef); },
      }, 'Retry'),
    );
  }

  function renderConsolidateBanner() {
    if (!dom || !ctxRef) return;
    const { el, clearAndAppend, fmtDur } = ctxRef.ui;
    if (!kbConsolidateResult && !kbConsolidateError) {
      dom.kbConsolidateBanner.hidden = true;
      clearAndAppend(dom.kbConsolidateBanner);
      return;
    }
    dom.kbConsolidateBanner.hidden = false;
    const dismissBtn = el('button', {
      type: 'button',
      class: 'btn btn-ghost btn-sm',
      'aria-label': 'Dismiss consolidation summary',
      onClick: () => {
        kbConsolidateResult = null;
        kbConsolidateError = '';
        renderConsolidateBanner();
      },
    }, '×');

    if (kbConsolidateError) {
      dom.kbConsolidateBanner.className = 'kb-banner kb-banner-danger';
      clearAndAppend(
        dom.kbConsolidateBanner,
        el('div', { class: 'kb-banner-main' },
          el('strong', null, 'Consolidation failed: '),
          el('span', null, kbConsolidateError),
        ),
        dismissBtn,
      );
      return;
    }

    const r = kbConsolidateResult;
    const modeLabel = r.dry_run ? 'Dry-Run Preview' : 'Consolidation Complete';
    const targetRepo = r._repo || kbFilters.repo || 'global';
    const promoCount = Array.isArray(r.promotion_candidates) ? r.promotion_candidates.length : 0;
    const actions = Array.isArray(r.actions) ? r.actions : [];

    dom.kbConsolidateBanner.className = r.dry_run ? 'kb-banner kb-banner-info' : 'kb-banner kb-banner-ok';
    const statsLine = `${modeLabel} (${targetRepo}): scanned ${r.scanned ?? 0}, duplicates archived ${r.duplicates_archived ?? 0}, stale decayed ${r.stale_decayed ?? 0}, promotion candidates ${promoCount}${r.elapsed_ms ? ` · ${fmtDur(r.elapsed_ms)}` : ''}`;

    const children = [
      el('div', { class: 'kb-banner-main' },
        el('div', { class: 'kb-banner-title' }, statsLine),
        actions.length > 0
          ? el('ul', { class: 'kb-banner-actions' },
              ...actions.slice(0, 5).map((a) =>
                el('li', { class: 'mono' }, `${a.action || 'action'}: ${a.memory_id || ''}${a.reason ? ` (${a.reason})` : ''}`),
              ),
            )
          : null,
      ),
      dismissBtn,
    ];
    clearAndAppend(dom.kbConsolidateBanner, children);
  }

  function renderKBSummaryStrip(summary) {
    if (!dom || !ctxRef) return;
    const { el, clearAndAppend } = ctxRef.ui;
    if (!summary) {
      clearAndAppend(dom.kbSummaryStrip);
      return;
    }
    const items = [
      el('span', { class: 'badge tabular' }, `Total ${summary.total ?? 0}`),
      el('span', { class: 'badge badge-ok tabular' }, `Verified ${summary.verified_count ?? 0}`),
      el('span', { class: 'badge badge-warn tabular' }, `Unverified ${summary.unverified_count ?? 0}`),
      el('span', { class: 'badge tabular' }, `Linked code changed ${summary.stale_count ?? 0}`),
      el('span', { class: 'badge tabular' }, `Global ${summary.global_count ?? 0}`),
    ];
    if ((summary.injection_flagged_count || 0) > 0) {
      items.push(el('span', { class: 'badge badge-danger tabular' }, `Injection flagged ${summary.injection_flagged_count}`));
    }
    clearAndAppend(dom.kbSummaryStrip, items);
  }

  function renderKBTable() {
    if (!dom || !ctxRef) return;
    const {
      el, clearAndAppend, emptyState, renderPagination,
      statusDot, relTime, fmtLocalTime, githubRefLink,
    } = ctxRef.ui;

    const rows = Array.isArray(kbData?.memories) ? kbData.memories : [];
    renderKBSummaryStrip(kbData?.summary || null);

    if (rows.length === 0) {
      ctxRef.ui.setSearchSummary(0, 0, 'memories');
      clearAndAppend(
        dom.kbBody,
        emptyState(
          'No memories match the current filters',
          'Adjust scope, kind, tier, verification, or add a new evergreen knowledge entry.',
        ),
      );
      return;
    }

    const visible = rows.slice(0, kbVisibleCount);
    // Repo is a scope, not a filter: the server's summary already follows it.
    const filtered = Boolean(kbFilters.kind || kbFilters.tier || kbFilters.verification
      || kbFilters.staleOnly || String(ctxRef.state?.search || '').trim());
    const total = memoryTotal(rows, kbData?.summary, filtered);
    ctxRef.ui.setSearchSummary(visible.length, total, 'memories');

    const tbody = el('tbody');
    for (const m of visible) {
      const id = String(m.id || '');
      const repo = String(m.repo || 'global');
      const expanded = kbExpanded.has(id);
      const invalidating = kbInvalidating.has(id);

      // One quiet line when linked code changed; expands to the reason and files
      let driftBox = null;
      if (m.stale_code_warning) {
        const changed = Array.isArray(m.changed_paths) ? m.changed_paths : [];
        const files = changed.length > 0 ? ` (${changed.length} file${changed.length === 1 ? '' : 's'})` : '';
        driftBox = el('details', {
          class: 'kb-drift',
          open: kbDriftOpen.has(id),
          onToggle: (ev) => {
            if (ev.currentTarget.open) kbDriftOpen.add(id);
            else kbDriftOpen.delete(id);
          },
        },
          el('summary', { dataset: { drift: id } }, `Linked code changed${files}`),
          m.stale_code_reason ? el('div', { class: 'kb-drift-reason' }, m.stale_code_reason) : null,
          changed.length > 0
            ? el('div', { class: 'kb-chip-row' },
                ...changed.map((p) => el('span', { class: 'kb-chip mono' }, p)),
              )
            : null,
        );
      }

      // Expanded details drawer (full body, linked paths, linked symbols, short commit SHA)
      let detailBox = null;
      if (expanded) {
        const linkedPaths = Array.isArray(m.linked_paths) ? m.linked_paths : [];
        const linkedSymbols = Array.isArray(m.linked_symbols) ? m.linked_symbols : [];
        const tags = Array.isArray(m.tags) ? m.tags : [];
        const signals = Array.isArray(m.injection_signals) ? m.injection_signals : [];

        const shaNode = m.linked_commit_sha
          ? (githubRefLink(repo, m.linked_commit_sha) || el('span', { class: 'mono' }, String(m.linked_commit_sha).slice(0, 8)))
          : null;

        detailBox = el('div', { class: 'kb-detail-drawer' },
          el('div', { class: 'kb-full-body' }, String(m.body || '')),
          linkedPaths.length > 0
            ? el('div', { class: 'kb-detail-group' },
                el('span', { class: 'kb-detail-label' }, 'Linked files'),
                el('div', { class: 'kb-chip-row' },
                  ...linkedPaths.map((p) => el('span', { class: 'kb-chip mono' }, p)),
                ),
              )
            : null,
          linkedSymbols.length > 0
            ? el('div', { class: 'kb-detail-group' },
                el('span', { class: 'kb-detail-label' }, 'Symbols'),
                el('div', { class: 'kb-chip-row' },
                  ...linkedSymbols.map((s) => el('span', { class: 'kb-chip kb-chip-sym mono' }, s)),
                ),
              )
            : null,
          el('div', { class: 'kb-meta-row' },
            el('span', { class: 'muted mono' }, `id: ${id}`),
            shaNode ? el('span', { class: 'kb-meta-item' }, 'commit: ', shaNode) : null,
            m.source_agent_id ? el('span', { class: 'muted mono' }, `by: ${m.source_agent_id}`) : null,
            m.version ? el('span', { class: 'muted tabular' }, `v${m.version}`) : null,
            tags.length > 0 ? el('span', { class: 'muted mono' }, `tags: ${tags.join(', ')}`) : null,
          ),
          signals.length > 0
            ? el('div', { class: 'kb-detail-group' },
                el('span', { class: 'kb-detail-label' }, 'Injection signals'),
                el('div', { class: 'kb-chip-row' },
                  ...signals.map((sig) => el('span', { class: 'kb-chip kb-chip-stale mono' }, sig)),
                ),
              )
            : null,
        );
      }

      // Row title + badges + preview + drift + details
      const titleCell = el('td', { class: 'kb-col-title' },
        el('div', { class: 'kb-title-row' },
          el('strong', { class: 'kb-title-text' }, m.title || id),
          m.injection_warning
            ? el('span', {
                class: 'badge badge-danger',
                title: Array.isArray(m.injection_signals) ? m.injection_signals.join('; ') : 'Prompt-injection pattern flagged',
              }, '[injection]')
            : null,
          el('button', {
            type: 'button',
            class: 'btn btn-ghost btn-sm kb-expand-btn',
            'data-kb-expand': id,
            'aria-expanded': String(expanded),
            onClick: () => {
              if (kbExpanded.has(id)) kbExpanded.delete(id);
              else kbExpanded.add(id);
              renderKBTable();
            },
          }, expanded ? 'Hide' : 'Details'),
        ),
        !expanded && m.body ? el('p', { class: 'kb-body-preview muted' }, previewText(m.body)) : null,
        driftBox,
        detailBox,
      );

      const scopeCell = el('td', { class: 'kb-col-scope' },
        el('div', { class: 'mono kb-scope-repo' }, repo),
        m.namespace && m.namespace !== repo
          ? el('div', { class: 'muted mono kb-scope-ns' }, m.namespace)
          : null,
      );

      const kindCell = el('td', { class: 'kb-col-kind' },
        el('div', { class: 'kb-kind-stack' },
          el('span', { class: 'badge' }, m.kind || 'fact'),
          el('span', { class: 'muted mono kb-tier-label' }, m.tier || 'semantic'),
        ),
      );

      const verStatus = m.verification_status || 'unverified';
      const ts = m.updated_at || m.created_at;
      const verCell = el('td', { class: 'kb-col-ver' },
        el('div', { class: 'kb-ver-stack' },
          statusDot(verificationTone(verStatus), verStatus),
          el('span', { class: 'muted tabular kb-time-label', title: fmtLocalTime(ts) }, relTime(ts)),
        ),
      );

      // Per-row Verify & Invalidate (inline reason form)
      const actionNodes = [
        el('div', { class: 'kb-action-btns' },
          verStatus !== 'owner_confirmed'
            ? el('button', {
                type: 'button',
                class: 'btn btn-ghost btn-sm',
                'data-kb-verify': id,
                onClick: () => { void handleVerifyRow(m); },
              }, 'Verify')
            : el('span', { class: 'badge badge-ok kb-verified-tag' }, 'Confirmed'),
          el('button', {
            type: 'button',
            class: 'btn btn-danger btn-sm',
            'data-kb-invalidate': id,
            onClick: () => {
              if (kbInvalidating.has(id)) kbInvalidating.delete(id);
              else kbInvalidating.set(id, '');
              renderKBTable();
            },
          }, invalidating ? 'Cancel' : 'Invalidate'),
        ),
      ];

      if (invalidating) {
        const reasonInput = el('input', {
          type: 'text',
          class: 'kb-invalidate-input',
          placeholder: 'Reason (optional)',
          'aria-label': `Invalidation reason for ${m.title || id}`,
          'data-kb-invalidate-reason': id,
          onInput: () => kbInvalidating.set(id, reasonInput.value),
        });
        reasonInput.value = kbInvalidating.get(id);
        const invForm = el('form', {
          class: 'kb-invalidate-form',
          onSubmit: (ev) => {
            ev.preventDefault();
            void handleInvalidateRow(m, reasonInput.value);
          },
        },
          reasonInput,
          el('button', {
            type: 'submit',
            class: 'btn btn-danger btn-sm',
            'data-kb-invalidate-confirm': id,
          }, 'Confirm'),
        );
        actionNodes.push(invForm);
      }

      const actionsCell = el('td', { class: 'kb-col-actions' }, ...actionNodes);
      tbody.appendChild(el('tr', { dataset: { row: id } }, titleCell, scopeCell, kindCell, verCell, actionsCell));
    }

    const tableWrap = el('div', tableArea('Knowledge entries'),
      el('table', { class: 'data-table kb-table' },
        el('thead', null,
          el('tr', null,
            el('th', { scope: 'col', class: 'kb-col-title' }, 'Knowledge Entry'),
            el('th', { scope: 'col', class: 'kb-col-scope' }, 'Scope'),
            el('th', { scope: 'col', class: 'kb-col-kind' }, 'Kind / Tier'),
            el('th', { scope: 'col', class: 'kb-col-ver' }, 'Verification'),
            el('th', { scope: 'col', class: 'kb-col-actions' }, 'Actions'),
          ),
        ),
        tbody,
      ),
    );

    const pag = renderPagination(visible.length, rows.length, () => {
      kbVisibleCount += KB_PAGE_SIZE;
      renderKBTable();
    });

    // The request is capped, so say when more entries exist than can be shown here.
    const capNote = total !== rows.length
      ? el('div', { class: 'pagination-bar muted text-xs' },
        `Loaded the first ${rows.length} of ${total} memories. Search or filter to find the rest.`)
      : null;
    clearAndAppend(dom.kbBody, tableWrap, pag, capNote);
  }

  function renderLogCounts(counts) {
    if (!dom || !ctxRef) return;
    const { el, clearAndAppend } = ctxRef.ui;
    if (!counts) {
      clearAndAppend(dom.logCountsStrip);
      return;
    }
    const standalone = isStandaloneMode(ctxRef.state);
    const badges = [
      el('span', { class: 'badge tabular' }, `Total ${counts.total ?? 0}`),
      el('span', { class: 'badge badge-info tabular' }, `Checkpoints ${counts.checkpoint ?? 0}`),
      el('span', { class: 'badge badge-warn tabular' }, `Handoffs ${counts.handoff ?? 0}`),
      el('span', { class: 'badge badge-ok tabular' }, `Leases ${counts.lease ?? 0}`),
    ];
    if (!standalone) {
      badges.push(el('span', { class: 'badge tabular' }, `Embed ${counts.embed ?? 0}`));
    }
    clearAndAppend(dom.logCountsStrip, badges);
  }

  function renderLogTable() {
    if (!dom || !ctxRef) return;
    const {
      el, clearAndAppend, emptyState, renderPagination,
      statusDot, relTime, fmtLocalTime, githubRefLink,
    } = ctxRef.ui;

    const entries = Array.isArray(logData?.entries) ? logData.entries : [];
    renderLogCounts(logData?.counts || null);

    if (entries.length === 0) {
      ctxRef.ui.setSearchSummary(0, 0, 'entries');
      clearAndAppend(
        dom.logBody,
        emptyState(
          'No activity entries in this window',
          'Try widening the time window or clearing type, status, and agent filters.',
        ),
      );
      return;
    }

    const visible = entries.slice(0, logVisibleCount);
    ctxRef.ui.setSearchSummary(visible.length, entries.length, 'entries');

    const tbody = el('tbody');
    for (const entry of visible) {
      const id = String(entry.id || '');
      const ts = entry.created_at || entry.created_at_iso;
      const files = Array.isArray(entry.files_touched) ? entry.files_touched : [];
      const filesOpen = logExpandedFiles.has(id);

      const timeCell = el('td', { class: 'log-col-time tabular muted', title: fmtLocalTime(ts) }, relTime(ts));
      const typeCell = el('td', { class: 'log-col-type' },
        el('span', { class: logTypeBadgeClass(entry.type) }, entry.type || 'event'),
      );
      const agentCell = el('td', { class: 'log-col-agent mono' }, entry.agent_id || '—');

      const repoParts = [];
      if (entry.repo) repoParts.push(el('div', { class: 'mono log-repo' }, entry.repo));
      if (entry.branch) repoParts.push(el('div', { class: 'muted mono log-branch' }, entry.branch));
      if (entry.task_ref) {
        const refNode = githubRefLink(entry.repo, entry.task_ref);
        if (refNode) repoParts.push(el('div', { class: 'log-task-ref' }, refNode));
      }
      if (repoParts.length === 0) repoParts.push(el('span', { class: 'muted' }, '—'));
      const repoCell = el('td', { class: 'log-col-repo' }, ...repoParts);

      const statusCell = el('td', { class: 'log-col-status' },
        entry.status ? statusDot(logStatusTone(entry.status), entry.status) : el('span', { class: 'muted' }, '—'),
      );

      const summaryNodes = [];
      if (entry.title) {
        summaryNodes.push(el('div', { class: 'log-entry-title' }, entry.title));
      }
      if (entry.summary) {
        summaryNodes.push(el('div', { class: 'log-entry-summary' }, entry.summary));
      }
      if (entry.next_action) {
        summaryNodes.push(
          el('div', { class: 'log-next-action muted' },
            el('strong', null, 'Next: '),
            entry.next_action,
          ),
        );
      }
      if (files.length > 0) {
        summaryNodes.push(
          el('div', { class: 'log-files-wrap' },
            el('button', {
              type: 'button',
              class: 'btn btn-ghost btn-sm',
              'data-log-files': id,
              'aria-expanded': String(filesOpen),
              onClick: () => {
                if (logExpandedFiles.has(id)) logExpandedFiles.delete(id);
                else logExpandedFiles.add(id);
                renderLogTable();
              },
            }, filesOpen ? `Hide files (${files.length})` : `Files touched (${files.length})`),
            filesOpen
              ? el('div', { class: 'kb-chip-row log-files-chips' },
                  ...files.map((f) => el('span', { class: 'kb-chip mono' }, f)),
                )
              : null,
          ),
        );
      }
      const summaryCell = el('td', { class: 'log-col-summary' }, ...summaryNodes);

      tbody.appendChild(el('tr', { dataset: { row: id } }, timeCell, typeCell, agentCell, repoCell, statusCell, summaryCell));
    }

    const tableWrap = el('div', tableArea('Activity log'),
      el('table', { class: 'data-table log-table' },
        el('thead', null,
          el('tr', null,
            el('th', { scope: 'col', class: 'log-col-time' }, 'Time'),
            el('th', { scope: 'col', class: 'log-col-type' }, 'Type'),
            el('th', { scope: 'col', class: 'log-col-agent' }, 'Agent'),
            el('th', { scope: 'col', class: 'log-col-repo' }, 'Repo / Branch / Task'),
            el('th', { scope: 'col', class: 'log-col-status' }, 'Status'),
            el('th', { scope: 'col', class: 'log-col-summary' }, 'Summary & Next Action'),
          ),
        ),
        tbody,
      ),
    );

    const pag = renderPagination(visible.length, entries.length, () => {
      logVisibleCount += LOG_PAGE_SIZE;
      renderLogTable();
    });

    clearAndAppend(dom.logBody, tableWrap, pag);
  }

  async function handleVerifyRow(mem) {
    if (!ctxRef) return;
    const myGen = mountGen;
    const myCtx = ctxRef;
    try {
      await myCtx.api.post('/api/memories/verify', {
        repo: mem.repo || 'global',
        id: mem.id,
        verification_status: 'owner_confirmed',
      });
      if (myGen !== mountGen || !ctxRef) return;
      ctxRef.ui.emitToast('Memory marked owner_confirmed', 'ok');
      await fetchActiveTab(ctxRef);
    } catch (err) {
      if (myGen !== mountGen || !ctxRef) return;
      ctxRef.ui.emitToast(err?.message || 'Failed to verify memory', 'danger');
    }
  }

  async function handleInvalidateRow(mem, rawReason) {
    if (!ctxRef) return;
    const myGen = mountGen;
    const myCtx = ctxRef;
    const reason = String(rawReason || '').trim() || 'invalidated_via_dashboard';
    try {
      await myCtx.api.post('/api/memories/invalidate', {
        repo: mem.repo || 'global',
        id: mem.id,
        reason,
      });
      if (myGen !== mountGen || !ctxRef) return;
      kbInvalidating.delete(String(mem.id || ''));
      ctxRef.ui.emitToast('Memory invalidated', 'ok');
      await fetchActiveTab(ctxRef);
    } catch (err) {
      if (myGen !== mountGen || !ctxRef) return;
      ctxRef.ui.emitToast(err?.message || 'Failed to invalidate memory', 'danger');
    }
  }

  async function handleAddSubmit(ev) {
    ev.preventDefault();
    if (!dom || !ctxRef) return;
    const body = String(dom.addBodyInput.value || '').trim();
    if (!body) {
      dom.addErrorBox.hidden = false;
      dom.addErrorBox.textContent = 'Body is required.';
      return;
    }
    const repo = String(dom.addRepoSelect.value || 'global').trim() || 'global';
    const kind = String(dom.addKindSelect.value || 'invariant').trim();
    const title = String(dom.addTitleInput.value || '').trim();
    const linked_paths = String(dom.addPathsInput.value || '')
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean);

    const myGen = mountGen;
    const myDom = dom;
    const myCtx = ctxRef;
    myDom.addErrorBox.hidden = true;
    myDom.addErrorBox.textContent = '';
    myDom.addSubmitBtn.disabled = true;

    try {
      await myCtx.api.post('/api/memories/retain', {
        repo,
        kind,
        title,
        linked_paths,
        body,
      });
      if (myGen !== mountGen || dom !== myDom || !ctxRef) return;
      // Success: clear draft, close form, refresh KB
      myDom.addTitleInput.value = '';
      myDom.addPathsInput.value = '';
      myDom.addBodyInput.value = '';
      kbAddOpen = false;
      myDom.addForm.hidden = true;
      ctxRef.ui.emitToast('Knowledge entry saved', 'ok');
      await fetchActiveTab(ctxRef);
    } catch (err) {
      if (myGen !== mountGen || dom !== myDom) return;
      // Failure (including secret-scanner 400): preserve draft & show exact inline error
      myDom.addErrorBox.hidden = false;
      myDom.addErrorBox.textContent = err?.message || 'Failed to save knowledge entry';
    } finally {
      if (myGen === mountGen && dom === myDom) {
        myDom.addSubmitBtn.disabled = false;
      }
    }
  }

  async function handleConsolidate(dryRun) {
    if (!dom || !ctxRef) return;
    const myGen = mountGen;
    const myDom = dom;
    const myCtx = ctxRef;
    const targetRepo = kbFilters.repo || 'global';
    myDom.dryConsolidateBtn.disabled = true;
    myDom.liveConsolidateBtn.disabled = true;
    kbConsolidateError = '';
    try {
      const res = await myCtx.api.post('/api/memories/consolidate', {
        repo: targetRepo,
        dry_run: Boolean(dryRun),
      });
      if (myGen !== mountGen || dom !== myDom || !ctxRef) return;
      kbConsolidateResult = { ...(res || {}), dry_run: Boolean(dryRun), _repo: targetRepo };
      renderConsolidateBanner();
      if (!dryRun) {
        ctxRef.ui.emitToast('Consolidation complete', 'ok');
        await fetchActiveTab(ctxRef);
      }
    } catch (err) {
      if (myGen !== mountGen || dom !== myDom) return;
      kbConsolidateResult = null;
      kbConsolidateError = err?.message || 'Consolidation failed';
      renderConsolidateBanner();
      ctxRef.ui.emitToast(kbConsolidateError, 'danger');
    } finally {
      if (myGen === mountGen && dom === myDom) {
        myDom.dryConsolidateBtn.disabled = false;
        myDom.liveConsolidateBtn.disabled = false;
      }
    }
  }

  async function fetchActiveTab(ctx, outerSignal = null) {
    ctxRef = ctx;
    if (!dom) return;

    // Sync global repo scope changes into KB scope filter
    const gRepo = String(ctx.state?.repo || '').trim();
    if (gRepo !== lastGlobalRepo) {
      lastGlobalRepo = gRepo;
      kbFilters.repo = gRepo;
    }

    activeTab = resolveTabFromState(ctx.state);
    syncTabDOM();
    populateKBRepoOptions();
    syncLogTypeOptions();
    updateCSVExportHref();

    const { signal, release } = createRequestSignal(outerSignal);
    const { clearAndAppend, skeletonRows, errorState } = ctx.ui;

    if (activeTab === 'kb') {
      if (!kbData) {
        clearAndAppend(dom.kbBody, skeletonRows(5));
      }
      try {
        const url = buildMemoriesURL(kbFilters, ctx.state?.search);
        const res = await ctx.api.get(url, { signal });
        if (signal.aborted) return;
        kbData = {
          memories: Array.isArray(res?.memories) ? res.memories : [],
          summary: res?.summary || null,
        };
        showKBErrorBanner('');
        renderKBTable();
      } catch (err) {
        if (signal.aborted) return;
        const msg = err?.message || 'Failed to load knowledge base';
        if (kbData) {
          showKBErrorBanner(msg);
        } else {
          clearAndAppend(dom.kbBody, errorState(msg, () => { void fetchActiveTab(ctxRef); }));
        }
      } finally {
        release();
      }
      return;
    }

    // Sub-tab 2: Unified Activity Log
    if (!logData) {
      clearAndAppend(dom.logBody, skeletonRows(5));
    }
    try {
      const url = buildActivityLogURL(logFilters, ctx.state, { csv: false });
      const res = await ctx.api.get(url, { signal });
      if (signal.aborted) return;
      logData = {
        entries: Array.isArray(res?.entries) ? res.entries : [],
        counts: res?.counts || null,
      };
      showLogErrorBanner('');
      renderLogTable();
    } catch (err) {
      if (signal.aborted) return;
      const msg = err?.message || 'Failed to load activity log';
      if (logData) {
        showLogErrorBanner(msg);
      } else {
        clearAndAppend(dom.logBody, errorState(msg, () => { void fetchActiveTab(ctxRef); }));
      }
    } finally {
      release();
    }
  }

  function switchSubtab(nextTab) {
    if (!dom || !ctxRef) return;
    if (activeTab === nextTab) return;
    abortInFlight();
    activeTab = nextTab;
    syncTabDOM();
    const { clearAndAppend, skeletonRows } = ctxRef.ui;
    if (activeTab === 'kb' && !kbData) {
      clearAndAppend(dom.kbBody, skeletonRows(5));
    } else if (activeTab === 'log' && !logData) {
      clearAndAppend(dom.logBody, skeletonRows(5));
    }
    ctxRef.ui.setSubview(nextTab);
  }

  function mount(ctx) {
    mountGen++;
    ctxRef = ctx;
    const { el, clearAndAppend, pauseAutoRefreshWhileEditing } = ctx.ui;

    activeTab = resolveTabFromState(ctx.state);
    lastGlobalRepo = String(ctx.state?.repo || '').trim();
    kbFilters.repo = lastGlobalRepo;
    kbFilters.kind = '';
    kbFilters.tier = '';
    kbFilters.verification = '';
    kbFilters.staleOnly = false;
    kbData = null;
    kbVisibleCount = KB_PAGE_SIZE;
    kbExpanded.clear();
    kbDriftOpen.clear();
    kbInvalidating.clear();
    kbAddOpen = false;
    kbConsolidateResult = null;
    kbConsolidateError = '';

    logFilters.type = '';
    logFilters.status = '';
    logFilters.agent = '';
    logData = null;
    logVisibleCount = LOG_PAGE_SIZE;
    logExpandedFiles.clear();

    // Sub-tab bar
    const tabKB = el('button', {
      type: 'button',
      class: 'subtab-btn',
      role: 'tab',
      'data-subtab': 'kb',
      'aria-selected': String(activeTab === 'kb'),
      'aria-controls': 'memoryPanel',
      onClick: () => switchSubtab('kb'),
    }, 'Knowledge Base');

    const tabLog = el('button', {
      type: 'button',
      class: 'subtab-btn',
      role: 'tab',
      'data-subtab': 'log',
      'aria-selected': String(activeTab === 'log'),
      'aria-controls': 'turnsSection',
      onClick: () => switchSubtab('log'),
    }, 'Activity Log');

    const subtabBar = el('div', { class: 'subtab-bar', role: 'tablist', 'aria-label': 'Knowledge and activity sections' },
      tabKB,
      tabLog,
    );

    // --- Sub-tab 1: Knowledge Base (#memoryPanel) ---
    const kbRepoSelect = el('select', {
      'aria-label': 'Knowledge scope',
      'data-kb-filter': 'repo',
      onChange: () => {
        kbFilters.repo = kbRepoSelect.value;
        kbVisibleCount = KB_PAGE_SIZE;
        void fetchActiveTab(ctxRef);
      },
    });

    const kbKindSelect = el('select', {
      'aria-label': 'Knowledge kind',
      'data-kb-filter': 'kind',
      onChange: () => {
        kbFilters.kind = kbKindSelect.value;
        kbVisibleCount = KB_PAGE_SIZE;
        void fetchActiveTab(ctxRef);
      },
    },
      el('option', { value: '' }, 'All Kinds'),
      ...VALID_KINDS.map((k) => el('option', { value: k.value }, k.label)),
    );

    const kbTierSelect = el('select', {
      'aria-label': 'Knowledge tier',
      'data-kb-filter': 'tier',
      onChange: () => {
        kbFilters.tier = VALID_TIER_SET.has(kbTierSelect.value) ? kbTierSelect.value : '';
        kbVisibleCount = KB_PAGE_SIZE;
        void fetchActiveTab(ctxRef);
      },
    },
      ...VALID_TIERS.map((t) => el('option', { value: t.value }, t.label)),
    );

    const kbVerSelect = el('select', {
      'aria-label': 'Verification status',
      'data-kb-filter': 'verification',
      onChange: () => {
        kbFilters.verification = kbVerSelect.value;
        kbVisibleCount = KB_PAGE_SIZE;
        void fetchActiveTab(ctxRef);
      },
    },
      ...VALID_VERIFICATIONS.map((v) => el('option', { value: v.value }, v.label)),
    );

    const kbStaleToggle = el('button', {
      type: 'button',
      class: 'filter-pill',
      'data-kb-filter': 'stale',
      'aria-pressed': 'false',
      onClick: () => {
        kbFilters.staleOnly = !kbFilters.staleOnly;
        kbStaleToggle.setAttribute('aria-pressed', String(kbFilters.staleOnly));
        kbVisibleCount = KB_PAGE_SIZE;
        void fetchActiveTab(ctxRef);
      },
    }, 'Linked code changed');

    // Slide-down + Add Knowledge form
    const addRepoSelect = el('select', { name: 'repo', 'aria-label': 'Target scope' });
    const addKindSelect = el('select', { name: 'kind', 'aria-label': 'Entry kind' },
      ...VALID_KINDS.map((k) => el('option', { value: k.value }, k.label)),
    );
    addKindSelect.value = 'invariant';

    const addTitleInput = el('input', {
      type: 'text',
      name: 'title',
      placeholder: 'Concise title (e.g. TreeDB-native storage invariant)',
      class: 'kb-input-grow',
    });
    const addPathsInput = el('input', {
      type: 'text',
      name: 'linked_paths',
      placeholder: 'Linked file paths (comma-separated, e.g. internal/memory/memory.go)',
      class: 'kb-input-grow',
    });
    const addBodyInput = el('textarea', {
      name: 'body',
      placeholder: 'Evergreen knowledge body (architecture rule, gotcha, runbook, or verified fact)…',
      rows: '3',
      class: 'kb-textarea-full',
    });
    const addErrorBox = el('div', { class: 'kb-form-error', role: 'alert', hidden: true });
    const addSubmitBtn = el('button', { type: 'submit', class: 'btn btn-primary btn-sm' }, 'Save Knowledge');
    const addCancelBtn = el('button', {
      type: 'button',
      class: 'btn btn-ghost btn-sm',
      onClick: () => {
        kbAddOpen = false;
        addForm.hidden = true;
      },
    }, 'Cancel');

    const addForm = el('form', {
      class: 'compose-panel kb-add-form',
      'data-kb-add-form': 'true',
      hidden: true,
      onSubmit: handleAddSubmit,
    },
      el('div', { class: 'form-row' },
        addRepoSelect,
        addKindSelect,
        addTitleInput,
      ),
      el('div', { class: 'form-row' }, addPathsInput),
      el('div', { class: 'form-row' }, addBodyInput),
      addErrorBox,
      el('div', { class: 'form-row kb-form-actions' }, addSubmitBtn, addCancelBtn),
    );

    if (typeof pauseAutoRefreshWhileEditing === 'function') {
      cleanups.push(pauseAutoRefreshWhileEditing(addForm));
    }

    const toggleAddBtn = el('button', {
      type: 'button',
      class: 'btn btn-primary btn-sm',
      'data-kb-action': 'toggle-add',
      onClick: () => {
        kbAddOpen = !kbAddOpen;
        addForm.hidden = !kbAddOpen;
        if (kbAddOpen) {
          addRepoSelect.value = kbFilters.repo || 'global';
        }
      },
    }, '+ Add Knowledge');

    const dryConsolidateBtn = el('button', {
      type: 'button',
      class: 'btn btn-ghost btn-sm',
      'data-kb-action': 'consolidate-dry',
      onClick: () => { void handleConsolidate(true); },
    }, 'Dry-Run Consolidate');

    const liveConsolidateBtn = el('button', {
      type: 'button',
      class: 'btn btn-ghost btn-sm',
      'data-kb-action': 'consolidate-live',
      onClick: () => { void handleConsolidate(false); },
    }, 'Consolidate');

    const kbSummaryStrip = el('div', { class: 'kb-summary-strip' });
    const kbConsolidateBanner = el('div', {
      class: 'kb-banner',
      'data-kb-consolidate-banner': 'true',
      hidden: true,
    });
    const kbErrorBanner = el('div', {
      class: 'kb-banner kb-banner-danger',
      role: 'alert',
      'data-kb-error-banner': 'true',
      hidden: true,
    });
    const kbBody = el('div', { class: 'kb-body' });

    const kbPanel = el('section', { id: 'memoryPanel', class: 'panel-card', hidden: activeTab !== 'kb' },
      el('div', { class: 'panel-head' },
        el('div', { class: 'kb-head-title' },
          el('h2', { class: 'panel-title' }, 'Knowledge Base & Drift Explorer'),
          kbSummaryStrip,
        ),
        el('div', { class: 'kb-head-actions' },
          toggleAddBtn,
          dryConsolidateBtn,
          liveConsolidateBtn,
        ),
      ),
      addForm,
      kbConsolidateBanner,
      kbErrorBanner,
      el('div', { class: 'filter-strip kb-filters' },
        kbRepoSelect,
        kbKindSelect,
        kbTierSelect,
        kbVerSelect,
        kbStaleToggle,
      ),
      kbBody,
    );

    // --- Sub-tab 2: Unified Activity Log (#turnsSection) ---
    const logTypeSelect = el('select', {
      'aria-label': 'Activity type',
      'data-log-filter': 'type',
      onChange: () => {
        logFilters.type = logTypeSelect.value;
        logVisibleCount = LOG_PAGE_SIZE;
        updateCSVExportHref();
        void fetchActiveTab(ctxRef);
      },
    });

    const logStatusSelect = el('select', {
      'aria-label': 'Activity status',
      'data-log-filter': 'status',
      onChange: () => {
        logFilters.status = logStatusSelect.value;
        logVisibleCount = LOG_PAGE_SIZE;
        updateCSVExportHref();
        void fetchActiveTab(ctxRef);
      },
    },
      ...LOG_STATUSES.map((s) => el('option', { value: s.value }, s.label)),
    );

    const logAgentInput = el('input', {
      type: 'text',
      placeholder: 'Filter by agent…',
      'aria-label': 'Filter by agent',
      'data-log-filter': 'agent',
      class: 'log-agent-input',
      onChange: () => {
        logFilters.agent = logAgentInput.value.trim();
        logVisibleCount = LOG_PAGE_SIZE;
        updateCSVExportHref();
        void fetchActiveTab(ctxRef);
      },
    });

    const logCsvLink = el('a', {
      class: 'btn btn-ghost btn-sm',
      href: '/api/activity-log?format=csv',
      download: 'treedb_activity_log.csv',
      'data-log-export-csv': 'true',
    }, 'Export CSV');

    const logCountsStrip = el('div', { class: 'kb-summary-strip' });
    const logErrorBanner = el('div', {
      class: 'kb-banner kb-banner-danger',
      role: 'alert',
      'data-log-error-banner': 'true',
      hidden: true,
    });
    const logBody = el('div', { class: 'log-body' });

    const logPanel = el('section', { id: 'turnsSection', class: 'panel-card', hidden: activeTab !== 'log' },
      el('div', { class: 'panel-head' },
        el('div', { class: 'kb-head-title' },
          el('h2', { class: 'panel-title' }, 'Unified Activity Log'),
          logCountsStrip,
        ),
        el('div', { class: 'kb-head-actions' }, logCsvLink),
      ),
      logErrorBanner,
      el('div', { class: 'filter-strip kb-filters' },
        logTypeSelect,
        logStatusSelect,
        logAgentInput,
      ),
      logBody,
    );

    dom = {
      tabKB,
      tabLog,
      kbPanel,
      kbRepoSelect,
      kbKindSelect,
      kbTierSelect,
      kbVerSelect,
      kbStaleToggle,
      addForm,
      addRepoSelect,
      addKindSelect,
      addTitleInput,
      addPathsInput,
      addBodyInput,
      addErrorBox,
      addSubmitBtn,
      dryConsolidateBtn,
      liveConsolidateBtn,
      kbSummaryStrip,
      kbConsolidateBanner,
      kbErrorBanner,
      kbBody,
      logPanel,
      logTypeSelect,
      logStatusSelect,
      logAgentInput,
      logCsvLink,
      logCountsStrip,
      logErrorBanner,
      logBody,
    };

    populateKBRepoOptions();
    syncLogTypeOptions();
    updateCSVExportHref();

    clearAndAppend(ctx.root,
      el('div', { class: 'knowledge-view', 'data-view': 'knowledge' },
        subtabBar,
        kbPanel,
        logPanel,
      ),
    );
  }

  async function refresh(ctx, signal) {
    await fetchActiveTab(ctx, signal);
  }

  function onSearch(ctx) {
    ctxRef = ctx;
    updateCSVExportHref();
    if (searchTimer) clearTimeout(searchTimer);
    searchTimer = setTimeout(() => {
      searchTimer = null;
      kbVisibleCount = KB_PAGE_SIZE;
      logVisibleCount = LOG_PAGE_SIZE;
      void fetchActiveTab(ctxRef);
    }, 180);
  }

  function unmount() {
    mountGen++;
    abortInFlight();
    if (searchTimer) {
      clearTimeout(searchTimer);
      searchTimer = null;
    }
    while (cleanups.length > 0) {
      const fn = cleanups.pop();
      try { fn(); } catch {}
    }
    dom = null;
    ctxRef = null;
  }

  return { mount, refresh, onSearch, unmount };
}

const instance = createViewInstance();

export default {
  id: 'knowledge',
  title: 'Knowledge',
  searchPlaceholder: 'Search memories, architecture invariants, or unified activity log…',
  mount(ctx) { return instance.mount(ctx); },
  refresh(ctx, signal) { return instance.refresh(ctx, signal); },
  onSearch(ctx, q) { return instance.onSearch(ctx, q); },
  unmount(ctx) { return instance.unmount(ctx); },
};
