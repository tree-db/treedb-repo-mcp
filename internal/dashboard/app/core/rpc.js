// Reusable typed RPC/HTTP client (Framework B Layer 4).
// Consumes Layer 3's { error: { code, message, request_id } } JSON error envelope.

const DEFAULT_TIMEOUT_MS = 30000;

export class RPCError extends Error {
  constructor({ status = 0, code = 'unknown_error', message = '', requestId = '', body = null } = {}) {
    super(message || (status ? `HTTP ${status}` : 'RPC request failed'));
    this.name = 'RPCError';
    this.status = status;
    this.code = code || 'unknown_error';
    this.requestId = requestId || '';
    this.body = body;
  }
}

export function isRPCError(err) {
  return err instanceof RPCError || (err && typeof err === 'object' && err.name === 'RPCError' && 'code' in err);
}

/**
 * Parse a Layer 3 error envelope `{ error: { code, message, request_id } }`,
 * with safe fallbacks for flat legacy JSON or plain text bodies.
 */
export function parseErrorPayload(payload, status = 0, headerRequestId = '') {
  if (payload && typeof payload === 'object') {
    const nested = payload.error;
    if (nested && typeof nested === 'object') {
      return {
        status,
        code: typeof nested.code === 'string' && nested.code ? nested.code : `http_${status || 'error'}`,
        message: typeof nested.message === 'string' && nested.message ? nested.message : `HTTP ${status}`,
        requestId: typeof nested.request_id === 'string' && nested.request_id
          ? nested.request_id
          : (headerRequestId || payload.request_id || ''),
        body: payload,
      };
    }
    const msg = typeof nested === 'string'
      ? nested
      : (typeof payload.message === 'string' ? payload.message : `HTTP ${status}`);
    return {
      status,
      code: typeof payload.code === 'string' && payload.code ? payload.code : `http_${status || 'error'}`,
      message: msg || `HTTP ${status}`,
      requestId: typeof payload.request_id === 'string' && payload.request_id
        ? payload.request_id
        : (headerRequestId || ''),
      body: payload,
    };
  }
  const text = typeof payload === 'string' ? payload.trim() : '';
  return {
    status,
    code: `http_${status || 'error'}`,
    message: text || `HTTP ${status}`,
    requestId: headerRequestId || '',
    body: text || null,
  };
}

async function parseErrorResponse(resp) {
  const status = resp?.status ?? 0;
  const headerRequestId = resp?.headers?.get?.('x-request-id') || '';
  try {
    const ct = resp?.headers?.get?.('content-type') || '';
    if (ct.includes('application/json')) {
      const json = await resp.json();
      return new RPCError(parseErrorPayload(json, status, headerRequestId));
    }
    const text = await resp.text();
    return new RPCError(parseErrorPayload(text, status, headerRequestId));
  } catch {
    return new RPCError(parseErrorPayload(null, status, headerRequestId));
  }
}

function combineSignals(signal, timeoutMs) {
  const controller = new AbortController();
  let timedOut = false;
  const timer = timeoutMs > 0
    ? setTimeout(() => {
      timedOut = true;
      controller.abort(new DOMException ? new DOMException('Request timed out', 'TimeoutError') : new Error('Request timed out'));
    }, timeoutMs)
    : null;

  let onAbort;
  if (signal) {
    if (signal.aborted) {
      if (timer) clearTimeout(timer);
      controller.abort(signal.reason);
    } else {
      onAbort = () => controller.abort(signal.reason);
      signal.addEventListener('abort', onAbort, { once: true });
    }
  }

  const cleanup = () => {
    if (timer) clearTimeout(timer);
    if (signal && onAbort) signal.removeEventListener('abort', onAbort);
  };

  return { signal: controller.signal, cleanup, didTimeout: () => timedOut };
}

function buildURL(baseUrl, path, query) {
  const base = baseUrl ? baseUrl.replace(/\/+$/, '') : '';
  const rel = path.startsWith('/') ? path : `/${path}`;
  let url = `${base}${rel}`;
  if (query && typeof query === 'object') {
    const params = new URLSearchParams();
    for (const [key, val] of Object.entries(query)) {
      if (val === undefined || val === null) continue;
      if (Array.isArray(val)) {
        for (const item of val) {
          if (item !== undefined && item !== null) params.append(key, String(item));
        }
      } else {
        params.append(key, String(val));
      }
    }
    const qs = params.toString();
    if (qs) url += (url.includes('?') ? '&' : '?') + qs;
  }
  return url;
}

/**
 * Create a typed RPC client consuming Layer 3's uniform JSON error envelope.
 */
export function createRPCClient({
  baseUrl = '',
  timeoutMs = DEFAULT_TIMEOUT_MS,
  headers: defaultHeaders = {},
  credentials = 'same-origin',
  fetchImpl = globalThis.fetch,
  onError = null,
} = {}) {
  async function request(method, path, {
    body,
    query,
    signal,
    timeoutMs: reqTimeoutMs = timeoutMs,
    headers: reqHeaders = {},
  } = {}) {
    const { signal: effSignal, cleanup, didTimeout } = combineSignals(signal, reqTimeoutMs);
    const mergedHeaders = {
      Accept: 'application/json',
      ...defaultHeaders,
      ...reqHeaders,
    };
    const init = {
      method,
      cache: 'no-store',
      credentials,
      signal: effSignal,
      headers: mergedHeaders,
    };
    if (body !== undefined) {
      init.headers['Content-Type'] = init.headers['Content-Type'] || 'application/json';
      init.body = typeof body === 'string' ? body : JSON.stringify(body);
    }

    try {
      const resp = await fetchImpl(buildURL(baseUrl, path, query), init);
      if (!resp.ok) {
        const rpcErr = await parseErrorResponse(resp);
        if (typeof onError === 'function') onError(rpcErr);
        throw rpcErr;
      }
      if (resp.status === 204) return null;
      const ct = resp.headers?.get?.('content-type') || '';
      if (!ct || ct.includes('application/json')) {
        return await resp.json();
      }
      return await resp.text();
    } catch (err) {
      if (isRPCError(err)) throw err;
      if (didTimeout()) {
        const timeoutErr = new RPCError({
          status: 408,
          code: 'timeout',
          message: `Request timed out after ${reqTimeoutMs}ms`,
        });
        if (typeof onError === 'function') onError(timeoutErr);
        throw timeoutErr;
      }
      throw err;
    } finally {
      cleanup();
    }
  }

  return {
    request,
    get: (path, opts) => request('GET', path, opts),
    post: (path, body, opts) => request('POST', path, { ...opts, body }),
    put: (path, body, opts) => request('PUT', path, { ...opts, body }),
    patch: (path, body, opts) => request('PATCH', path, { ...opts, body }),
    del: (path, opts) => request('DELETE', path, opts),
  };
}
