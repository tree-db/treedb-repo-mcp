// Shows text that agents, tools and users wrote. All of it is untrusted: every
// piece becomes a text node, images are never loaded, and only http(s) links work.

const MAX_RICH = 100000;

// Terminal colour, cursor and title codes, and control characters other than tab
// and newline.
// eslint-disable-next-line no-control-regex
const ANSI = /\x1b\[[0-9;:?]{0,64}[ -/]?[@-~]|\x1b\][^\x07\x1b]{0,2000}(?:\x07|\x1b\\)|\x1b[@-_]?|[\x00-\x08\x0b-\x1f\x7f]/g;

// Characters that reorder text can make code read differently from what it does.
const REORDER = /[\u202a-\u202e\u2066-\u2069]/g;

export function plainText(raw) {
  return String(raw ?? '').replace(/\r\n?/g, '\n').replace(ANSI, '').replace(REORDER, '\ufffd');
}

export function safeLink(raw) {
  try {
    const url = new URL(raw);
    return url.protocol === 'http:' || url.protocol === 'https:' ? url.href : '';
  } catch {
    return '';
  }
}

export function looksLikeDiff(text) {
  return /^(?:diff --git |@@ -\d+(?:,\d+)? \+\d+)/m.test(text);
}

export function diffLineKind(line) {
  if (/^(?:diff --git |index |--- |\+\+\+ |@@ )/.test(line)) return 'meta';
  if (line[0] === '+') return 'add';
  if (line[0] === '-') return 'del';
  return '';
}

const MAX_DIFF_LINES = 5000;

// Lines of one kind that follow each other share an element. A longer diff is
// shown without colors, so that it cannot fill the page with elements.
export function renderDiff(el, text) {
  const lines = text.split('\n');
  if (lines.length > MAX_DIFF_LINES) return el('pre', { class: 'json-pre' }, text);
  const blocks = [];
  for (const line of lines) {
    const kind = diffLineKind(line);
    const last = blocks.at(-1);
    if (last?.kind === kind) last.lines.push(line);
    else blocks.push({ kind, lines: [line] });
  }
  return el('pre', { class: 'json-pre rt-diff' }, blocks.map(({ kind, lines: part }) => {
    const body = `${part.join('\n')}\n`;
    return kind ? el('span', { class: `rt-${kind}` }, body) : body;
  }));
}

// Lengths are limited so that odd input cannot make matching slow.
const INLINE = /`([^`\n]{1,500})`|\*\*([^*\n]{1,500})\*\*|\[([^\]\n]{1,300})\]\(((?:[^\s()]|\([^\s()]{0,200}\)){1,2000})\)|(https?:\/\/(?:[^\s<>"'`()[\]]|\([^\s()]{0,200}\)){1,2000})/g;

function link(el, href, label) {
  return el('a', { href, target: '_blank', rel: 'noopener noreferrer', title: href }, label);
}

export function renderInline(el, text) {
  const out = [];
  let from = 0;
  for (const m of text.matchAll(INLINE)) {
    let node = null;
    let length = m[0].length;
    if (m[1]) node = el('code', null, m[1]);
    else if (m[2]) node = el('strong', null, m[2]);
    else if (m[3]) {
      const href = safeLink(m[4]);
      if (href) node = link(el, href, m[3]);
    } else {
      const bare = m[5].replace(/[.,;:!?]+$/, '');
      const href = safeLink(bare);
      length = bare.length;
      if (href) node = link(el, href, bare);
    }
    if (!node) continue;
    if (m.index > from) out.push(text.slice(from, m.index));
    out.push(node);
    from = m.index + length;
  }
  if (from < text.length) out.push(text.slice(from));
  return out;
}

// A line with more backticks after the first ones is inline code, not a fence.
const FENCE = /^ {0,3}(`{3,}(?=[^`]*$)|~{3,})\s*([\w+#.-]{0,30})/;
const BULLET = /^( {0,12})(?:[-*+]|(\d{1,9})[.)])\s+(.*)$/;
const startsBlock = (line) => !line.trim() || FENCE.test(line) || BULLET.test(line) || /^(?:#{1,6}\s|>|\|)/.test(line);

// A small, safe subset of Markdown. Anything else is shown as it was written.
export function renderRich(el, raw) {
  const text = plainText(raw);
  if (text.length > MAX_RICH) return [el('pre', { class: 'json-pre' }, text)];
  const lines = text.split('\n');
  const out = [];
  for (let i = 0; i < lines.length;) {
    const line = lines[i];
    if (!line.trim()) { i += 1; continue; }

    const fence = FENCE.exec(line);
    if (fence) {
      const close = fence[1];
      const body = [];
      for (i += 1; i < lines.length; i += 1) {
        const end = lines[i].trim();
        if (end.startsWith(close) && !end.replaceAll(close[0], '')) break;
        body.push(lines[i]);
      }
      i += 1;
      const code = body.join('\n');
      out.push(fence[2] === 'diff' ? renderDiff(el, code) : el('pre', { class: 'json-pre' }, code));
      continue;
    }

    // Lines of one kind that follow each other become one block.
    const take = (test) => {
      const from = i;
      while (i < lines.length && test(lines[i])) i += 1;
      return lines.slice(from, i);
    };
    if (/^#{1,6}\s/.test(line)) {
      out.push(el('p', { class: 'rt-heading' }, renderInline(el, line.replace(/^#+\s+/, ''))));
      i += 1;
    } else if (line.startsWith('>')) {
      out.push(el('blockquote', null, renderInline(el, take((l) => l.startsWith('>')).map((l) => l.replace(/^>\s?/, '')).join('\n'))));
    } else if (line.startsWith('|')) {
      out.push(el('pre', { class: 'json-pre rt-table' }, take((l) => l.startsWith('|')).join('\n')));
    } else if (BULLET.test(line)) {
      const first = BULLET.exec(line);
      const ordered = Boolean(first[2]);
      const items = take((l) => { const m = BULLET.exec(l); return Boolean(m) && Boolean(m[2]) === ordered; }).map((l) => BULLET.exec(l));
      out.push(el(ordered ? 'ol' : 'ul', ordered ? { start: first[2] } : null,
        items.map((m) => el('li', m[1].length > 1 ? { class: 'rt-nested' } : null, renderInline(el, m[3])))));
    } else {
      const from = i;
      i += 1;
      while (i < lines.length && !startsBlock(lines[i])) i += 1;
      out.push(el('p', null, renderInline(el, lines.slice(from, i).join('\n'))));
    }
  }
  return out;
}
