// Rules of the Knowledge page.

export const KB_PAGE_SIZE = 25;
export const KB_FETCH_LIMIT = 200;
export const LOG_PAGE_SIZE = 30;

export const VALID_KINDS = Object.freeze([
  { value: 'architecture', label: 'Architecture' },
  { value: 'invariant', label: 'Invariant' },
  { value: 'decision', label: 'Decision' },
  { value: 'gotcha', label: 'Gotcha' },
  { value: 'runbook', label: 'Runbook' },
  { value: 'preference', label: 'Preference' },
  { value: 'fact', label: 'Fact' },
  { value: 'procedure', label: 'Procedure' },
]);

// Backend Recall() rejects tier="all" and silently returns empty.
// Empty string means evergreen KB (excluding handoffs).
export const VALID_TIERS = Object.freeze([
  { value: '', label: 'Evergreen KB (Excl. Handoffs)' },
  { value: 'semantic', label: 'Semantic' },
  { value: 'episodic', label: 'Episodic' },
  { value: 'procedural', label: 'Procedural' },
  { value: 'handoff', label: 'Handoff' },
]);

export const VALID_TIER_SET = new Set(['semantic', 'episodic', 'procedural', 'handoff']);

export const VALID_VERIFICATIONS = Object.freeze([
  { value: '', label: 'All Verification' },
  { value: 'owner_confirmed', label: 'Owner Confirmed' },
  { value: 'test_verified', label: 'Test Verified' },
  { value: 'pr_merged', label: 'PR Merged' },
  { value: 'unverified', label: 'Unverified' },
]);

export const LOG_TYPES_FULL = Object.freeze([
  { value: '', label: 'All Types' },
  { value: 'checkpoint', label: 'Checkpoint' },
  { value: 'handoff', label: 'Handoff' },
  { value: 'lease', label: 'Lease' },
  { value: 'embed', label: 'Embed' },
]);

export const LOG_STATUSES = Object.freeze([
  { value: '', label: 'All Statuses' },
  { value: 'working', label: 'working' },
  { value: 'done', label: 'done' },
  { value: 'blocked', label: 'blocked' },
  { value: 'idle', label: 'idle' },
  { value: 'failed', label: 'failed' },
  { value: 'active', label: 'active' },
  { value: 'stale', label: 'stale' },
  { value: 'overridden', label: 'overridden' },
  { value: 'released', label: 'released' },
]);

export function isStandaloneMode(state: any): boolean {
  return state?.mode === 'memory-serve' || state?.overview?.mode === 'memory-serve';
}

export function getRepoNames(overview: any): string[] {
  const list = Array.isArray(overview?.repos_list) ? overview.repos_list : [];
  const names: string[] = [];
  const seen = new Set<string>();
  for (const item of list) {
    const name = typeof item === 'string' ? item.trim() : String(item?.name || '').trim();
    if (!name || name === 'global' || seen.has(name)) continue;
    seen.add(name);
    names.push(name);
  }
  return names;
}

export function verificationTone(status: unknown): string {
  switch (String(status || '').toLowerCase()) {
    case 'owner_confirmed':
    case 'pr_merged':
    case 'test_verified':
      return 'ok';
    case 'unverified':
    case '':
      return 'warn';
    default:
      return 'neutral';
  }
}

export function logStatusTone(status: unknown): string {
  switch (String(status || '').toLowerCase()) {
    case 'done':
    case 'active':
    case 'released':
      return 'ok';
    case 'working':
      return 'info';
    case 'stale':
    case 'idle':
    case 'overridden':
      return 'warn';
    case 'blocked':
    case 'failed':
      return 'danger';
    default:
      return 'neutral';
  }
}

export function logTypeBadgeClass(type: unknown): string {
  switch (String(type || '').toLowerCase()) {
    case 'checkpoint':
      return 'badge badge-info';
    case 'handoff':
      return 'badge badge-warn';
    case 'lease':
      return 'badge badge-ok';
    case 'embed':
      return 'badge';
    default:
      return 'badge';
  }
}

// The request is capped, and so is each memory store, so show "+" for a minimum.
export function memoryTotal(rows: any[], summary: any, filtered: boolean): number | string {
  const total = filtered ? rows.length : Math.max(rows.length, Number(summary?.total) || 0);
  const more = summary?.truncated || (filtered && rows.length >= KB_FETCH_LIMIT);
  return more ? `${total}+` : total;
}

export function buildMemoriesURL(kbFilters: any, search?: string): string {
  const sp = new URLSearchParams();
  if (kbFilters.repo) sp.set('repo', kbFilters.repo);
  if (kbFilters.kind) sp.set('kind', kbFilters.kind);
  if (kbFilters.tier && VALID_TIER_SET.has(kbFilters.tier)) {
    sp.set('tier', kbFilters.tier);
  }
  if (kbFilters.verification) sp.set('verification', kbFilters.verification);
  if (kbFilters.staleOnly) sp.set('stale_only', 'true');
  const q = String(search || '').trim();
  if (q) sp.set('q', q);
  sp.set('limit', String(KB_FETCH_LIMIT));
  const qs = sp.toString();
  return '/api/memories' + (qs ? '?' + qs : '');
}

export function buildActivityLogURL(logFilters: any, state: any, { csv = false }: { csv?: boolean } = {}): string {
  const sp = new URLSearchParams();
  const repo = String(state?.repo || '').trim();
  if (repo) sp.set('repo', repo);

  const standalone = isStandaloneMode(state);
  const type = String(logFilters.type || '').trim().toLowerCase();
  if (type && !(standalone && type === 'embed')) {
    sp.set('type', type);
  }
  const status = String(logFilters.status || '').trim().toLowerCase();
  if (status) sp.set('status', status);

  // Exact backend query param is agent= (never agent_id=).
  const agent = String(logFilters.agent || '').trim();
  if (agent) sp.set('agent', agent);

  const win = String(state?.window || '').trim().toLowerCase();
  if (win && win !== 'all') {
    sp.set('window', win);
  }

  const q = String(state?.search || '').trim();
  if (q) sp.set('q', q);

  sp.set('limit', '200');
  if (csv) {
    sp.set('format', 'csv');
  }
  const qs = sp.toString();
  return '/api/activity-log' + (qs ? '?' + qs : '');
}

export function previewText(str: unknown, maxLen = 180): string {
  const clean = String(str || '').replace(/\s+/g, ' ').trim();
  if (clean.length <= maxLen) return clean;
  return clean.slice(0, maxLen - 1) + '…';
}
