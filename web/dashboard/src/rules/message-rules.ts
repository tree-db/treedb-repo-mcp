// Pure rules for the ?view=messages (msgboard-inspired) dashboard view.

export const PINNED_STORAGE_KEY = 'treedb.messages.pinned_threads';
export const LEGACY_PINNED_STORAGE_KEY = 'treedb.msg_beta.pinned_threads';
export const DENSITY_STORAGE_KEY = 'treedb.messages.density';
export const LEGACY_DENSITY_STORAGE_KEY = 'treedb.msg_beta.density';
export const MESSAGES_FETCH_LIMIT = '200';
export const COMPACT_BODY_PREVIEW_MAX = 180;

export type DensityMode = 'comfortable' | 'compact';
export type PresenceKind = 'live_push' | 'watch' | 'offline';
export type SenderKind = 'human' | 'agent';

export type ChannelSelection =
  | { kind: 'all' }
  | { kind: 'broadcasts' }
  | { kind: 'repo'; repo: string };

export interface BoardMessage {
  id: string;
  from_agent_id?: string;
  to_agent_id?: string;
  broadcast?: boolean;
  subject?: string;
  body?: string;
  priority?: string;
  repo?: string;
  task_ref?: string;
  thread_id?: string;
  created_at?: number;
  created_at_iso?: string;
  expires_at?: number;
  delivery_mode?: string;
  pushed_live_count?: number;
  delivered_count?: number;
  ack_count?: number;
  ack_by?: Record<string, unknown>;
}

export interface BoardAgent {
  agent_id: string;
  repo?: string;
  active_repo?: string;
  push_connected?: boolean;
  watch_connected?: boolean;
  connected?: boolean;
  role?: string;
  status?: string;
}

export interface BoardChannel {
  id: string;
  label: string;
  kind: 'all' | 'broadcasts' | 'repo';
  repo?: string;
  count: number;
}

export interface BoardThread {
  id: string;
  root: BoardMessage;
  replies: BoardMessage[];
  all: BoardMessage[];
  replyCount: number;
  lastAt: number;
  repo: string;
  channel: string;
  participants: string[];
  isBroadcast: boolean;
  hasUrgent: boolean;
}

export interface PinnedThreadMeta {
  id: string;
  subject: string;
  repo?: string;
  repoConfirmed?: boolean;
  channel: string;
  replyCount: number;
  lastAt: number;
}

export interface MessageFilters {
  channel?: string;
  repoName?: string;
  dmAgent?: string;
  sender?: string;
  priority: string;
  includeExpired: boolean;
}

export interface MessagesQueryCursor {
  offset?: number;
  beforeCreatedAt?: number;
  beforeId?: string;
  includeTotal?: boolean;
}

export interface MessagesPageResponse {
  messages: BoardMessage[];
  total: number;
  hasExplicitTotal: boolean;
  offset: number;
  limit: number;
  hasMore: boolean;
  nextOffset: number;
  nextBeforeCreatedAt: number;
  nextBeforeId: string;
}

export interface ThreadFilterOpts {
  channel: string;
  dmAgent: string;
  sender: string;
  priority: string;
  query: string;
}

const HUMAN_IDS = new Set(['owner', 'human', 'user', 'admin', 'mike']);

export function msgTimestampMs(msg: Partial<BoardMessage> | null | undefined): number {
  if (!msg) return 0;
  if (msg.created_at_iso) {
    const parsed = Date.parse(String(msg.created_at_iso));
    if (Number.isFinite(parsed) && parsed > 0) return parsed;
  }
  const raw = Number(msg.created_at || 0);
  if (!Number.isFinite(raw) || raw <= 0) return 0;
  return raw > 1e12 ? raw : raw * 1000;
}

export function threadIdOf(msg: Partial<BoardMessage>): string {
  const tid = String(msg.thread_id || '').trim();
  return tid || String(msg.id || '').trim();
}

export function threadKeyOf(id: string | undefined): string {
  return String(id || '').trim().toLowerCase();
}

export function isBroadcastMessage(msg: Partial<BoardMessage>): boolean {
  return Boolean(msg.broadcast || msg.to_agent_id === '*');
}

export function displayRepoForChannel(raw: string, resolveRepo: (raw: string) => string): string {
  const clean = String(raw || '').trim();
  if (!clean) return '';
  const resolved = String(resolveRepo(clean) || '').trim();
  if (resolved && resolved.toLowerCase() !== clean.toLowerCase()) return resolved;
  return clean;
}

export function channelOfMessage(
  msg: Partial<BoardMessage>,
  resolveRepo: (raw: string) => string = (r) => r,
): string {
  const repo = displayRepoForChannel(String(msg.repo || ''), resolveRepo);
  if (repo) return repo;
  return isBroadcastMessage(msg) ? '#broadcasts' : '#all';
}

export function senderKind(id: string | undefined, agent?: BoardAgent): SenderKind {
  if (agent && String(agent.role || '').toLowerCase() === 'human') return 'human';
  const clean = String(id || '').trim().toLowerCase();
  if (HUMAN_IDS.has(clean)) return 'human';
  return 'agent';
}

export function senderMonogram(id: string | undefined): string {
  const clean = String(id || '').trim();
  if (!clean) return '?';
  const parts = clean.split(/[-_./:\s]+/).filter(Boolean);
  if (parts.length >= 2) return (parts[0][0] + parts[1][0]).toUpperCase();
  return clean.slice(0, 2).toUpperCase();
}

export function avatarToneIndex(id: string | undefined): number {
  const clean = String(id || '');
  let hash = 0;
  for (let i = 0; i < clean.length; i += 1) {
    hash = ((hash << 5) - hash + clean.charCodeAt(i)) | 0;
  }
  return Math.abs(hash) % 4;
}

export function presenceOf(agent: Partial<BoardAgent> | null | undefined): PresenceKind {
  if (!agent) return 'offline';
  if (agent.push_connected) return 'live_push';
  if (agent.watch_connected || agent.connected) return 'watch';
  return 'offline';
}

export function presenceLabel(kind: PresenceKind): string {
  if (kind === 'live_push') return 'live';
  if (kind === 'watch') return 'watch';
  return 'offline';
}

export function presenceDotClass(kind: PresenceKind): string {
  if (kind === 'live_push') return 'sdot ok';
  if (kind === 'watch') return 'sdot info';
  return 'sdot';
}

const SEARCH_WINDOW_LABELS: Record<string, string> = {
  '15m': 'past 15m',
  '1h': 'past 1h',
  '24h': 'past 24h',
  '7d': 'past 7d',
  '30d': 'past 30d',
  all: 'all time',
};

export function isUnfilteredMessageScope(
  search: string | undefined,
  filters: Partial<MessageFilters>,
): boolean {
  const q = String(search || '').trim();
  const sel = parseChannelSelection(filters.channel);
  const dm = String(filters.dmAgent || '').trim();
  const sender = String(filters.sender || '').trim();
  const prio = String(filters.priority || 'all').trim().toLowerCase();
  return !q && sel.kind === 'all' && !dm && !sender && (!prio || prio === 'all');
}

export function describeSearchScope(window: string | undefined, includeExpired: boolean): string {
  const win = String(window || '').trim().toLowerCase();
  const winLabel = !win || win === 'all'
    ? SEARCH_WINDOW_LABELS.all
    : (SEARCH_WINDOW_LABELS[win] || `past ${win}`);
  const expLabel = includeExpired ? 'including expired' : 'active messages only (expired excluded)';
  return `Searching ${winLabel} · ${expLabel}.`;
}

export function buildMessagesPath(
  ctx: { state?: { repo?: string; window?: string; search?: string } },
  filters: Partial<MessageFilters> = {},
  cursorOrOffset: number | MessagesQueryCursor = 0,
): string {
  const st = ctx?.state || {};
  const params = new URLSearchParams();
  params.set('limit', MESSAGES_FETCH_LIMIT);

  const cursor: MessagesQueryCursor = typeof cursorOrOffset === 'number'
    ? { offset: cursorOrOffset }
    : (cursorOrOffset || {});
  const beforeCreatedAt = Number.isFinite(Number(cursor.beforeCreatedAt)) && Number(cursor.beforeCreatedAt) > 0
    ? Math.floor(Number(cursor.beforeCreatedAt))
    : 0;
  const beforeId = String(cursor.beforeId || '').trim();
  const safeOffset = Number.isFinite(Number(cursor.offset)) && Number(cursor.offset) > 0
    ? Math.floor(Number(cursor.offset))
    : 0;
  const isContinuation = (beforeCreatedAt > 0 && beforeId !== '') || safeOffset > 0;
  if (beforeCreatedAt > 0 && beforeId !== '') {
    params.set('before_created_at', String(beforeCreatedAt));
    params.set('before_id', beforeId);
  } else if (safeOffset > 0) {
    params.set('offset', String(safeOffset));
  }

  const dm = String(filters.dmAgent || '').trim();
  const sel = parseChannelSelection(filters.channel);
  const stateRepo = String(st.repo || '').trim();
  const filterRepo = String(filters.repoName || '').trim();
  const repo = stateRepo || (!dm && sel.kind === 'repo' ? (filterRepo || sel.repo) : '');
  if (repo) params.set('repo', repo);
  if (!dm && sel.kind === 'broadcasts') params.set('broadcast', 'true');
  if (dm) params.set('participant', dm);

  const sender = String(filters.sender || '').trim();
  if (sender) params.set('sender', sender);

  const prio = String(filters.priority || '').trim().toLowerCase();
  if (prio && prio !== 'all') params.set('priority', prio);

  const q = String(st.search || '').trim();
  if (q) params.set('q', q);

  const win = String(st.window || '').trim();
  if (win && win.toLowerCase() !== 'all') params.set('window', win);
  if (filters.includeExpired) params.set('include_expired', 'true');

  const wantTotal = typeof cursor.includeTotal === 'boolean'
    ? cursor.includeTotal
    : (!isContinuation && !isUnfilteredMessageScope(q, filters));
  params.set('include_total', wantTotal ? 'true' : 'false');

  return '/api/messages?' + params.toString();
}

export function parseMessagesPage(body: any, requestedOffset = 0): MessagesPageResponse {
  const rawMessages: BoardMessage[] = Array.isArray(body?.messages) ? body.messages : [];
  const messages = rawMessages.filter((m): m is BoardMessage => Boolean(m && m.id));
  const fallbackOffset = Number.isFinite(requestedOffset) && requestedOffset > 0 ? Math.floor(requestedOffset) : 0;
  const parsedOffset = Number(body?.offset);
  const offset = body?.offset !== undefined && body?.offset !== null && Number.isFinite(parsedOffset) && parsedOffset >= 0
    ? Math.floor(parsedOffset)
    : fallbackOffset;
  const parsedLimit = Number(body?.limit);
  const limit = body?.limit !== undefined && body?.limit !== null && Number.isFinite(parsedLimit) && parsedLimit >= 0
    ? Math.floor(parsedLimit)
    : Number(MESSAGES_FETCH_LIMIT);
  const parsedTotal = Number(body?.total);
  const hasExplicitTotal = body?.total !== undefined && body?.total !== null && Number.isFinite(parsedTotal) && parsedTotal >= 0;
  const total = hasExplicitTotal ? Math.floor(parsedTotal) : messages.length;
  const nextOffset = offset + messages.length;
  const hasMore = typeof body?.has_more === 'boolean'
    ? body.has_more
    : (hasExplicitTotal ? nextOffset < total : false);
  const parsedBefore = Number(body?.next_before_created_at);
  const nextBeforeCreatedAt = Number.isFinite(parsedBefore) && parsedBefore > 0 ? Math.floor(parsedBefore) : 0;
  const nextBeforeId = String(body?.next_before_id || '').trim();
  return {
    messages,
    total,
    hasExplicitTotal,
    offset,
    limit,
    hasMore,
    nextOffset,
    nextBeforeCreatedAt,
    nextBeforeId,
  };
}

export function mergeMessagesById(
  primary: readonly BoardMessage[],
  secondary: readonly BoardMessage[],
): BoardMessage[] {
  const seen = new Set<string>();
  const out: BoardMessage[] = [];
  for (const m of primary) {
    if (!m || !m.id || seen.has(m.id)) continue;
    seen.add(m.id);
    out.push(m);
  }
  for (const m of secondary) {
    if (!m || !m.id || seen.has(m.id)) continue;
    seen.add(m.id);
    out.push(m);
  }
  return out;
}

export function repoChannelId(repoKey: string): string {
  const clean = String(repoKey || '').trim();
  if (!clean) return '#all';
  // Bijectively separate repository channels from synthetic '#all'/'#broadcasts' channels
  // (and any literal 'repo:'-prefixed repo names) while preserving clean IDs for normal repos.
  return isSpecialChannel(clean) || clean.startsWith('repo:') ? `repo:${clean}` : clean;
}

export function parseChannelSelection(channel: string | undefined): ChannelSelection {
  const clean = String(channel || '').trim();
  if (!clean || clean === '#all') return { kind: 'all' };
  if (clean === '#broadcasts') return { kind: 'broadcasts' };
  if (clean.startsWith('repo:')) {
    const repo = clean.slice('repo:'.length);
    return repo ? { kind: 'repo', repo } : { kind: 'all' };
  }
  return { kind: 'repo', repo: clean };
}

export function mountedRepoKeys(overview: any): Set<string> {
  const keys = new Set<string>();
  const reposList = overview?.repos_list;
  if (!Array.isArray(reposList)) return keys;
  for (const r of reposList) {
    if (!r || typeof r !== 'object') continue;
    const add = (raw: unknown) => {
      const k = String(raw || '').trim().toLowerCase();
      if (k) keys.add(k);
    };
    add(r.name);
    add(r.github_repo);
    if (Array.isArray(r.lookup_keys)) {
      for (const k of r.lookup_keys) add(k);
    }
    if (Array.isArray(r.aliases)) {
      for (const a of r.aliases) add(a);
    }
  }
  return keys;
}

// Returns strictly the canonical repository identities (name || github_repo, matching
// buildRepoResolver) mounted in overview, excluding aliases/lookup_keys so an alias
// claimed by another repository is never mistaken for the original canonical owner
// still being mounted.
export function canonicalRepoNames(overview: any): Set<string> {
  const names = new Set<string>();
  const reposList = overview?.repos_list;
  if (!Array.isArray(reposList)) return names;
  for (const r of reposList) {
    if (!r || typeof r !== 'object') continue;
    const canonical = String(r.name || r.github_repo || '').trim().toLowerCase();
    if (canonical) names.add(canonical);
  }
  return names;
}

// Returns a deterministic signature of all alias/lookup keys belonging to the given
// repository in overview (using buildRepoResolver's canonical name || github_repo
// identity) so scoped history fetches rerun when a repository's alias membership
// changes without changing its canonical name.
export function repoAliasSignatureFor(overview: any, repo: string): string {
  const clean = String(repo || '').trim();
  if (!clean) return '';
  const reposList = overview?.repos_list;
  if (!Array.isArray(reposList)) return '';
  const resolver = buildRepoResolver(overview);
  const target = String(resolver(clean) || clean).trim().toLowerCase();
  if (!target) return '';
  const members = new Set<string>();
  for (const r of reposList) {
    if (!r || typeof r !== 'object') continue;
    const name = String(r.name || '').trim().toLowerCase();
    const gh = String(r.github_repo || '').trim().toLowerCase();
    const canonical = name || gh;
    if (canonical !== target) continue;
    if (Array.isArray(r.lookup_keys)) {
      // Authoritative daemon lookup ownership: do not add github_repo or legacy
      // aliases independently when lookup_keys is present so ownership moves of a
      // github_repo or alias key into/out of lookup_keys invalidate scoped caches.
      if (name) members.add(name);
      for (const k of r.lookup_keys) {
        const s = String(k || '').trim().toLowerCase();
        if (s) members.add(s);
      }
    } else {
      if (canonical) members.add(canonical);
      if (name) members.add(name);
      if (gh && resolver(gh) === target) members.add(gh);
      if (Array.isArray(r.aliases)) {
        for (const a of r.aliases) {
          const k = String(a || '').trim().toLowerCase();
          if (k && resolver(k) === target) members.add(k);
        }
      }
    }
  }
  return JSON.stringify([...members].sort());
}

export function buildChannels(
  messages: BoardMessage[],
  scopeRepo = '',
  resolveRepo: (raw: string) => string = (r) => r,
  extraRepos: readonly string[] = [],
): BoardChannel[] {
  let broadcastCount = 0;
  const repoBuckets = new Map<string, { id: string; label: string; count: number }>();

  const addRepo = (raw: string, delta: number) => {
    const clean = String(raw || '').trim();
    if (!clean) return;
    const key = threadKeyOf(resolveRepo(clean));
    if (!key) return;
    const display = displayRepoForChannel(clean, resolveRepo);
    const existing = repoBuckets.get(key);
    if (existing) {
      existing.count += delta;
      // Prefer canonical display label (preserving mixed casing over all-lowercase).
      const existingMatchesKey = existing.label.toLowerCase() === key;
      const displayMatchesKey = display.toLowerCase() === key;
      if (!existingMatchesKey && displayMatchesKey) {
        existing.label = display;
      } else if (existingMatchesKey && displayMatchesKey && existing.label === key && display !== key) {
        existing.label = display;
      }
    } else {
      repoBuckets.set(key, { id: repoChannelId(key), label: display, count: delta });
    }
  };

  for (const m of messages) {
    if (isBroadcastMessage(m)) broadcastCount += 1;
    addRepo(String(m.repo || ''), 1);
  }

  const cleanScope = scopeRepo.trim();
  if (cleanScope) {
    const scopeKey = threadKeyOf(resolveRepo(cleanScope));
    if (scopeKey && !repoBuckets.has(scopeKey)) {
      addRepo(cleanScope, 0);
    }
  }
  for (const extra of extraRepos) {
    const clean = String(extra || '').trim();
    if (!clean) continue;
    const key = threadKeyOf(resolveRepo(clean));
    if (key && !repoBuckets.has(key)) {
      addRepo(clean, 0);
    }
  }

  const repoChannels: BoardChannel[] = [...repoBuckets.values()]
    .sort((a, b) => (b.count - a.count) || a.id.localeCompare(b.id))
    .map(({ id, label, count }) => ({
      id,
      label,
      kind: 'repo',
      repo: label,
      count,
    }));

  return [
    { id: '#all', label: '#all', kind: 'all', count: messages.length },
    { id: '#broadcasts', label: '#broadcasts', kind: 'broadcasts', count: broadcastCount },
    ...repoChannels,
  ];
}

const AMBIGUOUS = Symbol('ambiguous');

export function overviewReposSignature(overview: any): string {
  const reposList = overview?.repos_list;
  if (!Array.isArray(reposList)) return '';
  const rows = reposList
    .filter((r: any) => r && typeof r === 'object')
    .map((r: any) => {
      const name = String(r.name || '').trim().toLowerCase();
      const gh = String(r.github_repo || '').trim().toLowerCase();
      const aliases = Array.isArray(r.aliases)
        ? r.aliases.map((a: unknown) => String(a || '').trim().toLowerCase()).filter(Boolean).sort()
        : [];
      const hasKeys = Array.isArray(r.lookup_keys);
      const keys = hasKeys
        ? r.lookup_keys.map((k: unknown) => String(k || '').trim().toLowerCase()).filter(Boolean).sort()
        : [];
      return JSON.stringify([name, gh, aliases, hasKeys, keys]);
    })
    .sort();
  return JSON.stringify(rows);
}

export function buildRepoResolver(overview: any): (raw: string) => string {
  const resolved = new Map<string, string>();
  const reposList = overview?.repos_list;
  if (Array.isArray(reposList)) {
    const rows: Array<{
      canonical: string;
      name: string;
      gh: string;
      hasLookupKeys: boolean;
      lookupKeys: string[];
      aliasKeys: string[];
    }> = [];
    for (const r of reposList) {
      if (!r || typeof r !== 'object') continue;
      const name = String(r.name || '').trim().toLowerCase();
      const gh = String(r.github_repo || '').trim().toLowerCase();
      const canonical = name || gh;
      if (!canonical) continue;
      const hasLookupKeys = Array.isArray(r.lookup_keys);
      const lookupKeys: string[] = [];
      if (hasLookupKeys) {
        for (const key of r.lookup_keys) {
          const k = String(key || '').trim().toLowerCase();
          if (k) lookupKeys.push(k);
        }
      }
      const aliasKeys: string[] = [];
      if (Array.isArray(r.aliases)) {
        for (const a of r.aliases) {
          const k = String(a || '').trim().toLowerCase();
          if (k) aliasKeys.push(k);
        }
      }
      rows.push({ canonical, name, gh, hasLookupKeys, lookupKeys, aliasKeys });
    }

    // Pass 1: mounted primary names take top precedence (matching daemon tier 1).
    for (const row of rows) {
      if (row.name) resolved.set(row.name, row.canonical);
    }

    // Pass 2: daemon-authoritative lookup_keys (matching MultiDaemon.RepoAliasesFor).
    const lookupOwners = new Map<string, string | typeof AMBIGUOUS>();
    for (const row of rows) {
      if (!row.hasLookupKeys) continue;
      for (const k of row.lookupKeys) {
        if (resolved.has(k)) continue;
        const prev = lookupOwners.get(k);
        if (prev === undefined) lookupOwners.set(k, row.canonical);
        else if (prev !== row.canonical) lookupOwners.set(k, AMBIGUOUS);
      }
    }
    for (const [k, owner] of lookupOwners.entries()) {
      if (owner !== AMBIGUOUS) resolved.set(k, owner);
    }

    // Pass 3: legacy/mock fixtures omitting r.lookup_keys fall back to unambiguous
    // r.aliases, then unambiguous unclaimed r.github_repo.
    const aliasOwners = new Map<string, string | typeof AMBIGUOUS>();
    for (const row of rows) {
      if (row.hasLookupKeys) continue;
      for (const k of row.aliasKeys) {
        if (resolved.has(k)) continue;
        const prev = aliasOwners.get(k);
        if (prev === undefined) aliasOwners.set(k, row.canonical);
        else if (prev !== row.canonical) aliasOwners.set(k, AMBIGUOUS);
      }
    }
    for (const [k, owner] of aliasOwners.entries()) {
      if (owner !== AMBIGUOUS) resolved.set(k, owner);
    }

    const ghOwners = new Map<string, string | typeof AMBIGUOUS>();
    for (const row of rows) {
      if (!row.gh) continue;
      const prev = ghOwners.get(row.gh);
      if (prev === undefined) ghOwners.set(row.gh, row.canonical);
      else if (prev !== row.canonical) ghOwners.set(row.gh, AMBIGUOUS);
    }
    for (const row of rows) {
      if (row.hasLookupKeys || !row.gh) continue;
      if (resolved.has(row.gh)) continue;
      if (ghOwners.get(row.gh) === row.canonical) {
        resolved.set(row.gh, row.canonical);
      }
    }
  }
  return (raw: string) => {
    const k = String(raw || '').trim().toLowerCase();
    if (!k) return '';
    return resolved.get(k) || k;
  };
}

/**
 * Maps a raw repository name or alias (e.g. 'legacy/a' or 'team/istanbul') to the
 * server's original canonical `repos_list[].name` spelling (e.g. 'team/İstanbul')
 * for API filter requests, preserving non-ASCII case rules that JS toLowerCase() alters.
 */
export function buildCanonicalRepoDisplay(overview: any): (raw: string) => string {
  const byKey = new Map<string, string>();
  const reposList = overview?.repos_list;
  if (Array.isArray(reposList)) {
    for (const r of reposList) {
      if (!r || typeof r !== 'object') continue;
      const rawName = String(r.name || r.github_repo || '').trim();
      const key = rawName.toLowerCase();
      if (key && !byKey.has(key)) byKey.set(key, rawName);
    }
  }
  const resolve = buildRepoResolver(overview);
  return (raw: string) => {
    const clean = String(raw || '').trim();
    if (!clean) return '';
    const resolvedKey = resolve(clean);
    return byKey.get(resolvedKey) || clean;
  };
}

export function groupThreads(messages: BoardMessage[], resolveRepo: (raw: string) => string = (r) => r): BoardThread[] {
  const buckets = new Map<string, { displayId: string; hasExactRoot: boolean; list: BoardMessage[] }>();
  for (const m of messages) {
    if (!m || !m.id) continue;
    const tid = threadIdOf(m);
    const tidKey = threadKeyOf(tid);
    const key = `${threadKeyOf(resolveRepo(m.repo || ''))}\0${tidKey}`;
    const isRoot = threadKeyOf(m.id) === tidKey;
    const bucket = buckets.get(key);
    if (bucket) {
      bucket.list.push(m);
      if (isRoot && !bucket.hasExactRoot) {
        bucket.displayId = String(m.id).trim();
        bucket.hasExactRoot = true;
      }
    } else {
      buckets.set(key, {
        displayId: isRoot ? String(m.id).trim() : tid,
        hasExactRoot: isRoot,
        list: [m],
      });
    }
  }

  const threads: BoardThread[] = [];
  for (const [key, bucket] of buckets.entries()) {
    const id = bucket.displayId;
    const tidKey = key.slice(key.indexOf('\0') + 1);
    const sorted = [...bucket.list].sort((a, b) => {
      const diff = msgTimestampMs(a) - msgTimestampMs(b);
      if (diff !== 0) return diff;
      return String(a.id).localeCompare(String(b.id));
    });
    const rootIdx = sorted.findIndex((m) => threadKeyOf(m.id) === tidKey);
    const root = rootIdx >= 0 ? sorted[rootIdx] : sorted[0];
    const replies = sorted.filter((m) => m !== root);
    const participantsSet = new Set<string>();
    let lastAt = 0;
    let hasUrgent = false;
    let isBroadcast = false;

    for (const m of sorted) {
      const ts = msgTimestampMs(m);
      if (ts > lastAt) lastAt = ts;
      const from = String(m.from_agent_id || '').trim();
      if (from) participantsSet.add(from);
      const to = String(m.to_agent_id || '').trim();
      if (to && to !== '*') participantsSet.add(to);
      if (String(m.priority || '').toLowerCase() === 'urgent') hasUrgent = true;
      if (isBroadcastMessage(m)) isBroadcast = true;
    }

    const resolvedRepo = displayRepoForChannel(String(root.repo || ''), resolveRepo);
    threads.push({
      id,
      root,
      replies,
      all: sorted,
      replyCount: replies.length,
      lastAt,
      repo: resolvedRepo,
      channel: resolvedRepo || (isBroadcastMessage(root) ? '#broadcasts' : '#all'),
      participants: [...participantsSet],
      isBroadcast,
      hasUrgent,
    });
  }

  return threads.sort((a, b) => (b.lastAt - a.lastAt) || b.id.localeCompare(a.id));
}

export function filterThreads(
  threads: BoardThread[],
  opts: ThreadFilterOpts,
  resolveRepo: (raw: string) => string = (r) => r,
): BoardThread[] {
  const sel = parseChannelSelection(opts.channel);
  const channelRepoKey = sel.kind === 'repo' ? threadKeyOf(resolveRepo(sel.repo)) : '';
  const dm = opts.dmAgent.trim().toLowerCase();
  const sender = opts.sender.trim().toLowerCase();
  const prio = (opts.priority || 'all').trim().toLowerCase();
  const needle = opts.query.trim().toLowerCase();

  return threads.filter((t) => {
    if (dm) {
      const involved = t.all.some((m) => {
        const from = String(m.from_agent_id || '').trim().toLowerCase();
        const to = String(m.to_agent_id || '').trim().toLowerCase();
        return from === dm || to === dm;
      });
      if (!involved) return false;
    } else if (sel.kind === 'broadcasts') {
      if (!t.isBroadcast) return false;
    } else if (sel.kind === 'repo') {
      const hasRepo = t.all.some((m) => {
        const rawRepo = String(m.repo || '').trim();
        return rawRepo !== '' && threadKeyOf(resolveRepo(rawRepo)) === channelRepoKey;
      });
      if (!hasRepo) return false;
    }

    if (sender) {
      const sent = t.all.some((m) => String(m.from_agent_id || '').trim().toLowerCase() === sender);
      if (!sent) return false;
    }

    if (prio && prio !== 'all') {
      const hasPrio = t.all.some((m) => String(m.priority || 'normal').trim().toLowerCase() === prio);
      if (!hasPrio) return false;
    }

    if (needle) {
      const matched = t.all.some((m) => matchesSearch(m, needle));
      if (!matched) return false;
    }

    return true;
  });
}

export function pinnedMetaOf(thread: BoardThread): PinnedThreadMeta {
  const rawSubject = String(thread.root.subject || '').trim();
  const rawBody = String(thread.root.body || '').replace(/\s+/g, ' ').trim();
  const subject = rawSubject || (rawBody ? rawBody.slice(0, 64) : thread.id);
  return {
    id: thread.id,
    subject,
    repo: thread.repo,
    channel: thread.channel,
    replyCount: thread.replyCount,
    lastAt: thread.lastAt,
  };
}

export function isSpecialChannel(channel: string | undefined): boolean {
  const clean = String(channel || '').trim();
  return clean === '#all' || clean === '#broadcasts';
}

export function repoOfPin(
  meta: Pick<PinnedThreadMeta, 'repo' | 'channel'>,
  resolveRepo: (raw: string) => string = (r) => r,
): string {
  // Explicit repo (including empty string '') keeps repository identity strictly
  // separate from synthetic channels even if a repo or alias is named '#all' / '#broadcasts'.
  if (typeof meta.repo === 'string') {
    const cleanRepo = meta.repo.trim();
    if (!cleanRepo) return '';
    return displayRepoForChannel(cleanRepo, resolveRepo);
  }
  // Legacy pin without explicit repo: resolve known aliases BEFORE interpreting
  // reserved synthetic channel names.
  const cleanChan = String(meta.channel || '').trim();
  if (!cleanChan) return '';
  const resolved = String(resolveRepo(cleanChan) || '').trim();
  if (resolved && resolved.toLowerCase() !== cleanChan.toLowerCase()) {
    return resolved;
  }
  return isSpecialChannel(cleanChan) ? '' : cleanChan;
}

export function repoThreadKey(
  id: string,
  repo = '',
  resolveRepo: (raw: string) => string = (r) => r,
): string {
  const clean = String(repo || '').trim();
  const repoKey = clean ? threadKeyOf(resolveRepo(clean)) : '';
  return `${repoKey}\0${threadKeyOf(id)}`;
}

export function savedThreadKey(
  id: string,
  repoOrChannel = '',
  resolveRepo: (raw: string) => string = (r) => r,
): string {
  const clean = String(repoOrChannel || '').trim();
  if (!clean) return `\0${threadKeyOf(id)}`;
  const resolved = threadKeyOf(resolveRepo(clean));
  const repo = resolved !== clean.toLowerCase()
    ? resolved
    : (isSpecialChannel(clean) ? '' : resolved);
  return `${repo}\0${threadKeyOf(id)}`;
}

export function pinCanonicalKey(
  meta: Pick<PinnedThreadMeta, 'id' | 'repo' | 'channel'>,
  resolveRepo: (raw: string) => string = (r) => r,
): string {
  return repoThreadKey(meta.id, repoOfPin(meta, resolveRepo), resolveRepo);
}

export function sortPinnedThreads(
  pinnedIds: string[],
  threadsById: Map<string, BoardThread>,
  metaById: Record<string, PinnedThreadMeta>,
): PinnedThreadMeta[] {
  const byKey = new Map<string, BoardThread>();
  for (const [k, v] of threadsById.entries()) byKey.set(threadKeyOf(k), v);
  const metaByKey = new Map<string, PinnedThreadMeta>();
  for (const [k, v] of Object.entries(metaById)) metaByKey.set(threadKeyOf(k), v);
  const items: PinnedThreadMeta[] = [];
  for (const id of pinnedIds) {
    const key = threadKeyOf(id);
    const live = byKey.get(key);
    const saved = metaByKey.get(key);
    if (live && saved) {
      const liveMeta = pinnedMetaOf(live);
      const hasActualRoot = live.all.some((m) => threadKeyOf(m.id) === key);
      items.push({
        ...liveMeta,
        subject: (hasActualRoot && liveMeta.subject) ? liveMeta.subject : (saved.subject || liveMeta.subject),
        replyCount: Math.max(saved.replyCount, liveMeta.replyCount),
        lastAt: Math.max(saved.lastAt, liveMeta.lastAt),
      });
    } else if (live) {
      items.push(pinnedMetaOf(live));
    } else if (saved) {
      items.push(saved);
    } else {
      items.push({ id, subject: id, channel: '#all', replyCount: 0, lastAt: 0 });
    }
  }
  return items.sort((a, b) => (b.lastAt - a.lastAt) || a.id.localeCompare(b.id));
}

export function draftKeyFor(channel: string, dmAgent: string, scopeRepo = ''): string {
  const scope = scopeRepo.trim();
  const base = dmAgent.trim() ? `dm:${dmAgent.trim()}` : `chan:${channel || '#all'}`;
  return scope ? `${base}\0${scope}` : base;
}

export function parseChannelDraftKey(key: string): { rawChan: string; rawScope: string } | null {
  let inner = key;
  if (inner.startsWith('collision:')) {
    const colSep = inner.indexOf('\0');
    if (colSep <= 'collision:'.length) return null;
    inner = inner.slice(colSep + 1);
  }
  if (!inner.startsWith('chan:')) return null;
  const rest = inner.slice('chan:'.length);
  const scopeSep = rest.indexOf('\0');
  if (scopeSep >= 0) {
    return { rawChan: rest.slice(0, scopeSep), rawScope: rest.slice(scopeSep + 1) };
  }
  return { rawChan: rest, rawScope: '' };
}

export function composerTargetFor(
  channel: string,
  dmAgent: string,
  scopeRepo = '',
): { to: string; repo: string; label: string } {
  const dm = dmAgent.trim();
  if (dm) return { to: dm, repo: scopeRepo.trim(), label: `@${dm}` };
  const sel = parseChannelSelection(channel);
  if (sel.kind === 'broadcasts') return { to: '*', repo: scopeRepo.trim(), label: '#broadcasts' };
  if (sel.kind === 'repo') {
    return {
      to: '*',
      repo: sel.repo,
      label: sel.repo.startsWith('#') ? sel.repo : `#${sel.repo}`,
    };
  }
  return { to: '*', repo: scopeRepo.trim(), label: '#all' };
}

export function replyRecipientFor(thread: BoardThread): string {
  for (let i = thread.all.length - 1; i >= 0; i -= 1) {
    const from = String(thread.all[i].from_agent_id || '').trim();
    if (from && !HUMAN_IDS.has(from.toLowerCase())) return from;
  }
  const rootFrom = String(thread.root.from_agent_id || '').trim();
  if (rootFrom && !HUMAN_IDS.has(rootFrom.toLowerCase())) return rootFrom;
  if (isBroadcastMessage(thread.root)) return '*';
  return String(thread.root.to_agent_id || '').trim() || '*';
}

export function sortAgentsByPresence(agents: BoardAgent[]): BoardAgent[] {
  const rank = (kind: PresenceKind) => (kind === 'live_push' ? 0 : kind === 'watch' ? 1 : 2);
  return [...agents].sort((a, b) => {
    const diff = rank(presenceOf(a)) - rank(presenceOf(b));
    if (diff !== 0) return diff;
    return String(a.agent_id).localeCompare(String(b.agent_id));
  });
}

export function loadPinnedEntries(): { ids: string[]; meta: Record<string, PinnedThreadMeta> } {
  try {
    const raw = localStorage.getItem(PINNED_STORAGE_KEY) ?? localStorage.getItem(LEGACY_PINNED_STORAGE_KEY);
    if (!raw) return { ids: [], meta: {} };
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return { ids: [], meta: {} };
    const ids: string[] = [];
    const seen = new Set<string>();
    const meta: Record<string, PinnedThreadMeta> = {};
    for (const entry of parsed) {
      if (typeof entry === 'string') {
        const id = entry.trim();
        const key = savedThreadKey(id, '');
        if (!id || seen.has(key)) continue;
        seen.add(key);
        ids.push(id);
      } else if (entry && typeof entry === 'object' && typeof (entry as PinnedThreadMeta).id === 'string') {
        const m = entry as PinnedThreadMeta;
        const id = m.id.trim();
        const channel = String(m.channel || '#all');
        const key = savedThreadKey(id, channel);
        if (!id || seen.has(key)) continue;
        seen.add(key);
        ids.push(id);
        meta[id] = {
          id,
          subject: String(m.subject || id),
          channel,
          replyCount: Number.isFinite(Number(m.replyCount)) ? Number(m.replyCount) : 0,
          lastAt: Number.isFinite(Number(m.lastAt)) ? Number(m.lastAt) : 0,
        };
      }
    }
    return { ids, meta };
  } catch {
    return { ids: [], meta: {} };
  }
}

export function savePinnedEntries(ids: string[], meta: Record<string, PinnedThreadMeta>): void {
  try {
    const seen = new Set<string>();
    const out: PinnedThreadMeta[] = [];
    const metaByKey = new Map<string, PinnedThreadMeta>();
    for (const [k, v] of Object.entries(meta)) metaByKey.set(threadKeyOf(k), v);
    for (const rawId of ids) {
      const id = String(rawId || '').trim();
      const key = threadKeyOf(id);
      if (!id || seen.has(key)) continue;
      seen.add(key);
      out.push(metaByKey.get(key) || { id, subject: id, channel: '#all', replyCount: 0, lastAt: 0 });
    }
    localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify(out));
  } catch {
    // Ignore storage errors (private mode / quota).
  }
}

export function loadPinnedMap(): Map<string, PinnedThreadMeta> {
  const map = new Map<string, PinnedThreadMeta>();
  const put = (key: string, next: PinnedThreadMeta) => {
    const prev = map.get(key);
    if (!prev) {
      map.set(key, next);
      return;
    }
    map.set(key, {
      ...prev,
      ...next,
      replyCount: Math.max(prev.replyCount, next.replyCount),
      lastAt: Math.max(prev.lastAt, next.lastAt),
      subject: prev.subject || next.subject,
    });
  };
  try {
    const raw = localStorage.getItem(PINNED_STORAGE_KEY) ?? localStorage.getItem(LEGACY_PINNED_STORAGE_KEY);
    if (!raw) return map;
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return map;
    for (const entry of parsed) {
      if (typeof entry === 'string') {
        const id = entry.trim();
        if (!id) continue;
        // Preserve string-only legacy entries distinctly until live feed / overview resolution runs.
        const key = `legacy_id:\0${threadKeyOf(id)}`;
        put(key, { id, subject: id, channel: '#all', replyCount: 0, lastAt: 0 });
      } else if (entry && typeof entry === 'object' && typeof (entry as PinnedThreadMeta).id === 'string') {
        const m = entry as PinnedThreadMeta;
        const id = m.id.trim();
        if (!id) continue;
        const channel = String(m.channel || '#all');
        const hasExplicitRepo = typeof m.repo === 'string';
        const repo = hasExplicitRepo ? m.repo!.trim() : undefined;
        // Keep explicit repo pins and legacy channel-only pins (including '#all' vs '#broadcasts')
        // distinct at the storage boundary so ambiguous entries are not discarded before overview
        // aliases are loaded and resolved.
        const key = hasExplicitRepo
          ? `repo:${threadKeyOf(repo)}\0${threadKeyOf(id)}`
          : `legacy_chan:${threadKeyOf(channel)}\0${threadKeyOf(id)}`;
        const meta: PinnedThreadMeta = {
          id,
          subject: String(m.subject || id),
          channel,
          replyCount: Number.isFinite(Number(m.replyCount)) ? Number(m.replyCount) : 0,
          lastAt: Number.isFinite(Number(m.lastAt)) ? Number(m.lastAt) : 0,
        };
        if (hasExplicitRepo) meta.repo = repo;
        if (m.repoConfirmed === true) meta.repoConfirmed = true;
        put(key, meta);
      }
    }
  } catch {
    // Ignore storage errors.
  }
  return map;
}

export function savePinnedMap(map: Map<string, PinnedThreadMeta>): void {
  try {
    // Preserve unresolved legacy string-only pins as strings so saving unrelated pins
    // does not turn them into channel objects that lose cross-repo ID-only lookup on reload.
    const out: Array<string | PinnedThreadMeta> = [];
    for (const [key, item] of map.entries()) {
      if (key.startsWith('legacy_id:\0')) {
        out.push(item.id);
      } else {
        out.push(item);
      }
    }
    localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify(out));
  } catch {
    // Ignore storage errors (private mode / quota).
  }
}

export function loadPinnedIds(): string[] {
  return loadPinnedEntries().ids;
}

export function savePinnedIds(ids: string[]): void {
  const existing = loadPinnedEntries().meta;
  savePinnedEntries(ids, existing);
}

export function loadDensity(): DensityMode {
  try {
    const raw = localStorage.getItem(DENSITY_STORAGE_KEY) ?? localStorage.getItem(LEGACY_DENSITY_STORAGE_KEY);
    return raw === 'compact' ? 'compact' : 'comfortable';
  } catch {
    return 'comfortable';
  }
}

export function saveDensity(mode: DensityMode): void {
  try {
    localStorage.setItem(DENSITY_STORAGE_KEY, mode);
  } catch {
    // Ignore storage errors.
  }
}

// Shared message helpers retained from the pre-promotion Messages page.
export function buildAgentsPath(ctx: any): string {
  const repo = ctx?.state?.repo || '';
  const repoQS = repo ? '&repo=' + encodeURIComponent(repo) : '';
  return '/api/agents?view=now&limit=300' + repoQS;
}

export function isAgentLive(agent: any): boolean {
  return Boolean(agent && (agent.push_connected || agent.watch_connected || agent.connected));
}

export function dedupeAgents(agents: any[]): any[] {
  const seen = new Set<string>();
  const out: any[] = [];
  for (const a of Array.isArray(agents) ? agents : []) {
    const id = String(a?.agent_id || '').trim();
    if (!id || seen.has(id)) continue;
    seen.add(id);
    out.push(a);
  }
  return out;
}

export function formatSendReceipt(res: any): string {
  if (!res || typeof res !== 'object') return 'Sent.';
  if (res.delivery_mode === 'live_push' || Number(res.pushed_live_count || 0) > 0) {
    const n = Number(res.pushed_live_count || 1);
    return `Sent · live push (${n})`;
  }
  if (res.delivery_mode === 'piggyback') return 'Sent · piggyback';
  return 'Sent · queued';
}

export function matchesSearch(msg: any, needle: string): boolean {
  if (!needle) return true;
  const fields = [
    msg.id,
    msg.from_agent_id,
    msg.to_agent_id,
    msg.subject,
    msg.body,
    msg.repo,
    msg.task_ref,
    msg.thread_id,
    msg.priority,
  ];
  for (const f of fields) {
    if (f && String(f).toLowerCase().includes(needle)) return true;
  }
  return false;
}

export function matchesActiveScopeFilters(msg: any, ctx: any, filters: any): boolean {
  if (!msg || typeof msg !== 'object') return false;
  const repo = String(ctx?.state?.repo || '').trim().toLowerCase();
  if (repo && String(msg.repo || '').trim().toLowerCase() !== repo) return false;
  const prio = String(filters.priority || 'all').trim().toLowerCase();
  if (prio && prio !== 'all' && String(msg.priority || 'normal').trim().toLowerCase() !== prio) return false;
  const agent = String(filters.agent || '').trim().toLowerCase();
  if (agent) {
    const from = String(msg.from_agent_id || '').trim().toLowerCase();
    const to = String(msg.to_agent_id || '').trim().toLowerCase();
    if (from !== agent && to !== agent) return false;
  }
  if (!filters.includeExpired && msg.expires_at && Number(msg.expires_at) > 0 && Number(msg.expires_at) * 1000 < Date.now()) {
    return false;
  }
  return true;
}

export function replySubject(msg: any): string {
  const subject = String(msg.subject || '').trim();
  if (/^re:\s*/i.test(subject)) return subject;
  return subject ? `Re: ${subject}` : 'Re: thread';
}

// Who acknowledges a message: the one that it is for, or the owner when it is for everybody.
export function ackAgent(msg: any): string {
  return msg.to_agent_id === '*' ? 'owner' : (String(msg.to_agent_id || '').trim() || 'owner');
}

// What the last column says about how a message got to its recipients.
export function deliveryOf(msg: any): { tone?: string; queued?: boolean; text: string; title: string } {
  const count = Number(msg.ack_count || 0);
  const acks = `${count} ${count === 1 ? 'ack' : 'acks'}`;
  const by = msg.ack_by && typeof msg.ack_by === 'object' ? Object.keys(msg.ack_by) : [];
  const title = by.length ? `Acked by: ${by.join(', ')}` : 'Not acknowledged yet';
  if (msg.delivery_mode === 'live_push' || Number(msg.pushed_live_count || 0) > 0) {
    return { tone: 'ok', text: `live (${Number(msg.pushed_live_count || 1)}) · ${acks}`, title };
  }
  if (msg.delivery_mode === 'piggyback') return { tone: 'info', text: `piggyback · ${acks}`, title };
  if (Number(msg.delivered_count || 0) > 0) return { tone: 'info', text: `sent (${msg.delivered_count}) · ${acks}`, title };
  return { queued: true, text: acks, title };
}
