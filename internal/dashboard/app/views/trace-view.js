// One trace on its own page: span rows on the left, the selected span on the right.
// Safe DOM construction only; telemetry.js owns state and delegated clicks.

import { costTitle, fmtCost, prettyPayload } from './telemetry-format.js';
import { createSpanList, findSpans, hasChildren, timeWindow } from './trace-rows.js';
import { renderTranscript } from './transcript.js';

// A cost of zero that the client reported is a fact. Without a source, zero means unknown.
export function spanCost(span) {
  if (span.cost_usd) return fmtCost(span.cost_usd, span.cost_source === 'estimated');
  return span.cost_source === 'reported' ? '$0.00' : '';
}

// Span IDs worth jumping to, or null when nothing qualifies. "Slowest" looks only
// at spans with no children, because a parent always outlasts the work inside it.
export function findShortcuts(flat) {
  const out = { error: null, slowest: null, costliest: null };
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
export function revealInspector(root) {
  const box = root?.querySelector('.span-inspector');
  const rect = box?.getBoundingClientRect?.();
  if (!rect) return;
  const headerBottom = Math.max(0, document.querySelector('.app-header')?.getBoundingClientRect?.().bottom || 0);
  if (rect.top >= headerBottom && rect.top <= globalThis.innerHeight - 80) return;
  box.style.scrollMarginTop = `${Math.round(headerBottom) + 12}px`;
  box.scrollIntoView({ block: 'start' });
}

// detail: { loading, error, onRetry, span, merged }. Once loaded, span carries the payload text
// and merged lists the other stored events this row stands for.
const PAYLOAD_FIELDS = ['error_message', 'tool_args_json', 'tool_result_text', 'input_text', 'output_text', 'attributes_json'];

function renderSpanInspector(ctx, listed, detail, { label, decision }) {
  const { el, definitionGrid, errorState, fmtDur, fmtTokens } = ctx.ui;
  // The listed row can combine two stored events, so only the texts come from the
  // loaded span.
  const span = { ...listed };
  if (detail?.span) for (const key of PAYLOAD_FIELDS) span[key] = detail.span[key];
  const meta = [
    { label: 'Span ID', value: span.span_id, mono: true },
    { label: 'Parent Span', value: span.parent_span_id || 'root', mono: true },
    { label: 'Operation', value: span.op_name || '—', mono: true },
    { label: 'Tool', value: span.tool_name || '', mono: true },
    { label: 'Permission', value: decision },
    { label: 'Model', value: span.model || '', mono: true },
    { label: 'Status', value: span.status || 'ok' },
    { label: 'Duration', value: fmtDur(span.duration_ms) },
    { label: 'Tokens', value: (span.input_tokens || span.output_tokens) ? `${fmtTokens(span.input_tokens)} in / ${fmtTokens(span.output_tokens)} out` : '' },
    { label: span.cost_source === 'estimated' ? 'Cost (estimate)' : 'Cost', value: spanCost(span) },
  ];

  const blocksOf = (source) => [
    ['Error Message', source.error_message, true],
    ['Tool Arguments', source.tool_args_json, false],
    ['Tool Result', source.tool_result_text, false],
    ['Input', source.input_text, false],
    ['Output', source.output_text, false],
    ['Attributes', source.attributes_json, false],
  ].filter(([, val]) => val).map(([label, val, isDanger]) => el('div', { class: 'inspector-field' },
    el('div', { class: 'inspector-label' }, label),
    el('pre', { class: isDanger ? 'json-pre json-pre-danger' : 'json-pre' }, prettyPayload(val)),
  ));
  const payloadBlocks = blocksOf(span);
  for (const other of detail?.merged || []) {
    const blocks = blocksOf(other);
    if (blocks.length) payloadBlocks.push(el('p', { class: 'muted text-xs' }, `From the earlier event in this step (${other.span_id})`), ...blocks);
  }

  const renderPayloads = () => {
    if (detail?.loading) return el('p', { class: 'muted text-xs', role: 'status' }, 'Loading span details…');
    if (detail?.error) return errorState(detail.error, detail.onRetry);
    return payloadBlocks.length > 0
      ? el('div', { class: 'span-payloads' }, payloadBlocks)
      : el('p', { class: 'muted text-xs' }, 'No payload fields stored on this span.');
  };

  return el('div', { class: 'span-inspector', dataset: { inspectSpan: span.span_id || '' } },
    el('h4', { class: 'panel-subtitle' }, `Span Inspector · ${label || span.op_name || span.span_id}`),
    definitionGrid(meta),
    renderPayloads(),
  );
}

export function matchLabel(rows, query, selectedId) {
  if (!String(query || '').trim()) return '';
  const matches = findSpans(rows, query);
  if (matches.length === 0) return 'No matches';
  const at = matches.findIndex((r) => r.id === selectedId);
  return at < 0 ? `${matches.length} match${matches.length === 1 ? '' : 'es'}` : `${at + 1} of ${matches.length}`;
}

function renderTraceTools(ctx, model, selected, win) {
  const { el } = ctx.ui;
  const button = (action, text, label) => el('button', {
    type: 'button',
    class: 'btn btn-ghost btn-sm',
    'aria-label': label,
    dataset: { action },
  }, text);
  const find = el('input', {
    type: 'search',
    class: 'trace-find',
    placeholder: 'Find operation, tool, model or status',
    'aria-label': 'Find in this trace',
    onInput: model.onFind,
    onKeydown: model.onFindKey,
  });
  find.value = model.query;
  return el('div', { class: 'waterfall-summary trace-tools' },
    find,
    button('trace-find-prev', '↑', 'Previous match'),
    button('trace-find-next', '↓', 'Next match'),
    el('span', { class: 'muted text-xs trace-find-count', role: 'status' }, matchLabel(model.rows, model.query, model.selectedSpanId)),
    model.rows.some(hasChildren)
      ? [button('trace-collapse-all', 'Collapse all'), button('trace-expand-all', 'Expand all')]
      : null,
    Number(selected?.duration_ms || 0) > 0 ? button('trace-zoom', 'Zoom to span') : null,
    win.zoomed ? button('trace-zoom-reset', 'Reset zoom') : null,
  );
}

function renderTraceBody(ctx, model) {
  const { el, fmtDur, fmtTokens, skeletonRows, errorState, emptyState } = ctx.ui;
  if (model.loading) return skeletonRows(5);
  if (model.error) return errorState(model.error, model.onRetry);
  if (!model.tree) return emptyState('Trace details unavailable');

  const { tree } = model;
  const flat = model.rows;
  if (flat.length === 0) return emptyState('No spans found in this trace');

  const win = timeWindow(tree, flat, model.zoomId);
  const selectedRow = model.selectedSpanId ? flat.find((row) => row.id === model.selectedSpanId) : null;
  const selected = selectedRow?.span;
  const shortcuts = findShortcuts(flat);

  return el('div', null,
    el('div', { class: 'waterfall-summary tabular' },
      el('span', { class: 'badge' }, `${tree.span_count || flat.length} spans`),
      el('span', { class: 'badge' }, fmtDur(tree.duration_ms)),
      el('span', { class: 'badge' }, `${fmtTokens(tree.input_tokens)} in / ${fmtTokens(tree.output_tokens)} out`),
      Number(tree.cost_usd || 0) > 0 ? el('span', { class: 'badge', title: costTitle(tree.cost_usd, tree.cost_estimated) }, fmtCost(tree.cost_usd, tree.cost_estimated)) : null,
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
    el('div', { class: 'subtab-bar', role: 'tablist', 'aria-label': 'Trace views' },
      [['timeline', 'Timeline'], ['transcript', 'Transcript']].map(([id, text]) => el('button', {
        type: 'button',
        role: 'tab',
        class: 'subtab-btn',
        'aria-selected': String(id === (model.transcript ? 'transcript' : 'timeline')),
        dataset: { traceTab: id },
      }, text)),
    ),
    model.transcript ? renderTranscript(ctx, model.transcript) : [renderTraceTools(ctx, model, selected, win),
    el('div', { class: 'trace-columns' },
      createSpanList(ctx, {
        rows: flat,
        collapsed: model.collapsed,
        selectedId: model.selectedSpanId,
        query: model.query,
        win,
        scrollTop: model.scrollTop,
        onKey: model.onKey,
        onKeyUp: model.onKeyUp,
      }),
      selected
        ? renderSpanInspector(ctx, selected, model.detail, selectedRow)
        : el('p', { class: 'muted text-xs waterfall-hint' }, 'Select a span to see its details here.'),
    )],
  );
}

// model: { traceId, tree, rows, loading, error, selectedSpanId, collapsed, query, zoomId,
//   scrollTop, detail, onRetry, onKey, onKeyUp, onFind, onFindKey, transcript }
// transcript is set when that tab is open, and replaces the rows and the inspector.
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
