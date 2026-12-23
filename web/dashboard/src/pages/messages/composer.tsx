// The form that sends a message, with buttons for the agents that would get it at once.
import { dedupeAgents, formatSendReceipt, isAgentLive, MAX_RAIL_LIVE_AGENTS, replySubject } from '@app/views/message-rules.js';
import { type FormEvent, type ReactNode, type Ref, useEffect, useImperativeHandle, useRef, useState } from 'react';
import { flushSync } from 'react-dom';
import { useFrame } from '../../shared/page';
import type { Message } from '../messages';

export interface Agent { agent_id: string; repo?: string; active_repo?: string }
export interface ComposerHandle {
  reply(message: Message): void;
  say(text: string, tone: string): void; // next to the Send button
}
interface Props {
  ref: Ref<ComposerHandle>;
  agents: Agent[];
  link: { to: string }; // a new one when the address names somebody else
  onSent: () => Promise<void>;
}

const EMPTY = { from: 'owner', to: '', priority: 'normal', subject: '', body: '', repo: '', taskRef: '', threadId: '' };
type Draft = typeof EMPTY;

const Field = ({ label, className = '', children }: { label: string; className?: string; children: ReactNode }) => (
  <label className={`msg-field ${className}`.trim()}><span className="msg-label">{label}</span>{children}</label>
);

export function Composer({ ref, agents, link, onSent }: Props) {
  const { api, ui } = useFrame();
  const [draft, setDraft] = useState<Draft>(EMPTY);
  const [open, setOpen] = useState(false);
  const [status, setStatus] = useState({ text: '', tone: 'neutral' });
  const [sending, setSending] = useState(false);
  const [followed, setFollowed] = useState<Props['link'] | null>(null);
  const busy = useRef(false); // at once, also for a second click before the page is drawn
  const repoTyped = useRef(false); // the project is then not the one of the chosen agent
  const here = useRef(true);
  const toField = useRef<HTMLInputElement>(null);
  const bodyField = useRef<HTMLTextAreaElement>(null);
  const more = useRef<HTMLDetailsElement>(null);
  useEffect(() => () => { here.current = false; }, []);

  const change = (patch: Partial<Draft>) => setDraft((old) => ({ ...old, ...patch }));
  if (link !== followed) {
    setFollowed(link);
    if (link.to) {
      change({ to: link.to });
      setOpen(true);
    }
  }

  const write = (patch: Partial<Draft>) => {
    flushSync(() => { change(patch); setOpen(true); }); // a hidden field cannot get the focus
    bodyField.current!.focus();
  };
  const choose = (to: string, repo = '') => {
    if (repoTyped.current && draft.repo.trim()) return write({ to });
    repoTyped.current = false;
    write({ to, repo });
  };
  const say = (text: string, tone = 'neutral') => setStatus({ text, tone });
  useImperativeHandle(ref, () => ({
    say,
    reply(m) {
      repoTyped.current = false;
      write({ to: m.from_agent_id || '*', repo: m.repo || '', taskRef: m.task_ref || '', threadId: m.thread_id || m.id || '', subject: replySubject(m) });
    },
  }));

  const send = async (ev: FormEvent) => {
    ev.preventDefault();
    if (busy.current) return;
    const text = Object.fromEntries(Object.entries(draft).map(([name, value]) => [name, value.trim()])) as Draft;
    if (!text.to) {
      say('Recipient (To) is required.', 'danger');
      return toField.current!.focus();
    }
    if (!text.body) {
      say('Message body is required.', 'danger');
      return bodyField.current!.focus();
    }
    busy.current = true;
    setSending(true);
    say('Sending…');
    try {
      const receipt = formatSendReceipt(await api.post('/api/messages', {
        from_agent_id: text.from || 'owner',
        to_agent_id: text.to,
        priority: text.priority,
        body: text.body,
        ...(text.subject && { subject: text.subject }),
        ...(text.repo && { repo: text.repo }),
        ...(text.taskRef && { task_ref: text.taskRef }),
        ...(text.threadId && { thread_id: text.threadId }),
      }));
      if (!here.current) return;
      // Somebody may have started the next message in the meantime.
      setDraft((old) => ({ ...old, subject: old.subject === draft.subject ? '' : old.subject, body: old.body === draft.body ? '' : old.body }));
      say(receipt, 'ok');
      ui.emitToast(receipt, 'ok');
      void onSent();
    } catch (err) {
      if (here.current) say((err as Error)?.message || 'Failed to send message', 'danger');
    } finally {
      busy.current = false;
      setSending(false);
    }
  };

  const everybody: Agent[] = dedupeAgents(agents);
  const live = everybody.filter(isAgentLive);
  const rest = [...live.slice(MAX_RAIL_LIVE_AGENTS), ...everybody.filter((a) => !isAgentLive(a))];
  const repoOf = (a: Agent) => String(a.active_repo || a.repo || '').trim();
  const chosen = (id: string) => draft.to.trim() === id;
  const field = (name: keyof Draft) => ({ value: draft[name], onChange: (ev: { target: { value: string } }) => change({ [name]: ev.target.value }) });

  return (
    <div className="panel-card msg-composer-card">
      <div className="panel-head msg-composer-head">
        <div className="msg-composer-title-group">
          <h2 className="panel-title">Live Push Composer</h2>
          <span className="badge badge-ok">{`${live.length} live`}</span>
        </div>
        <button type="button" className={open ? 'btn btn-ghost btn-sm' : 'btn btn-primary btn-sm'} aria-expanded={open} onClick={() => (open ? setOpen(false) : write({}))}>
          {open ? 'Hide composer' : '+ Compose'}
        </button>
      </div>
      <div className="compose-panel msg-composer" hidden={!open}>
        <div className="msg-rail-wrap">
          <span className="msg-rail-title muted">Target</span>
          <div className="msg-recipient-rail" role="group" aria-label="Quick recipients">
            <button type="button" className="btn btn-sm msg-rail-btn" data-target="*" aria-pressed={chosen('*')} onClick={() => choose('*')}>* Broadcast</button>
            {live.slice(0, MAX_RAIL_LIVE_AGENTS).map((a) => (
              <button key={a.agent_id} type="button" className="btn btn-sm msg-rail-btn" data-target={a.agent_id} title={repoOf(a) ? `${a.agent_id} · ${repoOf(a)}` : a.agent_id} aria-pressed={chosen(a.agent_id)} onClick={() => choose(a.agent_id, repoOf(a))}>
                <span className="sdot ok" aria-hidden="true" />
                <span className="msg-rail-label mono">{a.agent_id}</span>
              </button>
            ))}
          </div>
          <div className="msg-more-slot">
            {rest.length > 0 && (
              <details ref={more} className="msg-more-recipients">
                <summary className="btn btn-sm btn-ghost msg-more-trigger">{`+${rest.length} more`}</summary>
                <div className="msg-more-menu" role="menu">
                  {rest.map((a) => (
                    <button key={a.agent_id} type="button" className="msg-more-item" role="menuitem" data-target={a.agent_id} onClick={() => { more.current!.open = false; choose(a.agent_id, repoOf(a)); }}>
                      <span className={`sdot ${isAgentLive(a) ? 'ok' : 'neutral'}`} aria-hidden="true" />
                      <span className="mono msg-more-id">{a.agent_id}</span>
                      {repoOf(a) && <span className="muted msg-more-repo">{repoOf(a)}</span>}
                    </button>
                  ))}
                </div>
              </details>
            )}
          </div>
        </div>
        <form id="messageComposer" className="msg-composer-form" onSubmit={(ev) => void send(ev)}>
          <datalist id="msgRecipientList">
            <option value="*">Broadcast to all agents</option>
            {everybody.map((a) => <option key={a.agent_id} value={a.agent_id}>{a.agent_id}</option>)}
          </datalist>
          <div className="form-row msg-primary-row">
            <Field label="To" className="msg-field-to"><input ref={toField} id="msgTo" name="to_agent_id" type="text" list="msgRecipientList" placeholder="* or agent_id" autoComplete="off" {...field('to')} /></Field>
            <Field label="Priority" className="msg-field-pri">
              <select id="msgPriority" name="priority" aria-label="Priority" {...field('priority')}>
                <option value="normal">Normal</option>
                <option value="high">High</option>
                <option value="urgent">Urgent</option>
              </select>
            </Field>
            <Field label="Subject" className="msg-field-subject"><input id="msgSubject" name="subject" type="text" placeholder="Subject (optional)" {...field('subject')} /></Field>
          </div>
          <div className="form-row msg-body-row">
            <Field label="Body" className="msg-field-body"><textarea ref={bodyField} id="msgBody" name="body" rows={3} placeholder="Write message to push to agent…" {...field('body')} /></Field>
          </div>
          <details className="msg-scope-details">
            <summary>Scope &amp; thread options</summary>
            <div className="form-row msg-scope-grid">
              <Field label="From"><input id="msgFrom" name="from_agent_id" type="text" placeholder="owner" {...field('from')} /></Field>
              <Field label="Repo"><input id="msgRepo" name="repo" type="text" placeholder="owner/repo (optional)" value={draft.repo} onChange={(ev) => { repoTyped.current = Boolean(ev.target.value.trim()); change({ repo: ev.target.value }); }} /></Field>
              <Field label="Task / PR"><input id="msgTaskRef" name="task_ref" type="text" placeholder="Task / PR (e.g. #471)" {...field('taskRef')} /></Field>
              <Field label="Thread ID"><input id="msgThreadId" name="thread_id" type="text" placeholder="Thread ID (optional)" {...field('threadId')} /></Field>
            </div>
          </details>
          <div className="msg-submit-row">
            <button id="msgSendBtn" type="submit" className="btn btn-primary" aria-disabled={sending || undefined}>Send</button>
            <span id="msgComposeStatus" className={status.tone === 'neutral' ? 'msg-compose-status' : `msg-compose-status tone-${status.tone}`} role="status" aria-live="polite">{status.text}</span>
          </div>
        </form>
      </div>
    </div>
  );
}
