const DEFAULT_TIMEOUT_MS = 30000;

export class ApiError extends Error {
  readonly status: number;
  readonly body: unknown;

  constructor(status: number, message: string, body: unknown = null) {
    super(message || `HTTP ${status}`);
    this.name = 'ApiError';
    this.status = status;
    this.body = body;
  }
}

export interface RequestOptions {
  body?: unknown;
  signal?: AbortSignal;
  timeoutMs?: number;
  fetchImpl?: typeof fetch;
}

export interface BatchRequestItem {
  id: string;
  path: string;
}

export interface BatchSubResponse {
  status: number;
  elapsed_ms?: number;
  body?: any;
}

export interface BatchResponse {
  elapsed_ms: number;
  count: number;
  results: Record<string, BatchSubResponse>;
}

async function parseErrorBody(resp: Response): Promise<{ message: string; body: unknown }> {
  try {
    const ct = resp.headers?.get?.('content-type') || '';
    if (ct.includes('application/json')) {
      const json = await resp.json() as { error?: string; message?: string };
      return { message: json?.error || json?.message || `HTTP ${resp.status}`, body: json };
    }
    const text = (await resp.text()).trim();
    return { message: text || `HTTP ${resp.status}`, body: text };
  } catch {
    return { message: `HTTP ${resp.status}`, body: null };
  }
}

function combineSignals(signal: AbortSignal | undefined, timeoutMs: number): { signal: AbortSignal; cleanup: () => void } {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(new Error('Request timed out')), timeoutMs);
  let onAbort: (() => void) | undefined;
  if (signal) {
    if (signal.aborted) {
      clearTimeout(timer);
      controller.abort(signal.reason);
    } else {
      onAbort = () => controller.abort(signal.reason);
      signal.addEventListener('abort', onAbort, { once: true });
    }
  }
  const cleanup = () => {
    clearTimeout(timer);
    if (signal && onAbort) signal.removeEventListener('abort', onAbort);
  };
  return { signal: controller.signal, cleanup };
}

export async function requestJSON(
  method: string,
  path: string,
  { body, signal, timeoutMs = DEFAULT_TIMEOUT_MS, fetchImpl = globalThis.fetch }: RequestOptions = {},
): Promise<any> {
  const { signal: effSignal, cleanup } = combineSignals(signal, timeoutMs);
  const headers: Record<string, string> = {};
  const init: RequestInit = {
    method,
    cache: 'no-store',
    signal: effSignal,
    headers,
  };
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }
  try {
    const resp = await fetchImpl(path, init);
    if (!resp.ok) {
      const parsed = await parseErrorBody(resp);
      throw new ApiError(resp.status, parsed.message, parsed.body);
    }
    if (resp.status === 204) return null;
    return await resp.json();
  } finally {
    cleanup();
  }
}

export async function get(path: string, opts: RequestOptions = {}): Promise<any> {
  return requestJSON('GET', path, opts);
}

export async function post(path: string, body: unknown, opts: RequestOptions = {}): Promise<any> {
  return requestJSON('POST', path, { ...opts, body });
}

export async function del(path: string, opts: RequestOptions = {}): Promise<any> {
  return requestJSON('DELETE', path, opts);
}

export async function batch(
  requests: BatchRequestItem[],
  { signal, timeoutMs = DEFAULT_TIMEOUT_MS, fetchImpl = globalThis.fetch }: RequestOptions = {},
): Promise<BatchResponse> {
  if (!Array.isArray(requests) || requests.length === 0) {
    return { elapsed_ms: 0, count: 0, results: {} };
  }
  try {
    const res = await requestJSON('POST', '/api/batch', {
      body: { requests },
      signal,
      timeoutMs,
      fetchImpl,
    }) as BatchResponse | null;
    if (res && res.results && typeof res.results === 'object') {
      return res;
    }
  } catch (err) {
    if (signal?.aborted) throw err;
    // Fallback to direct parallel GETs if /api/batch is unavailable.
  }

  const started = Date.now();
  const results: Record<string, BatchSubResponse> = {};
  await Promise.all(requests.map(async ({ id, path }) => {
    const subStart = Date.now();
    try {
      const body = await get(path, { signal, timeoutMs, fetchImpl });
      results[id] = { status: 200, elapsed_ms: Date.now() - subStart, body };
    } catch (err) {
      if (signal?.aborted) throw err;
      const status = err instanceof ApiError ? err.status : 503;
      results[id] = {
        status,
        elapsed_ms: Date.now() - subStart,
        body: { error: (err as Error)?.message || 'Request failed' },
      };
    }
  }));
  return { elapsed_ms: Date.now() - started, count: requests.length, results };
}

export function isSubOK(sub: BatchSubResponse | null | undefined): boolean {
  return Boolean(sub && sub.status >= 200 && sub.status < 300 && sub.body && typeof sub.body === 'object');
}

export interface PollController {
  runNow(): Promise<void>;
  start(): void;
  stop(): void;
  isInFlight(): boolean;
}

export function createPollController({
  intervalMs = 15000,
  isPaused,
  onTick,
}: {
  intervalMs?: number;
  isPaused: () => boolean;
  onTick: () => Promise<void> | void;
}): PollController {
  let inFlight = false;
  let queued = false;
  let timer: ReturnType<typeof setInterval> | null = null;

  async function runNow(): Promise<void> {
    if (inFlight) {
      queued = true;
      return;
    }
    inFlight = true;
    try {
      await onTick();
    } finally {
      inFlight = false;
      if (queued) {
        queued = false;
        void runNow();
      }
    }
  }

  function start(): void {
    stop();
    timer = setInterval(() => {
      if (!inFlight && !isPaused()) {
        void runNow();
      }
    }, intervalMs);
  }

  function stop(): void {
    if (timer) {
      clearInterval(timer);
      timer = null;
    }
  }

  return { runNow, start, stop, isInFlight: () => inFlight };
}
