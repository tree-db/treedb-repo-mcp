// Safe DOM construction & shared TreeDB.ai Palette Studio primitives.
// Never uses innerHTML on untrusted input; all click handlers attach via addEventListener.
import { ICON_PATHS } from '../site/icons.mjs';

const SVG_NS = 'http://www.w3.org/2000/svg';

export function paletteIcon(name, size = 16) {
  const d = ICON_PATHS[name];
  if (!d || typeof document === 'undefined' || typeof document.createElementNS !== 'function') {
    return null;
  }
  const svg = document.createElementNS(SVG_NS, 'svg');
  svg.setAttribute('width', String(size));
  svg.setAttribute('height', String(size));
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '1.8');
  svg.setAttribute('stroke-linecap', 'round');
  svg.setAttribute('stroke-linejoin', 'round');
  const p = document.createElementNS(SVG_NS, 'path');
  p.setAttribute('d', d);
  svg.appendChild(p);
  return svg;
}

export function el(tag, attrs = null, ...children) {
  const node = document.createElement(tag);
  if (attrs && typeof attrs === 'object') {
    for (const [k, v] of Object.entries(attrs)) {
      if (v === undefined || v === null || v === false) continue;
      if (k === 'class' || k === 'className') {
        node.className = String(v);
      } else if (k === 'dataset' && typeof v === 'object') {
        for (const [dk, dv] of Object.entries(v)) {
          if (dv !== undefined && dv !== null) node.dataset[dk] = String(dv);
        }
      } else if (k === 'text') {
        node.textContent = String(v);
      } else if (k.startsWith('on') && typeof v === 'function') {
        node.addEventListener(k.slice(2).toLowerCase(), v);
      } else if (v === true) {
        node.setAttribute(k, '');
      } else {
        node.setAttribute(k, String(v));
      }
    }
  }
  for (const child of children.flat(Infinity)) {
    if (child === undefined || child === null || child === false) continue;
    if (typeof child === 'string' || typeof child === 'number') {
      node.appendChild(document.createTextNode(String(child)));
    } else if (child instanceof Node) {
      node.appendChild(child);
    }
  }
  return node;
}

// Attributes for a table's scroll area. Keyboard users can focus it and scroll with
// the arrow keys. The label names it, and must be unique within a view.
export function tableArea(label) {
  return { class: 'table-wrap', role: 'region', tabindex: '0', 'aria-label': label };
}

const CONTROLS = 'button, a, input, select, summary, pre'; // a long payload scrolls, so it can have the focus

// What a control does and to what, from its data attributes or link. Empty when
// they do not say. Its text is no help: it can change on use, or be the same in every row.
function controlKey(node) {
  const data = { ...node.dataset };
  const href = node.getAttribute('href') || '';
  return href || Object.keys(data).length ? JSON.stringify([node.tagName, data, href]) : '';
}

// Where a control is: the data-row of its row, which names what the row is about,
// and what the control does. Empty without both. The server groups names without regard
// to case, so their case can change.
function controlPlace(node) {
  const row = node.closest('tr')?.dataset.row;
  const key = controlKey(node);
  return row && key ? JSON.stringify([row, key]).toLowerCase() : '';
}

// The control at that place in the rebuilt table, or null unless exactly one fits. A
// neighbour would do something else on the next key press.
function findControl(area, place) {
  const found = place ? [...area.querySelectorAll(CONTROLS)].filter((node) => controlPlace(node) === place) : [];
  return found.length === 1 ? found[0] : null;
}

// Whether a control can be seen: inside its table's scroll area, in the window, and
// not under the page header, which scrolls away on phones.
function onScreen(node, area) {
  const { top, bottom, left, right } = node.getBoundingClientRect();
  const box = area.getBoundingClientRect();
  const header = document.querySelector('.app-header')?.getBoundingClientRect().bottom || 0;
  return bottom > Math.max(0, header) && top < globalThis.innerHeight && right > box.left && left < box.right;
}

// Views rebuild their tables on refresh. This keeps each table's sideways scroll, how
// far the payloads in it were scrolled, and keyboard focus. Focus goes to the table when
// its control cannot be found again, and to the container when the table is gone too.
// What had the focus must not end up out of view because of the redraw.
function keepTableAreas(container, replace) {
  const areas = () => [...(container.querySelectorAll?.('.table-wrap') || [])];
  const active = document.activeElement;
  const held = active && active !== container && container.contains?.(active);
  const seen = held && onScreen(active, active.closest('.table-wrap') || container);
  const focus = (node, area) => {
    node.focus({ preventScroll: true });
    if (document.activeElement !== node) return false; // it is disabled
    if (seen && !onScreen(node, area)) node.scrollIntoView({ block: 'nearest', inline: 'nearest' });
    return true;
  };
  const before = areas()
    .map((node) => ({
      label: node.getAttribute('aria-label'),
      left: node.scrollLeft || 0,
      focused: held && node.contains(active),
      place: held && node.contains(active) ? controlPlace(active) : '',
      payloads: new Map([...node.querySelectorAll('pre')].filter((p) => p.scrollTop > 0 && controlPlace(p)).map((p) => [controlPlace(p), p.scrollTop])),
    }))
    .filter((a) => a.left > 0 || a.focused || a.payloads.size);
  replace();
  for (const node of areas()) {
    // Not every browser lets the keyboard reach an element because it scrolls.
    for (const p of node.querySelectorAll('pre')) if (p.scrollHeight > p.clientHeight) p.tabIndex = 0;
    const old = before.find((a) => a.label === node.getAttribute('aria-label'));
    if (!old) continue;
    if (old.left) node.scrollLeft = old.left;
    for (const p of old.payloads.size ? node.querySelectorAll('pre') : []) p.scrollTop = old.payloads.get(controlPlace(p)) || 0;
    if (!old.focused) continue;
    const control = findControl(node, old.place);
    if (!control || !focus(control, node)) focus(node, node);
  }
  if (held && !container.contains(document.activeElement)) {
    if (container.getAttribute('tabindex') === null) container.tabIndex = -1;
    focus(container, container);
  }
}

export function clearAndAppend(container, ...nodes) {
  const flat = [];
  for (const item of nodes.flat(Infinity)) {
    if (item === undefined || item === null || item === false) continue;
    if (typeof item === 'string' || typeof item === 'number') {
      flat.push(document.createTextNode(String(item)));
    } else if (item instanceof Node) {
      flat.push(item);
    }
  }
  keepTableAreas(container, () => container.replaceChildren(...flat));
  return container;
}

export function relTime(ts) {
  if (!ts) return '—';
  let sec = Number(ts);
  if (Number.isNaN(sec)) {
    const parsed = Date.parse(String(ts));
    if (Number.isNaN(parsed)) return '—';
    sec = parsed / 1000;
  } else if (sec > 1e12) {
    sec = sec / 1000;
  }
  const diff = Math.max(0, Math.floor(Date.now() / 1000 - sec));
  if (diff < 5) return 'just now';
  if (diff < 60) return `${diff}s ago`;
  if (diff < 3600) return `${Math.floor(diff / 60)}m ago`;
  if (diff < 86400) return `${Math.floor(diff / 3600)}h ago`;
  return `${Math.floor(diff / 86400)}d ago`;
}

export function fmtLocalTime(ts) {
  if (!ts) return '';
  let ms = Number(ts);
  if (Number.isNaN(ms)) {
    ms = Date.parse(String(ts));
  } else if (ms < 1e12) {
    ms = ms * 1000;
  }
  if (Number.isNaN(ms) || ms <= 0) return '';
  return new Date(ms).toLocaleString();
}

export function fmtTokens(n) {
  const v = Number(n || 0);
  if (!Number.isFinite(v) || v <= 0) return '0';
  if (v >= 1e9) return (v / 1e9).toFixed(2) + 'B';
  if (v >= 1e6) return (v / 1e6).toFixed(1) + 'M';
  if (v >= 1e3) return (v / 1e3).toFixed(1) + 'k';
  return String(Math.round(v));
}

export function fmtBytes(bytes) {
  const v = Number(bytes || 0);
  if (!Number.isFinite(v) || v <= 0) return '0 B';
  if (v >= 1024 ** 3) return (v / 1024 ** 3).toFixed(2) + ' GiB';
  if (v >= 1024 ** 2) return (v / 1024 ** 2).toFixed(1) + ' MiB';
  if (v >= 1024) return (v / 1024).toFixed(1) + ' KiB';
  return `${Math.round(v)} B`;
}

export function fmtDur(ms) {
  const v = Number(ms || 0);
  if (!Number.isFinite(v) || v < 0) return '—';
  if (v < 1) return '<1ms';
  if (v < 1000) return `${Math.round(v)}ms`;
  if (v < 60000) return `${(v / 1000).toFixed(v >= 10000 ? 1 : 2)}s`;
  const m = Math.floor(v / 60000);
  const s = Math.round((v % 60000) / 1000);
  return `${m}m ${s}s`;
}

const SAFE_REPO_SLUG = /^[a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+$/i;
const SAFE_SHA = /^[a-f0-9]{7,40}$/i;

// What a text such as "#12" or a commit ID leads to. The address is empty when that is not known.
export function githubRef(repo, refText) {
  const cleanRepo = String(repo || '').trim();
  const cleanRef = String(refText || '').trim();
  if (!cleanRef) return null;

  let href = '';
  let label = cleanRef;

  const fullIssue = /^(?:https?:\/\/github\.com\/)?([a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+)(?:#|\/(?:issues|pull)\/)(\d+)$/i.exec(cleanRef);
  if (fullIssue) {
    href = `https://github.com/${fullIssue[1]}/issues/${fullIssue[2]}`;
    label = `${fullIssue[1]}#${fullIssue[2]}`;
  } else if (SAFE_REPO_SLUG.test(cleanRepo) && !cleanRepo.split('/').includes('..')) {
    const shortNum = /^#(\d+)$/.exec(cleanRef);
    if (shortNum) {
      href = `https://github.com/${cleanRepo}/issues/${shortNum[1]}`;
      label = `#${shortNum[1]}`;
    } else if (SAFE_SHA.test(cleanRef)) {
      href = `https://github.com/${cleanRepo}/commit/${cleanRef}`;
      label = cleanRef.slice(0, 8);
    }
  }

  return { href, label };
}

export function githubRefLink(repo, refText) {
  const ref = githubRef(repo, refText);
  if (!ref) return null;
  const { href, label } = ref;
  if (!href) {
    return el('span', { class: 'ref-text' }, label);
  }
  return el('a', {
    class: 'ref-link',
    href,
    target: '_blank',
    rel: 'noreferrer noopener',
  }, label);
}

export function statusDot(tone = 'neutral', label = '') {
  const wrap = el('span', { class: 'status-inline' },
    el('span', { class: `sdot ${tone}`, 'aria-hidden': 'true' }),
  );
  if (label) wrap.appendChild(el('span', { class: 'status-inline-text' }, label));
  return wrap;
}

// Muted uppercase label (dt) -> high-contrast body value (dd).
// Permanently eliminates inverted label-brighter-than-value readability bugs.
export function definitionGrid(items) {
  const dl = el('dl', { class: 'def-grid' });
  for (const item of items || []) {
    if (!item || item.value === undefined || item.value === null || item.value === '') continue;
    dl.appendChild(el('dt', null, item.label));
    const dd = el('dd', { class: item.mono ? 'mono' : '' });
    if (item.value instanceof Node) dd.appendChild(item.value);
    else dd.textContent = String(item.value);
    dl.appendChild(dd);
  }
  return dl;
}

export function skeletonRows(count = 4) {
  const wrap = el('div', { class: 'skeleton-stack', 'aria-busy': 'true', 'aria-label': 'Loading' });
  for (let i = 0; i < count; i++) {
    wrap.appendChild(el('div', { class: 'skeleton-row' }));
  }
  return wrap;
}

export function emptyState(title, detail = '', action = null) {
  const box = el('div', { class: 'empty-state' },
    el('p', { class: 'empty-title' }, title),
  );
  if (detail) box.appendChild(el('p', { class: 'empty-detail' }, detail));
  if (action && action.label && typeof action.onClick === 'function') {
    box.appendChild(el('button', { type: 'button', class: 'btn btn-ghost btn-sm', onClick: action.onClick }, action.label));
  }
  return box;
}

export function errorState(message, onRetry = null) {
  const box = el('div', { class: 'error-state', role: 'alert' },
    el('p', { class: 'error-title' }, 'Unable to load this section'),
    el('p', { class: 'error-detail' }, message || 'Unexpected server error'),
  );
  if (typeof onRetry === 'function') {
    box.appendChild(el('button', { type: 'button', class: 'btn btn-primary btn-sm', onClick: onRetry }, 'Retry'));
  }
  return box;
}

export function renderPagination(shown, total, onMore) {
  if (shown >= total) return null;
  const remaining = total - shown;
  return el('div', { class: 'pagination-bar' },
    el('span', { class: 'muted' }, `Showing ${shown} of ${total}`),
    el('button', { type: 'button', class: 'btn btn-ghost btn-sm', onClick: onMore }, `Show more (${remaining} remaining)`),
  );
}

export async function copyToClipboard(text) {
  if (!text) return false;
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // Fallback below.
  }
  try {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(ta);
    return ok;
  } catch {
    return false;
  }
}
