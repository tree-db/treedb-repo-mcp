import test from 'node:test';
import assert from 'node:assert/strict';

import {
  can,
  createLoginGateState,
  reduceLoginGate,
  deriveGateStatus,
  createAuthClient,
} from './auth.js';
import {
  RPCError,
  isRPCError,
  parseErrorPayload,
  createRPCClient,
} from './rpc.js';
import {
  computeBackoffMs,
  createSSEParser,
  createPushClient,
} from './push.js';
import {
  escapeHTML,
  filterNavItems,
  renderNavLinks,
  renderStatusBanner,
  renderAuthGate,
  renderAppShell,
  createShellController,
} from './shell.js';

test('can() enforces global roles, disabled/unauthenticated checks, and per-repo grants', () => {
  assert.equal(can(null, 'read'), false);
  assert.equal(can({ role: 'admin', authenticated: false }, 'read'), false);
  assert.equal(can({ role: 'admin', disabled: true }, 'read'), false);

  const viewer = { id: 'u1', role: 'viewer' };
  assert.equal(can(viewer, 'read'), true);
  assert.equal(can(viewer, 'write'), false);
  assert.equal(can(viewer, 'admin'), false);

  const member = { id: 'u2', role: 'member' };
  assert.equal(can(member, 'read'), true);
  assert.equal(can(member, 'write'), true);
  assert.equal(can(member, 'delete'), false);

  const admin = { id: 'u3', role: 'admin' };
  assert.equal(can(admin, 'read'), true);
  assert.equal(can(admin, 'write'), true);
  assert.equal(can(admin, 'manage_acl'), true);

  // Per-repo grants as object map with namespace wildcard and explicit deny.
  const granted = {
    id: 'u4',
    role: 'viewer',
    grants: {
      'tree-db/treedb-repo-mcp': 'member',
      'tree-db/*': 'viewer',
      'secret/private': 'none',
    },
  };
  assert.equal(can(granted, 'write', 'tree-db/treedb-repo-mcp'), true);
  assert.equal(can(granted, 'write', 'tree-db/other'), false);
  assert.equal(can(granted, 'read', 'tree-db/other'), true);
  assert.equal(can(granted, 'read', 'secret/private'), false);

  // Per-repo grants as array of grant records.
  const scoped = {
    id: 'u5',
    role: 'viewer',
    repo_scoped: true,
    grants: [
      { repo: 'org/alpha', role: 'member' },
      { repo: 'org/beta', actions: ['read', 'review'] },
    ],
  };
  assert.equal(can(scoped, 'write', 'org/alpha'), true);
  assert.equal(can(scoped, 'review', 'org/beta'), true);
  assert.equal(can(scoped, 'write', 'org/beta'), false);
  assert.equal(can(scoped, 'read', 'org/gamma'), false);
});

test('login gate reducer and deriveGateStatus transition cleanly', () => {
  let state = createLoginGateState();
  assert.equal(state.status, 'loading');
  assert.equal(deriveGateStatus(state), 'loading');

  state = reduceLoginGate(state, { type: 'SESSION_LOADED', principal: null });
  assert.equal(state.status, 'anonymous');
  assert.equal(deriveGateStatus(state), 'anonymous');

  state = reduceLoginGate(state, {
    type: 'SESSION_LOADED',
    principal: { id: 'u1', role: 'viewer' },
  });
  assert.equal(state.status, 'authenticated');
  assert.equal(deriveGateStatus({ ...state, requiredAction: 'read' }), 'authenticated');
  assert.equal(deriveGateStatus({ ...state, requiredAction: 'manage_users' }), 'forbidden');

  state = reduceLoginGate(state, { type: 'SESSION_ERROR', error: 'network down' });
  assert.equal(state.status, 'error');
  assert.equal(state.error, 'network down');

  state = reduceLoginGate(state, { type: 'LOGOUT' });
  assert.equal(state.status, 'anonymous');
  assert.equal(state.principal, null);
});

test('createAuthClient handles 200, 401, 403, and logout', async () => {
  const seen = [];
  let mode = 'ok';
  const fetchImpl = async (url, init) => {
    seen.push({ url, method: init.method });
    if (url.endsWith('/logout')) return new Response(null, { status: 204 });
    if (mode === 'ok') {
      return new Response(JSON.stringify({ principal: { id: 'alice', role: 'member' } }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      });
    }
    if (mode === '401') return new Response('', { status: 401 });
    return new Response('', { status: 403 });
  };

  const statuses = [];
  const auth = createAuthClient({ fetchImpl, onChange: (s) => statuses.push(s.status) });

  await auth.loadSession();
  assert.equal(auth.getState().status, 'authenticated');
  assert.equal(auth.can('write'), true);
  assert.equal(auth.can('admin'), false);

  await auth.logout();
  assert.equal(auth.getState().status, 'anonymous');

  mode = '401';
  await auth.loadSession();
  assert.equal(auth.getState().status, 'anonymous');

  mode = '403';
  await auth.loadSession();
  assert.equal(auth.getState().status, 'forbidden');

  assert.ok(statuses.includes('loading'));
  assert.ok(statuses.includes('authenticated'));
  assert.ok(seen.some((r) => r.method === 'POST' && r.url.endsWith('/logout')));
});

test('RPCError parses Layer 3 {error: {code, message, request_id}} envelope and fallbacks', async () => {
  const envelope = parseErrorPayload(
    { error: { code: 'acl_denied', message: 'Forbidden repo', request_id: 'req-123' } },
    403,
  );
  assert.equal(envelope.status, 403);
  assert.equal(envelope.code, 'acl_denied');
  assert.equal(envelope.message, 'Forbidden repo');
  assert.equal(envelope.requestId, 'req-123');

  const flat = parseErrorPayload({ error: 'legacy boom' }, 500, 'hdr-456');
  assert.equal(flat.code, 'http_500');
  assert.equal(flat.message, 'legacy boom');
  assert.equal(flat.requestId, 'hdr-456');

  const client = createRPCClient({
    baseUrl: 'https://example.test',
    fetchImpl: async (url) => {
      if (url.includes('/fail')) {
        return new Response(
          JSON.stringify({ error: { code: 'not_found', message: 'No such item', request_id: 'req-99' } }),
          { status: 404, headers: { 'content-type': 'application/json' } },
        );
      }
      if (url.includes('/empty')) {
        return new Response(null, { status: 204 });
      }
      return new Response(JSON.stringify({ ok: true, url }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      });
    },
  });

  const ok = await client.get('/api/items', { query: { repo: 'tree-db/treedb', skip: undefined } });
  assert.equal(ok.ok, true);
  assert.equal(ok.url, 'https://example.test/api/items?repo=tree-db%2Ftreedb');

  const empty = await client.del('/api/empty');
  assert.equal(empty, null);

  await assert.rejects(
    () => client.get('/api/fail'),
    (err) => {
      assert.equal(isRPCError(err), true);
      assert.equal(err instanceof RPCError, true);
      assert.equal(err.status, 404);
      assert.equal(err.code, 'not_found');
      assert.equal(err.message, 'No such item');
      assert.equal(err.requestId, 'req-99');
      return true;
    },
  );
});

test('createRPCClient honors AbortSignal cancellation', async () => {
  const controller = new AbortController();
  const client = createRPCClient({
    fetchImpl: async (_url, init) => new Promise((_resolve, reject) => {
      init.signal.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')));
    }),
  });
  const pending = client.get('/api/slow', { signal: controller.signal });
  controller.abort();
  await assert.rejects(() => pending, { name: 'AbortError' });
});

test('createSSEParser handles partial chunks, multiline data, comments, CRLF, and retry', () => {
  const events = [];
  const retries = [];
  const parser = createSSEParser({
    onEvent: (evt) => events.push(evt),
    onRetry: (ms) => retries.push(ms),
  });

  parser.feed(': keepalive\r\nretry: 1500\r\nid: 42\r');
  parser.feed('\nevent: presence\r\ndata: line 1\r\ndata: line 2\r\n\r\n');
  parser.feed('data: no-id-keeps-cursor\n\n');

  assert.deepEqual(retries, [1500]);
  assert.equal(events.length, 2);
  assert.deepEqual(events[0], { id: '42', event: 'presence', data: 'line 1\nline 2' });
  assert.deepEqual(events[1], { id: '42', event: 'message', data: 'no-id-keeps-cursor' });
  assert.equal(parser.getLastEventId(), '42');
});

test('computeBackoffMs applies bounded exponential growth', () => {
  assert.equal(computeBackoffMs(0, { baseMs: 500, maxMs: 5000 }), 500);
  assert.equal(computeBackoffMs(1, { baseMs: 500, maxMs: 5000 }), 1000);
  assert.equal(computeBackoffMs(2, { baseMs: 500, maxMs: 5000 }), 2000);
  assert.equal(computeBackoffMs(10, { baseMs: 500, maxMs: 5000 }), 5000);
});

test('createPushClient reconnects with Last-Event-ID and closes cleanly without unhandled rejections', async () => {
  const seenHeaders = [];
  const events = [];
  const statuses = [];
  const timers = [];
  let unhandled = 0;
  const onUnhandled = () => { unhandled += 1; };
  process.on('unhandledRejection', onUnhandled);

  let call = 0;
  const fetchImpl = async (_url, init) => {
    call += 1;
    seenHeaders.push(init.headers['Last-Event-ID'] || '');
    const enc = new TextEncoder();
    const stream = new ReadableStream({
      start(controller) {
        if (call === 1) {
          controller.enqueue(enc.encode('id: evt-1\nevent: update\ndata: first\n\n'));
          controller.close(); // trigger reconnect
        } else {
          controller.enqueue(enc.encode('id: evt-2\nevent: update\ndata: second\n\n'));
          // Hold open until close() aborts.
          init.signal.addEventListener('abort', () => {
            try { controller.close(); } catch { /* already closed */ }
          });
        }
      },
    });
    return new Response(stream, {
      status: 200,
      headers: { 'content-type': 'text/event-stream' },
    });
  };

  const client = createPushClient({
    url: '/api/push/events',
    fetchImpl,
    baseBackoffMs: 100,
    maxBackoffMs: 1000,
    setTimeoutImpl: (fn, ms) => {
      const id = timers.length;
      timers.push({ fn, ms, cleared: false });
      return id;
    },
    clearTimeoutImpl: (id) => {
      if (timers[id]) timers[id].cleared = true;
    },
    onEvent: (evt) => events.push(evt),
    onStatus: (s) => statuses.push(s),
  });

  client.start();
  // Wait for first stream to deliver and schedule reconnect.
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(events.length, 1);
  assert.equal(client.getLastEventId(), 'evt-1');
  assert.equal(timers.length, 1);
  assert.equal(timers[0].ms, 100);

  // Trigger reconnect timer manually.
  timers[0].fn();
  await new Promise((r) => setTimeout(r, 20));

  assert.equal(seenHeaders[0], '');
  assert.equal(seenHeaders[1], 'evt-1');
  assert.equal(events.length, 2);
  assert.equal(events[1].id, 'evt-2');
  assert.equal(client.getLastEventId(), 'evt-2');

  client.close();
  assert.equal(client.getState().status, 'closed');
  await new Promise((r) => setTimeout(r, 10));
  assert.ok(statuses.includes('open'));
  assert.ok(statuses.includes('reconnecting'));
  assert.ok(statuses.includes('closed'));
  assert.equal(unhandled, 0);

  process.off('unhandledRejection', onUnhandled);
});

test('shell helpers filter nav by ACL, render gates/banners, and escape HTML', () => {
  const nav = [
    { id: 'overview', label: 'Overview', href: '/overview', action: 'read' },
    { id: 'admin', label: 'Admin <ACL>', href: '/admin', action: 'manage_acl' },
  ];
  const viewer = { id: 'v', role: 'viewer' };
  const admin = { id: 'a', role: 'admin' };

  assert.deepEqual(filterNavItems(nav, viewer).map((i) => i.id), ['overview']);
  assert.deepEqual(filterNavItems(nav, admin).map((i) => i.id), ['overview', 'admin']);

  const adminNav = renderNavLinks(nav, { activeId: 'overview', principal: admin });
  assert.match(adminNav, /aria-current="page"/);
  assert.match(adminNav, /Admin &lt;ACL&gt;/);
  assert.equal(escapeHTML('<script>"x"</script>'), '&lt;script&gt;&quot;x&quot;&lt;/script&gt;');

  const banner = renderStatusBanner({ tone: 'danger', title: 'Alert', message: 'Offline', dismissible: true });
  assert.match(banner, /role="alert"/);
  assert.match(banner, /data-banner-dismiss/);

  assert.match(renderAuthGate({ state: { status: 'anonymous' }, appName: 'Demo' }), /Sign in to Demo/);
  assert.match(renderAuthGate({ state: { status: 'authenticated', principal: viewer }, requiredAction: 'manage_acl' }), /Access denied/);
  assert.equal(renderAuthGate({ state: { status: 'authenticated', principal: viewer }, requiredAction: 'read' }), '');

  const shellHTML = renderAppShell({
    title: 'Demo',
    navItems: nav,
    principal: viewer,
    authState: { status: 'authenticated', principal: viewer },
    content: '<p>Ready</p>',
  });
  assert.match(shellHTML, /<p>Ready<\/p>/);
  assert.doesNotMatch(shellHTML, /data-nav-id="admin"/);

  const changes = [];
  const ctrl = createShellController({ onChange: (s) => changes.push(s.banner?.title || null) });
  ctrl.setBanner({ tone: 'warn', title: 'Reconnecting' });
  ctrl.clearBanner();
  assert.deepEqual(changes, ['Reconnecting', null]);
  ctrl.destroy();
});
