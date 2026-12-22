// Formatting shared by the Telemetry tabs and the trace page.

export function prettyPayload(raw) {
  if (raw === undefined || raw === null) return '';
  const str = String(raw).trim();
  if (!str) return '';
  if (str.startsWith('{') || str.startsWith('[')) {
    try {
      return JSON.stringify(JSON.parse(str), null, 2);
    } catch {
      return str;
    }
  }
  return str;
}

const NO_COST = '—';

// A missing or zero cost means nobody reported one, not that the work was free.
export function fmtCost(usd) {
  const n = Number(usd || 0);
  if (!Number.isFinite(n) || n <= 0) return NO_COST;
  if (n < 0.01) return `$${n.toFixed(4)}`;
  return `$${n.toFixed(3)}`;
}

export function costTitle(usd) {
  return fmtCost(usd) === NO_COST ? 'No cost reported' : null;
}
