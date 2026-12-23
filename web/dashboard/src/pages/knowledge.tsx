// Knowledge: what agents have learned, and a log of what they did.
import {
  buildActivityLogURL, buildMemoriesURL, getRepoNames, isStandaloneMode, KB_PAGE_SIZE, LOG_PAGE_SIZE, LOG_STATUSES, LOG_TYPES_FULL, VALID_KINDS, VALID_TIERS, VALID_VERIFICATIONS,
} from '@app/views/knowledge-rules.js';
import { type ReactNode, useLayoutEffect, useState } from 'react';
import { ActsProvider, onlyOnce, useNewActs } from '../shared/act';
import { definePage, type Frame, type Loading, type PageProps, useFrame } from '../shared/page';
import { ErrorState, Skeleton, TextFilter } from '../shared/parts';
import { Counts, EntryTable, type Log } from './knowledge/entries';
import { KeepRows } from './knowledge/kept';
import { type Memories, MemoryTable, Totals } from './knowledge/memories';
import { AddForm, ConsolidateButtons, Options, type Outcome, OutcomeBanner, Projects } from './knowledge/upkeep';

type Tab = 'kb' | 'log';
interface Part<D> { path: string; data: D | null; error: string } // the data is null when it could not be read
interface Answers { kb?: Part<Memories>; log?: Part<Log> }

const NO_KB = { repo: '', kind: '', tier: '', verification: '', staleOnly: false };
const NO_LOG = { type: '', status: '', agent: '' };

// The filters are not in the address.
let kb = NO_KB;
let log = NO_LOG;
let project = ''; // the one chosen for the whole dashboard; choosing another one there also changes the filter
let now: Frame; // the newest one, for work that takes a while

function follow(frame: Frame) {
  now = frame;
  const chosen = (frame.state.repo || '').trim();
  if (chosen !== project) {
    project = chosen;
    kb = { ...kb, repo: chosen };
  }
}

const tabOf = (frame: Frame): Tab => ((frame.state.subview || '').trim().toLowerCase() === 'log' ? 'log' : 'kb');
const PATH: Record<Tab, (frame: Frame) => string> = {
  kb: (frame) => buildMemoriesURL(kb, frame.state.search),
  log: (frame) => buildActivityLogURL(log, frame.state),
};
const FAILED: Record<Tab, string> = { kb: 'Failed to load knowledge base', log: 'Failed to load activity log' };

// Reads the open tab. The other one keeps what it has.
async function load(frame: Frame, { signal, shown }: Loading<Answers>): Promise<Answers> {
  const tab = tabOf(frame);
  const path = PATH[tab](frame);
  const have = shown?.data[tab];
  let part;
  try {
    part = { path, data: await frame.api.get(path, { signal }) || {}, error: '' };
  } catch (err) {
    part = { path, data: have?.path === path ? have.data : null, error: (err as Error)?.message || FAILED[tab] };
  }
  return { ...shown?.data, [tab]: part };
}

// How many rows are shown. It starts again when something else is asked for.
function useLimit(path: string, size: number): [number, () => void] {
  const [{ of, limit }, set] = useState({ of: path, limit: size });
  if (of !== path) set({ of: path, limit: size }); // React draws again at once
  return [limit, () => set({ of: path, limit: limit + size })];
}

function ErrorBanner({ children, ...rest }: { children: string }) {
  if (!children) return null;
  return (
    <div className="kb-banner kb-banner-danger" role="alert" {...rest}>
      <span className="kb-inline-err-text">{children}</span>
      <button type="button" className="btn btn-ghost btn-sm" onClick={again}>Retry</button>
    </div>
  );
}

function Body<D>({ part, active, children }: { part?: Part<D>; active: boolean; children: (data: D) => ReactNode }) {
  const { ui } = useFrame();
  const failed = active && Boolean(part && !part.data);
  useLayoutEffect(() => { if (failed) ui.setSearchSummary(0, null); }); // not the number of the answer before
  if (part?.data) return children(part.data);
  return part ? <ErrorState message={part.error} retry={again} /> : <Skeleton rows={5} />;
}

function KnowledgeBase({ part, active }: { part?: Part<Memories>; active: boolean }) {
  const { state } = useFrame();
  const projects = getRepoNames(state.overview);
  const [adding, setAdding] = useState(false);
  const [target, setTarget] = useState(kb.repo || 'global');
  const [outcome, setOutcome] = useState<Outcome | null>(null);
  const [limit, more] = useLimit(PATH.kb(now), KB_PAGE_SIZE);
  const change = (patch: Partial<typeof NO_KB>) => { kb = { ...kb, ...patch }; again(); };
  const toggleForm = () => {
    if (!adding) setTarget(kb.repo || 'global');
    setAdding(!adding);
  };
  // The project is a scope and not a filter: the server's totals follow it.
  const filtered = Boolean(kb.kind || kb.tier || kb.verification || kb.staleOnly || (state.search || '').trim());
  return (
    <section id="memoryPanel" className="panel-card" hidden={!active}>
      <div className="panel-head">
        <div className="kb-head-title"><h2 className="panel-title">Knowledge Base & Drift Explorer</h2><Totals summary={part?.data?.summary} /></div>
        <div className="kb-head-actions">
          <button type="button" className="btn btn-primary btn-sm" data-kb-action="toggle-add" onClick={toggleForm}>+ Add Knowledge</button>
          <ConsolidateButtons repo={kb.repo || 'global'} onOutcome={setOutcome} />
        </div>
      </div>
      <AddForm open={adding} repo={target} onRepo={setTarget} projects={projects} onClose={() => setAdding(false)} />
      <OutcomeBanner outcome={outcome} onDismiss={() => setOutcome(null)} />
      <ErrorBanner data-kb-error-banner="true">{part?.data ? part.error : ''}</ErrorBanner>
      <div className="filter-strip kb-filters">
        <select aria-label="Knowledge scope" data-kb-filter="repo" value={kb.repo} onChange={(ev) => change({ repo: ev.target.value })}>
          <option value="">All Repos & Global</option>
          <Projects names={projects} chosen={kb.repo} />
        </select>
        <select aria-label="Knowledge kind" data-kb-filter="kind" value={kb.kind} onChange={(ev) => change({ kind: ev.target.value })}>
          <option value="">All Kinds</option>
          <Options items={VALID_KINDS} />
        </select>
        <select aria-label="Knowledge tier" data-kb-filter="tier" value={kb.tier} onChange={(ev) => change({ tier: ev.target.value })}><Options items={VALID_TIERS} /></select>
        <select aria-label="Verification status" data-kb-filter="verification" value={kb.verification} onChange={(ev) => change({ verification: ev.target.value })}><Options items={VALID_VERIFICATIONS} /></select>
        <button type="button" className="filter-pill" data-kb-filter="stale" aria-pressed={kb.staleOnly} onClick={() => change({ staleOnly: !kb.staleOnly })}>Linked code changed</button>
      </div>
      <div className="kb-body">
        <Body part={part} active={active}>{(data) => <MemoryTable data={data} filtered={filtered} limit={limit} onMore={more} active={active} />}</Body>
      </div>
    </section>
  );
}

function ActivityLog({ part, active }: { part?: Part<Log>; active: boolean }) {
  const { state } = useFrame();
  const standalone = isStandaloneMode(state);
  const [limit, more] = useLimit(PATH.log(now), LOG_PAGE_SIZE);
  const change = (patch: Partial<typeof NO_LOG>) => { log = { ...log, ...patch }; again(); };
  return (
    <section id="turnsSection" className="panel-card" hidden={!active}>
      <div className="panel-head">
        <div className="kb-head-title"><h2 className="panel-title">Unified Activity Log</h2><Counts counts={part?.data?.counts} standalone={standalone} /></div>
        <div className="kb-head-actions">
          <a className="btn btn-ghost btn-sm" href={buildActivityLogURL(log, state, { csv: true })} download="treedb_activity_log.csv" data-log-export-csv="true">Export CSV</a>
        </div>
      </div>
      <ErrorBanner data-log-error-banner="true">{part?.data ? part.error : ''}</ErrorBanner>
      <div className="filter-strip kb-filters">
        <select aria-label="Activity type" data-log-filter="type" value={log.type} onChange={(ev) => change({ type: ev.target.value })}><Options items={LOG_TYPES_FULL.filter((type) => !standalone || type.value !== 'embed')} /></select>
        <select aria-label="Activity status" data-log-filter="status" value={log.status} onChange={(ev) => change({ status: ev.target.value })}><Options items={LOG_STATUSES} /></select>
        <TextFilter className="log-agent-input" placeholder="Filter by agent…" aria-label="Filter by agent" data-log-filter="agent" value={log.agent} onDone={(agent) => change({ agent })} />
      </div>
      <div className="log-body">
        <Body part={part} active={active}>{(data) => <EntryTable entries={data.entries || []} limit={limit} onMore={more} active={active} />}</Body>
      </div>
    </section>
  );
}

const TABS: [Tab, string, string][] = [['kb', 'Knowledge Base', 'memoryPanel'], ['log', 'Activity Log', 'turnsSection']];

function KnowledgePage({ loaded }: PageProps<Answers>) {
  const frame = useFrame();
  const tab = tabOf(frame);
  const acts = useNewActs(() => page.refresh(now));
  return (
    <ActsProvider value={acts}>
      <div className="knowledge-view" data-view="knowledge" onKeyDown={onlyOnce}>
        <div className="subtab-bar" role="tablist" aria-label="Knowledge and activity sections">
          {TABS.map(([id, name, panel]) => (
            <button key={id} type="button" className="subtab-btn" role="tab" data-subtab={id} aria-selected={tab === id} aria-controls={panel} onClick={() => { if (tab !== id) frame.ui.setSubview(id); }}>{name}</button>
          ))}
        </div>
        <KeepRows>
          <KnowledgeBase part={loaded?.data.kb} active={tab === 'kb'} />
          <ActivityLog part={loaded?.data.log} active={tab === 'log'} />
        </KeepRows>
      </div>
    </ActsProvider>
  );
}

const page = definePage<Answers>({
  id: 'knowledge',
  title: 'Knowledge',
  searchPlaceholder: 'Search memories, architecture invariants, or unified activity log…',
  Page: KnowledgePage,
  keyOf: (frame) => PATH[tabOf(frame)](frame),
  load,
  searches: () => true,
});
const again = () => void page.refresh(now);

export default {
  ...page,
  mount(frame: Frame) {
    kb = NO_KB;
    log = NO_LOG;
    project = '';
    follow(frame);
    page.mount(frame);
  },
  refresh(frame: Frame, signal?: AbortSignal) {
    follow(frame);
    return page.refresh(frame, signal);
  },
  onSearch(frame: Frame) {
    follow(frame);
    page.onSearch(frame);
  },
};
