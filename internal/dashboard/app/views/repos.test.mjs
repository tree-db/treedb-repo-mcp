import test from 'node:test';
import assert from 'node:assert/strict';

import * as components from '../components.js';
import { ApiError } from '../api.js';
import reposView from './repos.js';

// Lightweight pure-Node DOM harness (zero external dependencies) supporting
// HTML + SVG createElementNS, selectors, form inputs, and event dispatch.
function installFakeDOM() {
  class FakeNode {
    constructor(nodeType, tagName = '', namespaceURI = null) {
      this.nodeType = nodeType;
      this.tagName = tagName;
      this.namespaceURI = namespaceURI;
      this.parentNode = null;
      this.childNodes = [];
      this.attributes = new Map();
      this.listeners = new Map();
      this.dataset = new Proxy({}, {
        ownKeys: () => [...this.attributes.keys()].filter((k) => k.startsWith('data-')).map((k) => k.slice(5).replace(/-([a-z])/g, (_, ch) => ch.toUpperCase())),
        getOwnPropertyDescriptor: (target, k) => ({ value: this.dataset[k], enumerable: true, configurable: true }),
        get: (_, prop) => {
          const attr = 'data-' + String(prop).replace(/[A-Z]/g, (m) => '-' + m.toLowerCase());
          return this.attributes.get(attr);
        },
        set: (_, prop, val) => {
          const attr = 'data-' + String(prop).replace(/[A-Z]/g, (m) => '-' + m.toLowerCase());
          this.attributes.set(attr, String(val));
          return true;
        },
      });
      this.style = {};
      this._textContent = '';
      this.value = '';
      this.checked = false;
      this.disabled = false;
      this.hidden = false;
    }

    get isConnected() {
      return Boolean(this.parentNode);
    }

    get className() {
      return this.attributes.get('class') || '';
    }

    set className(v) {
      this.attributes.set('class', String(v || ''));
    }

    get id() {
      return this.attributes.get('id') || '';
    }

    set id(v) {
      this.attributes.set('id', String(v || ''));
    }

    get title() {
      return this.attributes.get('title') || '';
    }

    set title(v) {
      this.attributes.set('title', String(v || ''));
    }

    get href() {
      return this.attributes.get('href') || '';
    }

    set href(v) {
      this.attributes.set('href', String(v || ''));
    }

    get type() {
      return this.attributes.get('type') || '';
    }

    set type(v) {
      this.attributes.set('type', String(v || ''));
    }

    get textContent() {
      if (this.nodeType === 3) return this._textContent;
      return this.childNodes.map((c) => c.textContent).join('');
    }

    set textContent(val) {
      const str = String(val ?? '');
      if (this.nodeType === 3) {
        this._textContent = str;
        return;
      }
      this.childNodes = [];
      if (str !== '') {
        const tn = new FakeNode(3);
        tn._textContent = str;
        tn.parentNode = this;
        this.childNodes.push(tn);
      }
    }

    setAttribute(k, v) {
      const val = String(v);
      this.attributes.set(k, val);
      if (k === 'disabled') this.disabled = true;
      if (k === 'hidden') this.hidden = true;
      if (k === 'value') this.value = val;
      if (k === 'checked') this.checked = true;
      if (k.startsWith('data-')) {
        const dk = k.slice(5).replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
        this.dataset[dk] = val;
      }
    }

    getAttribute(k) {
      if (k === 'disabled' && this.disabled) return '';
      if (k === 'hidden' && this.hidden) return '';
      return this.attributes.has(k) ? this.attributes.get(k) : null;
    }

    removeAttribute(k) {
      this.attributes.delete(k);
      if (k === 'disabled') this.disabled = false;
      if (k === 'hidden') this.hidden = false;
    }

    appendChild(child) {
      if (!child) return child;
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
      for (const n of nodes) {
        if (typeof n === 'string') {
          const tn = new FakeNode(3);
          tn._textContent = n;
          this.appendChild(tn);
        } else if (n) {
          this.appendChild(n);
        }
      }
    }

    remove() {
      if (!this.parentNode) return;
      const idx = this.parentNode.childNodes.indexOf(this);
      if (idx >= 0) this.parentNode.childNodes.splice(idx, 1);
      this.parentNode = null;
    }

    contains(node) {
      for (let cur = node; cur; cur = cur.parentNode) if (cur === this) return true;
      return false;
    }

    addEventListener(type, fn) {
      const list = this.listeners.get(type) || [];
      list.push(fn);
      this.listeners.set(type, list);
    }

    removeEventListener(type, fn) {
      const list = this.listeners.get(type) || [];
      const idx = list.indexOf(fn);
      if (idx >= 0) list.splice(idx, 1);
    }

    dispatchEvent(ev) {
      const event = typeof ev === 'string' ? { type: ev } : ev;
      event.target = event.target || this;
      event.preventDefault = event.preventDefault || (() => { event.defaultPrevented = true; });
      event.stopPropagation = event.stopPropagation || (() => { event._stopped = true; });
      let cur = this;
      while (cur) {
        event.currentTarget = cur;
        const list = cur.listeners.get(event.type) || [];
        for (const fn of [...list]) fn(event);
        if (event._stopped) break;
        cur = cur.parentNode;
      }
      return !event.defaultPrevented;
    }

    click() {
      if (this.disabled) return;
      this.dispatchEvent({ type: 'click' });
    }

    matches(selector) {
      if (this.nodeType !== 1) return false;
      const parts = selector.split(',').map((s) => s.trim()).filter(Boolean);
      return parts.some((sel) => matchSimpleSelector(this, sel));
    }

    querySelectorAll(selector) {
      const out = [];
      const walk = (node) => {
        for (const child of node.childNodes) {
          if (child.nodeType === 1) {
            if (child.matches(selector)) out.push(child);
            walk(child);
          }
        }
      };
      walk(this);
      return out;
    }

    querySelector(selector) {
      return this.querySelectorAll(selector)[0] || null;
    }

    focus() { document.activeElement = this; }
    getBoundingClientRect() { return { top: 0, bottom: 20, left: 0, right: 40 }; }
    scrollIntoView() {}
    closest(selector) {
      let cur = this;
      while (cur && cur.nodeType === 1) {
        if (cur.matches(selector)) return cur;
        cur = cur.parentNode;
      }
      return null;
    }
  }

  function matchSimpleSelector(node, sel) {
    // Supports tag, #id, .class, [attr], [attr="val"], and combinations thereof.
    const tokens = sel.match(/(?:^[a-zA-Z0-9_-]+|#[a-zA-Z0-9_-]+|\.[a-zA-Z0-9_-]+|\[[^\]]+\])/g);
    if (!tokens || tokens.join('') !== sel) return false;
    for (const tok of tokens) {
      if (tok.startsWith('#')) {
        if (node.id !== tok.slice(1)) return false;
      } else if (tok.startsWith('.')) {
        const cls = node.className.split(/\s+/).filter(Boolean);
        if (!cls.includes(tok.slice(1))) return false;
      } else if (tok.startsWith('[')) {
        const inner = tok.slice(1, -1);
        const eq = inner.indexOf('=');
        if (eq < 0) {
          if (node.getAttribute(inner) === null) return false;
        } else {
          const k = inner.slice(0, eq).trim();
          const v = inner.slice(eq + 1).trim().replace(/^["']|["']$/g, '');
          if (node.getAttribute(k) !== v) return false;
        }
      } else {
        if (node.tagName.toLowerCase() !== tok.toLowerCase()) return false;
      }
    }
    return true;
  }

  globalThis.Node = FakeNode;
  globalThis.document = {
    querySelector: () => null,
    createElement(tag) {
      return new FakeNode(1, String(tag).toUpperCase(), 'http://www.w3.org/1999/xhtml');
    },
    createElementNS(ns, tag) {
      return new FakeNode(1, String(tag), ns);
    },
    createTextNode(text) {
      const n = new FakeNode(3);
      n._textContent = String(text ?? '');
      return n;
    },
  };
  return FakeNode;
}

function createHarness({
  stateOverrides = {},
  getImpl = async () => ({}),
  postImpl = async () => ({ ok: true }),
  delImpl = async () => ({ ok: true }),
  batchImpl = null,
} = {}) {
  installFakeDOM();
  const root = document.createElement('div');
  const calls = { get: [], post: [], del: [], batch: [] };
  const toasts = [];
  const subviews = [];
  const navigations = [];
  const searchSummaries = [];
  let editPauseRegistrations = 0;
  let overviewRefreshes = 0;

  const state = {
    view: 'repos',
    subview: 'list',
    repo: '',
    window: '24h',
    search: '',
    mode: 'multi-repo',
    allowRepoAdmin: true,
    overview: {
      mode: 'multi-repo',
      allow_repo_admin: true,
    },
    ...stateOverrides,
  };

  const ctx = {
    root,
    state,
    api: {
      async get(path, opts) {
        calls.get.push({ path, opts });
        return await getImpl(path, opts);
      },
      async post(path, body, opts) {
        calls.post.push({ path, body, opts });
        return await postImpl(path, body, opts);
      },
      async del(path, opts) {
        calls.del.push({ path, opts });
        return await delImpl(path, opts);
      },
      async batch(requests, opts) {
        calls.batch.push({ requests, opts });
        if (batchImpl) return await batchImpl(requests, opts);
        const results = {};
        for (const req of requests) {
          const body = await getImpl(req.path, opts);
          results[req.id] = { status: 200, elapsed_ms: 1, body };
        }
        return { elapsed_ms: 2, count: requests.length, results };
      },
    },
    ui: {
      ...components,
      emitToast(msg, tone) { toasts.push({ msg, tone }); },
      setSearchSummary(shown, total, unit) { searchSummaries.push({ shown, total, unit }); },
      setSubview(sub) {
        subviews.push(sub);
        state.subview = sub;
      },
      navigate(v, opts) {
        navigations.push({ v, opts });
        if (opts?.repo !== undefined) state.repo = opts.repo;
        if (opts?.subview !== undefined) state.subview = opts.subview;
      },
      refreshOverview() { overviewRefreshes++; return Promise.resolve(); },
      pauseAutoRefreshWhileEditing(formEl) {
        if (formEl) editPauseRegistrations++;
        return () => {};
      },
    },
  };

  return {
    ctx,
    root,
    calls,
    toasts,
    subviews,
    navigations,
    searchSummaries,
    getEditPauseRegistrations: () => editPauseRegistrations,
    getOverviewRefreshes: () => overviewRefreshes,
  };
}

function flushMicrotasks() {
  return new Promise((r) => setTimeout(r, 0));
}

test('repos module exports required contract metadata', () => {
  assert.equal(reposView.id, 'repos');
  assert.equal(reposView.title, 'Repos');
  assert.equal(typeof reposView.searchPlaceholder, 'string');
  assert.equal(typeof reposView.mount, 'function');
  assert.equal(typeof reposView.refresh, 'function');
  assert.equal(typeof reposView.unmount, 'function');
});

test('standalone memory-serve mode renders calm notice and skips all multi-repo API calls', async () => {
  const h = createHarness({
    stateOverrides: {
      mode: 'memory-serve',
      overview: { mode: 'memory-serve', allow_repo_admin: false },
    },
  });

  await reposView.mount(h.ctx);
  await reposView.refresh(h.ctx);

  assert.equal(h.calls.get.length, 0);
  assert.equal(h.calls.post.length, 0);
  assert.equal(h.calls.del.length, 0);
  assert.equal(h.calls.batch.length, 0);
  assert.match(h.root.textContent, /memory-serve/i);
  reposView.unmount(h.ctx);
});

test('Repositories sub-tab renders OCR status (running/sleeping), doc_outlines_count, Add Repo, Mount Local, Pin/Unpin, Sync, and DELETE via ctx.api.del', async () => {
  let ocrState = 'running';
  const reposPayload = () => ({
    allow_repo_admin: true,
    repo_idle_days: 14,
    ocr_runtime: {
      state: ocrState,
      model: 'LightOnOCR-3-0.8B',
      backend: 'cuda',
      pid: 4242,
      wake_count: 3,
      idle_ttl: '10m',
      ocr_enabled_repos: 1,
    },
    repos: [
      {
        name: 'tree-db/treedb',
        github_repo: 'tree-db/treedb',
        head_sha: 'abcdef1234567890',
        indexed_sha: 'abcdef1234567890',
        lag_commits: 0,
        watcher_state: 'watching',
        last_repo_sync: new Date().toISOString(),
        disk_mib: 128.5,
        files_indexed: 512,
        symbol_count: 8400,
        health: 'green',
        pinned: false,
        queries_24h: 77,
        total_queries: 1200,
        idle_days: 0.2,
        doc_outlines_count: 42,
        index_pdfs: true,
        index_rich_docs: true,
      },
    ],
  });

  const h = createHarness({
    stateOverrides: { subview: 'list', window: '7d' },
    getImpl: async (path) => {
      if (path.startsWith('/api/dashboard')) return reposPayload();
      return {};
    },
  });

  await reposView.mount(h.ctx);
  await reposView.refresh(h.ctx);

  // Verify exact GET URL
  assert.equal(h.calls.get[0].path, '/api/dashboard?compact=1&memory=skip&window=7d');

  // Verify LightOnOCR-3 running pill + doc_outlines_count
  const ocrPill = h.root.querySelector('#ocrRuntimePill');
  assert.ok(ocrPill, 'missing #ocrRuntimePill');
  assert.match(ocrPill.textContent, /LightOnOCR-3:\s*running/);
  assert.match(h.root.textContent, /42 outlines/);

  // Verify sleeping state on next refresh
  ocrState = 'sleeping';
  await reposView.refresh(h.ctx);
  assert.match(h.root.querySelector('#ocrRuntimePill').textContent, /LightOnOCR-3:\s*sleeping/);

  // Verify Add GitHub Repo slide-down form + pauseAutoRefreshWhileEditing
  const addToggle = h.root.querySelector('[data-action="toggle-add-repo"]');
  assert.ok(addToggle, 'missing Add Repo toggle');
  addToggle.click();
  let addForm = h.root.querySelector('#addRepoForm');
  assert.ok(addForm && !addForm.hidden, 'Add Repo form should be visible');
  assert.ok(h.getEditPauseRegistrations() >= 1, 'should register pauseAutoRefreshWhileEditing');

  // A table is not in the form, so its button keeps the focus until the redraw moves it.
  const pin = h.root.querySelector('[data-action="pin-repo"]');
  assert.ok(pin.closest('.table-wrap'));
  let pinBlurred = false;
  pin.blur = () => { pinBlurred = true; };
  document.activeElement = pin;
  await reposView.refresh(h.ctx);
  assert.equal(pinBlurred, false);
  const redrawn = h.root.querySelector('[data-action="pin-repo"]');
  assert.ok(redrawn !== pin && document.activeElement === redrawn, 'the same button of the new table has the focus');
  document.activeElement = null;
  addForm = h.root.querySelector('#addRepoForm');

  // Closing the form must blur its button first, or the refresh pause never ends.
  const cancel = [...addForm.querySelectorAll('button')].find((b) => b.textContent === 'Cancel');
  let blurred = 0;
  cancel.blur = () => { blurred++; };
  document.activeElement = cancel;
  cancel.click();
  document.activeElement = null;
  assert.equal(blurred, 1, 'the focused button should be blurred before the form is removed');
  h.root.querySelector('[data-action="toggle-add-repo"]').click();
  addForm = h.root.querySelector('#addRepoForm');

  addForm.querySelector('#newRepoSlug').value = 'snissn/gomap';
  addForm.querySelector('#newRepoPin').checked = true;
  addForm.dispatchEvent({ type: 'submit' });
  await flushMicrotasks();

  const addCall = h.calls.post.find((c) => c.path === '/api/repos' && c.body.github_repo === 'snissn/gomap');
  assert.ok(addCall, 'expected POST /api/repos for GitHub repo');
  assert.deepEqual(addCall.body, {
    github_repo: 'snissn/gomap',
    pinned: true,
    wait_lexical_sec: 15,
  });

  // Verify Mount Local Folder (--dir) slide-down form
  const mountToggle = h.root.querySelector('[data-action="toggle-mount-local"]');
  assert.ok(mountToggle, 'missing Mount Local toggle');
  mountToggle.click();
  const mountForm = h.root.querySelector('#mountLocalForm');
  assert.ok(mountForm && !mountForm.hidden, 'Mount Local form should be visible');
  assert.match(mountForm.textContent, /loopback/i);

  mountForm.querySelector('#mountLocalPath').value = '/tmp/docs-corpus';
  mountForm.querySelector('#mountLocalName').value = 'my-docs';
  mountForm.dispatchEvent({ type: 'submit' });
  await flushMicrotasks();

  const mountCall = h.calls.post.find((c) => c.path === '/api/repos' && c.body.path === '/tmp/docs-corpus');
  assert.ok(mountCall, 'expected POST /api/repos for local folder');
  assert.deepEqual(mountCall.body, {
    path: '/tmp/docs-corpus',
    name: 'my-docs',
    source_kind: 'corpus',
    index_pdfs: true,
    index_rich_docs: true,
    pdf_ocr: 'auto',
  });

  // Verify Sync button -> POST /api/repos/sync
  const syncBtn = h.root.querySelector('[data-action="sync-repo"]');
  assert.ok(syncBtn, 'missing Sync button');
  syncBtn.click();
  await flushMicrotasks();
  const syncCall = h.calls.post.find((c) => c.path === '/api/repos/sync');
  assert.deepEqual(syncCall.body, { repo: 'tree-db/treedb' });

  // Verify Pin/Unpin button -> POST /api/repos/pin
  const pinBtn = h.root.querySelector('[data-action="pin-repo"]');
  assert.ok(pinBtn, 'missing Pin button');
  pinBtn.click();
  await flushMicrotasks();
  const pinCall = h.calls.post.find((c) => c.path === '/api/repos/pin');
  assert.deepEqual(pinCall.body, { repo: 'tree-db/treedb', pinned: true });

  // Verify Remove inline confirmation -> ctx.api.del('/api/repos?repo=...&force=...&delete_data=...')
  const removeBtn = h.root.querySelector('[data-action="remove-repo"]');
  assert.ok(removeBtn, 'missing Remove button');
  removeBtn.click();
  let confirmBox = h.root.querySelector('.remove-confirm-bar');
  assert.ok(confirmBox, 'inline remove confirmation should open');
  // A refresh keeps the choices. Opening the question again starts without them.
  const box = confirmBox.querySelector('[data-field="delete_data"]');
  box.checked = true;
  box.dispatchEvent({ type: 'change' });
  box.focus();
  await reposView.refresh(h.ctx);
  confirmBox = h.root.querySelector('.remove-confirm-bar');
  const newBox = confirmBox.querySelector('[data-field="delete_data"]');
  assert.ok(newBox !== box && document.activeElement === newBox, 'the new checkbox has the focus');
  document.activeElement = null;
  assert.equal(newBox.checked, true);
  for (let i = 0; i < 2; i++) h.root.querySelector('[data-action="remove-repo"]').click();
  confirmBox = h.root.querySelector('.remove-confirm-bar');
  assert.equal(confirmBox.querySelector('[data-field="delete_data"]').checked, false);
  confirmBox.querySelector('[data-field="force"]').checked = true;
  confirmBox.querySelector('[data-field="delete_data"]').checked = false;
  confirmBox.querySelector('[data-action="confirm-remove"]').click();
  await flushMicrotasks();

  assert.equal(h.calls.del.length, 1);
  assert.equal(h.calls.del[0].path, '/api/repos?repo=tree-db%2Ftreedb&force=true&delete_data=false');

  reposView.unmount(h.ctx);
});

test('Repositories admin buttons are disabled with tooltip when allow_repo_admin is false', async () => {
  const h = createHarness({
    stateOverrides: {
      subview: 'list',
      allowRepoAdmin: false,
      overview: { mode: 'multi-repo', allow_repo_admin: false },
    },
    getImpl: async () => ({
      allow_repo_admin: false,
      ocr_runtime: { state: 'sleeping' },
      repos: [{ name: 'tree-db/treedb', health: 'green', pinned: true }],
    }),
  });

  await reposView.mount(h.ctx);
  await reposView.refresh(h.ctx);

  const addToggle = h.root.querySelector('[data-action="toggle-add-repo"]');
  const mountToggle = h.root.querySelector('[data-action="toggle-mount-local"]');
  const pinBtn = h.root.querySelector('[data-action="pin-repo"]');
  const removeBtn = h.root.querySelector('[data-action="remove-repo"]');

  for (const btn of [addToggle, mountToggle, pinBtn, removeBtn]) {
    assert.ok(btn, 'expected admin button');
    assert.equal(btn.disabled, true);
    assert.match(btn.title, /Requires allow_repo_admin = true in repos\.toml/);
  }
  reposView.unmount(h.ctx);
});

test('Auto Reviews sub-tab handles enabled:false, 202 queued, 202 already_queued, 403/415/429 errors, and safe PR URLs', async () => {
  let reviewResp = {
    enabled: false,
    running_manager: false,
    mode: 'shadow',
    runner: 'codex',
    runner_model: 'gpt-5-codex',
    allowlist: ['tree-db/*'],
    denylist: ['tree-db/private'],
    skip_existing_before: '2026-01-01T00:00:00Z',
    counts: { total: 2, running: 0, completed: 1, shadow: 1, dry_run: 0, skipped: 0, failed: 0, total_findings: 3 },
    items: [
      {
        id: 'rev-1',
        repo: 'tree-db/treedb',
        pr_number: 463,
        head_sha: '1234567890abcdef',
        mode: 'shadow',
        status: 'completed',
        findings_count: 3,
        runner: 'codex',
        model: 'gpt-5-codex',
        input_tokens: 12000,
        output_tokens: 1500,
        duration_ms: 4200,
        updated_at_iso: new Date().toISOString(),
      },
      {
        id: 'rev-bad',
        repo: 'javascript:alert(1)/evil',
        pr_number: 99,
        head_sha: 'deadbeef12345678',
        mode: 'comment',
        status: 'failed',
        error: '<script>alert(1)</script>',
        updated_at_iso: new Date().toISOString(),
      },
    ],
  };

  let postOutcome = { status: 'queued', repo: 'tree-db/treedb', pr: 463, mode: 'shadow' };

  const h = createHarness({
    stateOverrides: { subview: 'reviews' },
    getImpl: async (path) => {
      if (path.startsWith('/api/auto-reviews')) return reviewResp;
      return {};
    },
    postImpl: async () => {
      if (postOutcome instanceof Error) throw postOutcome;
      return postOutcome;
    },
  });

  await reposView.mount(h.ctx);
  await reposView.refresh(h.ctx);

  assert.equal(h.calls.get[0].path, '/api/auto-reviews?limit=50');
  // enabled: false hint
  assert.match(h.root.textContent, /\[auto_review\]\s*enabled\s*=\s*true/);
  assert.match(h.root.textContent, /repos\.toml/);

  // Safe PR URL vs rejected unsafe repo slug
  const links = h.root.querySelectorAll('a.pr-link');
  assert.equal(links.length, 1, 'only valid owner/repo should render an anchor');
  assert.equal(links[0].href, 'https://github.com/tree-db/treedb/pull/463');

  // Open manual trigger form
  h.root.querySelector('[data-action="toggle-trigger-review"]').click();
  const form = h.root.querySelector('#triggerReviewForm');
  assert.ok(form && !form.hidden);

  // 1) 202 queued
  form.querySelector('#triggerReviewRepo').value = 'tree-db/treedb';
  form.querySelector('#triggerReviewPR').value = '463';
  form.querySelector('#triggerReviewMode').value = 'shadow';
  form.dispatchEvent({ type: 'submit' });
  await flushMicrotasks();
  assert.match(h.root.querySelector('#triggerReviewMsg').textContent, /queued/i);

  // 2) 202 already_queued
  postOutcome = { status: 'already_queued', repo: 'tree-db/treedb', pr: 463, mode: 'shadow' };
  form.dispatchEvent({ type: 'submit' });
  await flushMicrotasks();
  assert.match(h.root.querySelector('#triggerReviewMsg').textContent, /already queued/i);

  // 3) 403, 415, 429 error handling
  for (const [status, msg] of [
    [403, 'requires allow_repo_admin = true'],
    [415, 'Content-Type must be application/json'],
    [429, 'rate limit exceeded'],
  ]) {
    postOutcome = new ApiError(status, msg);
    form.dispatchEvent({ type: 'submit' });
    await flushMicrotasks();
    const feedback = h.root.querySelector('#triggerReviewMsg').textContent;
    assert.match(feedback, new RegExp(String(status)));
    assert.match(feedback, new RegExp(msg.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')));
  }

  reposView.unmount(h.ctx);
});

test('Embedding & Storage sub-tab batches dashboard+schema-health, renders safe SVG nodes, toggles 7d/30d, and calls direct GET /api/schema-health?refresh=true', async () => {
  const now = Date.now();
  const dayMs = 86400_000;
  const storageHistory = [
    { timestamp_unix_ms: now - 20 * dayMs, total_disk_bytes: 100e6, total_tca_bytes: 20e6, unknown_column_segments: 0, unlinked_fds: 0 },
    { timestamp_unix_ms: now - 5 * dayMs, total_disk_bytes: 200e6, total_tca_bytes: 40e6, unknown_column_segments: 1, unlinked_fds: 0 },
    { timestamp_unix_ms: now - 1 * dayMs, total_disk_bytes: 300e6, total_tca_bytes: 60e6, unknown_column_segments: 2, unlinked_fds: 1 },
  ];

  let embedActive = [
    { repo: 'tree-db/treedb', stage: 'code', chunks_done: 500, chunks_total: 1000, chunks_per_sec: 125.4, elapsed_ms: 4000 },
  ];

  const dashPayload = () => ({
    embedding_telemetry: {
      active: embedActive,
      samples: [
        { ts_unix: Math.floor(now / 1000) - 60, repo: 'tree-db/treedb', chunks_per_sec: 110, vram_used_mb: 2400, vram_total_mb: 8192 },
        { ts_unix: Math.floor(now / 1000) - 30, repo: 'tree-db/treedb', chunks_per_sec: 125.4, vram_used_mb: 2510, vram_total_mb: 8192 },
      ],
      recent: [
        { repo: 'tree-db/treedb', stage: 'docs', chunks: 250, duration_ms: 2100, avg_chunks_per_sec: 119.0, completed_at_iso: new Date().toISOString() },
      ],
    },
    storage_history: storageHistory,
  });

  const schemaPayload = {
    generated_at: new Date().toISOString(),
    indexed_queries: 950,
    full_scan_queries: 50,
    index_hit_rate_pct: 95.0,
    collections: [
      {
        name: 'turns',
        document_format: 'json',
        document_count: 1234,
        indexes: [{ name: 'by_repo', field: 'repo', value_type: 'string', hits: 800 }],
        text_indexes: ['summary_txt'],
      },
    ],
    storage_warnings: [
      { target: 'control.db', kind: 'compact_storage_debt', severity: 'critical', bytes: 50 * 1024 * 1024, message: '50 MiB reclaimable debt' },
    ],
    storage_hygiene: {
      total_bytes: 300e6,
      warning_count: 1,
      databases: [
        {
          target: 'control.db',
          total_bytes: 100e6,
          index_db_bytes: 20e6,
          leaf_vlog_bytes: 30e6,
          value_vlog_bytes: 40e6,
          column_assets_bytes: 10e6,
          compact_reclaimable_bytes: 50e6,
          reclaimable_column_bytes: 0,
          background_compaction: { enabled: true, runs: 10, compactions: 2 },
          warnings: [{ severity: 'critical', message: '50 MiB reclaimable debt' }],
        },
      ],
    },
  };

  const h = createHarness({
    stateOverrides: { subview: 'storage' },
    getImpl: async (path) => {
      if (path.startsWith('/api/dashboard')) return dashPayload();
      if (path.startsWith('/api/schema-health')) return schemaPayload;
      return {};
    },
  });

  await reposView.mount(h.ctx);
  await reposView.refresh(h.ctx);

  // Must batch compact dashboard + schema-health WITHOUT ?refresh=true
  assert.equal(h.calls.batch.length, 1);
  const batchPaths = h.calls.batch[0].requests.map((r) => r.path);
  assert.deepEqual(batchPaths, ['/api/dashboard?compact=1&memory=skip', '/api/schema-health']);
  assert.ok(!batchPaths.some((p) => p.includes('refresh=true')), 'batch must NEVER pass refresh=true');

  // Verify SVG nodes created via createElementNS('http://www.w3.org/2000/svg', ...)
  const svgs = h.root.querySelectorAll('svg');
  assert.ok(svgs.length >= 5, `expected throughput + 4 storage sparkline SVGs, got ${svgs.length}`);
  for (const svg of svgs) {
    assert.equal(svg.namespaceURI, 'http://www.w3.org/2000/svg');
  }

  // Verify active backfill progress + VRAM MB
  assert.match(h.root.querySelector('#embedTelemetrySection').textContent, /500\s*\/\s*1000/);
  assert.match(h.root.querySelector('#embedTelemetrySection').textContent, /2510\s*\/\s*8192\s*MB/);

  // Verify critical alert banner
  assert.match(h.root.querySelector('#storageHygieneSection').textContent, /50 MiB reclaimable debt/);

  // Toggle 7d -> 30d sparkline range (should update without refetch)
  assert.match(h.root.querySelector('#storageHygieneSection').textContent, /2 snapshots \(7d\)/);
  const btn30d = h.root.querySelector('[data-range="30"]');
  assert.ok(btn30d, 'missing 30d toggle');
  const batchCountBefore = h.calls.batch.length;
  btn30d.click();
  assert.equal(h.root.querySelector('[data-range="30"]').getAttribute('aria-pressed'), 'true');
  assert.match(h.root.querySelector('#storageHygieneSection').textContent, /3 snapshots \(30d\)/);
  assert.equal(h.calls.batch.length, batchCountBefore);

  // Click Refresh Index Stats -> MUST call direct ctx.api.get('/api/schema-health?refresh=true'), NOT batch
  const refreshSchemaBtn = h.root.querySelector('[data-action="refresh-schema"]');
  assert.ok(refreshSchemaBtn, 'missing Refresh Index Stats button');
  refreshSchemaBtn.click();
  await flushMicrotasks();

  assert.equal(h.calls.batch.length, batchCountBefore, 'Refresh Index Stats must NOT use batch');
  assert.ok(
    h.calls.get.some((c) => c.path === '/api/schema-health?refresh=true'),
    'expected direct GET /api/schema-health?refresh=true',
  );

  // Idle GPU embedding summary when active is empty
  embedActive = [];
  await reposView.refresh(h.ctx);
  assert.match(h.root.querySelector('#embedTelemetrySection').textContent, /Idle/i);

  reposView.unmount(h.ctx);
});

test('XSS payloads in repo names, health reasons, review titles, and schema names are rendered strictly as text', async () => {
  const xss = '<img src=x onerror=alert(1)>';
  const h = createHarness({
    stateOverrides: { subview: 'list' },
    getImpl: async () => ({
      allow_repo_admin: true,
      ocr_runtime: { state: 'sleeping' },
      repos: [
        {
          name: xss,
          health: 'error',
          health_reason: xss,
          pinned: false,
        },
      ],
    }),
  });

  await reposView.mount(h.ctx);
  await reposView.refresh(h.ctx);

  assert.equal(h.root.querySelectorAll('img').length, 0, 'XSS img element must never be created');
  assert.ok(h.root.textContent.includes(xss), 'XSS string should appear safely escaped as textContent');

  // Global search filters client-side and updates search summary
  reposView.onSearch(h.ctx, 'nonexistent-query');
  assert.equal(h.searchSummaries.at(-1).shown, 0);
  assert.equal(h.searchSummaries.at(-1).total, 1);

  reposView.unmount(h.ctx);
});

test('refresh failure preserves last good data with inline error banner and Retry, and mount shows skeletonRows(5)', async () => {
  let shouldFail = false;
  const h = createHarness({
    stateOverrides: { subview: 'list' },
    getImpl: async () => {
      if (shouldFail) throw new ApiError(503, 'daemon temporarily busy');
      return {
        allow_repo_admin: true,
        ocr_runtime: { state: 'sleeping' },
        repos: [{ name: 'tree-db/treedb', health: 'green', pinned: true }],
      };
    },
  });

  await reposView.mount(h.ctx);
  assert.equal(h.root.querySelectorAll('.skeleton-row').length, 5, 'mount should show 5 skeleton rows immediately');

  // Click subtab button -> triggers ctx.ui.setSubview
  h.root.querySelector('[data-subview="reviews"]').click();
  assert.equal(h.subviews.at(-1), 'reviews');
  h.ctx.state.subview = 'list';

  await reposView.refresh(h.ctx);
  assert.match(h.root.textContent, /tree-db\/treedb/);

  // Fail next refresh: last good data MUST be preserved + inline error banner shown
  shouldFail = true;
  await reposView.refresh(h.ctx);
  assert.match(h.root.textContent, /tree-db\/treedb/);
  const errBanner = h.root.querySelector('.repos-inline-error');
  assert.ok(errBanner, 'expected inline error banner');
  assert.match(errBanner.textContent, /daemon temporarily busy/);

  // Retry succeeds and clears inline error banner
  shouldFail = false;
  errBanner.querySelector('button').click();
  await flushMicrotasks();
  assert.equal(h.root.querySelector('.repos-inline-error'), null);

  reposView.unmount(h.ctx);
});

test('Mounted Repositories omits leading dash when indexed_sha is empty and deduplicates matching SHAs', async () => {
  const h = createHarness({
    stateOverrides: { subview: 'list' },
    getImpl: async () => ({
      repos: [
        { name: 'tree-db/only-head', head_sha: '8a91bc2d4e1f' },
        { name: 'tree-db/in-sync', head_sha: 'abcdef129999', indexed_sha: 'abcdef129999' },
        { name: 'tree-db/lagging', head_sha: '22222222aaaa', indexed_sha: '11111111bbbb', lag_commits: 3 },
      ],
    }),
  });
  await reposView.mount(h.ctx);
  await reposView.refresh(h.ctx);
  const text = h.root.textContent;
  assert.doesNotMatch(text, /— \/ 8a91bc2d/, 'must omit leading "— / " when indexed_sha is unset');
  assert.match(text, /8a91bc2d/);
  assert.doesNotMatch(text, /abcdef12 \/ abcdef12/, 'must deduplicate matching indexed_sha and head_sha');
  assert.match(text, /abcdef12/);
  assert.match(text, /11111111 \/ 22222222/, 'must show indexed / head when lagging');
  reposView.unmount(h.ctx);
});

test('Auto Reviews renders per-runner/model rollups, telemetry sublines, and safe trace links', async () => {
  const traceID = '0123456789abcdef0123456789abcdef';
  const h = createHarness({
    stateOverrides: { subview: 'reviews' },
    getImpl: async () => ({
      enabled: true,
      running_manager: true,
      mode: 'shadow',
      runner: 'pi',
      runner_provider: 'openai-codex',
      runner_model: 'gpt-6.2-sol',
      runner_effort: 'medium',
      counts: { total: 2, completed: 1, failed: 1, total_findings: 2 },
      rollups: {
        counts: { total: 2, completed: 1, failed: 1, total_findings: 2 },
        by_runner_model: [
          {
            runner: 'pi',
            provider: 'openai-codex',
            model: 'gpt-6.2-sol',
            effort: 'medium',
            total: 2,
            succeeded: 1,
            failed: 1,
            success_rate: 0.5,
            unique_prs: 2,
            total_findings: 2,
            findings_per_pr: 1,
            total_removed: 1,
            total_turns: 4,
            total_tool_calls: 6,
            total_followup_rounds: 2,
            total_input_tokens: 10000,
            total_output_tokens: 1200,
            total_cache_read_tokens: 4000,
            total_reasoning_tokens: 500,
            avg_duration_ms: 3000,
          },
        ],
      },
      items: [
        {
          id: 'rev-ok',
          repo: 'tree-db/demo',
          pr_number: 10,
          head_sha: 'abcdef1234567890',
          mode: 'shadow',
          status: 'completed',
          runner: 'pi',
          provider: 'openai-codex',
          model: 'gpt-6.2-sol',
          effort: 'medium',
          followup_rounds: 1,
          turns: 2,
          tool_calls: 3,
          findings_count: 2,
          removed_count: 1,
          input_tokens: 5000,
          output_tokens: 600,
          cache_read_tokens: 2000,
          reasoning_tokens: 250,
          duration_ms: 3000,
          trace_id: traceID,
          updated_at_iso: new Date().toISOString(),
        },
        {
          id: 'rev-xss',
          repo: 'tree-db/demo',
          pr_number: 11,
          head_sha: '1234567890abcdef',
          mode: 'shadow',
          status: 'failed',
          trace_id: 'javascript:alert(1)',
          updated_at_iso: new Date().toISOString(),
        },
      ],
    }),
  });

  await reposView.mount(h.ctx);
  await reposView.refresh(h.ctx);

  const rollupsTable = h.root.querySelector('#autoReviewRollups');
  assert.ok(rollupsTable, 'expected #autoReviewRollups table');
  assert.match(rollupsTable.textContent, /pi \/ openai-codex \/ gpt-6\.2-sol \/ medium/);
  assert.match(rollupsTable.textContent, /50%/);
  assert.match(rollupsTable.textContent, /1\.00/);

  const traceLinks = h.root.querySelectorAll('a.trace-link');
  assert.equal(traceLinks.length, 1, 'only valid hex trace_id should render a trace link');
  assert.equal(traceLinks[0].href, `/dashboard?view=telemetry&subview=traces&trace_id=${traceID}`);
  assert.match(h.root.textContent, /2t · 3 tools · 1 fu/);
  assert.match(h.root.textContent, /-1 removed/);
  reposView.unmount(h.ctx);
});

test('Repositories say Empty index only when nothing worse applies', async () => {
  const repo = (name, extra) => ({ name, files_indexed: 0, lag_commits: 0, health: 'green', watcher_state: 'watching', ...extra });
  const h = createHarness({
    stateOverrides: { subview: 'list' },
    getImpl: async (path) => (path.startsWith('/api/dashboard') ? {
      repos: [
        repo('example/empty'),
        repo('example/full', { files_indexed: 5 }),
        repo('example/behind', { lag_commits: 3 }),
        repo('example/syncing', { health: 'syncing' }),
        repo('example/broken', { health: 'error' }),
      ],
    } : {}),
  });
  await reposView.mount(h.ctx);
  await reposView.refresh(h.ctx);
  const rows = h.root.querySelectorAll('tr').map((tr) => tr.textContent);
  const has = (name) => rows.find((r) => r.includes(name)).includes('Empty index');
  assert.deepEqual(
    ['empty', 'full', 'behind', 'syncing', 'broken'].map((n) => has(`example/${n}`)),
    [true, false, false, false, false],
  );
  assert.match(rows.find((r) => r.includes('example/behind')), /3 behind/);
  reposView.unmount(h.ctx);
});
