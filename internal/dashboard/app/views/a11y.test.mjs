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

test('a refresh keeps the focus on the same control of the same row', () => {
  const saved = [globalThis.document, globalThis.Node, globalThis.innerHeight];
  class Fake {
    constructor(tagName, dataset = {}, children = []) {
      Object.assign(this, { tagName, dataset, children, scrollLeft: 0 });
      for (const c of children) c.parent = this;
    }
    all() { return this.children.flatMap((c) => [c, ...c.all()]); }
    querySelectorAll(sel) { return this.all().filter((n) => (sel === 'pre' ? n.tagName === 'PRE' : ['BUTTON', 'PRE'].includes(n.tagName))); }
    contains(node) { return node === this || this.all().includes(node); }
    closest(sel) { return this.tagName === (sel === 'tr' ? 'TR' : 'DIV') ? this : this.parent?.closest(sel); }
    getAttribute(name) { return name === 'aria-label' && this.tagName === 'DIV' ? 'Calls' : null; }
    focus() { if (!this.disabled) document.activeElement = this; }
    getBoundingClientRect() {
      const { top = 0, left = 0 } = this;
      return { top, bottom: top + 20, left, right: left + (this.tagName === 'DIV' ? 300 : 40) };
    }
    scrollIntoView() { this.revealed = true; }
  }
  const row = (id) => new Fake('TR', { row: id }, [new Fake('BUTTON', { tool: 'search' }), new Fake('BUTTON', { toggleEvent: id }), new Fake('BUTTON')]);
  const table = (...ids) => new Fake('DIV', {}, ids.map(row));
  globalThis.Node = Fake;
  globalThis.document = { activeElement: null, querySelector: () => null };
  globalThis.innerHeight = 600;
  try {
    let area = table('a', 'b');
    const box = { querySelectorAll: () => [area], contains: (node) => area.contains(node), replaceChildren: (next) => { area = next; } };
    for (const control of [0, 1]) {
      clearAndAppend(box, table('a', 'b'));
      area.children[1].children[control].focus();
      clearAndAppend(box, table('new', 'a', 'b'));
      assert.equal(document.activeElement, area.children[2].children[control]);
    }
    // A button like it in another row would act on something else.
    for (const [control, next, why] of [[0, ['new'], 'the row is gone'], [1, ['new'], 'the row is gone'], [2, ['a', 'b'], 'the button does not say what it acts on'], [1, ['b', 'b'], 'two rows fit']]) {
      clearAndAppend(box, table('a', 'b'));
      area.children[1].children[control].focus();
      clearAndAppend(box, table(...next));
      assert.equal(document.activeElement, area, why);
    }
    clearAndAppend(box, table('a'));
    area.children[0].children[0].focus();
    clearAndAppend(box, table('new'));
    assert.equal(document.activeElement, area, 'a new row that shares only the tool is another row');

    // Other controls of the row may come and go.
    const review = (id, trace) => new Fake('TR', { row: id }, [new Fake('BUTTON', { pr: '7' }), new Fake('BUTTON', { trace })]);
    clearAndAppend(box, new Fake('DIV', {}, [review('r1', 't1')]));
    area.children[0].children[0].focus();
    clearAndAppend(box, new Fake('DIV', {}, [review('r2', 't1'), review('r1', 't2')]));
    assert.equal(document.activeElement, area.children[1].children[0]);
    clearAndAppend(box, new Fake('DIV', {}, [review(undefined, 't1')]));
    area.children[0].children[0].focus();
    clearAndAppend(box, new Fake('DIV', {}, [review(undefined, 't1')]));
    assert.equal(document.activeElement, area, 'a row without a name is not guessed');

    // A payload stays where it was scrolled to, and keeps the focus.
    const call = (id) => new Fake('TR', { row: id }, [new Fake('PRE', { payload: 'arguments' }), new Fake('PRE', { payload: 'response' })]);
    clearAndAppend(box, new Fake('DIV', {}, [call('a')]));
    area.children[0].children[1].scrollTop = 200;
    area.children[0].children[1].focus();
    const calls = new Fake('DIV', {}, [call('new'), call('A')]);
    Object.assign(calls.children[1].children[1], { scrollHeight: 900, clientHeight: 280 });
    clearAndAppend(box, calls);
    assert.equal(document.activeElement, area.children[1].children[1], 'also when only the case of the name changed');
    assert.deepEqual(area.all().filter((n) => n.tagName === 'PRE').map((n) => n.tabIndex), [undefined, undefined, undefined, 0]);
    assert.deepEqual(area.all().filter((n) => n.tagName === 'PRE').map((n) => n.scrollTop), [0, 0, 0, 200]);

    // A control that is disabled now cannot have the focus.
    clearAndAppend(box, table('a'));
    area.children[0].children[1].focus();
    const busy = table('a');
    busy.children[0].children[1].disabled = true;
    clearAndAppend(box, busy);
    assert.equal(document.activeElement, area);

    // A control that new rows push out of the window comes back into view. One that
    // the user had scrolled away from does not pull the page back.
    let header = 60;
    document.querySelector = () => ({ getBoundingClientRect: () => ({ bottom: header }) });
    for (const [before, after, revealed, bottom = 60] of [[100, 900, true], [100, 30, true], [100, 300, undefined], [900, 1200, undefined], [100, -500, true, -800]]) {
      header = bottom;
      clearAndAppend(box, table('a'));
      area.children[0].children[1].top = before;
      area.children[0].children[1].focus();
      const next = table('new', 'a');
      next.children[1].children[1].top = after;
      clearAndAppend(box, next);
      assert.equal(document.activeElement.revealed, revealed, `${before} -> ${after}`);
    }
    // The table comes into view when it has the focus itself or gets it.
    header = 60;
    for (const [next, focus] of [['a', (t) => t], ['gone', (t) => t.children[0].children[1]]]) {
      clearAndAppend(box, table('a'));
      focus(area).focus();
      focus(area).top = 100;
      const lower = table(next);
      lower.top = 900;
      clearAndAppend(box, lower);
      assert.equal(document.activeElement, area);
      assert.equal(area.revealed, true);
    }
    // The same sideways, when a refresh changes the width of the columns.
    header = 0;
    for (const [before, after, revealed] of [[100, 400, true], [100, -60, true], [100, 200, undefined], [400, 500, undefined]]) {
      clearAndAppend(box, table('a'));
      area.children[0].children[1].left = before;
      area.children[0].children[1].focus();
      const next = table('a');
      next.children[0].children[1].left = after;
      clearAndAppend(box, next);
      assert.equal(document.activeElement.revealed, revealed, `sideways ${before} -> ${after}`);
    }
  } finally {
    [globalThis.document, globalThis.Node, globalThis.innerHeight] = saved;
  }
});

test('a refresh keeps a table scrolled and focused', () => {
  const saved = [globalThis.document, globalThis.Node];
  class Area {
    constructor(label) { this.label = label; this.scrollLeft = 0; }
    getAttribute() { return this.label; }
    querySelectorAll() { return []; }
    contains(node) { return node === this; }
    closest(sel) { return sel === '.table-wrap' ? this : null; }
    getBoundingClientRect() { return { top: 0, bottom: 0, left: 0, right: 0 }; }
    focus() { document.activeElement = this; }
  }
  globalThis.Node = Area;
  globalThis.document = { activeElement: null, querySelector: () => null };
  try {
    assert.equal(tableArea('Traces').tabindex, '0');
    let nodes = [];
    const box = new Area(null);
    Object.assign(box, {
      querySelectorAll: () => nodes,
      contains: (node) => node === box || nodes.includes(node),
      replaceChildren: (...next) => { nodes = next; },
    });
    const old = new Area('Traces');
    clearAndAppend(box, old, new Area('Clients'));
    old.scrollLeft = 120;
    old.focus();
    const [clients, traces] = [new Area('Clients'), new Area('Traces')];
    clearAndAppend(box, clients, traces);
    assert.equal(traces.scrollLeft, 120);
    assert.equal(clients.scrollLeft, 0);
    assert.equal(document.activeElement, traces);
    // Without the table, the focus stays with the part of the page that held it.
    clearAndAppend(box, clients);
    assert.equal(document.activeElement, box);
    assert.equal(box.tabIndex, -1);
  } finally {
    [globalThis.document, globalThis.Node] = saved;
  }
});
