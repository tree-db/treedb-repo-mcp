// What the Settings page says about alerts.

export const MUTES = [{ hours: 1, label: '1 hour' }, { hours: 8, label: '8 hours' }, { hours: 24, label: '1 day' }] as const;

export interface AlertRuleMeta {
  name: string;
  key: string;
  about: (r: any) => string;
}

export const RULES: Record<string, AlertRuleMeta> = {
  new_error: { name: 'New errors', key: 'new_errors', about: () => 'An error is seen for the first time, or again after it was resolved' },
  error_rate: { name: 'Error rate', key: 'error_rate_percent', about: (r) => (r.on ? `${r.limit}% or more of the steps of the last hour failed` : 'Too many steps of the last hour failed') },
  daily_cost: { name: 'Cost per day', key: 'daily_cost_usd', about: (r) => (r.on ? `The cost of a day (UTC) reaches $${Number(r.limit).toLocaleString('en-US')}` : 'The cost of a day is high') },
  quiet_run: { name: 'Quiet agents', key: 'quiet_runs', about: () => 'A working agent has had no model or tool event for 10 minutes' },
};

export const EXAMPLE = `[alerts]
webhook_url_env = "TREEDB_ALERT_WEBHOOK_URL"  # the variable that holds the address
format = "slack"                              # or "json"
error_rate_percent = 10
daily_cost_usd = 50
quiet_runs = true`;

// The place that an alert links to, from its address.
export function placeOf(path: string | null | undefined) {
  const { view, subview = '', window = '', ...params } = Object.fromEntries(new URLSearchParams(path || ''));
  return view ? { view, subview, window: window || undefined, repo: '', params } : null; // alerts cover all repos
}

// What became of a message.
export function outcomeOf(d: any, now = Date.now()) {
  if (d.state === 'sent') return { label: 'Sent', badge: 'badge-ok', detail: d.attempts > 1 ? `after ${d.attempts} attempts` : '' };
  if (d.state === 'muted') return { label: 'Muted', badge: '', detail: 'Not sent' };
  if (d.state === 'failed') return { label: 'Failed', badge: 'badge-danger', detail: `${d.error}${d.attempts > 1 ? `, ${d.attempts} attempts` : ''}` };
  const next = Math.ceil((d.next_at * 1000 - now) / 60_000);
  return { label: 'Waiting', badge: '', detail: d.attempts > 0 ? `${d.error}, next attempt ${next > 1 ? `in ${next} minutes` : 'soon'}` : '' };
}

export function ruleName(id: string): string {
  return RULES[id]?.name || id;
}

// Rules whose data is not complete say nothing, so the page has to.
export function notesFor(data: any): string {
  if (!data.configured || data.problem || !data.incomplete?.length) return '';
  return `Not checked right now, because the data is not complete: ${data.incomplete.map(ruleName).join(', ')}.`;
}
