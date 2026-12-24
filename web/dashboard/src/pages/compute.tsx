// Compute & Leases: the hosts that agents share, who waits for one, and what agents have claimed.
import './compute.css';
import { isSubOK } from '../api/client';
import { isAbandoned, LEASE_STATUS_OPTIONS, leasesPath } from '../rules/compute-rules';
import { type ReactNode, useLayoutEffect, useRef, useState } from 'react';
import { definePage, type Frame, type Loading, type PageProps, useFrame } from '../shared/page';
import { EmptyState, ErrorState, Skeleton, TextFilter } from '../shared/parts';
import { ActsProvider, type HeldLease, onlyOnce, useNewActs } from '../shared/act';
import { ClaimLease, RegisterHost } from './compute/forms';
import { countsOf, type Held, HeldBadges, HeldList, heldOf, OVERRIDE, overrideOf } from './compute/held';
import { Hosts, hostsOf, type Pool, PoolBadges, WaitingBadges, WaitingList, waitingOf } from './compute/hosts';

interface Filters { status: string; repo: string; holder: string }
interface Answer {
  pool: Pool | null; // null when it could not be read
  poolError: string; // of the newest refresh; the hosts are then from one before
  held: Held | null;
  heldError: string;
  status: string; // the one that the leases were asked for
}
interface Outcome { text: string; failures: { resource: string; error: string }[] }

const NONE: Filters = { status: 'open', repo: '', holder: '' };

// The filters are not in the address, but a link can set the status.
let filters = NONE;
let linked = ''; // the status of the link that was followed last
let toRetire = false; // a link asked for abandoned leases: the button that retires them stands out
let toLeases = false; // and the page goes there, once
let now: Frame; // the newest one, for work that takes a while

function follow(frame: Frame) {
  now = frame;
  const status = String(frame.state.params?.status || '').trim().toLowerCase();
  if (!status) linked = '';
  if (status === linked || !LEASE_STATUS_OPTIONS.includes(status)) return;
  linked = status;
  filters = { ...filters, status };
  if (status === 'stale') toRetire = toLeases = true;
}

const filtersOf = (frame: Frame): Filters => ({ ...filters, repo: filters.repo || frame.state.repo || '' });
const keyOf = (frame: Frame): string => leasesPath(filtersOf(frame));

async function load(frame: Frame, { signal, shown }: Loading<Answer>): Promise<Answer> {
  const path = keyOf(frame);
  const { status } = filters;
  // What still counts when it cannot be read: the hosts always, the leases only for the same filters.
  const pool = shown?.data.pool || null;
  const held = shown?.key === path ? shown.data.held : null;
  try {
    const { results = {} } = await frame.api.batch([{ id: 'compute', path: '/api/compute' }, { id: 'leases', path }], { signal }) || {};
    const problem = (part: any) => (isSubOK(part) ? '' : part?.body?.error || `HTTP ${part?.status || 503}`);
    const [poolError, heldError] = [problem(results.compute), problem(results.leases)];
    return { pool: poolError ? pool : results.compute.body, poolError, held: heldError ? held : results.leases.body, heldError, status };
  } catch (err) {
    const error = (err as Error)?.message || 'Batch request failed';
    return { pool, poolError: error, held, heldError: error, status };
  }
}

function Panel({ id, title, badges, actions, children }: { id: string; title: string; badges: ReactNode; actions?: ReactNode; children: ReactNode }) {
  return (
    <section className="panel-card" id={id}>
      <div className="panel-head">
        <div className="panel-head-left">
          <h2 className="panel-title">{title}</h2>
          <div className="panel-summary-badges">{badges}</div>
        </div>
        {actions && <div className="panel-head-actions">{actions}</div>}
      </div>
      {children}
    </section>
  );
}

function ComputePage({ loaded, stale, failure }: PageProps<Answer>) {
  const { root, state, ui } = useFrame();
  const acts = useNewActs(everything);
  const { here } = acts;
  const [form, setForm] = useState({ host: false, lease: false });
  const retiring = useRef(false);
  const [busy, setBusy] = useState(false);
  const [outcome, setOutcome] = useState<Outcome | null>(null);

  const change = (patch: Partial<Filters>) => {
    filters = { ...filters, ...patch };
    if (filters.status !== 'stale') toRetire = false;
    again();
  };

  // Each lease on its own, so that one that fails does not stop the others.
  const retireAll = async () => {
    if (retiring.current || stale) return; // the number on the button is not yet the one of the new filter
    retiring.current = true;
    setBusy(true);
    setOutcome(null);
    try {
      const wanted = { ...filtersOf(now), status: 'stale' };
      const holder = wanted.holder.trim();
      const answer = await now.api.get(leasesPath(wanted, 500));
      const leases: HeldLease[] = (answer?.leases || []).filter((lease: HeldLease) => isAbandoned(lease) && (!holder || String(lease.holder_agent_id || '').trim() === holder));
      const failures: Outcome['failures'] = [];
      let skipped = 0; // held again, taken by another agent, or retired by somebody else in the meantime
      for (const lease of leases) {
        if (!here.current) return;
        try {
          await now.api.post(OVERRIDE, { ...overrideOf(lease, 'stale lease cleanup via dashboard', false), release_only: true });
        } catch (err) {
          if ((err as { status?: number })?.status === 409) skipped += 1;
          else failures.push({ resource: lease.resource, error: (err as Error)?.message || 'failed' });
        }
      }
      if (!here.current) return;
      const [total, failed] = [leases.length, failures.length];
      const text = `Released ${total - failed - skipped} of ${total} stale leases${skipped ? `, skipped ${skipped} that changed meanwhile` : ''}`;
      setOutcome({ text, failures });
      ui.emitToast(`${text}${failed ? ` (${failed} failed)` : ''}`, failed ? 'danger' : 'ok');
      await everything();
    } catch (err) {
      if (here.current) ui.emitToast((err as Error)?.message || 'Failed to load stale leases', 'danger');
    } finally {
      retiring.current = false;
      setBusy(false);
    }
  };

  const data = loaded?.data;
  const pool = data?.pool || null;
  const held = data?.held || null;
  const poolError = failure?.message || data?.poolError || '';
  const heldError = failure?.message || data?.heldError || '';
  const search = state.search || '';
  const needle = search.trim().toLowerCase();
  const hosts = pool ? hostsOf(pool, needle) : [];
  const waiting = pool ? waitingOf(pool, needle) : { all: [], shown: [] };
  const leases = held ? heldOf(held, data!.status, needle) : { all: [], shown: [] };
  useLayoutEffect(() => {
    if (data) ui.setSearchSummary(hosts.length + waiting.shown.length + leases.shown.length, (pool?.hosts?.length || 0) + waiting.all.length + leases.all.length, 'items');
  });
  useLayoutEffect(() => {
    if (!toLeases || !loaded || stale) return;
    const panel = root.querySelector('#leasesPanel');
    if (!panel) return;
    toLeases = false;
    panel.scrollIntoView({ block: 'start' });
  }, [loaded, stale, root]);

  const old = [poolError && pool && `Compute Pool: ${poolError}`, heldError && held && `Cooperative Leases: ${heldError}`].filter(Boolean).join(' · ');
  const abandoned = held ? countsOf(held).stale : 0;
  return (
    <ActsProvider value={acts}>
      <div className="compute-view" id="computePanel" data-view="compute" onKeyDown={onlyOnce}>
        {old && (
          <div className="compute-error-host">
            <div className="compute-error-banner" role="alert">
              <span className="compute-error-text">{`Refresh failed (showing last good snapshot): ${old}`}</span>
              <button type="button" className="btn btn-sm btn-primary" onClick={again}>Retry</button>
            </div>
          </div>
        )}

        <Panel
          id="computePoolPanel" title="Compute Pool" badges={pool && <PoolBadges pool={pool} />}
          actions={<button type="button" className="btn btn-sm btn-primary" data-action="toggle-register-host" onClick={() => setForm({ ...form, host: !form.host })}>+ Register Host</button>}
        >
          {form.host && <div className="panel-form-host"><RegisterHost onClose={() => setForm((old) => ({ ...old, host: false }))} /></div>}
          <div className="panel-body">
            {pool ? <Hosts pool={pool} shown={hosts} search={search} /> : poolError ? <ErrorState message={poolError} retry={again} /> : <Skeleton rows={2} />}
          </div>
        </Panel>

        <Panel id="computeWaitlistPanel" title="Waiting for a host" badges={pool && <WaitingBadges pool={pool} />}>
          <div className="panel-body">
            {pool ? <WaitingList {...waiting} search={search} /> : poolError ? <EmptyState title="Waitlist unavailable">{poolError}</EmptyState> : <Skeleton rows={1} />}
          </div>
        </Panel>

        <Panel
          id="leasesPanel" title="Cooperative Leases & Heartbeats" badges={held && <HeldBadges held={held} />}
          actions={(held || heldError) && (
            <>
              {abandoned > 0 && (
                <button
                  type="button" className={`btn btn-sm ${toRetire ? 'btn-warn-highlight' : 'btn-ghost'}`} aria-disabled={busy || stale || undefined}
                  title="Explicitly retires abandoned leases via audited override (notifies previous holder). They otherwise auto-clear after 24h without action."
                  data-action="release-all-stale" data-highlight={toRetire} onClick={() => void retireAll()}
                >
                  {busy ? 'Retiring…' : `Retire Abandoned (${abandoned})`}
                </button>
              )}
              <button type="button" className="btn btn-sm btn-primary" data-action="toggle-claim-lease" onClick={() => setForm({ ...form, lease: !form.lease })}>+ Claim Lease</button>
            </>
          )}
        >
          {form.lease && <div className="panel-form-host"><ClaimLease repo={filters.repo || state.repo || ''} onClose={() => setForm((old) => ({ ...old, lease: false }))} /></div>}
          <div className="leases-filter-host">
            <div className="filter-strip leases-filter-strip">
              {LEASE_STATUS_OPTIONS.map((status) => (
                <button key={status} type="button" className="filter-pill" aria-pressed={filters.status === status} data-lease-status={status} onClick={() => { if (filters.status !== status) change({ status }); }}>
                  {status === 'stale' ? 'abandoned' : status}
                </button>
              ))}
              <div className="leases-inline-filters">
                <TextFilter className="lease-filter-input" placeholder="Filter repo…" aria-label="Filter leases by repository" value={filters.repo} onDone={(repo) => change({ repo })} />
                <TextFilter className="lease-filter-input" placeholder="Filter holder…" aria-label="Filter leases by holder" value={filters.holder} onDone={(holder) => change({ holder })} />
              </div>
            </div>
          </div>
          {outcome && (
            <div className="leases-outcome-host">
              <div className={`release-outcome-banner${outcome.failures.length ? ' has-errors' : ''}`} role="status">
                <span>{`${outcome.text}${outcome.failures.length ? ` — failed: ${outcome.failures.map((f) => `${f.resource}: ${f.error}`).join('; ')}` : ''}`}</span>
                <button type="button" className="btn btn-sm btn-ghost" onClick={() => setOutcome(null)}>Dismiss</button>
              </div>
            </div>
          )}
          <div className="panel-body">
            {held ? <HeldList held={held} status={data!.status} {...leases} search={search} /> : heldError ? <ErrorState message={heldError} retry={again} /> : <Skeleton rows={2} />}
          </div>
        </Panel>
      </div>
    </ActsProvider>
  );
}

const page = definePage<Answer>({
  id: 'compute',
  title: 'Compute & Leases',
  searchPlaceholder: 'Filter hosts, active leases, waitlist, or cooperative locks…',
  Page: ComputePage,
  keyOf,
  load,
  searches: () => false,
});

const again = () => void page.refresh(now);
// The page, and the numbers around it. What was done stays done when one of them fails.
const everything = async () => {
  await Promise.allSettled([page.refresh(now), now.ui.refreshOverview()]);
};

export default {
  ...page,
  mount(frame: Frame) {
    filters = NONE;
    linked = '';
    toRetire = toLeases = false;
    follow(frame);
    page.mount(frame);
  },
  refresh(frame: Frame, signal?: AbortSignal) {
    follow(frame);
    return page.refresh(frame, signal);
  },
  onSearch(frame: Frame) {
    now = frame;
    page.onSearch(frame);
  },
  onOverview(frame: Frame) {
    now = frame;
    page.onOverview(frame);
  },
};
