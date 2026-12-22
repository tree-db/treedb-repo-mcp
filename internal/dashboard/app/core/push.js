// Reusable auto-reconnecting SSE client with Last-Event-ID cursor tracking
// and exponential backoff (Framework B Layer 4).

/**
 * Compute bounded exponential backoff delay in milliseconds.
 */
export function computeBackoffMs(attempt, {
  baseMs = 500,
  maxMs = 30000,
  jitter = 0,
  random = Math.random,
} = {}) {
  const exp = Math.max(0, Number(attempt) || 0);
  const raw = Math.min(maxMs, baseMs * Math.pow(2, exp));
  if (!jitter || jitter <= 0) return Math.round(raw);
  const spread = raw * Math.min(1, jitter);
  const factor = (random() * 2 - 1) * spread;
  return Math.max(0, Math.round(raw + factor));
}

/**
 * Incremental Server-Sent Events parser matching the WHATWG EventSource format.
 * Handles CRLF/LF/CR line endings, multi-line data fields, comments, retry hints,
 * and persistent Last-Event-ID cursor tracking across chunk boundaries.
 */
export function createSSEParser({ initialLastEventId = '', onEvent, onRetry } = {}) {
  let buffer = '';
  let eventType = '';
  let dataLines = [];
  let hasData = false;
  let lastEventId = initialLastEventId || '';
  let hasPendingId = false;
  let pendingId = '';
  let skipNextLF = false;

  function dispatch() {
    if (hasPendingId) {
      lastEventId = pendingId;
      hasPendingId = false;
      pendingId = '';
    }
    if (!hasData) {
      eventType = '';
      dataLines = [];
      return;
    }
    const evt = {
      id: lastEventId,
      event: eventType || 'message',
      data: dataLines.join('\n'),
    };
    eventType = '';
    dataLines = [];
    hasData = false;
    if (typeof onEvent === 'function') {
      onEvent(evt);
    }
  }

  function processLine(line) {
    if (line === '') {
      dispatch();
      return;
    }
    if (line.startsWith(':')) {
      return; // comment / heartbeat
    }
    const colon = line.indexOf(':');
    const field = colon === -1 ? line : line.slice(0, colon);
    let value = colon === -1 ? '' : line.slice(colon + 1);
    if (value.startsWith(' ')) value = value.slice(1);

    switch (field) {
      case 'event':
        eventType = value;
        break;
      case 'data':
        dataLines.push(value);
        hasData = true;
        break;
      case 'id':
        if (!value.includes('\0')) {
          pendingId = value;
          hasPendingId = true;
        }
        break;
      case 'retry': {
        if (/^\d+$/.test(value)) {
          const ms = Number(value);
          if (typeof onRetry === 'function') onRetry(ms);
        }
        break;
      }
      default:
        break;
    }
  }

  function feed(chunk) {
    if (!chunk) return;
    let start = 0;
    if (skipNextLF) {
      skipNextLF = false;
      if (chunk[0] === '\n') {
        start = 1;
      }
    }
    if (start >= chunk.length) return;
    buffer += start > 0 ? chunk.slice(start) : chunk;
    // Process trailing '\r' immediately as a line ending and skip a single
    // optional leading '\n' from the next chunk so CR-terminated events
    // dispatch without stalling at chunk boundaries or EOF.
    let idx = 0;
    while (idx < buffer.length) {
      const nl = buffer.indexOf('\n', idx);
      const cr = buffer.indexOf('\r', idx);
      let end = -1;
      let skip = 1;
      if (nl !== -1 && (cr === -1 || nl < cr)) {
        end = nl;
        skip = 1;
      } else if (cr !== -1) {
        end = cr;
        if (cr === buffer.length - 1) {
          skipNextLF = true;
          skip = 1;
        } else {
          skip = buffer[cr + 1] === '\n' ? 2 : 1;
        }
      } else {
        break;
      }
      const line = buffer.slice(idx, end);
      processLine(line);
      idx = end + skip;
    }
    if (idx > 0) {
      buffer = buffer.slice(idx);
    }
  }

  function reset() {
    buffer = '';
    eventType = '';
    dataLines = [];
    hasData = false;
    hasPendingId = false;
    pendingId = '';
    skipNextLF = false;
  }

  return {
    feed,
    reset,
    getLastEventId: () => lastEventId,
  };
}

/**
 * Create an auto-reconnecting SSE push client using fetch streaming so it works
 * in both browsers and Node.js, supports Last-Event-ID headers, and closes cleanly.
 */
export function createPushClient({
  url,
  headers = {},
  credentials = 'same-origin',
  fetchImpl = globalThis.fetch,
  initialLastEventId = '',
  baseBackoffMs = 500,
  maxBackoffMs = 30000,
  jitter = 0,
  maxRetries = Infinity,
  random = Math.random,
  setTimeoutImpl = globalThis.setTimeout,
  clearTimeoutImpl = globalThis.clearTimeout,
  onEvent = null,
  onStatus = null,
  onError = null,
} = {}) {
  let status = 'idle'; // 'idle' | 'connecting' | 'open' | 'reconnecting' | 'closed'
  let lastEventId = initialLastEventId || '';
  let attempt = 0;
  let lastError = null;
  let retryOverrideMs = null;
  let active = false;
  let generation = 0;
  let controller = null;
  let reconnectTimer = null;

  function isCurrent(gen) {
    return active && gen === generation;
  }

  function setStatus(next, err = null) {
    status = next;
    lastError = err;
    if (typeof onStatus === 'function') {
      try {
        onStatus(next, { lastEventId, attempt, error: err });
      } catch {
        // Isolate subscriber errors.
      }
    }
  }

  function clearReconnectTimer() {
    if (reconnectTimer !== null) {
      clearTimeoutImpl(reconnectTimer);
      reconnectTimer = null;
    }
  }

  function scheduleReconnect(err, gen = generation) {
    if (!isCurrent(gen)) return;
    if (attempt >= maxRetries) {
      active = false;
      generation += 1;
      setStatus('closed', err || lastError);
      return;
    }
    const delay = retryOverrideMs !== null
      ? retryOverrideMs
      : computeBackoffMs(attempt, {
        baseMs: baseBackoffMs,
        maxMs: maxBackoffMs,
        jitter,
        random,
      });
    attempt += 1;
    setStatus('reconnecting', err || null);
    reconnectTimer = setTimeoutImpl(() => {
      reconnectTimer = null;
      if (isCurrent(gen)) {
        void connectOnce(gen);
      }
    }, delay);
  }

  async function connectOnce(gen = generation) {
    if (!isCurrent(gen)) return;
    const localController = new AbortController();
    controller = localController;
    setStatus(attempt > 0 ? 'reconnecting' : 'connecting', null);

    const reqHeaders = {
      Accept: 'text/event-stream',
      'Cache-Control': 'no-cache',
      ...headers,
    };
    if (lastEventId) {
      reqHeaders['Last-Event-ID'] = lastEventId;
    }

    const parser = createSSEParser({
      initialLastEventId: lastEventId,
      onRetry: (ms) => {
        if (!isCurrent(gen)) return;
        retryOverrideMs = ms;
      },
      onEvent: (evt) => {
        if (!isCurrent(gen)) return;
        attempt = 0;
        lastEventId = parser.getLastEventId();
        if (typeof onEvent === 'function') {
          try {
            onEvent(evt);
          } catch {
            // Isolate subscriber errors so stream reading continues.
          }
        }
      },
    });

    let reader = null;
    try {
      const resp = await fetchImpl(url, {
        method: 'GET',
        credentials,
        cache: 'no-store',
        signal: localController.signal,
        headers: reqHeaders,
      });
      if (!isCurrent(gen)) return;
      if (!resp.ok) {
        const httpErr = new Error(`SSE HTTP ${resp.status}`);
        httpErr.status = resp.status;
        if (typeof onError === 'function') onError(httpErr);
        scheduleReconnect(httpErr, gen);
        return;
      }

      const contentType = resp.headers?.get?.('content-type') || '';
      if (!contentType.toLowerCase().includes('text/event-stream')) {
        const typeErr = new Error(`Invalid SSE content-type: ${contentType || 'missing'}`);
        if (typeof onError === 'function') onError(typeErr);
        scheduleReconnect(typeErr, gen);
        return;
      }

      setStatus('open', null);

      if (!resp.body || typeof resp.body.getReader !== 'function') {
        const text = await resp.text();
        if (!isCurrent(gen)) return;
        parser.feed(text);
        lastEventId = parser.getLastEventId();
        scheduleReconnect(null, gen);
        return;
      }

      reader = resp.body.getReader();
      const decoder = new TextDecoder();
      while (isCurrent(gen)) {
        const { value, done } = await reader.read();
        if (!isCurrent(gen)) break;
        if (done) break;
        parser.feed(decoder.decode(value, { stream: true }));
        lastEventId = parser.getLastEventId();
      }
      if (isCurrent(gen)) {
        const tail = decoder.decode();
        if (tail) {
          parser.feed(tail);
          lastEventId = parser.getLastEventId();
        }
        scheduleReconnect(null, gen);
      }
    } catch (err) {
      if (!isCurrent(gen) || localController.signal.aborted) return;
      if (typeof onError === 'function') onError(err);
      scheduleReconnect(err, gen);
    } finally {
      if (reader) {
        try {
          await reader.cancel();
        } catch {
          // Ignore cancel errors on already-closed streams.
        }
      }
      if (controller === localController) {
        controller = null;
      }
    }
  }

  function start() {
    if (active) return;
    generation += 1;
    const gen = generation;
    active = true;
    clearReconnectTimer();
    void connectOnce(gen);
  }

  function close() {
    generation += 1;
    active = false;
    clearReconnectTimer();
    if (controller) {
      try {
        controller.abort();
      } catch {
        // Ignore abort errors.
      }
      controller = null;
    }
    setStatus('closed', null);
  }

  return {
    start,
    close,
    getLastEventId: () => lastEventId,
    getState: () => ({ status, lastEventId, attempt, error: lastError }),
  };
}
