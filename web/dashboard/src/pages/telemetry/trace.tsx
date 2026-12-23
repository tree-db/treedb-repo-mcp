// The page of one trace: its steps on a timeline, or as a conversation. The address names the trace,
// the chosen step and the tab.
import { fmtDur, fmtTokens } from '@app/components.js';
import { costTitle, fmtCost } from '@app/views/telemetry-format.js';
import { expandTo, flattenSpanTree, keyAction, rowIdFor } from '@app/views/trace-rows.js';
import { findShortcuts } from '@app/views/trace-view.js';
import { Activity, type KeyboardEvent, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { useFrame } from '../../shared/page';
import { EmptyState, ErrorState, Skeleton } from '../../shared/parts';
import { useSummary } from './parts';
import { Timeline } from './timeline';
import { goToStep, hasStep, newTalk, type Talk, Transcript } from './transcript';

export interface Row { id: string; span: any; label: string; decision: string; depth: number; parent: number; index: number; end: number; pos: number; setSize: number; hasPayload: boolean; mergedIds: string[] }
// What a row holds: its stored event, and any earlier one that it stands for too.
export interface Stored { span: any; merged: any[] }
export type Read = (row: Row) => Promise<Stored>;
// A step to bring into view. Each one is followed once, or again after the browser has put back the
// scroll position of an earlier page, which it does after Back and Forward.
export interface Goal { id: string; scroll?: 'centre' | 'near'; focus?: boolean; details?: boolean; again?: boolean }

const NO_ROWS: Row[] = [];
const TABS = [['timeline', 'Timeline'], ['transcript', 'Transcript']];
const SHORTCUTS = [['error', 'First error'], ['slowest', 'Slowest step'], ['costliest', 'Costliest']];
const ROW_KEYS = new Set(['ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'Home', 'End']);
// Holding an arrow key passes many steps. Only the one where it stops is loaded and put in the address.
const SETTLE_MS = 200;
// Longer than the pause before a held key starts to repeat. It also ends a move whose key release was
// missed, for example because the window lost the focus.
const KEY_HELD_MS = 1500;

export function Trace({ id: traceId, onBack }: { id: string; onBack: () => void }) {
  const frame = useFrame();
  const { api, state, ui } = frame;
  const inAddress = { step: (state.params?.span_id || '').trim(), tab: state.params?.tab === 'transcript' ? 'transcript' : 'timeline' };
  const [loaded, setLoaded] = useState<{ tree?: any; rows: Row[]; error: string } | null>(null);
  const [tab, setTab] = useState(inAddress.tab);
  const [selected, setSelected] = useState(inAddress.step);
  const latest = useRef({ id: selected, tab }); // also when an answer and an address come together
  const [collapsed, setCollapsed] = useState(() => new Set<string>());
  const [goal, setGoal] = useState<Goal | null>(null);
  const [opened] = useState(() => new Set<string>());
  const panel = useRef<HTMLDivElement>(null);
  const known = useRef(inAddress.step); // the step in the address, as far as this page knows
  const talk = useRef<Talk | null>(null);
  const rows = loaded?.rows || NO_ROWS;
  useSummary(true, 0, null);

  const base = `/api/traces/${encodeURIComponent(traceId)}`;
  const load = async () => {
    setLoaded(null);
    try {
      const tree = await api.get(`${base}?payloads=0&view=turns`);
      setLoaded({ tree, rows: flattenSpanTree(tree?.roots) as Row[], error: '' });
    } catch (err) {
      setLoaded({ rows: NO_ROWS, error: (err as Error)?.message || 'Failed to load trace tree' });
    }
  };
  const asked = useRef(false);
  useEffect(() => { // once, not each time that somebody comes back from another tab
    if (!asked.current) void load();
    asked.current = true;
  }, []);
  const read: Read = async (row) => {
    const [span, ...merged] = await Promise.all([row.id, ...row.mergedIds].map(async (id) => {
      const data = await api.get(`${base}/spans/${encodeURIComponent(id)}`);
      if (!data?.span) throw new Error('Span details unavailable');
      return data.span;
    }));
    return { span, merged };
  };

  // A move by keyboard that has not come to rest.
  const moving = useRef<{ id: string; timer: ReturnType<typeof setTimeout> } | null>(null);
  const [settling, setSettling] = useState(false);
  const stop = () => {
    clearTimeout(moving.current?.timer);
    moving.current = null;
    setSettling(false);
  };
  const settle = (id: string, delay: number) => {
    clearTimeout(moving.current?.timer);
    moving.current = { id, timer: setTimeout(() => { stop(); remember(id); }, delay) };
    setSettling(true);
  };
  useEffect(() => stop, []);

  const choose = (id: string, on = latest.current.tab) => {
    latest.current = { id, tab: on };
    setSelected(id);
    setTab(on);
  };
  // Choosing a step needs no refresh, so only the address changes.
  const remember = (id: string) => {
    if (ui.setTraceParams(traceId, { span_id: id }) !== false) known.current = id;
  };
  const openTalk = () => (talk.current ??= newTalk(rows, selected));
  const show = (name: string, on = tab, fromAddress = false) => {
    stop();
    const id = rowIdFor(rows, name);
    choose(id, on);
    const open = new Set(collapsed);
    expandTo(rows, open, id);
    setCollapsed(open);
    // Steps that were already on the page are found where the reader left them.
    const moved = on === 'transcript' && rows.length > 0 ? goToStep(openTalk(), id) : true;
    setGoal({ id, scroll: 'centre', details: true, again: fromAddress && moved });
  };
  const turnTo = (next: string, id = selected) => {
    if (next === tab) return;
    if (id) known.current = id;
    ui.setTraceParams(traceId, { tab: next === 'transcript' ? next : '', ...(id ? { span_id: id } : {}) });
    show(id, next);
  };
  const select = (id: string) => {
    // The transcript leaves out what is internal to a client. That is shown on the timeline.
    if (tab === 'transcript' && !hasStep(openTalk(), id)) return turnTo('timeline', id);
    show(id);
    remember(id);
  };
  const toggle = (id: string) => {
    const next = new Set(collapsed);
    if (!next.delete(id)) next.add(id);
    setCollapsed(next);
  };
  const pick = (id: string) => {
    stop();
    choose(id);
    setGoal({ id, details: true });
    remember(id);
  };
  const onKey = (ev: KeyboardEvent) => {
    if (ev.altKey || ev.ctrlKey || ev.metaKey) return;
    // The row with the focus can be another one than the selected, whose row may be hidden.
    const at = (ev.target as HTMLElement).dataset.spanId || selected;
    const action = keyAction(rows, collapsed, at, ev.key) as { select?: string; collapse?: string; expand?: string } | null;
    // At the end of the list too, or the browser would scroll away from the row.
    if (ROW_KEYS.has(ev.key)) ev.preventDefault();
    if (!action) {
      if (ev.repeat && moving.current) settle(moving.current.id, KEY_HELD_MS); // held at the end of the list
      return;
    }
    if (action.select) {
      choose(action.select);
      settle(action.select, KEY_HELD_MS);
    } else toggle(at);
    setGoal({ id: action.select || at, scroll: 'near', focus: true });
  };

  // Back, Forward and links. An ordinary refresh does not end a move by keyboard that is not in the address yet.
  useLayoutEffect(() => {
    const { step } = inAddress;
    if (inAddress.tab !== tab || (rowIdFor(rows, step) !== selected && (step !== known.current || !moving.current))) {
      show(step, inAddress.tab, true);
    }
    known.current = step;
  }, [frame]);

  const shown = useRef<typeof loaded | undefined>(undefined);
  useLayoutEffect(() => {
    if (shown.current === loaded) return;
    shown.current = loaded;
    const id: string = rowIdFor(rows, latest.current.id);
    if (rows.length > 0 && id) {
      choose(id);
      setGoal({ id, scroll: 'centre' });
      if (latest.current.tab === 'transcript') {
        goToStep(openTalk(), id);
        return;
      }
    }
    const { top } = panel.current!.getBoundingClientRect();
    if (top < 0 || top > window.innerHeight / 2) panel.current!.scrollIntoView({ block: 'start' });
  }, [loaded]);
  // What had the focus in the other tab is out of sight now, for example the button that led here.
  useLayoutEffect(() => {
    const find = (css: string) => panel.current!.querySelector<HTMLElement>(css);
    const from = (css: string) => document.activeElement?.closest(css);
    let next;
    if (tab === 'timeline' && from('.transcript-pane')) next = find('[data-zoom]') || find('.waterfall-row[aria-selected="true"]');
    else if (tab === 'transcript' && from('.trace-tools, .trace-columns')) next = find('.transcript-pane [data-move]');
    next?.focus({ preventScroll: true });
  }, [tab]);

  let body;
  if (!loaded) body = <Skeleton rows={5} />;
  else if (loaded.error) body = <ErrorState message={loaded.error} retry={() => void load()} />;
  else if (!loaded.tree) body = <EmptyState title="Trace details unavailable" />;
  else if (rows.length === 0) body = <EmptyState title="No spans found in this trace" />;
  else {
    const { tree } = loaded;
    const shortcuts: Record<string, string | null> = findShortcuts(rows);
    opened.add(tab);
    body = (
      <div>
        <div className="waterfall-summary tabular">
          <span className="badge">{`${tree.span_count || rows.length} spans`}</span>
          <span className="badge">{fmtDur(tree.duration_ms)}</span>
          <span className="badge">{`${fmtTokens(tree.input_tokens)} in / ${fmtTokens(tree.output_tokens)} out`}</span>
          {Number(tree.cost_usd || 0) > 0 && <span className="badge" title={costTitle(tree.cost_usd, tree.cost_estimated) || undefined}>{fmtCost(tree.cost_usd, tree.cost_estimated)}</span>}
          {Number(tree.error_count || 0) > 0 && <span className="badge badge-danger">{`${tree.error_count} errors`}</span>}
          {tree.has_cycles && <span className="badge badge-warn">cycle-safe pruned</span>}
          {SHORTCUTS.map(([kind, text]) => shortcuts[kind] && <button key={kind} type="button" className="btn btn-ghost btn-sm trace-shortcut" onClick={() => select(shortcuts[kind]!)}>{text}</button>)}
        </div>
        <div className="subtab-bar" role="tablist" aria-label="Trace views">
          {TABS.map(([name, text]) => <button key={name} type="button" role="tab" className="subtab-btn" aria-selected={name === tab} onClick={() => turnTo(name)}>{text}</button>)}
        </div>
        {opened.has('timeline') && (
          <Activity mode={tab === 'timeline' ? 'visible' : 'hidden'}>
            <Timeline
              tree={tree}
              rows={rows}
              collapsed={collapsed}
              selected={selected}
              goal={goal}
              settling={settling}
              read={read}
              onCollapse={setCollapsed}
              onToggle={toggle}
              onPick={pick}
              onSelect={select}
              onKey={onKey}
              onKeyUp={() => { if (moving.current) settle(moving.current.id, SETTLE_MS); }}
            />
          </Activity>
        )}
        {opened.has('transcript') && (
          <Activity mode={tab === 'transcript' ? 'visible' : 'hidden'}>
            <Transcript talk={openTalk()} selected={selected} goal={goal} read={read} onDetails={(id) => turnTo('timeline', id)} />
          </Activity>
        )}
      </div>
    );
  }
  return (
    <div ref={panel} className="panel-card waterfall-panel">
      <div className="panel-head">
        <div className="drawer-head-title">
          <h3 className="panel-title">Trace</h3>
          <span className="badge mono">{traceId}</span>
        </div>
        <button type="button" className="btn btn-ghost btn-sm trace-back" onClick={onBack}>Back to traces</button>
      </div>
      {body}
    </div>
  );
}
