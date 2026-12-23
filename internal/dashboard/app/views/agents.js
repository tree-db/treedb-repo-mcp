import { outcomes } from '../../outcomes.mjs';
import { agentFacts, attention, fetchRuns, indexRuns, runOf, statusAge } from './agent-facts.js';

const RUNS_EVERY_MS = 30_000;
const SAFE_REPO_SLUG = /^[a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+$/i;

// One line of at most maxLen characters, cut at a word where possible.
function clipLine(text, maxLen = 96) {
  const s = String(text || '').trim().replace(/\s+/g, ' ');
  if (s.length <= maxLen) return s;
  const cut = s.slice(0, maxLen - 1);
  const sp = cut.lastIndexOf(' ');
  return (sp >= Math.floor(maxLen * 0.6) ? cut.slice(0, sp) : cut) + '…';
}

// The first sentence of a longer status text.
export function shortWork(text, maxLen = 96) {
  const s = String(text || '').trim().replace(/\s+/g, ' ');
  return clipLine(s.split(/[!?;]\s|\.\s/, 1)[0], maxLen);
}

// Prompt wrappers have a "_" or "-" in their name. A tag right after a word is
// code, such as Vec<T>, so it stays. Closing tags and simple formatting go too.
const PROMPT_TAG = /<\/[a-z_][\w-]*\s*>|(?<!\w)<[a-z]+[-_][\w-]*(?:\s+[\w-]+=[^<>]*)?\s*\/?>|(?<!\w)<(?:a|b|br|code|em|i|p|pre|strong|system|user)(?:\s+[\w-]+=[^<>]*)?\s*\/?>/gi;
// Titles are clipped with "..." or "…", which can cut a tag in half.
const CLIPPED_TAG = /(?:<\/|(?<!\w)<)[a-z_][\w-]*(?:\.\.\.|…)?$/i;

// Session titles can hold raw prompt markup. Keep only the words a person wrote.
export function cleanAgentTitle(text, maxLen) {
  return clipLine(String(text || '')
    .replace(/<ADDITIONAL_METADATA>[\s\S]*?(?:<\/ADDITIONAL_METADATA>|$)/gi, ' ')
    .replace(PROMPT_TAG, ' ')
    .trim()
    .replace(CLIPPED_TAG, ' '), maxLen);
}

export function headlineForAgent(agent) {
  if (!agent || typeof agent !== 'object') return 'Agent';
  return (
    String(agent.lane || '').trim() ||
    shortWork(agent.current_work) ||
    cleanAgentTitle(agent.display_name) ||
    String(agent.agent_id || '').trim() ||
    'Agent'
  );
}

// Opens the runs of an agent. A short session ID, such as "default", is a placeholder.
export function runLink(agent, currentWindow, nowSec = Date.now() / 1000) {
  const sessionId = String(agent?.session_id || '').trim();
  const age = nowSec - Number(agent?.last_seen_at || nowSec);
  const hours = { '15m': 0.25, '1h': 1, '24h': 24, '7d': 168 }[currentWindow] || 720;
  return {
    repo: '',
    search: sessionId.length >= 16 ? sessionId : '',
    window: age <= hours * 3600 ? currentWindow : age <= 86400 ? '24h' : age <= 7 * 86400 ? '7d' : '30d',
    params: { agent: agent?.agent_id || '' },
  };
}

// Opens the traces of an agent. Its session can have worked in any repo. The server
// knows the sessions of an agent, also if the traces write them in another letter case.
export function tracesLink(agent, run) {
  return {
    subview: 'traces',
    repo: '',
    search: '',
    params: agent?.agent_id
      ? { session_id: '', agent_id: agent.agent_id }
      : { session_id: run?.trace_session_id || agent?.session_id || '', agent_id: '' },
  };
}

export function shortModel(model) {
  const raw = String(model || '').trim();
  if (!raw) return '';
  return raw
    .replace(/^claude-/i, '')
    .replace(/^models\//i, '')
    .replace(/-\d{8}$/, '');
}

function transportName(agent) {
  const transports = Array.isArray(agent?.push_transports)
    ? agent.push_transports.map((t) => String(t || '').toLowerCase())
    : [];
  if (agent?.watch_connected || transports.includes('watch')) return 'live · watch';
  if (agent?.push_connected || transports.includes('sse') || agent?.delivery_channel === 'live_push') return 'live · sse';
  return 'piggyback';
}

export function formatTransportBadge(agent) {
  return transportName(agent).startsWith('live') ? 'Live' : 'On next call';
}

function transportTitle(agent) {
  const name = transportName(agent);
  return name.startsWith('live')
    ? `Messages reach this agent right away (${name})`
    : `Messages arrive with this agent's next tool call (${name})`;
}

export function hasFollowUps(agent) {
  return Boolean(
    agent?.has_follow_ups ||
    (Array.isArray(agent?.next_steps) && agent.next_steps.some((s) => String(s || '').trim())),
  );
}

export function classifyAgent(agent) {
  const raw = String(agent?.activity_state || agent?.status || '').trim().toLowerCase();
  const connected = Boolean(agent?.push_connected || agent?.watch_connected);
  if (raw === 'blocked' || raw === 'error' || raw === 'failed') {
    return { bucket: 'blocked', label: 'Blocked', tone: 'danger' };
  }
  if (raw === 'working' || raw === 'running' || raw === 'active') {
    return { bucket: 'working', label: 'Working', tone: 'ok' };
  }
  if (raw === 'waiting' || raw === 'queued') {
    return { bucket: 'waiting', label: 'Waiting', tone: 'warn' };
  }
  return {
    bucket: 'idle',
    label: connected ? 'Idle / connected' : 'Idle',
    tone: connected ? 'info' : 'neutral',
  };
}

export function buildAgentTree(agents) {
  const list = Array.isArray(agents) ? agents.filter((a) => a && typeof a === 'object') : [];
  const byAgentID = new Map();
  const bySessionID = new Map();
  for (const a of list) {
    if (a.agent_id) byAgentID.set(a.agent_id, a);
    if (a.session_id) bySessionID.set(a.session_id, a);
  }

  const childrenByParent = new Map();
  const attachedChildren = new Set();

  for (const a of list) {
    let parent = null;
    if (a.parent_agent_id && byAgentID.has(a.parent_agent_id) && byAgentID.get(a.parent_agent_id) !== a) {
      parent = byAgentID.get(a.parent_agent_id);
    } else if (a.parent_session_id && bySessionID.has(a.parent_session_id) && bySessionID.get(a.parent_session_id) !== a) {
      parent = bySessionID.get(a.parent_session_id);
    }
    if (parent) {
      const key = parent.agent_id || parent.session_id;
      if (!childrenByParent.has(key)) childrenByParent.set(key, []);
      childrenByParent.get(key).push(a);
      attachedChildren.add(a);
    }
  }

  const placed = new Set();

  function collectDescendants(parentAgent, depth, visitedObjs, visitedIds, out) {
    const parentKey = parentAgent.agent_id || parentAgent.session_id || '';
    const direct = childrenByParent.get(parentKey) || [];
    for (const child of direct) {
      if (visitedObjs.has(child)) continue;
      if ((child.agent_id && visitedIds.has(child.agent_id)) || (child.session_id && visitedIds.has(child.session_id))) continue;
      visitedObjs.add(child);
      if (child.agent_id) visitedIds.add(child.agent_id);
      if (child.session_id) visitedIds.add(child.session_id);
      placed.add(child);
      out.push({
        ...child,
        _depth: depth,
        _parentId: parentKey,
      });
      collectDescendants(child, depth + 1, visitedObjs, visitedIds, out);
    }
    if (Array.isArray(parentAgent.subagent_children)) {
      for (const link of parentAgent.subagent_children) {
        if (!link || typeof link !== 'object') continue;
        if ((link.agent_id && visitedIds.has(link.agent_id)) || (link.session_id && visitedIds.has(link.session_id))) continue;
        if (link.agent_id) visitedIds.add(link.agent_id);
        if (link.session_id) visitedIds.add(link.session_id);
        out.push({
          agent_id: link.agent_id || link.session_id || 'subagent',
          session_id: link.session_id || '',
          subagent_role: link.role || '',
          parent_agent_id: parentAgent.agent_id || '',
          parent_session_id: parentAgent.session_id || '',
          status: 'working',
          _linkOnly: true,
          _depth: depth,
          _parentId: parentKey,
        });
      }
    }
  }

  const roots = [];
  const pushRoot = (a) => {
    const visitedObjs = new Set([a]);
    const visitedIds = new Set();
    if (a.agent_id) visitedIds.add(a.agent_id);
    if (a.session_id) visitedIds.add(a.session_id);
    placed.add(a);
    const kids = [];
    collectDescendants(a, 1, visitedObjs, visitedIds, kids);
    roots.push({ agent: a, children: kids });
  };

  for (const a of list) {
    if (attachedChildren.has(a)) continue;
    pushRoot(a);
  }
  // Cycle fallback: preserve any agents stuck in a parent cycle without dropping them.
  for (const a of list) {
    if (placed.has(a)) continue;
    pushRoot(a);
  }
  // Sort roots by operational urgency: blocked / stale-lease first, then working, waiting, idle.
  const urgencyRank = (node) => {
    const a = node.agent || {};
    const bucket = classifyAgent(a).bucket;
    const hasStaleLease = Number(a.stale_lease_count || 0) > 0
      || (Array.isArray(a.leases) && a.leases.some((l) => l && l.stale));
    if (bucket === 'blocked' || hasStaleLease) return 0;
    if (bucket === 'working') return 1;
    if (bucket === 'waiting') return 2;
    return 3;
  };
  roots.sort((x, y) => urgencyRank(x) - urgencyRank(y));
  return roots;
}

export function matchesAgentSearch(agent, query) {
  const q = String(query || '').trim().toLowerCase();
  if (!q) return true;
  if (!agent || typeof agent !== 'object') return false;
  const cls = classifyAgent(agent);
  const transport = formatTransportBadge(agent);
  const fields = [
    agent.agent_id,
    agent.display_name,
    agent.repo,
    agent.active_repo,
    agent.lane,
    agent.current_work,
    agent.work_summary,
    agent.task_ref,
    agent.branch,
    agent.host,
    agent.model,
    agent.subagent_role,
    cls.bucket,
    cls.label,
    transport,
    transportName(agent),
    ...(Array.isArray(agent.next_steps) ? agent.next_steps : []),
  ];
  const hay = fields.filter(Boolean).join(' ').toLowerCase();
  return q.split(/\s+/).every((tok) => hay.includes(tok));
}

export function buildLiveAgentsURL(repo = '') {
  const sp = new URLSearchParams();
  sp.set('view', 'now');
  sp.set('limit', '300');
  if (repo) sp.set('repo', repo);
  return '/api/agents?' + sp.toString();
}

export function buildInactiveAgentsURL(win = '24h', repo = '') {
  const sp = new URLSearchParams();
  sp.set('state', 'inactive');
  if (win) sp.set('window', win);
  sp.set('limit', '100');
  if (repo) sp.set('repo', repo);
  return '/api/agents?' + sp.toString();
}

export function buildCheckpointsURL(win = '24h', repo = '') {
  const sp = new URLSearchParams();
  sp.set('status', 'done');
  sp.set('limit', '101');
  if (win && win !== 'all') sp.set('window', win);
  if (repo) sp.set('repo', repo);
  return '/api/turns?' + sp.toString();
}

export function filterCheckpoints(items, { withMeasurements = false, subsystem = 'all', search = '' } = {}) {
  const q = String(search || '').trim().toLowerCase();
  const tokens = q ? q.split(/\s+/) : [];
  return (Array.isArray(items) ? items : []).filter((item) => {
    if (withMeasurements && (!item.measurements || item.measurements.length === 0)) return false;
    if (subsystem && subsystem !== 'all' && item.subsystem !== subsystem) return false;
    if (tokens.length > 0) {
      const t = item.turn || {};
      const hay = [
        item.project,
        item.subsystem,
        item.component,
        item.issue,
        item.title,
        item.report,
        t.agent_id,
        t.branch,
        t.head_sha,
        t.task_ref,
        ...(Array.isArray(item.measurements) ? item.measurements : []),
      ].filter(Boolean).join(' ').toLowerCase();
      if (!tokens.every((tok) => hay.includes(tok))) return false;
    }
    return true;
  });
}

function makeBadge(ui, text, tone = '') {
  if (typeof ui.badge === 'function') return ui.badge(text, tone);
  const cls = tone ? `badge badge-${tone}` : 'badge';
  return ui.el('span', { class: cls }, text);
}

function makeCodeSnippet(ui, label, code) {
  if (typeof ui.codeSnippet === 'function') return ui.codeSnippet(code, label);
  const { el, copyToClipboard, emitToast } = ui;
  return el('div', { class: 'snippet-block' },
    el('div', { class: 'snippet-head' },
      el('span', { class: 'snippet-label' }, label),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        onClick: async () => {
          const ok = await copyToClipboard(code);
          emitToast(ok ? `Copied ${label}` : 'Copy failed', ok ? 'ok' : 'danger');
        },
      }, 'Copy'),
    ),
    el('pre', { class: 'snippet-pre mono' }, el('code', null, code)),
  );
}

function createViewState() {
  return {
    mounted: false,
    latestCtx: null,
    // Live Fleet state
    liveAgents: [],
    liveSummary: null,
    liveLoaded: false,
    liveError: null,
    // Runs of the last day: what the cards say about time, errors, cost and pull requests
    runs: null,
    runsData: null,
    runsAt: 0,
    runsError: '',
    runsAbort: null,
    statusFilter: 'all',
    expandedCards: new Set(),
    expandedSubagents: new Set(),
    openComposers: new Map(), // targetKey -> { priority, subject, task_ref, body, sending, error, receipt, warning }
    broadcastOpen: false,
    broadcastDraft: { priority: 'normal', subject: '', task_ref: '', body: '', sending: false, error: '', receipt: '', warning: '' },
    // Lazy drawers
    inactiveOpen: false,
    inactiveLoaded: false,
    inactiveLoading: false,
    inactiveError: null,
    inactiveAgents: [],
    inactiveScopeKey: '',
    connectOpen: false,
    // Completed Checkpoints state
    checkpointsRaw: [],
    checkpointsItems: [],
    checkpointsLoaded: false,
    checkpointsLoading: false,
    checkpointsError: null,
    withMeasurements: false,
    subsystemFilter: 'all',
    expandedCheckpoints: new Set(),
    // Edit-pause cleanup handles
    formCleanups: [],
  };
}

let vs = createViewState();
let mountGen = 0;
let activeInactiveController = null;

function abortInactiveFetch() {
  if (activeInactiveController) {
    try { activeInactiveController.abort(); } catch {}
    activeInactiveController = null;
  }
}

function isElementInside(container, target) {
  if (!container || !target) return false;
  if (typeof container.contains === 'function') return container.contains(target);
  let cur = target;
  while (cur) {
    if (cur === container) return true;
    cur = cur.parentNode || null;
  }
  return false;
}

function clearFormCleanups() {
  for (const entry of vs.formCleanups) {
    const form = typeof entry === 'function' ? null : entry?.form;
    const cleanup = typeof entry === 'function' ? entry : entry?.cleanup;
    try {
      const active = typeof document !== 'undefined' ? document.activeElement : null;
      if (form && active && isElementInside(form, active)) {
        let focusOutFired = false;
        const probe = () => { focusOutFired = true; };
        if (typeof form.addEventListener === 'function') {
          form.addEventListener('focusout', probe);
        }
        try {
          if (typeof active.blur === 'function') active.blur();
        } finally {
          if (typeof form.removeEventListener === 'function') {
            form.removeEventListener('focusout', probe);
          }
        }
        if (!focusOutFired && typeof form.dispatchEvent === 'function') {
          const ev = typeof Event === 'function' ? new Event('focusout', { bubbles: true }) : { type: 'focusout' };
          form.dispatchEvent(ev);
        }
      }
    } catch {}
    try { cleanup?.(); } catch {}
  }
  vs.formCleanups = [];
}

function activeSubview(ctx) {
  return ctx?.state?.subview === 'checkpoints' ? 'checkpoints' : 'live';
}

function renderComposerForm(ctx, { targetId, defaultRepo, defaultTaskRef, draft, onClose, onStateChange }) {
  const { el, pauseAutoRefreshWhileEditing, emitToast } = ctx.ui;

  const prioritySelect = el('select', { name: 'priority', 'aria-label': 'Priority' },
    el('option', { value: 'normal' }, 'Normal'),
    el('option', { value: 'high' }, 'High'),
    el('option', { value: 'urgent' }, 'Urgent'),
  );
  prioritySelect.value = draft.priority || 'normal';
  prioritySelect.addEventListener('change', () => { draft.priority = prioritySelect.value; });

  const subjectInput = el('input', {
    type: 'text',
    name: 'subject',
    placeholder: 'Subject (optional)',
    value: draft.subject || '',
  });
  subjectInput.addEventListener('input', () => { draft.subject = subjectInput.value; });

  const taskInput = el('input', {
    type: 'text',
    name: 'task_ref',
    placeholder: 'Task ref (e.g. #469)',
    value: draft.task_ref ?? defaultTaskRef ?? '',
  });
  taskInput.addEventListener('input', () => { draft.task_ref = taskInput.value; });

  const bodyArea = el('textarea', {
    name: 'body',
    rows: '3',
    placeholder: targetId === '*' ? 'Broadcast message to all active agents…' : `Message to ${targetId}…`,
    required: true,
  });
  bodyArea.value = draft.body || '';
  bodyArea.addEventListener('input', () => { draft.body = bodyArea.value; });

  const form = el('form', {
    class: 'compose-panel quick-push-form',
    onSubmit: async (ev) => {
      ev.preventDefault();
      const bodyText = String(bodyArea.value || '').trim();
      if (!bodyText) {
        draft.error = 'Message body is required.';
        draft.receipt = '';
        draft.warning = '';
        onStateChange();
        return;
      }
      const myGen = mountGen;
      draft.priority = prioritySelect.value || 'normal';
      draft.subject = subjectInput.value || '';
      draft.task_ref = taskInput.value || '';
      draft.body = bodyArea.value || '';
      draft.sending = true;
      draft.error = '';
      draft.receipt = '';
      draft.warning = '';
      onStateChange();

      const payload = {
        from_agent_id: 'owner',
        to_agent_id: targetId,
        priority: draft.priority,
        repo: defaultRepo || ctx.state.repo || '',
        task_ref: draft.task_ref.trim(),
        subject: draft.subject.trim(),
        body: bodyText,
      };
      try {
        const res = await ctx.api.post('/api/messages', payload);
        if (myGen !== mountGen || !vs.mounted) return;
        draft.sending = false;
        draft.error = '';
        draft.body = '';
        draft.subject = '';
        const deliveredLive =
          res?.delivery_mode === 'live_push' ||
          Number(res?.pushed_live_count || 0) > 0 ||
          Boolean(res?.delivered_live);
        const via = deliveredLive ? 'live push' : 'inbox queued';
        const idNote = res?.id ? ` (${res.id})` : '';
        draft.receipt = `Delivered to ${targetId} via ${via}${idNote}`;
        draft.warning = res?.truncated ? 'Message was truncated to fit backend size limit.' : '';
        emitToast(draft.warning ? `${draft.receipt} — ${draft.warning}` : draft.receipt, draft.warning ? 'warn' : 'ok');
        onStateChange();
      } catch (err) {
        if (myGen !== mountGen || !vs.mounted) return;
        draft.sending = false;
        draft.receipt = '';
        draft.warning = '';
        draft.error = err?.message || 'Failed to send message';
        onStateChange();
      }
    },
  },
    el('div', { class: 'compose-head' },
      el('strong', null, targetId === '*' ? 'Broadcast to all active agents (*)' : `Quick Push → ${targetId}`),
      el('button', { type: 'button', class: 'btn btn-ghost btn-sm', onClick: onClose }, 'Close'),
    ),
    el('div', { class: 'form-row' },
      prioritySelect,
      subjectInput,
      taskInput,
    ),
    el('div', { class: 'form-row compose-body-row' }, bodyArea),
    draft.error ? el('div', { class: 'compose-feedback tone-danger', role: 'alert' }, draft.error) : null,
    draft.receipt ? el('div', { class: 'compose-feedback tone-ok', role: 'status' }, draft.receipt) : null,
    draft.warning ? el('div', { class: 'compose-feedback tone-warn', role: 'alert' }, draft.warning) : null,
    el('div', { class: 'form-row compose-actions' },
      el('button', { type: 'submit', class: 'btn btn-primary btn-sm', disabled: draft.sending }, draft.sending ? 'Sending…' : 'Send'),
      el('button', { type: 'button', class: 'btn btn-ghost btn-sm', onClick: onClose }, 'Cancel'),
    ),
  );

  if (typeof pauseAutoRefreshWhileEditing === 'function') {
    const cleanup = pauseAutoRefreshWhileEditing(form);
    if (typeof cleanup === 'function') vs.formCleanups.push({ form, cleanup });
  }
  return form;
}

function renderSubagentList(ctx, parentKey, children) {
  const { el, relTime } = ctx.ui;
  if (!children.length) return null;
  const open = vs.expandedSubagents.has(parentKey);
  const label = `↳ ${children.length} active subagent${children.length === 1 ? '' : 's'} ${open ? '▾' : '▸'}`;
  const toggleBtn = el('button', {
    type: 'button',
    class: 'subagent-toggle-btn',
    'aria-expanded': String(open),
    onClick: () => {
      if (vs.expandedSubagents.has(parentKey)) vs.expandedSubagents.delete(parentKey);
      else vs.expandedSubagents.add(parentKey);
      renderView(ctx);
    },
  }, label);

  const listNode = open
    ? el('div', { class: 'subagent-list' }, children.map((child) => {
        const cls = classifyAgent(child);
        const childHead = headlineForAgent(child);
        const depth = Number(child._depth || 1);
        const rowClass = depth > 1 ? 'subagent-row subagent-nested' : 'subagent-row';
        return el('div', { class: rowClass, 'data-depth': String(depth) },
          depth > 1 ? el('span', { class: 'muted mono subagent-depth-marker', 'aria-hidden': 'true' }, '↳'.repeat(Math.min(depth - 1, 3))) : null,
          el('span', { class: `sdot ${cls.tone}`, 'aria-hidden': 'true' }),
          el('code', { class: 'agent-id-code' }, child.agent_id || child.session_id || 'subagent'),
          child.subagent_role ? makeBadge(ctx.ui, child.subagent_role, 'info') : null,
          childHead && childHead !== child.agent_id ? el('span', { class: 'subagent-work' }, childHead) : null,
          child.last_seen_at ? el('span', { class: 'muted tabular subagent-time' }, relTime(child.last_seen_at)) : null,
        );
      }))
    : null;

  return el('div', { class: 'subagent-section' }, toggleBtn, listNode);
}

function renderFact(ctx, fact) {
  const { el, fmtLocalTime, navigate } = ctx.ui;
  const cls = `agent-fact-value tabular${fact.tone ? ` tone-${fact.tone}` : ''}`;
  const link = (text, open, label) => el('button', {
    type: 'button',
    class: 'link-btn',
    'aria-label': label,
    onClick: () => navigate('telemetry', { repo: '', search: '', window: '24h', ...open }),
  }, text);
  let value;
  if (fact.prs) {
    value = fact.prs.map((pr) => el('span', { class: 'agent-pr', title: pr.title },
      pr.url ? el('a', { href: pr.url, target: '_blank', rel: 'noopener noreferrer', 'aria-label': `Pull request ${pr.title}` }, pr.text) : pr.text,
      ` ${pr.state}`));
  } else if (fact.open) {
    value = link(fact.value, fact.open, `${fact.value} errors, open them`);
  } else {
    value = fact.value;
  }
  return el('div', { class: 'agent-fact', 'data-fact': fact.id },
    el('dt', null, fact.label),
    el('dd', { class: cls, title: fact.title || (fact.since ? fmtLocalTime(fact.since) : null) }, value),
    fact.links ? el('dd', { class: 'agent-fact-note' }, fact.links.map((l) => el('span', { class: 'agent-pr' }, link(l.text, l.open, `Errors ${l.text.replace('In', 'in')}, open them`)))) : null,
    fact.note ? el('dd', { class: 'agent-fact-note', title: fact.note }, clipLine(fact.note, 80)) : null,
  );
}

// What the agent works on. Without a status text, its last prompt or result says the most.
function renderWork(ctx, agent, headline) {
  const { el } = ctx.ui;
  const work = String(agent.current_work || '').trim();
  const age = statusAge(agent);
  const ageNode = work && age ? el('span', { class: `agent-work-age${age.old ? ' tone-warn' : ''}` }, age.text) : null;
  if (work && work !== headline) return el('p', { class: 'agent-work' }, work, ageNode && ' ', ageNode);
  if (work) return ageNode ? el('p', { class: 'agent-work' }, ageNode) : null;
  const prompt = cleanAgentTitle(agent.latest_prompt_preview, 220);
  if (prompt) return el('p', { class: 'agent-work' }, el('span', { class: 'muted' }, 'Last prompt: '), prompt);
  const result = shortWork(agent.work_summary, 220);
  if (result) return el('p', { class: 'agent-work' }, el('span', { class: 'muted' }, 'Last result: '), result);
  return el('p', { class: 'agent-work muted' }, 'This agent has not said what it is working on.');
}

function renderAgentCard(ctx, node) {
  const { agent, children } = node;
  const { el, fmtTokens, copyToClipboard, emitToast, navigate, definitionGrid } = ctx.ui;
  const cls = classifyAgent(agent);
  const key = agent.agent_id || agent.session_id || headlineForAgent(agent);
  const headline = headlineForAgent(agent);
  const expanded = vs.expandedCards.has(key);
  const composerDraft = vs.openComposers.get(key) || null;
  const run = runOf(agent, vs.runs);
  const reasons = attention(agent, run).filter((r) => r.id !== 'blocked');
  const unread = Number(agent.unread_count || 0);
  const runsState = vs.runs ? 'ready' : vs.runsError ? 'failed' : 'loading';

  const actions = [
    el('button', {
      type: 'button',
      class: 'btn btn-ghost btn-sm',
      onClick: () => navigate('telemetry', tracesLink(agent, run)),
    }, 'Traces'),
    el('button', {
      type: 'button',
      class: 'btn btn-ghost btn-sm btn-msg-toggle',
      'aria-expanded': String(Boolean(composerDraft)),
      onClick: () => {
        if (vs.openComposers.has(key)) {
          vs.openComposers.delete(key);
        } else {
          vs.openComposers.set(key, {
            priority: 'normal',
            subject: '',
            task_ref: agent.task_ref || '',
            body: '',
            sending: false,
            error: '',
            receipt: '',
            warning: '',
          });
        }
        renderView(ctx);
      },
    }, composerDraft ? 'Close message' : 'Message'),
    el('button', {
      type: 'button',
      class: 'btn btn-ghost btn-sm btn-details-toggle',
      'aria-expanded': String(expanded),
      onClick: () => {
        if (vs.expandedCards.has(key)) vs.expandedCards.delete(key);
        else vs.expandedCards.add(key);
        renderView(ctx);
      },
    }, expanded ? 'Details ▾' : 'Details ▸'),
  ];

  const about = [
    agent.agent_id && agent.agent_id !== headline ? el('span', { class: 'mono' }, agent.agent_id) : null,
    agent.repo ? el('span', null, agent.repo) : null,
    agent.branch ? el('span', { class: 'meta-branch', title: agent.branch }, `⎇ ${agent.branch}`) : null,
    shortModel(agent.model) ? el('span', null, shortModel(agent.model)) : null,
  ];

  let detailsPanel = null;
  if (expanded) {
    const defItems = [];
    if (agent.session_id) defItems.push({ label: 'Session', value: agent.session_id, mono: true });
    if (agent.client) defItems.push({ label: 'Client', value: agent.client });
    if (agent.host) defItems.push({ label: 'Host', value: agent.host, mono: true });
    if (agent.task_ref) defItems.push({ label: 'Task', value: agent.task_ref, mono: true });
    if (agent.last_tool) defItems.push({ label: 'Last tool', value: agent.last_tool, mono: true });
    defItems.push({ label: 'Messages', value: transportTitle(agent) });
    if (Number(agent.token_total || 0) > 0) {
      const tokDetail = `${fmtTokens(agent.token_total)} total · ${fmtTokens(agent.token_cache_read || 0)} cache read · ${fmtTokens(agent.token_output_total || 0)} out (${Number(agent.token_cache_hit_pct || 0).toFixed(1)}% hit)`;
      defItems.push({ label: 'Tokens / Cache', value: tokDetail });
    }
    if (Number(agent.active_lease_count || 0) > 0 || agent.leased_resources?.length) {
      const stale = Number(agent.stale_lease_count || 0);
      const count = Number(agent.active_lease_count || 0);
      const names = (agent.leased_resources || []).join(', ');
      defItems.push({ label: 'Leases', value: [names || `${count}`, stale > 0 ? `${stale} expired` : ''].filter(Boolean).join(' · '), mono: true });
    }
    if (Array.isArray(agent.alias_ids) && agent.alias_ids.length > 0) {
      defItems.push({ label: 'Other names', value: agent.alias_ids.join(', '), mono: true });
    }

    const more = [
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        onClick: () => navigate('runs', runLink(agent, ctx.state.window)),
      }, 'Open run'),
      agent.resume_command ? el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        onClick: async () => {
          const ok = await copyToClipboard(agent.resume_command);
          emitToast(ok ? 'Copied resume command' : 'Copy failed', ok ? 'ok' : 'danger');
        },
      }, 'Copy resume command') : null,
      agent.repo && agent.repo !== ctx.state.repo ? el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        onClick: () => navigate('agents', { repo: agent.repo }),
      }, 'Show only this repo') : null,
    ];

    detailsPanel = el('div', { class: 'agent-details-panel' },
      agent.work_summary
        ? el('div', null,
            el('div', { class: 'details-sublabel' }, 'Last reported result'),
            el('p', { class: 'agent-summary-prose' }, agent.work_summary),
          )
        : null,
      Array.isArray(agent.next_steps) && agent.next_steps.length > 0
        ? el('div', { class: 'agent-next-steps' },
            el('div', { class: 'details-sublabel' }, 'Follow-ups'),
            el('ul', null, agent.next_steps.map((s) => el('li', null, s))),
          )
        : null,
      agent.latest_prompt_preview
        ? el('div', { class: 'agent-prompt-preview' },
            el('div', { class: 'details-sublabel' }, 'Latest prompt'),
            el('p', { class: 'muted' }, agent.latest_prompt_preview),
          )
        : null,
      definitionGrid(defItems),
      el('div', { class: 'agent-actions' }, more),
    );
  }

  const composerNode = composerDraft
    ? renderComposerForm(ctx, {
        targetId: agent.agent_id,
        defaultRepo: agent.repo || ctx.state.repo || '',
        defaultTaskRef: agent.task_ref || '',
        draft: composerDraft,
        onClose: () => {
          vs.openComposers.delete(key);
          renderView(ctx);
        },
        onStateChange: () => renderView(ctx),
      })
    : null;

  return el('article', { class: `agent-card tone-${cls.tone}`, 'data-agent-id': agent.agent_id || '' },
    el('div', { class: 'agent-card-top' },
      el('div', { class: 'agent-title-row' },
        el('h3', { class: 'agent-headline' }, headline),
        makeBadge(ctx.ui, cls.label, cls.tone === 'neutral' ? '' : cls.tone),
        reasons.map((r) => makeBadge(ctx.ui, r.text, r.tone)),
        agent.subagent_role ? makeBadge(ctx.ui, `Subagent: ${agent.subagent_role}`, 'info') : null,
        unread > 0 && !(Number(agent.urgent_unread_count || 0) > 0) ? makeBadge(ctx.ui, `${unread} unread`, '') : null,
      ),
      el('div', { class: 'agent-actions' }, actions),
    ),
    renderWork(ctx, agent, headline),
    el('dl', { class: 'agent-facts' }, agentFacts(agent, run, vs.runsData, runsState).map((f) => renderFact(ctx, f))),
    el('div', { class: 'agent-about muted' }, about),
    renderSubagentList(ctx, key, children),
    composerNode,
    detailsPanel,
  );
}

async function fetchInactiveAgents(ctx, signal) {
  const myGen = mountGen;
  if (!vs.mounted || signal?.aborted) return;
  abortInactiveFetch();
  const controller = new AbortController();
  activeInactiveController = controller;
  const onExternalAbort = () => controller.abort();
  if (signal && typeof signal.addEventListener === 'function') {
    signal.addEventListener('abort', onExternalAbort, { once: true });
  }

  const scopeKey = `${ctx.state.window || '24h'}|${ctx.state.repo || ''}`;
  vs.inactiveLoading = true;
  vs.inactiveError = null;
  renderView(ctx);
  try {
    const data = await ctx.api.get(buildInactiveAgentsURL(ctx.state.window || '24h', ctx.state.repo || ''), {
      signal: controller.signal,
    });
    if (myGen !== mountGen || !vs.mounted || controller.signal.aborted) return;
    vs.inactiveAgents = Array.isArray(data?.agents) ? data.agents : [];
    vs.inactiveLoaded = true;
    vs.inactiveScopeKey = scopeKey;
    vs.inactiveError = null;
  } catch (err) {
    if (myGen !== mountGen || !vs.mounted || controller.signal.aborted) return;
    vs.inactiveError = err?.message || 'Failed to load inactive agents';
  } finally {
    if (signal && typeof signal.removeEventListener === 'function') {
      signal.removeEventListener('abort', onExternalAbort);
    }
    if (activeInactiveController === controller) {
      activeInactiveController = null;
    }
    if (myGen !== mountGen || !vs.mounted || controller.signal.aborted) return;
    vs.inactiveLoading = false;
    renderView(ctx);
  }
}

function renderInactiveDrawer(ctx) {
  const { el, skeletonRows, errorState, emptyState, relTime, copyToClipboard, emitToast, navigate } = ctx.ui;
  const open = vs.inactiveOpen;
  const countSuffix = vs.inactiveLoaded ? ` (${vs.inactiveAgents.length})` : '';

  const toggleBtn = el('button', {
    type: 'button',
    class: 'drawer-toggle inactive-drawer-toggle',
    'aria-expanded': String(open),
    onClick: () => {
      vs.inactiveOpen = !vs.inactiveOpen;
      const scopeKey = `${ctx.state.window || '24h'}|${ctx.state.repo || ''}`;
      if (vs.inactiveOpen && (!vs.inactiveLoaded || vs.inactiveScopeKey !== scopeKey)) {
        void fetchInactiveAgents(ctx);
      } else {
        renderView(ctx);
      }
    },
  }, `${open ? '▾' : '▸'} Inactive / Recent${countSuffix}`);

  let body = null;
  if (open) {
    if (vs.inactiveLoading && !vs.inactiveLoaded) {
      body = el('div', { class: 'drawer-body inactive-drawer-body' }, skeletonRows(3));
    } else if (vs.inactiveError && !vs.inactiveLoaded) {
      body = el('div', { class: 'drawer-body inactive-drawer-body' },
        errorState(vs.inactiveError, () => void fetchInactiveAgents(ctx)),
      );
    } else {
      const filtered = vs.inactiveAgents.filter((a) => matchesAgentSearch(a, ctx.state.search));
      body = el('div', { class: 'drawer-body inactive-drawer-body' },
        vs.inactiveError
          ? el('div', { class: 'inline-error-bar', role: 'alert' },
              el('span', null, vs.inactiveError),
              el('button', { type: 'button', class: 'btn btn-ghost btn-sm btn-retry', onClick: () => void fetchInactiveAgents(ctx) }, 'Retry'),
            )
          : null,
        filtered.length === 0
          ? emptyState('No inactive agents in this window', 'Try widening the time window or clearing search.')
          : el('div', { class: 'inactive-list' }, filtered.map((a) =>
              el('div', { class: 'inactive-row' },
                el('div', { class: 'inactive-main' },
                  el('strong', null, headlineForAgent(a)),
                  el('code', { class: 'agent-id-code' }, a.agent_id || ''),
                  a.repo ? el('span', { class: 'muted' }, a.repo) : null,
                  a.branch ? el('span', { class: 'muted mono' }, `⎇ ${a.branch}`) : null,
                  a.host ? el('span', { class: 'muted mono' }, `@${a.host}`) : null,
                ),
                el('div', { class: 'inactive-actions' },
                  el('span', { class: 'muted tabular' }, relTime(a.last_seen_at || a.last_seen_iso)),
                  el('button', {
                    type: 'button',
                    class: 'btn btn-ghost btn-sm',
                    onClick: () => navigate('telemetry', tracesLink(a)),
                  }, 'Traces'),
                  el('button', {
                    type: 'button',
                    class: 'btn btn-ghost btn-sm',
                    onClick: () => navigate('runs', runLink(a, ctx.state.window)),
                  }, 'Run'),
                  a.resume_command
                    ? el('button', {
                        type: 'button',
                        class: 'btn btn-ghost btn-sm',
                        onClick: async () => {
                          const ok = await copyToClipboard(a.resume_command);
                          emitToast(ok ? 'Copied resume command' : 'Copy failed', ok ? 'ok' : 'danger');
                        },
                      }, 'Copy resume')
                    : null,
                ),
              ),
            )),
      );
    }
  }

  return el('section', { class: 'agents-drawer' }, toggleBtn, body);
}

function renderConnectDrawer(ctx) {
  const { el } = ctx.ui;
  const open = vs.connectOpen;
  const origin = typeof location !== 'undefined' && location.origin ? location.origin : 'http://192.168.0.185:7337';
  const watchCmd = [
    'python3 ~/.codex/skills/treedb-agent-memory/scripts/watch_messages.py \\',
    '  --agent-id my-agent \\',
    '  --session-id "$SESSION_ID" \\',
    '  --once --no-replay',
  ].join('\n');
  const sseCmd = `curl -N "${origin}/api/messages/stream?agent_id=my-agent&repo=${encodeURIComponent(ctx.state.repo || 'tree-db/treedb-repo-mcp')}&transport=sse"`;

  const toggleBtn = el('button', {
    type: 'button',
    class: 'drawer-toggle connect-drawer-toggle',
    'aria-expanded': String(open),
    onClick: () => {
      vs.connectOpen = !vs.connectOpen;
      renderView(ctx);
    },
  }, `${open ? '▾' : '▸'} Connect an agent`);

  const body = open
    ? el('div', { class: 'drawer-body connect-drawer-body' },
        el('p', { class: 'muted' }, 'Attach any local or remote agent to receive live push messages with zero polling overhead.'),
        makeCodeSnippet(ctx.ui, 'watch_messages.py (zero-token wakeups)', watchCmd),
        makeCodeSnippet(ctx.ui, 'SSE /api/messages/stream', sseCmd),
      )
    : null;

  return el('section', { class: 'agents-drawer' }, toggleBtn, body);
}

function renderLiveFleet(ctx) {
  const { el, skeletonRows, emptyState, errorState, setSearchSummary } = ctx.ui;
  const tree = buildAgentTree(vs.liveAgents);

  // Filter counts across top-level agents
  const counts = { all: tree.length, attention: 0, working: 0, blocked: 0, waiting: 0, followups: 0, idle: 0 };
  const needsAttention = (node) => attention(node.agent, runOf(node.agent, vs.runs)).length > 0;
  for (const node of tree) {
    const b = classifyAgent(node.agent).bucket;
    if (b in counts) counts[b]++;
    if (hasFollowUps(node.agent)) counts.followups++;
    if (needsAttention(node)) counts.attention++;
  }
  // The sort keeps the order of equal ones.
  tree.sort((a, b) => Number(needsAttention(b)) - Number(needsAttention(a)));

  const filterDefs = [
    { id: 'all', label: 'All active', count: counts.all },
    { id: 'attention', label: 'Needs attention', count: counts.attention },
    { id: 'working', label: 'Working', count: counts.working },
    { id: 'blocked', label: 'Blocked', count: counts.blocked },
    { id: 'waiting', label: 'Waiting', count: counts.waiting },
    { id: 'followups', label: 'Has follow-ups', count: counts.followups },
    { id: 'idle', label: 'Idle / connected', count: counts.idle },
  ];

  const filterBar = el('div', { class: 'agents-toolbar' },
    el('div', { class: 'filter-strip agents-status-filters', role: 'group', 'aria-label': 'Agent status filter' },
      filterDefs.filter((f) => f.count > 0 || ['all', 'attention', vs.statusFilter].includes(f.id)).map((f) =>
        el('button', {
          type: 'button',
          class: 'filter-pill',
          'aria-pressed': String(vs.statusFilter === f.id),
          onClick: () => {
            vs.statusFilter = f.id;
            renderView(ctx);
          },
        }, `${f.label} (${f.count})`),
      ),
    ),
    el('button', {
      type: 'button',
      class: 'btn btn-primary btn-sm broadcast-btn',
      'aria-expanded': String(vs.broadcastOpen),
      onClick: () => {
        vs.broadcastOpen = !vs.broadcastOpen;
        renderView(ctx);
      },
    }, vs.broadcastOpen ? 'Close Broadcast' : '+ Broadcast (*)'),
  );

  const broadcastForm = vs.broadcastOpen
    ? renderComposerForm(ctx, {
        targetId: '*',
        defaultRepo: ctx.state.repo || '',
        defaultTaskRef: '',
        draft: vs.broadcastDraft,
        onClose: () => {
          vs.broadcastOpen = false;
          renderView(ctx);
        },
        onStateChange: () => renderView(ctx),
      })
    : null;

  // Apply status filter + global search
  const visible = tree.filter((node) => {
    const cls = classifyAgent(node.agent);
    if (vs.statusFilter === 'followups') {
      if (!hasFollowUps(node.agent)) return false;
    } else if (vs.statusFilter === 'attention') {
      if (!needsAttention(node)) return false;
    } else if (vs.statusFilter !== 'all' && cls.bucket !== vs.statusFilter) {
      return false;
    }
    if (ctx.state.search) {
      const selfMatch = matchesAgentSearch(node.agent, ctx.state.search);
      const childMatch = node.children.some((c) => matchesAgentSearch(c, ctx.state.search));
      if (!selfMatch && !childMatch) return false;
    }
    return true;
  });

  setSearchSummary(visible.length, tree.length, 'agents');

  let content;
  if (!vs.liveLoaded && vs.liveError) {
    content = errorState(vs.liveError, () => void refresh(ctx));
  } else if (!vs.liveLoaded) {
    content = skeletonRows(3);
  } else {
    const errBanner = vs.liveError
      ? el('div', { class: 'inline-error-bar', role: 'alert' },
          el('span', null, `Refresh failed: ${vs.liveError}`),
          el('button', { type: 'button', class: 'btn btn-ghost btn-sm btn-retry', onClick: () => void refresh(ctx) }, 'Retry'),
        )
      : null;

    if (visible.length === 0) {
      const ov = ctx.state.overview;
      const hasOverview = ov != null && typeof ov === 'object' && typeof ov.repo_count === 'number';
      const repoCount = hasOverview ? ov.repo_count : -1;
      const activeAgents = hasOverview ? Number(ov.agents?.active_total_count ?? 0) : -1;
      const inactiveAgents = hasOverview ? Number(ov.agents?.inactive_count ?? 0) : -1;
      const turnsWindow = hasOverview ? Number(ov.activity?.turns_window ?? 0) : -1;
      const sessionsCount = hasOverview ? Number(ov.activity?.sessions_count ?? 0) : -1;
      const queriesWindow = hasOverview ? Number(ov.activity?.queries_window ?? 0) : -1;
      const hasHistory = activeAgents > 0 || inactiveAgents > 0 || turnsWindow > 0 || sessionsCount > 0 || queriesWindow > 0;
      const onboardingCard = (hasOverview && tree.length === 0 && repoCount <= 1 && !hasHistory)
        ? el('div', { class: 'card onboarding-checklist', role: 'region', 'aria-label': 'Getting started with TreeDB' },
            el('h3', { class: 'card-title' }, 'Getting started with TreeDB'),
            el('ol', { class: 'onboarding-steps' },
              el('li', null, 'Index a repository: ', el('code', null, 'treedb-repo-mcp repo add "$(pwd)" && treedb-repo-mcp sync --config ~/.config/treedb-mcp/repos.toml')),
              el('li', null, 'Connect your editor: ', el('code', null, 'treedb-repo-mcp setup')),
              el('li', null, 'Verify health or share a redacted bug report: ', el('code', null, 'treedb-repo-mcp doctor'), ' / ', el('code', null, 'treedb-repo-mcp bug-report')),
            ),
            el('p', { class: 'muted' },
              'Walkthrough: ',
              el('a', { href: 'https://treedb.ai', target: '_blank', rel: 'noopener noreferrer' }, 'treedb.ai'),
              ' · Engine: ',
              el('a', { href: 'https://treedb.dev', target: '_blank', rel: 'noopener noreferrer' }, 'treedb.dev'),
            ),
          )
        : null;
      content = el('div', { class: 'agents-list-wrap' },
        errBanner,
        onboardingCard,
        emptyState(
          tree.length === 0 ? 'No active agents right now' : 'No agents match the current filter',
          tree.length === 0
            ? 'Expand Inactive / Recent or Connect an agent below.'
            : 'Clear search or switch status filter to see all active agents.',
          vs.statusFilter !== 'all'
            ? { label: 'Show all active', onClick: () => { vs.statusFilter = 'all'; renderView(ctx); } }
            : null,
        ),
      );
    } else {
      content = el('div', { class: 'agents-list-wrap' },
        errBanner,
        vs.runsError ? el('p', { class: 'agents-note', role: 'status' }, vs.runs
          ? 'Times, errors, costs and pull requests are from the last successful refresh.'
          : 'Times, errors, costs and pull requests could not be read.') : null,
        el('div', { class: 'agents-card-list' }, visible.map((node) => renderAgentCard(ctx, node))),
      );
    }
  }

  return el('div', { class: 'live-fleet-pane' },
    filterBar,
    broadcastForm,
    content,
    el('div', { class: 'agents-drawers' },
      renderInactiveDrawer(ctx),
      renderConnectDrawer(ctx),
    ),
  );
}

function renderMeasurementPill(el, sm) {
  return el('span', { class: 'measurement-pill', title: sm.raw || '' },
    sm.context ? el('span', { class: 'measurement-ctx' }, sm.context) : null,
    el('span', { class: 'measurement-delta mono tabular' },
      `${sm.before} → ${sm.after}${sm.unit ? ' ' + sm.unit : ''}`,
    ),
  );
}

function renderCheckpointCard(ctx, item, idx) {
  const { el, relTime, fmtLocalTime, githubRefLink, definitionGrid } = ctx.ui;
  const t = item.turn || {};
  const key = `${item.project}|${t.id || t.created_at || idx}|${item.title}`;
  const expanded = vs.expandedCheckpoints.has(key);
  const ts = t.created_at || t.created_at_iso;

  const structured = Array.isArray(item.structuredMeasurements) ? item.structuredMeasurements : [];
  const pills = structured.length > 0
    ? structured.map((sm) => renderMeasurementPill(el, sm))
    : (Array.isArray(item.measurements) ? item.measurements.map((m) => el('span', { class: 'measurement-pill' }, m)) : []);

  const issueNode = item.issue ? githubRefLink(item.project, item.issue) : null;
  const shaNode = t.head_sha ? githubRefLink(item.project, t.head_sha) : null;

  let details = null;
  if (expanded) {
    const defItems = [
      { label: 'Agent', value: t.agent_id, mono: true },
      { label: 'Subsystem', value: item.subsystem },
      { label: 'Component', value: item.component },
      { label: 'Branch', value: t.branch, mono: true },
      { label: 'Commit', value: shaNode || t.head_sha, mono: !shaNode },
      { label: 'Task', value: issueNode || t.task_ref, mono: !issueNode },
      {
        label: 'Files touched',
        value: Array.isArray(t.files_touched) && t.files_touched.length > 0 ? t.files_touched.join(', ') : '',
        mono: true,
      },
    ];
    details = el('div', { class: 'checkpoint-details' },
      el('p', { class: 'checkpoint-prose' }, item.report),
      item.qualification ? el('p', { class: 'checkpoint-qual muted' }, `Note: ${item.qualification}`) : null,
      Array.isArray(t.next_steps) && t.next_steps.length > 0
        ? el('div', { class: 'agent-next-steps' },
            el('div', { class: 'details-sublabel' }, 'Next steps'),
            el('ul', null, t.next_steps.map((s) => el('li', null, s))),
          )
        : null,
      definitionGrid(defItems),
    );
  }

  return el('article', { class: 'checkpoint-card' },
    el('div', { class: 'checkpoint-top' },
      el('div', { class: 'checkpoint-head-main' },
        el('h4', { class: 'checkpoint-title' }, item.title),
        el('div', { class: 'checkpoint-meta' },
          el('span', { class: 'checkpoint-subsys' }, `${item.subsystem} · ${item.component}`),
          t.agent_id ? el('code', { class: 'agent-id-code' }, t.agent_id) : null,
          issueNode,
          shaNode,
          ts ? el('span', { class: 'muted tabular', title: fmtLocalTime ? fmtLocalTime(ts) : '' }, relTime(ts)) : null,
        ),
      ),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        'aria-expanded': String(expanded),
        onClick: () => {
          if (vs.expandedCheckpoints.has(key)) vs.expandedCheckpoints.delete(key);
          else vs.expandedCheckpoints.add(key);
          renderView(ctx);
        },
      }, expanded ? 'Details ▾' : 'Details ▸'),
    ),
    pills.length > 0 ? el('div', { class: 'measurement-strip' }, pills) : null,
    details,
  );
}

function renderCheckpoints(ctx) {
  const { el, skeletonRows, errorState, emptyState, navigate, setSearchSummary } = ctx.ui;

  if (!vs.checkpointsLoaded && vs.checkpointsLoading) {
    return el('div', { class: 'checkpoints-pane' }, skeletonRows(4));
  }
  if (!vs.checkpointsLoaded && vs.checkpointsError) {
    return el('div', { class: 'checkpoints-pane' },
      errorState(vs.checkpointsError, () => void refresh(ctx)),
    );
  }

  const allItems = vs.checkpointsItems;
  const subsystemCounts = new Map();
  let measuredCount = 0;
  for (const item of allItems) {
    subsystemCounts.set(item.subsystem, (subsystemCounts.get(item.subsystem) || 0) + 1);
    if (item.measurements && item.measurements.length > 0) measuredCount++;
  }
  const subsystems = [...subsystemCounts.entries()].sort((a, b) => b[1] - a[1]);

  if (vs.subsystemFilter !== 'all' && !subsystemCounts.has(vs.subsystemFilter)) {
    vs.subsystemFilter = 'all';
  }

  const filtered = filterCheckpoints(allItems, {
    withMeasurements: vs.withMeasurements,
    subsystem: vs.subsystemFilter,
    search: ctx.state.search,
  });

  setSearchSummary(filtered.length, allItems.length, 'checkpoints');

  // Separate controls: With measurements boolean toggle is OUTSIDE Subsystem pills!
  const controls = el('div', { class: 'checkpoints-controls' },
    el('div', { class: 'measurements-toggle-group' },
      el('button', {
        type: 'button',
        class: 'filter-pill measurements-toggle-btn',
        'aria-pressed': String(vs.withMeasurements),
        onClick: () => {
          vs.withMeasurements = !vs.withMeasurements;
          renderView(ctx);
        },
      }, `With measurements (${measuredCount})`),
    ),
    el('div', { class: 'filter-strip subsystem-filter-group', role: 'group', 'aria-label': 'Subsystem filter' },
      el('button', {
        type: 'button',
        class: 'filter-pill',
        'aria-pressed': String(vs.subsystemFilter === 'all'),
        onClick: () => {
          vs.subsystemFilter = 'all';
          renderView(ctx);
        },
      }, `All subsystems (${allItems.length})`),
      vs.checkpointsTruncated
        ? el('span', { class: 'badge badge-info', title: 'Capped at the latest 100 completed turns' }, 'Latest 100 turns')
        : null,
      subsystems.map(([name, count]) =>
        el('button', {
          type: 'button',
          class: 'filter-pill',
          'aria-pressed': String(vs.subsystemFilter === name),
          onClick: () => {
            vs.subsystemFilter = name;
            renderView(ctx);
          },
        }, `${name} (${count})`),
      ),
    ),
  );

  const errBanner = vs.checkpointsError
    ? el('div', { class: 'inline-error-bar', role: 'alert' },
        el('span', null, `Background refresh failed: ${vs.checkpointsError}`),
        el('button', { type: 'button', class: 'btn btn-ghost btn-sm btn-retry', onClick: () => void refresh(ctx) }, 'Retry'),
      )
    : null;

  // Group filtered outcomes by canonical project
  const byProject = new Map();
  for (const item of filtered) {
    if (!byProject.has(item.project)) byProject.set(item.project, []);
    byProject.get(item.project).push(item);
  }

  const groupsNode = filtered.length === 0
    ? emptyState(
        allItems.length === 0 ? 'No completed checkpoints in this window' : 'No checkpoints match the active filters',
        allItems.length === 0
          ? 'Try widening the time window or switching to All.'
          : 'Clear measurements/subsystem filters or search.',
        (vs.withMeasurements || vs.subsystemFilter !== 'all')
          ? {
              label: 'Reset filters',
              onClick: () => {
                vs.withMeasurements = false;
                vs.subsystemFilter = 'all';
                renderView(ctx);
              },
            }
          : null,
      )
    : el('div', { class: 'checkpoint-groups' }, [...byProject.entries()].map(([project, items]) => {
        const canScope = SAFE_REPO_SLUG.test(project);
        const headerEl = canScope
          ? el('button', {
              type: 'button',
              class: 'checkpoint-project-btn',
              onClick: () => navigate('agents', { subview: 'checkpoints', repo: project }),
            },
              el('span', { class: 'checkpoint-project-name' }, project),
              el('span', { class: 'muted tabular' }, `${items.length} checkpoint${items.length === 1 ? '' : 's'}`),
            )
          : el('div', { class: 'checkpoint-project-heading' },
              el('span', { class: 'checkpoint-project-name' }, project),
              el('span', { class: 'muted tabular' }, `${items.length} checkpoint${items.length === 1 ? '' : 's'}`),
            );
        return el('section', { class: 'checkpoint-group' },
          headerEl,
          el('div', { class: 'checkpoint-list' }, items.map((it, i) => renderCheckpointCard(ctx, it, i))),
        );
      }));

  return el('div', { class: 'checkpoints-pane' },
    errBanner,
    controls,
    groupsNode,
  );
}

function renderView(ctx) {
  ctx = vs.latestCtx || ctx;
  if (!vs.mounted || !ctx?.root) return;
  clearFormCleanups();
  const { el, clearAndAppend, setSubview } = ctx.ui;
  const sub = activeSubview(ctx);
  const liveCount = vs.liveLoaded
    ? buildAgentTree(vs.liveAgents).length
    : Number(ctx.state.overview?.agents?.active_total_count ?? ctx.state.overview?.agents?.active_count ?? 0);
  const liveTabLabel = (vs.liveLoaded || liveCount > 0) ? `Live Fleet (${liveCount})` : 'Live Fleet';

  const subtitle = sub === 'checkpoints'
    ? 'Completed agent turns grouped by project, subsystem, and reported measurements.'
    : 'What each active agent is working on, for how long, and what needs your attention.';

  const modeSwitcher = el('div', { class: 'agents-mode-header' },
    el('div', { class: 'subtab-bar agents-mode-tabs', role: 'tablist', 'aria-label': 'Agents mode' },
      el('button', {
        type: 'button',
        role: 'tab',
        class: 'subtab-btn agents-mode-btn',
        'aria-selected': String(sub === 'live'),
        onClick: () => {
          if (sub !== 'live') setSubview('live');
        },
      }, liveTabLabel),
      el('button', {
        type: 'button',
        role: 'tab',
        class: 'subtab-btn agents-mode-btn',
        'aria-selected': String(sub === 'checkpoints'),
        onClick: () => {
          if (sub !== 'checkpoints') setSubview('checkpoints');
        },
      }, 'Completed Checkpoints'),
    ),
    el('p', { class: 'agents-mode-subtitle muted' }, subtitle),
  );

  const body = sub === 'checkpoints' ? renderCheckpoints(ctx) : renderLiveFleet(ctx);
  clearAndAppend(ctx.root, el('section', { class: 'agents-view', 'data-view': 'agents' }, modeSwitcher, body));
}

function mount(ctx) {
  mountGen++;
  abortInactiveFetch();
  clearFormCleanups();
  vs = createViewState();
  vs.mounted = true;
  vs.latestCtx = ctx;
  renderView(ctx);
}

// Reads a day of traces, so it comes after the cards and not on every refresh.
// The next refresh does not cancel it, or a slow answer would never arrive.
async function loadRuns(ctx) {
  const state = vs;
  if (state.runsLoading || Date.now() - state.runsAt < RUNS_EVERY_MS) return;
  state.runsLoading = true;
  const { signal } = state.runsAbort = new AbortController();
  try {
    const data = await fetchRuns(ctx.api, signal);
    state.runsData = data;
    state.runs = indexRuns(data);
    state.runsAt = Date.now();
    state.runsError = '';
  } catch (err) {
    if (!signal?.aborted) state.runsError = err?.message || 'Failed to load runs';
  } finally {
    state.runsLoading = false;
  }
  // A redraw would take the focus from somebody who writes a message. The next one shows the runs.
  if (vs === state && state.mounted && !isWriting() && activeSubview(vs.latestCtx || ctx) === 'live') renderView(ctx);
}

function isWriting() {
  const active = typeof document !== 'undefined' ? document.activeElement : null;
  return Boolean(active) && vs.formCleanups.some((entry) => entry?.form && isElementInside(entry.form, active));
}

async function refresh(ctx, signal) {
  const myGen = mountGen;
  if (!vs.mounted || signal?.aborted) return;
  const myRefGen = (vs.refreshGen = (vs.refreshGen || 0) + 1);
  vs.latestCtx = ctx;
  const sub = activeSubview(ctx);

  if (sub === 'checkpoints') {
    vs.checkpointsLoading = true;
    if (!vs.checkpointsLoaded) renderView(ctx);
    try {
      const url = buildCheckpointsURL(ctx.state.window || '24h', ctx.state.repo || '');
      const data = await ctx.api.get(url, { signal });
      if (myGen !== mountGen || myRefGen !== vs.refreshGen || !vs.mounted || signal?.aborted) return;
      const rawTurns = Array.isArray(data?.turns) ? data.turns : (Array.isArray(data) ? data : []);
      vs.checkpointsTruncated = rawTurns.length > 100;
      const turns = vs.checkpointsTruncated ? rawTurns.slice(0, 100) : rawTurns;
      vs.checkpointsRaw = turns;
      vs.checkpointsItems = outcomes(turns);
      vs.checkpointsLoaded = true;
      vs.checkpointsError = null;
    } catch (err) {
      if (myGen !== mountGen || myRefGen !== vs.refreshGen || !vs.mounted || signal?.aborted) return;
      vs.checkpointsError = err?.message || 'Failed to load completed checkpoints';
    } finally {
      if (myGen !== mountGen || myRefGen !== vs.refreshGen || !vs.mounted || signal?.aborted) return;
      vs.checkpointsLoading = false;
      renderView(ctx);
    }
    return;
  }

  // Live Fleet: fetch ONLY /api/agents?view=now&limit=300 (+ &repo=)
  try {
    const url = buildLiveAgentsURL(ctx.state.repo || '');
    const data = await ctx.api.get(url, { signal });
    if (myGen !== mountGen || myRefGen !== vs.refreshGen || !vs.mounted || signal?.aborted) return;
    vs.liveAgents = Array.isArray(data?.agents) ? data.agents : [];
    vs.liveSummary = data?.summary || null;
    vs.liveLoaded = true;
    vs.liveError = null;
  } catch (err) {
    if (myGen !== mountGen || myRefGen !== vs.refreshGen || !vs.mounted || signal?.aborted) return;
    vs.liveError = err?.message || 'Failed to load active agents';
  }
  if (myGen !== mountGen || myRefGen !== vs.refreshGen || !vs.mounted || signal?.aborted) return;
  renderView(ctx);
  if (vs.liveAgents.length > 0) void loadRuns(ctx);

  // Only refresh Inactive drawer if the user has already expanded it and scope changed
  if (vs.inactiveOpen) {
    const scopeKey = `${ctx.state.window || '24h'}|${ctx.state.repo || ''}`;
    if (vs.inactiveScopeKey !== scopeKey) {
      void fetchInactiveAgents(ctx, signal);
    }
  }
}

function onSearch(ctx) {
  if (!vs.mounted) return;
  vs.latestCtx = ctx;
  renderView(ctx);
}

function unmount() {
  mountGen++;
  vs.runsAbort?.abort();
  abortInactiveFetch();
  clearFormCleanups();
  vs = createViewState();
}

export default {
  id: 'agents',
  title: 'Agents',
  searchPlaceholder: 'Filter agents by name, lane, repo, branch, host, model, or summary…',
  mount,
  refresh,
  onSearch,
  unmount,
};
