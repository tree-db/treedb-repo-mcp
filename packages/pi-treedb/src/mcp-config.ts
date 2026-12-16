import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join, resolve } from "node:path";
import type { McpServerConfig, RegisteredMcpServer } from "@earendil-works/pi-coding-agent";
import {
  defaultRegistryPath,
  deriveHttpBaseUrl,
  expandHomePath,
  resolveBinaryPath,
  resolveEnvTemplate,
  validateCredentialTransportSecurity,
  type TransportConfig,
} from "./client.js";

export const TREEDB_SERVER_NAME = "treedb";

export const DEFAULT_TREEDB_EXPOSURE = "codemode" as const;

export const DEFAULT_TREEDB_TOOL_EXPOSURE: Record<string, "direct" | "codemode" | "deferred" | "hidden"> = {
  batch_query: "direct",
  find_symbol: "direct",
  search_code: "direct",
  code_graph: "direct",
  memory_pack: "direct",
};

export const DEFAULT_TREEDB_DESCRIPTION =
  "Commit-pinned code search, AST symbols, call graphs, GitHub history, code-linked agent memory, traces, and multi-agent coordination.";

export interface RawMcpServerEntry {
  url?: string;
  command?: string;
  args?: string[];
  env?: Record<string, string>;
  cwd?: string;
  headers?: Record<string, string>;
  auth?: unknown;
  oauth?: unknown;
  authProvider?: unknown;
  oauthClient?: unknown;
  enabled?: boolean;
  type?: string;
  exposure?: string;
  toolExposure?: Record<string, string>;
  description?: string;
}

export type McpDiscoverySource =
  | "project-mcp.json"
  | "user-mcp.json"
  | "external-extension"
  | "flag-url"
  | "env-url"
  | "auto-stdio";

export interface DiscoveredMcpConfig {
  source: McpDiscoverySource;
  configuredInFile: boolean;
  shouldRegister: boolean;
  enabled: boolean;
  transport?: TransportConfig;
  httpBaseUrl?: string;
  serverConfig?: McpServerConfig;
  urlMismatchWarning?: string;
  unsupportedAuthReason?: string;
  projectRejectionWarning?: string;
  mcpJsonPath?: string;
}

export interface DiscoverMcpConfigOptions {
  cwd: string;
  repoRoot?: string;
  isProjectTrusted: boolean;
  flagUrl?: string;
  flagConfig?: string;
  flagBin?: string;
  userMcpJsonPath?: string;
  projectMcpJsonPath?: string;
  registeredServers?: readonly RegisteredMcpServer[];
  selfRegistered?: boolean;
  env?: NodeJS.ProcessEnv;
}

export function defaultUserMcpJsonPath(env: NodeJS.ProcessEnv = process.env): string {
  const agentDir = env.PI_CODING_AGENT_DIR?.trim();
  if (agentDir) {
    return join(expandHomePath(agentDir), "mcp.json");
  }
  return join(homedir(), ".pi", "agent", "mcp.json");
}

function readMcpJsonEntry(filePath: string, serverName: string): RawMcpServerEntry | undefined {
  if (!existsSync(filePath)) return undefined;
  try {
    const raw = readFileSync(filePath, "utf8");
    const parsed = JSON.parse(raw) as unknown;
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return undefined;
    const servers = (parsed as Record<string, unknown>).mcpServers;
    if (!servers || typeof servers !== "object" || Array.isArray(servers)) return undefined;
    const entry = (servers as Record<string, unknown>)[serverName];
    if (!entry || typeof entry !== "object" || Array.isArray(entry)) return undefined;
    return entry as RawMcpServerEntry;
  } catch {
    return undefined;
  }
}

function isPlainStringRecord(value: unknown): value is Record<string, string> {
  if (!value || typeof value !== "object" || Array.isArray(value)) return false;
  return Object.values(value as Record<string, unknown>).every((v) => typeof v === "string");
}

const PROJECT_OVERRIDE_KEYS = new Set(["enabled", "exposure", "toolExposure"]);
const VALID_EXPOSURES = new Set(["direct", "codemode", "codemode-deferred", "deferred", "hidden"]);

function isValidExposure(value: unknown): boolean {
  return typeof value === "string" && VALID_EXPOSURES.has(value);
}

function validateExposureFields(obj: Record<string, unknown>): string | undefined {
  if (obj.exposure !== undefined && !isValidExposure(obj.exposure)) {
    return 'exposure must be one of "direct", "codemode", "codemode-deferred", "deferred", "hidden"';
  }
  if (obj.toolExposure !== undefined) {
    if (!obj.toolExposure || typeof obj.toolExposure !== "object" || Array.isArray(obj.toolExposure)) {
      return "toolExposure must be an object mapping tool names to exposures";
    }
    for (const [tool, val] of Object.entries(obj.toolExposure as Record<string, unknown>)) {
      if (!isValidExposure(val)) {
        return `toolExposure "${tool}" must be one of "direct", "codemode", "codemode-deferred", "deferred", "hidden"`;
      }
    }
  }
  return undefined;
}

function validateMcpEntryShape(raw: unknown, allowOverrideOnly = false): string | undefined {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) {
    return "entry must be a JSON object";
  }
  const obj = raw as Record<string, unknown>;
  if (obj.enabled !== undefined && typeof obj.enabled !== "boolean") {
    return "enabled must be a boolean";
  }
  if (obj.timeout !== undefined && (typeof obj.timeout !== "number" || !Number.isFinite(obj.timeout) || obj.timeout <= 0)) {
    return "timeout must be a positive finite number";
  }
  const exposureErr = validateExposureFields(obj);
  if (exposureErr) {
    return exposureErr;
  }
  if (obj.type !== undefined) {
    if (obj.type !== "stdio" && obj.type !== "http" && obj.type !== "streamable-http") {
      return `unsupported type ${String(obj.type)}`;
    }
  }

  // Match Pi 1.10.0 override semantics: a project entry with no command/url/type
  // may only override enabled/exposure/toolExposure on an existing user server.
  if (obj.command === undefined && obj.url === undefined && obj.type === undefined) {
    if (!allowOverrideOnly) {
      return 'entry requires either "command" (stdio) or "url" (streamable HTTP)';
    }
    const extraKeys = Object.keys(obj).filter((k) => !PROJECT_OVERRIDE_KEYS.has(k));
    if (extraKeys.length > 0) {
      return `override entry may only set enabled, exposure, toolExposure (found ${extraKeys.join(", ")})`;
    }
    return undefined;
  }

  const explicitType = obj.type;
  const isHttp =
    explicitType === "http" || explicitType === "streamable-http"
      ? true
      : explicitType === "stdio"
        ? false
        : obj.url !== undefined;
  const isStdio =
    explicitType === "stdio"
      ? true
      : explicitType === "http" || explicitType === "streamable-http"
        ? false
        : !isHttp && obj.command !== undefined;

  if (isHttp) {
    if (typeof obj.url !== "string" || obj.url.trim() === "") {
      return "url must be a non-empty string";
    }
    try {
      const parsed = new URL(obj.url.trim());
      if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
        return "url must use http:// or https://";
      }
    } catch {
      return "url must be a valid URL";
    }
    if (obj.headers !== undefined && !isPlainStringRecord(obj.headers)) {
      return "headers must be an object of string values";
    }
    if (
      obj.oauth !== undefined &&
      (typeof obj.oauth !== "object" || obj.oauth === null || Array.isArray(obj.oauth))
    ) {
      return "oauth must be a JSON object";
    }
    return undefined;
  }

  if (isStdio) {
    if (typeof obj.command !== "string" || obj.command.trim() === "") {
      return "command must be a non-empty string";
    }
    if (obj.args !== undefined) {
      if (!Array.isArray(obj.args) || !obj.args.every((a) => typeof a === "string")) {
        return "args must be an array of strings";
      }
    }
    if (obj.env !== undefined && !isPlainStringRecord(obj.env)) {
      return "env must be an object of string values";
    }
    if (obj.cwd !== undefined && (typeof obj.cwd !== "string" || obj.cwd.trim() === "")) {
      return "cwd must be a non-empty string";
    }
    return undefined;
  }

  return 'entry requires either "command" (stdio) or "url" (streamable HTTP)';
}

function mergeMcpEntries(
  userEntry?: RawMcpServerEntry,
  projectEntry?: RawMcpServerEntry,
): {
  entry?: RawMcpServerEntry;
  source?: "user-mcp.json" | "project-mcp.json";
  transportScope?: "user" | "project";
} {
  if (!userEntry && !projectEntry) return {};
  if (userEntry && !projectEntry) {
    return { entry: userEntry, source: "user-mcp.json", transportScope: "user" };
  }
  if (!userEntry && projectEntry) {
    return { entry: projectEntry, source: "project-mcp.json", transportScope: "project" };
  }

  // Match Pi's mcp.json override semantics: a project entry without command/url/type
  // overrides only enabled/exposure/toolExposure on the user-level entry.
  const hasTransportOverride = Boolean(
    projectEntry!.url || projectEntry!.command || projectEntry!.type,
  );
  if (hasTransportOverride) {
    return { entry: projectEntry, source: "project-mcp.json", transportScope: "project" };
  }
  return {
    entry: {
      ...userEntry,
      ...(projectEntry!.enabled !== undefined ? { enabled: projectEntry!.enabled } : {}),
      ...(projectEntry!.exposure !== undefined ? { exposure: projectEntry!.exposure } : {}),
      ...(projectEntry!.toolExposure !== undefined ? { toolExposure: projectEntry!.toolExposure } : {}),
    },
    source: "project-mcp.json",
    transportScope: "user",
  };
}

function normalizeUrlForCompare(raw: string): string {
  try {
    const parsed = new URL(raw.trim());
    const pathname = parsed.pathname.replace(/\/+$/, "");
    // Lowercase scheme and host only; preserve path and query case.
    return `${parsed.protocol.toLowerCase()}//${parsed.host.toLowerCase()}${pathname}${parsed.search}`;
  } catch {
    return raw.trim().replace(/\/+$/, "");
  }
}

function resolveStringMap(
  input: Record<string, string> | undefined,
  env: NodeJS.ProcessEnv,
): { values?: Record<string, string>; unresolvedVars: string[]; commandKeys: string[] } {
  if (!input) return { values: undefined, unresolvedVars: [], commandKeys: [] };
  const out: Record<string, string> = {};
  const unresolvedVars: string[] = [];
  const commandKeys: string[] = [];
  const seenUnresolved = new Set<string>();
  for (const [k, v] of Object.entries(input)) {
    if (typeof v !== "string") continue;
    // Track `!command` directives rather than executing shell commands or silently dropping them.
    if (v.trim().startsWith("!")) {
      commandKeys.push(k);
      continue;
    }
    const res = resolveEnvTemplate(v, env);
    for (const name of res.unresolved) {
      if (!seenUnresolved.has(name)) {
        seenUnresolved.add(name);
        unresolvedVars.push(name);
      }
    }
    out[k] = res.resolved;
  }
  return {
    values: Object.keys(out).length > 0 ? out : undefined,
    unresolvedVars,
    commandKeys,
  };
}

function getProjectRejectedAuthFields(entry: RawMcpServerEntry | undefined): string[] {
  if (!entry) return [];
  // Match Pi 1.10.0 extensions/mcp/config.js: project-scope mcp.json entries are
  // rejected when they configure `auth` (provider token forwarding), whereas project
  // `oauth` entries are accepted by Pi and must not fall back to the global server.
  if (entry.auth !== undefined && entry.auth !== null && entry.auth !== false) {
    return ["auth"];
  }
  return [];
}

function isNonEmptyAuthField(value: unknown): boolean {
  if (value === undefined || value === null || value === false) return false;
  if (typeof value === "string") return value.trim().length > 0;
  if (typeof value === "boolean") return value;
  if (Array.isArray(value)) return value.length > 0;
  if (typeof value === "object") return Object.keys(value as Record<string, unknown>).length > 0;
  return false;
}

function detectUnsupportedHttpAuth(
  entry: RawMcpServerEntry,
  env: NodeJS.ProcessEnv,
  allowApiKeyFallback: boolean,
): { reason?: string; apiKeyOverride?: string } {
  const commandHeaders: string[] = [];
  let hasStaticAuthHeader = false;
  if (entry.headers && typeof entry.headers === "object") {
    for (const [k, v] of Object.entries(entry.headers)) {
      if (typeof v !== "string") continue;
      const trimmed = v.trim();
      if (trimmed.startsWith("!")) {
        commandHeaders.push(k);
      } else if (k.trim().toLowerCase() === "authorization" && trimmed.length > 0) {
        hasStaticAuthHeader = true;
      }
    }
  }

  const managedAuthFields: string[] = [];
  for (const field of ["auth", "oauth", "authProvider", "oauthClient"] as const) {
    // Match Pi 1.10.0: when an HTTP entry provides a static Authorization header alongside
    // oauth, Pi sends the static Authorization header without activating OAuth.
    if (field === "oauth" && hasStaticAuthHeader) {
      continue;
    }
    // Any explicitly configured valid `oauth` object — including empty `oauth: {}` —
    // activates Pi-managed OAuth (DCR/CIMD) and must disable unauthenticated background HTTP/SSE.
    const isConfiguredOAuth =
      field === "oauth" &&
      typeof entry.oauth === "object" &&
      entry.oauth !== null &&
      !Array.isArray(entry.oauth);
    if (isConfiguredOAuth || isNonEmptyAuthField(entry[field])) {
      managedAuthFields.push(field);
    }
  }

  if (commandHeaders.length === 0 && managedAuthFields.length === 0) {
    return {};
  }

  // Only allow global TREEDB_API_KEY fallback on explicitly user-authorized endpoints
  // (never on project-scoped .pi/mcp.json HTTP servers, preventing credential exfiltration).
  const apiKey = allowApiKeyFallback ? env.TREEDB_API_KEY?.trim() : undefined;
  if (apiKey) {
    return { apiKeyOverride: apiKey };
  }

  const reasons: string[] = [];
  if (commandHeaders.length > 0) {
    reasons.push(`command-backed header(s) (${commandHeaders.join(", ")})`);
  }
  if (managedAuthFields.length > 0) {
    reasons.push(`Pi-managed HTTP auth (${managedAuthFields.join(", ")})`);
  }
  const suffix = allowApiKeyFallback
    ? `native Pi MCP tools and tool_call middleware remain active; set TREEDB_API_KEY to enable background HTTP/SSE`
    : `native Pi MCP tools and tool_call middleware remain active; global TREEDB_API_KEY is never forwarded to project-scoped HTTP servers`;
  return {
    reason:
      `@snissn/pi-treedb: mcp.json uses ${reasons.join(" and ")}, which Pi manages natively. ` +
      `Background HTTP client and SSE push bridge are disabled to avoid unauthenticated requests (${suffix}).`,
  };
}

function entryToTransport(
  entry: RawMcpServerEntry,
  cwd: string,
  env: NodeJS.ProcessEnv,
  allowApiKeyFallback: boolean,
): { transport?: TransportConfig; httpBaseUrl?: string; unsupportedAuthReason?: string } {
  const explicitType = typeof entry.type === "string" ? entry.type.trim().toLowerCase() : "";
  const isHttp =
    typeof entry.url === "string" &&
    entry.url.trim() !== "" &&
    (explicitType === "" || explicitType === "http" || explicitType === "streamable-http");
  const isStdio =
    !isHttp &&
    typeof entry.command === "string" &&
    entry.command.trim() !== "" &&
    (explicitType === "" || explicitType === "stdio");

  if (isHttp) {
    // Match Pi's StreamableHttpTransport: URLs are used literally without env interpolation.
    const httpUrl = entry.url!.trim();
    const authCheck = detectUnsupportedHttpAuth(entry, env, allowApiKeyFallback);
    if (authCheck.reason) {
      return {
        transport: {
          mode: "http",
          httpUrl,
        },
        httpBaseUrl: undefined,
        unsupportedAuthReason: authCheck.reason,
      };
    }
    const headerRes = resolveStringMap(entry.headers, env);
    if (headerRes.unresolvedVars.length > 0) {
      return {
        transport: {
          mode: "http",
          httpUrl,
        },
        httpBaseUrl: undefined,
        unsupportedAuthReason:
          `@snissn/pi-treedb: unresolved environment variable(s) in MCP headers: ${headerRes.unresolvedVars.join(", ")}. ` +
          `Background HTTP client and SSE push bridge are disabled to avoid broken or unauthenticated requests ` +
          `(native Pi MCP tools and tool_call middleware remain active).`,
      };
    }
    const headers = headerRes.values ? { ...headerRes.values } : {};
    if (authCheck.apiKeyOverride && !Object.keys(headers).some((k) => k.toLowerCase() === "authorization")) {
      headers.Authorization = `Bearer ${authCheck.apiKeyOverride}`;
    }
    const transportSecErr = validateCredentialTransportSecurity(
      httpUrl,
      headers,
      Boolean(authCheck.apiKeyOverride),
    );
    if (transportSecErr) {
      return {
        transport: {
          mode: "http",
          httpUrl,
        },
        httpBaseUrl: undefined,
        unsupportedAuthReason: `@snissn/pi-treedb: ${transportSecErr}`,
      };
    }
    return {
      transport: {
        mode: "http",
        httpUrl,
        headers: Object.keys(headers).length > 0 ? headers : undefined,
      },
      httpBaseUrl: deriveHttpBaseUrl(httpUrl),
    };
  }
  if (isStdio) {
    const binaryPath = expandHomePath(entry.command!.trim());
    const extraArgs = Array.isArray(entry.args)
      ? entry.args.map((a) => expandHomePath(String(a)))
      : [];
    const envRes = resolveStringMap(entry.env, env);
    const transport: TransportConfig = {
      mode: "stdio",
      binaryPath,
      extraArgs,
      env: envRes.values,
      cwd:
        typeof entry.cwd === "string" && entry.cwd.trim()
          ? resolve(cwd, expandHomePath(entry.cwd.trim()))
          : cwd,
    };
    if (envRes.commandKeys.length > 0 || envRes.unresolvedVars.length > 0) {
      const reasons: string[] = [];
      if (envRes.commandKeys.length > 0) {
        reasons.push(`command-backed stdio env key(s) (${envRes.commandKeys.join(", ")})`);
      }
      if (envRes.unresolvedVars.length > 0) {
        reasons.push(`unresolved stdio env variable(s) (${envRes.unresolvedVars.join(", ")})`);
      }
      return {
        transport,
        httpBaseUrl: undefined,
        unsupportedAuthReason:
          `@snissn/pi-treedb: mcp.json uses ${reasons.join(" and ")}, which Pi resolves natively. ` +
          `Background stdio client is disabled to avoid spawning with incomplete environment ` +
          `(native Pi MCP tools and tool_call middleware remain active).`,
      };
    }
    return {
      transport,
      httpBaseUrl: undefined,
    };
  }
  return {};
}

/**
 * Discovers TreeDB MCP configuration following Pi 1.9.0 precedence rules with zero split-brain:
 * 1. If user or trusted project `mcp.json` defines `"treedb"`, reuse it directly and do NOT
 *    call `pi.registerMcpServer` (Pi gives `mcp.json` precedence over registered servers).
 * 2. If another extension already registered `"treedb"`, reuse its transport and do NOT re-register.
 * 3. Otherwise build a native Pi 1.9.0 `McpServerConfig` with hybrid `codemode` + direct core tools
 *    using `--treedb-url` / `TREEDB_MCP_URL` or resolved local stdio `treedb-repo-mcp`.
 */
export function discoverMcpConfig(opts: DiscoverMcpConfigOptions): DiscoveredMcpConfig {
  const env = opts.env ?? process.env;
  const userPath = opts.userMcpJsonPath ?? defaultUserMcpJsonPath(env);
  const projectPath = opts.projectMcpJsonPath ?? join(opts.cwd, ".pi", "mcp.json");

  const rawUserEntry = readMcpJsonEntry(userPath, TREEDB_SERVER_NAME);
  const userEntry =
    rawUserEntry && !validateMcpEntryShape(rawUserEntry, false) ? rawUserEntry : undefined;
  const rawProjectEntry = opts.isProjectTrusted
    ? readMcpJsonEntry(projectPath, TREEDB_SERVER_NAME)
    : undefined;

  // Validate project-level MCP entry shape and Pi's project-scope security rule
  // before letting a project entry override a valid user-level configuration.
  let projectEntry = rawProjectEntry;
  let projectRejectionWarning: string | undefined;
  if (rawProjectEntry) {
    const shapeErr = validateMcpEntryShape(rawProjectEntry, Boolean(userEntry));
    if (shapeErr) {
      projectEntry = undefined;
      projectRejectionWarning =
        `@snissn/pi-treedb: ignored invalid project ${projectPath} "treedb" entry (${shapeErr}); ` +
        (userEntry ? `retaining user-level ${userPath} configuration.` : `ignoring project entry.`);
    } else {
      const rejectedFields = getProjectRejectedAuthFields(rawProjectEntry);
      if (rejectedFields.length > 0) {
        projectEntry = undefined;
        projectRejectionWarning =
          `@snissn/pi-treedb: rejected project ${projectPath} "treedb" entry containing disallowed project-scope auth field(s) (${rejectedFields.join(", ")}); ` +
          (userEntry
            ? `retaining user-level ${userPath} configuration.`
            : `ignoring project entry (configure HTTP auth in user-level mcp.json instead).`);
      }
    }
  }

  const merged = mergeMcpEntries(userEntry, projectEntry);
  if (merged.entry && merged.source) {
    const mcpJsonPath = merged.source === "project-mcp.json" ? projectPath : userPath;
    if (merged.entry.enabled === false) {
      return {
        source: merged.source,
        configuredInFile: true,
        shouldRegister: false,
        enabled: false,
        projectRejectionWarning,
        mcpJsonPath,
      };
    }

    const { transport, httpBaseUrl, unsupportedAuthReason } = entryToTransport(
      merged.entry,
      opts.cwd,
      env,
      merged.transportScope === "user",
    );
    let urlMismatchWarning: string | undefined;
    const flagUrl = opts.flagUrl?.trim();
    if (flagUrl) {
      if (transport?.mode === "http" && transport.httpUrl) {
        if (normalizeUrlForCompare(flagUrl) !== normalizeUrlForCompare(transport.httpUrl)) {
          urlMismatchWarning =
            `@snissn/pi-treedb: --treedb-url (${flagUrl}) differs from ${mcpJsonPath} (${transport.httpUrl}). ` +
            `Pi gives mcp.json precedence; reusing ${transport.httpUrl} to avoid split-brain.`;
        }
      } else if (transport?.mode === "stdio") {
        urlMismatchWarning =
          `@snissn/pi-treedb: --treedb-url (${flagUrl}) ignored because ${mcpJsonPath} already configures stdio "treedb". ` +
          `Pi gives mcp.json precedence; reusing mcp.json to avoid split-brain.`;
      }
    }

    return {
      source: merged.source,
      configuredInFile: true,
      shouldRegister: false,
      enabled: true,
      transport,
      httpBaseUrl,
      urlMismatchWarning,
      unsupportedAuthReason,
      projectRejectionWarning,
      mcpJsonPath,
    };
  }

  // Check if another extension already registered "treedb".
  if (!opts.selfRegistered && Array.isArray(opts.registeredServers)) {
    const existing = opts.registeredServers.find((s) => s.name === TREEDB_SERVER_NAME);
    if (existing) {
      const cfg = existing.config as RawMcpServerEntry;
      if (cfg.enabled === false) {
        return {
          source: "external-extension",
          configuredInFile: false,
          shouldRegister: false,
          enabled: false,
        };
      }
      const { transport, httpBaseUrl, unsupportedAuthReason } = entryToTransport(cfg, opts.cwd, env, false);
      return {
        source: "external-extension",
        configuredInFile: false,
        shouldRegister: false,
        enabled: true,
        transport,
        httpBaseUrl,
        unsupportedAuthReason,
        projectRejectionWarning,
      };
    }
  }

  // Auto-register via pi.registerMcpServer("treedb", ...).
  const flagUrl = opts.flagUrl?.trim();
  const envUrl = env.TREEDB_MCP_URL?.trim();
  const effectiveUrl = flagUrl || envUrl;

  if (effectiveUrl) {
    const apiKey = env.TREEDB_API_KEY?.trim();
    const transportSecErr = validateCredentialTransportSecurity(effectiveUrl, undefined, Boolean(apiKey));
    if (transportSecErr) {
      return {
        source: flagUrl ? "flag-url" : "env-url",
        configuredInFile: false,
        shouldRegister: false,
        enabled: true,
        transport: {
          mode: "http",
          httpUrl: effectiveUrl,
        },
        httpBaseUrl: undefined,
        unsupportedAuthReason: `@snissn/pi-treedb: ${transportSecErr}`,
        projectRejectionWarning,
      };
    }
    const serverConfig: McpServerConfig = {
      url: effectiveUrl,
      ...(apiKey ? { headers: { Authorization: `Bearer ${apiKey}` } } : {}),
      exposure: DEFAULT_TREEDB_EXPOSURE,
      toolExposure: { ...DEFAULT_TREEDB_TOOL_EXPOSURE },
      description: DEFAULT_TREEDB_DESCRIPTION,
    };
    return {
      source: flagUrl ? "flag-url" : "env-url",
      configuredInFile: false,
      shouldRegister: true,
      enabled: true,
      transport: {
        mode: "http",
        httpUrl: effectiveUrl,
        ...(apiKey ? { headers: { Authorization: `Bearer ${apiKey}` } } : {}),
      },
      httpBaseUrl: deriveHttpBaseUrl(effectiveUrl),
      serverConfig,
      projectRejectionWarning,
    };
  }

  const configPath =
    opts.flagConfig?.trim() ||
    env.TREEDB_MCP_CONFIG?.trim() ||
    (existsSync(defaultRegistryPath()) ? defaultRegistryPath() : undefined);
  const explicitFlagBin = opts.flagBin?.trim();
  const repoDir = opts.repoRoot || opts.cwd;

  // Keep explicit --treedb-bin CLI flag authoritative; allow unusable TREEDB_MCP_BIN
  // env var to fall through to PATH and ~/.local/bin/treedb-repo-mcp during auto-discovery.
  const resolvedBin = explicitFlagBin
    ? resolveBinaryPath(explicitFlagBin, opts.cwd, env)
    : resolveBinaryPath(undefined, opts.cwd, env);
  const command =
    resolvedBin ?? (explicitFlagBin ? expandHomePath(explicitFlagBin) : "treedb-repo-mcp");
  const args = configPath
    ? ["mcp", "--config", expandHomePath(configPath)]
    : ["mcp", "--repo", repoDir];

  const serverConfig: McpServerConfig = {
    command,
    args,
    exposure: DEFAULT_TREEDB_EXPOSURE,
    toolExposure: { ...DEFAULT_TREEDB_TOOL_EXPOSURE },
    description: DEFAULT_TREEDB_DESCRIPTION,
  };

  return {
    source: "auto-stdio",
    configuredInFile: false,
    shouldRegister: true,
    enabled: true,
    transport: {
      mode: "stdio",
      binaryPath: resolvedBin ?? (explicitFlagBin ? expandHomePath(explicitFlagBin) : undefined),
      configPath: configPath ? expandHomePath(configPath) : undefined,
      repoDir,
    },
    httpBaseUrl: undefined,
    serverConfig,
    projectRejectionWarning,
  };
}
