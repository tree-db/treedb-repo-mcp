// For a page with tabs that are read one at a time: each keeps its last answer, and the page goes on when one cannot be read.
import { type ReactNode, useLayoutEffect } from 'react';
import { useFrame } from './page';
import { ErrorState, Skeleton } from './parts';

export interface Part<D> { path: string; data: D | null; error: string } // the data is null when it could not be read

// When it cannot be read, what the tab has stays only if it is the answer to the same question.
export async function readPart<D>(path: string, have: Part<D> | undefined, read: () => Promise<{ data: D; error?: string }>, failed: (err: Error) => string): Promise<Part<D>> {
  try {
    return { path, error: '', ...await read() };
  } catch (err) {
    return { path, data: have?.path === path ? have.data : null, error: failed(err as Error) };
  }
}

export function Body<D>({ part, active, retry, children }: { part?: Part<D>; active: boolean; retry: () => void; children: (data: D) => ReactNode }) {
  const { ui } = useFrame();
  const failed = active && Boolean(part && !part.data);
  useLayoutEffect(() => { if (failed) ui.setSearchSummary(0, null); }); // not the number of the answer before
  if (part?.data) return children(part.data);
  return part ? <ErrorState message={part.error} retry={retry} /> : <Skeleton rows={5} />;
}
