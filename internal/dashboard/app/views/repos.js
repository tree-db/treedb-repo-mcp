import { tableArea } from '../components.js';

const SVG_NS = 'http://www.w3.org/2000/svg';
const SAFE_REPO_SLUG = /^[a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+$/i;
const SAFE_TRACE_ID = /^[0-9a-f]{16,64}$/i;
const ADMIN_DISABLED_TIP = 'Requires allow_repo_admin = true in repos.toml';

const SUBVIEWS = [
  { id: 'list', label: 'Repositories' },
  { id: 'reviews', label: 'Auto Reviews' },
  { id: 'storage', label: 'Embedding & Storage' },
];

let state = null;

function createViewState() {
  return {
    mounted: false,
    ctx: null,
    tabBarEl: null,
    bodyEl: null,
    subview: 'list',
    lastGood: { list: null, reviews: null, storage: null },
    lastError: { list: null, reviews: null, storage: null },
    // Repositories UI state
    showAddRepo: false,
    showMountLocal: false,
    removingRepo: '',
    removeOptions: {}, // what is checked in the open confirmation, by field
    repoActionFeedback: null, // { tone, text }
    // Auto Reviews UI state
    showTriggerReview: false,
    reviewRepoFilter: '',
    reviewStatusFilter: '',
    triggerFeedback: null, // { tone, text }
    // Storage UI state
    storageRangeDays: 7,
    schemaRefreshing: false,
    // Monotonic request generation counters per subview
    reqGen: { list: 0, reviews: 0, storage: 0 },
    // Cleanup disposers (e.g. pauseAutoRefreshWhileEditing)
    disposers: [],
  };
}

function normalizeSubview(raw) {
  const s = String(raw || '').trim().toLowerCase();
  if (s === 'reviews' || s === 'storage' || s === 'list') return s;
  return 'list';
}

function isStandalone(ctx) {
  return ctx?.state?.mode === 'memory-serve' || ctx?.state?.overview?.mode === 'memory-serve';
}

function resolveGitHubSlugForRepo(ctx, rawName) {
  const name = String(rawName || '').trim();
  if (!name) return '';
  const lists = [
    state?.lastGood?.list?.repos,
    state?.lastGood?.storage?.dash?.repos,
    ctx?.state?.overview?.repos_list,
  ];
  for (const list of lists) {
    if (!Array.isArray(list)) continue;
    for (const r of list) {
      if (!r || typeof r !== 'object') continue;
      if (String(r.name || '').trim().toLowerCase() === name.toLowerCase()) {
        const gh = String(r.github_repo || '').trim();
        if (gh) return gh;
      }
    }
  }
  return name;
}

function isAdminAllowed(ctx) {
  if (ctx?.state?.overview && typeof ctx.state.overview.allow_repo_admin === 'boolean') {
    return ctx.state.overview.allow_repo_admin;
  }
  if (state?.lastGood?.list && typeof state.lastGood.list.allow_repo_admin === 'boolean') {
    return state.lastGood.list.allow_repo_admin;
  }
  if (typeof ctx?.state?.allowRepoAdmin === 'boolean') {
    return ctx.state.allowRepoAdmin;
  }
  return true;
}

function formatApiErr(err) {
  if (!err) return 'Request failed';
  const status = err.status ? `HTTP ${err.status}: ` : '';
  const msg = err.message || 'Request failed';
  if (err.status && msg.includes(String(err.status))) return msg;
  return `${status}${msg}`;
}

function registerDisposer(fn) {
  if (state && typeof fn === 'function') {
    state.disposers.push(fn);
  }
}

function flushDisposers() {
  if (!state) return;
  // Blur whatever is focused inside bodyEl before removing focusout listeners, so
  // shell editPauseDepth decrements cleanly. A form's buttons count too. The tables
  // are never in a form, and the redraw gives their focus back.
  try {
    const active = typeof document !== 'undefined' ? document.activeElement : null;
    if (active && active !== state.bodyEl && !active.closest?.('.table-wrap') && state.bodyEl && state.bodyEl.contains?.(active) && typeof active.blur === 'function') {
      active.blur();
    }
  } catch {}
  for (const fn of state.disposers) {
    try { fn(); } catch {}
  }
  state.disposers = [];
}

function svgEl(tag, attrs = null, ...children) {
  const node = document.createElementNS(SVG_NS, tag);
  if (attrs && typeof attrs === 'object') {
    for (const [k, v] of Object.entries(attrs)) {
      if (v === undefined || v === null || v === false) continue;
      node.setAttribute(k, String(v));
    }
  }
  for (const ch of children.flat(Infinity)) {
    if (ch === undefined || ch === null || ch === false) continue;
    if (typeof ch === 'string' || typeof ch === 'number') {
      node.appendChild(document.createTextNode(String(ch)));
    } else if (ch instanceof Node) {
      node.appendChild(ch);
    }
  }
  return node;
}

function buildSparklineSVG(values, {
  width = 240,
  height = 56,
  stroke = 'var(--accent-secondary)',
  fill = 'color-mix(in srgb, var(--accent-secondary) 14%, transparent)',
  label = 'Trend sparkline',
} = {}) {
  const padX = 4;
  const padY = 6;
  const svg = svgEl('svg', {
    class: 'repos-spark-svg',
    viewBox: `0 0 ${width} ${height}`,
    role: 'img',
    'aria-label': label,
  });

  // Baseline
  svg.appendChild(svgEl('line', {
    x1: padX,
    y1: height - padY,
    x2: width - padX,
    y2: height - padY,
    stroke: 'var(--line)',
    'stroke-width': '1',
  }));

  const nums = (Array.isArray(values) ? values : [])
    .map((v) => Number(v))
    .filter((v) => Number.isFinite(v));

  if (nums.length === 0) {
    return svg;
  }

  const minV = Math.min(...nums);
  const maxV = Math.max(...nums);
  const span = maxV - minV;
  const innerW = width - padX * 2;
  const innerH = height - padY * 2;

  const points = nums.map((val, idx) => {
    const x = nums.length === 1
      ? padX + innerW / 2
      : padX + (idx / (nums.length - 1)) * innerW;
    const norm = span > 0 ? (val - minV) / span : 0.5;
    const y = padY + (1 - norm) * innerH;
    return [Number(x.toFixed(1)), Number(y.toFixed(1))];
  });

  if (points.length === 1) {
    svg.appendChild(svgEl('circle', {
      cx: points[0][0],
      cy: points[0][1],
      r: '3.5',
      fill: stroke,
    }));
    return svg;
  }

  const polyPoints = points.map(([x, y]) => `${x},${y}`).join(' ');
  const areaPoints = `${padX},${height - padY} ${polyPoints} ${points[points.length - 1][0]},${height - padY}`;

  svg.appendChild(svgEl('polygon', {
    points: areaPoints,
    fill,
  }));
  svg.appendChild(svgEl('polyline', {
    points: polyPoints,
    fill: 'none',
    stroke,
    'stroke-width': '2',
    'stroke-linecap': 'round',
    'stroke-linejoin': 'round',
  }));
  const last = points[points.length - 1];
  svg.appendChild(svgEl('circle', {
    cx: last[0],
    cy: last[1],
    r: '3',
    fill: stroke,
  }));
  return svg;
}

function safeGitHubPRLink(el, repo, prNumber) {
  const cleanRepo = String(repo || '').trim();
  const pr = Number(prNumber);
  const validRepo = SAFE_REPO_SLUG.test(cleanRepo) && !cleanRepo.split('/').includes('..');
  const validPR = Number.isInteger(pr) && pr > 0;
  const label = validPR ? `${cleanRepo || 'unknown'}#${pr}` : (cleanRepo || '—');

  if (!validRepo || !validPR) {
    return el('span', { class: 'ref-text mono' }, label);
  }
  return el('a', {
    class: 'pr-link ref-link mono',
    href: `https://github.com/${cleanRepo}/pull/${pr}`,
    target: '_blank',
    rel: 'noreferrer noopener',
  }, label);
}

function renderInlineErrorBanner(ctx, msg, onRetry) {
  const { el } = ctx.ui;
  return el('div', { class: 'repos-inline-error', role: 'alert' },
    el('span', null, msg),
    el('button', { type: 'button', class: 'btn btn-ghost btn-sm', onClick: onRetry }, 'Retry'),
  );
}

function healthTone(health) {
  const h = String(health || '').toLowerCase();
  if (h === 'green' || h === 'ok' || h === 'ready') return 'ok';
  if (h === 'syncing' || h === 'backfilling' || h === 'running') return 'info';
  if (h === 'stale' || h === 'pending' || h === 'degraded') return 'warn';
  if (h === 'error' || h === 'failed') return 'danger';
  return 'neutral';
}

// Text for a repo's sync line. A real problem outranks an empty index.
function syncLabel(r) {
  if (r.lag_unknown) return { text: 'lag unknown' };
  if (Number(r.lag_commits || 0) > 0) return { text: `${r.lag_commits} behind` };
  const tone = healthTone(r.health);
  if (Number(r.files_indexed || 0) === 0 && tone !== 'danger' && tone !== 'info') {
    return { text: 'Empty index', tone: 'warn' };
  }
  return { text: 'up to date' };
}

function reviewStatusTone(status) {
  const s = String(status || '').toLowerCase();
  if (s === 'completed') return 'ok';
  if (s === 'running' || s === 'queued' || s === 'already_queued') return 'info';
  if (s === 'shadow' || s === 'dry_run') return 'warn';
  if (s === 'failed' || s === 'error') return 'danger';
  return 'neutral';
}

function renderStandaloneNotice(ctx) {
  const { el, clearAndAppend } = ctx.ui;
  ctx.ui.setSearchSummary(0, null);
  clearAndAppend(ctx.root, [
    el('section', { class: 'panel-card repos-standalone-notice', id: 'reposSection' },
      el('div', { class: 'panel-head' },
        el('h2', { class: 'panel-title' }, 'Repositories & Storage'),
        el('span', { class: 'badge' }, 'memory-serve'),
      ),
      el('p', { class: 'muted' },
        'Repository management, Auto Reviews, and GPU embedding telemetry are disabled in standalone memory-serve mode. Switch to multi-repo daemon mode to manage mounted repositories and storage hygiene.',
      ),
    ),
  ]);
}

function renderSubtabBar(ctx) {
  const { el, clearAndAppend } = ctx.ui;
  if (!state.tabBarEl) return;
  const active = state.subview;
  const buttons = SUBVIEWS.map((tab) =>
    el('button', {
      type: 'button',
      class: 'subtab-btn',
      role: 'tab',
      'aria-selected': String(active === tab.id),
      dataset: { subview: tab.id },
      onClick: () => {
        if (state.subview !== tab.id) {
          ctx.ui.setSubview(tab.id);
        }
      },
    }, tab.label),
  );
  clearAndAppend(state.tabBarEl, buttons);
}

// ============================================================================
// Sub-Tab 1: Repositories (#reposSection)
// ============================================================================

function filterRepos(repos, search) {
  const q = String(search || '').trim().toLowerCase();
  if (!q) return repos;
  return repos.filter((r) => {
    const haystack = [
      r.name,
      r.github_repo,
      r.source_kind,
      r.health,
      r.health_reason,
      r.watcher_state,
      ...(Array.isArray(r.aliases) ? r.aliases : []),
    ].filter(Boolean).join(' ').toLowerCase();
    return haystack.includes(q);
  });
}

function renderRepositoriesSubview(ctx) {
  const { el, clearAndAppend, fmtBytes, relTime, statusDot, emptyState, errorState } = ctx.ui;
  flushDisposers();

  const data = state.lastGood.list;
  const errMsg = state.lastError.list;
  if (!data) {
    if (errMsg) {
      clearAndAppend(state.bodyEl, errorState(errMsg, () => void refresh(ctx)));
    } else {
      clearAndAppend(state.bodyEl, ctx.ui.skeletonRows(5));
    }
    return;
  }

  const adminOK = isAdminAllowed(ctx);
  const allRepos = Array.isArray(data.repos) ? data.repos : [];
  const filtered = filterRepos(allRepos, ctx.state.search);
  ctx.ui.setSearchSummary(filtered.length, allRepos.length, 'repos');

  const ocr = data.ocr_runtime || {};
  const ocrState = String(ocr.state || 'sleeping').toLowerCase() === 'running' ? 'running' : 'sleeping';
  const ocrTipParts = [
    ocr.model || 'LightOnOCR-3',
    ocr.backend ? `backend: ${ocr.backend}` : '',
    ocr.pid ? `pid: ${ocr.pid}` : '',
    ocr.wake_count ? `wakes: ${ocr.wake_count}` : '',
    ocr.idle_ttl ? `idle TTL: ${ocr.idle_ttl}` : '',
    typeof ocr.ocr_enabled_repos === 'number' ? `OCR repos: ${ocr.ocr_enabled_repos}` : '',
  ].filter(Boolean);

  const ocrPill = el('span', {
    id: 'ocrRuntimePill',
    class: ocrState === 'running' ? 'badge badge-ok' : 'badge',
    title: ocrTipParts.join(' · ') || 'Managed local vision OCR runtime',
  }, `LightOnOCR-3: ${ocrState}`);

  const addToggleBtn = el('button', {
    type: 'button',
    class: 'btn btn-primary btn-sm',
    dataset: { action: 'toggle-add-repo' },
    disabled: !adminOK,
    title: adminOK ? 'Clone and index a GitHub repository' : ADMIN_DISABLED_TIP,
    onClick: () => {
      state.showAddRepo = !state.showAddRepo;
      if (state.showAddRepo) state.showMountLocal = false;
      renderRepositoriesSubview(ctx);
    },
  }, '+ Add GitHub Repo');

  const mountToggleBtn = el('button', {
    type: 'button',
    class: 'btn btn-sm',
    dataset: { action: 'toggle-mount-local' },
    disabled: !adminOK,
    title: adminOK ? 'Mount a local directory as a document corpus (loopback only)' : ADMIN_DISABLED_TIP,
    onClick: () => {
      state.showMountLocal = !state.showMountLocal;
      if (state.showMountLocal) state.showAddRepo = false;
      renderRepositoriesSubview(ctx);
    },
  }, '+ Mount Local Folder (--dir)');

  const headLeft = el('div', { class: 'repos-head-left' },
    el('h2', { class: 'panel-title' }, 'Mounted Repositories'),
    el('span', { class: 'badge tabular' }, String(allRepos.length)),
    ocrPill,
    !adminOK ? el('span', { class: 'badge badge-warn', title: ADMIN_DISABLED_TIP }, 'Read-only') : null,
  );
  const headActions = el('div', { class: 'repos-head-actions' }, addToggleBtn, mountToggleBtn);

  // Slide-down Add GitHub Repo form
  const addSlugInput = el('input', {
    id: 'newRepoSlug',
    type: 'text',
    placeholder: 'owner/repo (e.g. tree-db/treedb)',
    required: true,
  });
  const addPinInput = el('input', { id: 'newRepoPin', type: 'checkbox' });
  const addRepoForm = el('form', {
    id: 'addRepoForm',
    class: 'compose-panel',
    hidden: !state.showAddRepo,
    onSubmit: async (ev) => {
      ev.preventDefault();
      const slug = String(addSlugInput.value || '').trim();
      if (!slug) return;
      const originState = state;
      try {
        await ctx.api.post('/api/repos', {
          github_repo: slug,
          pinned: Boolean(addPinInput.checked),
          wait_lexical_sec: 15,
        });
        if (state !== originState || !originState?.mounted) return;
        const curCtx = originState.ctx || ctx;
        originState.repoActionFeedback = { tone: 'ok', text: `Added ${slug}` };
        originState.showAddRepo = false;
        curCtx.ui.emitToast?.(`Added repository ${slug}`, 'ok');
        await Promise.all([
          originState.subview === 'list' ? refresh(curCtx) : Promise.resolve(),
          curCtx.ui.refreshOverview?.(),
        ]);
      } catch (err) {
        if (state !== originState || !originState?.mounted) return;
        const curCtx = originState.ctx || ctx;
        const msg = formatApiErr(err);
        originState.repoActionFeedback = { tone: 'danger', text: msg };
        curCtx.ui.emitToast?.(msg, 'danger');
        if (originState.subview === 'list') renderRepositoriesSubview(curCtx);
      }
    },
  },
    el('div', { class: 'form-row' },
      el('span', { class: 'badge badge-info' }, 'GitHub Repo'),
      addSlugInput,
      el('label', { class: 'repos-check-label' }, addPinInput, 'Pin (prevent idle eviction)'),
      el('button', { type: 'submit', class: 'btn btn-primary btn-sm', disabled: !adminOK, title: adminOK ? '' : ADMIN_DISABLED_TIP }, 'Add Repo'),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        onClick: () => { state.showAddRepo = false; renderRepositoriesSubview(ctx); },
      }, 'Cancel'),
    ),
  );
  registerDisposer(ctx.ui.pauseAutoRefreshWhileEditing?.(addRepoForm));

  // Slide-down Mount Local Folder (--dir) form
  const mountPathInput = el('input', {
    id: 'mountLocalPath',
    type: 'text',
    placeholder: '/abs/path/to/documents (loopback only)',
    required: true,
  });
  const mountNameInput = el('input', {
    id: 'mountLocalName',
    type: 'text',
    placeholder: 'Corpus name (optional)',
  });
  const mountLocalForm = el('form', {
    id: 'mountLocalForm',
    class: 'compose-panel',
    hidden: !state.showMountLocal,
    onSubmit: async (ev) => {
      ev.preventDefault();
      const folderPath = String(mountPathInput.value || '').trim();
      if (!folderPath) return;
      const corpusName = String(mountNameInput.value || '').trim();
      const originState = state;
      try {
        await ctx.api.post('/api/repos', {
          path: folderPath,
          name: corpusName,
          source_kind: 'corpus',
          index_pdfs: true,
          index_rich_docs: true,
          pdf_ocr: 'auto',
        });
        if (state !== originState || !originState?.mounted) return;
        const curCtx = originState.ctx || ctx;
        originState.repoActionFeedback = { tone: 'ok', text: `Mounted local folder ${corpusName || folderPath}` };
        originState.showMountLocal = false;
        curCtx.ui.emitToast?.(`Mounted local corpus ${corpusName || folderPath}`, 'ok');
        await Promise.all([
          originState.subview === 'list' ? refresh(curCtx) : Promise.resolve(),
          curCtx.ui.refreshOverview?.(),
        ]);
      } catch (err) {
        if (state !== originState || !originState?.mounted) return;
        const curCtx = originState.ctx || ctx;
        const msg = formatApiErr(err);
        originState.repoActionFeedback = { tone: 'danger', text: msg };
        curCtx.ui.emitToast?.(msg, 'danger');
        if (originState.subview === 'list') renderRepositoriesSubview(curCtx);
      }
    },
  },
    el('div', { class: 'form-row' },
      el('span', { class: 'badge badge-warn' }, 'Local Corpus (--dir)'),
      mountPathInput,
      mountNameInput,
      el('button', { type: 'submit', class: 'btn btn-primary btn-sm', disabled: !adminOK, title: adminOK ? '' : ADMIN_DISABLED_TIP }, 'Mount Folder'),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        onClick: () => { state.showMountLocal = false; renderRepositoriesSubview(ctx); },
      }, 'Cancel'),
    ),
    el('p', { class: 'muted repos-form-hint' },
      'Loopback clients only (127.0.0.1 / ::1). Mounts with source_kind="corpus", index_pdfs=true, index_rich_docs=true, pdf_ocr="auto".',
    ),
  );
  registerDisposer(ctx.ui.pauseAutoRefreshWhileEditing?.(mountLocalForm));

  const feedbackEl = state.repoActionFeedback
    ? el('div', {
        class: `repos-feedback tone-${state.repoActionFeedback.tone}`,
        role: state.repoActionFeedback.tone === 'danger' ? 'alert' : 'status',
      }, state.repoActionFeedback.text)
    : null;

  // Table rows
  let tableContent;
  if (filtered.length === 0) {
    tableContent = emptyState(
      allRepos.length === 0 ? 'No repositories mounted' : 'No repositories match the current filter',
      allRepos.length === 0
        ? 'Add a GitHub repository or mount a local folder to start indexing.'
        : 'Clear the global search query to see all mounted repositories.',
    );
  } else {
    const rows = [];
    for (const r of filtered) {
      const name = String(r.name || '');
      const isScoped = ctx.state.repo === name;
      const headShort = r.head_sha ? String(r.head_sha).slice(0, 8) : '';
      const idxShort = r.indexed_sha ? String(r.indexed_sha).slice(0, 8) : '';
      const shaSummary = idxShort && headShort
        ? (idxShort === headShort ? idxShort : `${idxShort} / ${headShort}`)
        : (headShort || idxShort || '—');
      const lag = syncLabel(r);
      const diskBytes = Number(r.disk_mib || 0) * 1024 * 1024;
      const outlines = Number(r.doc_outlines_count || 0);

      const nameBadges = [];
      if (r.source_kind === 'corpus') nameBadges.push(el('span', { class: 'badge badge-warn' }, 'Corpus'));
      if (r.embedding_state && r.embedding_state !== 'disabled' && r.embedding_state !== 'ready') {
        nameBadges.push(el('span', { class: `badge badge-${healthTone(r.embedding_state)}` }, `embed: ${r.embedding_state}`));
      }

      const actionsCell = el('div', { class: 'repos-row-actions' },
        el('button', {
          type: 'button',
          class: isScoped ? 'btn btn-primary btn-sm' : 'btn btn-ghost btn-sm',
          dataset: { action: 'scope-repo', repo: name },
          onClick: () => ctx.ui.navigate('repos', { subview: 'list', repo: isScoped ? '' : name }),
        }, isScoped ? 'Scoped' : 'Scope'),
        el('button', {
          type: 'button',
          class: 'btn btn-ghost btn-sm',
          dataset: { action: 'sync-repo', repo: name },
          onClick: async () => {
            const originState = state;
            try {
              await ctx.api.post('/api/repos/sync', { repo: name });
              if (state !== originState || !originState?.mounted) return;
              const curCtx = originState.ctx || ctx;
              originState.repoActionFeedback = { tone: 'ok', text: `Synced ${name}` };
              curCtx.ui.emitToast?.(`Synced ${name}`, 'ok');
              if (originState.subview === 'list') await refresh(curCtx);
            } catch (err) {
              if (state !== originState || !originState?.mounted) return;
              const curCtx = originState.ctx || ctx;
              const msg = formatApiErr(err);
              originState.repoActionFeedback = { tone: 'danger', text: msg };
              curCtx.ui.emitToast?.(msg, 'danger');
              if (originState.subview === 'list') renderRepositoriesSubview(curCtx);
            }
          },
        }, 'Sync'),
        el('button', {
          type: 'button',
          class: 'btn btn-ghost btn-sm',
          dataset: { action: 'pin-repo', repo: name },
          disabled: !adminOK,
          title: adminOK ? (r.pinned ? 'Unpin repository' : 'Pin repository') : ADMIN_DISABLED_TIP,
          onClick: async () => {
            const originState = state;
            try {
              await ctx.api.post('/api/repos/pin', { repo: name, pinned: !r.pinned });
              if (state !== originState || !originState?.mounted) return;
              const curCtx = originState.ctx || ctx;
              originState.repoActionFeedback = { tone: 'ok', text: `${r.pinned ? 'Unpinned' : 'Pinned'} ${name}` };
              curCtx.ui.emitToast?.(`${r.pinned ? 'Unpinned' : 'Pinned'} ${name}`, 'ok');
              if (originState.subview === 'list') await refresh(curCtx);
            } catch (err) {
              if (state !== originState || !originState?.mounted) return;
              const curCtx = originState.ctx || ctx;
              const msg = formatApiErr(err);
              originState.repoActionFeedback = { tone: 'danger', text: msg };
              curCtx.ui.emitToast?.(msg, 'danger');
              if (originState.subview === 'list') renderRepositoriesSubview(curCtx);
            }
          },
        }, r.pinned ? 'Unpin' : 'Pin'),
        el('button', {
          type: 'button',
          class: 'btn btn-danger btn-sm',
          dataset: { action: 'remove-repo', repo: name },
          disabled: !adminOK,
          title: adminOK ? 'Remove repository' : ADMIN_DISABLED_TIP,
          onClick: () => {
            state.removingRepo = state.removingRepo === name ? '' : name;
            state.removeOptions = {};
            renderRepositoriesSubview(ctx);
          },
        }, 'Remove'),
      );

      rows.push(el('tr', { dataset: { row: name } },
        el('td', null,
          el('div', { class: 'repos-name-cell' },
            statusDot(healthTone(r.health)),
            el('strong', { class: 'mono' }, name),
          ),
          nameBadges.length ? el('div', { class: 'repos-badge-row' }, nameBadges) : null,
          r.health_reason ? el('div', { class: 'muted repos-subline' }, r.health_reason) : null,
        ),
        el('td', null,
          el('div', { class: 'mono repos-subline' }, shaSummary),
          el('div', { class: 'muted repos-subline' },
            lag.tone ? el('span', { class: `badge badge-${lag.tone}` }, lag.text) : lag.text,
            ` · ${r.watcher_state || 'idle'} · ${relTime(r.last_repo_sync)}`,
          ),
        ),
        el('td', { class: 'num' },
          el('div', { class: 'tabular' }, fmtBytes(diskBytes)),
          el('div', { class: 'muted repos-subline tabular' },
            `${Number(r.files_indexed || 0)} files · ${Number(r.symbol_count || 0)} syms`,
          ),
          outlines > 0
            ? el('div', { class: 'muted repos-subline tabular' }, `${outlines} outlines`)
            : null,
        ),
        el('td', { class: 'num' },
          el('div', { class: 'tabular' }, String(Number(r.queries_24h || 0))),
          el('div', { class: 'muted repos-subline tabular' }, `${Number(r.total_queries || 0)} total`),
        ),
        el('td', null,
          r.pinned
            ? el('span', { class: 'badge badge-info' }, 'Pinned')
            : el('div', { class: 'muted repos-subline tabular' },
                `Idle ${Number(r.idle_days || 0).toFixed(1)}d`,
              ),
          r.last_used_at ? el('div', { class: 'muted repos-subline' }, relTime(r.last_used_at)) : null,
        ),
        el('td', null, actionsCell),
      ));

      if (state.removingRepo === name) {
        const options = state.removeOptions;
        const [forceCb, deleteDataCb] = ['force', 'delete_data'].map((field) => {
          const box = el('input', { type: 'checkbox', dataset: { field, repo: name }, onChange: () => { options[field] = box.checked; } });
          box.checked = Boolean(options[field]);
          return box;
        });
        rows.push(el('tr', { class: 'remove-confirm-row', dataset: { row: `remove ${name}` } },
          el('td', { colspan: '6' },
            el('div', { class: 'remove-confirm-bar' },
              el('span', null, `Remove ${name}?`),
              el('label', { class: 'repos-check-label' }, forceCb, 'force'),
              el('label', { class: 'repos-check-label' }, deleteDataCb, 'delete_data'),
              el('button', {
                type: 'button',
                class: 'btn btn-danger btn-sm',
                dataset: { action: 'confirm-remove', repo: name },
                onClick: async () => {
                  const originState = state;
                  const force = Boolean(forceCb.checked);
                  const deleteData = Boolean(deleteDataCb.checked);
                  const path = `/api/repos?repo=${encodeURIComponent(name)}&force=${force}&delete_data=${deleteData}`;
                  try {
                    await ctx.api.del(path);
                    if (state !== originState || !originState?.mounted) return;
                    const curCtx = originState.ctx || ctx;
                    originState.removingRepo = '';
                    originState.repoActionFeedback = { tone: 'ok', text: `Removed ${name}` };
                    curCtx.ui.emitToast?.(`Removed ${name}`, 'ok');
                    await Promise.all([
                      originState.subview === 'list' ? refresh(curCtx) : Promise.resolve(),
                      curCtx.ui.refreshOverview?.(),
                    ]);
                  } catch (err) {
                    if (state !== originState || !originState?.mounted) return;
                    const curCtx = originState.ctx || ctx;
                    const msg = formatApiErr(err);
                    originState.repoActionFeedback = { tone: 'danger', text: msg };
                    curCtx.ui.emitToast?.(msg, 'danger');
                    if (originState.subview === 'list') renderRepositoriesSubview(curCtx);
                  }
                },
              }, 'Confirm Remove'),
              el('button', {
                type: 'button',
                class: 'btn btn-ghost btn-sm',
                dataset: { action: 'cancel-remove', repo: name },
                onClick: () => { state.removingRepo = ''; renderRepositoriesSubview(ctx); },
              }, 'Cancel'),
            ),
          ),
        ));
      }
    }

    tableContent = el('div', tableArea('Repositories'),
      el('table', { class: 'data-table repos-table' },
        el('colgroup', null,
          el('col', { class: 'col-repo' }),
          el('col', { class: 'col-sync' }),
          el('col', { class: 'col-size' }),
          el('col', { class: 'col-queries' }),
          el('col', { class: 'col-retention' }),
          el('col', { class: 'col-actions' }),
        ),
        el('thead', null,
          el('tr', null,
            el('th', { scope: 'col' }, 'Repository'),
            el('th', { scope: 'col' }, 'Index / Sync'),
            el('th', { scope: 'col', class: 'num' }, 'Size / Symbols'),
            el('th', { scope: 'col', class: 'num' }, 'Queries'),
            el('th', { scope: 'col' }, 'Retention'),
            el('th', { scope: 'col' }, 'Actions'),
          ),
        ),
        el('tbody', null, rows),
      ),
    );
  }

  clearAndAppend(state.bodyEl, [
    errMsg ? renderInlineErrorBanner(ctx, errMsg, () => void refresh(ctx)) : null,
    el('section', { class: 'panel-card', id: 'reposSection' },
      el('div', { class: 'panel-head' }, headLeft, headActions),
      addRepoForm,
      mountLocalForm,
      feedbackEl,
      tableContent,
    ),
  ]);
}

// ============================================================================
// Sub-Tab 2: Auto Reviews (#autoReviewsPanel — PR #463 parity)
// ============================================================================

function filterReviews(items, search) {
  const q = String(search || '').trim().toLowerCase();
  if (!q) return items;
  return items.filter((r) => {
    const hay = [
      r.repo,
      r.pr_number ? `#${r.pr_number}` : '',
      r.pr_title,
      r.head_sha,
      r.mode,
      r.status,
      r.runner,
      r.provider,
      r.model,
      r.effort,
      r.trace_id,
      r.error,
    ].filter(Boolean).join(' ').toLowerCase();
    return hay.includes(q);
  });
}

function renderAutoReviewsSubview(ctx) {
  const { el, clearAndAppend, fmtTokens, fmtDur, relTime, emptyState, errorState } = ctx.ui;
  flushDisposers();

  const data = state.lastGood.reviews;
  const errMsg = state.lastError.reviews;
  if (!data) {
    if (errMsg) {
      clearAndAppend(state.bodyEl, errorState(errMsg, () => void refresh(ctx)));
    } else {
      clearAndAppend(state.bodyEl, ctx.ui.skeletonRows(5));
    }
    return;
  }

  const adminOK = isAdminAllowed(ctx);
  const allItems = Array.isArray(data.items) ? data.items : [];
  const filtered = filterReviews(allItems, ctx.state.search);
  ctx.ui.setSearchSummary(filtered.length, allItems.length, 'reviews');

  const counts = data.counts || {};
  const allowlist = Array.isArray(data.allowlist) ? data.allowlist : [];
  const denylist = Array.isArray(data.denylist) ? data.denylist : [];

  const disabledHint = !data.enabled
    ? el('div', { class: 'repos-hint-banner' },
        el('strong', null, 'Auto Reviews disabled.'),
        ' Enable automated PR reviews by setting ',
        el('code', { class: 'mono' }, '[auto_review] enabled = true'),
        ' in ',
        el('code', { class: 'mono' }, 'repos.toml'),
        '.',
      )
    : null;

  const configStrip = el('div', { class: 'repos-config-strip' },
    el('span', { class: data.enabled ? 'badge badge-ok' : 'badge' }, data.enabled ? 'Enabled' : 'Disabled'),
    el('span', { class: data.running_manager ? 'badge badge-info' : 'badge' },
      data.running_manager ? 'Manager active' : 'Manager idle',
    ),
    data.mode ? el('span', { class: 'badge' }, `mode: ${data.mode}`) : null,
    data.runner
      ? el('span', { class: 'badge' }, `runner: ${data.runner}${data.runner_model ? ` / ${data.runner_model}` : ''}`)
      : null,
    data.skip_existing_before
      ? el('span', { class: 'badge' }, `skip_before: ${data.skip_existing_before}`)
      : null,
    ...allowlist.map((a) => el('span', { class: 'badge badge-ok' }, `allow: ${a}`)),
    ...denylist.map((d) => el('span', { class: 'badge badge-danger' }, `deny: ${d}`)),
  );

  const counterPairs = [
    ['Total', counts.total ?? 0, 'neutral'],
    ['Running', counts.running ?? 0, 'info'],
    ['Completed', counts.completed ?? 0, 'ok'],
    ['Shadow', counts.shadow ?? 0, 'warn'],
    ['Dry Run', counts.dry_run ?? 0, 'warn'],
    ['Skipped', counts.skipped ?? 0, 'neutral'],
    ['Failed', counts.failed ?? 0, 'danger'],
    ['Findings', counts.total_findings ?? 0, 'neutral'],
  ];
  const countersBar = el('div', { class: 'repos-counters-bar' },
    counterPairs.map(([label, val, tone]) =>
      el('div', { class: `repos-counter tone-${tone}` },
        el('span', { class: 'repos-counter-label' }, label),
        el('strong', { class: 'repos-counter-val tabular' }, String(val)),
      ),
    ),
  );

  // Filters + Trigger Manual Review toggle
  const repoFilterInput = el('input', {
    id: 'autoReviewRepoFilter',
    'aria-label': 'Filter reviews by repository',
    class: 'repos-review-repo-input',
    type: 'text',
    placeholder: 'owner/repo',
    value: state.reviewRepoFilter || ctx.state.repo || '',
    onChange: (ev) => {
      state.reviewRepoFilter = String(ev.target.value || '').trim();
      void refresh(ctx);
    },
  });

  const statusFilterSelect = el('select', {
    id: 'autoReviewStatusFilter',
    'aria-label': 'Filter reviews by status',
    onChange: (ev) => {
      state.reviewStatusFilter = String(ev.target.value || '').trim();
      void refresh(ctx);
    },
  },
    ['', 'running', 'completed', 'shadow', 'dry_run', 'skipped', 'failed'].map((st) => {
      const opt = el('option', { value: st }, st ? st : 'All statuses');
      if (st === state.reviewStatusFilter) opt.setAttribute('selected', '');
      return opt;
    }),
  );
  statusFilterSelect.value = state.reviewStatusFilter;

  const filterBar = el('div', { class: 'form-row repos-review-filters' },
    repoFilterInput,
    statusFilterSelect,
    el('button', {
      type: 'button',
      class: 'btn btn-ghost btn-sm',
      dataset: { action: 'refresh-reviews' },
      onClick: () => void refresh(ctx),
    }, 'Refresh'),
    el('button', {
      type: 'button',
      class: 'btn btn-primary btn-sm',
      dataset: { action: 'toggle-trigger-review' },
      disabled: !adminOK,
      title: adminOK ? 'Trigger a manual PR auto-review' : ADMIN_DISABLED_TIP,
      onClick: () => {
        state.showTriggerReview = !state.showTriggerReview;
        renderAutoReviewsSubview(ctx);
      },
    }, 'Trigger Manual Review'),
  );

  // Slide-down Trigger Manual Review form
  const triggerRepoInput = el('input', {
    id: 'triggerReviewRepo',
    type: 'text',
    placeholder: 'owner/repo',
    value: resolveGitHubSlugForRepo(ctx, ctx.state.repo || ''),
    required: true,
  });
  const triggerPRInput = el('input', {
    id: 'triggerReviewPR',
    type: 'number',
    min: '1',
    placeholder: 'PR #',
    required: true,
  });
  const triggerModeSelect = el('select', { id: 'triggerReviewMode' },
    el('option', { value: '' }, 'Default mode'),
    el('option', { value: 'shadow' }, 'shadow'),
    el('option', { value: 'comment' }, 'comment'),
    el('option', { value: 'dry_run' }, 'dry_run'),
  );

  const triggerMsgEl = el('div', {
    id: 'triggerReviewMsg',
    class: state.triggerFeedback ? `repos-feedback tone-${state.triggerFeedback.tone}` : 'repos-feedback',
    hidden: !state.triggerFeedback,
    role: state.triggerFeedback?.tone === 'danger' ? 'alert' : 'status',
  }, state.triggerFeedback?.text || '');

  const triggerForm = el('form', {
    id: 'triggerReviewForm',
    class: 'compose-panel',
    hidden: !state.showTriggerReview,
    onSubmit: async (ev) => {
      ev.preventDefault();
      const repo = String(triggerRepoInput.value || '').trim();
      const pr = Number(triggerPRInput.value);
      const mode = String(triggerModeSelect.value || '').trim();
      if (!repo || !Number.isInteger(pr) || pr <= 0) {
        state.triggerFeedback = { tone: 'danger', text: 'Enter a valid owner/repo and positive PR number.' };
        renderAutoReviewsSubview(ctx);
        return;
      }
      const payload = { repo, pr };
      if (mode) payload.mode = mode;
      const originState = state;
      try {
        const res = await ctx.api.post('/api/auto-reviews/run', payload);
        if (state !== originState || !originState?.mounted) return;
        const curCtx = originState.ctx || ctx;
        const st = String(res?.status || 'queued').toLowerCase();
        const text = st === 'already_queued'
          ? `Review already queued for ${res?.repo || repo}#${res?.pr || pr} (${res?.mode || mode || 'default'}).`
          : `Review queued (${st}) for ${res?.repo || repo}#${res?.pr || pr} (${res?.mode || mode || 'default'}).`;
        originState.triggerFeedback = { tone: 'ok', text };
        curCtx.ui.emitToast?.(text, 'ok');
        if (originState.subview === 'reviews') await refresh(curCtx);
      } catch (err) {
        if (state !== originState || !originState?.mounted) return;
        const curCtx = originState.ctx || ctx;
        const msg = formatApiErr(err);
        originState.triggerFeedback = { tone: 'danger', text: msg };
        curCtx.ui.emitToast?.(msg, 'danger');
        if (originState.subview === 'reviews') renderAutoReviewsSubview(curCtx);
      }
    },
  },
    el('div', { class: 'form-row' },
      el('span', { class: 'badge badge-info' }, 'Manual Review'),
      triggerRepoInput,
      triggerPRInput,
      triggerModeSelect,
      el('button', { type: 'submit', class: 'btn btn-primary btn-sm', disabled: !adminOK, title: adminOK ? '' : ADMIN_DISABLED_TIP }, 'Run Review'),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        onClick: () => { state.showTriggerReview = false; renderAutoReviewsSubview(ctx); },
      }, 'Close'),
    ),
    triggerMsgEl,
  );
  registerDisposer(ctx.ui.pauseAutoRefreshWhileEditing?.(triggerForm));

  const rollups = Array.isArray(data.rollups?.by_runner_model) ? data.rollups.by_runner_model : [];
  const rollupSection = rollups.length > 0
    ? el('div', { ...tableArea('Review totals'), class: 'table-wrap repos-rollups-wrap', id: 'autoReviewRollups' },
        el('table', { class: 'data-table reviews-rollups-table' },
          el('thead', null,
            el('tr', null,
              el('th', { scope: 'col' }, 'Runner / Provider / Model'),
              el('th', { scope: 'col', class: 'num' }, 'Runs'),
              el('th', { scope: 'col', class: 'num' }, 'Success'),
              el('th', { scope: 'col', class: 'num' }, 'Findings / PR'),
              el('th', { scope: 'col', class: 'num' }, 'Tokens'),
              el('th', { scope: 'col', class: 'num' }, 'Avg Duration'),
            ),
          ),
          el('tbody', null, rollups.map((g) => {
            const label = [g.runner || '—', g.provider, g.model, g.effort].filter(Boolean).join(' / ');
            const terminal = Number(g.succeeded || 0) + Number(g.failed || 0);
            const succPct = terminal > 0 ? `${Math.round(Number(g.success_rate || 0) * 100)}%` : '—';
            const fPerPR = Number(g.unique_prs || 0) > 0 ? Number(g.findings_per_pr || 0).toFixed(2) : '—';
            const totalTok = Number(g.total_input_tokens || 0) + Number(g.total_output_tokens || 0);
            const metaSub = [];
            if (Number(g.total_cache_read_tokens || 0) > 0) metaSub.push(`cache ${fmtTokens(g.total_cache_read_tokens)}`);
            if (Number(g.total_reasoning_tokens || 0) > 0) metaSub.push(`rsn ${fmtTokens(g.total_reasoning_tokens)}`);
            const runSub = [];
            if (Number(g.total_turns || 0) > 0) runSub.push(`${g.total_turns}t`);
            if (Number(g.total_tool_calls || 0) > 0) runSub.push(`${g.total_tool_calls} tools`);
            if (Number(g.total_followup_rounds || 0) > 0) runSub.push(`${g.total_followup_rounds} fu`);
            return el('tr', null,
              el('td', { class: 'mono' }, label),
              el('td', { class: 'num tabular' },
                el('div', null, String(Number(g.total || 0))),
                runSub.length > 0 ? el('div', { class: 'muted repos-subline' }, runSub.join(' · ')) : null,
              ),
              el('td', { class: 'num tabular' },
                el('div', null, succPct),
                terminal > 0 ? el('div', { class: 'muted repos-subline' }, `${g.succeeded || 0}/${terminal}`) : null,
              ),
              el('td', { class: 'num tabular' },
                el('div', null, fPerPR),
                el('div', { class: 'muted repos-subline' }, `${g.total_findings || 0} / ${g.unique_prs || 0} PR${Number(g.unique_prs || 0) === 1 ? '' : 's'}${Number(g.total_removed || 0) > 0 ? ` · -${g.total_removed}` : ''}`),
              ),
              el('td', { class: 'num tabular' },
                el('div', null, totalTok > 0 ? `${fmtTokens(totalTok)} tok` : '—'),
                metaSub.length > 0 ? el('div', { class: 'muted repos-subline' }, metaSub.join(' · ')) : null,
              ),
              el('td', { class: 'num tabular' }, g.avg_duration_ms ? fmtDur(g.avg_duration_ms) : '—'),
            );
          })),
        ),
      )
    : null;

  let tableContent;
  if (filtered.length === 0) {
    tableContent = emptyState(
      allItems.length === 0 ? 'No auto-review runs recorded yet' : 'No review runs match your filter',
      allItems.length === 0
        ? 'Trigger a manual review or enable [auto_review] in repos.toml to review allowlisted PRs automatically.'
        : 'Adjust the search or status filter to view other runs.',
    );
  } else {
    const rows = filtered.map((r) => {
      const totalTok = Number(r.input_tokens || 0) + Number(r.output_tokens || 0);
      const shaShort = r.head_sha ? String(r.head_sha).slice(0, 8) : '—';
      const tone = reviewStatusTone(r.status);
      const tid = String(r.trace_id || '').trim();
      const safeTrace = SAFE_TRACE_ID.test(tid) ? tid : '';
      const findingSub = [];
      if (Number(r.inline_count || 0) > 0) findingSub.push(`${r.inline_count} inline`);
      if (Number(r.removed_count || 0) > 0) findingSub.push(`-${r.removed_count} removed`);
      const runnerParts = [r.runner || '—'];
      if (r.provider) runnerParts.push(r.provider);
      const modelParts = [];
      if (r.model) modelParts.push(r.model);
      if (r.effort) modelParts.push(r.effort);
      const execParts = [];
      if (Number(r.turns || 0) > 0) execParts.push(`${r.turns}t`);
      if (Number(r.tool_calls || 0) > 0) execParts.push(`${r.tool_calls} tools`);
      if (Number(r.followup_rounds || 0) > 0) execParts.push(`${r.followup_rounds} fu`);
      const tokSub = [];
      if (Number(r.cache_read_tokens || 0) > 0) tokSub.push(`cache ${fmtTokens(r.cache_read_tokens)}`);
      if (Number(r.reasoning_tokens || 0) > 0) tokSub.push(`rsn ${fmtTokens(r.reasoning_tokens)}`);
      return el('tr', { dataset: { row: r.id } },
        el('td', null,
          safeGitHubPRLink(el, r.repo, r.pr_number),
          r.pr_title ? el('div', { class: 'muted repos-subline' }, r.pr_title) : null,
        ),
        el('td', { class: 'mono' },
          el('div', null, shaShort),
          safeTrace
            ? el('a', {
                class: 'trace-link repos-subline',
                href: `/dashboard?view=telemetry&subview=traces&trace_id=${encodeURIComponent(safeTrace)}`,
                onClick: (ev) => {
                  if (ev.defaultPrevented || ev.button !== 0 || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
                  if (typeof ctx.ui?.navigate === 'function') {
                    ev.preventDefault();
                    ctx.ui.navigate('telemetry', { subview: 'traces', params: { trace_id: safeTrace } });
                  }
                },
              }, `Trace ${safeTrace.slice(0, 8)}`)
            : null,
        ),
        el('td', null, el('span', { class: 'badge' }, r.mode || '—')),
        el('td', null,
          el('span', { class: `badge badge-${tone}` }, r.status || 'unknown'),
          r.error ? el('div', { class: 'repos-err-text repos-subline' }, r.error) : null,
        ),
        el('td', { class: 'num tabular' },
          String(Number(r.findings_count || 0)),
          findingSub.length > 0
            ? el('div', { class: 'muted repos-subline' }, findingSub.join(' · '))
            : null,
        ),
        el('td', null,
          el('div', { class: 'mono repos-subline' }, runnerParts.join(' / ')),
          modelParts.length > 0 ? el('div', { class: 'muted repos-subline mono' }, modelParts.join(' · ')) : null,
          execParts.length > 0 ? el('div', { class: 'muted repos-subline' }, execParts.join(' · ')) : null,
        ),
        el('td', { class: 'num tabular' },
          el('div', null, totalTok > 0 ? `${fmtTokens(totalTok)} tok` : '—'),
          tokSub.length > 0 ? el('div', { class: 'muted repos-subline' }, tokSub.join(' · ')) : null,
          el('div', { class: 'muted repos-subline' }, r.duration_ms ? fmtDur(r.duration_ms) : '—'),
        ),
        el('td', { class: 'muted' }, relTime(r.updated_at_iso || r.updated_at)),
      );
    });

    tableContent = el('div', tableArea('Auto reviews'),
      el('table', { class: 'data-table reviews-table' },
        el('colgroup', null,
          el('col', { class: 'col-pr' }),
          el('col', { class: 'col-sha' }),
          el('col', { class: 'col-mode' }),
          el('col', { class: 'col-status' }),
          el('col', { class: 'col-findings' }),
          el('col', { class: 'col-runner' }),
          el('col', { class: 'col-tokens' }),
          el('col', { class: 'col-updated' }),
        ),
        el('thead', null,
          el('tr', null,
            el('th', { scope: 'col' }, 'Repo / PR'),
            el('th', { scope: 'col' }, 'Head SHA'),
            el('th', { scope: 'col' }, 'Mode'),
            el('th', { scope: 'col' }, 'Status'),
            el('th', { scope: 'col', class: 'num' }, 'Findings'),
            el('th', { scope: 'col' }, 'Runner / Model'),
            el('th', { scope: 'col', class: 'num' }, 'Tokens / Duration'),
            el('th', { scope: 'col' }, 'Updated'),
          ),
        ),
        el('tbody', null, rows),
      ),
    );
  }

  clearAndAppend(state.bodyEl, [
    errMsg ? renderInlineErrorBanner(ctx, errMsg, () => void refresh(ctx)) : null,
    el('section', { class: 'panel-card', id: 'autoReviewsPanel' },
      el('div', { class: 'panel-head' },
        el('h2', { class: 'panel-title' }, 'Auto Reviews'),
        filterBar,
      ),
      disabledHint,
      configStrip,
      countersBar,
      rollupSection,
      triggerForm,
      tableContent,
    ),
  ]);
}

// ============================================================================
// Sub-Tab 3: Embedding & Storage
// (#embedTelemetrySection, #storageHygieneSection, #schemaPanel)
// ============================================================================

function filterHistoryByDays(history, days) {
  if (!Array.isArray(history) || history.length === 0) return [];
  const latest = history.reduce((acc, s) => Math.max(acc, Number(s.timestamp_unix_ms || 0)), 0) || Date.now();
  const cutoff = latest - days * 86400_000;
  return history.filter((s) => Number(s.timestamp_unix_ms || 0) >= cutoff);
}

function renderEmbeddingSection(ctx, dashData, query) {
  const { el, fmtDur, relTime } = ctx.ui;
  const tel = dashData?.embedding_telemetry || {};
  const active = Array.isArray(tel.active) ? tel.active : [];
  const samples = Array.isArray(tel.samples) ? tel.samples : [];
  const allRecent = Array.isArray(tel.recent) ? tel.recent : [];
  const recent = query
    ? allRecent.filter((r) => `${r.repo || ''} ${r.stage || ''} ${r.error || ''}`.toLowerCase().includes(query))
    : allRecent;

  const latestSample = samples.length ? samples[samples.length - 1] : null;
  const vramText = latestSample && Number(latestSample.vram_used_mb || 0) > 0
    ? `${latestSample.vram_used_mb} / ${latestSample.vram_total_mb || '?'} MB VRAM`
    : 'VRAM n/a';

  const summaryBadge = active.length > 0
    ? el('span', { class: 'badge badge-info' }, `${active.length} active backfill${active.length === 1 ? '' : 's'} · ${vramText}`)
    : el('span', { class: 'badge' }, 'Idle · no active GPU embedding backfill');

  const activeList = active.length > 0
    ? el('div', { class: 'embed-active-list' }, active.map((a) => {
        const done = Number(a.chunks_done || 0);
        const total = Number(a.chunks_total || 0);
        const pct = total > 0 ? Math.min(100, Math.round((done / total) * 100)) : 0;
        const repoSample = [...samples].reverse().find((s) => s.repo === a.repo) || latestSample;
        const rowVram = repoSample && Number(repoSample.vram_used_mb || 0) > 0
          ? `${repoSample.vram_used_mb} / ${repoSample.vram_total_mb || '?'} MB`
          : '—';
        return el('div', { class: 'embed-progress-item' },
          el('div', { class: 'embed-progress-head' },
            el('strong', { class: 'mono' }, a.repo || 'unknown'),
            el('span', { class: 'badge' }, a.stage || 'embed'),
            el('span', { class: 'mono muted tabular' }, `${done} / ${total} (${pct}%)`),
            el('span', { class: 'mono muted tabular' }, `${Number(a.chunks_per_sec || 0).toFixed(1)} ch/s · VRAM ${rowVram}`),
          ),
          el('div', { class: 'embed-bar-track', role: 'progressbar', 'aria-valuenow': String(pct), 'aria-valuemin': '0', 'aria-valuemax': '100' },
            el('div', { class: 'embed-bar-fill', style: `width:${pct}%` }),
          ),
        );
      }))
    : el('p', { class: 'muted repos-subline' }, 'Idle · GPU embedding workers are standing by.');

  const throughputValues = samples.map((s) => Number(s.chunks_per_sec || 0));
  const peakRate = throughputValues.length ? Math.max(...throughputValues) : 0;
  const latestRate = latestSample ? Number(latestSample.chunks_per_sec || 0) : 0;

  const throughputCard = el('div', { class: 'embed-chart-card' },
    el('div', { class: 'embed-chart-head' },
      el('span', { class: 'repos-counter-label' }, 'Throughput (chunks/sec)'),
      el('span', { class: 'mono muted tabular' },
        samples.length ? `latest ${latestRate.toFixed(1)} · peak ${peakRate.toFixed(1)} · ${vramText}` : 'No samples',
      ),
    ),
    buildSparklineSVG(throughputValues, {
      width: 360,
      height: 64,
      stroke: 'var(--accent-secondary)',
      fill: 'color-mix(in srgb, var(--accent-secondary) 14%, transparent)',
      label: 'GPU embedding throughput sparkline',
    }),
  );

  const recentTable = recent.length > 0
    ? el('div', tableArea('Recent embedding jobs'),
        el('table', { class: 'data-table embed-recent-table' },
          el('thead', null,
            el('tr', null,
              el('th', { scope: 'col' }, 'Repository'),
              el('th', { scope: 'col' }, 'Stage'),
              el('th', { scope: 'col', class: 'num' }, 'Chunks'),
              el('th', { scope: 'col', class: 'num' }, 'Duration'),
              el('th', { scope: 'col', class: 'num' }, 'Avg ch/s'),
              el('th', { scope: 'col' }, 'Completed'),
            ),
          ),
          el('tbody', null, recent.map((r) =>
            el('tr', null,
              el('td', { class: 'mono' }, r.repo || '—'),
              el('td', null,
                el('span', { class: 'badge' }, r.stage || '—'),
                r.error ? el('div', { class: 'repos-err-text repos-subline' }, r.error) : null,
              ),
              el('td', { class: 'num tabular' }, String(Number(r.chunks || 0))),
              el('td', { class: 'num tabular' }, fmtDur(r.duration_ms)),
              el('td', { class: 'num tabular' }, Number(r.avg_chunks_per_sec || 0).toFixed(1)),
              el('td', { class: 'muted' }, relTime(r.completed_at_iso)),
            ),
          )),
        ),
      )
    : null;

  return {
    node: el('section', { class: 'panel-card', id: 'embedTelemetrySection' },
      el('div', { class: 'panel-head' },
        el('h2', { class: 'panel-title' }, 'GPU Embedding Telemetry'),
        summaryBadge,
      ),
      el('div', { class: 'embed-grid' },
        el('div', { class: 'embed-card' }, activeList),
        throughputCard,
      ),
      recentTable,
    ),
    shown: recent.length,
    total: allRecent.length,
  };
}

function renderStorageHygieneSection(ctx, dashData, schemaData, query) {
  const { el, fmtBytes, emptyState } = ctx.ui;
  const hygiene = schemaData?.storage_hygiene || dashData?.storage_hygiene || {};
  const warnings = Array.isArray(schemaData?.storage_warnings)
    ? schemaData.storage_warnings
    : (Array.isArray(hygiene.warnings) ? hygiene.warnings : []);
  const history = Array.isArray(dashData?.storage_history) ? dashData.storage_history : [];
  const filteredHist = filterHistoryByDays(history, state.storageRangeDays);

  const rangeToggle = el('div', { class: 'filter-strip repos-range-toggle', role: 'group', 'aria-label': 'Storage trend window' },
    [7, 30].map((d) =>
      el('button', {
        type: 'button',
        class: 'filter-pill',
        dataset: { range: String(d) },
        'aria-pressed': String(state.storageRangeDays === d),
        onClick: () => {
          state.storageRangeDays = d;
          renderStorageSubview(ctx);
        },
      }, `${d}d`),
    ),
  );

  const criticalBanner = warnings.length > 0
    ? el('div', { class: 'repos-critical-banner', role: 'alert' },
        el('strong', null, `${warnings.length} storage warning${warnings.length === 1 ? '' : 's'}: `),
        warnings.map((w) => `${w.target ? `[${w.target}] ` : ''}${w.message || w.kind}`).join(' · '),
      )
    : null;

  const lastSample = filteredHist.length ? filteredHist[filteredHist.length - 1] : null;
  const sparkDefs = [
    {
      title: 'Total Disk',
      val: lastSample ? fmtBytes(lastSample.total_disk_bytes) : '—',
      series: filteredHist.map((s) => Number(s.total_disk_bytes || 0)),
      stroke: 'var(--accent-secondary)',
      fill: 'color-mix(in srgb, var(--accent-secondary) 14%, transparent)',
    },
    {
      title: 'Column Assets (TCA)',
      val: lastSample ? fmtBytes(lastSample.total_tca_bytes) : '—',
      series: filteredHist.map((s) => Number(s.total_tca_bytes || 0)),
      stroke: 'var(--accent-text)',
      fill: 'color-mix(in srgb, var(--accent-text) 14%, transparent)',
    },
    {
      title: 'Unknown Segments',
      val: lastSample ? String(Number(lastSample.unknown_column_segments || 0)) : '—',
      series: filteredHist.map((s) => Number(s.unknown_column_segments || 0)),
      stroke: 'var(--accent-red)',
      fill: 'color-mix(in srgb, var(--accent-red) 14%, transparent)',
    },
    {
      title: 'Unlinked FDs',
      val: lastSample ? String(Number(lastSample.unlinked_fds || 0)) : '—',
      series: filteredHist.map((s) => Number(s.unlinked_fds || 0)),
      stroke: 'var(--accent-red)',
      fill: 'color-mix(in srgb, var(--accent-red) 14%, transparent)',
    },
  ];

  const sparkGrid = el('div', { class: 'storage-spark-grid' },
    sparkDefs.map((sp) =>
      el('div', { class: 'storage-spark-card' },
        el('div', { class: 'storage-spark-head' },
          el('span', { class: 'repos-counter-label' }, sp.title),
          el('strong', { class: 'mono tabular' }, sp.val),
        ),
        buildSparklineSVG(sp.series, {
          width: 220,
          height: 52,
          stroke: sp.stroke,
          fill: sp.fill,
          label: `${sp.title} ${state.storageRangeDays}d sparkline`,
        }),
      ),
    ),
  );

  const allDbs = Array.isArray(hygiene.databases) ? hygiene.databases : [];
  const dbs = query
    ? allDbs.filter((d) => String(d.target || '').toLowerCase().includes(query))
    : allDbs;

  const dbTable = dbs.length > 0
    ? el('div', tableArea('Storage by repository'),
        el('table', { class: 'data-table storage-table' },
          el('thead', null,
            el('tr', null,
              el('th', { scope: 'col' }, 'Database'),
              el('th', { scope: 'col', class: 'num' }, 'Total'),
              el('th', { scope: 'col' }, 'Index / Leaf / Value / Assets'),
              el('th', { scope: 'col', class: 'num' }, 'Reclaimable'),
              el('th', { scope: 'col' }, 'Auto-Compact'),
              el('th', { scope: 'col' }, 'Warnings'),
            ),
          ),
          el('tbody', null, dbs.map((db) => {
            const reclaimBytes = Number(db.compact_reclaimable_bytes || 0) + Number(db.reclaimable_column_bytes || 0);
            const bg = db.background_compaction;
            const bgLabel = bg
              ? (bg.enabled ? `On (${bg.compactions || 0}/${bg.runs || 0})` : 'Off')
              : '—';
            const dbWarns = Array.isArray(db.warnings) ? db.warnings : [];
            return el('tr', null,
              el('td', { class: 'mono' }, db.target || '—'),
              el('td', { class: 'num tabular' }, fmtBytes(db.total_bytes)),
              el('td', { class: 'mono repos-subline tabular' },
                `${fmtBytes(db.index_db_bytes)} / ${fmtBytes(db.leaf_vlog_bytes)} / ${fmtBytes(db.value_vlog_bytes)} / ${fmtBytes(db.column_assets_bytes)}`,
              ),
              el('td', { class: 'num tabular' }, fmtBytes(reclaimBytes)),
              el('td', null,
                el('span', { class: bg?.enabled ? 'badge badge-ok' : 'badge' }, bgLabel),
                bg?.last_err ? el('div', { class: 'repos-err-text repos-subline' }, bg.last_err) : null,
              ),
              el('td', null,
                dbWarns.length > 0
                  ? el('span', { class: 'badge badge-danger' }, `${dbWarns.length} warning${dbWarns.length === 1 ? '' : 's'}`)
                  : el('span', { class: 'badge badge-ok' }, 'Clean'),
              ),
            );
          })),
        ),
      )
    : emptyState('No storage hygiene data', 'Database storage telemetry will appear once databases are inspected.');

  return {
    node: el('section', { class: 'panel-card', id: 'storageHygieneSection' },
      el('div', { class: 'panel-head' },
        el('div', { class: 'repos-head-left' },
          el('h2', { class: 'panel-title' }, 'Storage Hygiene & Fleet Trends'),
          el('span', { class: 'muted mono repos-subline' }, `${filteredHist.length} snapshots (${state.storageRangeDays}d)`),
        ),
        rangeToggle,
      ),
      criticalBanner,
      sparkGrid,
      dbTable,
    ),
    shown: dbs.length,
    total: allDbs.length,
  };
}

function renderSchemaPanel(ctx, schemaData, query) {
  const { el, emptyState } = ctx.ui;
  const rep = schemaData || {};
  const allCols = Array.isArray(rep.collections) ? rep.collections : [];
  const cols = query
    ? allCols.filter((c) => String(c.name || '').toLowerCase().includes(query))
    : allCols;

  const hitPct = Number(rep.index_hit_rate_pct || 0).toFixed(1);
  const summaryText = `Indexed: ${Number(rep.indexed_queries || 0)} · Full scans: ${Number(rep.full_scan_queries || 0)} · Hit rate: ${hitPct}%`;

  const refreshBtn = el('button', {
    type: 'button',
    class: 'btn btn-ghost btn-sm',
    dataset: { action: 'refresh-schema' },
    disabled: state.schemaRefreshing,
    onClick: async () => {
      const originState = state;
      if (!originState) return;
      originState.schemaRefreshing = true;
      renderStorageSubview(ctx);
      try {
        // Direct GET /api/schema-health?refresh=true (NEVER via /api/batch).
        const fresh = await ctx.api.get('/api/schema-health?refresh=true');
        if (state !== originState || !originState.mounted) return;
        if (originState.lastGood.storage) {
          originState.lastGood.storage = { ...originState.lastGood.storage, schema: fresh };
        } else {
          originState.lastGood.storage = { dash: {}, schema: fresh };
        }
        originState.lastError.storage = null;
        ctx.ui.emitToast?.('Refreshed TreeDB schema & storage hygiene stats', 'ok');
      } catch (err) {
        if (state !== originState || !originState.mounted) return;
        const msg = formatApiErr(err);
        originState.lastError.storage = msg;
        ctx.ui.emitToast?.(msg, 'danger');
      } finally {
        originState.schemaRefreshing = false;
        if (state === originState && originState.mounted && originState.subview === 'storage') {
          renderStorageSubview(originState.ctx || ctx);
        }
      }
    },
  }, state.schemaRefreshing ? 'Refreshing…' : 'Refresh Index Stats');

  const tableContent = cols.length > 0
    ? el('div', tableArea('Database schemas'),
        el('table', { class: 'data-table schema-table' },
          el('thead', null,
            el('tr', null,
              el('th', { scope: 'col' }, 'Collection'),
              el('th', { scope: 'col' }, 'Format'),
              el('th', { scope: 'col', class: 'num' }, 'Docs'),
              el('th', { scope: 'col' }, 'Secondary Indexes'),
              el('th', { scope: 'col' }, 'Text Indexes'),
            ),
          ),
          el('tbody', null, cols.map((c) => {
            const idxs = Array.isArray(c.indexes) ? c.indexes : [];
            const txtIdxs = Array.isArray(c.text_indexes) ? c.text_indexes : [];
            return el('tr', null,
              el('td', { class: 'mono' }, c.name || '—'),
              el('td', null, el('span', { class: 'badge' }, c.document_format || 'json')),
              el('td', { class: 'num tabular' }, String(Number(c.document_count || 0))),
              el('td', null,
                idxs.length > 0
                  ? el('div', { class: 'repos-badge-row' }, idxs.map((idx) =>
                      el('span', { class: 'badge mono' },
                        `${idx.name || idx.field} (${idx.hits || 0})`,
                      ),
                    ))
                  : el('span', { class: 'muted' }, '—'),
              ),
              el('td', null,
                txtIdxs.length > 0
                  ? el('div', { class: 'repos-badge-row' }, txtIdxs.map((t) => el('span', { class: 'badge badge-info mono' }, t)))
                  : el('span', { class: 'muted' }, '—'),
              ),
            );
          })),
        ),
      )
    : emptyState('No collection metadata available', 'Click Refresh Index Stats to inspect control.db.');

  return {
    node: el('section', { class: 'panel-card', id: 'schemaPanel' },
      el('div', { class: 'panel-head' },
        el('div', { class: 'repos-head-left' },
          el('h2', { class: 'panel-title' }, 'TreeDB Schema & Index Health (control.db)'),
          el('span', { class: 'muted mono repos-subline tabular' }, summaryText),
        ),
        refreshBtn,
      ),
      tableContent,
    ),
    shown: cols.length,
    total: allCols.length,
  };
}

function renderStorageSubview(ctx) {
  const { clearAndAppend, errorState } = ctx.ui;
  flushDisposers();

  const data = state.lastGood.storage;
  const errMsg = state.lastError.storage;
  if (!data) {
    if (errMsg) {
      clearAndAppend(state.bodyEl, errorState(errMsg, () => void refresh(ctx)));
    } else {
      clearAndAppend(state.bodyEl, ctx.ui.skeletonRows(5));
    }
    return;
  }

  const query = String(ctx.state.search || '').trim().toLowerCase();
  const embed = renderEmbeddingSection(ctx, data.dash, query);
  const storage = renderStorageHygieneSection(ctx, data.dash, data.schema, query);
  const schema = renderSchemaPanel(ctx, data.schema, query);

  ctx.ui.setSearchSummary(
    embed.shown + storage.shown + schema.shown,
    embed.total + storage.total + schema.total,
    'items',
  );

  clearAndAppend(state.bodyEl, [
    errMsg ? renderInlineErrorBanner(ctx, errMsg, () => void refresh(ctx)) : null,
    embed.node,
    storage.node,
    schema.node,
  ]);
}

function renderActiveSubview(ctx) {
  if (!state || !state.mounted) return;
  if (isStandalone(ctx)) {
    renderStandaloneNotice(ctx);
    return;
  }
  renderSubtabBar(ctx);
  if (state.subview === 'reviews') {
    renderAutoReviewsSubview(ctx);
  } else if (state.subview === 'storage') {
    renderStorageSubview(ctx);
  } else {
    renderRepositoriesSubview(ctx);
  }
}

// ============================================================================
// Lifecycle: mount / refresh / onSearch / unmount
// ============================================================================

function mount(ctx) {
  const { el, clearAndAppend, skeletonRows } = ctx.ui;
  state = createViewState();
  state.mounted = true;
  state.ctx = ctx;
  state.subview = normalizeSubview(ctx.state.subview);

  if (isStandalone(ctx)) {
    renderStandaloneNotice(ctx);
    return;
  }

  state.tabBarEl = el('div', { class: 'subtab-bar', role: 'tablist', 'aria-label': 'Repositories sections' });
  state.bodyEl = el('div', { class: 'repos-subview-body' }, skeletonRows(5));

  clearAndAppend(ctx.root, [
    el('div', { class: 'repos-view', dataset: { view: 'repos' } },
      state.tabBarEl,
      state.bodyEl,
    ),
  ]);
  renderSubtabBar(ctx);
}

async function refresh(ctx, signal) {
  if (!state || !state.mounted) return;
  state.ctx = ctx;

  if (isStandalone(ctx)) {
    renderStandaloneNotice(ctx);
    return;
  }

  const originState = state;
  const sub = normalizeSubview(ctx.state.subview);
  originState.subview = sub;
  const myGen = ++originState.reqGen[sub];
  renderSubtabBar(ctx);

  if (!originState.lastGood[sub]) {
    ctx.ui.clearAndAppend(originState.bodyEl, ctx.ui.skeletonRows(5));
  }

  try {
    if (sub === 'list') {
      const sp = new URLSearchParams();
      sp.set('compact', '1');
      sp.set('memory', 'skip');
      sp.set('window', ctx.state.window || '24h');
      if (ctx.state.repo) sp.set('repo', ctx.state.repo);
      const data = await ctx.api.get(`/api/dashboard?${sp.toString()}`, { signal });
      if (signal?.aborted || state !== originState || !originState.mounted || myGen !== originState.reqGen[sub]) return;
      originState.lastGood.list = data || {};
      originState.lastError.list = null;
    } else if (sub === 'reviews') {
      const sp = new URLSearchParams();
      sp.set('limit', '50');
      const effectiveRepo = originState.reviewRepoFilter || resolveGitHubSlugForRepo(ctx, ctx.state.repo || '');
      if (effectiveRepo) sp.set('repo', effectiveRepo);
      if (originState.reviewStatusFilter) sp.set('status', originState.reviewStatusFilter);
      const data = await ctx.api.get(`/api/auto-reviews?${sp.toString()}`, { signal });
      if (signal?.aborted || state !== originState || !originState.mounted || myGen !== originState.reqGen[sub]) return;
      originState.lastGood.reviews = data || {};
      originState.lastError.reviews = null;
    } else if (sub === 'storage') {
      const batchRes = await ctx.api.batch([
        { id: 'dash', path: '/api/dashboard?compact=1&memory=skip' },
        { id: 'schema', path: '/api/schema-health' },
      ], { signal });
      if (signal?.aborted || state !== originState || !originState.mounted || myGen !== originState.reqGen[sub]) return;
      const dashSub = batchRes?.results?.dash;
      const schemaSub = batchRes?.results?.schema;
      const dashOK = dashSub && dashSub.status >= 200 && dashSub.status < 300;
      const schemaOK = schemaSub && schemaSub.status >= 200 && schemaSub.status < 300;
      if (!dashOK && !schemaOK) {
        throw new Error(dashSub?.body?.error || schemaSub?.body?.error || 'Failed to load storage telemetry');
      }
      originState.lastGood.storage = {
        dash: dashOK ? dashSub.body : (originState.lastGood.storage?.dash || {}),
        schema: schemaOK ? schemaSub.body : (originState.lastGood.storage?.schema || {}),
      };
      originState.lastError.storage = (!dashOK || !schemaOK)
        ? (dashSub?.body?.error || schemaSub?.body?.error || 'Partial storage telemetry error')
        : null;
    }
  } catch (err) {
    if (signal?.aborted || state !== originState || !originState.mounted || myGen !== originState.reqGen[sub]) return;
    originState.lastError[sub] = formatApiErr(err);
  }

  if (state === originState && originState.mounted && originState.subview === sub) {
    renderActiveSubview(originState.ctx || ctx);
  }
}

function onSearch(ctx, query) {
  if (!state || !state.mounted) return;
  const effCtx = query !== undefined
    ? { ...ctx, state: { ...ctx.state, search: String(query) } }
    : ctx;
  state.ctx = effCtx;
  renderActiveSubview(effCtx);
}

function unmount() {
  flushDisposers();
  if (state) {
    state.mounted = false;
    state = null;
  }
}

export default {
  id: 'repos',
  title: 'Repos',
  searchPlaceholder: 'Filter mounted repositories, auto reviews, storage, or collections…',
  mount,
  refresh,
  onSearch,
  unmount,
};
