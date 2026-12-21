import { createHash } from "node:crypto";
import { realpathSync } from "node:fs";
import { hostname } from "node:os";
import { basename, resolve } from "node:path";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import {
  countStaleMemories,
  deriveHttpBaseUrl,
  expandHomePath,
  extractSnapshotMeta,
  resolveBinaryPath,
  resolveTransportConfig,
  TreeDBClient,
  type SnapshotMeta,
  type TransportConfig,
} from "./client.js";
import { parseGitHubSlug, resolveGitContext, type GitWorkspaceContext } from "./git.js";
import {
  DEFAULT_TREEDB_DESCRIPTION,
  DEFAULT_TREEDB_EXPOSURE,
  DEFAULT_TREEDB_TOOL_EXPOSURE,
  defaultUserMcpJsonPath,
  discoverMcpConfig,
  TREEDB_SERVER_NAME,
  type DiscoveredMcpConfig,
} from "./mcp-config.js";
import { FirstTurnMemoryCache, formatMemoryBlock, formatMemoryPackBlock } from "./memory-hook.js";
import {
  captureExplicitEvidenceRequest,
  isOversizedLineError,
  MAX_SOURCE_PAGE_BYTES,
  OVERSIZED_LINE_ESCAPE_NOTICE,
  ReviewCoverage,
  type ExplicitEvidenceRequest,
  type ReviewEvidenceRead,
  type ReviewRead,
} from "./review-coverage.js";
import { extractReviewTarget, pregatherReviewDossier } from "./review-pregather.js";
import {
  classifyPushDelivery,
  formatPushMessage,
  MAX_SSE_FRAME_BYTES,
  MAX_SSE_LINE_BYTES,
  TreeDBPushBridge,
  type AgentMessageRecord,
  type PushBridgeStatus,
  type PushIncompleteRecoveryInfo,
} from "./push-bridge.js";
import {
  estimateTokens,
  INSTRUMENTATION_NAME,
  INSTRUMENTATION_VERSION,
  SessionTelemetry,
} from "./telemetry.js";

export interface PiTreeDBOptions {
  client?: TreeDBClient;
  gitResolver?: (cwd: string) => Promise<GitWorkspaceContext | undefined>;
  telemetry?: SessionTelemetry;
  autoPinRef?: boolean;
  autoMemoryRecall?: boolean;
  enablePush?: boolean;
  maxMemoryChars?: number;
  maxMemoryItems?: number;
  userMcpJsonPath?: string;
  projectMcpJsonPath?: string;
  pushInitialBackoffMs?: number;
  pushMaxBackoffMs?: number;
  /**
   * Explicit runner confirmation that the connected TreeDB server supports
   * `get_file_context` `max_bytes` bounded source pages when tool schema
   * introspection via `pi.getAllTools()` is unavailable.
   */
  supportsBoundedSourceReads?: boolean;
  /**
   * Optional runner override for whether the connected TreeDB server supports
   * `review_context(view="evidence")` when tool schema introspection via
   * `pi.getAllTools()` is unavailable.
   */
  supportsEvidenceView?: boolean;
}

interface MountedRepoEntry {
  name?: string;
  repo_dir?: string;
  github_repo?: string;
}

interface WorkspaceTargetInfo {
  matchedRepoName?: string;
  multiRepo: boolean;
  workspaceMatched: boolean;
}

interface PendingToolCall {
  piToolName: string;
  mcpToolName: string;
  startedPerfMs: number;
  startEpochMs: number;
  autoPinnedRef: boolean;
  codemodeNested: boolean;
  reviewRead?: ReviewRead;
  reviewEvidence?: ReviewEvidenceRead;
  boundedRangeActive?: boolean;
}

const MCP_TOOL_PREFIX = `mcp__${TREEDB_SERVER_NAME}__`;

const COMMIT_AWARE_TOOLS = new Set([
  "search",
  "search_code",
  "find_symbol",
  "phrase_search",
  "code_graph",
  "get_file_context",
  "memory_recall",
  "memory_pack",
  "review_context",
  "batch_query",
]);

const AUTO_REPO_TOOLS = new Set([
  ...COMMIT_AWARE_TOOLS,
  "search_github",
  "list_github_open",
  "get_github_thread",
  "doc_graph",
  "query_facts",
  "memory_retain",
  "memory_link",
  "memory_graph",
  "memory_handoff",
  "memory_consolidate",
  "memory_invalidate",
  "register_turn",
  "agent_lease",
  "compute_lease",
  "status",
]);

function canonicalizePath(p: string | undefined): string {
  if (!p) return "";
  try {
    return realpathSync(p);
  } catch {
    return p;
  }
}

const STDIO_BOOL_FLAGS = new Set([
  "readonly",
  "read-only",
  "no-autostart",
  "code-only",
  "no-github",
  "no-watch",
  "watch",
  "no-daemon",
  "encrypt-at-rest",
  "traces-engine-rls",
  "index-pdfs",
  "index-rich-docs",
  "embed-managed",
  "embed-normalize",
  "embed-send-dims",
  "enable-es-compat",
  "enable-es-write",
  "otlp-http",
  "skip-initial-sync",
  "http-best-effort",
  "disable-traces-db",
  "verbose",
  "debug",
  "quiet",
  "help",
  "h",
  "version",
]);

function scanStdioMcpFlags(
  extraArgs: readonly string[],
  baseCwd: string,
): { hasConfig: boolean; lastRepoDir?: string } {
  let hasConfig = false;
  let lastRepoDir: string | undefined;
  const startIdx = extraArgs[0] === "mcp" ? 1 : 0;
  for (let i = startIdx; i < extraArgs.length; i += 1) {
    const arg = extraArgs[i]!;
    // Match Go flag.FlagSet semantics: stop parsing at `--` or the first non-flag positional.
    if (arg === "--" || !arg.startsWith("-") || arg === "-") {
      break;
    }
    const stripped = arg.startsWith("--") ? arg.slice(2) : arg.slice(1);
    const eqIdx = stripped.indexOf("=");
    if (eqIdx !== -1) {
      const name = stripped.slice(0, eqIdx);
      const val = stripped.slice(eqIdx + 1);
      if (name === "config") {
        hasConfig = true;
      } else if ((name === "repo" || name === "dir") && val) {
        lastRepoDir = resolve(baseCwd, expandHomePath(val));
      }
      continue;
    }
    const name = stripped;
    if (name === "config") {
      hasConfig = true;
      if (i + 1 < extraArgs.length) i += 1;
      continue;
    }
    if (name === "repo" || name === "dir") {
      const next = extraArgs[i + 1];
      if (next !== undefined) {
        lastRepoDir = resolve(baseCwd, expandHomePath(next));
        i += 1;
      }
      continue;
    }
    // Consume the value of any other value-taking flag so it isn't misread as a positional.
    if (!STDIO_BOOL_FLAGS.has(name) && i + 1 < extraArgs.length) {
      i += 1;
    }
  }
  return { hasConfig, lastRepoDir };
}

function isStdioMultiRepoConfig(cfg: TransportConfig | undefined): boolean {
  if (!cfg) return false;
  if (cfg.configPath) return true;
  if (!Array.isArray(cfg.extraArgs)) return false;
  const baseCwd = cfg.cwd ? expandHomePath(cfg.cwd) : process.cwd();
  return scanStdioMcpFlags(cfg.extraArgs, baseCwd).hasConfig;
}

function extractStdioRepoDir(cfg: TransportConfig | undefined): string | undefined {
  if (!cfg || cfg.mode !== "stdio" || isStdioMultiRepoConfig(cfg)) return undefined;
  if (cfg.repoDir) {
    return resolve(cfg.cwd || process.cwd(), expandHomePath(cfg.repoDir));
  }
  if (!Array.isArray(cfg.extraArgs)) return undefined;
  const baseCwd = cfg.cwd ? expandHomePath(cfg.cwd) : process.cwd();
  return scanStdioMcpFlags(cfg.extraArgs, baseCwd).lastRepoDir;
}

function fallbackStdioTargetInfo(
  cfg: TransportConfig | undefined,
  git?: GitWorkspaceContext,
): WorkspaceTargetInfo {
  if (!cfg || cfg.mode !== "stdio" || !git?.repoRoot) {
    return { multiRepo: false, workspaceMatched: false };
  }
  if (isStdioMultiRepoConfig(cfg)) {
    return {
      multiRepo: true,
      workspaceMatched: false,
    };
  }
  const configuredRepoDir = extractStdioRepoDir(cfg);
  const workspaceMatched =
    Boolean(configuredRepoDir) &&
    canonicalizePath(configuredRepoDir) === canonicalizePath(git.repoRoot);
  return {
    matchedRepoName: workspaceMatched ? git.repoSlug : undefined,
    multiRepo: false,
    workspaceMatched,
  };
}

function normalizeSymbolLang(lang: string | undefined): string | undefined {
  if (!lang) return undefined;
  const lower = lang.trim().toLowerCase();
  if (lower === "ts") return "typescript";
  if (lower === "js") return "javascript";
  return lower || undefined;
}

function isGlobalMemoryNamespace(
  mcpToolName: string,
  callArgs: Record<string, unknown>,
): boolean {
  return (
    mcpToolName.startsWith("memory_") &&
    typeof callArgs.namespace === "string" &&
    callArgs.namespace.trim().toLowerCase() === "global"
  );
}

function allowsAutoRefForCall(mcpToolName: string, callArgs: Record<string, unknown>): boolean {
  if (isGlobalMemoryNamespace(mcpToolName, callArgs)) {
    return false;
  }
  if (mcpToolName === "search") {
    if (Array.isArray(callArgs.sources) && callArgs.sources.length > 0) {
      return callArgs.sources.some((s) => {
        const v = String(s).trim().toLowerCase();
        return v === "repo" || v === "code";
      });
    }
    return true;
  }
  if (mcpToolName === "phrase_search") {
    if (typeof callArgs.collection === "string" && callArgs.collection.trim() !== "") {
      return callArgs.collection.trim().toLowerCase() === "repo";
    }
    return true;
  }
  return true;
}

function isTargetingWorkspaceRepo(
  callArgs: Record<string, unknown>,
  targetInfo: WorkspaceTargetInfo,
): boolean {
  if (!targetInfo.workspaceMatched) return false;

  // Match server selector precedence: evaluate `repo` before `repos`.
  const explicitRepo = typeof callArgs.repo === "string" ? callArgs.repo.trim() : "";
  if (explicitRepo !== "") {
    if (!targetInfo.matchedRepoName) return false;
    return explicitRepo.toLowerCase() === targetInfo.matchedRepoName.toLowerCase();
  }

  const explicitRepos = Array.isArray(callArgs.repos)
    ? callArgs.repos.map((r) => String(r).trim()).filter(Boolean)
    : [];
  if (explicitRepos.length > 0) {
    if (explicitRepos.length !== 1 || !targetInfo.matchedRepoName) return false;
    return explicitRepos[0]!.toLowerCase() === targetInfo.matchedRepoName.toLowerCase();
  }

  // No explicit repo/repos selector: only targets workspace if single-repo mode.
  return !targetInfo.multiRepo;
}

function envFlagDisabled(envKey: string): boolean {
  const v = process.env[envKey]?.trim().toLowerCase();
  return v === "0" || v === "false" || v === "no" || v === "off";
}

function hasNonEmptyString(value: unknown): boolean {
  return typeof value === "string" && value.trim().length > 0;
}

function hasNonEmptyArray(value: unknown): boolean {
  return Array.isArray(value) && value.length > 0;
}

function detectBoundedSourceReadSupport(
  pi: ExtensionAPI,
  override?: boolean,
): boolean {
  if (override === false) return false;
  if (typeof pi.getAllTools === "function") {
    try {
      const tools = pi.getAllTools();
      if (Array.isArray(tools)) {
        const tool = tools.find((t) => t?.name === `${MCP_TOOL_PREFIX}get_file_context`);
        if (tool && tool.parameters && typeof tool.parameters === "object" && !Array.isArray(tool.parameters)) {
          const props = (tool.parameters as Record<string, unknown>).properties;
          if (props && typeof props === "object" && !Array.isArray(props)) {
            const maxBytesProp = (props as Record<string, unknown>).max_bytes;
            return Boolean(maxBytesProp && typeof maxBytesProp === "object" && !Array.isArray(maxBytesProp));
          }
        }
      }
    } catch {
      // Fall through to explicit runner confirmation.
    }
  }
  return override === true;
}

function detectEvidenceViewSupport(
  pi: ExtensionAPI,
  override?: boolean,
): boolean {
  if (override === false) return false;
  if (typeof pi.getAllTools === "function") {
    try {
      const tools = pi.getAllTools();
      if (Array.isArray(tools)) {
        const tool = tools.find((t) => t?.name === `${MCP_TOOL_PREFIX}review_context`);
        if (tool && tool.parameters && typeof tool.parameters === "object" && !Array.isArray(tool.parameters)) {
          const props = (tool.parameters as Record<string, unknown>).properties;
          if (props && typeof props === "object" && !Array.isArray(props)) {
            const viewProp = (props as Record<string, unknown>).view;
            if (viewProp && typeof viewProp === "object" && !Array.isArray(viewProp)) {
              const enumVals = (viewProp as Record<string, unknown>).enum;
              return Array.isArray(enumVals) && enumVals.includes("evidence");
            }
          }
          return false;
        }
      }
    } catch {
      // Fall through to explicit runner confirmation.
    }
  }
  return override !== undefined ? override : true;
}

/**
 * Derives a deterministic, URL-safe default TreeDB agent_id (`pi-<repo>-<sid8>`)
 * from the persistent Pi session UUID and workspace repo name.
 */
export function deriveDefaultAgentId(
  sessionId: string,
  repoSlug?: string,
  fallbackPath?: string,
): string {
  const rawRepo =
    repoSlug?.split("/").filter(Boolean).pop() ||
    (fallbackPath ? basename(fallbackPath) : "") ||
    "workspace";
  const cleanRepo =
    rawRepo
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "-")
      .replace(/^-+|-+$/g, "")
      .slice(0, 24) || "ws";
  // Derive the 8-char suffix via SHA-256 of the full session ID rather than taking its
  // leading prefix so concurrent UUIDv7 sessions (which share a 65.5s timestamp prefix)
  // always receive distinct deterministic agent IDs.
  const trimmedSession = sessionId.trim();
  const sid8 = trimmedSession
    ? createHash("sha256").update(trimmedSession).digest("hex").slice(0, 8)
    : String(process.pid);
  return `pi-${cleanRepo}-${sid8}`;
}

function resolveSessionId(ctx?: Partial<ExtensionContext>): string {
  try {
    const sid = ctx?.sessionManager?.getSessionId?.();
    if (typeof sid === "string" && sid.trim()) {
      return sid.trim();
    }
  } catch {
    // Fallback below if sessionManager is absent in a mock harness.
  }
  return `pi-${process.pid}`;
}

function formatModelLabel(ctx?: Partial<ExtensionContext>): string | undefined {
  const model = ctx?.model as { provider?: string; id?: string } | undefined;
  if (!model?.id) return undefined;
  return model.provider ? `${model.provider}/${model.id}` : model.id;
}

function extractTextFromContent(content: unknown): string {
  if (!Array.isArray(content)) return "";
  const parts: string[] = [];
  for (const item of content) {
    if (
      item &&
      typeof item === "object" &&
      (item as Record<string, unknown>).type === "text" &&
      typeof (item as Record<string, unknown>).text === "string"
    ) {
      parts.push((item as Record<string, unknown>).text as string);
    }
  }
  return parts.join("\n");
}

function tryParseObject(text: string): Record<string, unknown> | undefined {
  const trimmed = text.trim();
  if (!trimmed.startsWith("{")) return undefined;
  try {
    const parsed = JSON.parse(trimmed) as unknown;
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>;
    }
  } catch {
    // Non-JSON text output.
  }
  return undefined;
}

function emitOutput(
  ctx: Pick<ExtensionContext, "hasUI" | "ui">,
  text: string,
  level: "info" | "warning" | "error" = "info",
): void {
  if (ctx.hasUI) {
    ctx.ui.notify(text, level);
  } else if (level === "error") {
    process.stderr.write(`${text}\n`);
  } else {
    process.stdout.write(`${text}\n`);
  }
}

function formatInboxReport(parsed?: Record<string, unknown>, rawText?: string): string {
  if (!parsed) return rawText || "No messages.";
  const messages = Array.isArray(parsed.messages)
    ? (parsed.messages as AgentMessageRecord[])
    : [];
  if (messages.length === 0) {
    return "TreeDB Inbox: no unread messages.";
  }
  const lines = [`TreeDB Inbox (${messages.length} message${messages.length === 1 ? "" : "s"}):`];
  for (const m of messages) {
    const prio = (m.priority || "normal").toUpperCase();
    const subj = m.subject ? ` "${m.subject}"` : "";
    const repo = m.repo ? ` [${m.repo}]` : "";
    const preview = (m.body ?? "").replace(/\s+/g, " ").trim().slice(0, 140);
    lines.push(`- [${prio}] ${m.from_agent_id || "?"}${subj}${repo} (${m.id}): ${preview}`);
  }
  return lines.join("\n");
}

function escapeXmlAttr(value: string): string {
  return value
    .replace(/&/g, "&amp;")
    .replace(/"/g, "&quot;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;");
}

function formatSessionIdentityTag(agentId: string, sessionId: string): string {
  return `<treedb_session agent_id="${escapeXmlAttr(agentId)}" session_id="${escapeXmlAttr(sessionId)}" note="Pass agent_id and session_id explicitly on direct mcp__treedb__register_turn calls." />`;
}

function appendSystemContext(
  basePrompt: string,
  sessionTag?: string,
  memoryBlock?: string,
  reviewDossier?: string,
): { systemPrompt: string } | undefined {
  const parts: string[] = [];
  if (sessionTag) parts.push(sessionTag);
  if (memoryBlock) parts.push(memoryBlock);
  if (reviewDossier) parts.push(reviewDossier);
  if (parts.length === 0) return undefined;
  return { systemPrompt: `${basePrompt}\n\n${parts.join("\n")}` };
}

function formatPeersReport(parsed?: Record<string, unknown>, rawText?: string): string {
  if (!parsed) return rawText || "No peer activity.";
  const agents = Array.isArray(parsed.active_agents)
    ? (parsed.active_agents as Array<Record<string, unknown>>)
    : Array.isArray(parsed.agents)
      ? (parsed.agents as Array<Record<string, unknown>>)
      : [];
  const activeLeases = Array.isArray(parsed.active_leases)
    ? (parsed.active_leases as Array<Record<string, unknown>>)
    : [];
  const lines: string[] = [
    `TreeDB Peers (${agents.length} agent${agents.length === 1 ? "" : "s"}, ${activeLeases.length} active lease${activeLeases.length === 1 ? "" : "s"}):`,
  ];
  if (agents.length === 0) {
    lines.push("  (no active peer agents)");
  } else {
    for (const a of agents) {
      const id = String(a.agent_id ?? "unknown");
      const status = String(a.status ?? a.state ?? "online");
      const repo = a.repo ? ` repo=${String(a.repo)}` : "";
      const branch = a.branch ? ` branch=${String(a.branch)}` : "";
      const client = a.client ? ` client=${String(a.client)}` : "";
      const work = a.current_work || a.summary ? ` — ${String(a.current_work || a.summary).slice(0, 100)}` : "";
      lines.push(`- ${id} [${status}]${client}${repo}${branch}${work}`);
    }
  }
  if (activeLeases.length > 0) {
    lines.push("Active Leases:");
    for (const l of activeLeases) {
      const holder = String(l.holder_agent_id ?? l.agent_id ?? "?");
      lines.push(
        `- ${String(l.resource ?? l.lease_id ?? "lease")} by ${holder} (${String(l.repo ?? "*")})`,
      );
    }
  }
  return lines.join("\n");
}

/**
 * Factory for the `@snissn/pi-treedb` Pi 1.9.0 native-MCP + live SSE
 * coordination companion extension.
 */
export function createPiTreeDBExtension(opts: PiTreeDBOptions = {}) {
  return function piTreedb(pi: ExtensionAPI): void {
    const telemetry = opts.telemetry ?? new SessionTelemetry();
    const memoryCache = new FirstTurnMemoryCache();
    const reviewReuseEnabled = process.env.TREEDB_REVIEW_REUSE === "1";
    const reviewBoundRangesEnabled =
      reviewReuseEnabled && process.env.TREEDB_REVIEW_BOUND_RANGES === "1";
    const reviewPregatherEnabled =
      process.env.TREEDB_REVIEW_PREGATHER === "1" ||
      (reviewReuseEnabled && process.env.TREEDB_REVIEW_PREGATHER !== "0");
    const reviewCoverage = reviewReuseEnabled ? new ReviewCoverage() : undefined;
    let cachedReviewDossier: string | undefined;
    let cachedReviewTargetKey: string | undefined;
    const gitResolver = opts.gitResolver ?? resolveGitContext;
    const piHost = hostname();

    let managedClient: TreeDBClient | undefined = opts.client;
    let resolvedConfigKey: string | undefined;
    let discoveredMcp: DiscoveredMcpConfig | undefined;
    let selfRegistered = false;
    let warnedMismatchKey: string | undefined;
    let warnedAuthKey: string | undefined;
    let warnedProjectRejectKey: string | undefined;
    let warnedIncompleteRecoveryCursor: string | undefined;

    let mountedReposGeneration = 0;
    let mountedReposLoaded = false;
    let mountedRepos: MountedRepoEntry[] = [];
    let mountedReposInFlight: Promise<void> | undefined;
    let presenceQueue: Promise<void> = Promise.resolve();

    const resetMountedReposCache = (): void => {
      mountedReposGeneration += 1;
      mountedReposLoaded = false;
      mountedRepos = [];
      mountedReposInFlight = undefined;
    };

    let activeSessionId = `pi-${process.pid}`;
    let activeAgentId = process.env.TREEDB_AGENT_ID?.trim() || `pi-workspace-${process.pid}`;
    let cachedSessionTag: string | undefined;
    let identitySessionId: string | undefined;
    let identityCwd: string | undefined;
    let identityGitSlug: string | undefined;
    let identityGitRoot: string | undefined;
    let lastPresenceClient: TreeDBClient | undefined;
    let lastPresenceRepo: string | undefined;
    let lastPresenceBranch: string | undefined;
    let lastPresenceWorkspaceMatches = false;
    let lastPresenceModel: string | undefined;
    let lastUiContext: ExtensionContext | undefined;

    let pushBridge: TreeDBPushBridge | undefined;
    const pendingToolCalls = new Map<string, PendingToolCall>();

    // Register CLI flags
    pi.registerFlag("treedb-url", {
      description: "Streamable HTTP URL for treedb-repo-mcp (e.g. http://127.0.0.1:7337/mcp)",
      type: "string",
    });
    pi.registerFlag("treedb-config", {
      description: "Path to multi-repo repos.toml registry for treedb-repo-mcp",
      type: "string",
    });
    pi.registerFlag("treedb-bin", {
      description: "Path to treedb-repo-mcp binary",
      type: "string",
    });
    pi.registerFlag("treedb-no-auto-ref", {
      description: "Disable automatic git HEAD commit pinning on TreeDB search calls",
      type: "boolean",
      default: false,
    });
    pi.registerFlag("treedb-no-auto-memory", {
      description: "Disable automatic first-turn TreeDB memory_pack recall in before_agent_start",
      type: "boolean",
      default: false,
    });
    pi.registerFlag("treedb-no-push", {
      description: "Disable live zero-token SSE push coordination bridge",
      type: "boolean",
      default: false,
    });

    const isAutoPinRef = (): boolean => {
      if (opts.autoPinRef !== undefined) return opts.autoPinRef;
      if (pi.getFlag("treedb-no-auto-ref") === true) return false;
      return !envFlagDisabled("TREEDB_PI_AUTO_PIN_REF");
    };

    const isAutoMemoryRecall = (): boolean => {
      if (opts.autoMemoryRecall !== undefined) return opts.autoMemoryRecall;
      if (pi.getFlag("treedb-no-auto-memory") === true) return false;
      return !envFlagDisabled("TREEDB_PI_AUTO_MEMORY");
    };

    const isPushEnabled = (): boolean => {
      if (opts.enablePush !== undefined) return opts.enablePush;
      if (pi.getFlag("treedb-no-push") === true) return false;
      return !envFlagDisabled("TREEDB_PI_PUSH");
    };

    const isAutoPresence = (): boolean => !envFlagDisabled("TREEDB_PI_AUTO_PRESENCE");

    const refreshIdentity = (ctx?: Partial<ExtensionContext>, git?: GitWorkspaceContext): void => {
      const nextSessionId = resolveSessionId(ctx);
      const nextCwd = ctx?.cwd;
      const sameScope =
        identitySessionId === nextSessionId &&
        (!nextCwd || !identityCwd || identityCwd === nextCwd);
      if (!sameScope) {
        identityGitSlug = undefined;
        identityGitRoot = undefined;
      }
      identitySessionId = nextSessionId;
      if (nextCwd) {
        identityCwd = nextCwd;
      }
      if (git) {
        identityGitSlug = git.repoSlug;
        identityGitRoot = git.repoRoot;
      }

      activeSessionId = nextSessionId;
      const envAgent = process.env.TREEDB_AGENT_ID?.trim();
      const effectiveSlug = git?.repoSlug ?? identityGitSlug;
      const effectiveRoot = git?.repoRoot ?? identityGitRoot ?? nextCwd;
      activeAgentId = envAgent || deriveDefaultAgentId(activeSessionId, effectiveSlug, effectiveRoot);
      const modelLabel = formatModelLabel(ctx);
      if (modelLabel) {
        lastPresenceModel = modelLabel;
      }
    };

    const resolveDiscovery = (
      ctx: Partial<ExtensionContext>,
      git?: GitWorkspaceContext,
    ): DiscoveredMcpConfig => {
      const flagUrl = pi.getFlag("treedb-url");
      const flagConfig = pi.getFlag("treedb-config");
      const flagBin = pi.getFlag("treedb-bin");
      const trusted = Boolean(ctx.isProjectTrusted?.());
      const registeredServers = pi.getMcpServers?.();

      const discovered = discoverMcpConfig({
        cwd: ctx.cwd || process.cwd(),
        repoRoot: git?.repoRoot,
        isProjectTrusted: trusted,
        flagUrl: typeof flagUrl === "string" ? flagUrl : undefined,
        flagConfig: typeof flagConfig === "string" ? flagConfig : undefined,
        flagBin: typeof flagBin === "string" ? flagBin : undefined,
        userMcpJsonPath: opts.userMcpJsonPath,
        projectMcpJsonPath: opts.projectMcpJsonPath,
        registeredServers,
        selfRegistered,
      });
      discoveredMcp = discovered;
      return discovered;
    };

    /**
     * Returns a single shared, lazily initialized `TreeDBClient` strictly for
     * extension background operations (first-turn `memory_pack`, presence heartbeats,
     * slash commands, and `list_repos`).
     *
     * Supports both HTTP and local stdio (`treedb-repo-mcp mcp` multiplexes cleanly
     * over the shared local daemon socket), while staying disabled whenever `mcp.json`
     * uses Pi-managed HTTP authentication (`!command` headers or OAuth/provider auth)
     * so unauthenticated requests are never sent.
     */
    const getBackgroundClient = (
      ctx: Partial<ExtensionContext>,
      git?: GitWorkspaceContext,
    ): TreeDBClient | undefined => {
      if (opts.client) return opts.client;
      const discovered = discoveredMcp ?? resolveDiscovery(ctx, git);
      if (!discovered.enabled || !discovered.transport) return undefined;
      if (discovered.unsupportedAuthReason) return undefined;

      const cfg: TransportConfig = discovered.transport;
      if (cfg.mode === "stdio" && !resolveBinaryPath(cfg.binaryPath, cfg.cwd, cfg.env)) {
        // Binary is not installed/executable; skip creating a client and let callers fail closed.
        return undefined;
      }

      const key = JSON.stringify(cfg);
      if (!managedClient || resolvedConfigKey !== key) {
        if (managedClient) {
          void managedClient.close();
        }
        managedClient = new TreeDBClient(cfg);
        resolvedConfigKey = key;
        resetMountedReposCache();
      }
      return managedClient;
    };

    const resolveWorkspaceTarget = async (
      client: TreeDBClient | undefined,
      git?: GitWorkspaceContext,
      signal?: AbortSignal,
    ): Promise<WorkspaceTargetInfo> => {
      if (!client) {
        return fallbackStdioTargetInfo(discoveredMcp?.transport, git);
      }

      if (!mountedReposLoaded) {
        if (!mountedReposInFlight) {
          const reqClient = client;
          const reqGeneration = mountedReposGeneration;
          const req = reqClient
            .callTool("list_repos", {}, signal)
            .then((res) => {
              if (
                (opts.client ?? managedClient) !== reqClient ||
                mountedReposGeneration !== reqGeneration
              ) {
                return;
              }
              if (!res.isError && res.parsed && Array.isArray(res.parsed.repos)) {
                mountedRepos = res.parsed.repos as MountedRepoEntry[];
                mountedReposLoaded = true;
              }
            })
            .catch(() => {
              // Keep retryable on transient failure.
            })
            .finally(() => {
              if (mountedReposInFlight === req) {
                mountedReposInFlight = undefined;
              }
            });
          mountedReposInFlight = req;
        }
        await mountedReposInFlight;
      }

      const cfg = client.getTransportConfig();
      if (!mountedReposLoaded) {
        return fallbackStdioTargetInfo(cfg, git);
      }

      const isLocalSingleRepoStdio = fallbackStdioTargetInfo(cfg, git).workspaceMatched;

      const multiRepo = mountedRepos.length > 1;
      if (!git) {
        return { multiRepo, workspaceMatched: false };
      }

      const canonRoot = canonicalizePath(git.repoRoot);
      for (const entry of mountedRepos) {
        if (entry.repo_dir && canonicalizePath(entry.repo_dir) === canonRoot && entry.name) {
          return { matchedRepoName: entry.name, multiRepo, workspaceMatched: true };
        }
      }
      if (git.repoSlug) {
        const lowerSlug = git.repoSlug.toLowerCase();
        for (const entry of mountedRepos) {
          if (
            (entry.name && entry.name.toLowerCase() === lowerSlug) ||
            (entry.github_repo && entry.github_repo.toLowerCase() === lowerSlug)
          ) {
            return { matchedRepoName: entry.name, multiRepo, workspaceMatched: true };
          }
        }
      }

      if (!multiRepo && isLocalSingleRepoStdio) {
        return {
          matchedRepoName: mountedRepos[0]?.name,
          multiRepo: false,
          workspaceMatched: true,
        };
      }
      return { multiRepo, workspaceMatched: false };
    };

    const emitTurnPresence = (
      client: TreeDBClient | undefined,
      status: "online" | "working" | "idle" | "offline",
      repo?: string,
      branch?: string,
      _modelLabel?: string,
    ): Promise<void> => {
      if (!client || !isAutoPresence()) return Promise.resolve();
      const agentId = activeAgentId;
      const sessionId = activeSessionId;
      const run = async (): Promise<void> => {
        try {
          // Omit `summary` from routine presence heartbeats so TouchPresence preserves
          // any task-specific summary recorded via `register_turn`.
          await client.callTool(
            "agent_activity",
            {
              agent_id: agentId,
              session_id: sessionId,
              host: piHost,
              client: "pi",
              heartbeat: true,
              status,
              ...(repo ? { repo } : {}),
              ...(branch ? { branch } : {}),
            },
            AbortSignal.timeout(10_000),
          );
        } catch {
          // Presence updates are best-effort and must never fail an agent turn.
        }
      };
      // Serialize lifecycle heartbeats so an earlier online/working request settles
      // before a later idle/offline heartbeat starts.
      presenceQueue = presenceQueue.then(run, run);
      return presenceQueue;
    };

    const formatUiStatusText = (pushStatus?: PushBridgeStatus): string => {
      if (discoveredMcp && !discoveredMcp.enabled) {
        return "TreeDB: disabled";
      }
      const st = pushStatus ?? pushBridge?.getStatus();
      if (!st) {
        const mode = discoveredMcp?.transport?.mode === "http" ? "http" : "stdio";
        return `TreeDB: ${mode}`;
      }
      const countSuffix = st.receivedCount > 0 ? ` (${st.receivedCount} push)` : "";
      if (st.state === "connected") return `TreeDB: live${countSuffix}`;
      if (st.state === "reconnecting") return `TreeDB: reconnecting${countSuffix}`;
      if (st.state === "connecting") return "TreeDB: connecting";
      return `TreeDB: http${countSuffix}`;
    };

    const updateUiStatus = (ctx?: ExtensionContext, pushStatus?: PushBridgeStatus): void => {
      const target = ctx ?? lastUiContext;
      if (!target?.hasUI) return;
      target.ui.setStatus?.("treedb", formatUiStatusText(pushStatus));
    };

    const stopPushBridge = async (): Promise<void> => {
      if (!pushBridge) return;
      const bridge = pushBridge;
      pushBridge = undefined;
      await bridge.stop();
    };

    const startPushBridge = (
      ctx: ExtensionContext,
      httpBaseUrl: string,
      headers?: Record<string, string>,
      catchUpClient?: TreeDBClient,
    ): void => {
      const capturedAgentId = activeAgentId;
      const capturedSessionId = activeSessionId;
      const bridge = new TreeDBPushBridge({
        httpBaseUrl,
        agentId: capturedAgentId,
        sessionId: capturedSessionId,
        host: piHost,
        headers,
        initialBackoffMs: opts.pushInitialBackoffMs,
        maxBackoffMs: opts.pushMaxBackoffMs,
        onReconnectCatchUp: catchUpClient
          ? async (afterId, signal) => {
              const SERVER_INBOX_LIMIT = 100;
              const combinedSignal = AbortSignal.any([signal, AbortSignal.timeout(5000)]);
              try {
                const res = await catchUpClient.callTool(
                  "agent_message",
                  {
                    action: "inbox",
                    agent_id: capturedAgentId,
                    session_id: capturedSessionId,
                    unread_only: true,
                    limit: SERVER_INBOX_LIMIT,
                  },
                  combinedSignal,
                );
                const rawMessages = res.parsed?.messages;
                if (
                  res.isError ||
                  !res.parsed ||
                  (rawMessages !== null && rawMessages !== undefined && !Array.isArray(rawMessages))
                ) {
                  return { ok: false, messages: [], truncated: true };
                }
                const messages = Array.isArray(rawMessages)
                  ? (rawMessages as AgentMessageRecord[])
                  : [];
                let truncated = false;
                if (messages.length >= SERVER_INBOX_LIMIT) {
                  let minReturnedId: string | undefined;
                  for (const m of messages) {
                    const id = typeof m?.id === "string" ? m.id.trim() : "";
                    if (!id) continue;
                    if (minReturnedId === undefined || id < minReturnedId) {
                      minReturnedId = id;
                    }
                  }
                  const trimmedAfter = afterId.trim();
                  truncated =
                    !trimmedAfter || minReturnedId === undefined || minReturnedId > trimmedAfter;
                }
                return {
                  ok: true,
                  messages,
                  truncated,
                };
              } catch {
                return { ok: false, messages: [], truncated: true };
              }
            }
          : undefined,
        onMessage: (msg, formatted, deliverAs) => {
          pi.sendMessage?.(
            {
              customType: "treedb-push",
              content: formatted,
              display: true,
              details: msg,
            },
            {
              triggerTurn: true,
              deliverAs,
            },
          );
          const target = lastUiContext ?? ctx;
          if (target?.hasUI) {
            updateUiStatus(target, bridge.getStatus());
            const preview = msg.subject || msg.body.replace(/\s+/g, " ").trim().slice(0, 80);
            target.ui.notify(
              `TreeDB push (${deliverAs}) from ${msg.from_agent_id}: ${preview}`,
              deliverAs === "steer" ? "warning" : "info",
            );
          }
        },
        onIncompleteRecovery: (info: PushIncompleteRecoveryInfo) => {
          if (warnedIncompleteRecoveryCursor === info.afterId) return;
          warnedIncompleteRecoveryCursor = info.afterId;
          const target = lastUiContext ?? ctx;
          if (target?.hasUI) {
            target.ui.notify(info.reason, "warning");
          }
        },
        onStateChange: (status) => {
          updateUiStatus(lastUiContext ?? ctx, status);
        },
      });
      pushBridge = bridge;
      bridge.start();
    };

    // -----------------------------------------------------------------------
    // 1. Session Start: Native MCP Registration (Zero Split-Brain) + Live SSE
    // -----------------------------------------------------------------------
    pi.on("session_start", async (event, ctx) => {
      reviewCoverage?.clear();
      cachedReviewDossier = undefined;
      cachedReviewTargetKey = undefined;
      lastUiContext = ctx;
      if (event.reason && event.reason !== "startup") {
        memoryCache.invalidate();
      }
      resetMountedReposCache();
      cachedSessionTag = undefined;
      await stopPushBridge();

      const git = await gitResolver(ctx.cwd);
      identitySessionId = undefined;
      identityCwd = undefined;
      identityGitSlug = undefined;
      identityGitRoot = undefined;
      refreshIdentity(ctx, git);
      const discovered = resolveDiscovery(ctx, git);

      if (discovered.shouldRegister && discovered.serverConfig) {
        try {
          pi.registerMcpServer?.(TREEDB_SERVER_NAME, discovered.serverConfig);
          selfRegistered = true;
        } catch {
          // Non-fatal if running on an older harness or another MCP extension took over.
        }
      } else if (discovered.configuredInFile && selfRegistered) {
        try {
          pi.unregisterMcpServer?.(TREEDB_SERVER_NAME);
        } catch {
          // ignore
        }
        selfRegistered = false;
      }

      if (discovered.urlMismatchWarning && warnedMismatchKey !== discovered.urlMismatchWarning) {
        warnedMismatchKey = discovered.urlMismatchWarning;
        if (ctx.hasUI) {
          ctx.ui.notify(discovered.urlMismatchWarning, "warning");
        }
      }

      if (discovered.unsupportedAuthReason && warnedAuthKey !== discovered.unsupportedAuthReason) {
        warnedAuthKey = discovered.unsupportedAuthReason;
        if (ctx.hasUI) {
          ctx.ui.notify(discovered.unsupportedAuthReason, "warning");
        }
      }

      if (
        discovered.projectRejectionWarning &&
        warnedProjectRejectKey !== discovered.projectRejectionWarning
      ) {
        warnedProjectRejectKey = discovered.projectRejectionWarning;
        if (ctx.hasUI) {
          ctx.ui.notify(discovered.projectRejectionWarning, "warning");
        }
      }

      const client = getBackgroundClient(ctx, git);
      const envRepo = process.env.TREEDB_MCP_REPO?.trim();
      let targetRepo = envRepo || git?.repoSlug;
      let workspaceMatchesPresence = false;
      if (client) {
        const targetInfo = await resolveWorkspaceTarget(client, git, AbortSignal.timeout(1500));
        const selectedRepo = envRepo || targetInfo.matchedRepoName;
        targetRepo = selectedRepo || targetRepo;
        workspaceMatchesPresence =
          targetInfo.workspaceMatched &&
          (!selectedRepo ||
            (Boolean(targetInfo.matchedRepoName) &&
              selectedRepo.toLowerCase() === targetInfo.matchedRepoName!.toLowerCase()));
      } else {
        workspaceMatchesPresence =
          Boolean(git?.repoRoot) &&
          (!envRepo ||
            (Boolean(git?.repoSlug) && envRepo.toLowerCase() === git!.repoSlug!.toLowerCase()));
      }
      lastPresenceClient = client;
      lastPresenceRepo = targetRepo;
      lastPresenceWorkspaceMatches = workspaceMatchesPresence;
      lastPresenceBranch = workspaceMatchesPresence ? git?.branch : undefined;
      lastPresenceModel = formatModelLabel(ctx);

      void emitTurnPresence(client, "online", targetRepo, lastPresenceBranch, lastPresenceModel);

      // Start zero-token live SSE push bridge when HTTP base URL is available and auth is supported.
      const httpBaseUrl = discovered.unsupportedAuthReason
        ? undefined
        : (discovered.httpBaseUrl ??
          (opts.client?.getTransportConfig().mode === "http"
            ? deriveHttpBaseUrl(opts.client.getTransportConfig().httpUrl)
            : undefined));
      const httpHeaders =
        discovered.transport?.mode === "http"
          ? discovered.transport.headers
          : opts.client?.getTransportConfig().headers;

      if (isPushEnabled() && discovered.enabled !== false && httpBaseUrl) {
        startPushBridge(ctx, httpBaseUrl, httpHeaders, client);
      }
      updateUiStatus(ctx);
    });

    // -----------------------------------------------------------------------
    // 2. Mutable tool_call Middleware for mcp__treedb__* (direct + codemode)
    // -----------------------------------------------------------------------
    pi.on("tool_call", async (event, ctx) => {
      if (!event.toolName.startsWith(MCP_TOOL_PREFIX)) return undefined;
      if (!event.input || typeof event.input !== "object") return undefined;

      const mcpToolName = event.toolName.slice(MCP_TOOL_PREFIX.length);
      const input = event.input as Record<string, unknown>;
      const isDirectReviewRead = mcpToolName === "get_file_context" && !event.parentToolCallId;
      const isDirectEvidenceCall = mcpToolName === "review_context" && !event.parentToolCallId;
      const reviewGeneration = (isDirectReviewRead || isDirectEvidenceCall)
        ? reviewCoverage?.enterSession(resolveSessionId(ctx))
        : undefined;
      const requestedEvidence: ExplicitEvidenceRequest | undefined =
        isDirectEvidenceCall && reviewGeneration !== undefined
          ? captureExplicitEvidenceRequest(input)
          : undefined;

      const needsGit =
        COMMIT_AWARE_TOOLS.has(mcpToolName) ||
        AUTO_REPO_TOOLS.has(mcpToolName) ||
        mcpToolName === "sync_now" ||
        mcpToolName === "memory_retain" ||
        mcpToolName === "register_turn";

      const git = needsGit ? await gitResolver(ctx.cwd) : undefined;
      refreshIdentity(ctx, git);

      const client = getBackgroundClient(ctx, git);

      // Normalize symbol lang aliases ("ts" -> "typescript", "js" -> "javascript").
      if (mcpToolName === "find_symbol" && typeof input.lang === "string") {
        const normalized = normalizeSymbolLang(input.lang);
        if (normalized) {
          input.lang = normalized;
        }
      }

      const needsTargetInfo =
        AUTO_REPO_TOOLS.has(mcpToolName) ||
        COMMIT_AWARE_TOOLS.has(mcpToolName) ||
        mcpToolName === "sync_now" ||
        mcpToolName === "memory_retain";

      const targetInfo: WorkspaceTargetInfo = needsTargetInfo
        ? await resolveWorkspaceTarget(client, git, AbortSignal.timeout(1500))
        : { multiRepo: false, workspaceMatched: false };

      // Auto-select workspace repo in multi-repo mode (or TREEDB_MCP_REPO override).
      // - sync_now uses `target_repo` as the repo selector and `repo` as a boolean flag.
      // - batch_query applies repo & ref selection per subquery below so global-namespace
      //   memory subqueries are never overridden by a batch-wide workspace selector.
      const defaultRepo =
        process.env.TREEDB_MCP_REPO?.trim() ||
        (targetInfo.multiRepo ? targetInfo.matchedRepoName : undefined);

      if (mcpToolName === "sync_now") {
        if (!hasNonEmptyString(input.target_repo) && !hasNonEmptyString(input.repo) && defaultRepo) {
          input.target_repo = defaultRepo;
        }
      } else if (
        mcpToolName !== "batch_query" &&
        AUTO_REPO_TOOLS.has(mcpToolName) &&
        !hasNonEmptyString(input.repo) &&
        !hasNonEmptyArray(input.repos) &&
        !isGlobalMemoryNamespace(mcpToolName, input) &&
        defaultRepo
      ) {
        input.repo = defaultRepo;
      }

      const targetingWorkspace = isTargetingWorkspaceRepo(input, targetInfo);

      // Auto-pin HEAD ref on commit-aware tools (explicit ref="" opts out cleanly).
      let autoPinnedRef = false;
      if (mcpToolName === "batch_query") {
        const batchOptedOut = input.ref === "";
        if (batchOptedOut) {
          delete input.ref;
        }
        const hasExplicitBatchRef = hasNonEmptyString(input.ref);
        const hasBatchSelector =
          Object.prototype.hasOwnProperty.call(input, "repo") ||
          Object.prototype.hasOwnProperty.call(input, "repos");
        const canPinSubqueries =
          !batchOptedOut &&
          !hasExplicitBatchRef &&
          input.ref === undefined &&
          isAutoPinRef() &&
          Boolean(git?.headSha);
        if (Array.isArray(input.queries)) {
          for (const rawQuery of input.queries) {
            if (!rawQuery || typeof rawQuery !== "object" || Array.isArray(rawQuery)) continue;
            const queryObj = rawQuery as Record<string, unknown>;
            const subTool = typeof queryObj.tool === "string" ? queryObj.tool.trim() : "";
            if (!subTool || subTool === "batch_query") {
              continue;
            }
            let subArgs =
              queryObj.arguments &&
              typeof queryObj.arguments === "object" &&
              !Array.isArray(queryObj.arguments)
                ? (queryObj.arguments as Record<string, unknown>)
                : undefined;

            // Match server buildSubQueryArgs key-presence semantics: if either "repo" or
            // "repos" key is present on the subquery arguments (even as "" or []), treat it
            // as having its own explicit selector.
            const hasSubSelector = Boolean(
              subArgs &&
                (Object.prototype.hasOwnProperty.call(subArgs, "repo") ||
                  Object.prototype.hasOwnProperty.call(subArgs, "repos")),
            );
            const isGlobalMem = Boolean(subArgs && isGlobalMemoryNamespace(subTool, subArgs));

            // Apply per-subquery repo selection when neither batch nor subquery sets a selector,
            // skipping global-namespace memory subqueries so their routing is preserved.
            if (!hasBatchSelector && !hasSubSelector && !isGlobalMem && defaultRepo) {
              if (subTool === "sync_now") {
                if (!hasNonEmptyString(subArgs?.target_repo) && !hasNonEmptyString(subArgs?.repo)) {
                  if (!subArgs) {
                    subArgs = { target_repo: defaultRepo };
                    queryObj.arguments = subArgs;
                  } else {
                    subArgs.target_repo = defaultRepo;
                  }
                }
              } else if (AUTO_REPO_TOOLS.has(subTool)) {
                if (!subArgs) {
                  subArgs = { repo: defaultRepo };
                  queryObj.arguments = subArgs;
                } else {
                  subArgs.repo = defaultRepo;
                }
              }
            }

            if (!COMMIT_AWARE_TOOLS.has(subTool)) {
              continue;
            }
            if (subArgs?.ref === "") {
              // Preserve subArgs.ref="" verbatim when a non-empty top-level batch ref is set
              // so the server does not inherit the batch ref into this opted-out subquery.
              if (!hasExplicitBatchRef) {
                delete subArgs.ref;
              }
              continue;
            }
            if (!canPinSubqueries || subArgs?.ref !== undefined || isGlobalMem) {
              continue;
            }
            const effectiveArgs: Record<string, unknown> = {
              ...(subArgs ?? {}),
              ...(!hasSubSelector && hasNonEmptyString(input.repo)
                ? { repo: input.repo }
                : !hasSubSelector && hasNonEmptyArray(input.repos)
                  ? { repos: input.repos }
                  : {}),
            };
            if (
              isTargetingWorkspaceRepo(effectiveArgs, targetInfo) &&
              allowsAutoRefForCall(subTool, effectiveArgs)
            ) {
              if (!subArgs) {
                queryObj.arguments = { ref: git!.headSha };
              } else {
                subArgs.ref = git!.headSha;
              }
              autoPinnedRef = true;
            }
          }
        }
      } else if (COMMIT_AWARE_TOOLS.has(mcpToolName)) {
        if (input.ref === "") {
          delete input.ref;
        } else if (
          input.ref === undefined &&
          isAutoPinRef() &&
          git?.headSha &&
          targetingWorkspace &&
          allowsAutoRefForCall(mcpToolName, input)
        ) {
          input.ref = git.headSha;
          autoPinnedRef = true;
        }
      }

      // Auto-link linked_commit_sha on memory_retain for workspace memories with paths/symbols.
      if (
        mcpToolName === "memory_retain" &&
        !isGlobalMemoryNamespace(mcpToolName, input) &&
        !hasNonEmptyString(input.linked_commit_sha) &&
        git?.headSha &&
        targetingWorkspace &&
        (hasNonEmptyArray(input.linked_paths) || hasNonEmptyArray(input.linked_symbols))
      ) {
        input.linked_commit_sha = git.headSha;
      }

      // Auto-inject persistent agent_id and real Pi session UUID into coordination tools.
      // Note: Pi validates required JSON-schema arguments on direct MCP tool calls (such as
      // register_turn's agent_id & session_id) before tool_call runs, so before_agent_start
      // also injects <treedb_session .../>; this middleware acts as defense-in-depth for
      // optional-arg tools, codemode calls, and provenance fields.
      if (mcpToolName === "register_turn") {
        if (!hasNonEmptyString(input.agent_id)) input.agent_id = activeAgentId;
        if (!hasNonEmptyString(input.session_id)) input.session_id = activeSessionId;
        if (!hasNonEmptyString(input.host)) input.host = piHost;
        if (targetingWorkspace) {
          if (!hasNonEmptyString(input.branch) && git?.branch) input.branch = git.branch;
          if (!hasNonEmptyString(input.head_sha) && git?.headSha) input.head_sha = git.headSha;
        }
      } else if (mcpToolName === "agent_activity") {
        if (!hasNonEmptyString(input.agent_id)) input.agent_id = activeAgentId;
        if (!hasNonEmptyString(input.session_id)) input.session_id = activeSessionId;
        if (!hasNonEmptyString(input.host)) input.host = piHost;
        if (input.heartbeat === true && !hasNonEmptyString(input.client)) {
          input.client = "pi";
        }
      } else if (mcpToolName === "agent_message") {
        const action = typeof input.action === "string" ? input.action.trim().toLowerCase() : "";
        const isSend = action === "send" || (!action && typeof input.body === "string");
        if (isSend) {
          if (
            !hasNonEmptyString(input.from_agent_id) &&
            !hasNonEmptyString(input.from) &&
            !hasNonEmptyString(input.agent_id)
          ) {
            input.from_agent_id = activeAgentId;
          }
        } else if (action === "ack") {
          if (!hasNonEmptyString(input.agent_id)) {
            if (hasNonEmptyString(input.to_agent_id)) {
              input.agent_id = String(input.to_agent_id).trim();
            } else if (hasNonEmptyString(input.to)) {
              input.agent_id = String(input.to).trim();
            } else {
              input.agent_id = activeAgentId;
            }
          }
        } else if (
          !hasNonEmptyString(input.agent_id) &&
          !hasNonEmptyString(input.to_agent_id) &&
          !hasNonEmptyString(input.to)
        ) {
          input.agent_id = activeAgentId;
        }
        if (!hasNonEmptyString(input.session_id)) input.session_id = activeSessionId;
      } else if (mcpToolName === "agent_lease") {
        const action = typeof input.action === "string" ? input.action.trim().toLowerCase() : "";
        const isList = !action || action === "list";
        if (!isList) {
          if (!hasNonEmptyString(input.agent_id)) input.agent_id = activeAgentId;
          if (!hasNonEmptyString(input.session_id)) input.session_id = activeSessionId;
          if (!hasNonEmptyString(input.host)) input.host = piHost;
        }
      } else if (mcpToolName === "compute_lease") {
        const action = typeof input.action === "string" ? input.action.trim().toLowerCase() : "";
        const isList = !action || action === "list";
        if (!isList) {
          if (!hasNonEmptyString(input.agent_id)) input.agent_id = activeAgentId;
          if (!hasNonEmptyString(input.session_id)) input.session_id = activeSessionId;
        }
      }

      // Prune stale pending entries (> 5 min) in case an earlier call was abandoned.
      const nowPerf = performance.now();
      if (pendingToolCalls.size > 64) {
        for (const [id, rec] of pendingToolCalls.entries()) {
          if (nowPerf - rec.startedPerfMs > 300_000) {
            pendingToolCalls.delete(id);
          }
        }
        while (pendingToolCalls.size >= 128) {
          const oldest = pendingToolCalls.keys().next().value;
          if (oldest === undefined) break;
          pendingToolCalls.delete(oldest);
        }
      }

      const boundRangesActive =
        isDirectReviewRead &&
        reviewBoundRangesEnabled &&
        reviewGeneration !== undefined &&
        detectBoundedSourceReadSupport(pi, opts.supportsBoundedSourceReads);

      const prepared =
        isDirectReviewRead && reviewGeneration !== undefined
          ? reviewCoverage?.prepare(input, reviewGeneration, { boundRanges: boundRangesActive })
          : undefined;

      if (prepared?.kind === "block") {
        const nowEpochMs = Date.now();
        telemetry.recordCompletedToolCall({
          piToolName: event.toolName,
          mcpToolName,
          latencyMs: Math.max(0, performance.now() - nowPerf),
          responseBytes: Buffer.byteLength(prepared.reason, "utf8"),
          autoPinnedRef,
          codemodeNested: Boolean(event.parentToolCallId),
          isError: true,
          errorMessage: prepared.reason.slice(0, 300),
          startTimeMs: nowEpochMs,
          endTimeMs: nowEpochMs,
        });
        return { block: true, reason: prepared.reason };
      }

      const reviewRead = prepared?.kind === "ready" ? prepared.read : undefined;
      const reviewEvidence =
        isDirectEvidenceCall &&
        reviewGeneration !== undefined &&
        requestedEvidence !== undefined &&
        detectEvidenceViewSupport(pi, opts.supportsEvidenceView)
          ? reviewCoverage?.prepareEvidence(input, reviewGeneration, resolveSessionId(ctx), requestedEvidence)
          : undefined;
      pendingToolCalls.set(event.toolCallId, {
        piToolName: event.toolName,
        mcpToolName,
        startedPerfMs: nowPerf,
        startEpochMs: Date.now(),
        autoPinnedRef,
        codemodeNested: Boolean(event.parentToolCallId),
        reviewRead,
        reviewEvidence,
        boundedRangeActive: boundRangesActive,
      });

      return undefined;
    });

    // -----------------------------------------------------------------------
    // 3. tool_result Middleware: SessionTelemetry + pi-otel OTel Spans
    // -----------------------------------------------------------------------
    pi.on("tool_result", (event, ctx) => {
      if (!event.toolName.startsWith(MCP_TOOL_PREFIX)) return undefined;
      const mcpToolName = event.toolName.slice(MCP_TOOL_PREFIX.length);
      const pending = pendingToolCalls.get(event.toolCallId);
      if (pending) {
        pendingToolCalls.delete(event.toolCallId);
      }

      const endEpochMs = Date.now();
      const latencyMs = pending ? Math.max(0, performance.now() - pending.startedPerfMs) : 0;
      const text = extractTextFromContent(event.content);
      let responseBytes = Buffer.byteLength(text, "utf8");
      const reviewRead = pending?.reviewRead;
      let reuseNotice: string | undefined;
      let oversizedLineNotice: string | undefined;
      let budgetNotice: string | undefined;
      if (mcpToolName === "get_file_context" && !event.parentToolCallId) {
        if (reviewRead) {
          const details = event.details as { fullOutputPath?: unknown } | undefined;
          if (
            !event.isError && !details?.fullOutputPath && event.content.length === 1 &&
            event.content[0]?.type === "text" && responseBytes <= reviewRead.maxBytes
          ) {
            const sid = resolveSessionId(ctx);
            if (reviewCoverage?.observe(reviewRead, sid, tryParseObject(text))) {
              budgetNotice = reviewCoverage.recordSourceRead(reviewRead.generation, sid);
            }
          }
          if (reviewRead.omitted.length > 0) {
            reuseNotice = `TreeDB review reuse omitted previously visible ${reviewRead.omitted.join(", ")} (path numbers are 1-based in this request). Follow any continuation using the narrowed range. To reread, request only omitted lines with max_bytes or disable reuse.`;
            responseBytes += Buffer.byteLength(`\n${reuseNotice}`, "utf8");
          }
        }
        if (event.isError && pending?.boundedRangeActive && isOversizedLineError(text)) {
          oversizedLineNotice = OVERSIZED_LINE_ESCAPE_NOTICE;
          responseBytes += Buffer.byteLength(`\n${oversizedLineNotice}`, "utf8");
        }
      } else if (mcpToolName === "review_context" && !event.parentToolCallId && pending?.reviewEvidence) {
        const details = event.details as { fullOutputPath?: unknown } | undefined;
        if (
          !event.isError &&
          !details?.fullOutputPath &&
          event.content.length === 1 &&
          event.content[0]?.type === "text" &&
          responseBytes <= MAX_SOURCE_PAGE_BYTES
        ) {
          reviewCoverage?.observeEvidenceResult(
            pending.reviewEvidence,
            resolveSessionId(ctx),
            tryParseObject(text),
          );
        }
      }

      let parsed: Record<string, unknown> | undefined;
      const structured = (event as { structuredContent?: unknown }).structuredContent;
      if (structured && typeof structured === "object" && !Array.isArray(structured)) {
        parsed = structured as Record<string, unknown>;
      } else if (!event.isError) {
        parsed = tryParseObject(text);
      }

      const snapshot: SnapshotMeta | undefined = extractSnapshotMeta(parsed);
      const staleMemories = countStaleMemories(parsed);

      telemetry.recordCompletedToolCall({
        piToolName: event.toolName,
        mcpToolName,
        latencyMs,
        responseBytes,
        autoPinnedRef: pending?.autoPinnedRef ?? false,
        codemodeNested: pending?.codemodeNested ?? Boolean(event.parentToolCallId),
        verifiedCommit: snapshot?.verified_commit,
        baseCommit: snapshot?.base_commit,
        overlayFiles: snapshot?.overlay_files,
        drift: snapshot?.drift,
        staleMemories,
        isError: Boolean(event.isError),
        errorMessage: event.isError ? text.slice(0, 300) : undefined,
        startTimeMs: pending?.startEpochMs,
        endTimeMs: endEpochMs,
      });

      const extraNotices: Array<{ type: "text"; text: string }> = [];
      if (reuseNotice) extraNotices.push({ type: "text", text: reuseNotice });
      if (oversizedLineNotice) extraNotices.push({ type: "text", text: oversizedLineNotice });
      if (budgetNotice) extraNotices.push({ type: "text", text: budgetNotice });
      if (extraNotices.length > 0) {
        return {
          content: [...event.content, ...extraNotices],
          structuredContent: event.structuredContent,
        };
      }
      return undefined;
    });

    // -----------------------------------------------------------------------
    // 4. Prompt-Cache-Safe First-Turn memory_pack + Active Turn Presence
    // -----------------------------------------------------------------------
    pi.on("before_agent_start", async (event, ctx) => {
      lastUiContext = ctx;
      const modelLabel = formatModelLabel(ctx) ?? lastPresenceModel;
      if (modelLabel) lastPresenceModel = modelLabel;

      // Fast-path: keep the cached session identity tag & memory block byte-identical for
      // prompt-cache stability while refreshing live git branch metadata for presence updates.
      if (memoryCache.isLoaded()) {
        if (lastPresenceWorkspaceMatches && lastPresenceClient && isAutoPresence()) {
          const liveGit = await gitResolver(ctx.cwd);
          if (liveGit) {
            lastPresenceBranch = liveGit.branch;
          }
        }
        void emitTurnPresence(
          lastPresenceClient,
          "working",
          lastPresenceRepo,
          lastPresenceBranch,
          lastPresenceModel,
        );
        if (discoveredMcp && !discoveredMcp.enabled) return undefined;
        const cachedMemories = isAutoMemoryRecall() ? memoryCache.getCached() : undefined;
        if (reviewPregatherEnabled && lastPresenceClient) {
          const promptText = typeof (event as { prompt?: unknown }).prompt === "string"
            ? (event as { prompt: string }).prompt
            : undefined;
          const nextTarget = extractReviewTarget(promptText, lastPresenceRepo);
          if (nextTarget) {
            const nextKey = `${nextTarget.repo}@${nextTarget.baseRef}..${nextTarget.headRef}`;
            if (nextKey !== cachedReviewTargetKey) {
              reviewCoverage?.clear();
              const dossier = await pregatherReviewDossier({
                client: lastPresenceClient,
                target: nextTarget,
                reviewCoverage,
                sessionId: resolveSessionId(ctx),
                signal: AbortSignal.timeout(5000),
              });
              cachedReviewDossier = dossier;
              cachedReviewTargetKey = dossier ? nextKey : undefined;
            }
          }
        }
        return appendSystemContext(event.systemPrompt, cachedSessionTag, cachedMemories, cachedReviewDossier);
      }

      const hookSignal = AbortSignal.timeout(3000);
      const git = await gitResolver(ctx.cwd);
      identitySessionId = undefined;
      identityCwd = undefined;
      identityGitSlug = undefined;
      identityGitRoot = undefined;
      refreshIdentity(ctx, git);

      const discovered = discoveredMcp ?? resolveDiscovery(ctx, git);
      if (!discovered.enabled) {
        memoryCache.markEmpty();
        cachedSessionTag = undefined;
        return undefined;
      }

      // Freeze a deterministic 1-line session identity tag for prompt-cache stability
      // so the model always supplies exact agent_id & session_id on required-arg tools
      // (e.g. mcp__treedb__register_turn) before Pi validates MCP tool arguments.
      cachedSessionTag = formatSessionIdentityTag(activeAgentId, activeSessionId);

      const client = getBackgroundClient(ctx, git);
      if (!client) {
        cachedReviewDossier = undefined;
        cachedReviewTargetKey = undefined;
        memoryCache.markEmpty();
        return appendSystemContext(event.systemPrompt, cachedSessionTag);
      }

      const targetInfo = await resolveWorkspaceTarget(client, git, hookSignal);
      const envRepo = process.env.TREEDB_MCP_REPO?.trim();
      const targetRepoName = envRepo || targetInfo.matchedRepoName;
      const presenceRepo = targetRepoName || git?.repoSlug;
      const workspaceMatchesTarget =
        targetInfo.workspaceMatched &&
        (!targetRepoName ||
          (Boolean(targetInfo.matchedRepoName) &&
            targetRepoName.toLowerCase() === targetInfo.matchedRepoName!.toLowerCase()));
      lastPresenceClient = client;
      lastPresenceRepo = presenceRepo;
      lastPresenceWorkspaceMatches = workspaceMatchesTarget;
      lastPresenceBranch = workspaceMatchesTarget ? git?.branch : undefined;
      void emitTurnPresence(client, "working", presenceRepo, lastPresenceBranch, lastPresenceModel);

      cachedReviewDossier = undefined;
      cachedReviewTargetKey = undefined;
      if (reviewPregatherEnabled) {
        const promptText = typeof (event as { prompt?: unknown }).prompt === "string"
          ? (event as { prompt: string }).prompt
          : undefined;
        const reviewTarget = extractReviewTarget(promptText, presenceRepo);
        if (reviewTarget) {
          const dossier = await pregatherReviewDossier({
            client,
            target: reviewTarget,
            reviewCoverage,
            sessionId: resolveSessionId(ctx),
            signal: AbortSignal.timeout(5000),
          });
          cachedReviewDossier = dossier;
          cachedReviewTargetKey = dossier
            ? `${reviewTarget.repo}@${reviewTarget.baseRef}..${reviewTarget.headRef}`
            : undefined;
        }
      }

      if (!isAutoMemoryRecall()) {
        memoryCache.markEmpty();
        return appendSystemContext(event.systemPrompt, cachedSessionTag, undefined, cachedReviewDossier);
      }

      // Require a workspace match (or explicit TREEDB_MCP_REPO override) before implicit
      // memory recall so unrelated project memories never leak into an unmatched workspace.
      if (!envRepo && !targetInfo.workspaceMatched) {
        memoryCache.markEmpty();
        return appendSystemContext(event.systemPrompt, cachedSessionTag, undefined, cachedReviewDossier);
      }

      const allowPinRef = isAutoPinRef() && workspaceMatchesTarget;

      const block = await memoryCache.getOrLoad({
        client,
        git,
        repoName: envRepo || (targetInfo.multiRepo ? targetInfo.matchedRepoName : undefined),
        allowPinRef,
        workspaceMatchesTarget,
        maxChars: opts.maxMemoryChars,
        maxItems: opts.maxMemoryItems,
        signal: AbortSignal.timeout(3000),
      });
      return appendSystemContext(event.systemPrompt, cachedSessionTag, block, cachedReviewDossier);
    });

    pi.on("agent_end", async (_event, ctx) => {
      if (lastPresenceWorkspaceMatches && lastPresenceClient && isAutoPresence()) {
        const liveGit = await gitResolver(ctx.cwd);
        if (liveGit) {
          lastPresenceBranch = liveGit.branch;
        }
      }
      const modelLabel = formatModelLabel(ctx) ?? lastPresenceModel;
      await emitTurnPresence(
        lastPresenceClient,
        "idle",
        lastPresenceRepo,
        lastPresenceBranch,
        modelLabel,
      );
    });

    pi.on("session_tree", () => {
      reviewCoverage?.clear();
      cachedReviewDossier = undefined;
      cachedReviewTargetKey = undefined;
    });

    pi.on("session_compact", () => {
      cachedReviewDossier = undefined;
      cachedReviewTargetKey = undefined;
      reviewCoverage?.clear();
      memoryCache.invalidate();
      cachedSessionTag = undefined;
    });

    pi.on("session_shutdown", async (_event, ctx) => {
      reviewCoverage?.clear();
      await stopPushBridge();
      resetMountedReposCache();
      const uiTarget = ctx ?? lastUiContext;
      if (uiTarget?.hasUI) {
        uiTarget.ui.setStatus?.("treedb", undefined);
      }
      // Wait at most 500ms for prior in-flight presence heartbeats, then ALWAYS attempt
      // the offline heartbeat in its own bounded 1500ms window so a slow earlier request
      // never prevents shutdown from reporting offline.
      if (lastPresenceClient && isAutoPresence()) {
        let priorTimer: NodeJS.Timeout | undefined;
        await Promise.race([
          presenceQueue,
          new Promise<void>((resolve) => {
            priorTimer = setTimeout(resolve, 500);
            priorTimer.unref?.();
          }),
        ]);
        if (priorTimer) clearTimeout(priorTimer);

        try {
          await lastPresenceClient.callTool(
            "agent_activity",
            {
              agent_id: activeAgentId,
              session_id: activeSessionId,
              host: piHost,
              client: "pi",
              heartbeat: true,
              status: "offline",
              ...(lastPresenceRepo ? { repo: lastPresenceRepo } : {}),
              ...(lastPresenceBranch ? { branch: lastPresenceBranch } : {}),
            },
            AbortSignal.timeout(1500),
          );
        } catch {
          // Best-effort offline notification.
        }
      }
      if (managedClient && managedClient !== opts.client) {
        await managedClient.close();
        managedClient = undefined;
      }
      pendingToolCalls.clear();
    });

    // -----------------------------------------------------------------------
    // 5. Slash Commands (/treedb-stats, /treedb-status, /treedb-inbox, /treedb-peers, /treedb-refresh)
    // -----------------------------------------------------------------------
    pi.registerCommand("treedb-stats", {
      description:
        "Show local TreeDB MCP latency, commit-pinning, and estimated token usage stats for this session",
      handler: async (_args, ctx) => {
        const pushSt = pushBridge?.getStatus();
        const extra = pushSt
          ? `\n  Live SSE push: ${pushSt.state} (received=${pushSt.receivedCount}, reconnects=${pushSt.reconnectCount})`
          : "";
        emitOutput(ctx, `${telemetry.formatReport()}${extra}`, "info");
      },
    });

    pi.registerCommand("treedb-status", {
      description:
        "Inspect active TreeDB MCP transport, live SSE push status, and treedb-repo-mcp index freshness",
      handler: async (args, ctx) => {
        const repo = args.trim() || undefined;
        const git = await gitResolver(ctx.cwd);
        refreshIdentity(ctx, git);
        const discovered = discoveredMcp ?? resolveDiscovery(ctx, git);
        const pushSt = pushBridge?.getStatus();

        const headerLines = [
          `TreeDB Companion (@snissn/pi-treedb v${INSTRUMENTATION_VERSION})`,
          `  Source: ${discovered.source}${discovered.mcpJsonPath ? ` (${discovered.mcpJsonPath})` : ""}`,
          `  Identity: agent_id=${activeAgentId}, session_id=${activeSessionId}`,
          `  Push SSE: ${
            pushSt
              ? `${pushSt.state} (received=${pushSt.receivedCount}, reconnects=${pushSt.reconnectCount})`
              : discovered.unsupportedAuthReason
                ? "disabled (Pi-managed HTTP auth)"
                : isPushEnabled()
                  ? "inactive (no HTTP URL)"
                  : "disabled"
          }`,
        ];
        if (discovered.projectRejectionWarning) {
          headerLines.push(`  Project config note: ${discovered.projectRejectionWarning}`);
        }
        if (discovered.unsupportedAuthReason) {
          headerLines.push(`  Note: ${discovered.unsupportedAuthReason}`);
        }
        if (pushSt?.incompleteRecoveryWarning) {
          headerLines.push(`  Push recovery warning: ${pushSt.incompleteRecoveryWarning}`);
        }

        const client = getBackgroundClient(ctx, git);
        if (!client) {
          headerLines.push(
            discovered.unsupportedAuthReason
              ? "  Server status: background client disabled; use /mcp or mcp__treedb__status directly."
              : "  Server status: background client unavailable (treedb-repo-mcp binary not found or server disabled).",
          );
          emitOutput(ctx, headerLines.join("\n"), discovered.unsupportedAuthReason ? "warning" : "info");
          return;
        }

        try {
          const res = await client.callTool("status", repo ? { repo } : {}, AbortSignal.timeout(5000));
          if (res.isError) {
            throw new Error(res.text || "status failed");
          }
          emitOutput(ctx, `${headerLines.join("\n")}\n\n${res.text}`, "info");
        } catch (err) {
          const msg = err instanceof Error ? err.message : String(err);
          emitOutput(ctx, `${headerLines.join("\n")}\n\nTreeDB status error: ${msg}`, "error");
        }
      },
    });

    pi.registerCommand("treedb-inbox", {
      description: "Inspect unread TreeDB coordination inbox messages for this Pi session (pass 'all' to include read)",
      handler: async (args, ctx) => {
        const git = await gitResolver(ctx.cwd);
        refreshIdentity(ctx, git);
        const discovered = discoveredMcp ?? resolveDiscovery(ctx, git);
        const client = getBackgroundClient(ctx, git);
        if (!client) {
          emitOutput(
            ctx,
            discovered.unsupportedAuthReason ||
              "TreeDB inbox unavailable (no active treedb-repo-mcp client; invoke mcp__treedb__agent_message directly).",
            "warning",
          );
          return;
        }
        const showAll = args.trim().toLowerCase() === "all";
        try {
          const res = await client.callTool(
            "agent_message",
            {
              action: "inbox",
              agent_id: activeAgentId,
              session_id: activeSessionId,
              unread_only: !showAll,
              limit: 20,
            },
            AbortSignal.timeout(5000),
          );
          if (res.isError) {
            throw new Error(res.text || "agent_message inbox failed");
          }
          emitOutput(ctx, formatInboxReport(res.parsed, res.text), "info");
        } catch (err) {
          const msg = err instanceof Error ? err.message : String(err);
          emitOutput(ctx, `TreeDB inbox error: ${msg}`, "error");
        }
      },
    });

    pi.registerCommand("treedb-peers", {
      description: "List active peer agents and open leases from treedb-repo-mcp",
      handler: async (args, ctx) => {
        const git = await gitResolver(ctx.cwd);
        refreshIdentity(ctx, git);
        const discovered = discoveredMcp ?? resolveDiscovery(ctx, git);
        const client = getBackgroundClient(ctx, git);
        if (!client) {
          emitOutput(
            ctx,
            discovered.unsupportedAuthReason ||
              "TreeDB peers view unavailable (no active treedb-repo-mcp client; invoke mcp__treedb__agent_activity directly).",
            "warning",
          );
          return;
        }
        const repo = args.trim() || undefined;
        try {
          const res = await client.callTool(
            "agent_activity",
            {
              agent_id: activeAgentId,
              session_id: activeSessionId,
              ...(repo ? { repo } : {}),
              limit: 20,
            },
            AbortSignal.timeout(5000),
          );
          if (res.isError) {
            throw new Error(res.text || "agent_activity failed");
          }
          emitOutput(ctx, formatPeersReport(res.parsed, res.text), "info");
        } catch (err) {
          const msg = err instanceof Error ? err.message : String(err);
          emitOutput(ctx, `TreeDB peers error: ${msg}`, "error");
        }
      },
    });

    pi.registerCommand("treedb-refresh", {
      description: "Refresh cached TreeDB project memories and mounted repository metadata on the next turn",
      handler: async (_args, ctx) => {
        memoryCache.invalidate();
        resetMountedReposCache();
        emitOutput(
          ctx,
          "TreeDB memory & repo cache cleared; active memories will reload via memory_pack on the next turn.",
          "info",
        );
      },
    });
  };
}

export default createPiTreeDBExtension();
export {
  TreeDBClient,
  deriveHttpBaseUrl,
  hasCredentialHeaders,
  hasRequestCredentials,
  interpolateEnvString,
  isLoopbackHost,
  resolveBinaryPath,
  resolveEnvTemplate,
  resolveTransportConfig,
  validateCredentialTransportSecurity,
} from "./client.js";
export { parseGitHubSlug, resolveGitContext } from "./git.js";
export {
  DEFAULT_TREEDB_DESCRIPTION,
  DEFAULT_TREEDB_EXPOSURE,
  DEFAULT_TREEDB_TOOL_EXPOSURE,
  defaultUserMcpJsonPath,
  discoverMcpConfig,
  TREEDB_SERVER_NAME,
} from "./mcp-config.js";
export {
  FirstTurnMemoryCache,
  formatMemoryBlock,
  formatMemoryPackBlock,
  sanitizeMemoryContent,
  UNTRUSTED_MEMORY_NOTICE,
} from "./memory-hook.js";
export {
  classifyPushDelivery,
  formatPushMessage,
  MAX_SSE_FRAME_BYTES,
  MAX_SSE_LINE_BYTES,
  TreeDBPushBridge,
  type AgentMessageRecord,
  type PushBridgeOptions,
  type PushBridgeState,
  type PushBridgeStatus,
  type PushCatchUpResult,
  type PushDeliveryMode,
  type PushIncompleteRecoveryInfo,
} from "./push-bridge.js";
export {
  captureExplicitEvidenceRequest,
  DEFAULT_REVIEW_MAX_BYTES,
  isCanonicalRelativePath,
  isEligibleTextPath,
  isOversizedLineError,
  MAX_SOURCE_PAGE_BYTES,
  MIN_SOURCE_PAGE_BYTES,
  OVERSIZED_LINE_ESCAPE_NOTICE,
  ReviewCoverage,
  textRange,
  type ExplicitEvidenceRequest,
  type ReviewEvidenceRead,
  type ReviewPrepareOptions,
  type ReviewPrepareResult,
  type ReviewRead,
} from "./review-coverage.js";
export {
  estimateTokens,
  INSTRUMENTATION_NAME,
  INSTRUMENTATION_VERSION,
  SessionTelemetry,
} from "./telemetry.js";
