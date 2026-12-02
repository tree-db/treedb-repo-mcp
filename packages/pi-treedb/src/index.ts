import { hostname } from "node:os";
import { realpathSync } from "node:fs";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";
import {
  resolveTransportConfig,
  TreeDBClient,
  type SnapshotMeta,
  type TransportConfig,
} from "./client.js";
import { resolveGitContext, type GitWorkspaceContext } from "./git.js";
import { FirstTurnMemoryCache } from "./memory-hook.js";
import { SessionTelemetry } from "./telemetry.js";

export interface PiTreeDBOptions {
  client?: TreeDBClient;
  gitResolver?: (cwd: string) => Promise<GitWorkspaceContext | undefined>;
  telemetry?: SessionTelemetry;
  autoPinRef?: boolean;
  autoMemoryRecall?: boolean;
  maxMemoryChars?: number;
  maxMemoryItems?: number;
}

export interface TreeDBToolDetails {
  mcpTool: string;
  autoPinnedRef: boolean;
  workingTreeDirty?: boolean;
  snapshot?: SnapshotMeta;
  staleMemories?: number;
  responseBytes: number;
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

function canonicalizePath(p: string | undefined): string {
  if (!p) return "";
  try {
    return realpathSync(p);
  } catch {
    return p;
  }
}

function normalizeSymbolLang(lang: string | undefined): string | undefined {
  if (!lang) return undefined;
  const lower = lang.trim().toLowerCase();
  if (lower === "ts") return "typescript";
  if (lower === "js") return "javascript";
  return lower || undefined;
}

function allowsAutoRefForCall(mcpToolName: string, callArgs: Record<string, unknown>): boolean {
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

  const explicitRepos = Array.isArray(callArgs.repos)
    ? callArgs.repos.map((r) => String(r).trim()).filter(Boolean)
    : [];
  if (explicitRepos.length > 0) {
    if (explicitRepos.length !== 1 || !targetInfo.matchedRepoName) return false;
    return explicitRepos[0]!.toLowerCase() === targetInfo.matchedRepoName.toLowerCase();
  }

  const explicitRepo = typeof callArgs.repo === "string" ? callArgs.repo.trim() : "";
  if (explicitRepo !== "") {
    if (!targetInfo.matchedRepoName) return false;
    return explicitRepo.toLowerCase() === targetInfo.matchedRepoName.toLowerCase();
  }

  // No explicit repo/repos selector: only targets workspace if single-repo mode.
  return !targetInfo.multiRepo;
}

function envFlagDisabled(envKey: string): boolean {
  const v = process.env[envKey]?.trim().toLowerCase();
  return v === "0" || v === "false" || v === "no" || v === "off";
}

function formatCommitBanner(snapshot?: SnapshotMeta, dirty?: boolean): string {
  if (!snapshot?.verified_commit) return "";
  const shortSha = snapshot.verified_commit.slice(0, 12);
  const overlayPart =
    typeof snapshot.overlay_files === "number" && snapshot.overlay_files > 0
      ? ` overlay=${snapshot.overlay_files} file(s)`
      : "";
  const dirtyPart = dirty ? " [working tree has uncommitted edits outside HEAD]" : "";
  return `[verified_commit=${shortSha}${overlayPart}${dirtyPart}]\n`;
}

/**
 * Factory for testing and custom wiring of the @snissn/pi-treedb extension.
 */
export function createPiTreeDBExtension(opts: PiTreeDBOptions = {}) {
  return function piTreedb(pi: ExtensionAPI): void {
    const telemetry = opts.telemetry ?? new SessionTelemetry();
    const memoryCache = new FirstTurnMemoryCache();
    const gitResolver = opts.gitResolver ?? resolveGitContext;

    let managedClient: TreeDBClient | undefined = opts.client;
    let resolvedConfigKey: string | undefined;
    let mountedReposLoaded = false;
    let mountedRepos: MountedRepoEntry[] = [];
    let mountedReposInFlight: Promise<void> | undefined;
    let lastPresenceClient: TreeDBClient | undefined;
    let lastPresenceRepo: string | undefined;
    const piAgentID = process.env.TREEDB_AGENT_ID?.trim() || `pi-${hostname()}-${process.pid}`;
    const piSessionID = `pi-${process.pid}`;
    const piHost = hostname();

    const isAutoPresence = (): boolean => !envFlagDisabled("TREEDB_PI_AUTO_PRESENCE");

    const emitTurnPresence = async (
      client: TreeDBClient | undefined,
      status: "working" | "idle",
      repo?: string,
    ): Promise<void> => {
      if (!client || !isAutoPresence()) return;
      try {
        await client.callTool(
          "agent_activity",
          {
            agent_id: piAgentID,
            session_id: piSessionID,
            host: piHost,
            client: "pi",
            heartbeat: true,
            status,
            ...(repo ? { repo } : {}),
          },
          AbortSignal.timeout(1500),
        );
      } catch {
        // Presence updates are best-effort and must never fail an agent turn.
      }
    };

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
      description: "Disable automatic first-turn TreeDB memory recall in before_agent_start",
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

    const getClient = (cwd: string, git?: GitWorkspaceContext): TreeDBClient => {
      if (opts.client) return opts.client;
      const flagUrl = pi.getFlag("treedb-url");
      const flagConfig = pi.getFlag("treedb-config");
      const flagBin = pi.getFlag("treedb-bin");
      const cfg: TransportConfig = resolveTransportConfig({
        cwd,
        repoRoot: git?.repoRoot,
        httpUrl: typeof flagUrl === "string" ? flagUrl : undefined,
        configPath: typeof flagConfig === "string" ? flagConfig : undefined,
        binaryPath: typeof flagBin === "string" ? flagBin : undefined,
      });
      const key = JSON.stringify(cfg);
      if (!managedClient || resolvedConfigKey !== key) {
        if (managedClient) {
          void managedClient.close();
        }
        managedClient = new TreeDBClient(cfg);
        resolvedConfigKey = key;
        mountedReposLoaded = false;
        mountedRepos = [];
        mountedReposInFlight = undefined;
      }
      return managedClient;
    };

    const resolveWorkspaceTarget = async (
      client: TreeDBClient,
      git?: GitWorkspaceContext,
      signal?: AbortSignal,
    ): Promise<WorkspaceTargetInfo> => {
      if (!mountedReposLoaded) {
        if (!mountedReposInFlight) {
          const reqClient = client;
          const req = reqClient
            .callTool("list_repos", {}, signal)
            .then((res) => {
              if ((opts.client ?? managedClient) !== reqClient) return;
              if (!res.isError && res.parsed && Array.isArray(res.parsed.repos)) {
                mountedRepos = res.parsed.repos as MountedRepoEntry[];
                mountedReposLoaded = true;
              }
            })
            .catch(() => {
              // Keep any previously loaded state; remain retryable if not yet loaded.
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
      const isLocalSingleRepoStdio =
        cfg.mode === "stdio" &&
        !cfg.configPath &&
        Boolean(git?.repoRoot) &&
        canonicalizePath(cfg.repoDir) === canonicalizePath(git?.repoRoot);

      if (!mountedReposLoaded) {
        return {
          multiRepo: false,
          workspaceMatched: isLocalSingleRepoStdio,
        };
      }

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

    async function invokeMcp(params: {
      piToolName: string;
      mcpToolName: string;
      args: Record<string, unknown>;
      ctx: Pick<ExtensionContext, "cwd">;
      signal?: AbortSignal;
      supportsRef?: boolean;
      supportsSingleRepoAutoSelect?: boolean;
      autoLinkCommit?: boolean;
    }): Promise<{ content: Array<{ type: "text"; text: string }>; details: TreeDBToolDetails }> {
      const git = await gitResolver(params.ctx.cwd);
      const client = getClient(params.ctx.cwd, git);
      const callArgs: Record<string, unknown> = { ...params.args };

      const needsTargetInfo =
        Boolean(params.supportsSingleRepoAutoSelect) ||
        Boolean(params.supportsRef) ||
        Boolean(params.autoLinkCommit);
      const targetInfo: WorkspaceTargetInfo = needsTargetInfo
        ? await resolveWorkspaceTarget(client, git, params.signal)
        : { multiRepo: false, workspaceMatched: false };

      // Auto-select matching mounted repo (or TREEDB_MCP_REPO override) in multi-repo mode
      // when caller omitted repo/repos.
      if (
        params.supportsSingleRepoAutoSelect &&
        !callArgs.repo &&
        !(Array.isArray(callArgs.repos) && callArgs.repos.length > 0)
      ) {
        const envRepo = process.env.TREEDB_MCP_REPO?.trim();
        if (envRepo) {
          callArgs.repo = envRepo;
        } else if (targetInfo.multiRepo && targetInfo.matchedRepoName) {
          callArgs.repo = targetInfo.matchedRepoName;
        }
      }

      const targetingWorkspace = isTargetingWorkspaceRepo(callArgs, targetInfo);

      // Automatic HEAD commit pinning (explicit ref="" opts out cleanly).
      // Only pin when targeting the current workspace repo and the tool/source supports ref.
      let autoPinnedRef = false;
      if (params.supportsRef) {
        if (callArgs.ref === "") {
          delete callArgs.ref;
        } else if (
          callArgs.ref === undefined &&
          isAutoPinRef() &&
          git?.headSha &&
          targetingWorkspace &&
          allowsAutoRefForCall(params.mcpToolName, callArgs)
        ) {
          callArgs.ref = git.headSha;
          autoPinnedRef = true;
        }
      }

      if (
        params.autoLinkCommit &&
        !callArgs.linked_commit_sha &&
        git?.headSha &&
        targetingWorkspace &&
        ((Array.isArray(callArgs.linked_paths) && callArgs.linked_paths.length > 0) ||
          (Array.isArray(callArgs.linked_symbols) && callArgs.linked_symbols.length > 0))
      ) {
        callArgs.linked_commit_sha = git.headSha;
      }

      return telemetry.traceToolCall(params.piToolName, params.mcpToolName, autoPinnedRef, async () => {
        const res = await client.callTool(params.mcpToolName, callArgs, params.signal);
        if (res.isError) {
          throw new Error(res.text || `treedb-repo-mcp ${params.mcpToolName} failed`);
        }

        const banner = formatCommitBanner(res.snapshot, git?.isDirty);
        const text = `${banner}${res.text}`;
        const details: TreeDBToolDetails = {
          mcpTool: params.mcpToolName,
          autoPinnedRef,
          workingTreeDirty: git?.isDirty,
          snapshot: res.snapshot,
          staleMemories: res.staleMemories,
          responseBytes: res.responseBytes,
        };

        return {
          result: {
            content: [{ type: "text" as const, text }],
            details,
          },
          responseBytes: res.responseBytes,
          verifiedCommit: res.snapshot?.verified_commit,
          baseCommit: res.snapshot?.base_commit,
          overlayFiles: res.snapshot?.overlay_files,
          drift: res.snapshot?.drift,
          staleMemories: res.staleMemories,
          isError: false,
        };
      });
    }

    // 1. Unified search (defaults to compact passage mode + auto HEAD pinning)
    pi.registerTool({
      name: "treedb_search",
      label: "TreeDB Search",
      description:
        "Commit-pinned search across repository code/docs and GitHub issues/PRs via TreeDB BM25F/hybrid search. Automatically pins ref to git HEAD and defaults to compact passage mode to save context tokens.",
      promptSnippet:
        "treedb_search: Commit-pinned BM25F/hybrid search over repo code, docs, and GitHub issues/PRs (auto-pins git HEAD).",
      promptGuidelines: [
        "Prefer treedb_find_symbol for locating function/type definitions, treedb_code_graph for callers/callees/blast_radius/call_path, and treedb_search (passage mode) before reading full files.",
        "Scope active issue/incident debugging handoffs via treedb_memory_handoff -> treedb_memory_pack using the current branch or namespace=\"incident:<id>\" when compacting context or handing off.",
        "Pass ref=\"\" only if you explicitly want unpinned index search; otherwise HEAD is verified automatically.",
      ],
      executionMode: "parallel",
      parameters: Type.Object({
        query: Type.String({ description: "Search query text (supports pipe OR terms like 'atomic|cas|fence')." }),
        repo: Type.Optional(Type.String({ description: "Target repository name in multi-repo mode." })),
        repos: Type.Optional(Type.Array(Type.String(), { description: "Optional list of repositories for fan-out search." })),
        ref: Type.Optional(Type.String({ description: "Git commit SHA/branch/tag (auto-pinned to HEAD if omitted; pass empty string to disable)." })),
        sources: Type.Optional(
          Type.Array(
            Type.Union([
              Type.Literal("repo"),
              Type.Literal("issues"),
              Type.Literal("prs"),
              Type.Literal("comments"),
            ]),
            { description: "Optional source filter: repo, issues, prs, comments." },
          ),
        ),
        mode: Type.Optional(Type.Union([Type.Literal("lexical"), Type.Literal("hybrid"), Type.Literal("vector")])),
        response_mode: Type.Optional(Type.Union([Type.Literal("compact"), Type.Literal("passage"), Type.Literal("chunk")])),
        max_passage_runes: Type.Optional(Type.Integer({ minimum: 100, maximum: 4000 })),
        exclude_bots: Type.Optional(Type.Boolean()),
        top_k: Type.Optional(Type.Integer({ minimum: 1, maximum: 50 })),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_search",
          mcpToolName: "search",
          args: {
            ...params,
            response_mode: params.response_mode ?? "passage",
          },
          ctx,
          signal,
          supportsRef: true,
          supportsSingleRepoAutoSelect: true,
        });
      },
    });

    // 2. Pure-Go AST symbol lookup
    pi.registerTool({
      name: "treedb_find_symbol",
      label: "TreeDB Find Symbol",
      description:
        "Pure-Go AST symbol-definition lookup (Go, C, C++, Rust, Python, TypeScript, JavaScript, Java) ranking true definitions above prototypes and tests, commit-pinned to git HEAD.",
      promptSnippet: "treedb_find_symbol: Fast commit-pinned AST symbol-definition lookup.",
      executionMode: "parallel",
      parameters: Type.Object({
        name: Type.String({ description: "Exact or partial symbol name (function, struct, class, method, etc.)." }),
        repo: Type.Optional(Type.String()),
        repos: Type.Optional(Type.Array(Type.String())),
        ref: Type.Optional(Type.String()),
        kind: Type.Optional(Type.String({ description: "Optional symbol kind filter (func, method, type, struct, class)." })),
        lang: Type.Optional(Type.String({ description: "Optional language filter (go, c, cpp, rust, python, typescript, javascript, java)." })),
        top_dir: Type.Optional(Type.String()),
        defs_only: Type.Optional(Type.Boolean()),
        top_k: Type.Optional(Type.Integer({ minimum: 1, maximum: 50 })),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_find_symbol",
          mcpToolName: "find_symbol",
          args: {
            ...params,
            lang: normalizeSymbolLang(params.lang),
            defs_only: params.defs_only ?? true,
          },
          ctx,
          signal,
          supportsRef: true,
          supportsSingleRepoAutoSelect: true,
        });
      },
    });

    // 3. Exact phrase / proximity search
    pi.registerTool({
      name: "treedb_phrase_search",
      label: "TreeDB Phrase Search",
      description:
        "Native Block-Max WAND exact phrase and proximity (slop) search over code, docs, or GitHub discussions, commit-pinned to git HEAD.",
      promptSnippet: "treedb_phrase_search: Commit-pinned exact phrase and proximity search.",
      executionMode: "parallel",
      parameters: Type.Object({
        phrase: Type.String({ description: "Exact phrase to match." }),
        repo: Type.Optional(Type.String()),
        repos: Type.Optional(Type.Array(Type.String())),
        ref: Type.Optional(Type.String()),
        slop: Type.Optional(Type.Integer({ minimum: 0, maximum: 20 })),
        collection: Type.Optional(Type.Union([Type.Literal("repo"), Type.Literal("gh_items"), Type.Literal("gh_comments")])),
        top_dir: Type.Optional(Type.String()),
        ext: Type.Optional(Type.String()),
        top_k: Type.Optional(Type.Integer({ minimum: 1, maximum: 50 })),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_phrase_search",
          mcpToolName: "phrase_search",
          args: params,
          ctx,
          signal,
          supportsRef: true,
          supportsSingleRepoAutoSelect: true,
        });
      },
    });

    // 4. Commit-exact file context retrieval
    pi.registerTool({
      name: "treedb_file_context",
      label: "TreeDB File Context",
      description:
        "Fetch targeted line ranges or chunk windows from a file at the exact verified git ref (HEAD by default) without reading the entire file.",
      promptSnippet: "treedb_file_context: Targeted commit-pinned file line-range / chunk reader.",
      executionMode: "parallel",
      parameters: Type.Object({
        path: Type.String({ description: "Repository-relative file path." }),
        repo: Type.Optional(Type.String()),
        ref: Type.Optional(Type.String()),
        start_line: Type.Optional(Type.Integer({ minimum: 1 })),
        end_line: Type.Optional(Type.Integer({ minimum: 1 })),
        chunk_ordinal: Type.Optional(Type.Integer({ minimum: 0 })),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_file_context",
          mcpToolName: "get_file_context",
          args: params,
          ctx,
          signal,
          supportsRef: true,
          supportsSingleRepoAutoSelect: true,
        });
      },
    });

    // 5. Code-linked memory recall
    pi.registerTool({
      name: "treedb_memory_recall",
      label: "TreeDB Memory Recall",
      description:
        "Recall code-linked agent memories from TreeDB with automatic git drift detection against HEAD/ref.",
      promptSnippet: "treedb_memory_recall: Recall persistent code-linked memories with automatic stale-code warnings.",
      executionMode: "parallel",
      parameters: Type.Object({
        query: Type.Optional(Type.String({ description: "Optional BM25F search query." })),
        repo: Type.Optional(Type.String()),
        repos: Type.Optional(Type.Array(Type.String())),
        ref: Type.Optional(Type.String()),
        namespace: Type.Optional(Type.String()),
        kind: Type.Optional(
          Type.Union([
            Type.Literal("fact"),
            Type.Literal("decision"),
            Type.Literal("gotcha"),
            Type.Literal("preference"),
            Type.Literal("procedure"),
          ]),
        ),
        tag: Type.Optional(Type.String()),
        linked_path: Type.Optional(Type.String()),
        top_k: Type.Optional(Type.Integer({ minimum: 1, maximum: 50 })),
        include_inactive: Type.Optional(Type.Boolean()),
        include_expired: Type.Optional(Type.Boolean()),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_memory_recall",
          mcpToolName: "memory_recall",
          args: params,
          ctx,
          signal,
          supportsRef: true,
          supportsSingleRepoAutoSelect: true,
        });
      },
    });

    // 6. Code-linked memory retain
    pi.registerTool({
      name: "treedb_memory_retain",
      label: "TreeDB Memory Retain",
      description:
        "Persist a durable, code-linked agent memory in TreeDB (enforces fail-closed secret scanning and immutable supersedes_id versioning).",
      promptSnippet: "treedb_memory_retain: Persist durable architectural decisions, gotchas, or procedures linked to files/symbols.",
      parameters: Type.Object({
        body: Type.String({ description: "Concise memory content (never include secrets/tokens)." }),
        repo: Type.Optional(Type.String()),
        namespace: Type.Optional(Type.String()),
        kind: Type.Optional(
          Type.Union([
            Type.Literal("fact"),
            Type.Literal("decision"),
            Type.Literal("gotcha"),
            Type.Literal("preference"),
            Type.Literal("procedure"),
          ]),
        ),
        title: Type.Optional(Type.String()),
        tags: Type.Optional(Type.Array(Type.String())),
        linked_paths: Type.Optional(Type.Array(Type.String())),
        linked_symbols: Type.Optional(Type.Array(Type.String())),
        linked_commit_sha: Type.Optional(Type.String()),
        ttl_seconds: Type.Optional(Type.Integer({ minimum: 0 })),
        supersedes_id: Type.Optional(Type.String()),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_memory_retain",
          mcpToolName: "memory_retain",
          args: params,
          ctx,
          signal,
          supportsSingleRepoAutoSelect: true,
          autoLinkCommit: true,
        });
      },
    });

    // 7. Code-linked memory invalidate
    pi.registerTool({
      name: "treedb_memory_invalidate",
      label: "TreeDB Memory Invalidate",
      description: "Soft-invalidate an outdated or superseded TreeDB agent memory.",
      promptSnippet: "treedb_memory_invalidate: Mark an outdated TreeDB memory inactive.",
      parameters: Type.Object({
        id: Type.String({ description: "Memory ID to invalidate." }),
        repo: Type.Optional(Type.String()),
        reason: Type.Optional(Type.String()),
        superseded_by: Type.Optional(Type.String()),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_memory_invalidate",
          mcpToolName: "memory_invalidate",
          args: params,
          ctx,
          signal,
          supportsSingleRepoAutoSelect: true,
        });
      },
    });

    // 8. AST call-graph & blast-radius traversal
    pi.registerTool({
      name: "treedb_code_graph",
      label: "TreeDB Code Graph",
      description:
        "AST call-graph traversal (summary, callers, callees, blast_radius, call_path) backed by TreeDB with automatic HEAD commit pinning.",
      promptSnippet:
        "treedb_code_graph: Sub-millisecond commit-pinned AST callers, callees, blast_radius, and call_path traversal.",
      executionMode: "parallel",
      parameters: Type.Object({
        symbol: Type.String({ description: "Source symbol name." }),
        mode: Type.Union([
          Type.Literal("summary"),
          Type.Literal("callers"),
          Type.Literal("callees"),
          Type.Literal("blast_radius"),
          Type.Literal("call_path"),
        ]),
        target: Type.Optional(Type.String({ description: "Target symbol name (required for call_path)." })),
        depth: Type.Optional(Type.Integer({ minimum: 1, maximum: 6 })),
        include_tests: Type.Optional(Type.Boolean()),
        top_k: Type.Optional(Type.Integer({ minimum: 1, maximum: 100 })),
        repo: Type.Optional(Type.String()),
        ref: Type.Optional(Type.String()),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_code_graph",
          mcpToolName: "code_graph",
          args: params,
          ctx,
          signal,
          supportsRef: true,
          supportsSingleRepoAutoSelect: true,
        });
      },
    });

    // 9. Token-budgeted cold-start / post-compaction memory pack
    pi.registerTool({
      name: "treedb_memory_pack",
      label: "TreeDB Memory Pack",
      description:
        "Recall active branch or incident-scoped handoff plus top hybrid memories and 1-hop graph context inside a strict token budget.",
      promptSnippet:
        "treedb_memory_pack: Token-budgeted recall of active scoped handoff and code-linked memories.",
      executionMode: "parallel",
      parameters: Type.Object({
        query: Type.String({ description: "Concise task topic or error signature." }),
        repo: Type.Optional(Type.String()),
        namespace: Type.Optional(Type.String({ description: "Optional scope (e.g. incident:<id>)." })),
        branch: Type.Optional(Type.String({ description: "Branch or scoped handoff key." })),
        max_tokens: Type.Optional(Type.Integer({ minimum: 100, maximum: 8000 })),
        ref: Type.Optional(Type.String()),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_memory_pack",
          mcpToolName: "memory_pack",
          args: params,
          ctx,
          signal,
          supportsRef: true,
          supportsSingleRepoAutoSelect: true,
        });
      },
    });

    // 10. Scoped branch/incident session handoff
    pi.registerTool({
      name: "treedb_memory_handoff",
      label: "TreeDB Memory Handoff",
      description:
        "Persist a compact, scoped working-memory handoff for the current branch or incident namespace before compacting context or ending a session.",
      promptSnippet:
        "treedb_memory_handoff: Save a scoped branch/incident handoff for fresh-context continuation.",
      executionMode: "parallel",
      parameters: Type.Object({
        summary: Type.String({ description: "Concise verified status, suspect files/symbols, and key evidence." }),
        repo: Type.Optional(Type.String()),
        namespace: Type.Optional(Type.String({ description: "Optional scope (e.g. incident:<id>)." })),
        branch: Type.Optional(Type.String({ description: "Branch or incident handoff key." })),
        completed: Type.Optional(Type.Array(Type.String())),
        next_steps: Type.Optional(Type.Array(Type.String())),
        linked_paths: Type.Optional(Type.Array(Type.String())),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_memory_handoff",
          mcpToolName: "memory_handoff",
          args: params,
          ctx,
          signal,
          supportsSingleRepoAutoSelect: true,
        });
      },
    });

    // 11. Freshness & health status
    pi.registerTool({
      name: "treedb_status",
      label: "TreeDB Status",
      description:
        "Inspect repository HEAD vs indexed commit lag, watcher health, mounted repos, and TreeDB storage counters.",
      promptSnippet: "treedb_status: Inspect TreeDB index freshness, commit lag, and multi-repo health.",
      executionMode: "parallel",
      parameters: Type.Object({
        repo: Type.Optional(Type.String()),
      }),
      async execute(_toolCallId, params, signal, _onUpdate, ctx) {
        return invokeMcp({
          piToolName: "treedb_status",
          mcpToolName: "status",
          args: params,
          ctx,
          signal,
        });
      },
    });

    // Prompt-cache-safe first-turn memory recall + active turn presence hook
    pi.on("before_agent_start", async (event, ctx) => {
      // Fast-path: reuse cached block on subsequent turns with zero git/MCP subprocess overhead.
      if (memoryCache.isLoaded()) {
        void emitTurnPresence(lastPresenceClient, "working", lastPresenceRepo);
        if (!isAutoMemoryRecall()) return undefined;
        const cached = memoryCache.getCached();
        if (!cached) return undefined;
        return { systemPrompt: `${event.systemPrompt}\n\n${cached}` };
      }

      const hookSignal = AbortSignal.timeout(3000);
      const git = await gitResolver(ctx.cwd);
      let client: TreeDBClient;
      try {
        client = getClient(ctx.cwd, git);
      } catch {
        memoryCache.markEmpty();
        return undefined;
      }

      const targetInfo = await resolveWorkspaceTarget(client, git, hookSignal);
      const envRepo = process.env.TREEDB_MCP_REPO?.trim();
      const targetRepoName = envRepo || (targetInfo.multiRepo ? targetInfo.matchedRepoName : undefined);
      lastPresenceClient = client;
      lastPresenceRepo = targetRepoName;
      void emitTurnPresence(client, "working", targetRepoName);

      if (!isAutoMemoryRecall()) {
        memoryCache.markEmpty();
        return undefined;
      }

      // Require a workspace match (or explicit TREEDB_MCP_REPO override) before implicit
      // memory recall, even on single-repo remote HTTP servers, so unrelated project memories
      // are never leaked into an unmatched workspace.
      if (!envRepo && !targetInfo.workspaceMatched) {
        memoryCache.markEmpty();
        return undefined;
      }

      const allowPinRef =
        isAutoPinRef() &&
        targetInfo.workspaceMatched &&
        (!targetRepoName ||
          (Boolean(targetInfo.matchedRepoName) &&
            targetRepoName.toLowerCase() === targetInfo.matchedRepoName!.toLowerCase()));

      const block = await memoryCache.getOrLoad({
        client,
        git,
        repoName: targetRepoName,
        allowPinRef,
        maxChars: opts.maxMemoryChars,
        maxItems: opts.maxMemoryItems,
        signal: hookSignal,
      });
      if (!block) return undefined;
      return {
        systemPrompt: `${event.systemPrompt}\n\n${block}`,
      };
    });

    // Mark agent inactive cleanly at the end of every agent turn
    pi.on("agent_end", async () => {
      await emitTurnPresence(lastPresenceClient, "idle", lastPresenceRepo);
    });

    // Refresh cached memory block after context compaction
    pi.on("session_compact", () => {
      memoryCache.invalidate();
    });

    // Cleanly mark inactive and tear down managed stdio client on session shutdown
    pi.on("session_shutdown", async () => {
      await emitTurnPresence(lastPresenceClient, "idle", lastPresenceRepo);
      if (managedClient && managedClient !== opts.client) {
        await managedClient.close();
        managedClient = undefined;
      }
    });

    // Slash commands
    pi.registerCommand("treedb-stats", {
      description: "Show local TreeDB MCP latency, commit-pinning, and estimated token usage stats for this session",
      handler: async (_args, ctx) => {
        const report = telemetry.formatReport();
        if (ctx.hasUI) {
          ctx.ui.notify(report, "info");
        } else {
          process.stdout.write(`${report}\n`);
        }
      },
    });

    pi.registerCommand("treedb-status", {
      description: "Query live treedb-repo-mcp index freshness and mounted repository health",
      handler: async (args, ctx) => {
        const repo = args.trim() || undefined;
        try {
          const out = await invokeMcp({
            piToolName: "treedb_status",
            mcpToolName: "status",
            args: { repo },
            ctx,
          });
          const text = out.content[0]?.text ?? "{}";
          if (ctx.hasUI) {
            ctx.ui.notify(text, "info");
          } else {
            process.stdout.write(`${text}\n`);
          }
        } catch (err) {
          const msg = err instanceof Error ? err.message : String(err);
          if (ctx.hasUI) {
            ctx.ui.notify(`TreeDB status error: ${msg}`, "error");
          } else {
            process.stderr.write(`TreeDB status error: ${msg}\n`);
          }
        }
      },
    });

    pi.registerCommand("treedb-refresh", {
      description: "Refresh cached TreeDB project memories on the next agent turn",
      handler: async (_args, ctx) => {
        memoryCache.invalidate();
        const msg = "TreeDB memory cache cleared; active memories will reload on the next turn.";
        if (ctx.hasUI) {
          ctx.ui.notify(msg, "info");
        } else {
          process.stdout.write(`${msg}\n`);
        }
      },
    });
  };
}

export default createPiTreeDBExtension();
export { TreeDBClient, resolveBinaryPath, resolveTransportConfig } from "./client.js";
export { parseGitHubSlug, resolveGitContext } from "./git.js";
export { FirstTurnMemoryCache, formatMemoryBlock } from "./memory-hook.js";
export { SessionTelemetry, estimateTokens } from "./telemetry.js";
