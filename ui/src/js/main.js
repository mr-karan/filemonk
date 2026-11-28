// Global entry point. Loaded on every page; registers the shared Alpine
// store, the app-level component bound to <body>, and the api() helper.

import * as u from './utils.js';
import { register as registerTable } from './table.js';
import { clearUploadRecovery } from './upload-recovery.js';

if (typeof document !== 'undefined') {
  document.addEventListener('submit', event => {
    if (event.target instanceof HTMLFormElement && new URL(event.target.action).pathname === '/logout') {
      window.dispatchEvent(new Event('uploads:logout'));
      clearUploadRecovery();
    }
  });
}

const STORE = 'fm';

export const API_PREFIX = '/api/v1';

// Server-injected page config (see base.html).
export const config = (typeof window !== 'undefined' && window._FM_CONFIG) || {};

function getStore() {
  return window.Alpine.store(STORE);
}

// Returns true while a named api() call is in flight. Used for :aria-busy
// and :disabled bindings.
export function isLoading(name) {
  return (getStore().loading[name] || 0) > 0;
}

// JSON API helper. Surfaces server errors as toasts and tracks per-name
// loading state, so callers only handle the happy path. Thrown errors carry
// `status` so utils.describeError can tell a quota wall from an outage.
export async function api(name, uri, method = 'GET', data = null, options = {}) {
  const store = getStore();
  store.loading[name] = (store.loading[name] || 0) + 1;

  try {
    let resp;
    try {
      resp = await fetch(`${API_PREFIX}${uri}`, {
        method,
        body: data ? JSON.stringify(data) : null,
        headers: {
          Accept: 'application/json',
          ...(data ? { 'Content-Type': 'application/json; charset=utf-8' } : {}),
        },
      });
    } catch {
      // fetch only rejects when the server was never reached; status 0 marks
      // it so the toast talks about the connection, not the request.
      const err = new Error('Could not reach the server');
      err.status = 0;
      throw err;
    }

    const out = await resp.json().catch(() => ({}));
    if (!resp.ok) {
      const err = new Error(out.error || out.message || '');
      err.status = resp.status;
      throw err;
    }

    return out.data !== undefined ? out.data : out;
  } catch (err) {
    if (!options.silent) {
      u.toastError(err);
    }
    throw err;
  } finally {
    store.loading[name] = Math.max(0, (store.loading[name] || 1) - 1);
  }
}

// ============================================================
// Theme.
// The <head> boot script applies the stored theme before first paint; this
// only handles switching it afterwards.
const THEME_KEY = 'fm-theme';

export function setTheme(mode) {
  if (mode === 'system') {
    localStorage.removeItem(THEME_KEY);
    document.documentElement.removeAttribute('data-theme');
  } else {
    localStorage.setItem(THEME_KEY, mode);
    document.documentElement.setAttribute('data-theme', mode);
  }
}

export function currentTheme() {
  return localStorage.getItem(THEME_KEY) || 'system';
}

// ============================================================
function setupAlpine() {
  const Alpine = window.Alpine;
  registerTable(Alpine);

  if (!Alpine.store(STORE)) {
    Alpine.store(STORE, { loading: {} });
  }

  // Bound to <body>; gives every template access to these helpers.
  Alpine.data('app', () => ({
    isLoading,
    copyToClipboard: u.copyToClipboard,
    theme: currentTheme(),

    setTheme(mode) {
      this.theme = mode;
      setTheme(mode);
    },
  }));
}

(() => {
  // Drain a toast queued by a previous page before it navigated.
  const queued = sessionStorage.getItem('fm-toast');
  if (queued) {
    sessionStorage.removeItem('fm-toast');
    try {
      const { message, variant } = JSON.parse(queued);
      u.toast(message, variant);
    } catch { /* malformed entry; ignore */ }
  }

  document.addEventListener('alpine:init', setupAlpine, { once: true });
})();
