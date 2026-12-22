// The span rows of one trace. Only rows near the visible area are in the page, so
// a trace with thousands of spans stays fast.
// The pure functions at the top hold the rules; createSpanList draws them.

const MAX_INDENT = 24;
const OVERSCAN = 20;
export const ROW_HEIGHT = 36;
const RULER_HEIGHT = 26;
const MIN_BAR_PCT = 1.5;

// Rows in display order. end is the index just past a row's last descendant.
// It keeps its own stack, because a very deep trace would overflow the call stack.
export function flattenSpanTree(roots) {
  const rows = [];
  const visited = new Set();
  const list = (nodes) => (Array.isArray(nodes) ? nodes : []);
  const stack = [{ row: null, nodes: list(roots), next: 0, siblings: [] }];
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
    const row = { id, span, label: node.label || '', decision: node.decision || '', depth, parent, index, hasPayload: Boolean(node.has_payload), mergedIds: Array.isArray(node.merged_span_ids) ? node.merged_span_ids.map(String) : [] };
    rows.push(row);
    frame.siblings.push(row);
    stack.push({ row, nodes: list(node.children), next: 0, siblings: [] });
  }
  return rows;
}

// The row that shows a span. A row can stand for two stored events, and links to either must work.
export function rowIdFor(rows, spanId) {
  if (!spanId || rows.some((r) => r.id === spanId)) return spanId;
  return rows.find((r) => r.mergedIds.includes(spanId))?.id || spanId;
}

export const hasChildren = (row) => row.end > row.index + 1;

// Rows left once the children of collapsed spans are hidden.
export function visibleRows(rows, collapsed) {
  const out = [];
  for (let i = 0; i < rows.length;) {
    out.push(rows[i]);
    i = collapsed.has(rows[i].id) ? rows[i].end : i + 1;
  }
  return out;
}

export function visibleRange(scrollTop, viewportHeight, rowHeight, count) {
  const first = Math.floor(Math.max(0, scrollTop) / rowHeight);
  const last = Math.ceil((Math.max(0, scrollTop) + viewportHeight) / rowHeight);
  return {
    start: Math.max(0, Math.min(first, count) - OVERSCAN),
    end: Math.min(count, last + OVERSCAN),
  };
}

// Open every collapsed parent of a span, so its row can be shown.
export function expandTo(rows, collapsed, id) {
  let row = rows.find((r) => r.id === id);
  while (row && row.parent >= 0) {
    row = rows[row.parent];
    collapsed.delete(row.id);
  }
}

export function findSpans(rows, query) {
  const q = String(query || '').trim().toLowerCase();
  if (!q) return [];
  return rows.filter(({ id, span, label }) => id
    && [label, span.op_name, span.tool_name, span.model, span.status].some((v) => String(v || '').toLowerCase().includes(q)));
}

// The next or previous match after the selected span, going round at the ends.
export function stepMatch(rows, matches, selectedId, step) {
  if (matches.length === 0) return '';
  const from = rows.find((r) => r.id === selectedId)?.index ?? (step > 0 ? -1 : rows.length);
  const hit = step > 0
    ? matches.find((r) => r.index > from) || matches[0]
    : matches.findLast((r) => r.index < from) || matches[matches.length - 1];
  return hit.id;
}

// What a key does on the list: select, collapse or expand one span.
export function keyAction(rows, collapsed, selectedId, key) {
  const shown = visibleRows(rows, collapsed);
  if (shown.length === 0) return null;
  const at = shown.findIndex((r) => r.id === selectedId);
  const select = (row) => (row?.id && row.id !== selectedId ? { select: row.id } : null);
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

// The stretch of time the bars cover: the zoomed span, or the whole trace.
export function timeWindow(tree, rows, zoomId) {
  const traceStart = Number(tree.start_ns || 0);
  const traceDur = Math.max(1, Number(tree.end_ns || 0) - traceStart || Number(tree.duration_ms || 0) * 1e6 || 1);
  const span = zoomId ? rows.find((r) => r.id === zoomId)?.span : null;
  const spanDur = Number(span?.duration_ms || 0) * 1e6;
  if (!spanDur) return { startNs: traceStart, durNs: traceDur, offsetMs: 0, zoomed: false };
  const startNs = Number(span.start_ns || traceStart);
  return { startNs, durNs: spanDur, offsetMs: Math.max(0, (startNs - traceStart) / 1e6), zoomed: true };
}

// Where a span's bar sits, in percent, or null when it is outside the window.
export function barBox(span, win) {
  const start = Number(span.start_ns || win.startNs) - win.startNs;
  const end = start + Math.max(0, Number(span.duration_ms || 0) * 1e6);
  if (win.zoomed && (end < 0 || start > win.durNs)) return null;
  const pct = (ns) => Math.max(0, Math.min(100, (ns / win.durNs) * 100));
  const left = Math.min(pct(start), 100 - MIN_BAR_PCT);
  return { left, width: Math.max(MIN_BAR_PCT, pct(end) - left) };
}

// A time on the ruler. A short ruler needs decimals, or its marks would read the same.
export function fmtTick(ms, rulerMs, fmtDur) {
  if (ms === 0) return '0';
  return rulerMs < 10 ? `${Number(ms.toPrecision(3))}ms` : fmtDur(ms);
}

const lists = new WeakMap();

// opts: { rows, collapsed, selectedId, query, win, scrollTop, onKey, onKeyUp }
export function createSpanList(ctx, opts) {
  const { el, fmtDur } = ctx.ui;
  const shown = visibleRows(opts.rows, opts.collapsed);
  const indexOf = new Map(shown.map((row, i) => [row.id, i]));
  const selectedIndex = opts.selectedId ? indexOf.get(opts.selectedId) ?? -1 : -1;
  let matches = new Set(findSpans(opts.rows, opts.query).map((r) => r.id));
  let drawn = new Map();
  let frame = 0;

  const buildRow = (row, i) => {
    const { span } = row;
    const selected = i === selectedIndex;
    const tone = span.status === 'error' ? 'danger' : (span.tool_name ? 'info' : 'ok');
    const name = row.label || (span.tool_name ? `${span.op_name || 'tool'}:${span.tool_name}` : (span.op_name || row.id));
    const parent = hasChildren(row);
    const closed = opts.collapsed.has(row.id);

    // The toggle stays at the left edge, so it can be reached at any depth and width.
    const dot = el('span', { class: `sdot ${tone}`, 'aria-hidden': 'true' });
    dot.style.marginLeft = `min(${Math.min(row.depth, MAX_INDENT) * 16}px, 50%)`;
    const label = el('span', { class: 'waterfall-label' },
      parent
        ? el('span', { class: 'waterfall-toggle', 'aria-hidden': 'true', dataset: { toggleSpan: row.id } }, closed ? '▸' : '▾')
        : el('span', { class: 'waterfall-toggle', 'aria-hidden': 'true' }),
      dot,
      el('span', { class: 'mono waterfall-op', title: name }, name),
      closed && parent ? el('span', { class: 'muted text-xs' }, `+${row.end - row.index - 1}`) : null,
    );

    const box = barBox(span, opts.win);
    const bar = box ? el('span', { class: `waterfall-bar tone-${tone}` }) : null;
    if (bar) {
      bar.style.left = `${box.left.toFixed(2)}%`;
      bar.style.width = `${box.width.toFixed(2)}%`;
    }

    const node = el('button', {
      type: 'button',
      role: 'treeitem',
      class: `waterfall-row${selected ? ' is-selected' : ''}${matches.has(row.id) ? ' is-match' : ''}`,
      dataset: { spanId: row.id },
      tabindex: selected || (selectedIndex < 0 && i === 0) ? '0' : '-1',
      'aria-selected': String(selected),
      'aria-level': String(row.depth + 1),
      'aria-setsize': String(row.setSize),
      'aria-posinset': String(row.pos),
      'aria-expanded': parent ? String(!closed) : null,
    },
      label,
      el('span', { class: 'waterfall-track' }, bar),
      el('span', { class: 'waterfall-dur mono tabular' }, fmtDur(span.duration_ms)),
    );
    node.style.top = `${i * ROW_HEIGHT}px`;
    return node;
  };

  const holder = el('div', { class: 'waterfall-rows', role: 'presentation' });
  holder.style.height = `${shown.length * ROW_HEIGHT}px`;
  const ruler = el('div', { class: 'waterfall-ruler', 'aria-hidden': 'true' },
    el('span', null, opts.win.zoomed ? `Zoomed, from ${fmtDur(opts.win.offsetMs)}` : ''),
    el('span', { class: 'waterfall-ticks mono tabular' }, [0, 0.25, 0.5, 0.75, 1].map((f) => (
      el('span', null, fmtTick((opts.win.durNs / 1e6) * f, opts.win.durNs / 1e6, fmtDur))
    ))),
  );
  const list = el('div', {
    class: 'waterfall-list',
    role: 'tree',
    'aria-label': 'Spans',
    onScroll: () => {
      if (!frame) frame = requestAnimationFrame(() => { frame = 0; draw(); });
    },
    onKeydown: opts.onKey,
    onKeyup: opts.onKeyUp,
  }, ruler, holder);

  // Add and remove only what changed, so focus stays on a row that is still drawn.
  function draw(scrollTop = list.scrollTop || 0) {
    const { start, end } = visibleRange(scrollTop, list.clientHeight || 600, ROW_HEIGHT, shown.length);
    const wanted = new Set();
    for (let i = start; i < end; i++) wanted.add(i);
    // The selected and first rows stay, so the Tab key can always reach the list.
    if (selectedIndex >= 0) wanted.add(selectedIndex);
    else if (shown.length > 0) wanted.add(0);
    // So does the row with focus, or the next key press would go nowhere.
    for (const [i, node] of drawn) if (node === document.activeElement) wanted.add(i);
    for (const [i, node] of drawn) {
      if (wanted.has(i)) continue;
      holder.removeChild(node);
      drawn.delete(i);
    }
    let next = null;
    for (const i of [...wanted].sort((a, b) => b - a)) {
      let node = drawn.get(i);
      if (!node) {
        node = buildRow(shown[i], i);
        drawn.set(i, node);
        holder.insertBefore(node, next);
      }
      next = node;
    }
  }

  lists.set(list, {
    draw,
    setQuery(query) {
      matches = new Set(findSpans(opts.rows, query).map((r) => r.id));
      for (const node of drawn.values()) holder.removeChild(node);
      drawn = new Map();
      draw();
    },
    // centre: put the row in the middle. Otherwise move only as far as needed.
    show(id, centre) {
      const i = indexOf.get(id);
      if (i === undefined) return;
      const top = i * ROW_HEIGHT;
      const room = (list.clientHeight || 600) - RULER_HEIGHT;
      const now = list.scrollTop || 0;
      if (centre) list.scrollTop = Math.max(0, top - (room - ROW_HEIGHT) / 2);
      else if (top < now) list.scrollTop = top;
      else if (top + ROW_HEIGHT > now + room) list.scrollTop = top + ROW_HEIGHT - room;
      draw();
    },
  });
  draw(opts.scrollTop || 0);
  if (typeof ResizeObserver === 'function') {
    // A taller window shows more rows without a scroll. Removing the list is a
    // size change too, and ends the watch.
    const observer = new ResizeObserver(() => (list.isConnected ? draw() : observer.disconnect()));
    observer.observe(list);
  }
  return list;
}

const listIn = (root) => lists.get(root?.querySelector('.waterfall-list'));

// Draw the rows for the list's current scroll position, without waiting a frame.
export const redrawRows = (root) => listIn(root)?.draw();
export const highlightRows = (root, query) => listIn(root)?.setQuery(query);
export const showRow = (root, id, { centre = true } = {}) => listIn(root)?.show(id, centre);
