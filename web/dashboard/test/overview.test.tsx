// The frame's first overview can come after a page was drawn. What the page then does on its own uses it as well.
import { expect, test, vi } from 'vitest';
import compute from '../src/pages/compute';
import knowledge from '../src/pages/knowledge';
import messages from '../src/pages/messages';
import repos from '../src/pages/repos';
import telemetry from '../src/pages/telemetry';
import type { Frame } from '../src/shared/page';
import { tick } from './tools';

const PAGES = [
  { page: compute, state: {}, filter: '.lease-filter-input' },
  { page: knowledge, state: {}, filter: '[data-kb-filter=kind]' },
  { page: messages, state: {}, filter: '#msgPriorityFilter' },
  { page: repos, state: { subview: 'reviews' }, filter: '#autoReviewStatusFilter' },
  { page: telemetry, state: { subview: 'calls' }, filter: '[type=submit]' },
];

test.each(PAGES)('$page.title', async ({ page, state, filter }) => {
  document.body.innerHTML = '<main></main>';
  const root = document.querySelector('main')!;
  const answers = () => ({ get: vi.fn(async () => ({})), batch: vi.fn(async (asked: { id: string }[]) => ({ results: Object.fromEntries(asked.map(({ id }) => [id, { status: 200, body: {} }])) })), post: vi.fn(), del: vi.fn() });
  const ui = { navigate: vi.fn(), setSubview: vi.fn(), refresh: vi.fn(), emitToast: vi.fn(), setSearchSummary: vi.fn(), setTraceParams: vi.fn(), refreshOverview: vi.fn(async () => {}) };
  const frame = (api: object, overview: object | null) => ({ root, state: { repo: '', window: '7d', search: '', params: {}, overview, ...state }, api, ui }) as unknown as Frame;
  const [first, second] = [answers(), answers()];
  page.mount(frame(first, null));
  await page.refresh(frame(first, null));
  const calls = (api: typeof first) => api.get.mock.calls.length + api.batch.mock.calls.length;
  const before = calls(first);
  ui.setSearchSummary.mockClear();
  page.onOverview(frame(second, { allow_repo_admin: true }));
  expect([calls(first), calls(second)]).toEqual([before, 0]);
  expect(ui.setSearchSummary).toHaveBeenCalled(); // it was drawn again
  const field = root.querySelector<HTMLInputElement | HTMLSelectElement>(filter)!;
  field.value = field instanceof HTMLSelectElement ? field.options[1].value : 'other';
  field.dispatchEvent(new Event('change', { bubbles: true }));
  if (field.type === 'submit') field.click();
  await tick();
  expect([calls(first), calls(second) > 0]).toEqual([before, true]);
  page.unmount();
});
