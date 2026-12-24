// What agents, their names and their links are, for every page that shows them.
export const RUNS_EVERY_MS = 30_000;
export const SAFE_REPO_SLUG = /^[a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+$/i;

// One line of at most maxLen characters, cut at a word where possible.
export function clipLine(text: unknown, maxLen = 96): string {
  const s = String(text || '').trim().replace(/\s+/g, ' ');
  if (s.length <= maxLen) return s;
  const cut = s.slice(0, maxLen - 1);
  const sp = cut.lastIndexOf(' ');
  return (sp >= Math.floor(maxLen * 0.6) ? cut.slice(0, sp) : cut) + '…';
}

// The first sentence of a longer status text.
export function shortWork(text: unknown, maxLen = 96): string {
  const s = String(text || '').trim().replace(/\s+/g, ' ');
  return clipLine(s.split(/[!?;]\s|\.\s/, 1)[0], maxLen);
}

// Prompt wrappers have a "_" or "-" in their name. A tag right after a word is
// code, such as Vec<T>, so it stays. Closing tags and simple formatting go too.
const PROMPT_TAG = /<\/[a-z_][\w-]*\s*>|(?<!\w)<[a-z]+[-_][\w-]*(?:\s+[\w-]+=[^<>]*)?\s*\/?>|(?<!\w)<(?:a|b|br|code|em|i|p|pre|strong|system|user)(?:\s+[\w-]+=[^<>]*)?\s*\/?>/gi;
// Titles are clipped with "..." or "…", which can cut a tag in half.
const CLIPPED_TAG = /(?:<\/|(?<!\w)<)[a-z_][\w-]*(?:\.\.\.|…)?$/i;

// Session titles can hold raw prompt markup. Keep only the words a person wrote.
export function cleanAgentTitle(text: unknown, maxLen?: number): string {
  return clipLine(String(text || '')
    .replace(/<ADDITIONAL_METADATA>[\s\S]*?(?:<\/ADDITIONAL_METADATA>|$)/gi, ' ')
    .replace(PROMPT_TAG, ' ')
    .trim()
    .replace(CLIPPED_TAG, ' '), maxLen);
}

export function headlineForAgent(agent: any): string {
  if (!agent || typeof agent !== 'object') return 'Agent';
  return (
    String(agent.lane || '').trim() ||
    shortWork(agent.current_work) ||
    cleanAgentTitle(agent.display_name) ||
    String(agent.agent_id || '').trim() ||
    'Agent'
  );
}

// Opens the runs of an agent. A short session ID, such as "default", is a placeholder.
export function runLink(agent: any, currentWindow: string, nowSec = Date.now() / 1000) {
  const sessionId = String(agent?.session_id || '').trim();
  const age = nowSec - Number(agent?.last_seen_at || nowSec);
  const hours = ({ '15m': 0.25, '1h': 1, '24h': 24, '7d': 168 } as Record<string, number>)[currentWindow] || 720;
  return {
    repo: '',
    search: sessionId.length >= 16 ? sessionId : '',
    window: age <= hours * 3600 ? currentWindow : age <= 86400 ? '24h' : age <= 7 * 86400 ? '7d' : '30d',
    params: { agent: agent?.agent_id || '' },
  };
}

// Opens the traces of an agent. Its session can have worked in any repo. The server
// knows the sessions of an agent, also if the traces write them in another letter case.
export function tracesLink(agent: any, run?: any) {
  return {
    subview: 'traces',
    repo: '',
    search: '',
    params: agent?.agent_id
      ? { session_id: '', agent_id: agent.agent_id }
      : { session_id: run?.trace_session_id || agent?.session_id || '', agent_id: '' },
  };
}

export function shortModel(model: unknown): string {
  const raw = String(model || '').trim();
  if (!raw) return '';
  return raw
    .replace(/^claude-/i, '')
    .replace(/^models\//i, '')
    .replace(/-\d{8}$/, '');
}

function transportName(agent: any): string {
  const transports = Array.isArray(agent?.push_transports)
    ? agent.push_transports.map((t: unknown) => String(t || '').toLowerCase())
    : [];
  if (agent?.watch_connected || transports.includes('watch')) return 'live · watch';
  if (agent?.push_connected || transports.includes('sse') || agent?.delivery_channel === 'live_push') return 'live · sse';
  return 'piggyback';
}

export function formatTransportBadge(agent: any): string {
  return transportName(agent).startsWith('live') ? 'Live' : 'On next call';
}

export function transportTitle(agent: any): string {
  const name = transportName(agent);
  return name.startsWith('live')
    ? `Messages reach this agent right away (${name})`
    : `Messages arrive with this agent's next tool call (${name})`;
}

export function hasFollowUps(agent: any): boolean {
  return Boolean(
    agent?.has_follow_ups ||
    (Array.isArray(agent?.next_steps) && agent.next_steps.some((s: unknown) => String(s || '').trim())),
  );
}

export function classifyAgent(agent: any): { bucket: string; label: string; tone: string } {
  const raw = String(agent?.activity_state || agent?.status || '').trim().toLowerCase();
  const connected = Boolean(agent?.push_connected || agent?.watch_connected);
  if (raw === 'blocked' || raw === 'error' || raw === 'failed') {
    return { bucket: 'blocked', label: 'Blocked', tone: 'danger' };
  }
  if (raw === 'working' || raw === 'running' || raw === 'active') {
    return { bucket: 'working', label: 'Working', tone: 'ok' };
  }
  if (raw === 'waiting' || raw === 'queued') {
    return { bucket: 'waiting', label: 'Waiting', tone: 'warn' };
  }
  return {
    bucket: 'idle',
    label: connected ? 'Idle / connected' : 'Idle',
    tone: connected ? 'info' : 'neutral',
  };
}

export function buildAgentTree(agents: any[]): { agent: any; children: any[] }[] {
  const list = Array.isArray(agents) ? agents.filter((a) => a && typeof a === 'object') : [];
  const byAgentID = new Map<string, any>();
  const bySessionID = new Map<string, any>();
  for (const a of list) {
    if (a.agent_id) byAgentID.set(a.agent_id, a);
    if (a.session_id) bySessionID.set(a.session_id, a);
  }

  const childrenByParent = new Map<string, any[]>();
  const attachedChildren = new Set<any>();

  for (const a of list) {
    let parent: any = null;
    if (a.parent_agent_id && byAgentID.has(a.parent_agent_id) && byAgentID.get(a.parent_agent_id) !== a) {
      parent = byAgentID.get(a.parent_agent_id);
    } else if (a.parent_session_id && bySessionID.has(a.parent_session_id) && bySessionID.get(a.parent_session_id) !== a) {
      parent = bySessionID.get(a.parent_session_id);
    }
    if (parent) {
      const key = parent.agent_id || parent.session_id;
      if (!childrenByParent.has(key)) childrenByParent.set(key, []);
      childrenByParent.get(key)!.push(a);
      attachedChildren.add(a);
    }
  }

  const placed = new Set<any>();

  function collectDescendants(parentAgent: any, depth: number, visitedObjs: Set<any>, visitedIds: Set<string>, out: any[]) {
    const parentKey = parentAgent.agent_id || parentAgent.session_id || '';
    const direct = childrenByParent.get(parentKey) || [];
    for (const child of direct) {
      if (visitedObjs.has(child)) continue;
      if ((child.agent_id && visitedIds.has(child.agent_id)) || (child.session_id && visitedIds.has(child.session_id))) continue;
      visitedObjs.add(child);
      if (child.agent_id) visitedIds.add(child.agent_id);
      if (child.session_id) visitedIds.add(child.session_id);
      placed.add(child);
      out.push({
        ...child,
        _depth: depth,
        _parentId: parentKey,
      });
      collectDescendants(child, depth + 1, visitedObjs, visitedIds, out);
    }
    if (Array.isArray(parentAgent.subagent_children)) {
      for (const link of parentAgent.subagent_children) {
        if (!link || typeof link !== 'object') continue;
        if ((link.agent_id && visitedIds.has(link.agent_id)) || (link.session_id && visitedIds.has(link.session_id))) continue;
        if (link.agent_id) visitedIds.add(link.agent_id);
        if (link.session_id) visitedIds.add(link.session_id);
        out.push({
          agent_id: link.agent_id || link.session_id || 'subagent',
          session_id: link.session_id || '',
          subagent_role: link.role || '',
          parent_agent_id: parentAgent.agent_id || '',
          parent_session_id: parentAgent.session_id || '',
          status: 'working',
          _linkOnly: true,
          _depth: depth,
          _parentId: parentKey,
        });
      }
    }
  }

  const roots: { agent: any; children: any[] }[] = [];
  const pushRoot = (a: any) => {
    const visitedObjs = new Set([a]);
    const visitedIds = new Set<string>();
    if (a.agent_id) visitedIds.add(a.agent_id);
    if (a.session_id) visitedIds.add(a.session_id);
    placed.add(a);
    const kids: any[] = [];
    collectDescendants(a, 1, visitedObjs, visitedIds, kids);
    roots.push({ agent: a, children: kids });
  };

  for (const a of list) {
    if (attachedChildren.has(a)) continue;
    pushRoot(a);
  }
  // Cycle fallback: preserve any agents stuck in a parent cycle without dropping them.
  for (const a of list) {
    if (placed.has(a)) continue;
    pushRoot(a);
  }
  // Sort roots by operational urgency: blocked / stale-lease first, then working, waiting, idle.
  const urgencyRank = (node: { agent: any }) => {
    const a = node.agent || {};
    const bucket = classifyAgent(a).bucket;
    const hasStaleLease = Number(a.stale_lease_count || 0) > 0
      || (Array.isArray(a.leases) && a.leases.some((l: any) => l && l.stale));
    if (bucket === 'blocked' || hasStaleLease) return 0;
    if (bucket === 'working') return 1;
    if (bucket === 'waiting') return 2;
    return 3;
  };
  roots.sort((x, y) => urgencyRank(x) - urgencyRank(y));
  return roots;
}

export function matchesAgentSearch(agent: any, query: unknown): boolean {
  const q = String(query || '').trim().toLowerCase();
  if (!q) return true;
  if (!agent || typeof agent !== 'object') return false;
  const cls = classifyAgent(agent);
  const transport = formatTransportBadge(agent);
  const fields = [
    agent.agent_id,
    agent.display_name,
    agent.repo,
    agent.active_repo,
    agent.lane,
    agent.current_work,
    agent.work_summary,
    agent.task_ref,
    agent.branch,
    agent.host,
    agent.model,
    agent.subagent_role,
    cls.bucket,
    cls.label,
    transport,
    transportName(agent),
    ...(Array.isArray(agent.next_steps) ? agent.next_steps : []),
  ];
  const hay = fields.filter(Boolean).join(' ').toLowerCase();
  return q.split(/\s+/).every((tok) => hay.includes(tok));
}

export function buildLiveAgentsURL(repo = ''): string {
  const sp = new URLSearchParams();
  sp.set('view', 'now');
  sp.set('limit', '300');
  if (repo) sp.set('repo', repo);
  return '/api/agents?' + sp.toString();
}

export function buildInactiveAgentsURL(win = '24h', repo = ''): string {
  const sp = new URLSearchParams();
  sp.set('state', 'inactive');
  if (win) sp.set('window', win);
  sp.set('limit', '100');
  if (repo) sp.set('repo', repo);
  return '/api/agents?' + sp.toString();
}

export function buildCheckpointsURL(win = '24h', repo = ''): string {
  const sp = new URLSearchParams();
  sp.set('status', 'done');
  sp.set('limit', '101');
  if (win && win !== 'all') sp.set('window', win);
  if (repo) sp.set('repo', repo);
  return '/api/turns?' + sp.toString();
}

export function filterCheckpoints(
  items: any[],
  { withMeasurements = false, subsystem = 'all', search = '' }: { withMeasurements?: boolean; subsystem?: string; search?: string } = {},
): any[] {
  const q = String(search || '').trim().toLowerCase();
  const tokens = q ? q.split(/\s+/) : [];
  return (Array.isArray(items) ? items : []).filter((item) => {
    if (withMeasurements && (!item.measurements || item.measurements.length === 0)) return false;
    if (subsystem && subsystem !== 'all' && item.subsystem !== subsystem) return false;
    if (tokens.length > 0) {
      const t = item.turn || {};
      const hay = [
        item.project,
        item.subsystem,
        item.component,
        item.issue,
        item.title,
        item.report,
        t.agent_id,
        t.branch,
        t.head_sha,
        t.task_ref,
        ...(Array.isArray(item.measurements) ? item.measurements : []),
      ].filter(Boolean).join(' ').toLowerCase();
      if (!tokens.every((tok) => hay.includes(tok))) return false;
    }
    return true;
  });
}
