// Compute & Leases View (D5 #470)
// Unified Compute Pool, FIFO Waitlist Queue, and Cooperative Leases panel.
// Safe DOM construction only via ctx.ui.el / clearAndAppend.

const LEASE_STATUS_OPTIONS = ['open', 'active', 'stale', 'overridden', 'released', 'all'];

function fmtSec(sec) {
  const v = Math.max(0, Math.round(Number(sec || 0)));
  if (v < 60) return `${v}s`;
  if (v < 3600) {
    const m = Math.floor(v / 60);
    const s = v % 60;
    return s > 0 ? `${m}m ${s}s` : `${m}m`;
  }
  const h = Math.floor(v / 3600);
  const m = Math.floor((v % 3600) / 60);
  return m > 0 ? `${h}h ${m}m` : `${h}h`;
}

function waitDurationSec(createdAt) {
  const ts = Number(createdAt || 0);
  if (!Number.isFinite(ts) || ts <= 0) return 0;
  const sec = ts > 1e12 ? ts / 1000 : ts;
  return Math.max(0, Math.floor(Date.now() / 1000 - sec));
}

function isSubOK(sub) {
  return Boolean(sub && sub.status >= 200 && sub.status < 300 && sub.body && typeof sub.body === 'object');
}

function hostStatusTone(status) {
  switch (String(status || '').toLowerCase()) {
    case 'active': return 'ok';
    case 'draining': return 'warn';
    case 'offline': return 'danger';
    default: return 'neutral';
  }
}

function effectiveStateTone(state) {
  switch (String(state || '').toLowerCase()) {
    case 'ready': return 'badge-ok';
    case 'busy': return 'badge-info';
    case 'bench_lock':
    case 'draining': return 'badge-warn';
    case 'overloaded':
    case 'unreachable':
    case 'offline':
    case 'expired': return 'badge-danger';
    default: return '';
  }
}

function leaseStateBadgeClass(state) {
  switch (String(state || '').toLowerCase()) {
    case 'active': return 'badge-ok';
    case 'stale': return 'badge';
    case 'overridden': return 'badge-info';
    default: return '';
  }
}

function swapToneClass(swap) {
  switch (String(swap || '').toLowerCase()) {
    case 'critical': return 'badge-danger';
    case 'warn': return 'badge-warn';
    case 'normal': return 'badge-ok';
    default: return '';
  }
}

function matchesNeedle(needle, fields) {
  if (!needle) return true;
  for (const f of fields) {
    if (f === undefined || f === null) continue;
    if (Array.isArray(f)) {
      for (const item of f) {
        if (String(item || '').toLowerCase().includes(needle)) return true;
      }
    } else if (String(f).toLowerCase().includes(needle)) {
      return true;
    }
  }
  return false;
}

function createViewState() {
  return {
    mounted: false,
    ctx: null,
    computeSnap: null,
    leasesData: null,
    computeError: '',
    leasesError: '',
    leaseStatus: 'open',
    leaseRepo: '',
    leaseHolder: '',
    search: '',
    lastAppliedParamStatus: '',
    highlightReleaseAllStale: false,
    pendingStaleScroll: false,
    showRegisterHostForm: false,
    showClaimLeaseForm: false,
    pendingConfirm: null, // { kind, key, extra? }
    overrideDraft: null,  // { resource, repo, reason }
    releaseAllBusy: false,
    releaseAllOutcome: null, // { released, total, failures: [{ resource, error }] }
    poolFormCleanup: null,
    leasesFormCleanup: null,
    els: {
      rootWrap: null,
      errorBanner: null,
      poolPanel: null,
      poolSummary: null,
      poolFormHost: null,
      poolBody: null,
      waitlistPanel: null,
      waitlistSummary: null,
      waitlistBody: null,
      leasesPanel: null,
      leasesSummary: null,
      leasesActions: null,
      leasesFormHost: null,
      leasesFilterBar: null,
      leasesOutcomeHost: null,
      leasesBody: null,
    },
  };
}

let st = createViewState();

function closeFormHost(host, cleanupKey, ctx = st.ctx) {
  if (host) {
    try {
      const active = typeof document !== 'undefined' ? document.activeElement : null;
      if (active && host.contains?.(active)) {
        const formEl = host.querySelector?.('form') || host.firstChild || host;
        let sawFocusOut = false;
        const onFocusOut = () => { sawFocusOut = true; };
        formEl?.addEventListener?.('focusout', onFocusOut);
        try {
          if (typeof active.blur === 'function') {
            active.blur();
          }
        } finally {
          formEl?.removeEventListener?.('focusout', onFocusOut);
        }
        if (!sawFocusOut) {
          const ev = typeof Event === 'function'
            ? new Event('focusout', { bubbles: true })
            : { type: 'focusout', bubbles: true };
          formEl?.dispatchEvent?.(ev);
          if (formEl !== host && !ev.bubbles) {
            host.dispatchEvent?.(ev);
          }
        }
      }
    } catch {}
  }
  const cleanup = st[cleanupKey];
  if (typeof cleanup === 'function') {
    st[cleanupKey] = null;
    try { cleanup(); } catch {}
  }
  if (host) {
    host.hidden = true;
    if (ctx?.ui?.clearAndAppend) {
      ctx.ui.clearAndAppend(host);
    } else if (typeof host.replaceChildren === 'function') {
      host.replaceChildren();
    }
  }
}

function clearPauseCleanups() {
  closeFormHost(st.els?.poolFormHost, 'poolFormCleanup');
  closeFormHost(st.els?.leasesFormHost, 'leasesFormCleanup');
  try {
    const active = typeof document !== 'undefined' ? document.activeElement : null;
    if (active && st.els?.rootWrap?.contains?.(active) && typeof active.blur === 'function') {
      active.blur();
    }
  } catch {}
}

function registerEditPause(ctx, formEl, cleanupKey) {
  if (typeof st[cleanupKey] === 'function') {
    const prev = st[cleanupKey];
    st[cleanupKey] = null;
    try { prev(); } catch {}
  }
  if (!ctx?.ui?.pauseAutoRefreshWhileEditing || !formEl) return;
  const cleanup = ctx.ui.pauseAutoRefreshWhileEditing(formEl);
  if (typeof cleanup === 'function') st[cleanupKey] = cleanup;
}

function buildLeasesPath(ctx) {
  const sp = new URLSearchParams();
  sp.set('status', st.leaseStatus || 'open');
  sp.set('limit', '200');
  const effRepo = (st.leaseRepo || ctx?.state?.repo || '').trim();
  if (effRepo) sp.set('repo', effRepo);
  const effHolder = (st.leaseHolder || '').trim();
  if (effHolder) sp.set('agent_id', effHolder);
  return '/api/leases?' + sp.toString();
}

function applyDeepLinkParams(ctx) {
  const paramStatus = String(ctx?.state?.params?.status || '').trim().toLowerCase();
  if (paramStatus && LEASE_STATUS_OPTIONS.includes(paramStatus) && paramStatus !== st.lastAppliedParamStatus) {
    st.lastAppliedParamStatus = paramStatus;
    st.leaseStatus = paramStatus;
    if (paramStatus === 'stale') {
      st.highlightReleaseAllStale = true;
      st.pendingStaleScroll = true;
    }
    return true;
  }
  if (!paramStatus) {
    st.lastAppliedParamStatus = '';
  }
  return false;
}

function collectPendingOffers(computeSnap) {
  const offers = [];
  const hosts = Array.isArray(computeSnap?.hosts) ? computeSnap.hosts : [];
  for (const hs of hosts) {
    const active = Array.isArray(hs?.active_leases) ? hs.active_leases : [];
    for (const l of active) {
      if (String(l?.state || '').toLowerCase() === 'pending_ack') {
        offers.push({
          isOffer: true,
          state: 'pending_ack',
          lease_id: l.lease_id,
          waiter_id: l.pending_waiter_id || l.lease_id,
          agent_id: l.holder_agent_id,
          host_id: l.host_id || hs.host?.host_id || '',
          workload: l.workload,
          repo: l.repo || '',
          task_ref: l.task_ref || '',
          slots: l.slots || 1,
          exclusive: Boolean(l.exclusive),
          ack_in_sec: Number(l.ack_in_sec || 0),
          created_at: l.created_at || 0,
        });
      }
    }
  }
  return offers;
}

function renderTopErrorBanner(ctx) {
  const { el, clearAndAppend } = ctx.ui;
  const host = st.els.errorBanner;
  if (!host) return;
  const msgs = [];
  if (st.computeError && st.computeSnap) msgs.push(`Compute Pool: ${st.computeError}`);
  if (st.leasesError && st.leasesData) msgs.push(`Cooperative Leases: ${st.leasesError}`);
  if (msgs.length === 0) {
    host.hidden = true;
    clearAndAppend(host);
    return;
  }
  host.hidden = false;
  clearAndAppend(
    host,
    el('div', { class: 'compute-error-banner', role: 'alert' },
      el('span', { class: 'compute-error-text' }, `Refresh failed (showing last good snapshot): ${msgs.join(' · ')}`),
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-primary',
        onClick: () => void refresh(ctx),
      }, 'Retry'),
    ),
  );
}

function renderRegisterHostForm(ctx) {
  const { el, clearAndAppend } = ctx.ui;
  const host = st.els.poolFormHost;
  if (!host) return;
  if (!st.showRegisterHostForm) {
    closeFormHost(host, 'poolFormCleanup', ctx);
    return;
  }
  host.hidden = false;
  if (host.firstChild) return;

  const hostIdInput = el('input', { type: 'text', name: 'host_id', placeholder: 'host_id (e.g. host185)', required: true });
  const sshInput = el('input', { type: 'text', name: 'ssh_target', placeholder: 'ssh_target (e.g. user@192.168.0.185 or local)' });
  const kindSelect = el('select', { name: 'kind' },
    el('option', { value: 'lan' }, 'lan'),
    el('option', { value: 'local' }, 'local'),
    el('option', { value: 'cloud' }, 'cloud'),
  );
  const osInput = el('input', { type: 'text', name: 'os', placeholder: 'os (linux)', value: 'linux' });
  const archInput = el('input', { type: 'text', name: 'arch', placeholder: 'arch (amd64)', value: 'amd64' });
  const coresInput = el('input', { type: 'number', name: 'cores', placeholder: 'cores', min: '1', value: '8' });
  const memInput = el('input', { type: 'number', name: 'mem_total_gb', placeholder: 'RAM GiB', min: '1', step: '0.5', value: '32' });
  const slotsInput = el('input', { type: 'number', name: 'max_slots', placeholder: 'max_slots', min: '1', value: '2' });
  const tagsInput = el('input', { type: 'text', name: 'tags', placeholder: 'tags (comma-separated, e.g. bench,nvme)' });
  const notesInput = el('input', { type: 'text', name: 'notes', placeholder: 'notes (optional)' });
  const exclCheckbox = el('input', { type: 'checkbox', name: 'allow_exclusive', checked: true });
  exclCheckbox.checked = true;

  const form = el('form', {
    class: 'compose-panel compute-form',
    onSubmit: async (ev) => {
      ev.preventDefault();
      const hostID = hostIdInput.value.trim();
      if (!hostID) {
        ctx.ui.emitToast?.('host_id is required', 'danger');
        return;
      }
      const tags = tagsInput.value.split(',').map((t) => t.trim()).filter(Boolean);
      const payload = {
        host_id: hostID,
        ssh_target: sshInput.value.trim(),
        kind: kindSelect.value || 'lan',
        os: osInput.value.trim(),
        arch: archInput.value.trim(),
        cores: Number(coresInput.value) || 0,
        mem_total_gb: Number(memInput.value) || 0,
        max_slots: Number(slotsInput.value) || 1,
        tags,
        allow_exclusive: Boolean(exclCheckbox.checked),
        notes: notesInput.value.trim(),
      };
      const originSt = st;
      try {
        await ctx.api.post('/api/compute/hosts', payload);
        if (st !== originSt || !originSt.mounted) return;
        const curCtx = originSt.ctx || ctx;
        curCtx.ui.emitToast?.(`Registered compute host ${hostID}`, 'ok');
        st.showRegisterHostForm = false;
        closeFormHost(st.els.poolFormHost, 'poolFormCleanup', curCtx);
        await refresh(curCtx);
        if (st !== originSt || !originSt.mounted) return;
        (originSt.ctx || curCtx).ui.refreshOverview?.();
      } catch (err) {
        if (st !== originSt || !originSt.mounted) return;
        (originSt.ctx || ctx).ui.emitToast?.(err?.message || 'Failed to register host', 'danger');
      }
    },
  },
    el('div', { class: 'form-row' }, hostIdInput, sshInput, kindSelect),
    el('div', { class: 'form-row' }, osInput, archInput, coresInput, memInput, slotsInput),
    el('div', { class: 'form-row' },
      tagsInput,
      notesInput,
      el('label', { class: 'compute-check-label' }, exclCheckbox, 'Allow exclusive'),
    ),
    el('div', { class: 'form-row compute-form-actions' },
      el('button', { type: 'submit', class: 'btn btn-primary btn-sm' }, 'Register Host'),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        onClick: () => {
          st.showRegisterHostForm = false;
          renderRegisterHostForm(ctx);
        },
      }, 'Cancel'),
    ),
  );

  clearAndAppend(host, form);
  registerEditPause(ctx, form, 'poolFormCleanup');
}

function renderComputeLeaseRow(ctx, lease, isStale) {
  const { el } = ctx.ui;
  const stateLower = String(lease.state || (isStale ? 'stale' : 'active')).toLowerCase();
  const stale = Boolean(isStale || lease.is_stale || stateLower === 'stale');
  const pendingAck = stateLower === 'pending_ack';

  let timingNode;
  if (stale) {
    timingNode = el('span', {
      class: 'badge tabular',
      title: 'Expired or missed affirmation; slot already freed. Auto-clears during maintenance 24h after original expiry.',
    }, `abandoned ${fmtSec(lease.stale_for_sec)}`);
  } else if (pendingAck) {
    timingNode = el('span', { class: 'badge badge-info tabular' }, `offer ${fmtSec(lease.ack_in_sec)} left`);
  } else if (Number(lease.affirm_in_sec) > 0) {
    timingNode = el('span', { class: 'badge tabular', title: 'Next 20m affirm check-in' }, `affirm in ${fmtSec(lease.affirm_in_sec)}`);
  } else if (Number(lease.affirm_deadline) > 0) {
    timingNode = el('span', { class: 'badge badge-warn tabular', title: 'Affirm check-in overdue' }, 'affirm overdue');
  } else if (Number(lease.expires_in_sec) > 0) {
    timingNode = el('span', { class: 'badge tabular' }, `ttl ${fmtSec(lease.expires_in_sec)}`);
  } else {
    timingNode = el('span', { class: 'badge' }, stateLower);
  }

  const repoTask = [lease.repo, lease.task_ref].filter(Boolean).join(' · ') || '—';
  const confirmKey = `compute-lease:${lease.lease_id}`;
  const isConfirming = st.pendingConfirm?.kind === 'compute-lease' && st.pendingConfirm?.key === confirmKey;

  let actionArea;
  if (stale) {
    actionArea = el('div', { class: 'compute-lease-actions' },
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-ghost',
        dataset: { action: 'release-compute-lease', leaseId: lease.lease_id },
        onClick: async () => {
          const originSt = st;
          try {
            await ctx.api.post('/api/compute/leases/release', {
              lease_id: lease.lease_id,
              agent_id: 'owner',
              force: false,
            });
            if (st !== originSt || !originSt.mounted) return;
            const curCtx = originSt.ctx || ctx;
            curCtx.ui.emitToast?.(`Released stale compute lease ${lease.lease_id}`, 'ok');
            await refresh(curCtx);
            if (st !== originSt || !originSt.mounted) return;
            (originSt.ctx || curCtx).ui.refreshOverview?.();
          } catch (err) {
            if (st !== originSt || !originSt.mounted) return;
            (originSt.ctx || ctx).ui.emitToast?.(err?.message || 'Failed to release stale lease', 'danger');
          }
        },
      }, 'Dismiss'),
    );
  } else if (isConfirming) {
    actionArea = el('div', { class: 'compute-lease-actions inline-confirm' },
      el('span', { class: 'confirm-label' }, `Force release ${lease.holder_agent_id}?`),
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-danger',
        dataset: { action: 'confirm-release-compute-lease', leaseId: lease.lease_id },
        onClick: async () => {
          const originSt = st;
          try {
            await ctx.api.post('/api/compute/leases/release', {
              lease_id: lease.lease_id,
              agent_id: 'owner',
              force: true,
            });
            if (st !== originSt || !originSt.mounted) return;
            const curCtx = originSt.ctx || ctx;
            st.pendingConfirm = null;
            curCtx.ui.emitToast?.(`Force-released compute lease ${lease.lease_id}`, 'ok');
            await refresh(curCtx);
            if (st !== originSt || !originSt.mounted) return;
            (originSt.ctx || curCtx).ui.refreshOverview?.();
          } catch (err) {
            if (st !== originSt || !originSt.mounted) return;
            (originSt.ctx || ctx).ui.emitToast?.(err?.message || 'Failed to release compute lease', 'danger');
          }
        },
      }, 'Confirm'),
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-ghost',
        onClick: () => {
          st.pendingConfirm = null;
          renderAll(ctx);
        },
      }, 'Cancel'),
    );
  } else {
    actionArea = el('div', { class: 'compute-lease-actions' },
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-ghost',
        dataset: { action: 'release-compute-lease', leaseId: lease.lease_id },
        onClick: () => {
          st.pendingConfirm = { kind: 'compute-lease', key: confirmKey };
          renderAll(ctx);
        },
      }, 'Release'),
    );
  }

  return el('div', {
    class: `compute-lease-row${stale ? ' is-stale' : ''}${pendingAck ? ' is-offer' : ''}`,
    dataset: { leaseId: lease.lease_id },
  },
    el('span', { class: 'badge compute-lease-workload' }, lease.workload || 'custom'),
    lease.exclusive
      ? el('span', { class: 'badge badge-warn compute-lease-excl' }, 'EXCL')
      : el('span', { class: 'badge compute-lease-slots tabular' }, `${lease.slots || 1}s`),
    el('span', { class: 'compute-lease-agent mono', title: lease.lease_id }, lease.holder_agent_id || '—'),
    el('span', { class: 'compute-lease-task muted', title: repoTask }, repoTask),
    el('div', { class: 'compute-lease-timing' }, timingNode),
    actionArea,
  );
}

function renderHostCard(ctx, hs) {
  const { el, statusDot, relTime } = ctx.ui;
  const host = hs.host || {};
  const hostID = host.host_id || 'unknown';
  const maxSlots = Math.max(1, Number(host.max_slots || 0));
  const usedSlots = Math.max(0, Number(hs.used_slots || 0));
  const pct = Math.min(100, Math.round((usedSlots / maxSlots) * 100));
  const activeLeases = Array.isArray(hs.active_leases) ? hs.active_leases : [];
  const staleLeases = Array.isArray(hs.stale_leases) ? hs.stale_leases : [];
  const isActive = String(host.status || '').toLowerCase() === 'active';
  const nextStatus = isActive ? 'draining' : 'active';
  const confirmHostKey = `remove-host:${hostID}`;
  const isConfirmingRemove = st.pendingConfirm?.kind === 'remove-host' && st.pendingConfirm?.key === confirmHostKey;

  const meterFill = el('div', {
    class: `slot-meter-fill${pct >= 100 ? ' is-full' : pct >= 75 ? ' is-high' : ''}`,
  });
  meterFill.style.width = `${pct}%`;

  const hostActions = [
    el('button', {
      type: 'button',
      class: 'btn btn-sm btn-ghost',
      dataset: { action: 'toggle-host-status', hostId: hostID },
      onClick: async () => {
        const originSt = st;
        try {
          await ctx.api.post('/api/compute/hosts/status', { host_id: hostID, status: nextStatus });
          if (st !== originSt || !originSt.mounted) return;
          const curCtx = originSt.ctx || ctx;
          curCtx.ui.emitToast?.(`Host ${hostID} set to ${nextStatus}`, 'ok');
          await refresh(curCtx);
          if (st !== originSt || !originSt.mounted) return;
          (originSt.ctx || curCtx).ui.refreshOverview?.();
        } catch (err) {
          if (st !== originSt || !originSt.mounted) return;
          (originSt.ctx || ctx).ui.emitToast?.(err?.message || `Failed to update ${hostID}`, 'danger');
        }
      },
    }, isActive ? 'Drain' : 'Activate'),
  ];

  if (isConfirmingRemove) {
    const removePrompt = activeLeases.length > 0
      ? `Remove with ${activeLeases.length} active?`
      : `Remove ${hostID}?`;
    hostActions.push(
      el('span', { class: 'confirm-label' }, removePrompt),
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-danger',
        dataset: { action: 'confirm-remove-host', hostId: hostID },
        onClick: async () => {
          const originSt = st;
          try {
            await ctx.api.post('/api/compute/hosts/remove', { host_id: hostID });
            if (st !== originSt || !originSt.mounted) return;
            const curCtx = originSt.ctx || ctx;
            st.pendingConfirm = null;
            curCtx.ui.emitToast?.(`Removed host ${hostID}`, 'ok');
            await refresh(curCtx);
            if (st !== originSt || !originSt.mounted) return;
            (originSt.ctx || curCtx).ui.refreshOverview?.();
          } catch (err) {
            if (st !== originSt || !originSt.mounted) return;
            (originSt.ctx || ctx).ui.emitToast?.(err?.message || `Failed to remove ${hostID}`, 'danger');
          }
        },
      }, 'Confirm Remove'),
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-ghost',
        onClick: () => {
          st.pendingConfirm = null;
          renderAll(ctx);
        },
      }, 'Cancel'),
    );
  } else {
    hostActions.push(
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-danger',
        dataset: { action: 'remove-host', hostId: hostID },
        onClick: () => {
          st.pendingConfirm = { kind: 'remove-host', key: confirmHostKey };
          renderAll(ctx);
        },
      }, 'Remove'),
    );
  }

  // Specs & tags
  const specParts = [];
  if (host.cores) specParts.push(`${host.cores} cores`);
  if (host.mem_total_gb) specParts.push(`${Number(host.mem_total_gb).toFixed(0)} GiB RAM`);
  const osArch = [host.os, host.arch].filter(Boolean).join('/');
  if (osArch) specParts.push(osArch);
  if (host.kind) specParts.push(host.kind);
  if (hs.recommended_go_p) specParts.push(`-p ${hs.recommended_go_p}`);
  if (host.ssh_target) specParts.push(host.ssh_target);

  const tags = Array.isArray(host.tags) ? host.tags : [];

  // Pressure hint
  const pressureNodes = [];
  const p = hs.pressure;
  if (p) {
    const avail = hs.effective_mem_avail_gb ?? p.mem_avail_gb;
    if (avail !== undefined && avail !== null) {
      pressureNodes.push(el('span', { class: 'pressure-chip tabular' }, `avail ${Number(avail).toFixed(1)} GiB`));
    }
    if (p.load1 !== undefined && p.load1 !== null) {
      pressureNodes.push(el('span', { class: 'pressure-chip tabular' }, `load1 ${Number(p.load1).toFixed(2)}`));
    }
    if (p.swap_pressure) {
      pressureNodes.push(el('span', { class: `badge ${swapToneClass(p.swap_pressure)}` }, `swap ${p.swap_pressure}`));
    }
    if (p.observed_at) {
      pressureNodes.push(el('span', { class: 'pressure-chip muted' }, `probe ${relTime(p.observed_at)}`));
    }
  }
  if (hs.unleased_load_warning) {
    pressureNodes.push(el('span', { class: 'badge badge-warn compute-load-warning' }, hs.unleased_load_warning));
  }
  if (hs.probe_error) {
    pressureNodes.push(el('span', { class: 'badge badge-danger' }, `probe err: ${hs.probe_error}`));
  }

  const leaseRows = [
    ...activeLeases.map((l) => renderComputeLeaseRow(ctx, l, false)),
    ...staleLeases.map((l) => renderComputeLeaseRow(ctx, l, true)),
  ];

  return el('article', { class: 'host-card', dataset: { hostId: hostID } },
    el('div', { class: 'host-card-head' },
      el('div', { class: 'host-identity' },
        statusDot(hostStatusTone(host.status)),
        el('strong', { class: 'host-id mono' }, hostID),
        hs.effective_state
          ? el('span', { class: `badge ${effectiveStateTone(hs.effective_state)}` }, hs.effective_state)
          : null,
        hs.exclusive_held ? el('span', { class: 'badge badge-warn' }, 'EXCLUSIVE LOCK') : null,
      ),
      el('div', { class: 'host-slot-meter' },
        el('span', { class: 'slot-meter-label tabular' }, `${usedSlots}/${host.max_slots ?? 0} slots`),
        el('div', { class: 'slot-meter-track', 'aria-hidden': 'true' }, meterFill),
      ),
      el('div', { class: 'host-actions' }, hostActions),
    ),
    el('div', { class: 'host-meta-row' },
      el('span', { class: 'host-specs muted' }, specParts.join(' · ') || '—'),
      tags.length > 0
        ? el('div', { class: 'host-tags' }, tags.map((t) => el('span', { class: 'badge' }, t)))
        : null,
    ),
    host.notes ? el('p', { class: 'host-notes muted' }, host.notes) : null,
    pressureNodes.length > 0 ? el('div', { class: 'host-pressure-row' }, pressureNodes) : null,
    leaseRows.length > 0
      ? el('div', { class: 'host-leases-list' }, leaseRows)
      : el('div', { class: 'host-leases-empty muted' }, 'No active or stale compute leases on this host.'),
  );
}

function renderComputePool(ctx, needle) {
  const { el, clearAndAppend, emptyState, errorState, skeletonRows } = ctx.ui;
  const snap = st.computeSnap;

  if (!snap && st.computeError) {
    clearAndAppend(st.els.poolSummary);
    clearAndAppend(st.els.poolBody, errorState(st.computeError, () => void refresh(ctx)));
    return { shown: 0, total: 0 };
  }
  if (!snap) {
    clearAndAppend(st.els.poolSummary);
    clearAndAppend(st.els.poolBody, skeletonRows(2));
    return { shown: 0, total: 0 };
  }

  const hosts = Array.isArray(snap.hosts) ? snap.hosts : [];
  const derivedTotalSlots = hosts.reduce((acc, hs) => acc + Number(hs?.host?.max_slots || 0), 0);
  const derivedUsedSlots = hosts.reduce((acc, hs) => acc + Number(hs?.used_slots || 0), 0);
  const derivedActive = hosts.reduce((acc, hs) => acc + (Array.isArray(hs?.active_leases) ? hs.active_leases.length : 0), 0);
  const derivedStale = hosts.reduce((acc, hs) => acc + (Array.isArray(hs?.stale_leases) ? hs.stale_leases.length : 0), 0);
  const totalSlots = snap.total_slots != null ? Number(snap.total_slots) : derivedTotalSlots;
  const usedSlots = snap.used_slots != null ? Number(snap.used_slots) : derivedUsedSlots;
  const activeCount = snap.active_leases != null ? Number(snap.active_leases) : derivedActive;
  const staleCount = snap.stale_leases != null ? Number(snap.stale_leases) : derivedStale;

  clearAndAppend(
    st.els.poolSummary,
    el('span', { class: 'badge tabular' }, `${hosts.length} host${hosts.length === 1 ? '' : 's'}`),
    el('span', { class: 'badge tabular' }, `${usedSlots}/${totalSlots} slots`),
    el('span', { class: 'badge badge-ok tabular' }, `${activeCount} active`),
    staleCount > 0 ? el('span', {
      class: 'badge tabular',
      title: 'Expired or missed affirmation; slots already freed. Auto-clears during maintenance 24h after original expiry.',
    }, `${staleCount} abandoned`) : null,
  );

  const visibleHosts = hosts.filter((hs) => {
    if (!needle) return true;
    const h = hs.host || {};
    const leases = [...(hs.active_leases || []), ...(hs.stale_leases || [])];
    const leaseFields = leases.flatMap((l) => [l.holder_agent_id, l.workload, l.repo, l.task_ref, l.lease_id, l.state]);
    return matchesNeedle(needle, [
      h.host_id, h.ssh_target, h.os, h.arch, h.kind, h.status, h.notes, h.tags,
      hs.effective_state, ...leaseFields,
    ]);
  });

  if (hosts.length === 0) {
    clearAndAppend(st.els.poolBody, emptyState('No compute hosts registered', 'Register a Linux or local compute host to enable slot scheduling.'));
  } else if (visibleHosts.length === 0) {
    clearAndAppend(st.els.poolBody, emptyState('No matching compute hosts', `No hosts or compute leases matched "${st.search}".`));
  } else {
    clearAndAppend(st.els.poolBody, el('div', { class: 'host-grid' }, visibleHosts.map((hs) => renderHostCard(ctx, hs))));
  }

  return { shown: visibleHosts.length, total: hosts.length };
}

function renderWaitlistPanel(ctx, needle) {
  const { el, clearAndAppend, emptyState, skeletonRows } = ctx.ui;
  const snap = st.computeSnap;

  if (!snap && st.computeError) {
    clearAndAppend(st.els.waitlistSummary);
    clearAndAppend(st.els.waitlistBody, emptyState('Waitlist unavailable', st.computeError));
    return { shown: 0, total: 0 };
  }
  if (!snap) {
    clearAndAppend(st.els.waitlistSummary);
    clearAndAppend(st.els.waitlistBody, skeletonRows(1));
    return { shown: 0, total: 0 };
  }

  const offers = collectPendingOffers(snap);
  const rawWaitlist = Array.isArray(snap.waitlist) ? snap.waitlist : [];
  const offerByWaiterId = new Map(offers.map((o) => [o.waiter_id, o]));

  // Combine standalone pending_ack offers (not duplicated in waitlist) + waitlist items
  const waitlistIds = new Set(rawWaitlist.map((w) => w.waiter_id));
  const standaloneOffers = offers.filter((o) => !waitlistIds.has(o.waiter_id));

  const combined = [
    ...standaloneOffers,
    ...rawWaitlist.map((w, idx) => {
      const matchedOffer = offerByWaiterId.get(w.waiter_id);
      return {
        ...w,
        queue_position: w.queue_position || idx + 1,
        isOffer: Boolean(matchedOffer || String(w.state || '').toLowerCase() === 'pending_ack' || Number(w.ack_in_sec) > 0),
        ack_in_sec: matchedOffer ? matchedOffer.ack_in_sec : Number(w.ack_in_sec || 0),
        lease_id: matchedOffer ? matchedOffer.lease_id : w.lease_id,
      };
    }),
  ];

  clearAndAppend(
    st.els.waitlistSummary,
    el('span', { class: 'badge tabular' }, `${rawWaitlist.length} queued`),
    offers.length > 0 ? el('span', { class: 'badge badge-info tabular' }, `${offers.length} pending_ack`) : null,
  );

  const visible = combined.filter((item) =>
    matchesNeedle(needle, [
      item.agent_id, item.waiter_id, item.host_id || 'auto', item.workload, item.repo, item.task_ref,
      item.isOffer ? 'pending_ack offer' : 'queued',
    ]),
  );

  if (combined.length === 0) {
    clearAndAppend(st.els.waitlistBody, emptyState('No agents are waiting.', 'Requests for a busy host appear here.'));
  } else if (visible.length === 0) {
    clearAndAppend(st.els.waitlistBody, emptyState('No matching waitlist entries', `No queued requests matched "${st.search}".`));
  } else {
    const rows = visible.map((item) => {
      const repoTask = [item.repo, item.task_ref].filter(Boolean).join(' · ') || '—';
      const isOffer = Boolean(item.isOffer || String(item.state || '').toLowerCase() === 'pending_ack');
      const posLabel = isOffer ? 'OFFER' : `#${item.queue_position}`;
      const waitLabel = isOffer
        ? `pending_ack · ${fmtSec(item.ack_in_sec)} left`
        : `waiting ${fmtSec(waitDurationSec(item.created_at))}`;

      let actionNode;
      if (isOffer) {
        const offerLeaseID = item.lease_id || '';
        const confirmOfferKey = `release-offer:${offerLeaseID}`;
        const isConfirmingOffer = Boolean(offerLeaseID)
          && st.pendingConfirm?.kind === 'release-offer'
          && st.pendingConfirm?.key === confirmOfferKey;

        if (!offerLeaseID) {
          actionNode = el('div', { class: 'waitlist-actions' });
        } else if (isConfirmingOffer) {
          actionNode = el('div', { class: 'waitlist-actions inline-confirm' },
            el('span', { class: 'confirm-label' }, `Release offer ${offerLeaseID}?`),
            el('button', {
              type: 'button',
              class: 'btn btn-sm btn-danger',
              dataset: { action: 'confirm-release-offer', leaseId: offerLeaseID },
              onClick: async () => {
                const originSt = st;
                try {
                  await ctx.api.post('/api/compute/leases/release', {
                    lease_id: offerLeaseID,
                    agent_id: 'owner',
                    force: true,
                  });
                  if (st !== originSt || !originSt.mounted) return;
                  const curCtx = originSt.ctx || ctx;
                  st.pendingConfirm = null;
                  curCtx.ui.emitToast?.(`Released pending_ack offer ${offerLeaseID}`, 'ok');
                  await refresh(curCtx);
                  if (st !== originSt || !originSt.mounted) return;
                  (originSt.ctx || curCtx).ui.refreshOverview?.();
                } catch (err) {
                  if (st !== originSt || !originSt.mounted) return;
                  (originSt.ctx || ctx).ui.emitToast?.(err?.message || 'Failed to release offer', 'danger');
                }
              },
            }, 'Confirm'),
            el('button', {
              type: 'button',
              class: 'btn btn-sm btn-ghost',
              onClick: () => {
                st.pendingConfirm = null;
                renderAll(ctx);
              },
            }, 'Cancel'),
          );
        } else {
          actionNode = el('div', { class: 'waitlist-actions' },
            el('button', {
              type: 'button',
              class: 'btn btn-sm btn-ghost',
              dataset: { action: 'release-offer', leaseId: offerLeaseID },
              onClick: () => {
                st.pendingConfirm = { kind: 'release-offer', key: confirmOfferKey };
                renderAll(ctx);
              },
            }, 'Release Offer'),
          );
        }
      } else {
        const cancelBtn = item.waiter_id
          ? el('button', {
              type: 'button',
              class: 'btn btn-sm btn-ghost',
              dataset: { action: 'cancel-waiter', waiterId: item.waiter_id },
              onClick: async () => {
                const originSt = st;
                try {
                  await ctx.api.post('/api/compute/waitlist/cancel', { waiter_id: item.waiter_id });
                  if (st !== originSt || !originSt.mounted) return;
                  const curCtx = originSt.ctx || ctx;
                  curCtx.ui.emitToast?.(`Cancelled waitlist entry ${item.waiter_id}`, 'ok');
                  await refresh(curCtx);
                  if (st !== originSt || !originSt.mounted) return;
                  (originSt.ctx || curCtx).ui.refreshOverview?.();
                } catch (err) {
                  if (st !== originSt || !originSt.mounted) return;
                  (originSt.ctx || ctx).ui.emitToast?.(err?.message || 'Failed to cancel waiter', 'danger');
                }
              },
            }, 'Cancel')
          : null;
        actionNode = el('div', { class: 'waitlist-actions' }, cancelBtn);
      }

      let hostTarget = item.host_id || '';
      if (!hostTarget && Array.isArray(item.host_ids) && item.host_ids.length) {
        hostTarget = item.host_ids.join('|');
      }
      if (!hostTarget) {
        if (Array.isArray(item.require_tags) && item.require_tags.length) {
          hostTarget = `tags:${item.require_tags.join('&')}`;
        } else if (Array.isArray(item.require_any_tags) && item.require_any_tags.length) {
          hostTarget = `any-tag:${item.require_any_tags.join('|')}`;
        } else {
          hostTarget = 'auto';
        }
      }
      if (Array.isArray(item.exclude_hosts) && item.exclude_hosts.length) {
        hostTarget += ` (-${item.exclude_hosts.join(',')})`;
      }

      return el('div', {
        class: `waitlist-row${isOffer ? ' waitlist-row-offer' : ''}`,
        dataset: { waiterId: item.waiter_id || '' },
      },
        el('span', { class: `badge tabular ${isOffer ? 'badge-info' : ''}` }, posLabel),
        el('span', { class: 'waitlist-agent mono' }, item.agent_id || '—'),
        el('span', { class: 'waitlist-id mono muted', title: item.waiter_id }, item.waiter_id || '—'),
        el('span', { class: 'badge', title: hostTarget }, hostTarget),
        el('div', { class: 'waitlist-workload' },
          el('span', { class: 'badge' }, item.workload || 'custom'),
          item.exclusive ? el('span', { class: 'badge badge-warn' }, 'EXCL') : null,
        ),
        el('span', { class: 'waitlist-task muted', title: repoTask }, repoTask),
        el('span', { class: `badge tabular ${isOffer ? 'badge-info' : ''}` }, waitLabel),
        actionNode,
      );
    });
    clearAndAppend(st.els.waitlistBody, el('div', { class: 'waitlist-list' }, rows));
  }

  return { shown: visible.length, total: combined.length };
}

function renderClaimLeaseForm(ctx) {
  const { el, clearAndAppend } = ctx.ui;
  const host = st.els.leasesFormHost;
  if (!host) return;
  if (!st.showClaimLeaseForm) {
    closeFormHost(host, 'leasesFormCleanup', ctx);
    return;
  }
  host.hidden = false;
  if (host.firstChild) return;

  const resourceInput = el('input', { type: 'text', name: 'resource', placeholder: 'resource (e.g. issue:470 or file:path)', required: true });
  const repoInput = el('input', { type: 'text', name: 'repo', placeholder: 'repo (owner/name)', value: st.leaseRepo || ctx.state?.repo || '' });
  const agentInput = el('input', { type: 'text', name: 'agent_id', placeholder: 'agent_id', value: 'owner' });
  const branchInput = el('input', { type: 'text', name: 'branch', placeholder: 'branch (optional)' });
  const taskInput = el('input', { type: 'text', name: 'task_ref', placeholder: 'task_ref (optional)' });
  const ttlInput = el('input', { type: 'number', name: 'ttl_sec', placeholder: 'ttl_sec', min: '30', value: '300' });
  const summaryInput = el('input', { type: 'text', name: 'summary', placeholder: 'summary (optional)' });

  const form = el('form', {
    class: 'compose-panel compute-form',
    onSubmit: async (ev) => {
      ev.preventDefault();
      const resource = resourceInput.value.trim();
      if (!resource) {
        ctx.ui.emitToast?.('resource is required', 'danger');
        return;
      }
      const payload = {
        resource,
        repo: repoInput.value.trim(),
        agent_id: agentInput.value.trim() || 'owner',
        branch: branchInput.value.trim(),
        task_ref: taskInput.value.trim(),
        summary: summaryInput.value.trim(),
        ttl_sec: Number(ttlInput.value) || 300,
      };
      const originSt = st;
      try {
        await ctx.api.post('/api/leases/acquire', payload);
        if (st !== originSt || !originSt.mounted) return;
        const curCtx = originSt.ctx || ctx;
        curCtx.ui.emitToast?.(`Claimed lease on ${resource}`, 'ok');
        st.showClaimLeaseForm = false;
        closeFormHost(st.els.leasesFormHost, 'leasesFormCleanup', curCtx);
        await refresh(curCtx);
        if (st !== originSt || !originSt.mounted) return;
        (originSt.ctx || curCtx).ui.refreshOverview?.();
      } catch (err) {
        if (st !== originSt || !originSt.mounted) return;
        (originSt.ctx || ctx).ui.emitToast?.(err?.message || 'Failed to claim lease', 'danger');
      }
    },
  },
    el('div', { class: 'form-row' }, resourceInput, repoInput, agentInput),
    el('div', { class: 'form-row' }, branchInput, taskInput, ttlInput, summaryInput),
    el('div', { class: 'form-row compute-form-actions' },
      el('button', { type: 'submit', class: 'btn btn-primary btn-sm' }, 'Claim Lease'),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        onClick: () => {
          st.showClaimLeaseForm = false;
          renderClaimLeaseForm(ctx);
        },
      }, 'Cancel'),
    ),
  );

  clearAndAppend(host, form);
  registerEditPause(ctx, form, 'leasesFormCleanup');
}

async function runReleaseAllStale(ctx) {
  if (st.releaseAllBusy) return;
  const originSt = st;
  st.releaseAllBusy = true;
  st.releaseAllOutcome = null;
  renderAll(originSt.ctx || ctx);

  try {
    const sp = new URLSearchParams({ status: 'stale', limit: '500' });
    const effRepo = (st.leaseRepo || ctx.state?.repo || '').trim();
    if (effRepo) sp.set('repo', effRepo);
    const effHolder = (st.leaseHolder || '').trim();
    if (effHolder) sp.set('agent_id', effHolder);
    const res = await ctx.api.get('/api/leases?' + sp.toString());
    if (st !== originSt || !originSt.mounted) return;
    const fetched = Array.isArray(res?.leases) ? res.leases : [];
    const staleLeases = fetched.filter((l) => {
      const isStale = String(l.state || '').toLowerCase() === 'stale' || Boolean(l.is_stale);
      if (!isStale) return false;
      if (effHolder && String(l.holder_agent_id || '').trim() !== effHolder) return false;
      return true;
    });

    const total = staleLeases.length;
    let released = 0;
    const failures = [];

    for (const lease of staleLeases) {
      if (st !== originSt || !originSt.mounted) return;
      try {
        await ctx.api.post('/api/leases/override', {
          resource: lease.resource,
          repo: lease.repo || '',
          agent_id: 'owner',
          reason: 'stale lease cleanup via dashboard',
          force: false,
          release_only: true,
        });
        if (st !== originSt || !originSt.mounted) return;
        released++;
      } catch (err) {
        if (st !== originSt || !originSt.mounted) return;
        failures.push({
          resource: lease.resource,
          error: err?.message || 'failed',
        });
      }
    }

    if (st !== originSt || !originSt.mounted) return;
    const curCtx = originSt.ctx || ctx;
    st.releaseAllOutcome = { released, total, failures };
    const summaryMsg = failures.length === 0
      ? `Released ${released} of ${total} stale leases`
      : `Released ${released} of ${total} stale leases (${failures.length} failed)`;
    curCtx.ui.emitToast?.(summaryMsg, failures.length === 0 ? 'ok' : 'danger');
    await refresh(curCtx);
    if (st !== originSt || !originSt.mounted) return;
    (originSt.ctx || curCtx).ui.refreshOverview?.();
  } catch (err) {
    if (st !== originSt || !originSt.mounted) return;
    (originSt.ctx || ctx).ui.emitToast?.(err?.message || 'Failed to load stale leases', 'danger');
  } finally {
    originSt.releaseAllBusy = false;
    if (st === originSt && originSt.mounted) {
      renderAll(originSt.ctx || ctx);
    }
  }
}

function renderCoopLeaseRow(ctx, lease) {
  const { el, relTime } = ctx.ui;
  const stateLower = String(lease.state || '').toLowerCase();
  const isStale = stateLower === 'stale' || Boolean(lease.is_stale);
  const isOpen = stateLower === 'active' || isStale;
  const isOwner = String(lease.holder_agent_id || '').trim() === 'owner';
  const resKey = lease.resource;

  const confirmForceRetire = st.pendingConfirm?.kind === 'force-retire' && st.pendingConfirm?.key === resKey;
  const confirmForceOverride = st.pendingConfirm?.kind === 'force-override' && st.pendingConfirm?.key === resKey;
  const isDraftingOverride = st.overrideDraft?.resource === resKey;

  let timingText;
  if (isStale) {
    timingText = `not closed cleanly · ${fmtSec(lease.stale_for_sec)}`;
  } else if (stateLower === 'active') {
    timingText = `expires in ${fmtSec(lease.expires_in_sec)}`;
  } else if (lease.released_at) {
    timingText = `${stateLower} ${relTime(lease.released_at)}`;
  } else {
    timingText = stateLower || '—';
  }

  let actionsNode = null;
  if (isOpen) {
    if (isOwner) {
      actionsNode = el('div', { class: 'coop-lease-actions' },
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-ghost',
          dataset: { action: 'release-own-lease', resource: resKey },
          onClick: async () => {
            const originSt = st;
            try {
              await ctx.api.post('/api/leases/release', {
                resource: resKey,
                agent_id: 'owner',
                lease_id: lease.lease_id || '',
                reason: 'released via dashboard',
              });
              if (st !== originSt || !originSt.mounted) return;
              const curCtx = originSt.ctx || ctx;
              curCtx.ui.emitToast?.(`Released lease ${resKey}`, 'ok');
              await refresh(curCtx);
              if (st !== originSt || !originSt.mounted) return;
              (originSt.ctx || curCtx).ui.refreshOverview?.();
            } catch (err) {
              if (st !== originSt || !originSt.mounted) return;
              (originSt.ctx || ctx).ui.emitToast?.(err?.message || `Failed to release ${resKey}`, 'danger');
            }
          },
        }, 'Release'),
      );
    } else if (confirmForceRetire) {
      actionsNode = el('div', { class: 'coop-lease-actions inline-confirm' },
        el('span', { class: 'confirm-label' }, `Active lease (${lease.holder_agent_id}). Force release?`),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-danger',
          dataset: { action: 'confirm-force-retire', resource: resKey },
          onClick: async () => {
            const originSt = st;
            try {
              await ctx.api.post('/api/leases/override', {
                resource: resKey,
                repo: lease.repo || '',
                agent_id: 'owner',
                reason: 'released via dashboard',
                force: true,
                release_only: true,
              });
              if (st !== originSt || !originSt.mounted) return;
              const curCtx = originSt.ctx || ctx;
              st.pendingConfirm = null;
              curCtx.ui.emitToast?.(`Force-released lease ${resKey}`, 'ok');
              await refresh(curCtx);
              if (st !== originSt || !originSt.mounted) return;
              (originSt.ctx || curCtx).ui.refreshOverview?.();
            } catch (err) {
              if (st !== originSt || !originSt.mounted) return;
              (originSt.ctx || ctx).ui.emitToast?.(err?.message || `Force release failed for ${resKey}`, 'danger');
            }
          },
        }, 'Confirm Force Release'),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-ghost',
          onClick: () => {
            st.pendingConfirm = null;
            renderAll(ctx);
          },
        }, 'Cancel'),
      );
    } else if (confirmForceOverride) {
      const reason = st.pendingConfirm?.extra?.reason || 'override via dashboard';
      actionsNode = el('div', { class: 'coop-lease-actions inline-confirm' },
        el('span', { class: 'confirm-label' }, `Active lease (${lease.holder_agent_id}). Force override?`),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-danger',
          dataset: { action: 'confirm-force-override', resource: resKey },
          onClick: async () => {
            const originSt = st;
            try {
              await ctx.api.post('/api/leases/override', {
                resource: resKey,
                repo: lease.repo || '',
                agent_id: 'owner',
                reason,
                force: true,
              });
              if (st !== originSt || !originSt.mounted) return;
              const curCtx = originSt.ctx || ctx;
              st.pendingConfirm = null;
              st.overrideDraft = null;
              curCtx.ui.emitToast?.(`Force-overrode lease ${resKey}`, 'ok');
              await refresh(curCtx);
              if (st !== originSt || !originSt.mounted) return;
              (originSt.ctx || curCtx).ui.refreshOverview?.();
            } catch (err) {
              if (st !== originSt || !originSt.mounted) return;
              (originSt.ctx || ctx).ui.emitToast?.(err?.message || `Force override failed for ${resKey}`, 'danger');
            }
          },
        }, 'Confirm Force Override'),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-ghost',
          onClick: () => {
            st.pendingConfirm = null;
            renderAll(ctx);
          },
        }, 'Cancel'),
      );
    } else if (isDraftingOverride) {
      const reasonInput = el('input', {
        type: 'text',
        class: 'override-reason-input',
        placeholder: 'Override reason (required)',
        value: st.overrideDraft.reason || 'override via dashboard',
      });
      reasonInput.addEventListener('input', () => {
        if (st.overrideDraft) st.overrideDraft.reason = reasonInput.value;
      });
      actionsNode = el('div', { class: 'coop-lease-actions inline-confirm' },
        reasonInput,
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-primary',
          dataset: { action: 'submit-override-lease', resource: resKey },
          onClick: async () => {
            const reason = (reasonInput.value || '').trim();
            if (!reason) {
              ctx.ui.emitToast?.('Override reason is required', 'danger');
              return;
            }
            const originSt = st;
            try {
              await ctx.api.post('/api/leases/override', {
                resource: resKey,
                repo: lease.repo || '',
                agent_id: 'owner',
                reason,
                force: false,
              });
              if (st !== originSt || !originSt.mounted) return;
              const curCtx = originSt.ctx || ctx;
              st.overrideDraft = null;
              curCtx.ui.emitToast?.(`Took over lease ${resKey}`, 'ok');
              await refresh(curCtx);
              if (st !== originSt || !originSt.mounted) return;
              (originSt.ctx || curCtx).ui.refreshOverview?.();
            } catch (err) {
              if (st !== originSt || !originSt.mounted) return;
              const curCtx = originSt.ctx || ctx;
              if (err?.status === 409) {
                st.overrideDraft = null;
                st.pendingConfirm = { kind: 'force-override', key: resKey, extra: { reason } };
                renderAll(curCtx);
                return;
              }
              curCtx.ui.emitToast?.(err?.message || `Override failed for ${resKey}`, 'danger');
            }
          },
        }, 'Take Over'),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-ghost',
          onClick: () => {
            st.overrideDraft = null;
            renderAll(ctx);
          },
        }, 'Cancel'),
      );
    } else {
      actionsNode = el('div', { class: 'coop-lease-actions' },
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-ghost',
          dataset: { action: 'retire-lease', resource: resKey },
          onClick: async () => {
            const originSt = st;
            try {
              await ctx.api.post('/api/leases/override', {
                resource: resKey,
                repo: lease.repo || '',
                agent_id: 'owner',
                reason: 'released via dashboard',
                force: false,
                release_only: true,
              });
              if (st !== originSt || !originSt.mounted) return;
              const curCtx = originSt.ctx || ctx;
              curCtx.ui.emitToast?.(`Released lease ${resKey}`, 'ok');
              await refresh(curCtx);
              if (st !== originSt || !originSt.mounted) return;
              (originSt.ctx || curCtx).ui.refreshOverview?.();
            } catch (err) {
              if (st !== originSt || !originSt.mounted) return;
              const curCtx = originSt.ctx || ctx;
              if (err?.status === 409) {
                st.pendingConfirm = { kind: 'force-retire', key: resKey };
                renderAll(curCtx);
                return;
              }
              curCtx.ui.emitToast?.(err?.message || `Failed to release ${resKey}`, 'danger');
            }
          },
        }, isStale ? 'Retire' : 'Release'),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-ghost',
          dataset: { action: 'start-override-lease', resource: resKey },
          onClick: () => {
            st.pendingConfirm = null;
            st.overrideDraft = { resource: resKey, repo: lease.repo || '', reason: 'override via dashboard' };
            renderAll(ctx);
          },
        }, 'Override'),
      );
    }
  } else {
    actionsNode = el('div', { class: 'coop-lease-actions' },
      el('span', { class: 'muted' }, lease.release_reason || '—'),
    );
  }

  const metaBits = [
    lease.branch ? `branch:${lease.branch}` : '',
    lease.task_ref || '',
    lease.holder_host ? `@${lease.holder_host}` : '',
    lease.heartbeat_count ? `${lease.heartbeat_count} hb` : '',
    lease.last_heartbeat_at ? `last ${relTime(lease.last_heartbeat_at)}` : '',
  ].filter(Boolean);

  return el('div', {
    class: `coop-lease-row${isStale ? ' is-stale' : ''}`,
    dataset: { resource: resKey, state: stateLower },
  },
    el('div', { class: 'coop-lease-main' },
      el('div', { class: 'coop-lease-top' },
        el('span', {
          class: `badge ${leaseStateBadgeClass(stateLower)}`,
          title: isStale ? 'Expired without explicit release; lock already freed. Auto-clears after 24h.' : '',
        }, isStale ? 'abandoned' : (stateLower || 'unknown')),
        el('strong', { class: 'coop-lease-resource mono' }, resKey || '—'),
        lease.repo ? el('span', { class: 'badge' }, lease.repo) : null,
        lease.fence_token ? el('span', { class: 'muted mono tabular' }, `#${lease.fence_token}`) : null,
      ),
      lease.summary ? el('p', { class: 'coop-lease-summary' }, lease.summary) : null,
      el('div', { class: 'coop-lease-meta muted' },
        el('span', { class: 'mono' }, lease.holder_agent_id || '—'),
        metaBits.length > 0 ? el('span', null, ` · ${metaBits.join(' · ')}`) : null,
      ),
    ),
    el('div', { class: 'coop-lease-timing' },
      el('span', {
        class: 'badge tabular',
        title: isStale ? 'Expired without explicit release; lock already freed. Auto-clears after 24h.' : '',
      }, timingText),
    ),
    actionsNode,
  );
}

function renderCoopLeasesPanel(ctx, needle) {
  const { el, clearAndAppend, emptyState, errorState, skeletonRows } = ctx.ui;
  const data = st.leasesData;

  // Render filter strip (always visible so user can change status)
  const statusPills = LEASE_STATUS_OPTIONS.map((status) =>
    el('button', {
      type: 'button',
      class: 'filter-pill',
      'aria-pressed': String(st.leaseStatus === status),
      dataset: { leaseStatus: status },
      onClick: () => {
        if (st.leaseStatus === status) return;
        st.leaseStatus = status;
        if (status !== 'stale') st.highlightReleaseAllStale = false;
        void refresh(ctx);
      },
    }, status === 'stale' ? 'abandoned' : status),
  );

  const holderInput = el('input', {
    type: 'text',
    class: 'lease-filter-input',
    placeholder: 'Filter holder…',
    'aria-label': 'Filter leases by holder',
    value: st.leaseHolder,
  });
  holderInput.addEventListener('change', () => {
    st.leaseHolder = holderInput.value.trim();
    void refresh(ctx);
  });

  const repoInput = el('input', {
    type: 'text',
    class: 'lease-filter-input',
    placeholder: 'Filter repo…',
    'aria-label': 'Filter leases by repository',
    value: st.leaseRepo,
  });
  repoInput.addEventListener('change', () => {
    st.leaseRepo = repoInput.value.trim();
    void refresh(ctx);
  });

  clearAndAppend(
    st.els.leasesFilterBar,
    el('div', { class: 'filter-strip leases-filter-strip' },
      ...statusPills,
      el('div', { class: 'leases-inline-filters' }, repoInput, holderInput),
    ),
  );

  // Outcome banner from Release All Stale
  if (st.releaseAllOutcome) {
    const { released, total, failures } = st.releaseAllOutcome;
    const failDetails = failures.map((f) => `${f.resource}: ${f.error}`).join('; ');
    clearAndAppend(
      st.els.leasesOutcomeHost,
      el('div', {
        class: `release-outcome-banner${failures.length > 0 ? ' has-errors' : ''}`,
        role: 'status',
      },
        el('span', null,
          failures.length > 0
            ? `Released ${released} of ${total} stale leases — failed: ${failDetails}`
            : `Released ${released} of ${total} stale leases`,
        ),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-ghost',
          onClick: () => {
            st.releaseAllOutcome = null;
            renderAll(ctx);
          },
        }, 'Dismiss'),
      ),
    );
    st.els.leasesOutcomeHost.hidden = false;
  } else {
    st.els.leasesOutcomeHost.hidden = true;
    clearAndAppend(st.els.leasesOutcomeHost);
  }

  if (!data && st.leasesError) {
    clearAndAppend(st.els.leasesSummary);
    clearAndAppend(st.els.leasesActions,
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-primary',
        onClick: () => {
          st.showClaimLeaseForm = !st.showClaimLeaseForm;
          renderClaimLeaseForm(ctx);
        },
      }, '+ Claim Lease'),
    );
    clearAndAppend(st.els.leasesBody, errorState(st.leasesError, () => void refresh(ctx)));
    return { shown: 0, total: 0 };
  }

  if (!data) {
    clearAndAppend(st.els.leasesSummary);
    clearAndAppend(st.els.leasesBody, skeletonRows(2));
    return { shown: 0, total: 0 };
  }

  const summary = data.summary || {};
  const leases = Array.isArray(data.leases) ? data.leases : [];
  const staleCount = Number(summary.stale_count ?? leases.filter((l) => l.state === 'stale' || l.is_stale).length);
  const activeCount = Number(summary.active_count ?? 0);
  const openCount = activeCount;

  clearAndAppend(
    st.els.leasesSummary,
    el('span', { class: 'badge badge-ok tabular' }, `${activeCount} active`),
    staleCount > 0 ? el('span', {
      class: 'badge tabular',
      title: 'Expired without explicit release; auto-clears from history after 24h.',
    }, `${staleCount} abandoned`) : null,
    el('span', { class: 'badge tabular' }, `${openCount} open`),
  );

  const actionBtns = [];
  if (staleCount > 0) {
    actionBtns.push(
      el('button', {
        type: 'button',
        class: `btn btn-sm ${st.highlightReleaseAllStale ? 'btn-warn-highlight' : 'btn-ghost'}`,
        title: 'Explicitly retires abandoned leases via audited override (notifies previous holder). They otherwise auto-clear after 24h without action.',
        disabled: st.releaseAllBusy,
        dataset: {
          action: 'release-all-stale',
          highlight: st.highlightReleaseAllStale ? 'true' : 'false',
        },
        onClick: () => void runReleaseAllStale(ctx),
      }, st.releaseAllBusy ? 'Retiring…' : `Retire Abandoned (${staleCount})`),
    );
  }
  actionBtns.push(
    el('button', {
      type: 'button',
      class: 'btn btn-sm btn-primary',
      dataset: { action: 'toggle-claim-lease' },
      onClick: () => {
        st.showClaimLeaseForm = !st.showClaimLeaseForm;
        renderClaimLeaseForm(ctx);
      },
    }, '+ Claim Lease'),
  );
  clearAndAppend(st.els.leasesActions, actionBtns);

  const filteredByStatus = st.leaseStatus === 'open'
    ? leases.filter((l) => String(l.state || '').toLowerCase() !== 'stale' && !l.is_stale)
    : leases;

  const visible = filteredByStatus.filter((l) =>
    matchesNeedle(needle, [
      l.resource, l.repo, l.holder_agent_id, l.branch, l.task_ref, l.summary, l.state, l.lease_id, l.holder_host,
    ]),
  );

  if (filteredByStatus.length === 0) {
    const emptyTitle = st.leaseStatus === 'stale'
      ? 'No abandoned cooperative leases'
      : `No ${st.leaseStatus} cooperative leases`;
    const emptyHint = st.leaseStatus === 'open' && staleCount > 0
      ? `${staleCount} abandoned lease${staleCount === 1 ? '' : 's'} excluded from open (auto-clears after 24h). View the abandoned tab to inspect.`
      : 'Agents claim cooperative heartbeat leases to prevent conflicting edits.';
    clearAndAppend(st.els.leasesBody, emptyState(emptyTitle, emptyHint));
  } else if (visible.length === 0) {
    clearAndAppend(st.els.leasesBody, emptyState('No matching cooperative leases', `No leases matched "${st.search}".`));
  } else {
    clearAndAppend(st.els.leasesBody, el('div', { class: 'coop-leases-list' }, visible.map((l) => renderCoopLeaseRow(ctx, l))));
  }

  return { shown: visible.length, total: filteredByStatus.length };
}

function renderAll(ctx) {
  if (!st.mounted || !ctx) return;
  const needle = String(st.search || '').trim().toLowerCase();
  renderTopErrorBanner(ctx);
  renderRegisterHostForm(ctx);
  renderClaimLeaseForm(ctx);

  const poolCounts = renderComputePool(ctx, needle);
  const waitCounts = renderWaitlistPanel(ctx, needle);
  const leaseCounts = renderCoopLeasesPanel(ctx, needle);

  const total = poolCounts.total + waitCounts.total + leaseCounts.total;
  const shown = poolCounts.shown + waitCounts.shown + leaseCounts.shown;
  ctx.ui.setSearchSummary?.(shown, total, 'items');
}

function mount(ctx) {
  clearPauseCleanups();
  st = createViewState();
  st.mounted = true;
  st.ctx = ctx;
  st.search = String(ctx?.state?.search || '');
  applyDeepLinkParams(ctx);

  const { el, clearAndAppend, skeletonRows } = ctx.ui;

  const errorBanner = el('div', { class: 'compute-error-host', hidden: true });

  // Panel 1: Compute Pool
  const poolSummary = el('div', { class: 'panel-summary-badges' });
  const poolFormHost = el('div', { class: 'panel-form-host', hidden: true });
  const poolBody = el('div', { class: 'panel-body' }, skeletonRows(2));
  const poolPanel = el('section', { class: 'panel-card', id: 'computePoolPanel' },
    el('div', { class: 'panel-head' },
      el('div', { class: 'panel-head-left' },
        el('h2', { class: 'panel-title' }, 'Compute Pool'),
        poolSummary,
      ),
      el('div', { class: 'panel-head-actions' },
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-primary',
          dataset: { action: 'toggle-register-host' },
          onClick: () => {
            st.showRegisterHostForm = !st.showRegisterHostForm;
            renderRegisterHostForm(st.ctx);
          },
        }, '+ Register Host'),
      ),
    ),
    poolFormHost,
    poolBody,
  );

  // Panel 2: agents waiting for a host (first in, first out)
  const waitlistSummary = el('div', { class: 'panel-summary-badges' });
  const waitlistBody = el('div', { class: 'panel-body' }, skeletonRows(1));
  const waitlistPanel = el('section', { class: 'panel-card', id: 'computeWaitlistPanel' },
    el('div', { class: 'panel-head' },
      el('div', { class: 'panel-head-left' },
        el('h2', { class: 'panel-title' }, 'Waiting for a host'),
        waitlistSummary,
      ),
    ),
    waitlistBody,
  );

  // Panel 3: Cooperative Leases & Heartbeats
  const leasesSummary = el('div', { class: 'panel-summary-badges' });
  const leasesActions = el('div', { class: 'panel-head-actions' });
  const leasesFormHost = el('div', { class: 'panel-form-host', hidden: true });
  const leasesFilterBar = el('div', { class: 'leases-filter-host' });
  const leasesOutcomeHost = el('div', { class: 'leases-outcome-host', hidden: true });
  const leasesBody = el('div', { class: 'panel-body' }, skeletonRows(2));
  const leasesPanel = el('section', { class: 'panel-card', id: 'leasesPanel' },
    el('div', { class: 'panel-head' },
      el('div', { class: 'panel-head-left' },
        el('h2', { class: 'panel-title' }, 'Cooperative Leases & Heartbeats'),
        leasesSummary,
      ),
      leasesActions,
    ),
    leasesFormHost,
    leasesFilterBar,
    leasesOutcomeHost,
    leasesBody,
  );

  const rootWrap = el('div', { class: 'compute-view', id: 'computePanel', 'data-view': 'compute' },
    errorBanner,
    poolPanel,
    waitlistPanel,
    leasesPanel,
  );

  st.els = {
    rootWrap,
    errorBanner,
    poolPanel,
    poolSummary,
    poolFormHost,
    poolBody,
    waitlistPanel,
    waitlistSummary,
    waitlistBody,
    leasesPanel,
    leasesSummary,
    leasesActions,
    leasesFormHost,
    leasesFilterBar,
    leasesOutcomeHost,
    leasesBody,
  };

  clearAndAppend(ctx.root, rootWrap);
}

async function refresh(ctx, signal) {
  if (!st.mounted) return;
  const myGen = (st.refreshGen = (st.refreshGen || 0) + 1);
  const mySt = st;
  st.ctx = ctx;
  st.search = String(ctx?.state?.search || '');
  applyDeepLinkParams(ctx);

  const requests = [
    { id: 'compute', path: '/api/compute' },
    { id: 'leases', path: buildLeasesPath(ctx) },
  ];

  try {
    const res = await ctx.api.batch(requests, { signal });
    if (signal?.aborted || st !== mySt || !mySt.mounted || myGen !== mySt.refreshGen) return;
    const results = res?.results || {};

    if (isSubOK(results.compute)) {
      st.computeSnap = results.compute.body;
      st.computeError = '';
    } else {
      st.computeError = results.compute?.body?.error || `HTTP ${results.compute?.status || 503}`;
    }

    if (isSubOK(results.leases)) {
      st.leasesData = results.leases.body;
      st.leasesError = '';
    } else {
      st.leasesError = results.leases?.body?.error || `HTTP ${results.leases?.status || 503}`;
    }
  } catch (err) {
    if (signal?.aborted || st !== mySt || !mySt.mounted || myGen !== mySt.refreshGen) return;
    const msg = err?.message || 'Batch request failed';
    st.computeError = msg;
    st.leasesError = msg;
  }

  renderAll(ctx);

  if (st.pendingStaleScroll && st.els.leasesPanel) {
    st.pendingStaleScroll = false;
    st.els.leasesPanel.scrollIntoView?.({ block: 'start' });
  }
}

function onSearch(ctx, query) {
  if (!st.mounted) return;
  st.ctx = ctx;
  st.search = String(query ?? ctx?.state?.search ?? '');
  renderAll(ctx);
}

function unmount() {
  clearPauseCleanups();
  st.mounted = false;
  st = createViewState();
}

export default {
  id: 'compute',
  title: 'Compute & Leases',
  searchPlaceholder: 'Filter hosts, active leases, waitlist, or cooperative locks…',
  mount,
  refresh,
  onSearch,
  unmount,
};
