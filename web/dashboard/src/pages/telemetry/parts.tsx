// What the tabs of Telemetry share.
import { prettyPayload } from '@app/views/telemetry-format.js';
import { callTitle, summarizeCall } from '@app/views/telemetry-rules.js';
import { type FormEvent, useLayoutEffect, useState } from 'react';
import { useFrame } from '../../shared/page';
import type { Goal } from './trace';

// One answer of the server. data is null when it could not be read; the error is of the newest refresh.
export interface Part<T = any> { path: string; data: T | null; error: string }

// The numbers beside the search field. A tab that is still loading leaves them alone.
export function useSummary(ready: boolean, shown: number, total: number | string | null, unit?: string) {
  const { ui } = useFrame();
  useLayoutEffect(() => { if (ready) ui.setSearchSummary(shown, total, unit); });
}

// Which rows are open. It is kept outside the rows, so one that goes and comes back is as it was.
export function useOpen(): [Set<string>, (name: string) => void] {
  const [open, setOpen] = useState(new Set<string>());
  return [open, (name) => {
    const next = new Set(open);
    if (!next.delete(name)) next.add(name);
    setOpen(next);
  }];
}

// Brings the step of a goal into view, and again once the browser has put back an earlier scroll position.
export function follow({ again }: Goal, go: () => void) {
  go();
  if (again) requestAnimationFrame(() => requestAnimationFrame(go));
}

export function Banner({ error, retry }: { error: string; retry: () => void }) {
  return (
    <div className="telemetry-error-banner" role="alert">
      <span className="telemetry-error-text">{`Refresh failed: ${error} — showing last good snapshot.`}</span>
      <button type="button" className="btn btn-ghost btn-sm" onClick={retry}>Retry</button>
    </div>
  );
}

export function Heads({ of }: { of: [name: string, className?: string][] }) {
  return <thead><tr>{of.map(([name, className]) => <th key={name} scope="col" className={className}>{name}</th>)}</tr></thead>;
}

export const Errors = ({ count, text = String(count) }: { count?: number; text?: string }) => (
  Number(count || 0) > 0 ? <span className="badge badge-danger">{text}</span> : '0'
);

export const tokensOf = (row: any) => Number(row.total_req_tokens || 0) + Number(row.total_resp_tokens || 0);

export interface Field { name: string; label: string; placeholder: string; number?: boolean }

// Text that nobody has applied yet stays during a refresh. It goes when the filters are changed elsewhere.
export function Filters<F extends object>({ fields, checks = [], applied, onApply }: { fields: Field[]; checks?: { name: string; label: string }[]; applied: F; onApply: (filters: F) => void }) {
  const [from, setFrom] = useState(applied);
  const [draft, setDraft] = useState(applied as Record<string, string | boolean>);
  if (from !== applied) {
    setFrom(applied);
    setDraft(applied as Record<string, string | boolean>);
  }
  const submit = (ev: FormEvent) => {
    ev.preventDefault();
    onApply(Object.fromEntries(Object.entries(draft).map(([k, v]) => [k, typeof v === 'string' ? v.trim() : v])) as F);
  };
  return (
    <form className="form-row telemetry-filter-bar" onSubmit={submit}>
      {fields.map(({ name, label, placeholder, number }) => (
        <input
          key={name}
          type={number ? 'number' : 'text'}
          min={number ? '0' : undefined}
          className={number ? 'input-narrow' : undefined}
          placeholder={placeholder}
          aria-label={label}
          value={draft[name] as string}
          onChange={(ev) => setDraft({ ...draft, [name]: ev.target.value })}
        />
      ))}
      {checks.map(({ name, label }) => (
        <label key={name} className="check-inline">
          <input type="checkbox" checked={draft[name] as boolean} onChange={(ev) => setDraft({ ...draft, [name]: ev.target.checked })} />
          {label}
        </label>
      ))}
      <button type="submit" className="btn btn-primary btn-sm">Apply</button>
    </form>
  );
}

// With a place for the keyboard when it scrolls.
const reachable = (node: HTMLElement | null) => { if (node && node.scrollHeight > node.clientHeight) node.tabIndex = 0; };

function Payload({ label, name = label, text, danger }: { label: string; name?: string; text: string; danger?: boolean }) {
  return (
    <div className="inspector-field">
      <div className="inspector-label">{label}</div>
      <pre ref={reachable} className={`json-pre${danger ? ' json-pre-danger' : ''}`} role="group" aria-label={name}>{text}</pre>
    </div>
  );
}

function Payloads({ call }: { call: any }) {
  const { args_sanitized: args, query_preview: query, response_preview: response, fallback_note: note, error_msg: error, error_type: type } = call;
  const failed = call.is_error || error || type;
  const asked = query && !String(args || '').startsWith(query);
  return (
    <div className="call-inspector-box">
      {args && <Payload label="Arguments" text={prettyPayload(args)} />}
      {asked && <Payload label="Query" text={prettyPayload(query)} />}
      {response && <Payload label="Response Preview" name="Response preview" text={prettyPayload(response)} />}
      {note && <Payload label="Fallback Note" name="Fallback note" text={String(note)} />}
      {failed && <Payload label={`Error${type ? ` (${type})` : ''}`} name="Error" text={String(error || type || 'Unknown error')} danger />}
      {!args && !asked && !response && !note && !failed && <div className="muted">No payload preview captured for this call.</div>}
    </div>
  );
}

// What a call asked for, in one line, and all that was kept of it.
export function CallCell({ call, open, onToggle }: { call: any; open: boolean; onToggle: () => void }) {
  return (
    <td className="col-query">
      <div className="query-cell-wrap">
        <span className="query-preview-text mono" title={callTitle(call) || undefined}>{summarizeCall(call)}</span>
        <button type="button" className="btn btn-ghost btn-sm" aria-expanded={open} onClick={onToggle}>{open ? 'Hide' : 'Inspect'}</button>
      </div>
      {open && <Payloads call={call} />}
    </td>
  );
}
