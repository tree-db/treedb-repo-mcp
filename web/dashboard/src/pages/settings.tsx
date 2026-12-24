// Settings: alerts that this server sends to Slack or another webhook.
import './settings.css';
import { fmtLocalTime } from '../shared/format';
import { EXAMPLE, MUTES, notesFor, outcomeOf, placeOf, ruleName, RULES } from '../rules/settings-rules';
import { useRef, useState } from 'react';
import { definePage, type PageProps, useFrame } from '../shared/page';
import { EmptyState, ErrorState, Link, TableArea, When } from '../shared/parts';

interface Rule { rule: string; on: boolean; limit?: number }
interface Active { rule: string; key: string; title: string; detail?: string; path?: string; since: number }
interface Delivery {
  id: string;
  created_at: number;
  state: string;
  attempts: number;
  next_at?: number;
  error?: string;
  test?: boolean;
  items: { state?: string; title: string; detail?: string; path?: string }[];
  more?: number;
}
interface Alerts {
  configured: boolean;
  problem?: string;
  target?: string;
  format?: string;
  can_change?: boolean;
  muted_until?: number;
  incomplete?: string[];
  rules: Rule[];
  active: Active[];
  deliveries: Delivery[];
}

const about = (id: string) => (RULES as Record<string, { key: string; about(rule: Rule): string }>)[id];

// What the alert is about, as a link when it has a place in the dashboard.
function Title({ item }: { item: { title: string; path?: string } }) {
  const place = placeOf(item.path);
  if (!place) return <span className="settings-title">{item.title}</span>;
  const { view, ...to } = place;
  return <Link className="settings-title" view={view} to={to}>{item.title}</Link>;
}

function Controls({ muted }: { muted: boolean }) {
  const { api, ui } = useFrame();
  const running = useRef(false);
  const [busy, setBusy] = useState(false);
  const change = async (action: string, body: object, tell: (answer: any) => [string, string]) => {
    if (running.current) return;
    running.current = true;
    setBusy(true);
    try {
      ui.emitToast(...tell(await api.post(`/api/alerts/${action}`, body)));
    } catch (err) {
      ui.emitToast((err as Error)?.message || 'The request failed', 'danger');
    } finally {
      running.current = false;
      setBusy(false);
      ui.refresh();
    }
  };
  const test = () => change('test', {}, ({ delivery }) => {
    const { label, detail } = outcomeOf(delivery);
    return delivery.state === 'sent' ? ['Test message sent', 'ok'] : [`${label}: ${detail}`, 'danger'];
  });
  const mute = (hours: number, done: string) => change('mute', { hours }, () => [done, 'ok']);
  // A button that is turned off with "disabled" would lose the focus.
  const off = busy || undefined;
  return (
    <div className="settings-controls">
      <button type="button" className="btn" data-action="test-alert" aria-disabled={off} onClick={() => void test()}>Send test message</button>
      <span className="settings-mutes" role="group" aria-label="Mute alerts">
        <span className="muted">Mute for</span>
        {MUTES.map((m) => (
          <button key={m.hours} type="button" className="btn btn-ghost btn-sm" data-mute={m.hours} aria-disabled={off} onClick={() => void mute(m.hours, `Muted for ${m.label}`)}>{m.label}</button>
        ))}
        {muted && <button type="button" className="btn btn-ghost btn-sm" data-mute={0} aria-disabled={off} onClick={() => void mute(0, 'Alerts are on again')}>End mute</button>}
      </span>
    </div>
  );
}

function RuleTable({ rules }: { rules: Rule[] }) {
  return (
    <TableArea label="Rules">
      <table className="data-table settings-rules">
        <thead><tr><th scope="col" className="settings-col-name">Rule</th><th scope="col">Sends an alert when</th><th scope="col" className="settings-col-state">State</th></tr></thead>
        <tbody>
          {rules.map((r) => (
            <tr key={r.rule} data-row={r.rule}>
              <td>{ruleName(r.rule)}</td>
              <td>{about(r.rule)?.about(r) || ''}</td>
              <td>{r.on ? <span className="badge badge-ok">On</span> : <span className="badge" title={`Set ${about(r.rule)?.key} in repos.toml`}>Off</span>}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </TableArea>
  );
}

function ActiveList({ active }: { active: Active[] }) {
  if (active.length === 0) return <p className="muted settings-line">Nothing.</p>;
  return (
    <ul className="settings-items">
      {active.map((a) => (
        <li key={`${a.rule}/${a.key}`} data-row={`${a.rule}/${a.key}`}>
          <Title item={a} />
          <span className="muted">{a.detail || ''}</span>
          <span className="muted" title={fmtLocalTime(a.since)}>{`since ${fmtLocalTime(a.since)}`}</span>
        </li>
      ))}
    </ul>
  );
}

function Message({ delivery }: { delivery: Delivery }) {
  if (delivery.test) return 'Test message';
  return (
    <ul className="settings-items">
      {delivery.items.map((item, i) => (
        <li key={i}>
          {item.state === 'ended' && <span className="badge">Over</span>}
          <Title item={item} />
          <span className="muted">{item.detail || ''}</span>
        </li>
      ))}
      {(delivery.more || 0) > 0 && <li className="muted">{`And ${delivery.more} more.`}</li>}
    </ul>
  );
}

function Log({ deliveries }: { deliveries: Delivery[] }) {
  if (deliveries.length === 0) return <p className="muted settings-line">No message yet.</p>;
  return (
    <TableArea label="Last messages">
      <table className="data-table settings-log">
        <thead><tr><th scope="col" className="settings-col-time">Time</th><th scope="col">Message</th><th scope="col" className="settings-col-result">Result</th></tr></thead>
        <tbody>
          {deliveries.map((d) => {
            const { label, badge, detail } = outcomeOf(d);
            return (
              <tr key={d.id} data-row={d.id}>
                <td><When at={d.created_at} /></td>
                <td><Message delivery={d} /></td>
                <td>
                  <span className={`badge ${badge}`.trim()}>{label}</span>
                  {detail && <span className="muted settings-detail">{detail}</span>}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </TableArea>
  );
}

function SetUp() {
  return (
    <section className="panel-card" aria-label="Alerts">
      <h2 className="panel-title">Alerts are not set up</h2>
      <p className="settings-line">This server can send new errors, a high error rate, high cost and quiet agents to Slack or another webhook. Add this to repos.toml and restart the server:</p>
      <pre className="settings-example" tabIndex={0} role="region" aria-label="Example">{EXAMPLE}</pre>
    </section>
  );
}

function AlertPanels({ data }: { data: Alerts }) {
  const notes = [
    data.muted_until ? `Muted until ${fmtLocalTime(data.muted_until)}. Alerts of this time are listed below, and are not sent later.` : '',
    notesFor(data),
    data.can_change || data.problem ? '' : 'Test messages and mute need allow_repo_admin = true in repos.toml.',
  ].filter(Boolean).join(' ');
  return (
    <>
      <section className="panel-card" aria-label="Alerts">
        <h2 className="panel-title">Alerts</h2>
        <p className={`settings-line${data.problem ? ' settings-problem' : ''}`}>
          {data.problem ? `No alerts are sent: ${data.problem}.` : `Messages go to ${data.target} (${data.format === 'slack' ? 'Slack' : 'JSON'}).`}
        </p>
        <p className="settings-line muted" role="status" hidden={!notes}>{notes}</p>
        {data.can_change && !data.problem && <Controls muted={Boolean(data.muted_until)} />}
        <RuleTable rules={data.rules} />
      </section>
      <section className="panel-card" aria-label="Active alerts">
        <h2 className="panel-title">Active now</h2>
        <ActiveList active={data.active} />
      </section>
      <section className="panel-card" aria-label="Messages">
        <h2 className="panel-title">Last messages</h2>
        <Log deliveries={data.deliveries} />
      </section>
    </>
  );
}

function Failure({ error }: { error: Error & { status?: number } }) {
  const { ui } = useFrame();
  if (error.status === 403) return <EmptyState title="Alerts are not shown">{error.message}</EmptyState>;
  return <ErrorState message={error.message} retry={() => ui.refresh()} />;
}

function Settings({ loaded, failure }: PageProps<Alerts>) {
  return (
    <section className="settings-view" data-view="settings">
      {failure && <Failure error={failure} />}
      {!failure && loaded && (loaded.data.configured ? <AlertPanels data={loaded.data} /> : <SetUp />)}
    </section>
  );
}

export default definePage<Alerts>({
  id: 'settings',
  title: 'Settings',
  searchPlaceholder: 'Search has no effect on this page',
  Page: Settings,
  keyOf: () => '', // alerts are for all projects and times
  load: (frame, { signal }) => frame.api.get('/api/alerts', { signal }),
});
