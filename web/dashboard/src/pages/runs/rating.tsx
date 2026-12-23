// The form that rates one run.
import { splitLabels } from '@app/views/run-rules.js';
import { type FormEvent, useLayoutEffect, useRef, useState } from 'react';
import { useFrame } from '../../shared/page';
import type { Run, Runs } from '../runs';

export interface Draft { rating: string; labels: string; note: string }

interface Props {
  run: Run;
  title: string;
  data: Runs;
  drafts: Map<string, Draft>;
  onSaved: () => void; // also after the form was closed
  onClosed: () => void;
}

export function RatingForm({ run, title, data, drafts, onSaved, onClosed }: Props) {
  const { api } = useFrame();
  const dialog = useRef<HTMLDialogElement>(null);
  const old = run.rating || {};
  const textAllowed = data.outcome!.text_allowed;
  const [draft, setDraft] = useState<Draft>(() => drafts.get(run.key) || { rating: old.rating || '', labels: (old.labels || []).join(', '), note: old.note || '' });
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);
  const busy = useRef(false); // at once, also for a second click before the page is drawn
  const open = useRef(true);
  const off = saving || undefined;

  useLayoutEffect(() => {
    const node = dialog.current!;
    node.showModal?.();
    return () => { open.current = false; node.close?.(); };
  }, []);

  const change = (patch: Partial<Draft>) => {
    const next = { ...draft, ...patch };
    drafts.set(run.key, next);
    setDraft(next);
  };
  const close = () => {
    if (!open.current) return;
    open.current = false;
    dialog.current!.close?.(); // first, because nothing outside an open one can get the focus
    onClosed();
  };
  const cancel = () => {
    if (busy.current) return;
    drafts.delete(run.key);
    close();
  };
  const send = async (rating: object) => {
    if (busy.current) return;
    busy.current = true;
    setSaving(true);
    setError('');
    try {
      await api.post('/api/runs/rating', { key: run.key, since: data.since, until: data.until, ...rating });
      drafts.delete(run.key);
      close();
      onSaved();
    } catch (err) {
      busy.current = false;
      setSaving(false);
      setError(`Not saved: ${(err as Error)?.message || 'the server did not answer'}`);
    }
  };
  const save = (ev: FormEvent) => {
    ev.preventDefault();
    void send(textAllowed ? { rating: draft.rating, labels: splitLabels(draft.labels), note: draft.note } : { rating: draft.rating });
  };
  const choice = (value: string, label: string) => (
    <label className="runs-choice"><input type="radio" name="rating" value={value} checked={draft.rating === value} data-rating={value || 'none'} onChange={() => change({ rating: value })} />{label}</label>
  );
  return (
    <dialog ref={dialog} className="runs-dialog" aria-labelledby="runRatingTitle" onCancel={(ev) => { if (busy.current) ev.preventDefault(); }} onClose={close}>
      <form onSubmit={save}>
        <h3 id="runRatingTitle">Rate run</h3>
        <p className="muted">{title}</p>
        <fieldset><legend>Result</legend>{choice('good', 'Good')}{choice('bad', 'Bad')}{choice('', 'Not rated')}</fieldset>
        {textAllowed ? (
          <>
            <label htmlFor="runLabels">Labels</label>
            <input type="text" id="runLabels" autoComplete="off" aria-describedby="runLabelsHelp" value={draft.labels} onChange={(ev) => change({ labels: ev.target.value })} />
            <p id="runLabelsHelp" className="muted runs-sub">Separate labels with commas.</p>
            <label htmlFor="runNote">Note</label>
            <textarea id="runNote" rows={4} maxLength={2000} value={draft.note} onChange={(ev) => change({ note: ev.target.value })} />
          </>
        ) : <p className="muted">{`Your access does not include labels and notes.${old.note_hidden ? ' The ones of this run stay as they are.' : ''}`}</p>}
        <div className="runs-form-error" role="alert">{error}</div>
        <div className="form-row">
          <button type="submit" className="btn btn-sm btn-primary" data-action="save-rating" aria-disabled={off}>Save</button>
          <button type="button" className="btn btn-sm btn-ghost" data-action="cancel-rating" aria-disabled={off} onClick={cancel}>Cancel</button>
          {run.rating && <button type="button" className="btn btn-sm btn-ghost" data-action="remove-rating" aria-disabled={off} onClick={() => void send({})}>{textAllowed ? 'Remove' : 'Remove good or bad'}</button>}
        </div>
      </form>
    </dialog>
  );
}
