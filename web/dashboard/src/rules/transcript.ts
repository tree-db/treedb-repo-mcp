// One trace as a conversation: prompts, replies and tool calls in order.

import { hasChildren, type SpanRow } from './trace-rows';
import { keepAsSent, prettyPayload } from './telemetry-format';
import { type ElementFactory, plainText } from './rich-text';

export const STEP_PAGE = 20;
const MAX_STEPS = 200; // drawn at once, with those inside opened tool calls
export const MAX_INNER_STEPS = 60; // drawn at once inside one tool call
const MAX_OUTER_STEPS = MAX_STEPS - MAX_INNER_STEPS; // so that one call can always be open
const MAX_ARGS = 200; // more than this are shown as one block of text

export interface StepWindow {
  start: number;
  end: number;
}

export interface TranscriptStep {
  id: string;
  role: string;
  row: SpanRow;
  loads: boolean;
  inner: TranscriptStep[];
  win: StepWindow;
}

// Which part of a conversation a span is, or '' for client internals.
export function stepRole({ span, label }: { span: any; label?: string }): string {
  if (span.tool_name || span.op_name === 'execute_tool') return 'tool';
  if (span.op_name === 'user_input' || label === 'user_prompt') return 'user';
  if (span.op_name === 'chat') return 'agent';
  if (span.op_name === 'generic') return 'result'; // agy does not say which call it answers
  if (span.op_name === 'system_message') return 'system';
  // Wraps a whole review and is no reply, though it names the model.
  if (span.op_name === 'autoreview') return span.status === 'error' ? 'error' : '';
  // Clients name their model calls freely, such as llm.chat or agent.turn.
  if (span.model || Number(span.input_tokens || 0) + Number(span.output_tokens || 0) > 0) return 'agent';
  return span.status === 'error' ? 'error' : '';
}

// Steps in order. Work a tool started, such as a subagent, goes in that tool's
// inner list, which has its own window. skipped counts spans that are not part of the conversation.
export function transcriptSteps(rows: SpanRow[]): { steps: TranscriptStep[]; skipped: number } {
  const steps: TranscriptStep[] = [];
  const owner = new Map<number, TranscriptStep>(); // row index -> the tool step it is inside
  let skipped = 0;
  for (const row of rows) {
    const inside = owner.get(row.parent) || null;
    const role = stepRole(row);
    if (!role) {
      // A parent made only for this view is not an event the client sent.
      if (!(hasChildren(row) && String(row.id).startsWith('view-'))) skipped += 1;
      if (inside) owner.set(row.index, inside);
      continue;
    }
    const step: TranscriptStep = {
      id: row.id || `row-${row.index}`,
      role,
      row,
      loads: Boolean(row.id && row.hasPayload),
      inner: [],
      win: { start: 0, end: 0 },
    };
    (inside ? inside.inner : steps).push(step);
    if (inside || role === 'tool') owner.set(row.index, inside || step);
  }
  // Rows come one branch at a time. A conversation is read by time.
  const byTime = (a: TranscriptStep, b: TranscriptStep) => Number(a.row.span.start_ns || 0) - Number(b.row.span.start_ns || 0);
  steps.sort(byTime);
  for (const step of steps) {
    step.inner.sort(byTime);
    step.win = firstWindow(step.inner, '');
  }
  return { steps, skipped };
}

// The range of steps to draw. A link to a step starts at that step.
export function firstWindow(steps: TranscriptStep[], id: string): StepWindow {
  const at = Math.max(0, steps.findIndex((s) => s.id === id || s.inner.some((x) => x.id === id)));
  return { start: at, end: Math.min(steps.length, at + STEP_PAGE) };
}

export function moveWindow({ start, end }: StepWindow, count: number, move: string, max = MAX_OUTER_STEPS): StepWindow {
  if (move === 'first') return { start: 0, end: Math.min(count, STEP_PAGE) };
  if (move === 'last') return { start: Math.max(0, count - STEP_PAGE), end: count };
  if (move === 'earlier') {
    const next = Math.max(0, start - STEP_PAGE);
    return { start: next, end: Math.min(end, next + max) };
  }
  const next = Math.min(count, end + STEP_PAGE);
  return { start: Math.max(start, next - max), end: next };
}

// Steps on screen, with those inside opened tools.
export function shownSteps(steps: TranscriptStep[], win: StepWindow, open: Set<string>): TranscriptStep[] {
  return steps.slice(win.start, win.end).flatMap((s) => (open.has(s.id) ? [s, ...s.inner.slice(s.win.start, s.win.end)] : [s]));
}

// Close the tool calls that were opened first until the page is within its limit.
// keep is the call the reader is using now.
export function closeOverflow(steps: TranscriptStep[], win: StepWindow, open: Set<string>, keep = ''): void {
  const calls = new Set(steps.slice(win.start, win.end).filter((s) => s.inner.length > 0).map((s) => s.id));
  for (const id of [...open]) {
    if (shownSteps(steps, win, open).length <= MAX_STEPS) return;
    if (id !== keep && calls.has(id)) open.delete(id);
  }
}

// Claude Code repeats its event name as the text of the event. That is not content.
const content = (v: unknown) => (/^claude_code\.[a-z_]+$/.test(String(v || '').trim()) ? '' : String(v || ''));

// A step can stand for two stored events. Text that only the earlier one has is kept.
export function withMergedText(span: any, merged: any[]): any {
  const out = { ...span };
  for (const key of ['tool_args_json', 'tool_result_text', 'input_text', 'output_text', 'error_message']) {
    const text = content(out[key]) ? '' : merged.map((other) => content(other[key])).find(Boolean);
    if (text) out[key] = text;
  }
  return out;
}

export interface StepPart {
  label: string;
  text: string;
  as: string;
}

// The text of a step, in the order it is read.
export function stepParts(role: string, span: any): StepPart[] {
  const parts: StepPart[] = [];
  const add = (label: string, text: string, as: string) => { if (text) parts.push({ label, text, as }); };
  if (role === 'tool') {
    // OpenInference and GenAI clients send a tool's arguments as its input.
    add('Arguments', content(span.tool_args_json) || content(span.input_text), 'args');
    add('Result', content(span.tool_result_text), 'output');
  } else {
    const input = content(span.input_text);
    // Pi sends the user's message with the first reply to it. Other clients send all
    // that the model was given, often the whole conversation, so that starts closed.
    if (role === 'agent' && span.client === 'pi') add('User', input, 'rich');
    else if (role === 'agent') add('Prompt sent to the model', input, 'closed');
    else add('', input, 'rich');
  }
  if (!parts.some((p) => p.label === 'Result')) add('', content(span.output_text), role === 'agent' || role === 'user' ? 'rich' : 'output');
  add('Error', content(span.error_message), 'error');
  return parts;
}

export function missingText(role: string, span: any): string {
  if (span?.payload_stripped) return 'The text of this step is not available. It was deleted after its retention period, or your access leaves it out.';
  if (span?.client === 'claude-code') {
    if (role === 'user') return 'Claude Code did not send this prompt. It does only when OTEL_LOG_USER_PROMPTS=1 is set.';
    if (role === 'tool') return 'Claude Code did not send the arguments or result.';
    if (role === 'agent') return 'Claude Code did not send this reply.';
  }
  return role === 'agent' ? 'No reply text was sent for this step.' : 'No text was sent for this step.';
}

export function stepText(role: string, span: any): string {
  return stepParts(role, span).map((p) => (p.label ? `${p.label}:\n${prettyPayload(p.text)}` : p.text)).join('\n\n');
}

export function renderArgs(el: ElementFactory, text: string): any {
  let entries: [string, string][] | null = null;
  try {
    const args = keepAsSent(text) ? null : JSON.parse(text);
    if (args && typeof args === 'object' && !Array.isArray(args)) {
      entries = Object.entries(args).map(([key, value]) => [key, typeof value === 'string' ? value : JSON.stringify(value, null, 2)]);
    }
  } catch { /* not JSON, or nested too deeply to format */ }
  if (!entries || entries.length > MAX_ARGS) return el('pre', { class: 'json-pre' }, plainText(text));
  // One entry per argument keeps line breaks in commands and edits readable.
  return el('dl', { class: 'step-args' }, entries.map(([key, value]) => [
    el('dt', null, key),
    el('dd', null, el('pre', { class: 'json-pre' }, plainText(value))),
  ]));
}
