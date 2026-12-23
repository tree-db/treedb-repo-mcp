// A trace as a conversation: prompts, replies and tool calls in order. A part of the steps is on the page,
// and their texts load a few at a time.
import { copyToClipboard, fmtDur, fmtLocalTime, fmtTokens } from '@app/components.js';
import { looksLikeDiff, plainText, renderDiff, renderRich } from '@app/views/rich-text.js';
import { costTitle, fmtCost, prettyPayload } from '@app/views/telemetry-format.js';
import { closeOverflow, firstWindow, MAX_INNER_STEPS, missingText, moveWindow, renderArgs, shownSteps, stepParts, stepText, transcriptSteps, withMergedText } from '@app/views/transcript.js';
import { createElement, Fragment, type ReactNode, useEffect, useLayoutEffect, useMemo, useReducer, useRef } from 'react';
import { flushSync } from 'react-dom';
import { useFrame } from '../../shared/page';
import { EmptyState, ErrorState } from '../../shared/parts';
import { follow } from './parts';
import type { Goal, Read, Row } from './trace';

const LOADS = 5; // at once
const TEXTS_MAX = 400;
const CLIP = 6000;
const TOGETHER_MS = 60;
const ROLE_NAMES: Record<string, string> = { user: 'User', agent: 'Agent', tool: 'Tool', result: 'Tool output', system: 'System', error: 'Error' };

interface Part { start: number; end: number }
interface Step { id: string; role: string; row: Row; loads: boolean; inner: Step[]; win: Part }
interface Text { span?: any; error?: string }
// The rules that both versions of this page use change it in place.
export interface Talk { steps: Step[]; skipped: number; win: Part; texts: Map<string, Text>; loading: Set<string>; open: Set<string>; full: Set<string> }

export function newTalk(rows: Row[], id: string): Talk {
  const { steps, skipped } = transcriptSteps(rows) as { steps: Step[]; skipped: number };
  return { steps, skipped, win: firstWindow(steps, id), texts: new Map(), loading: new Set(), open: new Set(), full: new Set() };
}

const placeOf = (steps: Step[], id: string) => steps.findIndex((step) => step.id === id || step.inner.some((x) => x.id === id));
export const hasStep = (talk: Talk, id: string) => placeOf(talk.steps, id) >= 0;

// Puts a step on the page, and says whether it was not there. A tool call opens with a step inside it.
export function goToStep(talk: Talk, id: string): boolean {
  const at = placeOf(talk.steps, id);
  if (at < 0) return false;
  const there = shownSteps(talk.steps, talk.win, talk.open).some((step: Step) => step.id === id);
  if (at < talk.win.start || at >= talk.win.end) talk.win = firstWindow(talk.steps, id);
  const step = talk.steps[at];
  if (step.id !== id) {
    talk.open.add(step.id);
    if (!step.inner.slice(step.win.start, step.win.end).some((x) => x.id === id)) step.win = firstWindow(step.inner, id);
  }
  closeOverflow(talk.steps, talk.win, talk.open, step.id);
  return !there;
}

// What the functions that both versions share make elements with.
const h = (tag: string, props: Record<string, any> | null, ...children: any[]): ReactNode => {
  const { class: className, ...rest } = props || {};
  return createElement(tag, { ...rest, className }, ...children.flat(Infinity));
};

function draw(text: string, as: string): ReactNode {
  if (as === 'rich') return h('div', { class: 'rich-text' }, renderRich(h, text));
  if (as === 'args') return renderArgs(h, text) as ReactNode;
  if (as === 'error') return <pre className="json-pre json-pre-danger">{plainText(text)}</pre>;
  const plain = plainText(prettyPayload(text));
  return looksLikeDiff(plain) ? renderDiff(h, plain) as ReactNode : <pre className="json-pre">{plain}</pre>;
}

function PartText({ text, as, full, onFull }: { text: string; as: string; full: boolean; onFull: () => void }) {
  const cut = !full && text.length > CLIP;
  // Arguments that are cut are no longer valid JSON, so they are shown as text.
  const body = useMemo(() => draw(cut ? text.slice(0, CLIP) : text, as), [text, as, cut]);
  return (
    <>
      {body}
      {cut && <button type="button" className="btn btn-ghost btn-sm" onClick={onFull}>{`Show all ${text.length.toLocaleString()} characters`}</button>}
    </>
  );
}

function Numbers({ span }: { span: any }) {
  const tokens = (n: unknown, unit: string) => Number(n || 0) > 0 && `${fmtTokens(n)} ${unit}`;
  const estimated = span.cost_source === 'estimated';
  const bits = [
    tokens(span.input_tokens, 'in'),
    tokens(span.cache_read_tokens, 'cached'),
    tokens(span.reasoning_tokens, 'reasoning'),
    tokens(span.output_tokens, 'out'),
    Number(span.duration_ms || 0) > 0 && fmtDur(span.duration_ms),
    Number(span.cost_usd || 0) > 0 && <span title={costTitle(span.cost_usd, estimated) || undefined}>{fmtCost(span.cost_usd, estimated)}</span>,
    span.start_ns && fmtLocalTime(Number(span.start_ns) / 1e6),
  ].filter(Boolean);
  return <span className="step-numbers muted tabular">{bits.map((bit, i) => <Fragment key={i}>{i > 0 && ' · '}{bit}</Fragment>)}</span>;
}

interface Props { talk: Talk; selected: string; goal: Goal | null; read: Read; onDetails: (id: string) => void }

// Where the reader is: the first step on the screen.
function topStep(pane: HTMLElement | null) {
  for (const node of pane?.querySelectorAll('[data-step]') || []) {
    const { top } = node.getBoundingClientRect();
    if (top >= 0) return { node, top };
  }
  return null;
}

export function Transcript({ talk, selected, goal, read, onDetails }: Props) {
  const { ui } = useFrame();
  const pane = useRef<HTMLDivElement>(null);
  const [, redraw] = useReducer((n: number) => n + 1, 0);
  const visible = useRef(false);
  const waiting = useRef<ReturnType<typeof setTimeout>>(undefined);

  // What changes above the reader does not move what they read. When the button that was pressed goes
  // away, the focus goes to the first one of its step, or else to one that shows other steps.
  const change = (what?: () => void) => {
    const before = topStep(pane.current);
    const held = document.activeElement;
    const inside = pane.current?.contains(held) ? held!.closest('[data-step]') : undefined;
    what?.();
    flushSync(redraw);
    if (inside !== undefined && !held!.isConnected) {
      const near = (inside?.isConnected && inside.querySelector('button')) || pane.current?.querySelector<HTMLElement>('[data-move]');
      if (near) near.focus({ preventScroll: true });
    }
    if (!before?.node.isConnected) return;
    const by = before.node.getBoundingClientRect().top - before.top;
    if (Math.abs(by) > 1) window.scrollBy(0, by);
  };

  const loadStep = async (step: Step) => {
    talk.loading.add(step.id);
    let text: Text;
    try {
      const { span, merged } = await read(step.row);
      text = { span: withMergedText(span, merged) };
    } catch (err) {
      text = { error: (err as Error)?.message || 'Failed to load this step' };
    }
    talk.loading.delete(step.id);
    talk.texts.set(step.id, text);
    if (!visible.current) return;
    loadTexts();
    // Answers that come together are drawn once.
    waiting.current ??= setTimeout(() => {
      waiting.current = undefined;
      if (visible.current) change();
    }, TOGETHER_MS);
  };
  const loadTexts = () => {
    const shown: Step[] = shownSteps(talk.steps, talk.win, talk.open);
    if (talk.texts.size > TEXTS_MAX) {
      const keep = new Set(shown.map((step) => step.id));
      for (const id of talk.texts.keys()) if (!keep.has(id)) talk.texts.delete(id);
    }
    for (const step of shown) {
      if (talk.loading.size >= LOADS) return;
      if (step.loads && !talk.texts.has(step.id) && !talk.loading.has(step.id)) void loadStep(step);
    }
  };
  useEffect(() => {
    visible.current = true;
    loadTexts();
    return () => { visible.current = false; };
  });

  const followed = useRef<Goal | null>(null);
  useLayoutEffect(() => {
    if (!goal || followed.current === goal) return;
    followed.current = goal;
    const step = [...pane.current?.querySelectorAll<HTMLElement>('[data-step]') || []].find((node) => node.dataset.step === goal.id);
    follow(goal, () => { if (followed.current === goal) step?.scrollIntoView({ block: 'start' }); });
  }, [goal]);

  const toggle = (key: string) => change(() => {
    if (!talk.open.delete(key)) talk.open.add(key);
    closeOverflow(talk.steps, talk.win, talk.open, key);
  });
  const copy = async (text: string, done: string) => {
    const ok = await copyToClipboard(text);
    ui.emitToast(ok ? done : 'Nothing was copied', ok ? 'ok' : 'warn');
  };
  const copyLink = (id: string) => {
    const url = new URL(location.href);
    url.searchParams.set('tab', 'transcript');
    url.searchParams.set('span_id', id);
    void copy(url.href, 'Copied a link to this step');
  };

  const partOf = (step: Step, part: { label: string; text: string; as: string }, i: number) => {
    const key = `${step.id}|${i}`;
    const closed = part.as === 'closed'; // what was sent to the model starts closed
    const open = !closed || talk.open.has(key);
    return (
      <div key={i} className="step-part">
        {closed && <button type="button" className="btn btn-ghost btn-sm" aria-expanded={open} onClick={() => toggle(key)}>{`${open ? 'Hide' : 'Show'} the prompt sent to the model`}</button>}
        {!closed && part.label && <div className="inspector-label">{part.label}</div>}
        {open && <PartText text={part.text} as={part.as} full={talk.full.has(key)} onFull={() => change(() => talk.full.add(key))} />}
      </div>
    );
  };

  const stepOf = (step: Step) => {
    const { row, role } = step;
    const text = talk.texts.get(step.id);
    const name = [ROLE_NAMES[role], row.span.tool_name || (role === 'agent' && row.span.model)].filter(Boolean).join(' · ');
    const button = (label: string, title: string, onClick: () => void) => <button type="button" className="btn btn-ghost btn-sm" aria-label={`${title}: ${name}`} onClick={onClick}>{label}</button>;
    let body;
    if (text?.error) body = <ErrorState message={text.error} retry={() => change(() => talk.texts.delete(step.id))} />;
    else if (step.loads && !text) body = <p className="muted text-xs" role="status">Loading…</p>;
    else {
      const parts = stepParts(role, text?.span || {});
      body = parts.length > 0 ? parts.map((part, i) => partOf(step, part, i)) : <p className="muted text-xs">{missingText(role, row.span)}</p>;
    }
    const open = talk.open.has(step.id);
    const inner = step.inner.length;
    return (
      <li key={step.id} className={`step step-${role}${step.id === selected ? ' step-selected' : ''}`} data-step={step.id}>
        <div className="step-head">
          <strong>{name}</strong>
          {row.span.status === 'error' && <span className="badge badge-danger">error</span>}
          {row.decision && <span className="badge">{`permission: ${row.decision}`}</span>}
          <Numbers span={row.span} />
          <span className="step-actions">
            {text?.span && button('Copy text', 'Copy text', () => void copy(stepText(role, text.span), 'Copied the step'))}
            {button('Copy link', 'Copy link', () => copyLink(step.id))}
            {button('Details', 'Show in timeline', () => onDetails(step.id))}
          </span>
        </div>
        {body}
        {inner > 0 && (
          <div className="step-inner">
            <button type="button" className="btn btn-ghost btn-sm" aria-expanded={open} onClick={() => toggle(step.id)}>{`${open ? 'Hide' : 'Show'} ${inner} step${inner === 1 ? '' : 's'} inside this call`}</button>
            {open && stepsOf(step.inner, step.win, step)}
          </div>
        )}
      </li>
    );
  };

  // A part of the steps, with buttons to the others. owner is the tool call that they are inside.
  const stepsOf = (steps: Step[], { start, end }: Part, owner?: Step) => {
    const move = (to: string, text: string) => (
      <button
        type="button"
        className="btn btn-ghost btn-sm"
        data-move={to}
        onClick={() => change(() => {
          if (owner) owner.win = moveWindow(owner.win, steps.length, to, MAX_INNER_STEPS);
          else talk.win = moveWindow(talk.win, steps.length, to);
          closeOverflow(talk.steps, talk.win, talk.open, owner?.id);
        })}
      >
        {text}
      </button>
    );
    const bars = !owner || steps.length > end - start;
    const more = end < steps.length;
    return (
      <>
        {bars && (
          <div className="waterfall-summary">
            <span className="muted text-xs tabular" role="status">{`Steps ${start + 1}–${end} of ${steps.length}`}</span>
            {start > 0 && <>{move('first', 'First')}{move('earlier', 'Show earlier')}</>}
            {more && move('last', 'Latest')}
            {!owner && talk.skipped > 0 && <span className="muted text-xs">{`${talk.skipped} client event${talk.skipped === 1 ? ' is' : 's are'} only in the timeline.`}</span>}
          </div>
        )}
        <ol className="transcript" start={start + 1}>{steps.slice(start, end).map(stepOf)}</ol>
        {bars && <div className="waterfall-summary">{more && <>{move('later', 'Show more')}{move('last', 'Latest')}</>}</div>}
      </>
    );
  };

  if (talk.steps.length === 0) return <EmptyState title="No prompts, replies or tool calls in this trace">It holds only client internals. The timeline shows them.</EmptyState>;
  return <div ref={pane} className="transcript-pane">{stepsOf(talk.steps, talk.win)}</div>;
}
