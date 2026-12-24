import {
  type ComponentType,
  type LazyExoticComponent,
  type ReactNode,
  lazy,
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from 'react';
import { type DashboardPage, type ShellRenderer, holdFocusIn } from '../shared/page';
import { Skeleton } from '../shared/parts';
import type { ViewId } from './state';

export interface PageOutletProps {
  onReady(page: DashboardPage, renderInShell: ShellRenderer, hostEl: HTMLElement): () => void;
  onCommit?: () => void;
}

function createPageOutlet(page: DashboardPage): ComponentType<PageOutletProps> {
  return function PageOutlet({ onReady, onCommit }: PageOutletProps) {
    const hostRef = useRef<HTMLDivElement>(null);
    const [slot, setSlot] = useState<{ node: ReactNode; afterRender?: () => void }>({ node: null });
    const onReadyRef = useRef(onReady);
    onReadyRef.current = onReady;
    const onCommitRef = useRef(onCommit);
    onCommitRef.current = onCommit;

    const renderInShell = useCallback<ShellRenderer>((node, afterRender) => {
      setSlot({ node, afterRender });
    }, []);

    useEffect(() => {
      const hostEl = hostRef.current;
      if (!hostEl) return;
      return onReadyRef.current(page, renderInShell, hostEl);
    }, [renderInShell]);

    useLayoutEffect(() => {
      slot.afterRender?.();
      onCommitRef.current?.();
    }, [slot]);

    return (
      <div
        ref={hostRef}
        tabIndex={-1}
        onClickCapture={() => {
          const keep = holdFocusIn(hostRef.current);
          setTimeout(keep);
        }}
      >
        {slot.node ?? <Skeleton rows={3} />}
      </div>
    );
  };
}

function lazyPage(loadMod: () => Promise<{ default: DashboardPage }>): LazyExoticComponent<ComponentType<PageOutletProps>> {
  return lazy(async () => {
    const mod = await loadMod();
    return { default: createPageOutlet(mod.default) };
  });
}

export const LAZY_PAGES: Record<ViewId, LazyExoticComponent<ComponentType<PageOutletProps>>> = {
  home: lazyPage(() => import('../pages/home')),
  agents: lazyPage(() => import('../pages/agents')),
  runs: lazyPage(() => import('../pages/runs')),
  compute: lazyPage(() => import('../pages/compute')),
  messages: lazyPage(() => import('../pages/messages')),
  knowledge: lazyPage(() => import('../pages/knowledge')),
  repos: lazyPage(() => import('../pages/repos')),
  telemetry: lazyPage(() => import('../pages/telemetry')),
  issues: lazyPage(() => import('../pages/issues')),
  settings: lazyPage(() => import('../pages/settings')),
};
