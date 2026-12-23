// The two parts below the cards: agents that are not active, and how to connect one.
import { relTime } from '@app/components.js';
import { buildInactiveAgentsURL, headlineForAgent, matchesAgentSearch, runLink, tracesLink } from '@app/views/agent-rules.js';
import { type ReactNode, useEffect, useState } from 'react';
import { useFrame } from '../../shared/page';
import { CopyButton, EmptyState, ErrorState, Skeleton } from '../../shared/parts';
import { type Agent, namesOf } from './card';

function Drawer({ name, title, open, onToggle, children }: { name: string; title: string; open: boolean; onToggle: () => void; children: ReactNode }) {
  return (
    <section className="agents-drawer">
      <button type="button" className={`drawer-toggle ${name}-drawer-toggle`} aria-expanded={open} onClick={onToggle}>{`${open ? '▾' : '▸'} ${title}`}</button>
      {open && <div className={`drawer-body ${name}-drawer-body`}>{children}</div>}
    </section>
  );
}

export function Inactive({ refreshed }: { refreshed: unknown }) {
  const { api, state, ui } = useFrame();
  const path: string = buildInactiveAgentsURL(state.window || '24h', state.repo || '');
  const [open, setOpen] = useState(false);
  const [got, setGot] = useState<{ path: string; agents: Agent[] } | null>(null);
  const [failed, setFailed] = useState<{ path: string; text: string } | null>(null);
  const [tries, setTries] = useState(0);
  const error = failed?.path === path ? failed.text : '';

  // Only for somebody who looks at it, and once for each project and time window.
  useEffect(() => {
    if (!open || got?.path === path) return;
    const reading = new AbortController();
    api.get(path, { signal: reading.signal }).then((data) => {
      if (reading.signal.aborted) return;
      setGot({ path, agents: data?.agents || [] });
      setFailed(null);
    }).catch((err: Error) => {
      if (!reading.signal.aborted) setFailed({ path, text: err?.message || 'Failed to load inactive agents' });
    });
    return () => reading.abort();
  }, [open, path, tries]);

  useEffect(() => { if (error) setTries((n) => n + 1); }, [refreshed]); // after a failure, each refresh tries again

  const retry = () => { setFailed(null); setTries(tries + 1); };
  const all = got?.path === path ? got.agents : null;
  const agents = (all || []).filter((a) => matchesAgentSearch(a, state.search));
  const names = namesOf(agents, (a) => `${a.agent_id}|${a.session_id}`);
  let body;
  if (!all) body = error ? <ErrorState message={error} retry={retry} /> : <Skeleton rows={3} />;
  else if (agents.length === 0) body = <EmptyState title="No inactive agents in this window">Try widening the time window or clearing search.</EmptyState>;
  else {
    body = (
      <div className="inactive-list">
        {agents.map((a, i) => (
          <div key={names[i]} className="inactive-row">
            <div className="inactive-main">
              <strong>{headlineForAgent(a)}</strong>
              <code className="agent-id-code">{a.agent_id}</code>
              {a.repo && <span className="muted">{a.repo}</span>}
              {a.branch && <span className="muted mono">{`⎇ ${a.branch}`}</span>}
              {a.host && <span className="muted mono">{`@${a.host}`}</span>}
            </div>
            <div className="inactive-actions">
              <span className="muted tabular">{relTime(a.last_seen_at || a.last_seen_iso)}</span>
              <button type="button" className="btn btn-ghost btn-sm" onClick={() => ui.navigate('telemetry', tracesLink(a))}>Traces</button>
              <button type="button" className="btn btn-ghost btn-sm" onClick={() => ui.navigate('runs', runLink(a, state.window))}>Run</button>
              {a.resume_command && <CopyButton text={a.resume_command} name="resume command">Copy resume</CopyButton>}
            </div>
          </div>
        ))}
      </div>
    );
  }
  return <Drawer name="inactive" title={`Inactive / Recent${all ? ` (${all.length})` : ''}`} open={open} onToggle={() => setOpen(!open)}>{body}</Drawer>;
}

function Snippet({ label, code }: { label: string; code: string }) {
  return (
    <div className="snippet-block">
      <div className="snippet-head"><span className="snippet-label">{label}</span><CopyButton text={code} name={label}>Copy</CopyButton></div>
      <pre className="snippet-pre mono"><code>{code}</code></pre>
    </div>
  );
}

const WATCH = `python3 ~/.codex/skills/treedb-agent-memory/scripts/watch_messages.py \\
  --agent-id my-agent \\
  --session-id "$SESSION_ID" \\
  --once --no-replay`;

export function Connect() {
  const { state } = useFrame();
  const [open, setOpen] = useState(false);
  const stream = `curl -N "${location.origin}/api/messages/stream?agent_id=my-agent&repo=${encodeURIComponent(state.repo || 'tree-db/treedb-repo-mcp')}&transport=sse"`;
  return (
    <Drawer name="connect" title="Connect an agent" open={open} onToggle={() => setOpen(!open)}>
      <p className="muted">Attach any local or remote agent to receive live push messages with zero polling overhead.</p>
      <Snippet label="watch_messages.py (zero-token wakeups)" code={WATCH} />
      <Snippet label="SSE /api/messages/stream" code={stream} />
    </Drawer>
  );
}
