// Rules of the Messages page.
export const PAGE_SIZE = 30;
export const MAX_RAIL_LIVE_AGENTS = 8;
export const BODY_PREVIEW_MAX = 160;

export function buildMessagesPath(ctx: any, f: any): string {
  const st = ctx?.state || {};
  const params = new URLSearchParams();
  params.set('limit', '100');
  params.set('include_total', 'false');
  if (st.repo) params.set('repo', st.repo);
  if (f.priority && f.priority !== 'all') params.set('priority', f.priority);
  if (f.agent && f.agent.trim()) params.set('agent_id', f.agent.trim());
  if (f.threadId && f.threadId.trim()) {
    params.set('thread_id', f.threadId.trim());
    params.set('preserve_root', 'true');
  }
  if (st.search && st.search.trim()) params.set('q', st.search.trim());
  if (st.window && st.window !== 'all') params.set('window', st.window);
  if (f.includeExpired) params.set('include_expired', 'true');
  return '/api/messages?' + params.toString();
}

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
