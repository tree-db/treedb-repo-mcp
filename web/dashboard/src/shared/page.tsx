// Puts a React page into the dashboard's frame (internal/dashboard/app/shell.js). The frame
// decides when to refresh and shows how that went, the same way as for the older pages.
import { Component, createContext, type ComponentType, type ReactNode, useContext } from 'react';
import { flushSync } from 'react-dom';
import { createRoot, type Root } from 'react-dom/client';
import { ErrorState } from './parts';

export interface Place { subview?: string; params?: Record<string, string>; anchor?: string; window?: string; repo?: string }

// What the frame gives to every page. Each refresh brings a new one.
export interface Frame {
  root: HTMLElement;
  state: { repo: string; window: string; params?: Record<string, string> };
  api: {
    get(path: string, opts?: { signal?: AbortSignal }): Promise<any>;
    post(path: string, body: unknown): Promise<any>;
  };
  ui: {
    navigate(view: string, place?: Place): void;
    refresh(): void;
    emitToast(text: string, tone?: string): void;
  };
}

export interface Loaded<D> { key: string; frame: Frame; data: D }

export interface PageProps<D> {
  loaded: Loaded<D> | null; // the newest answer
  stale: boolean; // that answer is for another address, and the right one is on its way
  failure: Error | null; // nothing could be loaded for the address
  replace(from: Loaded<D>, data: D): void; // newer data for the same address
}

interface Options<D> {
  id: string;
  title: string;
  searchPlaceholder?: string;
  Page: ComponentType<PageProps<D>>;
  // Names what the address asks for. Answers with the same name replace each other.
  keyOf(frame: Frame): string;
  // Undefined when it went to another address instead.
  load(frame: Frame, signal?: AbortSignal): Promise<D | undefined>;
}

interface State<D> { frame: Frame; key: string; loaded: Loaded<D> | null; failure: Error | null }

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

export function definePage<D>({ id, title, searchPlaceholder, Page, keyOf, load }: Options<D>) {
  let root: Root | null = null;
  let state: State<D>;
  let turn = 0; // the newest request; older answers are ignored

  function draw(patch: Partial<State<D>>) {
    state = { ...state, ...patch };
    const { frame, key, loaded, failure } = state;
    // The frame expects the page to be there when this returns, for example to scroll to a part of it.
    flushSync(() => root!.render(
      <FrameContext value={frame}>
        <Guard state={state} retry={() => frame.ui.refresh()}>
          <Page loaded={loaded} failure={failure} stale={loaded !== null && loaded.key !== key} replace={replace} />
        </Guard>
      </FrameContext>,
    ));
  }

  function replace(from: Loaded<D>, data: D) {
    if (!root || from.key !== state.key) return;
    turn += 1; // an answer still on its way can be older
    draw({ loaded: { key: state.key, frame: state.frame, data }, failure: null });
  }

  return {
    id,
    title,
    searchPlaceholder,
    mount(frame: Frame) {
      const host = document.createElement('div');
      frame.root.replaceChildren(host);
      root = createRoot(host);
      state = { frame, key: keyOf(frame), loaded: null, failure: null };
      draw({});
    },
    async refresh(frame: Frame, signal?: AbortSignal) {
      const mine = ++turn;
      const key = keyOf(frame);
      draw({ frame, key });
      const current = () => root !== null && turn === mine && !signal?.aborted;
      try {
        const data = await load(frame, signal);
        if (current() && data !== undefined) draw({ loaded: { key, frame, data }, failure: null });
      } catch (err) {
        if (!current()) return;
        if (state.loaded?.key === key && !state.failure) throw err; // keep the data; the frame says that the refresh failed
        draw({ failure: err as Error });
      }
    },
    unmount() {
      root?.unmount();
      root = null;
    },
  };
}
