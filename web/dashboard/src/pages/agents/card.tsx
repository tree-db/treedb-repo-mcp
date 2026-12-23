// The card of one active agent.
import { fmtLocalTime, fmtTokens, relTime } from '@app/components.js';
import { agentFacts, attention, runOf, statusAge } from '@app/views/agent-facts.js';
import { classifyAgent, cleanAgentTitle, clipLine, headlineForAgent, runLink, shortModel, shortWork, tracesLink, transportTitle } from '@app/views/agent-rules.js';
import { type ReactNode, useRef } from 'react';
import { type Place, useFrame } from '../../shared/page';
import { CopyButton, Facts } from '../../shared/parts';
import { type ChangeDraft, type Draft, newDraft, QuickPush } from './push';

export interface Agent { // see AgentView in internal/dashboard
  agent_id?: string;
  session_id?: string;
  repo?: string;
  branch?: string;
  model?: string;
  client?: string;
  host?: string;
  task_ref?: string;
  last_tool?: string;
  last_seen_at?: number;
  last_seen_iso?: string;
  current_work?: string;
  work_summary?: string;
  next_steps?: string[];
  latest_prompt_preview?: string;
  resume_command?: string;
  subagent_role?: string;
  unread_count?: number;
  urgent_unread_count?: number;
  token_total?: number;
  token_cache_read?: number;
  token_output_total?: number;
  token_cache_hit_pct?: number;
  active_lease_count?: number;
  stale_lease_count?: number;
  leased_resources?: string[];
  alias_ids?: string[];
  _depth?: number;
}
export interface RunsOfDay { index: Map<string, any> | null; data: any; error: string }
interface Fact { id: string; label: string; value?: string; title?: string; since?: number; note?: string; tone?: string; open?: Place; links?: { text: string; open: Place }[]; prs?: { text: string; state: string; title: string; url: string }[] }

const Badge = ({ tone, children }: { tone?: string; children: ReactNode }) => <span className={tone ? `badge badge-${tone}` : 'badge'}>{children}</span>;

// The name of each row, once.
export function namesOf<T>(items: T[], name: (item: T) => string) {
  const seen = new Map<string, number>();
  return items.map((item) => {
    const own = name(item);
    const n = (seen.get(own) || 0) + 1;
    seen.set(own, n);
    return n > 1 ? `${own}#${n}` : own;
  });
}

function FactRow({ fact }: { fact: Fact }) {
  const { ui } = useFrame();
  const link = (text: string, open: Place, label: string) => (
    <button type="button" className="link-btn" aria-label={label} onClick={() => ui.navigate('telemetry', { repo: '', search: '', window: '24h', ...open })}>{text}</button>
  );
  let value: ReactNode = fact.value;
  if (fact.prs) {
    value = fact.prs.map((pr) => (
      <span key={pr.title} className="agent-pr" title={pr.title}>
        {pr.url ? <a href={pr.url} target="_blank" rel="noopener noreferrer" aria-label={`Pull request ${pr.title}`}>{pr.text}</a> : pr.text}
        {` ${pr.state}`}
      </span>
    ));
  } else if (fact.open) value = link(fact.value!, fact.open, `${fact.value} errors, open them`);
  return (
    <div className="agent-fact" data-fact={fact.id}>
      <dt>{fact.label}</dt>
      <dd className={`agent-fact-value tabular${fact.tone ? ` tone-${fact.tone}` : ''}`} title={fact.title || (fact.since ? fmtLocalTime(fact.since) : undefined)}>{value}</dd>
      {fact.links && <dd className="agent-fact-note">{fact.links.map((l) => <span key={l.text} className="agent-pr">{link(l.text, l.open, `Errors ${l.text.replace('In', 'in')}, open them`)}</span>)}</dd>}
      {fact.note && <dd className="agent-fact-note" title={fact.note}>{clipLine(fact.note, 80)}</dd>}
    </div>
  );
}

// What the agent works on. Without a status text, its last prompt or result says the most.
function Work({ agent, headline }: { agent: Agent; headline: string }) {
  const work = String(agent.current_work || '').trim();
  const age = work && statusAge(agent);
  const note = age && <span className={`agent-work-age${age.old ? ' tone-warn' : ''}`}>{age.text}</span>;
  if (work && work !== headline) return <p className="agent-work">{work}{note && ' '}{note}</p>;
  if (work) return note ? <p className="agent-work">{note}</p> : null;
  const prompt = cleanAgentTitle(agent.latest_prompt_preview, 220);
  if (prompt) return <p className="agent-work"><span className="muted">Last prompt: </span>{prompt}</p>;
  const result = shortWork(agent.work_summary, 220);
  if (result) return <p className="agent-work"><span className="muted">Last result: </span>{result}</p>;
  return <p className="agent-work muted">This agent has not said what it is working on.</p>;
}

function Helpers({ agents, open, onToggle }: { agents: Agent[]; open: boolean; onToggle: () => void }) {
  if (!agents.length) return null;
  const nameOf = (a: Agent) => a.agent_id || a.session_id || 'subagent';
  const names = namesOf(agents, nameOf);
  return (
    <div className="subagent-section">
      <button type="button" className="subagent-toggle-btn" aria-expanded={open} onClick={onToggle}>{`↳ ${agents.length} active subagent${agents.length === 1 ? '' : 's'} ${open ? '▾' : '▸'}`}</button>
      {open && (
        <div className="subagent-list">
          {agents.map((a, i) => {
            const headline = headlineForAgent(a);
            const depth = Number(a._depth || 1);
            return (
              <div key={names[i]} className={depth > 1 ? 'subagent-row subagent-nested' : 'subagent-row'} data-depth={depth}>
                {depth > 1 && <span className="muted mono subagent-depth-marker" aria-hidden="true">{'↳'.repeat(Math.min(depth - 1, 3))}</span>}
                <span className={`sdot ${classifyAgent(a).tone}`} aria-hidden="true" />
                <code className="agent-id-code">{nameOf(a)}</code>
                {a.subagent_role && <Badge tone="info">{a.subagent_role}</Badge>}
                {headline && headline !== a.agent_id && <span className="subagent-work">{headline}</span>}
                {a.last_seen_at ? <span className="muted tabular subagent-time">{relTime(a.last_seen_at)}</span> : null}
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}

function Details({ agent }: { agent: Agent }) {
  const { state, ui } = useFrame();
  const leases = Number(agent.active_lease_count || 0);
  const expired = Number(agent.stale_lease_count || 0);
  const held = agent.leased_resources || [];
  const tokens = Number(agent.token_total || 0) > 0
    && `${fmtTokens(agent.token_total)} total · ${fmtTokens(agent.token_cache_read || 0)} cache read · ${fmtTokens(agent.token_output_total || 0)} out (${Number(agent.token_cache_hit_pct || 0).toFixed(1)}% hit)`;
  return (
    <div className="agent-details-panel">
      {agent.work_summary && <div><div className="details-sublabel">Last reported result</div><p className="agent-summary-prose">{agent.work_summary}</p></div>}
      <NextSteps title="Follow-ups" steps={agent.next_steps} />
      {agent.latest_prompt_preview && <div className="agent-prompt-preview"><div className="details-sublabel">Latest prompt</div><p className="muted">{agent.latest_prompt_preview}</p></div>}
      <Facts
        items={[
          { label: 'Session', value: agent.session_id, mono: true },
          { label: 'Client', value: agent.client },
          { label: 'Host', value: agent.host, mono: true },
          { label: 'Task', value: agent.task_ref, mono: true },
          { label: 'Last tool', value: agent.last_tool, mono: true },
          { label: 'Messages', value: transportTitle(agent) },
          { label: 'Tokens / Cache', value: tokens },
          { label: 'Leases', value: (leases > 0 || held.length > 0) && [held.join(', ') || `${leases}`, expired > 0 && `${expired} expired`].filter(Boolean).join(' · '), mono: true },
          { label: 'Other names', value: agent.alias_ids?.join(', '), mono: true },
        ]}
      />
      <div className="agent-actions">
        <button type="button" className="btn btn-ghost btn-sm" onClick={() => ui.navigate('runs', runLink(agent, state.window))}>Open run</button>
        {agent.resume_command && <CopyButton text={agent.resume_command} name="resume command">Copy resume command</CopyButton>}
        {agent.repo && agent.repo !== state.repo && <button type="button" className="btn btn-ghost btn-sm" onClick={() => ui.navigate('agents', { repo: agent.repo })}>Show only this repo</button>}
      </div>
    </div>
  );
}

export function NextSteps({ title, steps = [] }: { title: string; steps?: string[] | null }) {
  if (!steps?.length) return null;
  return <div className="agent-next-steps"><div className="details-sublabel">{title}</div><ul>{steps.map((s, i) => <li key={i}>{s}</li>)}</ul></div>;
}

interface Props {
  agent: Agent;
  helpers: Agent[];
  runs: RunsOfDay;
  open: boolean;
  onOpen: () => void;
  helpersOpen: boolean;
  onHelpers: () => void;
  draft?: Draft;
  onDraft: ChangeDraft;
}

export function Card({ agent, helpers, runs, open, onOpen, helpersOpen, onHelpers, draft, onDraft }: Props) {
  const { state, ui } = useFrame();
  const message = useRef<HTMLButtonElement>(null);
  const { label, tone } = classifyAgent(agent);
  const headline = headlineForAgent(agent);
  const run = runOf(agent, runs.index);
  const reasons: { id: string; text: string; tone: string }[] = attention(agent, run).filter((r) => r.id !== 'blocked');
  const unread = Number(agent.unread_count || 0);
  const facts = agentFacts(agent, run, runs.data, runs.index ? 'ready' : runs.error ? 'failed' : 'loading') as Fact[];
  return (
    <article className={`agent-card tone-${tone}`} data-agent-id={agent.agent_id || ''}>
      <div className="agent-card-top">
        <div className="agent-title-row">
          <h3 className="agent-headline">{headline}</h3>
          <Badge tone={tone === 'neutral' ? '' : tone}>{label}</Badge>
          {reasons.map((r) => <Badge key={r.id} tone={r.tone}>{r.text}</Badge>)}
          {agent.subagent_role && <Badge tone="info">{`Subagent: ${agent.subagent_role}`}</Badge>}
          {unread > 0 && !(Number(agent.urgent_unread_count || 0) > 0) && <Badge>{`${unread} unread`}</Badge>}
        </div>
        <div className="agent-actions">
          <button type="button" className="btn btn-ghost btn-sm" onClick={() => ui.navigate('telemetry', tracesLink(agent, run))}>Traces</button>
          <button
            ref={message}
            type="button"
            className="btn btn-ghost btn-sm btn-msg-toggle"
            aria-expanded={Boolean(draft)}
            onClick={() => onDraft((old) => (old ? undefined : newDraft(agent.repo || state.repo || '', agent.task_ref)))}
          >
            {draft ? 'Close message' : 'Message'}
          </button>
          <button type="button" className="btn btn-ghost btn-sm btn-details-toggle" aria-expanded={open} onClick={onOpen}>{open ? 'Details ▾' : 'Details ▸'}</button>
        </div>
      </div>
      <Work agent={agent} headline={headline} />
      <dl className="agent-facts">{facts.map((f) => <FactRow key={f.id} fact={f} />)}</dl>
      <div className="agent-about muted">
        {agent.agent_id && agent.agent_id !== headline && <span className="mono">{agent.agent_id}</span>}
        {agent.repo && <span>{agent.repo}</span>}
        {agent.branch && <span className="meta-branch" title={agent.branch}>{`⎇ ${agent.branch}`}</span>}
        {shortModel(agent.model) && <span>{shortModel(agent.model)}</span>}
      </div>
      <Helpers agents={helpers} open={helpersOpen} onToggle={onHelpers} />
      {draft && <QuickPush to={agent.agent_id!} repo={agent.repo || state.repo || ''} draft={draft} onDraft={onDraft} onClose={() => { onDraft(() => undefined); message.current!.focus(); }} />}
      {open && <Details agent={agent} />}
    </article>
  );
}
