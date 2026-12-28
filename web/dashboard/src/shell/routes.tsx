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

export type PageLoader = () => Promise<{ default: DashboardPage }>;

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
        data-page-outlet=""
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

export function createLazyPage(loadMod: PageLoader): LazyExoticComponent<ComponentType<PageOutletProps>> {
  return lazy(async () => {
    const mod = await loadMod();
    return { default: createPageOutlet(mod.default) };
  });
}

export const PAGE_LOADERS: Record<ViewId, PageLoader> = {
  home: () => import('../pages/home'),
  agents: () => import('../pages/agents'),
  runs: () => import('../pages/runs'),
  compute: () => import('../pages/compute'),
  messages: () => import('../pages/messages'),
  messages_beta: () => import('../pages/messages_beta'),
  knowledge: () => import('../pages/knowledge'),
  repos: () => import('../pages/repos'),
  reviews: () => import('../pages/reviews'),
  telemetry: () => import('../pages/telemetry'),
  issues: () => import('../pages/issues'),
  settings: () => import('../pages/settings'),
};

export const LAZY_PAGES: Record<ViewId, LazyExoticComponent<ComponentType<PageOutletProps>>> = {
  home: createLazyPage(PAGE_LOADERS.home),
  agents: createLazyPage(PAGE_LOADERS.agents),
  runs: createLazyPage(PAGE_LOADERS.runs),
  compute: createLazyPage(PAGE_LOADERS.compute),
  messages: createLazyPage(PAGE_LOADERS.messages),
  messages_beta: createLazyPage(PAGE_LOADERS.messages_beta),
  knowledge: createLazyPage(PAGE_LOADERS.knowledge),
  repos: createLazyPage(PAGE_LOADERS.repos),
  reviews: createLazyPage(PAGE_LOADERS.reviews),
  telemetry: createLazyPage(PAGE_LOADERS.telemetry),
  issues: createLazyPage(PAGE_LOADERS.issues),
  settings: createLazyPage(PAGE_LOADERS.settings),
};
