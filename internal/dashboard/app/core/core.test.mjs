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

  // Global role cap applies and non-admin repo actions require a matching grant.
  const granted = {
    id: 'u4',
    role: 'viewer',
    grants: {
      'tree-db/treedb-repo-mcp': 'member',
      'tree-db/*': 'viewer',
      'secret/private': 'none',
    },
  };
  // Viewer role cap prevents write even with a member grant.
  assert.equal(can(granted, 'write', 'tree-db/treedb-repo-mcp'), false);
  assert.equal(can(granted, 'read', 'tree-db/treedb-repo-mcp'), true);
  assert.equal(can(granted, 'write', 'tree-db/other'), false);
  assert.equal(can(granted, 'read', 'tree-db/other'), true);
  assert.equal(can(granted, 'read', 'secret/private'), false);
  // No fallback to global role when no grant matches the repo.
  assert.equal(can(member, 'read', 'org/ungranted'), false);
  assert.equal(can(member, 'write', 'org/ungranted'), false);

  // Server ACLGrant shape: singular action, namespace scoping, expiry, and role cap.
  const nowMs = Date.parse('2026-06-01T12:00:00Z');
  const serverMember = {
    id: 'u5',
    role: 'member',
    grants: [
      { repo: 'org/alpha', namespace: 'docs/*', action: 'write' },
      { repo: 'org/beta', action: 'admin' }, // capped by member role
      { repo: 'org/expired', action: 'read', expires_at: '2026-06-01T11:59:59Z' },
      { repo: 'org/future', action: 'read', expires_at: '2026-06-01T12:00:01Z' },
    ],
  };
  assert.equal(can(serverMember, 'write', 'org/alpha', { namespace: 'docs/api', now: nowMs }), true);
  assert.equal(can(serverMember, 'read', 'org/alpha', { namespace: 'docs/api', now: nowMs }), true);
  assert.equal(can(serverMember, 'read', 'org/alpha', { namespace: 'private/x', now: nowMs }), false);
  assert.equal(can(serverMember, 'read', 'org/alpha', { now: nowMs }), false);
  // Member capped below admin even with action: 'admin' grant.
  assert.equal(can(serverMember, 'write', 'org/beta', { now: nowMs }), true);
  assert.equal(can(serverMember, 'delete', 'org/beta', { now: nowMs }), false);
  // Expiry enforced.
  assert.equal(can(serverMember, 'read', 'org/expired', { now: nowMs }), false);
  assert.equal(can(serverMember, 'read', 'org/future', { now: nowMs }), true);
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

test('createAuthClient defaults to /auth/me & /auth/logout, sends CSRF header, and clears state only on ok/401', async () => {
  const seen = [];
  let mode = 'ok';
  let logoutStatus = 200;
  const fetchImpl = async (url, init) => {
    seen.push({ url, method: init.method, headers: init.headers || {} });
    if (url.endsWith('/auth/logout')) return new Response(null, { status: logoutStatus });
    if (mode === 'ok') {
      return new Response(JSON.stringify({ user_id: 'alice', role: 'member', csrf_token: 'csrf-123' }), {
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

  // Failed logout (e.g., 500) must preserve local authenticated state.
  logoutStatus = 500;
  await auth.logout();
  assert.equal(auth.getState().status, 'authenticated');

  // Confirmed logout (200) sends X-CSRF-Token and clears local state.
  logoutStatus = 200;
  await auth.logout();
  assert.equal(auth.getState().status, 'anonymous');

  // Reload session and verify 401 on logout also clears local state.
  await auth.loadSession();
  assert.equal(auth.getState().status, 'authenticated');
  logoutStatus = 401;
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
  assert.ok(seen.some((r) => r.method === 'GET' && r.url === '/auth/me'));
  const logoutReqs = seen.filter((r) => r.method === 'POST' && r.url === '/auth/logout');
  assert.equal(logoutReqs.length, 3);
  assert.equal(logoutReqs[0].headers['X-CSRF-Token'], 'csrf-123');
  assert.equal(logoutReqs[1].headers['X-CSRF-Token'], 'csrf-123');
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

test('createSSEParser dispatches CR-terminated events immediately across chunk boundaries and skips one optional LF', () => {
  const events = [];
  const parser = createSSEParser({ onEvent: (evt) => events.push(evt) });

  // Standalone CR-terminated event at chunk boundary dispatches immediately before any next chunk.
  parser.feed('id: cr-1\rdata: alpha\r');
  assert.equal(events.length, 0);
  parser.feed('\r');
  assert.equal(events.length, 1);
  assert.deepEqual(events[0], { id: 'cr-1', event: 'message', data: 'alpha' });

  // Next chunk starting with '\n' skips only that single LF (part of the prior CRLF).
  parser.feed('\ndata: beta\r\n');
  assert.equal(events.length, 1);
  parser.feed('\r');
  assert.equal(events.length, 2);
  assert.deepEqual(events[1], { id: 'cr-1', event: 'message', data: 'beta' });

  // Trailing '\r' followed by '\n\n' skips the first '\n' and dispatches on the second '\n'.
  parser.feed('\ndata: gamma\r');
  parser.feed('\n\n');
  assert.equal(events.length, 3);
  assert.deepEqual(events[2], { id: 'cr-1', event: 'message', data: 'gamma' });

  // Trailing CR-only event at EOF without any LF dispatches immediately.
  parser.feed('data: eof-cr\r\r');
  assert.equal(events.length, 4);
  assert.deepEqual(events[3], { id: 'cr-1', event: 'message', data: 'eof-cr' });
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

test('createPushClient ignores stale attempt after close()+start()', async () => {
  const events = [];
  const errors = [];
  const signals = [];
  let resolveFirst;
  let call = 0;

  const fetchImpl = async (_url, init) => {
    call += 1;
    signals.push(init.signal);
    if (call === 1) {
      // Stale attempt ignores abort and resolves later with stale data.
      return new Promise((resolve) => {
        resolveFirst = () => resolve(new Response(
          'id: stale-1\nevent: update\ndata: stale\n\n',
          { status: 200, headers: { 'content-type': 'text/event-stream' } },
        ));
      });
    }
    const enc = new TextEncoder();
    const stream = new ReadableStream({
      start(controller) {
        controller.enqueue(enc.encode('id: live-1\nevent: update\ndata: live\n\n'));
        init.signal.addEventListener('abort', () => {
          try { controller.close(); } catch { /* already closed */ }
        });
      },
    });
    return new Response(stream, {
      status: 200,
      headers: { 'content-type': 'text/event-stream' },
    });
  };

  const client = createPushClient({
    url: '/api/v2/stream',
    fetchImpl,
    onEvent: (evt) => events.push(evt),
    onError: (err) => errors.push(err),
  });

  client.start();
  client.close();
  assert.equal(signals[0].aborted, true);

  // Immediately restart before attempt 1 settles.
  client.start();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(events.length, 1);
  assert.equal(events[0].id, 'live-1');

  // Now let stale attempt 1 resolve and finish; it must not emit or clobber attempt 2.
  resolveFirst();
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(events.length, 1);
  assert.equal(errors.length, 0);
  assert.equal(client.getLastEventId(), 'live-1');
  assert.equal(signals[1].aborted, false);

  client.close();
  assert.equal(signals[1].aborted, true);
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

  const anonGate = renderAuthGate({ state: { status: 'anonymous' }, appName: 'Demo' });
  assert.match(anonGate, /Sign in to Demo/);
  assert.doesNotMatch(anonGate, /href=/);
  assert.match(renderAuthGate({ state: { status: 'anonymous' }, appName: 'Demo', loginHref: '/login' }), /href="\/login"/);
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

test('createPushClient validates content-type and exhausts maxRetries on repeated 200 immediate-EOF', async () => {
  const errors = [];
  const statuses = [];
  const timers = [];
  let mode = 'bad-ct';
  let calls = 0;

  const fetchImpl = async () => {
    calls += 1;
    if (mode === 'bad-ct') {
      return new Response('<html>not sse</html>', {
        status: 200,
        headers: { 'content-type': 'text/html' },
      });
    }
    if (mode === 'eof') {
      const stream = new ReadableStream({
        start(controller) {
          controller.close();
        },
      });
      return new Response(stream, {
        status: 200,
        headers: { 'content-type': 'text/event-stream; charset=utf-8' },
      });
    }
    const enc = new TextEncoder();
    const stream = new ReadableStream({
      start(controller) {
        controller.enqueue(enc.encode('id: ok-1\ndata: hello\n\n'));
        controller.close();
      },
    });
    return new Response(stream, {
      status: 200,
      headers: { 'content-type': 'text/event-stream' },
    });
  };

  const client = createPushClient({
    url: '/api/v2/stream',
    fetchImpl,
    maxRetries: 2,
    baseBackoffMs: 10,
    setTimeoutImpl: (fn) => {
      timers.push(fn);
      return timers.length - 1;
    },
    clearTimeoutImpl: () => {},
    onError: (err) => errors.push(err.message),
    onStatus: (s) => statuses.push(s),
  });

  // 1. Wrong content-type fails and exhausts maxRetries.
  client.start();
  await new Promise((r) => setTimeout(r, 15));
  timers.shift()();
  await new Promise((r) => setTimeout(r, 15));
  timers.shift()();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(calls, 3);
  assert.equal(client.getState().status, 'closed');
  assert.ok(errors.every((m) => m.includes('content-type')));

  // 2. Repeated 200 text/event-stream with immediate EOF does NOT reset attempt and exhausts maxRetries.
  calls = 0;
  errors.length = 0;
  timers.length = 0;
  mode = 'eof';
  const eofClient = createPushClient({
    url: '/api/v2/stream',
    fetchImpl,
    maxRetries: 2,
    baseBackoffMs: 10,
    setTimeoutImpl: (fn) => {
      timers.push(fn);
      return timers.length - 1;
    },
    clearTimeoutImpl: () => {},
  });
  eofClient.start();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(eofClient.getState().attempt, 1);
  timers.shift()();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(eofClient.getState().attempt, 2);
  timers.shift()();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(calls, 3);
  assert.equal(eofClient.getState().status, 'closed');

  // 3. Receiving a parsed SSE event resets attempt to 0 before scheduling reconnect.
  calls = 0;
  timers.length = 0;
  mode = 'event';
  const okClient = createPushClient({
    url: '/api/v2/stream',
    fetchImpl,
    maxRetries: 1,
    baseBackoffMs: 10,
    setTimeoutImpl: (fn) => {
      timers.push(fn);
      return timers.length - 1;
    },
    clearTimeoutImpl: () => {},
  });
  okClient.start();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(okClient.getState().attempt, 1);
  timers.shift()();
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(okClient.getState().status, 'reconnecting');
  assert.equal(okClient.getState().attempt, 1);
  okClient.close();
});

test('createAuthClient ignores stale session checks after newer check or logout', async () => {
  const pending = [];
  let logoutStatus = 200;
  const fetchImpl = (url) => {
    if (url.endsWith('/auth/logout')) {
      return Promise.resolve(new Response(null, { status: logoutStatus }));
    }
    return new Promise((resolve, reject) => {
      pending.push({ resolve, reject });
    });
  };

  const auth = createAuthClient({ fetchImpl });

  // Start check 1 (stale) and check 2 (current).
  const check1 = auth.loadSession();
  const check2 = auth.loadSession();

  pending[1].resolve(new Response(JSON.stringify({ user_id: 'bob', role: 'viewer', csrf_token: 'bob-csrf' }), {
    status: 200,
    headers: { 'content-type': 'application/json' },
  }));
  await check2;
  assert.equal(auth.getState().status, 'authenticated');
  assert.equal(auth.getState().principal.user_id, 'bob');

  // Late completion of check 1 must be ignored.
  pending[0].resolve(new Response(JSON.stringify({ user_id: 'alice', role: 'admin', csrf_token: 'alice-csrf' }), {
    status: 200,
    headers: { 'content-type': 'application/json' },
  }));
  await check1;
  assert.equal(auth.getState().principal.user_id, 'bob');
  assert.equal(auth.can('admin'), false);

  // Start check 3 (in-flight during logout); logout completes first.
  const check3 = auth.loadSession();
  await auth.logout();
  assert.equal(auth.getState().status, 'anonymous');
  assert.equal(auth.getState().principal, null);

  // Late completion of check 3 must not resurrect authenticated state.
  pending[2].resolve(new Response(JSON.stringify({ user_id: 'alice', role: 'admin', csrf_token: 'stale-csrf' }), {
    status: 200,
    headers: { 'content-type': 'application/json' },
  }));
  await check3;
  assert.equal(auth.getState().status, 'anonymous');
  assert.equal(auth.getState().principal, null);

  // Start check 4 (in-flight during logout) and reject late; must not flip to error.
  const check4 = auth.loadSession();
  await auth.logout();
  assert.equal(auth.getState().status, 'anonymous');
  pending[3].reject(new Error('network boom'));
  await check4;
  assert.equal(auth.getState().status, 'anonymous');
});
