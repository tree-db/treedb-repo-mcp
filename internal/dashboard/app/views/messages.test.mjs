import test from 'node:test';
import assert from 'node:assert/strict';

import * as components from '../components.js';
import { ApiError } from '../api.js';

// Minimal zero-dependency DOM shim for Node unit tests of view modules.
class FakeNode {
  constructor(nodeType) {
    this.nodeType = nodeType;
    this.parentNode = null;
    this.childNodes = [];
  }
  get isConnected() {
    let cur = this;
    while (cur) {
      if (cur === globalThis.document?.body || cur === globalThis.document?.documentElement) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  appendChild(child) {
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }
  removeChild(child) {
    const idx = this.childNodes.indexOf(child);
    if (idx >= 0) {
      this.childNodes.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }
  remove() {
    if (this.parentNode) this.parentNode.removeChild(this);
  }
  replaceChildren(...nodes) {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    for (const n of nodes) {
      if (typeof n === 'string') this.appendChild(new FakeText(n));
      else if (n) this.appendChild(n);
    }
  }
  get textContent() {
    return this.childNodes.map((c) => c.textContent).join('');
  }
  set textContent(v) {
    this.replaceChildren(new FakeText(String(v ?? '')));
  }
}

class FakeText extends FakeNode {
  constructor(data) {
    super(3);
    this._data = String(data ?? '');
  }
  get textContent() { return this._data; }
  set textContent(v) { this._data = String(v ?? ''); }
}

class FakeEvent {
  constructor(type, opts = {}) {
    this.type = type;
    this.bubbles = Boolean(opts.bubbles);
    this.defaultPrevented = false;
    this.target = null;
    this.currentTarget = null;
  }
  preventDefault() { this.defaultPrevented = true; }
}

class FakeElement extends FakeNode {
  constructor(tagName) {
    super(1);
    this.tagName = String(tagName).toUpperCase();
    this.attributes = new Map();
    this.dataset = {};
    this._listeners = new Map();
    this.style = {};
    this.value = '';
    this.checked = false;
    this.disabled = false;
    this.hidden = false;
    this.open = false;
    this.title = '';
  }
  get id() { return this.attributes.get('id') || ''; }
  set id(v) { this.attributes.set('id', String(v)); }
  get name() { return this.attributes.get('name') || ''; }
  set name(v) { this.attributes.set('name', String(v)); }
  get className() { return this.attributes.get('class') || ''; }
  set className(v) { this.attributes.set('class', String(v)); }
  get classList() {
    const self = this;
    const list = () => self.className.split(/\s+/).filter(Boolean);
    return {
      contains: (c) => list().includes(c),
      add: (...cs) => {
        const s = new Set(list());
        for (const c of cs) s.add(c);
        self.className = [...s].join(' ');
      },
      remove: (...cs) => {
        const s = new Set(list());
        for (const c of cs) s.delete(c);
        self.className = [...s].join(' ');
      },
      toggle: (c, force) => {
        const has = list().includes(c);
        const want = force === undefined ? !has : Boolean(force);
        if (want) self.classList.add(c);
        else self.classList.remove(c);
        return want;
      },
    };
  }
  setAttribute(k, v) {
    const key = String(k);
    const val = String(v);
    this.attributes.set(key, val);
    if (key === 'value') this.value = val;
    if (key === 'title') this.title = val;
    if (key === 'disabled') this.disabled = true;
    if (key === 'hidden') this.hidden = true;
    if (key === 'checked') this.checked = true;
    if (key === 'open') this.open = true;
    if (key.startsWith('data-')) {
      const camel = key.slice(5).replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
      this.dataset[camel] = val;
    }
  }
  getAttribute(k) {
    if (k === 'class') return this.className || null;
    return this.attributes.has(k) ? this.attributes.get(k) : null;
  }
  removeAttribute(k) {
    this.attributes.delete(k);
    if (k === 'disabled') this.disabled = false;
    if (k === 'hidden') this.hidden = false;
    if (k === 'open') this.open = false;
  }
  hasAttribute(k) { return this.attributes.has(k); }
  addEventListener(type, fn) {
    const key = String(type).toLowerCase();
    if (!this._listeners.has(key)) this._listeners.set(key, []);
    this._listeners.get(key).push(fn);
  }
  removeEventListener(type, fn) {
    const key = String(type).toLowerCase();
    const arr = this._listeners.get(key);
    if (!arr) return;
    const idx = arr.indexOf(fn);
    if (idx >= 0) arr.splice(idx, 1);
  }
  dispatchEvent(ev) {
    if (!ev.target) ev.target = this;
    let cur = this;
    while (cur) {
      if (cur._listeners) {
        const arr = cur._listeners.get(ev.type.toLowerCase());
        if (arr) {
          ev.currentTarget = cur;
          for (const fn of [...arr]) fn(ev);
        }
      }
      if (!ev.bubbles) break;
      cur = cur.parentNode;
    }
    return !ev.defaultPrevented;
  }
  click() {
    this.dispatchEvent(new FakeEvent('click', { bubbles: true }));
  }
  focus() {
    globalThis.document.activeElement = this;
    this.dispatchEvent(new FakeEvent('focusin', { bubbles: true }));
  }
  blur() {
    if (globalThis.document.activeElement === this) globalThis.document.activeElement = null;
    this.dispatchEvent(new FakeEvent('focusout', { bubbles: true }));
  }
  matches(selector) {
    return selector.split(',').some((part) => matchSimple(this, part.trim()));
  }
  closest(selector) {
    let cur = this;
    while (cur && cur.nodeType === 1) {
      if (cur.matches(selector)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
  querySelectorAll(selector) {
    const out = [];
    const walk = (node) => {
      for (const c of node.childNodes) {
        if (c.nodeType === 1) {
          if (c.matches(selector)) out.push(c);
          walk(c);
        }
      }
    };
    walk(this);
    return out;
  }
  querySelector(selector) {
    return this.querySelectorAll(selector)[0] || null;
  }
  get children() {
    return this.childNodes.filter((c) => c.nodeType === 1);
  }
}

function matchSimple(el, sel) {
  if (!sel) return false;
  // Support descendant combinator "a b"
  const parts = sel.split(/\s+/).filter(Boolean);
  if (parts.length > 1) {
    if (!matchSimple(el, parts[parts.length - 1])) return false;
    let cur = el.parentNode;
    for (let i = parts.length - 2; i >= 0; i--) {
      let found = false;
      while (cur && cur.nodeType === 1) {
        if (matchSimple(cur, parts[i])) {
          found = true;
          cur = cur.parentNode;
          break;
        }
        cur = cur.parentNode;
      }
      if (!found) return false;
    }
    return true;
  }
  let rest = sel;
  const tagMatch = /^[a-zA-Z][a-zA-Z0-9-]*/.exec(rest);
  if (tagMatch) {
    if (el.tagName !== tagMatch[0].toUpperCase()) return false;
    rest = rest.slice(tagMatch[0].length);
  }
  const tokenRe = /(#[^.#[\]]+|\.[^.#[\]]+|\[[^\]]+\])/g;
  let m;
  let consumed = 0;
  while ((m = tokenRe.exec(rest)) !== null) {
    consumed += m[0].length;
    const tok = m[0];
    if (tok.startsWith('#')) {
      if (el.id !== tok.slice(1)) return false;
    } else if (tok.startsWith('.')) {
      if (!el.classList.contains(tok.slice(1))) return false;
    } else if (tok.startsWith('[')) {
      const inner = tok.slice(1, -1);
      const eq = inner.indexOf('=');
      if (eq < 0) {
        if (!el.hasAttribute(inner)) return false;
      } else {
        const k = inner.slice(0, eq).trim();
        const v = inner.slice(eq + 1).trim().replace(/^["']|["']$/g, '');
        if (el.getAttribute(k) !== v) return false;
      }
    }
  }
  return consumed === rest.length;
}

function installFakeDOM() {
  const docEl = new FakeElement('html');
  const body = new FakeElement('body');
  docEl.appendChild(body);
  globalThis.Node = FakeNode;
  globalThis.Event = FakeEvent;
  globalThis.document = {
    documentElement: docEl,
    body,
    activeElement: null,
    createElement: (tag) => new FakeElement(tag),
    createTextNode: (text) => new FakeText(text),
    getElementById: (id) => body.querySelector(`#${id}`),
  };
  return body;
}

function makeAgent(id, { push = true, repo = 'tree-db/treedb-repo-mcp', activeRepo = '' } = {}) {
  return {
    agent_id: id,
    repo,
    active_repo: activeRepo || repo,
    push_connected: push,
    watch_connected: push,
    is_active: true,
    status: 'working',
  };
}

function makeMessage(id, overrides = {}) {
  return {
    id,
    from_agent_id: 'agent-alpha',
    to_agent_id: 'agent-beta',
    broadcast: false,
    priority: 'normal',
    subject: `Subject ${id}`,
    body: `Body content for ${id}`,
    repo: 'tree-db/treedb-repo-mcp',
    task_ref: '#471',
    thread_id: '',
    created_at: Math.floor(Date.now() / 1000) - 60,
    created_at_iso: new Date(Date.now() - 60000).toISOString(),
    delivery_mode: 'live_push',
    pushed_live_count: 1,
    delivered_count: 1,
    ack_count: 0,
    ...overrides,
  };
}

function createHarness({
  state = {},
  messages = [],
  agents = [],
  batchImpl = null,
  postImpl = null,
} = {}) {
  const body = installFakeDOM();
  const root = document.createElement('div');
  body.appendChild(root);

  const batchCalls = [];
  const postCalls = [];
  const searchSummaries = [];
  const toasts = [];
  let pauseCalls = 0;
  let unpauseCalls = 0;
  let overviewRefreshes = 0;

  const fullState = {
    view: 'messages',
    subview: '',
    repo: '',
    window: '24h',
    search: '',
    anchor: '',
    params: {},
    mode: 'multi-repo',
    ...state,
  };

  const ctx = {
    root,
    state: fullState,
    api: {
      batch: async (reqs) => {
        batchCalls.push(reqs);
        if (batchImpl) return batchImpl(reqs);
        return {
          elapsed_ms: 4,
          count: reqs.length,
          results: {
            messages: { status: 200, body: { messages, summary: {} } },
            agents: { status: 200, body: { agents, summary: {} } },
          },
        };
      },
      post: async (path, payload) => {
        postCalls.push({ path, payload });
        if (postImpl) return postImpl(path, payload);
        if (path === '/api/messages') {
          return makeMessage('msg-new', {
            from_agent_id: payload.from_agent_id,
            to_agent_id: payload.to_agent_id,
            priority: payload.priority,
            subject: payload.subject || '',
            body: payload.body,
            delivery_mode: 'live_push',
            pushed_live_count: 1,
          });
        }
        if (path === '/api/messages/ack') {
          return { acked_ids: [payload.message_id] };
        }
        return { ok: true };
      },
      get: async () => ({}),
      del: async () => ({}),
    },
    ui: {
      ...components,
      emitToast: (msg, tone) => toasts.push({ msg, tone }),
      setSearchSummary: (shown, total, unit) => searchSummaries.push({ shown, total, unit }),
      refreshOverview: async () => { overviewRefreshes++; },
      pauseAutoRefreshWhileEditing: (formEl) => {
        assert.ok(formEl, 'pauseAutoRefreshWhileEditing must receive formEl');
        pauseCalls++;
        return () => { unpauseCalls++; };
      },
      navigate: () => {},
      setSubview: () => {},
    },
  };

  return {
    root,
    ctx,
    batchCalls,
    postCalls,
    searchSummaries,
    toasts,
    getPauseStats: () => ({ pauseCalls, unpauseCalls }),
    getOverviewRefreshes: () => overviewRefreshes,
  };
}

import messagesView, { buildMessagesPath } from './messages.js';

test('module metadata and buildMessagesPath query contract (including omitting window=all)', () => {
  assert.equal(messagesView.id, 'messages');
  assert.equal(messagesView.title, 'Messages');
  assert.equal(typeof messagesView.mount, 'function');
  assert.equal(typeof messagesView.refresh, 'function');
  assert.equal(typeof messagesView.unmount, 'function');

  const p1 = buildMessagesPath({
    state: { repo: 'tree-db/treedb', window: '24h', search: 'urgent fix' },
  }, {
    priority: 'urgent',
    agent: 'codex-185',
    threadId: 'thr-9',
    includeExpired: true,
  });
  const u1 = new URL(p1, 'http://localhost');
  assert.equal(u1.pathname, '/api/messages');
  assert.equal(u1.searchParams.get('limit'), '100');
  assert.equal(u1.searchParams.get('repo'), 'tree-db/treedb');
  assert.equal(u1.searchParams.get('window'), '24h');
  assert.equal(u1.searchParams.get('priority'), 'urgent');
  assert.equal(u1.searchParams.get('agent_id'), 'codex-185');
  assert.equal(u1.searchParams.get('thread_id'), 'thr-9');
  assert.equal(u1.searchParams.get('q'), 'urgent fix');
  assert.equal(u1.searchParams.get('include_expired'), 'true');

  // Must omit window when window === 'all'
  const p2 = buildMessagesPath({
    state: { repo: '', window: 'all', search: '' },
  }, {
    priority: 'all',
    agent: '',
    threadId: '',
    includeExpired: false,
  });
  const u2 = new URL(p2, 'http://localhost');
  assert.equal(u2.searchParams.get('limit'), '100');
  assert.equal(u2.searchParams.has('window'), false);
  assert.equal(u2.searchParams.has('priority'), false);
  assert.equal(u2.searchParams.has('include_expired'), false);
});

test('quick target selection (* broadcast + max 8 live rail + +N more) updates To, fills Repo if empty, focuses Body', async () => {
  const agents = [];
  for (let i = 1; i <= 11; i++) {
    agents.push(makeAgent(`live-${String(i).padStart(2, '0')}`, { push: true, repo: `org/repo-${i}` }));
  }
  agents.push(makeAgent('offline-1', { push: false, repo: 'org/offline' }));

  const h = createHarness({ agents, messages: [makeMessage('m1')] });
  messagesView.mount(h.ctx);
  assert.ok(h.root.querySelector('.skeleton-stack'), 'initial mount shows skeleton placeholder');
  await messagesView.refresh(h.ctx);

  // Verify single batch call with messages + agents?view=now&limit=300
  assert.equal(h.batchCalls.length, 1);
  assert.deepEqual(h.batchCalls[0].map((r) => r.id), ['messages', 'agents']);
  assert.equal(h.batchCalls[0][1].path, '/api/agents?view=now&limit=300');

  // Rail has * Broadcast + at most 8 live agents (total 9 primary buttons) + "+N more" trigger
  const railBtns = h.root.querySelectorAll('.msg-rail-btn');
  assert.equal(railBtns.length, 9, 'expected * Broadcast + 8 live agents in primary rail');
  assert.equal(railBtns[0].dataset.target, '*');

  const moreBtn = h.root.querySelector('.msg-more-trigger');
  assert.ok(moreBtn, 'expected +N more control for remaining agents');
  assert.match(moreBtn.textContent, /\+4 more/);

  const toInput = h.root.querySelector('#msgTo');
  const repoInput = h.root.querySelector('#msgRepo');
  const bodyInput = h.root.querySelector('#msgBody');

  // Click * Broadcast
  railBtns[0].click();
  assert.equal(toInput.value, '*');
  assert.equal(document.activeElement, bodyInput);

  // Click live-01 when Repo is empty -> sets To and fills Repo
  railBtns[1].click();
  assert.equal(toInput.value, 'live-01');
  assert.equal(repoInput.value, 'org/repo-1');
  assert.equal(document.activeElement, bodyInput);

  // Click live-02 when Repo was auto-filled -> updates Repo to live-02's repo
  railBtns[2].click();
  assert.equal(toInput.value, 'live-02');
  assert.equal(repoInput.value, 'org/repo-2');

  // Click * Broadcast when Repo was auto-filled -> clears Repo
  railBtns[0].click();
  assert.equal(toInput.value, '*');
  assert.equal(repoInput.value, '');

  // Manual edit to Repo is preserved when switching recipient pills
  repoInput.value = 'custom/manual-repo';
  repoInput.dispatchEvent(new Event('input', { bubbles: true }));
  railBtns[1].click();
  assert.equal(toInput.value, 'live-01');
  assert.equal(repoInput.value, 'custom/manual-repo');

  // Select an overflow agent from "+4 more" after clearing Repo -> auto-fills again
  const overflowItems = h.root.querySelectorAll('.msg-more-item');
  assert.equal(overflowItems.length, 4);
  repoInput.value = '';
  overflowItems[0].click();
  assert.equal(toInput.value, 'live-09');
  assert.equal(repoInput.value, 'org/repo-9');

  // Recipient rail must live outside <form id="messageComposer"> so rebuilding it cannot leak editPauseDepth
  const formEl = h.root.querySelector('#messageComposer');
  const railEl = h.root.querySelector('.msg-recipient-rail');
  assert.ok(formEl && railEl);
  assert.equal(railEl.closest('form'), null, 'recipient rail must be outside <form>');

  messagesView.unmount(h.ctx);
  assert.deepEqual(h.getPauseStats(), { pauseCalls: 1, unpauseCalls: 1 });
});

test('strict POST /api/messages payload omits empty optional strings and preserves draft on 400 error', async () => {
  let shouldFail = true;
  const h = createHarness({
    messages: [makeMessage('m1')],
    agents: [makeAgent('worker-1')],
    postImpl: async (path, payload) => {
      if (path === '/api/messages' && shouldFail) {
        throw new ApiError(400, 'secret detected: ghp_token_redacted');
      }
      return makeMessage('m-sent', { ...payload, delivery_mode: 'live_push', pushed_live_count: 1 });
    },
  });

  messagesView.mount(h.ctx);
  await messagesView.refresh(h.ctx);

  const form = h.root.querySelector('#messageComposer');
  const toInput = h.root.querySelector('#msgTo');
  const priSelect = h.root.querySelector('#msgPriority');
  const subjInput = h.root.querySelector('#msgSubject');
  const bodyInput = h.root.querySelector('#msgBody');
  const statusEl = h.root.querySelector('#msgComposeStatus');

  toInput.value = 'worker-1';
  priSelect.value = 'urgent';
  subjInput.value = '';
  bodyInput.value = 'contains ghp_secret';

  // Submit -> 400 secret-scanner error must display inline and preserve draft
  form.dispatchEvent(new Event('submit', { bubbles: true }));
  await new Promise((r) => setTimeout(r, 10));

  assert.equal(h.postCalls.length, 1);
  assert.equal(h.postCalls[0].path, '/api/messages');
  assert.deepEqual(h.postCalls[0].payload, {
    from_agent_id: 'owner',
    to_agent_id: 'worker-1',
    priority: 'urgent',
    body: 'contains ghp_secret',
  });
  assert.match(statusEl.textContent, /secret detected: ghp_token_redacted/);
  assert.equal(toInput.value, 'worker-1');
  assert.equal(bodyInput.value, 'contains ghp_secret', 'draft body must NOT be cleared on error');

  // Fix body and re-submit -> 200 clears subject & body and refreshes feed
  shouldFail = false;
  subjInput.value = 'Deploy ready';
  bodyInput.value = 'All green';
  form.dispatchEvent(new Event('submit', { bubbles: true }));
  await new Promise((r) => setTimeout(r, 10));

  assert.equal(h.postCalls.length, 2);
  assert.deepEqual(h.postCalls[1].payload, {
    from_agent_id: 'owner',
    to_agent_id: 'worker-1',
    priority: 'urgent',
    subject: 'Deploy ready',
    body: 'All green',
  });
  assert.equal(subjInput.value, '');
  assert.equal(bodyInput.value, '');
  assert.ok(h.getOverviewRefreshes() >= 1);
});

test('draft preservation across background refresh and inline error banner on refresh failure', async () => {
  let failRefresh = false;
  const h = createHarness({
    messages: [makeMessage('m1', { subject: 'Initial msg' })],
    agents: [makeAgent('worker-1')],
    batchImpl: async (reqs) => {
      if (failRefresh) {
        return {
          elapsed_ms: 5,
          count: reqs.length,
          results: {
            messages: { status: 503, body: { error: 'backend timeout' } },
            agents: { status: 200, body: { agents: [makeAgent('worker-1')] } },
          },
        };
      }
      return {
        elapsed_ms: 5,
        count: reqs.length,
        results: {
          messages: { status: 200, body: { messages: [makeMessage('m1', { subject: 'Initial msg' })] } },
          agents: { status: 200, body: { agents: [makeAgent('worker-1')] } },
        },
      };
    },
  });

  messagesView.mount(h.ctx);
  await messagesView.refresh(h.ctx);

  const toInput = h.root.querySelector('#msgTo');
  const subjInput = h.root.querySelector('#msgSubject');
  const bodyInput = h.root.querySelector('#msgBody');
  toInput.value = 'worker-1';
  subjInput.value = 'WIP draft';
  bodyInput.value = 'Do not overwrite me';

  // Refresh succeeds -> draft intact
  await messagesView.refresh(h.ctx);
  assert.equal(toInput.value, 'worker-1');
  assert.equal(subjInput.value, 'WIP draft');
  assert.equal(bodyInput.value, 'Do not overwrite me');

  // Refresh fails -> last good feed preserved + inline error banner with Retry
  failRefresh = true;
  await messagesView.refresh(h.ctx);
  assert.match(h.root.querySelector('#messagesFeed').textContent, /Initial msg/);
  const errBanner = h.root.querySelector('.msg-inline-error');
  assert.ok(errBanner, 'expected inline error banner on refresh failure');
  assert.match(errBanner.textContent, /backend timeout/);
  const retryBtn = errBanner.querySelector('button');
  assert.ok(retryBtn);

  // Click Retry -> recovers and hides banner
  failRefresh = false;
  retryBtn.click();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(h.root.querySelector('.msg-inline-error'), null);
  assert.equal(bodyInput.value, 'Do not overwrite me');
});

test('Reply pre-fill (no double Re:), Ack POST contract (direct & broadcast), and Thread filter + clear', async () => {
  const m1 = makeMessage('m-direct', {
    from_agent_id: 'worker-a',
    to_agent_id: 'worker-b',
    subject: 'Build broken',
    thread_id: '',
    repo: 'tree-db/treedb',
    task_ref: '#99',
  });
  const m2 = makeMessage('m-bcast', {
    from_agent_id: 'coord-1',
    to_agent_id: '*',
    broadcast: true,
    subject: 'Re: Freeze',
    thread_id: 'thr-freeze',
    delivery_mode: 'queued',
    pushed_live_count: 0,
    delivered_count: 0,
  });

  const h = createHarness({ messages: [m1, m2] });
  messagesView.mount(h.ctx);
  await messagesView.refresh(h.ctx);

  const replyBtns = h.root.querySelectorAll('.msg-reply-btn');
  const ackBtns = h.root.querySelectorAll('.msg-ack-btn');
  const threadBtns = h.root.querySelectorAll('.msg-thread-btn');
  assert.equal(replyBtns.length, 2);

  // Reply to m1 -> To=worker-a, Thread=m-direct (fallback to id), Subject="Re: Build broken"
  replyBtns[0].click();
  assert.equal(h.root.querySelector('#msgTo').value, 'worker-a');
  assert.equal(h.root.querySelector('#msgThreadId').value, 'm-direct');
  assert.equal(h.root.querySelector('#msgSubject').value, 'Re: Build broken');
  assert.equal(h.root.querySelector('#msgRepo').value, 'tree-db/treedb');
  assert.equal(h.root.querySelector('#msgTaskRef').value, '#99');
  assert.equal(document.activeElement, h.root.querySelector('#msgBody'));

  // Reply to m2 -> Subject already starts with "Re:", must NOT become "Re: Re: Freeze"
  replyBtns[1].click();
  assert.equal(h.root.querySelector('#msgTo').value, 'coord-1');
  assert.equal(h.root.querySelector('#msgThreadId').value, 'thr-freeze');
  assert.equal(h.root.querySelector('#msgSubject').value, 'Re: Freeze');

  // Ack direct message -> agent_id = msg.to_agent_id
  ackBtns[0].click();
  await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual(h.postCalls[0], {
    path: '/api/messages/ack',
    payload: { agent_id: 'worker-b', message_id: 'm-direct' },
  });

  // Ack broadcast message -> agent_id = 'owner'
  ackBtns[1].click();
  await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual(h.postCalls[1], {
    path: '/api/messages/ack',
    payload: { agent_id: 'owner', message_id: 'm-bcast' },
  });

  // Thread button filters to thread_id and shows active banner + Clear thread
  threadBtns[1].click();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(h.root.querySelector('#msgFilterThread').value, 'thr-freeze');
  const banner = h.root.querySelector('#activeThreadBanner');
  assert.equal(banner.hidden, false);
  assert.match(banner.textContent, /thr-freeze/);
  const lastReq = h.batchCalls[h.batchCalls.length - 1][0].path;
  assert.match(lastReq, /thread_id=thr-freeze/);

  // Clear thread
  h.root.querySelector('#clearThreadBtn').click();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(h.root.querySelector('#msgFilterThread').value, '');
  assert.equal(banner.hidden, true);
});

test('Show more pagination caps initial rows at 30 and reveals remaining rows', async () => {
  const msgs = [];
  for (let i = 1; i <= 45; i++) {
    msgs.push(makeMessage(`m-${i}`, { subject: `Row ${i}` }));
  }
  const h = createHarness({ messages: msgs });
  messagesView.mount(h.ctx);
  await messagesView.refresh(h.ctx);

  assert.equal(h.root.querySelectorAll('#messagesFeed tbody tr').length, 30);
  const moreBtn = h.root.querySelector('.pagination-bar button');
  assert.ok(moreBtn);
  assert.match(moreBtn.textContent, /Show more \(15 remaining\)/);

  moreBtn.click();
  assert.equal(h.root.querySelectorAll('#messagesFeed tbody tr').length, 45);
  assert.equal(h.root.querySelector('.pagination-bar'), null);
});

test('deep-link params (to, thread_id, agent) auto-populate on mount and global search updates summary', async () => {
  const msgs = [
    makeMessage('m1', { subject: 'Alpha needle', body: 'first' }),
    makeMessage('m2', { subject: 'Beta haystack', body: 'second' }),
  ];
  const h = createHarness({
    state: {
      params: { to: 'codex-185', thread_id: 'thr-42', agent: 'agent-x' },
    },
    messages: msgs,
  });

  messagesView.mount(h.ctx);
  assert.equal(h.root.querySelector('#msgTo').value, 'codex-185');
  assert.equal(h.root.querySelector('#msgFilterThread').value, 'thr-42');
  assert.equal(h.root.querySelector('#msgFilterAgent').value, 'agent-x');
  assert.equal(h.root.querySelector('#activeThreadBanner').hidden, false);

  await messagesView.refresh(h.ctx);
  const reqPath = h.batchCalls[0][0].path;
  assert.match(reqPath, /thread_id=thr-42/);
  assert.match(reqPath, /agent_id=agent-x/);

  // Global search filters visible messages and calls setSearchSummary
  h.ctx.state.search = 'needle';
  messagesView.onSearch(h.ctx, 'needle');
  assert.equal(h.root.querySelectorAll('#messagesFeed tbody tr').length, 1);
  const lastSummary = h.searchSummaries[h.searchSummaries.length - 1];
  assert.deepEqual(lastSummary, { shown: 1, total: 2, unit: 'messages' });
});

test('XSS escaping: untrusted HTML tags in message fields and agent IDs render strictly as text', async () => {
  const xss = '<img src=x onerror=alert(1)><script>alert(2)</script>';
  const h = createHarness({
    agents: [makeAgent(xss, { repo: xss })],
    messages: [makeMessage('xss-1', {
      from_agent_id: xss,
      to_agent_id: xss,
      subject: xss,
      body: xss,
      repo: xss,
      task_ref: xss,
      thread_id: xss,
    })],
  });

  messagesView.mount(h.ctx);
  await messagesView.refresh(h.ctx);

  assert.equal(h.root.querySelectorAll('img').length, 0, 'no injected img elements');
  assert.equal(h.root.querySelectorAll('script').length, 0, 'no injected script elements');
  assert.ok(h.root.querySelector('#messagesFeed').textContent.includes(xss));
});

test('long message disclosure, filter controls, and repo-scoped agents batch path', async () => {
  const longBody = 'A'.repeat(210);
  const h = createHarness({
    state: { repo: 'tree-db/treedb-repo-mcp', window: 'all' },
    messages: [
      makeMessage('m-long', { body: longBody, priority: 'urgent', ack_count: 1 }),
      makeMessage('m-short', { body: 'short note', delivery_mode: 'queued', pushed_live_count: 0, delivered_count: 0 }),
    ],
    agents: [makeAgent('worker-9')],
  });

  messagesView.mount(h.ctx);
  await messagesView.refresh(h.ctx);

  // Verify repoQS on agents path and omitted window=all on messages path
  assert.equal(h.batchCalls[0][1].path, '/api/agents?view=now&limit=300&repo=tree-db%2Ftreedb-repo-mcp');
  assert.equal(new URL(h.batchCalls[0][0].path, 'http://localhost').searchParams.has('window'), false);

  // Expandable Full message disclosure only on long body
  const disclosures = h.root.querySelectorAll('.msg-full-disclosure');
  assert.equal(disclosures.length, 1);
  assert.match(disclosures[0].querySelector('summary').textContent, /Full message/);
  assert.equal(disclosures[0].querySelector('.msg-full-body').textContent, longBody);
  // An open message stays open when the list refreshes, and closes when the reader closes it.
  for (const open of [true, false]) {
    const box = h.root.querySelector('.msg-full-disclosure');
    box.open = open;
    box.dispatchEvent({ type: 'toggle' });
    await messagesView.refresh(h.ctx);
    const next = h.root.querySelector('.msg-full-disclosure');
    assert.ok(next !== box);
    assert.equal(Boolean(next.open), open);
  }

  // Delivery & Acks formatting
  const deliveryCells = h.root.querySelectorAll('.msg-delivery-cell');
  assert.match(deliveryCells[0].textContent, /live \(1\) · 1 ack/);
  assert.match(deliveryCells[1].textContent, /queued/);
  assert.match(deliveryCells[1].textContent, /0 acks/);

  // Changing priority + include_expired triggers refresh with active params
  const priFilter = h.root.querySelector('#msgFilterPriority');
  priFilter.value = 'urgent';
  priFilter.dispatchEvent(new Event('change', { bubbles: true }));
  await new Promise((r) => setTimeout(r, 10));
  assert.match(h.batchCalls[h.batchCalls.length - 1][0].path, /priority=urgent/);

  const expCheckbox = h.root.querySelector('#msgIncludeExpired');
  expCheckbox.checked = true;
  expCheckbox.dispatchEvent(new Event('change', { bubbles: true }));
  await new Promise((r) => setTimeout(r, 10));
  assert.match(h.batchCalls[h.batchCalls.length - 1][0].path, /include_expired=true/);
  messagesView.unmount(h.ctx);
});

test('in-flight Send preserves newer draft edited while POST is pending and guards against unmount', async () => {
  let resolvePost;
  const h = createHarness({
    messages: [makeMessage('m1')],
    agents: [makeAgent('worker-1')],
    postImpl: async () => new Promise((resolve) => { resolvePost = resolve; }),
  });

  messagesView.mount(h.ctx);
  await messagesView.refresh(h.ctx);

  const form = h.root.querySelector('#messageComposer');
  const toInput = h.root.querySelector('#msgTo');
  const subjInput = h.root.querySelector('#msgSubject');
  const bodyInput = h.root.querySelector('#msgBody');

  toInput.value = 'worker-1';
  subjInput.value = 'First subject';
  bodyInput.value = 'First body';

  form.dispatchEvent(new Event('submit', { bubbles: true }));
  await new Promise((r) => setTimeout(r, 5));

  // User starts typing a new draft while first POST is still in-flight
  subjInput.value = 'Second subject WIP';
  bodyInput.value = 'Second body WIP';

  resolvePost(makeMessage('m-first', { delivery_mode: 'live_push', pushed_live_count: 1 }));
  await new Promise((r) => setTimeout(r, 15));

  assert.equal(subjInput.value, 'Second subject WIP', 'newer subject typed during POST must NOT be cleared');
  assert.equal(bodyInput.value, 'Second body WIP', 'newer body typed during POST must NOT be cleared');
  assert.match(h.root.querySelector('#msgComposeStatus').textContent, /Sent · live push/);

  // Now verify unmounting while a POST is in-flight does not throw or touch detached DOM
  let resolveSecond;
  h.ctx.api.post = async () => new Promise((resolve) => { resolveSecond = resolve; });
  form.dispatchEvent(new Event('submit', { bubbles: true }));
  await new Promise((r) => setTimeout(r, 5));
  messagesView.unmount(h.ctx);
  resolveSecond(makeMessage('m-second'));
  await new Promise((r) => setTimeout(r, 15));
});

test('out-of-order refresh responses are discarded by monotonic refreshGen guard', async () => {
  const resolvers = [];
  const h = createHarness({
    batchImpl: async (reqs) => new Promise((resolve) => {
      resolvers.push({ reqs, resolve });
    }),
  });

  messagesView.mount(h.ctx);

  // Kick off slow refresh #1 (priority=urgent)
  h.root.querySelector('#msgFilterPriority').value = 'urgent';
  const p1 = messagesView.refresh(h.ctx);

  // Kick off faster refresh #2 (priority=normal)
  h.root.querySelector('#msgFilterPriority').value = 'normal';
  const p2 = messagesView.refresh(h.ctx);

  assert.equal(resolvers.length, 2);

  // Resolve #2 first with newer data
  resolvers[1].resolve({
    elapsed_ms: 3,
    count: 2,
    results: {
      messages: { status: 200, body: { messages: [makeMessage('m-new', { subject: 'Fresh result' })] } },
      agents: { status: 200, body: { agents: [makeAgent('worker-new')] } },
    },
  });
  await p2;
  assert.match(h.root.querySelector('#messagesFeed').textContent, /Fresh result/);

  // Now resolve stale #1 later -> must be discarded!
  resolvers[0].resolve({
    elapsed_ms: 50,
    count: 2,
    results: {
      messages: { status: 200, body: { messages: [makeMessage('m-stale', { subject: 'Stale result' })] } },
      agents: { status: 200, body: { agents: [makeAgent('worker-stale')] } },
    },
  });
  await p1;

  const feedText = h.root.querySelector('#messagesFeed').textContent;
  assert.match(feedText, /Fresh result/, 'newer refresh result must remain displayed');
  assert.doesNotMatch(feedText, /Stale result/, 'stale out-of-order response must be discarded');
  messagesView.unmount(h.ctx);
});

test('post-success refreshOverview failure preserves send receipt and ack status', async () => {
  const h = createHarness({
    messages: [makeMessage('m1')],
    agents: [makeAgent('worker-1')],
  });
  h.ctx.ui.refreshOverview = async () => {
    throw new Error('overview temporary 503');
  };

  messagesView.mount(h.ctx);
  await messagesView.refresh(h.ctx);

  const form = h.root.querySelector('#messageComposer');
  h.root.querySelector('#msgTo').value = 'worker-1';
  h.root.querySelector('#msgBody').value = 'Hello worker';

  form.dispatchEvent(new Event('submit', { bubbles: true }));
  await new Promise((r) => setTimeout(r, 20));

  const statusEl = h.root.querySelector('#msgComposeStatus');
  assert.match(statusEl.textContent, /Sent · live push/, 'send receipt must NOT be overwritten by refreshOverview failure');
  assert.ok(statusEl.className.includes('tone-ok'));

  // Ack post-success refreshOverview failure must also not emit Ack failed
  const ackBtn = h.root.querySelector('.msg-ack-btn');
  ackBtn.click();
  await new Promise((r) => setTimeout(r, 20));
  assert.ok(!h.toasts.some((t) => t.tone === 'danger'), 'ack must not emit danger toast when only refreshOverview fails');
  assert.match(statusEl.textContent, /Sent · live push/, 'compose status must not be overwritten with Ack failed');
  messagesView.unmount(h.ctx);
});

test('filtering thread by msg.id retains original root message when server returns only replies', async () => {
  const rootMsg = makeMessage('root-1', {
    subject: 'Original root message',
    thread_id: '',
  });
  const replyMsg = makeMessage('reply-1', {
    subject: 'Re: Original root message',
    thread_id: 'root-1',
  });

  const h = createHarness({
    batchImpl: async (reqs) => {
      const msgPath = reqs[0].path;
      const isThreadFiltered = msgPath.includes('thread_id=root-1');
      return {
        elapsed_ms: 4,
        count: reqs.length,
        results: {
          messages: {
            status: 200,
            body: { messages: isThreadFiltered ? [replyMsg] : [rootMsg, replyMsg] },
          },
          agents: { status: 200, body: { agents: [] } },
        },
      };
    },
  });

  messagesView.mount(h.ctx);
  await messagesView.refresh(h.ctx);

  // Click Thread on rootMsg (which has empty thread_id, so threadRef = 'root-1')
  const threadBtns = h.root.querySelectorAll('.msg-thread-btn');
  threadBtns[0].click();
  await new Promise((r) => setTimeout(r, 20));

  const feedText = h.root.querySelector('#messagesFeed').textContent;
  assert.match(feedText, /Re: Original root message/);
  assert.match(feedText, /Original root message/, 'root message must be retained when filtering thread by msg.id');
  assert.equal(h.root.querySelectorAll('#messagesFeed tbody tr').length, 2);

  // Clearing thread filter removes activeThreadRoot
  h.root.querySelector('#clearThreadBtn').click();
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(h.root.querySelector('#activeThreadBanner').hidden, true);
  messagesView.unmount(h.ctx);
});

test('onSearch triggers debounced server refresh with updated q param and clears timer on unmount', async () => {
  const h = createHarness({
    messages: [makeMessage('m1', { subject: 'Alpha' })],
  });

  messagesView.mount(h.ctx);
  await messagesView.refresh(h.ctx);
  assert.equal(h.batchCalls.length, 1);

  h.ctx.state.search = 'needle';
  messagesView.onSearch(h.ctx, 'needle');
  // Immediate: still 1 batch call (debounced)
  assert.equal(h.batchCalls.length, 1);

  // Wait > 250ms debounce
  await new Promise((r) => setTimeout(r, 300));
  assert.equal(h.batchCalls.length, 2, 'onSearch must trigger debounced server refresh');
  assert.match(h.batchCalls[1][0].path, /q=needle/);

  // Clearing search also triggers debounced server refresh without q=
  h.ctx.state.search = '';
  messagesView.onSearch(h.ctx, '');
  await new Promise((r) => setTimeout(r, 300));
  assert.equal(h.batchCalls.length, 3);
  assert.equal(new URL(h.batchCalls[2][0].path, 'http://localhost').searchParams.has('q'), false);

  // Unmounting cancels pending search timer
  h.ctx.state.search = 'cancelled';
  messagesView.onSearch(h.ctx, 'cancelled');
  messagesView.unmount(h.ctx);
  await new Promise((r) => setTimeout(r, 300));
  assert.equal(h.batchCalls.length, 3, 'unmount must cancel pending debounced search refresh');
});
