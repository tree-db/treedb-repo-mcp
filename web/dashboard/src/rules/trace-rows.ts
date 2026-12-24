// The span rows of one trace. Only rows near the visible area are in the page, so
// a trace with thousands of spans stays fast.

const OVERSCAN = 20;
export const ROW_HEIGHT = 36;
const MIN_BAR_PCT = 1.5;

export interface SpanRow {
  id: string;
  span: any;
  label: string;
  decision: string;
  depth: number;
  parent: number;
  index: number;
  end: number;
  pos: number;
  setSize: number;
  hasPayload: boolean;
  mergedIds: string[];
}

// Rows in display order. end is the index just past a row's last descendant.
// It keeps its own stack, because a very deep trace would overflow the call stack.
export function flattenSpanTree(roots: any[]): SpanRow[] {
  const rows: SpanRow[] = [];
  const visited = new Set<string>();
  const list = (nodes: any) => (Array.isArray(nodes) ? nodes : []);
  const stack: { row: SpanRow | null; nodes: any[]; next: number; siblings: SpanRow[] }[] = [
    { row: null, nodes: list(roots), next: 0, siblings: [] },
  ];
  while (stack.length > 0) {
    const frame = stack[stack.length - 1];
    if (frame.next >= frame.nodes.length) {
      frame.siblings.forEach((row, i) => {
        row.pos = i + 1;
        row.setSize = frame.siblings.length;
      });
      if (frame.row) frame.row.end = rows.length;
      stack.pop();
      continue;
    }
    const node = frame.nodes[frame.next];
    frame.next += 1;
    if (!node || typeof node !== 'object') continue;
    const span = node.span || node;
    const id = String(span.span_id || '');
    if (id) {
      if (visited.has(id)) continue;
      visited.add(id);
    }
    const depth = stack.length - 1;
    const parent = frame.row ? frame.row.index : -1;
    const index = rows.length;
    const row: SpanRow = {
      id,
      span,
      label: node.label || '',
      decision: node.decision || '',
      depth,
      parent,
      index,
      end: index + 1,
      pos: 1,
      setSize: 1,
      hasPayload: Boolean(node.has_payload),
      mergedIds: Array.isArray(node.merged_span_ids) ? node.merged_span_ids.map(String) : [],
    };
    rows.push(row);
    frame.siblings.push(row);
    stack.push({ row, nodes: list(node.children), next: 0, siblings: [] });
  }
  return rows;
}

// The row that shows a span. A row can stand for two stored events, and links to either must work.
export function rowIdFor(rows: SpanRow[], spanId: string): string {
  if (!spanId || rows.some((r) => r.id === spanId)) return spanId;
  return rows.find((r) => r.mergedIds.includes(spanId))?.id || spanId;
}

export const hasChildren = (row: SpanRow) => row.end > row.index + 1;

// Rows left once the children of collapsed spans are hidden.
export function visibleRows(rows: SpanRow[], collapsed: Set<string>): SpanRow[] {
  const out: SpanRow[] = [];
  for (let i = 0; i < rows.length;) {
    out.push(rows[i]);
    i = collapsed.has(rows[i].id) ? rows[i].end : i + 1;
  }
  return out;
}

export function visibleRange(scrollTop: number, viewportHeight: number, rowHeight: number, count: number) {
  const first = Math.floor(Math.max(0, scrollTop) / rowHeight);
  const last = Math.ceil((Math.max(0, scrollTop) + viewportHeight) / rowHeight);
  return {
    start: Math.max(0, Math.min(first, count) - OVERSCAN),
    end: Math.min(count, last + OVERSCAN),
  };
}

// Open every collapsed parent of a span, so its row can be shown.
export function expandTo(rows: SpanRow[], collapsed: Set<string>, id: string): void {
  let row = rows.find((r) => r.id === id);
  while (row && row.parent >= 0) {
    row = rows[row.parent];
    collapsed.delete(row.id);
  }
}

export function findSpans(rows: SpanRow[], query: unknown): SpanRow[] {
  const q = String(query || '').trim().toLowerCase();
  if (!q) return [];
  return rows.filter(({ id, span, label }) => id
    && [label, span.op_name, span.tool_name, span.model, span.status].some((v) => String(v || '').toLowerCase().includes(q)));
}

// The next or previous match after the selected span, going round at the ends.
export function stepMatch(rows: SpanRow[], matches: SpanRow[], selectedId: string, step: number): string {
  if (matches.length === 0) return '';
  const from = rows.find((r) => r.id === selectedId)?.index ?? (step > 0 ? -1 : rows.length);
  const hit = step > 0
    ? matches.find((r) => r.index > from) || matches[0]
    : matches.findLast((r) => r.index < from) || matches[matches.length - 1];
  return hit.id;
}

export type KeyAction = { select: string } | { collapse: string } | { expand: string } | null;

// What a key does on the list: select, collapse or expand one span.
export function keyAction(rows: SpanRow[], collapsed: Set<string>, selectedId: string, key: string): KeyAction {
  const shown = visibleRows(rows, collapsed);
  if (shown.length === 0) return null;
  const at = shown.findIndex((r) => r.id === selectedId);
  const select = (row?: SpanRow): KeyAction => (row?.id && row.id !== selectedId ? { select: row.id } : null);
  if (key === 'Home') return select(shown[0]);
  if (key === 'End') return select(shown[shown.length - 1]);
  if (at < 0) return key === 'ArrowDown' || key === 'ArrowUp' ? select(shown[0]) : null;
  const row = shown[at];
  const open = hasChildren(row) && !collapsed.has(row.id);
  if (key === 'ArrowDown') return select(shown[at + 1]);
  if (key === 'ArrowUp') return select(shown[at - 1]);
  if (key === 'ArrowLeft') return open ? { collapse: row.id } : select(rows[row.parent]);
  if (key === 'ArrowRight' && hasChildren(row)) return open ? select(shown[at + 1]) : { expand: row.id };
  return null;
}

export interface TimeWindow {
  startNs: number;
  durNs: number;
  offsetMs: number;
  zoomed: boolean;
}

// The stretch of time the bars cover: the zoomed span, or the whole trace.
export function timeWindow(tree: any, rows: SpanRow[], zoomId: string): TimeWindow {
  const traceStart = Number(tree.start_ns || 0);
  const traceDur = Math.max(1, Number(tree.end_ns || 0) - traceStart || Number(tree.duration_ms || 0) * 1e6 || 1);
  const span = zoomId ? rows.find((r) => r.id === zoomId)?.span : null;
  const spanDur = Number(span?.duration_ms || 0) * 1e6;
  if (!spanDur) return { startNs: traceStart, durNs: traceDur, offsetMs: 0, zoomed: false };
  const startNs = Number(span.start_ns || traceStart);
  return { startNs, durNs: spanDur, offsetMs: Math.max(0, (startNs - traceStart) / 1e6), zoomed: true };
}

// Where a span's bar sits, in percent, or null when it is outside the window.
export function barBox(span: any, win: TimeWindow): { left: number; width: number } | null {
  const start = Number(span.start_ns || win.startNs) - win.startNs;
  const end = start + Math.max(0, Number(span.duration_ms || 0) * 1e6);
  if (win.zoomed && (end < 0 || start > win.durNs)) return null;
  const pct = (ns: number) => Math.max(0, Math.min(100, (ns / win.durNs) * 100));
  const left = Math.min(pct(start), 100 - MIN_BAR_PCT);
  return { left, width: Math.max(MIN_BAR_PCT, pct(end) - left) };
}

// A time on the ruler. A short ruler needs decimals, or its marks would read the same.
export function fmtTick(ms: number, rulerMs: number, fmtDur: (v: number) => string): string {
  if (ms === 0) return '0';
  return rulerMs < 10 ? `${Number(ms.toPrecision(3))}ms` : fmtDur(ms);
}
