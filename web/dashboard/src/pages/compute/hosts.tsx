// The hosts, what runs on them, and the agents that wait for one.
import { relTime } from '@app/components.js';
import { effectiveStateTone, FREED_ALL, fmtSec, hostStatusTone, leaseTiming, matchesHost, matchesWaiting, poolTotals, specsOf, swapToneClass, targetOf, taskOf, waitDurationSec, waitingFor } from '@app/views/compute-rules.js';
import { EmptyState, namesOf } from '../../shared/parts';
import { ActButton, Confirm, useActs } from '../../shared/act';

export interface HostLease {
  lease_id: string;
  holder_agent_id?: string;
  workload?: string;
  repo?: string;
  task_ref?: string;
  slots?: number;
  exclusive?: boolean;
  state?: string;
  is_stale?: boolean;
}
export interface Host {
  host?: { host_id?: string; status?: string; max_slots?: number; tags?: string[]; notes?: string };
  effective_state?: string;
  exclusive_held?: boolean;
  used_slots?: number;
  active_leases?: HostLease[];
  stale_leases?: HostLease[];
  pressure?: { mem_avail_gb?: number; load1?: number; swap_pressure?: string; observed_at?: number };
  effective_mem_avail_gb?: number;
  unleased_load_warning?: string;
  probe_error?: string;
}
export interface Pool { hosts?: Host[]; waitlist?: object[] }
interface Waiting {
  waiter_id?: string;
  lease_id?: string;
  agent_id?: string;
  workload?: string;
  exclusive?: boolean;
  created_at?: number;
  queue_position?: number;
  ack_in_sec?: number;
  isOffer: boolean;
}

const RELEASE = '/api/compute/leases/release';

function LeaseActions({ lease, stale }: { lease: HostLease; stale?: boolean }) {
  const { act, question, ask } = useActs();
  const id = lease.lease_id;
  const about = `lease ${id}`;
  const body = { lease_id: id, agent_id: 'owner', force: !stale };
  if (stale) {
    return (
      <div className="compute-lease-actions">
        <ActButton about={about} action="release-compute-lease" data-lease-id={id} onPress={() => void act({ about, path: RELEASE, body, done: `Released stale compute lease ${id}`, failed: 'Failed to release stale lease' })}>Dismiss</ActButton>
      </div>
    );
  }
  if (question?.about === about && question.kind === 'lease') {
    return (
      <div className="compute-lease-actions inline-confirm">
        <Confirm about={about} text={`Force release ${lease.holder_agent_id}?`} action="confirm-release-compute-lease" opener="release-compute-lease" data={{ 'data-lease-id': id }}
          onPress={() => void act({ about, path: RELEASE, body, done: `Force-released compute lease ${id}`, failed: 'Failed to release compute lease', after: () => ask(null) })} />
      </div>
    );
  }
  return (
    <div className="compute-lease-actions">
      <ActButton about={about} action="release-compute-lease" data-lease-id={id} onPress={() => ask({ about, kind: 'lease' })}>Release</ActButton>
    </div>
  );
}

function LeaseRow({ lease, isStale }: { lease: HostLease; isStale: boolean }) {
  const { stale, offer, tone, title, text } = leaseTiming(lease, isStale);
  const task = taskOf(lease);
  return (
    <div className={`compute-lease-row${stale ? ' is-stale' : ''}${offer ? ' is-offer' : ''}`} data-lease-id={lease.lease_id}>
      <span className="badge compute-lease-workload">{lease.workload || 'custom'}</span>
      {lease.exclusive ? <span className="badge badge-warn compute-lease-excl">EXCL</span> : <span className="badge compute-lease-slots tabular">{`${lease.slots || 1}s`}</span>}
      <span className="compute-lease-agent mono" title={lease.lease_id}>{lease.holder_agent_id || '—'}</span>
      <span className="compute-lease-task muted" title={task}>{task}</span>
      <div className="compute-lease-timing"><span className={`badge ${tone}`.trim()} title={title}>{text}</span></div>
      <LeaseActions lease={lease} stale={stale} />
    </div>
  );
}

function HostActions({ id, active, leases }: { id: string; active: boolean; leases: number }) {
  const { act, question, ask } = useActs();
  const about = `host ${id}`;
  const status = active ? 'draining' : 'active';
  return (
    <div className="host-actions">
      <ActButton about={about} action="toggle-host-status" data-host-id={id} onPress={() => void act({ about, path: '/api/compute/hosts/status', body: { host_id: id, status }, done: `Host ${id} set to ${status}`, failed: `Failed to update ${id}` })}>
        {active ? 'Drain' : 'Activate'}
      </ActButton>
      {question?.about === about ? (
        <Confirm about={about} text={leases > 0 ? `Remove with ${leases} active?` : `Remove ${id}?`} action="confirm-remove-host" opener="remove-host" label="Confirm Remove" data={{ 'data-host-id': id }}
          onPress={() => void act({ about, path: '/api/compute/hosts/remove', body: { host_id: id }, done: `Removed host ${id}`, failed: `Failed to remove ${id}`, after: () => ask(null) })} />
      ) : <ActButton about={about} look="danger" action="remove-host" data-host-id={id} onPress={() => ask({ about, kind: 'host' })}>Remove</ActButton>}
    </div>
  );
}

function Pressure({ of: hs }: { of: Host }) {
  const p = hs.pressure;
  const free = hs.effective_mem_avail_gb ?? p?.mem_avail_gb;
  if (!p && !hs.unleased_load_warning && !hs.probe_error) return null;
  return (
    <div className="host-pressure-row">
      {p && free != null && <span className="pressure-chip tabular">{`avail ${Number(free).toFixed(1)} GiB`}</span>}
      {p?.load1 != null && <span className="pressure-chip tabular">{`load1 ${Number(p.load1).toFixed(2)}`}</span>}
      {p?.swap_pressure && <span className={`badge ${swapToneClass(p.swap_pressure)}`.trim()}>{`swap ${p.swap_pressure}`}</span>}
      {p?.observed_at ? <span className="pressure-chip muted">{`probe ${relTime(p.observed_at)}`}</span> : null}
      {hs.unleased_load_warning && <span className="badge badge-warn compute-load-warning">{hs.unleased_load_warning}</span>}
      {hs.probe_error && <span className="badge badge-danger">{`probe err: ${hs.probe_error}`}</span>}
    </div>
  );
}

function HostCard({ hs }: { hs: Host }) {
  const host = hs.host || {};
  const id = host.host_id || 'unknown';
  const used = Math.max(0, Number(hs.used_slots || 0));
  const full = Math.min(100, Math.round((used / Math.max(1, Number(host.max_slots || 0))) * 100));
  const active = hs.active_leases || [];
  const leases = [...active.map((lease) => ({ lease, isStale: false })), ...(hs.stale_leases || []).map((lease) => ({ lease, isStale: true }))];
  const keys = namesOf(leases, ({ lease }) => lease.lease_id);
  return (
    <article className="host-card" data-host-id={id}>
      <div className="host-card-head">
        <div className="host-identity">
          <span className="status-inline"><span className={`sdot ${hostStatusTone(host.status)}`} aria-hidden="true" /></span>
          <strong className="host-id mono">{id}</strong>
          {hs.effective_state && <span className={`badge ${effectiveStateTone(hs.effective_state)}`.trim()}>{hs.effective_state}</span>}
          {hs.exclusive_held && <span className="badge badge-warn">EXCLUSIVE LOCK</span>}
        </div>
        <div className="host-slot-meter">
          <span className="slot-meter-label tabular">{`${used}/${host.max_slots ?? 0} slots`}</span>
          <div className="slot-meter-track" aria-hidden="true"><div className={`slot-meter-fill${full >= 100 ? ' is-full' : full >= 75 ? ' is-high' : ''}`} style={{ width: `${full}%` }} /></div>
        </div>
        <HostActions id={id} active={String(host.status || '').toLowerCase() === 'active'} leases={active.length} />
      </div>
      <div className="host-meta-row">
        <span className="host-specs muted">{specsOf(hs)}</span>
        {host.tags && host.tags.length > 0 && <div className="host-tags">{host.tags.map((tag, i) => <span key={i} className="badge">{tag}</span>)}</div>}
      </div>
      {host.notes && <p className="host-notes muted">{host.notes}</p>}
      <Pressure of={hs} />
      {leases.length > 0
        ? <div className="host-leases-list">{leases.map((row, i) => <LeaseRow key={keys[i]} {...row} />)}</div>
        : <div className="host-leases-empty muted">No active or stale compute leases on this host.</div>}
    </article>
  );
}

export function PoolBadges({ pool }: { pool: Pool }) {
  const { slots, used, active, stale } = poolTotals(pool);
  const hosts = pool.hosts?.length || 0;
  return (
    <>
      <span className="badge tabular">{`${hosts} host${hosts === 1 ? '' : 's'}`}</span>
      <span className="badge tabular">{`${used}/${slots} slots`}</span>
      <span className="badge badge-ok tabular">{`${active} active`}</span>
      {stale > 0 && <span className="badge tabular" title={FREED_ALL}>{`${stale} abandoned`}</span>}
    </>
  );
}

export const hostsOf = (pool: Pool, needle: string): Host[] => (pool.hosts || []).filter((hs) => matchesHost(needle, hs));

export function Hosts({ pool, shown, search }: { pool: Pool; shown: Host[]; search: string }) {
  if (!pool.hosts?.length) return <EmptyState title="No compute hosts registered">Register a Linux or local compute host to enable slot scheduling.</EmptyState>;
  if (shown.length === 0) return <EmptyState title="No matching compute hosts">{`No hosts or compute leases matched "${search}".`}</EmptyState>;
  const keys = namesOf(shown, (hs) => hs.host?.host_id || 'unknown');
  return <div className="host-grid">{shown.map((hs, i) => <HostCard key={keys[i]} hs={hs} />)}</div>;
}

function WaitingActions({ item }: { item: Waiting }) {
  const { act, question, ask } = useActs();
  const { lease_id: lease = '', waiter_id: waiter = '' } = item;
  if (!item.isOffer) {
    const about = `waiting ${waiter}`;
    return (
      <div className="waitlist-actions">
        {waiter && <ActButton about={about} action="cancel-waiter" data-waiter-id={waiter} onPress={() => void act({ about, path: '/api/compute/waitlist/cancel', body: { waiter_id: waiter }, done: `Cancelled waitlist entry ${waiter}`, failed: 'Failed to cancel waiter' })}>Cancel</ActButton>}
      </div>
    );
  }
  const about = `lease ${lease}`; // the same as in the list of the host
  if (lease && question?.about === about && question.kind === 'offer') {
    return (
      <div className="waitlist-actions inline-confirm">
        <Confirm about={about} text={`Release offer ${lease}?`} action="confirm-release-offer" opener="release-offer" data={{ 'data-lease-id': lease }}
          onPress={() => void act({ about, path: RELEASE, body: { lease_id: lease, agent_id: 'owner', force: true }, done: `Released pending_ack offer ${lease}`, failed: 'Failed to release offer', after: () => ask(null) })} />
      </div>
    );
  }
  return (
    <div className="waitlist-actions">
      {lease && <ActButton about={about} action="release-offer" data-lease-id={lease} onPress={() => ask({ about, kind: 'offer' })}>Release Offer</ActButton>}
    </div>
  );
}

function WaitingRow({ item }: { item: Waiting }) {
  const { isOffer } = item;
  const target = targetOf(item);
  const task = taskOf(item);
  const tone = `badge tabular${isOffer ? ' badge-info' : ''}`;
  return (
    <div className={`waitlist-row${isOffer ? ' waitlist-row-offer' : ''}`} data-waiter-id={item.waiter_id || ''}>
      <span className={tone}>{isOffer ? 'OFFER' : `#${item.queue_position}`}</span>
      <span className="waitlist-agent mono">{item.agent_id || '—'}</span>
      <span className="waitlist-id mono muted" title={item.waiter_id}>{item.waiter_id || '—'}</span>
      <span className="badge" title={target}>{target}</span>
      <div className="waitlist-workload">
        <span className="badge">{item.workload || 'custom'}</span>
        {item.exclusive && <span className="badge badge-warn">EXCL</span>}
      </div>
      <span className="waitlist-task muted" title={task}>{task}</span>
      <span className={tone}>{isOffer ? `pending_ack · ${fmtSec(item.ack_in_sec)} left` : `waiting ${fmtSec(waitDurationSec(item.created_at))}`}</span>
      <WaitingActions item={item} />
    </div>
  );
}

export function WaitingBadges({ pool }: { pool: Pool }) {
  const { queued, offers } = waitingFor(pool);
  return (
    <>
      <span className="badge tabular">{`${queued} queued`}</span>
      {offers > 0 && <span className="badge badge-info tabular">{`${offers} pending_ack`}</span>}
    </>
  );
}

export function waitingOf(pool: Pool, needle: string): { all: Waiting[]; shown: Waiting[] } {
  const all = waitingFor(pool).items as Waiting[];
  return { all, shown: all.filter((item) => matchesWaiting(needle, item)) };
}

export function WaitingList({ all, shown, search }: { all: Waiting[]; shown: Waiting[]; search: string }) {
  if (all.length === 0) return <EmptyState title="No agents are waiting.">Requests for a busy host appear here.</EmptyState>;
  if (shown.length === 0) return <EmptyState title="No matching waitlist entries">{`No queued requests matched "${search}".`}</EmptyState>;
  const keys = namesOf(shown, (item) => item.waiter_id || '');
  return <div className="waitlist-list">{shown.map((item, i) => <WaitingRow key={keys[i]} item={item} />)}</div>;
}
