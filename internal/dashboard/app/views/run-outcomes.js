// What came out of a run: its pull requests, and what a person said about it.
import { fmtCost } from './telemetry-format.js';

const MAX_LINKS = 3;
const MAX_NOTE = 60;
const STATE = {
  merged: ['Merged', 'badge badge-ok'],
  open: ['Open', 'badge badge-info'],
  closed: ['Closed', 'badge'],
  reverted: ['Reverted', 'badge badge-danger'],
};
const UNCERTAIN = {
  several_pull_requests: 'More than one pull request fits the branch of this run.',
  task_ref_only: 'Only the task of this run names it. The branch does not match.',
  close_time_not_known: 'It may have been closed before this run started.',
  not_all_read: 'Not all pull requests were read, so another one can fit too.',
};
const RATING = { good: ['Good', 'badge badge-ok'], bad: ['Bad', 'badge badge-danger'] };

const plural = (n, one, many = `${one}s`) => `${Number(n).toLocaleString('en-US')} ${n === 1 ? one : many}`;
const stateOf = (data, name) => data.outcome?.sources?.find((s) => s.name === name)?.state;

function findingsText(link, data) {
  if (link.findings === undefined) return stateOf(data, 'reviews') === 'failed' ? 'Review not known' : 'No review';
  const count = link.findings === 0 ? 'No findings' : plural(link.findings, 'finding');
  return link.findings_outdated ? `${count} (older commit)` : count;
}

function renderLink(el, link, data) {
  const [label, cls] = STATE[link.state] || [link.state, 'badge'];
  const name = `#${link.number}`;
  const title = `${link.repo}#${link.number}`;
  return el('div', { class: 'runs-outcome' },
    /^https:\/\//.test(link.url || '')
      ? el('a', { href: link.url, target: '_blank', rel: 'noopener noreferrer', title, 'aria-label': `Pull request ${title}` }, name)
      : el('span', { title }, name),
    ' ', el('span', { class: cls }, label),
    link.certain ? null : el('div', { class: 'runs-sub', title: UNCERTAIN[link.reason] }, 'Uncertain link'),
    el('div', { class: 'muted runs-sub' }, `${findingsText(link, data)}, CI not known`),
  );
}

export function outcomeCell(el, run, data) {
  const links = run.links || [];
  if (links.length === 0) {
    const read = ['complete', 'partial'].includes(stateOf(data, 'pull_requests'));
    return read ? el('span', { class: 'muted' }, 'No link known') : '—';
  }
  const rest = links.slice(MAX_LINKS);
  return [
    links.slice(0, MAX_LINKS).map((link) => renderLink(el, link, data)),
    rest.length ? el('div', { class: 'muted runs-sub', title: rest.map((l) => `${l.repo}#${l.number}`).join('\n') }, `and ${rest.length} more`) : null,
  ];
}

export function ratingCell(el, run, data, title, onRate) {
  const rating = run.rating;
  const [label, cls] = RATING[rating?.rating] || [];
  const note = rating?.note || '';
  const canRate = stateOf(data, 'ratings') === 'complete';
  return [
    label ? el('span', { class: cls }, label) : null,
    rating?.labels?.length ? el('div', { class: 'runs-sub' }, rating.labels.join(', ')) : null,
    note ? el('div', { class: 'muted runs-sub', title: note }, note.length > MAX_NOTE ? `${note.slice(0, MAX_NOTE).trimEnd()}…` : note) : null,
    rating?.note_hidden ? el('div', { class: 'muted runs-sub' }, 'Has text you cannot see') : null,
    canRate ? el('button', {
      type: 'button', class: `btn btn-ghost btn-sm${rating ? ' runs-rate-again' : ''}`, dataset: { target: 'rate' },
      'aria-label': `${rating ? 'Edit rating' : 'Rate'}, ${title}`, onClick: onRate,
    }, rating ? 'Edit' : 'Rate') : null,
    !canRate && !rating ? '—' : null,
  ];
}

// The numbers over all runs that match the filters.
export function outcomeNumbers(data) {
  const o = data.outcome;
  const out = [];
  if (!o) return out;
  if (o.rated > 0) {
    out.push({
      label: 'Success rate',
      value: `${Number(((100 * o.good) / o.rated).toFixed(1))}%`,
      detail: `${o.good} good of ${plural(o.rated, 'rated run')}${data.total_partial ? '. Not all runs were read.' : ''}`,
    });
  }
  if (o.merged_prs > 0) {
    const known = o.merged_cost_usd !== undefined;
    const cost = known ? o.merged_cost_usd / o.merged_prs : 0;
    const without = o.merged_runs_without_cost || 0;
    out.push({
      label: 'Cost per merged pull request',
      value: !known ? 'Not known' : cost > 0 ? fmtCost(cost, o.cost_estimated) : '$0.00',
      detail: [
        `${plural(o.merged_prs, 'pull request')}, ${plural(o.merged_runs, 'run')}`,
        known && o.cost_estimated && 'Estimated',
        known && o.partial && 'Partial, the real number can differ',
        known && without > 0 && `${plural(without, 'run has', 'runs have')} no known cost`,
      ].filter(Boolean).join('. '),
    });
  }
  return out;
}

export function outcomeSummary(el, data) {
  const numbers = outcomeNumbers(data);
  return numbers.length === 0 ? null : el('dl', { class: 'runs-numbers' }, numbers.map((n) => el('div', null,
    el('dt', null, n.label), el('dd', null, el('strong', { class: 'tabular' }, n.value), ' ', el('span', { class: 'muted' }, n.detail)))));
}

export function outcomeNotes(data) {
  const o = data.outcome;
  if (!o) return [];
  return [
    {
      partial: 'Not all registered turns or pull requests were read. Links can be missing or uncertain.',
      failed: 'Pull requests could not be read, so links are missing.',
      missing: 'Runs are not linked to pull requests on this server.',
      hidden: 'Your access does not include links to pull requests.',
    }[stateOf(data, 'pull_requests')],
    { failed: 'Ratings could not be read.', missing: 'Ratings are not available on this server.' }[stateOf(data, 'ratings')],
    stateOf(data, 'reviews') === 'failed' && 'Review findings could not be read.',
    o.repos_without_prs > 0 && `No pull request data for ${plural(o.repos_without_prs, 'repo')} that runs worked in, so links can be missing.`,
  ].filter(Boolean);
}

const splitLabels = (text) => text.split(',').map((s) => s.trim()).filter(Boolean);

// Opens the form for one run. It stands outside the list, so a refresh does not touch it.
// Text of a form that was closed by accident is kept in drafts, by run key.
export function openRating(ctx, { host, run, title, data, drafts, onSaved, onClosed }) {
  const { el, clearAndAppend } = ctx.ui;
  const old = run.rating || {};
  const textAllowed = data.outcome.text_allowed;
  const draft = drafts.get(run.key) || { rating: old.rating || '', labels: (old.labels || []).join(', '), note: old.note || '' };
  let saving = false;
  const change = (name, value) => { draft[name] = value; drafts.set(run.key, draft); };
  const field = (name) => (ev) => change(name, ev.target.value);

  const radio = (value, label) => {
    const input = el('input', { type: 'radio', name: 'rating', value, checked: draft.rating === value, dataset: { rating: value || 'none' }, onChange: () => change('rating', value) });
    return el('label', { class: 'runs-choice' }, input, label);
  };
  const labels = el('input', { type: 'text', id: 'runLabels', autocomplete: 'off', 'aria-describedby': 'runLabelsHelp', onInput: field('labels') });
  labels.value = draft.labels;
  const note = el('textarea', { id: 'runNote', rows: 4, maxlength: 2000, onInput: field('note') });
  note.value = draft.note;
  const error = el('div', { class: 'runs-form-error', role: 'alert' });

  const send = async (body) => {
    if (saving) return;
    saving = true;
    error.textContent = '';
    for (const b of buttons) b.setAttribute('aria-disabled', 'true');
    try {
      await ctx.api.post('/api/runs/rating', { key: run.key, since: data.since, until: data.until, ...body });
      saving = false;
      drafts.delete(run.key);
      close();
      onSaved();
    } catch (err) {
      saving = false;
      error.textContent = `Not saved: ${err?.message || 'the server did not answer'}`;
      for (const b of buttons) b.setAttribute('aria-disabled', 'false');
    }
  };
  const save = () => send(textAllowed ? { rating: draft.rating, labels: splitLabels(draft.labels), note: draft.note } : { rating: draft.rating });

  const button = (text, action, cls, attrs) => el('button', { type: 'button', class: `btn btn-sm ${cls}`, dataset: { action }, ...attrs }, text);
  const buttons = [
    button('Save', 'save-rating', 'btn-primary', { type: 'submit' }),
    button('Cancel', 'cancel-rating', 'btn-ghost', { onClick: () => { if (!saving) { drafts.delete(run.key); close(); } } }),
    run.rating ? button(textAllowed ? 'Remove' : 'Remove good or bad', 'remove-rating', 'btn-ghost', { onClick: () => void send({}) }) : null,
  ].filter(Boolean);

  const dialog = el('dialog', { class: 'runs-dialog', 'aria-labelledby': 'runRatingTitle', onCancel: (ev) => { if (saving) ev.preventDefault(); }, onClose: () => close() },
    el('form', { onSubmit: (ev) => { ev.preventDefault(); void save(); } },
      el('h3', { id: 'runRatingTitle' }, 'Rate run'),
      el('p', { class: 'muted' }, title),
      el('fieldset', null, el('legend', null, 'Result'), radio('good', 'Good'), radio('bad', 'Bad'), radio('', 'Not rated')),
      textAllowed ? [
        el('label', { for: 'runLabels' }, 'Labels'), labels,
        el('p', { id: 'runLabelsHelp', class: 'muted runs-sub' }, 'Separate labels with commas.'),
        el('label', { for: 'runNote' }, 'Note'), note,
      ] : el('p', { class: 'muted' }, `Your access does not include labels and notes.${old.note_hidden ? ' The ones of this run stay as they are.' : ''}`),
      error,
      el('div', { class: 'form-row' }, buttons),
    ),
  );
  let open = true;
  function close() {
    if (!open) return;
    open = false;
    dialog.close?.();
    clearAndAppend(host);
    onClosed();
  }
  clearAndAppend(host, dialog);
  dialog.showModal?.();
}
