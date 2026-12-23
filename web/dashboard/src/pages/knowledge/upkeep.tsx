// Adding a memory, and tidying up those that are there.
import { VALID_KINDS } from '@app/views/knowledge-rules.js';
import { fmtDur } from '@app/components.js';
import { type FormEvent, useLayoutEffect, useRef, useState } from 'react';
import { ActButton, useActs, useHere } from '../../shared/act';
import { useFrame } from '../../shared/page';
import { namesOf } from '../../shared/parts';

export function Options({ items }: { items: readonly { value: string; label: string }[] }) {
  return items.map((item) => <option key={item.value} value={item.value}>{item.label}</option>);
}

// The projects to choose from, and the chosen one also when it is not among them.
export function Projects({ names, chosen }: { names: string[]; chosen: string }) {
  const all = ['global', ...names];
  if (chosen && !all.includes(chosen)) all.push(chosen);
  return <Options items={all.map((name) => ({ value: name, label: name }))} />;
}

const TEXTS = ['title', 'linked_paths', 'body'];

// It stays there while it is closed, so that a draft is not lost. `scope` is the project for a new draft.
export function AddForm({ open, scope, projects, onClose }: { open: boolean; scope: string; projects: string[]; onClose: () => void }) {
  const { api, ui } = useFrame();
  const { again } = useActs();
  const here = useHere();
  const running = useRef(false);
  const element = useRef<HTMLFormElement>(null);
  const [repo, setRepo] = useState(scope);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  useLayoutEffect(() => {
    const given = new FormData(element.current!);
    if (TEXTS.every((name) => !given.get(name))) setRepo(scope);
  }, [open]); // a draft keeps the project that was chosen for it
  const send = async (ev: FormEvent<HTMLFormElement>) => {
    ev.preventDefault();
    if (running.current) return;
    const form = ev.currentTarget;
    const read = () => Object.fromEntries(new FormData(form)) as Record<string, string>;
    const given = read();
    const text = (name: string) => given[name].trim();
    // Somebody can close the form while it is sent, and write the next one.
    const unchanged = () => Object.entries(read()).every(([name, value]) => value === given[name]);
    if (!text('body')) return setError('Body is required.');
    running.current = true;
    setBusy(true);
    setError('');
    try {
      await api.post('/api/memories/retain', {
        repo, kind: text('kind'), title: text('title'), linked_paths: text('linked_paths').split(',').map((path) => path.trim()).filter(Boolean), body: text('body'),
      });
    } catch (err) {
      const reason = (err as Error)?.message || 'Failed to save knowledge entry';
      if (unchanged()) setError(reason);
      if (here.current && (form.hidden || !unchanged())) ui.emitToast(reason, 'danger');
      return;
    } finally {
      running.current = false;
      setBusy(false);
    }
    if (!here.current) return;
    if (unchanged()) {
      for (const name of TEXTS) (form.elements.namedItem(name) as HTMLInputElement).value = '';
      onClose();
    }
    ui.emitToast('Knowledge entry saved', 'ok');
    await again();
  };
  return (
    <form ref={element} className="compose-panel kb-add-form" data-kb-add-form="true" hidden={!open} onSubmit={(ev) => void send(ev)}>
      <div className="form-row">
        <select name="repo" aria-label="Target scope" value={repo} onChange={(ev) => setRepo(ev.target.value)}><Projects names={projects} chosen={repo} /></select>
        <select name="kind" aria-label="Entry kind" defaultValue="invariant"><Options items={VALID_KINDS} /></select>
        <input type="text" name="title" placeholder="Concise title (e.g. TreeDB-native storage invariant)" className="kb-input-grow" />
      </div>
      <div className="form-row"><input type="text" name="linked_paths" placeholder="Linked file paths (comma-separated, e.g. internal/memory/memory.go)" className="kb-input-grow" /></div>
      <div className="form-row"><textarea name="body" placeholder="Evergreen knowledge body (architecture rule, gotcha, runbook, or verified fact)…" rows={3} className="kb-textarea-full" /></div>
      <div className="kb-form-error" role="alert" hidden={!error}>{error}</div>
      <div className="form-row kb-form-actions">
        <button type="submit" className="btn btn-primary btn-sm" aria-disabled={busy || undefined}>Save Knowledge</button>
        <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>Cancel</button>
      </div>
    </form>
  );
}

interface Report {
  scanned?: number;
  duplicates_archived?: number;
  stale_decayed?: number;
  promotion_candidates?: unknown[];
  elapsed_ms?: number;
  actions?: { action?: string; memory_id?: string; reason?: string }[];
}
export type Outcome = { error: string } | { error?: undefined; dry: boolean; repo: string; report: Report };

// Merges duplicates and lets old memories fade. The first button only tells what would be done.
export function ConsolidateButtons({ repo, onOutcome }: { repo: string; onOutcome: (outcome: Outcome) => void }) {
  const { act } = useActs();
  const consolidate = (dry: boolean) => void act({
    about: 'consolidate', path: '/api/memories/consolidate', body: { repo, dry_run: dry }, done: dry ? undefined : 'Consolidation complete', failed: 'Consolidation failed',
    after: (report) => onOutcome({ dry, repo, report: report || {} }), onError: (error) => onOutcome({ error }), changes: !dry,
  });
  return (
    <>
      <ActButton about="consolidate" data-kb-action="consolidate-dry" onPress={() => consolidate(true)}>Dry-Run Consolidate</ActButton>
      <ActButton about="consolidate" data-kb-action="consolidate-live" onPress={() => consolidate(false)}>Consolidate</ActButton>
    </>
  );
}

export function OutcomeBanner({ outcome, onDismiss }: { outcome: Outcome | null; onDismiss: () => void }) {
  if (!outcome) return null;
  const dismiss = <button type="button" className="btn btn-ghost btn-sm" aria-label="Dismiss consolidation summary" onClick={onDismiss}>×</button>;
  if (outcome.error !== undefined) {
    return (
      <div className="kb-banner kb-banner-danger" data-kb-consolidate-banner="true">
        <div className="kb-banner-main"><strong>Consolidation failed: </strong><span>{outcome.error}</span></div>
        {dismiss}
      </div>
    );
  }
  const { dry, repo, report: r } = outcome;
  const actions = (r.actions || []).slice(0, 5).map((a) => `${a.action || 'action'}: ${a.memory_id || ''}${a.reason ? ` (${a.reason})` : ''}`);
  const names = namesOf(actions, String);
  return (
    <div className={`kb-banner ${dry ? 'kb-banner-info' : 'kb-banner-ok'}`} data-kb-consolidate-banner="true">
      <div className="kb-banner-main">
        <div className="kb-banner-title">
          {`${dry ? 'Dry-Run Preview' : 'Consolidation Complete'} (${repo}): scanned ${r.scanned ?? 0}, duplicates archived ${r.duplicates_archived ?? 0}, stale decayed ${r.stale_decayed ?? 0}, promotion candidates ${r.promotion_candidates?.length || 0}${r.elapsed_ms ? ` · ${fmtDur(r.elapsed_ms)}` : ''}`}
        </div>
        {actions.length > 0 && <ul className="kb-banner-actions">{actions.map((text, i) => <li key={names[i]} className="mono">{text}</li>)}</ul>}
      </div>
      {dismiss}
    </div>
  );
}
