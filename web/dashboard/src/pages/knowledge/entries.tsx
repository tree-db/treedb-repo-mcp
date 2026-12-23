// What agents did: their checkpoints, handoffs and leases, newest first.
import { fmtLocalTime, relTime } from '@app/components.js';
import { logStatusTone, logTypeBadgeClass } from '@app/views/knowledge-rules.js';
import { useLayoutEffect } from 'react';
import { useFrame } from '../../shared/page';
import { EmptyState, namesOf, RefLink, ShowMore, StatusDot, TableArea } from '../../shared/parts';
import { useKept } from './kept';
import { Chips } from './memories';

export interface Entry {
  id?: string;
  type?: string;
  status?: string;
  agent_id?: string;
  repo?: string;
  branch?: string;
  task_ref?: string;
  title?: string;
  summary?: string;
  next_action?: string;
  files_touched?: string[];
  created_at?: number;
  created_at_iso?: string;
}
export interface Log { entries?: Entry[]; counts?: { total?: number; checkpoint?: number; handoff?: number; lease?: number; embed?: number } }

function Row({ name, entry }: { name: string; entry: Entry }) {
  const [open, setOpen] = useKept(`files ${name}`, false);
  const { repo, branch, task_ref: task = '', files_touched: files } = entry;
  const id = entry.id || '';
  const at = entry.created_at || entry.created_at_iso;
  return (
    <tr data-row={id}>
      <td className="log-col-time tabular muted" title={fmtLocalTime(at)}>{relTime(at)}</td>
      <td className="log-col-type"><span className={logTypeBadgeClass(entry.type)}>{entry.type || 'event'}</span></td>
      <td className="log-col-agent mono">{entry.agent_id || '—'}</td>
      <td className="log-col-repo">
        {repo && <div className="mono log-repo">{repo}</div>}
        {branch && <div className="muted mono log-branch">{branch}</div>}
        {task.trim() && <div className="log-task-ref"><RefLink repo={repo} text={task} /></div>}
        {!repo && !branch && !task.trim() && <span className="muted">—</span>}
      </td>
      <td className="log-col-status">{entry.status ? <StatusDot tone={logStatusTone(entry.status)}>{entry.status}</StatusDot> : <span className="muted">—</span>}</td>
      <td className="log-col-summary">
        {entry.title && <div className="log-entry-title">{entry.title}</div>}
        {entry.summary && <div className="log-entry-summary">{entry.summary}</div>}
        {entry.next_action && <div className="log-next-action muted"><strong>Next: </strong>{entry.next_action}</div>}
        {files && files.length > 0 && (
          <div className="log-files-wrap">
            <button type="button" className="btn btn-ghost btn-sm" data-log-files={id} aria-expanded={open} onClick={() => setOpen(!open)}>{`${open ? 'Hide files' : 'Files touched'} (${files.length})`}</button>
            {open && <Chips items={files} className="log-files-chips" />}
          </div>
        )}
      </td>
    </tr>
  );
}

export function Counts({ counts, standalone }: { counts?: Log['counts']; standalone: boolean }) {
  return (
    <div className="kb-summary-strip">
      {counts && (
        <>
          <span className="badge tabular">{`Total ${counts.total ?? 0}`}</span>
          <span className="badge badge-info tabular">{`Checkpoints ${counts.checkpoint ?? 0}`}</span>
          <span className="badge badge-warn tabular">{`Handoffs ${counts.handoff ?? 0}`}</span>
          <span className="badge badge-ok tabular">{`Leases ${counts.lease ?? 0}`}</span>
          {!standalone && <span className="badge tabular">{`Embed ${counts.embed ?? 0}`}</span>}
        </>
      )}
    </div>
  );
}

const COLUMNS = [['time', 'Time'], ['type', 'Type'], ['agent', 'Agent'], ['repo', 'Repo / Branch / Task'], ['status', 'Status'], ['summary', 'Summary & Next Action']];

export function EntryTable({ entries, limit, onMore, active }: { entries: Entry[]; limit: number; onMore: () => void; active: boolean }) {
  const { ui } = useFrame();
  const rows = entries.slice(0, limit);
  useLayoutEffect(() => { if (active) ui.setSearchSummary(rows.length, entries.length, 'entries'); });
  if (!rows.length) return <EmptyState title="No activity entries in this window">Try widening the time window or clearing type, status, and agent filters.</EmptyState>;
  const names = namesOf(rows, (entry) => entry.id || '');
  return (
    <>
      <TableArea label="Activity log">
        <table className="data-table log-table">
          <thead><tr>{COLUMNS.map(([id, name]) => <th key={id} scope="col" className={`log-col-${id}`}>{name}</th>)}</tr></thead>
          <tbody>{rows.map((entry, i) => <Row key={names[i]} name={names[i]} entry={entry} />)}</tbody>
        </table>
      </TableArea>
      <ShowMore shown={rows.length} total={entries.length} onMore={onMore} />
    </>
  );
}
