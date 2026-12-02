import assert from "node:assert/strict";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { trace, type Span, type SpanContext, type SpanOptions, type Tracer, type TracerProvider } from "@opentelemetry/api";
import type { ExtensionAPI, ExtensionToolContext, ToolDefinition } from "@earendil-works/pi-coding-agent";
import {
  createPiTreeDBExtension,
  formatMemoryBlock,
  parseGitHubSlug,
  SessionTelemetry,
  TreeDBClient,
} from "../src/index.js";

interface RecordedCall {
  name: string;
  arguments: Record<string, unknown>;
}

interface MockPiHarness {
  pi: ExtensionAPI;
  tools: Map<string, ToolDefinition<any, any>>;
  handlers: Map<string, Array<(event: any, ctx: any) => any>>;
  commands: Map<string, { description?: string; handler: (args: string, ctx: any) => Promise<void> }>;
  flags: Map<string, unknown>;
}

function createMockPiHarness(): MockPiHarness {
  const tools = new Map<string, ToolDefinition<any, any>>();
  const handlers = new Map<string, Array<(event: any, ctx: any) => any>>();
  const commands = new Map<string, { description?: string; handler: (args: string, ctx: any) => Promise<void> }>();
  const flags = new Map<string, unknown>();

  const pi = {
    registerFlag(name: string, options: { default?: unknown }) {
      if (!flags.has(name) && options.default !== undefined) {
        flags.set(name, options.default);
      }
    },
    getFlag(name: string) {
      return flags.get(name);
    },
    registerTool(tool: ToolDefinition<any, any>) {
      tools.set(tool.name, tool);
    },
    registerCommand(name: string, options: { description?: string; handler: (args: string, ctx: any) => Promise<void> }) {
      commands.set(name, options);
    },
    on(event: string, handler: (event: any, ctx: any) => any) {
      const list = handlers.get(event) ?? [];
      list.push(handler);
      handlers.set(event, list);
      return () => {
        const cur = handlers.get(event) ?? [];
        handlers.set(
          event,
          cur.filter((h) => h !== handler),
        );
      };
    },
  } as unknown as ExtensionAPI;

  return { pi, tools, handlers, commands, flags };
}

function makeMockContext(cwd: string, notifications: Array<{ msg: string; level: string }> = []): ExtensionToolContext {
  return {
    cwd,
    hasUI: true,
    ui: {
      notify(msg: string, level: string) {
        notifications.push({ msg, level });
      },
    },
  } as unknown as ExtensionToolContext;
}

async function startMockHttpMcp(
  responder: (call: RecordedCall) => { text: string; isError?: boolean },
): Promise<{ url: string; calls: RecordedCall[]; close: () => Promise<void> }> {
  const calls: RecordedCall[] = [];
  const server = createServer((req: IncomingMessage, res: ServerResponse) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const raw = Buffer.concat(chunks).toString("utf8");
      const msg = JSON.parse(raw) as { id?: number; method: string; params?: Record<string, unknown> };
      res.setHeader("Content-Type", "application/json");
      res.setHeader("Mcp-Session-Id", "test-session-1");

      if (msg.method === "initialize") {
        res.end(
          JSON.stringify({
            jsonrpc: "2.0",
            id: msg.id,
            result: {
              protocolVersion: "2025-03-26",
              capabilities: { tools: {} },
              serverInfo: { name: "treedb-repo-mcp", version: "0.2.0" },
            },
          }),
        );
        return;
      }
      if (msg.method === "notifications/initialized") {
        res.statusCode = 202;
        res.end("");
        return;
      }
      if (msg.method === "tools/call") {
        const name = String(msg.params?.name ?? "");
        const args = (msg.params?.arguments ?? {}) as Record<string, unknown>;
        calls.push({ name, arguments: args });
        const reply = responder({ name, arguments: args });
        res.end(
          JSON.stringify({
            jsonrpc: "2.0",
            id: msg.id,
            result: {
              content: [{ type: "text", text: reply.text }],
              isError: Boolean(reply.isError),
            },
          }),
        );
        return;
      }
      res.statusCode = 400;
      res.end(JSON.stringify({ jsonrpc: "2.0", id: msg.id, error: { code: -32601, message: "method not found" } }));
    });
  });

  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", () => resolve()));
  const addr = server.address();
  assert.ok(addr && typeof addr === "object");
  return {
    url: `http://127.0.0.1:${addr.port}/mcp`,
    calls,
    close: () => new Promise<void>((resolve, reject) => server.close((e) => (e ? reject(e) : resolve()))),
  };
}

test("parseGitHubSlug handles SSH and HTTPS origin URLs and rejects file://", () => {
  assert.equal(parseGitHubSlug("git@github.com:snissn/treedb-repo-mcp.git"), "snissn/treedb-repo-mcp");
  assert.equal(parseGitHubSlug("https://github.com/snissn/gomap.git"), "snissn/gomap");
  assert.equal(parseGitHubSlug("ssh://git@github.com/snissn/physics"), "snissn/physics");
  assert.equal(parseGitHubSlug("file:///Users/alice/repo"), undefined);
  assert.equal(parseGitHubSlug("not-a-remote"), undefined);
});

test("formatMemoryBlock preserves stale warnings under tight truncation and enforces char cap", () => {
  const longBody = "A".repeat(3000);
  const block = formatMemoryBlock(
    [
      {
        id: "mem_1",
        kind: "decision",
        title: "WAL profile",
        body: longBody,
        linked_paths: ["internal/store/store.go"],
        linked_commit_sha: "deadbeef1234567890abcdef1234567890abcdef",
        stale_code_warning: true,
        changed_paths: ["internal/store/store.go"],
      },
    ],
    { maxChars: 350, maxItems: 5 },
  );
  assert.ok(block);
  assert.ok(block.length <= 350, `block length ${block.length} exceeded maxChars 350`);
  assert.match(block, /<treedb_memories>/);
  assert.match(block, /\[STALE CODE: internal\/store\/store\.go modified since deadbeef\]/);
  assert.match(block, /\.\.\./);
  assert.match(block, /<\/treedb_memories>/);
});

test("extension auto-pins HEAD ref, caches first-turn memories, refreshes on compact, and records OTel spans", async () => {
  const headSha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
  const baseSha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

  let recallCount = 0;
  const mock = await startMockHttpMcp((call) => {
    if (call.name === "list_repos") {
      return {
        text: JSON.stringify({
          repos: [
            { name: "snissn/gomap", repo_dir: "/workspace/gomap", github_repo: "snissn/gomap" },
            { name: "snissn/physics", repo_dir: "/workspace/physics", github_repo: "snissn/physics" },
          ],
        }),
      };
    }
    if (call.name === "search") {
      return {
        text: JSON.stringify({
          snapshot: {
            verified_commit: call.arguments.ref ?? baseSha,
            base_commit: baseSha,
            overlay_files: call.arguments.ref ? 3 : 0,
            drift: false,
          },
          hits: [{ path: "TreeDB/db/wal.go", score: 9.2 }],
        }),
      };
    }
    if (call.name === "memory_recall") {
      recallCount += 1;
      return {
        text: JSON.stringify({
          memories: [
            {
              id: `mem_${recallCount}`,
              kind: "gotcha",
              title: "Prefix compression",
              body: "Verify LeafPrefixCompression propagation.",
              linked_paths: ["TreeDB/node/leaf.go"],
              linked_commit_sha: baseSha,
              stale_code_warning: true,
              changed_paths: ["TreeDB/node/leaf.go"],
            },
          ],
        }),
      };
    }
    if (call.name === "memory_retain") {
      return {
        text: JSON.stringify({ id: "mem_new", linked_commit_sha: call.arguments.linked_commit_sha }),
      };
    }
    if (call.name === "status") {
      return { text: JSON.stringify({ health: "green", repos: 2 }) };
    }
    return { text: JSON.stringify({ ok: true }) };
  });

  // Register a lightweight in-memory OTel TracerProvider to assert span attributes.
  const recordedSpans: Array<{ name: string; attributes: Record<string, unknown>; ended: boolean }> = [];
  const fakeProvider: TracerProvider = {
    getTracer(): Tracer {
      return {
        startSpan(name: string, options?: SpanOptions): Span {
          const rec = { name, attributes: { ...(options?.attributes ?? {}) }, ended: false };
          recordedSpans.push(rec);
          return {
            spanContext: (): SpanContext => ({ traceId: "1", spanId: "1", traceFlags: 1 }),
            setAttribute(k: string, v: unknown) {
              rec.attributes[k] = v;
              return this;
            },
            setAttributes(attrs: Record<string, unknown>) {
              Object.assign(rec.attributes, attrs);
              return this;
            },
            addEvent() {
              return this;
            },
            addLink() {
              return this;
            },
            addLinks() {
              return this;
            },
            setStatus() {
              return this;
            },
            updateName() {
              return this;
            },
            end() {
              rec.ended = true;
            },
            isRecording: () => true,
            recordException() {},
          } as unknown as Span;
        },
        startActiveSpan(this: Tracer, name: string, optionsOrFn: any, fnOrCtx?: any, maybeFn?: any): any {
          const fn = typeof optionsOrFn === "function" ? optionsOrFn : typeof fnOrCtx === "function" ? fnOrCtx : maybeFn;
          const options = typeof optionsOrFn === "object" ? optionsOrFn : undefined;
          const span = this.startSpan(name, options);
          return fn(span);
        },
      } as unknown as Tracer;
    },
  };
  trace.setGlobalTracerProvider(fakeProvider);

  const client = new TreeDBClient({ mode: "http", httpUrl: mock.url });
  const telemetry = new SessionTelemetry();
  const harness = createMockPiHarness();

  const savedEnv = {
    TREEDB_PI_AUTO_PIN_REF: process.env.TREEDB_PI_AUTO_PIN_REF,
    TREEDB_PI_AUTO_MEMORY: process.env.TREEDB_PI_AUTO_MEMORY,
    TREEDB_MCP_REPO: process.env.TREEDB_MCP_REPO,
  };
  delete process.env.TREEDB_PI_AUTO_PIN_REF;
  delete process.env.TREEDB_PI_AUTO_MEMORY;
  delete process.env.TREEDB_MCP_REPO;

  let gitResolveCalls = 0;
  try {
    createPiTreeDBExtension({
      client,
      telemetry,
      gitResolver: async () => {
        gitResolveCalls += 1;
        return {
          repoRoot: "/workspace/gomap",
          headSha,
          isDirty: false,
          repoSlug: "snissn/gomap",
        };
      },
    })(harness.pi);

    assert.equal(harness.tools.size, 11);
    assert.ok(harness.tools.has("treedb_code_graph"));
    assert.ok(harness.tools.has("treedb_memory_pack"));
    assert.ok(harness.tools.has("treedb_memory_handoff"));
    assert.ok(harness.commands.has("treedb-stats"));
    assert.ok(harness.commands.has("treedb-status"));
    assert.ok(harness.commands.has("treedb-refresh"));

    const notifications: Array<{ msg: string; level: string }> = [];
    const ctx = makeMockContext("/workspace/gomap", notifications);

    // 1. treedb_search auto-pins ref=HEAD, auto-selects repo=snissn/gomap, defaults response_mode="passage".
    const searchTool = harness.tools.get("treedb_search")!;
    const res1 = await searchTool.execute("call-1", { query: "wal" }, undefined, undefined, ctx);
    const firstBlock = res1.content[0];
    assert.ok(firstBlock && firstBlock.type === "text");
    assert.match(firstBlock.text, /\[verified_commit=aaaaaaaaaaaa overlay=3 file\(s\)\]/);
    const searchCall = mock.calls.find((c) => c.name === "search");
    assert.ok(searchCall);
    assert.equal(searchCall.arguments.ref, headSha);
    assert.equal(searchCall.arguments.repo, "snissn/gomap");
    assert.equal(searchCall.arguments.response_mode, "passage");

    // 2. Explicit ref="" opts out of auto-pinning cleanly.
    await searchTool.execute("call-2", { query: "wal", ref: "" }, undefined, undefined, ctx);
    const unpinnedCall = mock.calls.filter((c) => c.name === "search")[1];
    assert.ok(unpinnedCall);
    assert.equal("ref" in unpinnedCall.arguments, false);

    // 2b. Foreign repo query (repo or single-element repos) MUST NOT inherit workspace HEAD ref.
    await searchTool.execute("call-2b", { query: "bell", repo: "snissn/physics" }, undefined, undefined, ctx);
    const foreignCall = mock.calls.filter((c) => c.name === "search")[2];
    assert.ok(foreignCall);
    assert.equal(foreignCall.arguments.repo, "snissn/physics");
    assert.equal("ref" in foreignCall.arguments, false);

    // 2c. GitHub-only search and gh_items phrase search MUST NOT inject ref.
    await searchTool.execute("call-2c", { query: "issue", sources: ["issues", "prs"] }, undefined, undefined, ctx);
    const ghOnlySearch = mock.calls.filter((c) => c.name === "search")[3];
    assert.ok(ghOnlySearch);
    assert.equal("ref" in ghOnlySearch.arguments, false);

    const phraseTool = harness.tools.get("treedb_phrase_search")!;
    await phraseTool.execute("call-2d", { phrase: "exact phrase", collection: "gh_items" }, undefined, undefined, ctx);
    const ghPhrase = mock.calls.find((c) => c.name === "phrase_search");
    assert.ok(ghPhrase);
    assert.equal("ref" in ghPhrase.arguments, false);

    // 2e. treedb_find_symbol normalizes lang alias "ts" -> "typescript".
    const symTool = harness.tools.get("treedb_find_symbol")!;
    await symTool.execute("call-2e", { name: "TreeDBClient", lang: "ts" }, undefined, undefined, ctx);
    const symCall = mock.calls.find((c) => c.name === "find_symbol");
    assert.ok(symCall);
    assert.equal(symCall.arguments.lang, "typescript");
    assert.equal(symCall.arguments.ref, headSha);

    // 3. treedb_memory_retain auto-links linked_commit_sha = HEAD for workspace repo,
    //    but MUST NOT link workspace HEAD when retaining to a foreign repo.
    const retainTool = harness.tools.get("treedb_memory_retain")!;
    await retainTool.execute(
      "call-3",
      { body: "Keep WAL sync durable", linked_paths: ["TreeDB/db/wal.go"] },
      undefined,
      undefined,
      ctx,
    );
    await retainTool.execute(
      "call-3b",
      { repo: "snissn/physics", body: "Foreign note", linked_paths: ["paper.md"] },
      undefined,
      undefined,
      ctx,
    );
    const retainCalls = mock.calls.filter((c) => c.name === "memory_retain");
    assert.equal(retainCalls.length, 2);
    assert.equal(retainCalls[0]!.arguments.linked_commit_sha, headSha);
    assert.equal(retainCalls[0]!.arguments.repo, "snissn/gomap");
    assert.equal(retainCalls[1]!.arguments.repo, "snissn/physics");
    assert.equal("linked_commit_sha" in retainCalls[1]!.arguments, false);

    // 4. before_agent_start recalls memories once, stays byte-identical across turns,
    //    and skips gitResolver completely on cached turns.
    const beforeHandlers = harness.handlers.get("before_agent_start") ?? [];
    assert.equal(beforeHandlers.length, 1);
    const turn1 = await beforeHandlers[0]!({ type: "before_agent_start", systemPrompt: "BASE" }, ctx);
    const gitCallsAfterTurn1 = gitResolveCalls;
    const turn2 = await beforeHandlers[0]!({ type: "before_agent_start", systemPrompt: "BASE" }, ctx);
    assert.equal(recallCount, 1);
    assert.equal(gitResolveCalls, gitCallsAfterTurn1, "cached before_agent_start must not invoke gitResolver");
    assert.equal(turn1.systemPrompt, turn2.systemPrompt);
    assert.match(turn1.systemPrompt, /<treedb_memories>/);
    assert.match(turn1.systemPrompt, /STALE CODE/);

    // 5. session_compact invalidates memory cache so next turn reloads fresh memories.
    const compactHandlers = harness.handlers.get("session_compact") ?? [];
    compactHandlers[0]!({ type: "session_compact" }, ctx);
    const turn3 = await beforeHandlers[0]!({ type: "before_agent_start", systemPrompt: "BASE" }, ctx);
    assert.equal(recallCount, 2);
    assert.match(turn3.systemPrompt, /mem_2/);

    // 5b. agent_end marks presence inactive (status="idle") after before_agent_start marked active ("working").
    const endHandlers = harness.handlers.get("agent_end") ?? [];
    assert.equal(endHandlers.length, 1);
    await endHandlers[0]!({ type: "agent_end" }, ctx);
    const presenceCalls = mock.calls.filter((c) => c.name === "agent_activity" && c.arguments.heartbeat === true);
    assert.ok(presenceCalls.some((c) => c.arguments.status === "working"));
    assert.ok(presenceCalls.some((c) => c.arguments.status === "idle"));

    // 6. Verify OTel span attributes recorded for treedb.mcp.search.
    const searchSpan = recordedSpans.find((s) => s.name === "treedb.mcp.search");
    assert.ok(searchSpan);
    assert.equal(searchSpan.ended, true);
    assert.equal(searchSpan.attributes["gen_ai.tool.name"], "treedb_search");
    assert.equal(searchSpan.attributes["treedb.auto_pinned_ref"], true);
    assert.equal(searchSpan.attributes["treedb.verified_commit"], headSha);
    assert.equal(searchSpan.attributes["treedb.overlay_files"], 3);
    assert.equal(searchSpan.attributes["treedb.drift"], false);

    // 7. Verify /treedb-stats slash command outputs telemetry summary.
    await harness.commands.get("treedb-stats")!.handler("", ctx);
    assert.ok(notifications.some((n) => n.msg.includes("TreeDB Session Telemetry") && n.msg.includes("Calls: 8")));
  } finally {
    for (const [k, v] of Object.entries(savedEnv)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
    trace.disable();
    await client.close();
    await mock.close();
  }
});

test("TreeDBClient stdio transport performs initialize + tools/call and closes cleanly", async () => {
  const dir = mkdtempSync(join(tmpdir(), "pi-treedb-stdio-"));
  const stubScript = join(dir, "mock-mcp.mjs");
  writeFileSync(
    stubScript,
    `#!/usr/bin/env node
import readline from "node:readline";
const rl = readline.createInterface({ input: process.stdin });
rl.on("line", (line) => {
  if (!line.trim()) return;
  const msg = JSON.parse(line);
  if (msg.method === "initialize") {
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: msg.id, result: { protocolVersion: "2025-03-26", capabilities: {} } }) + "\\n");
  } else if (msg.method === "tools/call") {
    process.stdout.write(JSON.stringify({
      jsonrpc: "2.0",
      id: msg.id,
      result: {
        content: [{ type: "text", text: JSON.stringify({ snapshot: { verified_commit: "1234567890abcdef1234567890abcdef12345678", drift: false }, echo: msg.params }) }],
        isError: false
      }
    }) + "\\n");
  }
});
`,
    { mode: 0o755 },
  );

  const client = new TreeDBClient({
    mode: "stdio",
    binaryPath: process.execPath,
    extraArgs: [stubScript],
    timeoutMs: 5000,
  });

  try {
    const res = await client.callTool("find_symbol", { name: "Open", ref: "HEAD" });
    assert.equal(res.isError, false);
    assert.equal(res.snapshot?.verified_commit, "1234567890abcdef1234567890abcdef12345678");
    assert.equal(res.snapshot?.drift, false);
  } finally {
    await client.close();
    rmSync(dir, { recursive: true, force: true });
  }
});
