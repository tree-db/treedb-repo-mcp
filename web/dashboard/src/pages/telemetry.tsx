// Telemetry: the calls that agents made, how the tools did, and the sessions. The list of traces (#865)
// and the page of one trace (#866) follow; until then the frame uses the older page.
import { CORE_SUBVIEWS, buildDashboardQuery, buildEventsQuery, buildSessionsQuery, normalizeSubview } from '@app/views/telemetry-rules.js';
import { Activity, type ReactNode, useState } from 'react';
import { definePage, type Frame, type Loading, type PageProps, useFrame, withoutSearch } from '../shared/page';
import { EmptyState } from '../shared/parts';
import { type CallFilters, Calls, NO_CALL_FILTERS } from './telemetry/calls';
import { type Part, useSummary } from './telemetry/parts';
import { NO_SESSION_FILTERS, Sessions } from './telemetry/sessions';
import { Clients, Failures, Health } from './telemetry/totals';

interface Answers { events?: Part; dash?: Part; sessions?: Part }

const NONE = { calls: NO_CALL_FILTERS, sessions: NO_SESSION_FILTERS };
let filters = NONE; // the applied ones; the server is asked for them
let now: Frame;

const tabOf = ({ state }: Frame): string => normalizeSubview(state.subview);
const memoryOnly = ({ state }: Frame) => state.overview?.mode === 'memory-serve';
const PATH = {
  events: ({ state }: Frame): string => buildEventsQuery(state, filters.calls),
  dash: ({ state }: Frame): string => buildDashboardQuery(state),
  sessions: ({ state }: Frame): string => buildSessionsQuery(state, filters.sessions),
};
// What a tab cannot do without.
const mainOf = (tab: string) => (tab === 'calls' ? 'events' : tab === 'sessions' ? 'sessions' : 'dash');
const FAILED = { events: 'Failed to load MCP call events', dash: 'Failed to load telemetry summary', sessions: 'Failed to load sessions' };

async function load(frame: Frame, { signal, before, shown }: Loading<Answers>): Promise<Answers> {
  const tab = tabOf(frame);
  const have = shown?.data || {};
  if (memoryOnly(frame) || tab === 'traces') return have;
  const main = mainOf(tab);
  const ready = have[main]?.path === PATH[main](frame) && !have[main].error;
  // These four tabs are loaded together, so going from one to another does not ask again.
  if (ready && CORE_SUBVIEWS.has(tab) && CORE_SUBVIEWS.has(tabOf(before)) && tab !== tabOf(before)) return have;

  const wanted = tab === 'sessions' ? ['sessions'] as const : ['events', 'dash'] as const;
  let results: Record<string, any> = {};
  let failed = '';
  try {
    ({ results } = await frame.api.batch(wanted.map((id) => ({ id, path: PATH[id](frame) })), { signal }));
  } catch (err) {
    failed = (err as Error)?.message;
  }
  const answers = { ...have };
  for (const id of wanted) {
    const path = PATH[id](frame);
    const { status, body } = results[id] || {};
    answers[id] = status >= 200 && status < 300 && body
      ? { path, data: body, error: '' }
      : { path, data: have[id]?.path === path ? have[id].data : null, error: failed || body?.error || FAILED[id] };
  }
  return answers;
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
  const named = (state.params?.session_id || '').trim();
  if (tab === 'sessions' && named !== linked) setLinked(named); // in Traces, the same name is a filter
  if (memoryOnly(frame)) return <MemoryOnly />;

  const { events, dash, sessions } = loaded?.data || {};
  const totals = { dash: still(dash, PATH.dash(frame)), retry, onCalls: showCalls };
  const failures = totals.dash?.data?.overview?.failure_groups?.length || 0;
  // A tab keeps its filters, open rows and order while another one is shown.
  const pane = (id: string, node: ReactNode) => opened.has(id) && <Activity mode={tab === id ? 'visible' : 'hidden'}>{node}</Activity>;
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
      </div>
    </section>
  );
}

const page = definePage<Answers>({
  id: 'telemetry',
  title: 'Telemetry',
  searchPlaceholder: 'Filter tools, calls, errors, sessions, or traces…',
  Page: TelemetryPage,
  keyOf: (frame) => (tabOf(frame) === 'traces' ? 'traces' : PATH[mainOf(tabOf(frame))](frame)),
  load,
  searches: (frame) => !memoryOnly(frame) && ['calls', 'sessions'].includes(tabOf(frame)), // the other tabs choose from what is there
});
const retry = () => void page.refresh(now);

export default {
  ...page,
  mount(frame: Frame) {
    filters = NONE;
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
};
