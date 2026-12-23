// The facts about an agent's session that its card shows: how long it runs, when it last
// did something, its errors, its cost and its pull requests. They come from /api/runs.
import { costCell, errorCell } from './run-rules.js';

const HOUR = 3600;
// An error this recent is marked.
const RECENT_ERROR = 15 * 60;
// A status text older than this may no longer be true.
const OLD_STATUS = 2 * HOUR;
const PR_LABEL = { open: 'open', merged: 'merged', closed: 'closed', reverted: 'reverted' };
const MAX_PRS = 2;
const MAX_RUN_PAGES = 5;

export const RUNS_URL = '/api/runs?window=24h&status=registered&limit=200';

export function duration(seconds) {
  const s = Math.max(0, Math.floor(Number(seconds) || 0));
  if (s < 60) return 'under 1 min';
  const min = Math.floor(s / 60);
  if (min < 60) return `${min} min`;
  const h = Math.floor(min / 60);
  if (h < 24) return min % 60 ? `${h} h ${min % 60} min` : `${h} h`;
  const d = Math.floor(h / 24);
  return h % 24 ? `${d} d ${h % 24} h` : `${d} d`;
}

const ago = (now, ts) => (now - ts < 60 ? 'just now' : `${duration(now - ts)} ago`);

const keyOf = (sessionId) => `session:${String(sessionId || '').trim().toLowerCase()}`;

// The run of each session, by the key that the server uses.
export function indexRuns(data) {
  return new Map((data?.runs || []).map((run) => [run.key, run]));
}

// Without a usable session ID, the server uses the name of the agent.
export function runOf(agent, runs) {
  const own = agent?.session_id ? runs?.get(keyOf(agent.session_id)) : null;
  return own || runs?.get(`agent:${String(agent?.agent_id || '').trim().toLowerCase()}`) || null;
}

// Reads the runs of all registered agents. The server sends at most 200 at once.
export async function fetchRuns(api, signal) {
  const first = await api.get(RUNS_URL, { signal });
  const runs = [...(first?.runs || [])];
  for (let page = 1; page < MAX_RUN_PAGES && runs.length < Number(first?.total || 0); page++) {
    const next = await api.get(`${RUNS_URL}&until=${encodeURIComponent(first.until || '')}&offset=${runs.length}`, { signal });
    if (!next?.runs?.length) break;
    runs.push(...next.runs);
  }
  return { ...first, runs };
}

// Why a person may want to look at this agent now. Empty when nothing is wrong.
export function attention(agent, run, now = Date.now() / 1000) {
  const reasons = [];
  if (['blocked', 'error', 'failed'].includes(String(agent.activity_state || agent.status || '').toLowerCase())) reasons.push({ id: 'blocked', text: 'Blocked', tone: 'danger' });
  if (run?.quiet) reasons.push({ id: 'quiet', text: `No activity for ${duration(now - run.last_activity_at)}`, tone: 'warn' });
  const urgent = Number(agent.urgent_unread_count || 0);
  if (urgent > 0) reasons.push({ id: 'urgent', text: `${urgent} urgent ${urgent === 1 ? 'message' : 'messages'} unread`, tone: 'danger' });
  if (Number(agent.stale_lease_count || 0) > 0) reasons.push({ id: 'lease', text: 'Lease expired', tone: 'warn' });
  return reasons;
}

// How old the text about the current work is, if the server knows.
export function statusAge(agent, now = Date.now() / 1000) {
  const at = Number(agent.work_updated_at || 0);
  if (!at) return null;
  const old = now - at > OLD_STATUS;
  return { text: `Written ${ago(now, at)}${old ? ', may be out of date' : ''}`, old };
}

function errorFact(run, data, now) {
  const { count, text, title } = errorCell(run, data);
  const last = Number(run.last_error_at || 0);
  if (count === 0) {
    const states = ['traces', 'mcp_calls'].map((name) => data.sources?.find((s) => s.name === name)?.state);
    if (states.every((s) => s === 'complete')) return { value: 'None', title };
    if (states.every((s) => s !== 'complete' && s !== 'partial')) return { value: '—', title: 'Neither traces nor MCP calls could be read' };
    return { value: 'None found', title: 'Not everything was read, so there can be errors' };
  }
  const inTraces = { subview: 'traces', params: { session_id: run.trace_session_id || run.session_id, status: 'error' } };
  // Without the records of MCP calls, the server counts them from its own spans.
  const callsRead = ['complete', 'partial'].includes(data.sources?.find((s) => s.name === 'mcp_calls')?.state);
  const inCalls = callsRead || run.mcp_session_id
    ? { subview: 'sessions', params: { session_id: run.mcp_session_id || run.session_id } }
    : { subview: 'traces', params: { ...inTraces.params, client: 'treedb-mcp' } };
  const both = run.trace_errors > 0 && run.mcp_errors > 0;
  const what = run.last_error_tool ? `${run.last_error_tool} failed` : run.last_error_type;
  return {
    value: text,
    title,
    note: last ? `Last ${ago(now, last)}${what ? `: ${what}` : ''}` : '',
    tone: last && now - last < RECENT_ERROR ? 'danger' : '',
    // Traces and MCP calls are on two pages.
    open: both ? null : (run.trace_errors > 0 ? inTraces : inCalls),
    links: both ? [
      // No numbers: the traces can hold failed MCP calls too.
      { text: 'In traces', open: inTraces },
      { text: 'In MCP calls', open: inCalls },
    ] : null,
  };
}

function pullRequests(run, data) {
  const links = run.links || [];
  if (links.length === 0) {
    const src = data.outcome?.sources?.find((s) => s.name === 'pull_requests')?.state;
    return { value: src === 'complete' || src === 'partial' ? 'None known' : '—' };
  }
  const order = ['open', 'reverted', 'merged', 'closed'];
  const sorted = [...links].sort((a, b) => order.indexOf(a.state) - order.indexOf(b.state) || b.number - a.number);
  return {
    prs: sorted.slice(0, MAX_PRS).map((l) => ({
      text: `#${l.number}`,
      state: `${PR_LABEL[l.state] || l.state}${l.certain ? '' : '?'}`,
      title: `${l.repo}#${l.number}${l.certain ? '' : '. It is not certain that this run made it.'}`,
      url: /^https:\/\//.test(l.url || '') ? l.url : '',
    })),
    note: links.length > MAX_PRS ? `and ${links.length - MAX_PRS} more` : '',
  };
}

// The facts in the order of the card. state is loading, failed or ready.
export function agentFacts(agent, run, data, state, now = Date.now() / 1000) {
  const missing = state === 'loading' ? '…' : '—';
  const seen = Number(agent.last_seen_at || 0);
  const start = Math.min(...[run?.registered_at, run?.first_activity_at].filter((t) => t > 0));
  const active = Number(run?.last_activity_at || 0);
  const facts = [
    { id: 'running', label: 'Running for', value: Number.isFinite(start) ? duration(now - start) : missing, since: Number.isFinite(start) ? start : 0 },
    active
      ? { id: 'activity', label: 'Last activity', value: ago(now, active), since: active, note: agent.last_tool || '', tone: run.quiet ? 'warn' : '' }
      : { id: 'activity', label: 'Last seen', value: seen ? ago(now, seen) : '—', since: seen, note: agent.last_tool || '' },
  ];
  if (!run) {
    return [...facts,
      { id: 'errors', label: 'Errors, 24 h', value: missing },
      { id: 'cost', label: 'Cost, 24 h', value: missing },
      { id: 'prs', label: 'Pull requests', value: missing }];
  }
  const cost = costCell(run, data);
  return [...facts,
    { id: 'errors', label: 'Errors, 24 h', ...errorFact(run, data, now) },
    { id: 'cost', label: 'Cost, 24 h', value: cost.text.replace(/(\.\d\d)\d+/, '$1'), title: cost.title },
    { id: 'prs', label: 'Pull requests', ...pullRequests(run, data) }];
}
