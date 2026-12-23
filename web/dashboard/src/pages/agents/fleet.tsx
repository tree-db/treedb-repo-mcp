// The active agents, as cards, with a form that writes to all of them.
import { attention, fetchRuns, indexRuns, runOf } from '@app/views/agent-facts.js';
import { buildAgentTree, classifyAgent, hasFollowUps, headlineForAgent, matchesAgentSearch, RUNS_EVERY_MS } from '@app/views/agent-rules.js';
import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { useFrame } from '../../shared/page';
import { EmptyState, ErrorBar, ErrorState, Skeleton } from '../../shared/parts';
import type { Part } from '../agents';
import { type Agent, Card, type RunsOfDay } from './card';
import { newDraft, QuickPush, useDrafts } from './push';
import { Connect, Inactive } from './drawers';

interface Node { agent: Agent; children: Agent[] }
const keyOf = (agent: Agent): string => agent.agent_id || agent.session_id || headlineForAgent(agent);

// The runs of the last day: what the cards say about time, errors, cost and pull requests. Reads a
// day of traces, so it comes after the cards and not on every refresh. The next refresh does not
// cancel it, or a slow answer would never arrive.
function useRuns(part?: Part<Agent[]>): RunsOfDay {
  const { api } = useFrame();
  const [runs, setRuns] = useState<RunsOfDay>({ index: null, data: null, error: '' });
  const at = useRef(0);
  const reading = useRef<AbortController | null>(null);
  useEffect(() => {
    if (!part?.data?.length || reading.current || Date.now() - at.current < RUNS_EVERY_MS) return;
    const mine = reading.current = new AbortController();
    fetchRuns(api, mine.signal).then((data: unknown) => {
      if (mine.signal.aborted) return;
      at.current = Date.now();
      setRuns({ index: indexRuns(data), data, error: '' });
    }).catch((err: Error) => {
      if (!mine.signal.aborted) setRuns((old) => ({ ...old, error: err?.message || 'Failed to load runs' }));
    }).finally(() => { if (reading.current === mine) reading.current = null; });
  }, [part]);
  useEffect(() => () => { reading.current?.abort(); reading.current = null; }, []);
  return runs;
}

export function FirstSteps() {
  return (
    <div className="card onboarding-checklist" role="region" aria-label="Getting started with TreeDB">
      <h3 className="card-title">Getting started with TreeDB</h3>
      <ol className="onboarding-steps">
        <li>Index a repository: <code>{'treedb-repo-mcp repo add "$(pwd)" && treedb-repo-mcp sync --config ~/.config/treedb-mcp/repos.toml'}</code></li>
        <li>Connect your editor: <code>treedb-repo-mcp setup</code></li>
        <li>Verify health or share a redacted bug report: <code>treedb-repo-mcp doctor</code> / <code>treedb-repo-mcp bug-report</code></li>
      </ol>
      <p className="muted">
        Walkthrough: <a href="https://treedb.ai" target="_blank" rel="noopener noreferrer">treedb.ai</a>
        {' · Engine: '}<a href="https://treedb.dev" target="_blank" rel="noopener noreferrer">treedb.dev</a>
      </p>
    </div>
  );
}

// Nothing was ever recorded on this server.
function isNew(overview: any) {
  if (typeof overview?.repo_count !== 'number' || overview.repo_count > 1) return false;
  const { agents = {}, activity = {} } = overview;
  return ![agents?.active_total_count, agents?.inactive_count, activity?.turns_window, activity?.sessions_count, activity?.queries_window].some((n) => Number(n || 0) > 0);
}

export const toggled = (set: Set<string>, key: string) => {
  const next = new Set(set);
  if (!next.delete(key)) next.add(key);
  return next;
};

export function Fleet({ part }: { part?: Part<Agent[]> }) {
  const { state, ui } = useFrame();
  const runs = useRuns(part);
  const [filter, setFilter] = useState('all');
  const [details, setDetails] = useState(() => new Set<string>());
  const [helpers, setHelpers] = useState(() => new Set<string>());
  // Kept here, so that a search or a filter that hides a card does not lose what was written in it.
  const [drafts, onDraft] = useDrafts();
  // To all agents of a project. The form is open for one of them.
  const [broadcasts, onBroadcast] = useDrafts();
  const [writing, setWriting] = useState<string | null>(null);
  const broadcast = writing === state.repo && broadcasts.get(state.repo);
  const toAll = useRef<HTMLButtonElement>(null);

  const draftOf = (key: string) => `${state.repo} ${key}`; // the same agent can be in another project too

  const reasons = (node: Node) => attention(node.agent, runOf(node.agent, runs.index)).length > 0;
  const is: Record<string, (node: Node) => boolean> = {
    all: () => true,
    attention: reasons,
    followups: (node) => hasFollowUps(node.agent),
  };
  const matches = (id: string) => is[id] || ((node: Node) => classifyAgent(node.agent).bucket === id);
  const tree: Node[] = buildAgentTree(part?.data || []);
  // The sort keeps the order of equal ones.
  tree.sort((a, b) => Number(reasons(b)) - Number(reasons(a)));
  // A card does not go away under somebody who writes in it, unless they choose another filter or search.
  const choice = [state.repo, filter, state.search].join('\n');
  const shown = useRef({ choice, keys: new Set<string>() });
  const stays = (key: string) => shown.current.choice === choice && shown.current.keys.has(key) && drafts.has(draftOf(key));
  const visible = tree.filter((node) => stays(keyOf(node.agent)) || (matches(filter)(node) && [node.agent, ...node.children].some((a) => matchesAgentSearch(a, state.search))));
  useLayoutEffect(() => {
    shown.current = { choice, keys: new Set(visible.map((node) => keyOf(node.agent))) };
    ui.setSearchSummary(visible.length, tree.length, 'agents');
  });

  const pills = [['all', 'All active'], ['attention', 'Needs attention'], ['working', 'Working'], ['blocked', 'Blocked'], ['waiting', 'Waiting'], ['followups', 'Has follow-ups'], ['idle', 'Idle / connected']]
    .map(([id, label]) => ({ id, label, count: tree.filter(matches(id)).length }))
    .filter((f) => f.count > 0 || ['all', 'attention', filter].includes(f.id));

  const write = () => {
    if (!broadcast) onBroadcast(state.repo)((old) => old || newDraft(state.repo));
    setWriting(broadcast ? null : state.repo);
  };

  let content;
  if (!part) content = <Skeleton rows={3} />;
  else if (!part.data) content = <ErrorState message={part.error} retry={ui.refresh} />;
  else {
    content = (
      <div className="agents-list-wrap">
        {part.error && <ErrorBar retry={ui.refresh}>{`Refresh failed: ${part.error}`}</ErrorBar>}
        {visible.length > 0 ? (
          <>
            {runs.error && (
              <p className="agents-note" role="status">
                {runs.index ? 'Times, errors, costs and pull requests are from the last successful refresh.' : 'Times, errors, costs and pull requests could not be read.'}
              </p>
            )}
            <div className="agents-card-list">
              {visible.map(({ agent, children }) => {
                const key = keyOf(agent);
                return (
                  <Card
                    key={key}
                    agent={agent}
                    helpers={children}
                    runs={runs}
                    open={details.has(key)}
                    onOpen={() => setDetails(toggled(details, key))}
                    helpersOpen={helpers.has(key)}
                    onHelpers={() => setHelpers(toggled(helpers, key))}
                    draft={drafts.get(draftOf(key))}
                    onDraft={onDraft(draftOf(key))}
                  />
                );
              })}
            </div>
          </>
        ) : (
          <>
            {tree.length === 0 && isNew(state.overview) && <FirstSteps />}
            <EmptyState
              title={tree.length === 0 ? 'No active agents right now' : 'No agents match the current filter'}
              action={filter !== 'all' && <button type="button" className="btn btn-ghost btn-sm" onClick={() => setFilter('all')}>Show all active</button>}
            >
              {tree.length === 0 ? 'Expand Inactive / Recent or Connect an agent below.' : 'Clear search or switch status filter to see all active agents.'}
            </EmptyState>
          </>
        )}
      </div>
    );
  }

  return (
    <div className="live-fleet-pane">
      <div className="agents-toolbar">
        <div className="filter-strip agents-status-filters" role="group" aria-label="Agent status filter">
          {pills.map((f) => <button key={f.id} type="button" className="filter-pill" aria-pressed={filter === f.id} onClick={() => setFilter(f.id)}>{`${f.label} (${f.count})`}</button>)}
        </div>
        <button ref={toAll} type="button" className="btn btn-primary btn-sm broadcast-btn" aria-expanded={Boolean(broadcast)} onClick={write}>
          {broadcast ? 'Close Broadcast' : '+ Broadcast (*)'}
        </button>
      </div>
      {broadcast && <QuickPush key={state.repo} to="*" repo={state.repo} draft={broadcast} onDraft={onBroadcast(state.repo)} onClose={() => { setWriting(null); toAll.current!.focus(); }} />}
      {content}
      <div className="agents-drawers">
        <Inactive refreshed={part} />
        <Connect />
      </div>
    </div>
  );
}
