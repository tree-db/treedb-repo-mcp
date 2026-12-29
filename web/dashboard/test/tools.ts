// What the tests of the pages share: a page inside a stand-in for the dashboard's frame.
import { afterEach, beforeEach, expect, vi } from 'vitest';
import type { Frame, Place } from '../src/shared/page';

export const later = () => {
  let done!: (v: unknown) => void;
  let fail!: (e: Error) => void;
  const promise = new Promise((yes, no) => { done = yes; fail = no; });
  return { promise, done, fail };
};
export const tick = () => new Promise((r) => setTimeout(r));

interface Page { mount(frame: Frame): void; refresh(frame: Frame, signal?: AbortSignal): Promise<void>; unmount(): void }

// Mounts the page before each test, and fails when React reports a mistake, such as two rows with the same key.
export function inFrame(page: Page, state: Partial<Frame['state']> = {}) {
  const t = {
    frame: null as unknown as Frame,
    api: { get: vi.fn(), post: vi.fn(), del: vi.fn(), batch: vi.fn() },
    ui: {
      navigate: vi.fn(),
      patchRoute: vi.fn(),
      setSubview: vi.fn(),
      setSearch: vi.fn(),
      refresh: vi.fn(),
      emitToast: vi.fn(),
      setSearchSummary: vi.fn(),
      setTraceParams: vi.fn(),
      refreshOverview: vi.fn(async () => {}),
    },
    log: null as unknown as ReturnType<typeof vi.spyOn>,
    root: () => t.frame.root,
    $: <E extends HTMLElement = HTMLElement>(css: string) => t.root().querySelector<E>(css)!,
    $$: (css: string) => [...t.root().querySelectorAll<HTMLElement>(css)],
    texts: (css: string) => t.$$(css).map((node) => node.textContent),
    button: (name: string) => t.$$('button').find((b) => b.textContent === name) as HTMLButtonElement,
    // Another address, as the frame gives it to the page.
    at: (change: Partial<Frame['state']>) => { t.frame = { ...t.frame, state: { ...t.frame.state, ...change } }; return t.frame; },
  };
  beforeEach(() => {
    t.log = vi.spyOn(console, 'error');
    document.body.innerHTML = '<a id="elsewhere" href="#x">x</a><main></main>';
    for (const f of [...Object.values(t.api), ...Object.values(t.ui)]) f.mockReset();
    t.ui.refreshOverview.mockImplementation(async () => {});
    t.ui.setSearch.mockImplementation((q: string) => {
      t.frame = { ...t.frame, state: { ...t.frame.state, search: String(q ?? '') } };
    });
    t.ui.patchRoute.mockImplementation((view: string, updater: (current: Frame['state']) => Place | null | void) => {
      const current: Frame['state'] = {
        ...t.frame.state,
        params: { ...(t.frame.state.params || {}) },
      };
      const next = updater(current);
      if (!next) return;
      const updatedState: Frame['state'] = {
        ...t.frame.state,
        params: next.params ? { ...next.params } : {},
      };
      if (next.repo !== undefined) updatedState.repo = next.repo;
      if (next.window !== undefined) updatedState.window = next.window;
      if (next.search !== undefined) updatedState.search = next.search;
      if (next.subview !== undefined) updatedState.subview = next.subview;
      t.frame = { ...t.frame, state: updatedState };
      t.ui.navigate(view, next);
    });
    t.frame = { root: document.querySelector('main')!, state: { repo: '', window: '7d', search: '', params: {}, ...state }, api: t.api, ui: t.ui } as unknown as Frame;
    page.mount(t.frame);
  });
  afterEach(() => {
    page.unmount();
    const reported = t.log.mock.calls;
    t.log.mockRestore();
    expect(reported).toEqual([]);
  });
  return t;
}
