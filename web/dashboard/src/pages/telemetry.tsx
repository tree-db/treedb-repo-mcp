// Telemetry: the calls that agents made, how the tools did, the sessions and the traces.
import './telemetry.css';
import { CORE_SUBVIEWS, MAX_EMPTY_PAGES, buildDashboardQuery, buildEventsQuery, buildSessionsQuery, buildTraceRollupsQuery, buildTracesQuery, newOnPage, normalizeSubview } from '../rules/telemetry-rules';
import { changeFilters, filtersFrom, placeOf } from '../rules/trace-filters';
import { Activity, type ReactNode, useState } from 'react';
import { definePage, type Frame, type Loading, type PageProps, type Place, useFrame, withoutSearch } from '../shared/page';
import { EmptyState } from '../shared/parts';
import { type CallFilters, Calls, NO_CALL_FILTERS } from './telemetry/calls';
import { type Part, useSummary } from './telemetry/parts';
import { NO_SESSION_FILTERS, Sessions } from './telemetry/sessions';
import { Clients, Failures, Health } from './telemetry/totals';
import { Trace } from './telemetry/trace';
import type { Finding } from './telemetry/trace-filters';
import { type OlderPage, Traces } from './telemetry/traces';

interface Answers { events?: Part; dash?: Part; sessions?: Part; traces?: Part; rollups?: Part }
type Params = Record<string, string>;

const NONE = { calls: NO_CALL_FILTERS, sessions: NO_SESSION_FILTERS };
let filters = NONE; // the applied ones; the server is asked for them
let now: Frame;
// In Traces the filters are in the address. A change is there before the page is refreshed with it.
let nextParams: Params | null = null;
let older: OlderPage | null = null; // the page of the list of traces, when it is not the first
let loads = 0; // one that was overtaken no longer moves that page

const tabOf = ({ state }: Frame): string => normalizeSubview(state.subview);
const memoryOnly = ({ state }: Frame) => state.overview?.mode === 'memory-serve';
const PATH = {
  events: ({ state }: Frame): string => buildEventsQuery(state, filters.calls),
  dash: ({ state }: Frame): string => buildDashboardQuery(state),
  sessions: ({ state }: Frame): string => buildSessionsQuery(state, filters.sessions),
  traces: ({ state }: Frame): string => buildTracesQuery(state, filtersFrom(state.params), older as any),
  rollups: ({ state }: Frame): string => buildTraceRollupsQuery(state, filtersFrom(state.params)),
};
type Id = keyof typeof PATH;
// What a tab cannot do without.
const mainOf = (tab: string): Id => (tab === 'calls' ? 'events' : tab === 'sessions' || tab === 'traces' ? tab : 'dash');
const WITH: Record<string, Id[]> = { sessions: ['sessions'], traces: ['traces', 'rollups'] };
const FAILED = { events: 'Failed to load MCP call events', dash: 'Failed to load telemetry summary', sessions: 'Failed to load sessions', traces: 'Failed to load traces', rollups: 'Failed to load trace rollups' };

async function load(frame: Frame, { signal, before, shown }: Loading<Answers>): Promise<Answers> {
  const tab = tabOf(frame);
  const have = shown?.data || {};
  if (memoryOnly(frame)) return have;
  const main = mainOf(tab);
  const ready = have[main]?.path === PATH[main](frame) && !have[main].error;
  // These four tabs are loaded together, so going from one to another does not ask again.
  if (ready && CORE_SUBVIEWS.has(tab) && CORE_SUBVIEWS.has(tabOf(before)) && tab !== tabOf(before)) return have;

  const read = async (ids: Id[]): Promise<Answers> => {
    const paths = ids.map((id) => ({ id, path: PATH[id](frame) }));
    let results: Record<string, any> = {};
    let failed = '';
    try {
      ({ results } = await frame.api.batch(paths, { signal }));
    } catch (err) {
      failed = (err as Error)?.message;
    }
    return Object.fromEntries(paths.map(({ id, path }) => {
      const { status, body } = results[id] || {};
      return [id, status >= 200 && status < 300 && body
        ? { path, data: body, error: '' }
        : { path, data: have[id]?.path === path ? have[id].data : null, error: failed || body?.error || FAILED[id] }];
    }));
  };
  const page = older;
  const mine = loads += 1;
  let answers = await read(WITH[tab] || ['events', 'dash']);
  // A page can have only long traces that were listed before. What is older comes after them.
  for (let i = 0; i < MAX_EMPTY_PAGES && page?.seen && older === page && loads === mine && !signal?.aborted; i += 1) {
    const { data } = answers.traces || {};
    if (!data?.older_until || newOnPage(data, page).length > 0) break;
    Object.assign(page, { until: data.older_until, after: data.older_after });
    answers = { ...answers, ...await read(['traces']) };
  }
  return { ...have, ...answers };
}

// Nothing of other filters, another project or another time stays on the page. Rows of another search do, until the new ones come.
const still = (part: Part | undefined, path: string) => (part && withoutSearch(part.path) === withoutSearch(path) ? part : undefined);

function change(next: Partial<typeof NONE>) {
  filters = { ...filters, ...next };
  void page.refresh(now);
}

// Shows these calls in the Call Log. The other filters stay.
function showCalls(more: Partial<CallFilters>) {
  const calls = { ...filters.calls, ...more };
  if (tabOf(now) === 'calls') return change({ calls });
  filters = { ...filters, calls };
  now.ui.setSubview('calls');
}

function goToTraces(params: Params, place: Place = {}) {
  nextParams = params;
  now.ui.navigate('telemetry', { subview: 'traces', ...place, params });
}
const params = (): Params => nextParams || now.state.params || {};
const filterTraces = (patch: Params) => goToTraces(changeFilters(params(), patch));
const openFound = (found: { field: string; value: string }, place?: Place) => goToTraces(placeOf(found, params()), place);

function turnTo(page: OlderPage | null) {
  older = page;
  void showPage();
}

function MemoryOnly() {
  useSummary(true, 0, null);
  return (
    <section id="eventsSection" className="panel-card telemetry-view" data-view="telemetry">
      <div className="panel-head"><h2 className="panel-title">Telemetry & Traces</h2><span className="badge">Standalone Mode</span></div>
      <EmptyState title="Telemetry is disabled in standalone memory-serve mode">
        Multi-repo MCP tool analytics, session call logs, and OpenTelemetry trace exploration require the full multi-repo daemon.
      </EmptyState>
    </section>
  );
}

const TABS = [['calls', 'Call Log'], ['health', 'Tool Health'], ['failures', 'Failure Groups'], ['clients', 'Clients & Models'], ['sessions', 'Sessions'], ['traces', 'Traces']];

function TelemetryPage({ loaded }: PageProps<Answers>) {
  const frame = useFrame();
  const { state, ui } = frame;
  const tab = tabOf(frame);
  const [opened] = useState(() => new Set<string>());
  opened.add(tab);
  const [linked, setLinked] = useState('');
  const [finding, setFinding] = useState<Finding>({ text: '', error: '' });
  const find = (patch: Partial<Finding>) => setFinding((old) => ({ ...old, ...patch }));
  const named = (state.params?.session_id || '').trim();
  if (tab === 'sessions' && named !== linked) setLinked(named); // in Traces, the same name is a filter
  if (memoryOnly(frame)) return <MemoryOnly />;

  const { events, dash, sessions, traces, rollups } = loaded?.data || {};
  const totals = { dash: still(dash, PATH.dash(frame)), retry, onCalls: showCalls };
  const failures = totals.dash?.data?.overview?.failure_groups?.length || 0;
  // A tab keeps its filters, open rows and order while another one is shown.
  const pane = (id: string, node: ReactNode, visible = tab === id) => opened.has(id) && <Activity mode={visible ? 'visible' : 'hidden'}>{node}</Activity>;
  // With tracing off, the list says so instead of an empty trace. It stays as it was behind an open trace,
  // and an open trace while another tab is shown.
  const trace = traces?.data?.enabled !== false ? (state.params?.trace_id || '').trim() : '';
  if (tab === 'traces' && !trace) opened.add('list');
  return (
    <section id="eventsSection" className="telemetry-view" data-view="telemetry">
      <div className="subtab-bar" role="tablist" aria-label="Telemetry sections">
        {TABS.map(([id, name]) => (
          <button key={id} type="button" role="tab" className="subtab-btn" aria-selected={tab === id} onClick={() => { if (tab !== id) ui.setSubview(id); }}>
            {name}
            {id === 'failures' && failures > 0 && <span className="badge badge-danger">{failures}</span>}
          </button>
        ))}
      </div>
      <div className="telemetry-body">
        {pane('calls', (
          <Calls
            events={still(events, PATH.events(frame))}
            dash={totals.dash}
            applied={filters.calls}
            csv={buildEventsQuery(state, filters.calls, { format: 'csv', limit: 500 })}
            onApply={(calls) => change({ calls })}
            onTool={(tool) => showCalls({ tool: filters.calls.tool === tool ? '' : tool })}
            retry={retry}
          />
        ))}
        {pane('health', <Health {...totals} />)}
        {pane('failures', <Failures {...totals} />)}
        {pane('clients', <Clients {...totals} />)}
        {pane('sessions', <Sessions part={still(sessions, PATH.sessions(frame))} applied={filters.sessions} linked={linked} onApply={(next) => change({ sessions: next })} retry={retry} />)}
        {pane('traces', trace && <Trace key={trace} id={trace} onBack={() => filterTraces({})} />)}
        {pane('list', (
          <Traces
            part={still(traces, PATH.traces(frame))}
            path={PATH.traces(frame)}
            rollups={still(rollups, PATH.rollups(frame))}
            page={older}
            finding={finding}
            onFind={find}
            onFilter={(patch) => { filterTraces(patch); if (finding.error) find({ error: '' }); }}
            onOpen={openFound}
            onPage={turnTo}
            retry={retry}
          />
        ), tab === 'traces' && !trace)}
      </div>
    </section>
  );
}

const page = definePage<Answers>({
  id: 'telemetry',
  title: 'Telemetry',
  searchPlaceholder: 'Filter tools, calls, errors, sessions, or traces…',
  Page: TelemetryPage,
  keyOf: (frame) => PATH[mainOf(tabOf(frame))](frame),
  load,
  searches: (frame) => !memoryOnly(frame) && ['calls', 'sessions', 'traces'].includes(tabOf(frame)), // the other tabs choose from what is there
});
const retry = () => void page.refresh(now);
const showPage = () => page.refresh(now);

function follow(frame: Frame) {
  now = frame;
  // An older page belongs to one list. Another text or filter starts at the newest again.
  if (tabOf(frame) === 'traces' && older && older.scope !== buildTracesQuery(frame.state, filtersFrom(frame.state.params))) older = null;
}

export default {
  ...page,
  mount(frame: Frame) {
    filters = NONE;
    older = nextParams = null;
    follow(frame);
    page.mount(frame);
  },
  refresh(frame: Frame, signal?: AbortSignal) {
    nextParams = null;
    follow(frame);
    return page.refresh(frame, signal);
  },
  onSearch(frame: Frame) {
    follow(frame);
    page.onSearch(frame);
  },
  onOverview(frame: Frame) {
    follow(frame);
    page.onOverview(frame);
  },
  // Back or Forward to another step of the open trace, which holds all of them.
  onSpanChange(frame: Frame) {
    follow(frame);
    page.look(frame);
  },
};
