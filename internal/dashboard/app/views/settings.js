// Settings: alerts that this server sends to Slack or another webhook.
// The older version of this page. web/dashboard/src/pages/settings.tsx is in use.

import { clearAndAppend, el, emptyState, errorState, fmtLocalTime, relTime, tableArea } from '../components.js';
import { link, replaceIfNew } from './home.js';
import { EXAMPLE, MUTES, notesFor, outcomeOf, placeOf, ruleName, RULES } from './settings-rules.js';

let view = null; // what is on the page

function mount(ctx) {
  const test = el('button', { type: 'button', class: 'btn', dataset: { action: 'test-alert' }, onClick: () => void change('test', {}, (r) => {
    const { label, detail } = outcomeOf(r.delivery);
    return r.delivery.state === 'sent' ? ['Test message sent', 'ok'] : [`${label}: ${detail}`, 'danger'];
  }) }, 'Send test message');
  const mutes = MUTES.map((m) => el('button', { type: 'button', class: 'btn btn-ghost btn-sm', dataset: { mute: m.hours }, onClick: () => void change('mute', { hours: m.hours }, () => [`Muted for ${m.label}`, 'ok']) }, m.label));
  const unmute = el('button', { type: 'button', class: 'btn btn-ghost btn-sm', dataset: { mute: 0 }, onClick: () => void change('mute', { hours: 0 }, () => ['Alerts are on again', 'ok']) }, 'End mute');
  const parts = {
    target: el('p', { class: 'settings-line' }),
    note: el('p', { class: 'settings-line muted', role: 'status', hidden: true }),
    controls: el('div', { class: 'settings-controls' }, test, el('span', { class: 'settings-mutes', role: 'group', 'aria-label': 'Mute alerts' }, el('span', { class: 'muted' }, 'Mute for'), mutes, unmute)),
    rules: el('div'), active: el('div'), log: el('div'),
  };
  const message = el('div');
  const body = el('div', { hidden: true },
    el('section', { class: 'panel-card', 'aria-label': 'Alerts' }, el('h2', { class: 'panel-title' }, 'Alerts'), parts.target, parts.note, parts.controls, parts.rules),
    el('section', { class: 'panel-card', 'aria-label': 'Active alerts' }, el('h2', { class: 'panel-title' }, 'Active now'), parts.active),
    el('section', { class: 'panel-card', 'aria-label': 'Messages' }, el('h2', { class: 'panel-title' }, 'Last messages'), parts.log),
  );
  view = { ctx, ...parts, buttons: [test, ...mutes, unmute], unmute, message, body, busy: false };
  clearAndAppend(ctx.root, el('section', { class: 'settings-view', 'data-view': 'settings' }, message, body));
}

async function change(action, body, tell) {
  const v = view;
  if (v.busy) return;
  v.busy = true;
  for (const b of v.buttons) b.setAttribute('aria-disabled', 'true');
  try {
    v.ctx.ui.emitToast(...tell(await v.ctx.api.post(`/api/alerts/${action}`, body)));
  } catch (err) {
    v.ctx.ui.emitToast(err?.message || 'The request failed', 'danger');
  } finally {
    v.busy = false;
    for (const b of v.buttons) b.removeAttribute('aria-disabled');
    v.ctx.ui.refresh();
  }
}

function ruleTable(rules) {
  return el('div', tableArea('Rules'), el('table', { class: 'data-table settings-rules' },
    el('thead', null, el('tr', null, el('th', { scope: 'col', class: 'settings-col-name' }, 'Rule'), el('th', { scope: 'col' }, 'Sends an alert when'), el('th', { scope: 'col', class: 'settings-col-state' }, 'State'))),
    el('tbody', null, rules.map((r) => el('tr', { dataset: { row: r.rule } },
      el('td', null, ruleName(r.rule)),
      el('td', null, RULES[r.rule]?.about(r) || ''),
      el('td', null, r.on
        ? el('span', { class: 'badge badge-ok' }, 'On')
        : el('span', { class: 'badge', title: `Set ${RULES[r.rule]?.key} in repos.toml` }, 'Off')),
    )))));
}

function title(ctx, item) {
  const to = placeOf(item.path);
  return to ? link(ctx, to, { class: 'settings-title' }, item.title) : el('span', { class: 'settings-title' }, item.title);
}

function activeList(ctx, active) {
  if (active.length === 0) return el('p', { class: 'muted settings-line' }, 'Nothing.');
  return el('ul', { class: 'settings-items' }, active.map((a) => el('li', { dataset: { row: `${a.rule}/${a.key}` } },
    title(ctx, a), el('span', { class: 'muted' }, a.detail || ''), el('span', { class: 'muted', title: fmtLocalTime(a.since) }, `since ${fmtLocalTime(a.since)}`))));
}

function logTable(ctx, deliveries) {
  if (deliveries.length === 0) return el('p', { class: 'muted settings-line' }, 'No message yet.');
  return el('div', tableArea('Last messages'), el('table', { class: 'data-table settings-log' },
    el('thead', null, el('tr', null, el('th', { scope: 'col', class: 'settings-col-time' }, 'Time'), el('th', { scope: 'col' }, 'Message'), el('th', { scope: 'col', class: 'settings-col-result' }, 'Result'))),
    el('tbody', null, deliveries.map((d) => {
      const { label, badge, detail } = outcomeOf(d);
      return el('tr', { dataset: { row: d.id } },
        el('td', null, el('span', { title: fmtLocalTime(d.created_at) }, relTime(d.created_at))),
        el('td', null, d.test ? 'Test message' : el('ul', { class: 'settings-items' },
          d.items.map((it) => el('li', null, it.state === 'ended' ? el('span', { class: 'badge' }, 'Over') : null, title(ctx, it), el('span', { class: 'muted' }, it.detail || ''))),
          d.more > 0 ? el('li', { class: 'muted' }, `And ${d.more} more.`) : null)),
        el('td', null, el('span', { class: `badge ${badge}` }, label), detail ? el('span', { class: 'muted settings-detail' }, detail) : null),
      );
    }))));
}

function draw(ctx, data) {
  view.body.hidden = !data.configured;
  if (!data.configured) {
    replaceIfNew(view.message, 'setup', () => el('section', { class: 'panel-card', 'aria-label': 'Alerts' },
      el('h2', { class: 'panel-title' }, 'Alerts are not set up'),
      el('p', { class: 'settings-line' }, 'This server can send new errors, a high error rate, high cost and quiet agents to Slack or another webhook. Add this to repos.toml and restart the server:'),
      el('pre', { class: 'settings-example', tabindex: '0', role: 'region', 'aria-label': 'Example' }, EXAMPLE)));
    return;
  }
  replaceIfNew(view.message, '', () => null);
  view.target.textContent = data.problem ? `No alerts are sent: ${data.problem}.` : `Messages go to ${data.target} (${data.format === 'slack' ? 'Slack' : 'JSON'}).`;
  view.target.classList.toggle('settings-problem', Boolean(data.problem));
  const notes = [data.muted_until ? `Muted until ${fmtLocalTime(data.muted_until)}. Alerts of this time are listed below, and are not sent later.` : '', notesFor(data),
    data.can_change || data.problem ? '' : 'Test messages and mute need allow_repo_admin = true in repos.toml.'].filter(Boolean).join(' ');
  if (view.note.textContent !== notes) view.note.textContent = notes;
  view.note.hidden = !notes;
  view.controls.hidden = !data.can_change || Boolean(data.problem);
  view.unmute.hidden = !data.muted_until;
  replaceIfNew(view.rules, data.rules, () => ruleTable(data.rules));
  const place = ctx.state.window;
  replaceIfNew(view.active, [place, data.active.map((a) => [a.rule, a.key, a.detail])], () => activeList(ctx, data.active));
  replaceIfNew(view.log, [place, data.deliveries, data.deliveries.map((d) => [relTime(d.created_at), outcomeOf(d).detail])], () => logTable(ctx, data.deliveries));
}

async function refresh(ctx, signal) {
  if (!view) mount(ctx);
  view.ctx = ctx;
  let data;
  try {
    data = await ctx.api.get('/api/alerts', { signal });
  } catch (err) {
    if (signal?.aborted || !view) return;
    if (!view.body.hidden) throw err; // keep what is there; the page header says that the refresh failed
    delete view.message.dataset.key;
    if (err?.status === 403) clearAndAppend(view.message, emptyState('Alerts are not shown', err.message));
    else clearAndAppend(view.message, errorState(err?.message, () => view?.ctx.ui.refresh()));
    return;
  }
  if (signal?.aborted || !view) return;
  draw(ctx, data);
}

export default {
  id: 'settings',
  title: 'Settings',
  searchPlaceholder: 'Search has no effect on this page',
  mount,
  refresh,
  unmount() { view = null; },
};
