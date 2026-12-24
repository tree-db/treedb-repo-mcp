// Decides what the page header shows. Pure, so tests can load it without a DOM.

export type HealthTone = 'ok' | 'warn' | 'danger';
export type PillKind = 'alert' | 'repos';

export interface HeaderPill {
  kind: PillKind;
  tone: HealthTone;
  text: string;
}

export interface HeaderAlert {
  kind: 'storage';
  tone: 'danger';
  text: string;
}

export interface HeaderModel {
  alerts: HeaderAlert[];
  pill: HeaderPill | null;
  healthTone: HealthTone;
  showRibbon: boolean;
  showStrip: boolean;
  reposHint: string;
}

function healthTone(overview: Record<string, any>, alertCount: number): HealthTone {
  const h = String(overview.overall_health || '').toLowerCase();
  if (alertCount > 0 || ['error', 'degraded', 'critical', 'red'].includes(h)) return 'danger';
  if (['stale', 'warn', 'warning', 'indexing', 'yellow'].includes(h)) return 'warn';
  return 'ok';
}

const plural = (n: number, word: string) => `${n} ${word}${n === 1 ? '' : 's'}`;

// The alert strip and summary cards belong to the Agents view. Other views get
// one pill, which stays hidden on Agents while the strip already shows alerts.
export function showsFleetSummary(view: string): boolean {
  return view === 'agents';
}

// Where the pill goes. Combined with the current filters each time they change.
export function pillDestination(kind: PillKind) {
  return kind === 'alert'
    ? { view: 'repos', subview: 'storage', anchor: 'storageHygieneSection', params: {} as Record<string, string> }
    : { view: 'repos', subview: 'list', anchor: '', params: {} as Record<string, string> };
}

export function headerModel(overview: Record<string, any> | null | undefined, view: string, mode = overview?.mode): HeaderModel {
  const ov = overview || {};
  const standalone = mode === 'memory-serve';
  const storageAlerts = Array.isArray(ov.storage_alerts) ? ov.storage_alerts.length : 0;
  const tone = healthTone(ov, storageAlerts);
  const health = ov.overall_health || 'green';
  const showSummary = showsFleetSummary(view);

  const alerts: HeaderAlert[] = storageAlerts > 0
    ? [{ kind: 'storage', tone: 'danger', text: plural(storageAlerts, 'storage alert') }]
    : [];

  let pill: HeaderPill | null = null;
  if (alerts.length > 0) {
    if (!showSummary) pill = { kind: 'alert', tone: 'danger', text: plural(storageAlerts, 'alert') };
  } else if (!standalone && ov.repo_count > 0) {
    pill = { kind: 'repos', tone, text: `${ov.repo_count} repos · ${health}` };
  }

  const diskGiB = (Number(ov.total_disk_mib || 0) / 1024).toFixed(1);
  return {
    alerts,
    pill,
    healthTone: tone,
    showRibbon: showSummary,
    showStrip: showSummary && alerts.length > 0,
    reposHint: `${diskGiB} GiB · ${storageAlerts > 0 ? plural(storageAlerts, 'storage alert') : health}`,
  };
}
