import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import {
  classifyPushDelivery,
  createPiTreeDBExtension,
  formatPushMessage,
  MAX_SSE_FRAME_BYTES,
  MAX_SSE_LINE_BYTES,
  TreeDBPushBridge,
  type AgentMessageRecord,
  type PushIncompleteRecoveryInfo,
} from "../src/index.js";

async function waitFor(predicate: () => boolean, timeoutMs = 3000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, 15));
  }
  assert.fail(`timed out after ${timeoutMs}ms waiting for condition`);
}

test("classifyPushDelivery routes urgent/scheduler/lease messages to steer and normal messages to followUp", () => {
  assert.equal(
    classifyPushDelivery({
      id: "m1",
      from_agent_id: "peer-1",
      to_agent_id: "me",
      priority: "normal",
      subject: "FYI review ready",
      body: "Take a look when free.",
    }),
    "followUp",
  );
  assert.equal(
    classifyPushDelivery({
      id: "m2",
      from_agent_id: "peer-1",
      to_agent_id: "me",
      priority: "urgent",
      body: "Stop merge immediately",
    }),
    "steer",
  );
  assert.equal(
    classifyPushDelivery({
      id: "m3",
      from_agent_id: "treedb-compute-scheduler",
      to_agent_id: "me",
      priority: "normal",
      subject: "Host available",
      body: "Accept within 60s",
    }),
    "steer",
  );
  assert.equal(
    classifyPushDelivery({
      id: "m4",
      from_agent_id: "coord-bot",
      to_agent_id: "me",
      priority: "normal",
      subject: "20m check-in required for compute_lease",
      body: "Affirm lease",
    }),
    "steer",
  );

  const formatted = formatPushMessage(
    {
      id: "m3",
      from_agent_id: "treedb-compute-scheduler",
      to_agent_id: "me",
      subject: "Lease offer host111",
      body: "host111 reserved for 60s",
    },
    "steer",
  );
  assert.match(formatted, /URGENT STEER/);
  assert.match(formatted, /mcp__treedb__compute_lease/);
});

test("TreeDBPushBridge connects with deliver_unread=false, skips self-echo, reconnects with after_id/Last-Event-ID, and deduplicates", async () => {
  interface SeenReq {
    url: string;
    searchParams: URLSearchParams;
    lastEventId: string | undefined;
  }

  const seenReqs: SeenReq[] = [];
  const activeResponses = new Set<ServerResponse>();
  let connectionNum = 0;

  const server = createServer((req: IncomingMessage, res: ServerResponse) => {
    const parsedUrl = new URL(req.url ?? "/", "http://127.0.0.1");
    seenReqs.push({
      url: req.url ?? "/",
      searchParams: parsedUrl.searchParams,
      lastEventId: typeof req.headers["last-event-id"] === "string" ? req.headers["last-event-id"] : undefined,
    });
    connectionNum += 1;

    res.writeHead(200, {
      "Content-Type": "text/event-stream",
      "Cache-Control": "no-cache",
      Connection: "keep-alive",
    });
    activeResponses.add(res);
    res.on("close", () => activeResponses.delete(res));

    res.write(`event: connected\ndata: ${JSON.stringify({ agent_id: "pi-demo-1234", transport: "sse", cursor: "msg_000" })}\n\n`);

    if (connectionNum === 1) {
      // 1. Self-echo broadcast (from self, to someone else) -> MUST be skipped!
      const selfEcho: AgentMessageRecord = {
        id: "msg_001",
        from_agent_id: "pi-demo-1234",
        to_agent_id: "*",
        broadcast: true,
        priority: "normal",
        body: "my own broadcast",
      };
      res.write(`event: message\nid: ${selfEcho.id}\ndata: ${JSON.stringify(selfEcho)}\n\n`);

      // 2. Urgent scheduler lease offer -> MUST deliver as steer!
      const leaseOffer: AgentMessageRecord = {
        id: "msg_002",
        from_agent_id: "treedb-compute-scheduler",
        to_agent_id: "pi-demo-1234",
        priority: "normal",
        subject: "Compute lease offer: host111",
        body: "Accept lease_99 within 60s.",
      };
      res.write(`event: message\nid: ${leaseOffer.id}\ndata: ${JSON.stringify(leaseOffer)}\n\n`);

      // Simulate server-side drop to test exponential backoff reconnect + after_id + dedup.
      setTimeout(() => {
        res.end();
      }, 30);
    } else if (connectionNum === 2) {
      // Replay msg_002 (duplicate!) -> MUST be deduplicated by in-memory LRU!
      const dupMsg: AgentMessageRecord = {
        id: "msg_002",
        from_agent_id: "treedb-compute-scheduler",
        to_agent_id: "pi-demo-1234",
        priority: "normal",
        subject: "Compute lease offer: host111",
        body: "Accept lease_99 within 60s.",
      };
      res.write(`event: message\nid: ${dupMsg.id}\ndata: ${JSON.stringify(dupMsg)}\n\n`);

      // Deliver a new normal peer message -> MUST deliver as followUp!
      const peerMsg: AgentMessageRecord = {
        id: "msg_003",
        from_agent_id: "peer-agent",
        to_agent_id: "pi-demo-1234",
        priority: "normal",
        subject: "Status check",
        body: "How is #495 looking?",
      };
      res.write(`event: message\nid: ${peerMsg.id}\ndata: ${JSON.stringify(peerMsg)}\n\n`);

      // Self-directed reminder (from self AND explicitly to self) -> MUST NOT be skipped!
      const selfNote: AgentMessageRecord = {
        id: "msg_004",
        from_agent_id: "pi-demo-1234",
        to_agent_id: "pi-demo-1234",
        priority: "normal",
        subject: "Self reminder",
        body: "Check CI status",
      };
      res.write(`event: message\nid: ${selfNote.id}\ndata: ${JSON.stringify(selfNote)}\n\n`);
    }
  });

  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", () => resolve()));
  const addr = server.address();
  assert.ok(addr && typeof addr === "object");
  const baseUrl = `http://127.0.0.1:${addr.port}`;

  const delivered: Array<{ msg: AgentMessageRecord; formatted: string; deliverAs: string }> = [];
  const bridge = new TreeDBPushBridge({
    httpBaseUrl: baseUrl,
    agentId: "pi-demo-1234",
    sessionId: "sess-uuid-1234",
    host: "dev-laptop",
    initialBackoffMs: 25,
    maxBackoffMs: 100,
    onMessage: (msg, formatted, deliverAs) => {
      delivered.push({ msg, formatted, deliverAs });
    },
  });

  try {
    bridge.start();
    await waitFor(() => delivered.length >= 3);

    // Give a brief tick to verify duplicate msg_002 was NOT delivered a second time.
    await new Promise((r) => setTimeout(r, 60));
    assert.equal(delivered.length, 3);

    // Verify first request query params: deliver_unread=false, NO transport, NO no_replay.
    assert.ok(seenReqs.length >= 2);
    const req1 = seenReqs[0]!;
    assert.equal(req1.searchParams.get("agent_id"), "pi-demo-1234");
    assert.equal(req1.searchParams.get("session_id"), "sess-uuid-1234");
    assert.equal(req1.searchParams.get("deliver_unread"), "false");
    assert.equal(req1.searchParams.has("transport"), false);
    assert.equal(req1.searchParams.has("no_replay"), false);

    // Verify reconnect passed after_id=msg_002 and Last-Event-ID=msg_002.
    const req2 = seenReqs[1]!;
    assert.equal(req2.searchParams.get("after_id"), "msg_002");
    assert.equal(req2.lastEventId, "msg_002");

    // Verify classification and ordering (msg_001 skipped, msg_002 -> steer, msg_003/msg_004 -> followUp).
    assert.equal(delivered[0]!.msg.id, "msg_002");
    assert.equal(delivered[0]!.deliverAs, "steer");
    assert.equal(delivered[1]!.msg.id, "msg_003");
    assert.equal(delivered[1]!.deliverAs, "followUp");
    assert.equal(delivered[2]!.msg.id, "msg_004");
    assert.equal(delivered[2]!.deliverAs, "followUp");

    await bridge.stop();
    assert.equal(bridge.getStatus().state, "stopped");
  } finally {
    await bridge.stop();
    for (const r of activeResponses) {
      r.end();
    }
    await new Promise<void>((resolve, reject) => server.close((e) => (e ? reject(e) : resolve())));
  }
});

test("extension wires SSE push bridge into pi.sendMessage, respects --treedb-no-push, and aborts cleanly on session_shutdown", async () => {
  let sseConnections = 0;
  let sseAborted = false;
  const activeResponses = new Set<ServerResponse>();

  const server = createServer((req: IncomingMessage, res: ServerResponse) => {
    const parsedUrl = new URL(req.url ?? "/", "http://127.0.0.1");
    if (parsedUrl.pathname === "/api/messages/stream") {
      sseConnections += 1;
      res.writeHead(200, {
        "Content-Type": "text/event-stream",
        "Cache-Control": "no-cache",
      });
      activeResponses.add(res);
      res.on("close", () => {
        sseAborted = true;
        activeResponses.delete(res);
      });
      res.write(`event: connected\ndata: {"cursor":"msg_0"}\n\n`);
      const urgent: AgentMessageRecord = {
        id: "msg_live_1",
        from_agent_id: "coordinator",
        to_agent_id: parsedUrl.searchParams.get("agent_id") ?? "me",
        priority: "urgent",
        subject: "Rebase required",
        body: "Main moved; please rebase.",
      };
      res.write(`event: message\nid: ${urgent.id}\ndata: ${JSON.stringify(urgent)}\n\n`);
      return;
    }

    // Minimal MCP HTTP responder for session_start presence/list_repos.
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const msg = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
        id?: number;
        method: string;
        params?: { name?: string };
      };
      res.setHeader("Content-Type", "application/json");
      if (msg.method === "initialize") {
        res.end(JSON.stringify({ jsonrpc: "2.0", id: msg.id, result: { protocolVersion: "2025-03-26", capabilities: {} } }));
        return;
      }
      if (msg.method === "notifications/initialized") {
        res.statusCode = 202;
        res.end("");
        return;
      }
      const toolName = msg.params?.name ?? "";
      const payload = toolName === "agent_message" ? { messages: [] } : { repos: [] };
      res.end(
        JSON.stringify({
          jsonrpc: "2.0",
          id: msg.id,
          result: { content: [{ type: "text", text: JSON.stringify(payload) }], isError: false },
        }),
      );
    });
  });

  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", () => resolve()));
  const addr = server.address();
  assert.ok(addr && typeof addr === "object");
  const mcpUrl = `http://127.0.0.1:${addr.port}/mcp`;

  const dir = mkdtempSync(join(tmpdir(), "pi-treedb-push-ext-"));
  const userMcpPath = join(dir, "mcp.json");
  writeFileSync(userMcpPath, JSON.stringify({ mcpServers: { treedb: { url: mcpUrl } } }));

  const sent: Array<{ message: any; options: any }> = [];
  const handlers = new Map<string, Array<(e: any, ctx: any) => any>>();
  const flags = new Map<string, unknown>();
  const statuses = new Map<string, string | undefined>();
  const notifications: Array<{ msg: string; level: string }> = [];

  const makePi = () =>
    ({
      registerFlag(name: string, opts: { default?: unknown }) {
        if (!flags.has(name) && opts.default !== undefined) flags.set(name, opts.default);
      },
      getFlag: (name: string) => flags.get(name),
      registerCommand() {},
      registerMcpServer() {},
      unregisterMcpServer() {},
      getMcpServers: () => [],
      sendMessage(message: any, options: any) {
        sent.push({ message, options });
      },
      on(event: string, fn: (e: any, ctx: any) => any) {
        const arr = handlers.get(event) ?? [];
        arr.push(fn);
        handlers.set(event, arr);
        return () => {};
      },
    }) as unknown as ExtensionAPI;

  const ctx = {
    cwd: dir,
    hasUI: true,
    isProjectTrusted: () => false,
    sessionManager: { getSessionId: () => "cafe1234-0000-0000-0000-000000000001" },
    ui: {
      notify(msg: string, level = "info") {
        notifications.push({ msg, level });
      },
      setStatus(key: string, text: string | undefined) {
        statuses.set(key, text);
      },
    },
  } as unknown as ExtensionContext;

  const savedPushOuter = process.env.TREEDB_PI_PUSH;
  delete process.env.TREEDB_PI_PUSH;
  try {
    createPiTreeDBExtension({
      userMcpJsonPath: userMcpPath,
      pushInitialBackoffMs: 25,
      gitResolver: async () => undefined,
    })(makePi());

    await handlers.get("session_start")![0]!({ type: "session_start", reason: "startup" }, ctx);
    await waitFor(() => sent.length >= 1);

    assert.equal(sseConnections, 1);
    assert.equal(sent[0]!.message.customType, "treedb-push");
    assert.equal(sent[0]!.message.display, true);
    assert.equal(sent[0]!.options.triggerTurn, true);
    assert.equal(sent[0]!.options.deliverAs, "steer");
    assert.match(sent[0]!.message.content, /Rebase required/);
    assert.match(statuses.get("treedb") ?? "", /TreeDB: live/);
    assert.ok(notifications.some((n) => n.level === "warning" && n.msg.includes("coordinator")));

    // Shutdown cleanly aborts SSE stream.
    await handlers.get("session_shutdown")![0]!({ type: "session_shutdown" }, ctx);
    await waitFor(() => sseAborted);
    assert.equal(statuses.get("treedb"), undefined);

    // --treedb-no-push prevents SSE connection entirely.
    handlers.clear();
    flags.clear();
    flags.set("treedb-no-push", true);
    createPiTreeDBExtension({
      userMcpJsonPath: userMcpPath,
      gitResolver: async () => undefined,
    })(makePi());
    await handlers.get("session_start")![0]!({ type: "session_start", reason: "startup" }, ctx);
    await new Promise((r) => setTimeout(r, 60));
    assert.equal(sseConnections, 1, "--treedb-no-push must not open an SSE stream");
    await handlers.get("session_shutdown")![0]!({ type: "session_shutdown" }, ctx);

    // TREEDB_PI_PUSH=0 env var also disables SSE push bridge.
    process.env.TREEDB_PI_PUSH = "0";
    handlers.clear();
    flags.clear();
    createPiTreeDBExtension({
      userMcpJsonPath: userMcpPath,
      gitResolver: async () => undefined,
    })(makePi());
    await handlers.get("session_start")![0]!({ type: "session_start", reason: "startup" }, ctx);
    await new Promise((r) => setTimeout(r, 60));
    assert.equal(sseConnections, 1, "TREEDB_PI_PUSH=0 must not open an SSE stream");
    await handlers.get("session_shutdown")![0]!({ type: "session_shutdown" }, ctx);
  } finally {
    if (savedPushOuter === undefined) delete process.env.TREEDB_PI_PUSH;
    else process.env.TREEDB_PI_PUSH = savedPushOuter;
    for (const r of activeResponses) {
      r.end();
    }
    await new Promise<void>((resolve, reject) => server.close((e) => (e ? reject(e) : resolve())));
    rmSync(dir, { recursive: true, force: true });
  }
});

test("TreeDBPushBridge post-subscribe catch-up, failed/truncated cursor hold, onMessage retry, W3C EOF discard, AbortSignal stop, live >50 advance, and CWE-319/CWE-201 guards", async () => {
  // 1. CWE-319: custom operator header on remote plaintext HTTP SSE refuses to connect cleanly.
  const unsafeBridge = new TreeDBPushBridge({
    httpBaseUrl: "http://192.168.0.185:7337",
    agentId: "pi-demo",
    sessionId: "sess-1",
    headers: { "X-Custom-Secret": "secret" },
    onMessage: () => {},
  });
  unsafeBridge.start();
  await waitFor(() => unsafeBridge.getStatus().state === "stopped" && Boolean(unsafeBridge.getStatus().lastError));
  assert.match(unsafeBridge.getStatus().lastError ?? "", /plaintext remote HTTP/i);
  await unsafeBridge.stop();

  // 2. CWE-201: credentialed SSE request MUST NOT follow 302 redirect!
  let redirectTargetHits = 0;
  const redirTarget = createServer((_req, res) => {
    redirectTargetHits += 1;
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    res.end();
  });
  await new Promise<void>((r) => redirTarget.listen(0, "127.0.0.1", () => r()));
  const redirTargetAddr = redirTarget.address();
  assert.ok(redirTargetAddr && typeof redirTargetAddr === "object");

  const redirSource = createServer((_req, res) => {
    res.writeHead(302, { Location: `http://127.0.0.1:${redirTargetAddr.port}/api/messages/stream` });
    res.end();
  });
  await new Promise<void>((r) => redirSource.listen(0, "127.0.0.1", () => r()));
  const redirSourceAddr = redirSource.address();
  assert.ok(redirSourceAddr && typeof redirSourceAddr === "object");

  const redirBridge = new TreeDBPushBridge({
    httpBaseUrl: `http://127.0.0.1:${redirSourceAddr.port}`,
    agentId: "pi-demo",
    sessionId: "sess-1",
    headers: { Authorization: "Bearer secret-token" },
    initialBackoffMs: 500,
    maxBackoffMs: 500,
    onMessage: () => {},
  });
  try {
    redirBridge.start();
    await waitFor(() => Boolean(redirBridge.getStatus().lastError));
    assert.match(redirBridge.getStatus().lastError ?? "", /Refusing to follow HTTP 302 redirect/i);
    assert.equal(redirectTargetHits, 0, "credentialed SSE redirect target must NEVER be contacted");
  } finally {
    await redirBridge.stop();
    await new Promise<void>((r, rej) => redirSource.close((e) => (e ? rej(e) : r())));
    await new Promise<void>((r, rej) => redirTarget.close((e) => (e ? rej(e) : r())));
  }

  // 3. Post-subscribe catch-up covers messages arriving DURING reconnect with zero window gap,
  //    while failed and truncated (100-msg cap) catch-ups hold lastEventId at pre-gap cursor!
  let connCount = 0;
  const seenAfterIds: Array<string | null> = [];
  const activeRes = new Set<ServerResponse>();
  let currentRes: ServerResponse | undefined;
  let releaseCatchUp!: () => void;
  let catchUpInvoked!: () => void;
  let catchUpStartedPromise = new Promise<void>((r) => {
    catchUpInvoked = r;
  });

  const server = createServer((req: IncomingMessage, res: ServerResponse) => {
    const u = new URL(req.url ?? "/", "http://127.0.0.1");
    seenAfterIds.push(u.searchParams.get("after_id"));
    connCount += 1;
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    activeRes.add(res);
    currentRes = res;
    res.on("close", () => activeRes.delete(res));

    res.write(`event: connected\ndata: {"cursor":"msg_000"}\n\n`);
    if (connCount === 1) {
      const m1: AgentMessageRecord = {
        id: "msg_001",
        from_agent_id: "peer",
        to_agent_id: "me",
        body: "first",
      };
      res.write(`event: message\nid: ${m1.id}\ndata: ${JSON.stringify(m1)}\n\n`);
      // Truncated trailing SSE frame without terminating blank line MUST be discarded at EOF!
      const truncatedEof: AgentMessageRecord = {
        id: "msg_eof_partial",
        from_agent_id: "peer",
        to_agent_id: "me",
        body: "truncated at EOF",
      };
      res.write(`event: message\nid: ${truncatedEof.id}\ndata: ${JSON.stringify(truncatedEof)}`);
      setTimeout(() => res.end(), 20);
    } else if (connCount === 2 || connCount === 3) {
      // Connections 2 (failed catch-up) and 3 (truncated 100-msg catch-up) drop shortly after catch-up completes.
      setTimeout(() => res.end(), 25);
    }
  });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", () => r()));
  const addr = server.address();
  assert.ok(addr && typeof addr === "object");
  const baseUrl = `http://127.0.0.1:${addr.port}`;

  const deliveredIds: string[] = [];
  const incompleteEvents: PushIncompleteRecoveryInfo[] = [];
  let initialHandoffCalls = 0;
  let abortObserved = false;
  const bridge = new TreeDBPushBridge({
    httpBaseUrl: baseUrl,
    agentId: "me",
    sessionId: "sess-1",
    initialBackoffMs: 40,
    maxBackoffMs: 80,
    onIncompleteRecovery: (info) => {
      incompleteEvents.push(info);
    },
    onReconnectCatchUp: async (afterId, _signal) => {
      // Key responses to active connection number rather than global call count so
      // in-stream retry timing can never consume the next connection's fixture.
      const conn = connCount;
      if (conn === 1) {
        initialHandoffCalls += 1;
        assert.equal(afterId, "msg_000", "initial post-connected catch-up must use baseline cursor");
        // Return a historical unread message (<= msg_000) which MUST stay suppressed!
        return {
          ok: true,
          truncated: false,
          messages: [
            {
              id: "msg_000",
              from_agent_id: "peer",
              to_agent_id: "me",
              body: "historical unread before connect",
            },
          ],
        };
      }
      assert.equal(afterId, "msg_001", "pre-gap cursor must stay at msg_001 until catch-up succeeds untruncated");
      if (conn === 2) {
        // Conn 2: simulated failed inbox call -> ok: false, truncated: true!
        return { ok: false, messages: [], truncated: true };
      }
      if (conn === 3) {
        // Conn 3: simulated 100-message newest-first server-cap truncation -> truncated: true!
        const batch: AgentMessageRecord[] = [];
        for (let i = 101; i >= 2; i -= 1) {
          batch.push({
            id: `msg_${String(i).padStart(3, "0")}`,
            from_agent_id: "peer",
            to_agent_id: "me",
            body: `capped ${i}`,
          });
        }
        return { ok: true, messages: batch, truncated: true };
      }
      // Conn 4+: post-subscribe catch-up while a LIVE message arrives during catch-up!
      assert.equal(conn, 4, "onReconnectCatchUp must run AFTER SSE connection #4 is established");
      const midReconnectLive: AgentMessageRecord = {
        id: "msg_103",
        from_agent_id: "peer",
        to_agent_id: "me",
        body: "arrived while catch-up was in flight",
      };
      currentRes?.write(`event: message\nid: ${midReconnectLive.id}\ndata: ${JSON.stringify(midReconnectLive)}\n\n`);
      return {
        ok: true,
        truncated: false,
        messages: [
          {
            id: "msg_102",
            from_agent_id: "peer",
            to_agent_id: "me",
            body: "final missed before live",
          },
        ],
      };
    },
    onMessage: (msg) => {
      deliveredIds.push(msg.id);
    },
  });

  try {
    bridge.start();
    await waitFor(() => deliveredIds.includes("msg_103") && connCount >= 4);
    assert.equal(initialHandoffCalls, 1, "initial connected baseline must run one post-connected handoff catch-up");
    assert.ok(!deliveredIds.includes("msg_000"), "historical unread <= initial cursor must stay suppressed");
    assert.ok(!deliveredIds.includes("msg_eof_partial"), "incomplete SSE event at EOF must be discarded");
    // Conn 2 (after conn 1), Conn 3 (after failed catch-up), Conn 4 (after truncated catch-up) MUST all pass after_id=msg_001!
    assert.equal(seenAfterIds[1], "msg_001");
    assert.equal(seenAfterIds[2], "msg_001", "failed catch-up must NOT advance lastEventId");
    assert.equal(seenAfterIds[3], "msg_001", "truncated 100-msg catch-up must NOT advance lastEventId");
    assert.ok(incompleteEvents.length >= 1, "truncated 100-msg catch-up must invoke onIncompleteRecovery");
    assert.equal(incompleteEvents[0]!.afterId, "msg_001");
    assert.equal(incompleteEvents[0]!.truncated, true);
    assert.ok(deliveredIds.includes("msg_102"));
    assert.ok(deliveredIds.includes("msg_103"), "live message arriving during post-subscribe catch-up must not be lost");
    assert.equal(bridge.getStatus().lastEventId, "msg_103", "cursor must advance cleanly once catch-up succeeds untruncated");
    assert.equal(bridge.getStatus().incompleteRecoveryWarning, undefined, "warning clears once untruncated recovery completes");
    await bridge.stop();
  } finally {
    await bridge.stop();
    for (const r of activeRes) r.end();
    await new Promise<void>((r, rej) => server.close((e) => (e ? rej(e) : r())));
  }

  // 4. Verify onMessage failure does NOT commit seenIds/lastEventId (retried on reconnect),
  //    AND stop() aborts an in-flight onReconnectCatchUp via AbortSignal,
  //    AND >50 steady-state live messages on a reconnected stream without catch-up advance lastEventId!
  let retryConn = 0;
  let throwOnce = true;
  const retryDelivered: string[] = [];
  const retryAfterIds: Array<string | null> = [];
  const retryActive = new Set<ServerResponse>();
  const retryServer = createServer((req: IncomingMessage, res: ServerResponse) => {
    const u = new URL(req.url ?? "/", "http://127.0.0.1");
    retryAfterIds.push(u.searchParams.get("after_id"));
    retryConn += 1;
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    retryActive.add(res);
    res.on("close", () => retryActive.delete(res));

    if (retryConn === 1) {
      res.write(`event: connected\ndata: {"cursor":"msg_000"}\n\n`);
      res.write(
        `event: message\nid: msg_001\ndata: ${JSON.stringify({ id: "msg_001", from_agent_id: "peer", to_agent_id: "me", body: "ok" })}\n\n`,
      );
      res.write(
        `event: message\nid: msg_002\ndata: ${JSON.stringify({ id: "msg_002", from_agent_id: "peer", to_agent_id: "me", body: "fail once" })}\n\n`,
      );
    } else if (retryConn === 2) {
      // Connect-time cursor is msg_002; send keepalive and then 55 live post-connected messages (>50 cap)!
      res.write(`event: connected\ndata: {"cursor":"msg_002"}\n\n`);
      res.write(
        `event: message\nid: msg_002\ndata: ${JSON.stringify({ id: "msg_002", from_agent_id: "peer", to_agent_id: "me", body: "fail once" })}\n\n`,
      );
      res.write(`: keepalive 1\n\n`);
      for (let i = 3; i <= 57; i += 1) {
        const id = `msg_${String(i).padStart(3, "0")}`;
        res.write(
          `event: message\nid: ${id}\ndata: ${JSON.stringify({ id, from_agent_id: "peer", to_agent_id: "me", body: `live ${i}` })}\n\n`,
        );
      }
    }
  });
  await new Promise<void>((r) => retryServer.listen(0, "127.0.0.1", () => r()));
  const retryAddr = retryServer.address();
  assert.ok(retryAddr && typeof retryAddr === "object");

  const retryBridge = new TreeDBPushBridge({
    httpBaseUrl: `http://127.0.0.1:${retryAddr.port}`,
    agentId: "me",
    sessionId: "sess-retry",
    initialBackoffMs: 20,
    maxBackoffMs: 40,
    onMessage: async (msg) => {
      if (msg.id === "msg_002" && throwOnce) {
        throwOnce = false;
        throw new Error("transient delivery error");
      }
      retryDelivered.push(msg.id);
    },
  });
  try {
    retryBridge.start();
    await waitFor(() => retryDelivered.length === 57);
    assert.equal(retryAfterIds[1], "msg_001", "throwing onMessage must NOT advance lastEventId past msg_001");
    assert.equal(retryDelivered[0], "msg_001");
    assert.equal(retryDelivered[1], "msg_002", "failed msg_002 must be retried on reconnect (not committed to seenIds)");
    assert.equal(
      retryBridge.getStatus().lastEventId,
      "msg_057",
      "55 live post-connected SSE messages must advance lastEventId without falsely triggering the 50-message replay cap",
    );
  } finally {
    await retryBridge.stop();
    for (const r of retryActive) r.end();
    await new Promise<void>((r, rej) => retryServer.close((e) => (e ? rej(e) : r())));
  }

  // 5. Verify stop() aborts an in-flight onReconnectCatchUp via AbortSignal immediately!
  let abortConn = 0;
  const abortActive = new Set<ServerResponse>();
  const abortServer = createServer((_req, res) => {
    abortConn += 1;
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    abortActive.add(res);
    res.on("close", () => abortActive.delete(res));
    res.write(`event: connected\ndata: {"cursor":"msg_001"}\n\n`);
    if (abortConn === 1) {
      setTimeout(() => res.end(), 15);
    }
  });
  await new Promise<void>((r) => abortServer.listen(0, "127.0.0.1", () => r()));
  const abortAddr = abortServer.address();
  assert.ok(abortAddr && typeof abortAddr === "object");

  catchUpStartedPromise = new Promise<void>((r) => {
    catchUpInvoked = r;
  });
  const abortBridge = new TreeDBPushBridge({
    httpBaseUrl: `http://127.0.0.1:${abortAddr.port}`,
    agentId: "me",
    sessionId: "sess-abort",
    initialBackoffMs: 15,
    maxBackoffMs: 30,
    onReconnectCatchUp: async (_afterId, signal) => {
      catchUpInvoked();
      await new Promise<void>((resolve) => {
        releaseCatchUp = resolve;
        signal.addEventListener(
          "abort",
          () => {
            abortObserved = true;
            resolve();
          },
          { once: true },
        );
      });
      return { ok: false, messages: [], truncated: true };
    },
    onMessage: () => {},
  });
  try {
    abortBridge.start();
    let abortWaitTimer: NodeJS.Timeout | undefined;
    try {
      await Promise.race([
        catchUpStartedPromise,
        new Promise<never>((_, reject) => {
          abortWaitTimer = setTimeout(() => reject(new Error("timed out waiting for catch-up start")), 3000);
        }),
      ]);
    } finally {
      if (abortWaitTimer) clearTimeout(abortWaitTimer);
    }
    await abortBridge.stop();
    assert.equal(abortObserved, true, "stop() must abort in-flight onReconnectCatchUp via AbortSignal");
  } finally {
    releaseCatchUp?.();
    await abortBridge.stop();
    for (const r of abortActive) r.end();
    await new Promise<void>((r, rej) => abortServer.close((e) => (e ? rej(e) : r())));
  }
});

test("TreeDBPushBridge enforces SSE line/frame memory bounds, survives throwing onStateChange, stops mid-chunk, recovers on initial handoff, and retries failed catch-up while SSE stays open", async () => {
  // 1. In-stream catch-up retry while SSE stays open + initial handoff message recovery + throwing onStateChange!
  let openConns = 0;
  const openRes = new Set<ServerResponse>();
  const openServer = createServer((_req, res) => {
    openConns += 1;
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    openRes.add(res);
    res.on("close", () => openRes.delete(res));
    res.write(`event: connected\ndata: {"cursor":"msg_010"}\n\n`);
    if (openConns === 1) {
      // Drop after delivering live msg_012 to force reconnect #2 (which stays open!).
      res.write(
        `event: message\nid: msg_012\ndata: ${JSON.stringify({ id: "msg_012", from_agent_id: "peer", to_agent_id: "me", body: "live before drop" })}\n\n`,
      );
      setTimeout(() => res.end(), 40);
    }
    // Connection #2 stays open indefinitely — catch-up MUST retry and succeed WITHOUT disconnecting!
  });
  await new Promise<void>((r) => openServer.listen(0, "127.0.0.1", () => r()));
  const openAddr = openServer.address();
  assert.ok(openAddr && typeof openAddr === "object");

  const deliveredOpen: string[] = [];
  let reconnectAttempts = 0;
  const openBridge = new TreeDBPushBridge({
    httpBaseUrl: `http://127.0.0.1:${openAddr.port}`,
    agentId: "me",
    sessionId: "sess-in-stream-retry",
    initialBackoffMs: 25,
    maxBackoffMs: 60,
    onStateChange: () => {
      throw new Error("boom in UI observer");
    },
    onReconnectCatchUp: async (afterId) => {
      if (openConns === 1) {
        // Initial handoff recovers msg_011 (> baseline msg_010) while suppressing historical msg_009!
        return {
          ok: true,
          truncated: false,
          messages: [
            { id: "msg_009", from_agent_id: "peer", to_agent_id: "me", body: "old unread" },
            { id: "msg_011", from_agent_id: "peer", to_agent_id: "me", body: "handoff window msg" },
          ],
        };
      }
      reconnectAttempts += 1;
      assert.equal(afterId, "msg_012");
      if (reconnectAttempts === 1) {
        // First try on open conn #2 fails transiently!
        return { ok: false, messages: [], truncated: true };
      }
      // Second try (scheduled in-stream without SSE disconnect!) succeeds!
      return {
        ok: true,
        truncated: false,
        messages: [
          { id: "msg_013", from_agent_id: "peer", to_agent_id: "me", body: "recovered while open" },
        ],
      };
    },
    onMessage: (msg) => {
      deliveredOpen.push(msg.id);
    },
  });

  try {
    openBridge.start();
    await waitFor(() => deliveredOpen.includes("msg_013"));
    assert.equal(openConns, 2, "in-stream retry must recover without waiting for SSE disconnect");
    assert.ok(!deliveredOpen.includes("msg_009"), "historical <= initial cursor must stay suppressed");
    assert.ok(deliveredOpen.includes("msg_011"), "message arriving during initial handoff must be recovered");
    assert.ok(deliveredOpen.includes("msg_012"));
    assert.ok(deliveredOpen.includes("msg_013"));
    assert.equal(openBridge.getStatus().lastEventId, "msg_013");
  } finally {
    await openBridge.stop();
    for (const r of openRes) r.end();
    await new Promise<void>((r, rej) => openServer.close((e) => (e ? rej(e) : r())));
  }

  // 2. Bounded SSE line (>MAX_SSE_LINE_BYTES) and frame (>MAX_SSE_FRAME_BYTES) memory limits without leaking raw payload!
  const secretNeedle = "SUPER_SECRET_RAW_PAYLOAD_TOKEN";
  let boundMode: "line" | "frame" = "line";
  const boundRes = new Set<ServerResponse>();
  const boundServer = createServer((_req, res) => {
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    boundRes.add(res);
    res.on("close", () => boundRes.delete(res));
    if (boundMode === "line") {
      // Single unterminated line > 128 KiB containing secretNeedle.
      res.write(`data: ${secretNeedle}${"x".repeat(MAX_SSE_LINE_BYTES + 1024)}`);
    } else {
      // Multiple valid-length data lines totaling > 1 MiB for one frame.
      const chunkLine = `data: ${secretNeedle}${"y".repeat(60 * 1024)}\n`;
      const count = Math.ceil((MAX_SSE_FRAME_BYTES + 64 * 1024) / (60 * 1024));
      for (let i = 0; i < count; i += 1) {
        res.write(chunkLine);
      }
      res.write("\n");
    }
  });
  await new Promise<void>((r) => boundServer.listen(0, "127.0.0.1", () => r()));
  const boundAddr = boundServer.address();
  assert.ok(boundAddr && typeof boundAddr === "object");

  try {
    const lineBridge = new TreeDBPushBridge({
      httpBaseUrl: `http://127.0.0.1:${boundAddr.port}`,
      agentId: "me",
      sessionId: "sess-line-bound",
      initialBackoffMs: 500,
      maxBackoffMs: 500,
      onMessage: () => {},
    });
    try {
      lineBridge.start();
      await waitFor(() => Boolean(lineBridge.getStatus().lastError));
      const err = lineBridge.getStatus().lastError ?? "";
      assert.match(err, /SSE line exceeded maximum length/i);
      assert.ok(!err.includes(secretNeedle), "bounded line error must NOT include raw payload bytes");
    } finally {
      await lineBridge.stop();
    }

    boundMode = "frame";
    const frameBridge = new TreeDBPushBridge({
      httpBaseUrl: `http://127.0.0.1:${boundAddr.port}`,
      agentId: "me",
      sessionId: "sess-frame-bound",
      initialBackoffMs: 500,
      maxBackoffMs: 500,
      onMessage: () => {},
    });
    try {
      frameBridge.start();
      await waitFor(() => Boolean(frameBridge.getStatus().lastError));
      const err = frameBridge.getStatus().lastError ?? "";
      assert.match(err, /SSE frame exceeded maximum size/i);
      assert.ok(!err.includes(secretNeedle), "bounded frame error must NOT include raw payload bytes");
    } finally {
      await frameBridge.stop();
    }
  } finally {
    for (const r of boundRes) r.end();
    await new Promise<void>((r, rej) => boundServer.close((e) => (e ? rej(e) : r())));
  }

  // 3. stop() inside onMessage immediately halts dispatch of remaining buffered events in the same chunk!
  const multiActive = new Set<ServerResponse>();
  const multiServer = createServer((_req, res) => {
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    multiActive.add(res);
    res.on("close", () => multiActive.delete(res));
    const batch = [1, 2, 3]
      .map(
        (n) =>
          `event: message\nid: m_${n}\ndata: ${JSON.stringify({ id: `m_${n}`, from_agent_id: "peer", to_agent_id: "me", body: `msg ${n}` })}\n\n`,
      )
      .join("");
    res.write(batch);
  });
  await new Promise<void>((r) => multiServer.listen(0, "127.0.0.1", () => r()));
  const multiAddr = multiServer.address();
  assert.ok(multiAddr && typeof multiAddr === "object");

  const multiDelivered: string[] = [];
  let multiBridge!: TreeDBPushBridge;
  multiBridge = new TreeDBPushBridge({
    httpBaseUrl: `http://127.0.0.1:${multiAddr.port}`,
    agentId: "me",
    sessionId: "sess-stop-mid-chunk",
    onMessage: (msg) => {
      multiDelivered.push(msg.id);
      if (msg.id === "m_1") {
        void multiBridge.stop();
      }
    },
  });
  try {
    multiBridge.start();
    await waitFor(() => multiBridge.getStatus().state === "stopped");
    assert.deepEqual(multiDelivered, ["m_1"], "stop() must immediately halt remaining buffered events in the same chunk");
  } finally {
    await multiBridge.stop();
    for (const r of multiActive) r.end();
    await new Promise<void>((r, rej) => multiServer.close((e) => (e ? rej(e) : r())));
  }
});

test("TreeDBPushBridge & extension edge cases: messages:null, cursor-relative truncation, serialized overlap delivery, truncated onMessage retry, baseline after 503, and EOF aborting pending retry", async () => {
  // 1. Attempt 1 fails with HTTP 503 before connecting -> attempt 2 STILL runs initial baseline handoff catch-up!
  let failFirstConns = 0;
  const failFirstRes = new Set<ServerResponse>();
  const failFirstServer = createServer((_req, res) => {
    failFirstConns += 1;
    if (failFirstConns === 1) {
      res.writeHead(503);
      res.end("temporarily unavailable");
      return;
    }
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    failFirstRes.add(res);
    res.on("close", () => failFirstRes.delete(res));
    res.write(`event: connected\ndata: {"cursor":"msg_050"}\n\n`);
  });
  await new Promise<void>((r) => failFirstServer.listen(0, "127.0.0.1", () => r()));
  const ffAddr = failFirstServer.address();
  assert.ok(ffAddr && typeof ffAddr === "object");

  const ffDelivered: string[] = [];
  let ffCatchUpAfter: string | undefined;
  const ffBridge = new TreeDBPushBridge({
    httpBaseUrl: `http://127.0.0.1:${ffAddr.port}`,
    agentId: "me",
    sessionId: "sess-ff",
    initialBackoffMs: 15,
    maxBackoffMs: 30,
    onReconnectCatchUp: async (afterId) => {
      ffCatchUpAfter = afterId;
      return {
        ok: true,
        truncated: false,
        messages: [
          { id: "msg_049", from_agent_id: "peer", to_agent_id: "me", body: "old" },
          { id: "msg_051", from_agent_id: "peer", to_agent_id: "me", body: "recovered on attempt 2 baseline" },
        ],
      };
    },
    onMessage: (msg) => {
      ffDelivered.push(msg.id);
    },
  });
  try {
    ffBridge.start();
    await waitFor(() => ffDelivered.includes("msg_051"));
    assert.equal(failFirstConns, 2);
    assert.equal(ffCatchUpAfter, "msg_050");
    assert.deepEqual(ffDelivered, ["msg_051"]);
  } finally {
    await ffBridge.stop();
    for (const r of failFirstRes) r.end();
    await new Promise<void>((r, rej) => failFirstServer.close((e) => (e ? rej(e) : r())));
  }

  // 2. Serialized delivery: concurrent async onMessage from SSE + overlapping inbox retry for same ID runs ONCE!
  //    AND throwing onMessage on a truncated batch STILL schedules in-stream retry and delivers cleanly!
  //    AND EOF aborts a pending in-stream retry immediately!
  let serConns = 0;
  let serRes2: ServerResponse | undefined;
  const serActive = new Set<ServerResponse>();
  const serServer = createServer((_req, res) => {
    serConns += 1;
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    serActive.add(res);
    res.on("close", () => serActive.delete(res));
    res.write(`event: connected\ndata: {"cursor":"msg_000"}\n\n`);
    if (serConns === 1) {
      res.write(
        `event: message\nid: msg_001\ndata: ${JSON.stringify({ id: "msg_001", from_agent_id: "peer", to_agent_id: "me", body: "m1" })}\n\n`,
      );
      setTimeout(() => res.end(), 20);
    } else if (serConns === 2) {
      serRes2 = res;
    }
  });
  await new Promise<void>((r) => serServer.listen(0, "127.0.0.1", () => r()));
  const serAddr = serServer.address();
  assert.ok(serAddr && typeof serAddr === "object");

  let activeDeliveries = 0;
  let maxConcurrentDeliveries = 0;
  const deliveryCounts = new Map<string, number>();
  let failMsg3Once = true;
  let serCatchUpAttempt = 0;
  let eofAbortObserved = false;
  let eofRetryStarted!: () => void;
  const eofRetryStartedP = new Promise<void>((r) => {
    eofRetryStarted = r;
  });

  const serBridge = new TreeDBPushBridge({
    httpBaseUrl: `http://127.0.0.1:${serAddr.port}`,
    agentId: "me",
    sessionId: "sess-ser",
    initialBackoffMs: 25,
    maxBackoffMs: 50,
    onReconnectCatchUp: async (afterId, signal) => {
      if (serConns === 1) return { ok: true, truncated: false, messages: [] };
      serCatchUpAttempt += 1;
      if (serCatchUpAttempt === 1) {
        // Return truncated batch containing msg_002 and msg_003 (msg_003 throws once -> MUST schedule retry even though truncated!).
        // Also emit msg_002 simultaneously on SSE to test serialized overlap dedup!
        serRes2?.write(
          `event: message\nid: msg_002\ndata: ${JSON.stringify({ id: "msg_002", from_agent_id: "peer", to_agent_id: "me", body: "overlap" })}\n\n`,
        );
        return {
          ok: true,
          truncated: true,
          messages: [
            { id: "msg_002", from_agent_id: "peer", to_agent_id: "me", body: "overlap" },
            { id: "msg_003", from_agent_id: "peer", to_agent_id: "me", body: "throw once on truncated" },
          ],
        };
      }
      if (serCatchUpAttempt === 2) {
        // Retry succeeds on msg_003, returns ok:false next? No — return ok:false after delivering? Better: deliver msg_003 with ok:false via 2 steps,
        // or return msg_003 with ok:true truncated:false! Wait: let's return ok:false on attempt 3 after delivering msg_003 on attempt 2.
        // Return msg_003 here (succeeds) and trigger EOF abort test in attempt 3 via another bridge below!
        assert.equal(afterId, "msg_001");
        return {
          ok: true,
          truncated: false,
          messages: [{ id: "msg_003", from_agent_id: "peer", to_agent_id: "me", body: "throw once on truncated" }],
        };
      }
      return { ok: true, truncated: false, messages: [] };
    },
    onMessage: async (msg) => {
      activeDeliveries += 1;
      if (activeDeliveries > maxConcurrentDeliveries) maxConcurrentDeliveries = activeDeliveries;
      await new Promise((r) => setTimeout(r, 15));
      activeDeliveries -= 1;
      if (msg.id === "msg_003" && failMsg3Once) {
        failMsg3Once = false;
        throw new Error("transient failure on truncated batch");
      }
      deliveryCounts.set(msg.id, (deliveryCounts.get(msg.id) ?? 0) + 1);
    },
  });
  try {
    serBridge.start();
    await waitFor(() => (deliveryCounts.get("msg_003") ?? 0) === 1);
    assert.equal(maxConcurrentDeliveries, 1, "deliveries across SSE and catch-up must be strictly serialized");
    assert.equal(deliveryCounts.get("msg_002"), 1, "overlapping SSE + catch-up for msg_002 must invoke onMessage strictly once");
    assert.equal(deliveryCounts.get("msg_003"), 1, "failed onMessage on truncated batch must be retried in-stream");
  } finally {
    await serBridge.stop();
    for (const r of serActive) r.end();
    await new Promise<void>((r, rej) => serServer.close((e) => (e ? rej(e) : r())));
  }

  // 3. EOF aborts a pending in-stream inbox retry immediately via streamAbort!
  let eofConns = 0;
  let eofStreamRes: ServerResponse | undefined;
  const eofActive = new Set<ServerResponse>();
  const eofServer = createServer((_req, res) => {
    eofConns += 1;
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    eofActive.add(res);
    res.on("close", () => eofActive.delete(res));
    res.write(`event: connected\ndata: {"cursor":"msg_001"}\n\n`);
    if (eofConns === 1) {
      eofStreamRes = res;
    }
  });
  await new Promise<void>((r) => eofServer.listen(0, "127.0.0.1", () => r()));
  const eofAddr = eofServer.address();
  assert.ok(eofAddr && typeof eofAddr === "object");

  let eofAttempt = 0;
  const eofBridge = new TreeDBPushBridge({
    httpBaseUrl: `http://127.0.0.1:${eofAddr.port}`,
    agentId: "me",
    sessionId: "sess-eof-abort",
    initialBackoffMs: 20,
    maxBackoffMs: 40,
    onReconnectCatchUp: async (_afterId, signal) => {
      eofAttempt += 1;
      if (eofAttempt === 1) {
        // Trigger an in-stream retry while conn 1 stays open.
        return { ok: false, messages: [], truncated: true };
      }
      if (eofAttempt === 2) {
        // Pending in-stream retry: wait on signal until SSE EOF aborts streamAbort!
        eofRetryStarted();
        await new Promise<void>((resolve) => {
          signal.addEventListener(
            "abort",
            () => {
              eofAbortObserved = true;
              resolve();
            },
            { once: true },
          );
        });
        return { ok: false, messages: [], truncated: true };
      }
      return { ok: true, messages: [], truncated: false };
    },
    onMessage: () => {},
  });
  try {
    eofBridge.start();
    let timer: NodeJS.Timeout | undefined;
    try {
      await Promise.race([
        eofRetryStartedP,
        new Promise<never>((_, rej) => {
          timer = setTimeout(() => rej(new Error("timed out waiting for in-stream retry")), 3000);
        }),
      ]);
    } finally {
      if (timer) clearTimeout(timer);
    }
    // End SSE stream (EOF) while in-stream retry #2 is still in flight -> MUST abort streamAbort immediately!
    eofStreamRes?.end();
    await waitFor(() => eofAbortObserved);
    assert.equal(eofAbortObserved, true, "SSE stream EOF must abort pending in-stream catch-up retry immediately");
  } finally {
    await eofBridge.stop();
    for (const r of eofActive) r.end();
    await new Promise<void>((r, rej) => eofServer.close((e) => (e ? rej(e) : r())));
  }

  // 4. End-to-end extension inbox catch-up:
  //    (a) Go nil slice `{ messages: null }` -> valid empty inbox (`ok: true, truncated: false`), NO warning!
  //    (b) 100 historical messages all <= afterId -> `truncated: false`, NO warning!
  //    (c) 100 messages all > afterId -> `truncated: true`, emits warning notification & surfaces in /treedb-status!
  let inboxMode: "null" | "historical-100" | "newer-100" = "null";
  let extSseConn = 0;
  let extSseRes: ServerResponse | undefined;
  const extActive = new Set<ServerResponse>();
  let inboxCallCount = 0;

  const extServer = createServer((req: IncomingMessage, res: ServerResponse) => {
    const u = new URL(req.url ?? "/", "http://127.0.0.1");
    if (u.pathname === "/api/messages/stream") {
      extSseConn += 1;
      res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
      extActive.add(res);
      extSseRes = res;
      res.on("close", () => extActive.delete(res));
      res.write(`event: connected\ndata: {"cursor":"msg_100"}\n\n`);
      return;
    }
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const rpc = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
        id?: number;
        method: string;
        params?: { name?: string };
      };
      res.setHeader("Content-Type", "application/json");
      if (rpc.method === "initialize") {
        res.end(JSON.stringify({ jsonrpc: "2.0", id: rpc.id, result: { protocolVersion: "2025-03-26", capabilities: {} } }));
        return;
      }
      if (rpc.method === "notifications/initialized") {
        res.statusCode = 202;
        res.end("");
        return;
      }
      const toolName = rpc.params?.name ?? "";
      let payload: unknown = { repos: [] };
      if (toolName === "agent_message") {
        inboxCallCount += 1;
        if (inboxMode === "null") {
          payload = { messages: null };
        } else if (inboxMode === "historical-100") {
          const msgs: AgentMessageRecord[] = [];
          for (let i = 100; i >= 1; i -= 1) {
            msgs.push({ id: `msg_${String(i).padStart(3, "0")}`, from_agent_id: "peer", to_agent_id: "me", body: `hist ${i}` });
          }
          payload = { messages: msgs };
        } else {
          const msgs: AgentMessageRecord[] = [];
          for (let i = 200; i >= 101; i -= 1) {
            msgs.push({ id: `msg_${String(i).padStart(3, "0")}`, from_agent_id: "peer", to_agent_id: "me", body: `new ${i}` });
          }
          payload = { messages: msgs };
        }
      } else if (toolName === "status") {
        payload = { ok: true };
      }
      res.end(
        JSON.stringify({
          jsonrpc: "2.0",
          id: rpc.id,
          result: { content: [{ type: "text", text: JSON.stringify(payload) }], isError: false },
        }),
      );
    });
  });
  await new Promise<void>((r) => extServer.listen(0, "127.0.0.1", () => r()));
  const extAddr = extServer.address();
  assert.ok(extAddr && typeof extAddr === "object");

  const extDir = mkdtempSync(join(tmpdir(), "pi-treedb-inbox-null-"));
  const extMcpPath = join(extDir, "mcp.json");
  writeFileSync(extMcpPath, JSON.stringify({ mcpServers: { treedb: { url: `http://127.0.0.1:${extAddr.port}/mcp` } } }));

  const handlers = new Map<string, Array<(e: any, ctx: any) => any>>();
  const commands = new Map<string, { handler: (args: string, ctx: any) => Promise<void> }>();
  const notifications: Array<{ msg: string; level: string }> = [];
  const extPi = {
    registerFlag() {},
    getFlag: () => undefined,
    registerCommand(name: string, def: any) {
      commands.set(name, def);
    },
    registerMcpServer() {},
    unregisterMcpServer() {},
    getMcpServers: () => [],
    sendMessage() {},
    on(event: string, fn: (e: any, ctx: any) => any) {
      const arr = handlers.get(event) ?? [];
      arr.push(fn);
      handlers.set(event, arr);
      return () => {};
    },
  } as unknown as ExtensionAPI;

  const extCtx = {
    cwd: extDir,
    hasUI: true,
    isProjectTrusted: () => false,
    sessionManager: { getSessionId: () => "deadbeef-0000-0000-0000-000000000099" },
    ui: {
      notify(msg: string, level = "info") {
        notifications.push({ msg, level });
      },
      setStatus() {},
    },
  } as unknown as ExtensionContext;

  const savedPush = process.env.TREEDB_PI_PUSH;
  const savedPres = process.env.TREEDB_PI_AUTO_PRESENCE;
  delete process.env.TREEDB_PI_PUSH;
  process.env.TREEDB_PI_AUTO_PRESENCE = "0";
  try {
    createPiTreeDBExtension({
      userMcpJsonPath: extMcpPath,
      pushInitialBackoffMs: 20,
      pushMaxBackoffMs: 40,
      gitResolver: async () => undefined,
    })(extPi);

    // (a) Initial connect with `{ messages: null }`: valid empty inbox, NO warning!
    await handlers.get("session_start")![0]!({ type: "session_start", reason: "startup" }, extCtx);
    await waitFor(() => inboxCallCount >= 1);
    await new Promise((r) => setTimeout(r, 50));
    assert.equal(inboxCallCount, 1, "`{ messages: null }` must succeed without triggering retries");
    assert.ok(!notifications.some((n) => /inbox cap/i.test(n.msg)));

    // (b) Reconnect with 100 historical messages all <= msg_100 -> truncated: false, NO warning!
    inboxMode = "historical-100";
    extSseRes?.end();
    await waitFor(() => extSseConn >= 2 && inboxCallCount >= 2);
    await new Promise((r) => setTimeout(r, 40));
    assert.ok(!notifications.some((n) => /inbox cap/i.test(n.msg)), "100 historical messages <= afterId must NOT be treated as truncated");

    // (c) Reconnect with 100 messages all > msg_100 -> truncated: true, emits warning & surfaces in /treedb-status!
    inboxMode = "newer-100";
    extSseRes?.end();
    await waitFor(() => notifications.some((n) => n.level === "warning" && /100-message inbox cap/i.test(n.msg)));
    await commands.get("treedb-status")!.handler("", extCtx);
    assert.ok(
      notifications.some((n) => /Push recovery warning:.*100-message inbox cap/i.test(n.msg)),
      "/treedb-status must surface incomplete recovery warning",
    );

    await handlers.get("session_shutdown")![0]!({ type: "session_shutdown" }, extCtx);
  } finally {
    if (savedPush === undefined) delete process.env.TREEDB_PI_PUSH;
    else process.env.TREEDB_PI_PUSH = savedPush;
    if (savedPres === undefined) delete process.env.TREEDB_PI_AUTO_PRESENCE;
    else process.env.TREEDB_PI_AUTO_PRESENCE = savedPres;
    for (const r of extActive) r.end();
    await new Promise<void>((r, rej) => extServer.close((e) => (e ? rej(e) : r())));
    rmSync(extDir, { recursive: true, force: true });
  }

  // 5. Cancellation check when queued delivery starts:
  //    Delivery A is paused inside async onMessage, inbox retry queues message B behind A,
  //    stop() runs before A finishes -> when A resolves, queued B MUST NOT invoke onMessage!
  let qStreamRes: ServerResponse | undefined;
  const qActive = new Set<ServerResponse>();
  const qServer = createServer((_req, res) => {
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    qActive.add(res);
    qStreamRes = res;
    res.on("close", () => qActive.delete(res));
    res.write(`event: connected\ndata: {"cursor":"msg_000"}\n\n`);
  });
  await new Promise<void>((r) => qServer.listen(0, "127.0.0.1", () => r()));
  const qAddr = qServer.address();
  assert.ok(qAddr && typeof qAddr === "object");

  let msgAEntered!: () => void;
  const msgAEnteredP = new Promise<void>((r) => {
    msgAEntered = r;
  });
  let releaseMsgA!: () => void;
  const msgAGate = new Promise<void>((r) => {
    releaseMsgA = r;
  });
  let msgBQueued!: () => void;
  const msgBQueuedP = new Promise<void>((r) => {
    msgBQueued = r;
  });

  const qDelivered: string[] = [];
  let qCatchUpCalls = 0;
  const qBridge = new TreeDBPushBridge({
    httpBaseUrl: `http://127.0.0.1:${qAddr.port}`,
    agentId: "me",
    sessionId: "sess-queued-cancel",
    initialBackoffMs: 20,
    maxBackoffMs: 40,
    onReconnectCatchUp: async () => {
      qCatchUpCalls += 1;
      if (qCatchUpCalls === 1) {
        // Trigger an in-stream retry and emit SSE msg_A simultaneously.
        qStreamRes?.write(
          `event: message\nid: msg_A\ndata: ${JSON.stringify({ id: "msg_A", from_agent_id: "peer", to_agent_id: "me", body: "A" })}\n\n`,
        );
        return { ok: false, messages: [], truncated: true };
      }
      // Retry runs while msg_A is paused in onMessage, queueing msg_B behind msg_A!
      await msgAEnteredP;
      setTimeout(() => msgBQueued(), 10);
      return {
        ok: true,
        truncated: false,
        messages: [{ id: "msg_B", from_agent_id: "peer", to_agent_id: "me", body: "B" }],
      };
    },
    onMessage: async (msg) => {
      qDelivered.push(msg.id);
      if (msg.id === "msg_A") {
        msgAEntered();
        await msgAGate;
      }
    },
  });
  try {
    qBridge.start();
    await msgAEnteredP;
    await msgBQueuedP;
    // Call stop() while msg_A is still active and msg_B is queued behind it; then release msg_A.
    const stopP = qBridge.stop();
    releaseMsgA();
    await stopP;
    assert.deepEqual(qDelivered, ["msg_A"], "queued delivery B must be skipped after stop() instead of invoking onMessage");
  } finally {
    releaseMsgA?.();
    await qBridge.stop();
    for (const r of qActive) r.end();
    await new Promise<void>((r, rej) => qServer.close((e) => (e ? rej(e) : r())));
  }
});
