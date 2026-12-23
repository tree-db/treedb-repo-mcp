// Messages: what agents write to each other, and a form to write to them.
import { isSubOK } from '@app/api.js';
import { fmtLocalTime, relTime } from '@app/components.js';
import {
  ackAgent, BODY_PREVIEW_MAX, buildAgentsPath, buildMessagesPath, deliveryOf, matchesActiveScopeFilters, matchesSearch, PAGE_SIZE,
} from '@app/views/message-rules.js';
import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { definePage, type Frame, type Loaded, type Loading, type PageProps, useFrame } from '../shared/page';
import { EmptyState, ErrorState, RefLink, ShowMore, Skeleton, TableArea, TextFilter } from '../shared/parts';
import { type Agent, Composer, type ComposerHandle } from './messages/composer';

export interface Message {
  id: string;
  from_agent_id?: string;
  to_agent_id?: string;
  broadcast?: boolean;
  subject?: string;
  body?: string;
  priority?: string;
  repo?: string;
  task_ref?: string;
  thread_id?: string;
  created_at?: number;
  created_at_iso?: string;
}
interface Filters { priority: string; agent: string; threadId: string; includeExpired: boolean }
interface Feed {
  messages: Message[] | null; // null when they could not be read
  agents: Agent[];
  error: string; // of the newest refresh; the messages are then from one before
}

const NONE: Filters = { priority: 'all', agent: '', threadId: '', includeExpired: false };

// The filters are not in the address, but a link can set them.
let filters = NONE;
let threadStart: Message | null = null; // the server may leave it out when it filters by thread
let link = { to: '', thread: '', agent: '' };
let now: Frame; // the newest one, for work that takes a while

function follow(frame: Frame) {
  now = frame;
  const { to = '', thread_id: thread = '', agent = '', agent_id = '' } = frame.state.params || {};
  const next = { to: to.trim(), thread: thread.trim(), agent: (agent || agent_id).trim() };
  if (next.to === link.to && next.thread === link.thread && next.agent === link.agent) return;
  link = next;
  if (next.agent) filters = { ...filters, agent: next.agent };
  if (next.thread) {
    filters = { ...filters, threadId: next.thread };
    if (threadStart?.id !== next.thread) threadStart = null;
  }
}

const keyOf = (frame: Frame): string => buildMessagesPath(frame, filters);
const withoutSearch = (path: string) => path.replace(/&q=[^&]*/, '');

// What still counts at another address. Somebody could answer a message or write to an agent, so
// messages stay only when nothing but the search changed, and agents only in the same project.
function still(loaded: Loaded<Feed> | null, frame: Frame): Feed {
  const same = loaded !== null && withoutSearch(loaded.key) === withoutSearch(keyOf(frame));
  return {
    messages: same ? loaded.data.messages : null,
    agents: loaded?.frame.state.repo === frame.state.repo ? loaded.data.agents : [],
    error: same ? loaded.data.error : '',
  };
}

async function load(frame: Frame, { signal, shown }: Loading<Feed>): Promise<Feed> {
  const path = keyOf(frame);
  const { messages: kept, agents } = still(shown, frame); // for when they cannot be read
  try {
    const { results } = await frame.api.batch([{ id: 'messages', path }, { id: 'agents', path: buildAgentsPath(frame) }], { signal });
    const [found, people] = [results.messages, results.agents];
    const read = isSubOK(found);
    return {
      messages: read ? found.body?.messages || [] : kept,
      agents: isSubOK(people) ? people.body?.agents || [] : agents,
      error: read ? '' : found?.body?.error || `HTTP ${found?.status || 503}`,
    };
  } catch (err) {
    return { messages: kept, agents, error: (err as Error)?.message || 'Unable to load messages' };
  }
}

function Scope({ message: m }: { message: Message }) {
  const priority = String(m.priority || 'normal').toLowerCase();
  const tone = { urgent: 'badge badge-danger', high: 'badge badge-warn' }[priority];
  return (
    <td>
      <div>{tone ? <span className={tone}>{priority}</span> : <span className="muted msg-pri-normal">normal</span>}</div>
      {m.repo && <div className="mono muted msg-scope-line" title={m.repo}>{m.repo}</div>}
      {m.task_ref?.trim() && <div className="mono msg-scope-line"><RefLink repo={m.repo} text={m.task_ref} /></div>}
    </td>
  );
}

function Delivery({ message }: { message: Message }) {
  const { tone, text, title, queued } = deliveryOf(message);
  return (
    <td className="msg-delivery-cell" title={title}>
      {queued
        ? <div className="msg-delivery-queued"><span className="badge badge-warn">queued</span><span className="mono muted">{text}</span></div>
        : <span className="status-inline"><span className={`sdot ${tone}`} aria-hidden="true" /><span className="mono">{text}</span></span>}
    </td>
  );
}

function Row({ message: m, reply, ack, thread }: { message: Message; reply: () => void; ack: () => Promise<void>; thread: () => void }) {
  const [busy, setBusy] = useState(false);
  const at = m.created_at_iso || m.created_at;
  const body = String(m.body || '');
  const long = body.length > BODY_PREVIEW_MAX;
  const acknowledge = async () => {
    if (busy) return;
    setBusy(true);
    await ack();
    setBusy(false);
  };
  return (
    <tr data-row={m.id}>
      <td className="mono muted msg-time-cell" title={fmtLocalTime(at)}>{relTime(at)}</td>
      <td className="msg-route-cell">
        <div className="msg-route-line" title={`${m.from_agent_id || ''} -> ${m.to_agent_id || ''}`}>
          <strong className="mono">{m.from_agent_id || 'unknown'}</strong>
          <span className="muted msg-arrow" aria-hidden="true"> → </span>
          {m.broadcast || m.to_agent_id === '*' ? <span className="badge badge-info">ALL (*)</span> : <span className="mono">{m.to_agent_id || '—'}</span>}
        </div>
      </td>
      <Scope message={m} />
      <td className="msg-content-cell">
        {m.subject && <div className="msg-subject-line">{m.subject}</div>}
        <div className="msg-body-preview muted">{long ? `${body.slice(0, BODY_PREVIEW_MAX)}…` : body}</div>
        {(long || body.includes('\n')) && (
          <details className="msg-full-disclosure" data-message={m.id}>
            <summary data-full-message={m.id}>Full message</summary>
            <div className="msg-full-body">{body}</div>
          </details>
        )}
      </td>
      <Delivery message={m} />
      <td className="msg-actions-cell">
        <div className="msg-action-group">
          <button type="button" className="btn btn-sm btn-ghost msg-reply-btn" data-reply={m.id} onClick={reply}>Reply</button>
          <button type="button" className="btn btn-sm btn-ghost msg-ack-btn" data-ack={m.id} aria-disabled={busy || undefined} onClick={() => void acknowledge()}>Ack</button>
          <button type="button" className="btn btn-sm btn-ghost msg-thread-btn" data-thread={m.id} onClick={thread}>Thread</button>
        </div>
      </td>
    </tr>
  );
}

function MessagesPage({ loaded, failure }: PageProps<Feed>) {
  const frame = useFrame();
  const { ui, state } = frame;
  const { messages, agents, error } = still(loaded, frame);
  const [limit, setLimit] = useState(PAGE_SIZE);
  const composer = useRef<ComposerHandle>(null);
  const here = useRef(true);
  useEffect(() => () => { here.current = false; }, []);

  const change = (patch: Partial<Filters>, start: Message | null = threadStart) => {
    filters = { ...filters, ...patch };
    threadStart = start?.id === filters.threadId ? start : null;
    setLimit(PAGE_SIZE);
    again();
  };
  const ack = async (m: Message) => {
    const agent = ackAgent(m);
    try {
      await now.api.post('/api/messages/ack', { agent_id: agent, message_id: m.id });
    } catch (err) {
      if (!here.current) return;
      const text = (err as Error)?.message || 'Ack failed';
      ui.emitToast(text, 'danger');
      composer.current!.say(`Ack failed: ${text}`, 'danger');
      return;
    }
    if (!here.current) return;
    ui.emitToast(`Acknowledged message as ${agent}`, 'ok');
    await everything();
  };

  let all = messages || [];
  const start = threadStart;
  if (start && matchesActiveScopeFilters(start, frame, filters) && !all.some((m) => m.id === start.id)) all = [...all, start];
  const query = (state.search || '').trim().toLowerCase();
  const found = all.filter((m) => matchesSearch(m, query));
  const filtered = Boolean(query || filters.priority !== 'all' || filters.agent || filters.threadId || filters.includeExpired);
  useLayoutEffect(() => {
    if (messages) ui.setSearchSummary(found.length, all.length, 'messages');
    else if (error) ui.setSearchSummary(0, null);
  });

  let feed;
  if (failure || (error && !messages)) feed = <ErrorState message={failure?.message || error} retry={again} />;
  else if (!messages) feed = <Skeleton rows={4} />;
  else if (!found.length) {
    feed = filtered ? (
      <EmptyState title="No matching messages" action={<button type="button" className="btn btn-ghost btn-sm" onClick={() => change(NONE)}>Reset filters</button>}>
        Try clearing active filters or broadening the time window.
      </EmptyState>
    ) : <EmptyState title="No matching messages">Send a live push message above or use agent_message(action="send").</EmptyState>;
  } else {
    feed = (
      <>
        <TableArea label="Messages">
          <table className="data-table messages-table">
            <colgroup>{['time', 'route', 'priority', 'subject', 'delivery', 'actions'].map((name) => <col key={name} className={`col-${name}`} />)}</colgroup>
            <thead><tr>{['Time', 'From → To', 'Priority & Scope', 'Subject & Preview', 'Delivery & Acks', 'Actions'].map((name) => <th key={name} scope="col">{name}</th>)}</tr></thead>
            <tbody>
              {found.slice(0, limit).map((m) => (
                <Row
                  key={m.id}
                  message={m}
                  reply={() => composer.current!.reply(m)}
                  ack={() => ack(m)}
                  thread={() => {
                    const id = m.thread_id || m.id;
                    change({ threadId: id }, all.find((other) => other.id === id) || threadStart);
                  }}
                />
              ))}
            </tbody>
          </table>
        </TableArea>
        <ShowMore shown={Math.min(limit, found.length)} total={found.length} onMore={() => setLimit(limit + PAGE_SIZE)} />
      </>
    );
  }

  return (
    <section id="messagesPanel" className="messages-view" data-view="messages">
      <Composer ref={composer} agents={agents} link={link} onSent={everything} />
      <div className="panel-card">
        <div className="panel-head">
          <h2 className="panel-title">Message Feed</h2>
          <div id="messagesFilters" className="msg-filters">
            <select id="msgFilterPriority" aria-label="Filter by priority" value={filters.priority} onChange={(ev) => change({ priority: ev.target.value })}>
              <option value="all">All priorities</option>
              <option value="urgent">Urgent</option>
              <option value="high">High</option>
              <option value="normal">Normal</option>
            </select>
            <TextFilter id="msgFilterAgent" placeholder="Filter by agent…" aria-label="Filter by agent" value={filters.agent} onDone={(agent) => change({ agent })} />
            <TextFilter id="msgFilterThread" placeholder="Thread ID…" aria-label="Filter by thread ID" value={filters.threadId} onDone={(threadId) => change({ threadId })} />
            <label className="msg-expired-toggle">
              <input id="msgIncludeExpired" type="checkbox" checked={filters.includeExpired} onChange={(ev) => change({ includeExpired: ev.target.checked })} />
              <span>Include expired</span>
            </label>
          </div>
        </div>
        <div id="activeThreadBanner" className="msg-thread-banner" hidden={!filters.threadId}>
          <span>Thread filter: </span>
          <span className="mono">{filters.threadId}</span>
          <button id="clearThreadBtn" type="button" className="btn btn-sm btn-ghost" onClick={() => change({ threadId: '' })}>Clear thread</button>
        </div>
        <div className="msg-inline-error-slot">
          {error && messages && (
            <div className="msg-inline-error" role="alert">
              <span className="msg-inline-error-text">{`Refresh failed: ${error}`}</span>
              <button type="button" className="btn btn-sm btn-ghost" onClick={again}>Retry</button>
            </div>
          )}
        </div>
        <div id="messagesFeed">{feed}</div>
      </div>
    </section>
  );
}

const page = definePage<Feed>({
  id: 'messages',
  title: 'Messages',
  searchPlaceholder: 'Filter messages by sender, recipient, subject, or body…',
  Page: MessagesPage,
  keyOf,
  load,
  searches: true,
}) as Required<ReturnType<typeof definePage<Feed>>> & { onSearch(frame: Frame): void };

const again = () => void page.refresh(now);
// The page, and the numbers around it. What was done stays done when one of them fails.
const everything = async () => {
  await Promise.allSettled([page.refresh(now), now.ui.refreshOverview()]);
};

export default {
  ...page,
  mount(frame: Frame) {
    filters = NONE;
    threadStart = null;
    link = { to: '', thread: '', agent: '' };
    follow(frame);
    page.mount(frame);
  },
  refresh(frame: Frame, signal?: AbortSignal) {
    follow(frame);
    return page.refresh(frame, signal);
  },
  onSearch(frame: Frame) {
    now = frame;
    page.onSearch(frame);
  },
};
