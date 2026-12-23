// Overview: totals over time, what needs attention, and where the cost goes.
import { isSubOK } from '@app/api.js';
import { change, fillSteps } from '@app/views/chart.js';
import { allClear, attentionItems, beforePeriod, comparable, costRows, coverage, errorsChecked, GROUPS, MAX_ATTENTION, MEASURES, money, newErrors, periodFor, previousPeriod, tracePath } from '@app/views/home-rules.js';
import { costTitle } from '@app/views/telemetry-format.js';
import { Chart } from '../shared/chart';
import { definePage, type Frame, type Loaded, type PageProps, useFrame } from '../shared/page';
import { EmptyState, ErrorState, Link } from '../shared/parts';

type Period = ReturnType<typeof periodFor> & { step: 'hour' | 'day' };
type Item = ReturnType<typeof attentionItems>[number];
interface Point { t: string; [measure: string]: unknown }
interface Series { complete?: boolean; series: { key?: string; other?: boolean; points: Point[] }[] }
interface CostRow { key: string; other: boolean; cost: number; estimated: boolean; share: number; width: number }
interface Totals { complete: boolean; covered_from: string; covered_to: string; cost_estimated?: boolean } // and the measures
type Scope = Pick<Frame['state'], 'repo' | 'window'>; // rows can still be of the address before, and so are their links
// What needs the period before, which is asked for later than the rest.
interface Compared { address: string; scope: Scope; deltas: Record<string, { text: string; worse: boolean }>; items: Item[]; unchecked: string[] }
interface Overview {
  period: Period;
  totals: Totals | null;
  problem: string; // why there are no totals; empty when tracing is off
  series: Series | null;
  costs: Record<string, Series | null>;
  compared: Compared | null; // can still be the one of the address before
}

const keyOf = ({ state }: Frame) => `${periodFor(state.window).window}\n${state.repo}`;

async function load(frame: Frame, signal: AbortSignal | undefined, show: (data: Overview) => void, shown: Loaded<Overview> | null): Promise<Overview> {
  const { state, api } = frame;
  const period = periodFor(state.window) as Period;
  const series = (extra: object) => tracePath('/api/traces/timeseries', state, { window: period.window, step: period.step, ...extra });
  const overview = new URLSearchParams({ window: state.window || '24h', ...(state.repo ? { repo: state.repo } : {}) });
  const { results } = await api.batch([
    { id: 'rollups', path: tracePath('/api/traces/rollups', state, { window: period.window }) },
    { id: 'series', path: series({}) },
    ...GROUPS.map((g) => ({ id: g.by, path: series({ group_by: g.by, top_by: 'cost', step: 'day' }) })),
    { id: 'agents', path: `/api/agents${state.repo ? `?${new URLSearchParams({ repo: state.repo })}` : ''}` },
    { id: 'overview', path: `/api/overview?${overview}` },
  ], { signal });
  const ok = (id: string) => (isSubOK(results[id]) ? results[id].body : null);
  const answer = ok('rollups');
  const totals = answer && answer.enabled !== false ? answer : null;
  const data: Overview = {
    period,
    totals,
    problem: answer ? '' : results.rollups?.body?.error || 'Totals could not be loaded',
    series: ok('series'),
    costs: Object.fromEntries(GROUPS.map((g) => [g.by, ok(g.by)])),
    compared: shown?.data.compared || null,
  };

  const before = previousPeriod(totals);
  let previous: any = null; // the page is useful without a comparison
  if (before) {
    show(data);
    const past = await api.batch([
      { id: 'previous', path: tracePath('/api/traces/rollups', state, before) },
      { id: 'earlier', path: tracePath('/api/traces/rollups', state, beforePeriod(before)) },
    ], { signal });
    const body = (id: string) => (isSubOK(past.results[id]) ? past.results[id].body : null);
    previous = comparable(body('previous'), body('earlier'));
  }
  const checked = { agents: ok('agents'), storage: ok('overview'), errors: answer?.enabled === false || errorsChecked(totals, previous) };
  return {
    ...data,
    compared: {
      address: keyOf(frame),
      scope: { repo: state.repo, window: state.window },
      deltas: Object.fromEntries(MEASURES.map((m) => {
        const now = totals && m.total(totals);
        const diff = previous && now !== null ? change(now, m.total(previous)) : null;
        return [m.id, { text: diff ? `${diff.text} from the previous ${period.name}` : '', worse: m.id === 'errors' && diff?.direction === 'up' }];
      })),
      items: attentionItems({ agents: ok('agents')?.agents, alerts: ok('overview')?.storage_alerts, errors: newErrors(totals, previous) }),
      unchecked: Object.entries(checked).filter(([, done]) => !done).map(([name]) => name),
    },
  };
}

function notesFor({ period, totals, series, costs }: Overview) {
  if (!totals) return '';
  const covered = coverage(totals);
  const charted = coverage(series);
  return [
    period.note,
    covered ? `Totals cover only ${covered}.` : charted && `The charts cover only ${charted}.`,
    [series, ...Object.values(costs)].some((s) => !s) && 'Some charts could not be loaded.',
  ].filter(Boolean).join(' ');
}

function Card({ measure: m, data, hidden }: { measure: (typeof MEASURES)[number]; data?: Overview; hidden: boolean }) {
  const { totals = null, period, series, compared } = data || {};
  const total = totals && m.total(totals);
  const delta = compared?.deltas[m.id];
  const to = Date.parse(totals?.covered_to || '') || Date.now();
  const unit = period?.step || 'hour';
  return (
    <section className="panel-card home-card" aria-label={m.title} hidden={hidden}>
      <h2 className="home-label">{m.title}</h2>
      <div className="home-headline">
        <strong className="home-value" title={(m.id === 'cost' && totals && costTitle(total, totals.cost_estimated)) || undefined}>
          {total === null || total === undefined ? '—' : m.show(total, totals)}
        </strong>
        <span className={delta?.worse ? 'home-delta is-worse' : 'home-delta'}>{delta?.text}</span>
      </div>
      <Chart
        title={m.title}
        steps={totals && period ? fillSteps(series?.series?.[0]?.points, to - period.ms, to, unit, m.point) : null}
        unit={unit}
        format={(v) => m.show(v, undefined)}
        details={m.details}
      />
    </section>
  );
}

function CostList({ by, series, period, repo }: { by: string; series: Series | null; period: Period; repo: string }) {
  if (!series) return <EmptyState title="Not available" />;
  const rows: CostRow[] = costRows(series.series);
  const covered = coverage(series);
  return (
    <>
      {covered && <p className="home-note">{`Covers only ${covered}.`}</p>}
      {rows.length === 0 && <EmptyState title={covered ? 'No cost recorded in that part' : 'No cost recorded in this period'} />}
      {rows.length > 0 && (
        <ul className="cost-rows">
          {rows.map((r) => {
            const name = r.other ? 'Everything else' : r.key || 'Not recorded';
            return (
              <li key={r.other ? 'other' : `:${r.key}`}>
                {/* The page's own repo filter is a list of known repos, so repos are not links. */}
                {!r.other && r.key && by !== 'repo'
                  ? <Link className="cost-name" view="telemetry" to={{ subview: 'traces', params: { [by]: r.key }, window: period.window, repo }}>{name}</Link>
                  : <span className="cost-name">{name}</span>}
                <span className="cost-value tabular" title={costTitle(r.cost, r.estimated) || undefined}>{money(r.cost, r.estimated)}</span>
                <span className="cost-share muted tabular">{`${(r.share * 100).toFixed(r.share < 0.1 ? 1 : 0)}%`}</span>
                <span className="cost-track"><span className="cost-bar" aria-hidden="true" style={{ width: `${Math.max(0.5, r.width * 100)}%` }} /></span>
              </li>
            );
          })}
        </ul>
      )}
    </>
  );
}

// Names each item by what it is about, so that a row keeps the focus while its numbers change.
function withKeys(items: Item[]) {
  const seen = new Map<string, number>();
  return items.map((item) => {
    const { view, ...to } = item.to;
    const about = JSON.stringify([item.kind, item.name, to]);
    seen.set(about, (seen.get(about) || 0) + 1);
    return { ...item, view, to, key: `${about} ${seen.get(about)}` };
  });
}

function Attention({ items, unchecked, scope }: Omit<Compared, 'address' | 'deltas'>) {
  if (items.length === 0) return <p className="home-clear">{allClear(unchecked)}</p>;
  return (
    <>
      <ul className="attention-rows">
        {withKeys(items).slice(0, MAX_ATTENTION).map((it) => (
          <li key={it.key}>
            <span className="badge badge-danger">{it.kind}</span>
            <Link className="attention-name" view={it.view} to={{ ...it.to, ...scope }}>{it.name}</Link>
            <span className="attention-detail" title={it.detail}>{it.detail}</span>
          </li>
        ))}
      </ul>
      {items.length > MAX_ATTENTION && <p className="muted">{`And ${items.length - MAX_ATTENTION} more.`}</p>}
      {unchecked.length > 0 && <p className="home-clear">{allClear(unchecked)}</p>}
    </>
  );
}

function OverviewPage({ loaded, stale, failure }: PageProps<Overview>) {
  const { ui } = useFrame();
  if (failure) return <section className="home-view" data-view="home"><ErrorState message={failure.message} retry={() => ui.refresh()} /></section>;
  const data = loaded?.data;
  const hidden = Boolean(data && !data.totals); // everything that comes from traces
  const note = data ? notesFor(data) : '';
  const complete = loaded !== null && !stale && data?.compared?.address === loaded.key;
  return (
    <section className="home-view" data-view="home">
      <p className="home-note" role="status" hidden={!note}>{note}</p>
      <div hidden={!hidden}>
        {hidden && (data?.problem
          ? <ErrorState message={data.problem} retry={() => ui.refresh()} />
          : <EmptyState title="Tracing is off">Turn on trace collection on the server to see cost, tokens and errors here.</EmptyState>)}
      </div>
      <div className={complete ? 'home-body' : 'home-body is-stale'}>
        <div className="home-cards">
          {MEASURES.map((m) => <Card key={m.id} measure={m} data={data} hidden={hidden} />)}
          <section className="panel-card home-card" aria-label="Needs attention">
            <h2 className="panel-title">Needs attention</h2>
            <div className="home-list">{data?.compared && <Attention items={data.compared.items} unchecked={data.compared.unchecked} scope={data.compared.scope} />}</div>
          </section>
        </div>
        <div className="home-costs" hidden={hidden}>
          {GROUPS.map((g) => (
            <section key={g.by} className="panel-card" aria-label={g.title}>
              <h2 className="panel-title">{g.title}</h2>
              <div className="home-list">{data?.totals && <CostList by={g.by} series={data.costs[g.by]} period={data.period} repo={loaded!.frame.state.repo} />}</div>
            </section>
          ))}
        </div>
      </div>
    </section>
  );
}

export default definePage<Overview>({
  id: 'home',
  title: 'Overview',
  searchPlaceholder: 'Search has no effect on this page',
  Page: OverviewPage,
  keyOf,
  load,
});
