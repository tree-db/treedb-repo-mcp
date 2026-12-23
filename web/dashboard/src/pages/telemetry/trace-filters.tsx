// The filters above the list of traces. They are in the address, so that a link, the Back button and
// the controls always agree.
import { isSubOK } from '@app/api.js';
import { cleanAgentTitle } from '@app/views/agent-rules.js';
import { clampTraceWindow } from '@app/views/telemetry-rules.js';
import { hasFilters, looksLikeId, NO_FILTERS } from '@app/views/trace-filters.js';
import { type FormEvent, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { useFrame } from '../../shared/page';
import { isTyped, TextFilter } from '../../shared/parts';

export interface Found { field: string; value: string }
// What somebody looks for by its ID. The page keeps it, so that it stays when the filters are away for a while.
export interface Finding { text: string; error: string }
export type OnFind = (patch: Partial<Finding>) => void;
export type OnFilter = (patch: Record<string, string>) => void;

interface Choices { clients: string[]; models: string[]; agents: { id: string; label: string }[] }

// The clients, models and agents to choose from: once for each period, and again after a failure.
function useChoices(refreshed: unknown): Choices {
  const { api, state } = useFrame();
  const { window: period } = clampTraceWindow(state.window);
  const [choices, setChoices] = useState<Choices>({ clients: [], models: [], agents: [] });
  const asked = useRef('');
  useEffect(() => {
    if (asked.current === period) return;
    asked.current = period;
    const series = (by: string) => `/api/traces/timeseries?window=${period}&step=day&group_by=${by}`;
    api.batch([
      { id: 'clients', path: series('client') },
      { id: 'models', path: series('model') },
      { id: 'agents', path: '/api/agents?view=now&limit=300' },
    ]).then(({ results }) => {
      if (asked.current !== period) return;
      const read = (id: string, list: string) => (isSubOK(results?.[id]) ? results[id].body[list] || [] : null);
      const names = (id: string): string[] | undefined => read(id, 'series')?.filter((x: any) => x.key && !x.other).map((x: any) => x.key).sort();
      const [clients, models] = [names('clients'), names('models')];
      const agents = read('agents', 'agents')?.filter((a: any) => a.agent_id).map((a: any) => ({ id: a.agent_id, label: cleanAgentTitle(a.lane || a.display_name) }));
      setChoices((old) => ({ clients: clients || old.clients, models: models || old.models, agents: agents || old.agents }));
      if (!clients || !models || !agents) asked.current = '';
    }).catch(() => { if (asked.current === period) asked.current = ''; });
  }, [period, refreshed]);
  return choices;
}

const pathOf = (id: string) => `/api/traces/find?id=${encodeURIComponent(id)}`;

// Opens what an ID names: the traces of an agent or a session, or one trace.
function Find({ agents, text, onFind, onOpen }: { agents: Choices['agents']; text: string; onFind: OnFind; onOpen: (found: Found) => void }) {
  const { api, state } = useFrame();
  const [busy, setBusy] = useState(false);
  // Somebody who types on or goes elsewhere no longer waits for the answer.
  const latest = useRef<string | null>(null);
  const asking = useRef<{ for: string } | null>(null); // the newest lookup
  const waitingFor = (id: string) => JSON.stringify([id, state.repo, state.window, state.search, state.params]);
  useLayoutEffect(() => {
    latest.current = waitingFor(text.trim());
    return () => { latest.current = null; };
  });

  const find = async (typed: string) => {
    const id = typed.trim();
    const mine = { for: waitingFor(id) };
    if (!id || asking.current?.for === mine.for) return;
    asking.current = mine;
    setBusy(true);
    onFind({ error: '' });
    let found: any = null;
    let problem = '';
    try {
      found = await api.get(pathOf(id));
      if (!found?.found) problem = `No trace, session or agent is called “${id}”.`;
    } catch (err) {
      problem = (err as Error)?.message || 'The ID could not be looked up';
    }
    if (asking.current !== mine) return;
    asking.current = null;
    setBusy(false);
    if (latest.current !== mine.for) return;
    onFind(problem ? { error: problem } : { text: '' });
    if (!problem) onOpen(found);
  };
  return (
    <form className="traces-find" onSubmit={(ev: FormEvent) => { ev.preventDefault(); void find(text); }}>
      <input
        type="search"
        list="traces-agents"
        placeholder="Agent, session or trace ID"
        aria-label="Find the traces of an agent or a session, or one trace, by its ID"
        value={text}
        onChange={(ev) => {
          const { value } = ev.target;
          onFind({ text: value });
          if (!isTyped(ev.nativeEvent) && agents.some((a) => a.id === value)) void find(value);
        }}
      />
      <datalist id="traces-agents">{agents.map((a, i) => <option key={i} value={a.id}>{a.label}</option>)}</datalist>
      <button type="submit" className="btn btn-ghost btn-sm" aria-disabled={busy || undefined}>{busy ? 'Looking…' : 'Find'}</button>
    </form>
  );
}

// A text field that takes any value and suggests some. The server names only the largest.
function Choice({ name, label, placeholder, value, from = [], onDone }: { name: string; label: string; placeholder: string; value: string; from?: string[]; onDone: (text: string) => void }) {
  const list = from.length > 0 ? `traces-${name}-values` : undefined;
  return (
    <>
      <TextFilter type="search" list={list} placeholder={placeholder} aria-label={label} value={value} onDone={onDone} />
      {list && <datalist id={list}>{from.map((v) => <option key={v} value={v} />)}</datalist>}
    </>
  );
}

export function TraceFilters({ filters, refreshed, finding, onFind, onFilter, onOpen }: { filters: any; refreshed: unknown; finding: Finding; onFind: OnFind; onFilter: OnFilter; onOpen: (found: Found) => void }) {
  const choices = useChoices(refreshed);
  return (
    <div className="form-row telemetry-filter-bar traces-filter-bar" role="search" aria-label="Trace filters">
      <Find agents={choices.agents} text={finding.text} onFind={onFind} onOpen={onOpen} />
      <Choice name="client" label="Filter traces by client" placeholder="All clients" value={filters.client} from={choices.clients} onDone={(client) => onFilter({ client })} />
      <Choice name="model" label="Filter traces by the exact name of a model" placeholder="All models" value={filters.model} from={choices.models} onDone={(model) => onFilter({ model })} />
      <select aria-label="Filter traces by errors" value={filters.status} onChange={(ev) => onFilter({ status: ev.target.value })}>
        <option value="">All results</option>
        <option value="error">With errors</option>
        {!['', 'error'].includes(filters.status) && <option value={filters.status}>{filters.status}</option>}
      </select>
      <Choice name="tool_name" label="Filter traces by the exact name of a tool" placeholder="Tool name" value={filters.tool_name} onDone={(tool_name) => onFilter({ tool_name })} />
      <label className="check-label" title="Client traces with no model, tokens, errors or tool calls">
        <input type="checkbox" checked={filters.show_internal} onChange={(ev) => onFilter({ internals: ev.target.checked ? '1' : '' })} />
        Show internals
      </label>
      {hasFilters(filters) && <button type="button" className="btn btn-ghost btn-sm" onClick={() => onFilter(NO_FILTERS)}>Clear filters</button>}
      {finding.error && <p className="traces-find-error" role="alert">{finding.error}</p>}
    </div>
  );
}

const KIND: Record<string, string> = { trace_id: 'a trace', session_id: 'a session', agent_id: 'an agent' };
const DELAY = 150;

// Says so when the search text is an ID, because a text search looks at texts first.
export function IdMatch({ refreshed, onOpen }: { refreshed: unknown; onOpen: (found: Found, place: { search: string }) => void }) {
  const { api, state } = useFrame();
  const text = (state.search || '').trim();
  const [match, setMatch] = useState<Found & { text: string } | null>(null);
  const asked = useRef('');
  // Asks again after a refresh when the ID was not known yet or could not be looked up.
  useEffect(() => {
    if (!looksLikeId(text) || asked.current === text) return;
    const wait = setTimeout(() => {
      asked.current = text;
      api.get(pathOf(text)).catch(() => null).then((found) => { // the text search still runs
        if (asked.current !== text) return;
        if (found?.found) setMatch({ text, field: found.field, value: found.value });
        else asked.current = '';
      });
    }, DELAY);
    return () => clearTimeout(wait);
  }, [text, refreshed]);
  if (match?.text !== text) return null;
  return (
    <div className="deeplink-bar" role="status">
      <span><strong>{match.value}</strong>{` is ${KIND[match.field]}.`}</span>
      <button type="button" className="btn btn-primary btn-sm" onClick={() => onOpen(match, { search: '' })}>{match.field === 'trace_id' ? 'Open it' : 'Show its traces'}</button>
    </div>
  );
}
