// The rules of the small chart for one measure over time.

export const STEP_MS = { hour: 3_600_000, day: 86_400_000 } as const;
export type ChartStepUnit = keyof typeof STEP_MS;

export interface ChartStep<P = any> {
  t: number;
  point: P | null;
  value: number | null;
  soFar: boolean;
}

// The axis ends at a round number at or above the largest value.
export function axisMax(values: (number | null | undefined)[]): number {
  const top = Math.max(0, ...values.filter((v): v is number => v !== null && v !== undefined));
  if (!(top > 0)) return 1;
  const unit = 10 ** Math.floor(Math.log10(top));
  return [1, 2, 4, 5, 10].map((n) => n * unit).find((v) => v >= top * (1 - 1e-9)) ?? 10 * unit;
}

// One entry for every step from one time to another. A step the server did not
// report has the value null, which is a gap and not a zero.
export function fillSteps<P extends { t: string }>(
  points: P[] | null | undefined,
  fromMs: number,
  toMs: number,
  step: ChartStepUnit,
  value: (point: P) => number | null,
): ChartStep<P>[] {
  const size = STEP_MS[step];
  const known = new Map((points || []).map((p) => [Math.floor(Date.parse(p.t) / size), p]));
  const out: ChartStep<P>[] = [];
  for (let i = Math.floor(fromMs / size); i * size < toMs; i += 1) {
    const point = known.get(i) || null;
    // The current hour or day is still filling up, so it is drawn lighter.
    out.push({ t: i * size, point, value: point ? value(point) : null, soFar: (i + 1) * size > toMs });
  }
  return out;
}

// Runs of neighbouring steps that have, or do not have, a value: [first, last].
export function runs(steps: { value: number | null }[], hasValue: boolean): [number, number][] {
  const out: [number, number][] = [];
  steps.forEach((s, i) => {
    if ((s.value !== null) !== hasValue) return;
    const last = out[out.length - 1];
    if (last && last[1] === i - 1) last[1] = i;
    else out.push([i, i]);
  });
  return out;
}

// The change from one period to the one before, or null if there is none to show.
export function change(now: number | null | undefined, before: number | null | undefined): { direction: 'same' | 'up' | 'down'; text: string } | null {
  if (!before || !(before > 0) || now === null || now === undefined || !Number.isFinite(now)) return null;
  const pct = ((now - before) / before) * 100;
  if (Math.abs(pct) < 0.5) return { direction: 'same', text: 'No change' };
  const size = Math.abs(pct) >= 1000 ? `${(now / before).toFixed(0)}×` : `${Math.abs(pct).toFixed(0)}%`;
  return pct > 0 ? { direction: 'up', text: `▲ ${size}` } : { direction: 'down', text: `▼ ${size}` };
}

// Hours are shown in local time. Days are UTC days, so they are named in UTC.
export function stepName(t: number, step: ChartStepUnit, short = false): string {
  const opts: Intl.DateTimeFormatOptions = step === 'day'
    ? { month: 'short', day: 'numeric', timeZone: 'UTC' }
    : { ...(short ? {} : { month: 'short', day: 'numeric' }), hour: '2-digit', minute: '2-digit' };
  return new Date(t).toLocaleString(undefined, opts) + (step === 'day' && !short ? ' (UTC)' : '');
}
