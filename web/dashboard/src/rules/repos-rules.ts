// Rules of the Repos page.

export const SAFE_REPO_SLUG = /^[a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+$/i;
export const SAFE_TRACE_ID = /^[0-9a-f]{16,64}$/i;
export const ADMIN_DISABLED_TIP = 'Requires allow_repo_admin = true in repos.toml';

export const SUBVIEWS = [
  { id: 'list', label: 'Repositories' },
  { id: 'reviews', label: 'Auto Reviews' },
  { id: 'storage', label: 'Embedding & Storage' },
] as const;

export function normalizeSubview(raw: unknown): 'list' | 'reviews' | 'storage' {
  const s = String(raw || '').trim().toLowerCase();
  if (s === 'reviews' || s === 'storage' || s === 'list') return s;
  return 'list';
}

export function isStandalone(ctx: any): boolean {
  return ctx?.state?.mode === 'memory-serve' || ctx?.state?.overview?.mode === 'memory-serve';
}

// The GitHub name of a project. The lists of projects are asked in their order.
export function githubSlug(rawName: unknown, lists: any[]): string {
  const name = String(rawName || '').trim();
  if (!name) return '';
  for (const list of lists) {
    if (!Array.isArray(list)) continue;
    for (const r of list) {
      if (!r || typeof r !== 'object') continue;
      if (String(r.name || '').trim().toLowerCase() === name.toLowerCase()) {
        const gh = String(r.github_repo || '').trim();
        if (gh) return gh;
      }
    }
  }
  return name;
}

// Whether projects can be added, pinned and removed here. The server decides again for each request.
export function adminAllowed(frameState: any, list: any): boolean {
  for (const said of [frameState?.overview?.allow_repo_admin, list?.allow_repo_admin, frameState?.allowRepoAdmin]) {
    if (typeof said === 'boolean') return said;
  }
  return true;
}

// A pull request on GitHub. No address for a name that is not a safe one.
export function pullRequest(repo: unknown, prNumber: unknown): { label: string; href: string } {
  const cleanRepo = String(repo || '').trim();
  const pr = Number(prNumber);
  const validRepo = SAFE_REPO_SLUG.test(cleanRepo) && !cleanRepo.split('/').includes('..');
  const validPR = Number.isInteger(pr) && pr > 0;
  return {
    label: validPR ? `${cleanRepo || 'unknown'}#${pr}` : (cleanRepo || '—'),
    href: validRepo && validPR ? `https://github.com/${cleanRepo}/pull/${pr}` : '',
  };
}

export function formatApiErr(err: any): string {
  if (!err) return 'Request failed';
  const status = err.status ? `HTTP ${err.status}: ` : '';
  const msg = err.message || 'Request failed';
  if (err.status && msg.includes(String(err.status))) return msg;
  return `${status}${msg}`;
}

export function healthTone(health: unknown): string {
  const h = String(health || '').toLowerCase();
  if (h === 'green' || h === 'ok' || h === 'ready') return 'ok';
  if (h === 'syncing' || h === 'backfilling' || h === 'running') return 'info';
  if (h === 'stale' || h === 'pending' || h === 'degraded') return 'warn';
  if (h === 'error' || h === 'failed') return 'danger';
  return 'neutral';
}

// Text for a repo's sync line. A real problem outranks an empty index.
export function syncLabel(r: any): { text: string; tone?: string } {
  if (r.lag_unknown) return { text: 'lag unknown' };
  if (Number(r.lag_commits || 0) > 0) return { text: `${r.lag_commits} behind` };
  const tone = healthTone(r.health);
  if (Number(r.files_indexed || 0) === 0 && tone !== 'danger' && tone !== 'info') {
    return { text: 'Empty index', tone: 'warn' };
  }
  return { text: 'up to date' };
}

export function reviewStatusTone(status: unknown): string {
  const s = String(status || '').toLowerCase();
  if (s === 'completed') return 'ok';
  if (s === 'running' || s === 'queued' || s === 'already_queued') return 'info';
  if (s === 'shadow' || s === 'dry_run') return 'warn';
  if (s === 'failed' || s === 'error') return 'danger';
  return 'neutral';
}

export function filterRepos(repos: any[], search: unknown): any[] {
  const q = String(search || '').trim().toLowerCase();
  if (!q) return repos;
  return repos.filter((r) => {
    const haystack = [
      r.name,
      r.github_repo,
      r.source_kind,
      r.health,
      r.health_reason,
      r.watcher_state,
      ...(Array.isArray(r.aliases) ? r.aliases : []),
    ].filter(Boolean).join(' ').toLowerCase();
    return haystack.includes(q);
  });
}

export function filterReviews(items: any[], search: unknown): any[] {
  const q = String(search || '').trim().toLowerCase();
  if (!q) return items;
  return items.filter((r) => {
    const hay = [
      r.repo,
      r.pr_number ? `#${r.pr_number}` : '',
      r.pr_title,
      r.head_sha,
      r.mode,
      r.status,
      r.runner,
      r.provider,
      r.model,
      r.effort,
      r.trace_id,
      r.error,
    ].filter(Boolean).join(' ').toLowerCase();
    return hay.includes(q);
  });
}

// Where the lines of a small chart go, in a drawing of this size.
export const SPARK_PAD_X = 4;
export const SPARK_PAD_Y = 6;
export function sparkPoints(values: unknown[], width: number, height: number): [number, number][] {
  const nums = (Array.isArray(values) ? values : [])
    .map((v) => Number(v))
    .filter((v) => Number.isFinite(v));
  const minV = Math.min(...nums);
  const span = Math.max(...nums) - minV;
  const innerW = width - SPARK_PAD_X * 2;
  const innerH = height - SPARK_PAD_Y * 2;
  return nums.map((val, idx) => {
    const x = nums.length === 1
      ? SPARK_PAD_X + innerW / 2
      : SPARK_PAD_X + (idx / (nums.length - 1)) * innerW;
    const norm = span > 0 ? (val - minV) / span : 0.5;
    const y = SPARK_PAD_Y + (1 - norm) * innerH;
    return [Number(x.toFixed(1)), Number(y.toFixed(1))];
  });
}

export function filterHistoryByDays(history: any[], days: number): any[] {
  if (!Array.isArray(history) || history.length === 0) return [];
  const latest = history.reduce((acc, s) => Math.max(acc, Number(s.timestamp_unix_ms || 0)), 0) || Date.now();
  const cutoff = latest - days * 86400_000;
  return history.filter((s) => Number(s.timestamp_unix_ms || 0) >= cutoff);
}
