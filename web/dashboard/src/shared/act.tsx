// Buttons that change something: once at a time for each host or lease, and with a question before what cannot be undone.
import { type ComponentProps, createContext, type KeyboardEvent, type MouseEvent, type ReactNode, type RefObject, useContext, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { useFrame } from './page';

interface Task {
  about: string; // the host or lease, by its key
  path: string;
  body?: object; // without it, the request deletes what is at the path
  done?: string; // nothing is said without it
  failed: string | ((err: Error) => string); // when the server gives no reason, or how to tell it
  after?: (answer: any) => void; // once it is done
  onError?: (reason: string) => void; // for a page that also shows it
  changes?: boolean; // false when there is nothing to read again
  held?: (lease?: HeldLease) => void; // when an agent still holds the lease, or another one by now
}
export interface HeldLease {
  resource: string;
  repo?: string;
  lease_id?: string;
  fence_token?: number;
  holder_agent_id?: string;
  summary?: string;
  state?: string;
  is_stale?: boolean;
  release_reason?: string;
}
// The question about a host or lease that is open now.
interface Question { about: string; kind: string; reason?: string; lease?: HeldLease }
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
  // When the buttons of a host or lease last changed. A second Enter would otherwise press what is there now:
  // "Confirm", or the opposite of what was just done.
  moved: RefObject<Map<string, number>>;
  // Where each of them was last clicked. When its row goes away, the next one is there, and an impatient second click would press that.
  spots: RefObject<Map<string, [number, number]>>;
}
const SETTLE = 800; // ms

// A key that is held down presses a button only once, and sends the form of a field only once.
export const onlyOnce = (ev: KeyboardEvent) => { if (ev.repeat && ev.key === 'Enter' && ['BUTTON', 'INPUT'].includes((ev.target as HTMLElement).tagName)) ev.preventDefault(); };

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
  const [question, setQuestion] = useState<Question | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const back = useRef('');
  const moved = useRef(new Map<string, number>());
  const spots = useRef(new Map<string, [number, number]>());
  const move = (about: string) => { moved.current.set(about, performance.now()); };
  const ask = (next: Question | null) => {
    if (next) move(next.about);
    setQuestion(next);
  };
  const act = async ({ about, path, body, done, failed, after, onError, changes = true, held }: Task) => {
    if (running.current.has(about)) return;
    running.current.add(about);
    setBusy(new Set(running.current));
    // Its own question, also when that has moved to the new row of its lease. One that was opened meanwhile, about something else, stays.
    const close = () => {
      const sent = (body as { expected_lease_id?: string } | undefined)?.expected_lease_id;
      setQuestion((open) => (open?.about === about || (sent && open?.lease?.lease_id === sent) ? null : open));
      setDraft((open) => (open?.about === about ? null : open));
    };
    try {
      const answer = await (body ? api.post(path, body) : api.del(path));
      if (!here.current) return;
      close();
      after?.(answer);
      if (done) ui.emitToast(done, 'ok');
      if (changes) await again();
      move(about);
    } catch (err) {
      if (!here.current) return;
      const { status, body: answer } = (err || {}) as { status?: number; body?: any };
      const { conflict, current_holder: lease } = answer?.result || {};
      const over = conflict === 'LEASE_CHANGED' && !['active', 'stale'].includes(lease?.state);
      const reason = typeof failed === 'function' ? failed(err as Error) : (err as Error)?.message || failed;
      if (held && status === 409 && !over) {
        if (conflict === 'LEASE_CHANGED') ui.emitToast(reason, 'danger'); // the question alone would only change a name
        return held(lease);
      }
      onError?.(reason);
      ui.emitToast(reason, 'danger');
      if (!over) return;
      close();
      await again();
    } finally {
      running.current.delete(about);
      setBusy(new Set(running.current));
    }
  };
  return { act, again, here, busy, question, ask, draft, setDraft, back, moved, spots };
}

// A button of one host or lease. It is not turned off with "disabled", which would lose the focus.
// With type="submit", it sends its form, also when somebody presses Enter in a field.
export function ActButton({ about, look = 'ghost', action, onPress, children, ...data }: { about: string; look?: string; action?: string; onPress?: () => void; children: ReactNode } & ComponentProps<'button'>) {
  const { busy, back, moved, spots } = useActs();
  const button = useRef<HTMLButtonElement>(null);
  // "detail" counts the clicks at one place: more than one is a double click, also when another button is there by now.
  const waits = (who: string) => busy.has(who) || performance.now() - moved.current.get(who)! <= SETTLE;
  const press = (ev: MouseEvent) => {
    // On the screen, not on the page: a message above can move everything, while the pointer stays where it is.
    const { clientX: x, clientY: y, detail } = ev; // detail is 0 for a key
    const taken = detail > 0 && [...spots.current].some(([who, at]) => waits(who) && Math.hypot(x - at[0], y - at[1]) < 10);
    if (waits(about) || detail > 1 || taken) return ev.preventDefault();
    spots.current.set(about, [x, y]);
    onPress?.();
  };
  // After "Cancel", the button that opened the question has the focus again.
  useLayoutEffect(() => {
    if (!action || back.current !== `${action} ${about}`) return;
    back.current = '';
    button.current!.focus();
  }, []);
  return <button ref={button} type="button" className={`btn btn-sm btn-${look}`} data-action={action} aria-disabled={busy.has(about) || undefined} onClick={press} {...data}>{children}</button>;
}

// The button that had the focus is gone when its row changes. The focus then goes to this one.
export function useNextFocus<E extends HTMLElement>() {
  const next = useRef<E>(null);
  useLayoutEffect(() => { if (document.activeElement === document.body) next.current?.focus(); }, []);
  return next;
}

export function CancelButton({ about, opener, onPress, focused = false, ...data }: { about: string; opener: string; onPress: () => void; focused?: boolean } & ComponentProps<'button'>) {
  const { back } = useActs();
  const button = useNextFocus<HTMLButtonElement>();
  const cancel = (ev: MouseEvent) => {
    if (ev.detail > 1) return; // the second half of the double click that opened this
    back.current = `${opener} ${about}`;
    onPress();
  };
  return <button ref={focused ? button : undefined} type="button" className="btn btn-sm btn-ghost" onClick={cancel} {...data}>Cancel</button>;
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
