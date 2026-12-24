// The rules of the Runs page: what its address means, what it asks for, how it words the numbers and
// what came out of a run. The cards of the Agents page use them too. The page itself is
// web/dashboard/src/pages/runs.tsx.

import { cleanAgentTitle } from './agent-rules';
import { costTitle, fmtCost } from './telemetry-format';

const PAGE_SIZE = 50;
export const WINDOWS: Record<string, number> = { '1h': 3600, '24h': 86400, '7d': 7 * 86400, '30d': 30 * 86400 };
export const STATUS: Record<string, [string, string]> = {
  working: ['Working', 'badge badge-ok'],
  blocked: ['Blocked', 'badge badge-danger'],
  done: ['Done', 'badge'],
  idle: ['Idle', 'badge'],
  inactive: ['Inactive', 'badge'],
};
export const NO_AGENT = 'No agent registered';
export const FILTERS = ['client', 'model', 'agent', 'status'] as const;

// The API lists runs for 1 hour to 30 days.
export function runsWindow(raw: string): { window: string; note: string } {
  if (raw === 'all') return { window: '30d', note: 'Runs window capped to 30d' };
  if (raw === '15m') return { window: '1h', note: 'Runs window widened to 1h' };
  return { window: WINDOWS[raw] ? raw : '24h', note: '' };
}

export const pageOf = (params?: Record<string, string>) => Math.max(1, Math.floor(Number(params?.page)) || 1);
export const isCustom = (params?: Record<string, string>) => Boolean(params?.since && params?.until);

export function buildRunsQuery(state: any): string {
  const p = state.params || {};
  const page = pageOf(p);
  const sp = new URLSearchParams();
  if (isCustom(p)) {
    sp.set('since', p.since);
    sp.set('until', p.until);
  } else {
    sp.set('window', runsWindow(state.window).window);
    // Later pages end where the first one did, so that new runs do not move them.
    if (page > 1 && p.end) sp.set('until', p.end);
  }
  if (state.repo) sp.set('repo', state.repo);
  for (const f of FILTERS) if (p[f]) sp.set(f, p[f]);
  if (state.search?.trim()) sp.set('q', state.search.trim());
  sp.set('limit', String(PAGE_SIZE));
  if (page > 1) sp.set('offset', String((page - 1) * PAGE_SIZE));
  return `/api/runs?${sp}`;
}

const shortID = (id: string) => (id.length > 13 ? `${id.slice(0, 13)}…` : id);

export function runTitle(run: any): string {
  const title = cleanAgentTitle(run.title);
  if (title) return title;
  if (run.session_id) return `Session ${shortID(run.session_id)}`;
  if (run.agents?.[0]?.registered) return run.agents[0].agent_id;
  if (run.mcp_session_id) return `MCP session ${shortID(run.mcp_session_id)}`;
  return `Trace ${shortID(run.trace_id || '')}`;
}

// The window to open a linked page with: the current one if it goes back far enough.
export function linkWindow(run: any, state: any, nowSec = Date.now() / 1000): string {
  const from = run.first_activity_at || run.last_seen_at || nowSec;
  const { window: current } = runsWindow(state.window);
  if (!isCustom(state.params) && !state.params?.end && WINDOWS[current] >= nowSec - from) return current;
  return Object.keys(WINDOWS).find((w) => WINDOWS[w] >= nowSec - from) || '30d';
}

export const plural = (n: number, one: string, many = `${one}s`) => `${Number(n).toLocaleString('en-US')} ${n === 1 ? one : many}`;

// What the list may be missing, one sentence per source.
export function sourceNotes(data: any, fmtTime: (t: any) => string): string[] {
  const notes: string[] = [];
  const add = (name: string, texts: Record<string, string>) => {
    const src = data.sources?.find((s: any) => s.name === name);
    const text = texts[src?.state];
    if (text) notes.push(text.replace('{time}', fmtTime(src.complete_since)));
  };
  add('traces', {
    partial: 'Partial data: not all traces before {time} were read. Runs can be missing, and costs and errors can be too low.',
    failed: 'Traces could not be read. Runs, costs and errors are missing.',
    missing: 'Traces are not set up on this server, so costs, tokens and trace errors are not known.',
  });
  add('mcp_calls', {
    partial: 'Partial data: not all MCP calls before {time} were read. Runs can be missing, and errors can be too low.',
    failed: 'MCP calls could not be read. Runs and errors are missing.',
    missing: 'MCP calls are not recorded on this server.',
    hidden: 'Your access does not include MCP calls.',
  });
  add('agents', {
    partial: 'Agents last seen before {time} are not included.',
    failed: 'Agents could not be read, so titles and statuses are missing.',
    missing: 'Coordination is not set up on this server, so no agent or status is known.',
    hidden: 'Your access does not include agents and their statuses.',
  });
  if (data.unlisted_mcp_calls > 0) notes.push(`${plural(data.unlisted_mcp_calls, 'MCP call names', 'MCP calls name')} no session and ${data.unlisted_mcp_calls === 1 ? 'is' : 'are'} not listed.`);
  return notes;
}

export const stateOf = (data: any, name: string) => data.sources?.find((s: any) => s.name === name)?.state;
const mayBeLow = (state: string | undefined) => state === 'partial' || state === 'failed';

// The sum of both kinds of errors, with a "+" when it can be too low.
export function errorCell(run: any, data: any) {
  const trace = Number(run.trace_errors || 0);
  const mcp = Number(run.mcp_errors || 0);
  const low = mayBeLow(stateOf(data, 'traces')) || mayBeLow(stateOf(data, 'mcp_calls'));
  return {
    count: trace + mcp,
    text: `${trace + mcp}${low ? '+' : ''}`,
    title: `${plural(trace, 'trace error')}, ${plural(mcp, 'failed MCP call')}${low ? '. Not everything was read, so there can be more.' : ''}`,
  };
}

export function costCell(run: any, data: any) {
  const low = mayBeLow(stateOf(data, 'traces'));
  if (run.cost_usd === undefined) return { text: '—', title: costTitle(0) };
  const text = run.cost_usd > 0 ? fmtCost(run.cost_usd, run.cost_estimated) : '$0.00';
  return {
    text: low ? `${text}+` : text,
    title: [run.cost_usd > 0 ? costTitle(run.cost_usd, run.cost_estimated) : 'Reported as zero', low && 'Not everything was read, so it can be more.'].filter(Boolean).join(' ') || null,
  };
}

// Everything that the list depends on, apart from the page.
export function scopeOf(state: any): string {
  const { page: _page, end: _end, ...filters } = state.params || {};
  return JSON.stringify([state.repo, state.window, state.search, Object.entries(filters).sort()]);
}

export const keepRange = (params?: Record<string, string>) => (isCustom(params) ? { since: params!.since, until: params!.until } : {});

export function rangeSeconds(from: string, to: string): { error?: string; since?: number; until?: number } {
  const [since, until] = [Date.parse(from), Date.parse(to)].map((ms) => Math.floor(ms / 1000));
  if (!Number.isFinite(since) || !Number.isFinite(until)) return { error: 'Enter both times.' };
  if (since >= until) return { error: 'The start must be before the end.' };
  return { since, until };
}

// The value a datetime-local field needs: local time without a zone. An address has
// Unix seconds or an ISO time, as the API does.
export function localInput(time: string | number): string {
  const d = new Date(/^\d+$/.test(String(time)) ? Number(time) * 1000 : time);
  if (Number.isNaN(d.getTime())) return '';
  const two = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${two(d.getMonth() + 1)}-${two(d.getDate())}T${two(d.getHours())}:${two(d.getMinutes())}`;
}

// --- Outcomes ---

export const MAX_LINKS = 3;
export const MAX_NOTE = 60;
export const LINK_STATE: Record<string, [string, string]> = {
  merged: ['Merged', 'badge badge-ok'],
  open: ['Open', 'badge badge-info'],
  closed: ['Closed', 'badge'],
  reverted: ['Reverted', 'badge badge-danger'],
};
export const UNCERTAIN: Record<string, string> = {
  several_pull_requests: 'More than one pull request fits the branch of this run.',
  task_ref_only: 'Only the task of this run names it. The branch does not match.',
  close_time_not_known: 'It may have been closed before this run started.',
  not_all_read: 'Not all pull requests were read, so another one can fit too.',
};
export const RATING: Record<string, [string, string]> = { good: ['Good', 'badge badge-ok'], bad: ['Bad', 'badge badge-danger'] };

export const outcomeState = (data: any, name: string) => data.outcome?.sources?.find((s: any) => s.name === name)?.state;

export function findingsText(link: any, data: any): string {
  if (link.findings === undefined) return outcomeState(data, 'reviews') === 'failed' ? 'Review not known' : 'No review';
  const count = link.findings === 0 ? 'No findings' : plural(link.findings, 'finding');
  return link.findings_outdated ? `${count} (older commit)` : count;
}

// The numbers over all runs that match the filters.
export function outcomeNumbers(data: any): { label: string; value: string; detail: string }[] {
  const o = data.outcome;
  const out: { label: string; value: string; detail: string }[] = [];
  if (!o) return out;
  if (o.rated > 0) {
    out.push({
      label: 'Success rate',
      value: `${Number(((100 * o.good) / o.rated).toFixed(1))}%`,
      detail: `${o.good} good of ${plural(o.rated, 'rated run')}${data.total_partial ? '. Not all runs were read.' : ''}`,
    });
  }
  if (o.merged_prs > 0) {
    const known = o.merged_cost_usd !== undefined;
    const cost = known ? o.merged_cost_usd / o.merged_prs : 0;
    const without = o.merged_runs_without_cost || 0;
    out.push({
      label: 'Cost per merged pull request',
      value: !known ? 'Not known' : cost > 0 ? fmtCost(cost, o.cost_estimated) : '$0.00',
      detail: [
        `${plural(o.merged_prs, 'pull request')}, ${plural(o.merged_runs, 'run')}`,
        known && o.cost_estimated && 'Estimated',
        known && o.partial && 'Partial, the real number can differ',
        known && without > 0 && `${plural(without, 'run has', 'runs have')} no known cost`,
      ].filter(Boolean).join('. '),
    });
  }
  return out;
}

export function outcomeNotes(data: any): string[] {
  const o = data.outcome;
  if (!o) return [];
  const prMap: Record<string, string> = {
    partial: 'Not all registered turns or pull requests were read. Links can be missing or uncertain.',
    failed: 'Pull requests could not be read, so links are missing.',
    missing: 'Runs are not linked to pull requests on this server.',
    hidden: 'Your access does not include links to pull requests.',
  };
  const ratingMap: Record<string, string> = {
    failed: 'Ratings could not be read.',
    missing: 'Ratings are not available on this server.',
  };
  return [
    prMap[outcomeState(data, 'pull_requests')],
    ratingMap[outcomeState(data, 'ratings')],
    outcomeState(data, 'reviews') === 'failed' && 'Review findings could not be read.',
    o.repos_without_prs > 0 && `No pull request data for ${plural(o.repos_without_prs, 'repo')} that runs worked in, so links can be missing.`,
  ].filter(Boolean) as string[];
}

export const splitLabels = (text: string) => text.split(',').map((s) => s.trim()).filter(Boolean);
