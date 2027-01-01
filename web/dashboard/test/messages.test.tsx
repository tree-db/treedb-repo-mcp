import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import page from '../src/pages/messages';
import {
  buildMessagesPath,
  buildChannels,
  buildRepoResolver,
  composerTargetFor,
  DENSITY_STORAGE_KEY,
  draftKeyFor,
  overviewReposSignature,
  repoAliasSignatureFor,
  filterThreads,
  groupThreads,
  loadPinnedEntries,
  PINNED_STORAGE_KEY,
  LEGACY_PINNED_STORAGE_KEY,
  LEGACY_DENSITY_STORAGE_KEY,
  savePinnedEntries,
  loadDensity,
  saveDensity,
  presenceOf,
  replyRecipientFor,
  senderKind,
  senderMonogram,
  sortPinnedThreads,
} from '../src/rules/message-rules';
import { VALID_VIEWS, viewHeading } from '../src/shell/state';
import { inFrame, tick } from './tools';

const t = inFrame(page as any);
const { $, $$, api, at, ui } = t;
const NOW = Math.floor(Date.now() / 1000);

const agent = (id: string, more = {}) => ({ agent_id: id, push_connected: true, repo: `org/${id}`, ...more });
const message = (id: string, more = {}) => ({
  id,
  from_agent_id: 'worker-alpha',
  to_agent_id: 'worker-beta',
  subject: `Subject ${id}`,
  body: `Body ${id}`,
  priority: 'normal',
  created_at: NOW,
  ...more,
});

const answer = (messages: object[] | string, agents: object[] | null = [agent('worker-alpha')]) => ({
  results: {
    messages: typeof messages === 'string'
      ? { status: 503, body: { error: messages } }
      : { status: 200, body: { messages } },
    agents: agents ? { status: 200, body: { agents } } : { status: 503, body: {} },
  },
});

const show = async (one: object, change = {}) => {
  api.batch.mockResolvedValue(one);
  await page.refresh(at(change));
  await tick();
};

const setVal = async (id: string, value: string, event = 'input') => {
  const node = $<HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement>(`#${id}`);
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(node), 'value')!.set!.call(node, value);
  node.dispatchEvent(new Event(event, { bubbles: true }));
  await tick();
};

beforeEach(() => {
  localStorage.clear();
  api.get.mockResolvedValue({ messages: [] });
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

test('pure rules build channels, group threads, classify presence, and sort pins', () => {
  const msgs = [
    message('m1', { from_agent_id: 'owner', to_agent_id: '*', broadcast: true, repo: 'tree-db/repo-a', created_at: NOW - 100 }),
    message('m2', { thread_id: 'm1', from_agent_id: 'worker-1', to_agent_id: 'owner', repo: 'tree-db/repo-a', created_at: NOW - 50, priority: 'urgent' }),
    message('m3', { from_agent_id: 'worker-2', to_agent_id: 'worker-1', repo: 'tree-db/repo-b', created_at: NOW - 10 }),
  ];

  const channels = buildChannels(msgs);
  expect(channels.map((c) => [c.id, c.count])).toEqual([
    ['#all', 3],
    ['#broadcasts', 1],
    ['tree-db/repo-a', 2],
    ['tree-db/repo-b', 1],
  ]);

  const threads = groupThreads(msgs);
  expect(threads).toHaveLength(2);
  expect(threads[0].id).toBe('m3');
  expect(threads[1].id).toBe('m1');
  expect(threads[1].replyCount).toBe(1);
  expect(threads[1].hasUrgent).toBe(true);
  expect(threads[1].isBroadcast).toBe(true);
  expect(threads[1].participants).toEqual(['owner', 'worker-1']);
  expect(replyRecipientFor(threads[1])).toBe('worker-1');

  expect(filterThreads(threads, { channel: '#broadcasts', dmAgent: '', sender: '', priority: 'all', query: '' }).map((x) => x.id)).toEqual(['m1']);
  expect(filterThreads(threads, { channel: '#all', dmAgent: 'worker-2', sender: '', priority: 'all', query: '' }).map((x) => x.id)).toEqual(['m3']);
  expect(filterThreads(threads, { channel: 'tree-db/repo-a', dmAgent: '', sender: 'worker-1', priority: 'urgent', query: 'm2' }).map((x) => x.id)).toEqual(['m1']);

  expect(senderKind('owner')).toBe('human');
  expect(senderKind('worker-alpha')).toBe('agent');
  expect(senderMonogram('worker-alpha')).toBe('WA');
  expect(presenceOf({ push_connected: true })).toBe('live_push');
  expect(presenceOf({ watch_connected: true })).toBe('watch');
  expect(presenceOf({})).toBe('offline');
  expect(draftKeyFor('tree-db/repo-a', '')).toBe('chan:tree-db/repo-a');
  expect(draftKeyFor('tree-db/repo-a', 'worker-1')).toBe('dm:worker-1');
  expect(composerTargetFor('#broadcasts', '')).toEqual({ to: '*', repo: '', label: '#broadcasts' });
  expect(composerTargetFor('tree-db/repo-a', '')).toEqual({ to: '*', repo: 'tree-db/repo-a', label: '#tree-db/repo-a' });
  expect(composerTargetFor('#all', 'worker-1')).toEqual({ to: 'worker-1', repo: '', label: '@worker-1' });

  const threadMap = new Map(threads.map((th) => [th.id, th]));
  const sortedPins = sortPinnedThreads(['m1', 'm3'], threadMap, {});
  expect(sortedPins.map((p) => p.id)).toEqual(['m3', 'm1']);

  // Case-insensitive thread grouping merges mixed-case thread IDs into one conversation.
  const mixed = groupThreads([
    message('Build-CI', { subject: 'CI issue', created_at: NOW - 20 }),
    message('rep-ci', { thread_id: 'build-ci', from_agent_id: 'worker-1', created_at: NOW - 10 }),
  ]);
  expect(mixed).toHaveLength(1);
  expect(mixed[0].id).toBe('Build-CI');
  expect(mixed[0].replyCount).toBe(1);

  // buildMessagesPath forwards priority/search server-side and requests exact totals for filtered queries.
  expect(buildMessagesPath({ state: { repo: 'org/a', search: 'urgent-word', window: '24h' } }, { priority: 'urgent', includeExpired: false }))
    .toBe('/api/messages?limit=200&repo=org%2Fa&priority=urgent&q=urgent-word&window=24h&include_total=true');

  // Legacy string-only pin storage migrates cleanly alongside metadata entries.
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify(['legacy-id', { id: 'saved-1', subject: 'Saved', channel: '#all', replyCount: 2, lastAt: 100 }]));
  expect(loadPinnedEntries()).toEqual({
    ids: ['legacy-id', 'saved-1'],
    meta: { 'saved-1': { id: 'saved-1', subject: 'Saved', channel: '#all', replyCount: 2, lastAt: 100 } },
  });
});

test('messages is registered in shell state and migrates legacy messages_beta storage keys', () => {
  expect(VALID_VIEWS).toContain('messages');
  expect(VALID_VIEWS).not.toContain('messages_beta');
  expect(viewHeading({ view: 'messages' })).toBe('Messages');

  localStorage.clear();
  localStorage.setItem(LEGACY_PINNED_STORAGE_KEY, JSON.stringify([
    { id: 'legacy-pin-1', subject: 'Legacy Pin', channel: 'org/repo', repo: 'org/repo', replyCount: 2, lastAt: NOW - 30 },
  ]));
  localStorage.setItem(LEGACY_DENSITY_STORAGE_KEY, 'compact');
  expect(loadPinnedEntries().ids).toEqual(['legacy-pin-1']);
  expect(loadDensity()).toBe('compact');
  savePinnedEntries(['new-pin-1'], { 'new-pin-1': { id: 'new-pin-1', subject: 'New', channel: '#all', replyCount: 0, lastAt: NOW } });
  expect(loadPinnedEntries().ids).toEqual(['new-pin-1']);
  saveDensity('comfortable');
  expect(loadDensity()).toBe('comfortable');
  localStorage.clear();
});

test('renders 3-pane board with channels, live agents, grouped threads, and safe rich text', async () => {
  expect($('.skeleton-stack')).toBeTruthy();

  const xss = '<img src=x onerror=alert(1)><script>alert(1)</script>';
  await show(answer(
    [
      message('root1', {
        from_agent_id: 'owner',
        to_agent_id: '*',
        broadcast: true,
        repo: 'tree-db/treedb',
        task_ref: '#42',
        priority: 'urgent',
        subject: 'Ship messages beta',
        body: `Please review **this** and \`code\`\n${xss}`,
        pushed_live_count: 2,
        ack_count: 1,
        ack_by: { 'worker-alpha': 1 },
        created_at: NOW - 120,
      }),
      message('rep1', {
        thread_id: 'root1',
        from_agent_id: 'worker-alpha',
        to_agent_id: 'owner',
        repo: 'tree-db/treedb',
        subject: 'Re: Ship messages beta',
        body: 'On it now!',
        created_at: NOW - 60,
      }),
      message('dm1', {
        from_agent_id: 'worker-beta',
        to_agent_id: 'owner',
        repo: 'tree-db/other',
        subject: 'Quick question',
        body: 'Ready to push?',
        created_at: NOW - 30,
      }),
    ],
    [
      agent('worker-alpha', { push_connected: true }),
      agent('worker-beta', { push_connected: false, watch_connected: true }),
      agent('worker-gamma', { push_connected: false, watch_connected: false }),
    ],
  ));

  expect($('#msgSidebar')).toBeTruthy();
  expect($('#msgFeed')).toBeTruthy();
  expect($('#msgThread')).toBeNull();

  // Untrusted HTML must never be injected
  expect($$('img, script')).toEqual([]);
  expect($('#msgFeed').textContent).toContain(xss);

  // Channels & counts
  expect($$('[data-channel]').map((b) => b.dataset.channel)).toEqual([
    '#all',
    '#broadcasts',
    'tree-db/treedb',
    'tree-db/other',
  ]);
  expect($('[data-channel="#all"]').textContent).toContain('3');
  expect($('[data-channel="#broadcasts"]').textContent).toContain('1');

  // Agent presence labels
  expect($('[data-dm-agent="worker-alpha"]').textContent).toContain('live');
  expect($('[data-dm-agent="worker-beta"]').textContent).toContain('watch');
  expect($('[data-dm-agent="worker-gamma"]').textContent).toContain('offline');

  // Root thread card shows reply count badge and ref link
  expect($$('[data-thread-card]')).toHaveLength(2);
  expect($('[data-open-thread="root1"]').textContent).toContain('1 reply');
  expect($('[data-thread-card="root1"]').textContent).toContain('human');
  expect($('[data-thread-card="root1"] a.ref-link').getAttribute('href')).toBe('https://github.com/tree-db/treedb/issues/42');
  expect(ui.setSearchSummary).toHaveBeenLastCalledWith(3, 3, 'messages');
});

test('supports channel switching, DM scoping, sender filter, pin persistence, and density toggle', async () => {
  const rows = [
    message('t1', { from_agent_id: 'owner', to_agent_id: '*', broadcast: true, repo: 'org/a', subject: 'Alpha post', created_at: NOW - 100 }),
    message('t2', { from_agent_id: 'worker-b', to_agent_id: 'owner', repo: 'org/b', subject: 'Beta DM', created_at: NOW - 20 }),
  ];
  api.batch.mockImplementation(async (reqs: Array<{ id: string; path: string }>) => {
    const msgPath = reqs.find((r) => r.id === 'messages')?.path || '/api/messages';
    const u = new URL(msgPath, 'http://localhost');
    const part = (u.searchParams.get('participant') || '').toLowerCase();
    const snd = (u.searchParams.get('sender') || '').toLowerCase();
    const bcast = u.searchParams.get('broadcast') === 'true';
    const filtered = rows.filter((m: any) => {
      if (part && m.from_agent_id.toLowerCase() !== part && m.to_agent_id.toLowerCase() !== part) return false;
      if (snd && m.from_agent_id.toLowerCase() !== snd) return false;
      if (bcast && !m.broadcast && m.to_agent_id !== '*') return false;
      return true;
    });
    return answer(filtered, [agent('worker-b')]);
  });
  await page.refresh(at({}));
  await tick();

  // Switch to #broadcasts
  $('[data-channel="#broadcasts"]').click();
  await tick();
  expect($$('[data-thread-card]').map((el) => el.dataset.threadCard)).toEqual(['t1']);

  // Click DM agent worker-b
  $('[data-dm-agent="worker-b"]').click();
  await tick();
  expect($$('[data-thread-card]').map((el) => el.dataset.threadCard)).toEqual(['t2']);

  // Clear DM and return to #all
  $('[data-channel="#all"]').click();
  await tick();
  expect($$('[data-thread-card]')).toHaveLength(2);

  // Filter by sender
  $('[data-thread-card="t2"] [data-filter-sender="worker-b"]').click();
  await tick();
  expect($$('[data-thread-card]').map((el) => el.dataset.threadCard)).toEqual(['t2']);

  // Pin thread t2 and verify persisted metadata + Saved Threads rail
  $('[data-pin-thread="t2"]').click();
  await tick();
  const savedPins = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(savedPins).toHaveLength(1);
  expect(savedPins[0]).toMatchObject({ id: 't2', subject: 'Beta DM', channel: 'org/b', replyCount: 0 });
  expect($('[data-saved-thread="t2"]')).toBeTruthy();

  // Unpin via Saved Threads rail remove button
  $('button[aria-label="Unpin Beta DM"]').click();
  await tick();
  expect(JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]')).toEqual([]);

  // Toggle density and verify persistence
  $('[data-density="compact"]').click();
  await tick();
  expect(localStorage.getItem(DENSITY_STORAGE_KEY)).toBe('compact');
  expect($('#msgLayout').classList.contains('density-compact')).toBe(true);
});

test('keeps composer drafts per channel and posts messages + thread replies', async () => {
  await show(answer(
    [
      message('th1', {
        from_agent_id: 'worker-alpha',
        to_agent_id: 'owner',
        repo: 'tree-db/repo',
        task_ref: '#99',
        subject: 'Investigate CI',
        body: 'Looking into flake',
        created_at: NOW - 50,
      }),
    ],
    [agent('worker-alpha')],
  ));

  // Draft in #all
  await setVal('msgBody', 'Draft for all');
  // Switch to #tree-db/repo and write separate draft
  $('[data-channel="tree-db/repo"]').click();
  await tick();
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('');
  await setVal('msgBody', 'Draft for repo');

  // Switch back to #all -> draft preserved
  $('[data-channel="#all"]').click();
  await tick();
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Draft for all');

  // Send from #tree-db/repo
  $('[data-channel="tree-db/repo"]').click();
  await tick();
  api.post.mockResolvedValueOnce({ delivery_mode: 'live_push', pushed_live_count: 1 });
  api.batch.mockResolvedValueOnce(answer([message('th1', { from_agent_id: 'worker-alpha', repo: 'tree-db/repo', task_ref: '#99', subject: 'Investigate CI' })]));
  $('#msgComposer').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  expect(api.post).toHaveBeenCalledWith('/api/messages', {
    from_agent_id: 'owner',
    to_agent_id: '*',
    priority: 'normal',
    body: 'Draft for repo',
    repo: 'tree-db/repo',
  });
  expect($('#msgComposeStatus').textContent).toBe('Sent · live push (1)');

  // Open side-by-side thread panel and reply
  $('[data-open-thread="th1"]').click();
  await tick();
  expect($('#msgThread')).toBeTruthy();
  expect($('#msgLayout').classList.contains('has-thread')).toBe(true);
  await setVal('msgReplyBody', 'Thanks, keep me posted');
  api.post.mockResolvedValueOnce({ delivery_mode: 'piggyback' });
  api.batch.mockResolvedValueOnce(answer([
    message('th1', { from_agent_id: 'worker-alpha', repo: 'tree-db/repo', subject: 'Investigate CI' }),
    message('th2', { thread_id: 'th1', from_agent_id: 'owner', to_agent_id: 'worker-alpha', repo: 'tree-db/repo', body: 'Thanks, keep me posted' }),
  ]));
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  expect(api.post).toHaveBeenLastCalledWith('/api/messages', {
    from_agent_id: 'owner',
    to_agent_id: 'worker-alpha',
    priority: 'normal',
    body: 'Thanks, keep me posted',
    subject: 'Re: Investigate CI',
    thread_id: 'th1',
    repo: 'tree-db/repo',
    expected_canonical_repo: 'tree-db/repo',
    task_ref: '#99',
  });

  // Close thread panel
  $('[data-close-thread]').click();
  await tick();
  expect($('#msgThread')).toBeNull();
});

test('copy ID action writes message ID to clipboard and emits toast', async () => {
  const writeText = vi.fn(async () => {});
  Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
  await show(answer([message('msg-copy-1')]));
  $('[data-copy-id="msg-copy-1"]').click();
  await tick();
  expect(writeText).toHaveBeenCalledWith('msg-copy-1');
  expect(ui.emitToast).toHaveBeenCalledWith('Copied msg-copy-1', 'ok');
});

test('handles inherited Object property thread IDs and keeps reply recipient stable during fetch', async () => {
  let resolveHistory!: (val: unknown) => void;
  api.get.mockImplementationOnce(() => new Promise((res) => { resolveHistory = res; }));
  await show(answer([
    message('constructor', { from_agent_id: 'agent-a', to_agent_id: 'owner', subject: 'Reserved key', created_at: NOW - 40 }),
  ]), {});

  $('[data-open-thread="constructor"]').click();
  await tick();
  expect($('#msgThread')).toBeTruthy();
  expect($<HTMLInputElement>('#msgReplyTo').value).toBe('agent-a');

  // Begin drafting before deferred history arrives with a newer reply from agent-b.
  await setVal('msgReplyBody', 'Drafting to agent-a');
  resolveHistory({
    messages: [
      message('rep-b', { thread_id: 'constructor', from_agent_id: 'agent-b', to_agent_id: 'owner', created_at: NOW - 5 }),
    ],
  });
  await tick();
  expect($<HTMLInputElement>('#msgReplyTo').value).toBe('agent-a');
});

test('preserves repo and task_ref on synthetic pr-gate thread replies and clears deep links when removed', async () => {
  const prGateNotif = message('notif-1', {
    thread_id: 'pr-gate:tree-db/repo#77',
    from_agent_id: 'treedb-pr-gate',
    to_agent_id: 'owner',
    repo: 'tree-db/repo',
    task_ref: 'pr:tree-db/repo#77',
    subject: 'PR gate update',
    created_at: NOW - 30,
  });
  api.get.mockResolvedValue({ messages: [prGateNotif], has_more: false });
  await show(answer([prGateNotif]), { params: { thread_id: 'pr-gate:tree-db/repo#77', to: 'treedb-pr-gate' } });

  expect($('#msgThread')).toBeTruthy();
  await setVal('msgReplyBody', 'Acknowledged');
  api.post.mockResolvedValueOnce({ delivery_mode: 'piggyback' });
  api.batch.mockResolvedValueOnce(answer([]));
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  expect(api.post).toHaveBeenLastCalledWith('/api/messages', {
    from_agent_id: 'owner',
    to_agent_id: 'treedb-pr-gate',
    priority: 'normal',
    body: 'Acknowledged',
    thread_id: 'pr-gate:tree-db/repo#77',
    repo: 'tree-db/repo',
    expected_canonical_repo: 'tree-db/repo',
    task_ref: 'pr:tree-db/repo#77',
  });

  // Same-view navigation removing thread_id and to clears both selections.
  await show(answer([]), { params: {} });
  expect($('#msgThread')).toBeNull();
  expect($('#msgComposer').textContent).toContain('#all');
});

test('scopes thread history cache by repository and refreshes open thread on board Refresh', async () => {
  api.get.mockClear();
  api.get
    .mockResolvedValueOnce({ messages: [message('rel-a', { thread_id: 'release', repo: 'org/a', from_agent_id: 'agent-a', body: 'Repo A release' })] })
    .mockResolvedValueOnce({ messages: [message('rel-a-2', { thread_id: 'release', repo: 'org/a', from_agent_id: 'agent-a', body: 'Repo A refresh' })] })
    .mockResolvedValueOnce({ messages: [message('rel-b', { thread_id: 'release', repo: 'org/b', from_agent_id: 'agent-b', body: 'Repo B release' })] });

  await show(answer([]), { repo: 'org/a', params: { thread_id: 'release' } });
  expect(api.get).toHaveBeenCalledWith('/api/messages?thread_id=release&repo=org%2Fa&include_total=false&include_expired=true&preserve_root=true&limit=200');
  expect($('#msgThread').textContent).toContain('Repo A release');

  // Board-local Refresh button refetches active thread history alongside feed.
  api.batch.mockResolvedValueOnce(answer([]));
  $('#msgRefreshBtn').click();
  await tick();
  expect($('#msgThread').textContent).toContain('Repo A refresh');

  // Switching repo scope fetches org/b's thread instead of reusing org/a's cache.
  await show(answer([]), { repo: 'org/b', params: { thread_id: 'release' } });
  expect(api.get).toHaveBeenCalledWith('/api/messages?thread_id=release&repo=org%2Fb&include_total=false&include_expired=true&preserve_root=true&limit=200');
  expect($('#msgThread').textContent).toContain('Repo B release');
  expect($('#msgThread').textContent).not.toContain('Repo A');
});

test('keeps pins separate for identical synthetic thread IDs in different repositories', async () => {
  await show(answer([
    message('rel-a', { thread_id: 'release', repo: 'org/a', subject: 'Release A', created_at: NOW - 20 }),
    message('rel-b', { thread_id: 'release', repo: 'org/b', subject: 'Release B', created_at: NOW - 10 }),
  ]), { repo: '', params: {} });

  const pinButtons = $$('[data-pin-thread="release"]');
  expect(pinButtons).toHaveLength(2);
  pinButtons[0].click();
  await tick();
  pinButtons[1].click();
  await tick();
  expect($$('[data-saved-thread="release"]')).toHaveLength(2);
});

test('buildRepoResolver groups legacy alias roots with canonical repo replies', () => {
  const resolveRepo = buildRepoResolver({
    repos_list: [{ name: 'treedb-alias', github_repo: 'tree-db/treedb', aliases: ['legacy/treedb'] }],
  });
  const grouped = groupThreads([
    message('root-1', { repo: 'legacy/treedb', subject: 'Canonical root', created_at: NOW - 20 }),
    message('rep-1', { thread_id: 'root-1', repo: 'tree-db/treedb', body: 'Reply on canonical', created_at: NOW - 10 }),
  ], resolveRepo);
  expect(grouped).toHaveLength(1);
  expect(grouped[0].replies).toHaveLength(1);
  expect(grouped[0].root.id).toBe('root-1');
});

test('buildRepoResolver matches daemon lookup_keys ownership over another repo github_repo regardless of row order', () => {
  const repoA = {
    name: 'team/repo-a',
    github_repo: 'team/repo-a',
    aliases: ['repo-a', 'org/b', 'b'],
    lookup_keys: ['team/repo-a', 'repo-a', 'org/b', 'b'],
  };
  const repoB = {
    name: 'team/repo-b',
    github_repo: 'org/b',
    aliases: ['repo-b'],
    lookup_keys: ['team/repo-b', 'repo-b'],
  };
  for (const repos_list of [[repoA, repoB], [repoB, repoA]]) {
    const resolveRepo = buildRepoResolver({ repos_list });
    expect(resolveRepo('org/b')).toBe('team/repo-a');
    expect(resolveRepo('team/repo-a')).toBe('team/repo-a');
    expect(resolveRepo('team/repo-b')).toBe('team/repo-b');
    const grouped = groupThreads([
      message('root-a', { repo: 'org/b', subject: 'Alias root', created_at: NOW - 20 }),
      message('rep-a', { thread_id: 'root-a', repo: 'team/repo-a', body: 'Canonical reply', created_at: NOW - 10 }),
      message('other-b', { thread_id: 'root-a', repo: 'team/repo-b', body: 'Unrelated repo B', created_at: NOW - 5 }),
    ], resolveRepo);
    expect(grouped).toHaveLength(2);
    const repoAThread = grouped.find((g) => g.all.length === 2);
    expect(repoAThread?.all.map((m) => m.id)).toEqual(['root-a', 'rep-a']);
  }
});

test('buildRepoResolver does not misroute ambiguous 3-way github_repo collision when lookup_keys omits it', () => {
  const resolveRepo = buildRepoResolver({
    repos_list: [
      { name: 'team/a1', aliases: ['a1'], lookup_keys: ['team/a1', 'a1'] },
      { name: 'team/a2', aliases: ['a2'], lookup_keys: ['team/a2', 'a2'] },
      { name: 'team/b', github_repo: 'org/b', aliases: ['b'], lookup_keys: ['team/b', 'b'] },
    ],
  });
  expect(resolveRepo('org/b')).toBe('org/b');
  expect(resolveRepo('b')).toBe('team/b');
});

test('buildRepoResolver does not treat a repository named "*" as an ambiguity sentinel', () => {
  const legacyResolver = buildRepoResolver({
    repos_list: [{ name: '*', github_repo: 'org/project', aliases: ['legacy/project'] }],
  });
  expect(legacyResolver('*')).toBe('*');
  expect(legacyResolver('legacy/project')).toBe('*');
  expect(legacyResolver('org/project')).toBe('*');

  const daemonResolver = buildRepoResolver({
    repos_list: [{
      name: '*',
      github_repo: 'org/project',
      aliases: ['legacy/project'],
      lookup_keys: ['*', 'org/project', 'legacy/project'],
    }],
  });
  expect(daemonResolver('*')).toBe('*');
  expect(daemonResolver('legacy/project')).toBe('*');
  expect(daemonResolver('org/project')).toBe('*');
});

test('opens pinned thread in its own repo without showing another repo thread while loading or empty', async () => {
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([{
    id: 'release',
    subject: 'Release B',
    channel: 'org/b',
    replyCount: 1,
    lastAt: NOW - 5,
  }]));
  page.mount(t.frame);
  api.get.mockClear();
  let resolveHistory!: (v: unknown) => void;
  api.get.mockImplementationOnce(() => new Promise((res) => { resolveHistory = res; }));

  await show(answer([
    message('rel-a', { thread_id: 'release', repo: 'org/a', subject: 'Release A', body: 'Wrong repo body', created_at: NOW - 10 }),
  ]), { repo: '', params: {} });

  $('[data-saved-thread="release"]').click();
  await tick();
  expect(api.get).toHaveBeenCalledWith('/api/messages?thread_id=release&repo=org%2Fb&include_total=false&include_expired=true&preserve_root=true&limit=200');
  expect($('#msgThread').textContent).not.toContain('Wrong repo body');

  resolveHistory({ messages: [] });
  await tick();
  expect($('#msgThread').textContent).not.toContain('Wrong repo body');
  expect($('#msgThread').textContent).toContain('Thread not found');
});

test('releases automatic reply recipient after sending without overriding manual edits', async () => {
  api.get.mockResolvedValueOnce({
    messages: [message('t1', { from_agent_id: 'agent-1', body: 'First', created_at: NOW - 20 })],
  });
  await show(answer([
    message('t1', { from_agent_id: 'agent-1', body: 'First', created_at: NOW - 20 }),
  ]), { params: { thread_id: 't1' } });
  expect($<HTMLInputElement>('#msgReplyTo').value).toBe('agent-1');

  await setVal('msgReplyBody', 'First reply');
  api.post.mockResolvedValueOnce({ delivery_mode: 'piggyback' });
  api.batch.mockResolvedValueOnce(answer([
    message('t1', { from_agent_id: 'agent-1', body: 'First', created_at: NOW - 20 }),
    message('t1-r2', { thread_id: 't1', from_agent_id: 'agent-2', body: 'Follow-up', created_at: NOW - 5 }),
  ]));
  api.get.mockResolvedValueOnce({
    messages: [
      message('t1', { from_agent_id: 'agent-1', body: 'First', created_at: NOW - 20 }),
      message('t1-r2', { thread_id: 't1', from_agent_id: 'agent-2', body: 'Follow-up', created_at: NOW - 5 }),
    ],
  });
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  await tick();
  expect($<HTMLInputElement>('#msgReplyTo').value).toBe('agent-2');
});

test('keeps legacy ID-only pin unresolved on partial feed refresh, migrates only after complete discovery, and removes by exact key', async () => {
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify(['t-legacy']));
  page.mount(t.frame);
  await show(answer([
    message('t-legacy', { repo: 'org/legacy', subject: 'Migrated pin', created_at: NOW - 10 }),
  ]), { repo: '', params: {} });

  // Capped feed alone MUST NOT migrate the ID-only string pin to org/legacy yet.
  expect($$('[data-saved-thread="t-legacy"]')).toHaveLength(1);
  expect(JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]')).toEqual(['t-legacy']);

  // Clicking the saved pin runs complete fleet-wide discovery; once it proves only org/legacy
  // exists, the pin migrates to org/legacy and Unpin removes it cleanly.
  api.get.mockResolvedValueOnce({
    messages: [message('t-legacy', { repo: 'org/legacy', subject: 'Migrated pin', created_at: NOW - 10 })],
    has_more: false,
  });
  $('[data-saved-thread="t-legacy"]').click();
  await vi.waitFor(() => {
    const migrated = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
    expect(migrated.some((p: any) => p && p.id === 't-legacy' && p.repo === 'org/legacy')).toBe(true);
  });
  $('[aria-label="Unpin Migrated pin"]').click();
  await tick();
  expect($$('[data-saved-thread="t-legacy"]')).toHaveLength(0);
});

test('preserves saved pin repo when unscoped feed only contains same ID in another repo', async () => {
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([{
    id: 'release',
    subject: 'Release B',
    channel: 'org/b',
    replyCount: 2,
    lastAt: NOW - 5,
  }]));
  page.mount(t.frame);
  await show(answer([
    message('rel-a', { thread_id: 'release', repo: 'org/a', subject: 'Release A', created_at: NOW - 1 }),
  ]), { repo: '', params: {} });

  const pinText = $('[data-saved-thread="release"]').textContent || '';
  expect(pinText).toContain('Release B');
  expect(pinText).toContain('org/b');
  expect(pinText).not.toContain('org/a');
});

test('normalizes repository aliases before rejecting rootless thread replies', async () => {
  const overview = {
    repos_list: [{
      name: 'alias-a',
      github_repo: 'org/a',
      aliases: ['a', 'legacy/a'],
      lookup_keys: ['alias-a', 'org/a', 'a', 'legacy/a'],
    }],
  };
  api.get.mockResolvedValueOnce({
    messages: [
      message('r1', { thread_id: 'syn-alias', repo: 'legacy/a', from_agent_id: 'agent-a', body: 'First', created_at: NOW - 20 }),
      message('r2', { thread_id: 'syn-alias', repo: 'org/a', from_agent_id: 'agent-a', body: 'Second', created_at: NOW - 10 }),
    ],
  });
  await show(answer([]), { overview, repo: 'org/a', params: { thread_id: 'syn-alias' } });
  await setVal('msgReplyBody', 'Reply on canonical alias');
  api.post.mockResolvedValueOnce({ delivery_mode: 'piggyback' });
  api.batch.mockResolvedValueOnce(answer([]));
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  expect(api.post).toHaveBeenCalledWith('/api/messages', expect.objectContaining({
    thread_id: 'syn-alias',
    body: 'Reply on canonical alias',
  }));
});

test('resolves repository aliases in channel construction and channel filtering', async () => {
  const overview = {
    repos_list: [{
      name: 'tree-db/treedb-strategy',
      github_repo: 'tree-db/treedb-strategy',
      aliases: ['snissn/treedb-strategy'],
      lookup_keys: ['tree-db/treedb-strategy', 'snissn/treedb-strategy'],
    }],
  };
  const resolveRepo = buildRepoResolver(overview);
  const msgs = [
    message('alias-root', { repo: 'snissn/treedb-strategy', subject: 'Alias-only thread', created_at: NOW - 20 }),
    message('alias-rep', { thread_id: 'alias-root', repo: 'snissn/treedb-strategy', body: 'Alias reply', created_at: NOW - 10 }),
    message('other-root', { repo: 'tree-db/other', subject: 'Other repo', created_at: NOW - 5 }),
  ];

  const channels = buildChannels(msgs, '', resolveRepo);
  expect(channels.map((c) => [c.id, c.count])).toEqual([
    ['#all', 3],
    ['#broadcasts', 0],
    ['tree-db/treedb-strategy', 2],
    ['tree-db/other', 1],
  ]);

  const threads = groupThreads(msgs, resolveRepo);
  const aliasThread = threads.find((th) => th.id === 'alias-root');
  expect(aliasThread?.channel).toBe('tree-db/treedb-strategy');

  const filtered = filterThreads(threads, {
    channel: 'tree-db/treedb-strategy',
    dmAgent: '',
    sender: '',
    priority: 'all',
    query: '',
  }, resolveRepo);
  expect(filtered.map((th) => th.id)).toEqual(['alias-root']);

  // Page integration: selecting the canonical repo channel sends repo=... to the server
  // and retains the alias-only thread returned by the resolver.
  const mockRepoFeed = (source: typeof msgs) => (reqs: Array<{ id: string; path: string }>) => {
    const req = reqs.find((r) => r.id === 'messages');
    const url = new URL(req?.path || '/api/messages', 'http://localhost');
    const wantRepo = url.searchParams.get('repo') || '';
    const matched = wantRepo
      ? source.filter((m) => resolveRepo(String((m as Record<string, unknown>).repo || '')).toLowerCase() === resolveRepo(wantRepo).toLowerCase())
      : source;
    return Promise.resolve(answer(matched));
  };
  api.batch.mockImplementation(mockRepoFeed(msgs));
  await page.refresh(at({ overview, repo: '', params: {} }));
  await tick();
  const chanBtn = $('[data-channel="tree-db/treedb-strategy"]');
  expect(chanBtn).toBeTruthy();
  chanBtn.click();
  await tick();
  expect($('#msgFeed').textContent).toContain('Alias-only thread');
  expect($('#msgFeed').textContent).not.toContain('Other repo');
});

test('canonicalizes pin state and pre-existing alias-keyed pins for alias-backed threads', async () => {
  const overview = {
    repos_list: [{
      name: 'tree-db/treedb-strategy',
      github_repo: 'tree-db/treedb-strategy',
      aliases: ['snissn/treedb-strategy'],
      lookup_keys: ['tree-db/treedb-strategy', 'snissn/treedb-strategy'],
    }],
  };
  const aliasRoot = message('alias-pin-1', {
    repo: 'snissn/treedb-strategy',
    subject: 'Alias pinned thread',
    body: 'Body text',
    created_at: NOW - 20,
  });

  // 1. Pinning an alias-backed thread marks both feed row and open thread panel as pinned.
  api.get.mockResolvedValueOnce({ messages: [aliasRoot] });
  await show(answer([aliasRoot]), { overview, repo: '', params: { thread_id: 'alias-pin-1' } });
  const feedPinBtn = $('[data-pin-thread="alias-pin-1"]');
  expect(feedPinBtn.getAttribute('aria-pressed')).toBe('false');
  feedPinBtn.click();
  await tick();
  expect($('[data-pin-thread="alias-pin-1"]').getAttribute('aria-pressed')).toBe('true');
  const threadPinBtn = $('#msgThread button[aria-pressed]');
  expect(threadPinBtn).toBeTruthy();
  expect(threadPinBtn.getAttribute('aria-pressed')).toBe('true');
  expect($('[data-saved-thread="alias-pin-1"]').textContent).toContain('tree-db/treedb-strategy');

  // Unpinning from the feed clears it cleanly.
  $('[data-pin-thread="alias-pin-1"]').click();
  await tick();
  expect($('[data-pin-thread="alias-pin-1"]').getAttribute('aria-pressed')).toBe('false');
  expect($$('[data-saved-thread="alias-pin-1"]')).toHaveLength(0);

  // 2. Pre-existing alias-keyed pin in localStorage is recognized and canonicalized even outside feed.
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([{
    id: 'alias-old-1',
    subject: 'Pre-existing alias pin',
    channel: 'snissn/treedb-strategy',
    replyCount: 3,
    lastAt: NOW - 10,
  }]));
  page.mount(t.frame);
  await show(answer([aliasRoot]), { overview, repo: '', params: {} });
  expect($('[data-saved-thread="alias-old-1"]').textContent).toContain('tree-db/treedb-strategy');
  expect($('[data-saved-thread="alias-old-1"]').textContent).not.toContain('snissn/treedb-strategy');
});

test('keeps stable canonical channel IDs across message ordering, repo-chip clicks, and pin collision merges', async () => {
  const overview = {
    repos_list: [{
      name: 'Tree-DB/Project',
      github_repo: 'Tree-DB/Project',
      aliases: ['legacy/project'],
      lookup_keys: ['tree-db/project', 'legacy/project'],
    }],
  };
  const resolveRepo = buildRepoResolver(overview);
  const canonicalMsg = message('m-canon', { repo: 'Tree-DB/Project', subject: 'Canonical msg', created_at: NOW - 30 });
  const aliasMsg = message('m-alias', { repo: 'legacy/project', subject: 'Alias msg', created_at: NOW - 10 });

  // 1. Channel ID stays canonical lowercase regardless of message order while preserving mixed-case label.
  const chCanonFirst = buildChannels([canonicalMsg, aliasMsg], '', resolveRepo).find((c) => c.kind === 'repo');
  const chAliasFirst = buildChannels([aliasMsg, canonicalMsg], '', resolveRepo).find((c) => c.kind === 'repo');
  expect(chCanonFirst?.id).toBe('tree-db/project');
  expect(chAliasFirst?.id).toBe('tree-db/project');
  expect(chCanonFirst?.label).toBe('Tree-DB/Project');
  expect(chAliasFirst?.label).toBe('Tree-DB/Project');

  // 2. Clicking an alias-backed message repo chip selects the matching canonical sidebar channel.
  await show(answer([aliasMsg]), { overview, repo: '', params: {} });
  const repoChip = $$('#msgFeed button').find((b) => (b.textContent || '').includes('legacy/project'));
  expect(repoChip).toBeTruthy();
  repoChip!.click();
  await tick();
  expect($('[data-channel="tree-db/project"]').getAttribute('aria-pressed')).toBe('true');

  // 3. Colliding alias + canonical saved pins retain max replyCount and lastAt regardless of order.
  for (const entries of [
    [
      { id: 'm-alias', subject: 'Alias pin', channel: 'legacy/project', replyCount: 10, lastAt: NOW + 1000 },
      { id: 'm-alias', subject: 'Canon pin', channel: 'tree-db/project', replyCount: 1, lastAt: NOW - 500 },
    ],
    [
      { id: 'm-alias', subject: 'Canon pin', channel: 'tree-db/project', replyCount: 1, lastAt: NOW - 500 },
      { id: 'm-alias', subject: 'Alias pin', channel: 'legacy/project', replyCount: 10, lastAt: NOW + 1000 },
    ],
  ]) {
    page.unmount();
    localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify(entries));
    page.mount(t.frame);
    await show(answer([aliasMsg]), { overview, repo: '', params: {} });
    const saved = $$('[data-saved-thread="m-alias"]');
    expect(saved).toHaveLength(1);
    expect(saved[0].textContent).toContain('10r');
  }
});

test('distinguishes #-prefixed repository aliases from special channels when pinning', async () => {
  const overview = {
    repos_list: [{
      name: 'org/project',
      github_repo: 'org/project',
      aliases: ['#legacy'],
      lookup_keys: ['org/project', '#legacy'],
    }],
  };
  const hashAliasRoot = message('hash-root', {
    repo: '#legacy',
    subject: 'Hash alias thread',
    body: 'Body',
    created_at: NOW - 15,
  });
  api.get.mockResolvedValueOnce({ messages: [hashAliasRoot] });
  await show(answer([hashAliasRoot]), { overview, repo: '', params: { thread_id: 'hash-root' } });

  const pinBtn = $('[data-pin-thread="hash-root"]');
  expect(pinBtn.getAttribute('aria-pressed')).toBe('false');
  pinBtn.click();
  await tick();
  expect($('[data-pin-thread="hash-root"]').getAttribute('aria-pressed')).toBe('true');
  expect($('#msgThread button[aria-pressed]').getAttribute('aria-pressed')).toBe('true');
});

test('resolves #all and #broadcasts repository aliases before synthetic channels across cards, openThread, and storage boundary', async () => {
  const overview = {
    repos_list: [{
      name: 'org/special',
      github_repo: 'org/special',
      aliases: ['#all'],
      lookup_keys: ['org/special', '#all'],
    }],
  };
  const specialMsg = message('t-hash-all', {
    repo: '#all',
    subject: 'Alias named #all',
    body: 'Body text',
    created_at: NOW - 15,
  });

  // 1. Feed card and openThread resolve '#all' alias to 'org/special' before treating it as synthetic.
  api.get.mockClear();
  api.get.mockResolvedValue({ messages: [specialMsg] });
  await show(answer([specialMsg]), { overview, repo: '', params: {} });

  $('[data-pin-thread="t-hash-all"]').click();
  await tick();
  expect($('[data-pin-thread="t-hash-all"]').getAttribute('aria-pressed')).toBe('true');
  expect($('[data-saved-thread="t-hash-all"]').textContent).toContain('org/special');

  $('[data-open-thread="t-hash-all"]').click();
  await tick();
  expect(api.get).toHaveBeenCalledWith(
    '/api/messages?thread_id=t-hash-all&repo=org%2Fspecial&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  expect($('#msgThread button[aria-pressed]').getAttribute('aria-pressed')).toBe('true');

  // 2. Storage boundary preserves both legacy '#broadcasts' and legacy '#all' pins with the
  // same thread ID when overview maps alias '#all' -> 'org/special': '#all' stays ambiguous
  // (never silently migrated to 'org/special' without discovery), while unclaimed '#broadcasts'
  // resolves to repositoryless (no_repo=true).
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([
    { id: 'shared-id', subject: 'Broadcast entry', channel: '#broadcasts', replyCount: 2, lastAt: NOW - 20 },
    { id: 'shared-id', subject: 'Legacy #all entry', channel: '#all', replyCount: 5, lastAt: NOW - 10 },
  ]));
  page.mount(t.frame);
  api.get.mockClear();

  // First render before overview arrives: neither legacy entry is discarded.
  await show(answer([]), { overview: undefined, repo: '', params: {} });
  expect($$('[data-saved-thread="shared-id"]')).toHaveLength(2);

  // Overview arrives with '#all' alias -> 'org/special': legacy '#all' entry MUST stay
  // unresolved (no repo persisted), while unclaimed '#broadcasts' resolves to repo: ''.
  await show(answer([]), { overview, repo: '', params: {} });
  const savedButtons = $$('[data-saved-thread="shared-id"]');
  expect(savedButtons).toHaveLength(2);
  const storedAfterOverview = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(storedAfterOverview.some((p: any) => p.subject === 'Legacy #all entry' && p.repo === undefined && p.channel === '#all')).toBe(true);
  expect(storedAfterOverview.some((p: any) => p.subject === 'Broadcast entry' && p.repo === '' && p.channel === '#broadcasts')).toBe(true);

  // Clicking the ambiguous legacy '#all' pin runs fleet-wide discovery (NOT &repo=org%2Fspecial),
  // while clicking the resolved '#broadcasts' pin fetches with &no_repo=true.
  api.get.mockClear();
  const ambigAllBtn = savedButtons.find((b) => (b.textContent || '').includes('Legacy #all entry'))!;
  const broadcastBtn = savedButtons.find((b) => (b.textContent || '').includes('Broadcast entry'))!;
  ambigAllBtn.click();
  await tick();
  expect(api.get).toHaveBeenCalledWith(
    '/api/messages?thread_id=shared-id&discover_repos=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  api.get.mockClear();
  broadcastBtn.click();
  await tick();
  expect(api.get).toHaveBeenCalledWith(
    '/api/messages?thread_id=shared-id&no_repo=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
});

test('keeps explicit empty-repo pins out of repository threads and opens them with no_repo=true under shell repo scope', async () => {
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([
    { id: 'release', subject: 'Empty repo broadcast', repo: '', channel: '#broadcasts', replyCount: 2, lastAt: NOW - 20 },
  ]));
  page.mount(t.frame);
  api.get.mockClear();
  api.get.mockResolvedValueOnce({
    messages: [message('rel-empty', { thread_id: 'release', from_agent_id: 'owner', body: 'Fleet broadcast body', created_at: NOW - 15 })],
  });

  // Even when the feed contains a same-ID thread in org/a AND shell repo is org/a,
  // the explicit repo: '' pin must NOT merge into org/a and must open with no_repo=true.
  await show(answer([
    message('rel-a', { thread_id: 'release', repo: 'org/a', subject: 'Org A release', body: 'Wrong repo body', created_at: NOW - 5 }),
  ]), { repo: 'org/a', params: {} });

  const savedPins = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(savedPins).toHaveLength(1);
  expect(savedPins[0]).toMatchObject({ id: 'release', repo: '', channel: '#broadcasts', subject: 'Empty repo broadcast' });

  $('[data-saved-thread="release"]').click();
  await tick();
  expect(api.get).toHaveBeenCalledWith(
    '/api/messages?thread_id=release&no_repo=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  expect($('#msgThread').textContent).toContain('Fleet broadcast body');
  expect($('#msgThread').textContent).not.toContain('Wrong repo body');
});

test('gives literal #all repository distinct channel ID, filtering, composer targeting, and preserves ambiguous legacy pins', async () => {
  const overview = {
    repos_list: [{
      name: '#all',
      github_repo: 'org/literal-hash-all',
      aliases: [],
      lookup_keys: ['#all', 'org/literal-hash-all'],
    }],
  };
  const resolveRepo = buildRepoResolver(overview);
  const literalMsg = message('m-lit', { repo: '#all', subject: 'Literal #all repo msg', created_at: NOW - 20 });
  const otherMsg = message('m-other', { repo: 'org/other', subject: 'Other repo msg', created_at: NOW - 10 });

  // 1. buildChannels gives the literal '#all' repo a distinct channel ID ('repo:#all').
  const chans = buildChannels([literalMsg, otherMsg], '', resolveRepo);
  expect(chans.map((c) => [c.id, c.kind])).toEqual([
    ['#all', 'all'],
    ['#broadcasts', 'broadcasts'],
    ['org/other', 'repo'],
    ['repo:#all', 'repo'],
  ]);

  // 2. Filtering and composer targeting distinguish 'repo:#all' from synthetic '#all'.
  const threads = groupThreads([literalMsg, otherMsg], resolveRepo);
  expect(filterThreads(threads, { channel: 'repo:#all', dmAgent: '', sender: '', priority: 'all', query: '' }, resolveRepo).map((x) => x.id))
    .toEqual(['m-lit']);
  expect(composerTargetFor('repo:#all', '', '')).toEqual({ to: '*', repo: '#all', label: '#all' });

  // 3. Page integration: clicking the repo channel filters strictly to '#all' repo and sends repo:'#all' in fleet view.
  api.batch.mockImplementation((reqs: Array<{ id: string; path: string }>) => {
    const req = reqs.find((r) => r.id === 'messages');
    const url = new URL(req?.path || '/api/messages', 'http://localhost');
    const wantRepo = url.searchParams.get('repo') || '';
    const matched = wantRepo
      ? [literalMsg, otherMsg].filter((m) => (String((m as Record<string, unknown>).repo || '')) === wantRepo)
      : [literalMsg, otherMsg];
    return Promise.resolve(answer(matched));
  });
  await page.refresh(at({ overview, repo: '', params: {} }));
  await tick();
  $('[data-channel="repo:#all"]').click();
  await tick();
  expect($$('[data-thread-card]').map((el) => el.dataset.threadCard)).toEqual(['m-lit']);
  await setVal('msgBody', 'Message for literal #all repo');
  api.post.mockResolvedValueOnce({ delivery_mode: 'queued' });
  $('#msgComposer').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  expect(api.post).toHaveBeenLastCalledWith('/api/messages', expect.objectContaining({
    body: 'Message for literal #all repo',
    repo: '#all',
  }));

  // 4. With overview loaded and the literal '#all' repo thread OUTSIDE the feed window,
  // an ambiguous legacy pin { id: 't-ambig', channel: '#all' } (without repo) is NOT rewritten
  // to repo:'' and stays distinct from an explicitly repositoryless pin { id: 't-ambig', repo: '', channel: '#all' }.
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([
    { id: 't-ambig', subject: 'Legacy ambiguous pin', channel: '#all', replyCount: 4, lastAt: NOW - 10 },
    { id: 't-ambig', subject: 'Explicit empty-repo pin', repo: '', channel: '#all', replyCount: 1, lastAt: NOW - 20 },
  ]));
  page.mount(t.frame);
  await show(answer([otherMsg]), { overview, repo: '', params: {} });

  const ambigBtns = $$('[data-saved-thread="t-ambig"]');
  expect(ambigBtns).toHaveLength(2);
  const persisted = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(persisted).toHaveLength(2);
  expect(persisted.some((p: any) => p.subject === 'Legacy ambiguous pin' && p.repo === undefined)).toBe(true);
  expect(persisted.some((p: any) => p.subject === 'Explicit empty-repo pin' && p.repo === '')).toBe(true);
});

test('preserves unresolved legacy ID-only pins across saves, disables pinning while unscoped thread is unresolved, and keeps reply drafts bound cleanly', async () => {
  // 1. Saving an unrelated pin preserves an unresolved string-only legacy pin as a string across reload.
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify(['unresolved-legacy-id']));
  page.mount(t.frame);
  await show(answer([
    message('other-1', { repo: 'org/a', subject: 'Other thread', created_at: NOW - 10 }),
  ]), { repo: '', params: {} });

  $('[data-pin-thread="other-1"]').click();
  await tick();
  const afterSave = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(afterSave).toContain('unresolved-legacy-id');

  // Reloading does NOT bind the string-only pin from a partial feed alone — it migrates
  // only once opened and proven unique by complete fleet-wide discovery.
  page.unmount();
  page.mount(t.frame);
  await show(answer([
    message('unresolved-legacy-id', { repo: 'org/b', subject: 'Later loaded thread', created_at: NOW - 5 }),
  ]), { repo: '', params: {} });
  expect(JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]')).toContain('unresolved-legacy-id');
  api.get.mockResolvedValueOnce({
    messages: [message('unresolved-legacy-id', { repo: 'org/b', subject: 'Later loaded thread', created_at: NOW - 5 })],
    has_more: false,
  });
  $('[data-saved-thread="unresolved-legacy-id"]').click();
  await vi.waitFor(() => {
    const migrated = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
    expect(migrated.some((p: any) => p && p.id === 'unresolved-legacy-id' && p.repo === 'org/b')).toBe(true);
  });

  // 2. While an unscoped deep link is loading without a feed row, Pin is disabled so it cannot persist repo: ''.
  localStorage.clear();
  page.unmount();
  page.mount(t.frame);
  let resolveLoading!: (v: unknown) => void;
  api.get.mockImplementationOnce(() => new Promise((res) => { resolveLoading = res; }));
  await show(answer([]), { repo: '', params: { thread_id: 'pending-deep' } });
  const pinBtn = $<HTMLButtonElement>('[data-thread-pin]');
  expect(pinBtn.disabled).toBe(true);
  pinBtn.click();
  await tick();
  expect(localStorage.getItem(PINNED_STORAGE_KEY)).toBeNull();

  // If unscoped history returns multiple distinct repositories, require user disambiguation before replies/pinning.
  resolveLoading({
    messages: [
      message('m-a', { thread_id: 'pending-deep', repo: 'org/a', from_agent_id: 'agent-a', body: 'Repo A', created_at: NOW - 10 }),
      message('m-b', { thread_id: 'pending-deep', repo: 'org/b', from_agent_id: 'agent-b', body: 'Repo B', created_at: NOW - 5 }),
    ],
  });
  await tick();
  expect($('[data-ambiguous-repos]')).toBeTruthy();
  expect($('#msgThreadReplyForm')).toBeNull();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(true);

  // Choosing org/a scopes the thread and enables reply/pin.
  api.get.mockResolvedValueOnce({
    messages: [message('m-a', { thread_id: 'pending-deep', repo: 'org/a', from_agent_id: 'agent-a', body: 'Repo A', created_at: NOW - 10 })],
  });
  $('[data-choose-repo="org/a"]').click();
  await tick();
  expect($('#msgThreadReplyForm')).toBeTruthy();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(false);

  // 3. Overview resolving an alias preserves an in-progress reply draft in ThreadPanel.
  const aliasOverview = {
    repos_list: [{
      name: 'org/canonical',
      github_repo: 'org/canonical',
      aliases: ['legacy/alias'],
      lookup_keys: ['org/canonical', 'legacy/alias'],
    }],
  };
  api.get.mockResolvedValue({
    messages: [message('alias-th', { repo: 'legacy/alias', from_agent_id: 'agent-a', body: 'Hello', created_at: NOW - 15 })],
  });
  await show(answer([
    message('alias-th', { repo: 'legacy/alias', from_agent_id: 'agent-a', body: 'Hello', created_at: NOW - 15 }),
  ]), { overview: undefined, repo: 'legacy/alias', params: { thread_id: 'alias-th' } });
  await setVal('msgReplyBody', 'In-progress draft before overview');
  await setVal('msgReplyPriority', 'urgent', 'change');

  // Overview arrives mapping legacy/alias -> org/canonical: draft & priority MUST survive.
  await show(answer([
    message('alias-th', { repo: 'legacy/alias', from_agent_id: 'agent-a', body: 'Hello', created_at: NOW - 15 }),
  ]), { overview: aliasOverview, repo: 'legacy/alias', params: { thread_id: 'alias-th' } });
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('In-progress draft before overview');
  expect($<HTMLSelectElement>('#msgReplyPriority').value).toBe('urgent');

  // 4a. Unscoped deep link with a single repositoryless feed match MUST NOT auto-lock
  // before fleet-wide history completes: feed row renders as read-only preview while loading,
  // and if fleet-wide history reveals another repo with the same thread ID, show the picker.
  at({ overview: undefined, repo: '', params: {} });
  page.unmount();
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockResolvedValue({ messages: [] });
  let resolveDiscoveryConflict!: (v: unknown) => void;
  api.get.mockImplementationOnce(() => new Promise((res) => { resolveDiscoveryConflict = res; }));
  await show(answer([
    message('shared-th', { from_agent_id: 'agent-empty', body: 'Empty repo preview', created_at: NOW - 30 }),
  ]), { overview: undefined, repo: '', params: { thread_id: 'shared-th' } });
  expect($('#msgThread').textContent).toContain('Empty repo preview');
  expect($('[data-scope-pending]')).toBeTruthy();
  expect($('#msgThreadReplyForm')).toBeNull();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(true);
  expect(api.get).toHaveBeenCalledTimes(1);
  expect(api.get).toHaveBeenCalledWith(
    '/api/messages?thread_id=shared-th&discover_repos=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  resolveDiscoveryConflict({
    messages: [
      message('shared-th', { from_agent_id: 'agent-empty', body: 'Empty repo preview', created_at: NOW - 30 }),
      message('named-rep', { thread_id: 'shared-th', repo: 'org/other', from_agent_id: 'agent-other', body: 'Hidden named repo msg', created_at: NOW - 2 }),
    ],
    has_more: false,
  });
  await tick();
  expect($('[data-ambiguous-repos]')).toBeTruthy();
  expect($('#msgThreadReplyForm')).toBeNull();

  // 4b. Once complete non-truncated fleet-wide discovery confirms a single repositoryless thread,
  // it locks onto empty repo, enables reply/pin, sends no_repo=true on subsequent refreshes,
  // and keeps the reply draft intact.
  api.get.mockClear();
  api.get.mockResolvedValueOnce({
    messages: [
      message('unique-empty', { from_agent_id: 'agent-empty', body: 'Empty repo msg', created_at: NOW - 30 }),
    ],
    has_more: false,
  });
  await show(answer([
    message('unique-empty', { from_agent_id: 'agent-empty', body: 'Empty repo msg', created_at: NOW - 30 }),
  ]), { overview: undefined, repo: '', params: { thread_id: 'unique-empty' } });
  await tick();
  expect(api.get).toHaveBeenCalledTimes(1);
  expect(api.get).toHaveBeenCalledWith(
    '/api/messages?thread_id=unique-empty&discover_repos=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  await setVal('msgReplyBody', 'Reply meant for empty repo');
  expect($('#msgThread').textContent).toContain('Empty repo msg');
  api.post.mockResolvedValueOnce({ delivery_mode: 'queued' });
  api.get.mockResolvedValueOnce({
    messages: [
      message('unique-empty', { from_agent_id: 'agent-empty', body: 'Empty repo msg', created_at: NOW - 30 }),
    ],
    has_more: false,
  });
  api.batch.mockResolvedValueOnce(answer([
    message('unique-empty', { from_agent_id: 'agent-empty', body: 'Empty repo msg', created_at: NOW - 30 }),
  ]));
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  await tick();
  expect(api.get).toHaveBeenLastCalledWith(
    '/api/messages?thread_id=unique-empty&no_repo=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  const lastPost = api.post.mock.calls.at(-1)?.[1] as Record<string, unknown>;
  expect(lastPost.body).toBe('Reply meant for empty repo');
  expect(lastPost.repo).toBeUndefined();

  // 5. Subsequent feed refresh removing the repositoryless thread and introducing another repo's
  // thread with the same ID must NOT switch the open conversation or redirect an active draft.
  await setVal('msgReplyBody', 'Draft locked across feed refresh');
  await show(answer([
    message('named-only', { thread_id: 'unique-empty', repo: 'org/other', from_agent_id: 'agent-other', body: 'Replacement named repo msg', created_at: NOW - 1 }),
  ]), { overview: undefined, repo: '', params: { thread_id: 'unique-empty' } });
  expect($('#msgThread').textContent).toContain('Empty repo msg');
  expect($('#msgThread').textContent).not.toContain('Replacement named repo msg');
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Draft locked across feed refresh');

  // 6a. Single-request server-side discovery (`discover_repos=true&include_total=false`)
  // finds older repositories BEYOND the 200-message page via `repo_samples` in ONE request:
  // page 0 is full of org/a (has_more: true), repo_samples also contains an older message
  // in org/b -> picker offers BOTH org/a and org/b with zero serial offset rescans!
  api.get.mockClear();
  api.get.mockResolvedValueOnce({
    messages: Array.from({ length: 200 }, (_, i) => (
      message(`pa-${i}`, { thread_id: 'multi-page-th', repo: 'org/a', from_agent_id: 'agent-a', body: `A ${i}`, created_at: NOW - 200 + i })
    )),
    repo_samples: [
      message('pa-199', { thread_id: 'multi-page-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'A 199', created_at: NOW - 1 }),
      message('pb-old', { thread_id: 'multi-page-th', repo: 'org/b', from_agent_id: 'agent-b', body: 'Older repo B', created_at: NOW - 500 }),
    ],
    repo_discovery_complete: true,
    has_more: true,
  });
  await show(answer([]), { overview: undefined, repo: '', params: { thread_id: 'multi-page-th' } });
  await tick();
  expect(api.get).toHaveBeenCalledTimes(1);
  expect(api.get).toHaveBeenCalledWith(
    '/api/messages?thread_id=multi-page-th&discover_repos=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  expect($('[data-ambiguous-repos]')).toBeTruthy();
  expect($('[data-choose-repo="org/a"]')).toBeTruthy();
  expect($('[data-choose-repo="org/b"]')).toBeTruthy();
  expect($('#msgThreadReplyForm')).toBeNull();
  api.get.mockResolvedValueOnce({
    messages: [message('pb-old', { thread_id: 'multi-page-th', repo: 'org/b', from_agent_id: 'agent-b', body: 'Older repo B', created_at: NOW - 500 })],
    has_more: false,
    total: 1,
  });
  $('[data-choose-repo="org/b"]').click();
  await tick();
  expect(api.get).toHaveBeenLastCalledWith(
    '/api/messages?thread_id=multi-page-th&repo=org%2Fb&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  expect($('#msgThreadReplyForm')).toBeTruthy();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(false);

  // 6b. Incomplete server-side discovery (`repo_discovery_complete: false`) still
  // requires explicit repository confirmation before enabling replies/pin.
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('part-1', { thread_id: 'partial-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'Still truncated', created_at: NOW - 5 })],
    repo_samples: [message('part-1', { thread_id: 'partial-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'Still truncated', created_at: NOW - 5 })],
    repo_discovery_complete: false,
    has_more: true,
  });
  await show(answer([]), { overview: undefined, repo: '', params: { thread_id: 'partial-th' } });
  await tick();
  expect($('[data-ambiguous-repos]')).toBeTruthy();
  expect($('#msgThreadReplyForm')).toBeNull();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(true);
  api.get.mockReset();
  api.get.mockResolvedValue({ messages: [] });
  api.get.mockResolvedValueOnce({
    messages: [message('part-1', { thread_id: 'partial-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'Still truncated', created_at: NOW - 5 })],
    has_more: false,
    total: 1,
  });
  $('[data-choose-repo="org/a"]').click();
  await tick();
  expect($('#msgThreadReplyForm')).toBeTruthy();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(false);

  // 6c. Explicit has_more: false on a full 200-message page resolves immediately (not treated as partial).
  const full200 = Array.from({ length: 200 }, (_, i) => (
    message(`full-${i}`, { thread_id: 'exact-200', repo: 'org/a', from_agent_id: 'agent-a', body: `Row ${i}`, created_at: NOW - 200 + i })
  ));
  api.get.mockResolvedValue({ messages: full200, has_more: false, total: 200 });
  await show(answer([]), { overview: undefined, repo: '', params: { thread_id: 'exact-200' } });
  expect($('[data-ambiguous-repos]')).toBeNull();
  expect($('#msgThreadReplyForm')).toBeTruthy();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(false);

  // 7. Ambiguous legacy '#all' pin stays unresolved even when BOTH a repositoryless thread
  // and a literal '#all' repo thread with the same ID are visible in the feed, AND opening it
  // while a shell repository is selected still discovers fleet-wide without inheriting shell repo.
  const literalOverview = {
    repos_list: [{
      name: '#all',
      github_repo: 'org/literal-all',
      aliases: [],
      lookup_keys: ['#all', 'org/literal-all'],
    }],
  };
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([
    { id: 'both-id', subject: 'Ambiguous legacy #all', channel: '#all', replyCount: 3, lastAt: NOW - 10 },
  ]));
  page.mount(t.frame);
  await show(answer([
    message('both-empty', { thread_id: 'both-id', subject: 'Empty repo thread', created_at: NOW - 20 }),
    message('both-lit', { thread_id: 'both-id', repo: '#all', subject: 'Literal #all thread', created_at: NOW - 5 }),
  ]), { overview: literalOverview, repo: '', params: {} });
  const afterBoth = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(afterBoth).toHaveLength(1);
  expect(afterBoth[0].repo).toBeUndefined();
  expect(afterBoth[0].channel).toBe('#all');

  // Switch shell scope to org/shell and click the ambiguous saved pin: must fetch fleet-wide
  // (no &repo=org%2Fshell) and present disambiguation chooser instead of auto-selecting org/shell.
  api.get.mockClear();
  api.get.mockResolvedValueOnce({
    messages: [
      message('both-empty', { thread_id: 'both-id', subject: 'Empty repo thread', created_at: NOW - 20 }),
      message('both-lit', { thread_id: 'both-id', repo: '#all', subject: 'Literal #all thread', created_at: NOW - 5 }),
    ],
    has_more: false,
  });
  await show(answer([
    message('both-shell', { thread_id: 'both-id', repo: 'org/shell', subject: 'Shell repo thread', created_at: NOW - 1 }),
  ]), { overview: literalOverview, repo: 'org/shell', params: {} });
  $('[data-saved-thread="both-id"]').click();
  await vi.waitFor(() => {
    expect(api.get).toHaveBeenCalledWith(
      '/api/messages?thread_id=both-id&discover_repos=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
    );
    expect($('[data-ambiguous-repos]')).toBeTruthy();
  });
  expect($('#msgThreadReplyForm')).toBeNull();

  // 8. Legacy ID-only string pin stays unresolved when the fleet feed contains the same thread ID
  // in two repositories; pinning the repositoryless card MUST create a scoped empty-repo pin
  // WITHOUT deleting the unresolved string pin, and clicking the string pin opens the picker.
  at({ overview: undefined, repo: '', params: {} });
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify(['colliding-legacy-id']));
  page.mount(t.frame);
  api.get.mockClear();
  api.get.mockResolvedValueOnce({
    messages: [
      message('col-empty', { thread_id: 'colliding-legacy-id', subject: 'Collision Empty', created_at: NOW - 10 }),
      message('col-b', { thread_id: 'colliding-legacy-id', repo: 'org/b', subject: 'Collision B', created_at: NOW - 5 }),
    ],
    has_more: false,
  });
  await show(answer([
    message('col-empty', { thread_id: 'colliding-legacy-id', subject: 'Collision Empty', created_at: NOW - 10 }),
    message('col-b', { thread_id: 'colliding-legacy-id', repo: 'org/b', subject: 'Collision B', created_at: NOW - 5 }),
  ]), { overview: undefined, repo: '', params: {} });
  // Must NOT have migrated to empty or org/b!
  expect(JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]')).toEqual(['colliding-legacy-id']);
  // Pinning the repositoryless thread card creates an explicit repo: '' pin while keeping 'colliding-legacy-id'!
  const emptyCardPin = $$('[data-pin-thread="colliding-legacy-id"]')[1];
  expect(emptyCardPin.getAttribute('aria-pressed')).toBe('false');
  emptyCardPin.click();
  await tick();
  const afterPinEmpty = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(afterPinEmpty).toContain('colliding-legacy-id');
  expect(afterPinEmpty.some((p: any) => p && typeof p === 'object' && p.id === 'colliding-legacy-id' && p.repo === '')).toBe(true);
  // Clicking the unresolved legacy string pin opens fleet-wide discovery and shows the picker.
  const legacySavedBtn = $$('[data-saved-thread="colliding-legacy-id"]').find((el) => (el.textContent || '').includes('colliding-legacy-id'))!;
  legacySavedBtn.click();
  await tick();
  expect(api.get).toHaveBeenCalledWith(
    '/api/messages?thread_id=colliding-legacy-id&discover_repos=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  expect($('[data-ambiguous-repos]')).toBeTruthy();
  expect($('#msgThreadReplyForm')).toBeNull();

  // 9. Revisiting a previously opened unscoped deep link within the same mounted page MUST
  // revalidate fleet-wide discovery instead of reusing stale cached `any:` history (catching
  // both new replies and newly colliding repositories).
  api.get.mockClear();
  api.get.mockResolvedValueOnce({
    messages: [message('revisit-th', { from_agent_id: 'agent-empty', body: 'Initial unique msg', created_at: NOW - 20 })],
    has_more: false,
  });
  await show(answer([
    message('revisit-th', { from_agent_id: 'agent-empty', body: 'Initial unique msg', created_at: NOW - 20 }),
  ]), { overview: undefined, repo: '', params: { thread_id: 'revisit-th' } });
  await tick();
  expect($('#msgThreadReplyForm')).toBeTruthy();

  // Navigate away from the thread, then revisit the same unscoped deep link while a 2nd repo now shares the ID.
  await show(answer([
    message('revisit-th', { from_agent_id: 'agent-empty', body: 'Initial unique msg', created_at: NOW - 20 }),
  ]), { overview: undefined, repo: '', params: {} });
  expect($('#msgThread')).toBeNull();
  api.get.mockClear();
  let resolveRevisit!: (v: unknown) => void;
  api.get.mockImplementationOnce(() => new Promise((res) => { resolveRevisit = res; }));
  await show(answer([
    message('revisit-th', { from_agent_id: 'agent-empty', body: 'Initial unique msg', created_at: NOW - 20 }),
  ]), { overview: undefined, repo: '', params: { thread_id: 'revisit-th' } });
  // Must stay in read-only preview until fresh discovery completes (no premature lock/cancel).
  expect($('[data-scope-pending]')).toBeTruthy();
  expect($('#msgThreadReplyForm')).toBeNull();
  expect(api.get).toHaveBeenCalledTimes(1);
  expect(api.get).toHaveBeenCalledWith(
    '/api/messages?thread_id=revisit-th&discover_repos=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  resolveRevisit({
    messages: [
      message('revisit-th', { from_agent_id: 'agent-empty', body: 'Initial unique msg', created_at: NOW - 20 }),
      message('revisit-other', { thread_id: 'revisit-th', repo: 'org/new', from_agent_id: 'agent-new', body: 'New colliding repo', created_at: NOW - 1 }),
    ],
    has_more: false,
  });
  await tick();
  expect($('[data-ambiguous-repos]')).toBeTruthy();
  expect($('#msgThreadReplyForm')).toBeNull();

  // 10. Unchanged 15s overview polls (new overview object reference with identical repo
  // mappings) MUST NOT cancel or restart an in-flight server-side discovery request.
  api.get.mockClear();
  let resolvePollDisc!: (v: unknown) => void;
  api.get.mockImplementationOnce(() => new Promise((res) => { resolvePollDisc = res; }));
  const mkPollOverview = () => ({
    repos_list: [{ name: 'org/a', github_repo: 'org/a', aliases: ['legacy/a'], lookup_keys: ['org/a', 'legacy/a'] }],
  });
  await show(answer([]), { overview: mkPollOverview(), repo: '', params: { thread_id: 'poll-multi' } });
  expect(api.get).toHaveBeenCalledTimes(1);
  // Simulate an AppShell 15s refresh delivering a new overview object with unchanged mappings.
  await show(answer([]), { overview: mkPollOverview(), repo: '', params: { thread_id: 'poll-multi' } });
  await tick();
  // Must NOT have restarted discovery (still exactly 1 single-pass server request).
  expect(api.get).toHaveBeenCalledTimes(1);
  expect(api.get).toHaveBeenCalledWith(
    '/api/messages?thread_id=poll-multi&discover_repos=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  resolvePollDisc({
    messages: Array.from({ length: 200 }, (_, i) => (
      message(`poll-a-${i}`, { thread_id: 'poll-multi', repo: 'org/a', from_agent_id: 'agent-a', body: `Poll A ${i}`, created_at: NOW - 200 + i })
    )),
    repo_samples: [
      message('poll-a-199', { thread_id: 'poll-multi', repo: 'org/a', from_agent_id: 'agent-a', body: 'Poll A 199', created_at: NOW - 1 }),
      message('poll-b-old', { thread_id: 'poll-multi', repo: 'org/b', from_agent_id: 'agent-b', body: 'Older repo B', created_at: NOW - 600 }),
    ],
    repo_discovery_complete: true,
    has_more: true,
  });
  await vi.waitFor(() => {
    expect($('[data-ambiguous-repos]')).toBeTruthy();
  });
  expect($('[data-choose-repo="org/a"]')).toBeTruthy();
  expect($('[data-choose-repo="org/b"]')).toBeTruthy();

  // 11. Single-page discovery retains raw repo keys and revalidates any automatic lock when
  // the overview alias map changes without losing the user's draft when they confirm org/a.
  api.get.mockReset();
  api.get.mockResolvedValue({ messages: [], has_more: false });
  api.get.mockResolvedValueOnce({
    messages: [
      message('al-a-1', { thread_id: 'alias-split-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'Org A 1', created_at: NOW - 10 }),
      message('al-b-old', { thread_id: 'alias-split-th', repo: 'legacy/b', from_agent_id: 'agent-b', body: 'Legacy B', created_at: NOW - 700 }),
    ],
    has_more: false,
    total: 2,
  });
  const aliasedOverview = {
    repos_list: [{
      name: 'org/a',
      github_repo: 'org/a',
      aliases: ['legacy/b'],
      lookup_keys: ['org/a', 'legacy/b'],
    }],
  };
  await show(answer([]), { overview: aliasedOverview, repo: '', params: { thread_id: 'alias-split-th' } });
  await vi.waitFor(() => {
    expect($('#msgThreadReplyForm')).toBeTruthy();
  });
  await setVal('msgReplyBody', 'Draft across alias revalidation');
  await setVal('msgReplyPriority', 'urgent', 'change');

  // Adding an unrelated repo to overview keeps the lock valid and preserves draft & priority.
  const expandedAliasedOverview = {
    repos_list: [
      ...aliasedOverview.repos_list,
      { name: 'org/unrelated', github_repo: 'org/unrelated', aliases: [], lookup_keys: ['org/unrelated'] },
    ],
  };
  await show(answer([]), { overview: expandedAliasedOverview, repo: '', params: { thread_id: 'alias-split-th' } });
  expect($('#msgThreadReplyForm')).toBeTruthy();
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Draft across alias revalidation');
  expect($<HTMLSelectElement>('#msgReplyPriority').value).toBe('urgent');

  // Removing the legacy/b -> org/a alias splits the retained raw samples into 2 repositories:
  // lock must immediately invalidate and show picker with BOTH org/a and legacy/b!
  const unaliasedOverview = {
    repos_list: [
      { name: 'org/a', github_repo: 'org/a', aliases: [], lookup_keys: ['org/a'] },
      { name: 'legacy/b', github_repo: 'legacy/b', aliases: [], lookup_keys: ['legacy/b'] },
    ],
  };
  await show(answer([]), { overview: unaliasedOverview, repo: '', params: { thread_id: 'alias-split-th' } });
  expect($('[data-ambiguous-repos]')).toBeTruthy();
  expect($('[data-choose-repo="org/a"]')).toBeTruthy();
  expect($('[data-choose-repo="legacy/b"]')).toBeTruthy();
  expect($('#msgThreadReplyForm')).toBeNull();

  // Confirming org/a restores the user's draft; opening legacy/b stays isolated (empty).
  api.get.mockResolvedValueOnce({
    messages: [message('al-a-1', { thread_id: 'alias-split-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'Org A 1', created_at: NOW - 10 })],
    has_more: false,
    total: 1,
  });
  $('[data-choose-repo="org/a"]').click();
  await vi.waitFor(() => {
    expect($('#msgThreadReplyForm')).toBeTruthy();
  });
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Draft across alias revalidation');
  expect($<HTMLSelectElement>('#msgReplyPriority').value).toBe('urgent');

  // 11b. Incomplete server-side discovery (`repo_discovery_complete: false`) MUST require
  // explicit repository selection before enabling replies or migrating an unresolved
  // legacy pin — even if the partial repo_samples observed only one canonical repository,
  // and removing an alias later still recovers all retained raw repo samples!
  at({ overview: aliasedOverview, repo: '', params: {} });
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify(['multipage-pin-th']));
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: Array.from({ length: 200 }, (_, i) => (
      message(`mp-a-${i}`, { thread_id: 'multipage-pin-th', repo: 'org/a', from_agent_id: 'agent-a', body: `Org A ${i}`, created_at: NOW - 200 + i })
    )),
    repo_samples: [
      message('mp-a-199', { thread_id: 'multipage-pin-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'Org A 199', created_at: NOW - 1 }),
      message('mp-b-old', { thread_id: 'multipage-pin-th', repo: 'legacy/b', from_agent_id: 'agent-b', body: 'Legacy B', created_at: NOW - 700 }),
    ],
    repo_discovery_complete: false,
    has_more: true,
  });
  await show(answer([]), { overview: aliasedOverview, repo: '', params: {} });
  $('[data-saved-thread="multipage-pin-th"]').click();
  await vi.waitFor(() => {
    expect($('[data-ambiguous-repos]')).toBeTruthy();
  });
  expect(api.get).toHaveBeenCalledTimes(1);
  expect($('#msgThreadReplyForm')).toBeNull();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(true);
  // Unresolved legacy string pin must NOT have been migrated without explicit user confirmation!
  expect(JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]')).toEqual(['multipage-pin-th']);
  // Removing alias while picker is open STILL recovers legacy/b from retained raw samples!
  await show(answer([]), { overview: unaliasedOverview, repo: '', params: {} });
  expect($('[data-choose-repo="org/a"]')).toBeTruthy();
  expect($('[data-choose-repo="legacy/b"]')).toBeTruthy();

  // 12. Changing the shell repository while an explicit ambiguous legacy pin picker is open
  // MUST preserve completed fleet-wide discovery (picker stays visible, never drops to "Thread not found").
  at({ overview: literalOverview, repo: '', params: {} });
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([
    { id: 'shell-ambig-id', subject: 'Ambiguous pin', channel: '#all', replyCount: 2, lastAt: NOW - 10 },
  ]));
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [
      message('sa-empty', { thread_id: 'shell-ambig-id', subject: 'Empty repo thread', created_at: NOW - 20 }),
      message('sa-lit', { thread_id: 'shell-ambig-id', repo: '#all', subject: 'Literal #all thread', created_at: NOW - 5 }),
    ],
    has_more: false,
  });
  await show(answer([]), { overview: literalOverview, repo: '', params: {} });
  $('[data-saved-thread="shell-ambig-id"]').click();
  await vi.waitFor(() => {
    expect($('[data-ambiguous-repos]')).toBeTruthy();
  });
  // Switch shell repository scope while picker is open: picker MUST remain visible with both repos!
  await show(answer([]), { overview: literalOverview, repo: 'org/shell', params: {} });
  expect($('[data-ambiguous-repos]')).toBeTruthy();
  expect($('[data-choose-repo="#all"]')).toBeTruthy();
  expect($('[data-choose-repo="__empty__"]')).toBeTruthy();
  expect($('#msgThread').textContent).not.toContain('Thread not found');

  // 13. When an alias moves from one repository owner to a DIFFERENT repository owner
  // sharing the same thread ID, ThreadPanel MUST remount/reset so owner-one's reply draft
  // and priority are NEVER inherited by or sent to owner-two.
  const ownerOneOverview = {
    repos_list: [
      { name: 'org/owner-one', github_repo: 'org/owner-one', aliases: ['shared/alias'], lookup_keys: ['org/owner-one', 'shared/alias'] },
      { name: 'org/owner-two', github_repo: 'org/owner-two', aliases: [], lookup_keys: ['org/owner-two'] },
    ],
  };
  const ownerTwoOverview = {
    repos_list: [
      { name: 'org/owner-one', github_repo: 'org/owner-one', aliases: [], lookup_keys: ['org/owner-one'] },
      { name: 'org/owner-two', github_repo: 'org/owner-two', aliases: ['shared/alias'], lookup_keys: ['org/owner-two', 'shared/alias'] },
    ],
  };
  api.get.mockReset();
  api.get
    .mockResolvedValueOnce({
      messages: [message('own1-msg', { thread_id: 'alias-owner-th', repo: 'org/owner-one', from_agent_id: 'agent-one', body: 'Owner One Thread', created_at: NOW - 15 })],
      has_more: false,
    })
    .mockResolvedValueOnce({
      messages: [message('own2-msg', { thread_id: 'alias-owner-th', repo: 'org/owner-two', from_agent_id: 'agent-two', body: 'Owner Two Thread', created_at: NOW - 5 })],
      has_more: false,
    });
  await show(answer([]), { overview: ownerOneOverview, repo: 'shared/alias', params: { thread_id: 'alias-owner-th' } });
  await vi.waitFor(() => {
    expect($('#msgThreadReplyForm')).toBeTruthy();
  });
  await setVal('msgReplyBody', 'Secret draft for owner-one');
  await setVal('msgReplyPriority', 'urgent', 'change');
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Secret draft for owner-one');

  // Re-point shared/alias from org/owner-one to org/owner-two: draft & priority MUST isolate!
  await show(answer([]), { overview: ownerTwoOverview, repo: 'shared/alias', params: { thread_id: 'alias-owner-th' } });
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Owner Two Thread');
  });
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('');
  expect($<HTMLSelectElement>('#msgReplyPriority').value).toBe('normal');

  // 14. Complete atomic server-side discovery (`repo_discovery_complete: true`) for a
  // >200-message single-repo thread auto-locks in ONE request (even when `has_more: true`),
  // while still showing the 200-message display truncation notice.
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('big-1', { thread_id: 'big-single-repo-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'Newest of 500', created_at: NOW - 10 })],
    repo_samples: [message('big-1', { thread_id: 'big-single-repo-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'Newest of 500', created_at: NOW - 10 })],
    repo_discovery_complete: true,
    has_more: true,
  });
  await show(answer([]), { overview: undefined, repo: '', params: { thread_id: 'big-single-repo-th' } });
  await vi.waitFor(() => {
    expect($('#msgThreadReplyForm')).toBeTruthy();
    expect($('#msgThread').textContent).toContain('200 most recent messages');
  });
  expect(api.get).toHaveBeenCalledTimes(1);

  // 15. Stale feed-only match when fleet-wide discovery returns 0 rows MUST NOT auto-lock
  // or enable replies/pinning without explicit repository confirmation.
  api.get.mockReset();
  api.get.mockResolvedValueOnce({ messages: [], repo_samples: [], repo_discovery_complete: true, has_more: false });
  await show(answer([
    message('stale-feed-1', { thread_id: 'stale-feed-th', repo: 'org/stale', from_agent_id: 'agent-s', body: 'Stale cached feed row', created_at: NOW - 30 }),
  ]), { overview: undefined, repo: '', params: { thread_id: 'stale-feed-th' } });
  await vi.waitFor(() => {
    expect($('[data-ambiguous-repos]')).toBeTruthy();
  });
  expect($('#msgThreadReplyForm')).toBeNull();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(true);

  // 16. Automatic unscoped lock established via an alias MUST invalidate BOTH the lock AND
  // cached discovery when that alias moves from owner-one to owner-two (preventing replies
  // to owner-two using stale discovery cached under owner-one).
  api.get.mockReset();
  let resolveFreshDisc!: (v: unknown) => void;
  api.get
    .mockResolvedValueOnce({
      messages: [message('am-1', { thread_id: 'alias-move-lock', repo: 'shared/alias', from_agent_id: 'agent-one', body: 'Under owner one', created_at: NOW - 20 })],
      repo_samples: [message('am-1', { thread_id: 'alias-move-lock', repo: 'shared/alias', from_agent_id: 'agent-one', body: 'Under owner one', created_at: NOW - 20 })],
      repo_discovery_complete: true,
      has_more: false,
    })
    .mockImplementationOnce(() => new Promise((res) => { resolveFreshDisc = res; }));
  await show(answer([]), { overview: ownerOneOverview, repo: '', params: { thread_id: 'alias-move-lock' } });
  await vi.waitFor(() => {
    expect($('#msgThreadReplyForm')).toBeTruthy();
  });
  // Alias moves to owner-two -> lock & cached discovery MUST invalidate immediately and trigger fresh discovery!
  await show(answer([]), { overview: ownerTwoOverview, repo: '', params: { thread_id: 'alias-move-lock' } });
  await vi.waitFor(() => {
    expect(api.get).toHaveBeenCalledTimes(2);
  });
  expect($('#msgThreadReplyForm')).toBeNull();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(true);
  resolveFreshDisc({
    messages: [
      message('am-1', { thread_id: 'alias-move-lock', repo: 'org/owner-one', from_agent_id: 'agent-one', body: 'Under owner one', created_at: NOW - 20 }),
      message('am-2', { thread_id: 'alias-move-lock', repo: 'shared/alias', from_agent_id: 'agent-two', body: 'Under owner two', created_at: NOW - 5 }),
    ],
    repo_samples: [
      message('am-1', { thread_id: 'alias-move-lock', repo: 'org/owner-one', from_agent_id: 'agent-one', body: 'Under owner one', created_at: NOW - 20 }),
      message('am-2', { thread_id: 'alias-move-lock', repo: 'shared/alias', from_agent_id: 'agent-two', body: 'Under owner two', created_at: NOW - 5 }),
    ],
    repo_discovery_complete: true,
    has_more: false,
  });
  await vi.waitFor(() => {
    expect($('[data-ambiguous-repos]')).toBeTruthy();
  });
  expect($('[data-choose-repo="org/owner-one"]')).toBeTruthy();
  expect($('[data-choose-repo="org/owner-two"]')).toBeTruthy();

  // 17. Verified same-owner alias resolution migrates stored reply drafts from the alias
  // key to the canonical key so switching directly to another thread and back WITHOUT
  // editing after overview loads still restores the draft body and priority.
  const feedWithTwoThreads = answer([
    message('mig-a', { thread_id: 'mig-thread-a', repo: 'legacy/alias-a', from_agent_id: 'agent-a', body: 'Thread A', created_at: NOW - 20 }),
    message('mig-b', { thread_id: 'mig-thread-b', repo: 'org/canonical-a', from_agent_id: 'agent-b', body: 'Thread B', created_at: NOW - 10 }),
  ]);
  const migOverview = {
    repos_list: [
      { name: 'org/canonical-a', github_repo: 'org/canonical-a', aliases: ['legacy/alias-a'], lookup_keys: ['org/canonical-a', 'legacy/alias-a'] },
    ],
  };
  api.get.mockReset();
  api.get.mockResolvedValue({
    messages: [message('mig-a', { thread_id: 'mig-thread-a', repo: 'legacy/alias-a', from_agent_id: 'agent-a', body: 'Thread A', created_at: NOW - 20 })],
    has_more: false,
  });
  await show(feedWithTwoThreads, { overview: undefined, repo: 'legacy/alias-a', params: { thread_id: 'mig-thread-a' } });
  await vi.waitFor(() => {
    expect($('#msgThreadReplyForm')).toBeTruthy();
  });
  await setVal('msgReplyBody', 'Draft before overview alias resolution');
  await setVal('msgReplyPriority', 'high', 'change');

  // Overview resolves legacy/alias-a -> org/canonical-a; user does NOT edit before switching to Thread B!
  await show(feedWithTwoThreads, { overview: migOverview, repo: 'legacy/alias-a', params: { thread_id: 'mig-thread-a' } });
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Draft before overview alias resolution');

  api.get.mockResolvedValueOnce({
    messages: [message('mig-b', { thread_id: 'mig-thread-b', repo: 'org/canonical-a', from_agent_id: 'agent-b', body: 'Thread B', created_at: NOW - 10 })],
    has_more: false,
  });
  $('[data-open-thread="mig-thread-b"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Thread B');
  });
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('');

  // Switch back to Thread A without having edited after resolution -> draft MUST restore!
  api.get.mockResolvedValueOnce({
    messages: [message('mig-a', { thread_id: 'mig-thread-a', repo: 'legacy/alias-a', from_agent_id: 'agent-a', body: 'Thread A', created_at: NOW - 20 })],
    has_more: false,
  });
  $('[data-open-thread="mig-thread-a"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Thread A');
  });
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Draft before overview alias resolution');
  expect($<HTMLSelectElement>('#msgReplyPriority').value).toBe('high');

  // 18. Switching away from Thread A while its reply POST is in flight MUST still clear
  // Thread A's submitted draft on success so returning to Thread A does not restore the
  // already-sent text (while preserving any newer edit typed before POST resolves).
  let resolveSendA!: (v: unknown) => void;
  api.post.mockReset();
  api.post.mockImplementationOnce(() => new Promise((res) => { resolveSendA = res; }));
  api.batch.mockResolvedValue(feedWithTwoThreads);
  await setVal('msgReplyBody', 'Sent before switching away');
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();

  // Switch to Thread B BEFORE POST resolves (unmounts Thread A's ThreadPanel).
  api.get.mockResolvedValueOnce({
    messages: [message('mig-b', { thread_id: 'mig-thread-b', repo: 'org/canonical-a', from_agent_id: 'agent-b', body: 'Thread B', created_at: NOW - 10 })],
    has_more: false,
  });
  $('[data-open-thread="mig-thread-b"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Thread B');
  });

  // POST resolves while Thread B is open -> Thread A's stored draft MUST be cleared!
  resolveSendA({ delivery_mode: 'queued' });
  await tick();
  await tick();

  // Return to Thread A -> reply textarea MUST be empty (no duplicate-send hazard)!
  api.get.mockResolvedValueOnce({
    messages: [message('mig-a', { thread_id: 'mig-thread-a', repo: 'legacy/alias-a', from_agent_id: 'agent-a', body: 'Thread A', created_at: NOW - 20 })],
    has_more: false,
  });
  $('[data-open-thread="mig-thread-a"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Thread A');
  });
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('');

  // And if the user switches A -> B -> back to A BEFORE the in-flight POST resolves
  // (reopening Thread A without editing), resolving the POST MUST clear the reopened
  // panel's local textarea too!
  let resolveSendReopen!: (v: unknown) => void;
  api.post.mockImplementationOnce(() => new Promise((res) => { resolveSendReopen = res; }));
  await setVal('msgReplyBody', 'Sent before A->B->A reopen');
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  $('[data-open-thread="mig-thread-b"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Thread B');
  });
  $('[data-open-thread="mig-thread-a"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Thread A');
  });
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Sent before A->B->A reopen');
  resolveSendReopen({ delivery_mode: 'queued' });
  await vi.waitFor(() => {
    expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('');
  });

  // And if the user switches back and types a NEWER draft before an in-flight POST resolves,
  // the older POST resolving MUST preserve the newer edit!
  let resolveSendA2!: (v: unknown) => void;
  api.post.mockImplementationOnce(() => new Promise((res) => { resolveSendA2 = res; }));
  await setVal('msgReplyBody', 'First in-flight send');
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  $('[data-open-thread="mig-thread-b"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Thread B');
  });
  $('[data-open-thread="mig-thread-a"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Thread A');
  });
  await setVal('msgReplyBody', 'Brand new unsent edit');
  resolveSendA2({ delivery_mode: 'queued' });
  await tick();
  await tick();
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Brand new unsent edit');

  // 19. Even if owner-one DISAPPEARS and owner-two claims BOTH owner-one's former canonical
  // name AND the raw thread alias, once overview has already established owner-one, BOTH
  // reply drafts (remount/isolate, no migration) AND automatic unscoped locks (invalidate +
  // fresh discovery) MUST fail closed!
  const takeoverOverview = {
    repos_list: [
      {
        name: 'org/owner-two',
        github_repo: 'org/owner-two',
        aliases: ['org/owner-one', 'shared/alias'],
        lookup_keys: ['org/owner-two', 'org/owner-one', 'shared/alias'],
      },
    ],
  };
  api.get.mockReset();
  api.get
    .mockResolvedValueOnce({
      messages: [message('tk-1', { thread_id: 'takeover-draft-th', repo: 'org/owner-one', from_agent_id: 'agent-one', body: 'Owner One Secret', created_at: NOW - 20 })],
      has_more: false,
    })
    .mockResolvedValueOnce({
      messages: [message('tk-2', { thread_id: 'takeover-draft-th', repo: 'org/owner-two', from_agent_id: 'agent-two', body: 'Owner Two Claimed', created_at: NOW - 5 })],
      has_more: false,
    });
  await show(answer([]), { overview: ownerOneOverview, repo: 'shared/alias', params: { thread_id: 'takeover-draft-th' } });
  await vi.waitFor(() => {
    expect($('#msgThreadReplyForm')).toBeTruthy();
  });
  await setVal('msgReplyBody', 'Confidential owner-one draft');
  await setVal('msgReplyPriority', 'urgent', 'change');

  // Owner-one disappears; owner-two claims both org/owner-one and shared/alias -> MUST isolate draft!
  await show(answer([]), { overview: takeoverOverview, repo: 'shared/alias', params: { thread_id: 'takeover-draft-th' } });
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Owner Two Claimed');
  });
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('');
  expect($<HTMLSelectElement>('#msgReplyPriority').value).toBe('normal');

  // 20. Same takeover scenario on an automatic unscoped lock: lock AND cached discovery
  // MUST invalidate immediately and trigger fresh fleet-wide discovery!
  api.get.mockReset();
  let resolveTakeoverDisc!: (v: unknown) => void;
  api.get
    .mockResolvedValueOnce({
      messages: [message('tkl-1', { thread_id: 'takeover-lock-th', repo: 'shared/alias', from_agent_id: 'agent-one', body: 'Locked under owner-one', created_at: NOW - 20 })],
      repo_samples: [message('tkl-1', { thread_id: 'takeover-lock-th', repo: 'shared/alias', from_agent_id: 'agent-one', body: 'Locked under owner-one', created_at: NOW - 20 })],
      repo_discovery_complete: true,
      has_more: false,
    })
    .mockImplementationOnce(() => new Promise((res) => { resolveTakeoverDisc = res; }));
  await show(answer([]), { overview: ownerOneOverview, repo: '', params: { thread_id: 'takeover-lock-th' } });
  await vi.waitFor(() => {
    expect($('#msgThreadReplyForm')).toBeTruthy();
  });
  await show(answer([]), { overview: takeoverOverview, repo: '', params: { thread_id: 'takeover-lock-th' } });
  await vi.waitFor(() => {
    expect(api.get).toHaveBeenCalledTimes(2);
  });
  expect($('#msgThreadReplyForm')).toBeNull();
  expect($<HTMLButtonElement>('[data-thread-pin]').disabled).toBe(true);
  resolveTakeoverDisc({
    messages: [message('tkl-2', { thread_id: 'takeover-lock-th', repo: 'org/owner-two', from_agent_id: 'agent-two', body: 'Fresh owner-two', created_at: NOW - 1 })],
    repo_samples: [message('tkl-2', { thread_id: 'takeover-lock-th', repo: 'org/owner-two', from_agent_id: 'agent-two', body: 'Fresh owner-two', created_at: NOW - 1 })],
    repo_discovery_complete: true,
    has_more: false,
  });
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Fresh owner-two');
  });

  // 21. In-flight reply POST started under an alias MUST NOT clear an independent draft
  // typed under a DIFFERENT owner even if overview remaps the alias and both drafts have
  // identical body text!
  api.get.mockReset();
  api.get.mockResolvedValue({
    messages: [message('iso-1', { thread_id: 'remap-post-th', repo: 'org/owner-one', from_agent_id: 'agent-one', body: 'Owner One', created_at: NOW - 20 })],
    has_more: false,
  });
  let resolveRemapPost!: (v: unknown) => void;
  api.post.mockReset();
  api.post.mockImplementationOnce(() => new Promise((res) => { resolveRemapPost = res; }));
  api.batch.mockResolvedValue(answer([]));
  await show(answer([]), { overview: ownerOneOverview, repo: 'shared/alias', params: { thread_id: 'remap-post-th' } });
  await vi.waitFor(() => {
    expect($('#msgThreadReplyForm')).toBeTruthy();
  });
  await setVal('msgReplyBody', 'Identical body text');
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();

  // While POST is in flight, overview remaps shared/alias to owner-two -> remounts panel cleanly.
  api.get.mockResolvedValue({
    messages: [message('iso-2', { thread_id: 'remap-post-th', repo: 'org/owner-two', from_agent_id: 'agent-two', body: 'Owner Two', created_at: NOW - 5 })],
    has_more: false,
  });
  await show(answer([]), { overview: ownerTwoOverview, repo: 'shared/alias', params: { thread_id: 'remap-post-th' } });
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Owner Two');
  });
  // User independently types the exact same text in owner-two!
  await setVal('msgReplyBody', 'Identical body text');
  resolveRemapPost({ delivery_mode: 'queued' });
  await tick();
  await tick();
  // Owner-two's independent draft MUST NOT be cleared by owner-one's completing POST!
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Identical body text');
});

test('handles incomplete discovery, alias cache invalidation, and confirmed pin isolation', async () => {
  const ownerOneOverview = {
    repos_list: [
      { name: 'org/owner-one', github_repo: 'org/owner-one', aliases: ['shared/alias'], lookup_keys: ['org/owner-one', 'shared/alias'] },
      { name: 'org/owner-two', github_repo: 'org/owner-two', aliases: [], lookup_keys: ['org/owner-two'] },
    ],
  };
  const takeoverOverview = {
    repos_list: [
      { name: 'org/owner-two', github_repo: 'org/owner-two', aliases: ['org/owner-one'], lookup_keys: ['org/owner-two', 'org/owner-one'] },
    ],
  };

  // 22. Incomplete empty discovery (0 messages, repo_discovery_complete: false) MUST show
  // an incomplete-discovery notice with Retry rather than claiming "Thread not found".
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [],
    repo_samples: [],
    repo_discovery_complete: false,
    has_more: true,
  });
  await show(answer([]), { overview: undefined, repo: '', params: { thread_id: 'capped-empty-th' } });
  await vi.waitFor(() => {
    expect($('[data-discovery-incomplete]')).toBeTruthy();
  });
  expect($('#msgThread').textContent).not.toContain('Thread not found');

  // 23. Adding a new alias to an open scoped repository refetches scoped thread history
  // (with include_total=false) to surface older alias-stored replies while keeping drafts.
  const baseAliasOverview = {
    repos_list: [
      { name: 'org/a', github_repo: 'org/a', aliases: [], lookup_keys: ['org/a'] },
    ],
  };
  const addedAliasOverview = {
    repos_list: [
      { name: 'org/a', github_repo: 'org/a', aliases: ['legacy/old-a'], lookup_keys: ['org/a', 'legacy/old-a'] },
    ],
  };
  api.get.mockReset();
  api.get
    .mockResolvedValueOnce({
      messages: [message('alr-1', { thread_id: 'alias-refetch-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'Canonical reply only', created_at: NOW - 10 })],
      has_more: false,
    })
    .mockResolvedValueOnce({
      messages: [
        message('alr-1', { thread_id: 'alias-refetch-th', repo: 'org/a', from_agent_id: 'agent-a', body: 'Canonical reply only', created_at: NOW - 10 }),
        message('alr-old', { thread_id: 'alias-refetch-th', repo: 'legacy/old-a', from_agent_id: 'agent-old', body: 'Older alias reply recovered', created_at: NOW - 400 }),
      ],
      has_more: false,
    });
  await show(answer([]), { overview: baseAliasOverview, repo: 'org/a', params: { thread_id: 'alias-refetch-th' } });
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Canonical reply only');
  });
  await setVal('msgReplyBody', 'Keep my draft across alias expansion');
  await show(answer([]), { overview: addedAliasOverview, repo: 'org/a', params: { thread_id: 'alias-refetch-th' } });
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Older alias reply recovered');
  });
  expect(api.get).toHaveBeenCalledTimes(2);
  expect(api.get).toHaveBeenLastCalledWith(
    '/api/messages?thread_id=alias-refetch-th&repo=org%2Fa&include_total=false&include_expired=true&preserve_root=true&limit=200',
  );
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Keep my draft across alias expansion');

  // 24. Confirmed saved pin stays bound to its original repository identity: if owner-one
  // disappears and owner-two claims owner-one's name as an alias, owner-one's saved pin is
  // NOT silently rewritten to owner-two, does NOT merge with owner-two's pin, and requires
  // explicit confirmation via fleet-wide discovery when clicked!
  at({ overview: ownerOneOverview, repo: '', params: {} });
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([
    { id: 'pin-takeover-th', subject: 'Owner One Pin', repo: 'org/owner-one', repoConfirmed: true, channel: 'org/owner-one', replyCount: 2, lastAt: NOW - 20 },
    { id: 'pin-takeover-th', subject: 'Owner Two Pin', repo: 'org/owner-two', repoConfirmed: true, channel: 'org/owner-two', replyCount: 1, lastAt: NOW - 5 },
  ]));
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [
      message('pt-1', { thread_id: 'pin-takeover-th', repo: 'org/owner-two', from_agent_id: 'agent-two', body: 'Owner Two Body', created_at: NOW - 5 }),
    ],
    repo_samples: [
      message('pt-1', { thread_id: 'pin-takeover-th', repo: 'org/owner-two', from_agent_id: 'agent-two', body: 'Owner Two Body', created_at: NOW - 5 }),
    ],
    repo_discovery_complete: true,
    has_more: false,
  });
  await show(answer([]), { overview: takeoverOverview, repo: '', params: {} });
  // Both pins MUST stay distinct (never merged into 1 pin or rewritten to org/owner-two)!
  const takeoverPins = $$('[data-saved-thread="pin-takeover-th"]');
  expect(takeoverPins).toHaveLength(2);
  const storedTakeoverPins = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(storedTakeoverPins.some((p: any) => p.subject === 'Owner One Pin' && p.repo === 'org/owner-one')).toBe(true);
  expect(storedTakeoverPins.some((p: any) => p.subject === 'Owner Two Pin' && p.repo === 'org/owner-two')).toBe(true);
  // Clicking the orphaned Owner One pin runs fleet-wide discovery (NOT scoped directly to org/owner-two),
  // keeps BOTH saved pins distinct even when discovery finds only one candidate repository,
  // shows the explicit repository picker, and only rebinds if the user explicitly selects a repo.
  const ownerOnePinBtn = takeoverPins.find((b) => (b.textContent || '').includes('Owner One Pin'))!;
  ownerOnePinBtn.click();
  await vi.waitFor(() => {
    expect(api.get).toHaveBeenCalledWith(
      '/api/messages?thread_id=pin-takeover-th&discover_repos=true&include_total=false&include_expired=true&preserve_root=true&limit=200',
    );
    expect($('[data-choose-repo="org/owner-two"]')).toBeTruthy();
  });
  await tick();
  expect($$('[data-saved-thread="pin-takeover-th"]')).toHaveLength(2);
  const storedAfterDiscovery = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(storedAfterDiscovery).toHaveLength(2);
  expect(storedAfterDiscovery.some((p: any) => p.subject === 'Owner One Pin' && p.repo === 'org/owner-one')).toBe(true);
  expect(storedAfterDiscovery.some((p: any) => p.subject === 'Owner Two Pin' && p.repo === 'org/owner-two')).toBe(true);
  // Explicit user confirmation in the picker opens org/owner-two cleanly.
  api.get.mockResolvedValueOnce({
    messages: [message('pt-1', { thread_id: 'pin-takeover-th', repo: 'org/owner-two', from_agent_id: 'agent-two', body: 'Owner Two Body', created_at: NOW - 5 })],
    has_more: false,
  });
  $('[data-choose-repo="org/owner-two"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Owner Two Body');
  });

  // 25. When mounted repo name differs from github_repo, pin confirmation uses the same
  // canonical identity precedence (name || github_repo) as buildRepoResolver, so pins are
  // marked repoConfirmed:true and resist silent rebinding if another repo later claims name.
  const customNameOverview = {
    repos_list: [
      { name: 'local-name', github_repo: 'org/project', aliases: [], lookup_keys: ['local-name', 'org/project'] },
    ],
  };
  const customNameTakeoverOverview = {
    repos_list: [
      { name: 'other-repo', github_repo: 'org/other', aliases: ['local-name'], lookup_keys: ['other-repo', 'org/other', 'local-name'] },
    ],
  };
  page.unmount();
  localStorage.removeItem(PINNED_STORAGE_KEY);
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockResolvedValue({
    messages: [message('cn-1', { thread_id: 'custom-name-th', repo: 'org/project', from_agent_id: 'agent-a', subject: 'Custom Name Thread', body: 'Hello', created_at: NOW - 10 })],
    has_more: false,
  });
  await show(
    answer([message('cn-1', { thread_id: 'custom-name-th', repo: 'org/project', from_agent_id: 'agent-a', subject: 'Custom Name Thread', body: 'Hello', created_at: NOW - 10 })]),
    { overview: customNameOverview, repo: '', params: { thread_id: 'custom-name-th', thread_repo: 'local-name' } },
  );
  await vi.waitFor(() => {
    expect($('[data-pin-thread="custom-name-th"]')).toBeTruthy();
  });
  $('[data-pin-thread="custom-name-th"]').click();
  await tick();
  const customStored = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(customStored).toHaveLength(1);
  expect(customStored[0]).toMatchObject({ id: 'custom-name-th', repo: 'local-name', repoConfirmed: true });
  await show(answer([]), { overview: customNameTakeoverOverview, repo: '', params: {} });
  const customAfterTakeover = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(customAfterTakeover).toHaveLength(1);
  expect(customAfterTakeover[0]).toMatchObject({ id: 'custom-name-th', repo: 'local-name', repoConfirmed: true });

  // 26. A pin loaded before overview becomes available persists repoConfirmed:true once
  // overview confirms its canonical repo even when no other pin field changes, protecting
  // it against later alias takeover.
  at({ overview: undefined, repo: '', params: {} });
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([
    { id: 'pre-ov-th', subject: 'Pre-Overview Pin', repo: 'local-name', channel: 'local-name', replyCount: 1, lastAt: NOW - 10 },
  ]));
  page.mount(t.frame);
  await show(answer([]), { overview: undefined, repo: '', params: {} });
  await show(answer([]), { overview: customNameOverview, repo: '', params: {} });
  const confirmedStored = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(confirmedStored).toHaveLength(1);
  expect(confirmedStored[0]).toMatchObject({ id: 'pre-ov-th', repo: 'local-name', repoConfirmed: true });
  await show(answer([]), { overview: customNameTakeoverOverview, repo: '', params: {} });
  const afterPreOvTakeover = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(afterPreOvTakeover).toHaveLength(1);
  expect(afterPreOvTakeover[0]).toMatchObject({ id: 'pre-ov-th', repo: 'local-name', repoConfirmed: true });

  // 27. When lookup_keys is present, repoAliasSignatureFor reflects effective lookup ownership
  // (not raw github_repo metadata), so moving org/b into team/repo-b's lookup_keys invalidates
  // the scoped thread cache and refetches newly in-scope replies even when github_repo is unchanged.
  const ghNotOwnedOverview = {
    repos_list: [
      { name: 'org/b', github_repo: 'org/b', lookup_keys: ['org/b'] },
      { name: 'team/repo-b', github_repo: 'org/b', lookup_keys: ['team/repo-b'] },
    ],
  };
  const ghMovedInOverview = {
    repos_list: [
      { name: 'team/repo-b', github_repo: 'org/b', lookup_keys: ['team/repo-b', 'org/b'] },
    ],
  };
  api.get.mockReset();
  api.get
    .mockResolvedValueOnce({
      messages: [message('gho-1', { thread_id: 'gh-key-move-th', repo: 'team/repo-b', from_agent_id: 'agent-b', body: 'Team B reply only', created_at: NOW - 10 })],
      has_more: false,
    })
    .mockResolvedValueOnce({
      messages: [
        message('gho-1', { thread_id: 'gh-key-move-th', repo: 'team/repo-b', from_agent_id: 'agent-b', body: 'Team B reply only', created_at: NOW - 10 }),
        message('gho-2', { thread_id: 'gh-key-move-th', repo: 'org/b', from_agent_id: 'agent-gh', body: 'Newly owned GitHub key reply', created_at: NOW - 50 }),
      ],
      has_more: false,
    });
  await show(answer([]), { overview: ghNotOwnedOverview, repo: 'team/repo-b', params: { thread_id: 'gh-key-move-th' } });
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Team B reply only');
  });
  await show(answer([]), { overview: ghMovedInOverview, repo: 'team/repo-b', params: { thread_id: 'gh-key-move-th' } });
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Newly owned GitHub key reply');
  });
  expect(api.get).toHaveBeenCalledTimes(2);
});

test('preserves pin confirmation pre-overview, isolates drafts on close, restores autoTo, and respects draft rev on send', async () => {
  // 28. Already-confirmed saved pin refreshed by a live thread before overview loads
  // keeps repoConfirmed:true and resists later alias takeover.
  at({ overview: undefined, repo: '', params: {} });
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([
    { id: 'pre-load-conf', subject: 'Old Subject', repo: 'org/orig', repoConfirmed: true, channel: 'org/orig', replyCount: 1, lastAt: NOW - 30 },
  ]));
  page.mount(t.frame);
  await show(
    answer([
      message('pre-load-conf', { thread_id: 'pre-load-conf', repo: 'org/orig', from_agent_id: 'agent-a', subject: 'Updated Live Subject', body: 'root', created_at: NOW - 30 }),
      message('pre-load-r1', { thread_id: 'pre-load-conf', repo: 'org/orig', from_agent_id: 'agent-b', body: 'reply', created_at: NOW - 5 }),
    ]),
    { overview: undefined, repo: '', params: {} },
  );
  const storedBeforeOverview = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(storedBeforeOverview).toHaveLength(1);
  expect(storedBeforeOverview[0]).toMatchObject({ id: 'pre-load-conf', repo: 'org/orig', repoConfirmed: true, subject: 'Updated Live Subject', replyCount: 1 });
  await show(answer([]), {
    overview: { repos_list: [{ name: 'org/impostor', github_repo: 'org/impostor', aliases: ['org/orig'], lookup_keys: ['org/impostor', 'org/orig'] }] },
    repo: '',
    params: {},
  });
  const storedAfterTakeover = JSON.parse(localStorage.getItem(PINNED_STORAGE_KEY) || '[]');
  expect(storedAfterTakeover).toHaveLength(1);
  expect(storedAfterTakeover[0]).toMatchObject({ id: 'pre-load-conf', repo: 'org/orig', repoConfirmed: true });

  // 29 & 30. Closing thread B preserves unsent draft in thread A, and switching A -> B -> A
  // restores the frozen auto-selected recipient even if a newer participant replies in A.
  api.get.mockReset();
  api.get.mockImplementation(async (url: string) => {
    if (url.includes('thread_id=draft-a')) {
      return {
        messages: [
          message('draft-a', { thread_id: 'draft-a', repo: 'org/a', from_agent_id: 'agent-first', body: 'A root', created_at: NOW - 20 }),
        ],
        has_more: false,
      };
    }
    return {
      messages: [
        message('draft-b', { thread_id: 'draft-b', repo: 'org/a', from_agent_id: 'agent-b', body: 'B root', created_at: NOW - 10 }),
      ],
      has_more: false,
    };
  });
  await show(
    answer([
      message('draft-a', { thread_id: 'draft-a', repo: 'org/a', from_agent_id: 'agent-first', body: 'A root', created_at: NOW - 20 }),
      message('draft-b', { thread_id: 'draft-b', repo: 'org/a', from_agent_id: 'agent-b', body: 'B root', created_at: NOW - 10 }),
    ]),
    { overview: { repos_list: [{ name: 'org/a', github_repo: 'org/a', lookup_keys: ['org/a'] }] }, repo: 'org/a', params: { thread_id: 'draft-a' } },
  );
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'Draft meant for agent-first');
  expect($<HTMLInputElement>('#msgReplyTo').value).toBe('agent-first');

  // Switch to thread B and close the panel.
  await show(answer([]), { repo: 'org/a', params: { thread_id: 'draft-b' } });
  await vi.waitFor(() => expect($('#msgThread').textContent).toContain('B root'));
  $('[data-close-thread]').click();
  await tick();

  // Newer reply in A from agent-late arrives while user is away; reopen A!
  api.get.mockImplementation(async () => ({
    messages: [
      message('draft-a', { thread_id: 'draft-a', repo: 'org/a', from_agent_id: 'agent-first', body: 'A root', created_at: NOW - 20 }),
      message('draft-a-late', { thread_id: 'draft-a', repo: 'org/a', from_agent_id: 'agent-late', body: 'Late reply', created_at: NOW - 1 }),
    ],
    has_more: false,
  }));
  await show(
    answer([
      message('draft-a', { thread_id: 'draft-a', repo: 'org/a', from_agent_id: 'agent-first', body: 'A root', created_at: NOW - 20 }),
      message('draft-a-late', { thread_id: 'draft-a', repo: 'org/a', from_agent_id: 'agent-late', body: 'Late reply', created_at: NOW - 1 }),
    ]),
    { repo: 'org/a', params: { thread_id: 'draft-a' } },
  );
  await vi.waitFor(() => expect($('#msgThread').textContent).toContain('Late reply'));
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Draft meant for agent-first');
  expect($<HTMLInputElement>('#msgReplyTo').value).toBe('agent-first');

  // 31. Changing only priority while POST is in flight keeps the draft intact when POST succeeds.
  let resolveSend!: (v: unknown) => void;
  api.post.mockReset();
  api.post.mockImplementationOnce(() => new Promise((res) => { resolveSend = res; }));
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  await setVal('msgReplyPriority', 'urgent', 'change');
  resolveSend({ delivery_mode: 'queued' });
  await tick();
  await tick();
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Draft meant for agent-first');
  expect($<HTMLSelectElement>('#msgReplyPriority').value).toBe('urgent');

  // 32. Inactive reply draft created in an alias-scoped thread before overview loads
  // is migrated to its canonical key on initial overview hydration even when closed.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockResolvedValue({
    messages: [message('inact-1', { thread_id: 'inactive-alias-th', repo: 'legacy/alias-a', from_agent_id: 'agent-a', body: 'Alias root', created_at: NOW - 15 })],
    has_more: false,
  });
  await show(answer([]), { overview: undefined, repo: 'legacy/alias-a', params: { thread_id: 'inactive-alias-th' } });
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'Draft while closed before overview');
  $('[data-close-thread]').click();
  await tick();
  // Overview hydrates while thread A is closed, resolving legacy/alias-a -> org/canon-a.
  const aliasHydrateOverview = {
    repos_list: [
      { name: 'org/canon-a', github_repo: 'org/canon-a', aliases: ['legacy/alias-a'], lookup_keys: ['org/canon-a', 'legacy/alias-a'] },
    ],
  };
  await show(answer([]), { overview: aliasHydrateOverview, repo: 'legacy/alias-a', params: {} });
  // Reopen thread A after overview resolved -> draft MUST still be present!
  await show(answer([]), { overview: aliasHydrateOverview, repo: 'legacy/alias-a', params: { thread_id: 'inactive-alias-th' } });
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Draft while closed before overview');
});

test('incomplete discovery picker, open orphaned pin reconfirmation, draft conflicts, and composer alias hydration', async () => {
  // 33. Empty incomplete discovery offers explicit repository picker buttons directly.
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [],
    repo_samples: [],
    repo_discovery_complete: false,
    has_more: true,
  });
  await show(
    answer([message('rc-1', { repo: 'org/pick-me', body: 'hi', created_at: NOW - 10 })]),
    { overview: { repos_list: [{ name: 'org/pick-me', github_repo: 'org/pick-me', lookup_keys: ['org/pick-me'] }] }, repo: '', params: { thread_id: 'empty-cap-picker' } },
  );
  await vi.waitFor(() => {
    expect($('[data-discovery-incomplete]')).toBeTruthy();
    expect($('[data-discovery-incomplete] [data-choose-repo="org/pick-me"]')).toBeTruthy();
    expect($('[data-discovery-incomplete] [data-choose-repo="__empty__"]')).toBeTruthy();
  });
  api.get.mockResolvedValueOnce({
    messages: [message('picked-1', { thread_id: 'empty-cap-picker', repo: 'org/pick-me', from_agent_id: 'agent-p', body: 'Found after narrowing', created_at: NOW - 5 })],
    has_more: false,
  });
  $('[data-discovery-incomplete] [data-choose-repo="org/pick-me"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Found after narrowing');
  });

  // 34. Already-open confirmed saved pin whose canonical owner disappears and is claimed
  // as an alias by another repo requires reconfirmation (disables replies) before opening.
  const origOv = {
    repos_list: [
      { name: 'org/orig-open', github_repo: 'org/orig-open', lookup_keys: ['org/orig-open'] },
    ],
  };
  const takeoverOv = {
    repos_list: [
      { name: 'org/new-owner', github_repo: 'org/new-owner', aliases: ['org/orig-open'], lookup_keys: ['org/new-owner', 'org/orig-open'] },
    ],
  };
  page.unmount();
  localStorage.setItem(PINNED_STORAGE_KEY, JSON.stringify([
    { id: 'open-orphan-th', subject: 'Open Confirmed Pin', repo: 'org/orig-open', repoConfirmed: true, channel: 'org/orig-open', replyCount: 1, lastAt: NOW - 10 },
  ]));
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockResolvedValue({
    messages: [message('oo-1', { thread_id: 'open-orphan-th', repo: 'org/orig-open', from_agent_id: 'agent-o', body: 'Original owner body', created_at: NOW - 10 })],
    repo_samples: [message('oo-1', { thread_id: 'open-orphan-th', repo: 'org/new-owner', from_agent_id: 'agent-n', body: 'Replacement body', created_at: NOW - 5 })],
    repo_discovery_complete: true,
    has_more: false,
  });
  await show(answer([]), { overview: origOv, repo: '', params: {} });
  $('[data-saved-thread="open-orphan-th"]').click();
  await vi.waitFor(() => expect($('#msgThreadReplyForm')).toBeTruthy());
  await show(answer([]), { overview: takeoverOv, repo: '', params: {} });
  await vi.waitFor(() => {
    expect($('#msgThreadReplyForm')).toBeNull();
    expect($('[data-ambiguous-repos]')).toBeTruthy();
  });

  // 35. New-message composer draft and selected alias channel reconcile seamlessly on initial
  // overview hydration without losing the draft.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  await show(
    answer([message('ca-1', { repo: 'legacy/chan-alias', from_agent_id: 'agent-a', body: 'Hello alias', created_at: NOW - 10 })]),
    { overview: undefined, repo: '', params: {} },
  );
  const aliasChanBtn = $$('[data-channel]').find((b) => (b.textContent || '').includes('legacy/chan-alias'));
  expect(aliasChanBtn).toBeTruthy();
  aliasChanBtn!.click();
  await tick();
  await setVal('msgBody', 'Draft on alias channel before overview');
  await show(
    answer([message('ca-1', { repo: 'legacy/chan-alias', from_agent_id: 'agent-a', body: 'Hello alias', created_at: NOW - 10 })]),
    {
      overview: { repos_list: [{ name: 'org/canon-chan', github_repo: 'org/canon-chan', aliases: ['legacy/chan-alias'], lookup_keys: ['org/canon-chan', 'legacy/chan-alias'] }] },
      repo: '',
      params: {},
    },
  );
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Draft on alias channel before overview');
});

test('tracks in-flight composer send across migration, exposes colliding composer drafts, and scopes pin confirmation to owner', async () => {
  // 36. In-flight new-message composer POST started on an alias channel before overview
  // clears the migrated canonical draft key when overview resolves while POST is pending.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  let resolvePost!: (v: unknown) => void;
  api.post.mockReset();
  api.post.mockImplementationOnce(() => new Promise((res) => { resolvePost = res; }));
  await show(
    answer([message('mig-1', { repo: 'legacy/mig-alias', from_agent_id: 'agent-a', body: 'hi', created_at: NOW - 10 })]),
    { overview: undefined, repo: '', params: {} },
  );
  $$('[data-channel]').find((b) => (b.textContent || '').includes('legacy/mig-alias'))!.click();
  await tick();
  await setVal('msgBody', 'Sent before overview hydration');
  $('#msgComposer').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  await show(
    answer([message('mig-1', { repo: 'legacy/mig-alias', from_agent_id: 'agent-a', body: 'hi', created_at: NOW - 10 })]),
    {
      overview: { repos_list: [{ name: 'org/mig-canon', github_repo: 'org/mig-canon', aliases: ['legacy/mig-alias'], lookup_keys: ['org/mig-canon', 'legacy/mig-alias'] }] },
      repo: '',
      params: {},
    },
  );
  resolvePost({ delivery_mode: 'queued' });
  await tick();
  await tick();
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('');

  // 37. Colliding pre-overview alias and canonical composer drafts remain recoverable via
  // [data-conflicting-composer-draft] -> "Load alias draft".
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  await show(
    answer([
      message('col-1', { repo: 'legacy/col-alias', from_agent_id: 'agent-a', body: 'alias', created_at: NOW - 10 }),
      message('col-2', { repo: 'org/col-canon', from_agent_id: 'agent-b', body: 'canon', created_at: NOW - 5 }),
    ]),
    { overview: undefined, repo: '', params: {} },
  );
  $$('[data-channel]').find((b) => (b.textContent || '').includes('legacy/col-alias'))!.click();
  await tick();
  await setVal('msgBody', 'Alias draft text');
  $$('[data-channel]').find((b) => (b.textContent || '').includes('org/col-canon'))!.click();
  await tick();
  await setVal('msgBody', 'Canonical draft text');
  await show(
    answer([
      message('col-1', { repo: 'legacy/col-alias', from_agent_id: 'agent-a', body: 'alias', created_at: NOW - 10 }),
      message('col-2', { repo: 'org/col-canon', from_agent_id: 'agent-b', body: 'canon', created_at: NOW - 5 }),
    ]),
    {
      overview: { repos_list: [{ name: 'org/col-canon', github_repo: 'org/col-canon', aliases: ['legacy/col-alias'], lookup_keys: ['org/col-canon', 'legacy/col-alias'] }] },
      repo: '',
      params: {},
    },
  );
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Canonical draft text');
  expect($('[data-conflicting-composer-draft]')).toBeTruthy();
  // Recovery swap is disabled while a composer submission is in flight.
  let resolveSwapGuard!: (v: unknown) => void;
  api.post.mockReset();
  api.post.mockImplementationOnce(() => new Promise((res) => { resolveSwapGuard = res; }));
  $('#msgComposer').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  expect($<HTMLButtonElement>('[data-conflicting-composer-draft] button').disabled).toBe(true);
  $('[data-conflicting-composer-draft] button').click();
  await tick();
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Canonical draft text');
  resolveSwapGuard({ delivery_mode: 'queued' });
  await tick();
  await tick();
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('');
  // Alias draft survived intact and is still recoverable after the send completes.
  $('[data-conflicting-composer-draft] button').click();
  await tick();
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Alias draft text');
  expect($('[data-conflicting-composer-draft]')).toBeNull();
});

test('incomplete discovery with partial candidates offers all mounted repos, fleet, and Retry', async () => {
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('partial-1', { thread_id: 'partial-th', repo: 'org/found-one', from_agent_id: 'agent-a', body: 'Partial hit', created_at: NOW - 10 })],
    repo_samples: [message('partial-1', { thread_id: 'partial-th', repo: 'org/found-one', from_agent_id: 'agent-a', body: 'Partial hit', created_at: NOW - 10 })],
    repo_discovery_complete: false,
    has_more: true,
  });
  await show(
    answer([message('f-1', { repo: 'org/found-one', body: 'list item', created_at: NOW - 20 })]),
    {
      overview: {
        repos_list: [
          { name: 'org/found-one', github_repo: 'org/found-one', lookup_keys: ['org/found-one'] },
          { name: 'org/missed-repo', github_repo: 'org/missed-repo', lookup_keys: ['org/missed-repo'] },
        ],
      },
      repo: '',
      params: { thread_id: 'partial-th' },
    },
  );
  await vi.waitFor(() => {
    const picker = $('[data-ambiguous-repos]');
    expect(picker).toBeTruthy();
    // Found candidate appears once (deduplicated against repoChoices).
    expect($$('[data-ambiguous-repos] [data-choose-repo="org/found-one"]')).toHaveLength(1);
    // Unseen mounted repository and fleet scope are also offered explicitly.
    expect($('[data-ambiguous-repos] [data-choose-repo="org/missed-repo"]')).toBeTruthy();
    expect($('[data-ambiguous-repos] [data-choose-repo="__empty__"]')).toBeTruthy();
    // Retry button is present in the incomplete picker.
    expect($$('[data-ambiguous-repos] button').some((b) => (b.textContent || '').trim() === 'Retry')).toBe(true);
    // Replies remain unavailable until the user explicitly chooses a scope.
    expect($('#msgReplyBody')).toBeNull();
  });

  // Choosing the missed mounted repo opens that scope directly.
  api.get.mockResolvedValueOnce({
    messages: [message('missed-1', { thread_id: 'partial-th', repo: 'org/missed-repo', from_agent_id: 'agent-m', body: 'Found in missed repo', created_at: NOW - 5 })],
    has_more: false,
  });
  $('[data-ambiguous-repos] [data-choose-repo="org/missed-repo"]').click();
  await vi.waitFor(() => {
    expect($('#msgThread').textContent).toContain('Found in missed repo');
  });
});

test('confirmed draft owner prevents cross-repo leak after alias takeover and preserves id/rev across swap', async () => {
  // 1. Draft written under confirmed repo A must NOT be offered as a conflict inside repo B
  // after A is unmounted and B claims A's former name as an alias.
  api.get.mockReset();
  const ovA = {
    repos_list: [
      { name: 'org/repo-a', github_repo: 'org/repo-a', lookup_keys: ['org/repo-a'] },
    ],
  };
  await show(
    answer([message('leak-a1', { thread_id: 'leak-th', repo: 'org/repo-a', from_agent_id: 'agent-a', body: 'A thread', created_at: NOW - 10 })]),
    { overview: ovA, repo: 'org/repo-a', params: { thread_id: 'leak-th' } },
  );
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'Secret draft for repo A');

  // Unmount A and let B claim org/repo-a as an alias.
  const ovB = {
    repos_list: [
      { name: 'org/repo-b', github_repo: 'org/repo-b', aliases: ['org/repo-a'], lookup_keys: ['org/repo-b', 'org/repo-a'] },
    ],
  };
  await show(
    answer([message('leak-b1', { thread_id: 'leak-th', repo: 'org/repo-b', from_agent_id: 'agent-b', body: 'B thread', created_at: NOW - 5 })]),
    { overview: ovB, repo: 'org/repo-b', params: { thread_id: 'leak-th' } },
  );
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('');
  expect($('[data-conflicting-draft]')).toBeNull();

  // 2. Swapping a colliding same-owner alias draft after closing/reopening during an
  // in-flight reply POST preserves id/rev so completion clears the submitted draft.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockImplementation(async (_url: string, opts?: Record<string, unknown>) => {
    const q = (opts?.query || opts || {}) as Record<string, string>;
    if (q.repo === 'legacy/sw-alias') {
      return {
        messages: [message('sw-1', { thread_id: 'swap-inflight-th', repo: 'legacy/sw-alias', from_agent_id: 'agent-a', body: 'Alias msg', created_at: NOW - 15 })],
        repo_samples: [],
        repo_discovery_complete: true,
        has_more: false,
      };
    }
    return {
      messages: [message('sw-2', { thread_id: 'swap-inflight-th', repo: 'org/sw-canon', from_agent_id: 'agent-b', body: 'Canon msg', created_at: NOW - 10 })],
      repo_samples: [],
      repo_discovery_complete: true,
      has_more: false,
    };
  });
  await show(
    answer([message('sw-1', { thread_id: 'swap-inflight-th', repo: 'legacy/sw-alias', from_agent_id: 'agent-a', body: 'Alias msg', created_at: NOW - 15 })]),
    { overview: undefined, repo: 'legacy/sw-alias', params: { thread_id: 'swap-inflight-th' } },
  );
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'Alias colliding draft');
  $('[data-close-thread]').click();
  await tick();

  await show(
    answer([message('sw-2', { thread_id: 'swap-inflight-th', repo: 'org/sw-canon', from_agent_id: 'agent-b', body: 'Canon msg', created_at: NOW - 10 })]),
    { overview: undefined, repo: 'org/sw-canon', params: { thread_id: 'swap-inflight-th' } },
  );
  await vi.waitFor(() => expect($('[data-open-thread="swap-inflight-th"]')).toBeTruthy());
  $('[data-open-thread="swap-inflight-th"]').click();
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'In-flight canon reply');

  // Hydrate overview resolving legacy/sw-alias -> org/sw-canon (creates collision).
  const ovSw = {
    repos_list: [
      { name: 'org/sw-canon', github_repo: 'org/sw-canon', aliases: ['legacy/sw-alias'], lookup_keys: ['org/sw-canon', 'legacy/sw-alias'] },
    ],
  };
  await show(
    answer([message('sw-2', { thread_id: 'swap-inflight-th', repo: 'org/sw-canon', from_agent_id: 'agent-b', body: 'Canon msg', created_at: NOW - 10 })]),
    { overview: ovSw, repo: 'org/sw-canon', params: { thread_id: 'swap-inflight-th' } },
  );
  await vi.waitFor(() => expect($('[data-conflicting-draft]')).toBeTruthy());

  // Start reply POST, close and reopen the thread while it is still pending.
  let resolveSend!: (v: unknown) => void;
  api.post.mockReset();
  api.post.mockImplementationOnce(() => new Promise((res) => { resolveSend = res; }));
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  $('[data-close-thread]').click();
  await tick();
  $('[data-open-thread="swap-inflight-th"]').click();
  await vi.waitFor(() => expect($('[data-conflicting-draft]')).toBeTruthy());

  // Swap the alias draft into the active slot while the POST is still in flight.
  $('[data-conflicting-draft] button').click();
  await tick();
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Alias colliding draft');
  expect($('[data-conflicting-draft]')).toBeTruthy();

  // Resolve the in-flight POST -> the submitted draft (swapped into conflictKey) MUST be cleared!
  resolveSend({ delivery_mode: 'queued' });
  await vi.waitFor(() => expect($('[data-conflicting-draft]')).toBeNull());
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Alias colliding draft');
});

test('quarantines colliding reply drafts from new alias owners and ties composer drafts to confirmed owner', async () => {
  // 1. Confirmed composer draft written for repo A must NOT surface in repo B's
  // [data-conflicting-composer-draft] after A unmounts and B claims A's name as an alias.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  const ovCompA = {
    repos_list: [
      { name: 'org/comp-a', github_repo: 'org/comp-a', lookup_keys: ['org/comp-a'] },
    ],
  };
  await show(
    answer([message('ca-m1', { repo: 'org/comp-a', from_agent_id: 'agent-a', body: 'hi A', created_at: NOW - 10 })]),
    { overview: ovCompA, repo: '', params: {} },
  );
  $$('[data-channel]').find((b) => (b.textContent || '').includes('org/comp-a'))!.click();
  await tick();
  await setVal('msgBody', 'Secret composer draft for A');

  // Unmount org/comp-a and let org/comp-b claim org/comp-a as an alias.
  const ovCompB = {
    repos_list: [
      { name: 'org/comp-b', github_repo: 'org/comp-b', aliases: ['org/comp-a'], lookup_keys: ['org/comp-b', 'org/comp-a'] },
    ],
  };
  await show(
    answer([message('cb-m1', { repo: 'org/comp-b', from_agent_id: 'agent-b', body: 'hi B', created_at: NOW - 5 })]),
    { overview: ovCompB, repo: '', params: {} },
  );
  $$('[data-channel]').find((b) => (b.textContent || '').includes('org/comp-b'))!.click();
  await tick();
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('');
  expect($('[data-conflicting-composer-draft]')).toBeNull();

  // 2. Quarantined pre-overview colliding alias reply draft (confirmed for org/q-canon)
  // must NOT be loaded via initialReplyDraft when a new repo later mounts under legacy/q-alias.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockImplementation(async (_url: string, opts?: Record<string, unknown>) => {
    const q = (opts?.query || opts || {}) as Record<string, string>;
    if (q.repo === 'legacy/q-alias') {
      return {
        messages: [message('q-1', { thread_id: 'quar-th', repo: 'legacy/q-alias', from_agent_id: 'agent-a', body: 'Alias root', created_at: NOW - 15 })],
        repo_samples: [],
        repo_discovery_complete: true,
        has_more: false,
      };
    }
    return {
      messages: [message('q-2', { thread_id: 'quar-th', repo: 'org/q-canon', from_agent_id: 'agent-b', body: 'Canon root', created_at: NOW - 10 })],
      repo_samples: [],
      repo_discovery_complete: true,
      has_more: false,
    };
  });
  await show(
    answer([message('q-1', { thread_id: 'quar-th', repo: 'legacy/q-alias', from_agent_id: 'agent-a', body: 'Alias root', created_at: NOW - 15 })]),
    { overview: undefined, repo: 'legacy/q-alias', params: { thread_id: 'quar-th' } },
  );
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'Quarantined draft for q-canon');
  $('[data-close-thread]').click();
  await tick();
  await show(
    answer([message('q-2', { thread_id: 'quar-th', repo: 'org/q-canon', from_agent_id: 'agent-b', body: 'Canon root', created_at: NOW - 10 })]),
    { overview: undefined, repo: 'org/q-canon', params: { thread_id: 'quar-th' } },
  );
  await vi.waitFor(() => expect($('[data-open-thread="quar-th"]')).toBeTruthy());
  $('[data-open-thread="quar-th"]').click();
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'Canonical draft for q-canon');

  // Hydrate overview resolving legacy/q-alias -> org/q-canon (quarantines alias draft).
  const ovQ = {
    repos_list: [
      { name: 'org/q-canon', github_repo: 'org/q-canon', aliases: ['legacy/q-alias'], lookup_keys: ['org/q-canon', 'legacy/q-alias'] },
    ],
  };
  await show(
    answer([message('q-2', { thread_id: 'quar-th', repo: 'org/q-canon', from_agent_id: 'agent-b', body: 'Canon root', created_at: NOW - 10 })]),
    { overview: ovQ, repo: 'org/q-canon', params: { thread_id: 'quar-th' } },
  );
  await vi.waitFor(() => expect($('[data-conflicting-draft]')).toBeTruthy());

  // Now mount a brand-new standalone repo named literally legacy/q-alias and open quar-th:
  // it MUST see an empty reply box (NOT the quarantined draft belonging to org/q-canon).
  const ovNewOwner = {
    repos_list: [
      { name: 'org/q-canon', github_repo: 'org/q-canon', lookup_keys: ['org/q-canon'] },
      { name: 'legacy/q-alias', github_repo: 'legacy/q-alias', lookup_keys: ['legacy/q-alias'] },
    ],
  };
  $('[data-close-thread]').click();
  await tick();
  await show(
    answer([message('q-1', { thread_id: 'quar-th', repo: 'legacy/q-alias', from_agent_id: 'agent-n', body: 'New standalone alias repo', created_at: NOW - 2 })]),
    { overview: ovNewOwner, repo: 'legacy/q-alias', params: { thread_id: 'quar-th' } },
  );
  await vi.waitFor(() => expect($('[data-open-thread="quar-th"]')).toBeTruthy());
  $('[data-open-thread="quar-th"]').click();
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('');
  expect($('[data-conflicting-draft]')).toBeNull();

  // 3. When the alias panel itself is open during initial overview hydration and collides
  // with an existing canonical draft, the panel remounts to show the canonical draft so
  // subsequent edits never overwrite it with the alias panel's stale local text.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockImplementation(async (_url: string, opts?: Record<string, unknown>) => {
    const q = (opts?.query || opts || {}) as Record<string, string>;
    if (q.repo === 'legacy/rm-alias') {
      return {
        messages: [message('rm-1', { thread_id: 'remount-th', repo: 'legacy/rm-alias', from_agent_id: 'agent-a', body: 'Alias msg', created_at: NOW - 15 })],
        repo_samples: [],
        repo_discovery_complete: true,
        has_more: false,
      };
    }
    return {
      messages: [message('rm-2', { thread_id: 'remount-th', repo: 'org/rm-canon', from_agent_id: 'agent-b', body: 'Canon msg', created_at: NOW - 10 })],
      repo_samples: [],
      repo_discovery_complete: true,
      has_more: false,
    };
  });
  await show(
    answer([message('rm-2', { thread_id: 'remount-th', repo: 'org/rm-canon', from_agent_id: 'agent-b', body: 'Canon msg', created_at: NOW - 10 })]),
    { overview: undefined, repo: 'org/rm-canon', params: { thread_id: 'remount-th' } },
  );
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'Canonical draft kept on remount');
  $('[data-close-thread]').click();
  await tick();
  await show(
    answer([message('rm-1', { thread_id: 'remount-th', repo: 'legacy/rm-alias', from_agent_id: 'agent-a', body: 'Alias msg', created_at: NOW - 15 })]),
    { overview: undefined, repo: 'legacy/rm-alias', params: { thread_id: 'remount-th' } },
  );
  await vi.waitFor(() => expect($('[data-open-thread="remount-th"]')).toBeTruthy());
  $('[data-open-thread="remount-th"]').click();
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'Alias draft open during hydration');

  // Hydrate overview while alias panel is still mounted -> MUST remount to canonical draft!
  const ovRm = {
    repos_list: [
      { name: 'org/rm-canon', github_repo: 'org/rm-canon', aliases: ['legacy/rm-alias'], lookup_keys: ['org/rm-canon', 'legacy/rm-alias'] },
    ],
  };
  await show(
    answer([message('rm-1', { thread_id: 'remount-th', repo: 'legacy/rm-alias', from_agent_id: 'agent-a', body: 'Alias msg', created_at: NOW - 15 })]),
    { overview: ovRm, repo: 'legacy/rm-alias', params: { thread_id: 'remount-th' } },
  );
  await vi.waitFor(() => {
    expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Canonical draft kept on remount');
    expect($('[data-conflicting-draft]')?.textContent).toContain('Alias draft open during hydration');
  });

  // 4. After initial overview hydration migrates a pre-overview composer draft from
  // legacy/redir-a -> org/redir-a, mounting a standalone repo literally named legacy/redir-a
  // and sending a new message there MUST clear legacy/redir-a's draft without erasing org/redir-a.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  await show(
    answer([message('rd-1', { repo: 'legacy/redir-a', from_agent_id: 'agent-a', body: 'hi', created_at: NOW - 10 })]),
    { overview: undefined, repo: '', params: {} },
  );
  $$('[data-channel]').find((b) => (b.textContent || '').includes('legacy/redir-a'))!.click();
  await tick();
  await setVal('msgBody', 'Original draft migrated to org/redir-a');
  const ovRedir1 = {
    repos_list: [
      { name: 'org/redir-a', github_repo: 'org/redir-a', aliases: ['legacy/redir-a'], lookup_keys: ['org/redir-a', 'legacy/redir-a'] },
    ],
  };
  await show(
    answer([message('rd-1', { repo: 'legacy/redir-a', from_agent_id: 'agent-a', body: 'hi', created_at: NOW - 10 })]),
    { overview: ovRedir1, repo: '', params: {} },
  );
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Original draft migrated to org/redir-a');

  // Now mount standalone legacy/redir-a alongside org/redir-a.
  const ovRedir2 = {
    repos_list: [
      { name: 'org/redir-a', github_repo: 'org/redir-a', lookup_keys: ['org/redir-a'] },
      { name: 'legacy/redir-a', github_repo: 'legacy/redir-a', lookup_keys: ['legacy/redir-a'] },
    ],
  };
  await show(
    answer([
      message('rd-1', { repo: 'legacy/redir-a', from_agent_id: 'agent-a', body: 'standalone', created_at: NOW - 5 }),
      message('rd-2', { repo: 'org/redir-a', from_agent_id: 'agent-b', body: 'canon', created_at: NOW - 3 }),
    ]),
    { overview: ovRedir2, repo: '', params: {} },
  );
  $$('[data-channel]').find((b) => (b.textContent || '').includes('legacy/redir-a'))!.click();
  await tick();
  // Send identical text on standalone legacy/redir-a -> MUST clear legacy/redir-a, keep org/redir-a!
  await setVal('msgBody', 'Original draft migrated to org/redir-a');
  api.post.mockReset();
  api.post.mockResolvedValueOnce({ delivery_mode: 'queued' });
  $('#msgComposer').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await vi.waitFor(() => expect($<HTMLTextAreaElement>('#msgBody').value).toBe(''));
  $$('[data-channel]').find((b) => (b.textContent || '').includes('org/redir-a'))!.click();
  await tick();
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Original draft migrated to org/redir-a');

  // 5. In-flight pre-overview composer POST that collides with an existing canonical draft
  // during initial overview hydration clears the quarantined alias draft (and drops the
  // "Load alias draft" banner) without touching the independent canonical draft.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  await show(
    answer([
      message('colp-1', { repo: 'legacy/colp-alias', from_agent_id: 'agent-a', body: 'alias', created_at: NOW - 10 }),
      message('colp-2', { repo: 'org/colp-canon', from_agent_id: 'agent-b', body: 'canon', created_at: NOW - 5 }),
    ]),
    { overview: undefined, repo: '', params: {} },
  );
  $$('[data-channel]').find((b) => (b.textContent || '').includes('org/colp-canon'))!.click();
  await tick();
  await setVal('msgBody', 'Independent canonical draft');
  $$('[data-channel]').find((b) => (b.textContent || '').includes('legacy/colp-alias'))!.click();
  await tick();
  await setVal('msgBody', 'Sent alias draft colliding');
  let resolveColPost!: (v: unknown) => void;
  api.post.mockReset();
  api.post.mockImplementationOnce(() => new Promise((res) => { resolveColPost = res; }));
  $('#msgComposer').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  const ovColp = {
    repos_list: [
      { name: 'org/colp-canon', github_repo: 'org/colp-canon', aliases: ['legacy/colp-alias'], lookup_keys: ['org/colp-canon', 'legacy/colp-alias'] },
    ],
  };
  await show(
    answer([
      message('colp-1', { repo: 'legacy/colp-alias', from_agent_id: 'agent-a', body: 'alias', created_at: NOW - 10 }),
      message('colp-2', { repo: 'org/colp-canon', from_agent_id: 'agent-b', body: 'canon', created_at: NOW - 5 }),
    ]),
    { overview: ovColp, repo: '', params: {} },
  );
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Independent canonical draft');
  expect($('[data-conflicting-composer-draft]')).toBeTruthy();
  resolveColPost({ delivery_mode: 'queued' });
  await vi.waitFor(() => expect($('[data-conflicting-composer-draft]')).toBeNull());
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Independent canonical draft');

  // 6. Repository alias containing '@' preserves its composer draft across initial hydration.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  await show(
    answer([message('at-1', { repo: 'legacy/team@work', from_agent_id: 'agent-a', body: 'hi', created_at: NOW - 10 })]),
    { overview: undefined, repo: '', params: {} },
  );
  $$('[data-channel]').find((b) => (b.textContent || '').includes('legacy/team@work'))!.click();
  await tick();
  await setVal('msgBody', 'Draft for @-bearing alias');
  const ovAt = {
    repos_list: [
      { name: 'org/team', github_repo: 'org/team', aliases: ['legacy/team@work'], lookup_keys: ['org/team', 'legacy/team@work'] },
    ],
  };
  await show(
    answer([message('at-1', { repo: 'legacy/team@work', from_agent_id: 'agent-a', body: 'hi', created_at: NOW - 10 })]),
    { overview: ovAt, repo: '', params: {} },
  );
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Draft for @-bearing alias');

  // 7. Reassigning a repository name while a composer POST is in flight and typing identical
  // text under the new owner MUST NOT erase the new owner's draft when the old send finishes.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  const ovReA = {
    repos_list: [
      { name: 'org/old-owner', github_repo: 'org/old-owner', lookup_keys: ['org/old-owner'] },
    ],
  };
  await show(
    answer([message('ra-1', { repo: 'org/old-owner', from_agent_id: 'agent-a', body: 'hi', created_at: NOW - 10 })]),
    { overview: ovReA, repo: '', params: {} },
  );
  $$('[data-channel]').find((b) => (b.textContent || '').includes('org/old-owner'))!.click();
  await tick();
  await setVal('msgBody', 'Shared text across owners');
  let resolveOldOwner!: (v: unknown) => void;
  api.post.mockReset();
  api.post.mockImplementationOnce(() => new Promise((res) => { resolveOldOwner = res; }));
  $('#msgComposer').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  // Reassign org/old-owner as an alias of org/new-owner while the send is still pending.
  const ovReB = {
    repos_list: [
      { name: 'org/new-owner', github_repo: 'org/new-owner', aliases: ['org/old-owner'], lookup_keys: ['org/new-owner', 'org/old-owner'] },
    ],
  };
  await show(
    answer([message('ra-1', { repo: 'org/old-owner', from_agent_id: 'agent-a', body: 'hi', created_at: NOW - 10 })]),
    { overview: ovReB, repo: '', params: {} },
  );
  // Active channel still carries org/old-owner (now resolving to org/new-owner):
  // typing identical text creates a new draftId and quarantines org/old-owner's draft.
  await setVal('msgBody', 'Shared text across owners');
  resolveOldOwner({ delivery_mode: 'queued' });
  await tick();
  await tick();
  // New owner's draft MUST survive intact (old send cleared ONLY old owner's draftId).
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Shared text across owners');

  // 8. Signature helpers encode tuples/arrays unambiguously (commas in aliases and missing
  // vs empty lookup_keys never collide).
  const ovCommaSingle = { repos_list: [{ name: 'org/sig', github_repo: 'org/sig', aliases: ['old,extra'] }] };
  const ovCommaSplit = { repos_list: [{ name: 'org/sig', github_repo: 'org/sig', aliases: ['old', 'extra'] }] };
  const ovMissingKeys = { repos_list: [{ name: 'org/sig', github_repo: 'org/sig' }] };
  const ovEmptyKeys = { repos_list: [{ name: 'org/sig', github_repo: 'org/sig', lookup_keys: [] }] };
  expect(overviewReposSignature(ovCommaSingle)).not.toBe(overviewReposSignature(ovCommaSplit));
  expect(repoAliasSignatureFor(ovCommaSingle, 'org/sig')).not.toBe(repoAliasSignatureFor(ovCommaSplit, 'org/sig'));
  expect(overviewReposSignature(ovMissingKeys)).not.toBe(overviewReposSignature(ovEmptyKeys));

  // 9. Thread reply POST sends the confirmed canonical repository name rather than a
  // historical alias from thread.root.repo.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  const ovReplyCanon = {
    repos_list: [
      { name: 'org/reply-canon', github_repo: 'org/reply-canon', aliases: ['legacy/reply-alias'], lookup_keys: ['org/reply-canon', 'legacy/reply-alias'] },
    ],
  };
  api.get.mockReset();
  api.get.mockResolvedValue({
    messages: [message('rc-root', { thread_id: 'rc-th', repo: 'legacy/reply-alias', from_agent_id: 'agent-a', body: 'Historical alias root', created_at: NOW - 10 })],
    repo_samples: [],
    repo_discovery_complete: true,
    has_more: false,
  });
  await show(
    answer([message('rc-root', { thread_id: 'rc-th', repo: 'legacy/reply-alias', from_agent_id: 'agent-a', body: 'Historical alias root', created_at: NOW - 10 })]),
    { overview: ovReplyCanon, repo: 'org/reply-canon', params: { thread_id: 'rc-th' } },
  );
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'Reply to canonical owner');
  api.post.mockReset();
  api.post.mockResolvedValueOnce({ delivery_mode: 'queued' });
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await vi.waitFor(() => expect(api.post).toHaveBeenCalledTimes(1));
  expect(api.post.mock.calls[0][1].repo).toBe('org/reply-canon');

  // 10. Repeated alias reassignment (A -> B -> A -> B) isolates composer drafts under
  // each owner's canonical channel key so neither owner ever clobbers or leaks into the other.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  const ovCycleA1 = { repos_list: [{ name: 'org/cyc-a', github_repo: 'org/cyc-a', lookup_keys: ['org/cyc-a'] }] };
  const ovCycleB1 = { repos_list: [{ name: 'org/cyc-b', github_repo: 'org/cyc-b', aliases: ['org/cyc-a'], lookup_keys: ['org/cyc-b', 'org/cyc-a'] }] };
  await show(answer([message('c-1', { repo: 'org/cyc-a', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]), { overview: ovCycleA1, repo: '', params: {} });
  $$('[data-channel]').find((b) => (b.textContent || '').includes('org/cyc-a'))!.click();
  await tick();
  await setVal('msgBody', 'First draft for A');
  await show(answer([message('c-1', { repo: 'org/cyc-a', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]), { overview: ovCycleB1, repo: '', params: {} });
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('');
  await setVal('msgBody', 'First draft for B');
  await show(answer([message('c-1', { repo: 'org/cyc-a', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]), { overview: ovCycleA1, repo: '', params: {} });
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('First draft for A');
  await setVal('msgBody', 'Second draft for A');
  await show(answer([message('c-1', { repo: 'org/cyc-a', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]), { overview: ovCycleB1, repo: '', params: {} });
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('First draft for B');
  await setVal('msgBody', 'Second draft for B');
  // Return to A: A's draft is preserved intact alongside B's isolated draft.
  await show(answer([message('c-1', { repo: 'org/cyc-a', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]), { overview: ovCycleA1, repo: '', params: {} });
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Second draft for A');

  // 11. Pending reply send remains guarded across panel close/reopen so the same draft
  // revision cannot be submitted twice while the first POST is still in flight.
  page.unmount();
  at({ overview: undefined, repo: '', params: {} });
  page.mount(t.frame);
  api.get.mockReset();
  api.get.mockResolvedValue({
    messages: [message('pg-root', { thread_id: 'pg-th', repo: 'org/pg', from_agent_id: 'agent-a', body: 'root', created_at: NOW - 10 })],
    repo_samples: [],
    repo_discovery_complete: true,
    has_more: false,
  });
  await show(
    answer([message('pg-root', { thread_id: 'pg-th', repo: 'org/pg', from_agent_id: 'agent-a', body: 'root', created_at: NOW - 10 })]),
    { overview: { repos_list: [{ name: 'org/pg', github_repo: 'org/pg', lookup_keys: ['org/pg'] }] }, repo: 'org/pg', params: { thread_id: 'pg-th' } },
  );
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  await setVal('msgReplyBody', 'Only send once');
  let resolveDup!: (v: unknown) => void;
  api.post.mockReset();
  api.post.mockImplementationOnce(() => new Promise((res) => { resolveDup = res; }));
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  $('[data-close-thread]').click();
  await tick();
  $('[data-open-thread="pg-th"]').click();
  await vi.waitFor(() => expect($('#msgReplyBody')).toBeTruthy());
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  expect(api.post).toHaveBeenCalledTimes(1);
  resolveDup({ delivery_mode: 'queued' });
  await vi.waitFor(() => expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe(''));

  // 12. Pre-overview #all draft scoped to an alias repository stays visible after hydration
  // while shell scope remains the alias, sends canonical repo name, routes a rejected send error
  // to the migrated canonical key, and hides both draft and error after reassignment to repo B.
  page.unmount();
  at({ overview: undefined, repo: 'legacy/all-alias', params: {} });
  page.mount(t.frame);
  await show(
    answer([message('aa-1', { repo: 'legacy/all-alias', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]),
    { overview: undefined, repo: 'legacy/all-alias', params: {} },
  );
  await setVal('msgBody', 'Draft for owner A in #all');
  let rejectAllSend!: (err: Error) => void;
  api.post.mockReset();
  api.post.mockImplementationOnce(() => new Promise((_res, rej) => { rejectAllSend = rej; }));
  $('#msgComposer').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  expect(api.post).toHaveBeenCalledTimes(1);
  expect((api.post.mock.calls[0][1] as any).repo).toBe('legacy/all-alias');
  const ovAllA = {
    repos_list: [
      { name: 'org/all-a', github_repo: 'org/all-a', aliases: ['legacy/all-alias'], lookup_keys: ['org/all-a', 'legacy/all-alias'] },
    ],
  };
  await show(
    answer([message('aa-1', { repo: 'legacy/all-alias', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]),
    { overview: ovAllA, repo: 'legacy/all-alias', params: {} },
  );
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Draft for owner A in #all');
  rejectAllSend(new Error('send exploded after hydration'));
  await vi.waitFor(() => expect($('#msgComposeStatus').textContent).toContain('send exploded after hydration'));
  // Sending again once overview is loaded uses the confirmed canonical repository name.
  api.post.mockImplementationOnce(() => Promise.resolve({ delivery_mode: 'queued' }));
  $('#msgComposer').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
  expect((api.post.mock.calls[1][1] as any).repo).toBe('org/all-a');
  await vi.waitFor(() => expect($<HTMLTextAreaElement>('#msgBody').value).toBe(''));
  // Reassigning legacy/all-alias to org/all-b hides owner A's draft and status.
  await setVal('msgBody', 'Second draft for A');
  const ovAllB = {
    repos_list: [
      { name: 'org/all-b', github_repo: 'org/all-b', aliases: ['legacy/all-alias'], lookup_keys: ['org/all-b', 'legacy/all-alias'] },
    ],
  };
  await show(
    answer([message('aa-1', { repo: 'legacy/all-alias', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]),
    { overview: ovAllB, repo: 'legacy/all-alias', params: {} },
  );
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('');
  expect($('#msgComposeStatus').textContent).toBe('');

  // 13. Quarantined #all alias draft is recoverable and preserves both drafts when toggled.
  page.unmount();
  at({ overview: undefined, repo: 'legacy/all-alias', params: {} });
  page.mount(t.frame);
  await show(
    answer([message('aa-1', { repo: 'legacy/all-alias', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]),
    { overview: undefined, repo: 'legacy/all-alias', params: {} },
  );
  await setVal('msgBody', 'Alias #all draft');
  await show(
    answer([message('aa-1', { repo: 'org/all-a', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]),
    { overview: undefined, repo: 'org/all-a', params: {} },
  );
  await setVal('msgBody', 'Canonical #all draft');
  await show(
    answer([message('aa-1', { repo: 'org/all-a', from_agent_id: 'a', body: 'hi', created_at: NOW - 10 })]),
    { overview: ovAllA, repo: 'org/all-a', params: {} },
  );
  expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Canonical #all draft');
  const recover = $('[data-conflicting-composer-draft]');
  expect(recover?.textContent).toContain('legacy/all-alias');
  recover!.querySelector('button')!.click();
  await vi.waitFor(() => expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Alias #all draft'));
  const recoverBack = $('[data-conflicting-composer-draft]');
  expect(recoverBack?.textContent).toContain('Canonical #all draft');
  recoverBack!.querySelector('button')!.click();
  await vi.waitFor(() => expect($<HTMLTextAreaElement>('#msgBody').value).toBe('Canonical #all draft'));
});

test('server-backed full-history search, keyset cursor pagination, offset fallback, and scope widening (#1072)', async () => {
  // 1. Route search queries /api/messages with q= & include_total=true.
  const oldMatch = message('old-42', {
    from_agent_id: 'worker-old',
    to_agent_id: 'owner',
    repo: 'org/archive',
    subject: 'Deep archive needle',
    body: 'Found beyond the latest 200 messages',
    created_at: NOW - 86400 * 40,
  });
  api.batch.mockResolvedValue(answer([oldMatch]));
  await page.refresh(at({ repo: '', window: '7d', search: 'needle' }));
  await tick();
  const batchCalls = api.batch.mock.calls.at(-1)![0] as Array<{ id: string; path: string }>;
  const msgReq = batchCalls.find((c) => c.id === 'messages')!.path;
  const u = new URL(msgReq, 'http://localhost');
  expect(u.searchParams.get('q')).toBe('needle');
  expect(u.searchParams.get('window')).toBe('7d');
  expect(u.searchParams.get('include_total')).toBe('true');
  expect($('#msgScopeNotice').textContent).toMatch(/past 7d.*expired excluded/i);
  expect($('#msgFeed').textContent).toContain('Deep archive needle');

  // 2. Clicking "Search all time & expired" sets include_expired=true and patches window='all'.
  $('#msgWidenScopeBtn').click();
  await tick();
  expect(ui.patchRoute).toHaveBeenCalledWith('messages', expect.any(Function));
  const patched = ui.patchRoute.mock.calls.at(-1)![1]({ repo: '', search: 'needle', window: '7d', params: {} });
  expect(patched.window).toBe('all');
  expect(patched.search).toBe('needle');

  // 3. Unfiltered feed with omitted total & has_more=true shows "Showing N+ messages"
  // and paginates via keyset cursor (before_created_at + before_id + include_total=false).
  page.unmount();
  at({ repo: '', window: 'all', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [
            message('p0-a', { created_at: NOW - 10, subject: 'Newest' }),
            message('p0-b', { created_at: NOW - 20, subject: 'Second' }),
          ],
          has_more: true,
          next_before_created_at: NOW - 20,
          next_before_id: 'p0-b',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ repo: '', window: 'all', search: '' }));
  await tick();
  expect($('#msgFeedCount').textContent).toBe('Showing 2+ messages');
  expect($('#msgLoadMoreBtn')).toBeTruthy();

  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [
      message('p0-b', { created_at: NOW - 20, subject: 'Second dup' }),
      message('p1-c', { created_at: NOW - 30, subject: 'Third older' }),
    ],
    has_more: false,
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Third older'));
  const cursorURL = new URL(String(api.get.mock.calls[0][0]), 'http://localhost');
  expect(cursorURL.searchParams.get('before_created_at')).toBe(String(NOW - 20));
  expect(cursorURL.searchParams.get('before_id')).toBe('p0-b');
  expect(cursorURL.searchParams.get('include_total')).toBe('false');
  expect(cursorURL.searchParams.has('offset')).toBe(false);
  expect($$('[data-thread-card]')).toHaveLength(3);
  expect($('#msgLoadMoreBtn')).toBeNull();

  // 4. Load-more failure surfaces error + Retry, and falls back to offset when no cursor is emitted.
  page.unmount();
  at({ repo: '', window: 'all', search: 'retry-me' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('r0-a', { created_at: NOW - 10, subject: 'retry-me hit 1' })],
          total: 2,
          offset: 0,
          limit: 1,
          has_more: true,
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ repo: '', window: 'all', search: 'retry-me' }));
  await tick();
  expect($('#msgFeedCount').textContent).toBe('Showing 1 of 2 messages');
  api.get.mockReset();
  api.get.mockRejectedValueOnce(new Error('backend timeout'));
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgLoadMore').textContent).toContain('backend timeout'));
  api.get.mockResolvedValueOnce({
    messages: [message('r1-b', { created_at: NOW - 20, subject: 'retry-me hit 2' })],
    total: 2,
    offset: 1,
    limit: 1,
    has_more: false,
  });
  ($('#msgLoadMore [role="alert"] button') as HTMLButtonElement).click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('retry-me hit 2'));
  const offsetURL = new URL(String(api.get.mock.calls[1][0]), 'http://localhost');
  expect(offsetURL.searchParams.get('offset')).toBe('1');
  expect(offsetURL.searchParams.get('q')).toBe('retry-me');
  expect(offsetURL.searchParams.get('include_total')).toBe('false');

  // 5. Server Unicode match ('İstanbul' for query 'istanbul') is preserved once current feed loaded.
  page.unmount();
  at({ repo: '', window: 'all', search: 'istanbul' });
  page.mount(t.frame);
  api.batch.mockResolvedValue(answer([
    message('uni-1', { subject: 'İstanbul cluster status', body: 'Healthy', created_at: NOW - 10 }),
  ]));
  await page.refresh(at({ repo: '', window: 'all', search: 'istanbul' }));
  await tick();
  expect($('#msgFeed').textContent).toContain('İstanbul cluster status');

  // 6. Refresh revalidates retained older pages against expiry/window and drops disjoint caches.
  page.unmount();
  at({ repo: '', window: '1h', search: '' });
  page.mount(t.frame);
  const p0Fresh = message('win-0', { subject: 'Fresh 0', created_at: NOW - 60 });
  const p0Overlap = message('win-1', { subject: 'Overlap 1', created_at: NOW - 120 });
  const p1Expired = message('win-exp', { subject: 'Will expire', created_at: NOW - 180, expires_at: NOW - 1 });
  const p1AgedOut = message('win-old', { subject: 'Aged out', created_at: NOW - 7200 });
  const p1Valid = message('win-ok', { subject: 'Still valid', created_at: NOW - 300 });
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [p0Fresh, p0Overlap],
          has_more: true,
          next_before_created_at: NOW - 120,
          next_before_id: 'win-1',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ repo: '', window: '1h', search: '' }));
  await tick();
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [p0Overlap, p1Expired, p1AgedOut, p1Valid],
    has_more: true,
    next_before_created_at: NOW - 300,
    next_before_id: 'win-ok',
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Still valid'));
  // Refresh re-fetches the retained continuation page from the server (zero browser clock skew):
  // expired & aged-out rows omitted by the server are dropped while still-valid rows stay visible.
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [p0Overlap, p1Valid],
    has_more: true,
    next_before_created_at: NOW - 300,
    next_before_id: 'win-ok',
  });
  await page.refresh(at({ repo: '', window: '1h', search: '' }));
  await tick();
  expect($('#msgFeed').textContent).toContain('Still valid');
  expect($('#msgFeed').textContent).not.toContain('Will expire');
  expect($('#msgFeed').textContent).not.toContain('Aged out');

  // Disjoint refresh whose continuation no longer contains the old row replaces retained pages cleanly.
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('gap-0', { subject: 'Brand new head', created_at: NOW - 5 })],
          has_more: true,
          next_before_created_at: NOW - 5,
          next_before_id: 'gap-0',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('gap-1', { subject: 'Brand new older', created_at: NOW - 15 })],
    has_more: true,
    next_before_created_at: NOW - 15,
    next_before_id: 'gap-1',
  });
  await page.refresh(at({ repo: '', window: '1h', search: '' }));
  await tick();
  expect($('#msgFeed').textContent).toContain('Brand new head');
  expect($('#msgFeed').textContent).not.toContain('Still valid');

  // 7. In-flight Load more response is discarded if a same-path refresh changed page 0.
  page.unmount();
  at({ repo: '', window: '1h', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('gen1-0', { subject: 'Initial gen 1', created_at: NOW - 10 })],
          has_more: true,
          next_before_created_at: NOW - 10,
          next_before_id: 'gen1-0',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ repo: '', window: '1h', search: '' }));
  await tick();
  let resolveStaleMore!: (v: unknown) => void;
  api.get.mockReset();
  api.get.mockImplementationOnce(() => new Promise((res) => { resolveStaleMore = res; }));
  $('#msgLoadMoreBtn').click();
  await tick();
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('gen2-0', { subject: 'Refreshed gen 2', created_at: NOW - 2 })],
          has_more: true,
          next_before_created_at: NOW - 2,
          next_before_id: 'gen2-0',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ repo: '', window: '1h', search: '' }));
  await tick();
  resolveStaleMore({
    messages: [message('stale-older', { subject: 'Should be discarded', created_at: NOW - 500 })],
    has_more: false,
  });
  await tick();
  expect($('#msgFeed').textContent).toContain('Refreshed gen 2');
  expect($('#msgFeed').textContent).not.toContain('Should be discarded');

  // 8. Canonicalizing an alias channel during initial overview hydration reloads the feed.
  page.unmount();
  at({ overview: undefined, repo: '', window: 'all', search: '' });
  page.mount(t.frame);
  await show(
    answer([message('al-1', { repo: 'legacy/hyd-alias', subject: 'Alias item', created_at: NOW - 10 })]),
    { overview: undefined, repo: '', window: 'all', search: '' },
  );
  $('[data-channel="legacy/hyd-alias"]').click();
  await tick();
  api.batch.mockClear();
  const ovHyd = {
    repos_list: [
      { name: 'org/hyd-canon', github_repo: 'org/hyd-canon', aliases: ['legacy/hyd-alias'], lookup_keys: ['org/hyd-canon', 'legacy/hyd-alias'] },
    ],
  };
  await show(
    answer([message('al-1', { repo: 'org/hyd-canon', subject: 'Canonical item', created_at: NOW - 10 })]),
    { overview: ovHyd, repo: '', window: 'all', search: '' },
  );
  await vi.waitFor(() => {
    const reqs = api.batch.mock.calls.flatMap((c) => (c[0] as Array<{ id: string; path: string }>).filter((x) => x.id === 'messages').map((x) => x.path));
    expect(reqs.some((p) => p.includes('repo=org%2Fhyd-canon'))).toBe(true);
  });

  // 9. Filtered strict HTTP 500 retries once with include_total=false so readable results stay available.
  page.unmount();
  at({ overview: undefined, repo: '', window: 'all', search: 'corrupt-ok' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: { status: 500, body: { error: 'corrupt record in strict scan' } },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('fb-1', { subject: 'Recovered row', created_at: NOW - 10 })],
    has_more: true,
    next_before_created_at: NOW - 10,
    next_before_id: 'fb-1',
  });
  await page.refresh(at({ overview: undefined, repo: '', window: 'all', search: 'corrupt-ok' }));
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Recovered row'));
  const fbURL = new URL(String(api.get.mock.calls[0][0]), 'http://localhost');
  expect(fbURL.searchParams.get('include_total')).toBe('false');
  expect(fbURL.searchParams.get('q')).toBe('corrupt-ok');
  expect($('#msgFeedCount').textContent).toBe('Showing 1+ messages');

  // 10. Quiet unchanged same-path refresh keeps an in-flight Load older request alive.
  page.unmount();
  at({ overview: undefined, repo: '', window: '1h', search: '' });
  page.mount(t.frame);
  const qPage0 = {
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('q-0', { subject: 'Quiet head', created_at: NOW - 10 })],
          has_more: true,
          next_before_created_at: NOW - 10,
          next_before_id: 'q-0',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  };
  api.batch.mockResolvedValue(qPage0);
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  let resolveQuietMore!: (v: unknown) => void;
  api.get.mockReset();
  api.get.mockImplementationOnce(() => new Promise((res) => { resolveQuietMore = res; }));
  $('#msgLoadMoreBtn').click();
  await tick();
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  resolveQuietMore({
    messages: [message('q-1', { subject: 'Quiet older page', created_at: NOW - 50 })],
    has_more: false,
  });
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Quiet older page'));

  // 11. Failing same-path refresh keeps older messages loaded while the refresh was in flight.
  page.unmount();
  at({ overview: undefined, repo: '', window: '1h', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue(qPage0);
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  let rejectRefresh!: (err: Error) => void;
  api.batch.mockImplementationOnce(() => new Promise((_res, rej) => { rejectRefresh = rej; }));
  const pendingRefresh = page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('keep-older', { subject: 'Newly loaded older', created_at: NOW - 80 })],
    has_more: false,
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Newly loaded older'));
  rejectRefresh(new Error('transient refresh failure'));
  await pendingRefresh;
  await tick();
  expect($('#msgFeed').textContent).toContain('Newly loaded older');
  expect($('#msgFeed').textContent).toContain('transient refresh failure');

  // 12. Background same-path poll skips include_total=true; explicit Refresh recounts and drops retained pages.
  page.unmount();
  at({ overview: undefined, repo: '', window: 'all', search: 'poll-check' });
  page.mount(t.frame);
  api.batch.mockClear();
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('pc-0', { subject: 'poll-check 0', created_at: NOW - 10 })],
          total: 5,
          has_more: true,
          next_before_created_at: NOW - 10,
          next_before_id: 'pc-0',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ overview: undefined, repo: '', window: 'all', search: 'poll-check' }));
  await tick();
  const initialURL = new URL((api.batch.mock.calls.at(-1)![0] as Array<{ id: string; path: string }>).find((x) => x.id === 'messages')!.path, 'http://localhost');
  expect(initialURL.searchParams.get('include_total')).toBe('true');
  // Quiet background refresh omits recount (include_total=false) and marks count as lower bound (never stale exact).
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('pc-0', { subject: 'poll-check 0', created_at: NOW - 10 })],
          has_more: true,
          next_before_created_at: NOW - 10,
          next_before_id: 'pc-0',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ overview: undefined, repo: '', window: 'all', search: 'poll-check' }));
  await tick();
  const pollURL = new URL((api.batch.mock.calls.at(-1)![0] as Array<{ id: string; path: string }>).find((x) => x.id === 'messages')!.path, 'http://localhost');
  expect(pollURL.searchParams.get('include_total')).toBe('false');
  expect($('#msgFeedCount').textContent).toBe('Showing 1+ messages');
  // Load older, then trigger HTTP 500 -> no-total fallback overlapping retained pages: must drop exact-total label.
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('pc-1', { subject: 'poll-check 1', created_at: NOW - 20 })],
    has_more: true,
    next_before_created_at: NOW - 20,
    next_before_id: 'pc-1',
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('poll-check 1'));
  api.batch.mockResolvedValue({
    results: {
      messages: { status: 500, body: { error: 'strict scan failed' } },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('pc-0', { subject: 'poll-check 0', created_at: NOW - 10 })],
    has_more: true,
    next_before_created_at: NOW - 10,
    next_before_id: 'pc-0',
  });
  $('#msgRefreshBtn').click();
  await vi.waitFor(() => expect($('#msgFeedCount').textContent).toBe('Showing 1+ messages'));

  // 13. Server Unicode sender match ('İstanbul') stays visible once current feed loaded.
  page.unmount();
  at({ overview: undefined, repo: '', window: 'all', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue(answer([
    message('us-1', { from_agent_id: 'İstanbul', subject: 'Unicode sender', created_at: NOW - 10 }),
  ]));
  await page.refresh(at({ overview: undefined, repo: '', window: 'all', search: '' }));
  await tick();
  $('[data-thread-card="us-1"] [data-filter-sender="İstanbul"]').click();
  await tick();
  expect($('#msgFeed').textContent).toContain('Unicode sender');

  // 14. Failed continuation refresh preserves retained rows and surfaces error instead of collapsing to page 0.
  page.unmount();
  at({ overview: undefined, repo: '', window: '1h', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('cf-0', { subject: 'Cont head', created_at: NOW - 10 })],
          has_more: true,
          next_before_created_at: NOW - 10,
          next_before_id: 'cf-0',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('cf-1', { subject: 'Cont retained', created_at: NOW - 20 })],
    has_more: true,
    next_before_created_at: NOW - 20,
    next_before_id: 'cf-1',
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Cont retained'));
  api.get.mockRejectedValueOnce(new Error('continuation 503'));
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  expect($('#msgFeed').textContent).toContain('Cont retained');
  expect($('#msgFeed').textContent).toContain('continuation 503');

  // 15. Concurrent Load older finishing during poll continuation revalidation is never overwritten.
  let resolvePollCont!: (v: unknown) => void;
  api.get.mockReset();
  api.get.mockImplementationOnce(() => new Promise((res) => { resolvePollCont = res; }));
  const pollP = page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  api.get.mockResolvedValueOnce({
    messages: [message('cf-2', { subject: 'Deepest concurrent page', created_at: NOW - 30 })],
    has_more: false,
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Deepest concurrent page'));
  resolvePollCont({
    messages: [message('cf-1', { subject: 'Stale shallower poll', created_at: NOW - 20 })],
    has_more: true,
    next_before_created_at: NOW - 20,
    next_before_id: 'cf-1',
  });
  await pollP;
  await tick();
  expect($('#msgFeed').textContent).toContain('Deepest concurrent page');

  // 16. New arrival at top of feed revalidates through the retained boundary without dropping oldest loaded row.
  page.unmount();
  at({ overview: undefined, repo: '', window: '1h', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('nb-1', { subject: 'Oldest valid row 1', created_at: NOW - 100 })],
          has_more: true,
          next_before_created_at: NOW - 100,
          next_before_id: 'nb-1',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('nb-2', { subject: 'Oldest loaded row 2', created_at: NOW - 200 })],
    has_more: false,
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Oldest loaded row 2'));
  // Receive a brand-new message at the top: poll must exhaust past the new head to keep nb-2!
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('nb-0', { subject: 'Brand new arrival', created_at: NOW - 5 })],
          has_more: true,
          next_before_created_at: NOW - 5,
          next_before_id: 'nb-0',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  api.get.mockReset();
  api.get
    .mockResolvedValueOnce({
      messages: [message('nb-1', { subject: 'Oldest valid row 1', created_at: NOW - 100 })],
      has_more: true,
      next_before_created_at: NOW - 100,
      next_before_id: 'nb-1',
    })
    .mockResolvedValueOnce({
      messages: [message('nb-2', { subject: 'Oldest loaded row 2', created_at: NOW - 200 })],
      has_more: false,
    });
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  expect($('#msgFeed').textContent).toContain('Brand new arrival');
  expect($('#msgFeed').textContent).toContain('Oldest loaded row 2');

  // 17. Selecting a Unicode repo channel sends the original display name (not JS-lowercased key).
  page.unmount();
  at({ overview: undefined, repo: '', window: 'all', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue(answer([
    message('ur-1', { repo: 'team/İstanbul', subject: 'Unicode repo msg', created_at: NOW - 10 }),
  ]));
  await page.refresh(at({ overview: undefined, repo: '', window: 'all', search: '' }));
  await tick();
  api.batch.mockClear();
  $$('[data-channel]').find((b) => (b.textContent || '').includes('team/İstanbul'))!.click();
  await tick();
  const repoURL = new URL((api.batch.mock.calls.at(-1)![0] as Array<{ id: string; path: string }>).find((x) => x.id === 'messages')!.path, 'http://localhost');
  expect(repoURL.searchParams.get('repo')).toBe('team/İstanbul');

  // 18. Moving-cutoff refresh caps at oldest retained row (leaving strictly older rows for Load older).
  page.unmount();
  at({ overview: undefined, repo: '', window: '1h', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('cap-1', { subject: 'Kept boundary head', created_at: NOW - 100 })],
          has_more: true,
          next_before_created_at: NOW - 100,
          next_before_id: 'cap-1',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('cap-2', { subject: 'Kept boundary tail', created_at: NOW - 200 })],
    has_more: false,
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Kept boundary tail'));
  // Poll returns cap-2 plus an unrequested older row cap-3; cap-3 must stay behind Load older.
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('cap-0', { subject: 'Fresh cap arrival', created_at: NOW - 5 })],
          has_more: true,
          next_before_created_at: NOW - 5,
          next_before_id: 'cap-0',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [
      message('cap-2', { subject: 'Kept boundary tail', created_at: NOW - 200 }),
      message('cap-3', { subject: 'Unrequested older row', created_at: NOW - 300 }),
    ],
    has_more: false,
  });
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  expect($('#msgFeed').textContent).toContain('Fresh cap arrival');
  expect($('#msgFeed').textContent).toContain('Kept boundary tail');
  expect($('#msgFeed').textContent).not.toContain('Unrequested older row');
  expect($('#msgLoadMoreBtn')).not.toBeNull();

  // 19. Exhausting refresh page budget commits the freshly validated contiguous prefix with its
  // exact cursor so subsequent polls make forward progress instead of livelocking.
  page.unmount();
  at({ overview: undefined, repo: '', window: '1h', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('bgt-1', { subject: 'Retained budget row 1', created_at: NOW - 100 })],
          has_more: true,
          next_before_created_at: NOW - 100,
          next_before_id: 'bgt-1',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('bgt-2', { subject: 'Retained budget row 2', created_at: NOW - 200 })],
    has_more: false,
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Retained budget row 2'));
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('bgt-new', { subject: 'Too many new rows', created_at: NOW - 1 })],
          has_more: true,
          next_before_created_at: NOW - 1,
          next_before_id: 'bgt-new',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  api.get.mockReset();
  let seq = 2;
  api.get.mockImplementation(async () => ({
    messages: [message(`bgt-mid-${seq}`, { subject: `Mid ${seq}`, created_at: NOW - seq })],
    has_more: true,
    next_before_created_at: NOW - seq,
    next_before_id: `bgt-mid-${seq++}`,
  }));
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  expect($('#msgFeed').textContent).toContain('Too many new rows');
  expect($('#msgFeed').textContent).toContain('Mid 2');
  expect($('#msgLoadMoreBtn')).not.toBeNull();

  // 20. Pre-overview server-matched alias repo row is not hidden by local filterThreads.
  page.unmount();
  at({ overview: undefined, repo: 'org/canon-repo', window: 'all', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue(answer([
    message('srv-alias-1', { repo: 'legacy/old-alias', subject: 'Matched by server resolver', created_at: NOW - 10 }),
  ]));
  await page.refresh(at({ overview: undefined, repo: 'org/canon-repo', window: 'all', search: '' }));
  await tick();
  expect($('#msgFeed').textContent).toContain('Matched by server resolver');

  // 21. Idempotent ack on an older cached row uses authoritative server ack_count (no speculative +1).
  page.unmount();
  at({ overview: undefined, repo: '', window: 'all', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('ak-head', { subject: 'Ack head', created_at: NOW - 10 })],
          has_more: true,
          next_before_created_at: NOW - 10,
          next_before_id: 'ak-head',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ overview: undefined, repo: '', window: 'all', search: '' }));
  await tick();
  const olderAckRow = message('ak-old', {
    subject: 'Ack older row',
    to_agent_id: 'Worker-Alpha',
    created_at: NOW - 200,
    ack_count: 1,
    ack_by: { 'worker-alpha': NOW - 150 },
  });
  api.get.mockReset();
  api.get.mockResolvedValueOnce({ messages: [olderAckRow], has_more: false });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Ack older row'));
  api.get.mockReset();
  api.get.mockResolvedValue({ messages: [olderAckRow], has_more: false });
  $('[data-open-thread="ak-old"]').click();
  await vi.waitFor(() => {
    const btn = $$('#msgThread .msgb-act-btn').find((el) => el.textContent?.trim() === 'Ack');
    expect(btn).toBeTruthy();
  });
  api.post.mockReset();
  api.post.mockResolvedValueOnce({ acked: ['ak-old'] });
  api.get.mockClear();
  const ackBtn = $$('#msgThread .msgb-act-btn').find((el) => el.textContent?.trim() === 'Ack')!;
  ackBtn.click();
  await vi.waitFor(() => expect(api.post).toHaveBeenCalledWith('/api/messages/ack', expect.objectContaining({ message_id: 'ak-old' })));
  await vi.waitFor(() => expect(api.get.mock.calls.some((c) => String(c[0]).includes('thread_id=ak-old'))).toBe(true));
  await tick();
  expect($('[data-thread-card="ak-old"]').textContent).toContain('1 ack');
  expect($('[data-thread-card="ak-old"]').textContent).not.toContain('2 ack');

  // 22. If a fresh nonempty first page sorts entirely below the retained boundary, discard
  // the obsolete boundary and keep page 0 with its own cursor instead of rendering empty.
  page.unmount();
  at({ overview: undefined, repo: '', window: '1h', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('exp-1', { subject: 'Retained newer row', created_at: NOW - 10 })],
          has_more: true,
          next_before_created_at: NOW - 10,
          next_before_id: 'exp-1',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('exp-2', { subject: 'Retained older row', created_at: NOW - 50 })],
    has_more: false,
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Retained older row'));
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('exp-3', { subject: 'Fresh page below old boundary', created_at: NOW - 500 })],
          has_more: true,
          next_before_created_at: NOW - 500,
          next_before_id: 'exp-3',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ overview: undefined, repo: '', window: '1h', search: '' }));
  await tick();
  expect($('#msgFeed').textContent).toContain('Fresh page below old boundary');
  api.get.mockReset();
  api.get.mockResolvedValueOnce({
    messages: [message('exp-4', { subject: 'Next page after exp-3', created_at: NOW - 600 })],
    has_more: false,
  });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('#msgFeed').textContent).toContain('Next page after exp-3'));
  const expContURL = new URL(String(api.get.mock.calls[0][0]), 'http://localhost');
  expect(expContURL.searchParams.get('before_id')).toBe('exp-3');
  expect(expContURL.searchParams.get('before_created_at')).toBe(String(NOW - 500));

  // 23. All-time include_expired=true poll revalidates mutable ack_count changed by another agent.
  page.unmount();
  at({ overview: undefined, repo: '', window: 'all', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue({
    results: {
      messages: {
        status: 200,
        body: {
          messages: [message('mut-head', { subject: 'Mut head', created_at: NOW - 10 })],
          has_more: true,
          next_before_created_at: NOW - 10,
          next_before_id: 'mut-head',
        },
      },
      agents: { status: 200, body: { agents: [agent('worker-alpha')] } },
    },
  });
  await page.refresh(at({ overview: undefined, repo: '', window: 'all', search: '' }));
  await tick();
  if (!($('#msgIncludeExpired') as HTMLInputElement).checked) {
    $('#msgIncludeExpired').click();
    await tick();
  }
  const mutOld0 = message('mut-old', { subject: 'Mut older row', created_at: NOW - 200, ack_count: 0, ack_by: {} });
  api.get.mockReset();
  api.get.mockResolvedValueOnce({ messages: [mutOld0], has_more: false });
  $('#msgLoadMoreBtn').click();
  await vi.waitFor(() => expect($('[data-thread-card="mut-old"]')?.textContent).toContain('0 acks'));
  // Another agent acknowledges mut-old; next poll must refresh it to 1 ack even on all-time/include_expired.
  const mutOld1 = message('mut-old', { subject: 'Mut older row', created_at: NOW - 200, ack_count: 1, ack_by: { 'peer-agent': NOW - 5 } });
  api.get.mockReset();
  api.get.mockResolvedValueOnce({ messages: [mutOld1], has_more: false });
  await page.refresh(at({ overview: undefined, repo: '', window: 'all', search: '' }));
  await vi.waitFor(() => expect($('[data-thread-card="mut-old"]')?.textContent).toContain('1 ack'));

  // 24. Canonical repo 'team/İstanbul' with alias 'legacy/a' sends original server spelling in repo=.
  page.unmount();
  const ovIst = {
    repos_list: [
      { name: 'team/İstanbul', github_repo: 'team/İstanbul', aliases: ['legacy/a'], lookup_keys: ['team/İstanbul', 'legacy/a'] },
    ],
  };
  at({ overview: ovIst, repo: '', window: 'all', search: '' });
  page.mount(t.frame);
  api.batch.mockResolvedValue(answer([
    message('ist-1', { repo: 'legacy/a', subject: 'Alias for Istanbul', created_at: NOW - 10 }),
  ]));
  await page.refresh(at({ overview: ovIst, repo: '', window: 'all', search: '' }));
  await tick();
  api.batch.mockClear();
  const istBtn = $$('[data-channel]').find((b) => (b.textContent || '').includes('İstanbul'))!;
  expect(istBtn).toBeTruthy();
  istBtn.click();
  await tick();
  const istURL = new URL((api.batch.mock.calls.at(-1)![0] as Array<{ id: string; path: string }>).find((x) => x.id === 'messages')!.path, 'http://localhost');
  expect(istURL.searchParams.get('repo')).toBe('team/İstanbul');
});

test('gates empty state and summary while search query is debouncing', async () => {
  await show(answer([]), { search: '' });
  ui.setSearchSummary.mockClear();

  await setVal('msgQuickFilter', 'new-needle');
  expect($('#msgFeedCount')?.textContent).toBe('Searching…');
  expect($('.empty-state')).toBeNull();
  expect(ui.setSearchSummary).toHaveBeenCalledWith(0, null);
});

test('surfaces canonical_repo_mismatch 409 on reply and preserves draft', async () => {
  const root = message('mm-1', {
    from_agent_id: 'worker-alpha',
    to_agent_id: 'owner',
    repo: 'org/old',
    subject: 'Alias test',
    created_at: NOW - 20,
  });
  api.get.mockResolvedValue({ messages: [root], has_more: false });
  await show(answer([root]), { repo: 'org/old' });

  $('[data-open-thread="mm-1"]').click();
  await tick();
  await setVal('msgReplyBody', 'Keep my draft');
  api.post.mockRejectedValueOnce(Object.assign(new Error('HTTP 409'), {
    status: 409,
    body: {
      code: 'canonical_repo_mismatch',
      expected_canonical_repo: 'org/old',
      actual_canonical_repo: 'org/new',
    },
  }));
  $('#msgThreadReplyForm').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();

  expect($<HTMLTextAreaElement>('#msgReplyBody').value).toBe('Keep my draft');
  expect($('#msgThread').textContent).toContain('now resolves to "org/new"');
});
