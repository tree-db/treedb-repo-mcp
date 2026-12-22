// One trace on its own page: span rows on the left, the selected span on the right.
// Safe DOM construction only; telemetry.js owns state and delegated clicks.

import { fmtCost, prettyPayload } from './telemetry-format.js';

const MAX_WATERFALL_DEPTH = 24;

export function flattenSpanTree(roots) {
  const rows = [];
  const visited = new Set();
  const walk = (node, depth) => {
    if (!node || typeof node !== 'object') return;
    const span = node.span || node;
    const sid = String(span.span_id || '');
    if (sid) {
      if (visited.has(sid)) return;
      visited.add(sid);
    }
    const children = Array.isArray(node.children) ? node.children : [];
    const row = {
      span, depth: Math.min(depth, MAX_WATERFALL_DEPTH), leaf: true, hasPayload: Boolean(node.has_payload),
    };
    const count = rows.push(row);
    for (const child of children) {
      walk(child, depth + 1);
    }
    row.leaf = rows.length === count;
  };
  for (const r of Array.isArray(roots) ? roots : []) {
    walk(r, 0);
  }
  return rows;
}

// Span IDs worth jumping to, or null when nothing qualifies. "Slowest" looks only
// at spans with no children, because a parent always outlasts the work inside it.
export function findShortcuts(flat) {
  const out = { error: null, slowest: null, costliest: null };
  let slowestMs = 0;
  let highestCost = 0;
  flat.forEach(({ span, leaf }) => {
    const id = String(span.span_id || '');
    if (!id) return;
    if (!out.error && span.status === 'error') out.error = id;
    const ms = Number(span.duration_ms || 0);
    if (leaf && ms > slowestMs) {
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

// Centre a span's row inside the scrolling list without moving the page.
export function scrollRowIntoView(root, spanId) {
  const list = root?.querySelector('.waterfall-list');
  if (!list) return;
  const row = [...list.querySelectorAll('.waterfall-row')].find((n) => n.dataset.spanId === spanId);
  if (row) list.scrollTop = Math.max(0, row.offsetTop - (list.clientHeight - row.offsetHeight) / 2);
}

// On narrow screens the details sit above the rows, so a click can open them off
// screen or under the page header, which stays at the top on some widths.
export function revealInspector(root) {
  const box = root?.querySelector('.span-inspector');
  const rect = box?.getBoundingClientRect?.();
  if (!rect) return;
  const headerBottom = Math.max(0, document.querySelector('.app-header')?.getBoundingClientRect?.().bottom || 0);
  if (rect.top >= headerBottom && rect.top <= globalThis.innerHeight - 80) return;
  box.style.scrollMarginTop = `${Math.round(headerBottom) + 12}px`;
  box.scrollIntoView({ block: 'start' });
}

// detail: { loading, error, onRetry, span }. span carries the payload text once loaded.
function renderSpanInspector(ctx, listed, detail) {
  const { el, definitionGrid, errorState, fmtDur, fmtTokens } = ctx.ui;
  const span = detail?.span || listed;
  const meta = [
    { label: 'Span ID', value: span.span_id, mono: true },
    { label: 'Parent Span', value: span.parent_span_id || 'root', mono: true },
    { label: 'Operation', value: span.op_name || '—', mono: true },
    { label: 'Tool', value: span.tool_name || '', mono: true },
    { label: 'Model', value: span.model || '', mono: true },
    { label: 'Status', value: span.status || 'ok' },
    { label: 'Duration', value: fmtDur(span.duration_ms) },
    { label: 'Tokens', value: (span.input_tokens || span.output_tokens) ? `${fmtTokens(span.input_tokens)} in / ${fmtTokens(span.output_tokens)} out` : '' },
    { label: 'Cost', value: span.cost_usd ? fmtCost(span.cost_usd) : '' },
  ];

  const payloadBlocks = [];
  const fields = [
    ['Error Message', span.error_message, true],
    ['Tool Arguments', span.tool_args_json, false],
    ['Tool Result', span.tool_result_text, false],
    ['Input', span.input_text, false],
    ['Output', span.output_text, false],
    ['Attributes', span.attributes_json, false],
  ];
  for (const [label, val, isDanger] of fields) {
    if (!val) continue;
    payloadBlocks.push(el('div', { class: 'inspector-field' },
      el('div', { class: 'inspector-label' }, label),
      el('pre', { class: isDanger ? 'json-pre json-pre-danger' : 'json-pre' }, prettyPayload(val)),
    ));
  }

  const renderPayloads = () => {
    if (detail?.loading) return el('p', { class: 'muted text-xs', role: 'status' }, 'Loading span details…');
    if (detail?.error) return errorState(detail.error, detail.onRetry);
    return payloadBlocks.length > 0
      ? el('div', { class: 'span-payloads' }, payloadBlocks)
      : el('p', { class: 'muted text-xs' }, 'No payload fields stored on this span.');
  };

  return el('div', { class: 'span-inspector', dataset: { inspectSpan: span.span_id || '' } },
    el('h4', { class: 'panel-subtitle' }, `Span Inspector · ${span.op_name || span.span_id}`),
    definitionGrid(meta),
    renderPayloads(),
  );
}

function renderSpanRow(ctx, { span, depth }, trace, selected) {
  const { el, fmtDur } = ctx.ui;
  const sid = String(span.span_id || '');
  const startNs = Number(span.start_ns || trace.startNs);
  const durNs = Math.max(0, Number(span.duration_ms || 0) * 1e6);
  const leftPct = Math.max(0, Math.min(100, ((startNs - trace.startNs) / trace.durNs) * 100));
  const widthPct = Math.max(1.5, Math.min(100 - leftPct, (durNs / trace.durNs) * 100));
  const tone = span.status === 'error' ? 'danger' : (span.tool_name ? 'info' : 'ok');
  const name = span.tool_name ? `${span.op_name || 'tool'}:${span.tool_name}` : (span.op_name || sid);

  const bar = el('div', { class: `waterfall-bar tone-${tone}` });
  bar.style.left = `${leftPct.toFixed(2)}%`;
  bar.style.width = `${widthPct.toFixed(2)}%`;
  const label = el('div', { class: 'waterfall-label' },
    el('span', { class: `sdot ${tone}`, 'aria-hidden': 'true' }),
    el('span', { class: 'mono waterfall-op', title: name }, name),
  );
  label.style.paddingLeft = `${depth * 16}px`;

  return el('button', {
    type: 'button',
    class: `waterfall-row${selected ? ' is-selected' : ''}`,
    dataset: { spanId: sid },
    'aria-pressed': String(selected),
  },
    label,
    el('div', { class: 'waterfall-track' }, bar),
    el('span', { class: 'waterfall-dur mono tabular' }, fmtDur(span.duration_ms)),
  );
}

function renderTraceBody(ctx, model) {
  const { el, fmtDur, fmtTokens, skeletonRows, errorState, emptyState } = ctx.ui;
  if (model.loading) return skeletonRows(5);
  if (model.error) return errorState(model.error, model.onRetry);
  if (!model.tree) return emptyState('Trace details unavailable');

  const { tree } = model;
  const flat = flattenSpanTree(tree.roots);
  if (flat.length === 0) return emptyState('No spans found in this trace');

  const startNs = Number(tree.start_ns || 0);
  const trace = {
    startNs,
    durNs: Math.max(1, Number(tree.end_ns || 0) - startNs || Number(tree.duration_ms || 0) * 1e6 || 1),
  };
  const isSelected = (span) => Boolean(model.selectedSpanId) && String(span.span_id || '') === model.selectedSpanId;
  const selected = flat.find(({ span }) => isSelected(span))?.span;
  const shortcuts = findShortcuts(flat);

  return el('div', null,
    el('div', { class: 'waterfall-summary tabular' },
      el('span', { class: 'badge' }, `${tree.span_count || flat.length} spans`),
      el('span', { class: 'badge' }, fmtDur(tree.duration_ms)),
      el('span', { class: 'badge' }, `${fmtTokens(tree.input_tokens)} in / ${fmtTokens(tree.output_tokens)} out`),
      Number(tree.cost_usd || 0) > 0 ? el('span', { class: 'badge' }, fmtCost(tree.cost_usd)) : null,
      Number(tree.error_count || 0) > 0 ? el('span', { class: 'badge badge-danger' }, `${tree.error_count} errors`) : null,
      tree.has_cycles ? el('span', { class: 'badge badge-warn' }, 'cycle-safe pruned') : null,
      [['error', 'First error'], ['slowest', 'Slowest step'], ['costliest', 'Costliest']].map(([kind, text]) => (
        shortcuts[kind]
          ? el('button', {
            type: 'button',
            class: 'btn btn-ghost btn-sm trace-shortcut',
            dataset: { jumpSpan: shortcuts[kind], jumpKind: kind },
          }, text)
          : null
      )),
    ),
    el('div', { class: 'trace-columns' },
      el('div', { class: 'waterfall-list', role: 'group', 'aria-label': 'Spans' },
        flat.map((row) => renderSpanRow(ctx, row, trace, isSelected(row.span))),
      ),
      selected
        ? renderSpanInspector(ctx, selected, model.detail)
        : el('p', { class: 'muted text-xs waterfall-hint' }, 'Select a span to see its details here.'),
    ),
  );
}

// model: { traceId, tree, loading, error, selectedSpanId, onRetry, detail }
export function renderTracePanel(ctx, model) {
  const { el } = ctx.ui;
  return el('div', { class: 'panel-card waterfall-panel', 'data-waterfall-trace': model.traceId },
    el('div', { class: 'panel-head' },
      el('div', { class: 'drawer-head-title' },
        el('h3', { class: 'panel-title' }, 'Trace'),
        el('span', { class: 'badge mono' }, model.traceId),
      ),
      el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm trace-back',
        dataset: { action: 'close-waterfall' },
      }, 'Back to traces'),
    ),
    renderTraceBody(ctx, model),
  );
}
