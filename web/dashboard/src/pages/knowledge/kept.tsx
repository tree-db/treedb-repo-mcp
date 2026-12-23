// What somebody has opened or typed in a row. It is still there when the row comes back, for example after another filter.
import { createContext, useContext, useState } from 'react';

const Kept = createContext<Map<string, unknown> | null>(null);

export function KeepRows({ children }: { children: React.ReactNode }) {
  const [all] = useState(() => new Map<string, unknown>());
  return <Kept value={all}>{children}</Kept>;
}

export function useKept<T>(name: string, first: T): [T, (value: T) => void] {
  const all = useContext(Kept)!;
  const [value, set] = useState(() => (all.has(name) ? all.get(name) as T : first));
  return [value, (next) => { all.set(name, next); set(next); }];
}
