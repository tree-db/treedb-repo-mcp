import { execFile } from "node:child_process";
import { promisify } from "node:util";

const execFileAsync = promisify(execFile);

export interface GitWorkspaceContext {
  repoRoot: string;
  headSha: string;
  isDirty: boolean;
  repoSlug?: string;
  branch?: string;
}

const GIT_TIMEOUT_MS = 2000;

async function runGit(cwd: string, args: string[]): Promise<string | undefined> {
  try {
    const { stdout } = await execFileAsync("git", args, {
      cwd,
      timeout: GIT_TIMEOUT_MS,
      maxBuffer: 1024 * 1024,
      env: { ...process.env, GIT_TERMINAL_PROMPT: "0" },
    });
    return stdout.trim();
  } catch {
    return undefined;
  }
}

/**
 * Parses a GitHub-style "owner/repo" slug from an origin remote URL
 * (SSH or HTTPS). Returns undefined if the URL cannot be parsed.
 */
export function parseGitHubSlug(remoteUrl: string): string | undefined {
  const trimmed = remoteUrl.trim();
  if (!trimmed) return undefined;

  // Match git@github.com:owner/repo(.git) or ssh://git@host/owner/repo(.git)
  const sshMatch = trimmed.match(/^(?:ssh:\/\/)?[^@/\s]+@[^:/\s]+[:/]([^/\s]+\/[^/\s]+?)(?:\.git)?\/?$/);
  if (sshMatch?.[1]) {
    return sshMatch[1];
  }

  // Match https://host/owner/repo(.git) (reject file:// or non-git protocols)
  try {
    const parsed = new URL(trimmed);
    if (!["http:", "https:", "ssh:", "git:"].includes(parsed.protocol)) {
      return undefined;
    }
    const segments = parsed.pathname.replace(/^\/+|\/+$/g, "").split("/");
    if (segments.length >= 2 && segments[0] && segments[1]) {
      const repo = segments[1].replace(/\.git$/i, "");
      if (repo) {
        return `${segments[0]}/${repo}`;
      }
    }
  } catch {
    // Not a URL; ignore.
  }
  return undefined;
}

/**
 * Resolves the git repository root, HEAD commit SHA, dirty status, and optional
 * origin owner/repo slug for the given working directory. Returns undefined if
 * cwd is not inside a git worktree with a valid HEAD commit.
 */
export async function resolveGitContext(cwd: string): Promise<GitWorkspaceContext | undefined> {
  const [repoRoot, headSha] = await Promise.all([
    runGit(cwd, ["rev-parse", "--show-toplevel"]),
    runGit(cwd, ["rev-parse", "--verify", "HEAD^{commit}"]),
  ]);
  if (!repoRoot || !headSha) {
    return undefined;
  }

  const [porcelain, originUrl, rawBranch] = await Promise.all([
    runGit(repoRoot, ["status", "--porcelain", "--untracked-files=no"]),
    runGit(repoRoot, ["config", "--get", "remote.origin.url"]),
    runGit(repoRoot, ["rev-parse", "--abbrev-ref", "HEAD"]),
  ]);

  const repoSlug = originUrl ? parseGitHubSlug(originUrl) : undefined;
  const branch = rawBranch && rawBranch !== "HEAD" ? rawBranch : undefined;
  return {
    repoRoot,
    headSha,
    isDirty: Boolean(porcelain && porcelain.length > 0),
    repoSlug,
    branch,
  };
}
