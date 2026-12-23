// Buttons that change something: once at a time for each host or lease, and with a question before what cannot be undone.
import { type ComponentProps, createContext, type ReactNode, type RefObject, useContext, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { useFrame } from '../../shared/page';

interface Task {
  about: string; // the host or lease, by its key
  path: string;
  body: object;
  done: string;
  failed: string; // when the server gives no reason
  after?: () => void; // once it is done
  held?: () => void; // when somebody else holds the lease
}
// The question about a host or lease that is open now.
interface Question { about: string; kind: string; reason?: string }
interface Draft { about: string; reason: string }

export interface Acts {
  act(task: Task): Promise<void>;
  again(): Promise<void>; // reads everything again, after a change
  here: RefObject<boolean>;
  busy: ReadonlySet<string>;
  question: Question | null;
  ask(question: Question | null): void;
  draft: Draft | null; // the reason for taking over a lease, while it is written
  setDraft(draft: Draft | null): void;
  back: RefObject<string>;
}

const ActsContext = createContext<Acts | null>(null);
export const ActsProvider = ActsContext.Provider;
export const useActs = () => useContext(ActsContext)!;

// Whether the page is still there, for work that takes a while.
export function useHere() {
  const here = useRef(true);
  useEffect(() => {
    here.current = true;
    return () => { here.current = false; };
  }, []);
  return here;
}

export function useNewActs(again: () => Promise<void>): Acts {
  const { api, ui } = useFrame();
  const running = useRef(new Set<string>()); // at once, also for a second click before the page is drawn
  const here = useHere();
  const [busy, setBusy] = useState<ReadonlySet<string>>(new Set());
  const [question, ask] = useState<Question | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const back = useRef('');
  const act = async ({ about, path, body, done, failed, after, held }: Task) => {
    if (running.current.has(about)) return;
    running.current.add(about);
    setBusy(new Set(running.current));
    try {
      await api.post(path, body);
      if (!here.current) return;
      after?.();
      ui.emitToast(done, 'ok');
      await again();
    } catch (err) {
      if (!here.current) return;
      if (held && (err as { status?: number })?.status === 409) held();
      else ui.emitToast((err as Error)?.message || failed, 'danger');
    } finally {
      running.current.delete(about);
      setBusy(new Set(running.current));
    }
  };
  return { act, again, here, busy, question, ask, draft, setDraft, back };
}

// A button of one host or lease. It is not turned off with "disabled", which would lose the focus.
export function ActButton({ about, look = 'ghost', action, onPress, children, ...data }: { about: string; look?: string; action?: string; onPress: () => void; children: ReactNode } & ComponentProps<'button'>) {
  const { busy, back } = useActs();
  const button = useRef<HTMLButtonElement>(null);
  // After "Cancel", the button that opened the question has the focus again.
  useLayoutEffect(() => {
    if (!action || back.current !== `${action} ${about}`) return;
    back.current = '';
    button.current!.focus();
  }, []);
  return <button ref={button} type="button" className={`btn btn-sm btn-${look}`} data-action={action} aria-disabled={busy.has(about) || undefined} onClick={() => { if (!busy.has(about)) onPress(); }} {...data}>{children}</button>;
}

// The button that had the focus is gone when its row changes. The focus then goes to this one.
export function useNextFocus<E extends HTMLElement>() {
  const next = useRef<E>(null);
  useLayoutEffect(() => { if (document.activeElement === document.body) next.current?.focus(); }, []);
  return next;
}

export function CancelButton({ about, opener, onPress, focused = false }: { about: string; opener: string; onPress: () => void; focused?: boolean }) {
  const { back } = useActs();
  const button = useNextFocus<HTMLButtonElement>();
  const cancel = () => {
    back.current = `${opener} ${about}`;
    onPress();
  };
  return <button ref={focused ? button : undefined} type="button" className="btn btn-sm btn-ghost" onClick={cancel}>Cancel</button>;
}

// Asks before something that cannot be undone. The focus is on "Cancel", so that pressing Enter twice does no harm.
export function Confirm({ about, text, action, opener, label = 'Confirm', data, onPress }: { about: string; text: string; action: string; opener: string; label?: string; data: Record<string, string>; onPress: () => void }) {
  const { ask } = useActs();
  return (
    <>
      <span className="confirm-label">{text}</span>
      <ActButton about={about} look="danger" action={action} onPress={onPress} {...data}>{label}</ActButton>
      <CancelButton about={about} opener={opener} onPress={() => ask(null)} focused />
    </>
  );
}
