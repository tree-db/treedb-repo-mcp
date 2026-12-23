// The short form that writes to one agent, or to all.
import { type FormEvent, useRef, useState } from 'react';
import { useFrame } from '../../shared/page';

// The project is the one that the message was started for. The agent, or the page, can go to another one.
export interface Draft { id: number; repo: string; priority: string; subject: string; task_ref: string; body: string; sending: boolean; error: string; receipt: string; warning: string }
let drafts = 0;
export const newDraft = (repo: string, taskRef = ''): Draft => ({ id: drafts += 1, repo, priority: 'normal', subject: '', task_ref: taskRef, body: '', sending: false, error: '', receipt: '', warning: '' });
export type ChangeDraft = (change: (old?: Draft) => Draft | undefined) => void;

export function useDrafts(): [Map<string, Draft>, (key: string) => ChangeDraft] {
  const [all, setAll] = useState(() => new Map<string, Draft>());
  return [all, (key) => (change) => setAll((old) => {
    const draft = change(old.get(key));
    const next = new Map(old);
    if (draft) next.set(key, draft);
    else next.delete(key);
    return next;
  })];
}

export function QuickPush({ to, repo, draft, onDraft, onClose }: { to: string; repo: string; draft: Draft; onDraft: ChangeDraft; onClose: () => void }) {
  const { api, root, ui } = useFrame();
  const page = useRef(root.firstElementChild); // gone when somebody went to another page
  // Not after the form was closed, also when there is a new one by then.
  const update = (patch: (old: Draft) => Partial<Draft>) => onDraft((old) => (old?.id === draft.id ? { ...old, ...patch(old) } : old));
  const change = (patch: Partial<Draft>) => update(() => patch);
  const field = (name: 'priority' | 'subject' | 'task_ref' | 'body') => ({ name, value: draft[name], onChange: (ev: { target: { value: string } }) => change({ [name]: ev.target.value }) });

  const send = async (ev: FormEvent) => {
    ev.preventDefault();
    if (draft.sending) return;
    const body = draft.body.trim();
    if (!body) return change({ error: 'Message body is required.', receipt: '', warning: '' });
    change({ sending: true, error: '', receipt: '', warning: '' });
    try {
      const res = await api.post('/api/messages', { from_agent_id: 'owner', to_agent_id: to, priority: draft.priority, repo: draft.repo, task_ref: draft.task_ref.trim(), subject: draft.subject.trim(), body });
      if (!page.current!.isConnected) return;
      const live = res?.delivery_mode === 'live_push' || Number(res?.pushed_live_count || 0) > 0 || Boolean(res?.delivered_live);
      const receipt = `Delivered to ${to} via ${live ? 'live push' : 'inbox queued'}${res?.id ? ` (${res.id})` : ''}`;
      const warning = res?.truncated ? 'Message was truncated to fit backend size limit.' : '';
      // Somebody may have started the next message in the meantime.
      update((old) => ({ sending: false, receipt, warning, body: old.body === draft.body ? '' : old.body, subject: old.subject === draft.subject ? '' : old.subject }));
      ui.emitToast(warning ? `${receipt} — ${warning}` : receipt, warning ? 'warn' : 'ok');
    } catch (err) {
      change({ sending: false, error: (err as Error)?.message || 'Failed to send message' });
    }
  };

  return (
    <form className="compose-panel quick-push-form" onSubmit={(ev) => void send(ev)}>
      <div className="compose-head">
        <strong>{to === '*' ? 'Broadcast to all active agents (*)' : `Quick Push → ${to}${draft.repo && draft.repo !== repo ? ` · for ${draft.repo}` : ''}`}</strong>
        <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>Close</button>
      </div>
      <div className="form-row">
        <select aria-label="Priority" {...field('priority')}>
          <option value="normal">Normal</option>
          <option value="high">High</option>
          <option value="urgent">Urgent</option>
        </select>
        <input type="text" placeholder="Subject (optional)" {...field('subject')} />
        <input type="text" placeholder="Task ref (e.g. #469)" {...field('task_ref')} />
      </div>
      <div className="form-row compose-body-row">
        <textarea rows={3} placeholder={to === '*' ? 'Broadcast message to all active agents…' : `Message to ${to}…`} required {...field('body')} />
      </div>
      {draft.error && <div className="compose-feedback tone-danger" role="alert">{draft.error}</div>}
      {draft.receipt && <div className="compose-feedback tone-ok" role="status">{draft.receipt}</div>}
      {draft.warning && <div className="compose-feedback tone-warn" role="alert">{draft.warning}</div>}
      <div className="form-row compose-actions">
        <button type="submit" className="btn btn-primary btn-sm" aria-disabled={draft.sending || undefined}>{draft.sending ? 'Sending…' : 'Send'}</button>
        <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>Cancel</button>
      </div>
    </form>
  );
}
