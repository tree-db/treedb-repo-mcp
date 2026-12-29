// Parts that every page is made of. Their styles are in internal/dashboard/app.
import { copyToClipboard, fmtLocalTime, githubRef, relTime } from './format';
import { type ComponentProps, Fragment, type MouseEvent, type ReactNode, useLayoutEffect, useRef } from 'react';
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
  if (to.search !== undefined && to.search) query.set('q', to.search);
  const go = (ev: MouseEvent) => {
    if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
    ev.preventDefault();
    ui.navigate(view, { subview: subview || '', anchor, params, window: to.window, repo: to.repo, ...(to.search !== undefined ? { search: to.search } : {}) });
  };
  return <a {...rest} href={`?${query}`} onClick={go} />;
}

// An issue, a pull request or a commit that a text names.
export function RefLink({ repo = '', text }: { repo?: string; text: string }) {
  const { href, label } = githubRef(repo, text)!;
  if (!href) return <span className="ref-text">{label}</span>;
  return <a className="ref-link" href={href} target="_blank" rel="noreferrer noopener">{label}</a>;
}

// A table that scrolls sideways on its own. The keyboard can reach it, and the label,
// which must be unique in a page, names it.
export function TableArea({ label, className = '', ...rest }: { label: string } & ComponentProps<'div'>) {
  return <div className={`table-wrap ${className}`.trim()} role="region" tabIndex={0} aria-label={label} {...rest} />;
}

export function When({ at, children }: { at: string | number; children?: ReactNode }) {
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

export function ErrorState({ message, retry, extraAction }: { message?: string; retry: () => void; extraAction?: ReactNode }) {
  return (
    <div className="error-state" role="alert">
      <p className="error-title">Unable to load this section</p>
      <p className="error-detail">{message || 'Unexpected server error'}</p>
      {extraAction ? (
        <div className="form-row">
          <button type="button" className="btn btn-primary btn-sm" onClick={retry}>Retry</button>
          {extraAction}
        </div>
      ) : (
        <button type="button" className="btn btn-primary btn-sm" onClick={retry}>Retry</button>
      )}
    </div>
  );
}

// Names and values. Those without a value are left out.
export function Facts({ items }: { items: { label: string; value?: ReactNode; mono?: boolean }[] }) {
  return (
    <dl className="def-grid">
      {items.filter((item) => item.value).map((item) => (
        <Fragment key={item.label}><dt>{item.label}</dt><dd className={item.mono ? 'mono' : ''}>{item.value}</dd></Fragment>
      ))}
    </dl>
  );
}

// A row about a refresh that failed, above data from the one before.
export function ErrorBar({ children, retry }: { children: string; retry: () => void }) {
  return (
    <div className="inline-error-bar" role="alert">
      <span>{children}</span>
      <button type="button" className="btn btn-ghost btn-sm btn-retry" onClick={retry}>Retry</button>
    </div>
  );
}

export function CopyButton({ text, name, children }: { text: string; name: string; children: string }) {
  const { ui } = useFrame();
  const copy = async () => {
    const ok = await copyToClipboard(text);
    ui.emitToast(ok ? `Copied ${name}` : 'Copy failed', ok ? 'ok' : 'danger');
  };
  return <button type="button" className="btn btn-ghost btn-sm" onClick={() => void copy()}>{children}</button>;
}

// The name of each row, once.
export function namesOf<T>(items: T[], name: (item: T) => string) {
  const seen = new Map<string, number>();
  return items.map((item) => {
    const own = name(item);
    const n = (seen.get(own) || 0) + 1;
    seen.set(own, n);
    return n > 1 ? `${own}#${n}` : own;
  });
}

// "Show more" below a list of which only the first part is shown.
export function ShowMore({ shown, total, onMore }: { shown: number; total: number; onMore: () => void }) {
  if (shown >= total) return null;
  return (
    <div className="pagination-bar">
      <span className="muted">{`Showing ${shown} of ${total}`}</span>
      <button type="button" className="btn btn-ghost btn-sm" onClick={onMore}>{`Show more (${total - shown} remaining)`}</button>
    </div>
  );
}

// Choosing a suggestion fills a field without typing, and so does its clear button.
export const isTyped = (ev: Event) => { const { inputType } = ev as InputEvent; return Boolean(inputType) && inputType !== 'insertReplacementText'; };

// A text field for a filter. It tells its text when somebody is done with it (Enter, leaving the field,
// or in a search field a suggestion), and a refresh does not take away what is being typed.
export function TextFilter({ value, onDone, ...rest }: { value: string; onDone: (text: string) => void } & Omit<ComponentProps<'input'>, 'value' | 'onChange'>) {
  const field = useRef<HTMLInputElement>(null);
  const done = useRef(onDone);
  const told = useRef(value);
  // What was told can come back only after a refresh with the value of before.
  useLayoutEffect(() => { told.current = value; }, [value]);
  useLayoutEffect(() => {
    done.current = onDone;
    if (document.activeElement !== field.current && field.current!.value !== value) told.current = field.current!.value = value;
  });
  // React's onChange is for every letter. The browser's own event is for the finished text. It also
  // comes when the page is left and the field goes away, but a layout effect ends before that.
  useLayoutEffect(() => {
    const node = field.current!;
    const tell = () => {
      const text = node.value.trim();
      if (text === told.current) return;
      told.current = text;
      done.current(text);
    };
    const input = (ev: Event) => { if (node.type === 'search' && !isTyped(ev)) tell(); };
    node.addEventListener('change', tell);
    node.addEventListener('input', input);
    return () => { node.removeEventListener('change', tell); node.removeEventListener('input', input); };
  }, []);
  return <input type="text" {...rest} ref={field} />;
}

export function StatusDot({ tone, children }: { tone: string; children: string }) {
  return <span className="status-inline"><span className={`sdot ${tone}`} aria-hidden="true" /><span className="status-inline-text">{children}</span></span>;
}
