// Small charts for one measure over time. Positions are percentages, so they fit any
// width without measuring it. The rules are those of the older pages (views/chart.js).
import { axisMax, runs, stepName } from '@app/views/chart.js';
import { type KeyboardEvent, useState } from 'react';
import { TableArea } from './parts';

export interface Step { t: number; point: object | null; value: number | null; soFar: boolean }
type Unit = 'hour' | 'day';

const HEIGHT = 120;
const SPARK_HEIGHT = 28;
const MAX_BARS = 40; // more than this is drawn as a line

function Marks({ steps, max }: { steps: Step[]; max: number }) {
  const width = 100 / steps.length;
  const mid = (i: number) => `${(i + 0.5) * width}%`;
  const y = (v: number | null) => HEIGHT - (v! / max) * (HEIGHT - 6);
  const soFar = (name: string, s: Step) => (s.soFar ? `${name} is-so-far` : name);
  return (
    <>
      {[0, 0.5, 1].map((f) => <line key={f} className="chart-grid" x1={0} x2="100%" y1={y(max * f) - (f ? 0 : 0.5)} y2={y(max * f) - (f ? 0 : 0.5)} />)}
      {runs(steps, false).map(([a, b]) => <rect key={`gap${a}`} className="chart-gap" x={`${a * width}%`} width={`${(b - a + 1) * width}%`} y={0} height={HEIGHT} />)}
      {steps.length <= MAX_BARS
        ? steps.map((s, i) => {
          if (!(s.value! > 0)) return null;
          const height = Math.max(2, HEIGHT - y(s.value));
          // The lower corners are cut off by the edge of the drawing.
          return <rect key={s.t} className={soFar('chart-bar', s)} x={`${(i + 0.14) * width}%`} width={`${0.72 * width}%`} y={HEIGHT - height} height={height + 8} rx={3} />;
        })
        : runs(steps, true).map(([a, b]) => (a === b
          ? <circle key={a} className={soFar('chart-dot', steps[a])} cx={mid(a)} cy={y(steps[a].value)} r={3} />
          : steps.slice(a, b).map((s, n) => (
            <line key={s.t} className={soFar('chart-line', steps[a + n + 1])} x1={mid(a + n)} x2={mid(a + n + 1)} y1={y(s.value)} y2={y(steps[a + n + 1].value)} />
          ))))}
    </>
  );
}

interface ChartProps {
  title: string;
  steps: Step[] | null; // null while nothing is known yet
  unit: Unit;
  format: (v: number) => string;
  details?: (point: any) => string[]; // more lines for one step
}

export function Chart({ title, steps: given, unit, format, details = () => [] }: ChartProps) {
  const steps = given || [];
  const [chosen, choose] = useState(-1);
  const active = Math.min(chosen, steps.length - 1);
  const known = steps.flatMap((s) => (s.value === null ? [] : [s.value]));
  const max = axisMax(steps.map((s) => s.value))!;
  const ends = steps.length > 1 ? [steps[0], steps[Math.floor(steps.length / 2)], steps[steps.length - 1]] : steps;
  const describe = (s: Step) => {
    if (!s.point) return ['No data'];
    return [s.value === null ? 'Nothing measured' : format(s.value), ...details(s.point), ...(s.soFar ? ['so far'] : [])];
  };
  const onKeyDown = (ev: KeyboardEvent) => {
    const to = ({ ArrowLeft: Math.max(0, active - 1), ArrowRight: active + 1, Home: 0, End: steps.length - 1 } as Record<string, number>)[ev.key];
    if (to === undefined || steps.length === 0) return;
    ev.preventDefault();
    choose(Math.min(steps.length - 1, to));
  };
  const at = ((active + 0.5) / steps.length) * 100;
  return (
    <div className="chart">
      <span className="chart-top tabular">{known.some((v) => v > 0) ? format(max) : ''}</span>
      <div
        className="chart-plot"
        tabIndex={0}
        role="img"
        aria-label={known.length === 0
          ? `${title}: ${given ? 'no data' : 'loading'}`
          : `${title} by ${unit}, highest ${format(Math.max(...known))}. Use the arrow keys, or the table below.`}
        onPointerMove={(ev) => {
          const box = ev.currentTarget.getBoundingClientRect();
          if (box.width > 0) choose(Math.max(-1, Math.min(steps.length - 1, Math.floor(((ev.clientX - box.left) / box.width) * steps.length))));
        }}
        onPointerLeave={() => choose(-1)}
        onBlur={() => choose(-1)}
        onFocus={(ev) => { if (active < 0 && ev.currentTarget.matches(':focus-visible')) choose(steps.length - 1); }}
        onKeyDown={onKeyDown}
      >
        <svg className="chart-svg" height={HEIGHT} aria-hidden="true">{given && <Marks steps={steps} max={max} />}</svg>
        {active >= 0 && (
          <>
            <div className="chart-cursor" style={{ left: `${at}%` }} />
            <div className="chart-tip" style={{ left: `${at}%`, transform: `translateX(${-at}%)` }}>
              {describe(steps[active]).map((line, i) => (i === 0 ? <strong key={i}>{line}</strong> : <span key={i}>{line}</span>))}
              <span className="muted">{stepName(steps[active].t, unit)}</span>
            </div>
          </>
        )}
      </div>
      <div className="chart-axis tabular">{ends.map((s) => <span key={s.t}>{stepName(s.t, unit, steps.length <= 25)}</span>)}</div>
      <details className="chart-data">
        <summary>Show as table</summary>
        <TableArea label={`${title} by time`} className="chart-table">
          <table className="data-table">
            <thead><tr><th scope="col">{unit === 'day' ? 'Day' : 'Hour'}</th><th scope="col">{title}</th></tr></thead>
            <tbody>
              {steps.map((s) => <tr key={s.t}><td>{stepName(s.t, unit)}</td><td className="tabular">{describe(s).join(' · ')}</td></tr>)}
            </tbody>
          </table>
        </TableArea>
      </details>
    </div>
  );
}

// A chart for a table row, without an axis.
export function Sparkline({ steps, label }: { steps: Step[]; label: string }) {
  const max = axisMax(steps.map((s) => s.value))!;
  const width = 100 / steps.length;
  const bar = (i: number, n: number, height: number) => ({ x: `${i * width}%`, width: `${n * width}%`, y: SPARK_HEIGHT - height, height });
  return (
    <svg className="issue-spark" height={SPARK_HEIGHT} role="img" aria-label={label}>
      {runs(steps, false).map(([a, b]) => <rect key={`gap${a}`} className="chart-gap" {...bar(a, b - a + 1, SPARK_HEIGHT)} />)}
      {steps.map((s, i) => (s.value! > 0 ? <rect key={s.t} className="chart-bar" {...bar(i + 0.1, 0.8, Math.max(2, (s.value! / max) * SPARK_HEIGHT))} /> : null))}
    </svg>
  );
}
