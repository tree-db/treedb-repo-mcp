// A small chart for one measure over time. Positions are percentages, so the
// drawing fits any width without measuring it.
// The functions at the top hold the rules; createChart draws them.

import { clearAndAppend, el, tableArea } from '../components.js';

const SVG_NS = 'http://www.w3.org/2000/svg';
const HEIGHT = 120;
const MAX_BARS = 40; // more than this is drawn as a line
export const STEP_MS = { hour: 3_600_000, day: 86_400_000 };

// The axis ends at a round number at or above the largest value.
export function axisMax(values) {
  const top = Math.max(0, ...values.filter((v) => v !== null));
  if (!(top > 0)) return 1;
  const unit = 10 ** Math.floor(Math.log10(top));
  return [1, 2, 4, 5, 10].map((n) => n * unit).find((v) => v >= top * (1 - 1e-9));
}

// One entry for every step from one time to another. A step the server did not
// report has the value null, which is a gap and not a zero.
export function fillSteps(points, fromMs, toMs, step, value) {
  const size = STEP_MS[step];
  const known = new Map((points || []).map((p) => [Math.floor(Date.parse(p.t) / size), p]));
  const out = [];
  for (let i = Math.floor(fromMs / size); i * size < toMs; i += 1) {
    const point = known.get(i) || null;
    // The current hour or day is still filling up, so it is drawn lighter.
    out.push({ t: i * size, point, value: point ? value(point) : null, soFar: (i + 1) * size > toMs });
  }
  return out;
}

// Runs of neighbouring steps that have, or do not have, a value: [first, last].
export function runs(steps, hasValue) {
  const out = [];
  steps.forEach((s, i) => {
    if ((s.value !== null) !== hasValue) return;
    const last = out[out.length - 1];
    if (last && last[1] === i - 1) last[1] = i;
    else out.push([i, i]);
  });
  return out;
}

// The change from one period to the one before, or null if there is none to show.
export function change(now, before) {
  if (!(before > 0) || !Number.isFinite(now)) return null;
  const pct = ((now - before) / before) * 100;
  if (Math.abs(pct) < 0.5) return { direction: 'same', text: 'No change' };
  const size = Math.abs(pct) >= 1000 ? `${(now / before).toFixed(0)}×` : `${Math.abs(pct).toFixed(0)}%`;
  return pct > 0 ? { direction: 'up', text: `▲ ${size}` } : { direction: 'down', text: `▼ ${size}` };
}

// Hours are shown in local time. Days are UTC days, so they are named in UTC.
export function stepName(t, step, short = false) {
  const opts = step === 'day'
    ? { month: 'short', day: 'numeric', timeZone: 'UTC' }
    : { ...(short ? {} : { month: 'short', day: 'numeric' }), hour: '2-digit', minute: '2-digit' };
  return new Date(t).toLocaleString(undefined, opts) + (step === 'day' && !short ? ' (UTC)' : '');
}

function shape(tag, attrs) {
  const node = document.createElementNS(SVG_NS, tag);
  for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, String(v));
  return node;
}

function drawMarks(steps, max, bars) {
  const width = 100 / steps.length;
  const mid = (i) => `${(i + 0.5) * width}%`;
  const y = (v) => HEIGHT - (v / max) * (HEIGHT - 6);
  const marks = [0, 0.5, 1].map((f) => shape('line', { class: 'chart-grid', x1: 0, x2: '100%', y1: y(max * f) - (f ? 0 : 0.5), y2: y(max * f) - (f ? 0 : 0.5) }));
  for (const [a, b] of runs(steps, false)) {
    marks.push(shape('rect', { class: 'chart-gap', x: `${a * width}%`, width: `${(b - a + 1) * width}%`, y: 0, height: HEIGHT }));
  }
  if (bars) {
    steps.forEach((s, i) => {
      if (!(s.value > 0)) return;
      const height = Math.max(2, HEIGHT - y(s.value));
      // The lower corners are cut off by the edge of the drawing.
      marks.push(shape('rect', { class: s.soFar ? 'chart-bar is-so-far' : 'chart-bar', x: `${(i + 0.14) * width}%`, width: `${0.72 * width}%`, y: HEIGHT - height, height: height + 8, rx: 3 }));
    });
    return marks;
  }
  for (const [a, b] of runs(steps, true)) {
    if (a === b) marks.push(shape('circle', { class: steps[a].soFar ? 'chart-dot is-so-far' : 'chart-dot', cx: mid(a), cy: y(steps[a].value), r: 3 }));
    for (let i = a; i < b; i += 1) {
      marks.push(shape('line', { class: steps[i + 1].soFar ? 'chart-line is-so-far' : 'chart-line', x1: mid(i), x2: mid(i + 1), y1: y(steps[i].value), y2: y(steps[i + 1].value) }));
    }
  }
  return marks;
}

// A chart that keeps its place, its open table and the pointer when new data arrives.
// format turns a value into text, and details adds lines for one step.
export function createChart({ title, format, details = () => [] }) {
  let steps = [];
  let step = 'hour';
  let active = -1;

  const svg = shape('svg', { class: 'chart-svg', height: HEIGHT, 'aria-hidden': 'true' });
  const cursor = el('div', { class: 'chart-cursor', hidden: true });
  const tip = el('div', { class: 'chart-tip', hidden: true });
  const plot = el('div', { class: 'chart-plot', tabindex: '0', role: 'img' }, svg, cursor, tip);
  const top = el('span', { class: 'chart-top tabular' });
  const axis = el('div', { class: 'chart-axis tabular' });
  const table = el('div', { ...tableArea(`${title} by time`), class: 'table-wrap chart-table' });
  const node = el('div', { class: 'chart' },
    top, plot, axis,
    el('details', { class: 'chart-data' }, el('summary', null, 'Show as table'), table),
  );

  const describe = (s) => {
    if (!s.point) return ['No data'];
    return [s.value === null ? 'Nothing measured' : format(s.value), ...details(s.point), ...(s.soFar ? ['so far'] : [])];
  };

  function show(i) {
    active = steps.length === 0 ? -1 : Math.max(-1, Math.min(steps.length - 1, i));
    cursor.hidden = active < 0;
    tip.hidden = active < 0;
    if (active < 0) return;
    const at = ((active + 0.5) / steps.length) * 100;
    cursor.style.left = `${at}%`;
    tip.style.left = `${at}%`;
    tip.style.transform = `translateX(${-at}%)`;
    const [first, ...rest] = describe(steps[active]);
    clearAndAppend(tip, el('strong', null, first), rest.map((line) => el('span', null, line)), el('span', { class: 'muted' }, stepName(steps[active].t, step)));
  }

  plot.addEventListener('pointermove', (ev) => {
    const box = plot.getBoundingClientRect();
    if (box.width > 0) show(Math.floor(((ev.clientX - box.left) / box.width) * steps.length));
  });
  plot.addEventListener('pointerleave', () => show(-1));
  plot.addEventListener('blur', () => show(-1));
  plot.addEventListener('focus', () => { if (active < 0 && plot.matches(':focus-visible')) show(steps.length - 1); });
  plot.addEventListener('keydown', (ev) => {
    const to = { ArrowLeft: Math.max(0, active - 1), ArrowRight: active + 1, Home: 0, End: steps.length - 1 }[ev.key];
    if (to === undefined || steps.length === 0) return;
    ev.preventDefault();
    show(to);
  });

  function update(nextSteps, nextStep) {
    steps = nextSteps;
    step = nextStep;
    const values = steps.map((s) => s.value);
    const max = axisMax(values);
    const known = values.filter((v) => v !== null);
    top.textContent = known.some((v) => v > 0) ? format(max) : '';
    svg.replaceChildren(...drawMarks(steps, max, steps.length <= MAX_BARS));
    plot.setAttribute('aria-label', known.length === 0
      ? `${title}: no data`
      : `${title} by ${step}, highest ${format(Math.max(...known))}. Use the arrow keys, or the table below.`);
    const ends = steps.length > 1 ? [steps[0], steps[Math.floor(steps.length / 2)], steps[steps.length - 1]] : steps;
    clearAndAppend(axis, ends.map((s) => el('span', null, stepName(s.t, step, steps.length <= 25))));
    clearAndAppend(table, el('table', { class: 'data-table' },
      el('thead', null, el('tr', null, el('th', { scope: 'col' }, step === 'day' ? 'Day' : 'Hour'), el('th', { scope: 'col' }, title))),
      el('tbody', null, steps.map((s) => el('tr', null,
        el('td', null, stepName(s.t, step)),
        el('td', { class: 'tabular' }, describe(s).join(' · ')),
      ))),
    ));
    if (active >= 0) show(active);
  }
  return { node, update };
}
