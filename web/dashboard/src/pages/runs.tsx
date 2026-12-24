// Runs: what agents did, with its cost, errors, outcome and rating.
import './runs.css';
import { fmtLocalTime, fmtTokens, relTime } from '../shared/format';
import { shortModel } from '../rules/agent-rules';
import {
  buildRunsQuery, costCell, errorCell, FILTERS, findingsText, isCustom, keepRange, LINK_STATE, linkWindow, localInput, MAX_LINKS, MAX_NOTE, NO_AGENT, outcomeNotes,
  outcomeNumbers, outcomeState, pageOf, plural, rangeSeconds, RATING, runsWindow, runTitle, scopeOf, sourceNotes, stateOf, STATUS, UNCERTAIN, WINDOWS,
} from '../rules/run-rules';
import { type ReactNode, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { definePage, Elsewhere, type Frame, type Loading, type PageProps, type Place, useFrame } from '../shared/page';
import { EmptyState, ErrorState, Skeleton, TableArea, TextFilter } from '../shared/parts';
import { type Draft, RatingForm } from './runs/rating';

type Params = Record<string, string>;
interface PullRequest { repo: string; number: number; url?: string; state: string; certain: boolean; reason?: string; findings?: number; findings_outdated?: boolean }
export interface Rating { rating?: string; labels?: string[]; note?: string; note_hidden?: boolean }
export interface Run { // see runRow in internal/dashboard/runs.go
  key: string;
  status?: string;
  quiet?: boolean;
  agents?: { agent_id: string; registered?: boolean }[];
  repos: string[];
  models: string[];
  traces: number;
  trace_id?: string;
  trace_session_id?: string;
  mcp_session_id?: string;
  mcp_calls: number;
  input_tokens?: number;
  output_tokens?: number;
  first_activity_at?: number;
  last_activity_at?: number;
  last_seen_at?: number;
  links?: PullRequest[];
  rating?: Rating;
}
export interface Runs { // see internal/dashboard/runs_api.go
  runs: Run[];
  total: number;
  total_partial?: boolean;
  offset: number;
  since: string;
  until: string;
  facets?: Record<string, { value: string; count: number }[]>;
  outcome?: { text_allowed: boolean };
}
interface Answer { data: Runs; error: string } // the error of the newest refresh, if data is from one before

const paramsOf = (frame: Frame): Params => frame.state.params || {};
const rangeOf = (params: Params) => (isCustom(params) ? params.since + params.until : '');

// Changes parameters of this page. Every change but a page turn starts at page 1.
function go(frame: Frame, params: Params, place: Place = {}) {
  const { page: _page, end: _end, ...rest } = paramsOf(frame);
  frame.ui.navigate('runs', { ...place, params: { ...rest, ...params } });
}

async function load(frame: Frame, { signal, before, shown }: Loading<Answer>): Promise<Answer | Elsewhere> {
  const params = paramsOf(frame);
  const last = paramsOf(before);
  // A change in the page header knows nothing about this page's parameters.
  if (before.state.window !== frame.state.window && isCustom(params) && rangeOf(last) === rangeOf(params)) {
    return new Elsewhere(() => go(frame, { since: '', until: '' }));
  }
  if (scopeOf(before.state) !== scopeOf(frame.state) && pageOf(params) > 1 && last.end === params.end) {
    return new Elsewhere(() => go(frame, {}));
  }
  const query = buildRunsQuery(frame.state);
  try {
    return { data: await frame.api.get(query, { signal }), error: '' };
  } catch (err) {
    // Rows of other filters must not stand under the new ones.
    if (shown?.key !== query) throw err;
    return { data: shown.data.data, error: (err as Error)?.message || 'Failed to load runs' };
  }
}

function TimeRange({ params, current }: { params: Params; current: string }) {
  const frame = useFrame();
  const [open, setOpen] = useState(false);
  const [error, setError] = useState('');
  const since = useRef<HTMLInputElement>(null);
  const until = useRef<HTMLInputElement>(null);
  const custom = isCustom(params);
  const range = rangeOf(params);
  // Only another range is put into the fields. A refresh leaves what is being typed.
  useLayoutEffect(() => {
    if (!range) return;
    since.current!.value = localInput(params.since);
    until.current!.value = localInput(params.until);
    setOpen(true);
  }, [range]);
  const apply = () => {
    const chosen = rangeSeconds(since.current!.value, until.current!.value);
    setError(chosen.error || '');
    if (!chosen.error) go(frame, { since: String(chosen.since), until: String(chosen.until) });
  };
  return (
    <>
      <div className="runs-windows" role="group" aria-label="Time range">
        {Object.keys(WINDOWS).map((w) => (
          <button key={w} type="button" className="btn btn-ghost btn-sm" data-window={w} aria-pressed={!custom && w === current} onClick={() => go(frame, { since: '', until: '' }, { window: w })}>{w}</button>
        ))}
        <button type="button" className="btn btn-ghost btn-sm" aria-controls="runsRange" aria-expanded={open} aria-pressed={custom} onClick={() => setOpen(!open)}>Custom</button>
      </div>
      <form id="runsRange" className="form-row runs-range" hidden={!open} onSubmit={(ev) => { ev.preventDefault(); apply(); }}>
        <label htmlFor="runsSince">From</label><input ref={since} type="datetime-local" id="runsSince" />
        <label htmlFor="runsUntil">To</label><input ref={until} type="datetime-local" id="runsUntil" />
        <button type="submit" className="btn btn-primary btn-sm">Apply</button>
        <span id="runsRangeError" className="runs-range-error" role="alert">{error}</span>
      </form>
    </>
  );
}

const statusName = (value: string) => (value === 'none' ? NO_AGENT : (STATUS as Record<string, string[]>)[value]?.[0] || value);

function Choice({ name, all, value = '', facets, choose }: { name: string; all: string; value?: string; facets: Runs['facets']; choose: (value: string) => void }) {
  const options = facets?.[name] || [];
  const same = options.find((o) => o.value.toLowerCase() === value.toLowerCase());
  const text = name === 'status' ? statusName : (v: string) => v;
  return (
    <select aria-label={`Filter runs by ${name}`} data-filter={name} value={same ? same.value : value} onChange={(ev) => choose(ev.target.value.trim())}>
      <option value="">{all}</option>
      {value && !same && <option value={value}>{text(value)}</option>}
      {options.map((o) => <option key={o.value} value={o.value}>{`${text(o.value)} (${o.count})`}</option>)}
    </select>
  );
}

const isFiltered = ({ state }: Frame) => Boolean(state.repo || state.search || FILTERS.some((f) => state.params?.[f]));

function Filters({ facets }: { facets: Runs['facets'] }) {
  const frame = useFrame();
  const params = paramsOf(frame);
  const choice = (name: string, all: string) => <Choice name={name} all={all} value={params[name]} facets={facets} choose={(value) => go(frame, { [name]: value })} />;
  return (
    <form className="form-row runs-filters" onSubmit={(ev) => ev.preventDefault()}>
      <Choice name="repo" all="All repos" value={frame.state.repo} facets={facets} choose={(repo) => go(frame, {}, { repo })} />
      {choice('client', 'All clients')}
      {choice('model', 'All models')}
      <TextFilter value={params.agent || ''} placeholder="Agent ID" aria-label="Filter runs by agent ID" onDone={(agent) => go(frame, { agent })} />
      {choice('status', 'All statuses')}
      <button type="button" className="btn btn-ghost btn-sm" data-action="clear-filters" hidden={!isFiltered(frame)} onClick={() => frame.ui.navigate('runs', { repo: '', search: '', params: keepRange(params) as Params })}>Clear filters</button>
    </form>
  );
}

const Sub = ({ children, muted = true, title }: { children: ReactNode; muted?: boolean; title?: string }) => <div className={muted ? 'muted runs-sub' : 'runs-sub'} title={title}>{children}</div>;

function Status({ run, data }: { run: Run; data: Runs }) {
  if (!run.status) return ['complete', 'partial'].includes(stateOf(data, 'agents')) ? <span className="muted">{NO_AGENT}</span> : '—';
  const [label, look] = (STATUS as Record<string, string[]>)[run.status] || [run.status, 'badge'];
  return (
    <>
      <span className={look}>{label}</span>
      {run.quiet && <>{' '}<span className="badge badge-info">Quiet</span><Sub>{`Last model or tool event ${relTime(run.last_activity_at)}`}</Sub></>}
      {!run.quiet && run.status === 'working' && !run.last_activity_at && <Sub>Activity not known</Sub>}
    </>
  );
}

function Outcome({ run, data }: { run: Run; data: Runs }) {
  const links = run.links || [];
  if (links.length === 0) return ['complete', 'partial'].includes(outcomeState(data, 'pull_requests')) ? <span className="muted">No link known</span> : '—';
  const rest = links.slice(MAX_LINKS);
  const full = (link: PullRequest) => `${link.repo}#${link.number}`;
  return (
    <>
      {links.slice(0, MAX_LINKS).map((link) => {
        const [label, look] = (LINK_STATE as Record<string, string[]>)[link.state] || [link.state, 'badge'];
        return (
          <div key={full(link)} className="runs-outcome">
            {/^https:\/\//.test(link.url || '')
              ? <a href={link.url} target="_blank" rel="noopener noreferrer" title={full(link)} aria-label={`Pull request ${full(link)}`}>{`#${link.number}`}</a>
              : <span title={full(link)}>{`#${link.number}`}</span>}
            {' '}<span className={look}>{label}</span>
            {!link.certain && <Sub muted={false} title={(UNCERTAIN as Record<string, string>)[link.reason || '']}>Uncertain link</Sub>}
            <Sub>{`${findingsText(link, data)}, CI not known`}</Sub>
          </div>
        );
      })}
      {rest.length > 0 && <Sub title={rest.map(full).join('\n')}>{`and ${rest.length} more`}</Sub>}
    </>
  );
}

function RatingCell({ run, data, title, rate }: { run: Run; data: Runs; title: string; rate: () => void }) {
  const { rating } = run;
  const [label, look] = (RATING as Record<string, string[]>)[rating?.rating || ''] || [];
  const note = rating?.note || '';
  const canRate = outcomeState(data, 'ratings') === 'complete';
  return (
    <>
      {label && <span className={look}>{label}</span>}
      {rating?.labels && rating.labels.length > 0 && <Sub muted={false}>{rating.labels.join(', ')}</Sub>}
      {note && <Sub title={note}>{note.length > MAX_NOTE ? `${note.slice(0, MAX_NOTE).trimEnd()}…` : note}</Sub>}
      {rating?.note_hidden && <Sub>Has text you cannot see</Sub>}
      {canRate && (
        <button type="button" className={`btn btn-ghost btn-sm${rating ? ' runs-rate-again' : ''}`} data-target="rate" aria-label={`${rating ? 'Edit rating' : 'Rate'}, ${title}`} onClick={rate}>
          {rating ? 'Edit' : 'Rate'}
        </button>
      )}
      {!canRate && !rating && '—'}
    </>
  );
}

function Row({ run, data, rate }: { run: Run; data: Runs; rate: () => void }) {
  const { state, ui } = useFrame();
  const title: string = runTitle(run);
  const link = (text: string, about: string, target: string, view: string, place: Place) => (
    <button type="button" className="runs-link" data-target={target} aria-label={`${text}, ${about}`} onClick={() => ui.navigate(view, { repo: '', search: '', window: linkWindow(run, state), ...place })}>{text}</button>
  );
  const [agent, ...others] = run.agents || [];
  const more = (list: string[]) => list.length > 0 && <Sub>{list.join(', ')}</Sub>;
  const cost = costCell(run, data);
  const errors = errorCell(run, data);
  const tokens = Number(run.input_tokens || 0) + Number(run.output_tokens || 0);
  const times = [
    run.first_activity_at && `First activity ${fmtLocalTime(run.first_activity_at)}`,
    run.last_activity_at && `Last activity ${fmtLocalTime(run.last_activity_at)}`,
    run.last_seen_at && `Agent last seen ${fmtLocalTime(run.last_seen_at)}`,
  ].filter(Boolean).join('\n');
  return (
    <tr className={run.status === 'blocked' ? 'row-error' : undefined} data-row={run.key}>
      <td className="runs-title">
        <div>{title}</div>
        {(run.traces > 0 || run.mcp_session_id) && (
          <div className="runs-sub runs-links">
            {run.traces > 0 && link(plural(run.traces, 'trace'), title, 'traces', 'telemetry', { subview: 'traces', params: run.trace_session_id ? { session_id: run.trace_session_id } : { trace_id: run.trace_id! } })}
            {run.mcp_session_id && link(plural(run.mcp_calls, 'MCP call'), title, 'calls', 'telemetry', { subview: 'sessions', params: { session_id: run.mcp_session_id } })}
          </div>
        )}
      </td>
      <td className="mono">
        {!agent && '—'}
        {agent && (agent.registered
          ? link(agent.agent_id, 'open agent', 'agent', 'agents', { search: agent.agent_id })
          : <span title="Named by a trace or an MCP call. No agent registered with this ID.">{agent.agent_id}</span>)}
        {more(others.map((a) => a.agent_id))}
      </td>
      <td className="mono">{run.repos[0] || '—'}{more(run.repos.slice(1))}</td>
      <td className="mono">{shortModel(run.models[0]) || '—'}{more(run.models.slice(1).map(shortModel))}</td>
      <td><Status run={run} data={data} /></td>
      <td className="tabular" title={times}>{relTime(run.last_activity_at || run.last_seen_at)}{!run.last_activity_at && run.last_seen_at ? <Sub>agent seen</Sub> : null}</td>
      <td className="num tabular" title={cost.title || undefined}>{cost.text}{tokens > 0 && <Sub>{`${fmtTokens(tokens)} tokens`}</Sub>}</td>
      <td className="num tabular" title={errors.title}>{errors.count > 0 ? <span className="badge badge-danger">{errors.text}</span> : errors.text}</td>
      <td><Outcome run={run} data={data} /></td>
      <td><RatingCell run={run} data={data} title={title} rate={rate} /></td>
    </tr>
  );
}

function Notes({ data, error }: Answer) {
  const notes: string[] = [...sourceNotes(data, fmtLocalTime), ...outcomeNotes(data)];
  const numbers: { label: string; value: string; detail: string }[] = outcomeNumbers(data);
  return (
    <>
      {error && <div className="runs-note runs-note-error" role="alert">{`${error} The list is from the last successful refresh.`}</div>}
      {notes.length > 0 && <div className="runs-note" role="status">{notes.map((n) => <div key={n}>{n}</div>)}</div>}
      {numbers.length > 0 && (
        <dl className="runs-numbers">
          {numbers.map((n) => <div key={n.label}><dt>{n.label}</dt><dd><strong className="tabular">{n.value}</strong>{' '}<span className="muted">{n.detail}</span></dd></div>)}
        </dl>
      )}
    </>
  );
}

const totalOf = (data: Runs) => (data.total_partial ? `${data.total}+` : data.total);

// from is what the rows are of. The address can already name another page, which the buttons then
// count from. With other filters there is nothing to count from until their rows are here.
function List({ data, from, rate }: { data: Runs; from: Frame; rate: (run: Run) => void }) {
  const frame = useFrame();
  const page = pageOf(paramsOf(from));
  const wait = scopeOf(frame.state) !== scopeOf(from.state) || undefined;
  const turn = (to: number) => { if (!wait) go(frame, to > 1 ? { page: String(to), end: isCustom(paramsOf(frame)) ? '' : data.until } : {}); };
  const last = data.offset + data.runs.length;
  let body: ReactNode;
  if (data.runs.length > 0) {
    body = (
      <TableArea label="Runs">
        <table className="data-table runs-table">
          <thead>
            <tr>
              {['Title', 'Agent', 'Repo', 'Model', 'Status', 'Last activity'].map((name) => <th key={name} scope="col">{name}</th>)}
              <th scope="col" className="num">Cost</th><th scope="col" className="num">Errors</th><th scope="col">Outcome</th><th scope="col">Rating</th>
            </tr>
          </thead>
          <tbody>{data.runs.map((run) => <Row key={run.key} run={run} data={data} rate={() => rate(run)} />)}</tbody>
        </table>
      </TableArea>
    );
  } else if (data.total > 0) {
    body = <EmptyState title="This page is empty" action={<button type="button" className="btn btn-ghost btn-sm" aria-disabled={wait} onClick={() => turn(1)}>First page</button>}>Go back to newer runs.</EmptyState>;
  } else if (isFiltered(frame)) {
    body = <EmptyState title="No runs match these filters">Try a longer time range or clear the filters.</EmptyState>;
  } else {
    body = <EmptyState title="No runs in this period">Try a longer time range.</EmptyState>;
  }
  return (
    <>
      {body}
      {data.total > 0 && (
        <div className="runs-pager" role="group" aria-label="Pages">
          <button type="button" className="btn btn-ghost btn-sm" data-action="newer" disabled={page <= 1} aria-disabled={wait} onClick={() => turn(page - 1)}>Newer</button>
          <span className="muted tabular">
            {data.runs.length > 0 ? `${data.offset + 1}–${last} of ${totalOf(data)}${page > 1 ? `, up to ${fmtLocalTime(data.until)}` : ''}` : `0 of ${totalOf(data)}`}
          </span>
          <button type="button" className="btn btn-ghost btn-sm" data-action="older" disabled={last >= data.total} aria-disabled={wait} onClick={() => turn(page + 1)}>Older</button>
        </div>
      )}
    </>
  );
}

interface Form { run: Run; title: string; data: Runs }

function RunsPage({ loaded, failure }: PageProps<Answer>) {
  const { root, state, ui } = useFrame();
  const params = state.params || {};
  const { window: current, note } = runsWindow(state.window);
  const clamped = isCustom(params) ? '' : note;
  const answer = failure ? null : loaded?.data;

  useLayoutEffect(() => {
    if (answer) ui.setSearchSummary(answer.data.runs.length, totalOf(answer.data), 'runs');
    else if (failure) ui.setSearchSummary(0, null);
  }, [loaded, failure]);

  // The form is for a run as it was when the form was opened. It is not part of the list, so a
  // refresh does not touch it. Text of a form that was closed by accident is kept by run.
  const [form, setForm] = useState<Form | null>(null);
  const [drafts] = useState(() => new Map<string, Draft>());
  const here = useRef(true);
  const refresh = useRef(ui.refresh);
  refresh.current = ui.refresh;
  useEffect(() => { here.current = true; return () => { here.current = false; }; }, []);

  return (
    <section className="panel-card runs-view" data-view="runs">
      <TimeRange params={params} current={current} />
      <Filters facets={loaded?.data.data.facets} />
      <div className="runs-note" role="status" hidden={!clamped}>{clamped}</div>
      <div className="runs-notes">{answer && <Notes {...answer} />}</div>
      <div className="runs-list">
        {failure && <ErrorState message={failure.message || 'Failed to load runs'} retry={() => ui.refresh()} />}
        {!failure && !answer && <Skeleton rows={5} />}
        {answer && <List data={answer.data} from={loaded!.frame} rate={(run) => setForm({ run, title: runTitle(run), data: answer.data })} />}
      </div>
      <div>
        {form && (
          <RatingForm
            run={form.run}
            title={form.title}
            data={form.data}
            drafts={drafts}
            onSaved={() => { if (here.current) refresh.current(); }}
            onClosed={() => {
              setForm(null);
              // A browser may not have given the focus to the button, and a refresh may have replaced it.
              const row = [...root.querySelectorAll<HTMLElement>('.runs-table tr')].find((tr) => tr.dataset.row === form.run.key);
              row?.querySelector<HTMLElement>('[data-target="rate"]')?.focus();
            }}
          />
        )}
      </div>
    </section>
  );
}

export default definePage<Answer>({
  id: 'runs',
  title: 'Runs',
  searchPlaceholder: 'Search runs by title, agent or session ID…',
  Page: RunsPage,
  keyOf: (frame) => buildRunsQuery(frame.state),
  load,
  searches: () => true,
});
