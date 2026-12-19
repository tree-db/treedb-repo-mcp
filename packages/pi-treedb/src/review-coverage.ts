const MAX_FILES = 128;
const MAX_RANGES_PER_FILE = 32;
const MAX_PATHS_PER_READ = 16;
export const MIN_SOURCE_PAGE_BYTES = 4096;
export const MAX_SOURCE_PAGE_BYTES = 16384;
export const DEFAULT_REVIEW_MAX_BYTES = MAX_SOURCE_PAGE_BYTES;
const FULL_SHA = /^[a-f0-9]{40}$/i;
const INCOMPATIBLE_MODES = ["full", "outline", "include_image", "start_page", "end_page", "chunk_ordinal"];
const DOCUMENT_EXTENSIONS = new Set([".pdf", ".docx", ".xlsx", ".pptx", ".epub", ".html", ".htm"]);
const LINE_RANGE_TYPO_KEY = /^(?:(?:start|end)_line.+|.+_(?:start|end)_line|(?:start|end)Line|from_line|to_line)$/i;
const OVERSIZED_LINE_ERROR_RE = /\bmax_bytes=\d+\s+cannot fit a complete result\b/;
const RANGE_EXAMPLE = '{"path":"pkg/x.go","start_line":10,"end_line":40}';

export const OVERSIZED_LINE_ESCAPE_NOTICE =
  "Bounded range defaulting (TREEDB_REVIEW_BOUND_RANGES=1) re-applies max_bytes=16384 when max_bytes is omitted. " +
  "For an isolated explicit single-line retry without max_bytes, unset TREEDB_REVIEW_BOUND_RANGES or set TREEDB_REVIEW_BOUND_RANGES=0 before starting the process; " +
  "if the line still fails or is truncated, mark it as unresolved evidence.";

type Row = Record<string, unknown>;
type Span = { start: number; end: number };
type RequestedSpan = Span & { path: string };

export interface ReviewRead {
  generation: number;
  repo: string;
  ref: string;
  maxBytes: number;
  defaultedMaxBytes: boolean;
  requests: RequestedSpan[];
  omitted: string[];
}

export interface ExplicitEvidenceRequest {
  baseRef: string;
  headRef: string;
  offset: number;
}

export interface ReviewEvidenceRead {
  generation: number;
  repo: string;
  baseRef: string;
  headRef: string;
  offset: number;
}

export interface ReviewPrepareOptions {
  boundRanges?: boolean;
}

export type ReviewPrepareResult =
  | { kind: "passthrough" }
  | { kind: "block"; reason: string }
  | { kind: "ready"; read: ReviewRead };

export function captureExplicitEvidenceRequest(input: Row): ExplicitEvidenceRequest | undefined {
  if (input.view !== "evidence" || input.repos !== undefined) return undefined;
  const { base_ref: baseRef, ref: headRef, offset: rawOffset, page_token: rawToken } = input;
  if (typeof baseRef !== "string" || !FULL_SHA.test(baseRef)) return undefined;
  if (typeof headRef !== "string" || !FULL_SHA.test(headRef)) return undefined;
  const offset = rawOffset === undefined ? 0 : rawOffset;
  if (typeof offset !== "number" || !Number.isSafeInteger(offset) || offset < 0) return undefined;
  if (rawToken !== undefined && typeof rawToken !== "string") return undefined;
  const hasToken = typeof rawToken === "string" && rawToken.trim().length > 0;
  if ((offset > 0) !== hasToken) return undefined;
  return { baseRef, headRef, offset };
}

function record(value: unknown): Row | undefined {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Row : undefined;
}

function line(value: unknown): value is number {
  // Leave room for the exclusive end when combining or trimming inclusive spans.
  return typeof value === "number" && Number.isSafeInteger(value) && value > 0 && value < Number.MAX_SAFE_INTEGER;
}

export function isCanonicalRelativePath(path: string): boolean {
  if (path.length === 0 || path.length > 4096 || path !== path.trim()) return false;
  if (path.includes("\\") || path.includes("\0") || /[\r\n]/.test(path)) return false;
  if (path.startsWith("/") || path.endsWith("/") || path.includes("//")) return false;
  if (/^[a-zA-Z]:/.test(path)) return false;
  const segments = path.split("/");
  for (const seg of segments) {
    if (seg === "" || seg === "." || seg === "..") return false;
  }
  return true;
}

function isDocumentPath(path: string): boolean {
  const slash = path.lastIndexOf("/");
  const base = slash >= 0 ? path.slice(slash + 1) : path;
  const dot = base.lastIndexOf(".");
  if (dot < 0) return false;
  return DOCUMENT_EXTENSIONS.has(base.slice(dot).toLowerCase());
}

export function isEligibleTextPath(path: string): boolean {
  return isCanonicalRelativePath(path) && !isDocumentPath(path);
}

export function isOversizedLineError(text: string): boolean {
  return OVERSIZED_LINE_ERROR_RE.test(text);
}

const BATCH_ONLY_SINGLE_MODES = ["outline", "include_image", "start_page", "end_page"];

function suggestedRangeKey(typoKey: string): string {
  const lower = typoKey.toLowerCase();
  if (lower.includes("start") || lower.startsWith("from")) return "start_line";
  return "end_line";
}

function isActiveIncompatibleMode(name: string, value: unknown): boolean {
  if (value === undefined) return false;
  if (name === "full" || name === "outline" || name === "include_image") {
    return value !== false;
  }
  if (name === "start_page" || name === "end_page") {
    return value !== 0;
  }
  // chunk_ordinal (including 0) is always active when present.
  return true;
}

function findActiveIncompatibleMode(obj: Row): string | undefined {
  return INCOMPATIBLE_MODES.find((name) => isActiveIncompatibleMode(name, obj[name]));
}

function findBatchOnlySingleMode(obj: Row): string | undefined {
  return BATCH_ONLY_SINGLE_MODES.find((name) => isActiveIncompatibleMode(name, obj[name]));
}

function findLineRangeTypoKey(obj: Row): string | undefined {
  for (const key of Object.keys(obj)) {
    if (key !== "start_line" && key !== "end_line" && LINE_RANGE_TYPO_KEY.test(key)) {
      return key;
    }
  }
  return undefined;
}

export function textRange(value: unknown): (RequestedSpan & { input: Row }) | undefined {
  const input = record(value);
  if (!input || INCOMPATIBLE_MODES.some((name) => input[name] !== undefined)) return undefined;
  const { path, start_line: start, end_line: end } = input;
  if (typeof path !== "string" || !isEligibleTextPath(path)) return undefined;
  if (!line(start) || !line(end) || end < start) return undefined;
  return { input, path, start, end };
}

function uncovered(span: Span, covered: Span[]): Span[] {
  const missing: Span[] = [];
  let start = span.start;
  for (const prior of covered) {
    if (prior.end < start) continue;
    if (prior.start > span.end) break;
    if (prior.start > start) missing.push({ start, end: prior.start - 1 });
    start = prior.end + 1;
    if (start > span.end) break;
  }
  if (start <= span.end) missing.push({ start, end: span.end });
  return missing;
}

export class ReviewCoverage {
  private sessionId?: string;
  private generation = 0;
  private readonly covered = new Map<string, Span[]>();

  clear(): void {
    this.generation++;
    this.covered.clear();
  }

  enterSession(sessionId: string): number {
    if (sessionId !== this.sessionId) {
      this.clear();
      this.sessionId = sessionId;
    }
    return this.generation;
  }

  prepare(input: Row, generation: number, options: ReviewPrepareOptions = {}): ReviewPrepareResult {
    if (generation !== this.generation) return { kind: "passthrough" };
    const boundRanges = options.boundRanges === true;
    const { max_bytes: rawMaxBytes, repo, ref } = input;
    if (typeof repo !== "string" || repo.length === 0 || repo.length > 256 || repo !== repo.trim()) {
      return { kind: "passthrough" };
    }
    if (typeof ref !== "string" || !FULL_SHA.test(ref)) return { kind: "passthrough" };
    if (input.repos !== undefined) {
      return { kind: "passthrough" };
    }
    const batch = input.paths !== undefined;
    if (boundRanges && rawMaxBytes !== undefined) {
      const topIncompat = findActiveIncompatibleMode(input);
      if (topIncompat) {
        return {
          kind: "block",
          reason: `Invalid get_file_context: max_bytes cannot be combined with "${topIncompat}" (omit "${topIncompat}" and pass explicit start_line and end_line, e.g. ${RANGE_EXAMPLE}).`,
        };
      }
    }
    if (boundRanges && batch) {
      const topBatchMode = findBatchOnlySingleMode(input);
      if (topBatchMode) {
        return {
          kind: "block",
          reason: `Invalid get_file_context batch: "${topBatchMode}" is only supported with single-path "path", not batch "paths" (omit "${topBatchMode}" and pass start_line and end_line on each paths item, e.g. ${RANGE_EXAMPLE}).`,
        };
      }
    }
    if (INCOMPATIBLE_MODES.some((name) => input[name] !== undefined)) {
      return { kind: "passthrough" };
    }

    const rawPaths = batch ? input.paths : [input];
    if (!Array.isArray(rawPaths) || rawPaths.length === 0 || rawPaths.length > MAX_PATHS_PER_READ) {
      return { kind: "passthrough" };
    }

    // Whole-request canonical relative-path and text eligibility check: never normalize
    // inputs, never partly rewrite a mixed batch, and never default max_bytes on
    // non-canonical or document paths.
    const items: Row[] = [];
    for (let index = 0; index < rawPaths.length; index++) {
      const item = record(rawPaths[index]);
      if (!item) {
        return { kind: "passthrough" };
      }
      if (boundRanges && rawMaxBytes !== undefined) {
        const itemIncompat = findActiveIncompatibleMode(item);
        if (itemIncompat) {
          return {
            kind: "block",
            reason: `Invalid get_file_context at path index ${index}: max_bytes cannot be combined with "${itemIncompat}" (omit "${itemIncompat}" and pass explicit start_line and end_line, e.g. ${RANGE_EXAMPLE}).`,
          };
        }
      }
      if (boundRanges && batch) {
        const itemBatchMode = findBatchOnlySingleMode(item);
        if (itemBatchMode) {
          return {
            kind: "block",
            reason: `Invalid get_file_context batch at path index ${index}: "${itemBatchMode}" is only supported with single-path "path", not batch "paths" (omit "${itemBatchMode}" and pass start_line and end_line on each paths item, e.g. ${RANGE_EXAMPLE}).`,
          };
        }
      }
      if (INCOMPATIBLE_MODES.some((name) => item[name] !== undefined)) {
        return { kind: "passthrough" };
      }
      if (typeof item.path !== "string" || !isEligibleTextPath(item.path)) {
        return { kind: "passthrough" };
      }
      items.push(item);
    }

    const hasValidMaxBytes =
      typeof rawMaxBytes === "number" &&
      Number.isInteger(rawMaxBytes) &&
      rawMaxBytes >= MIN_SOURCE_PAGE_BYTES &&
      rawMaxBytes <= MAX_SOURCE_PAGE_BYTES;

    let maxBytes: number;
    let defaultedMaxBytes = false;
    let paths: Array<RequestedSpan & { input: Row }>;

    if (!boundRanges) {
      if (!hasValidMaxBytes) return { kind: "passthrough" };
      if (batch && (input.path !== undefined || input.start_line !== undefined || input.end_line !== undefined)) {
        return { kind: "passthrough" };
      }
      const parsed = items.map(textRange);
      if (parsed.some((p) => !p)) return { kind: "passthrough" };
      maxBytes = rawMaxBytes;
      paths = parsed as Array<RequestedSpan & { input: Row }>;
    } else {
      if (rawMaxBytes !== undefined && !hasValidMaxBytes) {
        return {
          kind: "block",
          reason: `Invalid get_file_context max_bytes: must be an integer from ${MIN_SOURCE_PAGE_BYTES} to ${MAX_SOURCE_PAGE_BYTES} (or omit max_bytes to default to ${DEFAULT_REVIEW_MAX_BYTES}).`,
        };
      }
      if (batch) {
        if (input.path !== undefined) return { kind: "passthrough" };
        if (
          input.start_line !== undefined ||
          input.end_line !== undefined ||
          findLineRangeTypoKey(input) !== undefined
        ) {
          return {
            kind: "block",
            reason: `Invalid get_file_context range at path index 0: pass start_line and end_line on each paths item (e.g. ${RANGE_EXAMPLE}).`,
          };
        }
      }

      const hasAnyRangeIntent =
        rawMaxBytes !== undefined ||
        items.some(
          (item) =>
            item.start_line !== undefined ||
            item.end_line !== undefined ||
            findLineRangeTypoKey(item) !== undefined,
        );
      if (!hasAnyRangeIntent) {
        return { kind: "passthrough" };
      }

      paths = [];
      const rangeErrors: Array<{ index: number; detail: string }> = [];
      for (let index = 0; index < items.length; index++) {
        const item = items[index]!;
        const typoKey = findLineRangeTypoKey(item);
        if (typoKey) {
          rangeErrors.push({
            index,
            detail: `unexpected "${typoKey}" — rename to "${suggestedRangeKey(typoKey)}"`,
          });
          continue;
        }
        const parsed = textRange(item);
        if (!parsed) {
          const detail =
            item.start_line !== undefined && item.end_line === undefined
              ? "missing end_line"
              : item.start_line === undefined && item.end_line !== undefined
                ? "missing start_line"
                : "require 1-based integer start_line <= end_line";
          rangeErrors.push({ index, detail });
          continue;
        }
        paths.push(parsed);
      }
      if (rangeErrors.length === 1) {
        const err = rangeErrors[0]!;
        return {
          kind: "block",
          reason: `Invalid get_file_context range at path index ${err.index}: ${err.detail} (use start_line and end_line, e.g. ${RANGE_EXAMPLE}).`,
        };
      }
      if (rangeErrors.length > 1) {
        const summary = rangeErrors.map((err) => `index ${err.index} (${err.detail})`).join("; ");
        return {
          kind: "block",
          reason: `Invalid get_file_context range at ${rangeErrors.length} paths items: ${summary} (use start_line and end_line, e.g. ${RANGE_EXAMPLE}).`,
        };
      }

      if (rawMaxBytes === undefined) {
        input.max_bytes = DEFAULT_REVIEW_MAX_BYTES;
        maxBytes = DEFAULT_REVIEW_MAX_BYTES;
        defaultedMaxBytes = true;
      } else {
        maxBytes = rawMaxBytes;
      }
    }

    const omitted: string[] = [];
    const revisedPaths = [...rawPaths];
    const requests = paths.map((range, index) => {
      const { input: rangeInput, path, start, end } = range;
      const key = this.key(repo, ref, path);
      const missing = uncovered({ start, end }, this.covered.get(key) ?? []);
      // A complete reread or an interior overlap retains the original request.
      if (missing.length !== 1) return { path, start, end };
      const remaining = missing[0]!;
      const label = `path ${index + 1}`;
      if (remaining.start > start) omitted.push(`${label} lines ${start}-${remaining.start - 1}`);
      if (remaining.end < end) omitted.push(`${label} lines ${remaining.end + 1}-${end}`);
      if (remaining.start !== start || remaining.end !== end) {
        if (batch) {
          revisedPaths[index] = { ...rangeInput, start_line: remaining.start, end_line: remaining.end };
        } else {
          input.start_line = remaining.start;
          input.end_line = remaining.end;
        }
      }
      return { path, ...remaining };
    });
    if (batch && omitted.length > 0) input.paths = revisedPaths;
    return {
      kind: "ready",
      read: { generation, repo, ref, maxBytes, defaultedMaxBytes, requests, omitted },
    };
  }

  observe(read: ReviewRead, sessionId: string, response: Row | undefined): void {
    if (sessionId !== this.sessionId || read.generation !== this.generation || !response) return;
    const snapshot = record(response.snapshot);
    if (response.repo !== read.repo || snapshot?.drift !== false || snapshot.verified_commit !== read.ref.toLowerCase()) return;
    if (snapshot.repo !== undefined && snapshot.repo !== read.repo) return;
    if (response.ref !== undefined && response.ref !== read.ref && response.ref !== read.ref.toLowerCase()) return;
    const files = response.files;
    if (!Array.isArray(files) || files.length > read.requests.length) return;

    // Each response row corresponds to an attempted input path. A page can end
    // inside the last visible row, or before the first unvisited sibling.
    const next = record(response.next);
    if (response.next !== undefined && !next) return;
    if (next) {
      const { path_index: index, start_line: start } = next;
      if (typeof index !== "number" || (index !== files.length - 1 && index !== files.length)) return;
      const request = read.requests[index];
      if (!request || !line(start) || start < request.start || start > request.end) return;
      if (index === files.length) {
        if (start !== request.start) return;
      } else {
        const previous = record(files[index]);
        if (!line(previous?.end_line) || start !== previous.end_line + 1) return;
      }
    } else if (files.length !== read.requests.length) return;

    for (let index = 0; index < files.length; index++) {
      const requested = read.requests[index]!;
      const file = record(files[index]);
      if (!file || file.path !== requested.path || file.status !== "indexed" || file.error !== undefined || file.skip_reason !== undefined) continue;
      // Legacy batch results carry the first chunk ordinal, even for line reads.
      if (file.chunk_ordinal !== undefined || file.start_line !== requested.start) continue;
      const end = file.end_line;
      if (!line(end) || end < requested.start || end > requested.end) continue;
      if (end < requested.end && next?.path_index !== index && file.total_lines !== end) continue;
      const content = file.content === undefined && end === requested.start ? "" : file.content;
      if (typeof content !== "string" || content.split("\n").length !== end - requested.start + 1) continue;
      if (!this.add(this.key(read.repo, read.ref, requested.path), { start: requested.start, end })) return;
    }
  }

  prepareEvidence(
    input: Row,
    generation: number,
    sessionId: string,
    requested: ExplicitEvidenceRequest | undefined,
  ): ReviewEvidenceRead | undefined {
    if (!requested || sessionId !== this.sessionId || generation !== this.generation) return undefined;
    if (input.view !== "evidence" || input.repos !== undefined) return undefined;
    const repo = input.repo;
    if (typeof repo !== "string" || repo.length === 0 || repo.length > 256 || repo !== repo.trim()) {
      return undefined;
    }
    if (input.base_ref !== requested.baseRef || input.ref !== requested.headRef) return undefined;
    const finalOffset = input.offset === undefined ? 0 : input.offset;
    if (finalOffset !== requested.offset) return undefined;
    return {
      generation,
      repo,
      baseRef: requested.baseRef,
      headRef: requested.headRef,
      offset: requested.offset,
    };
  }

  observeEvidenceResult(
    evidence: ReviewEvidenceRead,
    sessionId: string,
    response: Row | undefined,
  ): void {
    if (sessionId !== this.sessionId || evidence.generation !== this.generation || !response) return;
    if (response.view !== "evidence" || response.repo !== evidence.repo) return;

    const expectedBase = evidence.baseRef.toLowerCase();
    const expectedHead = evidence.headRef.toLowerCase();
    if (typeof response.base_ref !== "string" || response.base_ref.toLowerCase() !== expectedBase) return;
    if (typeof response.head_ref !== "string" || response.head_ref.toLowerCase() !== expectedHead) return;

    const snapshot = record(response.snapshot);
    if (!snapshot || snapshot.drift !== false) return;
    if (snapshot.repo !== undefined && snapshot.repo !== evidence.repo) return;
    if (typeof snapshot.base_commit !== "string" || snapshot.base_commit.toLowerCase() !== expectedBase) return;
    if (typeof snapshot.verified_commit !== "string" || snapshot.verified_commit.toLowerCase() !== expectedHead) return;

    if (typeof response.offset !== "number" || !Number.isSafeInteger(response.offset) || response.offset !== evidence.offset) return;
    if (response.page_token !== undefined && typeof response.page_token !== "string") return;
    const hasNextOffset = response.next_offset !== undefined;
    const hasPageToken = typeof response.page_token === "string" && response.page_token.trim().length > 0;
    if (hasNextOffset) {
      if (
        typeof response.next_offset !== "number" ||
        !Number.isSafeInteger(response.next_offset) ||
        response.next_offset <= response.offset
      ) {
        return;
      }
      if (!hasPageToken) return;
    } else if (hasPageToken) {
      return;
    }

    const files = response.files;
    if (!Array.isArray(files)) return;

    for (const rawFile of files) {
      const file = record(rawFile);
      if (!file) continue;
      if (file.status !== "indexed" || file.truncated === true) continue;
      if (file.error !== undefined || file.skip_reason !== undefined) continue;
      if (typeof file.reason === "string" && file.reason.trim().length > 0) continue;
      if (typeof file.path !== "string" || !isEligibleTextPath(file.path)) continue;
      if (typeof file.ref !== "string" || file.ref.toLowerCase() !== expectedHead) continue;
      const start = file.start_line;
      const end = file.end_line;
      if (!line(start) || !line(end) || end < start) continue;
      if (file.total_lines !== undefined && (!line(file.total_lines) || end > file.total_lines)) continue;
      if (typeof file.content !== "string") continue;
      if (file.content.split("\n").length !== end - start + 1) continue;
      if (!this.add(this.key(evidence.repo, evidence.headRef, file.path), { start, end })) return;
    }
  }

  private key(repo: string, ref: string, path: string): string {
    return JSON.stringify([repo, ref.toLowerCase(), path]);
  }

  private add(key: string, span: Span): boolean {
    const ordered = [...(this.covered.get(key) ?? []), span].sort((a, b) => a.start - b.start);
    const merged: Span[] = [];
    for (const current of ordered) {
      const previous = merged[merged.length - 1];
      if (previous && current.start <= previous.end + 1) previous.end = Math.max(previous.end, current.end);
      else merged.push({ ...current });
    }
    if (merged.length > MAX_RANGES_PER_FILE || (!this.covered.has(key) && this.covered.size >= MAX_FILES)) {
      this.covered.clear();
      return false;
    }
    this.covered.delete(key);
    this.covered.set(key, merged);
    return true;
  }
}
