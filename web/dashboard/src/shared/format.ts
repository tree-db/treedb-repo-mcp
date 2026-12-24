// Shared formatting, GitHub reference parsing, clipboard, and TreeDB.ai icon paths.
import { ICON_PATHS } from '../../../../internal/dashboard/site/icons.mjs';

export { ICON_PATHS };
export type IconName = keyof typeof ICON_PATHS;

export function relTime(ts: unknown): string {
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

export function fmtLocalTime(ts: unknown): string {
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

export function fmtTokens(n: unknown): string {
  const v = Number(n || 0);
  if (!Number.isFinite(v) || v <= 0) return '0';
  if (v >= 1e9) return (v / 1e9).toFixed(2) + 'B';
  if (v >= 1e6) return (v / 1e6).toFixed(1) + 'M';
  if (v >= 1e3) return (v / 1e3).toFixed(1) + 'k';
  return String(Math.round(v));
}

export function fmtBytes(bytes: unknown): string {
  const v = Number(bytes || 0);
  if (!Number.isFinite(v) || v <= 0) return '0 B';
  if (v >= 1024 ** 3) return (v / 1024 ** 3).toFixed(2) + ' GiB';
  if (v >= 1024 ** 2) return (v / 1024 ** 2).toFixed(1) + ' MiB';
  if (v >= 1024) return (v / 1024).toFixed(1) + ' KiB';
  return `${Math.round(v)} B`;
}

export function fmtDur(ms: unknown): string {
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
export function githubRef(repo: string | null | undefined, refText: string | null | undefined): { href: string; label: string } | null {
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

export async function copyToClipboard(text: string): Promise<boolean> {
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
