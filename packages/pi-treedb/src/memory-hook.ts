import type { TreeDBClient } from "./client.js";
import type { GitWorkspaceContext } from "./git.js";

export interface MemoryItem {
  id?: string;
  namespace?: string;
  kind?: string;
  title?: string;
  body?: string;
  tags?: string[];
  linked_paths?: string[];
  linked_commit_sha?: string;
  stale_code_warning?: boolean;
  changed_paths?: string[];
}

export interface MemoryBlockOptions {
  maxChars?: number;
  maxItems?: number;
}

const DEFAULT_MAX_CHARS = 2400;
const DEFAULT_MAX_ITEMS = 8;

/**
 * Formats recalled TreeDB memories into a compact, deterministic XML block
 * suitable for prompt-cache-safe system prompt injection.
 */
export function formatMemoryBlock(
  memories: MemoryItem[],
  opts: MemoryBlockOptions = {},
): string | undefined {
  if (memories.length === 0) return undefined;
  const maxChars = opts.maxChars ?? DEFAULT_MAX_CHARS;
  const maxItems = opts.maxItems ?? DEFAULT_MAX_ITEMS;

  const lines: string[] = [
    "<treedb_memories>",
    "Active project memories recalled from TreeDB (verify items marked [STALE CODE] before relying on them):",
  ];

  let usedChars = lines.join("\n").length + "\n</treedb_memories>".length;
  let included = 0;

  for (const mem of memories.slice(0, maxItems)) {
    const kind = (mem.kind || "fact").toUpperCase();
    const title = mem.title?.trim() ? `${mem.title.trim()}: ` : "";
    const body = (mem.body ?? "").replace(/\s+/g, " ").trim();
    if (!body) continue;

    let badge = "";
    if (mem.stale_code_warning) {
      const changed = Array.isArray(mem.changed_paths) && mem.changed_paths.length > 0
        ? mem.changed_paths.slice(0, 3).join(", ")
        : "linked files";
      const sha = mem.linked_commit_sha ? ` since ${mem.linked_commit_sha.slice(0, 8)}` : "";
      badge = ` [STALE CODE: ${changed} modified${sha}]`;
    } else if (Array.isArray(mem.linked_paths) && mem.linked_paths.length > 0) {
      badge = ` [links: ${mem.linked_paths.slice(0, 2).join(", ")}]`;
    }

    const idTag = mem.id ? ` (${mem.id})` : "";
    const prefix = `- [${kind}]${idTag}${badge} ${title}`;
    const remaining = maxChars - usedChars - 1;
    // Never truncate away the stale-code warning or header; skip entry if header+body excerpt won't fit.
    if (remaining < prefix.length + 12) break;
    const maxBodyLen = remaining - prefix.length;
    const renderedBody =
      body.length > maxBodyLen ? `${body.slice(0, Math.max(0, maxBodyLen - 3))}...` : body;
    const entry = `${prefix}${renderedBody}`;

    lines.push(entry);
    usedChars += entry.length + 1;
    included += 1;
  }

  if (included === 0) return undefined;
  lines.push("</treedb_memories>");
  return lines.join("\n");
}

/**
 * Manages prompt-cache-safe first-turn memory recall:
 * - Recalls active memories once on the first agent turn (or after compaction / manual refresh).
 * - Reuses the exact cached string on subsequent turns so the system prompt prefix
 *   stays byte-identical and preserves LLM prompt-cache hits.
 */
export class FirstTurnMemoryCache {
  private loaded = false;
  private cachedBlock?: string;
  private staleCount = 0;

  isLoaded(): boolean {
    return this.loaded;
  }

  getCached(): string | undefined {
    return this.cachedBlock;
  }

  markEmpty(): void {
    this.loaded = true;
    this.cachedBlock = undefined;
    this.staleCount = 0;
  }

  invalidate(): void {
    this.loaded = false;
    this.cachedBlock = undefined;
    this.staleCount = 0;
  }

  getStaleCount(): number {
    return this.staleCount;
  }

  async getOrLoad(params: {
    client: TreeDBClient;
    git?: GitWorkspaceContext;
    repoName?: string;
    allowPinRef: boolean;
    maxChars?: number;
    maxItems?: number;
    signal?: AbortSignal;
  }): Promise<string | undefined> {
    if (this.loaded) {
      return this.cachedBlock;
    }
    this.loaded = true;

    const callArgs: Record<string, unknown> = {
      top_k: params.maxItems ?? DEFAULT_MAX_ITEMS,
    };
    if (params.repoName) {
      callArgs.repo = params.repoName;
    }
    if (params.allowPinRef && params.git?.headSha) {
      callArgs.ref = params.git.headSha;
    }

    try {
      const res = await params.client.callTool("memory_recall", callArgs, params.signal);
      if (res.isError || !res.parsed || !Array.isArray(res.parsed.memories)) {
        this.cachedBlock = undefined;
        return undefined;
      }
      const memories = res.parsed.memories as MemoryItem[];
      this.staleCount = res.staleMemories;
      this.cachedBlock = formatMemoryBlock(memories, {
        maxChars: params.maxChars,
        maxItems: params.maxItems,
      });
      return this.cachedBlock;
    } catch {
      // Never block an agent turn if treedb-repo-mcp is unavailable or not yet synced.
      this.cachedBlock = undefined;
      return undefined;
    }
  }
}
