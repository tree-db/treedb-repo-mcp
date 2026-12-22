// Formatting shared by the Telemetry tabs and the trace page.

const MAX_DEPTH = 40;

// JSON that must be shown as it is. JSON.parse rounds a number with more digits than
// JavaScript keeps, such as a large ID. Indenting deep nesting makes a short text huge.
export function keepAsSent(json) {
  const bare = json.replace(/"[^"\\]*(?:\\[^][^"\\]*)*"/g, '""');
  let depth = 0;
  for (const c of bare) {
    if (c === '{' || c === '[') depth += 1;
    else if (c === '}' || c === ']') depth -= 1;
    if (depth > MAX_DEPTH) return true;
  }
  return (bare.match(/\d[\d.]*(?:[eE][+-]?\d+)?/g) || []).some((n) => n.replace(/[eE].*|\D/g, '').length > 15 || /[eE][+-]?\d{3}/.test(n));
}

export function prettyPayload(raw) {
  if (raw === undefined || raw === null) return '';
  const str = String(raw).trim();
  if (!str) return '';
  if (str.startsWith('{') || str.startsWith('[')) {
    if (keepAsSent(str)) return str;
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
// Text with every query word marked. All of it stays text.
export function markMatches(el, text, query) {
  const words = [...new Set(String(query || '').trim().split(/\s+/).filter(Boolean))]
    .sort((a, b) => b.length - a.length)
    .map((w) => w.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'));
  if (words.length === 0) return [String(text)];
  return String(text).split(new RegExp(`(${words.join('|')})`, 'i')).map((part, i) => (i % 2 ? el('mark', null, part) : part));
}

export function fmtCost(usd, estimated = false) {
  const n = Number(usd || 0);
  if (!Number.isFinite(n) || n <= 0) return NO_COST;
  return `${estimated ? '~' : ''}$${n.toFixed(n < 0.01 ? 4 : 3)}`;
}

export function costTitle(usd, estimated = false) {
  if (fmtCost(usd) === NO_COST) return 'No cost reported, and no known price to estimate one';
  return estimated ? 'Estimated from token counts and public list prices. A subscription or discount is not included.' : null;
}
