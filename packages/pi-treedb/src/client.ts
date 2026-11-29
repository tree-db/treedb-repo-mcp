import { spawn, type ChildProcessWithoutNullStreams } from "node:child_process";
import { accessSync, constants as fsConstants, existsSync, statSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { createInterface, type Interface as ReadlineInterface } from "node:readline";

export interface TransportConfig {
  mode: "http" | "stdio";
  httpUrl?: string;
  binaryPath?: string;
  configPath?: string;
  repoDir?: string;
  extraArgs?: string[];
  timeoutMs?: number;
}

export interface SnapshotMeta {
  verified_commit?: string;
  base_commit?: string;
  overlay_files?: number;
  drift?: boolean;
}

export interface ToolCallResult {
  text: string;
  isError: boolean;
  responseBytes: number;
  parsed?: Record<string, unknown>;
  snapshot?: SnapshotMeta;
  staleMemories: number;
}

interface JsonRpcResponse {
  jsonrpc?: string;
  id?: number | string | null;
  result?: unknown;
  error?: { code?: number; message?: string; data?: unknown };
}

interface PendingRequest {
  resolve: (value: unknown) => void;
  reject: (err: Error) => void;
  timer?: NodeJS.Timeout;
  cleanupAbort?: () => void;
}

const DEFAULT_TIMEOUT_MS = 30_000;
const MCP_PROTOCOL_VERSION = "2025-03-26";
const INSTALL_HINT =
  "Install treedb-repo-mcp via:\n  curl -fsSL https://raw.githubusercontent.com/snissn/treedb-repo-mcp/main/scripts/install.sh | sh";

export function defaultRegistryPath(): string {
  return join(homedir(), ".config", "treedb-mcp", "repos.toml");
}

function isExecutable(p: string): boolean {
  try {
    if (!statSync(p).isFile()) return false;
    accessSync(p, fsConstants.X_OK);
    return true;
  } catch {
    return false;
  }
}

export function resolveBinaryPath(explicit?: string): string | undefined {
  const candidates: string[] = [];
  if (explicit?.trim()) candidates.push(explicit.trim());
  if (process.env.TREEDB_MCP_BIN?.trim()) candidates.push(process.env.TREEDB_MCP_BIN.trim());

  const pathEnv = process.env.PATH ?? "";
  for (const dir of pathEnv.split(process.platform === "win32" ? ";" : ":")) {
    if (dir) candidates.push(join(dir, "treedb-repo-mcp"));
  }
  candidates.push(join(homedir(), ".local", "bin", "treedb-repo-mcp"));

  for (const candidate of candidates) {
    if (isExecutable(candidate)) {
      return candidate;
    }
  }
  return undefined;
}

export function resolveTransportConfig(opts: {
  cwd: string;
  repoRoot?: string;
  httpUrl?: string;
  configPath?: string;
  binaryPath?: string;
}): TransportConfig {
  const httpUrl = opts.httpUrl?.trim() || process.env.TREEDB_MCP_URL?.trim();
  if (httpUrl) {
    return { mode: "http", httpUrl };
  }

  const configPath =
    opts.configPath?.trim() ||
    process.env.TREEDB_MCP_CONFIG?.trim() ||
    (existsSync(defaultRegistryPath()) ? defaultRegistryPath() : undefined);

  return {
    mode: "stdio",
    binaryPath: opts.binaryPath,
    configPath,
    repoDir: opts.repoRoot || opts.cwd,
  };
}

export function extractSnapshotMeta(parsed?: Record<string, unknown>): SnapshotMeta | undefined {
  if (!parsed) return undefined;
  const direct = parsed.snapshot;
  if (direct && typeof direct === "object" && !Array.isArray(direct)) {
    const s = direct as Record<string, unknown>;
    return {
      verified_commit: typeof s.verified_commit === "string" ? s.verified_commit : undefined,
      base_commit: typeof s.base_commit === "string" ? s.base_commit : undefined,
      overlay_files: typeof s.overlay_files === "number" ? s.overlay_files : undefined,
      drift: typeof s.drift === "boolean" ? s.drift : undefined,
    };
  }
  const snapshots = parsed.snapshots;
  if (Array.isArray(snapshots) && snapshots.length === 1) {
    const item = snapshots[0];
    if (item && typeof item === "object") {
      const s = item as Record<string, unknown>;
      return {
        verified_commit: typeof s.verified_commit === "string" ? s.verified_commit : undefined,
        base_commit: typeof s.base_commit === "string" ? s.base_commit : undefined,
        overlay_files: typeof s.overlay_files === "number" ? s.overlay_files : undefined,
        drift: typeof s.drift === "boolean" ? s.drift : undefined,
      };
    }
  }
  if (Array.isArray(snapshots) && snapshots.length > 1) {
    // Do not collapse multiple distinct repo commits into one scalar verified_commit.
    let totalOverlay = 0;
    let anyDrift = false;
    for (const item of snapshots) {
      if (!item || typeof item !== "object") continue;
      const s = item as Record<string, unknown>;
      if (typeof s.overlay_files === "number") totalOverlay += s.overlay_files;
      if (s.drift === true) anyDrift = true;
    }
    return {
      overlay_files: totalOverlay,
      drift: anyDrift,
    };
  }
  return undefined;
}

export function countStaleMemories(parsed?: Record<string, unknown>): number {
  if (!parsed || !Array.isArray(parsed.memories)) return 0;
  let count = 0;
  for (const item of parsed.memories) {
    if (item && typeof item === "object" && (item as Record<string, unknown>).stale_code_warning === true) {
      count += 1;
    }
  }
  return count;
}

function parseMcpToolResult(raw: unknown): ToolCallResult {
  const obj = (raw && typeof raw === "object" ? raw : {}) as Record<string, unknown>;
  const isError = obj.isError === true;
  const content = Array.isArray(obj.content) ? obj.content : [];
  const textParts: string[] = [];
  for (const entry of content) {
    if (entry && typeof entry === "object" && typeof (entry as Record<string, unknown>).text === "string") {
      textParts.push((entry as Record<string, unknown>).text as string);
    }
  }
  const text = textParts.join("\n");
  const responseBytes = Buffer.byteLength(text, "utf8");

  let parsed: Record<string, unknown> | undefined;
  if (!isError && text.trim().startsWith("{")) {
    try {
      const decoded = JSON.parse(text) as unknown;
      if (decoded && typeof decoded === "object" && !Array.isArray(decoded)) {
        parsed = decoded as Record<string, unknown>;
      }
    } catch {
      // Non-JSON text payload; leave parsed undefined.
    }
  }

  return {
    text,
    isError,
    responseBytes,
    parsed,
    snapshot: extractSnapshotMeta(parsed),
    staleMemories: countStaleMemories(parsed),
  };
}

/**
 * Lightweight MCP JSON-RPC 2.0 client supporting both Streamable HTTP (/mcp)
 * and newline-delimited stdio (`treedb-repo-mcp mcp ...`).
 */
export class TreeDBClient {
  private readonly cfg: TransportConfig;
  private readonly timeoutMs: number;
  private nextId = 1;
  private initPromise?: Promise<void>;
  private httpSessionId?: string;
  private child?: ChildProcessWithoutNullStreams;
  private rl?: ReadlineInterface;
  private readonly pending = new Map<number, PendingRequest>();
  private stderrTail: string[] = [];
  private closed = false;

  constructor(cfg: TransportConfig) {
    this.cfg = cfg;
    this.timeoutMs = cfg.timeoutMs ?? DEFAULT_TIMEOUT_MS;
  }

  getTransportConfig(): Readonly<TransportConfig> {
    return this.cfg;
  }

  async ensureInitialized(signal?: AbortSignal): Promise<void> {
    if (this.closed) {
      throw new Error("TreeDBClient is closed");
    }
    if (!this.initPromise) {
      this.initPromise = this.initialize(signal).catch((err) => {
        this.initPromise = undefined;
        throw err;
      });
    }
    return this.initPromise;
  }

  async callTool(
    name: string,
    args: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<ToolCallResult> {
    await this.ensureInitialized(signal);
    const cleaned: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(args)) {
      if (v !== undefined) {
        cleaned[k] = v;
      }
    }
    const raw = await this.rpcRequest("tools/call", { name, arguments: cleaned }, signal);
    return parseMcpToolResult(raw);
  }

  async close(): Promise<void> {
    this.closed = true;
    this.initPromise = undefined;
    for (const [, p] of this.pending.entries()) {
      if (p.timer) clearTimeout(p.timer);
      p.cleanupAbort?.();
      p.reject(new Error("TreeDBClient closed"));
    }
    this.pending.clear();
    if (this.rl) {
      this.rl.close();
      this.rl = undefined;
    }
    if (this.child) {
      const proc = this.child;
      this.child = undefined;
      try {
        proc.stdin.end();
      } catch {
        // ignore
      }
      if (!proc.killed) {
        proc.kill("SIGTERM");
      }
    }
  }

  private async initialize(signal?: AbortSignal): Promise<void> {
    if (this.cfg.mode === "stdio") {
      this.startStdioProcess();
    }
    await this.rpcRequest(
      "initialize",
      {
        protocolVersion: MCP_PROTOCOL_VERSION,
        capabilities: {},
        clientInfo: { name: "@snissn/pi-treedb", version: "0.2.0" },
      },
      signal,
    );
    await this.rpcNotify("notifications/initialized", {}, signal);
  }

  private startStdioProcess(): void {
    if (this.child) return;
    const bin = resolveBinaryPath(this.cfg.binaryPath);
    if (!bin) {
      throw new Error(`treedb-repo-mcp binary not found on PATH or ~/.local/bin. ${INSTALL_HINT}`);
    }

    const args = this.cfg.extraArgs
      ? [...this.cfg.extraArgs]
      : this.cfg.configPath
        ? ["mcp", "--config", this.cfg.configPath]
        : ["mcp", "--repo", this.cfg.repoDir ?? process.cwd()];

    const child = spawn(bin, args, {
      stdio: ["pipe", "pipe", "pipe"],
      env: process.env,
    });
    this.child = child;
    this.stderrTail = [];

    // Prevent unhandled EPIPE errors if the child exits mid-write.
    child.stdin.on("error", () => {
      // Handled via child exit / write callback.
    });

    child.stderr.on("data", (chunk: Buffer) => {
      const text = chunk.toString("utf8").trim();
      if (!text) return;
      this.stderrTail.push(text);
      if (this.stderrTail.length > 20) {
        this.stderrTail.shift();
      }
    });

    const rl = createInterface({ input: child.stdout, crlfDelay: Infinity });
    this.rl = rl;
    rl.on("line", (line) => {
      const trimmed = line.trim();
      if (!trimmed) return;
      let msg: JsonRpcResponse;
      try {
        msg = JSON.parse(trimmed) as JsonRpcResponse;
      } catch {
        return;
      }
      if (typeof msg.id !== "number") return;
      const entry = this.pending.get(msg.id);
      if (!entry) return;
      this.pending.delete(msg.id);
      if (entry.timer) clearTimeout(entry.timer);
      entry.cleanupAbort?.();
      if (msg.error) {
        entry.reject(new Error(msg.error.message || `MCP error ${msg.error.code ?? -1}`));
      } else {
        entry.resolve(msg.result);
      }
    });

    const failAll = (reason: string) => {
      if (this.child !== child) return;
      this.child = undefined;
      if (this.rl === rl) {
        this.rl = undefined;
      }
      rl.close();
      this.initPromise = undefined;
      const stderrSummary = this.stderrTail.length > 0 ? ` (stderr: ${this.stderrTail.join(" | ")})` : "";
      for (const [, p] of this.pending.entries()) {
        if (p.timer) clearTimeout(p.timer);
        p.cleanupAbort?.();
        p.reject(new Error(`${reason}${stderrSummary}`));
      }
      this.pending.clear();
    };

    child.on("error", (err) => failAll(`failed to spawn treedb-repo-mcp: ${err.message}`));
    child.on("exit", (code, sig) => {
      if (!this.closed) {
        failAll(`treedb-repo-mcp exited unexpectedly (code=${code ?? "null"}, signal=${sig ?? "null"})`);
      }
    });
  }

  private async rpcRequest(
    method: string,
    params: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<unknown> {
    if (this.cfg.mode === "http") {
      return this.httpRequest(method, params, signal);
    }
    return this.stdioRequest(method, params, signal);
  }

  private async rpcNotify(
    method: string,
    params: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<void> {
    const payload = JSON.stringify({ jsonrpc: "2.0", method, params });
    if (this.cfg.mode === "http") {
      if (!this.cfg.httpUrl || signal?.aborted) return;
      const headers: Record<string, string> = {
        "Content-Type": "application/json",
        Accept: "application/json, text/event-stream",
      };
      if (this.httpSessionId) headers["Mcp-Session-Id"] = this.httpSessionId;
      const controller = new AbortController();
      const timer = setTimeout(() => controller.abort(), Math.min(this.timeoutMs, 5000));
      const onAbort = () => controller.abort();
      signal?.addEventListener("abort", onAbort, { once: true });
      try {
        await fetch(this.cfg.httpUrl, {
          method: "POST",
          headers,
          body: payload,
          signal: controller.signal,
        });
      } catch {
        // Best-effort notification.
      } finally {
        clearTimeout(timer);
        signal?.removeEventListener("abort", onAbort);
      }
      return;
    }
    if (this.child && !this.child.killed && this.child.stdin.writable) {
      this.child.stdin.write(`${payload}\n`, () => {
        // Best-effort notification.
      });
    }
  }

  private stdioRequest(
    method: string,
    params: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<unknown> {
    if (this.closed) {
      return Promise.reject(new Error("TreeDBClient is closed"));
    }
    if (!this.child || this.child.killed) {
      this.startStdioProcess();
    }
    const child = this.child;
    if (!child || !child.stdin.writable) {
      return Promise.reject(new Error("treedb-repo-mcp stdio process unavailable"));
    }
    if (signal?.aborted) {
      return Promise.reject(new Error("request aborted"));
    }

    const id = this.nextId++;
    const payload = JSON.stringify({ jsonrpc: "2.0", id, method, params });

    return new Promise((resolve, reject) => {
      const entry: PendingRequest = { resolve, reject };
      entry.timer = setTimeout(() => {
        this.pending.delete(id);
        entry.cleanupAbort?.();
        reject(new Error(`treedb-repo-mcp RPC "${method}" timed out after ${this.timeoutMs} ms`));
      }, this.timeoutMs);

      if (signal) {
        const onAbort = () => {
          this.pending.delete(id);
          if (entry.timer) clearTimeout(entry.timer);
          reject(new Error(`treedb-repo-mcp RPC "${method}" aborted`));
        };
        signal.addEventListener("abort", onAbort, { once: true });
        entry.cleanupAbort = () => signal.removeEventListener("abort", onAbort);
      }

      this.pending.set(id, entry);
      child.stdin.write(`${payload}\n`, (err) => {
        if (err) {
          this.pending.delete(id);
          if (entry.timer) clearTimeout(entry.timer);
          entry.cleanupAbort?.();
          reject(err);
        }
      });
    });
  }

  private async httpRequest(
    method: string,
    params: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<unknown> {
    if (!this.cfg.httpUrl) {
      throw new Error("httpUrl is required for HTTP transport");
    }
    const id = this.nextId++;
    const headers: Record<string, string> = {
      "Content-Type": "application/json",
      Accept: "application/json, text/event-stream",
    };
    if (this.httpSessionId) {
      headers["Mcp-Session-Id"] = this.httpSessionId;
    }

    const controller = new AbortController();
    if (signal?.aborted) {
      controller.abort();
    }
    const timer = setTimeout(() => controller.abort(), this.timeoutMs);
    const onAbort = () => controller.abort();
    signal?.addEventListener("abort", onAbort, { once: true });

    try {
      const resp = await fetch(this.cfg.httpUrl, {
        method: "POST",
        headers,
        body: JSON.stringify({ jsonrpc: "2.0", id, method, params }),
        signal: controller.signal,
      });

      const sessionHeader = resp.headers.get("mcp-session-id");
      if (sessionHeader) {
        this.httpSessionId = sessionHeader;
      }

      if (!resp.ok) {
        const errBody = await resp.text().catch(() => "");
        throw new Error(`HTTP ${resp.status} from ${this.cfg.httpUrl}: ${errBody.slice(0, 300)}`);
      }

      const contentType = resp.headers.get("content-type") ?? "";
      const bodyText = await resp.text();
      let decoded: JsonRpcResponse | undefined;

      if (contentType.includes("text/event-stream")) {
        const dataLines: string[] = [];
        const flushEvent = () => {
          if (dataLines.length === 0) return;
          const dataStr = dataLines.join("\n").trim();
          dataLines.length = 0;
          if (!dataStr || dataStr === "[DONE]") return;
          try {
            const candidate = JSON.parse(dataStr) as JsonRpcResponse;
            if (candidate.id === id) {
              decoded = candidate;
            }
          } catch {
            // ignore non-JSON SSE events
          }
        };
        for (const line of bodyText.split(/\r?\n/)) {
          if (line.trim() === "") {
            flushEvent();
          } else if (line.startsWith("data:")) {
            dataLines.push(line.slice(5).replace(/^ /, ""));
          }
        }
        flushEvent();
      } else {
        decoded = JSON.parse(bodyText) as JsonRpcResponse;
      }

      if (!decoded) {
        throw new Error(`empty JSON-RPC response from ${this.cfg.httpUrl}`);
      }
      if (decoded.error) {
        throw new Error(decoded.error.message || `MCP error ${decoded.error.code ?? -1}`);
      }
      return decoded.result;
    } finally {
      clearTimeout(timer);
      signal?.removeEventListener("abort", onAbort);
    }
  }
}
