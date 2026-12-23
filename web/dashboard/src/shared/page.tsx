// Puts a React page into the dashboard's frame (internal/dashboard/app/shell.js). The frame
// decides when to refresh and shows how that went, the same way as for the older pages.
import { Component, createContext, type ComponentType, type ReactNode, useContext } from 'react';
import { flushSync } from 'react-dom';
import { createRoot, type Root } from 'react-dom/client';
import { ErrorState } from './parts';

export interface Place { subview?: string; params?: Record<string, string>; anchor?: string; window?: string; repo?: string; search?: string }

// What the frame gives to every page. Each refresh brings a new one.
export interface Frame {
  root: HTMLElement;
  state: { repo: string; window: string; search?: string; subview?: string; params?: Record<string, string>; overview?: any };
  api: {
    get(path: string, opts?: { signal?: AbortSignal }): Promise<any>;
    post(path: string, body: unknown): Promise<any>;
    del(path: string): Promise<any>;
    batch(requests: { id: string; path: string }[], opts?: { signal?: AbortSignal }): Promise<{ results: Record<string, any> }>;
  };
  ui: {
    navigate(view: string, place?: Place): void;
    setSubview(subview: string): void;
    refresh(): void;
    refreshOverview(): Promise<unknown>; // the numbers in the frame
    emitToast(text: string, tone?: string): void;
    // Puts the chosen step of an open trace in the address, without a refresh. False when another place is open.
    setTraceParams(trace: string, params: Record<string, string>): boolean;
    setSearchSummary(shown: number, total: number | string | null, unit?: string): void;
  };
}

export interface Loaded<D> { key: string; frame: Frame; data: D }

export interface Loading<D> {
  signal?: AbortSignal;
  before: Frame; // the one of the refresh before this, or of the mount
  readonly shown: Loaded<D> | null; // what is on the page now, also later while loading
  show(data: D): void; // for a page that asks more than once: what it has so far
}

export interface PageProps<D> {
  loaded: Loaded<D> | null; // the newest answer
  stale: boolean; // that answer is for another address, and the right one is on its way
  failure: Error | null; // nothing could be loaded for the address
  // Newer data for the same address. An answer still on its way is older, and is dropped unless
  // `part` says that this is only a part of it; `load` then has to keep that part. A part is also
  // taken while another address is on its way.
  replace(from: Loaded<D>, data: D, part?: boolean): void;
}

interface Options<D> {
  id: string;
  title: string;
  searchPlaceholder?: string;
  Page: ComponentType<PageProps<D>>;
  // Names what the address asks for. Answers with the same name replace each other.
  keyOf(frame: Frame): string;
  load(frame: Frame, loading: Loading<D>): Promise<D | Elsewhere>;
  // For a page that uses the search field above it: does a new text ask the server, or only choose from what is there?
  searches?(frame: Frame): boolean;
}

// The answer of load when the page should go to another address instead.
export class Elsewhere {
  constructor(readonly go: () => void) {}
}

type State<D> = Pick<PageProps<D>, 'loaded' | 'failure' | 'replace'> & { frame: Frame; key: string }

// An address without its search text.
export function withoutSearch(path: string) {
  const [start, query] = path.split('?');
  const params = new URLSearchParams(query);
  params.delete('q');
  return `${start}?${params}`;
}

const SEARCH_DELAY = 200;
const FrameContext = createContext<Frame | null>(null);
export const useFrame = () => useContext(FrameContext)!;

// A mistake in a page must not leave it empty. The next refresh tries again.
class Guard extends Component<{ state: unknown; retry: () => void; children: ReactNode }, { error: Error | null }> {
  state = { error: null as Error | null };
  static getDerivedStateFromError(error: Error) { return { error }; }
  componentDidUpdate(before: { state: unknown }) {
    if (this.state.error && before.state !== this.props.state) this.setState({ error: null });
  }
  render() {
    return this.state.error ? <ErrorState message={this.state.error.message} retry={this.props.retry} /> : this.props.children;
  }
}

export function definePage<D>({ id, title, searchPlaceholder, Page, keyOf, load, searches }: Options<D>) {
  let host: HTMLElement;
  let root: Root | null = null;
  let state: State<D>;
  let asked: Frame; // the one of the newest refresh; the page can already show another search text
  let turn = 0; // the newest request; older answers are ignored
  let asking = new AbortController(); // stops that request when nobody waits for it any more
  let typing: ReturnType<typeof setTimeout> | undefined;

  // What has the focus can go away, or into a tab that is not shown. The function that this gives
  // back then puts the focus on its table, or else on the page.
  function holdFocus() {
    const at = host;
    const held = document.activeElement as HTMLElement;
    if (!at.contains(held)) return () => {};
    const area = held.closest('.table-wrap')?.getAttribute('aria-label');
    const gone = (node: HTMLElement | null): boolean => node !== at && (!node || node.style.display === 'none' || gone(node.parentElement));
    return () => {
      if (!at.isConnected || !gone(held) || ![held, document.body].includes(document.activeElement as HTMLElement)) return;
      const near = [...at.querySelectorAll<HTMLElement>('.table-wrap')].find((node) => node.getAttribute('aria-label') === area && !gone(node));
      (near || at).focus({ preventScroll: true });
    };
  }

  function draw(patch: Partial<State<D>>) {
    state = { ...state, ...patch };
    const { frame, key, loaded, failure, replace } = state;
    const keepFocus = holdFocus();
    // The frame expects the page to be there when this returns, for example to scroll to a part of it.
    flushSync(() => root!.render(
      <FrameContext value={frame}>
        <Guard state={state} retry={() => frame.ui.refresh()}>
          <Page loaded={loaded} failure={failure} stale={loaded !== null && loaded.key !== key} replace={replace} />
        </Guard>
      </FrameContext>,
    ));
    keepFocus();
  }

  const page = {
    id,
    title,
    searchPlaceholder,
    mount(frame: Frame) {
      host = document.createElement('div');
      host.tabIndex = -1;
      // A button can also change a part of the page on its own.
      host.addEventListener('click', () => setTimeout(holdFocus()), true);
      frame.root.replaceChildren(host);
      const mounted = root = createRoot(host);
      const replace = (from: Loaded<D>, data: D, part = false) => {
        if (root !== mounted || from.key !== (part ? state.loaded?.key : state.key)) return; // the page was left, or shows another address
        if (!part) {
          turn += 1;
          asking.abort();
        }
        draw({ loaded: { key: from.key, frame: state.frame, data }, failure: null });
      };
      state = { frame, key: keyOf(frame), loaded: null, failure: null, replace };
      asked = frame;
      draw({});
    },
    async refresh(frame: Frame, stop?: AbortSignal) {
      clearTimeout(typing);
      if (!root) return; // the page was left
      const mine = ++turn;
      asking.abort();
      const own = asking = new AbortController();
      const { signal } = own;
      if (stop?.aborted) own.abort();
      stop?.addEventListener('abort', () => own.abort(), { signal });
      const key = keyOf(frame);
      const before = asked;
      asked = frame;
      draw({ frame, key });
      const current = () => root !== null && turn === mine && !signal.aborted;
      const show = (data: D) => { if (current()) draw({ loaded: { key, frame, data }, failure: null }); };
      try {
        const data = await load(frame, { signal, before, get shown() { return state.loaded; }, show });
        if (!(data instanceof Elsewhere)) show(data);
        else if (current()) data.go();
      } catch (err) {
        if (!current()) return;
        if (state.loaded?.key === key && !state.failure) throw err; // keep the data; the frame says that the refresh failed
        draw({ failure: err as Error });
      }
    },
    // Shows another address for which nothing has to be loaded.
    look(frame: Frame) { if (root) draw({ frame, key: keyOf(frame) }); },
    // The frame's first overview can come after the page was drawn. It says what may be changed, and names the
    // projects. When it also changes what has to be loaded, that is up to the page.
    onOverview(frame: Frame) { if (root && keyOf(frame) === state.key) draw({ frame }); },
    // The frame does not refresh when only the search text changes. It is not asked to, because
    // it would first wait for a refresh that is under way.
    onSearch(frame: Frame) {
      clearTimeout(typing);
      if (!root || !searches) return;
      page.look(frame);
      if (!searches(frame)) return;
      typing = setTimeout(() => {
        page.refresh(frame).catch((err: Error) => frame.ui.emitToast(`Search failed: ${err.message}`, 'danger'));
      }, SEARCH_DELAY);
    },
    unmount() {
      clearTimeout(typing);
      const left = root;
      root = null;
      left?.unmount();
      turn += 1;
      asking.abort();
    },
  };
  return page;
}
