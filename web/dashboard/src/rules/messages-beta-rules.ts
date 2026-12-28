// Pure rules for the ?view=messages_beta (msgboard-inspired) dashboard view.
import { matchesSearch } from './message-rules';

export const PINNED_STORAGE_KEY = 'treedb.msg_beta.pinned_threads';
export const DENSITY_STORAGE_KEY = 'treedb.msg_beta.density';
export const BETA_FETCH_LIMIT = '200';
export const COMPACT_BODY_PREVIEW_MAX = 180;

export type DensityMode = 'comfortable' | 'compact';
export type PresenceKind = 'live_push' | 'watch' | 'offline';
export type SenderKind = 'human' | 'agent';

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
  channel: string;
  participants: string[];
  isBroadcast: boolean;
  hasUrgent: boolean;
}

export interface PinnedThreadMeta {
  id: string;
  subject: string;
  channel: string;
  replyCount: number;
  lastAt: number;
}

export interface BetaFilters {
  priority: string;
  includeExpired: boolean;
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

export function isBroadcastMessage(msg: Partial<BoardMessage>): boolean {
  return Boolean(msg.broadcast || msg.to_agent_id === '*');
}

export function channelOfMessage(msg: Partial<BoardMessage>): string {
  const repo = String(msg.repo || '').trim();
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

export function buildBetaMessagesPath(
  ctx: { state?: { repo?: string; window?: string; search?: string } },
  filters: BetaFilters,
): string {
  const st = ctx?.state || {};
  const params = new URLSearchParams();
  params.set('limit', BETA_FETCH_LIMIT);
  if (st.repo) params.set('repo', st.repo);
  if (filters.priority && filters.priority !== 'all') params.set('priority', filters.priority);
  if (st.search && st.search.trim()) params.set('q', st.search.trim());
  if (st.window && st.window !== 'all') params.set('window', st.window);
  if (filters.includeExpired) params.set('include_expired', 'true');
  return '/api/messages?' + params.toString();
}

export function buildChannels(messages: BoardMessage[], scopeRepo = ''): BoardChannel[] {
  let broadcastCount = 0;
  const repoCounts = new Map<string, number>();

  for (const m of messages) {
    if (isBroadcastMessage(m)) broadcastCount += 1;
    const repo = String(m.repo || '').trim();
    if (repo) repoCounts.set(repo, (repoCounts.get(repo) || 0) + 1);
  }

  const cleanScope = scopeRepo.trim();
  if (cleanScope && !repoCounts.has(cleanScope)) {
    repoCounts.set(cleanScope, 0);
  }

  const repoChannels: BoardChannel[] = [...repoCounts.entries()]
    .sort((a, b) => (b[1] - a[1]) || a[0].localeCompare(b[0]))
    .map(([repo, count]) => ({
      id: repo,
      label: repo,
      kind: 'repo',
      repo,
      count,
    }));

  return [
    { id: '#all', label: '#all', kind: 'all', count: messages.length },
    { id: '#broadcasts', label: '#broadcasts', kind: 'broadcasts', count: broadcastCount },
    ...repoChannels,
  ];
}

export function groupThreads(messages: BoardMessage[]): BoardThread[] {
  const buckets = new Map<string, BoardMessage[]>();
  for (const m of messages) {
    if (!m || !m.id) continue;
    const tid = threadIdOf(m);
    const list = buckets.get(tid);
    if (list) list.push(m);
    else buckets.set(tid, [m]);
  }

  const threads: BoardThread[] = [];
  for (const [id, list] of buckets.entries()) {
    const sorted = [...list].sort((a, b) => {
      const diff = msgTimestampMs(a) - msgTimestampMs(b);
      if (diff !== 0) return diff;
      return String(a.id).localeCompare(String(b.id));
    });
    const rootIdx = sorted.findIndex((m) => m.id === id);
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

    threads.push({
      id,
      root,
      replies,
      all: sorted,
      replyCount: replies.length,
      lastAt,
      channel: channelOfMessage(root),
      participants: [...participantsSet],
      isBroadcast,
      hasUrgent,
    });
  }

  return threads.sort((a, b) => (b.lastAt - a.lastAt) || b.id.localeCompare(a.id));
}

export function filterThreads(threads: BoardThread[], opts: ThreadFilterOpts): BoardThread[] {
  const channel = (opts.channel || '#all').trim();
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
    } else if (channel === '#broadcasts') {
      if (!t.isBroadcast) return false;
    } else if (channel && channel !== '#all') {
      const hasRepo = t.all.some((m) => String(m.repo || '').trim() === channel);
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
    channel: thread.channel,
    replyCount: thread.replyCount,
    lastAt: thread.lastAt,
  };
}

export function sortPinnedThreads(
  pinnedIds: string[],
  threadsById: Map<string, BoardThread>,
  metaById: Record<string, PinnedThreadMeta>,
): PinnedThreadMeta[] {
  const items: PinnedThreadMeta[] = [];
  for (const id of pinnedIds) {
    const live = threadsById.get(id);
    if (live) {
      items.push(pinnedMetaOf(live));
    } else if (metaById[id]) {
      items.push(metaById[id]);
    } else {
      items.push({ id, subject: id, channel: '#all', replyCount: 0, lastAt: 0 });
    }
  }
  return items.sort((a, b) => (b.lastAt - a.lastAt) || a.id.localeCompare(b.id));
}

export function draftKeyFor(channel: string, dmAgent: string, scopeRepo = ''): string {
  const scope = scopeRepo.trim();
  const base = dmAgent.trim() ? `dm:${dmAgent.trim()}` : `chan:${channel || '#all'}`;
  return scope ? `${base}@${scope}` : base;
}

export function composerTargetFor(
  channel: string,
  dmAgent: string,
  scopeRepo = '',
): { to: string; repo: string; label: string } {
  const dm = dmAgent.trim();
  if (dm) return { to: dm, repo: scopeRepo.trim(), label: `@${dm}` };
  if (channel === '#broadcasts') return { to: '*', repo: scopeRepo.trim(), label: '#broadcasts' };
  if (channel && channel !== '#all') return { to: '*', repo: channel, label: `#${channel}` };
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

export function loadPinnedIds(): string[] {
  try {
    const raw = localStorage.getItem(PINNED_STORAGE_KEY);
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    return [...new Set(parsed.map((v) => String(v || '').trim()).filter(Boolean))];
  } catch {
    return [];
  }
}

export function savePinnedIds(ids: string[]): void {
  try {
    localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([...new Set(ids)]));
  } catch {
    // Ignore storage errors (private mode / quota).
  }
}

export function loadDensity(): DensityMode {
  try {
    return localStorage.getItem(DENSITY_STORAGE_KEY) === 'compact' ? 'compact' : 'comfortable';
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
