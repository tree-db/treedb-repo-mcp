// The leases that agents hold on issues, pull requests and files, so that they do not edit the same thing.
import { heldLeaseBadge, heldLeaseFacts, heldLeaseTiming, isAbandoned, matchesLease, UNLOCKED } from '@app/views/compute-rules.js';
import { useFrame } from '../../shared/page';
import { EmptyState, namesOf } from '../../shared/parts';
import { ActButton, CancelButton, Confirm, type HeldLease, useActs, useNextFocus } from '../../shared/act';

export interface Held { leases?: HeldLease[]; summary?: { active_count?: number; stale_count?: number } }

export const OVERRIDE = '/api/leases/override';
const REASON = 'override via dashboard';
// The server changes nothing when the resource has another lease by now than the one that was shown.
export const overrideOf = ({ resource, repo = '', lease_id, fence_token }: HeldLease, reason: string, force: boolean) =>
  ({ resource, repo, agent_id: 'owner', reason, force, expected_lease_id: lease_id || undefined, expected_fence_token: fence_token || undefined });

function TakeOver({ about, lease }: { about: string; lease: HeldLease }) {
  const { ui } = useFrame();
  const { act, ask, draft, setDraft } = useActs();
  const field = useNextFocus<HTMLInputElement>();
  const { resource } = lease;
  const takeOver = () => {
    const reason = draft!.reason.trim();
    if (!reason) return ui.emitToast('Override reason is required', 'danger');
    void act({
      about, path: OVERRIDE, body: overrideOf(lease, reason, false),
      done: `Took over lease ${resource}`, failed: `Override failed for ${resource}`,
      after: () => setDraft(null),
      held: (now) => { setDraft(null); ask({ about, kind: 'override', reason, lease: now }); },
    });
  };
  return (
    <div className="coop-lease-actions inline-confirm">
      <input ref={field} type="text" className="override-reason-input" placeholder="Override reason (required)" aria-label="Override reason" value={draft!.reason} onChange={(ev) => setDraft({ about, reason: ev.target.value })} />
      <ActButton about={about} look="primary" action="submit-override-lease" data-resource={resource} onPress={takeOver}>Take Over</ActButton>
      <CancelButton about={about} opener="start-override-lease" onPress={() => setDraft(null)} />
    </div>
  );
}

function HeldActions({ about, lease }: { about: string; lease: HeldLease }) {
  const { act, question, ask, draft, setDraft } = useActs();
  const { resource } = lease;
  const holder = lease.holder_agent_id || '';
  // The page can be older than the lease: another agent may hold it by now. The question is about that one.
  const asked = question?.lease || lease;
  const force = question?.lease?.state !== 'stale'; // without it, the server asks again when the agent is back
  const holds = `${force ? 'Active' : 'Abandoned'} lease${asked.fence_token ? ` #${asked.fence_token}` : ''} (${asked.holder_agent_id || holder}).`; // the same agent can have a new lease
  // After a refresh, the lease that the question is about has a row of its own.
  const open = question && (question.about === about || (question.lease?.lease_id && question.lease.lease_id === lease.lease_id)) ? question.kind : '';
  const askAgain = (now?: HeldLease) => ask({ ...question!, about, lease: now });
  const key = `${asked.lease_id} ${asked.state}`; // another question starts with the focus on "Cancel" again
  const data = { 'data-resource': resource };
  const stale = isAbandoned(lease);
  const release = (which: HeldLease, force: boolean) => ({ about, path: OVERRIDE, body: { ...overrideOf(which, 'released via dashboard', force), release_only: true } });

  if (!stale && String(lease.state || '').toLowerCase() !== 'active') {
    return <div className="coop-lease-actions"><span className="muted">{lease.release_reason || '—'}</span></div>;
  }
  if (holder.trim() === 'owner') {
    return (
      <div className="coop-lease-actions">
        <ActButton about={about} action="release-own-lease" {...data} onPress={() => void act({
          about, path: '/api/leases/release', body: { resource, agent_id: 'owner', lease_id: lease.lease_id || '', reason: 'released via dashboard' },
          done: `Released lease ${resource}`, failed: `Failed to release ${resource}`,
        })}>Release</ActButton>
      </div>
    );
  }
  if (open === 'release') {
    return (
      <div className="coop-lease-actions inline-confirm">
        <Confirm key={key} about={about} text={`${holds} ${force ? 'Force release' : 'Release'}?`} action="confirm-force-retire" opener="retire-lease" label={`Confirm ${force ? 'Force ' : ''}Release`} data={data}
          onPress={() => void act({ ...release(asked, force), done: `${force ? 'Force-released' : 'Released'} lease ${resource}`, failed: `Failed to release ${resource}`, after: () => ask(null), held: askAgain })} />
      </div>
    );
  }
  if (open === 'override') {
    return (
      <div className="coop-lease-actions inline-confirm">
        <Confirm key={key} about={about} text={`${holds} ${force ? 'Force override' : 'Override'}?`} action="confirm-force-override" opener="start-override-lease" label={`Confirm ${force ? 'Force ' : ''}Override`} data={data}
          onPress={() => void act({
            about, path: OVERRIDE, body: overrideOf(asked, question!.reason || REASON, force),
            done: `${force ? 'Force-overrode' : 'Took over'} lease ${resource}`, failed: `Override failed for ${resource}`, after: () => ask(null), held: askAgain,
          })} />
      </div>
    );
  }
  if (draft?.about === about) return <TakeOver about={about} lease={lease} />;
  return (
    <div className="coop-lease-actions">
      <ActButton about={about} action="retire-lease" {...data} onPress={() => void act({ ...release(lease, false), done: `Released lease ${resource}`, failed: `Failed to release ${resource}`, held: (now) => ask({ about, kind: 'release', lease: now }) })}>
        {stale ? 'Retire' : 'Release'}
      </ActButton>
      <ActButton about={about} action="start-override-lease" {...data} onPress={() => { ask(null); setDraft({ about, reason: REASON }); }}>Override</ActButton>
    </div>
  );
}

function HeldRow({ about, lease }: { about: string; lease: HeldLease }) {
  const state = String(lease.state || '').toLowerCase();
  const stale = isAbandoned(lease);
  const facts = heldLeaseFacts(lease);
  const title = stale ? UNLOCKED : undefined;
  return (
    <div className={`coop-lease-row${stale ? ' is-stale' : ''}`} data-resource={lease.resource} data-state={state}>
      <div className="coop-lease-main">
        <div className="coop-lease-top">
          <span className={`badge ${heldLeaseBadge(state)}`.trim()} title={title}>{stale ? 'abandoned' : state || 'unknown'}</span>
          <strong className="coop-lease-resource mono">{lease.resource || '—'}</strong>
          {lease.repo && <span className="badge">{lease.repo}</span>}
          {lease.fence_token ? <span className="muted mono tabular">{`#${lease.fence_token}`}</span> : null}
        </div>
        {lease.summary && <p className="coop-lease-summary">{lease.summary}</p>}
        <div className="coop-lease-meta muted">
          <span className="mono">{lease.holder_agent_id || '—'}</span>
          {facts && <span>{` · ${facts}`}</span>}
        </div>
      </div>
      <div className="coop-lease-timing"><span className="badge tabular" title={title}>{heldLeaseTiming(lease)}</span></div>
      <HeldActions about={about} lease={lease} />
    </div>
  );
}

export function countsOf({ leases, summary }: Held) {
  return { active: Number(summary?.active_count ?? 0), stale: Number(summary?.stale_count ?? (leases || []).filter(isAbandoned).length) };
}

export function HeldBadges({ held }: { held: Held }) {
  const { active, stale } = countsOf(held);
  return (
    <>
      <span className="badge badge-ok tabular">{`${active} active`}</span>
      {stale > 0 && <span className="badge tabular" title="Expired without explicit release; auto-clears from history after 24h.">{`${stale} abandoned`}</span>}
      <span className="badge tabular">{`${active} open`}</span>
    </>
  );
}

export function heldOf(held: Held, status: string, needle: string): { all: HeldLease[]; shown: HeldLease[] } {
  const all = (held.leases || []).filter((lease) => status !== 'open' || !isAbandoned(lease));
  return { all, shown: all.filter((lease) => matchesLease(needle, lease)) };
}

export function HeldList({ held, status, all, shown, search }: { held: Held; status: string; all: HeldLease[]; shown: HeldLease[]; search: string }) {
  if (all.length === 0) {
    const { stale } = countsOf(held);
    return (
      <EmptyState title={status === 'stale' ? 'No abandoned cooperative leases' : `No ${status} cooperative leases`}>
        {status === 'open' && stale > 0
          ? `${stale} abandoned lease${stale === 1 ? '' : 's'} excluded from open (auto-clears after 24h). View the abandoned tab to inspect.`
          : 'Agents claim cooperative heartbeat leases to prevent conflicting edits.'}
      </EmptyState>
    );
  }
  if (shown.length === 0) return <EmptyState title="No matching cooperative leases">{`No leases matched "${search}".`}</EmptyState>;
  // Two projects can each have a lease on the same issue number.
  const keys = namesOf(shown, (lease) => `held ${lease.lease_id || ''} ${lease.repo || ''} ${lease.resource}`);
  return <div className="coop-leases-list">{shown.map((lease, i) => <HeldRow key={keys[i]} about={keys[i]} lease={lease} />)}</div>;
}
