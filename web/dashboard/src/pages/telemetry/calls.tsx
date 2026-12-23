// Call Log: the newest calls, with filters, below the tools that are used most.
import { fmtDur, fmtLocalTime, fmtTokens, relTime } from '@app/components.js';
import { CALLS_PAGE_SIZE, getToolHealthList } from '@app/views/telemetry-rules.js';
import { useState } from 'react';
import { useFrame } from '../../shared/page';
import { EmptyState, ErrorState, namesOf, ShowMore, Skeleton, TableArea } from '../../shared/parts';
import { Banner, CallCell, type Field, Filters, Heads, type Part, useOpen, useSummary } from './parts';

export const NO_CALL_FILTERS = { tool: '', client_name: '', model: '', error_type: '', agent_id: '', min_latency_ms: '', errors_only: false, zero_hits: false };
export type CallFilters = typeof NO_CALL_FILTERS;

const MOST_USED = 6;
const SENT = 100; // as many as the server sends
const FIELDS: Field[] = [
  { name: 'tool', label: 'Filter by tool', placeholder: 'Tool (e.g. search_code)' },
  { name: 'client_name', label: 'Filter by client', placeholder: 'Client (e.g. claude-code)' },
  { name: 'model', label: 'Filter by model', placeholder: 'Model' },
  { name: 'error_type', label: 'Filter by error type', placeholder: 'Error type' },
  { name: 'agent_id', label: 'Filter by agent ID', placeholder: 'Agent ID' },
  { name: 'min_latency_ms', label: 'Minimum latency ms', placeholder: 'Min ms', number: true },
];
const CHECKS = [{ name: 'errors_only', label: 'Errors only' }, { name: 'zero_hits', label: 'Zero hits' }];

function MostUsed({ tools, chosen, onTool }: { tools: any[]; chosen: string; onTool: (tool: string) => void }) {
  const { ui } = useFrame();
  const top = [...tools].sort((a, b) => Number(b.count || 0) - Number(a.count || 0)).slice(0, MOST_USED);
  if (top.length === 0) return null;
  return (
    <div className="panel-card">
      <div className="panel-head">
        <h3 className="panel-title">Top Tools</h3>
        <button type="button" className="btn btn-ghost btn-sm" onClick={() => ui.setSubview('health')}>{`View all tools (${tools.length})`}</button>
      </div>
      <div className="tool-summary-grid">
        {top.map((t) => (
          <button key={t.tool} type="button" className={`tool-summary-card${chosen === t.tool ? ' is-active' : ''}`} onClick={() => onTool(t.tool)}>
            <div className="tool-card-head">
              <span className="mono tool-card-name">{t.tool}</span>
              {Number(t.errors || 0) > 0 ? <span className="badge badge-danger">{`${t.errors} err`}</span> : <span className="badge badge-ok">ok</span>}
            </div>
            <div className="tool-card-metrics tabular">
              <span>{`${t.count || 0} calls`}</span>
              <span className="muted">{`p50 ${fmtDur(t.p50_ms)} · p95 ${fmtDur(t.p95_ms)}`}</span>
            </div>
          </button>
        ))}
      </div>
    </div>
  );
}

function CallRow({ call, open, onToggle, onTool }: { call: any; open: boolean; onToggle: () => void; onTool: (tool: string) => void }) {
  const at = call.created_at_iso || call.created_at;
  return (
    <tr className={call.is_error ? 'row-error' : ''}>
      <td className="mono col-time" title={fmtLocalTime(at)}>{relTime(at)}</td>
      <td className="mono col-tool"><button type="button" className="link-btn mono" onClick={() => onTool(call.tool || '')}>{call.tool || '—'}</button></td>
      <td className="mono col-repo">{call.repo || call.repos?.join(', ') || '—'}</td>
      <CallCell call={call} open={open} onToggle={onToggle} />
      <td className="col-client">
        <div>{[call.client_name, call.agent_id].filter(Boolean).join(' · ') || '—'}</div>
        {call.model && <div className="muted mono text-xs">{call.model}</div>}
      </td>
      <td className="num tabular col-hits">{call.hits ?? 0}</td>
      <td className="num tabular col-tokens">{fmtTokens(Number(call.est_req_tokens || 0) + Number(call.est_resp_tokens || 0))}</td>
      <td className="num tabular col-lat">{fmtDur(call.latency_ms)}</td>
      <td className="col-status">
        {call.is_error ? <span className="badge badge-danger">{call.error_type || 'error'}</span>
          : call.zero_hits ? <span className="badge badge-warn">0 hits</span>
            : <span className="badge badge-ok">ok</span>}
      </td>
    </tr>
  );
}

interface Props {
  events?: Part; // of the filters that are applied, or undefined while they load
  dash?: Part;
  applied: CallFilters;
  csv: string;
  onApply: (filters: CallFilters) => void;
  onTool: (tool: string) => void;
  retry: () => void;
}

export function Calls({ events, dash, applied, csv, onApply, onTool, retry }: Props) {
  const [open, flip] = useOpen();
  const [from, setFrom] = useState(applied);
  const [limit, setLimit] = useState<number>(CALLS_PAGE_SIZE);
  if (from !== applied) {
    setFrom(applied);
    setLimit(CALLS_PAGE_SIZE);
  }
  const all: any[] | null = events?.data ? events.data.events || [] : null;
  const calls = (all || []).slice(0, limit);
  useSummary(Boolean(events), calls.length, all && all.length, all ? 'calls' : undefined);
  if (events?.error && !all && !dash?.data) return <ErrorState message={events.error} retry={retry} />;

  const names = namesOf(calls, (call) => String(call.id || `${call.created_at} ${call.tool}`));
  let body;
  if (!events) body = <Skeleton rows={5} />;
  else if (!all) body = <ErrorState message={events.error} retry={retry} />;
  else if (all.length === 0) body = <EmptyState title="No MCP calls match the current filters">Try widening the time window or clearing filters.</EmptyState>;
  else {
    body = (
      <div>
        <TableArea label="Calls">
          <table className="data-table calls-table">
            <Heads of={[['Time', 'col-time'], ['Tool', 'col-tool'], ['Repo', 'col-repo'], ['Query / Call Inspector', 'col-query'], ['Client / Agent', 'col-client'], ['Hits', 'num col-hits'], ['Tokens', 'num col-tokens'], ['Latency', 'num col-lat'], ['Status', 'col-status']]} />
            <tbody>
              {calls.map((call, i) => <CallRow key={names[i]} call={call} open={open.has(names[i])} onToggle={() => flip(names[i])} onTool={onTool} />)}
            </tbody>
          </table>
        </TableArea>
        <ShowMore shown={calls.length} total={all.length} onMore={() => setLimit(limit + CALLS_PAGE_SIZE)} />
        {calls.length === all.length && all.length >= SENT && (
          <div className="pagination-bar muted text-xs">Showing latest 100 matching calls — refine filters or Export CSV for more.</div>
        )}
      </div>
    );
  }
  const error = (all && events?.error) || dash?.error;
  return (
    <>
      {error && <Banner error={error} retry={retry} />}
      <MostUsed tools={getToolHealthList(dash?.data)} chosen={applied.tool} onTool={onTool} />
      <div className="panel-card">
        <div className="panel-head">
          <h3 className="panel-title">MCP Call Log</h3>
          <div className="panel-actions">
            {Object.values(applied).some(Boolean) && <button type="button" className="btn btn-ghost btn-sm" onClick={() => onApply(NO_CALL_FILTERS)}>Clear filters</button>}
            <a className="btn btn-ghost btn-sm" href={csv} download="treedb-mcp-events.csv">Export CSV</a>
          </div>
        </div>
        <Filters fields={FIELDS} checks={CHECKS} applied={applied} onApply={onApply} />
        {body}
      </div>
    </>
  );
}
