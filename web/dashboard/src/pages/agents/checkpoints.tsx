// What finished turns reported, by project.
import { fmtLocalTime, relTime } from '@app/components.js';
import { filterCheckpoints, SAFE_REPO_SLUG } from '@app/views/agent-rules.js';
import { type ReactNode, useLayoutEffect, useState } from 'react';
import { useFrame } from '../../shared/page';
import { EmptyState, ErrorBar, ErrorState, Facts, namesOf, RefLink, Skeleton } from '../../shared/parts';
import type { Done, Part } from '../agents';
import { NextSteps } from './card';
import { toggled } from './fleet';

interface Turn { id?: string; agent_id?: string; branch?: string; head_sha?: string; task_ref?: string; created_at?: number; created_at_iso?: string; next_steps?: string[]; files_touched?: string[] }
export interface Checkpoint { // see outcomes.mjs
  project: string;
  turn: Turn;
  title: string;
  subsystem: string;
  component: string;
  issue?: string;
  report: string;
  qualification?: string;
  measurements?: string[];
  structuredMeasurements?: { raw?: string; context?: string; before: string; after: string; unit?: string }[];
}

function Row({ item, open, onOpen }: { item: Checkpoint; open: boolean; onOpen: () => void }) {
  const t = item.turn;
  const at = t.created_at || t.created_at_iso;
  const issue = item.issue && <RefLink repo={item.project} text={item.issue} />;
  const commit = t.head_sha && <RefLink repo={item.project} text={t.head_sha} />;
  const pills: ReactNode[] = item.structuredMeasurements?.length
    ? item.structuredMeasurements.map((m, i) => (
      <span key={i} className="measurement-pill" title={m.raw || ''}>
        {m.context && <span className="measurement-ctx">{m.context}</span>}
        <span className="measurement-delta mono tabular">{`${m.before} → ${m.after}${m.unit ? ` ${m.unit}` : ''}`}</span>
      </span>
    ))
    : (item.measurements || []).map((m, i) => <span key={i} className="measurement-pill">{m}</span>);
  return (
    <article className="checkpoint-card">
      <div className="checkpoint-top">
        <div className="checkpoint-head-main">
          <h4 className="checkpoint-title">{item.title}</h4>
          <div className="checkpoint-meta">
            <span className="checkpoint-subsys">{`${item.subsystem} · ${item.component}`}</span>
            {t.agent_id && <code className="agent-id-code">{t.agent_id}</code>}
            {issue}
            {commit}
            {at ? <span className="muted tabular" title={fmtLocalTime(at)}>{relTime(at)}</span> : null}
          </div>
        </div>
        <button type="button" className="btn btn-ghost btn-sm" aria-expanded={open} onClick={onOpen}>{open ? 'Details ▾' : 'Details ▸'}</button>
      </div>
      {pills.length > 0 && <div className="measurement-strip">{pills}</div>}
      {open && (
        <div className="checkpoint-details">
          <p className="checkpoint-prose">{item.report}</p>
          {item.qualification && <p className="checkpoint-qual muted">{`Note: ${item.qualification}`}</p>}
          <NextSteps title="Next steps" steps={t.next_steps} />
          <Facts
            items={[
              { label: 'Agent', value: t.agent_id, mono: true },
              { label: 'Subsystem', value: item.subsystem },
              { label: 'Component', value: item.component },
              { label: 'Branch', value: t.branch, mono: true },
              { label: 'Commit', value: commit },
              { label: 'Task', value: issue || t.task_ref, mono: !issue },
              { label: 'Files touched', value: t.files_touched?.join(', '), mono: true },
            ]}
          />
        </div>
      )}
    </article>
  );
}

const count = (n: number) => `${n} checkpoint${n === 1 ? '' : 's'}`;

export function Checkpoints({ part }: { part?: Part<Done> }) {
  const { state, ui } = useFrame();
  const [measured, setMeasured] = useState(false);
  const [chosen, setSubsystem] = useState('all');
  const [details, setDetails] = useState(() => new Set<string>()); // here, so that a filter that hides a row does not close it
  const { items, cut } = part?.data || { items: [], cut: false };
  const subsystems = new Map<string, number>();
  for (const item of items) subsystems.set(item.subsystem, (subsystems.get(item.subsystem) || 0) + 1);
  const subsystem = subsystems.has(chosen) ? chosen : 'all';
  if (part?.data && chosen !== subsystem) setSubsystem(subsystem); // it does not come back on its own
  const found: Checkpoint[] = filterCheckpoints(items, { withMeasurements: measured, subsystem, search: state.search });
  useLayoutEffect(() => { if (part?.data) ui.setSearchSummary(found.length, items.length, 'checkpoints'); });

  if (!part) return <div className="checkpoints-pane"><Skeleton rows={4} /></div>;
  if (!part.data) return <div className="checkpoints-pane"><ErrorState message={part.error} retry={ui.refresh} /></div>;

  const names = namesOf(items, (item) => `${item.turn.id || item.turn.created_at}|${item.title}`);
  const nameOf = new Map(items.map((item, i) => [item, names[i]]));
  const pill = (name: string, n: number, on: boolean, set: () => void, more = '') => <button key={name} type="button" className={`filter-pill${more}`} aria-pressed={on} onClick={set}>{`${name} (${n})`}</button>;
  const projects = new Map<string, Checkpoint[]>();
  for (const item of found) projects.set(item.project, [...(projects.get(item.project) || []), item]);
  return (
    <div className="checkpoints-pane">
      {part.error && <ErrorBar retry={ui.refresh}>{`Background refresh failed: ${part.error}`}</ErrorBar>}
      <div className="checkpoints-controls">
        <div className="measurements-toggle-group">
          {pill('With measurements', items.filter((item) => item.measurements?.length).length, measured, () => setMeasured(!measured), ' measurements-toggle-btn')}
        </div>
        <div className="filter-strip subsystem-filter-group" role="group" aria-label="Subsystem filter">
          {pill('All subsystems', items.length, subsystem === 'all', () => setSubsystem('all'))}
          {cut && <span className="badge badge-info" title="Capped at the latest 100 completed turns">Latest 100 turns</span>}
          {[...subsystems].sort((a, b) => b[1] - a[1]).map(([name, n]) => pill(name, n, subsystem === name, () => setSubsystem(name)))}
        </div>
      </div>
      {found.length === 0 ? (
        <EmptyState
          title={items.length === 0 ? 'No completed checkpoints in this window' : 'No checkpoints match the active filters'}
          action={(measured || subsystem !== 'all') && <button type="button" className="btn btn-ghost btn-sm" onClick={() => { setMeasured(false); setSubsystem('all'); }}>Reset filters</button>}
        >
          {items.length === 0 ? 'Try widening the time window or switching to All.' : 'Clear measurements/subsystem filters or search.'}
        </EmptyState>
      ) : (
        <div className="checkpoint-groups">
          {[...projects].map(([project, list]) => {
            const title = <><span className="checkpoint-project-name">{project}</span><span className="muted tabular">{count(list.length)}</span></>;
            return (
              <section key={project} className="checkpoint-group">
                {SAFE_REPO_SLUG.test(project)
                  ? <button type="button" className="checkpoint-project-btn" onClick={() => ui.navigate('agents', { subview: 'checkpoints', repo: project })}>{title}</button>
                  : <div className="checkpoint-project-heading">{title}</div>}
                <div className="checkpoint-list">{list.map((item) => {
                    const name = nameOf.get(item)!;
                    return <Row key={name} item={item} open={details.has(name)} onOpen={() => setDetails(toggled(details, name))} />;
                  })}</div>
              </section>
            );
          })}
        </div>
      )}
    </div>
  );
}
