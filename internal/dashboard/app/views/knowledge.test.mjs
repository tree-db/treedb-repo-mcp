import test from 'node:test';
import assert from 'node:assert/strict';

import * as components from '../components.js';
import { ApiError } from '../api.js';
import knowledgeView from './knowledge.js';

// Minimal zero-dependency DOM shim sufficient for components.js and view tests.
class FakeNode {
  constructor(nodeType) {
    this.nodeType = nodeType;
    this.parentNode = null;
    this.childNodes = [];
  }
  get isConnected() {
    let cur = this;
    while (cur) {
      if (cur._isRoot) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  remove() {
    if (this.parentNode) this.parentNode.removeChild(this);
  }
}

class FakeText extends FakeNode {
  constructor(text) {
    super(3);
    this.data = String(text ?? '');
  }
  get textContent() {
    return this.data;
  }
  set textContent(v) {
    this.data = String(v ?? '');
  }
}

function matchesSimpleSelector(el, sel) {
  if (!el || el.nodeType !== 1) return false;
  const s = sel.trim();
  if (!s) return false;

  // Support comma-separated selectors
  if (s.includes(',')) {
    return s.split(',').some((part) => matchesSimpleSelector(el, part));
  }

  // Support descendant combinator (space)
  const parts = s.split(/\s+/).filter(Boolean);
  if (parts.length > 1) {
    const last = parts[parts.length - 1];
    if (!matchesSimpleSelector(el, last)) return false;
    let anc = el.parentNode;
    let idx = parts.length - 2;
    while (anc && idx >= 0) {
      if (matchesSimpleSelector(anc, parts[idx])) idx--;
      anc = anc.parentNode;
    }
    return idx < 0;
  }

  // Parse compound selector: tag, #id, .class, [attr], [attr="val"]
  let rest = s;
  const tagMatch = /^[a-zA-Z0-9_-]+/.exec(rest);
  if (tagMatch) {
    if (el.tagName !== tagMatch[0].toUpperCase()) return false;
    rest = rest.slice(tagMatch[0].length);
  }
  while (rest.length > 0) {
    if (rest[0] === '#') {
      const m = /^#([a-zA-Z0-9_-]+)/.exec(rest);
      if (!m || el.id !== m[1]) return false;
      rest = rest.slice(m[0].length);
    } else if (rest[0] === '.') {
      const m = /^\.([a-zA-Z0-9_-]+)/.exec(rest);
      if (!m || !el.classList.contains(m[1])) return false;
      rest = rest.slice(m[0].length);
    } else if (rest[0] === '[') {
      const m = /^\[([a-zA-Z0-9_-]+)(?:=(?:"([^"]*)"|'([^']*)'|([^\]]*)))?\]/.exec(rest);
      if (!m) return false;
      const attrName = m[1];
      const expected = m[2] ?? m[3] ?? m[4];
      const actual = el.getAttribute(attrName);
      if (expected === undefined) {
        if (actual === null) return false;
      } else if (actual !== expected) {
        return false;
      }
      rest = rest.slice(m[0].length);
    } else {
      return false;
    }
  }
  return true;
}

class FakeElement extends FakeNode {
  constructor(tagName) {
    super(1);
    this.tagName = String(tagName).toUpperCase();
    this._attrs = new Map();
    this._listeners = new Map();
    this.style = {};
    this._value = '';
    this._checked = false;
    this.dataset = new Proxy({}, {
      get: (_, prop) => {
        const attr = 'data-' + String(prop).replace(/[A-Z]/g, (c) => '-' + c.toLowerCase());
        return this._attrs.get(attr);
      },
      set: (_, prop, val) => {
        const attr = 'data-' + String(prop).replace(/[A-Z]/g, (c) => '-' + c.toLowerCase());
        this._attrs.set(attr, String(val));
        return true;
      },
    });
    this.classList = {
      contains: (cls) => this.className.split(/\s+/).filter(Boolean).includes(cls),
      add: (...cls) => {
        const set = new Set(this.className.split(/\s+/).filter(Boolean));
        for (const c of cls) set.add(c);
        this.className = [...set].join(' ');
      },
      remove: (...cls) => {
        const set = new Set(this.className.split(/\s+/).filter(Boolean));
        for (const c of cls) set.delete(c);
        this.className = [...set].join(' ');
      },
    };
  }
  get children() {
    return this.childNodes.filter((n) => n.nodeType === 1);
  }
  get id() { return this._attrs.get('id') || ''; }
  set id(v) { this.setAttribute('id', v); }
  get className() { return this._attrs.get('class') || ''; }
  set className(v) { this.setAttribute('class', v); }
  get hidden() { return this._attrs.has('hidden'); }
  set hidden(v) {
    if (v) this._attrs.set('hidden', '');
    else this._attrs.delete('hidden');
  }
  get disabled() { return this._attrs.has('disabled'); }
  set disabled(v) {
    if (v) this._attrs.set('disabled', '');
    else this._attrs.delete('disabled');
  }
  get href() { return this._attrs.get('href') || ''; }
  set href(v) { this.setAttribute('href', v); }
  get title() { return this._attrs.get('title') || ''; }
  set title(v) { this.setAttribute('title', v); }
  get type() { return this._attrs.get('type') || ''; }
  set type(v) { this.setAttribute('type', v); }
  get name() { return this._attrs.get('name') || ''; }
  set name(v) { this.setAttribute('name', v); }
  get checked() { return this._checked; }
  set checked(v) { this._checked = Boolean(v); }
  get value() {
    if (this.tagName === 'SELECT') {
      const opts = this.querySelectorAll('option');
      if (this._value !== '' && opts.some((o) => o.value === this._value)) return this._value;
      if (opts.some((o) => o.value === this._value)) return this._value;
      return opts.length > 0 ? opts[0].value : this._value;
    }
    if (this.tagName === 'OPTION') {
      return this._attrs.has('value') ? this._attrs.get('value') : this.textContent;
    }
    return this._value;
  }
  set value(v) {
    this._value = String(v ?? '');
    if (this.tagName === 'OPTION') this._attrs.set('value', this._value);
  }
  get options() {
    return this.querySelectorAll('option');
  }
  get textContent() {
    return this.childNodes.map((c) => c.textContent).join('');
  }
  set textContent(v) {
    this.childNodes = [];
    if (v !== '' && v !== null && v !== undefined) {
      this.appendChild(new FakeText(String(v)));
    }
  }
  setAttribute(k, v) {
    const key = String(k).toLowerCase();
    this._attrs.set(key, String(v));
    if (key === 'value') this._value = String(v);
    if (key === 'checked') this._checked = true;
  }
  getAttribute(k) {
    const key = String(k).toLowerCase();
    return this._attrs.has(key) ? this._attrs.get(key) : null;
  }
  removeAttribute(k) {
    const key = String(k).toLowerCase();
    this._attrs.delete(key);
    if (key === 'checked') this._checked = false;
  }
  hasAttribute(k) {
    return this._attrs.has(String(k).toLowerCase());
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
  replaceChildren(...nodes) {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    for (const n of nodes) {
      if (typeof n === 'string') this.appendChild(new FakeText(n));
      else if (n) this.appendChild(n);
    }
  }
  addEventListener(type, fn) {
    const key = String(type).toLowerCase();
    if (!this._listeners.has(key)) this._listeners.set(key, new Set());
    this._listeners.get(key).add(fn);
  }
  removeEventListener(type, fn) {
    const key = String(type).toLowerCase();
    this._listeners.get(key)?.delete(fn);
  }
  dispatchEvent(ev) {
    const type = String(ev.type).toLowerCase();
    ev.target = ev.target || this;
    ev.currentTarget = this;
    if (typeof ev.preventDefault !== 'function') {
      ev.defaultPrevented = false;
      ev.preventDefault = () => { ev.defaultPrevented = true; };
    }
    const set = this._listeners.get(type);
    if (set) {
      for (const fn of [...set]) fn(ev);
    }
    return !ev.defaultPrevented;
  }
  click() {
    if (this.disabled) return;
    if (this.tagName === 'INPUT' && this.type === 'checkbox') {
      this.checked = !this.checked;
      this.dispatchEvent({ type: 'change' });
    }
    this.dispatchEvent({ type: 'click' });
    if (this.tagName === 'BUTTON' && (this.type === 'submit' || !this.type)) {
      const form = this.closest('form');
      if (form) form.dispatchEvent({ type: 'submit' });
    }
  }
  closest(sel) {
    let cur = this;
    while (cur) {
      if (matchesSimpleSelector(cur, sel)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
  querySelectorAll(sel) {
    const out = [];
    const walk = (node) => {
      for (const child of node.childNodes) {
        if (child.nodeType === 1) {
          if (matchesSimpleSelector(child, sel)) out.push(child);
          walk(child);
        }
      }
    };
    walk(this);
    return out;
  }
  querySelector(sel) {
    return this.querySelectorAll(sel)[0] || null;
  }
}

function installFakeDOM() {
  globalThis.Node = FakeNode;
  globalThis.document = {
    createElement: (tag) => new FakeElement(tag),
    createTextNode: (text) => new FakeText(text),
  };
}

installFakeDOM();

function makeHarness({ stateOverrides = {}, getImpl, postImpl } = {}) {
  const root = new FakeElement('div');
  root._isRoot = true;

  const state = {
    view: 'knowledge',
    subview: '',
    repo: '',
    window: '24h',
    search: '',
    anchor: '',
    params: {},
    mode: 'multi-repo',
    allowRepoAdmin: false,
    autoRefresh: true,
    overview: {
      mode: 'multi-repo',
      repos_list: [
        { name: 'tree-db/treedb' },
        { name: 'tree-db/treedb-repo-mcp' },
      ],
    },
    ...stateOverrides,
  };

  const calls = {
    get: [],
    post: [],
    setSubview: [],
    setSearchSummary: [],
    toasts: [],
    pauseRegistered: 0,
    pauseCleanedUp: 0,
  };

  const ctx = {
    root,
    state,
    api: {
      get: async (url, opts) => {
        calls.get.push({ url, signal: opts?.signal });
        if (getImpl) return await getImpl(url, opts);
        if (url.startsWith('/api/memories')) {
          return { memories: [], summary: { total: 0, global_count: 0, stale_count: 0, unverified_count: 0, verified_count: 0, injection_flagged_count: 0 } };
        }
        if (url.startsWith('/api/activity-log')) {
          return { entries: [], counts: { checkpoint: 0, handoff: 0, lease: 0, embed: 0, total: 0 } };
        }
        throw new Error(`unexpected GET ${url}`);
      },
      post: async (url, body, opts) => {
        calls.post.push({ url, body, signal: opts?.signal });
        if (postImpl) return await postImpl(url, body, opts);
        return { ok: true };
      },
      del: async () => ({ ok: true }),
      batch: async () => ({ results: {} }),
    },
    ui: {
      ...components,
      emitToast: (message, tone) => calls.toasts.push({ message, tone }),
      setSearchSummary: (shown, total, unit) => calls.setSearchSummary.push({ shown, total, unit }),
      setSubview: (sub) => {
        calls.setSubview.push(sub);
        state.subview = sub;
      },
      navigate: () => {},
      refreshOverview: async () => null,
      pauseAutoRefreshWhileEditing: () => {
        calls.pauseRegistered++;
        return () => { calls.pauseCleanedUp++; };
      },
    },
  };

  return { root, state, calls, ctx };
}

function flushMicrotasks() {
  return new Promise((resolve) => setTimeout(resolve, 0));
}

test('view module exports required metadata and lifecycle methods', () => {
  assert.equal(knowledgeView.id, 'knowledge');
  assert.equal(typeof knowledgeView.title, 'string');
  assert.equal(typeof knowledgeView.searchPlaceholder, 'string');
  assert.equal(typeof knowledgeView.mount, 'function');
  assert.equal(typeof knowledgeView.refresh, 'function');
  assert.equal(typeof knowledgeView.unmount, 'function');
});

test('lazy per-sub-tab fetch: KB only fetches /api/memories, Activity Log only fetches /api/activity-log, with skeletons while pending', async () => {
  let resolveKB;
  let resolveLog;
  const { root, state, calls, ctx } = makeHarness({
    getImpl: (url) => new Promise((resolve) => {
      if (url.startsWith('/api/memories')) {
        resolveKB = () => resolve({
          memories: [{
            id: 'mem-1',
            repo: 'tree-db/treedb',
            namespace: 'tree-db/treedb',
            kind: 'invariant',
            tier: 'semantic',
            verification_status: 'owner_confirmed',
            title: 'Zero encoding/json',
            body: 'Always use internal/jsoncodec.',
            updated_at: '2026-12-15T06:00:00Z',
          }],
          summary: { total: 1, verified_count: 1, stale_count: 0, unverified_count: 0, global_count: 0 },
        });
      } else if (url.startsWith('/api/activity-log')) {
        resolveLog = () => resolve({
          entries: [{
            id: 'turn-1',
            type: 'checkpoint',
            repo: 'tree-db/treedb',
            agent_id: 'worker-1',
            status: 'done',
            summary: 'Implemented feature',
            created_at: 1765778400,
            created_at_iso: '2026-12-15T06:00:00Z',
          }],
          counts: { checkpoint: 1, handoff: 0, lease: 0, embed: 0, total: 1 },
        });
      }
    }),
  });

  await knowledgeView.mount(ctx);

  // Start KB refresh (pending)
  const kbPromise = knowledgeView.refresh(ctx);
  // Skeleton of 5 rows rendered while loading
  const kbSkeletons = root.querySelectorAll('#memoryPanel .skeleton-row');
  assert.equal(kbSkeletons.length, 5, 'KB must render 5 skeleton rows while loading');
  assert.equal(calls.get.length, 1);
  assert.ok(calls.get[0].url.startsWith('/api/memories'));
  assert.equal(calls.get.some((c) => c.url.startsWith('/api/activity-log')), false, 'KB must NEVER fetch /api/activity-log');

  resolveKB();
  await kbPromise;
  assert.equal(root.querySelectorAll('#memoryPanel .skeleton-row').length, 0);
  assert.ok(root.querySelector('#memoryPanel').textContent.includes('Zero encoding/json'));

  // Switch to Activity Log sub-tab
  const logTabBtn = root.querySelector('[data-subtab="log"]');
  assert.ok(logTabBtn, 'Activity Log sub-tab button must exist');
  logTabBtn.click();
  assert.deepEqual(calls.setSubview, ['log']);

  const logPromise = knowledgeView.refresh(ctx);
  const logSkeletons = root.querySelectorAll('#turnsSection .skeleton-row');
  assert.equal(logSkeletons.length, 5, 'Activity Log must render 5 skeleton rows while loading');
  assert.equal(calls.get.length, 2);
  assert.ok(calls.get[1].url.startsWith('/api/activity-log'));

  resolveLog();
  await logPromise;
  assert.equal(root.querySelectorAll('#turnsSection .skeleton-row').length, 0);
  assert.ok(root.querySelector('#turnsSection').textContent.includes('Implemented feature'));

  knowledgeView.unmount(ctx);
});

test('KB filters expose all 8 valid kinds, valid tiers only (NEVER tier=all), verification, and stale_only', async () => {
  const { root, calls, ctx } = makeHarness();
  await knowledgeView.mount(ctx);
  await knowledgeView.refresh(ctx);

  // Check all 8 valid kinds
  const kindSelect = root.querySelector('[data-kb-filter="kind"]');
  assert.ok(kindSelect, 'kind filter select must exist');
  const kindValues = kindSelect.options.map((o) => o.value).filter(Boolean);
  assert.deepEqual(kindValues, [
    'architecture', 'invariant', 'decision', 'gotcha',
    'runbook', 'preference', 'fact', 'procedure',
  ]);

  // Check valid tiers ONLY (never 'all')
  const tierSelect = root.querySelector('[data-kb-filter="tier"]');
  assert.ok(tierSelect, 'tier filter select must exist');
  const tierValues = tierSelect.options.map((o) => o.value);
  assert.deepEqual(tierValues, ['', 'semantic', 'episodic', 'procedural', 'handoff']);
  assert.equal(tierValues.includes('all'), false, 'tier must NEVER include "all"');

  // Default request must not send tier=all or tier=
  const firstURL = new URL(calls.get[0].url, 'http://localhost');
  assert.equal(firstURL.searchParams.has('tier'), false, 'default evergreen KB must omit tier param');
  assert.notEqual(firstURL.searchParams.get('tier'), 'all');

  // Change filters and verify query params
  kindSelect.value = 'gotcha';
  kindSelect.dispatchEvent({ type: 'change' });
  await flushMicrotasks();

  tierSelect.value = 'procedural';
  tierSelect.dispatchEvent({ type: 'change' });
  await flushMicrotasks();

  const verSelect = root.querySelector('[data-kb-filter="verification"]');
  verSelect.value = 'unverified';
  verSelect.dispatchEvent({ type: 'change' });
  await flushMicrotasks();

  const staleToggle = root.querySelector('[data-kb-filter="stale"]');
  staleToggle.click();
  await flushMicrotasks();

  const lastURL = new URL(calls.get[calls.get.length - 1].url, 'http://localhost');
  assert.equal(lastURL.searchParams.get('kind'), 'gotcha');
  assert.equal(lastURL.searchParams.get('tier'), 'procedural');
  assert.equal(lastURL.searchParams.get('verification'), 'unverified');
  assert.equal(lastURL.searchParams.get('stale_only'), 'true');

  knowledgeView.unmount(ctx);
});

test('KB renders a collapsed linked-code line, [injection] badge, expandable details, Verify, and Invalidate inline reason', async () => {
  const memories = [
    {
      id: 'mem-stale-1',
      repo: 'tree-db/treedb-repo-mcp',
      namespace: 'tree-db/treedb-repo-mcp',
      kind: 'architecture',
      tier: 'semantic',
      verification_status: 'unverified',
      title: 'Dashboard routing invariant',
      body: 'Full architecture body text explaining routing.',
      linked_paths: ['internal/dashboard/dashboard.go', 'internal/dashboard/app/shell.js'],
      linked_symbols: ['handleListMemories', 'initShell'],
      linked_commit_sha: '00a1799abcdef1234',
      stale_code_warning: true,
      stale_code_reason: 'Linked files modified since commit 00a1799',
      changed_paths: ['internal/dashboard/dashboard.go'],
      injection_warning: true,
      injection_signals: ['ignore previous instructions'],
      updated_at: '2026-12-15T05:00:00Z',
    },
  ];

  const { root, calls, ctx } = makeHarness({
    getImpl: async () => ({
      memories,
      summary: { total: 1, stale_count: 1, unverified_count: 1, injection_flagged_count: 1 },
    }),
  });

  await knowledgeView.mount(ctx);
  await knowledgeView.refresh(ctx);

  const panelText = root.querySelector('#memoryPanel').textContent;
  const drift = root.querySelector('#memoryPanel .kb-drift');
  assert.equal(drift.tagName.toLowerCase(), 'details');
  assert.equal(drift.getAttribute('open'), null, 'drift detail starts collapsed');
  assert.equal(drift.querySelector('summary').textContent, 'Linked code changed (1 file)');
  assert.ok(drift.textContent.includes('Linked files modified since commit 00a1799'), 'must keep the reason');
  assert.ok(drift.textContent.includes('internal/dashboard/dashboard.go'), 'must list changed files');
  assert.ok(!panelText.includes('[STALE CODE]'));
  assert.ok(panelText.includes('[injection]'), 'must show [injection] warning badge');

  // Expand details
  const expandBtn = root.querySelector('[data-kb-expand="mem-stale-1"]');
  assert.ok(expandBtn, 'expand button must exist');
  expandBtn.click();
  const detailText = root.querySelector('#memoryPanel').textContent;
  assert.ok(detailText.includes('Full architecture body text explaining routing.'));
  assert.ok(detailText.includes('handleListMemories'));
  assert.ok(detailText.includes('00a1799a'));

  // Verify action
  const verifyBtn = root.querySelector('[data-kb-verify="mem-stale-1"]');
  assert.ok(verifyBtn, 'Verify button must exist');
  verifyBtn.click();
  await flushMicrotasks();

  const verifyCall = calls.post.find((c) => c.url === '/api/memories/verify');
  assert.ok(verifyCall, 'must POST /api/memories/verify');
  assert.deepEqual(verifyCall.body, {
    repo: 'tree-db/treedb-repo-mcp',
    id: 'mem-stale-1',
    verification_status: 'owner_confirmed',
  });

  // Invalidate action (inline reason input + confirm)
  const invBtn = root.querySelector('[data-kb-invalidate="mem-stale-1"]');
  assert.ok(invBtn, 'Invalidate button must exist');
  invBtn.click();

  const typed = root.querySelector('[data-kb-invalidate-reason="mem-stale-1"]');
  typed.value = 'superseded by D7';
  typed.dispatchEvent({ type: 'input' });
  await knowledgeView.refresh(ctx);
  const reasonInput = root.querySelector('[data-kb-invalidate-reason="mem-stale-1"]');
  const confirmBtn = root.querySelector('[data-kb-invalidate-confirm="mem-stale-1"]');
  assert.ok(reasonInput !== typed && confirmBtn, 'the refresh draws the form again');
  assert.equal(reasonInput.value, 'superseded by D7', 'and keeps the typed reason');
  confirmBtn.click();
  await flushMicrotasks();

  const invCall = calls.post.find((c) => c.url === '/api/memories/invalidate');
  assert.ok(invCall, 'must POST /api/memories/invalidate');
  assert.deepEqual(invCall.body, {
    repo: 'tree-db/treedb-repo-mcp',
    id: 'mem-stale-1',
    reason: 'superseded by D7',
  });

  knowledgeView.unmount(ctx);
});

test('+ Add Knowledge submits POST /api/memories/retain and preserves draft on 400 error', async () => {
  let failNext = true;
  const { root, calls, ctx } = makeHarness({
    postImpl: async (url, body) => {
      if (url === '/api/memories/retain' && failNext) {
        failNext = false;
        throw new ApiError(400, 'secret detected: possible API token');
      }
      return { id: 'mem-new', ...body };
    },
  });

  await knowledgeView.mount(ctx);
  await knowledgeView.refresh(ctx);
  assert.ok(calls.pauseRegistered >= 1, 'must register pauseAutoRefreshWhileEditing');

  // Open slide-down form
  const addBtn = root.querySelector('[data-kb-action="toggle-add"]');
  assert.ok(addBtn);
  addBtn.click();

  const form = root.querySelector('[data-kb-add-form]');
  assert.equal(form.hidden, false);

  const repoInput = form.querySelector('[name="repo"]');
  const kindInput = form.querySelector('[name="kind"]');
  const titleInput = form.querySelector('[name="title"]');
  const pathsInput = form.querySelector('[name="linked_paths"]');
  const bodyInput = form.querySelector('[name="body"]');

  repoInput.value = 'tree-db/treedb';
  kindInput.value = 'gotcha';
  titleInput.value = 'Watch out for tokens';
  pathsInput.value = 'internal/a.go, internal/b.go';
  bodyInput.value = 'sk-secret-value-12345';

  // Submit -> 400 secret-scanner error must display inline and preserve draft!
  form.dispatchEvent({ type: 'submit' });
  await flushMicrotasks();

  assert.equal(form.hidden, false, 'form must stay open on 400 error');
  assert.equal(titleInput.value, 'Watch out for tokens', 'title draft must be preserved');
  assert.equal(bodyInput.value, 'sk-secret-value-12345', 'body draft must be preserved');
  assert.ok(form.textContent.includes('secret detected: possible API token'));

  // Fix body and re-submit -> succeeds
  bodyInput.value = 'Always redact tokens before committing.';
  form.dispatchEvent({ type: 'submit' });
  await flushMicrotasks();

  const retainCalls = calls.post.filter((c) => c.url === '/api/memories/retain');
  assert.equal(retainCalls.length, 2);
  assert.deepEqual(retainCalls[1].body, {
    repo: 'tree-db/treedb',
    kind: 'gotcha',
    title: 'Watch out for tokens',
    linked_paths: ['internal/a.go', 'internal/b.go'],
    body: 'Always redact tokens before committing.',
  });
  assert.equal(form.hidden, true, 'form closes after successful retain');

  knowledgeView.unmount(ctx);
  assert.ok(calls.pauseCleanedUp >= 1, 'unmount cleans up pauseAutoRefreshWhileEditing');
});

test('Dry-Run Consolidate and Consolidate POST exact payloads and render summary banner', async () => {
  const { root, calls, ctx } = makeHarness({
    postImpl: async (url, body) => {
      if (url === '/api/memories/consolidate') {
        return {
          dry_run: body.dry_run,
          scanned: 42,
          duplicates_archived: 3,
          stale_decayed: 2,
          promotion_candidates: [{ turn_id: 't1' }],
          elapsed_ms: 18.4,
        };
      }
      return { ok: true };
    },
  });

  await knowledgeView.mount(ctx);
  await knowledgeView.refresh(ctx);

  // Select specific repo scope
  const scopeSelect = root.querySelector('[data-kb-filter="repo"]');
  scopeSelect.value = 'tree-db/treedb';
  scopeSelect.dispatchEvent({ type: 'change' });
  await flushMicrotasks();

  // Dry-Run Consolidate
  const dryBtn = root.querySelector('[data-kb-action="consolidate-dry"]');
  assert.ok(dryBtn);
  dryBtn.click();
  await flushMicrotasks();

  const dryCall = calls.post.find((c) => c.url === '/api/memories/consolidate' && c.body.dry_run === true);
  assert.ok(dryCall, 'must POST dry_run: true');
  assert.deepEqual(dryCall.body, { repo: 'tree-db/treedb', dry_run: true });
  const banner = root.querySelector('[data-kb-consolidate-banner]');
  assert.equal(banner.hidden, false);
  assert.ok(banner.textContent.includes('42'));
  assert.ok(banner.textContent.includes('3'));

  // Consolidate (live)
  const liveBtn = root.querySelector('[data-kb-action="consolidate-live"]');
  assert.ok(liveBtn);
  liveBtn.click();
  await flushMicrotasks();

  const liveCall = calls.post.find((c) => c.url === '/api/memories/consolidate' && c.body.dry_run === false);
  assert.ok(liveCall, 'must POST dry_run: false');
  assert.deepEqual(liveCall.body, { repo: 'tree-db/treedb', dry_run: false });

  knowledgeView.unmount(ctx);
});

test('Activity Log uses exact agent= param (never agent_id=), omits window when all, updates CSV export URL, and hides embed in standalone memory-serve mode', async () => {
  const { root, state, calls, ctx } = makeHarness({
    stateOverrides: {
      subview: 'log',
      repo: 'tree-db/treedb',
      window: 'all',
      search: 'compact',
      mode: 'memory-serve',
      overview: { mode: 'memory-serve', repos_list: [] },
    },
    getImpl: async () => ({
      entries: [{
        id: 'e1',
        type: 'handoff',
        repo: 'tree-db/treedb',
        agent_id: 'agent-alpha',
        branch: 'feat/d7',
        task_ref: '#472',
        status: 'active',
        summary: 'Ready for review',
        next_action: 'Run tests',
        files_touched: ['internal/dashboard/app/views/knowledge.js'],
        created_at: 1765778400,
        created_at_iso: '2026-12-15T06:00:00Z',
      }],
      counts: { checkpoint: 0, handoff: 1, lease: 0, embed: 0, total: 1 },
    }),
  });

  await knowledgeView.mount(ctx);
  await knowledgeView.refresh(ctx);

  // In standalone memory-serve mode, 'embed' type option MUST be hidden/absent
  const typeSelect = root.querySelector('[data-log-filter="type"]');
  assert.ok(typeSelect);
  const typeVals = typeSelect.options.map((o) => o.value);
  assert.equal(typeVals.includes('embed'), false, 'embed must be hidden in standalone memory-serve mode');

  // Set agent filter & status filter
  const agentInput = root.querySelector('[data-log-filter="agent"]');
  agentInput.value = 'agent-alpha';
  agentInput.dispatchEvent({ type: 'change' });
  await flushMicrotasks();

  const statusSelect = root.querySelector('[data-log-filter="status"]');
  statusSelect.value = 'active';
  statusSelect.dispatchEvent({ type: 'change' });
  await flushMicrotasks();

  const lastURL = new URL(calls.get[calls.get.length - 1].url, 'http://localhost');
  assert.equal(lastURL.pathname, '/api/activity-log');
  assert.equal(lastURL.searchParams.get('agent'), 'agent-alpha', 'must use exact agent= query param');
  assert.equal(lastURL.searchParams.has('agent_id'), false, 'must NEVER use agent_id=');
  assert.equal(lastURL.searchParams.get('status'), 'active');
  assert.equal(lastURL.searchParams.get('repo'), 'tree-db/treedb');
  assert.equal(lastURL.searchParams.get('q'), 'compact');
  assert.equal(lastURL.searchParams.has('window'), false, 'must omit window when window === "all"');

  // Export CSV link matches current filters + format=csv
  const csvLink = root.querySelector('[data-log-export-csv]');
  assert.ok(csvLink, 'Export CSV link must exist');
  const csvURL = new URL(csvLink.href, 'http://localhost');
  assert.equal(csvURL.pathname, '/api/activity-log');
  assert.equal(csvURL.searchParams.get('format'), 'csv');
  assert.equal(csvURL.searchParams.get('agent'), 'agent-alpha');
  assert.equal(csvURL.searchParams.get('status'), 'active');
  assert.equal(csvURL.searchParams.get('repo'), 'tree-db/treedb');
  assert.equal(csvURL.searchParams.get('q'), 'compact');
  assert.equal(csvURL.searchParams.has('window'), false);

  // Files touched expandable
  const filesBtn = root.querySelector('[data-log-files="e1"]');
  assert.ok(filesBtn);
  filesBtn.click();
  assert.ok(root.querySelector('#turnsSection').textContent.includes('internal/dashboard/app/views/knowledge.js'));

  // Non-standalone mode should include 'embed'
  state.mode = 'multi-repo';
  state.overview = { mode: 'multi-repo', repos_list: [] };
  await knowledgeView.refresh(ctx);
  assert.equal(typeSelect.options.map((o) => o.value).includes('embed'), true, 'embed visible in multi-repo mode');

  knowledgeView.unmount(ctx);
});

test('XSS escaping: untrusted strings render as text nodes, never HTML elements', async () => {
  const payload = '<img src=x onerror=alert(1)><script>window.__xss=1</script>';
  const { root, ctx } = makeHarness({
    getImpl: async () => ({
      memories: [{
        id: 'mem-xss',
        repo: payload,
        namespace: payload,
        kind: 'fact',
        tier: 'semantic',
        verification_status: 'unverified',
        title: payload,
        body: payload,
        linked_paths: [payload],
        stale_code_warning: true,
        stale_code_reason: payload,
        changed_paths: [payload],
        updated_at: '2026-12-15T06:00:00Z',
      }],
      summary: { total: 1, stale_count: 1 },
    }),
  });

  await knowledgeView.mount(ctx);
  await knowledgeView.refresh(ctx);

  assert.equal(root.querySelectorAll('script').length, 0, 'no <script> elements injected');
  assert.equal(root.querySelectorAll('img').length, 0, 'no <img> elements injected');
  assert.ok(root.querySelector('#memoryPanel').textContent.includes(payload), 'literal payload preserved as safe text');

  knowledgeView.unmount(ctx);
});

test('refresh failure preserves last good data and shows non-destructive inline error banner with Retry', async () => {
  let shouldFail = false;
  const { root, calls, ctx } = makeHarness({
    getImpl: async () => {
      if (shouldFail) throw new ApiError(503, 'backend temporarily unavailable');
      return {
        memories: [{
          id: 'mem-keep',
          repo: 'global',
          kind: 'invariant',
          tier: 'semantic',
          verification_status: 'owner_confirmed',
          title: 'Preserved invariant',
          body: 'Still visible on error.',
          updated_at: '2026-12-15T06:00:00Z',
        }],
        summary: { total: 1, verified_count: 1 },
      };
    },
  });

  await knowledgeView.mount(ctx);
  await knowledgeView.refresh(ctx);
  assert.ok(root.querySelector('#memoryPanel').textContent.includes('Preserved invariant'));

  // Next refresh fails -> last good data preserved + inline error banner with Retry
  shouldFail = true;
  await knowledgeView.refresh(ctx);
  const panel = root.querySelector('#memoryPanel');
  assert.ok(panel.textContent.includes('Preserved invariant'), 'last good data must be preserved');
  assert.ok(panel.textContent.includes('backend temporarily unavailable'), 'inline error message must be shown');

  const retryBtn = panel.querySelector('[data-kb-retry]');
  assert.ok(retryBtn, 'Retry button must exist in inline error banner');
  shouldFail = false;
  retryBtn.click();
  await flushMicrotasks();

  assert.equal(panel.querySelector('[data-kb-error-banner]').hidden, true, 'error banner clears after retry succeeds');
  assert.ok(calls.get.length >= 3);

  knowledgeView.unmount(ctx);
});

test('sub-tab switch aborts stale in-flight request', async () => {
  let capturedSignal = null;
  let releasePending = null;
  const { root, calls, ctx } = makeHarness({
    getImpl: (url, opts) => new Promise((resolve) => {
      if (url.startsWith('/api/memories')) {
        capturedSignal = opts?.signal;
        releasePending = () => resolve({ memories: [], summary: { total: 0 } });
      } else {
        resolve({ entries: [], counts: { total: 0 } });
      }
    }),
  });

  await knowledgeView.mount(ctx);
  const p = knowledgeView.refresh(ctx);
  assert.ok(capturedSignal, 'in-flight request must receive AbortSignal');
  assert.equal(capturedSignal.aborted, false);

  // Switch to Activity Log before KB request resolves
  root.querySelector('[data-subtab="log"]').click();
  assert.equal(capturedSignal.aborted, true, 'switching sub-tab must abort stale in-flight request');

  releasePending();
  await p;
  assert.equal(calls.setSubview[0], 'log');

  knowledgeView.unmount(ctx);
});

test('pagination shows 25 initial rows in KB and 30 initial rows in Activity Log with Show more', async () => {
  const manyMems = Array.from({ length: 32 }, (_, i) => ({
    id: `m-${i}`,
    repo: 'global',
    kind: 'fact',
    tier: 'semantic',
    verification_status: 'owner_confirmed',
    title: `Fact ${i}`,
    body: `Body ${i}`,
    updated_at: '2026-12-15T06:00:00Z',
  }));
  const manyEntries = Array.from({ length: 40 }, (_, i) => ({
    id: `e-${i}`,
    type: 'checkpoint',
    repo: 'tree-db/treedb',
    agent_id: `agent-${i}`,
    status: 'done',
    summary: `Turn ${i}`,
    created_at: 1765778400 - i,
    created_at_iso: '2026-12-15T06:00:00Z',
  }));

  const { root, state, calls, ctx } = makeHarness({
    getImpl: async (url) => {
      if (url.startsWith('/api/memories')) return { memories: manyMems, summary: { total: 32 } };
      return { entries: manyEntries, counts: { checkpoint: 40, total: 40 } };
    },
  });

  await knowledgeView.mount(ctx);
  await knowledgeView.refresh(ctx);

  assert.equal(root.querySelectorAll('#memoryPanel tbody tr').length, 25);
  assert.deepEqual(calls.setSearchSummary[calls.setSearchSummary.length - 1], { shown: 25, total: 32, unit: 'memories' });
  const kbMore = root.querySelector('#memoryPanel .pagination-bar button');
  assert.ok(kbMore);
  kbMore.click();
  assert.equal(root.querySelectorAll('#memoryPanel tbody tr').length, 32);

  state.subview = 'log';
  await knowledgeView.refresh(ctx);
  assert.equal(root.querySelectorAll('#turnsSection tbody tr').length, 30);
  assert.deepEqual(calls.setSearchSummary[calls.setSearchSummary.length - 1], { shown: 30, total: 40, unit: 'entries' });
  const logMore = root.querySelector('#turnsSection .pagination-bar button');
  assert.ok(logMore);
  logMore.click();
  assert.equal(root.querySelectorAll('#turnsSection tbody tr').length, 40);

  knowledgeView.unmount(ctx);
});

test('Knowledge count uses the real total and marks a capped, filtered list', async () => {
  const memories = Array.from({ length: 200 }, (_, i) => ({ id: `m-${i}`, repo: 'global', title: `Fact ${i}`, body: 'x' }));
  const { root, calls, ctx } = makeHarness({
    getImpl: async () => ({ memories, summary: { total: 255 } }),
  });
  await knowledgeView.mount(ctx);
  await knowledgeView.refresh(ctx);
  assert.deepEqual(calls.setSearchSummary.at(-1), { shown: 25, total: 255, unit: 'memories' });
  assert.match(root.querySelector('#memoryPanel').textContent, /Loaded the first 200 of 255 memories/);

  root.querySelector('[data-kb-filter="stale"]').click();
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.deepEqual(calls.setSearchSummary.at(-1), { shown: 25, total: '200+', unit: 'memories' });
  knowledgeView.unmount(ctx);
});

test('Knowledge count is a minimum when one store returned its cap', async () => {
  const memories = Array.from({ length: 100 }, (_, i) => ({ id: `m-${i}`, repo: 'global', title: `Fact ${i}`, body: 'x' }));
  const { root, calls, ctx } = makeHarness({
    getImpl: async () => ({ memories, summary: { total: 100, truncated: true } }),
  });
  await knowledgeView.mount(ctx);
  await knowledgeView.refresh(ctx);
  assert.deepEqual(calls.setSearchSummary.at(-1), { shown: 25, total: '100+', unit: 'memories' });
  assert.match(root.querySelector('#memoryPanel').textContent, /Loaded the first 100 of 100\+ memories/);
  knowledgeView.unmount(ctx);
});
