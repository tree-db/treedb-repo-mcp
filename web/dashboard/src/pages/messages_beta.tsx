// Messages Beta: msgboard-inspired 3-pane human + agent message board view.
// Completely independent of ?view=messages (never imports messages.css or messages.tsx).
import './messages_beta.css';
import {
  cloneElement,
  createElement,
  type FormEvent,
  isValidElement,
  type KeyboardEvent,
  type ReactNode,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from 'react';
import { isSubOK } from '../api/client';
import {
  ackAgent,
  buildAgentsPath,
  dedupeAgents,
  deliveryOf,
  formatSendReceipt,
  isAgentLive,
  replySubject,
} from '../rules/message-rules';
import {
  avatarToneIndex,
  type BetaFilters,
  type BoardAgent,
  type BoardMessage,
  type BoardThread,
  buildBetaMessagesPath,
  buildChannels,
  buildRepoResolver,
  COMPACT_BODY_PREVIEW_MAX,
  composerTargetFor,
  type DensityMode,
  displayRepoForChannel,
  draftKeyFor,
  filterThreads,
  groupThreads,
  isBroadcastMessage,
  isSpecialChannel,
  loadDensity,
  loadPinnedMap,
  pinCanonicalKey,
  pinnedMetaOf,
  type PinnedThreadMeta,
  presenceDotClass,
  presenceLabel,
  presenceOf,
  repoOfPin,
  repoThreadKey,
  replyRecipientFor,
  saveDensity,
  savePinnedMap,
  senderKind,
  senderMonogram,
  sortAgentsByPresence,
  threadKeyOf,
} from '../rules/messages-beta-rules';
import { renderRich } from '../rules/rich-text';
import { copyToClipboard, fmtLocalTime, relTime } from '../shared/format';
import { definePage, type Frame, type Loaded, type Loading, type PageProps, useFrame, withoutSearch } from '../shared/page';
import { EmptyState, ErrorBar, ErrorState, RefLink, Skeleton } from '../shared/parts';

interface FeedData {
  messages: BoardMessage[] | null;
  agents: BoardAgent[];
  error: string;
}

interface DraftState {
  subject: string;
  body: string;
  priority: string;
  toOverride: string;
  from: string;
  taskRef: string;
}

const EMPTY_DRAFT: DraftState = {
  subject: '',
  body: '',
  priority: 'normal',
  toOverride: '',
  from: 'owner',
  taskRef: '',
};

const DEFAULT_FILTERS: BetaFilters = { priority: 'all', includeExpired: false };

let filters: BetaFilters = DEFAULT_FILTERS;
let currentFrame: Frame;
let lastLink = { to: '', thread: '', agent: '' };
let pendingOpenThread: string | null = null;
let pendingDmAgent: string | null = null;

function followParams(frame: Frame) {
  currentFrame = frame;
  const { to = '', thread_id: thread = '', agent = '', agent_id = '' } = frame.state.params || {};
  const next = { to: to.trim(), thread: thread.trim(), agent: (agent || agent_id).trim() };
  if (next.thread !== lastLink.thread) {
    pendingOpenThread = next.thread;
  }
  if (next.agent !== lastLink.agent || next.to !== lastLink.to) {
    pendingDmAgent = next.agent || (next.to && next.to !== '*' ? next.to : '');
  }
  lastLink = next;
}

const keyOf = (frame: Frame): string => buildBetaMessagesPath(frame, filters);

function still(loaded: Loaded<FeedData> | null, frame: Frame): FeedData {
  const same = loaded !== null && withoutSearch(loaded.key) === withoutSearch(keyOf(frame));
  return {
    messages: same ? loaded.data.messages : null,
    agents: loaded?.frame.state.repo === frame.state.repo ? loaded.data.agents : [],
    error: same ? loaded.data.error : '',
  };
}

async function load(frame: Frame, { signal, shown }: Loading<FeedData>): Promise<FeedData> {
  const path = keyOf(frame);
  const { messages: kept, agents } = still(shown, frame);
  try {
    const { results } = await frame.api.batch(
      [
        { id: 'messages', path },
        { id: 'agents', path: buildAgentsPath(frame) },
      ],
      { signal },
    );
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

// React element factory for rules/rich-text.ts (zero dangerouslySetInnerHTML).
function reactEl(tag: string, attrs: Record<string, any> | null, ...children: any[]): ReactNode {
  const props: Record<string, any> = {};
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (k === 'class') props.className = v;
      else props[k] = v;
    }
  }
  const flat = children.flat(Infinity).map((child, idx) => (
    isValidElement(child) && child.key == null ? cloneElement(child, { key: idx }) : child
  ));
  return createElement(tag, props, ...flat);
}

function RichBody({ text, maxLen }: { text: string; maxLen?: number }) {
  const raw = String(text || '');
  const truncated = Boolean(maxLen && raw.length > maxLen);
  const shown = truncated ? `${raw.slice(0, maxLen)}…` : raw;
  const nodes = useMemo(
    () => renderRich(reactEl, shown).map((node, idx) => (
      isValidElement(node) && node.key == null ? cloneElement(node, { key: idx }) : node
    )),
    [shown],
  );
  return (
    <div className="msgb-body">
      {nodes}
      {truncated && <div className="msgb-truncated-note">Open thread to view full message</div>}
    </div>
  );
}

function PriorityBadge({ priority }: { priority?: string }) {
  const clean = String(priority || 'normal').toLowerCase();
  if (clean === 'urgent') return <span className="badge badge-danger">urgent</span>;
  if (clean === 'high') return <span className="badge badge-warn">high</span>;
  return <span className="badge">normal</span>;
}

function DeliveryPill({ message }: { message: BoardMessage }) {
  const { tone, text, title, queued } = deliveryOf(message);
  return (
    <span className="msgb-delivery-pill" title={title}>
      <span className={`sdot ${queued ? 'warn' : (tone || 'info')}`} aria-hidden="true" />
      <span>{queued ? `queued · ${text}` : text}</span>
    </span>
  );
}

function Avatar({ id }: { id?: string }) {
  const label = senderMonogram(id);
  const tone = avatarToneIndex(id);
  return (
    <span className={`msgb-avatar tone-${tone}`} aria-hidden="true">
      {label}
    </span>
  );
}

interface FeedCardProps {
  thread: BoardThread;
  agentMap: Map<string, BoardAgent>;
  selected: boolean;
  pinned: boolean;
  density: DensityMode;
  onOpenThread: (thread: BoardThread) => void;
  onTogglePin: (thread: BoardThread) => void;
  onFilterSender: (sender: string) => void;
  onSelectRepo: (repo: string) => void;
  onCopyId: (id: string) => void;
}

function FeedCard({
  thread,
  agentMap,
  selected,
  pinned,
  density,
  onOpenThread,
  onTogglePin,
  onFilterSender,
  onSelectRepo,
  onCopyId,
}: FeedCardProps) {
  const m = thread.root;
  const sender = String(m.from_agent_id || 'unknown');
  const recipient = isBroadcastMessage(m) ? '* Broadcast' : (m.to_agent_id || '—');
  const agent = agentMap.get(sender);
  const kind = senderKind(sender, agent);
  const presence = agent ? presenceOf(agent) : 'offline';
  const at = m.created_at_iso || m.created_at;
  const isUrgent = thread.hasUrgent;
  const cardClasses = [
    'msgb-card',
    selected ? 'is-selected' : '',
    isUrgent ? 'is-urgent' : '',
  ].filter(Boolean).join(' ');

  return (
    <article className={cardClasses} data-thread-card={thread.id} data-message-id={m.id}>
      <Avatar id={sender} />
      <div className="msgb-card-main">
        <div className="msgb-meta-row">
          <span className={presenceDotClass(presence)} title={`Presence: ${presenceLabel(presence)}`} aria-hidden="true" />
          <strong className="msgb-sender-id">{sender}</strong>
          <span className={`msgb-kind-tag${kind === 'human' ? ' is-human' : ''}`}>{kind}</span>
          <span className="msgb-recipient">{`→ ${recipient}`}</span>
          <PriorityBadge priority={m.priority} />
          <span className="msgb-time" title={fmtLocalTime(at)}>{relTime(at)}</span>
        </div>

        {m.subject && <h3 className="msgb-subject">{m.subject}</h3>}

        <RichBody
          text={m.body || ''}
          maxLen={density === 'compact' ? COMPACT_BODY_PREVIEW_MAX : undefined}
        />

        <div className="msgb-chips-row">
          {m.repo && (
            <button
              type="button"
              className="msgb-chip"
              title={`Open channel #${m.repo}`}
              onClick={() => onSelectRepo(m.repo!)}
            >
              {`#${m.repo}`}
            </button>
          )}
          {m.task_ref?.trim() && (
            <span className="msgb-chip">
              <RefLink repo={m.repo} text={m.task_ref} />
            </span>
          )}
          <DeliveryPill message={m} />
        </div>

        <div className="msgb-actions-row">
          {thread.replyCount > 0 ? (
            <button
              type="button"
              className="msgb-reply-pill"
              data-open-thread={thread.id}
              onClick={() => onOpenThread(thread)}
            >
              {`${thread.replyCount} ${thread.replyCount === 1 ? 'reply' : 'replies'} →`}
            </button>
          ) : (
            <button
              type="button"
              className="msgb-act-btn"
              data-open-thread={thread.id}
              onClick={() => onOpenThread(thread)}
            >
              Reply in thread
            </button>
          )}
          <button
            type="button"
            className="msgb-act-btn"
            data-pin-thread={thread.id}
            aria-pressed={pinned}
            onClick={() => onTogglePin(thread)}
          >
            {pinned ? 'Unpin' : 'Pin'}
          </button>
          <button
            type="button"
            className="msgb-act-btn"
            data-filter-sender={sender}
            onClick={() => onFilterSender(sender)}
          >
            Filter sender
          </button>
          <button
            type="button"
            className="msgb-act-btn"
            data-copy-id={m.id}
            onClick={() => onCopyId(m.id)}
          >
            Copy ID
          </button>
          {thread.replyCount > 0 && thread.participants.length > 1 && (
            <span className="msgb-thread-participants" title={thread.participants.join(', ')}>
              {thread.participants.join(', ')}
            </span>
          )}
        </div>
      </div>
    </article>
  );
}

interface ThreadPanelProps {
  thread: BoardThread | null;
  threadId: string;
  loading: boolean;
  error: string;
  truncated: boolean;
  pinned: boolean;
  agentMap: Map<string, BoardAgent>;
  agents: BoardAgent[];
  resolveRepo?: (raw: string) => string;
  onClose: () => void;
  onTogglePin: () => void;
  onCopyId: (id: string) => void;
  onAck: (m: BoardMessage) => Promise<void>;
  onReplySent: () => Promise<void>;
  onRetry: () => void;
}

function ThreadPanel({
  thread,
  threadId,
  loading,
  error,
  truncated,
  pinned,
  agentMap,
  agents,
  resolveRepo = (r) => r.trim().toLowerCase(),
  onClose,
  onTogglePin,
  onCopyId,
  onAck,
  onReplySent,
  onRetry,
}: ThreadPanelProps) {
  const { api, ui } = useFrame();
  const [replyBody, setReplyBody] = useState('');
  const [replyToOverride, setReplyToOverride] = useState<string | null>(null);
  const [autoReplyTo, setAutoReplyTo] = useState<string | null>(null);
  const [replyPriority, setReplyPriority] = useState('normal');
  const [replyStatus, setReplyStatus] = useState<{ text: string; tone: string }>({ text: '', tone: 'neutral' });
  const [sending, setSending] = useState(false);
  const busy = useRef(false);
  const here = useRef(true);
  const activeThreadIdRef = useRef(threadId);
  const replyBodyRef = useRef('');
  const replyInputRef = useRef<HTMLTextAreaElement>(null);

  useEffect(() => () => { here.current = false; }, []);

  useEffect(() => {
    activeThreadIdRef.current = threadId;
    replyBodyRef.current = '';
    setReplyBody('');
    setReplyPriority('normal');
    setReplyStatus({ text: '', tone: 'neutral' });
    setReplyToOverride(null);
    setAutoReplyTo(null);
  }, [threadId]);

  const defaultReplyTo = thread ? replyRecipientFor(thread) : '';
  const replyTo = replyToOverride !== null ? replyToOverride : (autoReplyTo !== null ? autoReplyTo : defaultReplyTo);
  const hasRoot = Boolean(thread && thread.all.some((m) => threadKeyOf(m.id) === threadKeyOf(threadId)));

  const submitReply = async (ev?: FormEvent) => {
    ev?.preventDefault();
    if (!thread || busy.current) return;
    const submittedThreadId = threadId;
    const submittedBody = replyBody;
    const text = submittedBody.trim();
    if (!text) {
      setReplyStatus({ text: 'Reply body is required.', tone: 'danger' });
      replyInputRef.current?.focus();
      return;
    }
    const target = replyTo.trim() || defaultReplyTo;
    busy.current = true;
    setSending(true);
    setReplyStatus({ text: 'Sending…', tone: 'neutral' });
    try {
      const replyRepoSet = new Map<string, string>();
      for (const m of thread.all) {
        const raw = String(m.repo || '').trim();
        if (!raw) continue;
        const canonical = threadKeyOf(resolveRepo(raw));
        if (canonical && !replyRepoSet.has(canonical)) replyRepoSet.set(canonical, raw);
      }
      const replyRepoKeys = [...replyRepoSet.keys()];
      const replyRepo = hasRoot ? String(thread.root.repo || '').trim() : (replyRepoKeys.length === 1 ? (replyRepoSet.get(replyRepoKeys[0]) || '') : '');
      if (!hasRoot && replyRepoKeys.length > 1) {
        setReplyStatus({ text: 'Reply repository is ambiguous because the root message is not loaded.', tone: 'danger' });
        return;
      }
      const replyTasks = [...new Set(thread.all.map((m) => String(m.task_ref || '').trim()).filter(Boolean))];
      const replyTaskRef = hasRoot ? String(thread.root.task_ref || '').trim() : (replyTasks.length === 1 ? replyTasks[0] : '');
      const payload: Record<string, unknown> = {
        from_agent_id: 'owner',
        to_agent_id: target,
        priority: replyPriority,
        body: text,
        thread_id: hasRoot ? thread.id : threadId,
      };
      if (replyRepo) payload.repo = replyRepo;
      if (replyTaskRef) payload.task_ref = replyTaskRef;
      if (hasRoot) {
        payload.subject = replySubject(thread.root);
      }
      const receipt = formatSendReceipt(await api.post('/api/messages', payload));
      if (!here.current) return;
      if (activeThreadIdRef.current === submittedThreadId) {
        if (replyBodyRef.current === submittedBody) {
          replyBodyRef.current = '';
          setAutoReplyTo(null);
        }
        setReplyBody((cur) => (cur === submittedBody ? '' : cur));
        setReplyStatus({ text: receipt, tone: 'ok' });
      }
      ui.emitToast(receipt, 'ok');
      await onReplySent();
    } catch (err) {
      if (here.current && activeThreadIdRef.current === submittedThreadId) {
        setReplyStatus({ text: (err as Error)?.message || 'Reply failed', tone: 'danger' });
      }
    } finally {
      busy.current = false;
      setSending(false);
    }
  };

  const onKeyDown = (ev: KeyboardEvent<HTMLTextAreaElement>) => {
    if ((ev.metaKey || ev.ctrlKey) && ev.key === 'Enter') {
      ev.preventDefault();
      void submitReply();
    }
  };

  return (
    <aside id="msgBetaThread" className="msgb-thread" aria-label="Thread detail">
      <div className="msgb-thread-head">
        <div className="msgb-thread-head-top">
          <button type="button" className="btn btn-sm btn-ghost msgb-back-btn" onClick={onClose}>
            ← Back
          </button>
          <h2 className="msgb-thread-title">{thread?.root.subject || `Thread ${threadId}`}</h2>
          <div className="msgb-thread-controls">
            <button
              type="button"
              className="btn btn-sm btn-ghost"
              data-thread-pin=""
              aria-pressed={pinned}
              onClick={onTogglePin}
            >
              {pinned ? 'Unpin' : 'Pin'}
            </button>
            <button
              type="button"
              className="btn btn-sm btn-ghost"
              aria-label="Close thread"
              data-close-thread=""
              onClick={onClose}
            >
              ×
            </button>
          </div>
        </div>
        {thread && (
          <div className="msgb-participants">
            <span className="msgb-chip">{thread.channel.startsWith('#') ? thread.channel : `#${thread.channel}`}</span>
            {thread.participants.map((p) => (
              <span key={p} className="msgb-chip">{p}</span>
            ))}
          </div>
        )}
      </div>

      <div className="msgb-thread-timeline">
        {loading && !thread && <Skeleton rows={3} />}
        {error && !thread && <ErrorState message={error} retry={onRetry} />}
        {!loading && !error && !thread && (
          <EmptyState title="Thread not found in this repository scope">
            No matching messages were returned for this thread ID. It may have expired, been deleted, or belong to another repository.
          </EmptyState>
        )}
        {error && thread && (
          <div className="msgb-notice" role="alert">
            <span>Thread history may be incomplete: {error}</span>{' '}
            <button type="button" className="btn btn-ghost btn-sm" onClick={onRetry}>Retry</button>
          </div>
        )}
        {truncated && (
          <div className="msgb-notice" role="status">
            Showing the 200 most recent messages returned by <code>/api/messages</code>; older replies may be omitted.
          </div>
        )}
        {thread && thread.all.length > 0 && !hasRoot && (
          <div className="msgb-notice" role="status">
            Root message not included in the current <code>/api/messages</code> response; showing matching replies.
          </div>
        )}
        {thread && thread.all.map((m, idx) => {
          const sender = String(m.from_agent_id || 'unknown');
          const agent = agentMap.get(sender);
          const kind = senderKind(sender, agent);
          const presence = agent ? presenceOf(agent) : 'offline';
          const at = m.created_at_iso || m.created_at;
          const isRoot = idx === 0 && m.id === thread.root.id;
          return (
            <div key={m.id} className={`msgb-thread-post${isRoot ? ' is-root' : ''}`} data-thread-post={m.id}>
              <Avatar id={sender} />
              <div className="msgb-card-main">
                <div className="msgb-meta-row">
                  <span className={presenceDotClass(presence)} aria-hidden="true" />
                  <strong className="msgb-sender-id">{sender}</strong>
                  <span className={`msgb-kind-tag${kind === 'human' ? ' is-human' : ''}`}>{kind}</span>
                  <PriorityBadge priority={m.priority} />
                  <span className="msgb-time" title={fmtLocalTime(at)}>{relTime(at)}</span>
                </div>
                <RichBody text={m.body || ''} />
                <div className="msgb-chips-row">
                  {m.task_ref?.trim() && (
                    <span className="msgb-chip">
                      <RefLink repo={m.repo} text={m.task_ref} />
                    </span>
                  )}
                  <DeliveryPill message={m} />
                </div>
                <div className="msgb-actions-row">
                  <button type="button" className="msgb-act-btn" onClick={() => void onAck(m)}>Ack</button>
                  <button type="button" className="msgb-act-btn" onClick={() => onCopyId(m.id)}>Copy ID</button>
                </div>
              </div>
            </div>
          );
        })}
      </div>

      {thread && (
        <form id="msgBetaThreadReplyForm" className="msgb-thread-reply-box" onSubmit={(ev) => void submitReply(ev)}>
          <div className="msgb-thread-reply-meta">
            <input
              id="msgBetaReplyTo"
              className="msgb-thread-reply-to"
              type="text"
              list="msgBetaAgentDatalist"
              aria-label="Reply recipient"
              placeholder="Recipient (* or agent_id)"
              value={replyTo}
              onChange={(ev) => setReplyToOverride(ev.target.value)}
            />
            <select
              id="msgBetaReplyPriority"
              aria-label="Reply priority"
              value={replyPriority}
              onChange={(ev) => setReplyPriority(ev.target.value)}
            >
              <option value="normal">Normal</option>
              <option value="high">High</option>
              <option value="urgent">Urgent</option>
            </select>
          </div>
          <datalist id="msgBetaAgentDatalist">
            <option value="*">Broadcast (*)</option>
            {agents.map((a) => <option key={a.agent_id} value={a.agent_id}>{a.agent_id}</option>)}
          </datalist>
          <textarea
            ref={replyInputRef}
            id="msgBetaReplyBody"
            className="msgb-composer-textarea"
            rows={2}
            placeholder="Reply to thread… (Ctrl/Cmd+Enter to send)"
            value={replyBody}
            onChange={(ev) => {
              const next = ev.target.value;
              if (!next) {
                setAutoReplyTo(null);
              } else if (!replyBody && replyToOverride === null && autoReplyTo === null && defaultReplyTo) {
                setAutoReplyTo(defaultReplyTo);
              }
              replyBodyRef.current = next;
              setReplyBody(next);
            }}
            onKeyDown={onKeyDown}
          />
          <div className="msgb-composer-foot">
            <span className={`msgb-compose-status${replyStatus.tone === 'neutral' ? '' : ` tone-${replyStatus.tone}`}`} role="status" aria-live="polite">
              {replyStatus.text}
            </span>
            <button id="msgBetaReplySendBtn" type="submit" className="btn btn-primary btn-sm" aria-disabled={sending || undefined}>
              Reply
            </button>
          </div>
        </form>
      )}
    </aside>
  );
}

function MessagesBetaPage({ loaded, failure }: PageProps<FeedData>) {
  const frame = useFrame();
  const { api, ui, state } = frame;
  const { messages, agents: rawAgents, error } = still(loaded, frame);

  const [activeChannel, setActiveChannel] = useState('#all');
  const [dmAgent, setDmAgent] = useState(() => pendingDmAgent ?? '');
  const [senderFilter, setSenderFilter] = useState('');
  const [inlineQuery, setInlineQuery] = useState('');
  const [activeThreadId, setActiveThreadId] = useState(() => pendingOpenThread ?? '');
  const [activeThreadRepo, setActiveThreadRepo] = useState('');
  const [density, setDensity] = useState<DensityMode>(() => loadDensity());
  const [pinnedMap, setPinnedMap] = useState<Map<string, PinnedThreadMeta>>(() => loadPinnedMap());
  const [fetchedThreadMsgs, setFetchedThreadMsgs] = useState<Map<string, BoardMessage[]>>(() => new Map());
  const [threadTruncatedById, setThreadTruncatedById] = useState<Map<string, boolean>>(() => new Map());
  const [threadFetchRev, setThreadFetchRev] = useState(0);
  const [threadFetchBusy, setThreadFetchBusy] = useState(false);
  const [threadFetchError, setThreadFetchError] = useState('');
  const openThread = (id: string, repo = '') => {
    setActiveThreadId(id);
    setActiveThreadRepo(repo.trim());
  };
  const [draftsByKey, setDraftsByKey] = useState<Record<string, DraftState>>({});
  const [composerExpanded, setComposerExpanded] = useState(false);
  const [composerStatusByKey, setComposerStatusByKey] = useState<Map<string, { text: string; tone: string }>>(() => new Map());
  const [composerSending, setComposerSending] = useState(false);

  const composerBusy = useRef(false);
  const here = useRef(true);
  const prevRepoRef = useRef(state.repo || '');
  const composerBodyRef = useRef<HTMLTextAreaElement>(null);

  useEffect(() => () => { here.current = false; }, []);

  // Reconcile the active channel when the shell repository scope changes.
  useEffect(() => {
    const nextRepo = state.repo || '';
    if (prevRepoRef.current === nextRepo) return;
    prevRepoRef.current = nextRepo;
    setActiveChannel((cur) => (isSpecialChannel(cur) ? cur : (nextRepo || '#all')));
  }, [state.repo]);

  // Follow deep-link params when refreshed, distinguishing "no change" (null) from explicit clear ('').
  useEffect(() => {
    if (pendingOpenThread !== null) {
      setActiveThreadId(pendingOpenThread);
      setActiveThreadRepo('');
      pendingOpenThread = null;
    }
    if (pendingDmAgent !== null) {
      setDmAgent(pendingDmAgent);
      pendingDmAgent = null;
    }
  });

  const agents = useMemo(() => sortAgentsByPresence(dedupeAgents(rawAgents) as BoardAgent[]), [rawAgents]);
  const agentMap = useMemo(() => {
    const map = new Map<string, BoardAgent>();
    for (const a of agents) map.set(a.agent_id, a);
    return map;
  }, [agents]);
  const liveCount = useMemo(() => agents.filter((a) => isAgentLive(a)).length, [agents]);

  const allMessages = messages || [];
  const resolveRepo = useMemo(() => buildRepoResolver(state.overview), [state.overview]);
  const channels = useMemo(() => buildChannels(allMessages, state.repo || '', resolveRepo), [allMessages, state.repo, resolveRepo]);
  const allThreads = useMemo(() => groupThreads(allMessages, resolveRepo), [allMessages, resolveRepo]);

  // Merge live feed threads with any cached thread-history responses keyed by canonical repo + thread ID.
  const threadsByRepoAndKey = useMemo(() => {
    const map = new Map<string, BoardThread>();
    for (const t of allThreads) {
      map.set(`${threadKeyOf(resolveRepo(t.root.repo || ''))}\0${threadKeyOf(t.id)}`, t);
    }
    return map;
  }, [allThreads, resolveRepo]);
  const effectiveThreadRepo = displayRepoForChannel(activeThreadRepo || state.repo || '', resolveRepo);
  const repoScopeKey = threadKeyOf(resolveRepo(effectiveThreadRepo));
  const activeThreadKey = threadKeyOf(activeThreadId);
  const activeCacheKey = `${repoScopeKey}\0${activeThreadKey}`;
  const stateRepoKey = threadKeyOf(resolveRepo(state.repo || ''));
  const mergedThreadsById = useMemo(() => {
    const map = new Map<string, BoardThread>();
    for (const t of allThreads) {
      const tRepo = threadKeyOf(resolveRepo(t.root.repo || ''));
      if (state.repo && tRepo !== stateRepoKey) continue;
      if (!state.repo && map.has(threadKeyOf(t.id))) continue;
      map.set(threadKeyOf(t.id), t);
    }
    const prefix = `${repoScopeKey}\0`;
    for (const [cacheKey, extra] of fetchedThreadMsgs.entries()) {
      if (!cacheKey.startsWith(prefix)) continue;
      const key = cacheKey.slice(prefix.length);
      const fromFeed = threadsByRepoAndKey.get(cacheKey);
      if (fromFeed && extra.length) {
        const merged = new Map<string, BoardMessage>();
        const put = (m: BoardMessage) => {
          const cur = merged.get(m.id);
          if (!cur) {
            merged.set(m.id, m);
            return;
          }
          const ackCount = Math.max(cur.ack_count ?? 0, m.ack_count ?? 0);
          const ackBy = cur.ack_by || m.ack_by
            ? { ...(cur.ack_by || {}), ...(m.ack_by || {}) }
            : undefined;
          merged.set(m.id, {
            ...cur,
            ...m,
            ack_count: ackCount,
            ...(ackBy ? { ack_by: ackBy } : {}),
          });
        };
        for (const m of extra) put(m);
        for (const m of fromFeed.all) put(m);
        const combined = groupThreads([...merged.values()], resolveRepo).find((t) => threadKeyOf(t.id) === key);
        if (combined) map.set(key, combined);
      } else if (!fromFeed && extra.length) {
        const fetched = groupThreads(extra, resolveRepo).find((t) => threadKeyOf(t.id) === key);
        if (fetched) map.set(key, fetched);
      }
    }
    return map;
  }, [allThreads, state.repo, stateRepoKey, threadsByRepoAndKey, fetchedThreadMsgs, repoScopeKey, resolveRepo]);

  const refreshActiveThread = () => setThreadFetchRev((n) => n + 1);
  // Keep saved-thread metadata fresh (and persisted) using canonical repo+thread keys,
  // migrating legacy repositoryless and alias-keyed pins and deduplicating collisions
  // order-independently without discarding ambiguous entries before overview aliases load.
  useEffect(() => {
    const hasOverview = Array.isArray((state.overview as any)?.repos_list);
    setPinnedMap((prev) => {
      if (prev.size === 0) return prev;
      const next = new Map<string, PinnedThreadMeta>();
      const mergeIntoNext = (targetKey: string, meta: PinnedThreadMeta) => {
        const existing = next.get(targetKey);
        if (!existing) {
          next.set(targetKey, meta);
          return;
        }
        const mergedRepo = typeof meta.repo === 'string' && meta.repo
          ? meta.repo
          : (typeof existing.repo === 'string' ? existing.repo : meta.repo);
        const merged: PinnedThreadMeta = {
          ...existing,
          ...meta,
          replyCount: Math.max(existing.replyCount, meta.replyCount),
          lastAt: Math.max(existing.lastAt, meta.lastAt),
          subject: existing.subject || meta.subject,
          channel: mergedRepo || (!isSpecialChannel(meta.channel) ? meta.channel : existing.channel) || meta.channel,
        };
        if (mergedRepo !== undefined) merged.repo = mergedRepo;
        next.set(targetKey, merged);
      };
      for (const [pinKey, old] of prev.entries()) {
        const isLegacyIdOnly = pinKey.startsWith('legacy_id:\0');
        const hasExplicitRepo = typeof old.repo === 'string';
        const rawChan = String(old.channel || '').trim();
        const resolvedChan = rawChan ? String(resolveRepo(rawChan) || '').trim() : '';
        const chanResolvedToRepo = Boolean(rawChan && resolvedChan.toLowerCase() !== rawChan.toLowerCase());
        const isAmbiguousLegacySpecial = !isLegacyIdOnly && !hasExplicitRepo && isSpecialChannel(rawChan) && !chanResolvedToRepo;

        const oldRepo = repoOfPin(old, resolveRepo);
        const oldRepoKey = threadKeyOf(oldRepo);
        const canonicalOldKey = `${oldRepoKey}\0${threadKeyOf(old.id)}`;
        const directLiteralRepoLive = isAmbiguousLegacySpecial
          ? threadsByRepoAndKey.get(`${threadKeyOf(rawChan)}\0${threadKeyOf(old.id)}`)
          : undefined;
        const fallback = isAmbiguousLegacySpecial && !hasOverview
          ? undefined
          : ((isLegacyIdOnly || (!oldRepoKey && (hasExplicitRepo || isSpecialChannel(rawChan))))
            ? mergedThreadsById.get(threadKeyOf(old.id))
            : (repoScopeKey === oldRepoKey ? mergedThreadsById.get(threadKeyOf(old.id)) : undefined));
        const live = directLiteralRepoLive
          || (!isAmbiguousLegacySpecial ? threadsByRepoAndKey.get(canonicalOldKey) : (hasOverview ? threadsByRepoAndKey.get(canonicalOldKey) : undefined))
          || (fallback && (!oldRepoKey || threadKeyOf(resolveRepo(fallback.root.repo || '')) === oldRepoKey) ? fallback : undefined);

        if (!live) {
          if (isAmbiguousLegacySpecial && !hasOverview) {
            mergeIntoNext(pinKey, old);
            continue;
          }
          if (isLegacyIdOnly && !hasOverview) {
            mergeIntoNext(pinKey, old);
            continue;
          }
          const targetKey = repoThreadKey(old.id, oldRepo, resolveRepo);
          const nextMeta: PinnedThreadMeta = oldRepo
            ? { ...old, repo: oldRepo, channel: oldRepo }
            : { ...old, repo: '', channel: isSpecialChannel(rawChan) ? rawChan : '#all' };
          mergeIntoNext(targetKey, nextMeta);
          continue;
        }
        const meta = pinnedMetaOf(live);
        const hasActualRoot = live.all.some((m) => threadKeyOf(m.id) === threadKeyOf(old.id));
        const mergedMeta: PinnedThreadMeta = {
          ...meta,
          replyCount: Math.max(old.replyCount, meta.replyCount),
          lastAt: Math.max(old.lastAt, meta.lastAt),
          subject: (hasActualRoot && meta.subject) ? meta.subject : (old.subject || meta.subject),
        };
        const targetKey = pinCanonicalKey(mergedMeta, resolveRepo);
        mergeIntoNext(targetKey, mergedMeta);
      }
      let changed = next.size !== prev.size;
      if (!changed) {
        for (const [k, v] of next.entries()) {
          const old = prev.get(k);
          if (
            !old
            || old.lastAt !== v.lastAt
            || old.replyCount !== v.replyCount
            || old.subject !== v.subject
            || old.channel !== v.channel
            || old.repo !== v.repo
          ) {
            changed = true;
            break;
          }
        }
      }
      if (changed) savePinnedMap(next);
      return changed ? next : prev;
    });
  }, [state.overview, threadsByRepoAndKey, mergedThreadsById, repoScopeKey, resolveRepo]);

  const globalQuery = (state.search || '').trim();
  const quickQuery = inlineQuery.trim();
  const visibleThreads = useMemo(() => {
    const base = filterThreads(allThreads, {
      channel: activeChannel,
      dmAgent,
      sender: senderFilter,
      priority: filters.priority,
      query: globalQuery,
    }, resolveRepo);
    if (!quickQuery) return base;
    return filterThreads(base, {
      channel: '#all',
      dmAgent: '',
      sender: '',
      priority: 'all',
      query: quickQuery,
    }, resolveRepo);
  }, [allThreads, activeChannel, dmAgent, senderFilter, filters.priority, globalQuery, quickQuery, resolveRepo]);

  useLayoutEffect(() => {
    if (messages) ui.setSearchSummary(visibleThreads.length, allThreads.length, 'threads');
    else if (error) ui.setSearchSummary(0, null);
  });

  // Resolve active thread case-insensitively by canonical repo + thread key from merged feed + fetched history.
  const activeThread = useMemo<BoardThread | null>(() => {
    if (!activeThreadKey) return null;
    const direct = mergedThreadsById.get(activeThreadKey);
    if (direct && (!effectiveThreadRepo || threadKeyOf(resolveRepo(direct.root.repo || '')) === repoScopeKey)) return direct;
    const exactRepoThread = threadsByRepoAndKey.get(activeCacheKey);
    if (exactRepoThread) return exactRepoThread;
    return effectiveThreadRepo ? null : (direct || null);
  }, [activeThreadKey, activeCacheKey, effectiveThreadRepo, repoScopeKey, mergedThreadsById, threadsByRepoAndKey, resolveRepo]);

  // Always fetch thread replies scoped to the thread/active repository (clamped to 200 by Service.ListMessages)
  // and merge with any root/fragment present in the current feed window.
  useEffect(() => {
    if (!activeThreadKey) {
      setThreadFetchError('');
      return;
    }
    let cancelled = false;
    setThreadFetchBusy(true);
    setThreadFetchError('');
    const encoded = encodeURIComponent(activeThreadId);
    const repoParam = effectiveThreadRepo ? `&repo=${encodeURIComponent(effectiveThreadRepo)}` : '';
    const cacheKey = `${repoScopeKey}\0${activeThreadKey}`;
    Promise.resolve(api.get(`/api/messages?thread_id=${encoded}${repoParam}&include_expired=true&preserve_root=true&limit=200`))
      .then((res) => {
        if (cancelled || !here.current) return;
        const list: BoardMessage[] = Array.isArray(res?.messages) ? res.messages : [];
        const clean = list.filter((m) => m && m.id);
        setThreadTruncatedById((prev) => {
          const next = new Map(prev);
          next.set(cacheKey, clean.length >= 200);
          return next;
        });
        setFetchedThreadMsgs((prev) => {
          const next = new Map(prev);
          next.set(cacheKey, clean);
          return next;
        });
      })
      .catch((err) => {
        if (cancelled || !here.current) return;
        setThreadFetchError((err as Error)?.message || 'Unable to load thread');
      })
      .finally(() => {
        if (!cancelled && here.current) setThreadFetchBusy(false);
      });
    return () => { cancelled = true; };
  }, [activeThreadId, activeThreadKey, effectiveThreadRepo, repoScopeKey, api, threadFetchRev]);

  const canonicalPinnedKeys = useMemo(() => {
    const keys = new Set<string>();
    for (const item of pinnedMap.values()) {
      keys.add(pinCanonicalKey(item, resolveRepo));
    }
    return keys;
  }, [pinnedMap, resolveRepo]);

  const savedThreads = useMemo(
    () => [...pinnedMap.entries()]
      .map(([key, item]) => ({ key, item }))
      .sort((a, b) => (b.item.lastAt - a.item.lastAt) || a.item.id.localeCompare(b.item.id) || a.key.localeCompare(b.key)),
    [pinnedMap],
  );

  const removePinByKey = (pinKey: string) => {
    setPinnedMap((prev) => {
      if (!prev.has(pinKey)) return prev;
      const next = new Map(prev);
      next.delete(pinKey);
      savePinnedMap(next);
      return next;
    });
  };

  const togglePin = (threadId: string, meta?: PinnedThreadMeta) => {
    const resolvedRepo = meta
      ? repoOfPin(meta, resolveRepo)
      : displayRepoForChannel(effectiveThreadRepo, resolveRepo);
    const channel = resolvedRepo || (meta?.channel && isSpecialChannel(meta.channel) ? meta.channel : '#all');
    const pinKey = repoThreadKey(threadId, resolvedRepo, resolveRepo);
    setPinnedMap((prev) => {
      const next = new Map(prev);
      let removed = false;
      if (next.has(pinKey)) {
        next.delete(pinKey);
        removed = true;
      }
      for (const [k, v] of prev.entries()) {
        if (pinCanonicalKey(v, resolveRepo) === pinKey) {
          next.delete(k);
          removed = true;
        }
      }
      if (!removed) {
        next.set(
          pinKey,
          meta
            ? { ...meta, repo: resolvedRepo, channel }
            : { id: threadId, subject: threadId, repo: resolvedRepo, channel, replyCount: 0, lastAt: 0 },
        );
      }
      savePinnedMap(next);
      return next;
    });
  };

  const changeDensity = (mode: DensityMode) => {
    setDensity(mode);
    saveDensity(mode);
  };

  const changeFilters = (patch: Partial<BetaFilters>) => {
    filters = { ...filters, ...patch };
    again();
  };

  const copyId = async (id: string) => {
    const ok = await copyToClipboard(id);
    ui.emitToast(ok ? `Copied ${id}` : 'Copy failed', ok ? 'ok' : 'danger');
  };

  const ack = async (m: BoardMessage) => {
    const agent = ackAgent(m);
    let res: any;
    try {
      res = await currentFrame.api.post('/api/messages/ack', { agent_id: agent, message_id: m.id });
    } catch (err) {
      if (!here.current) return;
      ui.emitToast((err as Error)?.message || 'Ack failed', 'danger');
      return;
    }
    if (!here.current) return;
    const ackedList = Array.isArray(res?.acked) ? res.acked : [];
    if (!ackedList.includes(m.id)) {
      ui.emitToast(`Could not acknowledge ${m.id} (missing or session-pinned).`, 'warn');
      return;
    }
    ui.emitToast(`Acknowledged message as ${agent}`, 'ok');
    refreshActiveThread();
    await everything();
  };

  const target = composerTargetFor(activeChannel, dmAgent, state.repo || '');
  const draftKey = draftKeyFor(activeChannel, dmAgent, target.repo);
  const draft = draftsByKey[draftKey] || EMPTY_DRAFT;
  const composerStatus = composerStatusByKey.get(draftKey) || { text: '', tone: 'neutral' };
  const setStatusFor = (key: string, next: { text: string; tone: string }) => {
    setComposerStatusByKey((prev) => {
      const map = new Map(prev);
      map.set(key, next);
      return map;
    });
  };
  const updateDraft = (patch: Partial<DraftState>) => {
    setDraftsByKey((prev) => ({ ...prev, [draftKey]: { ...(prev[draftKey] || EMPTY_DRAFT), ...patch } }));
  };

  const submitComposer = async (ev?: FormEvent) => {
    ev?.preventDefault();
    if (composerBusy.current) return;
    const submittedKey = draftKey;
    const submittedDraft = draft;
    const body = submittedDraft.body.trim();
    if (!body) {
      setStatusFor(submittedKey, { text: 'Message body is required.', tone: 'danger' });
      composerBodyRef.current?.focus();
      return;
    }
    const to = submittedDraft.toOverride.trim() || target.to;
    composerBusy.current = true;
    setComposerSending(true);
    setStatusFor(submittedKey, { text: 'Sending…', tone: 'neutral' });
    try {
      const payload: Record<string, unknown> = {
        from_agent_id: submittedDraft.from.trim() || 'owner',
        to_agent_id: to,
        priority: submittedDraft.priority || 'normal',
        body,
      };
      if (submittedDraft.subject.trim()) payload.subject = submittedDraft.subject.trim();
      if (target.repo) payload.repo = target.repo;
      if (submittedDraft.taskRef.trim()) payload.task_ref = submittedDraft.taskRef.trim();
      const receipt = formatSendReceipt(await api.post('/api/messages', payload));
      if (!here.current) return;
      setDraftsByKey((prev) => {
        const cur = prev[submittedKey] || EMPTY_DRAFT;
        return {
          ...prev,
          [submittedKey]: {
            ...cur,
            subject: cur.subject === submittedDraft.subject ? '' : cur.subject,
            body: cur.body === submittedDraft.body ? '' : cur.body,
            taskRef: cur.taskRef === submittedDraft.taskRef ? '' : cur.taskRef,
          },
        };
      });
      setStatusFor(submittedKey, { text: receipt, tone: 'ok' });
      ui.emitToast(receipt, 'ok');
      await everything();
    } catch (err) {
      if (here.current) setStatusFor(submittedKey, { text: (err as Error)?.message || 'Failed to send message', tone: 'danger' });
    } finally {
      composerBusy.current = false;
      setComposerSending(false);
    }
  };

  const onComposerKey = (ev: KeyboardEvent<HTMLTextAreaElement>) => {
    if ((ev.metaKey || ev.ctrlKey) && ev.key === 'Enter') {
      ev.preventDefault();
      void submitComposer();
    }
  };

  const activeTitle = dmAgent ? `@${dmAgent}` : (activeChannel.startsWith('#') ? activeChannel : `#${activeChannel}`);

  let feedContent: ReactNode;
  if (failure || (error && !messages)) {
    feedContent = <ErrorState message={failure?.message || error} retry={again} />;
  } else if (!messages) {
    feedContent = <Skeleton rows={4} />;
  } else if (!visibleThreads.length) {
    const hasFilter = Boolean(dmAgent || senderFilter || inlineQuery || state.search || activeChannel !== '#all' || filters.priority !== 'all' || filters.includeExpired);
    feedContent = (
      <EmptyState
        title="No matching conversations"
        action={hasFilter ? (
          <button
            type="button"
            className="btn btn-sm btn-ghost"
            onClick={() => {
              setActiveChannel('#all');
              setDmAgent('');
              setSenderFilter('');
              setInlineQuery('');
              filters = DEFAULT_FILTERS;
              if (state.search) {
                ui.navigate('messages_beta', { repo: state.repo || '', search: '', params: state.params || {} });
              } else {
                again();
              }
            }}
          >
            Reset view filters
          </button>
        ) : undefined}
      >
        No conversations match in the latest 200 loaded messages for this scope. Adjust filters or use the composer below.
      </EmptyState>
    );
  } else {
    feedContent = (
      <div className="msgb-stream">
        {visibleThreads.map((thread) => (
          <FeedCard
            key={`${threadKeyOf(resolveRepo(thread.root.repo || ''))}\0${threadKeyOf(thread.id)}`}
            thread={thread}
            agentMap={agentMap}
            selected={activeThreadId === thread.id && (!effectiveThreadRepo || threadKeyOf(resolveRepo(thread.root.repo || '')) === repoScopeKey)}
            pinned={canonicalPinnedKeys.has(repoThreadKey(thread.id, thread.root.repo || '', resolveRepo))}
            density={density}
            onOpenThread={(t) => openThread(t.id, displayRepoForChannel(t.root.repo || '', resolveRepo))}
            onTogglePin={(t) => togglePin(t.id, pinnedMetaOf(t))}
            onFilterSender={(s) => setSenderFilter((prev) => (prev === s ? '' : s))}
            onSelectRepo={(repo) => {
              setDmAgent('');
              setActiveChannel(threadKeyOf(resolveRepo(repo)) || repo);
            }}
            onCopyId={(id) => void copyId(id)}
          />
        ))}
      </div>
    );
  }

  const layoutClasses = [
    'msgb-layout',
    activeThreadId ? 'has-thread' : '',
    `density-${density}`,
  ].filter(Boolean).join(' ');

  return (
    <section id="messagesBetaPanel" className="msgb-view" data-view="messages_beta">
      <div id="msgBetaLayout" className={layoutClasses}>
        {/* Left Sidebar Rail */}
        <aside id="msgBetaSidebar" className="msgb-sidebar" aria-label="Channels, saved threads, and agents">
          <div className="msgb-rail-section">
            <div className="msgb-rail-heading-row">
              <h2 className="msgb-rail-heading">Channels</h2>
              <span className="msgb-rail-count">{channels.length}</span>
            </div>
            <ul className="msgb-rail-list" role="list">
              {channels.map((ch) => {
                const active = !dmAgent && (
                  isSpecialChannel(ch.id) || isSpecialChannel(activeChannel)
                    ? activeChannel === ch.id
                    : threadKeyOf(resolveRepo(activeChannel)) === threadKeyOf(resolveRepo(ch.id))
                );
                const display = ch.kind === 'repo' ? `#${ch.label}` : ch.label;
                return (
                  <li key={ch.id}>
                    <button
                      type="button"
                      className="msgb-rail-item"
                      data-channel={ch.id}
                      aria-pressed={active}
                      onClick={() => {
                        setDmAgent('');
                        setActiveChannel(ch.id);
                      }}
                    >
                      <span className="msgb-rail-item-label" title={display}>{display}</span>
                      <span className="msgb-rail-badge">{ch.count}</span>
                    </button>
                  </li>
                );
              })}
            </ul>
          </div>

          <div className="msgb-rail-section">
            <div className="msgb-rail-heading-row">
              <h2 className="msgb-rail-heading">Saved Threads</h2>
              <span className="msgb-rail-count">{savedThreads.length}</span>
            </div>
            {savedThreads.length === 0 ? (
              <p className="msgb-rail-empty">Pin any thread to keep it handy here.</p>
            ) : (
              <ul className="msgb-rail-list" role="list">
                {savedThreads.map(({ key: pinKey, item }) => (
                  <li key={pinKey} className="msgb-pin-row">
                    <button
                      type="button"
                      className="msgb-pin-open"
                      data-saved-thread={item.id}
                      aria-current={activeThreadId && repoThreadKey(activeThreadId, activeThread ? (activeThread.root.repo || '') : effectiveThreadRepo, resolveRepo) === pinCanonicalKey(item, resolveRepo) ? 'true' : undefined}
                      onClick={() => openThread(item.id, repoOfPin(item, resolveRepo))}
                    >
                      <span className="msgb-pin-subject" title={item.subject}>{item.subject}</span>
                      <span className="msgb-pin-meta">
                        <span className="msgb-pin-chan">{item.channel}</span>
                        <span>{`${item.replyCount}r`}</span>
                      </span>
                    </button>
                    <button
                      type="button"
                      className="msgb-pin-remove"
                      aria-label={`Unpin ${item.subject}`}
                      onClick={() => removePinByKey(pinKey)}
                    >
                      ×
                    </button>
                  </li>
                ))}
              </ul>
            )}
          </div>

          <div className="msgb-rail-section">
            <div className="msgb-rail-heading-row">
              <h2 className="msgb-rail-heading">Direct / Agents</h2>
              <span className="msgb-rail-count">{`${liveCount} live`}</span>
            </div>
            {agents.length === 0 ? (
              <p className="msgb-rail-empty">No agents reported yet.</p>
            ) : (
              <ul className="msgb-rail-list" role="list">
                {agents.map((a) => {
                  const pres = presenceOf(a);
                  const active = dmAgent === a.agent_id;
                  return (
                    <li key={a.agent_id}>
                      <button
                        type="button"
                        className="msgb-rail-item"
                        data-dm-agent={a.agent_id}
                        aria-pressed={active}
                        title={a.active_repo || a.repo ? `${a.agent_id} · ${a.active_repo || a.repo}` : a.agent_id}
                        onClick={() => setDmAgent((prev) => (prev === a.agent_id ? '' : a.agent_id))}
                      >
                        <span className={presenceDotClass(pres)} aria-hidden="true" />
                        <span className="msgb-rail-item-label mono">{a.agent_id}</span>
                        <span className={`msgb-agent-presence${pres === 'live_push' ? ' is-live' : pres === 'watch' ? ' is-watch' : ''}`}>
                          {presenceLabel(pres)}
                        </span>
                      </button>
                    </li>
                  );
                })}
              </ul>
            )}
          </div>
        </aside>

        {/* Center Conversation Feed */}
        <section id="msgBetaFeed" className="msgb-feed" aria-label="Message board feed">
          <div className="msgb-feed-head">
            <div className="msgb-feed-title-row">
              <div className="msgb-feed-title-group">
                <h2 className="msgb-feed-title">{activeTitle}</h2>
                <span className="badge">{`${visibleThreads.length} ${visibleThreads.length === 1 ? 'thread' : 'threads'}`}</span>
                {dmAgent && (
                  <span className="msgb-active-chip">
                    {`DM: ${dmAgent}`}
                    <button type="button" aria-label="Clear DM filter" onClick={() => setDmAgent('')}>×</button>
                  </span>
                )}
                {senderFilter && (
                  <span className="msgb-active-chip">
                    {`from: ${senderFilter}`}
                    <button type="button" aria-label="Clear sender filter" onClick={() => setSenderFilter('')}>×</button>
                  </span>
                )}
              </div>

              <div className="msgb-density-toggle" role="group" aria-label="Message density">
                <button
                  type="button"
                  className="msgb-density-btn"
                  data-density="comfortable"
                  aria-pressed={density === 'comfortable'}
                  onClick={() => changeDensity('comfortable')}
                >
                  Comfortable
                </button>
                <button
                  type="button"
                  className="msgb-density-btn"
                  data-density="compact"
                  aria-pressed={density === 'compact'}
                  onClick={() => changeDensity('compact')}
                >
                  Compact
                </button>
              </div>
            </div>

            <div className="msgb-toolbar">
              <input
                id="msgBetaQuickFilter"
                className="msgb-quick-filter"
                type="search"
                placeholder="Quick filter threads…"
                aria-label="Quick filter threads"
                value={inlineQuery}
                onChange={(ev) => setInlineQuery(ev.target.value)}
              />
              <select
                id="msgBetaPriorityFilter"
                aria-label="Filter by priority"
                value={filters.priority}
                onChange={(ev) => changeFilters({ priority: ev.target.value })}
              >
                <option value="all">All priorities</option>
                <option value="urgent">Urgent</option>
                <option value="high">High</option>
                <option value="normal">Normal</option>
              </select>
              <label className="msgb-expired-label">
                <input
                  id="msgBetaIncludeExpired"
                  type="checkbox"
                  checked={filters.includeExpired}
                  onChange={(ev) => changeFilters({ includeExpired: ev.target.checked })}
                />
                <span>Include expired</span>
              </label>
              <button
                type="button"
                className="btn btn-sm btn-ghost"
                id="msgBetaRefreshBtn"
                onClick={() => {
                  refreshActiveThread();
                  again();
                }}
              >
                Refresh
              </button>
            </div>
          </div>

          <div className="msgb-feed-body">
            {error && messages && (
              <ErrorBar retry={again}>{`Refresh failed: ${error}`}</ErrorBar>
            )}
            {feedContent}
          </div>

          {/* Docked Bottom Composer */}
          <form id="msgBetaComposer" className="msgb-composer" onSubmit={(ev) => void submitComposer(ev)}>
            <div className="msgb-composer-head">
              <span className="msgb-target-label">
                <span>To</span>
                <span className="badge badge-info">{draft.toOverride.trim() || target.to}</span>
                <span className="muted">{`in ${target.label}`}</span>
              </span>
              <button
                type="button"
                className="btn btn-sm btn-ghost"
                aria-expanded={composerExpanded}
                onClick={() => setComposerExpanded((prev) => !prev)}
              >
                {composerExpanded ? 'Hide options' : 'Options'}
              </button>
            </div>

            {composerExpanded && (
              <div className="msgb-composer-extra">
                <label className="msgb-composer-field">
                  <span>From</span>
                  <input
                    id="msgBetaFrom"
                    type="text"
                    value={draft.from}
                    onChange={(ev) => updateDraft({ from: ev.target.value })}
                  />
                </label>
                <label className="msgb-composer-field">
                  <span>To override</span>
                  <input
                    id="msgBetaToOverride"
                    type="text"
                    list="msgBetaComposerAgents"
                    placeholder={target.to}
                    value={draft.toOverride}
                    onChange={(ev) => updateDraft({ toOverride: ev.target.value })}
                  />
                </label>
                <label className="msgb-composer-field">
                  <span>Priority</span>
                  <select
                    id="msgBetaPriority"
                    value={draft.priority}
                    onChange={(ev) => updateDraft({ priority: ev.target.value })}
                  >
                    <option value="normal">Normal</option>
                    <option value="high">High</option>
                    <option value="urgent">Urgent</option>
                  </select>
                </label>
                <label className="msgb-composer-field">
                  <span>Task / PR</span>
                  <input
                    id="msgBetaTaskRef"
                    type="text"
                    placeholder="#1066"
                    value={draft.taskRef}
                    onChange={(ev) => updateDraft({ taskRef: ev.target.value })}
                  />
                </label>
              </div>
            )}

            <datalist id="msgBetaComposerAgents">
              <option value="*">Broadcast (*)</option>
              {agents.map((a) => <option key={a.agent_id} value={a.agent_id}>{a.agent_id}</option>)}
            </datalist>

            <input
              id="msgBetaSubject"
              type="text"
              className="msgb-composer-input"
              placeholder={`Subject for ${target.label} (optional)`}
              aria-label="Message subject"
              value={draft.subject}
              onChange={(ev) => updateDraft({ subject: ev.target.value })}
            />
            <textarea
              ref={composerBodyRef}
              id="msgBetaBody"
              className="msgb-composer-textarea"
              rows={2}
              placeholder={`Write message to ${target.label}… (Ctrl/Cmd+Enter to send)`}
              aria-label="Message body"
              value={draft.body}
              onChange={(ev) => updateDraft({ body: ev.target.value })}
              onKeyDown={onComposerKey}
            />
            <div className="msgb-composer-foot">
              <span
                id="msgBetaComposeStatus"
                className={`msgb-compose-status${composerStatus.tone === 'neutral' ? '' : ` tone-${composerStatus.tone}`}`}
                role="status"
                aria-live="polite"
              >
                {composerStatus.text}
              </span>
              <button id="msgBetaSendBtn" type="submit" className="btn btn-primary btn-sm" aria-disabled={composerSending || undefined}>
                Send
              </button>
            </div>
          </form>
        </section>

        {/* Right Side-by-Side Thread Panel */}
        {activeThreadId && (
          <ThreadPanel
            key={activeCacheKey}
            thread={activeThread}
            threadId={activeThreadId}
            loading={threadFetchBusy}
            error={threadFetchError}
            truncated={Boolean(threadTruncatedById.get(activeCacheKey))}
            pinned={canonicalPinnedKeys.has(repoThreadKey(activeThreadId, activeThread ? (activeThread.root.repo || '') : effectiveThreadRepo, resolveRepo))}
            agentMap={agentMap}
            agents={agents}
            resolveRepo={resolveRepo}
            onClose={() => openThread('', '')}
            onTogglePin={() => togglePin(activeThreadId, activeThread ? pinnedMetaOf(activeThread) : undefined)}
            onCopyId={(id) => void copyId(id)}
            onAck={ack}
            onReplySent={() => {
              refreshActiveThread();
              return everything();
            }}
            onRetry={() => {
              refreshActiveThread();
              void everything();
            }}
          />
        )}
      </div>
    </section>
  );
}

const page = definePage<FeedData>({
  id: 'messages_beta',
  title: 'Messages Beta',
  searchPlaceholder: 'Search latest 200 loaded messages by sender, subject, body, repo, or task…',
  Page: MessagesBetaPage,
  keyOf,
  load,
  searches: () => true,
});

const again = () => void page.refresh(currentFrame);
const everything = async () => {
  await Promise.allSettled([page.refresh(currentFrame), currentFrame.ui.refreshOverview()]);
};

export default {
  ...page,
  mount(frame: Frame) {
    filters = DEFAULT_FILTERS;
    lastLink = { to: '', thread: '', agent: '' };
    pendingOpenThread = null;
    pendingDmAgent = null;
    followParams(frame);
    page.mount(frame);
  },
  refresh(frame: Frame, signal?: AbortSignal) {
    followParams(frame);
    return page.refresh(frame, signal);
  },
  onSearch(frame: Frame) {
    currentFrame = frame;
    page.onSearch(frame);
  },
  onOverview(frame: Frame) {
    currentFrame = frame;
    page.onOverview(frame);
  },
};
