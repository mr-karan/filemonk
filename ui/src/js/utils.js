const MAX_ERROR_MESSAGE_LENGTH = 240;
const HTML_RESPONSE = /<(?:!doctype|html|head|body|script|style)\b/i;

export function requestError(body, status, fallback = '', contentType = '') {
  const type = contentType.toLowerCase();
  let message = '';
  let details = {};
  if (type.includes('json') || !type) {
    try {
      details = JSON.parse(body) || {};
      message = typeof details === 'string' ? details : details.error || details.message || '';
    } catch {
      if (!type) message = body;
    }
  } else if (type.startsWith('text/plain')) {
    message = body;
  }
  message = typeof message === 'string' ? message.replace(/\s+/g, ' ').trim() : '';
  if (message.length > MAX_ERROR_MESSAGE_LENGTH || HTML_RESPONSE.test(message)) message = '';
  const error = new Error(message || fallback);
  error.status = status;
  error.code = typeof details.code === 'string' ? details.code : undefined;
  error.details = details;
  return error;
}

export async function request(url, init, { parseError = requestError, fallback, acceptStatus, errorFromResponse } = {}) {
  let response;
  try {
    response = await fetch(url, init);
  } catch (error) {
    if (init?.signal?.aborted) throw error;
    throw parseError('', 0, 'Could not reach the server');
  }
  if (!response.ok && !acceptStatus?.includes(response.status)) {
    const specialized = errorFromResponse?.(response);
    if (specialized) throw specialized;
    const body = await response.text().catch(() => '');
    throw parseError(body, response.status, fallback, response.headers.get('Content-Type') || '');
  }
  return response;
}

// Small DOM/format helpers shared by every view module.

// Show a toast. Falls back to alert() if Oat hasn't booted yet.
export function toast(message, variant = 'success', duration = 3500, title = '') {
  if (window.ot && window.ot.toast) {
    window.ot.toast(message, title, { duration, placement: 'top-center', variant });
    return;
  }
  window.alert(title ? `${title}: ${message}` : message);
}

// Titles keyed by status, so a quota problem or a permission wall reads as
// what it is instead of a generic failure. Anything unlisted falls back to
// its class: 4xx is something the user can fix, 5xx is not.
const ERROR_TITLES = {
  401: 'Signed out',
  403: 'Not allowed',
  404: 'Not found',
  408: 'Timed out',
  409: 'Already exists',
  413: 'Too large',
  415: 'File type not allowed',
  429: 'Too many requests',
  507: 'Storage full',
};

// Turn any failed request into { title, message } fit for a person. `status`
// is stamped on the error by api()/upload.js; no status means the request
// never reached the server at all.
export function describeError(err) {
  const status = err?.status;
  const message = (err?.message || '').trim();

  if (status === undefined || status === 0) {
    return {
      title: 'Connection problem',
      // fetch()'s own message ("Failed to fetch") explains nothing; replace
      // rather than surface it.
      message: 'Could not reach the server. Check your connection and try again.',
    };
  }

  if (ERROR_TITLES[status]) {
    return { title: ERROR_TITLES[status], message: message || 'The request could not be completed.' };
  }

  if (status >= 500) {
    return {
      title: 'Server error',
      message: message || 'The server hit a problem. Please try again in a moment.',
    };
  }

  return {
    title: 'Request refused',
    message: message || 'The request was refused. Check the details and try again.',
  };
}

// The one place every caught request error should land. Longer duration than
// a success blip: this is text the user actually has to read.
export function toastError(err) {
  const { title, message } = describeError(err);
  toast(message, 'danger', 6000, title);
}

// Promise-based confirm backed by the <dialog> template in base.html, so
// confirmations look like the rest of the app instead of a browser chrome box.
export function confirm(message = 'Are you sure?', okLabel = 'Confirm', variant = 'danger') {
  const tpl = document.getElementById('confirm-dialog-template');
  if (!tpl) {
    return Promise.resolve(window.confirm(message));
  }

  return new Promise((resolve) => {
    const dialog = tpl.content.firstElementChild.cloneNode(true);
    const btnOk = dialog.querySelector('[data-confirm-ok]');
    const btnCancel = dialog.querySelector('[data-confirm-cancel]');

    dialog.querySelector('[data-confirm-message]').textContent = message;
    btnOk.textContent = okLabel;
    btnOk.dataset.variant = variant;

    let settled = false;
    const done = (ok) => {
      if (settled) {
        return;
      }
      settled = true;
      resolve(ok);
      dialog.close();
      dialog.remove();
    };

    btnOk.addEventListener('click', () => done(true));
    btnCancel.addEventListener('click', () => done(false));
    dialog.addEventListener('cancel', (e) => {
      e.preventDefault();
      done(false);
    });
    dialog.addEventListener('close', () => done(false));

    document.body.appendChild(dialog);
    dialog.showModal();
    // Focus Cancel so pressing Enter cannot confirm a destructive action.
    // Escape and backdrop clicks also dismiss the dialog.
    btnCancel.focus();
  });
}

// Reload the page, optionally showing a toast once it comes back.
export function reload(message, variant = 'success') {
  if (message) {
    sessionStorage.setItem('fm-toast', JSON.stringify({ message, variant }));
  }
  window.location.reload();
}

// Navigate, optionally showing a toast on the destination page.
export function redirect(url, message, variant = 'success') {
  if (message) {
    sessionStorage.setItem('fm-toast', JSON.stringify({ message, variant }));
  }
  window.location.href = url;
}

export function copyToClipboard(text) {
  if (!navigator.clipboard) {
    toast('Clipboard unavailable', 'danger');
    return;
  }
  navigator.clipboard.writeText(text).then(
    () => toast('Copied to clipboard'),
    () => toast('Could not copy', 'danger'),
  );
}

// Human-readable byte size. Mirrors the server's FormatBytes so numbers
// rendered by Go and by JS always agree.
export function formatBytes(n) {
  if (n === null || n === undefined) {
    return '';
  }
  if (n < 1024) {
    return `${n} B`;
  }

  const units = ['KB', 'MB', 'GB', 'TB', 'PB'];
  let size = n / 1024;
  let i = 0;
  while (size >= 1024 && i < units.length - 1) {
    size /= 1024;
    i += 1;
  }

  return `${size >= 10 || Number.isInteger(size) ? Math.round(size) : size.toFixed(1)} ${units[i]}`;
}

// Start a native download. Download endpoints send Content-Disposition, so
// the browser handles the stream without buffering the whole file in memory.
// The endpoint may redirect to a storage origin; the attachment disposition
// means that redirect is still treated as a download rather than a page visit.
export function nativeDownload(url, filename = '') {
  const a = document.createElement('a');
  a.href = url;
  if (filename) {
    a.download = filename;
  }
  a.rel = 'noreferrer';
  a.hidden = true;
  document.body.appendChild(a);
  a.click();
  a.remove();
}

// Aborts after ms, or as soon as the caller's own signal fires.
export function boundedSignal(ms, signal) {
  const timeout = AbortSignal.timeout(ms);
  return signal ? AbortSignal.any([signal, timeout]) : timeout;
}

// Credentialed downloads still need fetch because a plain navigation cannot
// attach X-Share-Password. Keep this fallback bounded to that case.
export async function fetchAndSave(url, filename, headers = {}) {
  if (Object.keys(headers).length === 0) {
    nativeDownload(url, filename);
    return;
  }

  const resp = await request(url, { headers }, { fallback: 'The download could not be completed' });
  const blob = await resp.blob();
  const href = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = href;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(href);
}

export function niceDate(iso) {
  if (!iso) {
    return '';
  }
  const d = new Date(iso);
  return Number.isNaN(d.getTime())
    ? ''
    : d.toLocaleDateString(undefined, { day: '2-digit', month: 'short', year: 'numeric' });
}

// Binary units for the quota and size fields. Powers of 1024, matching how the
// server stores and enforces these numbers — a "1 GiB quota" must mean the same
// count of bytes on both sides or an admin sets a limit they did not intend.
//
// Distinct from formatBytes above, which is for *display* and mirrors the
// server's FormatBytes. These are for form fields that round-trip a value the
// user typed, so they must not lose precision to a friendly rendering.
export const BYTE_UNITS = { MiB: 1024 ** 2, GiB: 1024 ** 3, TiB: 1024 ** 4 };

// bytesToUnit renders a byte count in a fixed unit, for a form whose unit is
// part of the label. An unset value gives an empty field, which is not the same
// as zero: empty means "says nothing", zero would mean "no storage at all".
export function bytesToUnit(bytes, unit = 'GiB') {
  if (bytes === null || bytes === undefined) {
    return '';
  }
  return String(Math.round((bytes / BYTE_UNITS[unit]) * 100) / 100);
}

// bytesToBestUnit picks the largest unit that keeps the number above 1, for a
// form with a unit selector beside the field.
export function bytesToBestUnit(bytes) {
  for (const unit of ['TiB', 'GiB', 'MiB']) {
    if (bytes >= BYTE_UNITS[unit]) {
      return { value: Math.round((bytes / BYTE_UNITS[unit]) * 100) / 100, unit };
    }
  }
  return { value: Math.round((bytes / BYTE_UNITS.MiB) * 100) / 100, unit: 'MiB' };
}

// bytesFromUnit converts a typed value back to bytes, or null when the field
// says nothing. null is what the API takes for "leave this tier undecided";
// zero or a non-number is treated the same way rather than as a real limit,
// because a zero limit is an outage, not a stricter rule.
export function bytesFromUnit(value, unit = 'GiB') {
  const n = Number(value);
  if (value === '' || !Number.isFinite(n) || n <= 0) {
    return null;
  }
  return Math.round(n * BYTE_UNITS[unit]);
}
