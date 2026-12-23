// What the search by meaning is working on, and how much room the databases take.
import { fmtBytes, fmtDur, relTime } from '@app/components.js';
import { filterHistoryByDays, formatApiErr, SPARK_PAD_X, SPARK_PAD_Y, sparkPoints } from '@app/views/repos-rules.js';
import { useLayoutEffect, useRef, useState } from 'react';
import { useHere } from '../../shared/act';
import { useFrame } from '../../shared/page';
import { EmptyState, namesOf, TableArea } from '../../shared/parts';

interface Sample { repo?: string; chunks_per_sec?: number; vram_used_mb?: number; vram_total_mb?: number }
interface Embedding {
  active?: { repo?: string; stage?: string; chunks_done?: number; chunks_total?: number; chunks_per_sec?: number }[];
  samples?: Sample[];
  recent?: { repo?: string; stage?: string; error?: string; chunks?: number; duration_ms?: number; avg_chunks_per_sec?: number; completed_at_iso?: string }[];
}
interface Warning { target?: string; kind?: string; message?: string }
interface Database {
  target?: string;
  total_bytes?: number;
  index_db_bytes?: number;
  leaf_vlog_bytes?: number;
  value_vlog_bytes?: number;
  column_assets_bytes?: number;
  compact_reclaimable_bytes?: number;
  reclaimable_column_bytes?: number;
  background_compaction?: { enabled?: boolean; compactions?: number; runs?: number; last_err?: string };
  warnings?: Warning[];
}
interface Hygiene { databases?: Database[]; warnings?: Warning[] }
interface Snapshot { timestamp_unix_ms?: number; total_disk_bytes?: number; total_tca_bytes?: number; unknown_column_segments?: number; unlinked_fds?: number }
export interface Schema {
  storage_hygiene?: Hygiene;
  storage_warnings?: Warning[];
  indexed_queries?: number;
  full_scan_queries?: number;
  index_hit_rate_pct?: number;
  collections?: { name?: string; document_format?: string; document_count?: number; indexes?: { name?: string; field?: string; hits?: number }[]; text_indexes?: string[] }[];
}
export type OnSchema = (answer: { schema?: Schema; error: string }) => void;
export interface Storage { dash: { embedding_telemetry?: Embedding; storage_history?: Snapshot[]; storage_hygiene?: Hygiene }; schema: Schema }

const count = (n: number, what: string) => `${n} ${what}${n === 1 ? '' : 's'}`;
const memory = (sample: Sample | undefined, unit: string, none: string) => ((sample?.vram_used_mb || 0) > 0 ? `${sample!.vram_used_mb} / ${sample!.vram_total_mb || '?'} ${unit}` : none);

function Sparkline({ values, width, height, color, label }: { values: number[]; width: number; height: number; color: string; label: string }) {
  const points: number[][] = sparkPoints(values, width, height);
  const line = points.map((at) => at.join()).join(' ');
  const last = points.at(-1);
  const base = height - SPARK_PAD_Y;
  return (
    <svg className="repos-spark-svg" viewBox={`0 0 ${width} ${height}`} role="img" aria-label={label}>
      <line x1={SPARK_PAD_X} y1={base} x2={width - SPARK_PAD_X} y2={base} stroke="var(--line)" strokeWidth="1" />
      {last && points.length > 1 && (
        <>
          <polygon points={`${SPARK_PAD_X},${base} ${line} ${last[0]},${base}`} fill={`color-mix(in srgb, ${color} 14%, transparent)`} />
          <polyline points={line} fill="none" stroke={color} strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" />
        </>
      )}
      {last && <circle cx={last[0]} cy={last[1]} r={points.length > 1 ? '3' : '3.5'} fill={color} />}
    </svg>
  );
}

function EmbeddingSection({ active, samples, recent }: Required<Embedding>) {
  const latest = samples.at(-1);
  const vram = memory(latest, 'MB VRAM', 'VRAM n/a');
  const rates = samples.map((s) => s.chunks_per_sec || 0);
  const names = namesOf(recent, (r) => `${r.repo} ${r.stage} ${r.completed_at_iso}`);
  const running = namesOf(active, (a) => `${a.repo} ${a.stage}`);
  return (
    <section className="panel-card" id="embedTelemetrySection">
      <div className="panel-head">
        <h2 className="panel-title">GPU Embedding Telemetry</h2>
        {active.length > 0 ? <span className="badge badge-info">{`${count(active.length, 'active backfill')} · ${vram}`}</span> : <span className="badge">Idle · no active GPU embedding backfill</span>}
      </div>
      <div className="embed-grid">
        <div className="embed-card">
          {active.length === 0 && <p className="muted repos-subline">Idle · GPU embedding workers are standing by.</p>}
          {active.length > 0 && (
            <div className="embed-active-list">
              {active.map((a, i) => {
                const [done, total] = [a.chunks_done || 0, a.chunks_total || 0];
                const percent = total > 0 ? Math.min(100, Math.round((done / total) * 100)) : 0;
                return (
                  <div key={running[i]} className="embed-progress-item">
                    <div className="embed-progress-head">
                      <strong className="mono">{a.repo || 'unknown'}</strong>
                      <span className="badge">{a.stage || 'embed'}</span>
                      <span className="mono muted tabular">{`${done} / ${total} (${percent}%)`}</span>
                      <span className="mono muted tabular">{`${(a.chunks_per_sec || 0).toFixed(1)} ch/s · VRAM ${memory(samples.findLast((s) => s.repo === a.repo) || latest, 'MB', '—')}`}</span>
                    </div>
                    <div className="embed-bar-track" role="progressbar" aria-valuenow={percent} aria-valuemin={0} aria-valuemax={100}><div className="embed-bar-fill" style={{ width: `${percent}%` }} /></div>
                  </div>
                );
              })}
            </div>
          )}
        </div>
        <div className="embed-chart-card">
          <div className="embed-chart-head">
            <span className="repos-counter-label">Throughput (chunks/sec)</span>
            <span className="mono muted tabular">{latest ? `latest ${(latest.chunks_per_sec || 0).toFixed(1)} · peak ${Math.max(...rates).toFixed(1)} · ${vram}` : 'No samples'}</span>
          </div>
          <Sparkline values={rates} width={360} height={64} color="var(--accent-secondary)" label="GPU embedding throughput sparkline" />
        </div>
      </div>
      {recent.length > 0 && (
        <TableArea label="Recent embedding jobs">
          <table className="data-table embed-recent-table">
            <thead><tr><th scope="col">Repository</th><th scope="col">Stage</th><th scope="col" className="num">Chunks</th><th scope="col" className="num">Duration</th><th scope="col" className="num">Avg ch/s</th><th scope="col">Completed</th></tr></thead>
            <tbody>
              {recent.map((r, i) => (
                <tr key={names[i]}>
                  <td className="mono">{r.repo || '—'}</td>
                  <td><span className="badge">{r.stage || '—'}</span>{r.error && <div className="repos-err-text repos-subline">{r.error}</div>}</td>
                  <td className="num tabular">{r.chunks || 0}</td>
                  <td className="num tabular">{fmtDur(r.duration_ms)}</td>
                  <td className="num tabular">{(r.avg_chunks_per_sec || 0).toFixed(1)}</td>
                  <td className="muted">{relTime(r.completed_at_iso)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </TableArea>
      )}
    </section>
  );
}

const TRENDS: { title: string; of: keyof Snapshot; format: (n: number) => string; color: string }[] = [
  { title: 'Total Disk', of: 'total_disk_bytes', format: fmtBytes, color: 'var(--accent-secondary)' },
  { title: 'Column Assets (TCA)', of: 'total_tca_bytes', format: fmtBytes, color: 'var(--accent-text)' },
  { title: 'Unknown Segments', of: 'unknown_column_segments', format: String, color: 'var(--accent-red)' },
  { title: 'Unlinked FDs', of: 'unlinked_fds', format: String, color: 'var(--accent-red)' },
];

function DatabaseRow({ db }: { db: Database }) {
  const background = db.background_compaction;
  const warnings = (db.warnings || []).length;
  return (
    <tr>
      <td className="mono">{db.target || '—'}</td>
      <td className="num tabular">{fmtBytes(db.total_bytes)}</td>
      <td className="mono repos-subline tabular">{[db.index_db_bytes, db.leaf_vlog_bytes, db.value_vlog_bytes, db.column_assets_bytes].map((n) => fmtBytes(n)).join(' / ')}</td>
      <td className="num tabular">{fmtBytes((db.compact_reclaimable_bytes || 0) + (db.reclaimable_column_bytes || 0))}</td>
      <td>
        <span className={background?.enabled ? 'badge badge-ok' : 'badge'}>{background ? (background.enabled ? `On (${background.compactions || 0}/${background.runs || 0})` : 'Off') : '—'}</span>
        {background?.last_err && <div className="repos-err-text repos-subline">{background.last_err}</div>}
      </td>
      <td>{warnings > 0 ? <span className="badge badge-danger">{count(warnings, 'warning')}</span> : <span className="badge badge-ok">Clean</span>}</td>
    </tr>
  );
}

function HygieneSection({ databases, warnings, history }: { databases: Database[]; warnings: Warning[]; history: Snapshot[] }) {
  const [days, setDays] = useState(7);
  const snapshots: Snapshot[] = filterHistoryByDays(history, days);
  const last = snapshots.at(-1);
  const names = namesOf(databases, (db) => db.target || '');
  return (
    <section className="panel-card" id="storageHygieneSection">
      <div className="panel-head">
        <div className="repos-head-left">
          <h2 className="panel-title">Storage Hygiene & Fleet Trends</h2>
          <span className="muted mono repos-subline">{`${snapshots.length} snapshots (${days}d)`}</span>
        </div>
        <div className="filter-strip repos-range-toggle" role="group" aria-label="Storage trend window">
          {[7, 30].map((d) => <button key={d} type="button" className="filter-pill" data-range={d} aria-pressed={days === d} onClick={() => setDays(d)}>{`${d}d`}</button>)}
        </div>
      </div>
      {warnings.length > 0 && (
        <div className="repos-critical-banner" role="alert">
          <strong>{`${count(warnings.length, 'storage warning')}: `}</strong>
          {warnings.map((w) => `${w.target ? `[${w.target}] ` : ''}${w.message || w.kind}`).join(' · ')}
        </div>
      )}
      <div className="storage-spark-grid">
        {TRENDS.map(({ title, of, format, color }) => (
          <div key={of} className="storage-spark-card">
            <div className="storage-spark-head"><span className="repos-counter-label">{title}</span><strong className="mono tabular">{last ? format(last[of] || 0) : '—'}</strong></div>
            <Sparkline values={snapshots.map((s) => s[of] || 0)} width={220} height={52} color={color} label={`${title} ${days}d sparkline`} />
          </div>
        ))}
      </div>
      {databases.length === 0 && <EmptyState title="No storage hygiene data">Database storage telemetry will appear once databases are inspected.</EmptyState>}
      {databases.length > 0 && (
        <TableArea label="Storage by repository">
          <table className="data-table storage-table">
            <thead><tr><th scope="col">Database</th><th scope="col" className="num">Total</th><th scope="col">Index / Leaf / Value / Assets</th><th scope="col" className="num">Reclaimable</th><th scope="col">Auto-Compact</th><th scope="col">Warnings</th></tr></thead>
            <tbody>{databases.map((db, i) => <DatabaseRow key={names[i]} db={db} />)}</tbody>
          </table>
        </TableArea>
      )}
    </section>
  );
}

// The numbers of the server are some minutes old. This asks for new ones.
function RefreshStats({ onDone }: { onDone: OnSchema }) {
  const { api, ui } = useFrame();
  const here = useHere();
  const running = useRef(false);
  const [busy, setBusy] = useState(false);
  const refresh = async () => {
    if (running.current) return;
    running.current = true;
    setBusy(true);
    try {
      const schema = await api.get('/api/schema-health?refresh=true');
      if (!here.current) return;
      onDone({ schema, error: '' });
      ui.emitToast('Refreshed TreeDB schema & storage hygiene stats', 'ok');
    } catch (err) {
      if (!here.current) return;
      const error = formatApiErr(err);
      onDone({ error });
      ui.emitToast(error, 'danger');
    } finally {
      running.current = false;
      setBusy(false);
    }
  };
  return <button type="button" className="btn btn-ghost btn-sm" data-action="refresh-schema" aria-disabled={busy || undefined} onClick={() => void refresh()}>{busy ? 'Refreshing…' : 'Refresh Index Stats'}</button>;
}

function SchemaSection({ schema, collections, onDone }: { schema: Schema; collections: NonNullable<Schema['collections']>; onDone: OnSchema }) {
  const names = namesOf(collections, (c) => c.name || '');
  return (
    <section className="panel-card" id="schemaPanel">
      <div className="panel-head">
        <div className="repos-head-left">
          <h2 className="panel-title">TreeDB Schema & Index Health (control.db)</h2>
          <span className="muted mono repos-subline tabular">{`Indexed: ${schema.indexed_queries || 0} · Full scans: ${schema.full_scan_queries || 0} · Hit rate: ${(schema.index_hit_rate_pct || 0).toFixed(1)}%`}</span>
        </div>
        <RefreshStats onDone={onDone} />
      </div>
      {collections.length === 0 && <EmptyState title="No collection metadata available">Click Refresh Index Stats to inspect control.db.</EmptyState>}
      {collections.length > 0 && (
        <TableArea label="Database schemas">
          <table className="data-table schema-table">
            <thead><tr><th scope="col">Collection</th><th scope="col">Format</th><th scope="col" className="num">Docs</th><th scope="col">Secondary Indexes</th><th scope="col">Text Indexes</th></tr></thead>
            <tbody>
              {collections.map((c, i) => (
                <tr key={names[i]}>
                  <td className="mono">{c.name || '—'}</td>
                  <td><span className="badge">{c.document_format || 'json'}</span></td>
                  <td className="num tabular">{c.document_count || 0}</td>
                  <td><Badges look="badge mono" items={(c.indexes || []).map((index) => `${index.name || index.field} (${index.hits || 0})`)} /></td>
                  <td><Badges look="badge badge-info mono" items={c.text_indexes || []} /></td>
                </tr>
              ))}
            </tbody>
          </table>
        </TableArea>
      )}
    </section>
  );
}

function Badges({ items, look }: { items: string[]; look: string }) {
  if (items.length === 0) return <span className="muted">—</span>;
  const names = namesOf(items, String);
  return <div className="repos-badge-row">{items.map((text, i) => <span key={names[i]} className={look}>{text}</span>)}</div>;
}

export function StoragePanels({ data: { dash, schema }, active, onSchema }: { data: Storage; active: boolean; onSchema: OnSchema }) {
  const { state, ui } = useFrame();
  const query = (state.search || '').trim().toLowerCase();
  const having = <T,>(items: T[] | undefined, text: (item: T) => string) => {
    const all = items || [];
    return { all, shown: query ? all.filter((item) => text(item).toLowerCase().includes(query)) : all };
  };
  const embedding = dash.embedding_telemetry || {};
  const hygiene = schema.storage_hygiene || dash.storage_hygiene || {};
  const recent = having(embedding.recent, (r) => `${r.repo || ''} ${r.stage || ''} ${r.error || ''}`);
  const databases = having(hygiene.databases, (db) => db.target || '');
  const collections = having(schema.collections, (c) => c.name || '');
  const sum = (of: 'all' | 'shown') => recent[of].length + databases[of].length + collections[of].length;
  useLayoutEffect(() => { if (active) ui.setSearchSummary(sum('shown'), sum('all'), 'items'); });
  return (
    <>
      <EmbeddingSection active={embedding.active || []} samples={embedding.samples || []} recent={recent.shown} />
      <HygieneSection databases={databases.shown} warnings={schema.storage_warnings || hygiene.warnings || []} history={dash.storage_history || []} />
      <SchemaSection schema={schema} collections={collections.shown} onDone={onSchema} />
    </>
  );
}
