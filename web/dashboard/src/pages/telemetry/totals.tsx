// The three tabs that sum up the calls of a period: by tool, by kind of failure, and by client and model.
import { fmtDur, fmtLocalTime, fmtTokens, relTime } from '@app/components.js';
import { fmtPct, getToolHealthList } from '@app/views/telemetry-rules.js';
import { type ReactNode, useState } from 'react';
import { useFrame } from '../../shared/page';
import { EmptyState, ErrorState, namesOf, Skeleton, TableArea } from '../../shared/parts';
import type { CallFilters } from './calls';
import { Banner, Errors, Heads, type Part, tokensOf, useSummary } from './parts';

interface Props {
  dash?: Part; // undefined while it loads
  retry: () => void;
  onCalls: (filters: Partial<CallFilters>) => void; // shows these calls in the Call Log
}

const useSearch = () => {
  const q = (useFrame().state.search || '').trim().toLowerCase();
  return (...texts: unknown[]) => !q || texts.some((text) => String(text || '').toLowerCase().includes(q));
};

// The frame of a tab: loading, failed, or what it shows.
function Tab({ dash, retry, children }: { dash?: Part; retry: () => void; children: ReactNode }) {
  if (!dash) return <Skeleton rows={5} />;
  if (!dash.data) return <ErrorState message={dash.error} retry={retry} />;
  return <>{dash.error && <Banner error={dash.error} retry={retry} />}{children}</>;
}

const COLUMNS: [id: string, name: string][] = [
  ['count', 'Calls'], ['errors', 'Errors'], ['error_rate_pct', 'Error %'], ['zero_hits', 'Zero Hits'], ['p50_ms', 'P50'], ['p95_ms', 'P95'], ['tokens', 'Tokens'],
];

export function Health({ dash, retry, onCalls }: Props) {
  const matches = useSearch();
  const [{ col, up }, setSort] = useState({ col: 'count', up: false });
  const all = getToolHealthList(dash?.data);
  const about = dash?.data?.tool_descriptions || {};
  const found = all.filter((t: any) => matches(t.tool, about[t.tool]));
  useSummary(Boolean(dash), found.length, dash?.data ? all.length : null, dash?.data ? 'tools' : undefined);

  const value = (t: any) => (col === 'tokens' ? tokensOf(t) : Number(t[col] || 0));
  const order = (a: any, b: any) => (col === 'tool' ? String(a.tool || '').localeCompare(String(b.tool || '')) : value(a) - value(b));
  const tools = [...found].sort((a, b) => order(a, b) * (up ? 1 : -1));
  const head = (id: string, name: string, className?: string) => (
    <th key={id} scope="col" className={className}>
      <button type="button" className="sort-btn" onClick={() => setSort({ col: id, up: col === id ? !up : id === 'tool' })}>{`${name}${col === id ? (up ? ' ↑' : ' ↓') : ''}`}</button>
    </th>
  );
  return (
    <Tab dash={dash} retry={retry}>
      <div className="panel-card">
        <div className="panel-head">
          <h3 className="panel-title">Tool Health & Latency</h3>
          <span className="muted text-xs">Click any tool to filter the Call Log</span>
        </div>
        {tools.length === 0 ? <EmptyState title="No tool metrics recorded in this window">Invoke MCP tools or widen the global window to populate tool health.</EmptyState> : (
          <TableArea label="Tool health">
            <table className="data-table health-table">
              <thead><tr>{head('tool', 'Tool')}<th scope="col" className="col-desc">Description</th>{COLUMNS.map(([id, name]) => head(id, name, 'num'))}</tr></thead>
              <tbody>
                {tools.map((t) => {
                  const rate = Number(t.error_rate_pct || 0);
                  return (
                    <tr key={t.tool}>
                      <td className="mono"><button type="button" className="link-btn mono" onClick={() => onCalls({ tool: t.tool || '' })}>{t.tool || '—'}</button></td>
                      <td className="muted col-desc">{about[t.tool] || '—'}</td>
                      <td className="num tabular">{t.count || 0}</td>
                      <td className="num tabular"><Errors count={t.errors} /></td>
                      <td className="num tabular">{rate >= 5 ? <span className="badge badge-danger">{fmtPct(rate)}</span> : fmtPct(rate)}</td>
                      <td className="num tabular">{t.zero_hits || 0}</td>
                      <td className="num tabular">{fmtDur(t.p50_ms)}</td>
                      <td className="num tabular">{fmtDur(t.p95_ms)}</td>
                      <td className="num tabular">{fmtTokens(tokensOf(t))}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </TableArea>
        )}
      </div>
    </Tab>
  );
}

export function Failures({ dash, retry, onCalls }: Props) {
  const matches = useSearch();
  const all: any[] = dash?.data?.overview?.failure_groups || [];
  const groups = all.filter((g) => matches(g.error_type, g.tool, g.sample_error));
  const names = namesOf(groups, (g) => `${g.error_type} ${g.tool}`);
  useSummary(Boolean(dash), groups.length, dash?.data ? all.length : null, dash?.data ? 'failure groups' : undefined);
  return (
    <Tab dash={dash} retry={retry}>
      <div className="panel-card">
        <div className="panel-head">
          <h3 className="panel-title">Failure Groups</h3>
          <span className="muted text-xs">{`${all.length} distinct failure groups`}</span>
        </div>
        {groups.length === 0 ? <EmptyState title="No failure groups in this window">All recorded MCP tool calls succeeded or no errors matched your search.</EmptyState> : (
          <TableArea label="Failure groups">
            <table className="data-table failures-table">
              <Heads of={[['Error Type', 'col-err-type'], ['Affected Tool', 'col-tool'], ['Count', 'num col-count'], ['Sample Message', 'col-sample'], ['Last Seen', 'col-time'], ['Action', 'col-action']]} />
              <tbody>
                {groups.map((g, i) => {
                  const at = g.last_seen_iso || g.last_seen_at;
                  return (
                    <tr key={names[i]}>
                      <td><span className="badge badge-danger">{g.error_type || 'error'}</span></td>
                      <td className="mono">{g.tool || '—'}</td>
                      <td className="num tabular">{g.count || 0}</td>
                      <td className="mono col-sample">{g.sample_error || '—'}</td>
                      <td className="mono col-time" title={fmtLocalTime(at)}>{relTime(at)}</td>
                      <td className="col-action">
                        <button type="button" className="btn btn-ghost btn-sm" onClick={() => onCalls({ error_type: g.error_type || '', errors_only: true, ...(g.tool ? { tool: g.tool } : {}) })}>Inspect calls</button>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </TableArea>
        )}
      </div>
    </Tab>
  );
}

function Breakdown({ title, label, column, rows, nameOf, mono, empty, onOpen }: { title: string; label: string; column: string; rows: any[]; nameOf: (row: any) => string; mono?: boolean; empty: ReactNode; onOpen: (name: string) => void }) {
  const names = namesOf(rows, (row) => `${nameOf(row)} ${row.harness || ''}`);
  return (
    <div className="panel-card">
      <div className="panel-head"><h3 className="panel-title">{title}</h3><span className="badge">{rows.length}</span></div>
      {rows.length === 0 ? empty : (
        <TableArea label={label}>
          <table className="data-table breakdown-table">
            <Heads of={[[column], ['Calls', 'num'], ['Errors', 'num'], ['P50 / P95', 'num'], ['Tokens', 'num']]} />
            <tbody>
              {rows.map((row, i) => (
                <tr key={names[i]}>
                  <td className={mono ? 'mono' : undefined}>
                    <button type="button" className="link-btn mono" onClick={() => onOpen(nameOf(row) || '')}>{nameOf(row) || 'unknown'}</button>
                    {row.harness && <div className="muted text-xs">{row.harness}</div>}
                  </td>
                  <td className="num tabular">{row.count || 0}</td>
                  <td className="num tabular"><Errors count={row.errors} text={`${row.errors} (${fmtPct(row.error_rate_pct)})`} /></td>
                  <td className="num tabular">{`${fmtDur(row.p50_ms)} / ${fmtDur(row.p95_ms)}`}</td>
                  <td className="num tabular">{fmtTokens(tokensOf(row))}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </TableArea>
      )}
    </div>
  );
}

export function Clients({ dash, retry, onCalls }: Props) {
  const { ui } = useFrame();
  const matches = useSearch();
  const allClients: any[] = dash?.data?.overview?.client_breakdown || [];
  const allModels: any[] = dash?.data?.overview?.model_breakdown || [];
  const clients = allClients.filter((c) => matches(c.client_name, c.harness));
  const models = allModels.filter((m) => matches(m.model));
  useSummary(Boolean(dash), clients.length + models.length, dash?.data ? allClients.length + allModels.length : null, dash?.data ? 'entries' : undefined);
  return (
    <Tab dash={dash} retry={retry}>
      <div className="clients-models-grid">
        <Breakdown
          title="Clients & Harnesses" label="Clients" column="Client" rows={clients} nameOf={(c) => c.client_name}
          empty={<EmptyState title="No client metrics recorded" />}
          onOpen={(client_name) => onCalls({ client_name })}
        />
        <Breakdown
          title="Models" label="Models" column="Model" rows={models} nameOf={(m) => m.model} mono
          empty={(
            <EmptyState title="No models here" action={<button type="button" className="btn btn-ghost btn-sm" onClick={() => ui.navigate('home')}>Open Overview</button>}>
              MCP calls do not name a model. The Overview page shows cost by model from traces.
            </EmptyState>
          )}
          onOpen={(model) => onCalls({ model })}
        />
      </div>
    </Tab>
  );
}
