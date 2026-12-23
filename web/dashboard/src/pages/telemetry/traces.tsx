// The list of traces: totals of the period, the most frequent errors, and the traces page by page.
import { fmtDur, fmtLocalTime, fmtTokens, relTime } from '@app/components.js';
import { duration } from '@app/views/agent-facts.js';
import { cleanAgentTitle, shortModel } from '@app/views/agent-rules.js';
import { costTitle, fmtCost, markMatches } from '@app/views/telemetry-format.js';
import { buildTracesQuery, clampTraceWindow, fmtPct, FROM_SESSION, MAX_TOP_ERRORS, newOnPage, nsToMs, partialDataNote } from '@app/views/telemetry-rules.js';
import { emptyHint, filtersFrom, ignoresRepo, shortId } from '@app/views/trace-filters.js';
import { createElement, Fragment, type ReactNode, useRef } from 'react';
import { type Place, useFrame } from '../../shared/page';
import { EmptyState, ErrorState, namesOf, Skeleton, TableArea } from '../../shared/parts';
import { Banner, Heads, type Part, useSummary } from './parts';
import { type Finding, type Found, IdMatch, type OnFilter, type OnFind, TraceFilters } from './trace-filters';

// A page that is not the first. Its scope is the address of the list without pages. A page of a list
// without a text search also has a number, the traces of the pages before, and the page before.
export interface OlderPage { scope: string; until: string; after?: string; number?: number; seen?: Set<string>; before?: OlderPage | null }

const count = (n: unknown) => Number(n || 0).toLocaleString('en-US');

// Says whose traces the list shows, in words.
function Whose({ filters, traces, onFilter }: { filters: any; traces: any[]; onFilter: OnFilter }) {
  const { state } = useFrame();
  if (!ignoresRepo(filters)) return null;
  const { agent_id: agent, session_id: session } = filters;
  const title = session ? cleanAgentTitle(traces.find((t) => t.title)?.title) : '';
  return (
    <div className="deeplink-bar" role="status">
      <span>
        {'Traces of '}
        {agent && <>agent <strong>{agent}</strong></>}
        {agent && session && ', '}
        {session && <>session <strong className="mono" title={session}>{shortId(session)}</strong></>}
        {title && `: ${title}`}
      </span>
      {state.repo && <span className="muted">In all projects, because one agent can work in several.</span>}
      <button type="button" className="btn btn-ghost btn-sm" onClick={() => onFilter({ session_id: '', agent_id: '' })}>Show all agents</button>
    </div>
  );
}

function Total({ name, title, danger, children }: { name: string; title?: string; danger?: boolean; children: ReactNode }) {
  return (
    <div className="trace-kpi-item">
      <span className="kpi-label">{name}</span>
      <strong className={`trace-kpi-val tabular${danger ? ' text-danger' : ''}`} title={title}>{children}</strong>
    </div>
  );
}

function Totals({ roll }: { roll: any }) {
  const timed = roll.latency_samples !== 0; // older servers do not send it
  return (
    <div className="trace-kpi-strip">
      <Total name="Traces">{count(roll.total_traces)}</Total>
      <Total name="Steps">{count(roll.total_spans)}</Total>
      <Total name="Errors" danger={Number(roll.error_spans || 0) > 0}>{count(roll.error_spans)}</Total>
      <Total name="P50 / P95" title={timed ? undefined : 'No span in this window has a duration'}>{timed ? `${fmtDur(roll.p50_latency_ms)} / ${fmtDur(roll.p95_latency_ms)}` : '—'}</Total>
      <Total name="Tokens (In / Out)">{`${fmtTokens(roll.input_tokens)} / ${fmtTokens(roll.output_tokens)}`}</Total>
      <Total name="Cache hits">{fmtPct(roll.cache_hit_pct)}</Total>
      <Total name="Cost" title={costTitle(roll.cost_usd, roll.cost_estimated) || undefined}>{fmtCost(roll.cost_usd, roll.cost_estimated)}</Total>
    </div>
  );
}

function TopErrors({ groups, onOpen }: { groups: any[]; onOpen: (trace: string) => void }) {
  const { ui } = useFrame();
  if (groups.length === 0) return null;
  return (
    <div className="trace-errors-strip">
      <span className="kpi-label">Most frequent errors</span>
      {groups.slice(0, MAX_TOP_ERRORS).map((g, i) => {
        const text = g.sample_message || g.error_type || 'error';
        return (
          <button key={i} type="button" className="trace-error-chip" title={`${text}\nOpen an example`} onClick={() => { if (g.sample_trace_id) onOpen(g.sample_trace_id); }}>
            <strong className="tabular">{`${count(g.count)} ×`}</strong>
            <span className="trace-error-msg">{text}</span>
          </button>
        );
      })}
      <button type="button" className="link-btn" onClick={() => ui.navigate('issues')}>All errors</button>
    </div>
  );
}

// What a text search looked at, so a short or empty list is not read as complete.
function Coverage({ info, page, onOlder, onNewest }: { info: any; page: OlderPage | null; onOlder: () => void; onNewest: () => void }) {
  if (page?.number || (!info && !page)) return null; // the buttons below the list say it
  const notes = [];
  if (page) notes.push(`Showing matches up to ${fmtLocalTime(Date.parse(page.until))}.`);
  if (info?.since_ns) notes.push(`Searched back to ${fmtLocalTime(nsToMs(info.since_ns))}.`);
  if (info?.recent_spans) {
    const n = count(info.recent_spans);
    notes.push(info.indexed
      ? `No matching prompt, reply or error${info.since_ns ? ' in that time' : ''}. IDs, names and tool data were checked in the newest ${n} spans only.`
      : `Only the newest ${n} spans were searched, because the text index could not be used.`);
  }
  if (notes.length === 0 && !info?.older_until) return null;
  return (
    <div className="deeplink-bar">
      <span className="muted text-xs" role="status">{notes.join(' ')}</span>
      {info?.older_until && <button type="button" className="btn btn-ghost btn-sm" onClick={onOlder}>Search older</button>}
      {page && <button type="button" className="btn btn-ghost btn-sm" onClick={onNewest}>Back to newest</button>}
    </div>
  );
}

function Pager({ list, page, onOlder, onPage }: { list: any; page: OlderPage | null; onOlder: () => void; onPage: (page: OlderPage | null) => void }) {
  if (list?.search || (page ? !page.number : !list?.older_until)) return null; // a search has no pages
  const button = (text: string, onClick: () => void, off = false) => <button type="button" className="btn btn-ghost btn-sm" disabled={off} onClick={onClick}>{text}</button>;
  return (
    <nav className="pagination-bar" aria-label="Pages of traces">
      <span className="muted">{page ? `Page ${page.number}, up to ${fmtLocalTime(Date.parse(page.until))}` : 'Page 1, newest traces'}</span>
      <span className="traces-pager-buttons">
        {Number(page?.number) > 2 && button('Newest', () => onPage(null))}
        {button('Newer', () => onPage(page?.before || null), !page)}
        {button('Older', onOlder, !list?.older_until)}
      </span>
    </nav>
  );
}

function TraceRow({ trace: t, all, onFilter, onOpen }: { trace: any; all: boolean; onFilter: OnFilter; onOpen: (trace: string) => void }) {
  const { state } = useFrame();
  const id = t.trace_id || '';
  const title = cleanAgentTitle(t.title);
  const start = nsToMs(t.start_ns);
  const agent = t.agent_id || t.session_agent_id;
  return (
    <tr className={t.status === 'error' ? 'row-error' : ''}>
      <td className="mono col-time" title={fmtLocalTime(start)}>{relTime(start)}</td>
      <td>
        <button type="button" className={title ? 'link-btn' : 'link-btn mono'} onClick={() => { if (id) onOpen(id); }}>{title || t.root_op_name || id || '—'}</button>
        <div className="muted mono text-xs" title={id}>{[title && t.root_op_name, shortId(id)].filter(Boolean).join(' · ')}</div>
        {t.match_snippet && (
          <div className="trace-match text-xs">
            <span className="muted">{`In the ${t.match_field}: `}</span>
            {createElement(Fragment, null, ...markMatches((tag: string, attrs: null, text: string) => createElement(tag, attrs, text), t.match_snippet, state.search))}
          </div>
        )}
      </td>
      <td title={!t.agent_id && t.session_agent_id ? FROM_SESSION : undefined}>
        {!agent ? '—' : !all ? agent : <button type="button" className="link-btn" aria-label={`Show only traces of ${agent}`} onClick={() => onFilter({ agent_id: agent })}>{agent}</button>}
      </td>
      <td>{t.client || '—'}{t.model && <div className="muted text-xs">{shortModel(t.model)}</div>}</td>
      <td title={!t.repo && t.session_repo ? FROM_SESSION : undefined}>{t.repo || t.session_repo || '—'}</td>
      <td className="num tabular">{t.span_count || 0}</td>
      <td className="num tabular">{fmtTokens(Number(t.input_tokens || 0) + Number(t.output_tokens || 0))}</td>
      <td className="num tabular">{t.duration_ms >= 3_600_000 ? duration(t.duration_ms / 1000) : fmtDur(t.duration_ms)}</td>
      <td className="num tabular" title={costTitle(t.cost_usd, t.cost_estimated) || undefined}>{fmtCost(t.cost_usd, t.cost_estimated)}</td>
      <td>
        {t.status === 'error' || Number(t.error_count || 0) > 0
          ? <span className="badge badge-danger" title={t.error_type || undefined}>{t.error_count || 1}</span>
          : <span className="muted">None</span>}
      </td>
    </tr>
  );
}

interface Props {
  part?: Part; // undefined while it loads; its path is another one while a new search text loads
  path: string;
  rollups?: Part;
  page: OlderPage | null;
  finding: Finding;
  onFind: OnFind;
  onFilter: OnFilter;
  onOpen: (found: Found, place?: Place) => void;
  onPage: (page: OlderPage | null) => void;
  retry: () => void;
}

export function Traces({ part, path, rollups, page, finding, onFind, onFilter, onOpen, onPage, retry }: Props) {
  const frame = useFrame();
  const { state } = frame;
  const heading = useRef<HTMLHeadingElement>(null);
  const filters = filtersFrom(state.params);
  const ready = part?.path === path;
  const list = ready ? part.data : null;
  const error = ready ? part.error : '';
  const roll = rollups?.data;
  const traces: any[] = newOnPage(part?.data, page);
  const off = part?.data?.enabled === false;
  // Where the list has pages, the server does not count the traces on the others.
  const total = list && !page?.number && !list.older_until ? Number(list.total_traces ?? traces.length) : null;
  const failed = Boolean(error) && !list && !roll;
  useSummary(true, failed || off ? 0 : traces.length, failed || off ? null : total !== null && list.total_partial ? `${total}+` : total, failed || off ? undefined : 'traces');
  if (failed) return <ErrorState message={error} retry={retry} />;

  const banner = (list && error) || rollups?.error;
  if (off) {
    return (
      <>
        {banner && <Banner error={banner} retry={retry} />}
        <div className="panel-card">
          <div className="panel-head"><h3 className="panel-title">Trace Explorer</h3><span className="badge">Disabled</span></div>
          <EmptyState title="OpenTelemetry trace storage is not enabled on this daemon">
            {'Start treedb-repo-mcp with --traces-db <dir> (and optionally --otel-http-addr :4318 or --otel-grpc-addr :4317) to capture and explore span waterfalls.'}
          </EmptyState>
        </div>
      </>
    );
  }

  const scope: string = buildTracesQuery(state, filters);
  const oneAgent = ignoresRepo(filters);
  const clamp = clampTraceWindow(state.window);
  const notes = [
    partialDataNote(roll, list),
    roll && (filters.status || filters.tool_name || (state.search || '').trim()) ? 'The totals are for all traces of this period, not only for the ones listed.' : '',
    state.repo && !oneAgent ? 'Traces that do not record a project are not included.' : '',
  ].filter(Boolean);
  const openTrace = (id: string) => onOpen({ field: 'trace_id', value: id });
  // Another page is read from its top. The buttons below can go away.
  const turnTo = (next: OlderPage | null) => {
    onPage(next);
    heading.current!.focus({ preventScroll: true });
    heading.current!.scrollIntoView({ block: 'nearest' });
  };
  const olderPage = () => turnTo({
    scope,
    until: list.older_until,
    after: list.older_after,
    number: (page?.number || 1) + 1,
    seen: new Set([...(page?.seen || []), ...(list.traces || []).map((t: any) => t.trace_id)]),
    before: page,
  });
  const names = namesOf(traces, (t) => t.trace_id || '');
  let body;
  if (error && !list) body = <ErrorState message={error} retry={retry} />;
  else if (traces.length > 0) {
    body = (
      <TableArea label="Traces">
        <table className="data-table traces-table">
          <Heads of={[['Started', 'col-time'], ['Trace', 'col-trace'], ['Agent', 'col-agent'], ['Client and model', 'col-model'], ['Project', 'col-repo'], ['Steps', 'num col-spans'], ['Tokens', 'num col-tokens'], ['Duration', 'num col-dur'], ['Cost', 'num col-cost'], ['Errors', 'col-status']]} />
          <tbody>{traces.map((t, i) => <TraceRow key={names[i]} trace={t} all={!oneAgent} onFilter={onFilter} onOpen={openTrace} />)}</tbody>
        </table>
      </TableArea>
    );
  } else if (list) body = <EmptyState title={oneAgent ? 'No traces of this agent or session in this period' : 'No traces matched in this window'}>{emptyHint(frame, filters, oneAgent)}</EmptyState>;
  else body = <Skeleton rows={3} />;

  return (
    <>
      {banner && <Banner error={banner} retry={retry} />}
      {clamp.clamped && <div className="trace-clamp-note" role="status">{clamp.note}</div>}
      <TraceFilters filters={filters} refreshed={part} finding={finding} onFind={onFind} onFilter={onFilter} onOpen={(found) => onOpen(found, { search: '' })} />
      <Whose filters={filters} traces={list ? traces : []} onFilter={onFilter} />
      <IdMatch refreshed={part} onOpen={onOpen} />
      {notes.length > 0 && <div className="trace-partial-note" role="status">{notes.join(' ')}</div>}
      {roll && <Totals roll={roll} />}
      <TopErrors groups={roll?.top_errors || []} onOpen={openTrace} />
      <div className="panel-card">
        <div className="panel-head">
          <h3 ref={heading} className="panel-title" id="tracesHeading" tabIndex={-1}>Traces</h3>
          {!list && !error && <span className="muted" role="status">Loading…</span>}
        </div>
        <Coverage
          info={list?.search}
          page={page}
          onOlder={() => onPage({ scope, until: list.search.older_until, after: list.search.older_after })}
          onNewest={() => onPage(null)}
        />
        {body}
        <Pager list={list} page={page} onOlder={olderPage} onPage={turnTo} />
      </div>
    </>
  );
}
