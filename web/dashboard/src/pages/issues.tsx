// Errors: groups of equal errors, their history, and whether they are resolved.
import { fmtLocalTime, relTime } from '@app/components.js';
import { periodFor } from '@app/views/home.js';
import { affected, apiPath, count, filterCount, FILTERS, isLow, NAMES, notesFor, orEarlier, PAGE, paramsFor, placeFrom, showCount, STATES, trendSteps } from '@app/views/issue-rules.js';
import { type RefObject, useLayoutEffect, useRef, useState } from 'react';
import { Chart, Sparkline } from '../shared/chart';
import { definePage, type Frame, type PageProps, useFrame } from '../shared/page';
import { EmptyState, ErrorState, Link, Skeleton, TableArea, When } from '../shared/parts';

interface Names { total: number; top: { name: string; count: number }[] }
interface Issue {
  fingerprint: string;
  error_type: string; // empty when the period has no error of it
  error_types: string[];
  count: number;
  first_seen: string;
  first_seen_partial?: boolean;
  last_seen: string;
  state: string;
  resolved_at?: string;
  trend: number[];
  agents: Names;
  repos: Names;
  clients: Names;
  sample_trace_id?: string;
  sample_message?: string;
}
interface Counted { // see IssueList and IssueDetail in internal/traces/issues_query.go
  step: 'hour' | 'day';
  steps: string[];
  covered_from: string;
  covered_to: string;
  complete: boolean;
  first_seen_complete: boolean;
  grouped_by: string;
  can_resolve: boolean;
  other: number;
}
interface List extends Counted { total: number; counts: Record<string, number>; offset: number; issues: Issue[] }
interface Detail extends Counted { issue: Issue; samples: { trace_id: string; seen: string; message?: string }[] }
type Answer = { kind: 'list'; data: List } | { kind: 'issue'; data: Detail } | { kind: 'gone' } | { kind: 'off' };

const placeOf = (frame: Frame) => placeFrom(frame.state.params);
const periodOf = (frame: Frame) => periodFor(frame.state.window);
const go = (frame: Frame, place: { issue?: string; filter?: string; page?: number }) => frame.ui.navigate('issues', { params: paramsFor(place) });

async function load(frame: Frame, signal?: AbortSignal): Promise<Answer | undefined> {
  const place = placeOf(frame);
  const period = periodOf(frame);
  // Hours of a week are too fine for the small charts of the list.
  const step = place.issue || period.window === '24h' ? period.step : 'day';
  let data;
  try {
    data = await frame.api.get(apiPath(frame.state, period, place, step), { signal });
  } catch (err) {
    if ((err as { status?: number })?.status === 404 && place.issue) return { kind: 'gone' };
    throw err;
  }
  if (data.enabled === false) return { kind: 'off' };
  if (place.issue) return { kind: 'issue', data };
  if (data.issues.length === 0 && data.total > 0 && !signal?.aborted) {
    go(frame, { ...place, page: Math.ceil(data.total / PAGE) }); // the list got shorter
    return undefined;
  }
  return { kind: 'list', data };
}

function StateBadge({ state }: { state: string }) {
  const { label, badge, about } = (STATES as Record<string, { label: string; badge: string; about: string }>)[state] || { label: state, badge: '', about: '' };
  return <span className={`badge ${badge}`.trim()} title={about}>{label}</span>;
}

function IssueRow({ issue, data, frame }: { issue: Issue; data: List; frame: Frame }) {
  const low = isLow(data);
  const steps = trendSteps(data, issue.trend, periodOf(frame));
  const highest = Math.max(0, ...steps.map((s) => s.value || 0));
  return (
    <tr data-row={issue.fingerprint}>
      <td>
        <Link className="issue-name" view="issues" to={{ params: paramsFor({ ...placeOf(frame), issue: issue.fingerprint }) }}>{issue.error_type || 'error'}</Link>
        <span className="issue-text" title={issue.sample_message || ''}>{issue.sample_message || (issue.sample_trace_id ? '' : 'The trace was deleted.')}</span>
      </td>
      <td><StateBadge state={issue.state} /></td>
      <td className="num">{showCount(issue.count, low)}</td>
      <td><Sparkline steps={steps} label={`Errors by ${data.step}, highest ${showCount(highest, low)}`} /></td>
      <td>{affected(issue, low).join(', ') || <span className="muted">Not recorded</span>}</td>
      <td><When at={issue.first_seen}>{orEarlier(issue, relTime(issue.first_seen))}</When></td>
      <td><When at={issue.last_seen} /></td>
    </tr>
  );
}

function IssueList({ data, frame, stale }: { data: List; frame: Frame; stale: boolean }) {
  const now = useFrame();
  const low = isLow(data);
  const place = placeOf(frame);
  const wanted = placeOf(now);
  const step = (by: number, label: string, off: boolean) => (
    <button type="button" className="btn btn-ghost btn-sm" aria-disabled={off} onClick={() => { if (!off) go(now, { ...wanted, page: wanted.page + by }); }}>{label}</button>
  );
  return (
    <section className={`panel-card${stale ? ' is-stale' : ''}`} aria-label="Error list">
      <div className="filter-strip" role="group" aria-label="State">
        {FILTERS.map((f) => (
          <button key={f.id} type="button" className="filter-pill" data-filter={f.id} aria-pressed={f.id === wanted.filter} onClick={() => go(now, { filter: f.id })}>
            {`${f.label} ${showCount(filterCount(data.counts, f.id), low)}`}
          </button>
        ))}
      </div>
      <div className="issue-list">
        {data.issues.length === 0
          ? <EmptyState title={FILTERS.find((f) => f.id === place.filter)!.none}>{data.complete ? '' : 'Only a part of the period was counted.'}</EmptyState>
          : (
            <TableArea label="Errors">
              <table className="data-table issue-table">
                <thead>
                  <tr>
                    <th scope="col">Error</th>
                    <th scope="col" className="issue-col-state">State</th>
                    <th scope="col" className="num issue-col-count">Count</th>
                    <th scope="col" className="issue-col-trend">Trend</th>
                    <th scope="col" className="issue-col-names">Affects</th>
                    <th scope="col" className="issue-col-time">First seen</th>
                    <th scope="col" className="issue-col-time">Last seen</th>
                  </tr>
                </thead>
                <tbody>{data.issues.map((issue) => <IssueRow key={issue.fingerprint} issue={issue} data={data} frame={frame} />)}</tbody>
              </table>
            </TableArea>
          )}
      </div>
      {data.total > PAGE && (
        <div className="pagination-bar">
          <span className="muted tabular">{`${data.offset + 1} to ${data.offset + data.issues.length} of ${showCount(data.total, low)}`}</span>
          <span className="issue-pages">
            {step(-1, 'Previous', place.page <= 1)}
            {step(1, 'Next', place.page * PAGE >= data.total)}
          </span>
        </div>
      )}
    </section>
  );
}

function NameTable({ title, param, names, low }: { title: string; param: string; names: Names; low: boolean }) {
  const { top, total } = names;
  if (top.length === 0) return <p className="muted">No errors in this period.</p>;
  const more = total - top.filter((n) => n.name).length;
  return (
    <>
      <TableArea label={title}>
        <table className="data-table issue-name-table">
          <thead><tr><th scope="col">Name</th><th scope="col" className="num issue-col-count">Errors</th></tr></thead>
          <tbody>
            {top.map((n) => (
              <tr key={n.name} data-row={n.name || '-'}>
                <td>
                  {n.name && param
                    ? <Link view="telemetry" to={{ subview: 'traces', params: { [param]: n.name } }}>{n.name}</Link>
                    : n.name || <span className="muted">Not recorded</span>}
                </td>
                <td className="num">{showCount(n.count, low)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </TableArea>
      {more > 0 && <p className="muted">And {showCount(more, low)} more.</p>}
    </>
  );
}

function Samples({ data }: { data: Detail }) {
  if (data.samples.length === 0) {
    return <p className="muted">{data.issue.count > 0 ? 'The traces of this error were deleted. The numbers stay.' : 'No errors in this period.'}</p>;
  }
  return (
    <TableArea label="Traces">
      <table className="data-table issue-samples">
        <thead><tr><th scope="col" className="issue-col-trace">Trace</th><th scope="col" className="issue-col-time">Seen</th><th scope="col">Message</th></tr></thead>
        <tbody>
          {data.samples.map((s) => (
            <tr key={s.trace_id} data-row={s.trace_id}>
              <td className="mono"><Link view="telemetry" to={{ subview: 'traces', params: { trace_id: s.trace_id } }}>{s.trace_id}</Link></td>
              <td><When at={s.seen} /></td>
              <td><span className="issue-text" title={s.message || ''}>{s.message || ''}</span></td>
            </tr>
          ))}
        </tbody>
      </table>
    </TableArea>
  );
}

// Resolves or reopens the open error. The button stays usable for the focus.
function StateButton({ state, stale, change }: { state: string; stale: boolean; change: (action: 'resolve' | 'reopen') => Promise<void> }) {
  const { ui } = useFrame();
  const [saving, setSaving] = useState(false);
  const action = state === 'resolved' ? 'reopen' : 'resolve';
  const onClick = async () => {
    if (saving || stale) return; // another error is on its way
    setSaving(true);
    try {
      await change(action);
      ui.emitToast(action === 'resolve' ? 'Marked as resolved' : 'Opened again', 'ok');
    } catch (err) {
      ui.emitToast(`Could not ${action} this error: ${(err as Error)?.message || 'request failed'}`, 'danger');
    } finally {
      setSaving(false);
    }
  };
  return (
    <button type="button" className="btn" aria-disabled={saving || undefined} title={action === 'reopen' ? 'Show it as open again' : 'It returns by itself when it is seen again'} onClick={() => void onClick()}>
      {action === 'reopen' ? 'Reopen' : 'Resolve'}
    </button>
  );
}

function IssueDetail({ data, frame, stale, title, change }: { data: Detail; frame: Frame; stale: boolean; title: RefObject<HTMLHeadingElement | null>; change: (action: string) => Promise<void> }) {
  const { issue } = data;
  const low = isLow(data);
  const facts = [
    ['Errors in this period', showCount(issue.count, low)],
    ['First seen', orEarlier(issue, fmtLocalTime(issue.first_seen))],
    ['Last seen', `${fmtLocalTime(issue.last_seen)} (${relTime(issue.last_seen)})`],
    ['Resolved', fmtLocalTime(issue.resolved_at)],
    ['Types', issue.error_types.length > 1 ? issue.error_types.join(', ') : ''],
  ].filter(([, value]) => value);
  return (
    <div className={stale ? 'is-stale' : undefined}>
      <div className="issue-back"><Link view="issues" to={{ params: paramsFor({ ...placeOf(frame), issue: '' }) }}>‹ All errors</Link></div>
      <section className="panel-card" aria-label="Error">
        <div className="panel-head">
          <div className="issue-title">
            <h2 className="panel-title" tabIndex={-1} ref={title}>{issue.error_type || 'Error without a type in this period'}</h2>
            <StateBadge state={issue.state} />
          </div>
          {data.can_resolve && <StateButton key={issue.fingerprint} state={issue.state} stale={stale} change={change} />}
        </div>
        {issue.sample_message && <pre className="issue-message" tabIndex={0} role="region" aria-label="Message">{issue.sample_message}</pre>}
        <dl className="def-grid">{facts.map(([label, value]) => <div key={label}><dt>{label}</dt><dd>{value}</dd></div>)}</dl>
      </section>
      <section className="panel-card" aria-label="Errors over time">
        <h2 className="panel-title">Errors over time</h2>
        <Chart title="Errors" steps={trendSteps(data, issue.trend, periodOf(frame))} unit={data.step} format={count} />
      </section>
      <section className="panel-card" aria-label="Recent traces">
        <h2 className="panel-title">Recent traces</h2>
        <Samples data={data} />
      </section>
      <div className="issue-names">
        {NAMES.map((n) => (
          <section key={n.key} className="panel-card" aria-label={n.title}>
            <h2 className="panel-title">{n.title}</h2>
            <NameTable title={n.title} param={n.param} names={issue[n.key as 'agents' | 'repos' | 'clients']} low={low} />
          </section>
        ))}
      </div>
    </div>
  );
}

function IssuesPage({ loaded, stale, failure, replace }: PageProps<Answer>) {
  const frame = useFrame();
  const page = useRef<HTMLElement>(null);
  const message = useRef<HTMLDivElement>(null);
  const title = useRef<HTMLHeadingElement>(null);
  const seen = useRef<string>(undefined); // the error that was open before, '' for the list
  const answer = failure ? null : loaded?.data;

  // Opening or closing an error moves the focus along, unless it is on something outside of this page.
  useLayoutEffect(() => {
    if (!loaded && !failure) return;
    const before = seen.current;
    const place = placeOf(failure ? frame : loaded!.frame);
    seen.current = place.issue;
    if (before === undefined || before === place.issue) return;
    const held = document.activeElement;
    if (held && held !== document.body && !page.current!.contains(held)) return;
    const row = [...page.current!.querySelectorAll<HTMLElement>('.issue-table tr')].find((tr) => tr.dataset.row === before);
    const target = title.current || message.current || row?.querySelector('a')
      || page.current!.querySelector<HTMLElement>(`[data-filter="${place.filter}"]`);
    target?.focus();
  }, [loaded, failure]);

  const change = async (action: string) => {
    const from = loaded!;
    const period = periodOf(from.frame);
    const data = await frame.api.post(apiPath(from.frame.state, period, placeOf(from.frame), period.step), { action });
    replace(from, { kind: 'issue', data });
  };
  const counted = answer?.kind === 'list' || answer?.kind === 'issue';
  const note = counted ? notesFor(answer.data, periodOf(loaded!.frame)) : '';
  return (
    <section className="issues-view" data-view="issues" ref={page}>
      <p className="issue-note" role="status" hidden={!note}>{note}</p>
      {!counted && (
        <div tabIndex={-1} ref={message}>
          {failure ? <ErrorState message={failure.message} retry={() => frame.ui.refresh()} />
            : !answer ? <Skeleton />
              : answer.kind === 'off' ? <EmptyState title="Tracing is off">Turn on trace collection on the server to see errors here.</EmptyState>
                : (
                  <EmptyState
                    title="This error is not in this period"
                    action={<button type="button" className="btn btn-ghost btn-sm" onClick={() => go(frame, { ...placeOf(frame), issue: '' })}>All errors</button>}
                  >
                    It may be older, or its data may be deleted. Try a longer time window.
                  </EmptyState>
                )}
        </div>
      )}
      {answer?.kind === 'list' && <IssueList data={answer.data} frame={loaded!.frame} stale={stale} />}
      {answer?.kind === 'issue' && <IssueDetail data={answer.data} frame={loaded!.frame} stale={stale} title={title} change={change} />}
    </section>
  );
}

export default definePage<Answer>({
  id: 'issues',
  title: 'Errors',
  searchPlaceholder: 'Search has no effect on this page',
  Page: IssuesPage,
  keyOf(frame) {
    const place = placeOf(frame);
    return JSON.stringify([frame.state.repo, periodOf(frame).window, place.issue || [place.filter, place.page]]);
  },
  load,
});
