// Reusable authentication, RBAC/ACL, and login-gate helpers (Framework B Layer 4).
// Mirrors Layer 1 global roles (viewer, member, admin) and per-repo/per-namespace grants.

export const ROLES = Object.freeze(['viewer', 'member', 'admin']);

const ROLE_RANK = Object.freeze({
  none: 0,
  viewer: 1,
  member: 2,
  admin: 3,
});

const ACTION_MIN_ROLE = Object.freeze({
  // Direct role checks
  viewer: 'viewer',
  member: 'member',
  admin: 'admin',
  // Read actions
  read: 'viewer',
  view: 'viewer',
  list: 'viewer',
  query: 'viewer',
  search: 'viewer',
  subscribe: 'viewer',
  // Write actions
  write: 'member',
  create: 'member',
  update: 'member',
  edit: 'member',
  sync: 'member',
  trigger: 'member',
  comment: 'member',
  review: 'member',
  // Admin actions
  delete: 'admin',
  manage_users: 'admin',
  manage_acl: 'admin',
  manage_tokens: 'admin',
  config: 'admin',
});

function normalizeRole(role) {
  if (typeof role !== 'string') return '';
  const r = role.trim().toLowerCase();
  return Object.hasOwn(ROLE_RANK, r) ? r : '';
}

function normalizeRepo(repo) {
  if (typeof repo !== 'string') return '';
  return repo.trim().toLowerCase();
}

const ACTION_TIER = Object.freeze({
  viewer: 'read',
  member: 'write',
  admin: 'admin',
  read: 'read',
  write: 'write',
});

function actionToServerAction(requiredRole) {
  return ACTION_TIER[requiredRole] || 'admin';
}

function grantActionCovers(grantAction, neededAction) {
  if (typeof grantAction !== 'string') return false;
  const g = grantAction.trim().toLowerCase();
  const n = actionToServerAction(neededAction);
  if (g === 'admin') return true;
  if (g === 'write') return n === 'read' || n === 'write';
  if (g === 'read') return n === 'read';
  return false;
}

function isGrantExpired(grant, nowMs) {
  const raw = grant?.expires_at ?? grant?.expiresAt;
  if (raw === undefined || raw === null || raw === '') return false;
  const expMs = typeof raw === 'number' ? raw : Date.parse(String(raw));
  if (!Number.isFinite(expMs)) return true; // fail closed on invalid expiry
  return nowMs >= expMs;
}

function matchRepoPattern(pattern, target) {
  const p = normalizeRepo(pattern);
  const t = normalizeRepo(target);
  if (p === '*') return 1; // global wildcard
  if (!p || !t) return 0;
  if (p === t) return 3; // exact match
  if (p.endsWith('/*')) {
    const prefix = p.slice(0, -1); // keep trailing '/'
    if (t.startsWith(prefix)) return 2; // namespace wildcard
  }
  return 0;
}

function grantMatchesNamespace(grant, targetNamespace) {
  const raw = grant?.namespace;
  if (raw === undefined || raw === null) return true;
  const ns = normalizeRepo(raw);
  if (ns === '' || ns === '*') return true;
  return matchRepoPattern(ns, targetNamespace) > 0;
}

function grantAllowsAction(grant, act, requiredRole) {
  if (!grant || typeof grant !== 'object') return false;
  if (typeof grant.action === 'string' && grant.action.trim() !== '') {
    return grantActionCovers(grant.action, requiredRole);
  }
  if (Array.isArray(grant.actions)) {
    const normalized = grant.actions.map((a) => String(a).trim().toLowerCase());
    return normalized.includes('*') || normalized.includes(act);
  }
  if (typeof grant.role === 'string') {
    const grantRole = normalizeRole(grant.role);
    if (!grantRole || grantRole === 'none') return false;
    return ROLE_RANK[grantRole] >= ROLE_RANK[requiredRole];
  }
  return false;
}

function evaluateGrantsForRepo(grants, targetRepo, targetNamespace, act, requiredRole, nowMs) {
  if (!grants || !targetRepo) return false;

  if (Array.isArray(grants)) {
    for (const g of grants) {
      if (!g || typeof g !== 'object') continue;
      if (isGrantExpired(g, nowMs)) continue;
      const pattern = g.repo ?? g.scope ?? '';
      if (matchRepoPattern(pattern, targetRepo) === 0) continue;
      if (!grantMatchesNamespace(g, targetNamespace)) continue;
      if (grantAllowsAction(g, act, requiredRole)) return true;
    }
    return false;
  }

  if (typeof grants === 'object') {
    let bestScore = 0;
    let bestGrant = null;
    for (const [pattern, value] of Object.entries(grants)) {
      const score = matchRepoPattern(pattern, targetRepo);
      if (score === 0) continue;
      let entry = null;
      if (typeof value === 'string') {
        entry = { role: value };
      } else if (Array.isArray(value)) {
        entry = { actions: value };
      } else if (value && typeof value === 'object') {
        entry = value;
      }
      if (!entry) continue;
      if (isGrantExpired(entry, nowMs)) continue;
      if (!grantMatchesNamespace(entry, targetNamespace)) continue;
      if (score > bestScore) {
        bestScore = score;
        bestGrant = entry;
      }
    }
    if (!bestGrant) return false;
    return grantAllowsAction(bestGrant, act, requiredRole);
  }

  return false;
}

/**
 * Evaluate whether `principal` may perform `action` (optionally scoped to `repo`).
 * Mirrors Layer 1's global role cap + per-repo/namespace ACL grant semantics:
 * - Global admins have full access across all repos and actions.
 * - Global role caps apply (e.g., viewers cannot write even with a write grant).
 * - Non-admin repo-scoped checks require at least one matching non-expired grant.
 */
export function can(principal, action, repo = '', options = {}) {
  if (!principal || typeof principal !== 'object') return false;
  if (principal.authenticated === false || principal.disabled === true) return false;

  const act = typeof action === 'string' ? action.trim().toLowerCase() : '';
  if (!act) return false;

  const requiredRole = ACTION_MIN_ROLE[act] || 'admin';
  const requiredRank = ROLE_RANK[requiredRole];
  const globalRole = normalizeRole(principal.role);
  const globalRank = globalRole ? ROLE_RANK[globalRole] : 0;

  // Global admins have full access across all repos and actions.
  if (globalRank >= ROLE_RANK.admin) return true;

  // Global role cap: viewers can never write/admin; members cannot admin.
  if (globalRank < requiredRank) return false;

  const targetRepo = normalizeRepo(repo);
  if (targetRepo) {
    const targetNamespace = typeof options === 'string'
      ? normalizeRepo(options)
      : normalizeRepo(options?.namespace);
    const nowRaw = options && typeof options === 'object' ? options.now : undefined;
    const nowMs = nowRaw === undefined
      ? Date.now()
      : (nowRaw instanceof Date ? nowRaw.getTime() : Number(nowRaw));
    return evaluateGrantsForRepo(
      principal.grants,
      targetRepo,
      targetNamespace,
      act,
      requiredRole,
      nowMs,
    );
  }

  // Check explicit action allow-list on principal if present.
  if (Array.isArray(principal.actions) && principal.actions.some((a) => String(a).trim().toLowerCase() === act)) {
    return !principal.repo_scoped;
  }

  return globalRank >= requiredRank;
}

/**
 * Create initial login-gate state snapshot.
 */
export function createLoginGateState(overrides = {}) {
  return Object.freeze({
    status: 'loading', // 'loading' | 'anonymous' | 'authenticated' | 'forbidden' | 'error'
    principal: null,
    error: null,
    updatedAt: null,
    ...overrides,
  });
}

/**
 * Pure reducer for login-gate state transitions.
 */
export function reduceLoginGate(state, event) {
  const prev = state || createLoginGateState();
  const now = event?.at ?? Date.now();
  switch (event?.type) {
    case 'SESSION_CHECK_START':
      return Object.freeze({
        ...prev,
        status: 'loading',
        error: null,
        updatedAt: now,
      });
    case 'SESSION_LOADED': {
      const principal = event.principal && event.principal.authenticated !== false
        ? event.principal
        : null;
      return Object.freeze({
        status: principal ? 'authenticated' : 'anonymous',
        principal,
        error: null,
        updatedAt: now,
      });
    }
    case 'SESSION_FORBIDDEN':
      return Object.freeze({
        status: 'forbidden',
        principal: event.principal ?? prev.principal ?? null,
        error: event.error || 'Access denied',
        updatedAt: now,
      });
    case 'SESSION_ERROR':
      return Object.freeze({
        status: 'error',
        principal: null,
        error: event.error || 'Unable to verify session',
        updatedAt: now,
      });
    case 'LOGOUT':
      return Object.freeze({
        status: 'anonymous',
        principal: null,
        error: null,
        updatedAt: now,
      });
    default:
      return prev;
  }
}

/**
 * Derive effective gate status for a route/view that may require an action/repo ACL.
 */
export function deriveGateStatus({ status, principal, requiredAction = '', repo = '' } = {}) {
  if (status === 'loading') return 'loading';
  if (status === 'error') return 'error';
  if (status === 'forbidden') return 'forbidden';
  if (status !== 'authenticated' || !principal) return 'anonymous';
  if (requiredAction && !can(principal, requiredAction, repo)) return 'forbidden';
  return 'authenticated';
}

/**
 * Create a lightweight auth/session client with observable login-gate state.
 */
export function createAuthClient({
  baseUrl = '',
  sessionPath = '/auth/me',
  logoutPath = '/auth/logout',
  csrfHeaderName = 'X-CSRF-Token',
  credentials = 'same-origin',
  fetchImpl = globalThis.fetch,
  onChange = null,
} = {}) {
  let state = createLoginGateState();
  let csrfToken = '';
  let generation = 0;
  const listeners = new Set();
  if (typeof onChange === 'function') listeners.add(onChange);

  function setState(next) {
    state = next;
    for (const fn of listeners) {
      try {
        fn(state);
      } catch {
        // Isolate subscriber errors.
      }
    }
    return state;
  }

  function resolveUrl(path) {
    if (!baseUrl) return path;
    return `${baseUrl.replace(/\/+$/, '')}${path.startsWith('/') ? path : `/${path}`}`;
  }

  async function loadSession({ signal } = {}) {
    const gen = ++generation;
    setState(reduceLoginGate(state, { type: 'SESSION_CHECK_START' }));
    try {
      const resp = await fetchImpl(resolveUrl(sessionPath), {
        method: 'GET',
        credentials,
        cache: 'no-store',
        signal,
        headers: { Accept: 'application/json' },
      });
      if (gen !== generation) return state;
      if (resp.status === 401) {
        csrfToken = '';
        return setState(reduceLoginGate(state, { type: 'SESSION_LOADED', principal: null }));
      }
      if (resp.status === 403) {
        return setState(reduceLoginGate(state, { type: 'SESSION_FORBIDDEN', error: 'Forbidden' }));
      }
      if (!resp.ok) {
        csrfToken = '';
        return setState(reduceLoginGate(state, { type: 'SESSION_ERROR', error: `HTTP ${resp.status}` }));
      }
      const data = await resp.json();
      if (gen !== generation) return state;
      const principal = data?.principal ?? (data?.authenticated === false ? null : data);
      csrfToken = principal ? String(data?.csrf_token ?? principal?.csrf_token ?? '') : '';
      return setState(reduceLoginGate(state, { type: 'SESSION_LOADED', principal }));
    } catch (err) {
      if (gen !== generation || signal?.aborted) return state;
      csrfToken = '';
      return setState(reduceLoginGate(state, {
        type: 'SESSION_ERROR',
        error: err?.message || 'Session check failed',
      }));
    }
  }

  async function logout({ signal } = {}) {
    const headers = { Accept: 'application/json' };
    if (csrfToken) {
      headers[csrfHeaderName] = csrfToken;
    }
    try {
      const resp = await fetchImpl(resolveUrl(logoutPath), {
        method: 'POST',
        credentials,
        cache: 'no-store',
        signal,
        headers,
      });
      if (resp.ok || resp.status === 401) {
        generation += 1;
        csrfToken = '';
        setState(reduceLoginGate(state, { type: 'LOGOUT' }));
      }
    } catch {
      // Keep local auth state until logout is confirmed or server reports 401.
    }
    return state;
  }

  function subscribe(listener) {
    if (typeof listener !== 'function') return () => {};
    listeners.add(listener);
    return () => listeners.delete(listener);
  }

  return {
    getState: () => state,
    subscribe,
    loadSession,
    logout,
    can: (action, repo = '', options = {}) => can(state.principal, action, repo, options),
  };
}
