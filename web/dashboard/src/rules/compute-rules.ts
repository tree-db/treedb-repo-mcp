// What the Compute & Leases page says about hosts, waiting agents and leases.
import { relTime } from '../shared/format';

export const LEASE_STATUS_OPTIONS = ['open', 'active', 'stale', 'overridden', 'released', 'all'];
export const FREED = 'Expired or missed affirmation; slot already freed. Auto-clears during maintenance 24h after original expiry.';
export const FREED_ALL = FREED.replace('slot already', 'slots already');
export const UNLOCKED = 'Expired without explicit release; lock already freed. Auto-clears after 24h.';

const list = (value: unknown): any[] => (Array.isArray(value) ? value : []);
const lower = (value: unknown) => String(value || '').toLowerCase();

export function fmtSec(sec: number | string | null | undefined): string {
  const v = Math.max(0, Math.round(Number(sec || 0)));
  if (v < 60) return `${v}s`;
  if (v < 3600) {
    const m = Math.floor(v / 60);
    const s = v % 60;
    return s > 0 ? `${m}m ${s}s` : `${m}m`;
  }
  const h = Math.floor(v / 3600);
  const m = Math.floor((v % 3600) / 60);
  return m > 0 ? `${h}h ${m}m` : `${h}h`;
}

export function waitDurationSec(createdAt: number | string | null | undefined): number {
  const ts = Number(createdAt || 0);
  if (!Number.isFinite(ts) || ts <= 0) return 0;
  const sec = ts > 1e12 ? ts / 1000 : ts;
  return Math.max(0, Math.floor(Date.now() / 1000 - sec));
}

export function hostStatusTone(status: unknown): string {
  return ({ active: 'ok', draining: 'warn', offline: 'danger' } as Record<string, string>)[lower(status)] || 'neutral';
}

export function effectiveStateTone(state: unknown): string {
  switch (lower(state)) {
    case 'ready': return 'badge-ok';
    case 'busy': return 'badge-info';
    case 'bench_lock':
    case 'draining': return 'badge-warn';
    case 'overloaded':
    case 'unreachable':
    case 'offline':
    case 'expired': return 'badge-danger';
    default: return '';
  }
}

export function swapToneClass(swap: unknown): string {
  return ({ critical: 'badge-danger', warn: 'badge-warn', normal: 'badge-ok' } as Record<string, string>)[lower(swap)] || '';
}

export function matchesNeedle(needle: string, fields: unknown[]): boolean {
  if (!needle) return true;
  return fields.flat().some((f) => f !== undefined && f !== null && String(f).toLowerCase().includes(needle));
}

export function matchesHost(needle: string, hs: any): boolean {
  const h = hs.host || {};
  const leases = [...list(hs.active_leases), ...list(hs.stale_leases)];
  return matchesNeedle(needle, [
    h.host_id, h.ssh_target, h.os, h.arch, h.kind, h.status, h.notes, h.tags, hs.effective_state,
    ...leases.flatMap((l) => [l.holder_agent_id, l.workload, l.repo, l.task_ref, l.lease_id, l.state]),
  ]);
}

export function matchesWaiting(needle: string, item: any): boolean {
  return matchesNeedle(needle, [
    item.agent_id, item.waiter_id, item.host_id || 'auto', item.workload, item.repo, item.task_ref, item.isOffer ? 'pending_ack offer' : 'queued',
  ]);
}

export function matchesLease(needle: string, l: any): boolean {
  return matchesNeedle(needle, [l.resource, l.repo, l.holder_agent_id, l.branch, l.task_ref, l.summary, l.state, l.lease_id, l.holder_host]);
}

export function poolTotals(snap: any) {
  const hosts = list(snap.hosts);
  const sum = (own: unknown, of: (hs: any) => number) => (own != null ? Number(own) : hosts.reduce((all, hs) => all + of(hs), 0));
  return {
    slots: sum(snap.total_slots, (hs) => Number(hs?.host?.max_slots || 0)),
    used: sum(snap.used_slots, (hs) => Number(hs?.used_slots || 0)),
    active: sum(snap.active_leases, (hs) => list(hs?.active_leases).length),
    stale: sum(snap.stale_leases, (hs) => list(hs?.stale_leases).length),
  };
}

export function specsOf(hs: any): string {
  const host = hs.host || {};
  return [
    host.cores && `${host.cores} cores`,
    host.mem_total_gb && `${Number(host.mem_total_gb).toFixed(0)} GiB RAM`,
    [host.os, host.arch].filter(Boolean).join('/'),
    host.kind,
    hs.recommended_go_p && `-p ${hs.recommended_go_p}`,
    host.ssh_target,
  ].filter(Boolean).join(' · ') || '—';
}

// How long a lease of a host still counts, and the look of that text.
export function leaseTiming(lease: any, isStale?: boolean) {
  const state = lower(lease.state || (isStale ? 'stale' : 'active'));
  if (isStale || lease.is_stale || state === 'stale') return { stale: true, tone: 'tabular', title: FREED, text: `abandoned ${fmtSec(lease.stale_for_sec)}` };
  if (state === 'pending_ack') return { offer: true, tone: 'badge-info tabular', text: `offer ${fmtSec(lease.ack_in_sec)} left` };
  if (Number(lease.affirm_in_sec) > 0) return { tone: 'tabular', title: 'Next 20m affirm check-in', text: `affirm in ${fmtSec(lease.affirm_in_sec)}` };
  if (Number(lease.affirm_deadline) > 0) return { tone: 'badge-warn tabular', title: 'Affirm check-in overdue', text: 'affirm overdue' };
  if (Number(lease.expires_in_sec) > 0) return { tone: 'tabular', text: `ttl ${fmtSec(lease.expires_in_sec)}` };
  return { tone: '', text: state };
}

export const taskOf = (item: any) => [item.repo, item.task_ref].filter(Boolean).join(' · ') || '—';

function collectPendingOffers(snap: any) {
  return list(snap?.hosts).flatMap((hs) => list(hs?.active_leases).filter((l) => lower(l?.state) === 'pending_ack').map((l) => ({
    isOffer: true,
    state: 'pending_ack',
    lease_id: l.lease_id,
    waiter_id: l.pending_waiter_id || l.lease_id,
    agent_id: l.holder_agent_id,
    host_id: l.host_id || hs.host?.host_id || '',
    workload: l.workload,
    repo: l.repo || '',
    task_ref: l.task_ref || '',
    slots: l.slots || 1,
    exclusive: Boolean(l.exclusive),
    ack_in_sec: Number(l.ack_in_sec || 0),
    created_at: l.created_at || 0,
  })));
}

// Who waits for a host. A host that is offered to an agent can be in the list, or only be a lease of the host.
export function waitingFor(snap: any) {
  const offers = collectPendingOffers(snap);
  const queue = list(snap.waitlist);
  const offerOf = new Map(offers.map((o) => [o.waiter_id, o]));
  const queued = new Set(queue.map((w) => w.waiter_id));
  return {
    queued: queue.length,
    offers: offers.length,
    items: [
      ...offers.filter((o) => !queued.has(o.waiter_id)),
      ...queue.map((w, i) => {
        const offer = offerOf.get(w.waiter_id);
        return {
          ...w,
          queue_position: w.queue_position || i + 1,
          isOffer: Boolean(offer || lower(w.state) === 'pending_ack' || Number(w.ack_in_sec) > 0),
          ack_in_sec: offer ? offer.ack_in_sec : Number(w.ack_in_sec || 0),
          lease_id: offer ? offer.lease_id : w.lease_id,
        };
      }),
    ],
  };
}

// The hosts that an agent would take.
export function targetOf(item: any): string {
  let target = item.host_id || list(item.host_ids).join('|');
  if (!target && list(item.require_tags).length) target = `tags:${item.require_tags.join('&')}`;
  if (!target && list(item.require_any_tags).length) target = `any-tag:${item.require_any_tags.join('|')}`;
  return `${target || 'auto'}${list(item.exclude_hosts).length ? ` (-${item.exclude_hosts.join(',')})` : ''}`;
}

export const isAbandoned = (lease: any) => lower(lease.state) === 'stale' || Boolean(lease.is_stale);

export function leasesPath({ status, repo, holder }: { status: string; repo: string; holder: string }, limit = 200): string {
  const query = new URLSearchParams({ status: status || 'open', limit: String(limit) });
  if (repo.trim()) query.set('repo', repo.trim());
  if (holder.trim()) query.set('agent_id', holder.trim());
  return `/api/leases?${query}`;
}

export function heldLeaseBadge(state: string): string {
  return ({ active: 'badge-ok', overridden: 'badge-info' } as Record<string, string>)[state] || '';
}

export function heldLeaseTiming(lease: any): string {
  const state = lower(lease.state);
  if (isAbandoned(lease)) return `not closed cleanly · ${fmtSec(lease.stale_for_sec)}`;
  if (state === 'active') return `expires in ${fmtSec(lease.expires_in_sec)}`;
  return lease.released_at ? `${state} ${relTime(lease.released_at)}` : state || '—';
}

export function heldLeaseFacts(lease: any): string {
  return [
    lease.branch ? `branch:${lease.branch}` : '',
    lease.task_ref || '',
    lease.holder_host ? `@${lease.holder_host}` : '',
    lease.heartbeat_count ? `${lease.heartbeat_count} hb` : '',
    lease.last_heartbeat_at ? `last ${relTime(lease.last_heartbeat_at)}` : '',
  ].filter(Boolean).join(' · ');
}
