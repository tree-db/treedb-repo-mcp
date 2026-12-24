import { readdirSync, readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { act } from 'react';
import { createRoot } from 'react-dom/client';
import { expect, test, vi } from 'vitest';
import { holdFocusIn } from '../src/shared/page';
import { ErrorState, Skeleton } from '../src/shared/parts';
import { VALID_VIEWS, viewHeading } from '../src/shell/state';

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

const src = resolve(import.meta.dirname, '../src');
const sources = readdirSync(src, { recursive: true, encoding: 'utf8' }).filter((f) => f.endsWith('.tsx'));
const cssFiles = readdirSync(src, { recursive: true, encoding: 'utf8' }).filter((f) => f.endsWith('.css'));
const read = (file: string) => readFileSync(resolve(src, file), 'utf8');
const lineOf = (text: string, index: number) => text.slice(0, index).split('\n').length;

test('ErrorState says what went wrong and retries on click', async () => {
  const again = vi.fn();
  const box = document.createElement('div');
  document.body.appendChild(box);
  const root = createRoot(box);
  await act(async () => { root.render(<ErrorState message="the store is down" retry={again} />); });
  const alert = box.querySelector('[role="alert"]')!;
  expect(alert.textContent).toContain('the store is down');
  const button = alert.querySelector('button')!;
  expect(button.textContent).toBe('Retry');
  await act(async () => { button.click(); });
  expect(again).toHaveBeenCalledTimes(1);
  await act(async () => { root.unmount(); });
  box.remove();
});

test('Skeleton renders loading rows', async () => {
  const box = document.createElement('div');
  document.body.appendChild(box);
  const root = createRoot(box);
  await act(async () => { root.render(<Skeleton rows={3} />); });
  expect(box.querySelectorAll('[aria-label="Loading"] > .skeleton-row')).toHaveLength(3);
  await act(async () => { root.unmount(); });
  box.remove();
});

test('holdFocusIn restores focus to table or container only when the focused control disappears', () => {
  document.body.innerHTML = '<div id="host" tabindex="-1"><div class="table-wrap" tabindex="0" aria-label="Rows"><button id="gone">x</button></div></div><button id="elsewhere">y</button>';
  const host = document.getElementById('host') as HTMLElement;
  const table = host.querySelector('.table-wrap') as HTMLElement;
  const gone = document.getElementById('gone') as HTMLButtonElement;
  const elsewhere = document.getElementById('elsewhere') as HTMLButtonElement;

  gone.focus();
  const restore = holdFocusIn(host);
  gone.remove();
  restore();
  expect(document.activeElement).toBe(table);

  elsewhere.focus();
  const restoreElsewhere = holdFocusIn(host);
  table.remove();
  restoreElsewhere();
  expect(document.activeElement).toBe(elsewhere);
});

test('no text in dashboard CSS is smaller than 0.75rem', () => {
  expect(cssFiles.length).toBeGreaterThanOrEqual(12);
  for (const file of cssFiles) {
    const css = read(file);
    for (const m of css.matchAll(/font(?:-size)?:[^;}]*?(?<![\d.])(\d*\.?\d+)rem/g)) {
      expect(Number(m[1]), `${file}:${lineOf(css, m.index ?? 0)} ${m[0]}`).toBeGreaterThanOrEqual(0.75);
    }
  }
});

test('the SPA shell has one heading and it names each view uniquely', () => {
  const shellSrc = read('shell/AppShell.tsx');
  expect(shellSrc.match(/<h1\b/g)).toHaveLength(1);
  const names = VALID_VIEWS.map((view) => viewHeading({ view }));
  names.push(viewHeading({ view: 'telemetry', subview: 'traces' }));
  expect(new Set(names).size).toBe(VALID_VIEWS.length + 1);
  expect(names).not.toContain('Control Plane');
  expect(names.at(-1)).toBe('Traces');
});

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
