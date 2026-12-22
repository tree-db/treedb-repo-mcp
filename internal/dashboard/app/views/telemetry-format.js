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
export function fmtCost(usd, estimated = false) {
  const n = Number(usd || 0);
  if (!Number.isFinite(n) || n <= 0) return NO_COST;
  return `${estimated ? '~' : ''}$${n.toFixed(n < 0.01 ? 4 : 3)}`;
}

export function costTitle(usd, estimated = false) {
  if (fmtCost(usd) === NO_COST) return 'No cost reported, and no known price to estimate one';
  return estimated ? 'Estimated from token counts and public list prices. A subscription or discount is not included.' : null;
}
