// The rules of the Errors page: what its address means, what it asks for and how it words the
// numbers. The page itself is web/dashboard/src/pages/issues.tsx.

import { fmtLocalTime } from '../shared/format';
import { type ChartStepUnit, fillSteps } from './chart';

export const PAGE = 50;

export const FILTERS = [
  { id: 'unresolved', label: 'Unresolved', none: 'No unresolved errors in this period' },
  { id: 'new', label: 'New', none: 'No new errors in this period' },
  { id: 'returned', label: 'Returned', none: 'No resolved error came back in this period' },
  { id: 'open', label: 'Open', none: 'No open errors in this period' },
  { id: 'resolved', label: 'Resolved', none: 'No resolved errors in this period' },
  { id: 'all', label: 'All', none: 'No errors in this period' },
] as const;

export const STATES: Record<string, { label: string; badge: string; about: string }> = {
  new: { label: 'New', badge: 'badge-danger', about: 'Seen for the first time in this period' },
  returned: { label: 'Returned', badge: 'badge-danger', about: 'Seen again after it was resolved' },
  open: { label: 'Open', badge: '', about: 'Not resolved' },
  resolved: { label: 'Resolved', badge: 'badge-ok', about: 'Not seen since it was resolved' },
};

export const NAMES = [
  { key: 'agents', one: 'agent', title: 'Agents', param: 'agent_id' },
  // The page's own repo filter is a list of known repos, so repos are not links.
  { key: 'repos', one: 'repo', title: 'Repos', param: '' },
  { key: 'clients', one: 'client', title: 'Clients', param: 'client' },
] as const;

export const count = (n: unknown) => Number(n || 0).toLocaleString('en-US');

// What the address asks for. An open issue keeps the filter and page of the list.
export function placeFrom(params: Record<string, string> = {}) {
  const page = Number(params.page);
  return {
    issue: String(params.issue || ''),
    filter: FILTERS.some((f) => f.id === params.state) ? params.state : 'unresolved',
    page: Number.isInteger(page) && page > 1 ? page : 1,
  };
}

export function paramsFor({ issue = '', filter = 'unresolved', page = 1 }: { issue?: string; filter?: string; page?: number }): Record<string, string> {
  return {
    ...(filter === 'unresolved' ? {} : { state: filter }),
    ...(page > 1 ? { page: String(page) } : {}),
    ...(issue ? { issue } : {}),
  };
}

// The number of issues that each filter shows.
export function filterCount(counts: Record<string, number> | undefined, id: string): number {
  const all = ['new', 'returned', 'open', 'resolved'];
  const states = ({ unresolved: all.slice(0, 3), all } as Record<string, string[]>)[id] || [id];
  return states.reduce((sum, s) => sum + Number(counts?.[s] || 0), 0);
}

// Counts can be too low when a part of the period or some errors are left out.
export const isLow = (data: any) => !data.complete || data.other > 0;
export const showCount = (n: unknown, low: boolean) => `${count(n)}${low ? '+' : ''}`;

export function notesFor(data: any, period: { note?: string }): string {
  const notes: (string | undefined)[] = [period.note];
  if (!data.complete) {
    notes.push(data.steps?.length > 0
      ? `Numbers cover only ${fmtLocalTime(data.covered_from)} to ${fmtLocalTime(data.covered_to)}.`
      : 'This period could not be counted yet.');
  }
  if (data.other > 0) notes.push(`${count(data.other)} more errors are not listed, because there are too many different ones.`);
  if (isLow(data)) notes.push('A number with + can be higher.');
  if (!data.first_seen_complete) notes.push('Older data was not checked completely, so a new error can be shown as open.');
  if (data.grouped_by === 'error_type') notes.push('Message text is hidden for you, so errors are grouped by type.');
  return notes.filter(Boolean).join(' ');
}

// The trend with a gap for each step that was not covered.
export function trendSteps(data: { covered_to: string; steps?: string[]; step: ChartStepUnit }, trend: number[], period: { ms: number }) {
  const to = Date.parse(data.covered_to);
  const points = (data.steps || []).map((t, i) => ({ t, count: trend[i] }));
  return fillSteps(points, to - period.ms, to, data.step, (p) => p.count);
}

export function affected(issue: any, low = false): string[] {
  return NAMES.filter(({ key }) => issue[key]?.total > 0)
    .map(({ key, one }) => `${showCount(issue[key].total, low)} ${one}${issue[key].total === 1 && !low ? '' : 's'}`);
}

export const orEarlier = (issue: { first_seen_partial?: boolean }, text: string) => `${text}${issue.first_seen_partial ? ' or earlier' : ''}`;

export function apiPath(
  state: { repo?: string },
  period: { window: string },
  place: { issue?: string; filter: string; page: number },
  step: string,
): string {
  const sp = new URLSearchParams({ window: period.window, step });
  if (state.repo) sp.set('repo', state.repo);
  if (place.issue) return `/api/issues/${encodeURIComponent(place.issue)}?${sp}`;
  if (place.filter !== 'all') sp.set('state', place.filter);
  sp.set('limit', String(PAGE));
  sp.set('offset', String((place.page - 1) * PAGE));
  return `/api/issues?${sp}`;
}
