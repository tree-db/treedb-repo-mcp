// Parts that every page is made of. They look like those of the older pages, whose styles they use.
import { fmtLocalTime, relTime } from '@app/components.js';
import { type ComponentProps, type MouseEvent, type ReactNode, useEffect, useLayoutEffect, useRef } from 'react';
import { type Place, useFrame } from './page';

// A link inside the dashboard. It keeps the chosen project and time window.
export function Link({ view, to = {}, ...rest }: { view: string; to?: Place } & Omit<ComponentProps<'a'>, 'href' | 'onClick'>) {
  const { state, ui } = useFrame();
  const { subview, params = {}, anchor = '' } = to;
  const query = new URLSearchParams({ view, ...(subview ? { subview } : {}), ...params });
  const repo = to.repo ?? state.repo;
  const window = to.window || state.window;
  if (repo) query.set('repo', repo);
  if (window) query.set('window', window);
  const go = (ev: MouseEvent) => {
    if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
    ev.preventDefault();
    ui.navigate(view, { subview: subview || '', anchor, params, window: to.window, repo: to.repo });
  };
  return <a {...rest} href={`?${query}`} onClick={go} />;
}

// A table that scrolls sideways on its own. The keyboard can reach it, and the label,
// which must be unique in a page, names it.
export function TableArea({ label, className = '', ...rest }: { label: string } & ComponentProps<'div'>) {
  return <div className={`table-wrap ${className}`.trim()} role="region" tabIndex={0} aria-label={label} {...rest} />;
}

export function When({ at, children }: { at: string; children?: ReactNode }) {
  return <span title={fmtLocalTime(at)}>{children ?? relTime(at)}</span>;
}

export function Skeleton({ rows = 4 }: { rows?: number }) {
  return (
    <div className="skeleton-stack" aria-busy="true" aria-label="Loading">
      {Array.from({ length: rows }, (_, i) => <div key={i} className="skeleton-row" />)}
    </div>
  );
}

export function EmptyState({ title, children, action }: { title: string; children?: ReactNode; action?: ReactNode }) {
  return (
    <div className="empty-state">
      <p className="empty-title">{title}</p>
      {children && <p className="empty-detail">{children}</p>}
      {action}
    </div>
  );
}

export function ErrorState({ message, retry }: { message?: string; retry: () => void }) {
  return (
    <div className="error-state" role="alert">
      <p className="error-title">Unable to load this section</p>
      <p className="error-detail">{message || 'Unexpected server error'}</p>
      <button type="button" className="btn btn-primary btn-sm" onClick={retry}>Retry</button>
    </div>
  );
}

// A text field for a filter. It tells its text when somebody is done with it (Enter, or leaving the
// field), and a refresh does not take away what is being typed.
export function TextFilter({ value, onDone, ...rest }: { value: string; onDone: (text: string) => void } & Omit<ComponentProps<'input'>, 'value' | 'onChange'>) {
  const field = useRef<HTMLInputElement>(null);
  const done = useRef(onDone);
  useLayoutEffect(() => {
    done.current = onDone;
    if (document.activeElement !== field.current) field.current!.value = value;
  });
  // React's onChange is for every letter. The browser's own event is for the finished text.
  useEffect(() => {
    const node = field.current!;
    const tell = () => done.current(node.value.trim());
    node.addEventListener('change', tell);
    return () => node.removeEventListener('change', tell);
  }, []);
  return <input type="text" {...rest} ref={field} />;
}
