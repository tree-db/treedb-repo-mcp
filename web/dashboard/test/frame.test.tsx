import { readdirSync, readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { expect, test, vi } from 'vitest';
import * as components from '@app/components.js';

const { clearAndAppend, el, errorState, skeletonRows }: Record<string, (...args: any[]) => any> = components;

// The frame around the pages is made without React.
test('el makes an element with its attributes, listeners and children', () => {
  const click = vi.fn();
  const node: HTMLElement = el('a', { class: 'one two', href: '/x', 'aria-label': 'X', hidden: true, title: null, rel: false, dataset: { kind: 'k', none: null }, onClick: click },
    'text', 7, [el('b', null, 'bold'), null, false, undefined], '<i>x</i>');
  expect(node.outerHTML).toBe('<a class="one two" href="/x" aria-label="X" hidden="" data-kind="k">text7<b>bold</b>&lt;i&gt;x&lt;/i&gt;</a>');
  expect(el('p', { text: 'only text' }).textContent).toBe('only text');
  expect(click).not.toHaveBeenCalled();
  node.dispatchEvent(new Event('click'));
  expect(click).toHaveBeenCalledTimes(1);
});

test('the error of the frame says what went wrong, and tries again', () => {
  const again = vi.fn();
  const box: HTMLElement = errorState('the store is down', again);
  expect(box.getAttribute('role')).toBe('alert');
  expect(box.textContent).toContain('the store is down');
  const button = box.querySelector('button')!;
  expect(button.textContent).toBe('Retry');
  button.click();
  expect(again).toHaveBeenCalledTimes(1);
  expect(errorState('x').querySelector('button')).toBe(null);
});

test('the frame shows that a page is loading, and replaces it', () => {
  const root = document.createElement('main');
  clearAndAppend(root, skeletonRows(3));
  expect(root.querySelectorAll('[aria-label="Loading"] > .skeleton-row')).toHaveLength(3);
  clearAndAppend(root, 'text', [null, el('b', null, 'x')]);
  expect(root.innerHTML).toBe('text<b>x</b>');
});

const src = resolve(import.meta.dirname, '../src');
const sources = readdirSync(src, { recursive: true, encoding: 'utf8' }).filter((f) => f.endsWith('.tsx'));
const read = (file: string) => readFileSync(resolve(src, file), 'utf8');

test('the tables of a page have names of their own', () => {
  const pages = new Map<string, string[]>();
  for (const file of sources.filter((f) => f.startsWith('pages'))) {
    const page = file.split(/[\\/.]/)[1]; // pages/repos.tsx and pages/repos/list.tsx
    pages.set(page, [...(pages.get(page) || []), ...[...read(file).matchAll(/<TableArea label="([^"]+)"/g)].map((m) => m[1])]);
  }
  expect([...pages.values()].flat().length).toBeGreaterThan(15);
  for (const [page, names] of pages) expect(names, page).toEqual([...new Set(names)]);
});

test('every table header says that it heads a column or a row', () => {
  let headers = 0;
  for (const file of sources) {
    for (const [tag] of read(file).matchAll(/<th\b[^>]*/g)) {
      headers += 1;
      expect(tag, file).toMatch(/ scope="(col|row)"/);
    }
  }
  expect(headers).toBeGreaterThan(50);
});
