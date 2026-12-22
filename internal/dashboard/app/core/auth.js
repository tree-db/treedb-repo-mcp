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

function matchRepoPattern(pattern, target) {
  const p = normalizeRepo(pattern);
  const t = normalizeRepo(target);
  if (!p) return 0;
  if (p === t) return 3; // exact match
  if (p.endsWith('/*')) {
    const prefix = p.slice(0, -1); // keep trailing '/'
    if (t.startsWith(prefix)) return 2; // namespace wildcard
  }
  if (p === '*') return 1; // global wildcard
  return 0;
}

function extractGrantEntry(principal, repo) {
  const grants = principal?.grants;
  if (!grants || !repo) return null;

  let bestScore = 0;
  let bestGrant = null;

  if (Array.isArray(grants)) {
    for (const g of grants) {
      if (!g || typeof g !== 'object') continue;
      const pattern = g.repo ?? g.namespace ?? g.scope ?? '';
      const score = matchRepoPattern(pattern, repo);
      if (score > bestScore) {
        bestScore = score;
        bestGrant = typeof g === 'string' ? { role: g } : g;
      }
    }
    return bestGrant;
  }

  if (typeof grants === 'object') {
    for (const [pattern, value] of Object.entries(grants)) {
      const score = matchRepoPattern(pattern, repo);
      if (score > bestScore) {
        bestScore = score;
        if (typeof value === 'string') {
          bestGrant = { role: value };
        } else if (Array.isArray(value)) {
          bestGrant = { actions: value };
        } else if (value && typeof value === 'object') {
          bestGrant = value;
        }
      }
    }
  }

  return bestGrant;
}

/**
 * Evaluate whether `principal` may perform `action` (optionally scoped to `repo`).
 * Mirrors Layer 1's global role + per-repo/namespace grant semantics.
 */
export function can(principal, action, repo = '') {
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

  // Check explicit action allow-list on principal if present.
  if (Array.isArray(principal.actions) && principal.actions.some((a) => String(a).trim().toLowerCase() === act)) {
    if (!repo || !principal.repo_scoped) return true;
  }

  const targetRepo = normalizeRepo(repo);
  if (targetRepo) {
    const grant = extractGrantEntry(principal, targetRepo);
    if (grant) {
      if (Array.isArray(grant.actions)) {
        const normalized = grant.actions.map((a) => String(a).trim().toLowerCase());
        if (normalized.includes('*') || normalized.includes(act)) return true;
      }
      const grantRole = normalizeRole(grant.role);
      if (grantRole === 'none') return false;
      if (grantRole && ROLE_RANK[grantRole] >= requiredRank) return true;
      // Grant exists with lower role than required: deny if repo-scoped or grant is lower than global
      if (grantRole && ROLE_RANK[grantRole] < requiredRank) {
        return false;
      }
    }
    if (principal.repo_scoped) return false;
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
  sessionPath = '/api/auth/session',
  logoutPath = '/api/auth/logout',
  credentials = 'same-origin',
  fetchImpl = globalThis.fetch,
  onChange = null,
} = {}) {
  let state = createLoginGateState();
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
    setState(reduceLoginGate(state, { type: 'SESSION_CHECK_START' }));
    try {
      const resp = await fetchImpl(resolveUrl(sessionPath), {
        method: 'GET',
        credentials,
        cache: 'no-store',
        signal,
        headers: { Accept: 'application/json' },
      });
      if (resp.status === 401) {
        return setState(reduceLoginGate(state, { type: 'SESSION_LOADED', principal: null }));
      }
      if (resp.status === 403) {
        return setState(reduceLoginGate(state, { type: 'SESSION_FORBIDDEN', error: 'Forbidden' }));
      }
      if (!resp.ok) {
        return setState(reduceLoginGate(state, { type: 'SESSION_ERROR', error: `HTTP ${resp.status}` }));
      }
      const data = await resp.json();
      const principal = data?.principal ?? (data?.authenticated === false ? null : data);
      return setState(reduceLoginGate(state, { type: 'SESSION_LOADED', principal }));
    } catch (err) {
      if (signal?.aborted) return state;
      return setState(reduceLoginGate(state, {
        type: 'SESSION_ERROR',
        error: err?.message || 'Session check failed',
      }));
    }
  }

  async function logout({ signal } = {}) {
    try {
      await fetchImpl(resolveUrl(logoutPath), {
        method: 'POST',
        credentials,
        cache: 'no-store',
        signal,
      });
    } finally {
      setState(reduceLoginGate(state, { type: 'LOGOUT' }));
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
    can: (action, repo = '') => can(state.principal, action, repo),
  };
}
