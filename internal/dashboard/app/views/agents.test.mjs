import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import agentsView, {
  buildAgentTree,
  buildCheckpointsURL,
  buildInactiveAgentsURL,
  buildLiveAgentsURL,
  classifyAgent,
  filterCheckpoints,
  cleanAgentTitle,
  formatTransportBadge,
  headlineForAgent,
  matchesAgentSearch,
  shortModel,
} from './agents.js';

// Minimal zero-dependency DOM shim for exercising mount/refresh/interactions in node --test.
class FakeNode {
  constructor() {
    this.childNodes = [];
    this.parentNode = null;
  }
  appendChild(child) {
    if (child.parentNode) {
      const idx = child.parentNode.childNodes.indexOf(child);
      if (idx >= 0) child.parentNode.childNodes.splice(idx, 1);
    }
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }
  replaceChildren(...nodes) {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    for (const n of nodes) this.appendChild(n);
  }
  remove() {
    if (!this.parentNode) return;
    const idx = this.parentNode.childNodes.indexOf(this);
    if (idx >= 0) this.parentNode.childNodes.splice(idx, 1);
    this.parentNode = null;
  }
  contains(node) {
    let cur = node;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode || null;
    }
    return false;
  }
}

class FakeText extends FakeNode {
  constructor(text) {
    super();
    this.nodeType = 3;
    this._text = String(text ?? '');
  }
  get textContent() { return this._text; }
  set textContent(v) { this._text = String(v ?? ''); }
}

class FakeElement extends FakeNode {
  constructor(tag) {
    super();
    this.nodeType = 1;
    this.tagName = String(tag).toUpperCase();
    this.attributes = new Map();
    this.dataset = {};
    this.listeners = new Map();
    this.className = '';
    this.hidden = false;
    this.value = '';
    this.type = '';
    this.disabled = false;
    this.title = '';
    this.href = '';
    this.style = {};
  }
  setAttribute(k, v) {
    const val = String(v);
    this.attributes.set(k, val);
    if (k === 'class') this.className = val;
    if (k === 'value') this.value = val;
    if (k === 'type') this.type = val;
    if (k === 'title') this.title = val;
    if (k === 'href') this.href = val;
    if (k === 'hidden') this.hidden = true;
    if (k === 'disabled') this.disabled = true;
    if (k.startsWith('data-')) {
      const prop = k.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
      this.dataset[prop] = val;
    }
  }
  getAttribute(k) {
    if (k === 'class') return this.className;
    return this.attributes.has(k) ? this.attributes.get(k) : null;
  }
  removeAttribute(k) {
    this.attributes.delete(k);
    if (k === 'hidden') this.hidden = false;
    if (k === 'disabled') this.disabled = false;
  }
  addEventListener(type, fn) {
    if (!this.listeners.has(type)) this.listeners.set(type, []);
    this.listeners.get(type).push(fn);
  }
  removeEventListener(type, fn) {
    const list = this.listeners.get(type);
    if (!list) return;
    const idx = list.indexOf(fn);
    if (idx >= 0) list.splice(idx, 1);
  }
  dispatchEvent(ev) {
    const list = this.listeners.get(ev.type) || [];
    for (const fn of [...list]) fn(ev);
    return true;
  }
  click() {
    this.dispatchEvent({ type: 'click', preventDefault() {}, stopPropagation() {} });
  }
  focus() {
    if (globalThis.document) globalThis.document.activeElement = this;
    let cur = this;
    while (cur) {
      if (typeof cur.dispatchEvent === 'function') cur.dispatchEvent({ type: 'focusin', target: this });
      cur = cur.parentNode || null;
    }
  }
  blur() {
    if (globalThis.document && globalThis.document.activeElement === this) {
      globalThis.document.activeElement = null;
    }
    let cur = this;
    while (cur) {
      if (typeof cur.dispatchEvent === 'function') cur.dispatchEvent({ type: 'focusout', target: this });
      cur = cur.parentNode || null;
    }
  }
  get textContent() {
    return this.childNodes.map((c) => c.textContent).join('');
  }
  set textContent(v) {
    this.replaceChildren(new FakeText(v));
  }
  matches(selector) {
    const parts = selector.trim().split(/(?=[.#[])/);
    for (const p of parts) {
      if (!p) continue;
      if (p.startsWith('.')) {
        const cls = p.slice(1);
        if (!this.className.split(/\s+/).includes(cls)) return false;
      } else if (p.startsWith('#')) {
        if (this.getAttribute('id') !== p.slice(1)) return false;
      } else if (p.startsWith('[')) {
        const m = /^\[([^=\]]+)(?:="([^"]*)")?\]$/.exec(p);
        if (!m) return false;
        const val = this.getAttribute(m[1]);
        if (m[2] !== undefined ? val !== m[2] : val === null) return false;
      } else {
        if (this.tagName !== p.toUpperCase()) return false;
      }
    }
    return true;
  }
  querySelectorAll(selector) {
    const chain = selector.trim().split(/\s+/);
    let current = [this];
    for (const part of chain) {
      const next = [];
      const seen = new Set();
      const walk = (node) => {
        for (const c of node.childNodes) {
          if (c instanceof FakeElement) {
            if (c.matches(part) && !seen.has(c)) {
              seen.add(c);
              next.push(c);
            }
            walk(c);
          }
        }
      };
      for (const root of current) walk(root);
      current = next;
    }
    return current;
  }
  querySelector(selector) {
    return this.querySelectorAll(selector)[0] || null;
  }
}

function installFakeDOM() {
  const prevDoc = globalThis.document;
  const prevNode = globalThis.Node;
  globalThis.Node = FakeNode;
  globalThis.document = {
    activeElement: null,
    createElement: (tag) => new FakeElement(tag),
    createTextNode: (txt) => new FakeText(txt),
  };
  return () => {
    globalThis.document = prevDoc;
    globalThis.Node = prevNode;
  };
}

function createFakeCtx(overrides = {}) {
  const calls = {
    get: [],
    post: [],
    toasts: [],
    navigations: [],
    subviews: [],
    searchSummary: [],
    pausedForms: [],
    copied: [],
  };

  const root = new FakeElement('div');
  const state = {
    view: 'agents',
    subview: '',
    repo: '',
    window: '24h',
    search: '',
    mode: 'multi-repo',
    overview: null,
    ...(overrides.state || {}),
  };

  const el = (tag, attrs = null, ...children) => {
    const node = document.createElement(tag);
    if (attrs && typeof attrs === 'object') {
      for (const [k, v] of Object.entries(attrs)) {
        if (v === undefined || v === null || v === false) continue;
        if (k === 'class' || k === 'className') node.className = String(v);
        else if (k === 'dataset' && typeof v === 'object') {
          for (const [dk, dv] of Object.entries(v)) {
            if (dv !== undefined && dv !== null) node.dataset[dk] = String(dv);
          }
        } else if (k === 'text') node.textContent = String(v);
        else if (k.startsWith('on') && typeof v === 'function') node.addEventListener(k.slice(2).toLowerCase(), v);
        else if (v === true) node.setAttribute(k, '');
        else node.setAttribute(k, String(v));
      }
    }
    for (const c of children.flat(Infinity)) {
      if (c === undefined || c === null || c === false) continue;
      if (typeof c === 'string' || typeof c === 'number') node.appendChild(document.createTextNode(String(c)));
      else if (c instanceof Node) node.appendChild(c);
    }
    return node;
  };

  const clearAndAppend = (container, ...nodes) => {
    const flat = [];
    for (const item of nodes.flat(Infinity)) {
      if (item === undefined || item === null || item === false) continue;
      if (typeof item === 'string' || typeof item === 'number') flat.push(document.createTextNode(String(item)));
      else if (item instanceof Node) flat.push(item);
    }
    container.replaceChildren(...flat);
    return container;
  };

  const api = {
    get: async (url, opts) => {
      calls.get.push(url);
      if (overrides.onGet) return overrides.onGet(url, opts);
      return { agents: [], summary: {} };
    },
    post: async (url, body, opts) => {
      calls.post.push({ url, body });
      if (overrides.onPost) return overrides.onPost(url, body, opts);
      return { ok: true, id: 'msg-1', delivery_mode: 'live_push', pushed_live_count: 1 };
    },
    del: async () => ({}),
    batch: async () => ({ results: {} }),
  };

  const ui = {
    el,
    clearAndAppend,
    fmtTokens: (n) => (n >= 1e6 ? `${(n / 1e6).toFixed(1)}M` : n >= 1e3 ? `${(n / 1e3).toFixed(1)}k` : String(n || 0)),
    relTime: (ts) => (ts ? '2m ago' : '—'),
    fmtLocalTime: (ts) => (ts ? '2026-04-01 10:00:00' : ''),
    githubRefLink: (repo, ref) => el('a', { class: 'ref-link', href: `https://github.com/${repo}/commit/${ref}` }, String(ref).slice(0, 8)),
    definitionGrid: (items) => {
      const dl = el('dl', { class: 'def-grid' });
      for (const it of items || []) {
        if (!it || it.value === undefined || it.value === null || it.value === '') continue;
        dl.appendChild(el('dt', null, it.label));
        const dd = el('dd', null);
        if (it.value instanceof Node) dd.appendChild(it.value);
        else dd.textContent = String(it.value);
        dl.appendChild(dd);
      }
      return dl;
    },
    skeletonRows: (n = 3) => el('div', { class: 'skeleton-stack', 'data-count': String(n) }),
    emptyState: (title, detail = '', action = null) => el('div', { class: 'empty-state' },
      el('p', { class: 'empty-title' }, title),
      detail ? el('p', { class: 'empty-detail' }, detail) : null,
      action ? el('button', { type: 'button', onClick: action.onClick }, action.label) : null,
    ),
    errorState: (msg, onRetry) => el('div', { class: 'error-state' },
      el('p', { class: 'error-detail' }, msg),
      onRetry ? el('button', { type: 'button', class: 'btn-retry', onClick: onRetry }, 'Retry') : null,
    ),
    copyToClipboard: async (txt) => { calls.copied.push(txt); return true; },
    emitToast: (msg, tone) => calls.toasts.push({ msg, tone }),
    setSearchSummary: (shown, total, unit) => calls.searchSummary.push({ shown, total, unit }),
    setSubview: (sub) => {
      calls.subviews.push(sub);
      state.subview = sub;
    },
    navigate: (v, opts) => calls.navigations.push({ view: v, opts }),
    refreshOverview: async () => null,
    pauseAutoRefreshWhileEditing: overrides.pauseAutoRefreshWhileEditing || ((formEl) => {
      calls.pausedForms.push(formEl);
      return () => {};
    }),
  };

  return { ctx: { root, state, api, ui }, calls };
}

test('module exports required view contract and imports outcomes via relative path', async () => {
  assert.equal(agentsView.id, 'agents');
  assert.equal(agentsView.title, 'Agents');
  assert.equal(typeof agentsView.searchPlaceholder, 'string');
  assert.equal(typeof agentsView.mount, 'function');
  assert.equal(typeof agentsView.refresh, 'function');
  assert.equal(typeof agentsView.onSearch, 'function');
  assert.equal(typeof agentsView.unmount, 'function');

  const dir = path.dirname(fileURLToPath(import.meta.url));
  const src = await fs.readFile(path.join(dir, 'agents.js'), 'utf8');
  assert.match(src, /from\s+['"]\.\.\/\.\.\/outcomes\.mjs['"]/);
  assert.doesNotMatch(src, /Presence only/i);
});

test('classifyAgent, headlineForAgent, shortModel, and formatTransportBadge derive clean status without noisy labels', () => {
  assert.equal(classifyAgent({ activity_state: 'working' }).bucket, 'working');
  assert.equal(classifyAgent({ status: 'blocked' }).bucket, 'blocked');
  assert.equal(classifyAgent({ status: 'waiting' }).bucket, 'waiting');
  const idleConn = classifyAgent({ status: 'idle', push_connected: true });
  assert.equal(idleConn.bucket, 'idle');
  assert.equal(idleConn.label, 'Idle / connected');
  assert.notEqual(idleConn.label, 'Presence only');

  assert.equal(headlineForAgent({ lane: 'D4 Agents View', current_work: 'Editing agents.js', agent_id: 'a1' }), 'D4 Agents View');
  assert.equal(headlineForAgent({ current_work: 'Running race tests on host185', agent_id: 'a1' }), 'Running race tests on host185');
  assert.equal(headlineForAgent({ display_name: 'Worker Alpha', agent_id: 'a1' }), 'Worker Alpha');
  assert.equal(headlineForAgent({ agent_id: 'a1' }), 'a1');

  assert.equal(shortModel('claude-sonnet-4-5-20250929'), 'sonnet-4-5');
  assert.equal(shortModel('gpt-5.4'), 'gpt-5.4');

  assert.equal(formatTransportBadge({ watch_connected: true }), 'Live');
  assert.equal(formatTransportBadge({ push_connected: true, push_transports: ['sse'] }), 'Live');
  assert.equal(formatTransportBadge({ delivery_channel: 'piggyback' }), 'On next call');
  assert.equal(formatTransportBadge({}), 'On next call');
});

test('cleanAgentTitle removes prompt markup and headlineForAgent falls back to the agent ID', () => {
  assert.equal(cleanAgentTitle('<USER_REQUEST> hi </USER_REQUEST> <ADDITIONAL_METADATA> The cur…'), 'hi');
  assert.equal(cleanAgentTitle('<ADDITIONAL_METADATA>time</ADDITIONAL_METADATA> Fix the <b>cache</b>'), 'Fix the cache');
  assert.equal(cleanAgentTitle('Keep a < b and 3 > 2'), 'Keep a < b and 3 > 2');
  assert.ok(cleanAgentTitle('word '.repeat(40)).length <= 96);
  for (const clipped of ['<ADDITIONAL_META', '<ADDITIONAL_META...', '<ADDITIONAL_META…', '</USER_REQ...']) {
    assert.equal(cleanAgentTitle(`Fix cache ${clipped}`), 'Fix cache');
  }
  assert.equal(cleanAgentTitle('<system-reminder>note</system-reminder> <a href="x">docs</a>'), 'note docs');
  for (const kept of ['Fix Vec<T> inference', 'Check low<value && high>limit', 'Use Map<user_id, Row>', 'Fix low<value', 'Wait for it...', 'Fix cache; keep API stable', 'Why slow? Check v1. Then v2.']) {
    assert.equal(cleanAgentTitle(kept), kept);
  }
  assert.equal(headlineForAgent({ display_name: '<ADDITIONAL_METADATA> only metadata', agent_id: 'a1' }), 'a1');
});

test('buildAgentTree nests active subagents under parent and prevents duplicate top-level cards', () => {
  const parent = {
    agent_id: 'coord-1',
    session_id: 'sess-parent-1',
    status: 'working',
    subagent_children: [
      { agent_id: 'sub-1', session_id: 'sess-sub-1', role: 'reviewer' },
      { agent_id: 'sub-link-only', session_id: 'sess-sub-2', role: 'explorer' },
    ],
  };
  const child = {
    agent_id: 'sub-1',
    session_id: 'sess-sub-1',
    parent_agent_id: 'coord-1',
    subagent_role: 'reviewer',
    status: 'working',
  };
  const orphan = {
    agent_id: 'orphan-sub',
    parent_agent_id: 'missing-parent',
    subagent_role: 'worker',
    status: 'idle',
  };

  const tree = buildAgentTree([parent, child, orphan]);
  assert.equal(tree.length, 2);
  assert.equal(tree[0].agent.agent_id, 'coord-1');
  assert.equal(tree[0].children.length, 2);
  assert.equal(tree[0].children[0].agent_id, 'sub-1');
  assert.equal(tree[0].children[1].agent_id, 'sub-link-only');
  assert.equal(tree[1].agent.agent_id, 'orphan-sub');
});

test('matchesAgentSearch covers all required agent fields and derived states', () => {
  const agent = {
    agent_id: 'worker-469',
    display_name: 'Dash Worker',
    repo: 'tree-db/treedb-repo-mcp',
    lane: 'Wave 3A D4',
    current_work: 'Building agents view',
    work_summary: 'Added structured measurements',
    next_steps: ['Rebase after PR #480 merges'],
    task_ref: '#469',
    branch: 'feat/dash-d4-agents-view',
    host: 'host185',
    model: 'claude-sonnet-4-5',
    subagent_role: 'implementer',
    status: 'working',
    watch_connected: true,
  };
  for (const term of [
    'worker-469', 'Dash Worker', 'treedb-repo-mcp', 'Wave 3A', 'Building agents',
    'structured measurements', 'PR #480', '#469', 'feat/dash-d4', 'host185',
    'sonnet', 'implementer', 'working', 'watch', 'live',
  ]) {
    assert.equal(matchesAgentSearch(agent, term), true, `expected match for ${term}`);
  }
  assert.equal(matchesAgentSearch({ agent_id: 'a1' }, 'piggyback'), true);
  assert.equal(matchesAgentSearch({ agent_id: 'a1', push_connected: true }, 'sse'), true);
  assert.equal(matchesAgentSearch(agent, 'nonexistent-xyz'), false);
});

test('URL builders enforce exact endpoint contracts', () => {
  assert.equal(buildLiveAgentsURL(''), '/api/agents?view=now&limit=300');
  assert.equal(buildLiveAgentsURL('tree-db/treedb'), '/api/agents?view=now&limit=300&repo=tree-db%2Ftreedb');

  assert.equal(buildInactiveAgentsURL('24h', ''), '/api/agents?state=inactive&window=24h&limit=100');
  assert.equal(buildInactiveAgentsURL('7d', 'tree-db/treedb'), '/api/agents?state=inactive&window=7d&limit=100&repo=tree-db%2Ftreedb');

  assert.equal(buildCheckpointsURL('24h', ''), '/api/turns?status=done&limit=101&window=24h');
  assert.equal(buildCheckpointsURL('all', ''), '/api/turns?status=done&limit=101');
  assert.equal(buildCheckpointsURL('all', 'tree-db/treedb'), '/api/turns?status=done&limit=101&repo=tree-db%2Ftreedb');
});

test('Live Fleet first paint fetches ONLY /api/agents?view=now&limit=300 and renders inline metadata without noisy labels', async () => {
  const restore = installFakeDOM();
  try {
    const sampleAgents = [
      {
        agent_id: 'agent-main',
        session_id: 'sess-main-1',
        lane: 'KV Compression',
        current_work: 'Benchmarking leaf page prefix compression',
        repo: 'tree-db/treedb',
        branch: 'feat/leaf-prefix',
        host: 'host111',
        model: 'gpt-5.4',
        status: 'working',
        watch_connected: true,
        last_tool: 'search_code',
        active_lease_count: 2,
        stale_lease_count: 1,
        token_total: 1500000,
        token_cache_hit_pct: 87.4,
        last_seen_at: Math.floor(Date.now() / 1000) - 30,
        resume_command: 'codex resume sess-main-1',
        work_summary: 'Reduced leaf size by 18%.',
        next_steps: ['Run full race suite'],
      },
      {
        agent_id: 'agent-child',
        session_id: 'sess-child-1',
        parent_agent_id: 'agent-main',
        subagent_role: 'reviewer',
        status: 'working',
        current_work: 'Auditing PR diff',
        last_seen_at: Math.floor(Date.now() / 1000) - 10,
      },
    ];

    const { ctx, calls } = createFakeCtx({
      onGet: async () => ({ agents: sampleAgents, summary: { active_total_count: 2 } }),
    });

    agentsView.mount(ctx);
    await agentsView.refresh(ctx);

    // First-paint API discipline: ONLY /api/agents?view=now&limit=300
    assert.deepEqual(calls.get, ['/api/agents?view=now&limit=300']);

    const cards = ctx.root.querySelectorAll('.agent-card');
    assert.equal(cards.length, 1, 'subagent must be nested, not a duplicate top-level card');

    const text = cards[0].textContent;
    assert.match(text, /KV Compression/);
    assert.match(text, /Benchmarking leaf page prefix compression/);
    assert.match(text, /agent-main/);
    assert.match(text, /feat\/leaf-prefix/);
    assert.match(text, /host111/);
    assert.match(text, /gpt-5\.4/);
    assert.match(text, /87% cache/);
    assert.match(text, /1\.5M/);
    assert.match(text, /2 leases/);
    assert.match(text, /Live/);
    assert.match(text, /Last: search_code/);
    assert.match(text, /1 active subagent/);

    // Noisy labels must NOT appear in inline card metadata
    const metaText = cards[0].querySelector('.agent-meta-strip').textContent;
    assert.doesNotMatch(metaText, /\b(Focus|Branch|Runtime|Presence)\b/);

    // Details toggle preserves expanded state across refresh
    const detailsBtn = cards[0].querySelector('.btn-details-toggle');
    assert.ok(detailsBtn, 'Details button should exist when expanded content is present');
    detailsBtn.click();
    assert.ok(ctx.root.querySelector('.agent-details-panel'), 'Details panel should open');

    await agentsView.refresh(ctx);
    const refreshedCard = ctx.root.querySelector('.agent-card');
    assert.ok(refreshedCard.querySelector('.agent-details-panel'), 'Expanded details must survive refresh');

    // Connect an agent drawer expands with watch_messages.py and SSE snippets
    const connectBtn = ctx.root.querySelector('.connect-drawer-toggle');
    assert.ok(connectBtn);
    connectBtn.click();
    const connectBody = ctx.root.querySelector('.connect-drawer-body');
    assert.ok(connectBody);
    assert.match(connectBody.textContent, /watch_messages\.py/);
    assert.match(connectBody.textContent, /\/api\/messages\/stream/);

    agentsView.unmount(ctx);
  } finally {
    restore();
  }
});

test('Quick Push sends exact POST /api/messages payload, pauses auto-refresh, and surfaces 400 secret errors', async () => {
  const restore = installFakeDOM();
  try {
    let failNext = false;
    const { ctx, calls } = createFakeCtx({
      onGet: async () => ({
        agents: [{
          agent_id: 'agent-target',
          repo: 'tree-db/treedb-repo-mcp',
          task_ref: '#469',
          status: 'working',
          last_seen_at: Math.floor(Date.now() / 1000),
        }],
      }),
      onPost: async (url, body) => {
        if (failNext) {
          const err = new Error('secret detected in message body');
          err.status = 400;
          throw err;
        }
        return {
          id: 'msg-99',
          delivery_mode: 'live_push',
          pushed_live_count: 1,
          to_agent_id: body.to_agent_id,
        };
      },
    });

    agentsView.mount(ctx);
    await agentsView.refresh(ctx);

    const msgBtn = ctx.root.querySelector('.btn-msg-toggle');
    assert.ok(msgBtn);
    msgBtn.click();

    const form = ctx.root.querySelector('form.quick-push-form');
    assert.ok(form, 'Inline Quick Push form should open');
    assert.equal(calls.pausedForms.length, 1, 'pauseAutoRefreshWhileEditing must be called');

    form.querySelector('[name="priority"]').value = 'high';
    form.querySelector('[name="subject"]').value = 'Rebase notice';
    form.querySelector('[name="body"]').value = 'PR #480 merged, please rebase.';
    form.dispatchEvent({ type: 'submit', preventDefault() {} });
    await new Promise((r) => setTimeout(r, 0));

    assert.equal(calls.post.length, 1);
    assert.equal(calls.post[0].url, '/api/messages');
    assert.deepEqual(calls.post[0].body, {
      from_agent_id: 'owner',
      to_agent_id: 'agent-target',
      priority: 'high',
      repo: 'tree-db/treedb-repo-mcp',
      task_ref: '#469',
      subject: 'Rebase notice',
      body: 'PR #480 merged, please rebase.',
    });
    assert.match(ctx.root.textContent, /Delivered to agent-target via live push \(msg-99\)/i);

    // Test 400 secret-scanner error surfacing inline
    failNext = true;
    const formAfter = ctx.root.querySelector('form.quick-push-form');
    formAfter.querySelector('[name="body"]').value = 'sk-secret-token-12345';
    formAfter.dispatchEvent({ type: 'submit', preventDefault() {} });
    await new Promise((r) => setTimeout(r, 0));

    assert.match(ctx.root.textContent, /secret detected in message body/);
    agentsView.unmount(ctx);
  } finally {
    restore();
  }
});

test('Inactive / Recent drawer fetches lazily on expand and renders inline Retry on 503', async () => {
  const restore = installFakeDOM();
  try {
    let inactiveFail = true;
    const { ctx, calls } = createFakeCtx({
      state: { window: '7d', repo: 'tree-db/treedb' },
      onGet: async (url) => {
        if (url.includes('state=inactive')) {
          if (inactiveFail) {
            const err = new Error('503 coordination store busy');
            err.status = 503;
            throw err;
          }
          return {
            agents: [{ agent_id: 'old-worker', status: 'inactive', repo: 'tree-db/treedb', last_seen_at: 1700000000 }],
          };
        }
        return { agents: [] };
      },
    });

    agentsView.mount(ctx);
    await agentsView.refresh(ctx);
    assert.equal(calls.get.some((u) => u.includes('state=inactive')), false, 'must NOT fetch inactive on first paint');

    const drawerBtn = ctx.root.querySelector('.inactive-drawer-toggle');
    assert.ok(drawerBtn);
    drawerBtn.click();
    await new Promise((r) => setTimeout(r, 0));

    assert.equal(calls.get.some((u) => u === '/api/agents?state=inactive&window=7d&limit=100&repo=tree-db%2Ftreedb'), true);
    assert.match(ctx.root.textContent, /503 coordination store busy/);

    const retryBtn = ctx.root.querySelector('.inactive-drawer-body .btn-retry');
    assert.ok(retryBtn, 'Retry button must be shown on inactive drawer error');
    inactiveFail = false;
    retryBtn.click();
    await new Promise((r) => setTimeout(r, 0));

    assert.match(ctx.root.textContent, /old-worker/);
    agentsView.unmount(ctx);
  } finally {
    restore();
  }
});

test('Completed Checkpoints separates With measurements toggle from Subsystem pills and renders structured pills + XSS safety', async () => {
  const restore = installFakeDOM();
  try {
    const turns = [
      {
        status: 'done',
        repo: 'snissn/JSONBench',
        agent_id: '<img src=x onerror=alert(1)>',
        task_ref: '#15',
        head_sha: 'abcdef1234567890abcdef1234567890abcdef12',
        created_at: Math.floor(Date.now() / 1000) - 120,
        files_touched: ['engine/kv/api.go'],
        work_summary: 'Ordered reads (~175.8 → ~151.1 ns/op). <script>evil()</script>',
      },
      {
        status: 'done',
        repo: 'tree-db/treedb',
        agent_id: 'kv-agent',
        task_ref: '#88',
        head_sha: '1234567890abcdef1234567890abcdef12345678',
        created_at: Math.floor(Date.now() / 1000) - 60,
        files_touched: ['engine/kv/api.go'],
        work_summary: 'Refactored KV API iterator cleanup.',
      },
    ];

    const { ctx, calls } = createFakeCtx({
      state: { subview: 'checkpoints', window: '24h' },
      onGet: async (url) => {
        if (url.startsWith('/api/turns')) return { turns };
        return { agents: [] };
      },
    });

    agentsView.mount(ctx);
    await agentsView.refresh(ctx);

    assert.deepEqual(calls.get, ['/api/turns?status=done&limit=101&window=24h']);

    // Separate controls: With measurements toggle is NOT inside .subsystem-filter-group
    const measToggle = ctx.root.querySelector('.measurements-toggle-btn');
    const subGroup = ctx.root.querySelector('.subsystem-filter-group');
    assert.ok(measToggle, 'With measurements toggle must exist');
    assert.ok(subGroup, 'Subsystem filter group must exist');
    assert.doesNotMatch(subGroup.textContent, /With measurements/i, 'With measurements must NEVER be mixed into Subsystem pills');

    // Structured measurement pill rendered
    const pills = ctx.root.querySelectorAll('.measurement-pill');
    assert.equal(pills.length, 1);
    assert.match(pills[0].textContent, /~175\.8 → ~151\.1 ns\/op/);

    // Canonical repo alias grouped as tree-db/JSONBench and clickable to scope
    const groupHeaders = ctx.root.querySelectorAll('.checkpoint-project-btn');
    assert.ok(groupHeaders.some((b) => b.textContent.includes('tree-db/JSONBench')));
    groupHeaders.find((b) => b.textContent.includes('tree-db/JSONBench')).click();
    assert.deepEqual(calls.navigations.at(-1), {
      view: 'agents',
      opts: { subview: 'checkpoints', repo: 'tree-db/JSONBench' },
    });

    // Toggle With measurements -> filters down to 1 checkpoint
    measToggle.click();
    assert.equal(ctx.root.querySelectorAll('.checkpoint-card').length, 1);

    // XSS check: no <script> or <img> elements created from untrusted data
    assert.equal(ctx.root.querySelectorAll('script').length, 0);
    assert.equal(ctx.root.querySelectorAll('img').length, 0);

    // Pure filter helper check
    const filtered = filterCheckpoints(
      [
        { subsystem: 'KV', measurements: ['a -> b ms'], project: 'tree-db/treedb', title: 't', report: 'r', turn: {} },
        { subsystem: 'Documents', measurements: [], project: 'tree-db/treedb', title: 't2', report: 'r2', turn: {} },
      ],
      { withMeasurements: true, subsystem: 'all', search: '' },
    );
    assert.equal(filtered.length, 1);

    agentsView.unmount(ctx);
  } finally {
    restore();
  }
});

test('buildAgentTree preserves 3-level subagent chains (A -> B -> C), protects against cycles, and Live Fleet search matches grandchildren', async () => {
  const a = { agent_id: 'root-a', session_id: 's-a', status: 'working', current_work: 'Coordinating' };
  const b = { agent_id: 'mid-b', session_id: 's-b', parent_agent_id: 'root-a', subagent_role: 'lead', status: 'working', current_work: 'Delegating' };
  const c = { agent_id: 'leaf-c', session_id: 's-c', parent_agent_id: 'mid-b', subagent_role: 'verifier', status: 'working', current_work: 'Running race-detector-xyz' };

  const tree = buildAgentTree([a, b, c]);
  assert.equal(tree.length, 1, 'A -> B -> C must produce a single root A');
  assert.equal(tree[0].agent.agent_id, 'root-a');
  assert.equal(tree[0].children.length, 2, 'Both B and C must be preserved under root A');
  assert.equal(tree[0].children[0].agent_id, 'mid-b');
  assert.equal(tree[0].children[0]._depth, 1);
  assert.equal(tree[0].children[0]._parentId, 'root-a');
  assert.equal(tree[0].children[1].agent_id, 'leaf-c');
  assert.equal(tree[0].children[1]._depth, 2);
  assert.equal(tree[0].children[1]._parentId, 'mid-b');

  // Cycle protection: X -> Y -> X must not hang or drop agents
  const x = { agent_id: 'cyc-x', parent_agent_id: 'cyc-y', status: 'working' };
  const y = { agent_id: 'cyc-y', parent_agent_id: 'cyc-x', status: 'working' };
  const cycTree = buildAgentTree([x, y]);
  const allIds = cycTree.flatMap((n) => [n.agent.agent_id, ...n.children.map((ch) => ch.agent_id)]);
  assert.equal(allIds.includes('cyc-x'), true);
  assert.equal(allIds.includes('cyc-y'), true);

  // Live Fleet search for grandchild C matches root A card
  const restore = installFakeDOM();
  try {
    const { ctx } = createFakeCtx({
      onGet: async () => ({ agents: [a, b, c] }),
    });
    agentsView.mount(ctx);
    await agentsView.refresh(ctx);
    ctx.state.search = 'race-detector-xyz';
    agentsView.onSearch(ctx);
    const cards = ctx.root.querySelectorAll('.agent-card');
    assert.equal(cards.length, 1, 'Searching for grandchild C must keep root A visible');
    assert.match(cards[0].textContent, /root-a/);
    assert.match(cards[0].textContent, /2 active subagents/);
    agentsView.unmount(ctx);
  } finally {
    restore();
  }
});

test('Quick Push surfaces inbox queued delivery and truncated warning note when res.truncated is true', async () => {
  const restore = installFakeDOM();
  try {
    const { ctx } = createFakeCtx({
      onGet: async () => ({
        agents: [{ agent_id: 'agent-queued', repo: 'tree-db/treedb', status: 'idle', last_seen_at: 1700000000 }],
      }),
      onPost: async () => ({
        id: 'msg-trunc-1',
        delivery_mode: 'inbox',
        pushed_live_count: 0,
        truncated: true,
      }),
    });

    agentsView.mount(ctx);
    await agentsView.refresh(ctx);
    ctx.root.querySelector('.btn-msg-toggle').click();
    const form = ctx.root.querySelector('form.quick-push-form');
    form.querySelector('[name="body"]').value = 'x'.repeat(200);
    form.dispatchEvent({ type: 'submit', preventDefault() {} });
    await new Promise((r) => setTimeout(r, 0));

    assert.match(ctx.root.textContent, /Delivered to agent-queued via inbox queued \(msg-trunc-1\)/i);
    assert.match(ctx.root.textContent, /truncated/i);
    agentsView.unmount(ctx);
  } finally {
    restore();
  }
});

test('unmount aborts inactive fetch and mount-generation guards prevent unmounted async callbacks from overwriting viewRoot', async () => {
  const restore = installFakeDOM();
  try {
    let resolveInactive;
    let inactiveSignal = null;
    let resolvePost;
    let resolveCheckpoints;

    const { ctx } = createFakeCtx({
      onGet: async (url, opts) => {
        if (url.includes('state=inactive')) {
          inactiveSignal = opts?.signal || null;
          return new Promise((r) => { resolveInactive = r; });
        }
        if (url.startsWith('/api/turns')) {
          return new Promise((r) => { resolveCheckpoints = r; });
        }
        return { agents: [{ agent_id: 'a-live', status: 'working', last_seen_at: 1700000000 }] };
      },
      onPost: async () => new Promise((r) => { resolvePost = r; }),
    });

    // 1) In-flight inactive drawer fetch + Quick Push POST
    agentsView.mount(ctx);
    await agentsView.refresh(ctx);
    ctx.root.querySelector('.inactive-drawer-toggle').click();
    ctx.root.querySelector('.btn-msg-toggle').click();
    const form = ctx.root.querySelector('form.quick-push-form');
    form.querySelector('[name="body"]').value = 'hello while unmounting';
    form.dispatchEvent({ type: 'submit', preventDefault() {} });

    // Unmount and simulate another view taking over ctx.root
    agentsView.unmount(ctx);
    assert.ok(inactiveSignal, 'inactive fetch must pass an AbortSignal');
    assert.equal(inactiveSignal.aborted, true, 'unmount must abort in-flight inactive fetch');
    ctx.root.replaceChildren(ctx.ui.el('div', { class: 'other-view' }, 'Compute View'));

    // Resolve stale in-flight promises
    resolveInactive({ agents: [{ agent_id: 'stale-inactive' }] });
    resolvePost({ id: 'msg-stale', delivery_mode: 'live_push', pushed_live_count: 1 });
    await new Promise((r) => setTimeout(r, 0));

    assert.ok(ctx.root.querySelector('.other-view'), 'stale inactive/post callbacks must NOT overwrite another view');
    assert.equal(ctx.root.querySelector('.agents-view'), null);

    // 2) In-flight Completed Checkpoints fetch
    ctx.state.subview = 'checkpoints';
    agentsView.mount(ctx);
    const cpPromise = agentsView.refresh(ctx);
    agentsView.unmount(ctx);
    ctx.root.replaceChildren(ctx.ui.el('div', { class: 'other-view' }, 'Repos View'));
    resolveCheckpoints({ turns: [{ status: 'done', repo: 'tree-db/treedb', work_summary: 'done' }] });
    await cpPromise;

    assert.ok(ctx.root.querySelector('.other-view'), 'stale checkpoints callback must NOT overwrite another view');
    assert.equal(ctx.root.querySelector('.agents-view'), null);
  } finally {
    restore();
  }
});

test('re-rendering or unmounting a focused composer cleanly decrements editPauseDepth without leaking', async () => {
  const restore = installFakeDOM();
  try {
    let editPauseDepth = 0;
    const pauseAutoRefreshWhileEditing = (formEl) => {
      const onFocusIn = () => { editPauseDepth++; };
      const onFocusOut = () => { editPauseDepth = Math.max(0, editPauseDepth - 1); };
      formEl.addEventListener('focusin', onFocusIn);
      formEl.addEventListener('focusout', onFocusOut);
      return () => {
        formEl.removeEventListener('focusin', onFocusIn);
        formEl.removeEventListener('focusout', onFocusOut);
      };
    };

    const { ctx } = createFakeCtx({
      pauseAutoRefreshWhileEditing,
      onGet: async () => ({
        agents: [{ agent_id: 'agent-focus', status: 'working', last_seen_at: 1700000000 }],
      }),
    });

    agentsView.mount(ctx);
    await agentsView.refresh(ctx);

    ctx.root.querySelector('.btn-msg-toggle').click();
    const bodyArea = ctx.root.querySelector('form.quick-push-form [name="body"]');
    assert.ok(bodyArea);
    bodyArea.focus();
    assert.equal(editPauseDepth, 1, 'focusing inside composer increments editPauseDepth');

    // Re-render while focused
    agentsView.onSearch(ctx);
    assert.equal(editPauseDepth, 0, 're-rendering focused composer must cleanly decrement editPauseDepth');

    // Focus again and unmount
    const bodyArea2 = ctx.root.querySelector('form.quick-push-form [name="body"]');
    bodyArea2.focus();
    assert.equal(editPauseDepth, 1);
    agentsView.unmount(ctx);
    assert.equal(editPauseDepth, 0, 'unmounting focused composer must cleanly decrement editPauseDepth');
  } finally {
    restore();
  }
});

test('buildAgentTree sorts roots by operational urgency (blocked/stale -> working -> waiting -> idle)', () => {
  const roots = buildAgentTree([
    { agent_id: 'idle-1', status: 'idle' },
    { agent_id: 'wait-1', status: 'waiting' },
    { agent_id: 'work-1', status: 'working' },
    { agent_id: 'stale-1', status: 'working', stale_lease_count: 1 },
    { agent_id: 'failed-1', status: 'failed', activity_state: 'blocked' },
  ]);
  const ids = roots.map((r) => r.agent.agent_id);
  assert.deepEqual(ids.slice(0, 2).sort(), ['failed-1', 'stale-1']);
  assert.deepEqual(ids.slice(2), ['work-1', 'wait-1', 'idle-1']);
});

test("first-run onboarding checklist requires loaded overview, zero history, and syncs registry config", async () => {
  const restore = installFakeDOM();
  try {
    const run = async (overview) => {
      const { ctx } = createFakeCtx({
        onGet: async () => ({ agents: [], summary: {} }),
      });
      ctx.state.overview = overview;
      agentsView.mount(ctx);
      await agentsView.refresh(ctx);
      const text = ctx.root.textContent || "";
      agentsView.unmount(ctx);
      return text;
    };

    const freshText = await run({
      repo_count: 1,
      agents: { active_total_count: 0, inactive_count: 0 },
      activity: { turns_window: 0, sessions_count: 0, queries_window: 0 },
    });
    assert.match(freshText, /Getting started with TreeDB/);
    assert.match(freshText, /sync --config ~\/\.config\/treedb-mcp\/repos\.toml/);

    const histText = await run({
      repo_count: 1,
      agents: { active_total_count: 0, inactive_count: 3 },
      activity: { turns_window: 0, sessions_count: 0, queries_window: 0 },
    });
    assert.doesNotMatch(histText, /Getting started with TreeDB/);

    const queryText = await run({
      repo_count: 1,
      agents: { active_total_count: 0, inactive_count: 0 },
      activity: { turns_window: 0, sessions_count: 0, queries_window: 12 },
    });
    assert.doesNotMatch(queryText, /Getting started with TreeDB/);

    const unloadedText = await run(null);
    assert.doesNotMatch(unloadedText, /Getting started with TreeDB/);
  } finally {
    restore();
  }
});
