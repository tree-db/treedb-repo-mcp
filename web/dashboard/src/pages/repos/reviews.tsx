// Reviews of pull requests that this server makes on its own.
import { fmtDur, fmtTokens, relTime } from '@app/components.js';
import { ADMIN_DISABLED_TIP, filterReviews, formatApiErr, pullRequest, reviewStatusTone, SAFE_TRACE_ID } from '@app/views/repos-rules.js';
import { type ReactNode, useLayoutEffect, useRef, useState } from 'react';
import { useActs } from '../../shared/act';
import { useFrame } from '../../shared/page';
import { Body, type Part } from '../../shared/tabs';
import { EmptyState, Link, namesOf, TableArea, TextFilter } from '../../shared/parts';
import { Feedback, type Said, SlideForm } from './forms';

interface Review {
  id: string;
  repo: string;
  pr_number: number;
  pr_title?: string;
  head_sha?: string;
  trace_id?: string;
  mode?: string;
  status?: string;
  error?: string;
  findings_count?: number;
  inline_count?: number;
  removed_count?: number;
  runner?: string;
  provider?: string;
  model?: string;
  effort?: string;
  turns?: number;
  tool_calls?: number;
  followup_rounds?: number;
  input_tokens?: number;
  output_tokens?: number;
  cache_read_tokens?: number;
  reasoning_tokens?: number;
  duration_ms?: number;
  updated_at?: number;
  updated_at_iso?: string;
}
interface Rollup {
  runner?: string;
  provider?: string;
  model?: string;
  effort?: string;
  total?: number;
  succeeded?: number;
  failed?: number;
  success_rate?: number;
  unique_prs?: number;
  findings_per_pr?: number;
  total_findings?: number;
  total_removed?: number;
  total_turns?: number;
  total_tool_calls?: number;
  total_followup_rounds?: number;
  total_input_tokens?: number;
  total_output_tokens?: number;
  total_cache_read_tokens?: number;
  total_reasoning_tokens?: number;
  avg_duration_ms?: number;
}
export interface Reviews {
  enabled?: boolean;
  running_manager?: boolean;
  mode?: string;
  runner?: string;
  runner_model?: string;
  skip_existing_before?: string;
  allowlist?: string[];
  denylist?: string[];
  counts?: Record<string, number>;
  rollups?: { by_runner_model?: Rollup[] };
  items?: Review[];
}
export interface ReviewFilter { repo: string; status: string }

const STATUSES = ['running', 'completed', 'shadow', 'dry_run', 'skipped', 'failed'];
const COUNTERS = [['Total', 'total', 'neutral'], ['Running', 'running', 'info'], ['Completed', 'completed', 'ok'], ['Shadow', 'shadow', 'warn'], ['Dry Run', 'dry_run', 'warn'], ['Skipped', 'skipped', 'neutral'], ['Failed', 'failed', 'danger'], ['Findings', 'total_findings', 'neutral']];

// Of these numbers, those above zero.
const counted = (...items: [number | undefined, (text: string) => string, ((n: number) => string)?][]) => items.flatMap(([n, say, format = String]) => ((n || 0) > 0 ? [say(format(n!))] : [])).join(' · ');
const work = (turns?: number, tools?: number, followups?: number) => counted([turns, (n) => `${n}t`], [tools, (n) => `${n} tools`], [followups, (n) => `${n} fu`]);
const extraTokens = (cached?: number, reasoning?: number) => counted([cached, (n) => `cache ${n}`, fmtTokens], [reasoning, (n) => `rsn ${n}`, fmtTokens]);
const Sub = ({ children, more = '' }: { children: ReactNode; more?: string }) => (children ? <div className={`muted repos-subline ${more}`.trim()}>{children}</div> : null);

function Setup({ data }: { data: Reviews }) {
  return (
    <>
      {!data.enabled && (
        <div className="repos-hint-banner">
          <strong>Auto Reviews disabled.</strong> Enable automated PR reviews by setting <code className="mono">[auto_review] enabled = true</code> in <code className="mono">repos.toml</code>.
        </div>
      )}
      <div className="repos-config-strip">
        <span className={data.enabled ? 'badge badge-ok' : 'badge'}>{data.enabled ? 'Enabled' : 'Disabled'}</span>
        <span className={data.running_manager ? 'badge badge-info' : 'badge'}>{data.running_manager ? 'Manager active' : 'Manager idle'}</span>
        {data.mode && <span className="badge">{`mode: ${data.mode}`}</span>}
        {data.runner && <span className="badge">{`runner: ${data.runner}${data.runner_model ? ` / ${data.runner_model}` : ''}`}</span>}
        {data.skip_existing_before && <span className="badge">{`skip_before: ${data.skip_existing_before}`}</span>}
        {[...new Set(data.allowlist)].map((name) => <span key={`+${name}`} className="badge badge-ok">{`allow: ${name}`}</span>)}
        {[...new Set(data.denylist)].map((name) => <span key={`-${name}`} className="badge badge-danger">{`deny: ${name}`}</span>)}
      </div>
      <div className="repos-counters-bar">
        {COUNTERS.map(([label, name, tone]) => (
          <div key={name} className={`repos-counter tone-${tone}`}><span className="repos-counter-label">{label}</span><strong className="repos-counter-val tabular">{data.counts?.[name] ?? 0}</strong></div>
        ))}
      </div>
    </>
  );
}

function Rollups({ rollups }: { rollups: Rollup[] }) {
  if (rollups.length === 0) return null;
  const labels = rollups.map((g) => [g.runner || '—', g.provider, g.model, g.effort].filter(Boolean).join(' / '));
  const names = namesOf(labels, String);
  return (
    <TableArea label="Review totals" className="repos-rollups-wrap" id="autoReviewRollups">
      <table className="data-table reviews-rollups-table">
        <thead><tr><th scope="col">Runner / Provider / Model</th><th scope="col" className="num">Runs</th><th scope="col" className="num">Success</th><th scope="col" className="num">Findings / PR</th><th scope="col" className="num">Tokens</th><th scope="col" className="num">Avg Duration</th></tr></thead>
        <tbody>
          {rollups.map((g, i) => {
            const ended = (g.succeeded || 0) + (g.failed || 0);
            const tokens = (g.total_input_tokens || 0) + (g.total_output_tokens || 0);
            return (
              <tr key={names[i]}>
                <td className="mono">{labels[i]}</td>
                <td className="num tabular"><div>{g.total || 0}</div><Sub>{work(g.total_turns, g.total_tool_calls, g.total_followup_rounds)}</Sub></td>
                <td className="num tabular"><div>{ended > 0 ? `${Math.round((g.success_rate || 0) * 100)}%` : '—'}</div><Sub>{ended > 0 && `${g.succeeded || 0}/${ended}`}</Sub></td>
                <td className="num tabular"><div>{(g.unique_prs || 0) > 0 ? (g.findings_per_pr || 0).toFixed(2) : '—'}</div><Sub>{`${g.total_findings || 0} / ${g.unique_prs || 0} PR${g.unique_prs === 1 ? '' : 's'}${(g.total_removed || 0) > 0 ? ` · -${g.total_removed}` : ''}`}</Sub></td>
                <td className="num tabular"><div>{tokens > 0 ? `${fmtTokens(tokens)} tok` : '—'}</div><Sub>{extraTokens(g.total_cache_read_tokens, g.total_reasoning_tokens)}</Sub></td>
                <td className="num tabular">{g.avg_duration_ms ? fmtDur(g.avg_duration_ms) : '—'}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </TableArea>
  );
}

function Row({ review: r }: { review: Review }) {
  const { label, href } = pullRequest(r.repo, r.pr_number);
  const trace = (r.trace_id || '').trim();
  const tokens = (r.input_tokens || 0) + (r.output_tokens || 0);
  return (
    <tr data-row={r.id}>
      <td>
        {href ? <a className="pr-link ref-link mono" href={href} target="_blank" rel="noreferrer noopener">{label}</a> : <span className="ref-text mono">{label}</span>}
        <Sub>{r.pr_title}</Sub>
      </td>
      <td className="mono">
        <div>{(r.head_sha || '').slice(0, 8) || '—'}</div>
        {SAFE_TRACE_ID.test(trace) && <Link className="trace-link repos-subline" view="telemetry" to={{ subview: 'traces', params: { trace_id: trace } }}>{`Trace ${trace.slice(0, 8)}`}</Link>}
      </td>
      <td><span className="badge">{r.mode || '—'}</span></td>
      <td>
        <span className={`badge badge-${reviewStatusTone(r.status)}`}>{r.status || 'unknown'}</span>
        {r.error && <div className="repos-err-text repos-subline">{r.error}</div>}
      </td>
      <td className="num tabular">{r.findings_count || 0}<Sub>{counted([r.inline_count, (n) => `${n} inline`], [r.removed_count, (n) => `-${n} removed`])}</Sub></td>
      <td>
        <div className="mono repos-subline">{[r.runner || '—', r.provider].filter(Boolean).join(' / ')}</div>
        <Sub more="mono">{[r.model, r.effort].filter(Boolean).join(' · ')}</Sub>
        <Sub>{work(r.turns, r.tool_calls, r.followup_rounds)}</Sub>
      </td>
      <td className="num tabular">
        <div>{tokens > 0 ? `${fmtTokens(tokens)} tok` : '—'}</div>
        <Sub>{extraTokens(r.cache_read_tokens, r.reasoning_tokens)}</Sub>
        <Sub>{r.duration_ms ? fmtDur(r.duration_ms) : '—'}</Sub>
      </td>
      <td className="muted">{relTime(r.updated_at_iso || r.updated_at)}</td>
    </tr>
  );
}

function Results({ data, active }: { data: Reviews; active: boolean }) {
  const { state, ui } = useFrame();
  const all = data.items || [];
  const reviews: Review[] = filterReviews(all, state.search);
  const names = namesOf(reviews, (r) => r.id);
  useLayoutEffect(() => { if (active) ui.setSearchSummary(reviews.length, all.length, 'reviews'); });
  return (
    <>
      {reviews.length === 0 && all.length === 0 && <EmptyState title="No auto-review runs recorded yet">Trigger a manual review or enable [auto_review] in repos.toml to review allowlisted PRs automatically.</EmptyState>}
      {reviews.length === 0 && all.length > 0 && <EmptyState title="No review runs match your filter">Adjust the search or status filter to view other runs.</EmptyState>}
      {reviews.length > 0 && (
        <TableArea label="Auto reviews">
          <table className="data-table reviews-table">
            <colgroup>{['pr', 'sha', 'mode', 'status', 'findings', 'runner', 'tokens', 'updated'].map((col) => <col key={col} className={`col-${col}`} />)}</colgroup>
            <thead><tr><th scope="col">Repo / PR</th><th scope="col">Head SHA</th><th scope="col">Mode</th><th scope="col">Status</th><th scope="col" className="num">Findings</th><th scope="col">Runner / Model</th><th scope="col" className="num">Tokens / Duration</th><th scope="col">Updated</th></tr></thead>
            <tbody>{reviews.map((r, i) => <Row key={names[i]} review={r} />)}</tbody>
          </table>
        </TableArea>
      )}
    </>
  );
}

// The filters and the form stay when the reviews cannot be read, so that another filter can be tried.
export function ReviewPanel({ part, active, admin, slugOf, filter, onFilter }: { part?: Part<Reviews>; active: boolean; admin: boolean; slugOf: (name: string) => string; filter: ReviewFilter; onFilter: (patch: Partial<ReviewFilter>) => void }) {
  const { state, ui } = useFrame();
  const { act, again, busy } = useActs();
  const sending = busy.has('review');
  const [open, setOpen] = useState(false);
  const [said, setSaid] = useState<Said | null>(null);
  const target = useRef<HTMLInputElement>(null);
  const number = useRef<HTMLInputElement>(null);
  const [first] = useState(() => ({ name: state.repo, slug: slugOf(state.repo) }));
  const offered = useRef(first); // the project that was put into the field last; anything else was typed
  const newest = useRef({ name: state.repo, slugOf });
  // What somebody has typed stays. Otherwise the field has the project of the page, or with a number the one
  // where that was typed. Its GitHub name can still come then, but a name that is known does not change any more.
  const follow = () => {
    const { name: was, slug: before } = offered.current;
    const draft = number.current!.value !== '';
    if (target.current!.value !== before || (draft && before !== was)) return;
    const name = draft ? was : newest.current.name;
    offered.current = { name, slug: newest.current.slugOf(name) };
    target.current!.value = offered.current.slug;
  };
  useLayoutEffect(() => {
    newest.current = { name: state.repo, slugOf };
    if (!sending) follow(); // the form is compared with what was sent
  });
  const run = (text: (field: string) => string, form: HTMLFormElement, unchanged: () => boolean) => {
    const [repo, mode, pr] = [text('triggerReviewRepo'), text('triggerReviewMode'), Number(text('triggerReviewPR'))];
    if (!repo || !Number.isInteger(pr) || pr <= 0) return setSaid({ tone: 'danger', text: 'Enter a valid owner/repo and positive PR number.' });
    void act({
      about: 'review', path: '/api/auto-reviews/run', body: { repo, pr, ...(mode && { mode }) }, failed: formatApiErr,
      after: (answer) => {
        const status = (answer?.status || 'queued').toLowerCase();
        const what = `${answer?.repo || repo}#${answer?.pr || pr} (${answer?.mode || mode || 'default'})`;
        const done = status === 'already_queued' ? `Review already queued for ${what}.` : `Review queued (${status}) for ${what}.`;
        setSaid({ tone: 'ok', text: done });
        ui.emitToast(done, 'ok');
        if (unchanged()) {
          form.reset();
          target.current!.value = offered.current.slug;
          follow();
        } // unless the next one is being typed
      },
      onError: (reason) => setSaid({ tone: 'danger', text: reason }),
    });
  };
  return (
    <section className="panel-card" id="autoReviewsPanel">
      <div className="panel-head">
        <h2 className="panel-title">Auto Reviews</h2>
        <div className="form-row repos-review-filters">
          <TextFilter id="autoReviewRepoFilter" className="repos-review-repo-input" aria-label="Filter reviews by repository" placeholder="owner/repo" value={filter.repo || state.repo || ''} onDone={(repo) => onFilter({ repo })} />
          <select id="autoReviewStatusFilter" aria-label="Filter reviews by status" value={filter.status} onChange={(ev) => onFilter({ status: ev.target.value })}>
            <option value="">All statuses</option>
            {STATUSES.map((status) => <option key={status} value={status}>{status}</option>)}
          </select>
          <button type="button" className="btn btn-ghost btn-sm" data-action="refresh-reviews" onClick={() => void again()}>Refresh</button>
          <button type="button" className="btn btn-primary btn-sm" data-action="toggle-trigger-review" disabled={!admin} title={admin ? 'Trigger a manual PR auto-review' : ADMIN_DISABLED_TIP} onClick={() => setOpen(!open)}>Trigger Manual Review</button>
        </div>
      </div>
      {part?.data && <Setup data={part.data} />}
      <Rollups rollups={part?.data?.rollups?.by_runner_model || []} />
      <SlideForm id="triggerReviewForm" about="review" open={open} admin={admin} submit="Run Review" close="Close" onClose={() => setOpen(false)} onSend={run} below={<Feedback id="triggerReviewMsg" said={said} />}>
        <span className="badge badge-info">Manual Review</span>
        <input ref={target} id="triggerReviewRepo" type="text" placeholder="owner/repo" defaultValue={first.slug} required />
        <input ref={number} id="triggerReviewPR" type="number" onInput={follow} min="1" placeholder="PR #" required />
        <select id="triggerReviewMode">
          <option value="">Default mode</option>
          {['shadow', 'comment', 'dry_run'].map((mode) => <option key={mode} value={mode}>{mode}</option>)}
        </select>
      </SlideForm>
      <Body part={part} active={active} retry={() => void again()}>{(data) => <Results data={data} active={active} />}</Body>
    </section>
  );
}
