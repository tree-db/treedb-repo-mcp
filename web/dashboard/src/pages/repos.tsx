// Repos: the projects that this server reads, its reviews of pull requests, and its storage.
import './repos.css';
import { adminAllowed, formatApiErr, githubSlug, isStandalone, normalizeSubview, SUBVIEWS } from '../rules/repos-rules';
import { type ReactNode, useLayoutEffect, useRef, useState } from 'react';
import { ActsProvider, onlyOnce, useNewActs } from '../shared/act';
import { definePage, type Frame, type Loading, type PageProps, useFrame } from '../shared/page';
import { Body, type Part, readPart } from '../shared/tabs';
import { RepoPanel, type Repos } from './repos/list';
import { type ReviewFilter, ReviewPanel, type Reviews } from './repos/reviews';
import { type OnSchema, type Storage, StoragePanels } from './repos/storage';

type Tab = 'list' | 'reviews' | 'storage';
interface Answers { list?: Part<Repos>; reviews?: Part<Reviews>; storage?: Part<Storage> }

const NO_FILTER: ReviewFilter = { repo: '', status: '' };
const STORAGE = '/api/dashboard?compact=1&memory=skip';

// The filter of the reviews is not in the address.
let filter = NO_FILTER;
let lists: (object[] | undefined)[] = []; // of the projects, as far as they were read; they know the GitHub names
let now: Frame; // the newest one, for work that takes a while
let fresh: Storage['schema'] | null = null; // read on its own while the storage is being read; it is the newer one

const tabOf = (frame: Frame) => normalizeSubview(frame.state.subview) as Tab;
// The address can have an alias. The overview says which project that is, by the name that the lists have.
function slugOf({ state }: Frame, name = state.repo) {
  const { asked_repo, active_repo, repos_list } = state.overview || {};
  return githubSlug(name === asked_repo ? active_repo : name, [...lists, repos_list]);
}

const PATH: Record<Tab, (frame: Frame) => string> = {
  list({ state }) {
    const query = new URLSearchParams({ compact: '1', memory: 'skip', window: state.window || '24h' });
    if (state.repo) query.set('repo', state.repo);
    return `/api/dashboard?${query}`;
  },
  reviews(frame) {
    const query = new URLSearchParams({ limit: '50' });
    const repo = filter.repo || slugOf(frame);
    if (repo) query.set('repo', repo);
    if (filter.status) query.set('status', filter.status);
    return `/api/auto-reviews?${query}`;
  },
  storage: () => STORAGE,
};

const keyOf = (frame: Frame) => PATH[tabOf(frame)](frame);

// The storage has two sources. When one cannot be read, its last answer stays.
async function readStorage({ api }: Frame, signal: AbortSignal | undefined, before?: Storage | null): Promise<{ data: Storage; error: string }> {
  const earlier = fresh;
  const { results = {} } = await api.batch([{ id: 'dash', path: STORAGE }, { id: 'schema', path: '/api/schema-health' }], { signal }) || {};
  const [dash, schema] = ['dash', 'schema'].map((id) => {
    const { status = 0, body } = results[id] || {};
    return { ok: status >= 200 && status < 300, body };
  });
  if (fresh !== earlier) schema.ok = true; // it came meanwhile; `load` puts it in
  else if (schema.ok) fresh = null; // this one is newer
  const reason = (!dash.ok && dash.body?.error) || (!schema.ok && schema.body?.error);
  if (!dash.ok && !schema.ok) throw new Error(reason || 'Failed to load storage telemetry');
  return {
    data: { dash: (dash.ok ? dash.body : before?.dash) || {}, schema: (schema.ok ? schema.body : before?.schema) || {} },
    error: dash.ok && schema.ok ? '' : reason || 'Partial storage telemetry error',
  };
}

// Reads the open tab. The others keep what they have.
async function load(frame: Frame, loading: Loading<Answers>): Promise<Answers> {
  const { signal, shown } = loading;
  if (isStandalone(frame)) return {};
  const tab = tabOf(frame);
  const path = PATH[tab](frame);
  const part = await readPart<any>(path, shown?.data[tab], async () => (
    tab === 'storage' ? readStorage(frame, signal, shown?.data.storage?.data) : { data: await frame.api.get(path, { signal }) || {} }
  ), formatApiErr);
  const answers: Answers = { ...loading.shown?.data, [tab]: part }; // the storage can have changed meanwhile
  if (fresh && answers.storage?.data) answers.storage = { ...answers.storage, data: { ...answers.storage.data, schema: fresh } };
  // What could not be read, or was stopped, says nothing about the names.
  lists = [answers.list?.data?.repos || lists[0], (answers.storage?.data?.dash as Repos | undefined)?.repos || lists[1]];
  return answers;
}

function Standalone() {
  const { ui } = useFrame();
  useLayoutEffect(() => { ui.setSearchSummary(0, null); });
  return (
    <section className="panel-card repos-standalone-notice" id="reposSection">
      <div className="panel-head"><h2 className="panel-title">Repositories & Storage</h2><span className="badge">memory-serve</span></div>
      <p className="muted">Repository management, Auto Reviews, and GPU embedding telemetry are disabled in standalone memory-serve mode. Switch to multi-repo daemon mode to manage mounted repositories and storage hygiene.</p>
    </section>
  );
}

function Panel({ tab, part, children }: { tab: Tab; part?: Part<unknown>; children: ReactNode }) {
  const active = tabOf(useFrame()) === tab;
  // What is done here can end when another tab is open. That one is not read again for it, and this one is when it is opened.
  const acts = useNewActs(async () => { if (tabOf(now) === tab) await page.refresh(now); });
  const [opened, setOpened] = useState(active); // once it was, it stays with what is typed in it
  if (active && !opened) setOpened(true);
  if (!part && !opened && !active) return null;
  return (
    <div className="repos-subview-body" hidden={!active}>
      {Boolean(part?.data) && part?.error && (
        <div className="repos-inline-error" role="alert"><span>{part.error}</span><button type="button" className="btn btn-ghost btn-sm" onClick={again}>Retry</button></div>
      )}
      <ActsProvider value={acts}>{children}</ActsProvider>
    </div>
  );
}

function ReposPage({ loaded, replace }: PageProps<Answers>) {
  const frame = useFrame();
  const newest = useRef(loaded);
  useLayoutEffect(() => { newest.current = loaded; });
  if (isStandalone(frame)) return <Standalone />;
  const tab = tabOf(frame);
  const { list, reviews, storage } = loaded?.data || {};
  const admin = adminAllowed(frame.state, list?.data);
  const keepSchema: OnSchema = ({ schema, error }) => {
    const at = newest.current!;
    const { dash = {}, schema: before = {} } = at.data.storage?.data || {};
    if (schema) fresh = schema;
    replace(at, { ...at.data, storage: { path: STORAGE, data: { dash, schema: schema || before }, error } }, true);
  };
  return (
    <div className="repos-view" data-view="repos" onKeyDown={onlyOnce}>
      <div className="subtab-bar" role="tablist" aria-label="Repositories sections">
        {SUBVIEWS.map(({ id, label }) => <button key={id} type="button" className="subtab-btn" role="tab" data-subview={id} aria-selected={tab === id} onClick={() => { if (tab !== id) frame.ui.setSubview(id); }}>{label}</button>)}
      </div>
      <Panel tab="list" part={list}>
        <RepoPanel part={list} active={tab === 'list'} admin={admin} />
      </Panel>
      <Panel tab="reviews" part={reviews}>
        <ReviewPanel part={reviews} active={tab === 'reviews'} admin={admin} slugOf={(name) => slugOf(frame, name)} filter={filter} onFilter={(patch) => { filter = { ...filter, ...patch }; again(); }} />
      </Panel>
      <Panel tab="storage" part={storage}>
        <Body part={storage} active={tab === 'storage'} retry={again}>{(data) => <StoragePanels data={data} active={tab === 'storage'} onSchema={keepSchema} />}</Body>
      </Panel>
    </div>
  );
}

const page = definePage<Answers>({
  id: 'repos',
  title: 'Repos',
  searchPlaceholder: 'Filter mounted repositories, auto reviews, storage, or collections…',
  Page: ReposPage,
  keyOf,
  load,
  searches: () => false,
});
const again = () => void page.refresh(now);

export default {
  ...page,
  mount(frame: Frame) {
    filter = NO_FILTER;
    lists = [];
    fresh = null;
    now = frame;
    page.mount(frame);
  },
  refresh(frame: Frame, signal?: AbortSignal) {
    now = frame;
    return page.refresh(frame, signal);
  },
  onSearch(frame: Frame) {
    now = frame;
    page.onSearch(frame);
  },
  onOverview(frame: Frame, signal?: AbortSignal) {
    const same = keyOf(now) === keyOf(frame);
    now = frame;
    // It can bring the GitHub name, by which the reviews are asked for.
    return same ? page.onOverview(frame) : page.refresh(frame, signal);
  },
};
