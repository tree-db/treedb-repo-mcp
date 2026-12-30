// Messages: msgboard-inspired 3-pane human + agent message board view.
// Completely independent of ?view=messages (never imports messages.css or messages.tsx).
import './messages.css';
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
  type MessageFilters,
  type BoardAgent,
  type BoardMessage,
  type BoardThread,
  buildMessagesPath,
  buildChannels,
  buildRepoResolver,
  canonicalRepoNames,
  COMPACT_BODY_PREVIEW_MAX,
  composerTargetFor,
  type DensityMode,
  describeSearchScope,
  displayRepoForChannel,
  draftKeyFor,
  parseChannelDraftKey,
  filterThreads,
  groupThreads,
  isBroadcastMessage,
  isSpecialChannel,
  isUnfilteredMessageScope,
  loadDensity,
  loadPinnedMap,
  mergeMessagesById,
  mountedRepoKeys,
  overviewReposSignature,
  parseChannelSelection,
  parseMessagesPage,
  pinCanonicalKey,
  pinnedMetaOf,
  type PinnedThreadMeta,
  presenceDotClass,
  presenceLabel,
  presenceOf,
  repoAliasSignatureFor,
  repoChannelId,
  repoOfPin,
  repoThreadKey,
  replyRecipientFor,
  saveDensity,
  savePinnedMap,
  senderKind,
  senderMonogram,
  sortAgentsByPresence,
  threadKeyOf,
} from '../rules/message-rules';
import { renderRich } from '../rules/rich-text';
import { copyToClipboard, fmtLocalTime, relTime } from '../shared/format';
import { definePage, type Frame, type Loaded, type Loading, type PageProps, useFrame, withoutSearch } from '../shared/page';
import { EmptyState, ErrorBar, ErrorState, RefLink, Skeleton } from '../shared/parts';

interface OlderPagesState {
  path: string;
  messages: BoardMessage[];
  total: number;
  hasExplicitTotal: boolean;
  hasMore: boolean;
  nextOffset: number;
  nextBeforeCreatedAt: number;
  nextBeforeId: string;
}

interface LoadMoreState {
  path: string;
  controller: AbortController;
}

interface FeedData {
  path: string;
  feedGen: number;
  messages: BoardMessage[] | null;
  total: number;
  hasExplicitTotal: boolean;
  hasMore: boolean;
  nextOffset: number;
  nextBeforeCreatedAt: number;
  nextBeforeId: string;
  unfiltered: boolean;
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
  confirmedOwner?: string;
  draftId?: number;
  rev?: number;
}

const EMPTY_DRAFT: DraftState = {
  subject: '',
  body: '',
  priority: 'normal',
  toOverride: '',
  from: 'owner',
  taskRef: '',
};

const DEFAULT_FILTERS: MessageFilters = {
  channel: '#all',
  dmAgent: '',
  sender: '',
  priority: 'all',
  includeExpired: false,
};

let filters: MessageFilters = { ...DEFAULT_FILTERS };
let currentFrame: Frame;
let lastLink = { to: '', thread: '', agent: '' };
let lastRepoScope = '';
let pendingOpenThread: string | null = null;
let olderPages: OlderPagesState | null = null;
let loadMoreState: LoadMoreState | null = null;
let nextFeedGen = 1;
let forceRecountNext = false;
let knownRepoCache: { scopeRepo: string; repos: string[] } = { scopeRepo: '', repos: [] };

function recordKnownRepos(scopeRepo: string, msgs: readonly BoardMessage[], replaceList: boolean) {
  const seen = new Set<string>(
    !replaceList && knownRepoCache.scopeRepo === scopeRepo ? knownRepoCache.repos : [],
  );
  for (const m of msgs) {
    const r = String(m?.repo || '').trim();
    if (r) seen.add(r);
  }
  knownRepoCache = { scopeRepo, repos: [...seen] };
}

function followParams(frame: Frame) {
  currentFrame = frame;
  const nextRepo = (frame.state.repo || '').trim();
  if (nextRepo !== lastRepoScope) {
    lastRepoScope = nextRepo;
    if (!isSpecialChannel(filters.channel || '#all')) {
      filters = { ...filters, channel: nextRepo ? repoChannelId(nextRepo) : '#all', repoName: nextRepo };
    }
  }
  const { to = '', thread_id: thread = '', agent = '', agent_id = '' } = frame.state.params || {};
  const next = { to: to.trim(), thread: thread.trim(), agent: (agent || agent_id).trim() };
  if (next.thread !== lastLink.thread) {
    pendingOpenThread = next.thread;
  }
  if (next.agent !== lastLink.agent || next.to !== lastLink.to) {
    const dm = next.agent || (next.to && next.to !== '*' ? next.to : '');
    filters = { ...filters, dmAgent: dm };
  }
  lastLink = next;
}

const keyOf = (frame: Frame): string => buildMessagesPath(frame, filters);

function still(loaded: Loaded<FeedData> | null, frame: Frame): FeedData {
  const path = keyOf(frame);
  const sameBase = loaded !== null && withoutSearch(loaded.key) === withoutSearch(path);
  return {
    path: sameBase ? loaded.data.path : '',
    feedGen: sameBase ? loaded.data.feedGen : 0,
    messages: sameBase ? loaded.data.messages : null,
    total: sameBase ? loaded.data.total : 0,
    hasExplicitTotal: sameBase ? loaded.data.hasExplicitTotal : false,
    hasMore: sameBase ? loaded.data.hasMore : false,
    nextOffset: sameBase ? loaded.data.nextOffset : 0,
    nextBeforeCreatedAt: sameBase ? loaded.data.nextBeforeCreatedAt : 0,
    nextBeforeId: sameBase ? loaded.data.nextBeforeId : '',
    unfiltered: sameBase ? loaded.data.unfiltered : false,
    agents: loaded?.frame.state.repo === frame.state.repo ? loaded.data.agents : [],
    error: loaded !== null && loaded.key === path ? loaded.data.error : '',
  };
}

async function load(frame: Frame, loading: Loading<FeedData>): Promise<FeedData> {
  const { signal } = loading;
  const snapshotFilters: MessageFilters = { ...filters };
  const path = buildMessagesPath(frame, snapshotFilters, 0);
  const unfiltered = isUnfilteredMessageScope(frame.state.search, snapshotFilters);
  const scopeRepo = (frame.state.repo || '').trim();
  if (olderPages && olderPages.path !== path) {
    olderPages = null;
  }
  if (loadMoreState && loadMoreState.path !== path) {
    loadMoreState.controller.abort();
    loadMoreState = null;
  }
  const prevShown = still(loading.shown, frame);
  const needTotal = !unfiltered && (forceRecountNext || prevShown.path !== path || prevShown.messages === null);
  forceRecountNext = false;
  const reqPath = buildMessagesPath(frame, snapshotFilters, { includeTotal: needTotal });
  let usedNoTotalFallback = false;
  try {
    const { results } = await frame.api.batch(
      [
        { id: 'messages', path: reqPath },
        { id: 'agents', path: buildAgentsPath(frame) },
      ],
      { signal },
    );
    if (signal?.aborted) {
      return { ...still(loading.shown, frame), error: '' };
    }
    const [found, people] = [results.messages, results.agents];
    const read = isSubOK(found);
    const liveAtResult = still(loading.shown, frame);
    const nextAgents = isSubOK(people) ? people.body?.agents || [] : liveAtResult.agents;
    let pageBody = found?.body;
    if (!read) {
      const canFallback = needTotal && Number(found?.status || 0) >= 500 && !signal?.aborted;
      if (canFallback) {
        try {
          const fallbackPath = buildMessagesPath(frame, snapshotFilters, { includeTotal: false });
          const fallbackBody = await frame.api.get(fallbackPath, { signal });
          if (signal?.aborted) {
            return { ...still(loading.shown, frame), error: '' };
          }
          pageBody = fallbackBody;
          usedNoTotalFallback = true;
        } catch (fallbackErr) {
          const liveOnFail = still(loading.shown, frame);
          return {
            ...liveOnFail,
            agents: nextAgents,
            error: (fallbackErr as Error)?.message || found?.body?.error || `HTTP ${found?.status || 503}`,
          };
        }
      } else {
        return {
          ...liveAtResult,
          agents: nextAgents,
          error: found?.body?.error || `HTTP ${found?.status || 503}`,
        };
      }
    }
    const page0 = parseMessagesPage(pageBody, 0);
    let messages = page0.messages;
    // Mark totals exact ONLY when the current response supplies one; never carry forward
    // a cached count or use a stale count to suppress server-reported has_more.
    let hasExplicitTotal = !usedNoTotalFallback && page0.hasExplicitTotal;
    let total = hasExplicitTotal ? Math.max(page0.total, messages.length) : messages.length;
    let hasMore = page0.hasMore;
    let nextOffset = page0.nextOffset;
    let nextBeforeCreatedAt = page0.nextBeforeCreatedAt;
    let nextBeforeId = page0.nextBeforeId;

    const retained = olderPages && olderPages.path === path ? olderPages : null;
    if (retained && retained.messages.length > 0 && page0.hasMore && page0.messages.length > 0) {
      const winLower = String(frame.state.window || '').trim().toLowerCase();
      const hasMovingCutoff = !snapshotFilters.includeExpired || (winLower !== '' && winLower !== 'all');
      if (hasMovingCutoff) {
        // Re-fetch retained older pages up to the oldest displayed row's sort boundary
        // (created_at DESC, id DESC) with O(N) Set dedupe, leaving older rows for Load older.
        // We intentionally complete boundary revalidation rather than truncating retained rows
        // (Codex P2); head-first out-of-band refresh budgeting is tracked in #1097.
        const pageSize = Math.max(page0.limit || 200, 1);
        const targetLen = retained.messages.length;
        const maxPages = Math.max(Math.ceil((targetLen - page0.messages.length) / pageSize), 1) + 4;
        const lastRetained = retained.messages[retained.messages.length - 1];
        const boundaryAt = Number(lastRetained.created_at || 0);
        const boundaryId = String(lastRetained.id || '');
        const hasBoundary = boundaryAt > 0 && boundaryId !== '';
        const isStrictlyOlder = (m: BoardMessage): boolean => {
          if (!hasBoundary) return false;
          const at = Number(m.created_at || 0);
          const id = String(m.id || '');
          return at < boundaryAt || (at === boundaryAt && id < boundaryId);
        };
        const isAtOrOlder = (at: number, id: string): boolean => {
          if (!hasBoundary || at <= 0 || !id) return false;
          return at < boundaryAt || (at === boundaryAt && id <= boundaryId);
        };
        const seenIds = new Set<string>();
        const acc: BoardMessage[] = [];
        let crossedBoundary = false;
        const pushCapped = (rows: readonly BoardMessage[]) => {
          for (const m of rows) {
            if (!m || !m.id || seenIds.has(m.id)) continue;
            if (isStrictlyOlder(m)) {
              crossedBoundary = true;
              continue;
            }
            seenIds.add(m.id);
            acc.push(m);
          }
        };
        pushCapped(page0.messages);
        if (crossedBoundary && acc.length === 0) {
          // Every row in the fresh first page sorts strictly older than the retained boundary
          // (e.g., newer rows expired/deleted). Discard the obsolete boundary and keep page 0.
          olderPages = null;
        } else {
          let curHasMore: boolean = page0.hasMore || crossedBoundary;
          let curOffset = crossedBoundary ? acc.length : page0.nextOffset;
          let curBeforeAt = page0.nextBeforeCreatedAt;
          let curBeforeId = page0.nextBeforeId;
          if (crossedBoundary) {
            const lastKept = acc[acc.length - 1];
            curBeforeAt = Number(lastKept.created_at || 0);
            curBeforeId = String(lastKept.id || '');
          }
          const isDone = (): boolean => {
            if (crossedBoundary || !curHasMore) return true;
            if (hasBoundary) return isAtOrOlder(curBeforeAt, curBeforeId);
            return acc.length >= targetLen;
          };
          for (let i = 0; i < maxPages && !isDone(); i += 1) {
            if (signal?.aborted || olderPages !== retained) {
              return { ...still(loading.shown, frame), error: '' };
            }
            const useCursor = curBeforeAt > 0 && curBeforeId !== '';
            const contPath = buildMessagesPath(
              frame,
              snapshotFilters,
              useCursor
                ? { beforeCreatedAt: curBeforeAt, beforeId: curBeforeId, includeTotal: false }
                : { offset: curOffset, includeTotal: false },
            );
            try {
              const contBody = await frame.api.get(contPath, { signal });
              if (signal?.aborted || olderPages !== retained) {
                return { ...still(loading.shown, frame), error: '' };
              }
              const contPage = parseMessagesPage(contBody, curOffset);
              const prevLen = acc.length;
              pushCapped(contPage.messages);
              if (crossedBoundary) {
                curHasMore = true;
                curOffset = acc.length;
                const lastKept = acc.length > 0 ? acc[acc.length - 1] : null;
                curBeforeAt = lastKept ? Number(lastKept.created_at || 0) : 0;
                curBeforeId = lastKept ? String(lastKept.id || '') : '';
                break;
              }
              curOffset = useCursor ? curOffset + contPage.messages.length : contPage.nextOffset;
              curBeforeAt = contPage.nextBeforeCreatedAt;
              curBeforeId = contPage.nextBeforeId;
              curHasMore = contPage.hasMore && contPage.messages.length > 0;
              if (contPage.messages.length === 0 || (acc.length === prevLen && !curHasMore)) break;
            } catch (contErr) {
              if (signal?.aborted || olderPages !== retained) {
                return { ...still(loading.shown, frame), error: '' };
              }
              // Preserve the displayed paginated feed and continuation boundary; report the error.
              return {
                ...still(loading.shown, frame),
                agents: nextAgents,
                error: (contErr as Error)?.message || 'Unable to refresh older messages',
              };
            }
          }
          if (signal?.aborted || olderPages !== retained) {
            return { ...still(loading.shown, frame), error: '' };
          }
          if (!isDone()) {
            // Request budget exhausted before reaching the retained boundary or server end:
            // preserve the displayed history and its cursor instead of committing a partial refresh.
            return {
              ...still(loading.shown, frame),
              agents: nextAgents,
              error: 'Unable to refresh all loaded older messages; keeping previous view.',
            };
          }
          messages = acc;
          hasMore = curHasMore;
          nextOffset = curOffset;
          nextBeforeCreatedAt = curBeforeAt;
          nextBeforeId = curBeforeId;
          total = hasExplicitTotal ? Math.max(total, messages.length) : messages.length;
          olderPages = { path, messages, total, hasExplicitTotal, hasMore, nextOffset, nextBeforeCreatedAt, nextBeforeId };
        }
      } else {
        const page0Ids = new Set(page0.messages.map((m) => m.id));
        const isContiguous = retained.messages.some((m) => page0Ids.has(m.id));
        if (isContiguous) {
          messages = mergeMessagesById(page0.messages, retained.messages);
          const hasLoadedOlder = messages.length > page0.messages.length;
          if (hasLoadedOlder) {
            nextOffset = retained.nextOffset;
            nextBeforeCreatedAt = retained.nextBeforeCreatedAt;
            nextBeforeId = retained.nextBeforeId;
            hasMore = retained.hasMore;
          }
          total = hasExplicitTotal ? Math.max(total, messages.length) : messages.length;
          olderPages = { path, messages, total, hasExplicitTotal, hasMore, nextOffset, nextBeforeCreatedAt, nextBeforeId };
        } else {
          olderPages = null;
        }
      }
    } else if (retained) {
      olderPages = null;
    }

    const liveBeforeCommit = still(loading.shown, frame);
    const sameBoundary = liveBeforeCommit.path === path
      && liveBeforeCommit.feedGen > 0
      && liveBeforeCommit.nextOffset === nextOffset
      && liveBeforeCommit.nextBeforeCreatedAt === nextBeforeCreatedAt
      && liveBeforeCommit.nextBeforeId === nextBeforeId
      && liveBeforeCommit.hasMore === hasMore;
    // Preserve in-flight Load older and feedGen across quiet unchanged background polls;
    // invalidate only when the refreshed page actually changes the continuation boundary.
    if (!sameBoundary && loadMoreState) {
      loadMoreState.controller.abort();
      loadMoreState = null;
    }
    const feedGen = sameBoundary ? liveBeforeCommit.feedGen : nextFeedGen++;

    if (unfiltered) {
      recordKnownRepos(scopeRepo, messages, true);
    } else if (messages.length > 0) {
      recordKnownRepos(scopeRepo, messages, false);
    }
    return {
      path,
      feedGen,
      messages,
      total,
      hasExplicitTotal,
      hasMore,
      nextOffset,
      nextBeforeCreatedAt,
      nextBeforeId,
      unfiltered,
      agents: nextAgents,
      error: '',
    };
  } catch (err) {
    return { ...still(loading.shown, frame), error: (err as Error)?.message || 'Unable to load messages' };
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

interface ReplyDraftEntry {
  id: number;
  rev: number;
  body: string;
  priority: string;
  toOverride: string | null;
  autoTo: string | null;
  hadOverview?: boolean;
  confirmedOwner?: string;
}

interface ThreadPanelProps {
  thread: BoardThread | null;
  ambiguousThreads?: BoardThread[];
  partialUnscopedHistory?: boolean;
  confirmOrphanedPin?: boolean;
  repoChoices?: string[];
  conflictingDraft?: { key: string; label: string; body: string } | null;
  onRestoreConflictingDraft?: (key: string) => void;
  threadId: string;
  draftStorageKey?: string;
  resolvedScope?: ThreadRepoScope;
  loading: boolean;
  error: string;
  truncated: boolean;
  pinned: boolean;
  canPin?: boolean;
  canReply?: boolean;
  initialReplyDraft?: ReplyDraftEntry;
  clearedReplyDraft?: { key: string; draftId: number; draftRev: number; body: string; seq: number } | null;
  pendingReplyKeys?: ReadonlySet<string>;
  onReplySendStart?: (key: string) => void;
  onReplySendEnd?: (key: string) => void;
  onReplyDraftChange?: (draft: { body: string; priority: string; toOverride: string | null; autoTo: string | null }) => { id: number; rev: number };
  onReplyDraftClear?: (submittedDraftId: number, submittedDraftRev: number, submittedBody: string) => void;
  agentMap: Map<string, BoardAgent>;
  agents: BoardAgent[];
  resolveRepo?: (raw: string) => string;
  onSelectThreadScope?: (scope: ThreadRepoScope) => void;
  onClose: () => void;
  onTogglePin: () => void;
  onCopyId: (id: string) => void;
  onAck: (m: BoardMessage) => Promise<void>;
  onReplySent: () => Promise<void>;
  onRetry: () => void;
}

function ThreadPanel({
  thread,
  ambiguousThreads = [],
  partialUnscopedHistory = false,
  confirmOrphanedPin = false,
  repoChoices = [],
  conflictingDraft = null,
  onRestoreConflictingDraft,
  threadId,
  draftStorageKey = '',
  resolvedScope,
  loading,
  error,
  truncated,
  pinned,
  canPin = true,
  canReply = true,
  initialReplyDraft,
  clearedReplyDraft = null,
  pendingReplyKeys,
  onReplySendStart,
  onReplySendEnd,
  onReplyDraftChange,
  onReplyDraftClear,
  agentMap,
  agents,
  resolveRepo = (r) => r.trim().toLowerCase(),
  onSelectThreadScope,
  onClose,
  onTogglePin,
  onCopyId,
  onAck,
  onReplySent,
  onRetry,
}: ThreadPanelProps) {
  const { api, ui } = useFrame();
  const [replyBody, setReplyBody] = useState(() => initialReplyDraft?.body ?? '');
  const [replyToOverride, setReplyToOverride] = useState<string | null>(() => initialReplyDraft?.toOverride ?? null);
  const [autoReplyTo, setAutoReplyTo] = useState<string | null>(() => initialReplyDraft?.autoTo ?? null);
  const [replyPriority, setReplyPriority] = useState(() => initialReplyDraft?.priority ?? 'normal');
  const [replyStatus, setReplyStatus] = useState<{ text: string; tone: string }>({ text: '', tone: 'neutral' });
  const [sending, setSending] = useState(false);
  const busy = useRef(false);
  const here = useRef(true);
  const activeThreadIdRef = useRef(threadId);
  const replyDraftIdRef = useRef<number>(initialReplyDraft?.id ?? 0);
  const replyDraftRevRef = useRef<number>(initialReplyDraft?.rev ?? 0);
  const replyBodyRef = useRef(initialReplyDraft?.body ?? '');
  const replyPriorityRef = useRef(initialReplyDraft?.priority ?? 'normal');
  const replyToOverrideRef = useRef<string | null>(initialReplyDraft?.toOverride ?? null);
  const autoReplyToRef = useRef<string | null>(initialReplyDraft?.autoTo ?? null);
  const lastAppliedClearSeqRef = useRef(clearedReplyDraft?.seq ?? 0);
  const replyInputRef = useRef<HTMLTextAreaElement>(null);

  const syncReplyDraft = (body: string, priority: string, toOverride: string | null, autoTo: string | null) => {
    replyBodyRef.current = body;
    replyPriorityRef.current = priority;
    replyToOverrideRef.current = toOverride;
    autoReplyToRef.current = autoTo;
    const next = onReplyDraftChange?.({ body, priority, toOverride, autoTo });
    if (next) {
      replyDraftIdRef.current = next.id;
      replyDraftRevRef.current = next.rev;
    }
  };

  useEffect(() => () => { here.current = false; }, []);

  useEffect(() => {
    if (!clearedReplyDraft || clearedReplyDraft.seq <= lastAppliedClearSeqRef.current) return;
    lastAppliedClearSeqRef.current = clearedReplyDraft.seq;
    if (clearedReplyDraft.key !== draftStorageKey) return;
    if (clearedReplyDraft.draftId > 0 && replyDraftIdRef.current > 0 && clearedReplyDraft.draftId !== replyDraftIdRef.current) return;
    if (clearedReplyDraft.draftRev !== replyDraftRevRef.current) return;
    if (replyBodyRef.current === clearedReplyDraft.body) {
      replyBodyRef.current = '';
      autoReplyToRef.current = null;
      setReplyBody('');
      setAutoReplyTo(null);
    }
  }, [clearedReplyDraft, draftStorageKey]);

  useEffect(() => {
    if (activeThreadIdRef.current === threadId) return;
    activeThreadIdRef.current = threadId;
    syncReplyDraft('', 'normal', null, null);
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
    const submittedDraftId = replyDraftIdRef.current;
    const submittedDraftRev = replyDraftRevRef.current;
    const pendingKey = submittedDraftId > 0 ? `${submittedDraftId}:${submittedDraftRev}` : '';
    if (pendingKey && pendingReplyKeys?.has(pendingKey)) return;
    const submittedBody = replyBody;
    const text = submittedBody.trim();
    if (!text) {
      setReplyStatus({ text: 'Reply body is required.', tone: 'danger' });
      replyInputRef.current?.focus();
      return;
    }
    const target = replyTo.trim() || defaultReplyTo;
    busy.current = true;
    if (pendingKey) onReplySendStart?.(pendingKey);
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
      let replyRepo: string;
      if (resolvedScope?.kind === 'empty') {
        replyRepo = '';
      } else if (resolvedScope?.kind === 'repo') {
        // Always send the confirmed canonical repository name rather than a historical
        // alias on the loaded root/reply so an alias reassignment before overview refresh
        // cannot reroute the reply to a different repository.
        replyRepo = resolvedScope.repo;
      } else {
        replyRepo = hasRoot ? String(thread.root.repo || '').trim() : (replyRepoKeys.length === 1 ? (replyRepoSet.get(replyRepoKeys[0]) || '') : '');
        if (!hasRoot && replyRepoKeys.length > 1) {
          setReplyStatus({ text: 'Reply repository is ambiguous because the root message is not loaded.', tone: 'danger' });
          return;
        }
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
      // Clear the submitted body in the parent draft store by its stable draft ID + revision
      // (never via current alias lookup) even if this ThreadPanel unmounted while
      // the POST was in flight, preserving any newer edit (including recipient/priority)
      // or independent owner draft.
      onReplyDraftClear?.(submittedDraftId, submittedDraftRev, submittedBody);
      if (here.current && activeThreadIdRef.current === submittedThreadId) {
        if (replyDraftRevRef.current === submittedDraftRev && replyBodyRef.current === submittedBody) {
          replyBodyRef.current = '';
          autoReplyToRef.current = null;
          setAutoReplyTo(null);
          setReplyBody('');
        }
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
      if (pendingKey) onReplySendEnd?.(pendingKey);
      if (here.current) setSending(false);
    }
  };

  const onKeyDown = (ev: KeyboardEvent<HTMLTextAreaElement>) => {
    if ((ev.metaKey || ev.ctrlKey) && ev.key === 'Enter') {
      ev.preventDefault();
      void submitReply();
    }
  };

  return (
    <aside id="msgThread" className="msgb-thread" aria-label="Thread detail">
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
              disabled={!canPin}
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
        {(() => {
          const showRepoPicker = !loading && !thread && (
            ambiguousThreads.length > 1
            || (ambiguousThreads.length === 1 && (partialUnscopedHistory || confirmOrphanedPin))
          );
          return (
            <>
              {loading && !thread && <Skeleton rows={3} />}
              {error && !thread && !showRepoPicker && <ErrorState message={error} retry={onRetry} />}
              {error && !thread && showRepoPicker && (
                <div className="msgb-notice" role="alert">
                  <span>Discovery stopped early ({error}). Retry or choose from repositories already found:</span>{' '}
                  <button type="button" className="btn btn-ghost btn-sm" onClick={onRetry}>Retry</button>
                </div>
              )}
              {showRepoPicker && (() => {
                const seenCandidateRepos = new Set(ambiguousThreads.map((cand) => cand.repo || ''));
                const extraRepos = partialUnscopedHistory
                  ? Array.from(new Set(repoChoices.filter((repo) => repo && !seenCandidateRepos.has(repo))))
                  : [];
                const showFleetFallback = partialUnscopedHistory && !seenCandidateRepos.has('');
                return (
                  <div className="msgb-notice" data-ambiguous-repos="" role="status">
                    <p>
                      {confirmOrphanedPin
                        ? `The original repository for saved thread ${threadId} is no longer mounted. Confirm a repository to rebind and open it:`
                        : ambiguousThreads.length > 1
                          ? `Multiple repositories match thread ${threadId}. Choose a repository to view and reply:`
                          : `History for thread ${threadId} is incomplete or spans multiple pages; confirm a repository scope before replying:`}
                    </p>
                    <div className="msgb-actions-row">
                      {partialUnscopedHistory && !error && (
                        <button type="button" className="btn btn-ghost btn-sm" onClick={onRetry}>Retry</button>
                      )}
                      {ambiguousThreads.map((cand) => {
                        const label = cand.repo || 'No repository (fleet)';
                        const scope: ThreadRepoScope = cand.repo ? { kind: 'repo', repo: cand.repo } : { kind: 'empty' };
                        return (
                          <button
                            key={`${threadKeyOf(cand.repo)}\0${threadKeyOf(cand.id)}`}
                            type="button"
                            className="btn btn-sm btn-ghost"
                            data-choose-repo={cand.repo || '__empty__'}
                            onClick={() => onSelectThreadScope?.(scope)}
                          >
                            {label}
                          </button>
                        );
                      })}
                      {extraRepos.map((repo) => (
                        <button
                          key={repo}
                          type="button"
                          className="btn btn-sm btn-ghost"
                          data-choose-repo={repo}
                          onClick={() => onSelectThreadScope?.({ kind: 'repo', repo })}
                        >
                          {repo}
                        </button>
                      ))}
                      {showFleetFallback && (
                        <button
                          type="button"
                          className="btn btn-sm btn-ghost"
                          data-choose-repo="__empty__"
                          onClick={() => onSelectThreadScope?.({ kind: 'empty' })}
                        >
                          No repository (fleet)
                        </button>
                      )}
                    </div>
                  </div>
                );
              })()}
              {!loading && !error && !thread && ambiguousThreads.length === 0 && partialUnscopedHistory && (
                <div className="msgb-notice" data-discovery-incomplete="" role="status">
                  <p>
                    Discovery reached the scan limit before finding matching messages for thread {threadId}. Retry or choose a repository to open directly:
                  </p>
                  <div className="msgb-actions-row">
                    <button type="button" className="btn btn-ghost btn-sm" onClick={onRetry}>Retry</button>
                    {repoChoices.map((repo) => (
                      <button
                        key={repo}
                        type="button"
                        className="btn btn-sm btn-ghost"
                        data-choose-repo={repo}
                        onClick={() => onSelectThreadScope?.({ kind: 'repo', repo })}
                      >
                        {repo}
                      </button>
                    ))}
                    <button
                      type="button"
                      className="btn btn-sm btn-ghost"
                      data-choose-repo="__empty__"
                      onClick={() => onSelectThreadScope?.({ kind: 'empty' })}
                    >
                      No repository (fleet)
                    </button>
                  </div>
                </div>
              )}
              {!loading && !error && !thread && ambiguousThreads.length === 0 && !partialUnscopedHistory && (
                <EmptyState title="Thread not found in this repository scope">
                  No matching messages were returned for this thread ID. It may have expired, been deleted, or belong to another repository.
                </EmptyState>
              )}
            </>
          );
        })()}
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

      {thread && !canReply && (
        <div className="msgb-notice" data-scope-pending="" role="status">
          Verifying fleet-wide thread history before enabling replies…
        </div>
      )}

      {thread && canReply && (
        <form id="msgThreadReplyForm" className="msgb-thread-reply-box" onSubmit={(ev) => void submitReply(ev)}>
          {conflictingDraft && (
            <div className="msgb-notice" data-conflicting-draft="" role="status">
              <span>Another unsent draft exists from alias <code>{conflictingDraft.label}</code>: &ldquo;{conflictingDraft.body.slice(0, 48)}&rdquo;</span>{' '}
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={sending}
                onClick={() => {
                  if (busy.current) return;
                  onRestoreConflictingDraft?.(conflictingDraft.key);
                }}
              >
                Load alias draft
              </button>
            </div>
          )}
          <div className="msgb-thread-reply-meta">
            <input
              id="msgReplyTo"
              className="msgb-thread-reply-to"
              type="text"
              list="msgAgentDatalist"
              aria-label="Reply recipient"
              placeholder="Recipient (* or agent_id)"
              value={replyTo}
              onChange={(ev) => {
                const nextTo = ev.target.value;
                syncReplyDraft(replyBodyRef.current, replyPriorityRef.current, nextTo, autoReplyToRef.current);
                setReplyToOverride(nextTo);
              }}
            />
            <select
              id="msgReplyPriority"
              aria-label="Reply priority"
              value={replyPriority}
              onChange={(ev) => {
                const nextPriority = ev.target.value;
                syncReplyDraft(replyBodyRef.current, nextPriority, replyToOverrideRef.current, autoReplyToRef.current);
                setReplyPriority(nextPriority);
              }}
            >
              <option value="normal">Normal</option>
              <option value="high">High</option>
              <option value="urgent">Urgent</option>
            </select>
          </div>
          <datalist id="msgAgentDatalist">
            <option value="*">Broadcast (*)</option>
            {agents.map((a) => <option key={a.agent_id} value={a.agent_id}>{a.agent_id}</option>)}
          </datalist>
          <textarea
            ref={replyInputRef}
            id="msgReplyBody"
            className="msgb-composer-textarea"
            rows={2}
            placeholder="Reply to thread… (Ctrl/Cmd+Enter to send)"
            value={replyBody}
            onChange={(ev) => {
              const next = ev.target.value;
              let nextAutoTo = autoReplyToRef.current;
              if (!next) {
                nextAutoTo = null;
                setAutoReplyTo(null);
              } else if (!replyBodyRef.current && replyToOverrideRef.current === null && nextAutoTo === null && defaultReplyTo) {
                nextAutoTo = defaultReplyTo;
                setAutoReplyTo(defaultReplyTo);
              }
              syncReplyDraft(next, replyPriorityRef.current, replyToOverrideRef.current, nextAutoTo);
              setReplyBody(next);
            }}
            onKeyDown={onKeyDown}
          />
          <div className="msgb-composer-foot">
            <span className={`msgb-compose-status${replyStatus.tone === 'neutral' ? '' : ` tone-${replyStatus.tone}`}`} role="status" aria-live="polite">
              {replyStatus.text}
            </span>
            <button id="msgReplySendBtn" type="submit" className="btn btn-primary btn-sm" aria-disabled={sending || undefined}>
              Reply
            </button>
          </div>
        </form>
      )}
    </aside>
  );
}

type ThreadRepoScope =
  | { kind: 'unspecified' }
  | { kind: 'ambiguous' }
  | { kind: 'empty' }
  | { kind: 'repo'; repo: string };

function MessagesPage({ loaded, failure, replace }: PageProps<FeedData>) {
  const frame = useFrame();
  const { api, ui, state } = frame;
  const currentPath = keyOf(frame);
  const {
    path: feedPath,
    messages,
    total,
    hasExplicitTotal,
    hasMore,
    agents: rawAgents,
    error,
  } = still(loaded, frame);
  const isCurrentFeed = Boolean(loaded && feedPath === currentPath && messages !== null);

  const activeChannel = filters.channel || '#all';
  const dmAgent = filters.dmAgent || '';
  const senderFilter = filters.sender || '';
  const routeSearch = state.search || '';
  const activeSearch = routeSearch.trim();
  const [searchInput, setSearchInput] = useState(routeSearch);
  const [loadingMore, setLoadingMore] = useState(false);
  const [loadMoreError, setLoadMoreError] = useState('');
  const [, setFilterRev] = useState(0);
  const loadedRef = useRef<Loaded<FeedData> | null>(loaded);
  loadedRef.current = loaded;
  const activeLoadMoreCtrlRef = useRef<AbortController | null>(null);
  const loadMoreBusyRef = useRef(false);

  const setActiveChannelSilent = (next: string | ((cur: string) => string), repoName?: string) => {
    const resolved = typeof next === 'function' ? next(filters.channel || '#all') : next;
    const nextRepoName = repoName !== undefined ? repoName : (isSpecialChannel(resolved) ? '' : (filters.repoName || ''));
    if (resolved !== (filters.channel || '#all') || nextRepoName !== (filters.repoName || '')) {
      filters = { ...filters, channel: resolved, repoName: nextRepoName };
      setFilterRev((n) => n + 1);
    }
  };
  useEffect(() => {
    setSearchInput(routeSearch);
  }, [routeSearch]);
  useEffect(() => {
    setLoadMoreError('');
    setLoadingMore(false);
    loadMoreBusyRef.current = false;
    activeLoadMoreCtrlRef.current?.abort();
    activeLoadMoreCtrlRef.current = null;
  }, [currentPath]);
  useEffect(() => {
    if (!hasMore) setLoadMoreError('');
  }, [hasMore]);
  useEffect(() => () => {
    activeLoadMoreCtrlRef.current?.abort();
    activeLoadMoreCtrlRef.current = null;
  }, []);
  const [activeThreadId, setActiveThreadId] = useState(() => pendingOpenThread ?? '');
  const [activeThreadScope, setActiveThreadScope] = useState<ThreadRepoScope>({ kind: 'unspecified' });
  const [lockedUnscoped, setLockedUnscoped] = useState<{ threadKey: string; rawRepo: string; canonicalRepoKey: string; hadOverview: boolean; overviewKey: string } | null>(null);
  const [resolvingLegacyPinKey, setResolvingLegacyPinKey] = useState('');
  const [confirmedOrphanedOwner, setConfirmedOrphanedOwner] = useState('');
  const [density, setDensity] = useState<DensityMode>(() => loadDensity());
  const [pinnedMap, setPinnedMap] = useState<Map<string, PinnedThreadMeta>>(() => loadPinnedMap());
  const [fetchedThreadMsgs, setFetchedThreadMsgs] = useState<Map<string, BoardMessage[]>>(() => new Map());
  const [threadTruncatedById, setThreadTruncatedById] = useState<Map<string, boolean>>(() => new Map());
  const [discoveryPage0Truncated, setDiscoveryPage0Truncated] = useState<Map<string, boolean>>(() => new Map());
  const [discoveryCompletedToken, setDiscoveryCompletedToken] = useState<Map<string, string>>(() => new Map());
  const [threadOpenGen, setThreadOpenGen] = useState(0);
  const [threadFetchRev, setThreadFetchRev] = useState(0);
  const [threadFetchBusy, setThreadFetchBusy] = useState(false);
  const [threadFetchError, setThreadFetchError] = useState('');
  const openThread = (id: string, scope: ThreadRepoScope = { kind: 'unspecified' }, legacyPinKey = '', confirmedOwner = '') => {
    seededLockedCacheRef.current = '';
    setThreadOpenGen((g) => g + 1);
    setActiveThreadId(id);
    setActiveThreadScope(id ? scope : { kind: 'unspecified' });
    setLockedUnscoped(null);
    setResolvingLegacyPinKey(id ? legacyPinKey : '');
    setConfirmedOrphanedOwner(id ? confirmedOwner : '');
  };
  const [draftsByKey, setDraftsByKey] = useState<Record<string, DraftState>>({});
  const [composerExpanded, setComposerExpanded] = useState(false);
  const [composerStatusByKey, setComposerStatusByKey] = useState<Map<string, { text: string; tone: string; owner?: string }>>(() => new Map());
  const [composerSending, setComposerSending] = useState(false);

  const composerBusy = useRef(false);
  const here = useRef(true);
  const prevRepoRef = useRef((state.repo || '').trim());
  const activeThreadScopeRef = useRef(activeThreadScope);
  activeThreadScopeRef.current = activeThreadScope;
  const draftsByKeyRef = useRef<Record<string, DraftState>>(draftsByKey);
  draftsByKeyRef.current = draftsByKey;
  const composerBodyRef = useRef<HTMLTextAreaElement>(null);
  const seededLockedCacheRef = useRef('');
  const discoveryCompletedTokenRef = useRef<Map<string, string>>(new Map());
  const threadReplyDraftsRef = useRef<Map<string, ReplyDraftEntry>>(new Map());
  const hydratedOverviewRef = useRef(false);
  const composerHydratedRef = useRef(false);
  const composerDraftKeyMapRef = useRef<Map<string, string>>(new Map());
  const nextComposerDraftIdRef = useRef(1);
  const nextComposerDraftRevRef = useRef(1);
  const pendingReplyKeysRef = useRef<Set<string>>(new Set());
  const [draftConflictRev, setDraftConflictRev] = useState(0);
  const nextReplyDraftIdRef = useRef(1);
  const nextReplyDraftRevRef = useRef(1);
  const [clearedReplyDraft, setClearedReplyDraft] = useState<{ key: string; draftId: number; draftRev: number; body: string; seq: number } | null>(null);
  const clearedReplyDraftSeqRef = useRef(0);
  const draftOwnerRef = useRef<{ baseKey: string; resolvedKey: string; hadOverview: boolean; epoch: number }>({ baseKey: '', resolvedKey: '', hadOverview: false, epoch: 0 });

  useEffect(() => () => { here.current = false; }, []);

  // Reconcile the active channel when the shell repository scope changes.
  // Only invalidate discovery state when the active thread is in `unspecified` scope
  // (the sole scope that depends on state.repo); explicit `ambiguous`, `repo`, and
  // `empty` scopes remain fleet-wide / fixed and keep their completed discovery intact.
  useEffect(() => {
    const nextRepo = (state.repo || '').trim();
    if (prevRepoRef.current === nextRepo) return;
    prevRepoRef.current = nextRepo;
    if (activeThreadScopeRef.current.kind === 'unspecified') {
      seededLockedCacheRef.current = '';
      discoveryCompletedTokenRef.current = new Map();
      setDiscoveryCompletedToken((prev) => (prev.size ? new Map() : prev));
      setLockedUnscoped(null);
    }
    const curChan = filters.channel || '#all';
    if (!isSpecialChannel(curChan)) {
      setActiveChannelSilent(nextRepo ? repoChannelId(nextRepo) : '#all', nextRepo);
    }
  }, [state.repo]);

  // Capture pending deep-link navigation during render (before effects clear it) so
  // the thread fetch effect never fires a throwaway request for an outgoing thread ID.
  const hasPendingDeepLink = pendingOpenThread !== null;

  // Follow deep-link params when refreshed, distinguishing "no change" (null) from explicit clear ('').
  useEffect(() => {
    if (pendingOpenThread !== null) {
      seededLockedCacheRef.current = '';
      setThreadOpenGen((g) => g + 1);
      setActiveThreadId(pendingOpenThread);
      setActiveThreadScope({ kind: 'unspecified' });
      setLockedUnscoped(null);
      setResolvingLegacyPinKey('');
      pendingOpenThread = null;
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
  const hasOverview = Array.isArray((state.overview as any)?.repos_list);
  const overviewSig = useMemo(() => overviewReposSignature(state.overview), [state.overview]);
  const overviewKey = `${hasOverview ? '1' : '0'}:${overviewSig}`;
  const overviewRef = useRef(state.overview);
  overviewRef.current = state.overview;
  const resolveRepo = useMemo(() => buildRepoResolver(overviewRef.current), [overviewKey]);
  const resolveRepoRef = useRef(resolveRepo);
  resolveRepoRef.current = resolveRepo;
  const mountedRepos = useMemo(() => mountedRepoKeys(overviewRef.current), [overviewKey]);
  const canonicalRepos = useMemo(() => canonicalRepoNames(overviewRef.current), [overviewKey]);
  // On the very first overview hydration (false -> true), migrate ALL stored
  // pre-overview alias-keyed reply drafts (including inactive/closed threads) to
  // their resolved canonical repository keys. On key collisions, preserve BOTH
  // entries instead of discarding either draft. Subsequent overview changes never
  // migrate entries because hydratedOverviewRef.current is already true and every
  // entry records hadOverview:true.
  const hydratedCollisionKeys = new Set<string>();
  if (!hydratedOverviewRef.current && hasOverview) {
    hydratedOverviewRef.current = true;
    const migrated = new Map<string, ReplyDraftEntry>();
    const toMigrate: Array<{ fromKey: string; toKey: string; entry: ReplyDraftEntry }> = [];
    for (const [k, entry] of threadReplyDraftsRef.current.entries()) {
      if (!entry.hadOverview && k.startsWith('scope:')) {
        const sep = k.indexOf('\0');
        if (sep > 'scope:'.length) {
          const rawRepoKey = k.slice('scope:'.length, sep);
          const tidKey = k.slice(sep + 1);
          const resolvedKey = threadKeyOf(resolveRepo(rawRepoKey));
          if (resolvedKey && resolvedKey !== rawRepoKey) {
            toMigrate.push({ fromKey: k, toKey: `scope:${resolvedKey}\0${tidKey}`, entry: { ...entry, hadOverview: true, confirmedOwner: resolvedKey } });
            continue;
          }
          migrated.set(k, { ...entry, hadOverview: true, confirmedOwner: resolvedKey || rawRepoKey });
          continue;
        }
      }
      migrated.set(k, entry.hadOverview ? entry : { ...entry, hadOverview: true });
    }
    for (const item of toMigrate) {
      if (!migrated.has(item.toKey)) {
        migrated.set(item.toKey, item.entry);
      } else {
        // Collision: quarantine the alias draft under its confirmed owner so a
        // repository mounted later under that alias name cannot load or overwrite it.
        const owner = item.entry.confirmedOwner || '';
        migrated.set(`collision:${owner}#${item.entry.id}\0${item.fromKey}`, item.entry);
        hydratedCollisionKeys.add(item.fromKey);
      }
    }
    threadReplyDraftsRef.current = migrated;
  }
  const isOrphanedConfirmedPin = (item: PinnedThreadMeta): boolean => Boolean(
    item.repoConfirmed
    && typeof item.repo === 'string'
    && item.repo.trim() !== ''
    && hasOverview
    && !canonicalRepos.has(threadKeyOf(item.repo)),
  );
  const resolvingPinItem = resolvingLegacyPinKey ? pinnedMap.get(resolvingLegacyPinKey) : undefined;
  const openOrphanedPinEntry = useMemo(() => {
    if (!hasOverview || activeThreadScope.kind !== 'repo' || !activeThreadId) return null;
    const wantRepoKey = threadKeyOf(activeThreadScope.repo);
    const wantTidKey = threadKeyOf(activeThreadId);
    // Only bypass reconfirmation when the user explicitly confirmed THIS exact
    // canonical repository and it is still mounted as a canonical owner.
    if (confirmedOrphanedOwner && confirmedOrphanedOwner === wantRepoKey && canonicalRepos.has(confirmedOrphanedOwner)) {
      return null;
    }
    for (const [k, item] of pinnedMap.entries()) {
      if (isOrphanedConfirmedPin(item) && threadKeyOf(item.repo || '') === wantRepoKey && threadKeyOf(item.id) === wantTidKey) {
        return { key: k, item };
      }
    }
    return null;
  }, [hasOverview, confirmedOrphanedOwner, activeThreadScope, activeThreadId, pinnedMap, canonicalRepos]);
  const isResolvingOrphanedPin = Boolean((resolvingPinItem && isOrphanedConfirmedPin(resolvingPinItem)) || openOrphanedPinEntry);
  const extraChannelRepos = useMemo(() => {
    const out: string[] = [];
    if (knownRepoCache.scopeRepo === (state.repo || '').trim()) {
      out.push(...knownRepoCache.repos);
    }
    const sel = parseChannelSelection(activeChannel);
    if (sel.kind === 'repo') {
      out.push(sel.repo);
    }
    return out;
  }, [state.repo, activeChannel, messages]);
  const channels = useMemo(
    () => buildChannels(allMessages, state.repo || '', resolveRepo, extraChannelRepos),
    [allMessages, state.repo, resolveRepo, extraChannelRepos],
  );
  const availableRepoChoices = useMemo(() => {
    const out = new Map<string, string>();
    for (const c of channels) {
      if (c.kind === 'repo' && c.repo) out.set(threadKeyOf(c.repo), c.repo);
    }
    const reposList = (overviewRef.current as any)?.repos_list;
    if (Array.isArray(reposList)) {
      for (const r of reposList) {
        const canon = String(r?.name || r?.github_repo || '').trim();
        if (canon && !out.has(threadKeyOf(canon))) out.set(threadKeyOf(canon), canon);
      }
    }
    return [...out.values()].sort((a, b) => a.localeCompare(b));
  }, [channels, overviewKey]);
  const allThreads = useMemo(() => groupThreads(allMessages, resolveRepo), [allMessages, resolveRepo]);

  // Reconcile the selected alias channel and its new-message composer draft once
  // when overview first loads, preserving both drafts on collision.
  useEffect(() => {
    if (composerHydratedRef.current || !hasOverview) return;
    composerHydratedRef.current = true;
    const parsed = parseChannelSelection(activeChannel);
    if (parsed.kind === 'repo') {
      const canon = displayRepoForChannel(parsed.repo, resolveRepo);
      if (canon && threadKeyOf(canon) !== threadKeyOf(parsed.repo)) {
        const prevPath = buildMessagesPath(frame, filters);
        const nextChan = repoChannelId(canon);
        setActiveChannelSilent(nextChan, canon);
        const nextPath = buildMessagesPath(frame, { ...filters, channel: nextChan, repoName: canon });
        if (nextPath !== prevPath) {
          queueMicrotask(() => {
            if (here.current) again();
          });
        }
      }
    }
    setDraftsByKey((prev) => {
      const keys = Object.keys(prev);
      if (keys.length === 0) return prev;
      let changed = false;
      const next: Record<string, DraftState> = { ...prev };
      for (const k of keys) {
        const placeDraft = (targetKey: string, owner: string) => {
          const cur = next[k];
          if (!cur) return;
          if (targetKey === k) {
            if (owner && cur.confirmedOwner !== owner) {
              next[k] = { ...cur, confirmedOwner: owner };
              changed = true;
            }
            return;
          }
          const stamped: DraftState = { ...cur, confirmedOwner: owner };
          if (!next[targetKey]) {
            next[targetKey] = stamped;
            delete next[k];
            composerDraftKeyMapRef.current.set(k, targetKey);
            changed = true;
          } else {
            // Quarantine colliding alias draft under its confirmed owner so a later
            // alias reassignment cannot load or overwrite it, and redirect any
            // in-flight pre-overview submission so completion clears it cleanly.
            const collisionKey = `collision:${owner}#${stamped.draftId || 0}\0${k}`;
            next[collisionKey] = stamped;
            delete next[k];
            composerDraftKeyMapRef.current.set(k, collisionKey);
            changed = true;
          }
        };

        const parts = parseChannelDraftKey(k);
        if (parts) {
          const { rawChan, rawScope } = parts;
          const sel = parseChannelSelection(rawChan);
          if (sel.kind === 'repo') {
            const canon = displayRepoForChannel(sel.repo, resolveRepo);
            const owner = threadKeyOf(canon);
            const nextScope = rawScope
              ? (threadKeyOf(rawScope) === threadKeyOf(sel.repo) ? canon : displayRepoForChannel(rawScope, resolveRepo))
              : '';
            const targetKey = canon && owner !== threadKeyOf(sel.repo)
              ? draftKeyFor(repoChannelId(canon), '', nextScope)
              : k;
            placeDraft(targetKey, owner);
          } else if (rawScope) {
            // Repository-scoped #all / #broadcasts composer draft.
            const nextScope = displayRepoForChannel(rawScope, resolveRepo);
            const owner = threadKeyOf(nextScope);
            const targetKey = draftKeyFor(rawChan, '', nextScope);
            placeDraft(targetKey, owner);
          }
          continue;
        }
        if (k.startsWith('dm:')) {
          const sep = k.indexOf('\0');
          if (sep > 'dm:'.length) {
            const dmTarget = k.slice('dm:'.length, sep);
            const rawScope = k.slice(sep + 1);
            if (rawScope) {
              const nextScope = displayRepoForChannel(rawScope, resolveRepo);
              const owner = threadKeyOf(nextScope);
              const targetKey = draftKeyFor('', dmTarget, nextScope);
              placeDraft(targetKey, owner);
            }
          }
        }
      }
      return changed ? next : prev;
    });
  }, [hasOverview, activeChannel, resolveRepo]);

  // Index live feed threads by canonical repo + thread ID (empty repo uses "\0<id>").
  const threadsByRepoAndKey = useMemo(() => {
    const map = new Map<string, BoardThread>();
    for (const t of allThreads) {
      map.set(`${threadKeyOf(resolveRepo(t.root.repo || ''))}\0${threadKeyOf(t.id)}`, t);
    }
    return map;
  }, [allThreads, resolveRepo]);

  const resolvedStateRepo = displayRepoForChannel(state.repo || '', resolveRepo);
  const effectiveThreadScope: ThreadRepoScope = useMemo(() => {
    if (openOrphanedPinEntry) return { kind: 'ambiguous' };
    if (activeThreadScope.kind === 'ambiguous') return { kind: 'ambiguous' };
    if (activeThreadScope.kind === 'empty') return { kind: 'empty' };
    if (activeThreadScope.kind === 'repo') {
      const clean = displayRepoForChannel(activeThreadScope.repo, resolveRepo);
      return clean ? { kind: 'repo', repo: clean } : { kind: 'empty' };
    }
    return resolvedStateRepo ? { kind: 'repo', repo: resolvedStateRepo } : { kind: 'unspecified' };
  }, [openOrphanedPinEntry, activeThreadScope, resolvedStateRepo, resolveRepo]);

  const activeThreadKey = threadKeyOf(activeThreadId);
  const isDiscoveryScope = effectiveThreadScope.kind === 'unspecified' || effectiveThreadScope.kind === 'ambiguous';
  const rawActiveLock = isDiscoveryScope && lockedUnscoped?.threadKey === activeThreadKey
    ? lockedUnscoped
    : null;
  const discoveryCacheKey = `any:\0${activeThreadKey}`;
  const discoveryTruncated = Boolean(threadTruncatedById.get(discoveryCacheKey));
  const discoveryToken = `${threadOpenGen}\0${threadFetchRev}`;

  // When the effective overview alias map changes while an automatic unscoped lock is
  // active, immediately revalidate both the retained raw-repo discovery samples AND the
  // canonical repository owner established by discovery. If an alias moves to a different
  // repository owner, invalidate both the lock and its cached discovery result so replies
  // cannot be enabled for the new owner until fresh discovery completes.
  const { activeLock, lockNeedsClear, lockNeedsDiscoveryReset, lockNeedsOverviewRefresh } = useMemo<{
    activeLock: { threadKey: string; rawRepo: string; canonicalRepoKey: string; hadOverview: boolean; overviewKey: string } | null;
    lockNeedsClear: boolean;
    lockNeedsDiscoveryReset: boolean;
    lockNeedsOverviewRefresh: boolean;
  }>(() => {
    if (!rawActiveLock) {
      return { activeLock: null, lockNeedsClear: false, lockNeedsDiscoveryReset: false, lockNeedsOverviewRefresh: false };
    }
    if (rawActiveLock.overviewKey === overviewKey) {
      return { activeLock: rawActiveLock, lockNeedsClear: false, lockNeedsDiscoveryReset: false, lockNeedsOverviewRefresh: false };
    }
    const hasDisc = discoveryCompletedToken.get(discoveryCacheKey) === discoveryToken;
    if (!hasDisc || discoveryTruncated) {
      return { activeLock: null, lockNeedsClear: true, lockNeedsDiscoveryReset: false, lockNeedsOverviewRefresh: false };
    }
    const discMsgs = fetchedThreadMsgs.get(discoveryCacheKey) || [];
    const revalCandidates = groupThreads(discMsgs, resolveRepo)
      .filter((t) => threadKeyOf(t.id) === activeThreadKey);
    if (revalCandidates.length !== 1) {
      // Retained raw discovery samples already split into multiple repositories (or zero):
      // drop the automatic lock immediately while preserving the completed discovery
      // snapshot so the repository picker renders all retained candidates right away.
      return { activeLock: null, lockNeedsClear: true, lockNeedsDiscoveryReset: false, lockNeedsOverviewRefresh: false };
    }
    const chosenRawRepo = String(revalCandidates[0].root.repo || '').trim();
    const nextCanonicalKey = threadKeyOf(resolveRepo(chosenRawRepo));
    const prevOwnerKey = rawActiveLock.canonicalRepoKey;
    // Once an overview has established a canonical repository owner (hadOverview === true),
    // require exact canonical owner identity continuity — do NOT treat a different canonical
    // owner claiming the former owner's name as an alias as the same repository. Only initial
    // overview hydration (!hadOverview -> hasOverview) may upgrade an unresolved alias name.
    const ownerMatchesNew = prevOwnerKey === nextCanonicalKey
      || (!rawActiveLock.hadOverview && hasOverview && prevOwnerKey !== '' && nextCanonicalKey !== '' && threadKeyOf(resolveRepo(prevOwnerKey)) === nextCanonicalKey);
    if (!ownerMatchesNew) {
      return { activeLock: null, lockNeedsClear: true, lockNeedsDiscoveryReset: true, lockNeedsOverviewRefresh: false };
    }
    return {
      activeLock: { ...rawActiveLock, rawRepo: chosenRawRepo, canonicalRepoKey: nextCanonicalKey, hadOverview: hasOverview, overviewKey },
      lockNeedsClear: false,
      lockNeedsDiscoveryReset: false,
      lockNeedsOverviewRefresh: true,
    };
  }, [rawActiveLock, hasOverview, overviewKey, discoveryCompletedToken, discoveryCacheKey, discoveryToken, discoveryTruncated, fetchedThreadMsgs, resolveRepo, activeThreadKey]);

  useEffect(() => {
    if (lockNeedsDiscoveryReset) {
      seededLockedCacheRef.current = '';
      discoveryCompletedTokenRef.current.delete(discoveryCacheKey);
      setDiscoveryCompletedToken((prev) => {
        if (!prev.has(discoveryCacheKey)) return prev;
        const next = new Map(prev);
        next.delete(discoveryCacheKey);
        return next;
      });
      setFetchedThreadMsgs((prev) => {
        if (!prev.has(discoveryCacheKey)) return prev;
        const next = new Map(prev);
        next.delete(discoveryCacheKey);
        return next;
      });
      setLockedUnscoped(null);
      setThreadFetchRev((n) => n + 1);
    } else if (lockNeedsClear) {
      seededLockedCacheRef.current = '';
      setLockedUnscoped(null);
    } else if (lockNeedsOverviewRefresh && activeLock) {
      seededLockedCacheRef.current = '';
      setLockedUnscoped(activeLock);
    }
  }, [lockNeedsDiscoveryReset, lockNeedsClear, lockNeedsOverviewRefresh, activeLock, discoveryCacheKey]);

  // Once an unscoped/ambiguous thread locks onto a repository (including empty repo ''),
  // subsequent history requests and their cache key use that locked repository scope so
  // other repositories sharing the thread ID cannot crowd out replies.
  const fetchThreadScope: ThreadRepoScope = useMemo(() => {
    if (effectiveThreadScope.kind === 'repo' || effectiveThreadScope.kind === 'empty') {
      return effectiveThreadScope;
    }
    if (activeLock) {
      const clean = displayRepoForChannel(activeLock.rawRepo, resolveRepo);
      return clean ? { kind: 'repo', repo: clean } : { kind: 'empty' };
    }
    return effectiveThreadScope;
  }, [effectiveThreadScope, activeLock, resolveRepo]);

  const fetchScopeKind = fetchThreadScope.kind;
  const fetchScopeRepo = fetchThreadScope.kind === 'repo' ? fetchThreadScope.repo : '';
  const effectiveThreadRepo = fetchScopeRepo;
  const repoScopeKey = fetchScopeKind === 'repo' ? threadKeyOf(resolveRepo(fetchScopeRepo)) : '';
  const scopedAliasSig = useMemo(
    () => (fetchScopeKind === 'repo' ? repoAliasSignatureFor(overviewRef.current, fetchScopeRepo) : ''),
    [fetchScopeKind, fetchScopeRepo, overviewKey],
  );
  const activeCacheKey = fetchScopeKind === 'repo'
    ? `repo:${repoScopeKey}:${scopedAliasSig}\0${activeThreadKey}`
    : fetchScopeKind === 'empty'
      ? `empty:\0${activeThreadKey}`
      : discoveryCacheKey;

  const mergeThreadMessages = (
    fromFeed: BoardThread | undefined,
    extra: BoardMessage[] | undefined,
    key: string,
    filterRepoKey?: string,
  ): BoardThread | null => {
    const filterMsg = (m: BoardMessage) => (
      filterRepoKey === undefined || threadKeyOf(resolveRepo(m.repo || '')) === filterRepoKey
    );
    const extraClean = (extra || []).filter(filterMsg);
    const feedClean = fromFeed ? fromFeed.all.filter(filterMsg) : [];
    if (feedClean.length && extraClean.length) {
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
      for (const m of extraClean) put(m);
      for (const m of feedClean) put(m);
      return groupThreads([...merged.values()], resolveRepo).find((t) => threadKeyOf(t.id) === key) || null;
    }
    if (extraClean.length) {
      return groupThreads(extraClean, resolveRepo).find((t) => threadKeyOf(t.id) === key) || null;
    }
    return fromFeed && feedClean.length ? fromFeed : null;
  };

  // Resolve active thread strictly within its exact repository scope.
  // - For unscoped deep links (`kind === 'unspecified'`) and ambiguous legacy pins
  //   (`kind === 'ambiguous'`), NEVER lock from feed rows alone — use a single feed
  //   match for read-only preview while waiting for complete fleet-wide discovery.
  // - Once complete non-truncated fleet-wide discovery proves a single repository
  //   (including empty ''), persist that selection in `lockedUnscoped` so subsequent
  //   feed refreshes and history fetches stay strictly scoped while preserving drafts.
  // - If multiple repositories match OR discovery history is truncated (`has_more: true`
  //   or missing `has_more` with 200 rows), require explicit repository selection first.
  const activeCacheTruncated = Boolean(threadTruncatedById.get(activeCacheKey));

  const { activeThread, ambiguousUnscopedThreads, partialUnscopedHistory, pendingUnscopedLock } = useMemo<{
    activeThread: BoardThread | null;
    ambiguousUnscopedThreads: BoardThread[];
    partialUnscopedHistory: boolean;
    pendingUnscopedLock: { threadKey: string; rawRepo: string; canonicalRepoKey: string; hadOverview: boolean; overviewKey: string } | null;
  }>(() => {
    if (!activeThreadKey) {
      return { activeThread: null, ambiguousUnscopedThreads: [], partialUnscopedHistory: discoveryTruncated, pendingUnscopedLock: null };
    }
    const fetched = fetchedThreadMsgs.get(activeCacheKey);
    if (effectiveThreadScope.kind === 'repo') {
      const fromFeed = threadsByRepoAndKey.get(`${repoScopeKey}\0${activeThreadKey}`);
      return {
        activeThread: mergeThreadMessages(fromFeed, fetched, activeThreadKey, repoScopeKey),
        ambiguousUnscopedThreads: [],
        partialUnscopedHistory: false,
        pendingUnscopedLock: null,
      };
    }
    if (effectiveThreadScope.kind === 'empty') {
      const fromFeed = threadsByRepoAndKey.get(`\0${activeThreadKey}`);
      return {
        activeThread: mergeThreadMessages(fromFeed, fetched, activeThreadKey, ''),
        ambiguousUnscopedThreads: [],
        partialUnscopedHistory: false,
        pendingUnscopedLock: null,
      };
    }
    if (activeLock) {
      const lockedRepoKey = threadKeyOf(resolveRepo(activeLock.rawRepo));
      const fromFeed = threadsByRepoAndKey.get(`${lockedRepoKey}\0${activeThreadKey}`);
      const scopedOrDiscovery = fetched ?? fetchedThreadMsgs.get(discoveryCacheKey);
      return {
        activeThread: mergeThreadMessages(fromFeed, scopedOrDiscovery, activeThreadKey, lockedRepoKey),
        ambiguousUnscopedThreads: [],
        partialUnscopedHistory: false,
        pendingUnscopedLock: null,
      };
    }
    const feedMatches = effectiveThreadScope.kind === 'unspecified'
      ? allThreads.filter((t) => threadKeyOf(t.id) === activeThreadKey)
      : [];
    const hasDiscovery = !lockNeedsDiscoveryReset && discoveryCompletedToken.get(discoveryCacheKey) === discoveryToken;
    if (hasDiscovery) {
      const discoveryMsgs = fetchedThreadMsgs.get(discoveryCacheKey) || [];
      const discoveryRepoKeys = new Set<string>();
      const mergedById = new Map<string, BoardMessage>();
      for (const m of discoveryMsgs) {
        if (m && m.id) {
          mergedById.set(m.id, m);
          discoveryRepoKeys.add(threadKeyOf(resolveRepo(m.repo || '')));
        }
      }
      for (const t of feedMatches) {
        for (const m of t.all) {
          if (m && m.id && !mergedById.has(m.id)) mergedById.set(m.id, m);
        }
      }
      const candidates = groupThreads([...mergedById.values()], resolveRepo)
        .filter((t) => threadKeyOf(t.id) === activeThreadKey);
      if (candidates.length > 1 || (candidates.length === 1 && (discoveryTruncated || isResolvingOrphanedPin))) {
        return {
          activeThread: null,
          ambiguousUnscopedThreads: candidates,
          partialUnscopedHistory: discoveryTruncated,
          pendingUnscopedLock: null,
        };
      }
      if (candidates.length === 1) {
        const chosen = candidates[0];
        const rawRepo = String(chosen.root.repo || '').trim();
        const canonicalRepoKey = threadKeyOf(resolveRepo(rawRepo));
        // Require the completed discovery response itself to confirm at least one row
        // for the sole repository before auto-locking; stale feed-only matches stay
        // unconfirmed and require explicit repository selection.
        if (!discoveryRepoKeys.has(canonicalRepoKey)) {
          return {
            activeThread: null,
            ambiguousUnscopedThreads: candidates,
            partialUnscopedHistory: true,
            pendingUnscopedLock: null,
          };
        }
        return {
          activeThread: chosen,
          ambiguousUnscopedThreads: [],
          partialUnscopedHistory: false,
          pendingUnscopedLock: { threadKey: activeThreadKey, rawRepo, canonicalRepoKey, hadOverview: hasOverview, overviewKey },
        };
      }
      return { activeThread: null, ambiguousUnscopedThreads: [], partialUnscopedHistory: discoveryTruncated, pendingUnscopedLock: null };
    }
    // Discovery still in flight (or failed): show feed rows for preview / immediate
    // multi-repo disambiguation only — never auto-lock before fleet-wide history returns.
    if (feedMatches.length > 1) {
      return {
        activeThread: null,
        ambiguousUnscopedThreads: feedMatches,
        partialUnscopedHistory: false,
        pendingUnscopedLock: null,
      };
    }
    if (feedMatches.length === 1) {
      return {
        activeThread: feedMatches[0],
        ambiguousUnscopedThreads: [],
        partialUnscopedHistory: false,
        pendingUnscopedLock: null,
      };
    }
    return { activeThread: null, ambiguousUnscopedThreads: [], partialUnscopedHistory: false, pendingUnscopedLock: null };
  }, [activeThreadKey, activeCacheKey, discoveryCacheKey, discoveryToken, discoveryCompletedToken, discoveryTruncated, activeLock, lockNeedsDiscoveryReset, effectiveThreadScope, repoScopeKey, allThreads, threadsByRepoAndKey, fetchedThreadMsgs, resolveRepo, hasOverview, overviewKey, isResolvingOrphanedPin]);

  useEffect(() => {
    if (!pendingUnscopedLock) return;
    const cleanRepo = displayRepoForChannel(pendingUnscopedLock.rawRepo, resolveRepo);
    const nextCacheKey = cleanRepo
      ? `repo:${threadKeyOf(resolveRepo(cleanRepo))}:${repoAliasSignatureFor(overviewRef.current, cleanRepo)}\0${pendingUnscopedLock.threadKey}`
      : `empty:\0${pendingUnscopedLock.threadKey}`;
    const discKey = `any:\0${pendingUnscopedLock.threadKey}`;
    const discMsgs = fetchedThreadMsgs.get(discKey);
    if (discMsgs && discoveryCompletedToken.get(discKey) === discoveryToken) {
      seededLockedCacheRef.current = `${nextCacheKey}\0${discoveryToken}`;
      setFetchedThreadMsgs((prev) => {
        if (prev.get(nextCacheKey) === discMsgs) return prev;
        const next = new Map(prev);
        next.set(nextCacheKey, discMsgs);
        return next;
      });
      setThreadTruncatedById((prev) => {
        const next = new Map(prev);
        next.set(nextCacheKey, Boolean(discoveryPage0Truncated.get(discKey)));
        return next;
      });
    }
    setLockedUnscoped((prev) => (
      prev && prev.threadKey === pendingUnscopedLock.threadKey
        ? prev
        : pendingUnscopedLock
    ));
  }, [pendingUnscopedLock, resolveRepo, fetchedThreadMsgs, discoveryPage0Truncated, discoveryCompletedToken, discoveryToken]);

  // Separate ThreadPanel's draft identity from activeCacheKey so initial overview alias
  // resolution (e.g. legacy/a -> org/a) and locking onto a discovered repo do not remount
  // the panel and discard local reply drafts, while moving an alias to a DIFFERENT
  // repository owner immediately remounts and isolates drafts.
  const lockedDraftRawRepo = activeLock ? activeLock.rawRepo : pendingUnscopedLock?.rawRepo;
  const basePanelDraftKey = effectiveThreadScope.kind === 'empty'
    ? `empty:\0${activeThreadKey}`
    : activeThreadScope.kind === 'repo'
      ? `raw:${threadKeyOf(activeThreadScope.repo)}\0${activeThreadKey}`
      : activeThreadScope.kind === 'ambiguous'
        ? (lockedDraftRawRepo !== undefined
          ? `ambig_locked:${threadKeyOf(lockedDraftRawRepo)}\0${activeThreadKey}`
          : `ambig:\0${activeThreadKey}`)
        : state.repo
          ? `state:${threadKeyOf(state.repo)}\0${activeThreadKey}`
          : lockedDraftRawRepo !== undefined
            ? `locked:${threadKeyOf(lockedDraftRawRepo)}\0${activeThreadKey}`
            : `any:\0${activeThreadKey}`;
  const resolvedThreadScope: ThreadRepoScope = useMemo(() => {
    if (fetchThreadScope.kind === 'repo' || fetchThreadScope.kind === 'empty') {
      return fetchThreadScope;
    }
    if (pendingUnscopedLock) {
      const clean = displayRepoForChannel(pendingUnscopedLock.rawRepo, resolveRepo);
      return clean ? { kind: 'repo', repo: clean } : { kind: 'empty' };
    }
    return fetchThreadScope;
  }, [fetchThreadScope, pendingUnscopedLock, resolveRepo]);
  const resolvedScopeRepo = resolvedThreadScope.kind === 'repo' ? resolvedThreadScope.repo : '';
  const canPinActiveThread = resolvedThreadScope.kind === 'repo' || resolvedThreadScope.kind === 'empty';
  const currentResolvedDraftOwner = resolvedThreadScope.kind === 'repo'
    ? threadKeyOf(resolvedThreadScope.repo)
    : resolvedThreadScope.kind === 'empty'
      ? '__empty__'
      : '';
  const prevDraftOwner = draftOwnerRef.current;
  if (prevDraftOwner.baseKey !== basePanelDraftKey) {
    prevDraftOwner.baseKey = basePanelDraftKey;
    prevDraftOwner.resolvedKey = currentResolvedDraftOwner;
    prevDraftOwner.hadOverview = hasOverview;
  } else if (currentResolvedDraftOwner && prevDraftOwner.resolvedKey && prevDraftOwner.resolvedKey !== currentResolvedDraftOwner) {
    // Only migrate a draft without remounting on initial overview hydration
    // (!prevDraftOwner.hadOverview -> hasOverview) where an unresolved raw alias
    // resolves to its canonical repository. After an overview has already established
    // a canonical owner, any change to a different canonical repository name fails
    // closed (remounting the panel and isolating drafts even if the new owner claims
    // the previous owner's canonical name as an alias).
    const initialAliasHydration = !prevDraftOwner.hadOverview
      && hasOverview
      && prevDraftOwner.resolvedKey !== '__empty__'
      && currentResolvedDraftOwner !== '__empty__'
      && threadKeyOf(resolveRepo(prevDraftOwner.resolvedKey)) === currentResolvedDraftOwner;
    if (initialAliasHydration) {
      const fromDraftKey = `scope:${prevDraftOwner.resolvedKey}\0${activeThreadKey}`;
      const toDraftKey = `scope:${currentResolvedDraftOwner}\0${activeThreadKey}`;
      const existing = threadReplyDraftsRef.current.get(fromDraftKey);
      if (existing) {
        if (!threadReplyDraftsRef.current.has(toDraftKey)) {
          threadReplyDraftsRef.current.set(toDraftKey, { ...existing, hadOverview: true, confirmedOwner: currentResolvedDraftOwner });
          threadReplyDraftsRef.current.delete(fromDraftKey);
        } else {
          // Collision: quarantine the alias draft under its confirmed owner so a
          // repository mounted later under that alias name cannot load or overwrite it.
          threadReplyDraftsRef.current.set(
            `collision:${currentResolvedDraftOwner}#${existing.id}\0${fromDraftKey}`,
            { ...existing, hadOverview: true, confirmedOwner: currentResolvedDraftOwner },
          );
          threadReplyDraftsRef.current.delete(fromDraftKey);
          prevDraftOwner.epoch += 1;
        }
      } else if (hydratedCollisionKeys.has(fromDraftKey)) {
        // Global initial hydration already quarantined this colliding alias draft;
        // still advance the panel epoch so the mounted alias panel remounts to the
        // canonical draft instead of overwriting it with stale local text.
        prevDraftOwner.epoch += 1;
      }
    } else {
      prevDraftOwner.epoch += 1;
    }
    prevDraftOwner.resolvedKey = currentResolvedDraftOwner;
    prevDraftOwner.hadOverview = hasOverview;
  } else if (currentResolvedDraftOwner && !prevDraftOwner.resolvedKey) {
    prevDraftOwner.resolvedKey = currentResolvedDraftOwner;
    prevDraftOwner.hadOverview = hasOverview;
  } else if (hasOverview && !prevDraftOwner.hadOverview) {
    prevDraftOwner.hadOverview = true;
  }
  const panelDraftKey = `${basePanelDraftKey}\0e${prevDraftOwner.epoch}`;
  const replyDraftStorageKey = resolvedThreadScope.kind === 'empty'
    ? `empty:\0${activeThreadKey}`
    : resolvedThreadScope.kind === 'repo'
      ? `scope:${threadKeyOf(resolvedThreadScope.repo)}\0${activeThreadKey}`
      : `any:\0${activeThreadKey}`;
  const conflictingDraft = (() => {
    if (!hasOverview || resolvedThreadScope.kind !== 'repo' || !activeThreadKey) return null;
    const canonKey = threadKeyOf(resolvedThreadScope.repo);
    for (const [k, entry] of threadReplyDraftsRef.current.entries()) {
      if (k === replyDraftStorageKey) continue;
      let innerKey = k;
      if (k.startsWith('collision:')) {
        const colSep = k.indexOf('\0');
        if (colSep <= 'collision:'.length) continue;
        innerKey = k.slice(colSep + 1);
      }
      if (!innerKey.startsWith('scope:')) continue;
      const sep = innerKey.indexOf('\0');
      if (sep <= 'scope:'.length) continue;
      const rawRepoKey = innerKey.slice('scope:'.length, sep);
      const tidKey = innerKey.slice(sep + 1);
      if (tidKey !== activeThreadKey) continue;
      // Only offer drafts verified to belong to the active canonical owner; never
      // infer ownership from the current alias map (prevents cross-repo leak after
      // unmount + alias takeover).
      if (entry.confirmedOwner === canonKey) {
        return { key: k, label: rawRepoKey, body: entry.body };
      }
    }
    return null;
  })();
  void draftConflictRev;

  const clearSubmittedReplyDraft = (submittedDraftId: number, submittedDraftRev: number, submittedBody: string) => {
    if (submittedDraftId <= 0) return;
    for (const [key, cur] of threadReplyDraftsRef.current.entries()) {
      if (cur.id !== submittedDraftId) continue;
      if (cur.rev !== submittedDraftRev || cur.body !== submittedBody) return;
      if (cur.priority !== 'normal' || cur.toOverride !== null) {
        threadReplyDraftsRef.current.set(key, { ...cur, body: '', autoTo: null });
      } else {
        threadReplyDraftsRef.current.delete(key);
      }
      if (here.current) {
        clearedReplyDraftSeqRef.current += 1;
        setClearedReplyDraft({ key, draftId: submittedDraftId, draftRev: submittedDraftRev, body: submittedBody, seq: clearedReplyDraftSeqRef.current });
      }
      return;
    }
  };

  const isAmbiguousLegacyPin = (pinKey: string, item: PinnedThreadMeta): boolean => {
    if (pinKey.startsWith('legacy_id:\0') || typeof item.repo === 'string') return false;
    const rawChan = String(item.channel || '').trim();
    if (!isSpecialChannel(rawChan)) return false;
    if (!hasOverview) return true;
    const resolvedChan = String(resolveRepo(rawChan) || '').trim();
    // Treat reserved legacy channels ('#all'/'#broadcasts') as ambiguous whenever
    // overview claims that name via a mounted repository OR an alias/lookup_key.
    return mountedRepos.has(rawChan.toLowerCase())
      || resolvedChan.toLowerCase() !== rawChan.toLowerCase();
  };

  const refreshActiveThread = () => setThreadFetchRev((n) => n + 1);
  // Keep saved-thread metadata fresh (and persisted) using canonical repo+thread keys:
  // - Explicit repo pins (including repo === '') only ever match their exact repository identity.
  // - Ambiguous legacy '#all'/'#broadcasts' pins stay under distinct legacy keys until resolved
  //   (both before overview loads and whenever overview mounts a repo literally named '#all'/'#broadcasts').
  // - Cross-repository ID-only fallback is reserved strictly for legacy string-only pins.
  useEffect(() => {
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
        if (mergedRepo && (existing.repoConfirmed || meta.repoConfirmed)) {
          merged.repoConfirmed = true;
        } else {
          delete merged.repoConfirmed;
        }
        next.set(targetKey, merged);
      };
      const mergeWithLive = (old: PinnedThreadMeta, live: BoardThread, isExplicitRebind = false) => {
        const meta = pinnedMetaOf(live);
        const liveRepoKey = threadKeyOf(meta.repo || '');
        const oldRepoKey = threadKeyOf(old.repo || '');
        const hasActualRoot = live.all.some((m) => threadKeyOf(m.id) === threadKeyOf(old.id));
        const mergedMeta: PinnedThreadMeta = {
          ...meta,
          replyCount: Math.max(old.replyCount, meta.replyCount),
          lastAt: Math.max(old.lastAt, meta.lastAt),
          subject: ((hasActualRoot || old.subject === old.id) && meta.subject) ? meta.subject : (old.subject || meta.subject),
        };
        if (!hasOverview) {
          // Overview has not loaded yet: never drop or overwrite an existing
          // pin's confirmation flag or ownership when refreshing display metadata.
          if (old.repoConfirmed && typeof old.repo === 'string' && old.repo.trim() !== '') {
            mergedMeta.repo = old.repo;
            mergedMeta.channel = old.channel;
            mergedMeta.repoConfirmed = true;
          } else {
            delete mergedMeta.repoConfirmed;
          }
          const keepKey = old.repoConfirmed && typeof old.repo === 'string' && old.repo.trim() !== ''
            ? repoThreadKey(old.id, old.repo, resolveRepo)
            : pinCanonicalKey(mergedMeta, resolveRepo);
          mergeIntoNext(keepKey, mergedMeta);
          return;
        }
        const confirmedByOverview = Boolean(liveRepoKey && canonicalRepos.has(liveRepoKey));
        const preserveSameOwner = !isExplicitRebind && Boolean(old.repoConfirmed && oldRepoKey && oldRepoKey === liveRepoKey);
        if (confirmedByOverview || preserveSameOwner) {
          mergedMeta.repoConfirmed = true;
        } else {
          delete mergedMeta.repoConfirmed;
        }
        mergeIntoNext(pinCanonicalKey(mergedMeta, resolveRepo), mergedMeta);
      };
      for (const [pinKey, old] of prev.entries()) {
        const hasExplicitRepo = typeof old.repo === 'string';
        const rawChan = String(old.channel || '').trim();
        const isLegacyPlaceholder = !hasExplicitRepo
          && rawChan === '#all'
          && old.subject === old.id
          && !old.replyCount
          && !old.lastAt;
        const isLegacyIdOnly = pinKey.startsWith('legacy_id:\0') || isLegacyPlaceholder;
        const tidKey = threadKeyOf(old.id);

        if (hasExplicitRepo) {
          if (isOrphanedConfirmedPin(old)) {
            // Established canonical repo disappeared (even if another repo now claims its
            // former canonical name as an alias): never silently rewrite or merge the pin;
            // only rebind when the user explicitly selects a replacement repository from
            // the picker (effectiveThreadScope, never an inferred discovery lock).
            const confirmedRebind = resolvingLegacyPinKey === pinKey
              && activeThread
              && threadKeyOf(activeThread.id) === tidKey
              && (effectiveThreadScope.kind === 'repo' || effectiveThreadScope.kind === 'empty');
            if (confirmedRebind) {
              mergeWithLive(old, activeThread, true);
            } else {
              mergeIntoNext(`orphaned:${threadKeyOf(old.repo)}\0${tidKey}`, old);
            }
            continue;
          }
          const oldRepo = displayRepoForChannel(old.repo || '', resolveRepo);
          const oldRepoKey = threadKeyOf(oldRepo);
          const confirmed = Boolean(old.repoConfirmed || (hasOverview && oldRepoKey && canonicalRepos.has(oldRepoKey)));
          const live = threadsByRepoAndKey.get(`${oldRepoKey}\0${tidKey}`)
            || (oldRepoKey === '' && fetchThreadScope.kind === 'empty' && activeThread && threadKeyOf(activeThread.id) === tidKey ? activeThread : undefined)
            || (oldRepoKey !== '' && fetchThreadScope.kind === 'repo' && repoScopeKey === oldRepoKey && activeThread && threadKeyOf(activeThread.id) === tidKey ? activeThread : undefined);
          if (live) {
            mergeWithLive(old, live);
          } else {
            const targetKey = repoThreadKey(old.id, oldRepo, resolveRepo);
            const nextMeta: PinnedThreadMeta = oldRepo
              ? { ...old, repo: oldRepo, channel: oldRepo, ...(confirmed ? { repoConfirmed: true } : {}) }
              : { ...old, repo: '', channel: isSpecialChannel(rawChan) ? rawChan : '#all' };
            if (!oldRepo) delete nextMeta.repoConfirmed;
            mergeIntoNext(targetKey, nextMeta);
          }
          continue;
        }

        if (isAmbiguousLegacyPin(pinKey, old)) {
          // Keep ambiguous legacy '#all'/'#broadcasts' pins unresolved until explicitly
          // chosen from the repository picker (or proven unique by complete discovery when opened).
          const resolvedForThisPin = resolvingLegacyPinKey === pinKey
            && activeThread
            && threadKeyOf(activeThread.id) === tidKey
            && (resolvedThreadScope.kind === 'repo' || resolvedThreadScope.kind === 'empty');
          if (resolvedForThisPin) {
            mergeWithLive(old, activeThread);
          } else {
            mergeIntoNext(pinKey, old);
          }
          continue;
        }

        if (isLegacyIdOnly) {
          // Never bind a legacy ID-only string pin from a capped/partial feed:
          // only migrate once complete fleet-wide discovery proves a single repository
          // or the user explicitly chooses a repository for this pin.
          const provenByDiscovery = (activeLock?.threadKey === tidKey || pendingUnscopedLock?.threadKey === tidKey);
          const chosenExplicitly = resolvingLegacyPinKey === pinKey
            && (resolvedThreadScope.kind === 'repo' || resolvedThreadScope.kind === 'empty');
          if (activeThread && threadKeyOf(activeThread.id) === tidKey && (provenByDiscovery || chosenExplicitly)) {
            mergeWithLive(old, activeThread);
          } else {
            mergeIntoNext(pinKey, old);
          }
          continue;
        }

        const oldRepo = repoOfPin(old, resolveRepo);
        const oldRepoKey = threadKeyOf(oldRepo);
        const live = threadsByRepoAndKey.get(`${oldRepoKey}\0${tidKey}`)
          || (oldRepoKey === '' && fetchThreadScope.kind === 'empty' && activeThread && threadKeyOf(activeThread.id) === tidKey ? activeThread : undefined)
          || (oldRepoKey !== '' && fetchThreadScope.kind === 'repo' && repoScopeKey === oldRepoKey && activeThread && threadKeyOf(activeThread.id) === tidKey ? activeThread : undefined);
        if (live) {
          mergeWithLive(old, live);
        } else {
          const confirmed = Boolean(old.repoConfirmed || (hasOverview && oldRepoKey && canonicalRepos.has(oldRepoKey)));
          const targetKey = repoThreadKey(old.id, oldRepo, resolveRepo);
          const nextMeta: PinnedThreadMeta = oldRepo
            ? { ...old, repo: oldRepo, channel: oldRepo, ...(confirmed ? { repoConfirmed: true } : {}) }
            : { ...old, repo: '', channel: isSpecialChannel(rawChan) ? rawChan : '#all' };
          if (!oldRepo) delete nextMeta.repoConfirmed;
          mergeIntoNext(targetKey, nextMeta);
        }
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
            || Boolean(old.repoConfirmed) !== Boolean(v.repoConfirmed)
          ) {
            changed = true;
            break;
          }
        }
      }
      if (changed) savePinnedMap(next);
      return changed ? next : prev;
    });
  }, [hasOverview, mountedRepos, canonicalRepos, threadsByRepoAndKey, activeThread, activeLock, pendingUnscopedLock, resolvingLegacyPinKey, fetchThreadScope, effectiveThreadScope, resolvedThreadScope, repoScopeKey, resolveRepo]);

  // Trust the server's repository, broadcast, sender, participant, and Unicode query matching
  // once the current feed has loaded (coord's resolver knows aliases before overview loads and
  // Go/JS lowercase rules differ); apply local filtering only to stale rows while pending.
  const visibleThreads = useMemo(() => filterThreads(allThreads, {
    channel: isCurrentFeed ? '#all' : activeChannel,
    dmAgent: isCurrentFeed ? '' : dmAgent,
    sender: isCurrentFeed ? '' : senderFilter,
    priority: filters.priority,
    query: isCurrentFeed ? '' : activeSearch,
  }, resolveRepo), [allThreads, activeChannel, dmAgent, senderFilter, filters.priority, isCurrentFeed, activeSearch, resolveRepo]);

  useLayoutEffect(() => {
    if (messages) {
      if (isCurrentFeed && hasExplicitTotal) {
        ui.setSearchSummary(allMessages.length, total, 'messages');
      } else if (isCurrentFeed) {
        ui.setSearchSummary(allMessages.length, hasMore ? null : allMessages.length, 'messages');
      } else {
        const shownMsgs = visibleThreads.reduce((sum, t) => sum + t.all.length, 0);
        ui.setSearchSummary(shownMsgs, allMessages.length, 'messages');
      }
    } else {
      ui.setSearchSummary(0, null);
    }
  });

  // Always fetch thread replies scoped to the active/locked repository scope (repo,
  // explicitly repositoryless via no_repo=true, or fleet-wide discovery before locking).
  useEffect(() => {
    if (!activeThreadKey || hasPendingDeepLink) {
      setThreadFetchError('');
      return;
    }
    if (lockNeedsDiscoveryReset) {
      setThreadFetchBusy(true);
      setThreadFetchError('');
      return;
    }
    const cacheKey = activeCacheKey;
    const currentToken = `${threadOpenGen}\0${threadFetchRev}`;
    const isCurrentDiscovery = fetchScopeKind === 'unspecified' || fetchScopeKind === 'ambiguous';
    if (
      seededLockedCacheRef.current === `${cacheKey}\0${currentToken}`
      || (isCurrentDiscovery && discoveryCompletedTokenRef.current.get(cacheKey) === currentToken)
    ) {
      setThreadFetchBusy(false);
      setThreadFetchError('');
      return;
    }
    let cancelled = false;
    setThreadFetchBusy(true);
    setThreadFetchError('');
    const encoded = encodeURIComponent(activeThreadId);
    const scopeParam = fetchScopeKind === 'repo'
      ? `&repo=${encodeURIComponent(fetchScopeRepo)}&include_total=false`
      : fetchScopeKind === 'empty'
        ? '&no_repo=true&include_total=false'
        : '&discover_repos=true&include_total=false';
    const runFetch = async () => {
      const res0 = await api.get(`/api/messages?thread_id=${encoded}${scopeParam}&include_expired=true&preserve_root=true&limit=200`);
      if (cancelled || !here.current) return;
      const list0: BoardMessage[] = Array.isArray(res0?.messages) ? res0.messages : [];
      const clean0 = list0.filter((m) => m && m.id);
      const page0HasMore = typeof res0?.has_more === 'boolean' ? res0.has_more : clean0.length >= 200;

      if (!isCurrentDiscovery) {
        setThreadTruncatedById((prev) => {
          const next = new Map(prev);
          next.set(cacheKey, page0HasMore);
          return next;
        });
        setFetchedThreadMsgs((prev) => {
          const next = new Map(prev);
          next.set(cacheKey, clean0);
          return next;
        });
        return;
      }

      // Single-request atomic server-side discovery: merge the newest 200 messages
      // with one representative raw-repo sample per distinct repository discovered
      // on the server's single pinned read view (zero serial client offset rescans).
      const repoSamples: BoardMessage[] = Array.isArray(res0?.repo_samples)
        ? res0.repo_samples.filter((m: BoardMessage) => m && m.id)
        : [];
      const seenIds = new Set<string>();
      const combined: BoardMessage[] = [];
      for (const m of clean0) {
        if (!seenIds.has(m.id)) {
          seenIds.add(m.id);
          combined.push(m);
        }
      }
      for (const m of repoSamples) {
        if (!seenIds.has(m.id)) {
          seenIds.add(m.id);
          combined.push(m);
        }
      }
      // Require explicit repository confirmation whenever server-side discovery hit
      // a scan/repo cap or skipped corrupt rows (repo_discovery_complete === false),
      // or when talking to a legacy/mock payload without repo_discovery_complete
      // whose first page was truncated.
      const discoveryStillTruncated = typeof res0?.repo_discovery_complete === 'boolean'
        ? !res0.repo_discovery_complete
        : page0HasMore;
      setDiscoveryPage0Truncated((prev) => {
        const next = new Map(prev);
        next.set(cacheKey, page0HasMore);
        return next;
      });
      setThreadTruncatedById((prev) => {
        const next = new Map(prev);
        next.set(cacheKey, discoveryStillTruncated);
        return next;
      });
      setFetchedThreadMsgs((prev) => {
        const next = new Map(prev);
        next.set(cacheKey, combined);
        return next;
      });
      discoveryCompletedTokenRef.current.set(cacheKey, currentToken);
      setDiscoveryCompletedToken((prev) => {
        const next = new Map(prev);
        next.set(cacheKey, currentToken);
        return next;
      });
    };
    Promise.resolve(runFetch())
      .catch((err) => {
        if (cancelled || !here.current) return;
        setThreadFetchError((err as Error)?.message || 'Unable to load thread');
      })
      .finally(() => {
        if (!cancelled && here.current) setThreadFetchBusy(false);
      });
    return () => { cancelled = true; };
  }, [activeThreadId, activeThreadKey, hasPendingDeepLink, lockNeedsDiscoveryReset, fetchScopeKind, fetchScopeRepo, activeCacheKey, api, threadOpenGen, threadFetchRev]);

  const canonicalPinnedKeys = useMemo(() => {
    const keys = new Set<string>();
    for (const [pinKey, item] of pinnedMap.entries()) {
      if (pinKey.startsWith('legacy_id:\0') || isAmbiguousLegacyPin(pinKey, item) || isOrphanedConfirmedPin(item)) continue;
      keys.add(pinCanonicalKey(item, resolveRepo));
    }
    return keys;
  }, [pinnedMap, hasOverview, mountedRepos, canonicalRepos, resolveRepo]);

  const savedThreads = useMemo(
    () => [...pinnedMap.entries()]
      .map(([key, item]) => ({ key, item }))
      .sort((a, b) => (b.item.lastAt - a.item.lastAt) || a.item.id.localeCompare(b.item.id) || a.key.localeCompare(b.key)),
    [pinnedMap],
  );

  const scopeOfPin = (item: PinnedThreadMeta, pinKey: string): ThreadRepoScope => {
    if (isOrphanedConfirmedPin(item)) {
      return { kind: 'ambiguous' };
    }
    if (typeof item.repo === 'string') {
      const clean = displayRepoForChannel(item.repo, resolveRepo);
      return clean ? { kind: 'repo', repo: clean } : { kind: 'empty' };
    }
    if (isAmbiguousLegacyPin(pinKey, item) || pinKey.startsWith('legacy_id:\0')) {
      return { kind: 'ambiguous' };
    }
    const resolved = repoOfPin(item, resolveRepo);
    return resolved ? { kind: 'repo', repo: resolved } : { kind: 'empty' };
  };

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
    if (!meta && resolvedThreadScope.kind !== 'repo' && resolvedThreadScope.kind !== 'empty') return;
    const resolvedRepo = meta
      ? repoOfPin(meta, resolveRepo)
      : (resolvedThreadScope.kind === 'repo' ? resolvedThreadScope.repo : '');
    const channel = resolvedRepo || (meta?.channel && isSpecialChannel(meta.channel) ? meta.channel : '#all');
    const repoConfirmed = Boolean(hasOverview && resolvedRepo && canonicalRepos.has(threadKeyOf(resolvedRepo)));
    const pinKey = repoThreadKey(threadId, resolvedRepo, resolveRepo);
    setPinnedMap((prev) => {
      const next = new Map(prev);
      let removed = false;
      if (next.has(pinKey)) {
        next.delete(pinKey);
        removed = true;
      }
      for (const [k, v] of prev.entries()) {
        if (k.startsWith('legacy_id:\0') || isAmbiguousLegacyPin(k, v) || isOrphanedConfirmedPin(v)) continue;
        if (pinCanonicalKey(v, resolveRepo) === pinKey) {
          next.delete(k);
          removed = true;
        }
      }
      if (!removed) {
        const entry: PinnedThreadMeta = meta
          ? { ...meta, repo: resolvedRepo, channel }
          : { id: threadId, subject: threadId, repo: resolvedRepo, channel, replyCount: 0, lastAt: 0 };
        if (repoConfirmed) entry.repoConfirmed = true;
        else delete entry.repoConfirmed;
        next.set(pinKey, entry);
      }
      savePinnedMap(next);
      return next;
    });
  };

  const changeDensity = (mode: DensityMode) => {
    setDensity(mode);
    saveDensity(mode);
  };

  const changeFilters = (patch: Partial<MessageFilters>) => {
    filters = { ...filters, ...patch };
    again();
  };

  const activeWindow = (state.window || '').trim();
  const isWindowNarrow = Boolean(activeWindow && activeWindow.toLowerCase() !== 'all');
  const showScopeWidenBar = Boolean(activeSearch) && (isWindowNarrow || !filters.includeExpired);
  const scopeNoticeText = showScopeWidenBar
    ? describeSearchScope(activeWindow, filters.includeExpired)
    : '';

  const widenSearchScope = () => {
    filters = { ...filters, includeExpired: true };
    if (isWindowNarrow) {
      frame.ui.patchRoute('messages', (cur) => ({
        repo: cur.repo,
        search: cur.search,
        window: 'all',
        params: cur.params,
      }));
    } else {
      again();
    }
  };

  const loadOlderMessages = async () => {
    const base = loadedRef.current;
    if (loadMoreBusyRef.current || !base || base.data.path !== currentPath || !base.data.hasMore) return;
    const targetPath = currentPath;
    const reqFeedGen = base.data.feedGen;
    const reqOffset = base.data.nextOffset;
    const reqBeforeCreatedAt = base.data.nextBeforeCreatedAt;
    const reqBeforeId = base.data.nextBeforeId;
    const scopeRepo = (frame.state.repo || '').trim();
    const useCursor = reqBeforeCreatedAt > 0 && reqBeforeId !== '';
    const reqPath = buildMessagesPath(
      frame,
      filters,
      useCursor
        ? {
            beforeCreatedAt: reqBeforeCreatedAt,
            beforeId: reqBeforeId,
            includeTotal: false,
          }
        : {
            offset: reqOffset,
            includeTotal: false,
          },
    );
    const ctrl = new AbortController();
    activeLoadMoreCtrlRef.current?.abort();
    activeLoadMoreCtrlRef.current = ctrl;
    loadMoreState?.controller.abort();
    loadMoreState = { path: targetPath, controller: ctrl };
    loadMoreBusyRef.current = true;
    setLoadingMore(true);
    setLoadMoreError('');
    try {
      const res = await api.get(reqPath, { signal: ctrl.signal });
      if (ctrl.signal.aborted || !here.current || keyOf(currentFrame) !== targetPath) return;
      const latest = loadedRef.current;
      if (
        !latest
        || latest.data.path !== targetPath
        || latest.data.messages === null
        || latest.data.feedGen !== reqFeedGen
        || latest.data.nextOffset !== reqOffset
        || latest.data.nextBeforeCreatedAt !== reqBeforeCreatedAt
        || latest.data.nextBeforeId !== reqBeforeId
      ) {
        return;
      }
      const nextPage = parseMessagesPage(res, reqOffset);
      const merged = mergeMessagesById(latest.data.messages, nextPage.messages);
      const hasExplicit = latest.data.hasExplicitTotal || nextPage.hasExplicitTotal;
      const nextTotal = hasExplicit ? Math.max(latest.data.total, nextPage.total, merged.length) : merged.length;
      const nextHasMore = nextPage.hasMore && nextPage.messages.length > 0;
      const nextOffsetVal = useCursor ? latest.data.nextOffset + nextPage.messages.length : nextPage.nextOffset;
      const nextBeforeCreatedAtVal = nextPage.nextBeforeCreatedAt;
      const nextBeforeIdVal = nextPage.nextBeforeId;
      olderPages = {
        path: targetPath,
        messages: merged,
        total: nextTotal,
        hasExplicitTotal: hasExplicit,
        hasMore: nextHasMore,
        nextOffset: nextOffsetVal,
        nextBeforeCreatedAt: nextBeforeCreatedAtVal,
        nextBeforeId: nextBeforeIdVal,
      };
      if (latest.data.unfiltered) {
        recordKnownRepos(scopeRepo, merged, false);
      }
      replace(
        latest,
        {
          ...latest.data,
          messages: merged,
          total: nextTotal,
          hasExplicitTotal: hasExplicit,
          hasMore: nextHasMore,
          nextOffset: nextOffsetVal,
          nextBeforeCreatedAt: nextBeforeCreatedAtVal,
          nextBeforeId: nextBeforeIdVal,
          error: '',
        },
        true,
      );
    } catch (err) {
      if (ctrl.signal.aborted || !here.current || keyOf(currentFrame) !== targetPath) return;
      setLoadMoreError((err as Error)?.message || 'Unable to load older messages');
    } finally {
      if (loadMoreState?.controller === ctrl) {
        loadMoreState = null;
      }
      if (activeLoadMoreCtrlRef.current === ctrl) {
        activeLoadMoreCtrlRef.current = null;
        loadMoreBusyRef.current = false;
        if (here.current) setLoadingMore(false);
      }
    }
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
    // Never infer ack_count increments from acked membership: AckMessages is idempotent,
    // lowercases bare agent keys, and may write ack_by_session. If the row is cached in
    // olderPages, refresh its authoritative record from the server (paginating repo-scoped
    // threads by cursor); if it cannot be refreshed, invalidate olderPages rather than
    // keeping a stale ack count in an all-time/include-expired feed.
    if (olderPages && olderPages.messages.some((row) => row.id === m.id)) {
      const snapOlder = olderPages;
      const tid = String(m.thread_id || m.id || '').trim();
      const repoScope = String(m.repo || '').trim();
      let freshRow: BoardMessage | undefined;
      if (tid) {
        try {
          const maxLookupPages = repoScope ? 10 : 1;
          let beforeAt = 0;
          let beforeId = '';
          for (let i = 0; i < maxLookupPages; i += 1) {
            const params = new URLSearchParams();
            params.set('thread_id', tid);
            if (repoScope) {
              params.set('repo', repoScope);
              if (beforeAt > 0 && beforeId) {
                params.set('before_created_at', String(beforeAt));
                params.set('before_id', beforeId);
              }
            } else {
              params.set('discover_repos', 'true');
            }
            params.set('window', 'all');
            params.set('include_expired', 'true');
            params.set('include_total', 'false');
            params.set('limit', '200');
            const freshBody = await currentFrame.api.get(`/api/messages?${params.toString()}`);
            if (!here.current) return;
            const freshPage = parseMessagesPage(freshBody, 0);
            freshRow = freshPage.messages.find((r) => r && r.id === m.id);
            if (freshRow || !repoScope || !freshPage.hasMore || freshPage.nextBeforeCreatedAt <= 0 || !freshPage.nextBeforeId) {
              break;
            }
            beforeAt = freshPage.nextBeforeCreatedAt;
            beforeId = freshPage.nextBeforeId;
          }
        } catch {
          freshRow = undefined;
        }
      }
      if (olderPages === snapOlder) {
        if (freshRow) {
          olderPages = {
            ...olderPages,
            messages: olderPages.messages.map((row) => (row.id === m.id ? freshRow : row)),
          };
        } else {
          olderPages = null;
        }
      }
    }
    ui.emitToast(`Acknowledged message as ${agent}`, 'ok');
    refreshActiveThread();
    await everything();
  };

  const target = composerTargetFor(activeChannel, dmAgent, state.repo || '');
  const canonicalTargetRepo = target.repo && hasOverview
    ? displayRepoForChannel(target.repo, resolveRepo)
    : target.repo;
  const activeComposerChannel = (() => {
    if (!hasOverview || dmAgent) return activeChannel;
    const sel = parseChannelSelection(activeChannel);
    if (sel.kind !== 'repo') return activeChannel;
    const canon = displayRepoForChannel(sel.repo, resolveRepo);
    return canon ? repoChannelId(canon) : activeChannel;
  })();
  const draftKey = draftKeyFor(activeComposerChannel, dmAgent, canonicalTargetRepo);
  const activeComposerOwner = hasOverview && canonicalTargetRepo
    ? threadKeyOf(canonicalTargetRepo)
    : '';
  const rawComposerDraft = draftsByKey[draftKey];
  const isForeignComposerDraft = Boolean(
    activeComposerOwner
    && rawComposerDraft?.confirmedOwner
    && rawComposerDraft.confirmedOwner !== activeComposerOwner,
  );
  const draft = isForeignComposerDraft ? EMPTY_DRAFT : (rawComposerDraft || EMPTY_DRAFT);
  const rawComposerStatus = composerStatusByKey.get(draftKey);
  const composerStatus = rawComposerStatus && (
    !rawComposerStatus.owner
    || !activeComposerOwner
    || rawComposerStatus.owner === activeComposerOwner
  )
    ? rawComposerStatus
    : { text: '', tone: 'neutral' };
  const setStatusFor = (key: string, next: { text: string; tone: string; owner?: string }) => {
    setComposerStatusByKey((prev) => {
      const map = new Map(prev);
      map.set(key, next);
      return map;
    });
  };
  const updateDraft = (patch: Partial<DraftState>) => {
    setDraftsByKey((prev) => {
      const existing = prev[draftKey];
      const next: Record<string, DraftState> = { ...prev };
      let base: DraftState = existing || EMPTY_DRAFT;
      if (activeComposerOwner && existing?.confirmedOwner && existing.confirmedOwner !== activeComposerOwner) {
        next[`collision:${existing.confirmedOwner}#${existing.draftId || 0}\0${draftKey}`] = existing;
        base = EMPTY_DRAFT;
      }
      next[draftKey] = {
        ...base,
        ...patch,
        confirmedOwner: activeComposerOwner || base.confirmedOwner,
        draftId: base.draftId || nextComposerDraftIdRef.current++,
        rev: nextComposerDraftRevRef.current++,
      };
      return next;
    });
  };

  const submitComposer = async (ev?: FormEvent) => {
    ev?.preventDefault();
    if (composerBusy.current) return;
    const submittedKey = draftKey;
    const submittedOwner = activeComposerOwner;
    const submittedDraft = draft;
    const submittedDraftId = submittedDraft.draftId || 0;
    const submittedDraftRev = submittedDraft.rev || 0;
    const submittedBeforeOverview = !composerHydratedRef.current;
    const submittedRepo = canonicalTargetRepo;
    const body = submittedDraft.body.trim();
    if (!body) {
      setStatusFor(submittedKey, { text: 'Message body is required.', tone: 'danger', owner: submittedOwner });
      composerBodyRef.current?.focus();
      return;
    }
    const to = submittedDraft.toOverride.trim() || target.to;
    const resolveSubmittedStatusTarget = (): { key: string; owner: string } => {
      const migrated = submittedBeforeOverview ? composerDraftKeyMapRef.current.get(submittedKey) : undefined;
      if (submittedBeforeOverview) composerDraftKeyMapRef.current.delete(submittedKey);
      const key = migrated || submittedKey;
      if (submittedOwner) return { key, owner: submittedOwner };
      const byId = submittedDraftId > 0
        ? Object.values(draftsByKeyRef.current).find((d) => d?.draftId === submittedDraftId)
        : undefined;
      return {
        key,
        owner: byId?.confirmedOwner || draftsByKeyRef.current[key]?.confirmedOwner || '',
      };
    };
    composerBusy.current = true;
    setComposerSending(true);
    setStatusFor(submittedKey, { text: 'Sending…', tone: 'neutral', owner: submittedOwner });
    try {
      const payload: Record<string, unknown> = {
        from_agent_id: submittedDraft.from.trim() || 'owner',
        to_agent_id: to,
        priority: submittedDraft.priority || 'normal',
        body,
      };
      if (submittedDraft.subject.trim()) payload.subject = submittedDraft.subject.trim();
      if (submittedRepo) payload.repo = submittedRepo;
      if (submittedDraft.taskRef.trim()) payload.task_ref = submittedDraft.taskRef.trim();
      const receipt = formatSendReceipt(await api.post('/api/messages', payload));
      if (!here.current) return;
      const statusTarget = resolveSubmittedStatusTarget();
      const clearKey = statusTarget.key;
      setDraftsByKey((prev) => {
        // Prefer matching by stable draftId so reassigning an alias to a new owner
        // while a send is pending never clears the new owner's draft at the same key.
        let targetKey = clearKey;
        if (submittedDraftId > 0) {
          const hitKey = Object.keys(prev).find((k) => prev[k]?.draftId === submittedDraftId);
          if (!hitKey) return prev;
          targetKey = hitKey;
        }
        const cur = prev[targetKey] || EMPTY_DRAFT;
        if (submittedDraftRev > 0 && (cur.rev || 0) !== submittedDraftRev) {
          return prev;
        }
        const updated: DraftState = {
          ...cur,
          subject: cur.subject === submittedDraft.subject ? '' : cur.subject,
          body: cur.body === submittedDraft.body ? '' : cur.body,
          taskRef: cur.taskRef === submittedDraft.taskRef ? '' : cur.taskRef,
        };
        if (targetKey.startsWith('collision:') && !updated.subject && !updated.body && !updated.taskRef) {
          const next = { ...prev };
          delete next[targetKey];
          return next;
        }
        return {
          ...prev,
          [targetKey]: updated,
        };
      });
      setStatusFor(clearKey, { text: receipt, tone: 'ok', owner: statusTarget.owner });
      ui.emitToast(receipt, 'ok');
      await everything();
    } catch (err) {
      if (here.current) {
        const statusTarget = resolveSubmittedStatusTarget();
        setStatusFor(statusTarget.key, {
          text: (err as Error)?.message || 'Failed to send message',
          tone: 'danger',
          owner: statusTarget.owner,
        });
      }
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

  const activeSel = parseChannelSelection(activeChannel);
  const activeChannelObj = channels.find((c) => c.id === activeChannel);
  const activeTitle = dmAgent
    ? `@${dmAgent}`
    : activeSel.kind === 'repo'
      ? (activeChannelObj
        ? (activeChannelObj.label.startsWith('#') ? activeChannelObj.label : `#${activeChannelObj.label}`)
        : (activeSel.repo.startsWith('#') ? activeSel.repo : `#${activeSel.repo}`))
      : activeChannel;

  const feedCountLabel = useMemo(() => {
    if (!isCurrentFeed) return activeSearch && !error ? 'Searching…' : '';
    if (hasExplicitTotal && total > allMessages.length) {
      return `Showing ${allMessages.length} of ${total} messages`;
    }
    if (!hasExplicitTotal && hasMore) {
      return `Showing ${allMessages.length}+ messages`;
    }
    if (activeSearch && hasExplicitTotal) {
      return `${total} matching ${total === 1 ? 'message' : 'messages'}`;
    }
    return '';
  }, [isCurrentFeed, hasExplicitTotal, hasMore, total, allMessages.length, activeSearch, error]);

  let feedContent: ReactNode;
  if (failure || (error && !messages)) {
    feedContent = <ErrorState message={failure?.message || error} retry={again} />;
  } else if (!messages) {
    feedContent = <Skeleton rows={4} />;
  } else if (!visibleThreads.length) {
    const hasFilter = Boolean(dmAgent || senderFilter || activeSearch || activeChannel !== '#all' || filters.priority !== 'all' || filters.includeExpired);
    feedContent = (
      <EmptyState
        title="No matching conversations"
        action={hasFilter ? (
          <button
            type="button"
            className="btn btn-sm btn-ghost"
            onClick={() => {
              filters = { ...DEFAULT_FILTERS };
              setSearchInput('');
              if (state.search) {
                ui.navigate('messages', { repo: state.repo || '', search: '', params: state.params || {} });
              } else {
                again();
              }
            }}
          >
            Reset view filters
          </button>
        ) : undefined}
      >
        {activeSearch
          ? `No messages matched "${activeSearch}" in this scope. Adjust filters or widen the time/expiry scope above.`
          : 'No conversations match in this scope. Adjust filters or use the composer below.'}
      </EmptyState>
    );
  } else {
    feedContent = (
      <div className="msgb-stream">
        {visibleThreads.map((thread) => {
          const cardRepoKey = threadKeyOf(resolveRepo(thread.root.repo || ''));
          const isSelected = activeThreadId === thread.id && (
            fetchThreadScope.kind === 'repo'
              ? cardRepoKey === repoScopeKey
              : fetchThreadScope.kind === 'empty'
                ? cardRepoKey === ''
                : true
          );
          return (
            <FeedCard
              key={`${cardRepoKey}\0${threadKeyOf(thread.id)}`}
              thread={thread}
              agentMap={agentMap}
              selected={isSelected}
              pinned={canonicalPinnedKeys.has(repoThreadKey(thread.id, thread.root.repo || '', resolveRepo))}
              density={density}
              onOpenThread={(t) => {
                const resolved = displayRepoForChannel(t.root.repo || '', resolveRepo);
                openThread(t.id, resolved ? { kind: 'repo', repo: resolved } : { kind: 'empty' });
              }}
              onTogglePin={(t) => togglePin(t.id, pinnedMetaOf(t))}
              onFilterSender={(s) => changeFilters({ sender: filters.sender === s ? '' : s })}
              onSelectRepo={(repo) => {
                const display = displayRepoForChannel(repo, resolveRepo) || repo.trim();
                const key = threadKeyOf(resolveRepo(repo)) || repo.trim();
                changeFilters({ dmAgent: '', channel: repoChannelId(key), repoName: display });
              }}
              onCopyId={(id) => void copyId(id)}
            />
          );
        })}
      </div>
    );
  }

  const layoutClasses = [
    'msgb-layout',
    activeThreadId ? 'has-thread' : '',
    `density-${density}`,
  ].filter(Boolean).join(' ');

  return (
    <section id="messagesPanel" className="msgb-view" data-view="messages">
      <div id="msgLayout" className={layoutClasses}>
        {/* Left Sidebar Rail */}
        <aside id="msgSidebar" className="msgb-sidebar" aria-label="Channels, saved threads, and agents">
          <div className="msgb-rail-section">
            <div className="msgb-rail-heading-row">
              <h2 className="msgb-rail-heading">Channels</h2>
              <span className="msgb-rail-count">{channels.length}</span>
            </div>
            <ul className="msgb-rail-list" role="list">
              {channels.map((ch) => {
                const chSel = parseChannelSelection(ch.id);
                const active = !dmAgent && (
                  chSel.kind !== 'repo' || activeSel.kind !== 'repo'
                    ? chSel.kind === activeSel.kind
                    : threadKeyOf(resolveRepo(activeSel.repo)) === threadKeyOf(resolveRepo(chSel.repo))
                );
                const display = ch.kind === 'repo' ? (ch.label.startsWith('#') ? ch.label : `#${ch.label}`) : ch.label;
                return (
                  <li key={ch.id}>
                    <button
                      type="button"
                      className="msgb-rail-item"
                      data-channel={ch.id}
                      aria-pressed={active}
                      onClick={() => changeFilters({ dmAgent: '', channel: ch.id, repoName: ch.kind === 'repo' ? (ch.repo || '') : '' })}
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
                      aria-current={activeThreadId && !pinKey.startsWith('legacy_id:\0') && !isAmbiguousLegacyPin(pinKey, item) && !isOrphanedConfirmedPin(item) && repoThreadKey(activeThreadId, fetchThreadScope.kind === 'empty' ? '' : (activeThread ? (activeThread.root.repo || '') : effectiveThreadRepo), resolveRepo) === pinCanonicalKey(item, resolveRepo) ? 'true' : undefined}
                      onClick={() => openThread(item.id, scopeOfPin(item, pinKey), (pinKey.startsWith('legacy_id:\0') || isAmbiguousLegacyPin(pinKey, item) || isOrphanedConfirmedPin(item)) ? pinKey : '')}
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
                        onClick={() => changeFilters({ dmAgent: filters.dmAgent === a.agent_id ? '' : a.agent_id })}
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
        <section id="msgFeed" className="msgb-feed" aria-label="Message board feed">
          <div className="msgb-feed-head">
            <div className="msgb-feed-title-row">
              <div className="msgb-feed-title-group">
                <h2 className="msgb-feed-title">{activeTitle}</h2>
                <span className="badge">{`${visibleThreads.length} ${visibleThreads.length === 1 ? 'thread' : 'threads'}`}</span>
                {feedCountLabel && (
                  <span id="msgFeedCount" className="msgb-feed-count">{feedCountLabel}</span>
                )}
                {dmAgent && (
                  <span className="msgb-active-chip">
                    {`DM: ${dmAgent}`}
                    <button type="button" aria-label="Clear DM filter" onClick={() => changeFilters({ dmAgent: '' })}>×</button>
                  </span>
                )}
                {senderFilter && (
                  <span className="msgb-active-chip">
                    {`from: ${senderFilter}`}
                    <button type="button" aria-label="Clear sender filter" onClick={() => changeFilters({ sender: '' })}>×</button>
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
                id="msgQuickFilter"
                className="msgb-quick-filter"
                type="search"
                placeholder="Search all messages…"
                aria-label="Search all messages"
                value={searchInput}
                onChange={(ev) => {
                  const next = ev.target.value;
                  setSearchInput(next);
                  ui.setSearch(next);
                }}
                onBlur={() => {
                  if (searchInput !== routeSearch) {
                    setSearchInput(routeSearch);
                  }
                }}
                onKeyDown={(ev) => {
                  if (ev.key === 'Escape' && ev.currentTarget.value) {
                    ev.preventDefault();
                    setSearchInput('');
                    ui.setSearch('');
                  }
                }}
              />
              <select
                id="msgPriorityFilter"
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
                  id="msgIncludeExpired"
                  type="checkbox"
                  checked={filters.includeExpired}
                  onChange={(ev) => changeFilters({ includeExpired: ev.target.checked })}
                />
                <span>Include expired</span>
              </label>
              <button
                type="button"
                className="btn btn-sm btn-ghost"
                id="msgRefreshBtn"
                onClick={() => {
                  olderPages = null;
                  forceRecountNext = true;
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
            {showScopeWidenBar && (
              <div id="msgScopeNotice" className="msgb-scope-notice" role="status">
                <span className="msgb-scope-notice-text">{scopeNoticeText}</span>
                <button
                  id="msgWidenScopeBtn"
                  type="button"
                  className="btn btn-sm btn-ghost"
                  onClick={widenSearchScope}
                >
                  Search all time &amp; expired
                </button>
              </div>
            )}
            {feedContent}
            {isCurrentFeed && !failure && hasMore && (
              <div id="msgLoadMore" className="msgb-load-more">
                {loadMoreError && (
                  <div className="msgb-load-more-error" role="alert">
                    <span>{`Could not load older messages: ${loadMoreError}`}</span>
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      disabled={loadingMore}
                      onClick={() => void loadOlderMessages()}
                    >
                      Retry
                    </button>
                  </div>
                )}
                <div className="msgb-load-more-row">
                  <span className="msgb-load-more-meta">
                    {hasExplicitTotal
                      ? `Showing ${allMessages.length} of ${total} messages`
                      : `Showing ${allMessages.length}+ messages`}
                  </span>
                  <button
                    id="msgLoadMoreBtn"
                    type="button"
                    className="btn btn-ghost btn-sm"
                    disabled={loadingMore}
                    aria-disabled={loadingMore || undefined}
                    onClick={() => void loadOlderMessages()}
                  >
                    {loadingMore ? 'Loading older messages…' : 'Load older messages'}
                  </button>
                </div>
              </div>
            )}
          </div>

          {/* Docked Bottom Composer */}
          <form id="msgComposer" className="msgb-composer" onSubmit={(ev) => void submitComposer(ev)}>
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
                    id="msgFrom"
                    type="text"
                    value={draft.from}
                    onChange={(ev) => updateDraft({ from: ev.target.value })}
                  />
                </label>
                <label className="msgb-composer-field">
                  <span>To override</span>
                  <input
                    id="msgToOverride"
                    type="text"
                    list="msgComposerAgents"
                    placeholder={target.to}
                    value={draft.toOverride}
                    onChange={(ev) => updateDraft({ toOverride: ev.target.value })}
                  />
                </label>
                <label className="msgb-composer-field">
                  <span>Priority</span>
                  <select
                    id="msgPriority"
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
                    id="msgTaskRef"
                    type="text"
                    placeholder="#1066"
                    value={draft.taskRef}
                    onChange={(ev) => updateDraft({ taskRef: ev.target.value })}
                  />
                </label>
              </div>
            )}

            <datalist id="msgComposerAgents">
              <option value="*">Broadcast (*)</option>
              {agents.map((a) => <option key={a.agent_id} value={a.agent_id}>{a.agent_id}</option>)}
            </datalist>

            {(() => {
              if (!hasOverview) return null;
              const curCanon = activeComposerOwner;
              if (!curCanon) return null;
              const curChanParts = dmAgent ? null : parseChannelDraftKey(draftKey);
              const curSel = dmAgent ? null : parseChannelSelection(activeComposerChannel);
              const curDmPrefix = dmAgent ? `dm:${dmAgent}\0` : '';
              if (!dmAgent && (!curSel || !curChanParts)) return null;
              let found: { key: string; label: string; draft: DraftState } | null = null;
              for (const [k, d] of Object.entries(draftsByKey)) {
                if (k === draftKey) continue;
                if (!d || !(d.body || d.subject || d.taskRef)) continue;
                // Strictly require the draft's recorded canonical owner to match so
                // reassigning an alias from repo A to repo B never leaks A's draft.
                if (d.confirmedOwner !== curCanon) continue;
                let label = '';
                if (dmAgent) {
                  const stripped = k.startsWith('collision:')
                    ? (() => {
                        const sep = k.indexOf('\0');
                        return sep > 'collision:'.length ? k.slice(sep + 1) : '';
                      })()
                    : k;
                  if (!stripped.startsWith(curDmPrefix)) continue;
                  const rawScope = stripped.slice(curDmPrefix.length);
                  if (!rawScope) continue;
                  label = rawScope;
                } else {
                  const parts = parseChannelDraftKey(k);
                  if (!parts) continue;
                  const sel = parseChannelSelection(parts.rawChan);
                  if (curSel!.kind === 'repo') {
                    if (sel.kind !== 'repo') continue;
                    label = sel.repo;
                  } else {
                    if (parts.rawChan !== curChanParts!.rawChan || !parts.rawScope) continue;
                    label = parts.rawScope;
                  }
                }
                found = { key: k, label, draft: d };
                break;
              }
              if (!found) return null;
              const hit = found;
              return (
                <div className="msgb-notice" data-conflicting-composer-draft="" role="status">
                  <span>Another unsent draft exists from alias <code>{hit.label}</code>: &ldquo;{(hit.draft.body || hit.draft.subject || hit.draft.taskRef).slice(0, 48)}&rdquo;</span>{' '}
                  <button
                    type="button"
                    className="btn btn-ghost btn-sm"
                    disabled={composerSending}
                    onClick={() => {
                      if (composerBusy.current || hit.draft.confirmedOwner !== curCanon) return;
                      setDraftsByKey((prev) => {
                        const cur = prev[draftKey];
                        const next = { ...prev, [draftKey]: hit.draft };
                        if (cur && (cur.body || cur.subject || cur.taskRef)) next[hit.key] = cur;
                        else delete next[hit.key];
                        return next;
                      });
                    }}
                  >
                    Load alias draft
                  </button>
                </div>
              );
            })()}

            <input
              id="msgSubject"
              type="text"
              className="msgb-composer-input"
              placeholder={`Subject for ${target.label} (optional)`}
              aria-label="Message subject"
              value={draft.subject}
              onChange={(ev) => updateDraft({ subject: ev.target.value })}
            />
            <textarea
              ref={composerBodyRef}
              id="msgBody"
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
                id="msgComposeStatus"
                className={`msgb-compose-status${composerStatus.tone === 'neutral' ? '' : ` tone-${composerStatus.tone}`}`}
                role="status"
                aria-live="polite"
              >
                {composerStatus.text}
              </span>
              <button id="msgSendBtn" type="submit" className="btn btn-primary btn-sm" aria-disabled={composerSending || undefined}>
                Send
              </button>
            </div>
          </form>
        </section>

        {/* Right Side-by-Side Thread Panel */}
        {activeThreadId && (
          <ThreadPanel
            key={panelDraftKey}
            thread={activeThread}
            ambiguousThreads={ambiguousUnscopedThreads}
            partialUnscopedHistory={partialUnscopedHistory}
            confirmOrphanedPin={isResolvingOrphanedPin}
            repoChoices={availableRepoChoices}
            conflictingDraft={conflictingDraft}
            onRestoreConflictingDraft={(conflictKey) => {
              const other = threadReplyDraftsRef.current.get(conflictKey);
              if (!other || resolvedThreadScope.kind !== 'repo') return;
              const canonKey = threadKeyOf(resolvedThreadScope.repo);
              if (other.confirmedOwner !== canonKey) return;
              const cur = threadReplyDraftsRef.current.get(replyDraftStorageKey);
              // Preserve each draft's id and rev across the key swap so any in-flight
              // reply POST started before reopening the thread still clears the exact
              // submitted draft version.
              threadReplyDraftsRef.current.set(replyDraftStorageKey, { ...other });
              if (cur) threadReplyDraftsRef.current.set(conflictKey, { ...cur });
              else threadReplyDraftsRef.current.delete(conflictKey);
              draftOwnerRef.current.epoch += 1;
              setDraftConflictRev((n) => n + 1);
            }}
            threadId={activeThreadId}
            draftStorageKey={replyDraftStorageKey}
            resolvedScope={resolvedThreadScope}
            loading={threadFetchBusy}
            error={threadFetchError}
            truncated={activeCacheTruncated}
            pinned={canPinActiveThread && canonicalPinnedKeys.has(repoThreadKey(activeThreadId, resolvedThreadScope.kind === 'empty' ? '' : (activeThread ? (activeThread.root.repo || '') : resolvedScopeRepo), resolveRepo))}
            canPin={canPinActiveThread}
            canReply={canPinActiveThread}
            initialReplyDraft={(() => {
              const entry = threadReplyDraftsRef.current.get(replyDraftStorageKey);
              if (!entry) return undefined;
              if (hasOverview && resolvedThreadScope.kind === 'repo' && entry.confirmedOwner && entry.confirmedOwner !== threadKeyOf(resolvedThreadScope.repo)) {
                return undefined;
              }
              return entry;
            })()}
            clearedReplyDraft={clearedReplyDraft}
            pendingReplyKeys={pendingReplyKeysRef.current}
            onReplySendStart={(k) => { pendingReplyKeysRef.current.add(k); }}
            onReplySendEnd={(k) => { pendingReplyKeysRef.current.delete(k); }}
            onReplyDraftChange={(draft) => {
              const rev = nextReplyDraftRevRef.current++;
              const existing = threadReplyDraftsRef.current.get(replyDraftStorageKey);
              const activeOwner = hasOverview && resolvedThreadScope.kind === 'repo'
                ? threadKeyOf(resolvedThreadScope.repo)
                : '';
              const isForeign = Boolean(activeOwner && existing?.confirmedOwner && existing.confirmedOwner !== activeOwner);
              if (isForeign && existing) {
                threadReplyDraftsRef.current.set(`collision:${existing.confirmedOwner}#${existing.id}\0${replyDraftStorageKey}`, existing);
              }
              if (draft.body || draft.priority !== 'normal' || draft.toOverride !== null) {
                const base = isForeign ? undefined : existing;
                const id = base ? base.id : nextReplyDraftIdRef.current++;
                const confirmedOwner = activeOwner || base?.confirmedOwner;
                threadReplyDraftsRef.current.set(replyDraftStorageKey, { id, rev, ...draft, hadOverview: hasOverview, confirmedOwner });
                return { id, rev };
              }
              if (!isForeign) {
                threadReplyDraftsRef.current.delete(replyDraftStorageKey);
              }
              return { id: 0, rev };
            }}
            onReplyDraftClear={clearSubmittedReplyDraft}
            agentMap={agentMap}
            agents={agents}
            resolveRepo={resolveRepo}
            onSelectThreadScope={(scope) => openThread(
              activeThreadId,
              scope,
              resolvingLegacyPinKey || openOrphanedPinEntry?.key || '',
              scope.kind === 'repo' ? threadKeyOf(resolveRepo(scope.repo)) : (scope.kind === 'empty' ? '__empty__' : ''),
            )}
            onClose={() => openThread('', { kind: 'unspecified' })}
            onTogglePin={() => togglePin(activeThreadId, activeThread ? pinnedMetaOf(activeThread) : undefined)}
            onCopyId={(id) => void copyId(id)}
            onAck={ack}
            onReplySent={() => {
              if (!here.current) return Promise.resolve();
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
  id: 'messages',
  title: 'Messages',
  searchPlaceholder: 'Search all messages by sender, subject, body, repo, task, or ID…',
  Page: MessagesPage,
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
    filters = { ...DEFAULT_FILTERS };
    olderPages = null;
    loadMoreState?.controller.abort();
    loadMoreState = null;
    forceRecountNext = false;
    knownRepoCache = { scopeRepo: '', repos: [] };
    lastLink = { to: '', thread: '', agent: '' };
    lastRepoScope = (frame.state.repo || '').trim();
    pendingOpenThread = null;
    followParams(frame);
    page.mount(frame);
  },
  refresh(frame: Frame, signal?: AbortSignal) {
    followParams(frame);
    return page.refresh(frame, signal);
  },
  look(frame: Frame) {
    currentFrame = frame;
    page.look(frame);
  },
  onSearch(frame: Frame) {
    currentFrame = frame;
    page.onSearch(frame);
  },
  onOverview(frame: Frame) {
    currentFrame = frame;
    page.onOverview(frame);
  },
  unmount() {
    loadMoreState?.controller.abort();
    loadMoreState = null;
    olderPages = null;
    knownRepoCache = { scopeRepo: '', repos: [] };
    page.unmount();
  },
};
