const DEFAULT_TIMEOUT_MS = 30000;

export class ApiError extends Error {
  constructor(status, message, body = null) {
    super(message || `HTTP ${status}`);
    this.name = 'ApiError';
    this.status = status;
    this.body = body;
  }
}

async function parseErrorBody(resp) {
  try {
    const ct = resp.headers?.get?.('content-type') || '';
    if (ct.includes('application/json')) {
      const json = await resp.json();
      return { message: json?.error || json?.message || `HTTP ${resp.status}`, body: json };
    }
    const text = (await resp.text()).trim();
    return { message: text || `HTTP ${resp.status}`, body: text };
  } catch {
    return { message: `HTTP ${resp.status}`, body: null };
  }
}

function combineSignals(signal, timeoutMs) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(new Error('Request timed out')), timeoutMs);
  let onAbort;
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

export async function requestJSON(method, path, { body, signal, timeoutMs = DEFAULT_TIMEOUT_MS, fetchImpl = globalThis.fetch } = {}) {
  const { signal: effSignal, cleanup } = combineSignals(signal, timeoutMs);
  const init = {
    method,
    cache: 'no-store',
    signal: effSignal,
    headers: {},
  };
  if (body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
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

export async function get(path, opts = {}) {
  return requestJSON('GET', path, opts);
}

export async function post(path, body, opts = {}) {
  return requestJSON('POST', path, { ...opts, body });
}

export async function del(path, opts = {}) {
  return requestJSON('DELETE', path, opts);
}

export async function batch(requests, { signal, timeoutMs = DEFAULT_TIMEOUT_MS, fetchImpl = globalThis.fetch } = {}) {
  if (!Array.isArray(requests) || requests.length === 0) {
    return { elapsed_ms: 0, count: 0, results: {} };
  }
  try {
    const res = await requestJSON('POST', '/api/batch', {
      body: { requests },
      signal,
      timeoutMs,
      fetchImpl,
    });
    if (res && res.results && typeof res.results === 'object') {
      return res;
    }
  } catch (err) {
    if (signal?.aborted) throw err;
    // Fallback to direct parallel GETs if /api/batch is unavailable.
  }

  const started = Date.now();
  const results = {};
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
        body: { error: err?.message || 'Request failed' },
      };
    }
  }));
  return { elapsed_ms: Date.now() - started, count: requests.length, results };
}

export function isSubOK(sub) {
  return Boolean(sub && sub.status >= 200 && sub.status < 300 && sub.body && typeof sub.body === 'object');
}

export function createPollController({ intervalMs = 15000, isPaused, onTick }) {
  let inFlight = false;
  let queued = false;
  let timer = null;

  async function runNow() {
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

  function start() {
    stop();
    timer = setInterval(() => {
      if (!inFlight && !isPaused()) {
        void runNow();
      }
    }, intervalMs);
  }

  function stop() {
    if (timer) {
      clearInterval(timer);
      timer = null;
    }
  }

  return { runNow, start, stop, isInFlight: () => inFlight };
}
