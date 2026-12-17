import { spawn, type ChildProcessWithoutNullStreams } from "node:child_process";
import { accessSync, constants as fsConstants, existsSync, statSync } from "node:fs";
import { homedir } from "node:os";
import { join, resolve } from "node:path";
import { createInterface, type Interface as ReadlineInterface } from "node:readline";

import { INSTRUMENTATION_NAME, INSTRUMENTATION_VERSION } from "./telemetry.js";

export interface TransportConfig {
  mode: "http" | "stdio";
  httpUrl?: string;
  headers?: Record<string, string>;
  binaryPath?: string;
  configPath?: string;
  repoDir?: string;
  extraArgs?: string[];
  env?: Record<string, string>;
  cwd?: string;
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
  "Install treedb-repo-mcp via:\n  curl -fsSL https://treedb.ai/install.sh | sh";

/**
 * Expands a leading `~/` to the user's home directory.
 */
export function expandHomePath(p: string): string {
  if (p === "~") return homedir();
  if (p.startsWith("~/")) return join(homedir(), p.slice(2));
  return p;
}

export interface EnvTemplateResolution {
  resolved: string;
  unresolved: string[];
}

/**
 * Resolves Pi-compatible environment-variable templates in a single left-to-right pass:
 * - `$$` -> literal `$` (escaped, never interpolated)
 * - `${VAR}` and `$VAR` (`[A-Za-z_][A-Za-z0-9_]*`) -> lookup in `env`
 * - Missing variables (`env[name] === undefined`) are recorded in `unresolved` rather
 *   than silently substituted with `""`.
 */
export function resolveEnvTemplate(
  value: string,
  env: NodeJS.ProcessEnv = process.env,
): EnvTemplateResolution {
  const unresolved: string[] = [];
  const seenUnresolved = new Set<string>();
  const resolved = value.replace(
    /\$\$|\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)/g,
    (match, bracedName?: string, bareName?: string) => {
      if (match === "$$") return "$";
      const name = bracedName ?? bareName;
      if (!name) return match;
      const replacement = env[name];
      if (replacement === undefined) {
        if (!seenUnresolved.has(name)) {
          seenUnresolved.add(name);
          unresolved.push(name);
        }
        return match;
      }
      return replacement;
    },
  );
  return { resolved, unresolved };
}

/**
 * Interpolates Pi-compatible `$VAR` / `${VAR}` / `$$` templates using the provided env map.
 */
export function interpolateEnvString(
  value: string,
  env: NodeJS.ProcessEnv = process.env,
): string {
  return resolveEnvTemplate(value, env).resolved;
}

const PUBLIC_NON_SECRET_HEADERS = new Set([
  "accept",
  "accept-encoding",
  "accept-language",
  "cache-control",
  "content-type",
  "last-event-id",
  "mcp-session-id",
  "user-agent",
]);

export function isLoopbackHost(hostname: string): boolean {
  const h = hostname.trim().toLowerCase().replace(/^\[|\]$/g, "");
  return h === "localhost" || h === "127.0.0.1" || h === "::1";
}

/**
 * Returns true if `headers` contains any non-empty header outside the small
 * public non-secret allowlist (`accept`, `accept-encoding`, `accept-language`,
 * `cache-control`, `content-type`, `last-event-id`, `mcp-session-id`, `user-agent`).
 */
export function hasCredentialHeaders(headers?: Record<string, string>): boolean {
  if (!headers) return false;
  for (const [k, v] of Object.entries(headers)) {
    if (typeof v !== "string" || v.trim() === "") continue;
    if (!PUBLIC_NON_SECRET_HEADERS.has(k.trim().toLowerCase())) return true;
  }
  return false;
}

/**
 * Returns true if the request carries credentials or any non-public custom
 * operator header (URL userinfo, implicit API key, or non-allowlisted header).
 */
export function hasRequestCredentials(
  urlStr: string,
  headers?: Record<string, string>,
  hasImplicitCredential = false,
): boolean {
  if (hasImplicitCredential || hasCredentialHeaders(headers)) return true;
  try {
    const parsed = new URL(urlStr.trim());
    return Boolean(parsed.username || parsed.password);
  } catch {
    return false;
  }
}

/**
 * Rejects sending credentials or custom operator headers (any non-allowlisted
 * header, API keys, or URL userinfo) over remote plaintext `http:` URLs (CWE-319),
 * while allowing loopback `http:` (`localhost`, `127.0.0.1`, `::1`), `https:`,
 * and uncredentialed LAN `http:` (no custom headers).
 */
export function validateCredentialTransportSecurity(
  urlStr: string,
  headers?: Record<string, string>,
  hasImplicitCredential = false,
): string | undefined {
  let parsed: URL;
  try {
    parsed = new URL(urlStr.trim());
  } catch {
    return undefined;
  }
  if (parsed.protocol !== "http:") return undefined;
  if (isLoopbackHost(parsed.hostname)) return undefined;
  if (hasRequestCredentials(urlStr, headers, hasImplicitCredential)) {
    return (
      `Refusing to send credentials or custom headers over plaintext remote HTTP (${parsed.origin}); ` +
      `use https:// or a loopback URL (localhost/127.0.0.1/::1).`
    );
  }
  return undefined;
}

/**
 * Derives the TreeDB HTTP server base URL (for `/api/messages/stream` etc.) by
 * stripping any trailing `/mcp` path segment and trailing slash from an HTTP MCP URL.
 */
export function deriveHttpBaseUrl(mcpUrl?: string): string | undefined {
  const trimmed = mcpUrl?.trim();
  if (!trimmed) return undefined;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
      return undefined;
    }
    const cleanPath = parsed.pathname.replace(/\/+$/, "").replace(/\/mcp$/i, "");
    return `${parsed.origin}${cleanPath}`;
  } catch {
    return undefined;
  }
}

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

export function resolveBinaryPath(
  explicit?: string,
  cwd?: string,
  env?: NodeJS.ProcessEnv,
): string | undefined {
  const baseCwd = cwd?.trim() ? expandHomePath(cwd.trim()) : process.cwd();
  const mergedEnv: NodeJS.ProcessEnv = env ? { ...process.env, ...env } : process.env;
  const pathEnv = mergedEnv.PATH ?? mergedEnv.Path ?? "";
  const pathSep = process.platform === "win32" ? ";" : ":";

  const lookupInPath = (basenameCmd: string): string | undefined => {
    if (!pathEnv) return undefined;
    for (const dir of pathEnv.split(pathSep)) {
      if (dir === "") {
        // On POSIX, empty PATH components (e.g. ":/usr/bin" or "a::b") resolve to cwd,
        // matching execvp / Node spawn semantics.
        if (process.platform === "win32") continue;
        const candidate = join(resolve(baseCwd, "."), basenameCmd);
        if (isExecutable(candidate)) return candidate;
        continue;
      }
      const resolvedDir = resolve(baseCwd, expandHomePath(dir));
      const candidate = join(resolvedDir, basenameCmd);
      if (isExecutable(candidate)) return candidate;
    }
    return undefined;
  };

  // When an explicit command is supplied (including "treedb-repo-mcp" from mcp.json),
  // resolve it directly against cwd (if path-containing) or mergedEnv.PATH (if bare basename)
  // and never divert to TREEDB_MCP_BIN.
  const trimmedExplicit = explicit?.trim();
  if (trimmedExplicit) {
    const expanded = expandHomePath(trimmedExplicit);
    if (expanded.includes("/") || expanded.includes("\\")) {
      const resolved = resolve(baseCwd, expanded);
      return isExecutable(resolved) ? resolved : undefined;
    }
    return lookupInPath(expanded);
  }

  // No explicit command supplied: consult TREEDB_MCP_BIN first, falling through
  // to PATH and ~/.local/bin if TREEDB_MCP_BIN is unset or unusable.
  const envBinRaw = mergedEnv.TREEDB_MCP_BIN?.trim();
  if (envBinRaw) {
    const envBin = expandHomePath(envBinRaw);
    if (envBin.includes("/") || envBin.includes("\\")) {
      const resolved = resolve(baseCwd, envBin);
      if (isExecutable(resolved)) return resolved;
    } else {
      const foundEnvBin = lookupInPath(envBin);
      if (foundEnvBin) return foundEnvBin;
    }
  }

  const foundOnPath = lookupInPath("treedb-repo-mcp");
  if (foundOnPath) return foundOnPath;

  const localFallback = join(homedir(), ".local", "bin", "treedb-repo-mcp");
  if (isExecutable(localFallback)) return localFallback;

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
        clientInfo: { name: INSTRUMENTATION_NAME, version: INSTRUMENTATION_VERSION },
      },
      signal,
    );
    await this.rpcNotify("notifications/initialized", {}, signal);
  }

  private startStdioProcess(): void {
    if (this.child) return;
    const effectiveCwd = this.cfg.cwd ? expandHomePath(this.cfg.cwd) : undefined;
    const bin = resolveBinaryPath(this.cfg.binaryPath, effectiveCwd, this.cfg.env);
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
      cwd: effectiveCwd,
      env: this.cfg.env ? { ...process.env, ...this.cfg.env } : process.env,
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
        ...(this.cfg.headers ?? {}),
        "Content-Type": "application/json",
        Accept: "application/json, text/event-stream",
      };
      if (validateCredentialTransportSecurity(this.cfg.httpUrl, headers)) {
        return;
      }
      const hasCreds = hasRequestCredentials(this.cfg.httpUrl, this.cfg.headers);
      if (this.httpSessionId) headers["Mcp-Session-Id"] = this.httpSessionId;
      const controller = new AbortController();
      const timer = setTimeout(() => controller.abort(), Math.min(this.timeoutMs, 5000));
      const onAbort = () => controller.abort();
      signal?.addEventListener("abort", onAbort, { once: true });
      try {
        const resp = await fetch(this.cfg.httpUrl, {
          method: "POST",
          headers,
          body: payload,
          redirect: hasCreds ? "manual" : "follow",
          signal: controller.signal,
        });
        await resp.body?.cancel().catch(() => {});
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
      ...(this.cfg.headers ?? {}),
      "Content-Type": "application/json",
      Accept: "application/json, text/event-stream",
    };
    const secErr = validateCredentialTransportSecurity(this.cfg.httpUrl, headers);
    if (secErr) {
      throw new Error(secErr);
    }
    const hasCreds = hasRequestCredentials(this.cfg.httpUrl, this.cfg.headers);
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
        redirect: hasCreds ? "manual" : "follow",
        signal: controller.signal,
      });

      if (hasCreds && resp.status >= 300 && resp.status < 400) {
        await resp.body?.cancel().catch(() => {});
        throw new Error(
          `Refusing to follow HTTP ${resp.status} redirect for credentialed request to ${this.cfg.httpUrl}`,
        );
      }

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
