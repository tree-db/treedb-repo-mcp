// Rules for the page of one trace: span rows on the left, the selected span on the right.

import { fmtCost } from './telemetry-format';
import { findSpans, hasChildren, type SpanRow } from './trace-rows';

// A cost of zero that the client reported is a fact. Without a source, zero means unknown.
export function spanCost(span: any): string {
  if (span.cost_usd) return fmtCost(span.cost_usd, span.cost_source === 'estimated');
  return span.cost_source === 'reported' ? '$0.00' : '';
}

// Span IDs worth jumping to, or null when nothing qualifies. "Slowest" looks only
// at spans with no children, because a parent always outlasts the work inside it.
export function findShortcuts(flat: SpanRow[]): { error: string | null; slowest: string | null; costliest: string | null } {
  const out: { error: string | null; slowest: string | null; costliest: string | null } = { error: null, slowest: null, costliest: null };
  let slowestMs = 0;
  let highestCost = 0;
  flat.forEach((row) => {
    const { span } = row;
    const id = String(span.span_id || '');
    if (!id) return;
    if (!out.error && span.status === 'error') out.error = id;
    const ms = Number(span.duration_ms || 0);
    if (!hasChildren(row) && ms > slowestMs) {
      slowestMs = ms;
      out.slowest = id;
    }
    const cost = Number(span.cost_usd || 0);
    if (cost > highestCost) {
      highestCost = cost;
      out.costliest = id;
    }
  });
  return out;
}

// On narrow screens the details sit above the rows, so a click can open them off
// screen or under the page header, which stays at the top on some widths.
export function revealInspector(root: ParentNode | null | undefined): void {
  const box = root?.querySelector<HTMLElement>('.span-inspector');
  const rect = box?.getBoundingClientRect?.();
  if (!box || !rect) return;
  const headerBottom = Math.max(0, document.querySelector('.app-header')?.getBoundingClientRect?.().bottom || 0);
  if (rect.top >= headerBottom && rect.top <= globalThis.innerHeight - 80) return;
  box.style.scrollMarginTop = `${Math.round(headerBottom) + 12}px`;
  box.scrollIntoView({ block: 'start' });
}

export function matchLabel(rows: SpanRow[], query: unknown, selectedId: string): string {
  if (!String(query || '').trim()) return '';
  const matches = findSpans(rows, query);
  if (matches.length === 0) return 'No matches';
  const at = matches.findIndex((r) => r.id === selectedId);
  return at < 0 ? `${matches.length} match${matches.length === 1 ? '' : 'es'}` : `${at + 1} of ${matches.length}`;
}
