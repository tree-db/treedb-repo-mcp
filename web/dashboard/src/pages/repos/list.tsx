// The projects that this server reads: how far each one is, and adding, pinning, reading again and removing them.
import { fmtBytes, relTime } from '@app/components.js';
import { ADMIN_DISABLED_TIP, filterRepos, formatApiErr, healthTone, syncLabel } from '@app/views/repos-rules.js';
import { type Dispatch, type SetStateAction, useLayoutEffect, useRef, useState } from 'react';
import { ActButton, CancelButton, useActs } from '../../shared/act';
import { type Frame, useFrame } from '../../shared/page';
import { EmptyState, namesOf, TableArea } from '../../shared/parts';
import { Body, type Part } from '../../shared/tabs';
import { Feedback, type Said, SlideForm } from './forms';

interface Repo {
  name: string;
  source_kind?: string;
  health?: string;
  health_reason?: string;
  head_sha?: string;
  indexed_sha?: string;
  watcher_state?: string;
  last_repo_sync?: string;
  disk_mib?: number;
  files_indexed?: number;
  symbol_count?: number;
  doc_outlines_count?: number;
  queries_24h?: number;
  total_queries?: number;
  pinned?: boolean;
  idle_days?: number;
  last_used_at?: string;
  embedding_state?: string;
}
interface Ocr { state?: string; model?: string; backend?: string; pid?: number; wake_count?: number; idle_ttl?: string; ocr_enabled_repos?: number }
export interface Repos { repos?: Repo[]; ocr_runtime?: Ocr; allow_repo_admin?: boolean }
interface Removing { name: string; force: boolean; delete_data: boolean }

// The numbers around the page. What was done stays done when they cannot be read; the frame reads them again soon.
const renew = (ui: Frame['ui']) => void ui.refreshOverview().catch(() => {});
const short = (sha?: string) => (sha || '').slice(0, 8);

// The program that reads scanned documents. It sleeps until there is one.
function OcrPill({ ocr }: { ocr: Ocr }) {
  const running = (ocr.state || '').toLowerCase() === 'running';
  const title = [
    ocr.model || 'LightOnOCR-3',
    ocr.backend && `backend: ${ocr.backend}`,
    ocr.pid && `pid: ${ocr.pid}`,
    ocr.wake_count && `wakes: ${ocr.wake_count}`,
    ocr.idle_ttl && `idle TTL: ${ocr.idle_ttl}`,
    ocr.ocr_enabled_repos !== undefined && `OCR repos: ${ocr.ocr_enabled_repos}`,
  ].filter(Boolean).join(' · ');
  return <span id="ocrRuntimePill" className={running ? 'badge badge-ok' : 'badge'} title={title}>{`LightOnOCR-3: ${running ? 'running' : 'sleeping'}`}</span>;
}

function Row({ repo: r, admin, removing, onRemoving, onSaid }: { repo: Repo; admin: boolean; removing: Removing | null; onRemoving: Dispatch<SetStateAction<Removing | null>>; onSaid: (said: Said) => void }) {
  const { state, ui } = useFrame();
  const { act } = useActs();
  const row = useRef<HTMLTableRowElement>(null);
  const { name } = r;
  const about = `repo ${name}`;
  const scoped = state.repo === name;
  const [indexed, head] = [short(r.indexed_sha), short(r.head_sha)];
  const lag = syncLabel(r);
  const tell = (text: string) => ({ about, done: text, after: () => onSaid({ tone: 'ok', text }), failed: formatApiErr, onError: (reason: string) => onSaid({ tone: 'danger', text: reason }) });
  const sync = () => void act({ ...tell(`Synced ${name}`), path: '/api/repos/sync', body: { repo: name } });
  const pin = () => void act({ ...tell(`${r.pinned ? 'Unpinned' : 'Pinned'} ${name}`), path: '/api/repos/pin', body: { repo: name, pinned: !r.pinned } });
  const remove = ({ force, delete_data }: Removing) => {
    const said = tell(`Removed ${name}`);
    void act({
      ...said, path: `/api/repos?repo=${encodeURIComponent(name)}&force=${force}&delete_data=${delete_data}`,
      after: () => { said.after(); onRemoving((open) => (open?.name === name ? null : open)); renew(ui); },
    });
  };
  const cancel = () => {
    row.current!.querySelector<HTMLElement>('[data-action="remove-repo"]')!.focus({ preventScroll: true });
    onRemoving(null);
  };
  return (
    <>
      <tr ref={row} data-row={name}>
        <td>
          <div className="repos-name-cell">
            <span className="status-inline"><span className={`sdot ${healthTone(r.health)}`} aria-hidden="true" /></span>
            <strong className="mono">{name}</strong>
          </div>
          {(r.source_kind === 'corpus' || !['', 'disabled', 'ready'].includes(r.embedding_state || '')) && (
            <div className="repos-badge-row">
              {r.source_kind === 'corpus' && <span className="badge badge-warn">Corpus</span>}
              {!['', 'disabled', 'ready'].includes(r.embedding_state || '') && <span className={`badge badge-${healthTone(r.embedding_state)}`}>{`embed: ${r.embedding_state}`}</span>}
            </div>
          )}
          {r.health_reason && <div className="muted repos-subline">{r.health_reason}</div>}
        </td>
        <td>
          <div className="mono repos-subline">{indexed && head && indexed !== head ? `${indexed} / ${head}` : head || indexed || '—'}</div>
          <div className="muted repos-subline">
            {lag.tone ? <span className={`badge badge-${lag.tone}`}>{lag.text}</span> : lag.text}
            {` · ${r.watcher_state || 'idle'} · ${relTime(r.last_repo_sync)}`}
          </div>
        </td>
        <td className="num">
          <div className="tabular">{fmtBytes((r.disk_mib || 0) * 1024 * 1024)}</div>
          <div className="muted repos-subline tabular">{`${r.files_indexed || 0} files · ${r.symbol_count || 0} syms`}</div>
          {(r.doc_outlines_count || 0) > 0 && <div className="muted repos-subline tabular">{`${r.doc_outlines_count} outlines`}</div>}
        </td>
        <td className="num">
          <div className="tabular">{r.queries_24h || 0}</div>
          <div className="muted repos-subline tabular">{`${r.total_queries || 0} total`}</div>
        </td>
        <td>
          {r.pinned ? <span className="badge badge-info">Pinned</span> : <div className="muted repos-subline tabular">{`Idle ${(r.idle_days || 0).toFixed(1)}d`}</div>}
          {r.last_used_at && <div className="muted repos-subline">{relTime(r.last_used_at)}</div>}
        </td>
        <td>
          <div className="repos-row-actions">
            <button type="button" className={`btn btn-sm btn-${scoped ? 'primary' : 'ghost'}`} data-action="scope-repo" data-repo={name} onClick={() => ui.navigate('repos', { subview: 'list', repo: scoped ? '' : name })}>{scoped ? 'Scoped' : 'Scope'}</button>
            <ActButton about={about} data-action="sync-repo" data-repo={name} onPress={sync}>Sync</ActButton>
            <ActButton about={about} data-action="pin-repo" data-repo={name} disabled={!admin} title={admin ? `${r.pinned ? 'Unpin' : 'Pin'} repository` : ADMIN_DISABLED_TIP} onPress={pin}>{r.pinned ? 'Unpin' : 'Pin'}</ActButton>
            <ActButton about={about} look="danger" data-action="remove-repo" data-repo={name} disabled={!admin} title={admin ? 'Remove repository' : ADMIN_DISABLED_TIP} onPress={() => onRemoving(removing ? null : { name, force: false, delete_data: false })}>Remove</ActButton>
          </div>
        </td>
      </tr>
      {removing && (
        <tr className="remove-confirm-row" data-row={`remove ${name}`}>
          <td colSpan={6}>
            <div className="remove-confirm-bar">
              <span>{`Remove ${name}?`}</span>
              {(['force', 'delete_data'] as const).map((field) => (
                <label key={field} className="repos-check-label">
                  <input type="checkbox" data-field={field} data-repo={name} checked={removing[field]} onChange={(ev) => onRemoving({ ...removing, [field]: ev.target.checked })} />
                  {field}
                </label>
              ))}
              <ActButton about={about} look="danger" data-action="confirm-remove" data-repo={name} onPress={() => remove(removing)}>Confirm Remove</ActButton>
              <CancelButton about={about} opener="" data-action="cancel-remove" data-repo={name} onPress={cancel} />
            </div>
          </td>
        </tr>
      )}
    </>
  );
}

function Listing({ data, active, admin, onSaid }: { data: Repos; active: boolean; admin: boolean; onSaid: (said: Said) => void }) {
  const { state, ui } = useFrame();
  const [removing, setRemoving] = useState<Removing | null>(null);
  const all = data.repos || [];
  const repos: Repo[] = filterRepos(all, state.search);
  const names = namesOf(repos, (r) => r.name);
  useLayoutEffect(() => { if (active) ui.setSearchSummary(repos.length, all.length, 'repos'); });
  return (
    <>
      {repos.length === 0 && all.length === 0 && <EmptyState title="No repositories mounted">Add a GitHub repository or mount a local folder to start indexing.</EmptyState>}
      {repos.length === 0 && all.length > 0 && <EmptyState title="No repositories match the current filter">Clear the global search query to see all mounted repositories.</EmptyState>}
      {repos.length > 0 && (
        <TableArea label="Repositories">
          <table className="data-table repos-table">
            <colgroup>{['repo', 'sync', 'size', 'queries', 'retention', 'actions'].map((col) => <col key={col} className={`col-${col}`} />)}</colgroup>
            <thead><tr><th scope="col">Repository</th><th scope="col">Index / Sync</th><th scope="col" className="num">Size / Symbols</th><th scope="col" className="num">Queries</th><th scope="col">Retention</th><th scope="col">Actions</th></tr></thead>
            <tbody>
              {repos.map((r, i) => <Row key={names[i]} repo={r} admin={admin} removing={removing?.name === r.name ? removing : null} onRemoving={setRemoving} onSaid={onSaid} />)}
            </tbody>
          </table>
        </TableArea>
      )}
    </>
  );
}

// The forms stay when the projects cannot be read, so that a draft is not lost.
export function RepoPanel({ part, active, admin }: { part?: Part<Repos>; active: boolean; admin: boolean }) {
  const { ui } = useFrame();
  const { act, again } = useActs();
  const [form, setForm] = useState(''); // the open one
  const [said, setSaid] = useState<Said | null>(null);
  const data = part?.data;
  const toggle = (which: string) => setForm(form === which ? '' : which);
  // Both forms: a draft stays when it does not work, or when something else was typed meanwhile.
  const send = (about: string, sent: string, form: HTMLFormElement, unchanged: () => boolean, body: object, short: string, done: string) => void act({
    about, path: '/api/repos', body, done, failed: formatApiErr,
    after: () => {
      setSaid({ tone: 'ok', text: `${short} ${sent}` });
      if (unchanged()) { form.reset(); setForm((open) => (open === about ? '' : open)); }
      renew(ui);
    },
    onError: (text) => setSaid({ tone: 'danger', text }),
  });
  return (
    <section className="panel-card" id="reposSection">
      <div className="panel-head">
        <div className="repos-head-left">
          <h2 className="panel-title">Mounted Repositories</h2>
          {data && <span className="badge tabular">{(data.repos || []).length}</span>}
          {data && <OcrPill ocr={data.ocr_runtime || {}} />}
          {data && !admin && <span className="badge badge-warn" title={ADMIN_DISABLED_TIP}>Read-only</span>}
        </div>
        <div className="repos-head-actions">
          <button type="button" className="btn btn-primary btn-sm" data-action="toggle-add-repo" disabled={!admin} title={admin ? 'Clone and index a GitHub repository' : ADMIN_DISABLED_TIP} onClick={() => toggle('add')}>+ Add GitHub Repo</button>
          <button type="button" className="btn btn-sm" data-action="toggle-mount-local" disabled={!admin} title={admin ? 'Mount a local directory as a document corpus (loopback only)' : ADMIN_DISABLED_TIP} onClick={() => toggle('mount')}>+ Mount Local Folder (--dir)</button>
        </div>
      </div>
      <SlideForm
        id="addRepoForm" about="add" open={form === 'add'} admin={admin} submit="Add Repo" onClose={() => setForm('')}
        onSend={(text, element, unchanged) => {
          const slug = text('newRepoSlug');
          const pinned = (element.elements.namedItem('newRepoPin') as HTMLInputElement).checked;
          if (slug) send('add', slug, element, unchanged, { github_repo: slug, pinned, wait_lexical_sec: 15 }, 'Added', `Added repository ${slug}`);
        }}
      >
        <span className="badge badge-info">GitHub Repo</span>
        <input id="newRepoSlug" type="text" placeholder="owner/repo (e.g. tree-db/treedb)" required />
        <label className="repos-check-label"><input id="newRepoPin" type="checkbox" />Pin (prevent idle eviction)</label>
      </SlideForm>
      <SlideForm
        id="mountLocalForm" about="mount" open={form === 'mount'} admin={admin} submit="Mount Folder" onClose={() => setForm('')}
        onSend={(text, element, unchanged) => {
          const [path, name] = [text('mountLocalPath'), text('mountLocalName')];
          if (path) send('mount', name || path, element, unchanged, { path, name, source_kind: 'corpus', index_pdfs: true, index_rich_docs: true, pdf_ocr: 'auto' }, 'Mounted local folder', `Mounted local corpus ${name || path}`);
        }}
        below={<p className="muted repos-form-hint">Loopback clients only (127.0.0.1 / ::1). Mounts with source_kind="corpus", index_pdfs=true, index_rich_docs=true, pdf_ocr="auto".</p>}
      >
        <span className="badge badge-warn">Local Corpus (--dir)</span>
        <input id="mountLocalPath" type="text" placeholder="/abs/path/to/documents (loopback only)" required />
        <input id="mountLocalName" type="text" placeholder="Corpus name (optional)" />
      </SlideForm>
      {said && <Feedback said={said} />}
      <Body part={part} active={active} retry={() => void again()}>{(data) => <Listing data={data} active={active} admin={admin} onSaid={setSaid} />}</Body>
    </section>
  );
}
