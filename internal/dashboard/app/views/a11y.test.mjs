import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, readdirSync } from 'node:fs';

import { clearAndAppend } from '../components.js';
import { VALID_VIEWS, viewHeading } from '../state.js';

const app = new URL('../', import.meta.url);
const read = (path) => readFileSync(new URL(path, app), 'utf8');
const inViews = (ext) => readdirSync(new URL('views/', app)).filter((f) => f.endsWith(ext)).map((f) => `views/${f}`);
const lineOf = (text, index) => text.slice(0, index).split('\n').length;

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

test('what replaces a control with the focus leaves the focus in the same place of the page', () => {
  const saved = [globalThis.document, globalThis.Node];
  class Box {
    constructor(...nodes) { this.nodes = nodes; }
    contains(node) { return node === this || this.nodes.includes(node); }
    replaceChildren(...nodes) { this.nodes = nodes; }
    getAttribute() { return null; }
    focus() { document.activeElement = this; }
  }
  globalThis.Node = Box;
  globalThis.document = { activeElement: null };
  try {
    const [old, next, elsewhere] = [new Box(), new Box(), new Box()];
    const box = new Box(old);
    old.focus();
    clearAndAppend(box, next);
    assert.deepEqual(box.nodes, [next]);
    assert.equal(document.activeElement, box);
    assert.equal(box.tabIndex, -1);
    elsewhere.focus();
    clearAndAppend(box, old);
    assert.equal(document.activeElement, elsewhere);
  } finally {
    [globalThis.document, globalThis.Node] = saved;
  }
});
