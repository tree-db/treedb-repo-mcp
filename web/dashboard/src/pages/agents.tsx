// Agents: what each one works on now, and what the finished turns reported.
import './agents.css';
import { outcomes } from '../../../../internal/dashboard/outcomes.mjs';
import { buildAgentTree, buildCheckpointsURL, buildLiveAgentsURL } from '../rules/agent-rules';
import { Activity, type ReactNode, useState } from 'react';
import { definePage, type Frame, type Loading, type PageProps, useFrame } from '../shared/page';
import { type Checkpoint, Checkpoints } from './agents/checkpoints';
import type { Agent } from './agents/card';
import { Fleet } from './agents/fleet';

const MAX_TURNS = 100;

// One of the two tabs. data is null when it could not be read; the error is of the newest refresh.
export interface Part<T> { path: string; data: T | null; error: string }
export interface Done { items: Checkpoint[]; cut: boolean }
interface Tabs { live?: Part<Agent[]>; checkpoints?: Part<Done> }

const tabOf = ({ state }: Frame) => (state.subview === 'checkpoints' ? 'checkpoints' : 'live');
const PATH = {
  live: ({ repo }: Frame['state']): string => buildLiveAgentsURL(repo),
  checkpoints: ({ repo, window }: Frame['state']): string => buildCheckpointsURL(window || '24h', repo),
};
const pathOf = (frame: Frame) => PATH[tabOf(frame)](frame.state);

const READ = {
  live: (body: any): Agent[] => body?.agents || [],
  checkpoints: (body: any): Done => {
    const turns = body?.turns || [];
    return { items: outcomes(turns.slice(0, MAX_TURNS)), cut: turns.length > MAX_TURNS };
  },
};

async function load(frame: Frame, { signal, shown }: Loading<Tabs>): Promise<Tabs> {
  const tab = tabOf(frame);
  const path = pathOf(frame);
  const before = shown?.data[tab];
  let part: Part<unknown>;
  try {
    part = { path, data: READ[tab](await frame.api.get(path, { signal })), error: '' };
  } catch (err) {
    const data = before?.path === path ? before.data : null;
    part = { path, data, error: (err as Error)?.message || `Failed to load ${tab === 'live' ? 'active agents' : 'completed checkpoints'}` };
  }
  return { ...shown?.data, [tab]: part };
}

function AgentsPage({ loaded }: PageProps<Tabs>) {
  const frame = useFrame();
  const { state, ui } = frame;
  const tab = tabOf(frame);
  const [opened] = useState(() => new Set<string>());
  opened.add(tab);
  // Somebody could write to an agent, so nothing of another project or time stays on the page.
  const { live, checkpoints } = loaded?.data || {};
  const shown = live?.path === PATH.live(state) ? live : undefined;
  const done = checkpoints?.path === PATH.checkpoints(state) ? checkpoints : undefined;
  const { asked_repo: repo = '', agents } = state.overview || {};
  const count = shown?.data ? buildAgentTree(shown.data).length : repo === state.repo ? Number(agents?.active_total_count ?? agents?.active_count ?? 0) : 0;

  const button = (id: string, text: string) => (
    <button type="button" role="tab" className="subtab-btn agents-mode-btn" aria-selected={tab === id} onClick={() => { if (tab !== id) ui.setSubview(id); }}>{text}</button>
  );
  // The other tab keeps its open cards and drafts.
  const pane = (id: string, node: ReactNode) => opened.has(id) && <Activity mode={tab === id ? 'visible' : 'hidden'}>{node}</Activity>;
  return (
    <section className="agents-view" data-view="agents">
      <div className="agents-mode-header">
        <div className="subtab-bar agents-mode-tabs" role="tablist" aria-label="Agents mode">
          {button('live', shown?.data || count > 0 ? `Live Fleet (${count})` : 'Live Fleet')}
          {button('checkpoints', 'Completed Checkpoints')}
        </div>
        <p className="agents-mode-subtitle muted">
          {tab === 'checkpoints'
            ? 'Completed agent turns grouped by project, subsystem, and reported measurements.'
            : 'What each active agent is working on, for how long, and what needs your attention.'}
        </p>
      </div>
      {pane('live', <Fleet part={shown} />)}
      {pane('checkpoints', <Checkpoints part={done} />)}
    </section>
  );
}

export default definePage<Tabs>({
  id: 'agents',
  title: 'Agents',
  searchPlaceholder: 'Filter agents by name, lane, repo, branch, host, model, or summary…',
  Page: AgentsPage,
  keyOf: pathOf,
  load,
  searches: () => false,
});
