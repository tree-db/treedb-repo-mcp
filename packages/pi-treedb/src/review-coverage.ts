const MAX_FILES = 128;
const MAX_RANGES_PER_FILE = 32;
const MAX_PATHS_PER_READ = 16;
const FULL_SHA = /^[a-f0-9]{40}$/i;
const INCOMPATIBLE_MODES = ["full", "outline", "include_image", "start_page", "end_page", "chunk_ordinal"];

type Row = Record<string, unknown>;
type Span = { start: number; end: number };
type RequestedSpan = Span & { path: string };

export interface ReviewRead {
  generation: number;
  repo: string;
  ref: string;
  maxBytes: number;
  requests: RequestedSpan[];
  omitted: string[];
}

function record(value: unknown): Row | undefined {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Row : undefined;
}

function line(value: unknown): value is number {
  // Leave room for the exclusive end when combining or trimming inclusive spans.
  return typeof value === "number" && Number.isSafeInteger(value) && value > 0 && value < Number.MAX_SAFE_INTEGER;
}

function textRange(value: unknown): (RequestedSpan & { input: Row }) | undefined {
  const input = record(value);
  if (!input || INCOMPATIBLE_MODES.some((name) => input[name] !== undefined)) return undefined;
  const { path, start_line: start, end_line: end } = input;
  if (typeof path !== "string" || path.length === 0 || path.length > 4096 || path !== path.trim()) return undefined;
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

  prepare(input: Row, generation: number): ReviewRead | undefined {
    if (generation !== this.generation) return undefined;
    const { max_bytes: maxBytes, repo, ref } = input;
    if (typeof maxBytes !== "number" || !Number.isInteger(maxBytes) || maxBytes < 4096 || maxBytes > 16384) return undefined;
    if (typeof repo !== "string" || repo.length === 0 || repo.length > 256 || repo !== repo.trim()) return undefined;
    if (typeof ref !== "string" || !FULL_SHA.test(ref)) return undefined;
    if (input.repos !== undefined || INCOMPATIBLE_MODES.some((name) => input[name] !== undefined)) return undefined;

    const batch = input.paths !== undefined;
    if (batch && (input.path !== undefined || input.start_line !== undefined || input.end_line !== undefined)) return undefined;
    const rawPaths = batch ? input.paths : [input];
    if (!Array.isArray(rawPaths) || rawPaths.length === 0 || rawPaths.length > MAX_PATHS_PER_READ) return undefined;
    const paths = rawPaths.map(textRange);
    if (paths.some((path) => !path)) return undefined;

    const omitted: string[] = [];
    const revisedPaths = [...rawPaths];
    const requests = paths.map((range, index) => {
      const { input: rangeInput, path, start, end } = range!;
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
    return { generation, repo, ref, maxBytes, requests, omitted };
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
      this.add(this.key(read.repo, read.ref, requested.path), { start: requested.start, end });
    }
  }

  private key(repo: string, ref: string, path: string): string {
    return JSON.stringify([repo, ref.toLowerCase(), path]);
  }

  private add(key: string, span: Span): void {
    const ordered = [...(this.covered.get(key) ?? []), span].sort((a, b) => a.start - b.start);
    const merged: Span[] = [];
    for (const current of ordered) {
      const previous = merged[merged.length - 1];
      if (previous && current.start <= previous.end + 1) previous.end = Math.max(previous.end, current.end);
      else merged.push({ ...current });
    }
    this.covered.delete(key);
    this.covered.set(key, merged.slice(-MAX_RANGES_PER_FILE));
    if (this.covered.size > MAX_FILES) this.covered.delete(this.covered.keys().next().value!);
  }
}
