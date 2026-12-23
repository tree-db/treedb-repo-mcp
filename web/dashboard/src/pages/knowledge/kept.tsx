// What somebody has opened or typed in a row. It is still there when the row comes back, for example after another filter.
import { createContext, type ReactNode, useContext, useState, useSyncExternalStore } from 'react';

class Notes {
  private all = new Map<string, unknown>();
  private rows = new Set<() => void>();
  get<T>(name: string, first: T) { return this.all.has(name) ? this.all.get(name) as T : first; }
  set(name: string, value: unknown) {
    this.all.set(name, value);
    for (const tell of this.rows) tell(); // the row can be another one than when the work began
  }
  listen = (row: () => void) => {
    this.rows.add(row);
    return () => { this.rows.delete(row); };
  };
}
const Kept = createContext<Notes | null>(null);

export function KeepRows({ children }: { children: ReactNode }) {
  const [notes] = useState(() => new Notes());
  return <Kept value={notes}>{children}</Kept>;
}

export function useKept<T = boolean>(name: string, first: T): [T, (value: T) => void] {
  const notes = useContext(Kept)!;
  const value = useSyncExternalStore(notes.listen, () => notes.get(name, first));
  return [value, (next) => notes.set(name, next)];
}
