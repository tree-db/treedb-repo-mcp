import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, readdirSync } from 'node:fs';

import { clearAndAppend, tableArea } from '../components.js';
import { VALID_VIEWS, viewHeading } from '../state.js';

const app = new URL('../', import.meta.url);
const read = (path) => readFileSync(new URL(path, app), 'utf8');
const inViews = (ext) => readdirSync(new URL('views/', app)).filter((f) => f.endsWith(ext)).map((f) => `views/${f}`);
const lineOf = (text, index) => text.slice(0, index).split('\n').length;

test('every table header says it heads a column, and every table area has its own name', () => {
  let headers = 0;
  for (const file of inViews('.js')) {
    const src = read(file);
    for (const m of src.matchAll(/el\('th',.{0,20}/g)) {
      headers++;
      assert.match(m[0], /^el\('th', \{ scope: 'col'/, `${file}:${lineOf(src, m.index)}`);
    }
    assert.doesNotMatch(src, /el\('div', \{ class: 'table-wrap/, `${file}: use tableArea()`);
    const names = [...src.matchAll(/tableArea\('([^']+)'\)/g)].map((m) => m[1]);
    assert.equal(new Set(names).size, names.length, `${file}: ${names}`);
  }
  assert.ok(headers > 100, `found only ${headers} headers`);
});

test('no text is smaller than 0.75rem', () => {
  for (const file of ['app.css', ...inViews('.css')]) {
    const css = read(file);
    for (const m of css.matchAll(/font(?:-size)?:[^;}]*?(?<![\d.])(\d*\.?\d+)rem/g)) {
      assert.ok(Number(m[1]) >= 0.75, `${file}:${lineOf(css, m.index)} ${m[0]}`);
    }
  }
});

test('the page has one heading, and it names each view', () => {
  assert.equal(read('index.html').match(/<h1\b/g).length, 1);
  const names = VALID_VIEWS.map((view) => viewHeading({ view }));
  names.push(viewHeading({ view: 'telemetry', subview: 'traces' }));
  assert.equal(new Set(names).size, VALID_VIEWS.length + 1);
  assert.ok(!names.includes('Control Plane'), String(names));
  assert.equal(names.at(-1), 'Traces');
});

test('a refresh keeps a table scrolled and focused', () => {
  const saved = [globalThis.document, globalThis.Node];
  class Area {
    constructor(label) { this.label = label; this.scrollLeft = 0; }
    getAttribute() { return this.label; }
    focus() { document.activeElement = this; }
  }
  globalThis.Node = Area;
  globalThis.document = { activeElement: null };
  try {
    assert.equal(tableArea('Traces').tabindex, '0');
    let nodes = [];
    const box = { querySelectorAll: () => nodes, replaceChildren: (...next) => { nodes = next; } };
    const old = new Area('Traces');
    clearAndAppend(box, old, new Area('Clients'));
    old.scrollLeft = 120;
    old.focus();
    const [clients, traces] = [new Area('Clients'), new Area('Traces')];
    clearAndAppend(box, clients, traces);
    assert.equal(traces.scrollLeft, 120);
    assert.equal(clients.scrollLeft, 0);
    assert.equal(document.activeElement, traces);
  } finally {
    [globalThis.document, globalThis.Node] = saved;
  }
});
