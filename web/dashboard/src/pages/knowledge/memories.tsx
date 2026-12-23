// What agents have learned about a project, whether that is confirmed, and whether the code it is about has changed.
import { fmtLocalTime, relTime } from '@app/components.js';
import { memoryTotal, previewText, verificationTone } from '@app/views/knowledge-rules.js';
import { type FormEvent, type ReactNode, useLayoutEffect } from 'react';
import { ActButton, useActs } from '../../shared/act';
import { useFrame } from '../../shared/page';
import { EmptyState, namesOf, RefLink, ShowMore, StatusDot, TableArea } from '../../shared/parts';
import { useKept } from './kept';

export interface Memory {
  id?: string;
  repo?: string;
  namespace?: string;
  title?: string;
  body?: string;
  kind?: string;
  tier?: string;
  verification_status?: string;
  updated_at?: number;
  created_at?: number;
  stale_code_warning?: boolean;
  stale_code_reason?: string;
  changed_paths?: string[];
  linked_paths?: string[];
  linked_symbols?: string[];
  linked_commit_sha?: string;
  tags?: string[];
  source_agent_id?: string;
  version?: number;
  injection_warning?: boolean;
  injection_signals?: string[];
}
export interface Memories {
  memories?: Memory[];
  summary?: { total?: number; verified_count?: number; unverified_count?: number; stale_count?: number; global_count?: number; injection_flagged_count?: number; truncated?: boolean };
}

export function Chips({ items, look = '', className = '' }: { items: string[]; look?: string; className?: string }) {
  const names = namesOf(items, String);
  return <div className={`kb-chip-row ${className}`.trim()}>{items.map((item, i) => <span key={names[i]} className={`kb-chip ${look} mono`.replace('  ', ' ')}>{item}</span>)}</div>;
}

function Group({ label, items, look }: { label: string; items?: string[]; look?: string }) {
  if (!items?.length) return null;
  return <div className="kb-detail-group"><span className="kb-detail-label">{label}</span><Chips items={items} look={look} /></div>;
}

function Details({ memory: m, repo }: { memory: Memory; repo: string }) {
  return (
    <div className="kb-detail-drawer">
      <div className="kb-full-body">{m.body || ''}</div>
      <Group label="Linked files" items={m.linked_paths} />
      <Group label="Symbols" items={m.linked_symbols} look="kb-chip-sym" />
      <div className="kb-meta-row">
        <span className="muted mono">{`id: ${m.id || ''}`}</span>
        {m.linked_commit_sha?.trim() && <span className="kb-meta-item">commit: <RefLink repo={repo} text={m.linked_commit_sha} /></span>}
        {m.source_agent_id && <span className="muted mono">{`by: ${m.source_agent_id}`}</span>}
        {m.version ? <span className="muted tabular">{`v${m.version}`}</span> : null}
        {m.tags?.length ? <span className="muted mono">{`tags: ${m.tags.join(', ')}`}</span> : null}
      </div>
      <Group label="Injection signals" items={m.injection_signals} look="kb-chip-stale" />
    </div>
  );
}

// One quiet line when the code that a memory is about has changed. It opens to the reason and the files.
function Drift({ about, memory: m, id }: { about: string; memory: Memory; id: string }) {
  const [open, setOpen] = useKept(`drift ${about}`, false);
  const changed = m.changed_paths || [];
  return (
    <details className="kb-drift" open={open} onToggle={(ev) => setOpen(ev.currentTarget.open)}>
      <summary data-drift={id}>{`Linked code changed${changed.length ? ` (${changed.length} file${changed.length === 1 ? '' : 's'})` : ''}`}</summary>
      {m.stale_code_reason && <div className="kb-drift-reason">{m.stale_code_reason}</div>}
      {changed.length > 0 && <Chips items={changed} />}
    </details>
  );
}

function Actions({ about, memory: m, confirmed }: { about: string; memory: Memory; confirmed: boolean }) {
  const { act } = useActs();
  const [reason, setReason] = useKept<string | null>(`reason ${about}`, null); // while somebody writes why the memory is wrong
  const id = m.id || '';
  const which = { repo: m.repo || 'global', id };
  const invalidate = (ev: FormEvent) => {
    ev.preventDefault();
    void act({
      about, path: '/api/memories/invalidate', body: { ...which, reason: reason!.trim() || 'invalidated_via_dashboard' },
      done: 'Memory invalidated', failed: 'Failed to invalidate memory', after: () => setReason(null),
    });
  };
  return (
    <td className="kb-col-actions">
      <div className="kb-action-btns">
        {confirmed ? <span className="badge badge-ok kb-verified-tag">Confirmed</span> : (
          <ActButton about={about} data-kb-verify={id} onPress={() => void act({
            about, path: '/api/memories/verify', body: { ...which, verification_status: 'owner_confirmed' },
            done: 'Memory marked owner_confirmed', failed: 'Failed to verify memory',
          })}>Verify</ActButton>
        )}
        <button type="button" className="btn btn-danger btn-sm" data-kb-invalidate={id} onClick={() => setReason(reason === null ? '' : null)}>{reason === null ? 'Invalidate' : 'Cancel'}</button>
      </div>
      {reason !== null && (
        <form className="kb-invalidate-form" onSubmit={invalidate}>
          <input type="text" className="kb-invalidate-input" placeholder="Reason (optional)" aria-label={`Invalidation reason for ${m.title || id}`} data-kb-invalidate-reason={id} value={reason} onChange={(ev) => setReason(ev.target.value)} />
          <ActButton about={about} type="submit" look="danger" data-kb-invalidate-confirm={id}>Confirm</ActButton>
        </form>
      )}
    </td>
  );
}

function Row({ about, memory: m }: { about: string; memory: Memory }) {
  const [open, setOpen] = useKept(`details ${about}`, false);
  const id = m.id || '';
  const repo = m.repo || 'global';
  const status = m.verification_status || 'unverified';
  const at = m.updated_at || m.created_at;
  return (
    <tr data-row={id}>
      <td className="kb-col-title">
        <div className="kb-title-row">
          <strong className="kb-title-text">{m.title || id}</strong>
          {m.injection_warning && <span className="badge badge-danger" title={m.injection_signals ? m.injection_signals.join('; ') : 'Prompt-injection pattern flagged'}>[injection]</span>}
          <button type="button" className="btn btn-ghost btn-sm kb-expand-btn" data-kb-expand={id} aria-expanded={open} onClick={() => setOpen(!open)}>{open ? 'Hide' : 'Details'}</button>
        </div>
        {!open && m.body && <p className="kb-body-preview muted">{previewText(m.body)}</p>}
        {m.stale_code_warning && <Drift about={about} memory={m} id={id} />}
        {open && <Details memory={m} repo={repo} />}
      </td>
      <td className="kb-col-scope">
        <div className="mono kb-scope-repo">{repo}</div>
        {m.namespace && m.namespace !== repo && <div className="muted mono kb-scope-ns">{m.namespace}</div>}
      </td>
      <td className="kb-col-kind">
        <div className="kb-kind-stack"><span className="badge">{m.kind || 'fact'}</span><span className="muted mono kb-tier-label">{m.tier || 'semantic'}</span></div>
      </td>
      <td className="kb-col-ver">
        <div className="kb-ver-stack"><StatusDot tone={verificationTone(status)}>{status}</StatusDot><span className="muted tabular kb-time-label" title={fmtLocalTime(at)}>{relTime(at)}</span></div>
      </td>
      <Actions about={about} memory={m} confirmed={status === 'owner_confirmed'} />
    </tr>
  );
}

export function Totals({ summary }: { summary?: Memories['summary'] }) {
  const badge = (tone: string, text: string): ReactNode => <span className={`badge ${tone} tabular`.replace('  ', ' ')}>{text}</span>;
  return (
    <div className="kb-summary-strip">
      {summary && (
        <>
          {badge('', `Total ${summary.total ?? 0}`)}
          {badge('badge-ok', `Verified ${summary.verified_count ?? 0}`)}
          {badge('badge-warn', `Unverified ${summary.unverified_count ?? 0}`)}
          {badge('', `Linked code changed ${summary.stale_count ?? 0}`)}
          {badge('', `Global ${summary.global_count ?? 0}`)}
          {(summary.injection_flagged_count || 0) > 0 && badge('badge-danger', `Injection flagged ${summary.injection_flagged_count}`)}
        </>
      )}
    </div>
  );
}

const COLUMNS = [['title', 'Knowledge Entry'], ['scope', 'Scope'], ['kind', 'Kind / Tier'], ['ver', 'Verification'], ['actions', 'Actions']];

export function MemoryTable({ data, filtered, limit, onMore, active }: { data: Memories; filtered: boolean; limit: number; onMore: () => void; active: boolean }) {
  const { ui } = useFrame();
  const all = data.memories || [];
  const rows = all.slice(0, limit);
  const total = memoryTotal(all, data.summary, filtered);
  useLayoutEffect(() => { if (active) ui.setSearchSummary(rows.length, all.length ? total : 0, 'memories'); });
  if (!all.length) return <EmptyState title="No memories match the current filters">Adjust scope, kind, tier, verification, or add a new evergreen knowledge entry.</EmptyState>;
  const names = namesOf(rows, (m) => `${m.repo || 'global'} ${m.id || ''}`);
  return (
    <>
      <TableArea label="Knowledge entries">
        <table className="data-table kb-table">
          <thead><tr>{COLUMNS.map(([id, name]) => <th key={id} scope="col" className={`kb-col-${id}`}>{name}</th>)}</tr></thead>
          <tbody>{rows.map((m, i) => <Row key={names[i]} about={names[i]} memory={m} />)}</tbody>
        </table>
      </TableArea>
      <ShowMore shown={rows.length} total={all.length} onMore={onMore} />
      {total !== all.length && <div className="pagination-bar muted text-xs">{`Loaded the first ${all.length} of ${total} memories. Search or filter to find the rest.`}</div>}
    </>
  );
}
