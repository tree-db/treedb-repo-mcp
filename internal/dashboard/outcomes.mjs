// Reports and paths are agent-provided. Keep them as text and use the original
// turn for provenance. The groups describe the work mentioned in the turn.
const treePaths = [
  [/^(?:engine\/kv|readonly)(?:\/|$)|^treedb\.go$/, 'KV', 'KV API'],
  [/^(?:internal\/)?(?:pager|page|tree)(?:\/|$)/, 'KV', 'B-tree'],
  [/^(?:engine\/caching|caching|db)(?:\/|$)/, 'KV', 'Cached engine'],
  [/^(?:internal\/)?commitlog\/[^/]*columnar[^/]*$/, 'Column', 'Columnar WAL'],
  [/^(?:internal\/)?(?:commitlog|wal)(?:\/|$)/, 'KV', 'Commit log'],
  [/^(?:internal\/)?(?:valuelog|vlog)(?:\/|$)/, 'KV', 'Value log'],
  [/^(?:internal\/|collections\/)?(?:column_store|columnstore|columnar|column)(?:\/|[_.]|$)/, 'Column', 'Column store'],
  [/^internal\/txnhistory\//, 'KV', 'Transaction history'],
  [/^collections(?:\/|$)/, 'Documents', 'Collections'],
  [/^query(?:\/|$)/, 'Documents', 'Query'],
  [/^sql(?:\/|$)/, 'SQL', 'SQL engine'],
  [/^protocol\/nativewire(?:\/|$)/, 'Protocol', 'Native wire'],
];

const mcpPaths = [
  [/^internal\/dashboard(?:\/|$)/, 'Agent observability', 'Dashboard'],
  [/^internal\/telemetry(?:\/|$)/, 'Agent observability', 'Telemetry'],
  [/^internal\/coord(?:\/|$)/, 'Agent observability', 'Coordination'],
  [/^internal\/autoreview(?:\/|$)/, 'Code review', 'Automation'],
  [/^benchmarks\/code-review(?:\/|$)/, 'Code review', 'Benchmarks'],
];

const treeTerms = [
  [/\b(?:b[- ]?tree|pager)\b/i, 'KV', 'B-tree'],
  [/\b(?:value[- ]log|vlog)\b/i, 'KV', 'Value log'],
  [/\b(?:columnar (?:WAL|commit log)|BSON columnar)\b/i, 'Column', 'Columnar WAL'],
  [/\b(?:column[-_ ]?store|columnar (?:storage|scan|engine))\b/i, 'Column', 'Column store'],
  [/\b(?:document (?:collections?|store|API|database|inserts?|writes?|reads?|queries)|collections API|Collection\.[a-z][a-z0-9]+|bson (?:insert|ingest))\b/i, 'Documents', 'Collections'],
  [/\b(?:nativewire|native wire)\b/i, 'Protocol', 'Native wire'],
  [/\bSQL (?:engine|queries|query)\b/i, 'SQL', 'SQL engine'],
  [/\b(?:key[- ]value|KV|engine\/kv)\b/i, 'KV', 'KV API'],
];

const mcpTerms = [
  [/\bdashboard\b/i, 'Agent observability', 'Dashboard'],
  [/\b(?:agent telemetry|turn telemetry)\b/i, 'Agent observability', 'Telemetry'],
  [/\bagent coordination\b/i, 'Agent observability', 'Coordination'],
  [/\bauto[_ ]?review\b/i, 'Code review', 'Automation'],
];

const repoSlug = /^([a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+)$/i;
const taskRepo = /^(?:https:\/\/github\.com\/)?([a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+)(?:#|\/(?:issues|pull)\/)\d+$/i;

function string(value) {
  return typeof value === 'string' ? value : '';
}

const CANONICAL_REPOS = Object.freeze({
  'snissn/treedb-site': 'tree-db/treedb-site',
  'snissn/treedb-strategy': 'tree-db/treedb-strategy',
  'snissn/jsonbench': 'tree-db/JSONBench',
  'tree-db/jsonbench': 'tree-db/JSONBench',
  'snissn/clickbench': 'tree-db/ClickBench',
  'tree-db/clickbench': 'tree-db/ClickBench',
  'snissn/go-crc32-asm': 'tree-db/go-crc32-asm',
  'snissn/treedb-repo-mcp': 'tree-db/treedb-repo-mcp',
});

export function canonicalRepo(repo) {
  const lower = string(repo).trim().toLowerCase();
  if (!lower) return '';
  return Object.hasOwn(CANONICAL_REPOS, lower) ? CANONICAL_REPOS[lower] : lower;
}

function projectOf(turn) {
  const repo = string(turn.repo).trim();
  const project = repo.match(repoSlug)?.[1] ?? string(turn.task_ref).trim().match(taskRepo)?.[1];
  if (project) {
    return canonicalRepo(project);
  }
  if (repo.toLowerCase() === 'global') return 'Global';
  return 'Unspecified project';
}

// Scope shorthand references to the reported repository. Never combine
// reports on the strength of a lane, branch name or free-text mention.
function issueOf(turn, project) {
  if (!repoSlug.test(project)) return '';
  const ref = string(turn.task_ref).trim();
  if (/^#[1-9]\d*$/.test(ref)) return ref;
  if (!taskRepo.test(ref) || projectOf({task_ref:ref}) !== project) return '';
  const number = ref.match(/[#\/]([1-9]\d*)$/)?.[1];
  return number ? '#'+number : '';
}

function group(matches) {
  if (!matches.length) return ['General', 'Unclassified'];
  const [, subsystem, component] = matches[0];
  if (matches.some(([, other]) => other !== subsystem)) return ['Mixed', 'Multiple components'];
  if (matches.some(([, , other]) => other !== component)) return [subsystem, 'Multiple components'];
  return [subsystem, component];
}

function classification(project, turn, report) {
  const files = Array.isArray(turn.files_touched) ? turn.files_touched : [];
  const normalized = files.map(file=>string(file).trim().replaceAll('\\','/').replace(/^\.\//, ''));
  let pathRules;
  let termRules;
  switch (project) {
    case 'tree-db/treedb':
    case 'snissn/gomap':
      pathRules = treePaths;
      termRules = treeTerms;
      break;
    case 'tree-db/treedb-repo-mcp':
      pathRules = mcpPaths;
      termRules = mcpTerms;
      break;
    default: {
      // For other projects retain an explicit directory as context without
      // interpreting its meaning or adding project-specific filter labels.
      const paths = normalized.map(path=>path.split('/'));
      const folders = paths.map(parts=>parts.slice(0,-1).slice(0,2).join('/'));
      if (folders.length && folders.every(f=>f===folders[0] && /^[a-z0-9_-]+(?:\/[a-z0-9_-]+)?$/i.test(f))) {
        return ['General',folders[0]];
      }
      return group([]);
    }
  }

  const pathMatches = [];
  for (let path of normalized) {
    if (path.startsWith('/') || path.split('/').includes('..')) continue;
    if (project === 'snissn/gomap') {
      // Older reports name TreeDB packages relative to the engine directory.
      path = path.replace(/^TreeDB\//, '');
    }
    const match = pathRules.find(([pattern]) => pattern.test(path));
    if (match) pathMatches.push(match);
  }
  if (pathMatches.length) return group(pathMatches);

  const context = [turn.lane, turn.branch, report].map(string).join('\n');
  return group(termRules.filter(([pattern]) => pattern.test(context)));
}

function titleOf(report) {
  const text = report.trim()
    .replace(/\s*\(https?:\/\/[^\s)]+\)/g, '')
    .replace(/^\s*(?:[-*#]+\s+)+/, '')
    .split(/\n|[!?;]\s|\.\s/, 1)[0]
    .trim().replace(/\s+/g, ' ');
  const characters = Array.from(text.replace(/https?:\/\/github\.com\/[a-z0-9-]+\/[a-z0-9_.-]+\/(?:pull|issues)\/(\d+)/ig,'#$1').replace(/\b[0-9a-f]{40}\b/ig,sha=>sha.slice(0,8)));
  if (characters.length <= 100) return characters.join('') || 'Completed work';
  const prefix = characters.slice(0, 99).join('');
  const wordEnd = prefix.lastIndexOf(' ');
  return (wordEnd >= 65 ? prefix.slice(0, wordEnd) : prefix) + '…';
}

// Only recognize explicit directions and common measurement units. A single
// trailing unit can qualify both adjacent values, as in "18 -> 12 ns/op".
const quantity = String.raw`(?:[~≈<>≤≥]=? *)?[+−-]?(?:\d{1,3}(?:,\d{3})+|\d+)(?:\.\d+)?`;
const denominator = String.raw`(?:op|s|doc|row|req|query|key|write|read)`;
const unit = String.raw`(?:(?:ns|[uµμ]s|ms|s|sec|seconds?|min|minutes?|hours?|B|[kKMGTP]B|[KMGTPE]iB)(?:/${denominator})?|(?:allocs?|ops?|requests?|queries|docs?|rows?|records?|keys?)/${denominator}|%)`;
const direction = String.raw`(?:->|→|⇒|\bto\b|[,;]\s*after\s*[:=]?)`;
const measurement = new RegExp(
  String.raw`(?<![\p{L}\p{N}.,_/+−-])(${quantity}) *(?:(${unit}) *)?(${direction})\s*(${quantity}) *(${unit})(?![\p{L}\p{N}_/%])`,
  'gu',
);

function cleanMeasurementContext(context) {
  return String(context || '')
    .trim()
    .replace(/\s*\bbefore\s*[:=]?\s*$/i, '')
    .replace(/\s*\bfrom\s*$/i, '')
    .replace(/[\s:([—–-]+$/, '')
    .trim();
}

function reportedMeasurements(report) {
  const seen = new Set();
  const measurements = [];
  const structuredMeasurements = [];
  let previousEnd = 0;
  // A direction alone also describes settings, proposed targets and ranges.
  if (/\b(?:not (?:yet )?(?:run|measured|benchmarked|tested)|no (?:measurements?|benchmarks?)|unmeasured|unbenchmarked)\b/i.test(report)) {
    return { measurements, structuredMeasurements };
  }
  // A future-work heading scopes subsequent bullets too. Preserve earlier
  // observations and keep the full report available in the disclosure.
  // Explicit future-work labels may appear inline. Ambiguous words such
  // as "plans" need a boundary so "Query plans:" remains ordinary prose.
  const explicit = /\b(?:next steps?|future work|todo|planned work|proposed (?:work|benchmarks?|targets?)|expected results?)\b[)*_ \t]*(?:[:–—-]|$)/im;
  const heading = /(?:^|[.!?;:|•→–—(]|[ \t]-)[ \t]*(?:(?:[-+*>]|#{1,6}|\d+[.)])[ \t]+)*[*_]*(?:plans?|targets?|goals?|aims?|proposals?|estimates?)\b[)*_ \t]*(?:[:–—-]|$)/im;
  // A follow-up can be a result or a plan. Keep an explicitly reported
  // observation, but do not promote an unqualified checklist of goals.
  const observed = report.split(explicit, 1)[0].split(heading, 1)[0];
  const followupStart = observed.search(/\bfollow[- ]?ups?\b[)*_ \t]*(?:[:–—-]|$)/im);
  let prospective = false;
  for (const match of observed.matchAll(measurement)) {
    const [pair, beforeVal, firstUnit, separator, afterVal, lastUnit] = match;
    const start = match.index;
    const lead = report.slice(previousEnd, start).split(/[\n;!?]|\.\s+/).at(-1).trimStart();
    const sentences = observed.slice(previousEnd, start).split(/[.!?]\s+|\n/);
    if (sentences.length > 1) prospective = false;
    // Only the words introducing this pair can establish result evidence.
    // A preceding pair or a label before "follow-up" cannot qualify it.
    const evidence = lead.split(/\bfollow[- ]?ups?\b/i).at(-1);
    const pastResult = /\b(?:measured|observed|recorded|verified|benchmarked|confirmed|dropped|rose|regressed|improved|reduced)\b/i.test(evidence);
    prospective ||= /\b(?:will|would|should|could|might|may|intend(?:s|ed)?|going to|hopes? to|want(?:s)? to|need(?:s)? to|next steps?|future work|plans?|planning|planned|aim(?:s|ing)?|targets?|goals?)\b/i.test(sentences.at(-1));
    previousEnd = start + pair.length;
    if (prospective || (followupStart >= 0 && start >= followupStart && !pastResult)) continue;
    if (!pastResult && /\b(?:reduce|decrease|increase|improve|raise|lower|optimize|achieve|reach|bring|aim|try)\b/i.test(lead)) continue;
    if (firstUnit && firstUnit.replace(/[µμ]/g, 'u') !== lastUnit.replace(/[µμ]/g, 'u')) continue;
    if (separator === 'to' && (!/\bfrom\s*$/i.test(lead) || /\b(?:range[sd]?|var(?:y|ies|ied)) from\s*$/i.test(lead))) continue;
    if (separator.includes('after') && !/\bbefore\s*[:=]?\s*$/i.test(lead)) continue;
    const nearby = observed.slice(Math.max(0,start-160),previousEnd+70);
    if (/\b(?:targets?|aims?|goals?|plans?|planned|projects?|projected|expected|estimates?|predicted|proposed|ranges?|config(?:ured|uration)?|settings?|timeouts?|budgets?|limits?)\b/i.test(lead)) continue;
    if (/\b(?:target|expected|proposed|hypothetical|projected|unverified)\b/i.test(nearby)) continue;
    if (!/\b(?:measured|observed|recorded|verified|confirmed|bench(?:mark)?(?:ed|s)?|latency|p\d{2,3}|throughput|allocations?|durable size|read time|elapsed|runtime|dropped|rose|regressed|improved|reduced|cut)\b/i.test(lead)
      && !lastUnit.includes('/')) continue;
    // Include nearby benchmark names and cohort qualifiers while avoiding
    // unrelated sentences and repeated copies of earlier numeric pairs.
    const context = lead.length <= 120 ? lead : '…' + lead.slice(-119).replace(/^\S*\s/, '');
    const close = report[previousEnd] === ')' && context.lastIndexOf('(') > context.lastIndexOf(')') ? ')' : '';
    const raw = context + pair + close;
    if (seen.has(raw)) continue;
    seen.add(raw);
    measurements.push(raw);
    structuredMeasurements.push({
      context: cleanMeasurementContext(context),
      before: String(beforeVal || '').trim(),
      after: String(afterVal || '').trim(),
      unit: String(lastUnit || firstUnit || '').trim(),
      raw,
    });
  }
  return { measurements, structuredMeasurements };
}

function timestamp(turn) {
  if (Number.isFinite(turn.created_at)) return turn.created_at;
  return Date.parse(string(turn.created_at_iso)) / 1000 || 0;
}

export function outcomes(turns) {
  if (!Array.isArray(turns)) return [];
  const done = turns.filter(turn => turn?.status === 'done');
  done.sort((a, b) => timestamp(b) - timestamp(a));

  const seen = new Set();
  const result = [];
  for (const turn of done) {
    const workSummary = string(turn.work_summary);
    const report = workSummary.trim() ? workSummary : string(turn.summary);
    const normalized = report.trim().replace(/\s+/g, ' ');
    if (!normalized) continue;
    const project = projectOf(turn);
    const key = JSON.stringify([
      project, string(turn.agent_id).trim(), string(turn.task_ref).trim(),
      string(turn.head_sha).trim().toLowerCase(), normalized,
    ]);
    if (seen.has(key)) continue;
    seen.add(key);

    const [subsystem, component] = classification(project, turn, report);
    const { measurements, structuredMeasurements } = reportedMeasurements(report);
    const qualification = measurements.length ? report.split(/[\n;!?]|\.\s+/)
      .map(s=>s.trim()).find(s=>/\b(?:only|fixture|caveat|trials?|noisy|preliminary|provisional|inconclusive|regression|synthetic|unconfirmed|not significant)\b/i.test(s)) : '';
    result.push({
      project, subsystem, component, issue: issueOf(turn, project), title: titleOf(report), report,
      measurements, structuredMeasurements, qualification, turn,
    });
  }
  return result;
}
