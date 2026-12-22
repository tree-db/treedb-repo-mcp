import test from 'node:test';
import assert from 'node:assert/strict';

import * as components from '../components.js';
import { ApiError } from '../api.js';
import computeView from './compute.js';

// Minimal zero-dependency DOM shim for testing zero-build view modules under node:test.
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
    if (this.parentNode) {
      this.parentNode.removeChild(this);
    }
  }
}

class FakeText extends FakeNode {
  constructor(data) {
    super(3);
    this.data = String(data ?? '');
  }
  get textContent() {
    return this.data;
  }
  set textContent(v) {
    this.data = String(v ?? '');
  }
}

function matchesSimpleSelector(el, sel) {
  sel = sel.trim();
  if (!sel) return false;
  if (sel === '*') return true;

  // Support compound selectors like "button.btn-danger[data-action='x']#id"
  let rest = sel;
  const tagMatch = /^[a-zA-Z][a-zA-Z0-9-]*/.exec(rest);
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
      if (!m) return false;
      const classes = String(el.className || '').split(/\s+/).filter(Boolean);
      if (!classes.includes(m[1])) return false;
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

function matchesSelector(el, selector) {
  const parts = selector.trim().split(/\s+/);
  if (parts.length === 1) return matchesSimpleSelector(el, parts[0]);
  if (!matchesSimpleSelector(el, parts[parts.length - 1])) return false;
  let cur = el.parentNode;
  let idx = parts.length - 2;
  while (cur && idx >= 0) {
    if (cur.nodeType === 1 && matchesSimpleSelector(cur, parts[idx])) {
      idx--;
    }
    cur = cur.parentNode;
  }
  return idx < 0;
}

class FakeElement extends FakeNode {
  constructor(tag) {
    super(1);
    this.tagName = String(tag).toUpperCase();
    this.attributes = new Map();
    this.dataset = new Proxy({}, {
      set: (target, prop, value) => {
        const str = String(value);
        target[prop] = str;
        const attr = 'data-' + String(prop).replace(/[A-Z]/g, (m) => '-' + m.toLowerCase());
        this.attributes.set(attr, str);
        return true;
      },
      get: (target, prop) => target[prop],
    });
    this.style = {};
    this._listeners = new Map();
    this.value = '';
    this.checked = false;
    this.disabled = false;
    this.hidden = false;
    this.scrolledIntoView = false;
    this.scrollIntoViewCalls = 0;
    this._innerHTMLAssigned = false;
  }
  get id() {
    return this.attributes.get('id') || '';
  }
  set id(v) {
    this.attributes.set('id', String(v));
  }
  get className() {
    return this.attributes.get('class') || '';
  }
  set className(v) {
    this.attributes.set('class', String(v));
  }
  get children() {
    return this.childNodes.filter((n) => n.nodeType === 1);
  }
  get firstChild() {
    return this.childNodes[0] || null;
  }
  contains(node) {
    let cur = node;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  focus() {
    if (typeof document !== 'undefined') {
      document.activeElement = this;
    }
    let cur = this;
    while (cur && cur.nodeType === 1) {
      cur.dispatchEvent({ type: 'focusin', target: this, bubbles: true });
      cur = cur.parentNode;
    }
  }
  blur() {
    if (typeof document !== 'undefined' && document.activeElement === this) {
      document.activeElement = null;
    }
    let cur = this;
    while (cur && cur.nodeType === 1) {
      cur.dispatchEvent({ type: 'focusout', target: this, bubbles: true });
      cur = cur.parentNode;
    }
  }
  get textContent() {
    return this.childNodes.map((n) => n.textContent).join('');
  }
  set textContent(v) {
    this.childNodes = [];
    if (v !== '' && v !== null && v !== undefined) {
      const t = new FakeText(v);
      t.parentNode = this;
      this.childNodes.push(t);
    }
  }
  set innerHTML(_v) {
    this._innerHTMLAssigned = true;
    throw new Error('innerHTML assignment is forbidden');
  }
  setAttribute(name, value) {
    const k = String(name);
    const v = String(value);
    this.attributes.set(k, v);
    if (k === 'value') this.value = v;
    if (k === 'disabled') this.disabled = true;
    if (k === 'hidden') this.hidden = true;
    if (k === 'checked') this.checked = true;
    if (k.startsWith('data-')) {
      const camel = k.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
      this.dataset[camel] = v;
    }
  }
  getAttribute(name) {
    const k = String(name);
    if (k === 'disabled' && this.disabled) return '';
    if (k === 'hidden' && this.hidden) return '';
    return this.attributes.has(k) ? this.attributes.get(k) : null;
  }
  removeAttribute(name) {
    const k = String(name);
    this.attributes.delete(k);
    if (k === 'disabled') this.disabled = false;
    if (k === 'hidden') this.hidden = false;
  }
  hasAttribute(name) {
    return this.getAttribute(name) !== null;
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
      if (typeof n === 'string' || typeof n === 'number') {
        this.appendChild(new FakeText(n));
      } else if (n) {
        this.appendChild(n);
      }
    }
  }
  addEventListener(type, fn) {
    const key = String(type).toLowerCase();
    if (!this._listeners.has(key)) this._listeners.set(key, []);
    this._listeners.get(key).push(fn);
  }
  removeEventListener(type, fn) {
    const key = String(type).toLowerCase();
    const list = this._listeners.get(key);
    if (!list) return;
    const idx = list.indexOf(fn);
    if (idx >= 0) list.splice(idx, 1);
  }
  dispatchEvent(ev) {
    const event = {
      type: ev.type,
      target: this,
      currentTarget: this,
      defaultPrevented: false,
      preventDefault() { this.defaultPrevented = true; },
      stopPropagation() {},
      ...ev,
    };
    const list = this._listeners.get(String(ev.type).toLowerCase()) || [];
    for (const fn of [...list]) fn(event);
    return !event.defaultPrevented;
  }
  click() {
    if (this.disabled) return;
    this.dispatchEvent({ type: 'click' });
  }
  scrollIntoView() {
    this.scrolledIntoView = true;
    this.scrollIntoViewCalls++;
  }
  querySelectorAll(selector) {
    const out = [];
    const walk = (node) => {
      for (const c of node.childNodes) {
        if (c.nodeType === 1) {
          if (matchesSelector(c, selector)) out.push(c);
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
  closest(selector) {
    let cur = this;
    while (cur && cur.nodeType === 1) {
      if (matchesSelector(cur, selector)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
}

function installFakeDOM() {
  const root = new FakeElement('div');
  root.id = 'viewRoot';
  root._isRoot = true;
  globalThis.Node = FakeNode;
  globalThis.document = {
    activeElement: null,
    createElement: (tag) => new FakeElement(tag),
    createTextNode: (text) => new FakeText(text),
    getElementById: (id) => root.querySelector(`#${id}`),
  };
  return root;
}

function flushMicrotasks() {
  return new Promise((r) => setTimeout(r, 0));
}

function makeFixtureCompute() {
  const nowSec = Math.floor(Date.now() / 1000);
  return {
    generated_at_iso: new Date().toISOString(),
    active_leases: 2,
    stale_leases: 1,
    total_slots: 6,
    used_slots: 3,
    waitlist_count: 2,
    hosts: [
      {
        host: {
          host_id: 'host111',
          os: 'linux',
          arch: 'amd64',
          ssh_target: 'mikers@192.168.0.111',
          kind: 'lan',
          tags: ['bench', 'nvme'],
          cores: 32,
          mem_total_gb: 128,
          max_slots: 4,
          allow_exclusive: true,
          status: 'active',
        },
        effective_state: 'bench_lock',
        used_slots: 2,
        available_slots: 2,
        exclusive_held: true,
        recommended_go_p: 8,
        pressure: {
          host_id: 'host111',
          mem_avail_gb: 96.4,
          swap_pressure: 'normal',
          load1: 4.2,
          observed_at: nowSec - 15,
        },
        active_leases: [
          {
            lease_id: 'cl-active-1',
            host_id: 'host111',
            holder_agent_id: 'worker-bench',
            repo: 'tree-db/treedb',
            task_ref: 'pr:480',
            workload: 'bench',
            slots: 2,
            exclusive: true,
            state: 'active',
            expires_in_sec: 900,
            affirm_in_sec: 720,
          },
          {
            lease_id: 'cl-offer-2',
            host_id: 'host111',
            holder_agent_id: 'worker-next',
            repo: 'tree-db/treedb-repo-mcp',
            task_ref: 'issue:470',
            workload: 'go-test-race',
            slots: 1,
            exclusive: false,
            state: 'pending_ack',
            ack_in_sec: 42,
            pending_waiter_id: 'wait-offer-2',
          },
        ],
        stale_leases: [
          {
            lease_id: 'cl-stale-3',
            host_id: 'host111',
            holder_agent_id: 'ghost-agent',
            repo: 'tree-db/treedb-repo-mcp',
            task_ref: 'issue:401',
            workload: 'go-build',
            slots: 1,
            exclusive: false,
            state: 'stale',
            is_stale: true,
            stale_for_sec: 390,
          },
        ],
      },
      {
        host: {
          host_id: 'host185',
          os: 'linux',
          arch: 'amd64',
          ssh_target: 'mikers@192.168.0.185',
          kind: 'lan',
          tags: ['gpu'],
          cores: 16,
          mem_total_gb: 64,
          max_slots: 2,
          status: 'draining',
        },
        effective_state: 'draining',
        used_slots: 0,
        available_slots: 2,
        recommended_go_p: 4,
        active_leases: [],
        stale_leases: [],
      },
    ],
    waitlist: [
      {
        waiter_id: 'wait-001',
        agent_id: 'worker-alpha',
        host_id: 'host111',
        workload: 'go-test-race',
        repo: 'tree-db/treedb',
        task_ref: 'issue:501',
        slots: 1,
        exclusive: false,
        queue_position: 1,
        created_at: nowSec - 95,
      },
      {
        waiter_id: 'wait-002',
        agent_id: 'worker-beta',
        host_id: '',
        workload: 'go-build',
        repo: 'tree-db/treedb-repo-mcp',
        task_ref: 'issue:470',
        slots: 1,
        exclusive: true,
        queue_position: 2,
        created_at: nowSec - 30,
      },
    ],
  };
}

function makeFixtureLeases() {
  const nowSec = Math.floor(Date.now() / 1000);
  return {
    leases: [
      {
        resource: 'issue:470',
        repo: 'tree-db/treedb-repo-mcp',
        lease_id: 'lease-active-1',
        fence_token: 3,
        holder_agent_id: 'worker-d5',
        branch: 'feat/dash-d5',
        task_ref: '#470',
        summary: 'Implementing Compute & Leases view',
        state: 'active',
        is_stale: false,
        ttl_sec: 600,
        expires_in_sec: 420,
        heartbeat_count: 4,
        last_heartbeat_at: nowSec - 20,
      },
      {
        resource: 'pr:455',
        repo: 'tree-db/treedb-repo-mcp',
        lease_id: 'lease-stale-2',
        fence_token: 2,
        holder_agent_id: 'old-agent',
        branch: 'feat/old',
        summary: 'Stale PR work',
        state: 'stale',
        is_stale: true,
        ttl_sec: 300,
        stale_for_sec: 640,
        heartbeat_count: 1,
        last_heartbeat_at: nowSec - 940,
      },
      {
        resource: 'file:README.md',
        repo: 'tree-db/treedb',
        lease_id: 'lease-stale-3',
        fence_token: 1,
        holder_agent_id: 'docs-bot',
        summary: 'Stale docs lock',
        state: 'stale',
        is_stale: true,
        ttl_sec: 300,
        stale_for_sec: 120,
        heartbeat_count: 1,
        last_heartbeat_at: nowSec - 420,
      },
      {
        resource: 'issue:owner-1',
        repo: 'tree-db/treedb-repo-mcp',
        lease_id: 'lease-owner-4',
        fence_token: 1,
        holder_agent_id: 'owner',
        summary: 'Owner held lease',
        state: 'active',
        is_stale: false,
        ttl_sec: 600,
        expires_in_sec: 500,
        heartbeat_count: 2,
        last_heartbeat_at: nowSec - 10,
      },
    ],
    summary: {
      active_count: 2,
      stale_count: 2,
      open_count: 4,
      total_count: 6,
    },
  };
}

function createHarness({ computeData = makeFixtureCompute(), leasesData = makeFixtureLeases(), state = {}, postImpl, getImpl } = {}) {
  const root = installFakeDOM();
  const calls = { batch: [], post: [], get: [], toasts: [], searchSummary: [], pauseRegs: 0, overviewRefreshes: 0 };

  const ctx = {
    root,
    state: {
      view: 'compute',
      subview: '',
      repo: '',
      window: '24h',
      search: '',
      anchor: '',
      params: {},
      ...state,
    },
    api: {
      async batch(requests) {
        calls.batch.push(requests);
        const results = {};
        for (const req of requests) {
          if (req.id === 'compute') {
            results.compute = { status: 200, body: structuredClone(computeData) };
          } else if (req.id === 'leases') {
            results.leases = { status: 200, body: structuredClone(leasesData) };
          }
        }
        return { elapsed_ms: 5, count: requests.length, results };
      },
      async get(path) {
        calls.get.push(path);
        if (getImpl) return getImpl(path);
        if (path.startsWith('/api/leases')) return structuredClone(leasesData);
        return {};
      },
      async post(path, body) {
        calls.post.push({ path, body });
        if (postImpl) return postImpl(path, body);
        return { ok: true, released: true, cancelled: true };
      },
      async del() {
        return { ok: true };
      },
    },
    ui: {
      ...components,
      emitToast(msg, tone) {
        calls.toasts.push({ msg, tone });
      },
      setSearchSummary(shown, total, unit) {
        calls.searchSummary.push({ shown, total, unit });
      },
      refreshOverview() {
        calls.overviewRefreshes++;
      },
      pauseAutoRefreshWhileEditing(formEl) {
        calls.pauseRegs++;
        return () => {};
      },
    },
  };

  return { root, ctx, calls };
}

test('compute module exports required metadata and renders all 3 panels via single batch call', async () => {
  assert.equal(computeView.id, 'compute');
  assert.equal(computeView.title, 'Compute & Leases');
  assert.ok(computeView.searchPlaceholder);

  const { root, ctx, calls } = createHarness();
  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  assert.equal(calls.batch.length, 1);
  assert.deepEqual(
    calls.batch[0].map((r) => r.id),
    ['compute', 'leases'],
  );
  assert.equal(calls.batch[0][0].path, '/api/compute');
  assert.ok(calls.batch[0][1].path.startsWith('/api/leases'));

  assert.ok(root.querySelector('#computePoolPanel'), 'missing #computePoolPanel');
  assert.ok(root.querySelector('#computeWaitlistPanel'), 'missing #computeWaitlistPanel');
  assert.ok(root.querySelector('#leasesPanel'), 'missing #leasesPanel');

  // Verify host cards, slot counts, exclusive badge, 20m affirm countdown, stale lease, and host actions
  const poolText = root.querySelector('#computePoolPanel').textContent;
  assert.match(poolText, /host111/);
  assert.match(poolText, /2\/4/);
  assert.match(poolText, /EXCL/);
  assert.match(poolText, /worker-bench/);
  assert.match(poolText, /affirm/i);
  assert.match(poolText, /ghost-agent/);
  assert.match(poolText, /Dismiss/);

  computeView.unmount(ctx);
});

test('Compute Pool lease release uses force:false for stale and inline confirm -> force:true for active', async () => {
  const { root, ctx, calls } = createHarness();
  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  // 1. Stale compute lease: direct POST with force: false
  const staleBtn = root.querySelector('button[data-action="release-compute-lease"][data-lease-id="cl-stale-3"]');
  assert.ok(staleBtn, 'expected stale compute lease release button');
  staleBtn.click();
  await flushMicrotasks();

  assert.equal(calls.post.length, 1);
  assert.equal(calls.post[0].path, '/api/compute/leases/release');
  assert.deepEqual(calls.post[0].body, {
    lease_id: 'cl-stale-3',
    agent_id: 'owner',
    force: false,
  });

  // 2. Active compute lease: first click opens inline confirmation (does NOT POST yet)
  const activeBtn = root.querySelector('button[data-action="release-compute-lease"][data-lease-id="cl-active-1"]');
  assert.ok(activeBtn, 'expected active compute lease release button');
  activeBtn.click();
  await flushMicrotasks();
  assert.equal(calls.post.length, 1, 'active lease release must require inline confirmation first');

  const confirmBtn = root.querySelector('button[data-action="confirm-release-compute-lease"][data-lease-id="cl-active-1"]');
  assert.ok(confirmBtn, 'expected inline confirm button for active compute lease');
  confirmBtn.click();
  await flushMicrotasks();

  assert.equal(calls.post.length, 2);
  assert.equal(calls.post[1].path, '/api/compute/leases/release');
  assert.deepEqual(calls.post[1].body, {
    lease_id: 'cl-active-1',
    agent_id: 'owner',
    force: true,
  });

  computeView.unmount(ctx);
});

test('Compute Pool host Drain/Activate and Remove (always requires inline confirm, even with 0 active leases)', async () => {
  const { root, ctx, calls } = createHarness();
  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  // Drain active host111
  const drainBtn = root.querySelector('button[data-action="toggle-host-status"][data-host-id="host111"]');
  assert.ok(drainBtn);
  drainBtn.click();
  await flushMicrotasks();
  assert.equal(calls.post[0].path, '/api/compute/hosts/status');
  assert.deepEqual(calls.post[0].body, { host_id: 'host111', status: 'draining' });

  // Remove host111 (has active leases -> must confirm inline)
  const removeBtn = root.querySelector('button[data-action="remove-host"][data-host-id="host111"]');
  assert.ok(removeBtn);
  removeBtn.click();
  await flushMicrotasks();
  assert.equal(calls.post.length, 1, 'removing host with active leases must confirm inline');

  const confirmRemove = root.querySelector('button[data-action="confirm-remove-host"][data-host-id="host111"]');
  assert.ok(confirmRemove);
  confirmRemove.click();
  await flushMicrotasks();
  assert.equal(calls.post.length, 2);
  assert.equal(calls.post[1].path, '/api/compute/hosts/remove');
  assert.deepEqual(calls.post[1].body, { host_id: 'host111' });

  // Remove host185 (has 0 active leases -> must STILL confirm inline)
  const removeIdleBtn = root.querySelector('button[data-action="remove-host"][data-host-id="host185"]');
  assert.ok(removeIdleBtn);
  removeIdleBtn.click();
  await flushMicrotasks();
  assert.equal(calls.post.length, 2, 'removing host with 0 active leases must still require inline confirmation');

  const confirmRemoveIdle = root.querySelector('button[data-action="confirm-remove-host"][data-host-id="host185"]');
  assert.ok(confirmRemoveIdle, 'expected inline confirm button for idle host removal');
  confirmRemoveIdle.click();
  await flushMicrotasks();
  assert.equal(calls.post.length, 3);
  assert.equal(calls.post[2].path, '/api/compute/hosts/remove');
  assert.deepEqual(calls.post[2].body, { host_id: 'host185' });

  computeView.unmount(ctx);
});

test('FIFO Waitlist cancels queued waiters via /api/compute/waitlist/cancel and releases pending_ack offers via /api/compute/leases/release', async () => {
  const { root, ctx, calls } = createHarness();
  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  const waitlistEl = root.querySelector('#computeWaitlistPanel');
  const text = waitlistEl.textContent;
  assert.match(text, /Waiting for a host/);
  assert.doesNotMatch(text, /FIFO/);
  assert.match(text, /worker-alpha/);
  assert.match(text, /wait-001/);
  assert.match(text, /auto/);
  assert.match(text, /pending_ack|offer/i);
  assert.match(text, /worker-next/);

  // 1. Queued waiter -> POST /api/compute/waitlist/cancel { waiter_id }
  const cancelBtn = root.querySelector('button[data-action="cancel-waiter"][data-waiter-id="wait-001"]');
  assert.ok(cancelBtn, 'expected waiter cancel button');
  cancelBtn.click();
  await flushMicrotasks();

  assert.equal(calls.post.length, 1);
  assert.equal(calls.post[0].path, '/api/compute/waitlist/cancel');
  assert.deepEqual(calls.post[0].body, { waiter_id: 'wait-001' });

  // 2. pending_ack offer -> Release Offer button -> inline confirm -> POST /api/compute/leases/release { lease_id, agent_id: 'owner', force: true }
  const offerCancelBtn = root.querySelector('button[data-action="cancel-waiter"][data-waiter-id="wait-offer-2"]');
  assert.equal(offerCancelBtn, null, 'pending_ack offer must not render waitlist cancel button');

  const releaseOfferBtn = root.querySelector('button[data-action="release-offer"][data-lease-id="cl-offer-2"]');
  assert.ok(releaseOfferBtn, 'expected Release Offer button for pending_ack offer');
  assert.match(releaseOfferBtn.textContent, /Release Offer/);
  releaseOfferBtn.click();
  await flushMicrotasks();
  assert.equal(calls.post.length, 1, 'Release Offer must prompt inline confirmation before POSTing');

  const confirmOfferBtn = root.querySelector('button[data-action="confirm-release-offer"][data-lease-id="cl-offer-2"]');
  assert.ok(confirmOfferBtn, 'expected inline confirm button for Release Offer');
  confirmOfferBtn.click();
  await flushMicrotasks();

  assert.equal(calls.post.length, 2);
  assert.equal(calls.post[1].path, '/api/compute/leases/release');
  assert.deepEqual(calls.post[1].body, {
    lease_id: 'cl-offer-2',
    agent_id: 'owner',
    force: true,
  });

  computeView.unmount(ctx);
});

test('Cooperative Leases: retire uses POST /api/leases/override with release_only:true (409 -> force:true), owner uses /api/leases/release', async () => {
  let overrideCalls = 0;
  const { root, ctx, calls } = createHarness({
    postImpl: async (path, body) => {
      if (path === '/api/leases/override') {
        overrideCalls++;
        if (body.resource === 'issue:470' && !body.force) {
          throw new ApiError(409, 'lease is active; pass force=true');
        }
      }
      return { ok: true, released: true, overridden: true };
    },
  });

  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  // 1. Retiring another agent's active lease -> POST /api/leases/override { ..., force: false, release_only: true } -> 409 -> inline confirm -> force: true
  const retireBtn = root.querySelector('button[data-action="retire-lease"][data-resource="issue:470"]');
  assert.ok(retireBtn, 'expected retire button on non-owner lease');
  retireBtn.click();
  await flushMicrotasks();

  assert.equal(calls.post[0].path, '/api/leases/override');
  assert.deepEqual(calls.post[0].body, {
    resource: 'issue:470',
    repo: 'tree-db/treedb-repo-mcp',
    agent_id: 'owner',
    reason: 'released via dashboard',
    force: false,
    release_only: true,
  });

  const confirmForceRetire = root.querySelector('button[data-action="confirm-force-retire"][data-resource="issue:470"]');
  assert.ok(confirmForceRetire, 'expected inline force-retire confirm button after 409');
  confirmForceRetire.click();
  await flushMicrotasks();

  assert.equal(calls.post[1].path, '/api/leases/override');
  assert.deepEqual(calls.post[1].body, {
    resource: 'issue:470',
    repo: 'tree-db/treedb-repo-mcp',
    agent_id: 'owner',
    reason: 'released via dashboard',
    force: true,
    release_only: true,
  });

  // 2. Owner-held lease uses POST /api/leases/release strictly
  const ownerReleaseBtn = root.querySelector('button[data-action="release-own-lease"][data-resource="issue:owner-1"]');
  assert.ok(ownerReleaseBtn, 'expected own-lease release button for owner');
  ownerReleaseBtn.click();
  await flushMicrotasks();

  assert.equal(calls.post[2].path, '/api/leases/release');
  assert.equal(calls.post[2].body.resource, 'issue:owner-1');
  assert.equal(calls.post[2].body.agent_id, 'owner');
  assert.equal(overrideCalls, 2);

  computeView.unmount(ctx);
});

test('Cooperative Leases: Override flow handles 409 -> inline force:true without release_only', async () => {
  const { root, ctx, calls } = createHarness({
    postImpl: async (path, body) => {
      if (path === '/api/leases/override' && !body.force) {
        throw new ApiError(409, 'active lease requires force=true');
      }
      return { ok: true, overridden: true };
    },
  });

  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  const overrideBtn = root.querySelector('button[data-action="start-override-lease"][data-resource="issue:470"]');
  assert.ok(overrideBtn);
  overrideBtn.click();
  await flushMicrotasks();

  const submitOverride = root.querySelector('button[data-action="submit-override-lease"][data-resource="issue:470"]');
  assert.ok(submitOverride);
  submitOverride.click();
  await flushMicrotasks();

  assert.equal(calls.post[0].path, '/api/leases/override');
  assert.equal(calls.post[0].body.force, false);
  assert.equal(calls.post[0].body.release_only, undefined);
  assert.ok(calls.post[0].body.reason.length > 0);

  const forceBtn = root.querySelector('button[data-action="confirm-force-override"][data-resource="issue:470"]');
  assert.ok(forceBtn, 'expected inline force override button on 409');
  forceBtn.click();
  await flushMicrotasks();

  assert.equal(calls.post[1].path, '/api/leases/override');
  assert.equal(calls.post[1].body.force, true);
  assert.equal(calls.post[1].body.release_only, undefined);

  computeView.unmount(ctx);
});

test('Cooperative Leases: Release All Stale iterates via override release_only:true and reports partial failures', async () => {
  const { root, ctx, calls } = createHarness({
    postImpl: async (path, body) => {
      if (path === '/api/leases/override' && body.resource === 'file:README.md') {
        throw new ApiError(500, 'disk busy');
      }
      return { ok: true, released: true };
    },
  });

  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  const releaseAllBtn = root.querySelector('button[data-action="release-all-stale"]');
  assert.ok(releaseAllBtn, 'expected Release All Stale button');
  assert.match(releaseAllBtn.textContent, /Retire Abandoned \(2\)/);

  releaseAllBtn.click();
  await flushMicrotasks();

  const overridePosts = calls.post.filter((c) => c.path === '/api/leases/override');
  assert.equal(overridePosts.length, 2);
  for (const p of overridePosts) {
    assert.equal(p.body.agent_id, 'owner');
    assert.equal(p.body.force, false);
    assert.equal(p.body.release_only, true);
    assert.equal(p.body.reason, 'stale lease cleanup via dashboard');
  }

  const panelText = root.querySelector('#leasesPanel').textContent;
  assert.match(panelText, /Released 1 of 2 stale leases/);
  assert.match(panelText, /disk busy/);
  assert.ok(
    calls.get.some((p) => p.includes('/api/leases?') && p.includes('status=stale') && p.includes('limit=500')),
    `expected GET /api/leases?status=stale&limit=500, got ${JSON.stringify(calls.get)}`,
  );

  computeView.unmount(ctx);
});

test('Cooperative Leases: Release All Stale preserves holder (agent_id) filter and only releases matching holder', async () => {
  const nowSec = Math.floor(Date.now() / 1000);
  const allLeases = [
    {
      resource: 'issue:alice-1',
      repo: 'tree-db/treedb-repo-mcp',
      lease_id: 'lease-alice-1',
      fence_token: 1,
      holder_agent_id: 'alice',
      summary: 'Alice stale work',
      state: 'stale',
      is_stale: true,
      ttl_sec: 300,
      stale_for_sec: 400,
      heartbeat_count: 1,
      last_heartbeat_at: nowSec - 700,
    },
    {
      resource: 'issue:bob-1',
      repo: 'tree-db/treedb-repo-mcp',
      lease_id: 'lease-bob-1',
      fence_token: 1,
      holder_agent_id: 'bob',
      summary: 'Bob stale work',
      state: 'stale',
      is_stale: true,
      ttl_sec: 300,
      stale_for_sec: 500,
      heartbeat_count: 1,
      last_heartbeat_at: nowSec - 800,
    },
  ];
  const leasesData = {
    leases: allLeases,
    summary: { active_count: 0, stale_count: 2, open_count: 2, total_count: 2 },
  };

  const { root, ctx, calls } = createHarness({
    leasesData,
    getImpl: async (path) => {
      const qs = new URLSearchParams(path.split('?')[1] || '');
      const agentFilter = qs.get('agent_id') || '';
      const filtered = agentFilter
        ? allLeases.filter((l) => l.holder_agent_id === agentFilter)
        : allLeases;
      return { leases: structuredClone(filtered) };
    },
  });

  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  // Set holder filter to "alice"
  const holderInputs = root.querySelectorAll('#leasesPanel input.lease-filter-input');
  const holderInput = holderInputs.find((inp) => inp.getAttribute('placeholder')?.includes('holder'));
  assert.ok(holderInput, 'expected holder filter input');
  holderInput.value = 'alice';
  holderInput.dispatchEvent({ type: 'change' });
  await flushMicrotasks();

  const releaseAllBtn = root.querySelector('button[data-action="release-all-stale"]');
  assert.ok(releaseAllBtn, 'expected Release All Stale button');
  releaseAllBtn.click();
  await flushMicrotasks();

  const staleGet = calls.get.find((p) => p.startsWith('/api/leases?') && p.includes('status=stale'));
  assert.ok(staleGet, 'expected explicit GET /api/leases?status=stale call');
  assert.ok(staleGet.includes('limit=500'), `expected limit=500 in ${staleGet}`);
  assert.ok(staleGet.includes('agent_id=alice'), `expected agent_id=alice in ${staleGet}`);

  const overridePosts = calls.post.filter((c) => c.path === '/api/leases/override');
  assert.equal(overridePosts.length, 1, 'must only release alice stale lease');
  assert.equal(overridePosts[0].body.resource, 'issue:alice-1');

  computeView.unmount(ctx);
});

test('Deep-link params.status=stale selects stale filter, highlights Release All Stale, and scrolls to #leasesPanel only once', async () => {
  const { root, ctx, calls } = createHarness({
    state: { params: { status: 'stale' } },
  });

  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  assert.ok(calls.batch[0][1].path.includes('status=stale'), `expected status=stale in ${calls.batch[0][1].path}`);
  const leasesPanel = root.querySelector('#leasesPanel');
  assert.equal(leasesPanel.scrolledIntoView, true);
  assert.equal(leasesPanel.scrollIntoViewCalls, 1);

  const stalePill = root.querySelector('button[data-lease-status="stale"]');
  assert.equal(stalePill.getAttribute('aria-pressed'), 'true');

  const releaseAllBtn = root.querySelector('button[data-action="release-all-stale"]');
  assert.ok(releaseAllBtn);
  assert.equal(releaseAllBtn.getAttribute('data-highlight'), 'true');

  // Subsequent 15s polling refresh must NOT scroll again, while keeping the button highlighted
  await computeView.refresh(ctx);
  assert.equal(leasesPanel.scrollIntoViewCalls, 1, 'polling refresh must not repeatedly scrollIntoView');
  const releaseAllBtnAfter = root.querySelector('button[data-action="release-all-stale"]');
  assert.equal(releaseAllBtnAfter.getAttribute('data-highlight'), 'true');

  computeView.unmount(ctx);
});

test('Global search filters across hosts, waitlist, and cooperative leases and updates search summary', async () => {
  const { root, ctx, calls } = createHarness();
  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  ctx.state.search = 'worker-alpha';
  computeView.onSearch(ctx, 'worker-alpha');

  const lastSummary = calls.searchSummary[calls.searchSummary.length - 1];
  assert.ok(lastSummary);
  assert.equal(lastSummary.unit, 'items');
  assert.ok(lastSummary.shown < lastSummary.total, 'expected search to narrow shown items');
  assert.match(root.querySelector('#computeWaitlistPanel').textContent, /worker-alpha/);

  computeView.unmount(ctx);
});

test('XSS payloads in host, lease, and waiter fields are rendered strictly as escaped text nodes', async () => {
  const xss = '<img src=x onerror=alert(1)><script>evil()</script>';
  const comp = makeFixtureCompute();
  comp.hosts[0].host.notes = xss;
  comp.hosts[0].active_leases[0].task_ref = xss;
  comp.waitlist[0].task_ref = xss;
  const leases = makeFixtureLeases();
  leases.leases[0].summary = xss;

  const { root, ctx } = createHarness({ computeData: comp, leasesData: leases });
  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  assert.equal(root.querySelectorAll('script').length, 0, 'no <script> elements allowed');
  assert.equal(root.querySelectorAll('img').length, 0, 'no <img> elements allowed');
  assert.ok(root.textContent.includes(xss), 'raw text should be safely preserved as textContent');

  computeView.unmount(ctx);
});

test('Register Host and Claim Lease slide-down forms pause auto-refresh and POST exact payloads', async () => {
  const { root, ctx, calls } = createHarness();
  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  // Open Register Host form
  const regToggle = root.querySelector('button[data-action="toggle-register-host"]');
  assert.ok(regToggle);
  regToggle.click();
  assert.equal(calls.pauseRegs, 1, 'Register Host form must call pauseAutoRefreshWhileEditing');

  const regForm = root.querySelector('#computePoolPanel form');
  assert.ok(regForm);
  regForm.querySelector('input[name="host_id"]').value = 'host171';
  regForm.querySelector('input[name="ssh_target"]').value = 'mikers@192.168.0.171';
  regForm.querySelector('input[name="tags"]').value = 'linux, go';
  regForm.dispatchEvent({ type: 'submit' });
  await flushMicrotasks();

  assert.equal(calls.post[0].path, '/api/compute/hosts');
  assert.equal(calls.post[0].body.host_id, 'host171');
  assert.equal(calls.post[0].body.ssh_target, 'mikers@192.168.0.171');
  assert.deepEqual(calls.post[0].body.tags, ['linux', 'go']);

  // Open Claim Lease form
  const claimToggle = root.querySelector('button[data-action="toggle-claim-lease"]');
  assert.ok(claimToggle);
  claimToggle.click();
  assert.equal(calls.pauseRegs, 2, 'Claim Lease form must call pauseAutoRefreshWhileEditing');

  const claimForm = root.querySelector('#leasesPanel form');
  assert.ok(claimForm);
  claimForm.querySelector('input[name="resource"]').value = 'issue:999';
  claimForm.querySelector('input[name="repo"]').value = 'tree-db/treedb-repo-mcp';
  claimForm.querySelector('input[name="summary"]').value = 'Investigating issue 999';
  claimForm.dispatchEvent({ type: 'submit' });
  await flushMicrotasks();

  assert.equal(calls.post[1].path, '/api/leases/acquire');
  assert.equal(calls.post[1].body.resource, 'issue:999');
  assert.equal(calls.post[1].body.repo, 'tree-db/treedb-repo-mcp');
  assert.equal(calls.post[1].body.agent_id, 'owner');
  assert.equal(calls.post[1].body.summary, 'Investigating issue 999');

  computeView.unmount(ctx);
});

test('Non-destructive inline error banner preserves loaded data on refresh failure and status pills refetch', async () => {
  const { root, ctx, calls } = createHarness();
  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  // Switch status filter pill to released
  const releasedPill = root.querySelector('button[data-lease-status="released"]');
  assert.ok(releasedPill);
  releasedPill.click();
  await flushMicrotasks();
  assert.ok(calls.batch[calls.batch.length - 1][1].path.includes('status=released'));

  // Simulate subsequent batch failure: previously loaded host111 data must stay rendered + error banner shown
  ctx.api.batch = async () => {
    throw new Error('upstream timeout');
  };
  await computeView.refresh(ctx);

  assert.match(root.querySelector('#computePoolPanel').textContent, /host111/, 'existing host data preserved');
  const banner = root.querySelector('.compute-error-banner');
  assert.ok(banner, 'expected non-destructive inline error banner');
  assert.match(banner.textContent, /upstream timeout/);

  computeView.unmount(ctx);
});

test('Closing or submitting Register Host / Claim Lease forms cleans up editPauseDepth and per-form listeners', async () => {
  const { root, ctx } = createHarness();
  let editPauseDepth = 0;
  let activeCleanups = 0;
  ctx.ui.pauseAutoRefreshWhileEditing = (formEl) => {
    const onFocusIn = () => { editPauseDepth++; };
    const onFocusOut = () => { editPauseDepth = Math.max(0, editPauseDepth - 1); };
    formEl.addEventListener('focusin', onFocusIn);
    formEl.addEventListener('focusout', onFocusOut);
    activeCleanups++;
    return () => {
      activeCleanups--;
      formEl.removeEventListener('focusin', onFocusIn);
      formEl.removeEventListener('focusout', onFocusOut);
    };
  };

  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  // 1. Open Register Host form, focus an input, then close via Cancel
  root.querySelector('button[data-action="toggle-register-host"]').click();
  const hostInput = root.querySelector('#computePoolPanel form input[name="host_id"]');
  assert.ok(hostInput);
  hostInput.focus();
  assert.equal(editPauseDepth, 1, 'focusing input inside Register Host form must increment editPauseDepth');
  assert.equal(activeCleanups, 1);

  const cancelRegBtn = root.querySelectorAll('#computePoolPanel form button').find((b) => b.textContent === 'Cancel');
  assert.ok(cancelRegBtn);
  cancelRegBtn.click();
  assert.equal(editPauseDepth, 0, 'canceling Register Host form must release editPauseDepth');
  assert.equal(activeCleanups, 0, 'canceling Register Host form must invoke per-form cleanup immediately');

  // 2. Re-open Register Host form, focus input with a non-bubbling blur (fallback path), and submit
  root.querySelector('button[data-action="toggle-register-host"]').click();
  const regForm = root.querySelector('#computePoolPanel form');
  const hostInput2 = regForm.querySelector('input[name="host_id"]');
  hostInput2.value = 'host200';
  hostInput2.focus();
  assert.equal(editPauseDepth, 1);
  // Simulate a blur() that fails to fire focusout to verify synthetic focusout fallback
  hostInput2.blur = () => {};
  regForm.dispatchEvent({ type: 'submit' });
  await flushMicrotasks();
  assert.equal(editPauseDepth, 0, 'submitting Register Host form must release editPauseDepth even via focusout fallback');
  assert.equal(activeCleanups, 0, 'submitting Register Host form must clean up per-form listener');

  // 3. Open Claim Lease form, focus input, then unmount directly
  root.querySelector('button[data-action="toggle-claim-lease"]').click();
  const resInput = root.querySelector('#leasesPanel form input[name="resource"]');
  assert.ok(resInput);
  resInput.focus();
  assert.equal(editPauseDepth, 1);
  assert.equal(activeCleanups, 1);

  computeView.unmount(ctx);
  assert.equal(editPauseDepth, 0, 'unmounting with focused Claim Lease form must release editPauseDepth');
  assert.equal(activeCleanups, 0, 'unmounting must clean up per-form listener');
});

test('Async mutation completions are ignored after unmount/remount', async () => {
  let resolveStatusPost;
  let rejectRetirePost;
  let resolveStaleGet;
  const { root, ctx, calls } = createHarness({
    postImpl: async (path) => {
      if (path === '/api/compute/hosts/status') {
        return new Promise((resolve) => { resolveStatusPost = resolve; });
      }
      if (path === '/api/leases/override') {
        return new Promise((_, reject) => { rejectRetirePost = reject; });
      }
      return { ok: true };
    },
    getImpl: async (path) => {
      if (path.includes('status=stale')) {
        return new Promise((resolve) => { resolveStaleGet = resolve; });
      }
      return { leases: [] };
    },
  });

  await computeView.mount(ctx);
  await computeView.refresh(ctx);

  // Trigger 3 in-flight mutations: host status, cooperative lease retire (will 409), and release-all-stale
  root.querySelector('button[data-action="toggle-host-status"][data-host-id="host111"]').click();
  root.querySelector('button[data-action="retire-lease"][data-resource="issue:470"]').click();
  root.querySelector('button[data-action="release-all-stale"]').click();
  await flushMicrotasks();

  const batchCountBeforeUnmount = calls.batch.length;
  const toastCountBeforeUnmount = calls.toasts.length;
  const overviewCountBeforeUnmount = calls.overviewRefreshes;

  // Unmount and remount with a fresh harness/context
  computeView.unmount(ctx);
  const fresh = createHarness();
  await computeView.mount(fresh.ctx);
  await computeView.refresh(fresh.ctx);
  const freshBatchBefore = fresh.calls.batch.length;

  // Now settle all 3 old in-flight promises
  resolveStatusPost({ ok: true });
  rejectRetirePost(new ApiError(409, 'active lease requires force=true'));
  resolveStaleGet({ leases: makeFixtureLeases().leases.filter((l) => l.is_stale) });
  await flushMicrotasks();

  assert.equal(calls.batch.length, batchCountBeforeUnmount, 'stale mutation must not refresh old ctx');
  assert.equal(calls.toasts.length, toastCountBeforeUnmount, 'stale mutation must not emit toasts on old ctx');
  assert.equal(calls.overviewRefreshes, overviewCountBeforeUnmount, 'stale mutation must not refreshOverview on old ctx');
  assert.equal(fresh.calls.batch.length, freshBatchBefore, 'stale mutation must not trigger refresh on remounted view');
  assert.equal(
    fresh.root.querySelector('button[data-action="confirm-force-retire"]'),
    null,
    'stale 409 error must not inject pendingConfirm into remounted view',
  );
  assert.equal(fresh.calls.post.length, 0, 'stale runReleaseAllStale must not POST after unmount');

  computeView.unmount(fresh.ctx);
});
