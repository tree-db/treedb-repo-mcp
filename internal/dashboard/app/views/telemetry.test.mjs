import { keepField } from './trace-filters.js';
import test from 'node:test';
import assert from 'node:assert/strict';

// Lightweight DOM shim for zero-dependency Node testing of ES module views.
class FakeNode {
  constructor(nodeType) {
    this.nodeType = nodeType;
    this.parentNode = null;
    this.childNodes = [];
  }
  appendChild(child) {
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }
  insertBefore(child, ref) {
    if (!ref) return this.appendChild(child);
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.childNodes.splice(this.childNodes.indexOf(ref), 0, child);
    return child;
  }
  removeChild(child) {
    const i = this.childNodes.indexOf(child);
    if (i >= 0) {
      this.childNodes.splice(i, 1);
      child.parentNode = null;
    }
    return child;
  }
  replaceChildren(...nodes) {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    for (const n of nodes) this.appendChild(n);
  }
  get textContent() {
    if (this.nodeType === 3) return this._text || '';
    return this.childNodes.map((c) => c.textContent).join('');
  }
  set textContent(val) {
    if (this.nodeType === 3) {
      this._text = String(val ?? '');
      return;
    }
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    if (val !== undefined && val !== null && String(val) !== '') {
      this.appendChild(new FakeTextNode(String(val)));
    }
  }
}

class FakeTextNode extends FakeNode {
  constructor(text) {
    super(3);
    this._text = String(text ?? '');
  }
}

function camelToDash(s) {
  return s.replace(/[A-Z]/g, (m) => '-' + m.toLowerCase());
}

function dashToCamel(s) {
  return s.replace(/-([a-z])/g, (_, c) => c.toUpperCase());
}

class FakeElement extends FakeNode {
  constructor(tagName) {
    super(1);
    this.tagName = String(tagName).toUpperCase();
    this.attributes = new Map();
    this.listeners = new Map();
    this.style = {};
    this.value = '';
    this.checked = false;
    this.hidden = false;
    this.disabled = false;
    const self = this;
    this.dataset = new Proxy({}, {
      get(_t, prop) {
        if (typeof prop !== 'string') return undefined;
        return self.attributes.get('data-' + camelToDash(prop));
      },
      set(_t, prop, val) {
        if (typeof prop === 'string') {
          self.attributes.set('data-' + camelToDash(prop), String(val));
        }
        return true;
      },
      deleteProperty(_t, prop) {
        if (typeof prop === 'string') {
          self.attributes.delete('data-' + camelToDash(prop));
        }
        return true;
      },
    });
  }
  get id() { return this.attributes.get('id') || ''; }
  set id(v) { this.attributes.set('id', String(v)); }
  get className() { return this.attributes.get('class') || ''; }
  set className(v) { this.attributes.set('class', String(v)); }
  setAttribute(k, v) {
    const key = String(k).toLowerCase();
    const val = String(v);
    this.attributes.set(key, val);
    if (key === 'value') this.value = val;
    if (key === 'checked') this.checked = true;
    if (key === 'disabled') this.disabled = true;
    if (key === 'hidden') this.hidden = true;
  }
  getAttribute(k) {
    const key = String(k).toLowerCase();
    return this.attributes.has(key) ? this.attributes.get(key) : null;
  }
  hasAttribute(k) {
    return this.attributes.has(String(k).toLowerCase());
  }
  removeAttribute(k) {
    const key = String(k).toLowerCase();
    this.attributes.delete(key);
    if (key === 'checked') this.checked = false;
    if (key === 'disabled') this.disabled = false;
    if (key === 'hidden') this.hidden = false;
  }
  addEventListener(type, fn) {
    if (!this.listeners.has(type)) this.listeners.set(type, new Set());
    this.listeners.get(type).add(fn);
  }
  removeEventListener(type, fn) {
    this.listeners.get(type)?.delete(fn);
  }
  dispatchEvent(ev) {
    ev.target = ev.target || this;
    let cur = this;
    while (cur) {
      ev.currentTarget = cur;
      const fns = cur.listeners?.get(ev.type);
      if (fns) {
        for (const fn of [...fns]) fn(ev);
      }
      if (ev.cancelBubble) break;
      cur = cur.parentNode;
    }
    return !ev.defaultPrevented;
  }
  click() {
    this.dispatchEvent({
      type: 'click',
      defaultPrevented: false,
      preventDefault() { this.defaultPrevented = true; },
      stopPropagation() { this.cancelBubble = true; },
    });
  }
  matches(selector) {
    const sel = selector.trim();
    if (!sel) return false;
    // Support simple selectors: tag, .class, #id, [attr], [attr="val"], [attr*="val"]
    const attrRe = /\[([^\]=*]+)(?:(\*)?="([^"]*)")?\]/g;
    let rest = sel;
    let m;
    while ((m = attrRe.exec(sel)) !== null) {
      const attrName = m[1].trim();
      const isContains = m[2] === '*';
      const attrVal = m[3];
      if (!this.hasAttribute(attrName)) return false;
      const actual = this.getAttribute(attrName) || '';
      if (attrVal !== undefined) {
        if (isContains) {
          if (!actual.includes(attrVal)) return false;
        } else if (actual !== attrVal) {
          return false;
        }
      }
      rest = rest.replace(m[0], '');
    }
    const idMatch = /#([a-zA-Z0-9_-]+)/.exec(rest);
    if (idMatch) {
      if (this.id !== idMatch[1]) return false;
      rest = rest.replace(idMatch[0], '');
    }
    const classes = [];
    const clsRe = /\.([a-zA-Z0-9_-]+)/g;
    while ((m = clsRe.exec(rest)) !== null) {
      classes.push(m[1]);
    }
    rest = rest.replace(/\.([a-zA-Z0-9_-]+)/g, '');
    if (classes.length) {
      const mine = this.className.split(/\s+/).filter(Boolean);
      for (const c of classes) {
        if (!mine.includes(c)) return false;
      }
    }
    const tag = rest.trim();
    if (tag && tag !== '*' && this.tagName !== tag.toUpperCase()) return false;
    return true;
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
}

globalThis.Node = FakeNode;
globalThis.document = {
  createElement: (tag) => new FakeElement(tag),
  createTextNode: (text) => new FakeTextNode(text),
};

const components = await import('../components.js');
globalThis.CSS ??= { escape: (v) => String(v) };
const { default: telemetryView, fmtCost, summarizeCall } = await import('./telemetry.js');

function makeCtx(overrides = {}) {
  const root = document.createElement('div');
  const calls = [];
  const subviewHistory = [];
  const navigateCalls = [];
  const searchSummaries = [];
  const toasts = [];
  const state = {
    view: 'telemetry',
    subview: 'calls',
    repo: '',
    window: '24h',
    search: '',
    anchor: '',
    params: {},
    mode: 'multi-repo',
    overview: { mode: 'multi-repo' },
    ...overrides.state,
  };

  const responder = overrides.responder || ((path) => ({}));

  const get = async (path, _opts) => {
    calls.push(path);
    return responder(path);
  };

  const batch = async (requests, _opts) => {
    const results = {};
    for (const req of requests) {
      calls.push(req.path);
      try {
        const body = await responder(req.path);
        results[req.id] = { status: 200, elapsed_ms: 1, body };
      } catch (err) {
        results[req.id] = { status: err.status || 500, elapsed_ms: 1, body: { error: err.message } };
      }
    }
    return { elapsed_ms: 1, count: requests.length, results };
  };

  const ctx = {
    root,
    state,
    api: { get, batch, post: async () => ({}), del: async () => ({}) },
    ui: {
      ...components,
      emitToast: (msg, tone) => toasts.push({ msg, tone }),
      setSearchSummary: (shown, total, unit) => searchSummaries.push({ shown, total, unit }),
      setSubview: (sub) => {
        subviewHistory.push(sub);
        state.subview = sub;
      },
      navigate: (view, opts) => {
        navigateCalls.push({ view, opts });
        if (opts && opts.params) state.params = { ...opts.params };
        if (opts && opts.subview) state.subview = opts.subview;
      },
      refreshOverview: async () => {},
      pauseAutoRefreshWhileEditing: () => () => {},
    },
  };

  return { ctx, calls, subviewHistory, navigateCalls, searchSummaries, toasts };
}

function sampleDashboardPayload() {
  return {
    mode: 'multi-repo',
    tool_descriptions: {
      search_code: 'Hybrid lexical + semantic code search',
      find_symbol: 'AST-indexed symbol lookup',
      code_graph: 'Symbol call graph traversal',
    },
    overview: {
      queries_24h: 120,
      errors_24h: 4,
      error_rate_pct_24h: 3.3,
      p50_latency_ms_24h: 18,
      p95_latency_ms_24h: 92,
      tool_health: [
        { tool: 'search_code', count: 80, errors: 1, error_rate_pct: 1.25, zero_hits: 3, p50_ms: 15, p95_ms: 85, total_req_tokens: 4000, total_resp_tokens: 18000 },
        { tool: 'find_symbol', count: 30, errors: 3, error_rate_pct: 10.0, zero_hits: 2, p50_ms: 9, p95_ms: 40, total_req_tokens: 1200, total_resp_tokens: 6000 },
        { tool: 'code_graph', count: 10, errors: 0, error_rate_pct: 0, zero_hits: 0, p50_ms: 22, p95_ms: 60, total_req_tokens: 500, total_resp_tokens: 3500 },
      ],
      failure_groups: [
        {
          error_type: 'timeout',
          tool: 'find_symbol',
          count: 3,
          last_seen_at: 1734000000,
          last_seen_iso: '2026-12-15T05:00:00Z',
          sample_error: 'deadline exceeded scanning repo',
        },
        {
          error_type: 'invalid_argument',
          tool: 'search_code',
          count: 1,
          last_seen_at: 1733999000,
          last_seen_iso: '2026-12-15T04:40:00Z',
          sample_error: 'empty query string',
        },
      ],
      client_breakdown: [
        { client_name: 'claude-code', harness: 'cli', count: 90, errors: 2, error_rate_pct: 2.2, p50_ms: 14, p95_ms: 70, total_req_tokens: 4500, total_resp_tokens: 20000, models: ['claude-sonnet-4'] },
        { client_name: 'codex', harness: 'mcp', count: 30, errors: 2, error_rate_pct: 6.7, p50_ms: 20, p95_ms: 95, total_req_tokens: 1200, total_resp_tokens: 7500, models: ['gpt-5'] },
      ],
      model_breakdown: [
        { model: 'claude-sonnet-4', count: 90, errors: 2, error_rate_pct: 2.2, p50_ms: 14, p95_ms: 70, total_req_tokens: 4500, total_resp_tokens: 20000 },
        { model: 'gpt-5', count: 30, errors: 2, error_rate_pct: 6.7, p50_ms: 20, p95_ms: 95, total_req_tokens: 1200, total_resp_tokens: 7500 },
      ],
    },
  };
}

function sampleEventsPayload() {
  return {
    count: 2,
    events: [
      {
        id: 'ev-1',
        tool: 'search_code',
        repo: 'tree-db/treedb',
        agent_id: 'worker-alpha',
        session_id: 'sess-001',
        client_name: 'claude-code',
        model: 'claude-sonnet-4',
        query_preview: 'parseTraceWindowParam',
        args_sanitized: '{"query":"parseTraceWindowParam","limit":10}',
        response_preview: '{"hits":4}',
        est_req_tokens: 120,
        est_resp_tokens: 640,
        latency_ms: 19,
        hits: 4,
        is_error: false,
        created_at: 1734000100,
        created_at_iso: '2026-12-15T05:01:40Z',
      },
      {
        id: 'ev-2',
        tool: 'find_symbol',
        repo: 'tree-db/treedb-repo-mcp',
        agent_id: 'worker-beta',
        session_id: 'sess-002',
        client_name: 'codex',
        model: 'gpt-5',
        query_preview: 'MissingSym',
        args_sanitized: '{"name":"MissingSym"}',
        est_req_tokens: 80,
        est_resp_tokens: 120,
        latency_ms: 410,
        hits: 0,
        zero_hits: true,
        is_error: true,
        error_type: 'timeout',
        error_msg: 'deadline exceeded',
        created_at: 1734000050,
        created_at_iso: '2026-12-15T05:00:50Z',
      },
    ],
  };
}

test('exports telemetry module contract with literal id', () => {
  assert.equal(telemetryView.id, 'telemetry');
  assert.equal(typeof telemetryView.title, 'string');
  assert.equal(typeof telemetryView.mount, 'function');
  assert.equal(typeof telemetryView.refresh, 'function');
  assert.equal(typeof telemetryView.unmount, 'function');
});

test('standalone memory-serve mode renders calm disabled notice with zero telemetry API calls', async () => {
  const { ctx, calls } = makeCtx({
    state: { mode: 'memory-serve', overview: { mode: 'memory-serve' } },
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  assert.equal(calls.length, 0);
  assert.match(ctx.root.textContent, /memory-serve|standalone|multi-repo/i);
  telemetryView.unmount(ctx);
});

test('lazy sub-tab loading: opening calls fetches only events+dashboard, never sessions or traces, and switching among core 4 tabs issues 0 extra calls', async () => {
  const { ctx, calls } = makeCtx({
    state: { subview: 'calls', window: '24h', repo: 'tree-db/treedb' },
    responder: (path) => {
      if (path.startsWith('/api/events')) return sampleEventsPayload();
      if (path.startsWith('/api/dashboard')) return sampleDashboardPayload();
      throw new Error('Unexpected fetch: ' + path);
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  assert.equal(calls.length, 2);
  assert.ok(calls.some((p) => p.startsWith('/api/events?')));
  assert.ok(calls.some((p) => p.startsWith('/api/dashboard?compact=1&memory=skip')));
  assert.ok(!calls.some((p) => p.startsWith('/api/sessions')));
  assert.ok(!calls.some((p) => p.startsWith('/api/traces')));

  // Verify Export CSV link is present and points to /api/events?...&format=csv
  const csvLink = ctx.root.querySelector('a[href*="format=csv"]');
  assert.ok(csvLink, 'Export CSV link should be rendered');
  assert.ok(csvLink.getAttribute('href').startsWith('/api/events?'));

  // Switch among health, failures, clients -> 0 extra network calls
  for (const sub of ['health', 'failures', 'clients', 'calls']) {
    ctx.state.subview = sub;
    await telemetryView.refresh(ctx);
  }
  assert.equal(calls.length, 2, 'switching among calls/health/failures/clients must issue 0 extra network calls');
  telemetryView.unmount(ctx);
});

test('authoritative rendering of tool_health, failure_groups, client_breakdown, and model_breakdown', async () => {
  const { ctx } = makeCtx({
    state: { subview: 'health' },
    responder: (path) => {
      if (path.startsWith('/api/events')) return sampleEventsPayload();
      if (path.startsWith('/api/dashboard')) return sampleDashboardPayload();
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  // Tool Health tab shows authoritative tool_health + tool_descriptions
  assert.match(ctx.root.textContent, /search_code/);
  assert.match(ctx.root.textContent, /Hybrid lexical \+ semantic code search/);
  assert.match(ctx.root.textContent, /find_symbol/);
  assert.ok(ctx.root.querySelector('[data-tool="search_code"]'));

  // Failure Groups sub-tab shows badge count and sample error
  const failTabBtn = ctx.root.querySelector('[data-subview="failures"]');
  assert.ok(failTabBtn);
  assert.match(failTabBtn.textContent, /2/);

  ctx.state.subview = 'failures';
  await telemetryView.refresh(ctx);
  assert.match(ctx.root.textContent, /timeout/);
  assert.match(ctx.root.textContent, /deadline exceeded scanning repo/);
  assert.ok(ctx.root.querySelector('[data-error-type="timeout"]'));

  // Clients & Models sub-tab shows side-by-side client_breakdown & model_breakdown
  ctx.state.subview = 'clients';
  await telemetryView.refresh(ctx);
  assert.match(ctx.root.textContent, /claude-code/);
  assert.match(ctx.root.textContent, /codex/);
  assert.match(ctx.root.textContent, /claude-sonnet-4/);
  assert.match(ctx.root.textContent, /gpt-5/);
  telemetryView.unmount(ctx);
});

test('exact endpoint query param mapping across /api/events, /api/sessions, and /api/traces', async () => {
  const { ctx, calls } = makeCtx({
    state: { subview: 'calls', window: '7d', repo: 'tree-db/treedb', search: 'foo' },
    responder: (path) => {
      if (path.startsWith('/api/events')) return sampleEventsPayload();
      if (path.startsWith('/api/dashboard')) return sampleDashboardPayload();
      if (path.startsWith('/api/sessions/calls')) return { session_id: 's1', calls: [], count: 0 };
      if (path.startsWith('/api/sessions')) return { sessions: [], count: 0 };
      if (path.startsWith('/api/traces/rollups')) return { enabled: true, total_spans: 0, total_traces: 0, top_errors: [] };
      if (path.startsWith('/api/traces')) return { enabled: true, traces: [], total_traces: 0 };
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  // Set Call Log filters and trigger refresh
  const toolInput = ctx.root.querySelector('[data-filter="calls-tool"]');
  const clientInput = ctx.root.querySelector('[data-filter="calls-client_name"]');
  const errCheck = ctx.root.querySelector('[data-filter="calls-errors_only"]');
  const zeroCheck = ctx.root.querySelector('[data-filter="calls-zero_hits"]');
  assert.ok(toolInput && clientInput && errCheck && zeroCheck);
  toolInput.value = 'search_code';
  clientInput.value = 'claude-code';
  errCheck.checked = true;
  zeroCheck.checked = true;
  const applyBtn = ctx.root.querySelector('[data-action="apply-calls-filters"]');
  assert.ok(applyBtn);
  applyBtn.click();
  await new Promise((r) => setTimeout(r, 10));

  const lastEventsUrl = [...calls].reverse().find((p) => p.startsWith('/api/events?'));
  const evParams = new URL(lastEventsUrl, 'http://localhost').searchParams;
  assert.equal(evParams.get('tool'), 'search_code');
  assert.equal(evParams.get('client_name'), 'claude-code');
  assert.equal(evParams.get('errors_only'), 'true');
  assert.equal(evParams.get('zero_hits'), 'true');
  assert.equal(evParams.get('repo'), 'tree-db/treedb');
  assert.equal(evParams.get('window'), '7d');
  assert.equal(evParams.get('q'), 'foo');
  assert.equal(evParams.get('limit'), '100');

  // Switch to sessions -> uses client= (NOT client_name=)
  ctx.state.subview = 'sessions';
  await telemetryView.refresh(ctx);
  const sessClient = ctx.root.querySelector('[data-filter="sessions-client"]');
  assert.ok(sessClient);
  sessClient.value = 'codex';
  ctx.root.querySelector('[data-action="apply-sessions-filters"]').click();
  await new Promise((r) => setTimeout(r, 10));

  const lastSessUrl = [...calls].reverse().find((p) => p.startsWith('/api/sessions?'));
  const sessParams = new URL(lastSessUrl, 'http://localhost').searchParams;
  assert.equal(sessParams.get('client'), 'codex');
  assert.equal(sessParams.get('client_name'), null);
  assert.equal(sessParams.get('repo'), 'tree-db/treedb');
  assert.equal(sessParams.get('q'), 'foo');
  assert.equal(sessParams.get('limit'), '50');

  // Switch to traces -> uses client= and tool_name=
  ctx.state.subview = 'traces';
  await telemetryView.refresh(ctx);
  const trClient = ctx.root.querySelector('[data-filter="traces-client"]');
  const trTool = ctx.root.querySelector('[data-filter="traces-tool_name"]');
  assert.ok(trClient && trTool);
  trClient.value = 'claude-code';
  trClient.dispatchEvent({ type: 'change', target: trClient });
  trTool.value = 'find_symbol';
  trTool.dispatchEvent({ type: 'change', target: trTool });
  await telemetryView.refresh(ctx);

  const lastTraceUrl = [...calls].reverse().find((p) => p.startsWith('/api/traces?'));
  const trParams = new URL(lastTraceUrl, 'http://localhost').searchParams;
  assert.equal(trParams.get('client'), 'claude-code');
  assert.equal(trParams.get('tool_name'), 'find_symbol');
  assert.equal(trParams.get('tool'), null);
  assert.equal(trParams.get('client_name'), null);
  assert.equal(trParams.get('limit'), '50');
  telemetryView.unmount(ctx);
});

test('traces window clamping: window=all -> 30d and window=15m -> 1h with inline clamp note', async () => {
  const { ctx, calls } = makeCtx({
    state: { subview: 'traces', window: 'all' },
    responder: (path) => {
      if (path.startsWith('/api/traces/rollups')) return { enabled: true, window: '30d', total_spans: 5, total_traces: 1, top_errors: [] };
      if (path.startsWith('/api/traces')) return { enabled: true, traces: [], total_traces: 0 };
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  const tracesAllUrl = calls.find((p) => p.startsWith('/api/traces?'));
  const rollupsAllUrl = calls.find((p) => p.startsWith('/api/traces/rollups?'));
  assert.equal(new URL(tracesAllUrl, 'http://localhost').searchParams.get('window'), '30d');
  assert.equal(new URL(rollupsAllUrl, 'http://localhost').searchParams.get('window'), '30d');
  assert.match(ctx.root.textContent, /Traces window capped to 30d/i);

  calls.length = 0;
  ctx.state.window = '15m';
  await telemetryView.refresh(ctx);

  const traces15mUrl = calls.find((p) => p.startsWith('/api/traces?'));
  const rollups15mUrl = calls.find((p) => p.startsWith('/api/traces/rollups?'));
  assert.equal(new URL(traces15mUrl, 'http://localhost').searchParams.get('window'), '1h');
  assert.equal(new URL(rollups15mUrl, 'http://localhost').searchParams.get('window'), '1h');
  assert.match(ctx.root.textContent, /Traces window capped to 1h/i);

  telemetryView.unmount(ctx);
});

test('a link to the traces of an agent says whose they are, ignores the project, and can be left', async () => {
  const { ctx, calls } = makeCtx({
    state: {
      subview: 'traces',
      window: '24h',
      repo: 'example/one',
      params: { session_id: 'sess-deep-42', agent_id: 'agent-deep-7' },
    },
    responder: (path) => {
      if (path.startsWith('/api/traces/rollups')) return { enabled: true, window: '24h', total_spans: 4, total_traces: 1, top_errors: [] };
      if (path.startsWith('/api/traces')) return { enabled: true, traces: [], total_traces: 0 };
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  const trUrl = calls.find((p) => p.startsWith('/api/traces?'));
  const sp = new URL(trUrl, 'http://localhost').searchParams;
  assert.equal(sp.get('session_id'), 'sess-deep-42');
  assert.equal(sp.get('agent_id'), 'agent-deep-7');
  assert.equal(sp.get('repo'), null, 'an agent can work in several projects');
  assert.equal(new URL(calls.find((p) => p.startsWith('/api/traces/rollups?')), 'http://localhost').searchParams.get('repo'), null);
  assert.match(ctx.root.textContent, /Traces of agent agent-deep-7, session sess-deep-42In all projects/);
  assert.match(ctx.root.textContent, /No traces of this agent or session in this period/);

  const clearChipBtn = ctx.root.querySelector('[data-action="clear-trace-deeplink"]');
  assert.ok(clearChipBtn, 'Clear deep-link button should be rendered');
  clearChipBtn.click();
  await telemetryView.refresh(ctx);

  const afterClearUrl = [...calls].reverse().find((p) => p.startsWith('/api/traces?'));
  const spAfter = new URL(afterClearUrl, 'http://localhost').searchParams;
  assert.equal(spAfter.get('session_id'), null);
  assert.equal(spAfter.get('agent_id'), null);
  assert.equal(spAfter.get('repo'), 'example/one');
  assert.match(ctx.root.textContent, /Traces that do not record a project are not included/);

  telemetryView.unmount(ctx);
});

test('Sessions tab opens and closes Session Trace Drawer via delegated data-session-id click', async () => {
  const { ctx, calls } = makeCtx({
    state: { subview: 'sessions', window: '24h' },
    responder: (path) => {
      if (path.startsWith('/api/sessions/calls')) {
        return {
          session_id: 'sess-99',
          count: 1,
          calls: [
            {
              id: 'c1',
              tool: 'search_code',
              repo: 'tree-db/treedb',
              query_preview: 'compaction',
              args_sanitized: '{"query":"compaction"}',
              hits: 7,
              latency_ms: 14,
              is_error: false,
              created_at: 1734000100,
              created_at_iso: '2026-12-15T05:01:40Z',
            },
          ],
        };
      }
      if (path.startsWith('/api/sessions')) {
        return {
          count: 1,
          sessions: [
            {
              session_id: 'sess-99',
              agent_id: 'worker-z',
              client_name: 'claude-code',
              model: 'claude-sonnet-4',
              repos: ['tree-db/treedb'],
              call_count: 5,
              error_count: 0,
              zero_hit_count: 1,
              total_duration_ms: 120,
              total_req_tokens: 500,
              total_resp_tokens: 2100,
              last_seen_at: 1734000100,
              last_seen_iso: '2026-12-15T05:01:40Z',
            },
          ],
        };
      }
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  const rowTrigger = ctx.root.querySelector('[data-session-id="sess-99"]');
  assert.ok(rowTrigger, 'session row trigger should exist');
  rowTrigger.click();
  await new Promise((r) => setTimeout(r, 15));

  assert.ok(calls.some((p) => p.includes('/api/sessions/calls?session_id=sess-99')));
  assert.match(ctx.root.textContent, /compaction/);
  const closeBtn = ctx.root.querySelector('[data-action="close-session-drawer"]');
  assert.ok(closeBtn, 'Close button should exist in session drawer');
  closeBtn.click();
  assert.equal(ctx.root.querySelector('.session-drawer'), null);

  telemetryView.unmount(ctx);
});

test('Trace Explorer handles enabled:false gracefully with CLI setup hint', async () => {
  const { ctx } = makeCtx({
    state: { subview: 'traces', window: '24h' },
    responder: (path) => {
      if (path.startsWith('/api/traces/rollups')) return { enabled: false, total_spans: 0, total_traces: 0, top_errors: [] };
      if (path.startsWith('/api/traces')) return { enabled: false, traces: [], total_traces: 0 };
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  assert.match(ctx.root.textContent, /traces-db|otel/i);
  telemetryView.unmount(ctx);
});

test('Trace Explorer renders cycle-safe Span Waterfall and opens Span Payload inspector via delegated data-span-id click + XSS escaping', async () => {
  const xssPayload = '<img src=x onerror="alert(1)"><script>evil()</script>';
  // Construct a cyclic span tree on purpose to prove cycle-safety!
  const childSpan = {
    span: {
      trace_id: 'tr-1',
      span_id: 'sp-child',
      parent_span_id: 'sp-root',
      op_name: 'execute_tool',
      tool_name: 'search_code',
      status: 'error',
      start_ns: 1734000000100000000,
      duration_ms: 45,
      tool_args_json: JSON.stringify({ q: xssPayload }),
      error_message: xssPayload,
    },
    children: [],
  };
  const rootSpan = {
    span: {
      trace_id: 'tr-1',
      span_id: 'sp-root',
      op_name: 'chat',
      model: 'claude-sonnet-4',
      status: 'ok',
      start_ns: 1734000000000000000,
      duration_ms: 200,
      input_text: xssPayload,
    },
    children: [childSpan],
  };
  childSpan.children.push(rootSpan); // Cycle!

  const { ctx, calls, navigateCalls } = makeCtx({
    state: { subview: 'traces', window: '24h' },
    responder: (path) => {
      if (path.startsWith('/api/traces/rollups')) {
        return {
          enabled: true,
          window: '24h',
          total_spans: 2,
          total_traces: 1,
          error_spans: 1,
          input_tokens: 1000,
          output_tokens: 500,
          cache_hit_pct: 62.5,
          cost_usd: 0.0123,
          p50_latency_ms: 120,
          p95_latency_ms: 200,
          top_errors: [{ error_type: 'tool_error', count: 1, sample_trace_id: 'tr-1', sample_message: xssPayload }],
        };
      }
      if (path === '/api/traces/tr-1?payloads=0&view=turns') {
        return {
          enabled: true,
          trace_id: 'tr-1',
          roots: [rootSpan],
          span_count: 2,
          start_ns: 1734000000000000000,
          end_ns: 1734000000200000000,
          duration_ms: 200,
          input_tokens: 1000,
          output_tokens: 500,
          cost_usd: 0.0123,
          error_count: 1,
          has_cycles: true,
        };
      }
      if (path.startsWith('/api/traces?')) {
        return {
          enabled: true,
          total_traces: 1,
          traces: [
            {
              trace_id: 'tr-1',
              root_op_name: xssPayload,
              agent_id: 'agent-1',
              client: 'claude-code',
              model: 'claude-sonnet-4',
              status: 'error',
              error_count: 1,
              span_count: 2,
              start_ns: 1734000000000000000,
              duration_ms: 200,
              input_tokens: 1000,
              output_tokens: 500,
              cost_usd: 0.0123,
            },
          ],
        };
      }
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  // XSS string must be rendered strictly as textContent (zero <script> or <img> elements created!)
  assert.equal(ctx.root.querySelector('script'), null);
  assert.equal(ctx.root.querySelector('img'), null);
  assert.ok(ctx.root.textContent.includes(xssPayload));

  // Click trace row via delegated [data-trace-id]
  const traceTrigger = ctx.root.querySelector('[data-trace-id="tr-1"]');
  assert.ok(traceTrigger);
  traceTrigger.click();

  // The click only changes the URL. The refresh that follows loads the trace, once.
  assert.deepEqual(navigateCalls, [{ view: 'telemetry', opts: { subview: 'traces', params: { trace_id: 'tr-1' } } }]);
  assert.equal(calls.filter((p) => p === '/api/traces/tr-1?payloads=0&view=turns').length, 0);
  await telemetryView.refresh(ctx);
  await telemetryView.refresh(ctx);
  assert.equal(calls.filter((p) => p === '/api/traces/tr-1?payloads=0&view=turns').length, 1);
  assert.equal(ctx.root.querySelector('.traces-table'), null, 'an open trace replaces the list');
  const spanRows = ctx.root.querySelectorAll('[data-span-id]');
  assert.equal(spanRows.length, 2, 'cycle-safe traversal must visit each span exactly once');

  // Click child span via delegated [data-span-id]
  const childTrigger = ctx.root.querySelector('[data-span-id="sp-child"]');
  assert.ok(childTrigger);
  childTrigger.click();

  const inspector = ctx.root.querySelector('.span-inspector');
  assert.ok(inspector, 'span payload inspector should render');
  assert.ok(inspector.textContent.includes('search_code'));
  assert.ok(inspector.textContent.includes(xssPayload));
  assert.equal(inspector.querySelector('script'), null);
  assert.equal(inspector.querySelector('img'), null);

  // Shortcuts select a span without a request, and the row list keeps its place on refresh.
  const requests = calls.length;
  assert.equal(ctx.root.querySelector('[data-jump-kind="error"]').dataset.jumpSpan, 'sp-child');
  ctx.root.querySelector('[data-jump-kind="slowest"]').click();
  assert.equal(calls.length, requests);
  ctx.root.querySelector('.waterfall-list').scrollTop = 420;
  await telemetryView.refresh(ctx);
  assert.equal(ctx.root.querySelector('.waterfall-list').scrollTop, 420);

  // Back removes only trace_id and returns to the list.
  ctx.state.params.agent_id = 'agent-1';
  ctx.root.querySelector('[data-action="close-waterfall"]').click();
  assert.deepEqual(navigateCalls.at(-1).opts.params, { agent_id: 'agent-1' });
  await telemetryView.refresh(ctx);
  assert.equal(ctx.root.querySelector('.waterfall-panel'), null);
  assert.ok(ctx.root.querySelector('.traces-table'));

  telemetryView.unmount(ctx);
});

test('a shortcut to a span that the transcript leaves out opens the timeline', async () => {
  const node = (id, extra) => ({ span: { trace_id: 't6', span_id: id, status: 'ok', start_ns: 1, ...extra }, children: [] });
  const { ctx } = makeCtx({
    state: { subview: 'traces', window: '24h', params: { trace_id: 't6', tab: 'transcript' } },
    responder: (path) => (path.startsWith('/api/traces/t6')
      ? { trace_id: 't6', span_count: 2, roots: [node('reply', { op_name: 'chat', duration_ms: 5 }), node('internal', { op_name: 'fs.read_file', duration_ms: 900 })] }
      : { enabled: true, traces: [] }),
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await new Promise((r) => setTimeout(r, 5));
  assert.ok(ctx.root.querySelector('[data-step="reply"]'));
  assert.equal(ctx.root.querySelector('[data-step="internal"]'), null);
  const slowest = ctx.root.querySelector('[data-jump-kind="slowest"]');
  assert.equal(slowest.dataset.jumpSpan, 'internal');
  slowest.click();
  assert.equal(ctx.root.querySelector('.transcript-pane'), null);
  assert.match(ctx.root.querySelector('.span-inspector').textContent, /fs\.read_file/);
  assert.equal(ctx.state.params.tab, undefined);
  assert.equal(ctx.state.params.span_id, 'internal');
  // The tab still opens with that span selected.
  ctx.root.querySelector('[data-trace-tab="transcript"]').click();
  assert.ok(ctx.root.querySelector('.transcript-pane'));
  telemetryView.unmount(ctx);
});

test('an unknown trace shows the API error with Retry and Back', async () => {
  const { ctx } = makeCtx({
    state: { subview: 'traces', window: '24h', params: { trace_id: 'missing' } },
    responder: (path) => {
      if (path === '/api/traces/missing?payloads=0&view=turns') throw new Error('trace not found');
      return path.startsWith('/api/traces?') ? { enabled: true, traces: [] } : {};
    },
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await new Promise((r) => setTimeout(r, 5));
  const panel = ctx.root.querySelector('.waterfall-panel');
  assert.match(panel.textContent, /trace not found/);
  assert.match(panel.textContent, /Retry/);
  assert.ok(panel.querySelector('[data-action="close-waterfall"]'));
  telemetryView.unmount(ctx);
});

test('refresh failure preserves last good data and renders inline error banner with Retry', async () => {
  let shouldFail = false;
  const { ctx } = makeCtx({
    state: { subview: 'calls', window: '24h' },
    responder: (path) => {
      if (shouldFail) throw new Error('backend unavailable');
      if (path.startsWith('/api/events')) return sampleEventsPayload();
      if (path.startsWith('/api/dashboard')) return sampleDashboardPayload();
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  assert.match(ctx.root.textContent, /parseTraceWindowParam/);

  // Now fail on refresh -> last good data must stay visible + inline error banner + Retry
  shouldFail = true;
  await telemetryView.refresh(ctx);
  assert.match(ctx.root.textContent, /parseTraceWindowParam/);
  const banner = ctx.root.querySelector('.telemetry-error-banner');
  assert.ok(banner, 'inline error banner should be shown');
  assert.match(banner.textContent, /backend unavailable/);
  assert.ok(banner.querySelector('[data-action="retry-active"]'));

  telemetryView.unmount(ctx);
});

test('Call Log supports expandable safe-DOM JSON inspector, 30-row pagination, and backend tool_breakdown', async () => {
  const manyEvents = Array.from({ length: 35 }, (_, i) => ({
    id: `ev-${i}`,
    tool: 'search_code',
    repo: 'tree-db/treedb',
    query_preview: `query-${i}`,
    args_sanitized: JSON.stringify({ query: `query-${i}`, limit: 5 }),
    response_preview: '{"hits":2}',
    latency_ms: 12 + i,
    hits: 2,
    created_at: 1734000000 - i,
  }));
  const dash = sampleDashboardPayload();
  dash.overview.tool_breakdown = dash.overview.tool_health;
  delete dash.overview.tool_health;

  const { ctx } = makeCtx({
    state: { subview: 'calls', window: '24h' },
    responder: (path) => {
      if (path.startsWith('/api/events')) return { count: manyEvents.length, events: manyEvents };
      if (path.startsWith('/api/dashboard')) return dash;
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  // Top tools summary rendered from tool_breakdown
  assert.ok(ctx.root.querySelector('.tool-summary-card[data-tool="search_code"]'));

  // Pagination: initially 30 rows shown, 5 remaining
  const getBodyRows = () => ctx.root.querySelector('.calls-table').querySelector('tbody').querySelectorAll('tr');
  assert.equal(getBodyRows().length, 30);
  const showMoreBtn = ctx.root.querySelector('.pagination-bar').querySelector('button');
  assert.ok(showMoreBtn);
  showMoreBtn.click();
  assert.equal(getBodyRows().length, 35);

  // Expand JSON inspector on ev-0
  const inspectBtn = ctx.root.querySelector('[data-toggle-event="ev-0"]');
  assert.ok(inspectBtn);
  inspectBtn.click();
  const pre = ctx.root.querySelector('.call-inspector-box').querySelector('pre.json-pre');
  assert.ok(pre);
  assert.match(pre.textContent, /"query": "query-0"/);

  telemetryView.unmount(ctx);
});

test('out-of-order filter response is discarded by monotonic request generation counter', async () => {
  let resolveSlow;
  let resolveFast;
  let reqNum = 0;

  const { ctx } = makeCtx({
    state: { subview: 'calls', window: '24h' },
    responder: (path) => {
      if (path.startsWith('/api/dashboard')) return sampleDashboardPayload();
      if (path.startsWith('/api/events')) {
        reqNum += 1;
        if (reqNum === 1) {
          return sampleEventsPayload();
        }
        if (reqNum === 2) {
          // Slow filter response (search_code)
          return new Promise((r) => { resolveSlow = r; });
        }
        // Fast newer filter response (find_symbol)
        return new Promise((r) => { resolveFast = r; });
      }
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  // Trigger slow request (#2)
  const toolInput = ctx.root.querySelector('[data-filter="calls-tool"]');
  toolInput.value = 'search_code';
  ctx.root.querySelector('[data-action="apply-calls-filters"]').click();
  await new Promise((r) => setTimeout(r, 5));

  // Trigger newer request (#3) before #2 resolves
  toolInput.value = 'find_symbol';
  ctx.root.querySelector('[data-action="apply-calls-filters"]').click();
  await new Promise((r) => setTimeout(r, 5));

  // Resolve newer (#3) first
  resolveFast({
    count: 1,
    events: [{ id: 'ev-new', tool: 'find_symbol', query_preview: 'NEWER_RESULT', latency_ms: 5, hits: 1, created_at: 1734000200 }],
  });
  await new Promise((r) => setTimeout(r, 10));
  assert.match(ctx.root.textContent, /NEWER_RESULT/);

  // Now resolve stale (#2) — MUST be discarded!
  resolveSlow({
    count: 1,
    events: [{ id: 'ev-stale', tool: 'search_code', query_preview: 'STALE_OVERWRITE', latency_ms: 5, hits: 1, created_at: 1734000100 }],
  });
  await new Promise((r) => setTimeout(r, 10));

  assert.match(ctx.root.textContent, /NEWER_RESULT/);
  assert.doesNotMatch(ctx.root.textContent, /STALE_OVERWRITE/);

  telemetryView.unmount(ctx);
});

test('partial batch failure on /api/events surfaces retryable error state instead of empty state', async () => {
  const { ctx } = makeCtx({
    state: { subview: 'calls', window: '24h' },
    responder: (path) => {
      if (path.startsWith('/api/events')) {
        const err = new Error('events storage timeout');
        err.status = 500;
        throw err;
      }
      if (path.startsWith('/api/dashboard')) return sampleDashboardPayload();
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  const errBox = ctx.root.querySelector('.error-state');
  assert.ok(errBox, 'retryable error state must render when /api/events fails with no valid snapshot');
  assert.match(errBox.textContent, /events storage timeout/);
  assert.ok(errBox.querySelector('button'), 'error state must include a Retry button');
  assert.doesNotMatch(ctx.root.textContent, /No MCP calls match the current filters/);

  telemetryView.unmount(ctx);
});

test('clearing trace deep-link and trace filters syncs URL via ctx.ui.navigate without agent_id or session_id', async () => {
  const { ctx, navigateCalls } = makeCtx({
    state: {
      subview: 'traces',
      window: '24h',
      params: { session_id: 'sess-deep-1', agent_id: 'agent-deep-1', keep_me: 'yes' },
    },
    responder: (path) => {
      if (path.startsWith('/api/traces/rollups')) return { enabled: true, window: '24h', total_spans: 1, total_traces: 1, top_errors: [] };
      if (path.startsWith('/api/traces')) return { enabled: true, traces: [], total_traces: 0 };
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  const clearChipBtn = ctx.root.querySelector('[data-action="clear-trace-deeplink"]');
  assert.ok(clearChipBtn);
  clearChipBtn.click();
  await new Promise((r) => setTimeout(r, 10));

  assert.equal(navigateCalls.length, 1, 'clear-trace-deeplink must call ctx.ui.navigate');
  assert.equal(navigateCalls[0].view, 'telemetry');
  assert.equal(navigateCalls[0].opts.subview, 'traces');
  assert.deepEqual(navigateCalls[0].opts.params, { keep_me: 'yes' });

  // Re-apply deep-link params and test general Clear filters button
  ctx.state.params = { session_id: 'sess-deep-2', agent_id: 'agent-deep-2', keep_me: 'yes' };
  await telemetryView.refresh(ctx);
  const clearAllBtn = ctx.root.querySelector('[data-action="clear-traces-filters"]');
  assert.ok(clearAllBtn);
  clearAllBtn.click();
  await new Promise((r) => setTimeout(r, 10));

  assert.equal(navigateCalls.length, 2, 'clear-traces-filters must also call ctx.ui.navigate');
  assert.deepEqual(navigateCalls[1].opts.params, { keep_me: 'yes' });

  // A link from the Overview page sets the client or the model.
  ctx.state.params = { client: 'codex', model: 'gpt-x', keep_me: 'yes' };
  await telemetryView.refresh(ctx);
  assert.equal(ctx.root.querySelector('[data-filter="traces-client"]').value, 'codex');
  ctx.root.querySelector('[data-action="clear-traces-filters"]').click();
  await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual(navigateCalls[2].opts.params, { keep_me: 'yes' });

  telemetryView.unmount(ctx);
});

test('The empty Models panel opens the Overview page', async () => {
  const { ctx } = makeCtx({ state: { subview: 'clients', window: '24h' }, responder: () => ({}) });
  let opened = '';
  ctx.ui.navigate = (view) => { opened = view; };
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  [...ctx.root.querySelectorAll('button')].find((b) => b.textContent === 'Open Overview').click();
  assert.equal(opened, 'home');
  telemetryView.unmount(ctx);
});

test('/api/sessions/calls forwards window (when not all) and repo', async () => {
  const { ctx, calls } = makeCtx({
    state: { subview: 'sessions', window: '30d', repo: 'tree-db/treedb' },
    responder: (path) => {
      if (path.startsWith('/api/sessions/calls')) return { session_id: 'sess-30d', count: 0, calls: [] };
      if (path.startsWith('/api/sessions')) {
        return {
          count: 1,
          sessions: [{ session_id: 'sess-30d', agent_id: 'w1', client_name: 'codex', call_count: 2, last_seen_at: 1734000100 }],
        };
      }
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  ctx.root.querySelector('[data-session-id="sess-30d"]').click();
  await new Promise((r) => setTimeout(r, 15));

  const callUrl = calls.find((p) => p.startsWith('/api/sessions/calls?'));
  assert.ok(callUrl, 'should fetch /api/sessions/calls');
  const sp = new URL(callUrl, 'http://localhost').searchParams;
  assert.equal(sp.get('session_id'), 'sess-30d');
  assert.equal(sp.get('window'), '30d');
  assert.equal(sp.get('repo'), 'tree-db/treedb');

  // When window === 'all', omit window param
  calls.length = 0;
  ctx.state.window = 'all';
  ctx.state.repo = '';
  ctx.root.querySelector('[data-session-id="sess-30d"]').click();
  await new Promise((r) => setTimeout(r, 15));

  const callAllUrl = calls.find((p) => p.startsWith('/api/sessions/calls?'));
  const spAll = new URL(callAllUrl, 'http://localhost').searchParams;
  assert.equal(spAll.get('session_id'), 'sess-30d');
  assert.equal(spAll.get('window'), null);
  assert.equal(spAll.get('repo'), null);

  telemetryView.unmount(ctx);
});

test('Call Log renders honest bounded-list caption when all 100 rows are revealed', async () => {
  const hundredEvents = Array.from({ length: 100 }, (_, i) => ({
    id: `ev-${i}`,
    tool: 'search_code',
    repo: 'tree-db/treedb',
    query_preview: `q-${i}`,
    latency_ms: 10,
    hits: 1,
    created_at: 1734000000 - i,
  }));

  const { ctx } = makeCtx({
    state: { subview: 'calls', window: '24h' },
    responder: (path) => {
      if (path.startsWith('/api/events')) return { count: 100, events: hundredEvents };
      if (path.startsWith('/api/dashboard')) return sampleDashboardPayload();
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);

  // Initially 30 shown -> pagination button visible, caption NOT yet shown
  assert.doesNotMatch(ctx.root.textContent, /Showing latest 100 matching calls/);

  // Click Show more until all 100 are revealed (30 -> 60 -> 90 -> 100)
  for (let i = 0; i < 3; i++) {
    const btn = ctx.root.querySelector('.pagination-bar')?.querySelector('button');
    assert.ok(btn, `Show more button should exist on step ${i}`);
    btn.click();
  }

  assert.match(ctx.root.textContent, /Showing latest 100 matching calls — refine filters or Export CSV for more\./);

  telemetryView.unmount(ctx);
});

test('Traces subview auto-loads trace waterfall when trace_id deep-link param is present', async () => {
  const tid = '0123456789abcdef0123456789abcdef';
  const calls = [];
  const { ctx } = makeCtx({
    state: { subview: 'traces', window: '24h', params: { trace_id: tid } },
    responder: (path) => {
      calls.push(path);
      if (path.startsWith('/api/traces/rollups')) return { total_spans: 0 };
      if (path === `/api/traces/${tid}?payloads=0&view=turns`) {
        return {
          trace_id: tid,
          roots: [
            {
              span: { span_id: 'sp-root', trace_id: tid, op_name: 'chat', duration_ms: 100, status: 'ok' },
              children: [],
            },
          ],
        };
      }
      if (path.startsWith('/api/traces')) return { traces: [] };
      return {};
    },
  });

  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await new Promise((r) => setTimeout(r, 20));

  assert.ok(calls.includes(`/api/traces/${tid}?payloads=0&view=turns`), `expected /api/traces/${tid} fetch, got ${calls.join(', ')}`);
  assert.equal(ctx.root.querySelectorAll('[data-span-id="sp-root"]').length, 1);

  telemetryView.unmount(ctx);
});

test('fmtCost shows a dash when no cost was reported', () => {
  for (const missing of [0, undefined, null, '', -1, NaN, Infinity]) {
    assert.equal(fmtCost(missing), '—', String(missing));
  }
  assert.equal(fmtCost(18.28), '$18.280');
  assert.equal(fmtCost(0.0042), '$0.0042');
  assert.equal(fmtCost(1.23, true), '~$1.230');
  assert.equal(fmtCost(0, true), '—');
});

test('Traces tab says when totals or the list are partial', async () => {
  const render = async ({ rollTruncated, listTruncated, hasMore = false, rows = 1 }) => {
    const { ctx } = makeCtx({
      state: { subview: 'traces', window: '24h' },
      responder: (path) => {
        if (path.startsWith('/api/traces/rollups')) {
          return { enabled: true, total_spans: 20000, total_traces: 9, truncated: rollTruncated, top_errors: [] };
        }
        if (path.startsWith('/api/traces')) {
          const traces = Array.from({ length: rows }, (_, i) => ({ trace_id: `t${i}`, status: 'ok', span_count: 1 }));
          return { enabled: true, truncated: listTruncated, has_more: hasMore, total_traces: rows, traces };
        }
        return {};
      },
    });
    await telemetryView.mount(ctx);
    await telemetryView.refresh(ctx);
    const note = ctx.root.querySelector('.trace-partial-note');
    const out = { note: note?.textContent || '', role: note?.getAttribute('role') || '', text: ctx.root.textContent };
    telemetryView.unmount(ctx);
    return out;
  };

  const both = await render({ rollTruncated: true, listTruncated: true });
  assert.equal(both.note, 'Partial data: totals cover the newest 20,000 spans scanned, not the full window. Partial list: the scan stopped early, so traces may be missing and row totals may be low.');
  assert.equal(both.role, 'status');
  assert.doesNotMatch(both.text, /\$0\.00/);

  const listOnly = await render({ rollTruncated: false, listTruncated: true });
  assert.equal(listOnly.note, 'Partial list: the scan stopped early, so traces may be missing and row totals may be low.');

  const moreRows = await render({ rollTruncated: false, listTruncated: false, hasMore: true, rows: 50 });
  assert.equal(moreRows.note, 'The list shows the newest 50 matching traces. Older ones exist.');

  const moreAndCut = await render({ rollTruncated: false, listTruncated: true, hasMore: true, rows: 50 });
  assert.match(moreAndCut.note, /Older ones exist\. Partial list: the scan stopped early/);

  const complete = await render({ rollTruncated: false, listTruncated: false, rows: 50 });
  assert.equal(complete.note, '');
});

test('summarizeCall gives one short line and never throws', () => {
  const q = (o, extra) => summarizeCall({ query_preview: JSON.stringify(o), ...extra });
  assert.equal(q({ repo: 'example/engine', query: 'leaf  page\ncache', top_k: 5 }), 'leaf page cache');
  assert.equal(q({ repo: 'example/engine', names: ['Open', 'Close'] }), 'Open, Close');
  assert.equal(q({ paths: [{ path: 'a.go', start_line: 1 }, 'b.go'] }), 'a.go, b.go');
  assert.equal(q({ query: '', repo: 'example/engine' }), 'example/engine');
  assert.equal(q({ limit: 5 }), '{"limit":5}');

  const cut = '{"repo":"example/engine","query":"leaf pa';
  assert.equal(summarizeCall({ query_preview: cut }), cut);
  assert.equal(summarizeCall({ query_preview: cut, args_sanitized: '{"query":"leaf page"}' }), 'leaf page');

  assert.equal(q({ query: 'x' }, { is_error: true, error_msg: 'deadline exceeded' }), 'deadline exceeded · x');
  assert.equal(summarizeCall({ is_error: true, error_msg: 'boom' }), 'boom');
  for (const empty of [{}, null, { query_preview: '  ' }, { query_preview: 'null' }.missing]) {
    assert.equal(summarizeCall(empty), '—');
  }
  const long = summarizeCall({ query_preview: 'word '.repeat(80) });
  assert.ok(long.length <= 120 && long.endsWith('…'), long);
});

test('Call Log rows show the summary, and Inspect keeps the full text', async () => {
  const preview = JSON.stringify({ repo: 'example/engine', query: 'leaf page', response_mode: 'passage' });
  const { ctx } = makeCtx({
    state: { subview: 'calls' },
    responder: (path) => (path.startsWith('/api/events') ? { events: [
      { id: 'e1', tool: 'search_code', query_preview: preview },
      { id: 'e2', tool: 'search_code', query_preview: preview, is_error: true, error_msg: 'deadline exceeded' },
    ] } : {}),
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  const cell = ctx.root.querySelector('.query-preview-text');
  assert.equal(cell.textContent, 'leaf page');
  assert.equal(cell.getAttribute('title'), preview);
  const failed = ctx.root.querySelectorAll('.query-preview-text')[1];
  assert.equal(failed.textContent, 'deadline exceeded · leaf page');
  assert.equal(failed.getAttribute('title'), `deadline exceeded\n${preview}`);
  assert.equal(ctx.root.querySelector('.call-inspector-box'), null);
  ctx.root.querySelector('[data-toggle-event="e1"]').click();
  assert.match(ctx.root.querySelector('.call-inspector-box').textContent, /response_mode/);
  telemetryView.unmount(ctx);
});

test('older traces come page by page, and a long trace is listed once', async () => {
  const row = (id) => ({ trace_id: id, status: 'ok' });
  // The last time of a page leads to the next one.
  const pages = {
    '': { traces: [row('long'), row('a')], older_until: '2024-01-03T00:00:00Z', older_after: 'a' },
    '2024-01-03T00:00:00Z': { traces: [row('b'), row('long')], older_until: '2024-01-02T00:00:00Z' },
    '2024-01-02T00:00:00Z': { traces: [row('long')], older_until: '2024-01-01T00:00:00Z' },
    '2024-01-01T00:00:00Z': { traces: [row('c')] },
  };
  const { ctx, calls } = makeCtx({
    state: { subview: 'traces' },
    responder: (path) => (path.startsWith('/api/traces?')
      ? { enabled: true, has_more: true, ...pages[new URL(path, 'http://localhost').searchParams.get('until') || ''] }
      : { enabled: true }),
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  const button = (name) => ctx.root.querySelector(`[data-action="traces-${name}"]`);
  const go = async (name) => { button(name).click(); await settle(); await settle(); };
  const rows = () => ctx.root.querySelectorAll('tr').length - 1; // without the heading
  const asked = () => new URL(calls.filter((p) => p.startsWith('/api/traces?')).at(-1), 'http://localhost').searchParams;
  assert.equal(rows(), 2);
  assert.equal(button('newer').disabled, true);
  assert.doesNotMatch(ctx.root.textContent, /Older ones exist/);

  const summary = [];
  ctx.ui.setSearchSummary = (...args) => summary.push(args);
  button('older').click();
  assert.match(ctx.root.textContent, /Loading….*Page 2/s);
  assert.doesNotMatch(ctx.root.textContent, /Showing matches up to|Back to newest/, 'that belongs to a text search');
  assert.equal(summary.at(-1)[1], null, 'no count of traces');
  assert.equal(button('older').disabled, true, 'not before the page is there');
  await settle();
  await settle();
  assert.equal(asked().get('after'), 'a');
  assert.equal(rows(), 1, 'the long trace is on page 1');
  assert.match(ctx.root.textContent, /Page 2, up to/);
  assert.doesNotMatch(ctx.root.textContent, /Showing matches up to/);
  assert.equal(summary.at(-1)[1], null);
  await telemetryView.refresh(ctx);
  assert.equal(asked().get('until'), '2024-01-03T00:00:00Z', 'a refresh stays on the page');

  await go('older');
  assert.equal(asked().get('until'), '2024-01-01T00:00:00Z', 'a page with nothing new is passed over');
  assert.match(ctx.root.textContent, /Page 3/);
  assert.equal(button('older').disabled, true);

  button('newer').click();
  assert.match(ctx.root.textContent, /Loading….*Page 2/s);
  assert.equal(ctx.root.querySelectorAll('tr').length, 0, 'not the traces of page 3');
  await settle();
  await settle();
  assert.match(ctx.root.textContent, /Page 2/);
  assert.equal(rows(), 1);
  await go('newer');
  assert.equal(asked().get('until'), null);
  assert.match(ctx.root.textContent, /Page 1/);

  await go('older');
  ctx.state.params = { client: 'pi' };
  await telemetryView.refresh(ctx);
  assert.equal(asked().get('until'), null, 'another filter starts at the newest');
  telemetryView.unmount(ctx);
});

test('a text search marks matches, says what it covered, and continues with older ones', async () => {
  let search = { indexed: true, since_ns: 1734000000000000000, older_until: '2024-12-12T10:39:59.999999999Z', older_after: 't1' };
  const row = { trace_id: 't1', root_op_name: 'chat', status: 'ok', match_field: 'reply', match_snippet: 'a Cache <img src=x> miss (cache)' };
  const { ctx, calls } = makeCtx({
    state: { subview: 'traces', search: 'cache (' },
    responder: (path) => (path.startsWith('/api/traces?') ? { enabled: true, traces: search.recent_spans ? [] : [row], truncated: true, has_more: true, search } : { enabled: true }),
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  assert.deepEqual(ctx.root.querySelectorAll('mark').map((n) => n.textContent), ['Cache', '(', 'cache']);
  assert.equal(ctx.root.querySelector('img'), null);
  assert.match(ctx.root.textContent, /In the reply: .*Searched back to|Searched back to.*In the reply: /s);
  assert.doesNotMatch(ctx.root.textContent, /Partial list|Older ones exist/);

  const act = (name) => ctx.root.querySelector(`[data-action="${name}"]`);
  act('traces-search-older').click();
  await settle();
  assert.match(calls.filter((p) => p.startsWith('/api/traces?')).at(-1), /until=2024-12-12T10%3A39%3A59\.999999999Z&after=t1/);
  assert.match(ctx.root.textContent, /Showing matches up to/);
  await telemetryView.refresh(ctx);
  assert.match(calls.filter((p) => p.startsWith('/api/traces?')).at(-1), /until=/, 'a refresh stays on the older page');
  act('traces-search-newest').click();
  await settle();
  assert.doesNotMatch(calls.filter((p) => p.startsWith('/api/traces?')).at(-1), /until=/);

  ctx.state.search = 'not loaded yet';
  act('traces-search-older').click();
  await settle();
  assert.doesNotMatch(calls.filter((p) => p.startsWith('/api/traces?')).at(-1), /until=/, 'the button of the search before does not page the new one');
  ctx.state.search = 'cache (';
  await telemetryView.refresh(ctx);

  act('traces-search-older').click();
  await settle();
  ctx.state.search = 'other';
  await telemetryView.refresh(ctx);
  ctx.state.search = 'cache (';
  await telemetryView.refresh(ctx);
  assert.doesNotMatch(calls.filter((p) => p.startsWith('/api/traces?')).at(-1), /until=/, 'coming back to a search starts at the newest too');
  ctx.state.search = 'other';
  search = { indexed: true, recent_spans: 2000 };
  await telemetryView.refresh(ctx);
  assert.doesNotMatch(calls.filter((p) => p.startsWith('/api/traces?')).at(-1), /until=/, 'a new search starts at the newest');
  assert.match(ctx.root.textContent, /No matching prompt, reply or error\..*newest 2,000 spans only/);
  telemetryView.unmount(ctx);
});

test('a trace link shows the setup notice when tracing is off', async () => {
  const { ctx } = makeCtx({
    state: { subview: 'traces', window: '24h', params: { trace_id: 't5' } },
    responder: (path) => (path.startsWith('/api/traces') ? { enabled: false, traces: [], roots: [] } : {}),
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await new Promise((r) => setTimeout(r, 0));
  assert.match(ctx.root.textContent, /trace storage is not enabled/);
  assert.doesNotMatch(ctx.root.textContent, /No spans found/);
  telemetryView.unmount(ctx);
});

test('an open trace stays on screen while its list is still failing to load', async () => {
  let hold = null;
  const { ctx } = makeCtx({
    state: { subview: 'traces', window: '24h', params: { trace_id: 't5' } },
    responder: (path) => {
      if (path.startsWith('/api/traces/t5')) {
        return { enabled: true, trace_id: 't5', total_spans: 1, roots: [{ span_id: 's1', op_name: 'chat', duration_ms: 5 }] };
      }
      if (hold) return hold;
      throw new Error('list unavailable');
    },
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await new Promise((r) => setTimeout(r, 0));
  assert.ok(ctx.root.querySelector('.waterfall-row'), 'trace is drawn');
  hold = new Promise(() => {});
  void telemetryView.refresh(ctx);
  await new Promise((r) => setTimeout(r, 0));
  assert.ok(ctx.root.querySelector('.waterfall-row'), 'trace is not replaced by a skeleton');
  telemetryView.unmount(ctx);
});

const settle = () => new Promise((resolve) => { setTimeout(resolve, 0); });

test('trace filters are read from the URL and written to it', async () => {
  const params = { agent_id: 'agent-1', session_id: 's-1', status: 'error', other: 'x' };
  const { ctx, calls, navigateCalls } = makeCtx({
    state: { subview: 'traces', params },
    responder: (path) => (path.includes('group_by=client')
      ? { series: [{ key: 'pi' }, { key: 'codex' }, { key: '' }, { key: 'rest', other: true }] }
      : { enabled: true, traces: [{ trace_id: 't-1', agent_id: 'agent-1', status: 'error', error_count: 2 }] }),
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await settle();
  const field = (name) => ctx.root.querySelector(`[data-filter="traces-${name}"]`);
  assert.equal(field('status').value, 'error');
  assert.deepEqual(ctx.root.querySelector('#traces-client-values').querySelectorAll('option').map((o) => o.getAttribute('value')), ['codex', 'pi']);
  assert.match(ctx.root.textContent, /totals are for all traces/);
  const list = () => new URL(calls.filter((p) => p.startsWith('/api/traces?')).at(-1), 'http://localhost').searchParams;
  assert.equal(list().get('status'), 'error');

  // Typing waits for Enter. A chosen suggestion does not, nor does a value that is not suggested.
  const before = navigateCalls.length;
  const client = field('client');
  client.value = 'pi';
  client.dispatchEvent({ type: 'input', inputType: 'insertText', target: client });
  assert.equal(navigateCalls.length, before);
  client.dispatchEvent({ type: 'input', target: client });
  assert.deepEqual(navigateCalls.at(-1).opts.params, { ...params, client: 'pi' });
  client.value = 'rare-client';
  client.dispatchEvent({ type: 'change', target: client });
  assert.deepEqual(navigateCalls.at(-1).opts.params, { ...params, client: 'rare-client' });

  // Back
  ctx.state.params = {};
  await telemetryView.refresh(ctx);
  assert.equal(field('status').value, '');
  assert.equal(list().get('agent_id'), null);
  assert.equal(ctx.root.querySelector('[data-action="clear-trace-deeplink"]'), null);

  // The name in a row filters by it.
  ctx.root.querySelector('[data-trace-agent]').click();
  assert.deepEqual(navigateCalls.at(-1).opts.params, { agent_id: 'agent-1' });
  telemetryView.unmount(ctx);
});

test('two quick filter changes both count, and a late ID answer does not replace a newer one', async () => {
  const waiting = {};
  const { ctx, navigateCalls } = makeCtx({
    state: { subview: 'traces', params: {}, search: '' },
    responder: (path) => (path.startsWith('/api/traces/find')
      ? new Promise((r) => { waiting[new URL(path, 'http://localhost').searchParams.get('id')] = r; })
      : { enabled: true, traces: [] }),
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  const change = (name, value) => {
    const node = ctx.root.querySelector(`[data-filter="traces-${name}"]`);
    node.value = value;
    node.dispatchEvent({ type: 'change', target: node });
  };
  change('client', 'pi');
  change('status', 'error');
  assert.deepEqual(navigateCalls.at(-1).opts.params, { client: 'pi', status: 'error' });

  ctx.state.search = 'aaaa-1111';
  await telemetryView.refresh(ctx);
  ctx.state.search = 'bbbb-2222';
  await telemetryView.refresh(ctx);
  waiting['bbbb-2222']({ found: true, field: 'session_id', value: 'bbbb-2222' });
  await settle();
  waiting['aaaa-1111']({ found: true, field: 'session_id', value: 'aaaa-1111' });
  await settle();
  assert.match(ctx.root.textContent, /bbbb-2222 is a session/);
  telemetryView.unmount(ctx);
});

test('a failed list of clients is asked for again, and does not empty the one shown', async () => {
  let fail = false;
  const { ctx, calls } = makeCtx({
    state: { subview: 'traces', window: '1h' },
    responder: (path) => {
      if (fail && path.includes('group_by=')) throw new Error('busy');
      return path.includes('group_by=client') ? { series: [{ key: 'pi' }] } : { enabled: true, traces: [], series: [], agents: [] };
    },
  });
  const asked = () => calls.filter((p) => p.includes('group_by=client')).length;
  const names = () => ctx.root.querySelector('#traces-client-values')?.querySelectorAll('option').map((o) => o.getAttribute('value'));
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await settle();
  const first = asked();
  await telemetryView.refresh(ctx);
  await settle();
  assert.equal(asked(), first, 'read once for each period');
  fail = true;
  ctx.state.window = '24h';
  await telemetryView.refresh(ctx);
  await settle();
  assert.equal(asked(), first + 1);
  assert.deepEqual(names(), ['pi']);
  await telemetryView.refresh(ctx);
  await settle();
  assert.equal(asked(), first + 2, 'asked again after a failure');
  telemetryView.unmount(ctx);
});

test('a redraw keeps the field that somebody types in', () => {
  const had = globalThis.document;
  const node = (filter, value, applied) => ({ dataset: { filter, applied }, value, type: 'search', selectionStart: 2, selectionEnd: 2, focus() { this.focused = true; }, setSelectionRange(...r) { this.range = r; } });
  try {
    const run = (old, now) => {
      globalThis.document = { activeElement: old };
      let drawn = false;
      keepField({ contains: () => true, querySelector: () => (drawn ? now : null) }, () => { drawn = true; });
      return now;
    };
    const typing = run(node('traces-tool_name', 'gre', ''), node('traces-tool_name', '', ''));
    assert.deepEqual([typing.value, typing.focused, typing.range], ['gre', true, [2, 2]]);
    const back = run(node('traces-tool_name', 'grep', 'grep'), node('traces-tool_name', '', ''));
    assert.deepEqual([back.value, back.focused], ['', undefined], 'the page changed the filter');
    const found = run(node('traces-id', 'abc'), node('traces-id', ''));
    assert.deepEqual([found.value, found.focused], ['', undefined]);
  } finally {
    globalThis.document = had;
  }
});

test('a late answer about an ID is ignored by someone who typed on or went elsewhere', async () => {
  let answer;
  const { ctx, navigateCalls } = makeCtx({
    state: { subview: 'traces' },
    responder: (path) => (path.startsWith('/api/traces/find') ? new Promise((resolve) => { answer = resolve; }) : { enabled: true, traces: [] }),
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  const input = () => ctx.root.querySelector('[data-filter="traces-id"]');
  const type = (text) => { const i = input(); i.value = text; i.dispatchEvent({ type: 'input', target: i }); };
  const submit = () => ctx.root.querySelector('.traces-find').dispatchEvent({ type: 'submit', preventDefault() {} });
  for (const found of [{ found: true, field: 'trace_id', value: 'tr-1' }, { found: false }]) {
    type('first-id');
    submit();
    type('second-id');
    answer(found);
    await settle();
    assert.equal(navigateCalls.length, 0);
    assert.equal(input().value, 'second-id');
    assert.equal(ctx.root.querySelector('[role="alert"]'), null);
  }
  submit();
  answer({ found: true, field: 'trace_id', value: 'tr-2' });
  await settle();
  assert.equal(navigateCalls.length, 1);
  telemetryView.unmount(ctx);
});

test('an ID opens what it names, from its own field and from the search', async () => {
  const answers = {
    'tr-12345678': { found: true, field: 'trace_id', value: 'tr-12345678' },
    '76520e1c': { found: true, field: 'session_id', value: '76520e1c-long' },
    'worker-one': { found: true, field: 'agent_id', value: 'Worker-One' },
  };
  const { ctx, calls, navigateCalls } = makeCtx({
    state: { subview: 'traces', params: { agent_id: 'before', client: 'pi' } },
    responder: (path) => (path.startsWith('/api/traces/find')
      ? answers[new URL(path, 'http://localhost').searchParams.get('id')] || { found: false }
      : { enabled: true, traces: [] }),
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  const find = async (text) => {
    const input = ctx.root.querySelector('[data-filter="traces-id"]');
    input.value = text;
    input.dispatchEvent({ type: 'input', target: input });
    ctx.root.querySelector('.traces-find').dispatchEvent({ type: 'submit', preventDefault() {} });
    await settle();
    return navigateCalls.at(-1)?.opts.params;
  };
  await find('nothing-here');
  assert.equal(navigateCalls.length, 0);
  assert.match(ctx.root.querySelector('[role="alert"]').textContent, /No trace, session or agent is called “nothing-here”/);
  assert.deepEqual(await find('worker-one'), { client: 'pi', agent_id: 'Worker-One' });
  assert.deepEqual(await find('76520e1c'), { client: 'pi', session_id: '76520e1c-long' });

  // The search box takes IDs too, but does not leave the page while somebody types.
  const before = navigateCalls.length;
  ctx.state.params = {};
  ctx.state.search = 'plain words';
  await telemetryView.refresh(ctx);
  const finds = () => calls.filter((p) => p.startsWith('/api/traces/find')).length;
  const count = finds();
  ctx.state.search = '76520e1c';
  await telemetryView.refresh(ctx);
  await settle();
  assert.equal(finds(), count + 1);
  assert.equal(navigateCalls.length, before);
  assert.match(ctx.root.textContent, /76520e1c-long is a session/);
  ctx.root.querySelector('[data-action="traces-open-match"]').click();
  assert.deepEqual(navigateCalls.at(-1).opts, { subview: 'traces', search: '', params: { session_id: '76520e1c-long' } });

  assert.deepEqual(await find('tr-12345678'), { session_id: '76520e1c-long', trace_id: 'tr-12345678' });
  telemetryView.unmount(ctx);
});

test('a refresh replaces a search that is still waiting to start', async () => {
  const { ctx, calls } = makeCtx({ state: { subview: 'traces', search: 'typed' }, responder: () => ({ enabled: true, traces: [] }) });
  await telemetryView.mount(ctx);
  telemetryView.onSearch({ ...ctx, state: { ...ctx.state } }, 'typed');
  ctx.state.search = 'restored';
  await telemetryView.refresh(ctx);
  await new Promise((resolve) => { setTimeout(resolve, 200); });
  assert.ok(calls.some((p) => p.includes('q=restored')));
  assert.ok(!calls.some((p) => p.includes('q=typed')), 'the replaced search must not run');
  telemetryView.unmount(ctx);
});

test('Back between spans selects without a request, also while the trace is loading', async () => {
  let release;
  const spans = ['a', 'b'].map((id) => ({ span: { trace_id: 't', span_id: id, op_name: id, start_ns: 1, duration_ms: 1 }, has_payload: false }));
  const { ctx, calls } = makeCtx({
    state: { subview: 'traces', params: { trace_id: 't', span_id: 'b' } },
    responder: (path) => (path.startsWith('/api/traces/t?') ? new Promise((r) => { release = () => r({ trace_id: 't', roots: spans }); }) : { enabled: true, traces: [] }),
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  const requests = calls.length;
  const go = (span) => {
    ctx.state.params = { trace_id: 't', span_id: span };
    telemetryView.onSpanChange(ctx);
  };
  const selected = () => ctx.root.querySelectorAll('[data-span-id]').find((n) => n.getAttribute('aria-selected') === 'true')?.dataset.spanId;
  go('a');
  release();
  await settle();
  assert.equal(selected(), 'a', 'the span chosen while loading wins');
  go('b');
  assert.equal(selected(), 'b');
  assert.equal(calls.length, requests);

  // A refresh leaves a keyboard move alone; Back during it wins and is not undone later.
  let kept = 0;
  const press = (name) => ctx.root.querySelector('.waterfall-list').dispatchEvent({
    type: 'keydown', key: name, target: ctx.root.querySelector(`[data-span-id="${selected()}"]`), preventDefault() { kept += 1; },
  });
  press('ArrowUp');
  press('ArrowUp');
  assert.equal(kept, 2, 'a key with nowhere to go must not scroll the page');
  press('x');
  assert.equal(kept, 2);
  await telemetryView.refresh(ctx);
  assert.equal(selected(), 'a');
  press('ArrowDown');
  go('a');
  press('ArrowDown');
  assert.equal(selected(), 'b');
  go('');
  await new Promise((r) => { setTimeout(r, 260); });
  assert.equal(selected(), undefined);
  assert.equal(ctx.state.params.span_id, '');

  // A held key has not settled when its first repeat is late. Letting go settles it.
  go('a');
  press('ArrowDown');
  await new Promise((r) => { setTimeout(r, 260); });
  assert.equal(ctx.state.params.span_id, 'a');
  ctx.root.querySelector('.waterfall-list').dispatchEvent({ type: 'keyup', key: 'ArrowDown' });
  await new Promise((r) => { setTimeout(r, 260); });
  assert.equal(ctx.state.params.span_id, 'b');
  telemetryView.unmount(ctx);
});

test('span payloads load on selection, late replies are ignored, and errors can be retried', async () => {
  const calls = [];
  const waiting = new Map();
  const span = (id) => ({ span: { span_id: id, op_name: 'chat', status: 'ok', duration_ms: 5 }, has_payload: id !== 'bare' });
  const { ctx } = makeCtx({
    state: { subview: 'traces', window: '24h', params: { trace_id: 't5' } },
    responder: (path) => {
      calls.push(path);
      const m = path.match(/^\/api\/traces\/t5\/spans\/(\w+)$/);
      if (m) return new Promise((resolve, reject) => waiting.set(m[1], { resolve, reject }));
      if (path.startsWith('/api/traces/t5')) return { enabled: true, trace_id: 't5', roots: ['a', 'b', 'bare'].map(span) };
      return { enabled: true, traces: [] };
    },
  });
  const tick = () => new Promise((r) => setTimeout(r, 0));
  const pick = async (id) => { ctx.root.querySelector(`[data-span-id="${id}"]`).click(); await tick(); };
  const inspector = () => ctx.root.querySelector('.span-inspector').textContent;
  const spanCalls = () => calls.filter((p) => p.includes('/spans/')).length;
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await tick();
  assert.ok(calls.includes('/api/traces/t5?payloads=0&view=turns'));
  assert.equal(spanCalls(), 0);

  await pick('a');
  assert.match(inspector(), /Loading span details/);
  await pick('b');
  waiting.get('a').resolve({ span: { span_id: 'a', output_text: 'late text' } });
  await tick();
  assert.doesNotMatch(inspector(), /late text/);
  waiting.get('b').resolve({ span: { span_id: 'b', output_text: 'text of b' } });
  await tick();
  assert.match(inspector(), /text of b/);

  await pick('bare');
  assert.match(inspector(), /No payload fields/);
  await pick('b');
  assert.match(inspector(), /text of b/);
  assert.equal(spanCalls(), 2, 'a loaded span is kept, and a span without payload is not requested');

  // The reply to "a" arrives while a span without payload is selected.
  await pick('a');
  await pick('bare');
  waiting.get('a').resolve({ span: { span_id: 'a', output_text: 'late text' } });
  await tick();
  await pick('a');
  assert.equal(spanCalls(), 4, 'a dropped reply is requested again');
  waiting.get('a').reject(new Error('span fetch failed'));
  await tick();
  assert.match(inspector(), /span fetch failed/);
  telemetryView.unmount(ctx);
});

test('a 10,000-span trace draws few rows, and find, collapse and keys still reach the others', async () => {
  const roots = Array.from({ length: 1000 }, (_, i) => ({
    span: { span_id: `p${i}`, op_name: 'chat', status: 'ok', duration_ms: 90 },
    children: Array.from({ length: 9 }, (__, j) => ({
      span: { span_id: `p${i}c${j}`, op_name: 'execute_tool', status: i === 900 && j === 4 ? 'error' : 'ok', duration_ms: 5 },
    })),
  }));
  const { ctx } = makeCtx({
    state: { subview: 'traces', window: '24h', params: { trace_id: 't5' } },
    responder: (path) => (path.startsWith('/api/traces/t5') ? { enabled: true, trace_id: 't5', roots } : { enabled: true, traces: [] }),
  });
  const rows = () => ctx.root.querySelectorAll('.waterfall-row');
  const row = (id) => ctx.root.querySelector(`[data-span-id="${id}"]`);
  const act = (name) => ctx.root.querySelector(`[data-action="${name}"]`).click();
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await new Promise((r) => setTimeout(r, 0));
  assert.ok(rows().length > 10 && rows().length < 150, `${rows().length} rows drawn`);
  assert.equal(row('p900c4'), null);
  assert.equal(row('p0').getAttribute('aria-expanded'), 'true');
  assert.equal(row('p0c3').getAttribute('aria-level'), '2');
  assert.equal(row('p0c3').getAttribute('aria-posinset'), '4');
  assert.equal(row('p0c3').getAttribute('aria-setsize'), '9');

  act('trace-collapse-all');
  assert.equal(row('p0c3'), null);
  assert.equal(row('p0').getAttribute('aria-expanded'), 'false');

  const find = ctx.root.querySelector('.trace-find');
  find.value = 'error';
  find.dispatchEvent({ type: 'input' });
  assert.equal(ctx.root.querySelector('.trace-find-count').textContent, '1 match');
  act('trace-find-next');
  assert.equal(row('p900c4').getAttribute('aria-selected'), 'true');
  assert.equal(ctx.root.querySelector('.trace-find').value, 'error');
  assert.equal(ctx.root.querySelector('.trace-find-count').textContent, '1 of 1');
  assert.ok(rows().length < 150, `${rows().length} rows drawn`);

  row('p900').querySelector('[data-toggle-span]').click();
  assert.equal(row('p900').getAttribute('aria-expanded'), 'false');

  // The selected row is now hidden. Keys act on the row that has focus.
  const key = (name) => row('p900').closest('.waterfall-list').dispatchEvent({
    type: 'keydown', key: name, target: row('p900'), preventDefault() {},
  });
  key('ArrowRight');
  assert.equal(row('p900').getAttribute('aria-expanded'), 'true');
  key('ArrowUp');
  assert.equal(row('p899').getAttribute('aria-selected'), 'true');
  // Switching tabs records the span that the keys reached.
  assert.notEqual(ctx.state.params.span_id, 'p899');
  ctx.root.querySelector('[data-trace-tab="transcript"]').click();
  assert.equal(ctx.state.params.span_id, 'p899');
  telemetryView.unmount(ctx);
});

test('a grouped Claude session shows event names and the permission decision', async () => {
  const span = (span_id, op_name, more = {}) => ({ span_id, op_name, status: 'ok', duration_ms: 5, ...more });
  const roots = [{
    span: span('view-1', 'Turn 1'),
    children: [
      { span: span('log-a', 'log_event'), label: 'user_prompt' },
      { span: span('log-b', 'execute_tool', { tool_name: 'Bash' }), decision: 'accept', merged_span_ids: ['log-c'] },
      { span: span('log-h', 'log_event', { duration_ms: 2000 }), label: 'Stop', merged_span_ids: ['log-g'], has_payload: true },
    ],
  }];
  const { ctx } = makeCtx({
    state: { subview: 'traces', window: '24h', params: { trace_id: 't5' } },
    responder: (path) => {
      if (path.includes('/spans/log-g')) return { span: span('log-g', 'log_event', { attributes_json: '{"hook":"start text"}' }) };
      if (path.includes('/spans/log-h')) return { span: span('log-h', 'log_event', { duration_ms: 0, output_text: 'hook text' }) };
      return /traces\/t[56]/.test(path) ? { enabled: true, trace_id: 't5', roots } : { enabled: true, traces: [] };
    },
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(ctx.root.querySelectorAll('.waterfall-op').map((n) => n.textContent), ['Turn 1', 'user_prompt', 'execute_tool:Bash', 'Stop']);
  ctx.root.querySelector('[data-span-id="log-b"]').click();
  assert.match(ctx.root.querySelector('.span-inspector').textContent, /Permissionaccept/);
  ctx.root.querySelector('[data-span-id="log-a"]').click();
  assert.match(ctx.root.querySelector('.span-inspector').textContent, /Span Inspector · user_prompt/);
  ctx.root.querySelector('[data-span-id="log-h"]').click();
  const before = ctx.root.querySelector('.span-inspector').textContent.match(/Duration(.*?)(?=Loading|Tokens|$)/)[1];
  await new Promise((r) => setTimeout(r, 0));
  const loaded = ctx.root.querySelector('.span-inspector').textContent;
  assert.match(loaded, /hook text/);
  assert.match(loaded, /earlier event in this step \(log-g\).*start text/s);
  assert.ok(loaded.includes(`Duration${before}`), 'loading the texts must not replace the combined duration');

  // A link to the event that was merged away opens the row that stands for it.
  const selected = () => ctx.root.querySelectorAll('[data-span-id]').find((n) => n.getAttribute('aria-selected') === 'true')?.dataset.spanId;
  ctx.state.params = { trace_id: 't5', span_id: 'log-c' };
  telemetryView.onSpanChange(ctx);
  assert.equal(selected(), 'log-b');
  ctx.state.params = { trace_id: 't6', span_id: 'log-g' };
  roots[0].children.reverse();
  await telemetryView.refresh(ctx);
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(selected(), 'log-h');
  telemetryView.unmount(ctx);
});

test('trace rows show their title, and internals are hidden until asked for', async () => {
  const calls = [];
  const { ctx } = makeCtx({
    state: { subview: 'traces', window: '24h' },
    responder: (path) => {
      calls.push(path);
      return path.startsWith('/api/traces?')
        ? { enabled: true, traces: [
          { trace_id: 't-1', title: '<b>Search ranking</b>', root_op_name: 'chat', cost_usd: 1.5, cost_estimated: true },
          { trace_id: 't-2', root_op_name: 'chat', cost_usd: 2, session_agent_id: 'agent-a', session_repo: 'example/one' },
          { trace_id: 't-3', agent_id: 'agent-b', session_agent_id: 'agent-a' },
        ] }
        : { enabled: true };
    },
  });
  await telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(ctx.root.querySelectorAll('[data-trace-id]').map((n) => n.textContent), ['Search ranking', 'chat', 't-3']);
  const costs = ctx.root.querySelectorAll('td').filter((n) => /^~?\$/.test(n.textContent));
  assert.deepEqual(costs.map((n) => n.textContent), ['~$1.500', '$2.000']);
  assert.match(costs[0].getAttribute('title'), /Estimated/);
  const cell = (n, col) => ctx.root.querySelectorAll('[data-trace-id]')[n].closest('tr').querySelectorAll('td')[col];
  assert.equal(cell(1, 2).textContent, 'agent-a');
  assert.match(cell(1, 2).getAttribute('title'), /The trace itself does not record it/);
  assert.equal(cell(1, 4).textContent, 'example/one');
  assert.equal(cell(2, 2).textContent, 'agent-b');
  const lists = () => calls.filter((p) => p.startsWith('/api/traces?'));
  assert.match(lists().at(-1), /include_internal=0/);

  const before = lists().length;
  const box = ctx.root.querySelector('[data-filter="traces-show_internal"]');
  box.checked = true;
  box.dispatchEvent({ type: 'change', target: box });
  await telemetryView.refresh(ctx);
  assert.equal(lists().length, before + 1);
  assert.doesNotMatch(lists().at(-1), /include_internal/);
  telemetryView.unmount(ctx);
});

test('P50 and P95 show a dash when no span has a duration', async () => {
  for (const [samples, want] of [[0, '—'], [3, '120ms / 200ms'], [undefined, '120ms / 200ms']]) {
    const { ctx } = makeCtx({
      state: { subview: 'traces', window: '24h' },
      responder: (path) => (path.startsWith('/api/traces/rollups')
        ? { enabled: true, total_spans: 9, latency_samples: samples, p50_latency_ms: 120, p95_latency_ms: 200 }
        : { enabled: true, traces: [] }),
    });
    telemetryView.mount(ctx);
    await telemetryView.refresh(ctx);
    const label = ctx.root.querySelectorAll('.kpi-label').find((n) => n.textContent === 'P50 / P95');
    assert.equal(label.parentNode.querySelector('strong').textContent, want, String(samples));
    telemetryView.unmount?.(ctx);
  }
});

test('a session link shows its calls when the list fails', async () => {
  const { ctx } = makeCtx({
    state: { subview: 'sessions', params: { session_id: 'linked-1' } },
    responder: (path) => {
      if (path.startsWith('/api/sessions/calls')) return { calls: [{ id: 'c1', tool: 'search_code' }] };
      throw new Error('list is broken');
    },
  });
  telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  const text = ctx.root.textContent;
  assert.ok(text.includes('search_code'), text);
  assert.ok(text.includes('list is broken'));
  telemetryView.unmount(ctx);
});

test('a session link opens its calls above the list, once', async () => {
  const { ctx, calls } = makeCtx({
    state: { subview: 'sessions', params: { session_id: 'linked-1' } },
    responder: (path) => (path.startsWith('/api/sessions/calls') ? { calls: [] } : { sessions: [] }),
  });
  telemetryView.mount(ctx);
  await telemetryView.refresh(ctx);
  await telemetryView.refresh(ctx);
  assert.equal(calls.filter((c) => String(c.path || c).startsWith('/api/sessions/calls?session_id=linked-1')).length, 1);
  const text = ctx.root.textContent;
  assert.ok(text.includes('No calls recorded for this session'));
  assert.ok(text.indexOf('No calls recorded for this session') < text.indexOf('Call-by-Call Sessions'));
  telemetryView.unmount(ctx);
});

test('the calls of a long session say that only the newest are shown', async () => {
  for (const [n, want] of [[199, false], [200, true]]) {
    const { ctx } = makeCtx({
      state: { subview: 'sessions', window: '24h', params: { session_id: 'long' } },
      responder: (path) => (path.startsWith('/api/sessions/calls')
        ? { calls: Array.from({ length: n }, (_, i) => ({ id: `c${i}`, tool: 'search_code' })) } : { sessions: [] }),
    });
    await telemetryView.mount(ctx);
    await telemetryView.refresh(ctx);
    await new Promise((r) => { setTimeout(r, 15); });
    assert.equal(ctx.root.querySelectorAll('tr').length > n, true);
    assert.equal(/The newest 200 calls/.test(ctx.root.textContent), want, `${n} calls`);
    telemetryView.unmount?.(ctx);
  }
});
