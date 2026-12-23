// Sessions, and the calls of the one that is open.
import { fmtDur, fmtLocalTime, fmtTokens, relTime } from '@app/components.js';
import { buildSessionCallsQuery } from '@app/views/telemetry-rules.js';
import { type ReactNode, useEffect, useState } from 'react';
import { useFrame } from '../../shared/page';
import { EmptyState, ErrorState, namesOf, Skeleton, TableArea } from '../../shared/parts';
import { Banner, CallCell, Errors, type Field, Filters, Heads, type Part, tokensOf, useOpen, useSummary } from './parts';

export const NO_SESSION_FILTERS = { client: '', model: '', agent_id: '' };
export type SessionFilters = typeof NO_SESSION_FILTERS;

const SENT = 200; // as many calls as the server sends
const FIELDS: Field[] = [
  { name: 'client', label: 'Filter sessions by client', placeholder: 'Client (e.g. claude-code)' },
  { name: 'model', label: 'Filter sessions by model', placeholder: 'Model' },
  { name: 'agent_id', label: 'Filter sessions by agent ID', placeholder: 'Agent ID' },
];

function CallsOf({ session, onClose }: { session: string; onClose: () => void }) {
  const { api, state } = useFrame();
  const path: string = buildSessionCallsQuery(state, session);
  const [got, setGot] = useState<Part<any[]> | null>(null);
  const [open, flip] = useOpen();
  const answer = got?.path === path ? got : null;

  // Once for each project and time. A refresh of the page does not ask again.
  useEffect(() => {
    if (answer) return;
    const reading = new AbortController();
    const done = (part: Omit<Part<any[]>, 'path'>) => { if (!reading.signal.aborted) setGot({ path, ...part }); };
    api.get(path, { signal: reading.signal }).then(
      (body) => done({ data: body?.calls || [], error: '' }),
      (err: Error) => done({ data: null, error: err?.message || 'Failed to load session calls' }),
    );
    return () => reading.abort();
  }, [path, answer === null]);

  const calls = answer?.data || [];
  const names = namesOf(calls, (c) => String(c.id || `${c.created_at} ${c.tool}`));
  let body: ReactNode;
  if (!answer) body = <Skeleton rows={4} />;
  else if (!answer.data) body = <ErrorState message={answer.error} retry={() => setGot(null)} />;
  else if (calls.length === 0) body = <EmptyState title="No calls recorded for this session" />;
  else {
    body = (
      <>
        {calls.length >= SENT && <p className="muted">{`The newest ${calls.length} calls.`}</p>}
        <TableArea label="Calls in this session">
          <table className="data-table calls-table">
            <Heads of={[['Time', 'col-time'], ['Tool', 'col-tool'], ['Repo', 'col-repo'], ['Query / Payload', 'col-query'], ['Hits', 'num col-hits'], ['Latency', 'num col-lat'], ['Status', 'col-status']]} />
            <tbody>
              {calls.map((c, i) => {
                const at = c.created_at_iso || c.created_at;
                return (
                  <tr key={names[i]} className={c.is_error ? 'row-error' : ''}>
                    <td className="mono col-time" title={fmtLocalTime(at)}>{relTime(at)}</td>
                    <td className="mono col-tool">{c.tool || '—'}</td>
                    <td className="mono col-repo">{c.repo || '—'}</td>
                    <CallCell call={c} open={open.has(names[i])} onToggle={() => flip(names[i])} />
                    <td className="num tabular col-hits">{c.hits ?? 0}</td>
                    <td className="num tabular col-lat">{fmtDur(c.latency_ms)}</td>
                    <td className="col-status">{c.is_error ? <span className="badge badge-danger">{c.error_type || 'error'}</span> : <span className="badge badge-ok">ok</span>}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </TableArea>
      </>
    );
  }
  return (
    <div className="panel-card session-drawer" data-drawer-session={session}>
      <div className="panel-head">
        <div className="drawer-head-title"><h3 className="panel-title">Session Trace Drawer</h3><span className="badge mono">{session}</span></div>
        <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>Close</button>
      </div>
      {body}
    </div>
  );
}

interface Props {
  part?: Part; // of the filters that are applied, or undefined while they load
  applied: SessionFilters;
  linked: string; // the session that the address names
  onApply: (filters: SessionFilters) => void;
  retry: () => void;
}

export function Sessions({ part, applied, linked, onApply, retry }: Props) {
  const [open, setOpen] = useState({ id: linked, times: 0 }); // opened again, its calls are loaded again
  const [from, setFrom] = useState(linked);
  if (from !== linked) {
    setFrom(linked);
    if (linked) setOpen({ id: linked, times: open.times + 1 });
  }
  const sessions: any[] | null = part?.data ? part.data.sessions || [] : null;
  useSummary(Boolean(part), sessions?.length || 0, sessions && sessions.length, sessions ? 'sessions' : undefined);

  const calls = open.id && <CallsOf key={`calls ${open.times}`} session={open.id} onClose={() => setOpen({ ...open, id: '' })} />;
  const first = open.id === linked;
  // The calls of a linked session do not need the list.
  if (part && !sessions) return <>{first && calls}<ErrorState message={part.error} retry={retry} /></>;

  const names = namesOf(sessions || [], (s) => s.session_id || '');
  let list;
  if (!sessions) list = <Skeleton rows={5} />;
  else if (sessions.length === 0) list = <EmptyState title="No sessions found in this window">Try widening the global window or clearing filters.</EmptyState>;
  else {
    list = (
      <TableArea label="Sessions">
        <table className="data-table sessions-table">
          <Heads of={[['Session'], ['Agent / Client'], ['Model'], ['Repos'], ['Calls', 'num'], ['Errors', 'num'], ['Duration', 'num'], ['Tokens', 'num'], ['Last Seen']]} />
          <tbody>
            {sessions.map((s, i) => {
              const id = s.session_id || '';
              const at = s.last_seen_iso || s.last_seen_at;
              return (
                <tr key={names[i]} className={open.id === id ? 'row-selected' : ''}>
                  <td className="mono"><button type="button" className="link-btn mono" onClick={() => { if (id) setOpen({ id, times: open.times + 1 }); }}>{id || '—'}</button></td>
                  <td>{[s.agent_id, s.client_name].filter(Boolean).join(' · ') || '—'}</td>
                  <td className="mono">{s.model || '—'}</td>
                  <td className="mono">{s.repos?.join(', ') || '—'}</td>
                  <td className="num tabular">{s.call_count || 0}</td>
                  <td className="num tabular"><Errors count={s.error_count} /></td>
                  <td className="num tabular">{fmtDur(s.total_duration_ms)}</td>
                  <td className="num tabular">{fmtTokens(tokensOf(s))}</td>
                  <td className="mono" title={fmtLocalTime(at)}>{relTime(at)}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </TableArea>
    );
  }
  // A linked session comes first. The list below it can be long.
  return (
    <>
      {part?.error && <Banner error={part.error} retry={retry} />}
      {first && calls}
      <div className="panel-card">
        <div className="panel-head">
          <h3 className="panel-title">Call-by-Call Sessions</h3>
          {Object.values(applied).some(Boolean) && <button type="button" className="btn btn-ghost btn-sm" onClick={() => onApply(NO_SESSION_FILTERS)}>Clear filters</button>}
        </div>
        <Filters fields={FIELDS} applied={applied} onApply={onApply} />
        {list}
      </div>
      {!first && calls}
    </>
  );
}
