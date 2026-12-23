// The steps of a trace as rows with bars, and the details of the chosen one. Only rows near the visible
// part are on the page, so a trace with thousands of steps stays fast.
import { fmtDur, fmtTokens } from '@app/components.js';
import { prettyPayload } from '@app/views/telemetry-format.js';
import { barBox, findSpans, fmtTick, hasChildren, ROW_HEIGHT, stepMatch, timeWindow, visibleRange, visibleRows } from '@app/views/trace-rows.js';
import { matchLabel, revealInspector, spanCost } from '@app/views/trace-view.js';
import { type KeyboardEvent, memo, type MouseEvent, useEffect, useLayoutEffect, useMemo, useReducer, useRef, useState } from 'react';
import { ErrorState, Facts } from '../../shared/parts';
import { follow } from './parts';
import type { Goal, Read, Row, Stored } from './trace';

const MAX_INDENT = 24;
const RULER_HEIGHT = 26;
const TICKS = [0, 0.25, 0.5, 0.75, 1];

interface Window { startNs: number; durNs: number; offsetMs: number; zoomed: boolean }

const SpanRow = memo(function SpanRow({ row, at, win, selected, reachable, match, closed }: { row: Row; at: number; win: Window; selected: boolean; reachable: boolean; match: boolean; closed: boolean }) {
  const { span } = row;
  const tone = span.status === 'error' ? 'danger' : span.tool_name ? 'info' : 'ok';
  const name = row.label || (span.tool_name ? `${span.op_name || 'tool'}:${span.tool_name}` : span.op_name || row.id);
  const parent = hasChildren(row);
  const box = barBox(span, win);
  return (
    <button
      type="button"
      role="treeitem"
      className={`waterfall-row${selected ? ' is-selected' : ''}${match ? ' is-match' : ''}`}
      data-span-id={row.id}
      tabIndex={reachable ? 0 : -1}
      aria-selected={selected}
      aria-level={row.depth + 1}
      aria-setsize={row.setSize}
      aria-posinset={row.pos}
      aria-expanded={parent ? !closed : undefined}
      style={{ top: at * ROW_HEIGHT }}
    >
      {/* The arrow stays at the left edge, so it can be reached at any depth and width. */}
      <span className="waterfall-label">
        <span className="waterfall-toggle" aria-hidden="true" data-toggle-span={parent ? row.id : undefined}>{parent && (closed ? '▸' : '▾')}</span>
        <span className={`sdot ${tone}`} aria-hidden="true" style={{ marginLeft: `min(${Math.min(row.depth, MAX_INDENT) * 16}px, 50%)` }} />
        <span className="mono waterfall-op" title={name}>{name}</span>
        {closed && parent && <span className="muted text-xs">{`+${row.end - row.index - 1}`}</span>}
      </span>
      <span className="waterfall-track">
        {box && <span className={`waterfall-bar tone-${tone}`} style={{ left: `${box.left.toFixed(2)}%`, width: `${box.width.toFixed(2)}%` }} />}
      </span>
      <span className="waterfall-dur mono tabular">{fmtDur(span.duration_ms)}</span>
    </button>
  );
});

interface Rows { rows: Row[]; collapsed: Set<string>; selected: string; goal: Goal | null; onToggle: (id: string) => void; onPick: (id: string) => void; onKey: (ev: KeyboardEvent) => void; onKeyUp: () => void }

function SpanList({ rows, collapsed, selected, goal, onToggle, onPick, onKey, onKeyUp, win, matches }: Rows & { win: Window; matches: Set<string> }) {
  const list = useRef<HTMLDivElement>(null);
  const [view, setView] = useState({ top: 0, height: 600 });
  const [held, setHeld] = useState(-1); // the row with the focus
  const shown: Row[] = useMemo(() => visibleRows(rows, collapsed), [rows, collapsed]);

  const measure = () => {
    if (!list.current) return;
    const top = Math.floor(list.current.scrollTop / ROW_HEIGHT) * ROW_HEIGHT;
    const height = list.current.clientHeight || 600;
    setView((old) => (old.top === top && old.height === height ? old : { top, height }));
  };
  const drawing = useRef(0);
  const onScroll = () => { drawing.current ||= requestAnimationFrame(() => { drawing.current = 0; measure(); }); };
  useEffect(() => {
    if (typeof ResizeObserver !== 'function') return;
    const observer = new ResizeObserver(measure); // a taller window shows more rows
    observer.observe(list.current!);
    return () => observer.disconnect();
  }, []);

  const followed = useRef<Goal | null>(null);
  useLayoutEffect(() => {
    if (!goal || followed.current === goal) return;
    followed.current = goal;
    const at = goal.id ? shown.findIndex((row) => row.id === goal.id) : -1;
    if (at < 0) return;
    const node = list.current!;
    const top = at * ROW_HEIGHT;
    const room = (node.clientHeight || 600) - RULER_HEIGHT;
    if (goal.scroll === 'centre') node.scrollTop = Math.max(0, top - (room - ROW_HEIGHT) / 2);
    else if (goal.scroll && top < node.scrollTop) node.scrollTop = top;
    else if (goal.scroll && top + ROW_HEIGHT > node.scrollTop + room) node.scrollTop = top + ROW_HEIGHT - room;
    measure();
    if (goal.focus) [...node.querySelectorAll<HTMLElement>('.waterfall-row')].find((row) => row.dataset.spanId === goal.id)?.focus({ preventScroll: true });
  }, [goal]);

  const selectedAt = selected ? shown.findIndex((row) => row.id === selected) : -1;
  const { start, end } = visibleRange(view.top, view.height, ROW_HEIGHT, shown.length);
  // The selected row, or else the first, is always there, so that the Tab key can reach the list. So is
  // the one with the focus, or the next key would go nowhere.
  const first = Math.max(0, selectedAt);
  const drawn = new Set([first, shown.findIndex((row) => row.index === held)]);
  for (let i = start; i < end; i += 1) drawn.add(i);
  drawn.delete(-1);

  const onClick = (ev: MouseEvent) => {
    const at = ev.target as HTMLElement;
    const id = at.closest<HTMLElement>('.waterfall-row')?.dataset.spanId;
    if (id) (at.closest('[data-toggle-span]') ? onToggle : onPick)(id);
  };
  const onFocus = (ev: { target: Element }) => setHeld(Number(shown.find((row) => row.id === (ev.target as HTMLElement).dataset.spanId)?.index ?? -1));
  return (
    <div ref={list} className="waterfall-list" role="tree" aria-label="Spans" onScroll={onScroll} onKeyDown={onKey} onKeyUp={onKeyUp} onClick={onClick} onFocus={onFocus} onBlur={() => setHeld(-1)}>
      <div className="waterfall-ruler" aria-hidden="true">
        <span>{win.zoomed && `Zoomed, from ${fmtDur(win.offsetMs)}`}</span>
        <span className="waterfall-ticks mono tabular">{TICKS.map((part) => <span key={part}>{fmtTick((win.durNs / 1e6) * part, win.durNs / 1e6, fmtDur)}</span>)}</span>
      </div>
      <div className="waterfall-rows" role="presentation" style={{ height: shown.length * ROW_HEIGHT }}>
        {[...drawn].sort((a, b) => a - b).map((at) => {
          const row = shown[at];
          return <SpanRow key={row.index} row={row} at={at} win={win} selected={at === selectedAt} reachable={at === first} match={matches.has(row.id)} closed={collapsed.has(row.id)} />;
        })}
      </div>
    </div>
  );
}

const KEPT = 20;
interface Detail { stored?: Stored; loading?: boolean; error?: string; retry?: () => void }

// The texts of the chosen step. The last ones that were read are kept.
function useDetail(row: Row | undefined, settling: boolean, read: Read): Detail {
  const kept = useRef(new Map<string, Stored>());
  const [failed, setFailed] = useState({ id: '', error: '' });
  const [tries, again] = useReducer((n: number) => n + 1, 0);
  const [, redraw] = useReducer((n: number) => n + 1, 0);
  const id = row?.hasPayload ? row.id : '';
  useEffect(() => {
    if (!id || settling || kept.current.has(id)) return;
    let current = true; // an answer for a step that is no longer chosen is dropped
    setFailed({ id: '', error: '' });
    read(row!).then((stored) => {
      if (!current) return;
      kept.current.set(id, stored);
      if (kept.current.size > KEPT) kept.current.delete(kept.current.keys().next().value!);
      redraw();
    }, (err: Error) => { if (current) setFailed({ id, error: err?.message || 'Failed to load span details' }); });
    return () => { current = false; };
  }, [id, settling, tries]);
  const stored = kept.current.get(id);
  if (!id || stored) return { stored };
  return failed.id === id ? { error: failed.error, retry: again } : { loading: true };
}

const TEXTS = [['error_message', 'Error Message'], ['tool_args_json', 'Tool Arguments'], ['tool_result_text', 'Tool Result'], ['input_text', 'Input'], ['output_text', 'Output'], ['attributes_json', 'Attributes']];
const textsOf = (span: any) => TEXTS.filter(([key]) => span[key]).map(([key, label]) => (
  <div key={`${span.span_id} ${key}`} className="inspector-field">
    <div className="inspector-label">{label}</div>
    <pre className={key === 'error_message' ? 'json-pre json-pre-danger' : 'json-pre'}>{prettyPayload(span[key])}</pre>
  </div>
));

function Details({ row, detail: { stored, loading, error, retry } }: { row: Row; detail: Detail }) {
  // The row can stand for two stored events, so only the texts come from the stored one.
  const span = { ...row.span, ...(stored && Object.fromEntries(TEXTS.map(([key]) => [key, stored.span[key]]))) };
  const texts = [
    textsOf(span),
    ...(stored?.merged || []).map((other) => {
      const own = textsOf(other);
      return own.length > 0 && [<p key={other.span_id} className="muted text-xs">{`From the earlier event in this step (${other.span_id})`}</p>, own];
    }),
  ].filter((part) => part && part.length > 0);
  let body;
  if (loading) body = <p className="muted text-xs" role="status">Loading span details…</p>;
  else if (error) body = <ErrorState message={error} retry={retry!} />;
  else if (texts.length > 0) body = <div className="span-payloads">{texts}</div>;
  else body = <p className="muted text-xs">No payload fields stored on this span.</p>;
  return (
    <div className="span-inspector">
      <h4 className="panel-subtitle">{`Span Inspector · ${row.label || span.op_name || span.span_id}`}</h4>
      <Facts
        items={[
          { label: 'Span ID', value: span.span_id, mono: true },
          { label: 'Parent Span', value: span.parent_span_id || 'root', mono: true },
          { label: 'Operation', value: span.op_name || '—', mono: true },
          { label: 'Tool', value: span.tool_name, mono: true },
          { label: 'Permission', value: row.decision },
          { label: 'Model', value: span.model, mono: true },
          { label: 'Status', value: span.status || 'ok' },
          { label: 'Duration', value: fmtDur(span.duration_ms) },
          { label: 'Tokens', value: (span.input_tokens || span.output_tokens) && `${fmtTokens(span.input_tokens)} in / ${fmtTokens(span.output_tokens)} out` },
          { label: span.cost_source === 'estimated' ? 'Cost (estimate)' : 'Cost', value: spanCost(span) },
        ]}
      />
      {body}
    </div>
  );
}

interface Props extends Rows { tree: any; settling: boolean; read: Read; onCollapse: (ids: Set<string>) => void; onSelect: (id: string) => void }

export function Timeline({ tree, settling, read, onCollapse, onSelect, ...list }: Props) {
  const { rows, selected, goal } = list;
  const [query, setQuery] = useState('');
  const [zoomed, setZoomed] = useState('');
  const columns = useRef<HTMLDivElement>(null);
  const zoom = useRef<HTMLButtonElement>(null);
  const win: Window = useMemo(() => timeWindow(tree, rows, zoomed), [tree, rows, zoomed]);
  const found: Row[] = useMemo(() => findSpans(rows, query), [rows, query]);
  const matches = useMemo(() => new Set(found.map((row) => row.id)), [found]);
  const row = selected ? rows.find((r) => r.id === selected) : undefined;
  const detail = useDetail(row, settling, read);
  const retry = detail.retry && (() => { // the button goes away
    columns.current!.querySelector<HTMLElement>('.waterfall-row[aria-selected="true"]')?.focus({ preventScroll: true });
    detail.retry!();
  });

  const followed = useRef<Goal | null>(null);
  useLayoutEffect(() => {
    if (followed.current === goal) return;
    followed.current = goal;
    if (goal?.details) follow(goal, () => { if (followed.current === goal) revealInspector(columns.current); });
  }, [goal]);

  const turn = (step: number) => {
    const id = stepMatch(rows, found, selected, step);
    if (id) onSelect(id);
  };
  const button = (text: string, onClick: () => void, label?: string) => <button type="button" className="btn btn-ghost btn-sm" aria-label={label} onClick={onClick}>{text}</button>;
  return (
    <>
      <div className="waterfall-summary trace-tools">
        <input
          type="search"
          className="trace-find"
          placeholder="Find operation, tool, model or status"
          aria-label="Find in this trace"
          value={query}
          onChange={(ev) => setQuery(ev.target.value)}
          onKeyDown={(ev) => {
            if (ev.key !== 'Enter') return;
            ev.preventDefault();
            turn(ev.shiftKey ? -1 : 1);
          }}
        />
        {button('↑', () => turn(-1), 'Previous match')}
        {button('↓', () => turn(1), 'Next match')}
        <span className="muted text-xs trace-find-count" role="status">{matchLabel(rows, query, selected)}</span>
        {rows.some(hasChildren) && (
          <>
            {button('Collapse all', () => onCollapse(new Set(rows.filter(hasChildren).map((r) => r.id))))}
            {button('Expand all', () => onCollapse(new Set()))}
          </>
        )}
        {Number(row?.span.duration_ms || 0) > 0 && <button ref={zoom} type="button" className="btn btn-ghost btn-sm" data-zoom onClick={() => setZoomed(selected)}>Zoom to span</button>}
        {win.zoomed && button('Reset zoom', () => { setZoomed(''); zoom.current?.focus(); })}
      </div>
      <div ref={columns} className="trace-columns">
        <SpanList {...list} win={win} matches={matches} />
        {row ? <Details key={row.id} row={row} detail={{ ...detail, retry }} /> : <p className="muted text-xs waterfall-hint">Select a span to see its details here.</p>}
      </div>
    </>
  );
}
