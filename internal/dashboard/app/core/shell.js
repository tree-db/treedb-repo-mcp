// Minimal reusable layout, navigation, auth-gate, and status-banner helpers
// (Framework B Layer 4). Zero dependencies; safe to run in Node and browsers.

import { can, deriveGateStatus } from './auth.js';

const HTML_ESCAPES = Object.freeze({
  '&': '&amp;',
  '<': '&lt;',
  '>': '&gt;',
  '"': '&quot;',
  "'": '&#39;',
});

export function escapeHTML(value) {
  if (value === null || value === undefined) return '';
  return String(value).replace(/[&<>"']/g, (ch) => HTML_ESCAPES[ch]);
}

/**
 * Filter navigation items by ACL using `can(principal, item.action, item.repo)`.
 * Items without `action` are always visible.
 */
export function filterNavItems(items, principal = null) {
  if (!Array.isArray(items)) return [];
  return items.filter((item) => {
    if (!item || typeof item !== 'object') return false;
    if (!item.action) return true;
    return can(principal, item.action, item.repo || '');
  });
}

/**
 * Render an accessible primary navigation bar from ACL-filtered items.
 */
export function renderNavLinks(items, { activeId = '', principal = null, label = 'Primary' } = {}) {
  const visible = filterNavItems(items, principal);
  const links = visible.map((item) => {
    const isActive = item.id === activeId;
    const current = isActive ? ' aria-current="page"' : '';
    const activeCls = isActive ? ' is-active' : '';
    return `<a class="core-nav-link${activeCls}" href="${escapeHTML(item.href || '#')}" data-nav-id="${escapeHTML(item.id)}"${current}>${escapeHTML(item.label || item.id)}</a>`;
  }).join('');
  return `<nav class="core-nav" aria-label="${escapeHTML(label)}">${links}</nav>`;
}

/**
 * Render a semantic status banner (`info` | `ok` | `warn` | `danger`).
 */
export function renderStatusBanner({ tone = 'info', title = '', message = '', dismissible = false } = {}) {
  if (!title && !message) return '';
  const safeTone = ['info', 'ok', 'warn', 'danger'].includes(tone) ? tone : 'info';
  const role = safeTone === 'danger' ? 'alert' : 'status';
  const titleHTML = title ? `<strong class="core-banner-title">${escapeHTML(title)}</strong>` : '';
  const msgHTML = message ? `<span class="core-banner-message">${escapeHTML(message)}</span>` : '';
  const closeHTML = dismissible
    ? '<button type="button" class="core-banner-dismiss" data-banner-dismiss aria-label="Dismiss">&times;</button>'
    : '';
  return `<div class="core-banner core-banner--${safeTone}" role="${role}">${titleHTML}${msgHTML}${closeHTML}</div>`;
}

/**
 * Render a login/auth gate panel for non-authenticated states.
 * Returns empty string when gate status is `'authenticated'`.
 */
export function renderAuthGate({
  state = null,
  appName = 'TreeDB',
  loginHref = '',
  requiredAction = '',
  repo = '',
} = {}) {
  const gate = deriveGateStatus({
    status: state?.status || 'anonymous',
    principal: state?.principal || null,
    requiredAction,
    repo,
  });
  if (gate === 'authenticated') return '';

  if (gate === 'loading') {
    return `<section class="core-auth-gate core-auth-gate--loading" role="status" aria-live="polite">
      <h2>Checking session…</h2>
      <p>Verifying access to ${escapeHTML(appName)}.</p>
    </section>`;
  }

  if (gate === 'forbidden') {
    const detail = requiredAction
      ? `Your account does not have permission to perform "${requiredAction}"${repo ? ` on ${repo}` : ''}.`
      : 'Your account does not have permission to access this view.';
    return `<section class="core-auth-gate core-auth-gate--forbidden" role="alert">
      <h2>Access denied</h2>
      <p>${escapeHTML(detail)}</p>
    </section>`;
  }

  if (gate === 'error') {
    return `<section class="core-auth-gate core-auth-gate--error" role="alert">
      <h2>Unable to verify session</h2>
      <p>${escapeHTML(state?.error || 'Please retry in a moment.')}</p>
    </section>`;
  }

  const actionHTML = loginHref
    ? `\n    <a class="core-auth-gate-action" href="${escapeHTML(loginHref)}">Sign in</a>`
    : '';
  return `<section class="core-auth-gate core-auth-gate--anonymous">
    <h2>Sign in to ${escapeHTML(appName)}</h2>
    <p>Authentication is required to continue.</p>${actionHTML}
  </section>`;
}

/**
 * Compose a minimal reusable application shell.
 */
export function renderAppShell({
  title = 'TreeDB',
  subtitle = '',
  activeId = '',
  navItems = [],
  principal = null,
  banner = null,
  authState = null,
  loginHref = '',
  requiredAction = '',
  repo = '',
  content = '',
} = {}) {
  const subHTML = subtitle ? `<span class="core-shell-subtitle">${escapeHTML(subtitle)}</span>` : '';
  const navHTML = navItems.length ? renderNavLinks(navItems, { activeId, principal }) : '';
  const bannerHTML = banner ? renderStatusBanner(banner) : '';
  const gateHTML = authState
    ? renderAuthGate({ state: authState, appName: title, loginHref, requiredAction, repo })
    : '';
  const mainHTML = gateHTML || content;

  return `<div class="core-shell">
    <header class="core-shell-header">
      <div class="core-shell-brand">
        <span class="core-shell-title">${escapeHTML(title)}</span>
        ${subHTML}
      </div>
      ${navHTML}
    </header>
    ${bannerHTML}
    <main class="core-shell-main">${mainHTML}</main>
  </div>`;
}

/**
 * Tiny state controller coordinating auth state and status banner updates.
 */
export function createShellController({ authClient = null, onChange = null } = {}) {
  let banner = null;
  const listeners = new Set();
  if (typeof onChange === 'function') listeners.add(onChange);

  function notify() {
    const snap = {
      authState: authClient ? authClient.getState() : null,
      banner,
    };
    for (const fn of listeners) {
      try {
        fn(snap);
      } catch {
        // Isolate subscriber errors.
      }
    }
  }

  const unsubAuth = authClient ? authClient.subscribe(notify) : () => {};

  return {
    getState: () => ({
      authState: authClient ? authClient.getState() : null,
      banner,
    }),
    setBanner(next) {
      banner = next || null;
      notify();
    },
    clearBanner() {
      banner = null;
      notify();
    },
    subscribe(listener) {
      if (typeof listener !== 'function') return () => {};
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    destroy() {
      unsubAuth();
      listeners.clear();
    },
  };
}
