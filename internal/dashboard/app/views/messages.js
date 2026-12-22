import { tableArea } from '../components.js';
import { isSubOK } from '../api.js';

const PAGE_SIZE = 30;
const MAX_RAIL_LIVE_AGENTS = 8;
const BODY_PREVIEW_MAX = 160;
const SEARCH_DEBOUNCE_MS = 250;

let mountGen = 0;
let refreshGen = 0;
let searchTimer = null;
let lastCtx = null;
let unpauseEditing = null;
let hasLoaded = false;
let lastMessages = [];
let lastAgents = [];
let visibleLimit = PAGE_SIZE;
let appliedParamsSig = '';
let repoManuallyEdited = false;
let activeThreadRoot = null;
let filters = {
  priority: 'all',
  agent: '',
  threadId: '',
  includeExpired: false,
};
let dom = null;

function clearSearchTimer() {
  if (searchTimer !== null) {
    clearTimeout(searchTimer);
    searchTimer = null;
  }
}

function resetState() {
  hasLoaded = false;
  lastMessages = [];
  lastAgents = [];
  visibleLimit = PAGE_SIZE;
  appliedParamsSig = '';
  repoManuallyEdited = false;
  activeThreadRoot = null;
  filters = {
    priority: 'all',
    agent: '',
    threadId: '',
    includeExpired: false,
  };
  dom = null;
}

export function buildMessagesPath(ctx, localFilters = null) {
  const st = ctx?.state || {};
  const f = localFilters || filters;
  const params = new URLSearchParams();
  params.set('limit', '100');
  if (st.repo) params.set('repo', st.repo);
  if (f.priority && f.priority !== 'all') params.set('priority', f.priority);
  if (f.agent && f.agent.trim()) params.set('agent_id', f.agent.trim());
  if (f.threadId && f.threadId.trim()) params.set('thread_id', f.threadId.trim());
  if (st.search && st.search.trim()) params.set('q', st.search.trim());
  if (st.window && st.window !== 'all') params.set('window', st.window);
  if (f.includeExpired) params.set('include_expired', 'true');
  return '/api/messages?' + params.toString();
}

function buildAgentsPath(ctx) {
  const repo = ctx?.state?.repo || '';
  const repoQS = repo ? '&repo=' + encodeURIComponent(repo) : '';
  return '/api/agents?view=now&limit=300' + repoQS;
}

function isAgentLive(agent) {
  return Boolean(agent && (agent.push_connected || agent.watch_connected || agent.connected));
}

function dedupeAgents(agents) {
  const seen = new Set();
  const out = [];
  for (const a of Array.isArray(agents) ? agents : []) {
    const id = String(a?.agent_id || '').trim();
    if (!id || seen.has(id)) continue;
    seen.add(id);
    out.push(a);
  }
  return out;
}

function formatSendReceipt(res) {
  if (!res || typeof res !== 'object') return 'Sent.';
  if (res.delivery_mode === 'live_push' || Number(res.pushed_live_count || 0) > 0) {
    const n = Number(res.pushed_live_count || 1);
    return `Sent · live push (${n})`;
  }
  if (res.delivery_mode === 'piggyback') return 'Sent · piggyback';
  return 'Sent · queued';
}

function setComposeStatus(text, tone = 'neutral') {
  if (!dom?.composeStatus) return;
  dom.composeStatus.textContent = text || '';
  dom.composeStatus.className = tone === 'neutral'
    ? 'msg-compose-status'
    : `msg-compose-status tone-${tone}`;
}

function updateRailSelection() {
  if (!dom?.recipientRail || !dom?.toInput) return;
  const current = dom.toInput.value.trim();
  for (const btn of dom.recipientRail.querySelectorAll('.msg-rail-btn')) {
    const active = btn.dataset.target === current;
    btn.setAttribute('aria-pressed', String(active));
  }
}

function selectRecipient(agentId, repo = '') {
  if (!dom) return;
  dom.toInput.value = agentId;
  if (!repoManuallyEdited || !dom.repoInput.value.trim()) {
    dom.repoInput.value = repo || '';
    repoManuallyEdited = false;
  }
  updateRailSelection();
  if (dom.setComposerOpen) dom.setComposerOpen(true);
  dom.bodyInput.focus();
}

function syncThreadBanner() {
  if (!dom?.threadBanner || !dom?.threadBannerValue) return;
  const active = filters.threadId.trim();
  dom.threadBanner.hidden = !active;
  dom.threadBannerValue.textContent = active;
}

function applyDeepLinkParams(ctx) {
  const p = ctx?.state?.params || {};
  const sig = JSON.stringify({
    to: p.to || '',
    thread_id: p.thread_id || '',
    agent: p.agent || p.agent_id || '',
  });
  if (sig === appliedParamsSig) return;
  appliedParamsSig = sig;

  if (p.to && dom?.toInput) {
    dom.toInput.value = String(p.to).trim();
    updateRailSelection();
    if (dom.setComposerOpen) dom.setComposerOpen(true);
  }
  if (p.thread_id) {
    filters.threadId = String(p.thread_id).trim();
    if (!activeThreadRoot || String(activeThreadRoot.id || '').trim() !== filters.threadId) {
      activeThreadRoot = null;
    }
    if (dom?.filterThread) dom.filterThread.value = filters.threadId;
    syncThreadBanner();
  }
  const agentParam = p.agent || p.agent_id;
  if (agentParam) {
    filters.agent = String(agentParam).trim();
    if (dom?.filterAgent) dom.filterAgent.value = filters.agent;
  }
}

function renderRecipientRail(ctx) {
  if (!dom?.recipientRail || !dom?.moreSlot || !dom?.recipientList) return;
  const { el, clearAndAppend } = ctx.ui;
  const unique = dedupeAgents(lastAgents);
  const live = unique.filter(isAgentLive);
  const others = unique.filter((a) => !isAgentLive(a));

  const primaryLive = live.slice(0, MAX_RAIL_LIVE_AGENTS);
  const overflow = live.slice(MAX_RAIL_LIVE_AGENTS).concat(others);
  const currentTo = dom.toInput.value.trim();

  const railNodes = [
    el('button', {
      type: 'button',
      class: 'btn btn-sm msg-rail-btn',
      dataset: { target: '*' },
      'aria-pressed': String(currentTo === '*'),
      onClick: () => selectRecipient('*'),
    }, '* Broadcast'),
  ];

  for (const agent of primaryLive) {
    const id = String(agent.agent_id);
    const repo = String(agent.active_repo || agent.repo || '').trim();
    railNodes.push(
      el('button', {
        type: 'button',
        class: 'btn btn-sm msg-rail-btn',
        dataset: { target: id },
        title: repo ? `${id} · ${repo}` : id,
        'aria-pressed': String(currentTo === id),
        onClick: () => selectRecipient(id, repo),
      },
        el('span', { class: 'sdot ok', 'aria-hidden': 'true' }),
        el('span', { class: 'msg-rail-label mono' }, id),
      ),
    );
  }

  const activeEl = typeof document !== 'undefined' ? document.activeElement : null;
  if (activeEl && typeof activeEl.blur === 'function') {
    if (dom.recipientRail.contains?.(activeEl) || dom.moreSlot.contains?.(activeEl)) {
      activeEl.blur();
    }
  }

  clearAndAppend(dom.recipientRail, railNodes);

  if (overflow.length > 0) {
    const moreDetails = el('details', { class: 'msg-more-recipients' });
    const moreSummary = el('summary', { class: 'btn btn-sm btn-ghost msg-more-trigger' }, `+${overflow.length} more`);
    const moreMenu = el('div', { class: 'msg-more-menu', role: 'menu' },
      overflow.map((agent) => {
        const id = String(agent.agent_id);
        const repo = String(agent.active_repo || agent.repo || '').trim();
        const dotTone = isAgentLive(agent) ? 'ok' : 'neutral';
        return el('button', {
          type: 'button',
          class: 'msg-more-item',
          role: 'menuitem',
          dataset: { target: id },
          onClick: () => {
            moreDetails.open = false;
            moreDetails.removeAttribute('open');
            selectRecipient(id, repo);
          },
        },
          el('span', { class: `sdot ${dotTone}`, 'aria-hidden': 'true' }),
          el('span', { class: 'mono msg-more-id' }, id),
          repo ? el('span', { class: 'muted msg-more-repo' }, repo) : null,
        );
      }),
    );
    moreDetails.appendChild(moreSummary);
    moreDetails.appendChild(moreMenu);
    clearAndAppend(dom.moreSlot, [moreDetails]);
  } else {
    dom.moreSlot.replaceChildren();
  }

  // Update <datalist> autocomplete options without touching user input value.
  const opts = [el('option', { value: '*' }, 'Broadcast to all agents')];
  for (const agent of unique) {
    const id = String(agent.agent_id);
    opts.push(el('option', { value: id }, id));
  }
  clearAndAppend(dom.recipientList, opts);

  if (dom.liveCountBadge) {
    dom.liveCountBadge.textContent = `${live.length} live`;
  }
}

function renderInlineError(ctx, message) {
  if (!dom?.inlineErrorSlot) return;
  const { el, clearAndAppend } = ctx.ui;
  if (!message) {
    dom.inlineErrorSlot.replaceChildren();
    return;
  }
  clearAndAppend(dom.inlineErrorSlot,
    el('div', { class: 'msg-inline-error', role: 'alert' },
      el('span', { class: 'msg-inline-error-text' }, `Refresh failed: ${message}`),
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-ghost',
        onClick: () => { void refresh(lastCtx); },
      }, 'Retry'),
    ),
  );
}

function matchesSearch(msg, needle) {
  if (!needle) return true;
  const fields = [
    msg.id,
    msg.from_agent_id,
    msg.to_agent_id,
    msg.subject,
    msg.body,
    msg.repo,
    msg.task_ref,
    msg.thread_id,
    msg.priority,
  ];
  for (const f of fields) {
    if (f && String(f).toLowerCase().includes(needle)) return true;
  }
  return false;
}

function renderPriorityCell(ctx, msg) {
  const { el, githubRefLink } = ctx.ui;
  const pri = String(msg.priority || 'normal').toLowerCase();
  let priNode;
  if (pri === 'urgent') {
    priNode = el('span', { class: 'badge badge-danger' }, 'urgent');
  } else if (pri === 'high') {
    priNode = el('span', { class: 'badge badge-warn' }, 'high');
  } else {
    priNode = el('span', { class: 'muted msg-pri-normal' }, 'normal');
  }

  const children = [el('div', null, priNode)];
  if (msg.repo) {
    children.push(el('div', { class: 'mono muted msg-scope-line', title: msg.repo }, msg.repo));
  }
  if (msg.task_ref) {
    const link = githubRefLink(msg.repo || '', msg.task_ref);
    if (link) {
      children.push(el('div', { class: 'mono msg-scope-line' }, link));
    }
  }
  return el('td', null, children);
}

function renderDeliveryCell(ctx, msg) {
  const { el } = ctx.ui;
  const ackCount = Number(msg.ack_count || 0);
  const ackText = `${ackCount} ${ackCount === 1 ? 'ack' : 'acks'}`;
  const ackAgents = msg.ack_by && typeof msg.ack_by === 'object' ? Object.keys(msg.ack_by) : [];
  const ackTitle = ackAgents.length ? `Acked by: ${ackAgents.join(', ')}` : 'Not acknowledged yet';

  let statusNode;
  if (msg.delivery_mode === 'live_push' || Number(msg.pushed_live_count || 0) > 0) {
    const liveN = Number(msg.pushed_live_count || 1);
    statusNode = el('span', { class: 'status-inline' },
      el('span', { class: 'sdot ok', 'aria-hidden': 'true' }),
      el('span', { class: 'mono' }, `live (${liveN}) · ${ackText}`),
    );
  } else if (msg.delivery_mode === 'piggyback') {
    statusNode = el('span', { class: 'status-inline' },
      el('span', { class: 'sdot info', 'aria-hidden': 'true' }),
      el('span', { class: 'mono' }, `piggyback · ${ackText}`),
    );
  } else if (Number(msg.delivered_count || 0) > 0) {
    statusNode = el('span', { class: 'status-inline' },
      el('span', { class: 'sdot info', 'aria-hidden': 'true' }),
      el('span', { class: 'mono' }, `sent (${msg.delivered_count}) · ${ackText}`),
    );
  } else {
    statusNode = el('div', { class: 'msg-delivery-queued' },
      el('span', { class: 'badge badge-warn' }, 'queued'),
      el('span', { class: 'mono muted' }, ackText),
    );
  }

  return el('td', { class: 'msg-delivery-cell', title: ackTitle }, statusNode);
}

function handleReply(msg) {
  if (!dom) return;
  dom.toInput.value = String(msg.from_agent_id || '*');
  dom.repoInput.value = String(msg.repo || '');
  repoManuallyEdited = false;
  dom.taskRefInput.value = String(msg.task_ref || '');
  dom.threadIdInput.value = String(msg.thread_id || msg.id || '');
  const rawSubj = String(msg.subject || '').trim();
  if (/^re:\s*/i.test(rawSubj)) {
    dom.subjectInput.value = rawSubj;
  } else if (rawSubj) {
    dom.subjectInput.value = `Re: ${rawSubj}`;
  } else {
    dom.subjectInput.value = 'Re: thread';
  }
  updateRailSelection();
  if (dom.setComposerOpen) dom.setComposerOpen(true);
  dom.bodyInput.focus();
}

async function handleAck(ctx, msg, btn) {
  // A disabled button would lose the keyboard focus.
  if (!ctx || !msg?.id || btn?.getAttribute('aria-disabled')) return;
  const myGen = mountGen;
  const agentId = msg.to_agent_id === '*' ? 'owner' : (String(msg.to_agent_id || '').trim() || 'owner');
  btn?.setAttribute('aria-disabled', 'true');
  try {
    await ctx.api.post('/api/messages/ack', {
      agent_id: agentId,
      message_id: msg.id,
    });
  } catch (err) {
    if (myGen !== mountGen || !dom) return;
    const errText = err?.message || 'Ack failed';
    ctx.ui.emitToast?.(errText, 'danger');
    setComposeStatus(`Ack failed: ${errText}`, 'danger');
    return;
  } finally {
    btn?.removeAttribute('aria-disabled');
  }
  if (myGen !== mountGen || !dom) return;
  ctx.ui.emitToast?.(`Acknowledged message as ${agentId}`, 'ok');
  try {
    await Promise.allSettled([
      refresh(lastCtx),
      Promise.resolve().then(() => ctx.ui.refreshOverview?.()),
    ]);
  } catch {
    // Non-fatal: ack already succeeded; preserve ack status.
  }
}

function matchesActiveScopeFilters(msg, ctx) {
  if (!msg || typeof msg !== 'object') return false;
  const repo = String(ctx?.state?.repo || '').trim().toLowerCase();
  if (repo && String(msg.repo || '').trim().toLowerCase() !== repo) return false;
  const prio = String(filters.priority || 'all').trim().toLowerCase();
  if (prio && prio !== 'all' && String(msg.priority || 'normal').trim().toLowerCase() !== prio) return false;
  const agent = String(filters.agent || '').trim().toLowerCase();
  if (agent) {
    const from = String(msg.from_agent_id || '').trim().toLowerCase();
    const to = String(msg.to_agent_id || '').trim().toLowerCase();
    if (from !== agent && to !== agent) return false;
  }
  if (!filters.includeExpired && msg.expires_at && Number(msg.expires_at) > 0 && Number(msg.expires_at) * 1000 < Date.now()) {
    return false;
  }
  return true;
}

function handleFilterThread(threadId, rootMsg = null) {
  const nextId = String(threadId || '').trim();
  filters.threadId = nextId;
  if (rootMsg && nextId && String(rootMsg.id || '').trim() === nextId) {
    activeThreadRoot = rootMsg;
  } else if (nextId) {
    const foundRoot = lastMessages.find((m) => String(m?.id || '').trim() === nextId) || null;
    if (foundRoot) {
      activeThreadRoot = foundRoot;
    } else if (!activeThreadRoot || String(activeThreadRoot.id || '').trim() !== nextId) {
      activeThreadRoot = null;
    }
  } else {
    activeThreadRoot = null;
  }
  if (dom?.filterThread) dom.filterThread.value = filters.threadId;
  visibleLimit = PAGE_SIZE;
  syncThreadBanner();
  void refresh(lastCtx);
}

function renderFeed(ctx) {
  if (!dom?.feedContainer) return;
  const { el, clearAndAppend, relTime, fmtLocalTime, emptyState, renderPagination } = ctx.ui;
  const activeThreadId = filters.threadId.trim();
  let sourceMessages = lastMessages;
  if (
    activeThreadRoot &&
    activeThreadId &&
    String(activeThreadRoot.id || '').trim() === activeThreadId &&
    matchesActiveScopeFilters(activeThreadRoot, ctx) &&
    !lastMessages.some((m) => String(m?.id || '') === activeThreadId)
  ) {
    sourceMessages = [...lastMessages, activeThreadRoot];
  }
  const query = String(ctx?.state?.search || '').trim().toLowerCase();
  const filtered = query
    ? sourceMessages.filter((m) => matchesSearch(m, query))
    : sourceMessages;

  ctx.ui.setSearchSummary?.(filtered.length, sourceMessages.length, 'messages');

  if (filtered.length === 0) {
    const hasFilter = Boolean(
      query ||
      filters.priority !== 'all' ||
      filters.agent.trim() ||
      filters.threadId.trim() ||
      filters.includeExpired,
    );
    clearAndAppend(dom.feedContainer, emptyState(
      'No matching messages',
      hasFilter
        ? 'Try clearing active filters or broadening the time window.'
        : 'Send a live push message above or use agent_message(action="send").',
      hasFilter ? {
        label: 'Reset filters',
        onClick: () => {
          filters = { priority: 'all', agent: '', threadId: '', includeExpired: false };
          activeThreadRoot = null;
          if (dom.filterPriority) dom.filterPriority.value = 'all';
          if (dom.filterAgent) dom.filterAgent.value = '';
          if (dom.filterThread) dom.filterThread.value = '';
          if (dom.filterExpired) dom.filterExpired.checked = false;
          syncThreadBanner();
          visibleLimit = PAGE_SIZE;
          void refresh(lastCtx);
        },
      } : null,
    ));
    return;
  }

  const visible = filtered.slice(0, visibleLimit);
  const open = new Set([...dom.feedContainer.querySelectorAll('.msg-full-disclosure')].filter((d) => d.open).map((d) => d.dataset.message));
  const rows = visible.map((m) => {
    const ts = m.created_at_iso || m.created_at;
    const isBroadcast = Boolean(m.broadcast || m.to_agent_id === '*');
    const targetNode = isBroadcast
      ? el('span', { class: 'badge badge-info' }, 'ALL (*)')
      : el('span', { class: 'mono' }, String(m.to_agent_id || '—'));

    const bodyFull = String(m.body || '');
    const needsExpand = bodyFull.length > BODY_PREVIEW_MAX || bodyFull.includes('\n');
    const bodyPreview = bodyFull.length > BODY_PREVIEW_MAX
      ? bodyFull.slice(0, BODY_PREVIEW_MAX) + '…'
      : bodyFull;

    const subjectCellChildren = [];
    if (m.subject) {
      subjectCellChildren.push(el('div', { class: 'msg-subject-line' }, m.subject));
    }
    subjectCellChildren.push(el('div', { class: 'msg-body-preview muted' }, bodyPreview));
    if (needsExpand) {
      subjectCellChildren.push(
        el('details', { class: 'msg-full-disclosure', dataset: { message: m.id }, open: open.has(m.id) },
          el('summary', { dataset: { fullMessage: String(m.id || '') } }, 'Full message'),
          el('div', { class: 'msg-full-body' }, bodyFull),
        ),
      );
    }

    const ackBtn = el('button', {
      type: 'button',
      class: 'btn btn-sm btn-ghost msg-ack-btn',
      dataset: { ack: String(m.id || '') },
      onClick: () => { void handleAck(lastCtx, m, ackBtn); },
    }, 'Ack');

    const threadRef = String(m.thread_id || m.id || '');
    const rootMsg = !String(m.thread_id || '').trim() && m.id ? m : null;
    return el('tr', { dataset: { row: m.id } },
      el('td', { class: 'mono muted msg-time-cell', title: fmtLocalTime(ts) }, relTime(ts)),
      el('td', { class: 'msg-route-cell' },
        el('div', { class: 'msg-route-line', title: `${m.from_agent_id || ''} -> ${m.to_agent_id || ''}` },
          el('strong', { class: 'mono' }, String(m.from_agent_id || 'unknown')),
          el('span', { class: 'muted msg-arrow', 'aria-hidden': 'true' }, ' → '),
          targetNode,
        ),
      ),
      renderPriorityCell(ctx, m),
      el('td', { class: 'msg-content-cell' }, subjectCellChildren),
      renderDeliveryCell(ctx, m),
      el('td', { class: 'msg-actions-cell' },
        el('div', { class: 'msg-action-group' },
          el('button', {
            type: 'button',
            class: 'btn btn-sm btn-ghost msg-reply-btn',
            dataset: { reply: String(m.id || '') },
            onClick: () => handleReply(m),
          }, 'Reply'),
          ackBtn,
          el('button', {
            type: 'button',
            class: 'btn btn-sm btn-ghost msg-thread-btn',
            dataset: { thread: String(m.id || '') },
            onClick: () => handleFilterThread(threadRef, rootMsg),
          }, 'Thread'),
        ),
      ),
    );
  });

  const tableWrap = el('div', tableArea('Messages'),
    el('table', { class: 'data-table messages-table' },
      el('colgroup', null,
        el('col', { class: 'col-time' }),
        el('col', { class: 'col-route' }),
        el('col', { class: 'col-priority' }),
        el('col', { class: 'col-subject' }),
        el('col', { class: 'col-delivery' }),
        el('col', { class: 'col-actions' }),
      ),
      el('thead', null,
        el('tr', null,
          el('th', { scope: 'col' }, 'Time'),
          el('th', { scope: 'col' }, 'From → To'),
          el('th', { scope: 'col' }, 'Priority & Scope'),
          el('th', { scope: 'col' }, 'Subject & Preview'),
          el('th', { scope: 'col' }, 'Delivery & Acks'),
          el('th', { scope: 'col' }, 'Actions'),
        ),
      ),
      el('tbody', null, rows),
    ),
  );

  const pager = renderPagination(visible.length, filtered.length, () => {
    visibleLimit += PAGE_SIZE;
    renderFeed(lastCtx);
  });

  clearAndAppend(dom.feedContainer, pager ? [tableWrap, pager] : [tableWrap]);
}

async function handleSend(ev) {
  ev.preventDefault();
  if (!dom || !lastCtx) return;

  const fromVal = dom.fromInput.value.trim() || 'owner';
  const toVal = dom.toInput.value.trim();
  const priorityVal = dom.prioritySelect.value || 'normal';
  const subjectVal = dom.subjectInput.value.trim();
  const bodyVal = dom.bodyInput.value.trim();
  const repoVal = dom.repoInput.value.trim();
  const taskRefVal = dom.taskRefInput.value.trim();
  const threadIdVal = dom.threadIdInput.value.trim();

  if (!toVal) {
    setComposeStatus('Recipient (To) is required.', 'danger');
    dom.toInput.focus();
    return;
  }
  if (!bodyVal) {
    setComposeStatus('Message body is required.', 'danger');
    dom.bodyInput.focus();
    return;
  }

  const payload = {
    from_agent_id: fromVal,
    to_agent_id: toVal,
    priority: priorityVal,
    body: bodyVal,
  };
  if (subjectVal) payload.subject = subjectVal;
  if (repoVal) payload.repo = repoVal;
  if (taskRefVal) payload.task_ref = taskRefVal;
  if (threadIdVal) payload.thread_id = threadIdVal;

  const ctx = lastCtx;
  const myGen = mountGen;
  const sentSubject = dom.subjectInput.value;
  const sentBody = dom.bodyInput.value;

  dom.sendBtn.disabled = true;
  setComposeStatus('Sending…', 'neutral');
  let res;
  try {
    res = await ctx.api.post('/api/messages', payload);
  } catch (err) {
    if (myGen !== mountGen || !dom) return;
    // Preserve draft intact on any error (including secret-scanner 400).
    const msg = err?.message || 'Failed to send message';
    setComposeStatus(msg, 'danger');
    return;
  } finally {
    if (myGen === mountGen && dom?.sendBtn) dom.sendBtn.disabled = false;
  }

  if (myGen !== mountGen || !dom) return;
  if (dom.subjectInput.value === sentSubject) dom.subjectInput.value = '';
  if (dom.bodyInput.value === sentBody) dom.bodyInput.value = '';
  const receipt = formatSendReceipt(res);
  setComposeStatus(receipt, 'ok');
  ctx.ui.emitToast?.(receipt, 'ok');
  try {
    await Promise.allSettled([
      refresh(lastCtx),
      Promise.resolve().then(() => ctx.ui.refreshOverview?.()),
    ]);
  } catch {
    // Non-fatal: message was already delivered; preserve receipt status.
  }
}

function mount(ctx) {
  unmount();
  resetState();
  mountGen++;
  lastCtx = ctx;
  const { el, clearAndAppend, skeletonRows } = ctx.ui;

  const recipientRail = el('div', { class: 'msg-recipient-rail', role: 'group', 'aria-label': 'Quick recipients' },
    el('button', {
      type: 'button',
      class: 'btn btn-sm msg-rail-btn',
      dataset: { target: '*' },
      'aria-pressed': 'false',
      onClick: () => selectRecipient('*'),
    }, '* Broadcast'),
  );
  const moreSlot = el('div', { class: 'msg-more-slot' });
  const recipientList = el('datalist', { id: 'msgRecipientList' },
    el('option', { value: '*' }, 'Broadcast to all agents'),
  );
  const liveCountBadge = el('span', { class: 'badge badge-ok' }, '0 live');

  const toInput = el('input', {
    id: 'msgTo',
    name: 'to_agent_id',
    type: 'text',
    list: 'msgRecipientList',
    placeholder: '* or agent_id',
    autocomplete: 'off',
    onInput: () => updateRailSelection(),
  });
  const prioritySelect = el('select', { id: 'msgPriority', name: 'priority', 'aria-label': 'Priority' },
    el('option', { value: 'normal' }, 'Normal'),
    el('option', { value: 'high' }, 'High'),
    el('option', { value: 'urgent' }, 'Urgent'),
  );
  prioritySelect.value = 'normal';

  const subjectInput = el('input', {
    id: 'msgSubject',
    name: 'subject',
    type: 'text',
    placeholder: 'Subject (optional)',
  });
  const bodyInput = el('textarea', {
    id: 'msgBody',
    name: 'body',
    rows: '3',
    placeholder: 'Write message to push to agent…',
  });

  const fromInput = el('input', {
    id: 'msgFrom',
    name: 'from_agent_id',
    type: 'text',
    value: 'owner',
    placeholder: 'owner',
  });
  const repoInput = el('input', {
    id: 'msgRepo',
    name: 'repo',
    type: 'text',
    placeholder: 'owner/repo (optional)',
    onInput: () => {
      repoManuallyEdited = Boolean(repoInput.value.trim());
    },
  });
  const taskRefInput = el('input', {
    id: 'msgTaskRef',
    name: 'task_ref',
    type: 'text',
    placeholder: 'Task / PR (e.g. #471)',
  });
  const threadIdInput = el('input', {
    id: 'msgThreadId',
    name: 'thread_id',
    type: 'text',
    placeholder: 'Thread ID (optional)',
  });

  const sendBtn = el('button', {
    id: 'msgSendBtn',
    type: 'submit',
    class: 'btn btn-primary',
  }, 'Send');
  const composeStatus = el('span', {
    id: 'msgComposeStatus',
    class: 'msg-compose-status',
    role: 'status',
    'aria-live': 'polite',
  });

  const railWrap = el('div', { class: 'msg-rail-wrap' },
    el('span', { class: 'msg-rail-title muted' }, 'Target'),
    recipientRail,
    moreSlot,
  );

  const formEl = el('form', {
    id: 'messageComposer',
    class: 'msg-composer-form',
    onSubmit: (ev) => { void handleSend(ev); },
  },
    recipientList,
    el('div', { class: 'form-row msg-primary-row' },
      el('label', { class: 'msg-field msg-field-to' },
        el('span', { class: 'msg-label' }, 'To'),
        toInput,
      ),
      el('label', { class: 'msg-field msg-field-pri' },
        el('span', { class: 'msg-label' }, 'Priority'),
        prioritySelect,
      ),
      el('label', { class: 'msg-field msg-field-subject' },
        el('span', { class: 'msg-label' }, 'Subject'),
        subjectInput,
      ),
    ),
    el('div', { class: 'form-row msg-body-row' },
      el('label', { class: 'msg-field msg-field-body' },
        el('span', { class: 'msg-label' }, 'Body'),
        bodyInput,
      ),
    ),
    el('details', { class: 'msg-scope-details' },
      el('summary', null, 'Scope & thread options'),
      el('div', { class: 'form-row msg-scope-grid' },
        el('label', { class: 'msg-field' },
          el('span', { class: 'msg-label' }, 'From'),
          fromInput,
        ),
        el('label', { class: 'msg-field' },
          el('span', { class: 'msg-label' }, 'Repo'),
          repoInput,
        ),
        el('label', { class: 'msg-field' },
          el('span', { class: 'msg-label' }, 'Task / PR'),
          taskRefInput,
        ),
        el('label', { class: 'msg-field' },
          el('span', { class: 'msg-label' }, 'Thread ID'),
          threadIdInput,
        ),
      ),
    ),
    el('div', { class: 'msg-submit-row' },
      sendBtn,
      composeStatus,
    ),
  );

  // Filters & active thread banner
  const filterPriority = el('select', {
    id: 'msgFilterPriority',
    'aria-label': 'Filter by priority',
    onChange: () => {
      filters.priority = filterPriority.value || 'all';
      visibleLimit = PAGE_SIZE;
      void refresh(lastCtx);
    },
  },
    el('option', { value: 'all' }, 'All priorities'),
    el('option', { value: 'urgent' }, 'Urgent'),
    el('option', { value: 'high' }, 'High'),
    el('option', { value: 'normal' }, 'Normal'),
  );
  filterPriority.value = 'all';

  const filterAgent = el('input', {
    id: 'msgFilterAgent',
    type: 'text',
    placeholder: 'Filter by agent…',
    'aria-label': 'Filter by agent',
    onChange: () => {
      filters.agent = filterAgent.value.trim();
      visibleLimit = PAGE_SIZE;
      void refresh(lastCtx);
    },
  });

  const filterThread = el('input', {
    id: 'msgFilterThread',
    type: 'text',
    placeholder: 'Thread ID…',
    'aria-label': 'Filter by thread ID',
    onChange: () => {
      filters.threadId = filterThread.value.trim();
      if (!filters.threadId || !activeThreadRoot || String(activeThreadRoot.id || '').trim() !== filters.threadId) {
        activeThreadRoot = null;
      }
      visibleLimit = PAGE_SIZE;
      syncThreadBanner();
      void refresh(lastCtx);
    },
  });

  const filterExpired = el('input', {
    id: 'msgIncludeExpired',
    type: 'checkbox',
    onChange: () => {
      filters.includeExpired = Boolean(filterExpired.checked);
      visibleLimit = PAGE_SIZE;
      void refresh(lastCtx);
    },
  });

  const threadBannerValue = el('span', { class: 'mono' }, '');
  const clearThreadBtn = el('button', {
    id: 'clearThreadBtn',
    type: 'button',
    class: 'btn btn-sm btn-ghost',
    onClick: () => handleFilterThread(''),
  }, 'Clear thread');

  const threadBanner = el('div', {
    id: 'activeThreadBanner',
    class: 'msg-thread-banner',
    hidden: true,
  },
    el('span', null, 'Thread filter: '),
    threadBannerValue,
    clearThreadBtn,
  );

  const inlineErrorSlot = el('div', { class: 'msg-inline-error-slot' });
  const feedContainer = el('div', { id: 'messagesFeed' }, skeletonRows(4));

  const composerBody = el('div', { class: 'compose-panel msg-composer', hidden: true },
    railWrap,
    formEl,
  );
  const composeToggleBtn = el('button', {
    type: 'button',
    class: 'btn btn-primary btn-sm',
    'aria-expanded': 'false',
    onClick: () => {
      setComposerOpen(composerBody.hidden);
      if (!composerBody.hidden) bodyInput.focus();
    },
  }, '+ Compose');

  function setComposerOpen(open) {
    composerBody.hidden = !open;
    composeToggleBtn.setAttribute('aria-expanded', String(open));
    composeToggleBtn.textContent = open ? 'Hide composer' : '+ Compose';
    composeToggleBtn.className = open ? 'btn btn-ghost btn-sm' : 'btn btn-primary btn-sm';
  }

  dom = {
    formEl,
    recipientRail,
    moreSlot,
    recipientList,
    liveCountBadge,
    composerBody,
    composeToggleBtn,
    setComposerOpen,
    toInput,
    prioritySelect,
    subjectInput,
    bodyInput,
    fromInput,
    repoInput,
    taskRefInput,
    threadIdInput,
    sendBtn,
    composeStatus,
    filterPriority,
    filterAgent,
    filterThread,
    filterExpired,
    threadBanner,
    threadBannerValue,
    inlineErrorSlot,
    feedContainer,
  };

  const viewNode = el('section', { id: 'messagesPanel', class: 'messages-view', 'data-view': 'messages' },
    el('div', { class: 'panel-card msg-composer-card' },
      el('div', { class: 'panel-head msg-composer-head' },
        el('div', { class: 'msg-composer-title-group' },
          el('h2', { class: 'panel-title' }, 'Live Push Composer'),
          liveCountBadge,
        ),
        composeToggleBtn,
      ),
      composerBody,
    ),
    el('div', { class: 'panel-card' },
      el('div', { class: 'panel-head' },
        el('h2', { class: 'panel-title' }, 'Message Feed'),
        el('div', { id: 'messagesFilters', class: 'msg-filters' },
          filterPriority,
          filterAgent,
          filterThread,
          el('label', { class: 'msg-expired-toggle' },
            filterExpired,
            el('span', null, 'Include expired'),
          ),
        ),
      ),
      threadBanner,
      inlineErrorSlot,
      feedContainer,
    ),
  );

  clearAndAppend(ctx.root, [viewNode]);
  unpauseEditing = ctx.ui.pauseAutoRefreshWhileEditing?.(formEl) || null;
  applyDeepLinkParams(ctx);
}

async function refresh(ctx, signal) {
  if (!ctx || !dom) return;
  const myGen = mountGen;
  const myRefreshGen = ++refreshGen;
  lastCtx = ctx;
  applyDeepLinkParams(ctx);

  const reqs = [
    { id: 'messages', path: buildMessagesPath(ctx) },
    { id: 'agents', path: buildAgentsPath(ctx) },
  ];

  let res;
  try {
    res = await ctx.api.batch(reqs, { signal });
  } catch (err) {
    if (signal?.aborted || myRefreshGen !== refreshGen || myGen !== mountGen || !dom) return;
    const msg = err?.message || 'Unable to load messages';
    if (hasLoaded) {
      renderInlineError(ctx, msg);
    } else {
      ctx.ui.clearAndAppend(dom.feedContainer, ctx.ui.errorState(msg, () => { void refresh(lastCtx); }));
    }
    return;
  }
  if (signal?.aborted || myRefreshGen !== refreshGen || myGen !== mountGen || !dom) return;

  const agentsSub = res?.results?.agents;
  if (isSubOK(agentsSub)) {
    lastAgents = Array.isArray(agentsSub.body?.agents) ? agentsSub.body.agents : [];
    renderRecipientRail(ctx);
  }

  const msgSub = res?.results?.messages;
  if (isSubOK(msgSub)) {
    hasLoaded = true;
    lastMessages = Array.isArray(msgSub.body?.messages) ? msgSub.body.messages : [];
    renderInlineError(ctx, '');
    renderFeed(ctx);
  } else {
    const errMsg = msgSub?.body?.error || `HTTP ${msgSub?.status || 503}`;
    if (hasLoaded) {
      renderInlineError(ctx, errMsg);
    } else {
      ctx.ui.clearAndAppend(dom.feedContainer, ctx.ui.errorState(errMsg, () => { void refresh(lastCtx); }));
    }
  }
}

function onSearch(ctx) {
  if (!ctx || !dom) return;
  lastCtx = ctx;
  if (hasLoaded) {
    renderFeed(ctx);
  }
  clearSearchTimer();
  const myGen = mountGen;
  searchTimer = setTimeout(() => {
    searchTimer = null;
    if (myGen !== mountGen || !dom || !lastCtx) return;
    void refresh(lastCtx);
  }, SEARCH_DEBOUNCE_MS);
}

function unmount() {
  mountGen++;
  refreshGen++;
  clearSearchTimer();
  try {
    const active = typeof document !== 'undefined' ? document.activeElement : null;
    if (active && dom?.formEl?.contains?.(active) && typeof active.blur === 'function') {
      active.blur();
    }
  } catch {}
  if (typeof unpauseEditing === 'function') {
    try { unpauseEditing(); } catch {}
  }
  unpauseEditing = null;
  lastCtx = null;
  resetState();
}

export default {
  id: 'messages',
  title: 'Messages',
  searchPlaceholder: 'Filter messages by sender, recipient, subject, or body…',
  mount,
  refresh,
  onSearch,
  unmount,
};
