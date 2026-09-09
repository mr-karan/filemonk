// Minimal TUS 1.0.0 client for FileMonk's resumable upload endpoint.
//
// Creation, offset recovery, and termination with durable browser metadata.

import { config } from './main.js';
import { fingerprintFile, forgetUpload, recoveryKey, savedUploads, saveUpload, uploadLocation } from './upload-recovery.js';
import { boundedSignal } from './utils.js';

const TUS_VERSION = '1.0.0';
const REQUEST_TIMEOUT_MS = 20000;
// The server assembles a finished upload in the background and reports the
// file through HEAD once it exists. Polling stays well under the request
// timeout; the deadline matches the server's own bound on one publication.
const PUBLISH_POLL_MS = 2000;
const PUBLISH_DEADLINE_MS = 60 * 60 * 1000;

// Server-side outcomes HEAD reports through the Upload-Conflict header.
const CONFLICT_MESSAGES = {
  revision_conflict: 'The file version changed. Cancel this upload, refresh the files, and select the replacement again.',
  upload_skipped: 'Skipped because the name exists',
};

// Chunk size is a browser transfer preference, independent of storage blocks.
const FALLBACK_CHUNK_SIZE = 5 * 1024 * 1024;
const MAX_POLICY_EXTENSIONS = 100;
const MAX_VISIBLE_EXTENSIONS = 8;

function chunkSize() {
  const configured = config.limits?.chunkSize;
  return typeof configured === 'number' && configured > 0 ? configured : FALLBACK_CHUNK_SIZE;
}

function normaliseExtensions(extensions) {
  if (!Array.isArray(extensions)) return [];

  return extensions
    .filter((extension) => typeof extension === 'string')
    .map((extension) => extension.trim().toLowerCase())
    .filter((extension) => extension.startsWith('.') && extension.length > 1)
    .slice(0, MAX_POLICY_EXTENSIONS);
}

function policyFrom(value) {
  return {
    allowedExtensions: normaliseExtensions(value?.allowedExtensions),
    allowExtensionlessFiles: value?.allowExtensionlessFiles === true,
  };
}

export function uploadPolicy() {
  return policyFrom(config.uploadPolicy);
}

export function uploadAccept(policy = uploadPolicy()) {
  return policy.allowedExtensions.join(',');
}

export function uploadPolicyLabel(policy = uploadPolicy()) {
  const extensions = normaliseExtensions(policy.allowedExtensions);
  const visible = extensions.slice(0, MAX_VISIBLE_EXTENSIONS).map((extension) => extension.slice(1).toUpperCase());
  const remainder = extensions.length - visible.length;
  return `Allowed file types: ${visible.join(', ')}${remainder > 0 ? ` and ${remainder} more` : ''}`;
}

export function preflightUpload(file, policy = uploadPolicy()) {
  const activePolicy = policyFrom(policy);
  if (activePolicy.allowedExtensions.length === 0) return { allowed: true };

  const filename = String(file?.name || '').toLowerCase();
  const allowed = activePolicy.allowedExtensions.some((extension) => filename.endsWith(extension));
  if (allowed || (!filename.includes('.') && activePolicy.allowExtensionlessFiles)) {
    return { allowed: true };
  }

  return {
    allowed: false,
    statusText: `Not uploaded · ${uploadPolicyLabel(activePolicy)}`,
  };
}

export function uploadStatusText(err) {
  if (err?.code === 'file_type_not_allowed') {
    return `Not uploaded · ${uploadPolicyLabel(err.uploadPolicy)}`;
  }
  return err?.message || 'Upload failed';
}

// Upload requests can be rejected by FileMonk or by an edge security layer.
// Keep API/plain-text reasons when they are short and human-readable, but
// never put an HTML block page or an unbounded response body in the UI.
const MAX_ERROR_MESSAGE_LENGTH = 240;
const HTML_RESPONSE = /<(?:!doctype|html|head|body|script|style)\b/i;

function fallbackMessage(status, fallback) {
  if (status === 403) {
    return 'This file was blocked by the upload security policy. Its type or contents may not be allowed.';
  }
  if (status === 413) {
    return 'This file is too large to upload.';
  }
  if (status === 415) {
    return 'This file type is not allowed.';
  }
  if (status >= 500) {
    return 'The upload service hit a problem. Try again in a moment.';
  }
  if (status >= 400) {
    return 'The server refused this upload.';
  }
  return fallback;
}

function readableMessage(body, contentType = '') {
  const text = String(body || '').trim();
  const type = String(contentType || '').toLowerCase();
  if (!text || type.includes('text/html')) {
    return '';
  }
  if (type && !type.includes('json') && !type.startsWith('text/plain')) {
    return '';
  }

  let message = text;
  try {
    const parsed = JSON.parse(text);
    if (typeof parsed?.error === 'string') {
      message = parsed.error;
    } else if (typeof parsed?.message === 'string') {
      message = parsed.message;
    } else if (typeof parsed === 'string') {
      message = parsed;
    } else {
      return '';
    }
  } catch {
    if (type.includes('json')) {
      return '';
    }
  }

  message = message.replace(/\s+/g, ' ').trim();
  if (message.length > MAX_ERROR_MESSAGE_LENGTH || HTML_RESPONSE.test(message)) {
    return '';
  }
  return message;
}

function rejectedPolicy(body, status, contentType) {
  if (status !== 415 || !String(contentType || '').toLowerCase().includes('json')) return null;

  try {
    const parsed = JSON.parse(body);
    if (parsed?.code !== 'file_type_not_allowed') return null;
    return policyFrom({
      allowedExtensions: parsed.allowed_extensions,
      allowExtensionlessFiles: parsed.allow_extensionless_files,
    });
  } catch {
    return null;
  }
}

export function uploadError(body, status, fallback = 'Upload failed', contentType = '') {
  const rejected = rejectedPolicy(body, status, contentType);
  const err = new Error(rejected ? 'This file type is not allowed.' : (readableMessage(body, contentType) || fallbackMessage(status, fallback)));
  err.status = status;
  try {
    const parsed = JSON.parse(body);
    if (['upload_skipped', 'filename_conflict', 'revision_conflict'].includes(parsed.code)) err.code = parsed.code;
  } catch {}
  if (rejected) {
    err.code = 'file_type_not_allowed';
    err.uploadPolicy = rejected;
  }
  return err;
}

// TUS metadata is a comma-separated list of `key base64(value)` pairs.
function encodeMetadata(pairs) {
  return Object.entries(pairs)
    .filter(([, v]) => v !== undefined && v !== null && v !== '')
    .map(([k, v]) => `${k} ${btoa(unescape(encodeURIComponent(String(v))))}`)
    .join(',');
}

// PATCH one chunk and return the server's new offset. Uses XHR rather than
// fetch because only XHR reports upload progress.
function sendChunk(url, offset, blob, onProgress, signal, onName) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    const abort = () => xhr.abort();
    xhr.open('PATCH', url, true);
    xhr.timeout = 120000;
    xhr.setRequestHeader('Tus-Resumable', TUS_VERSION);
    xhr.setRequestHeader('Upload-Offset', String(offset));
    xhr.setRequestHeader('Content-Type', 'application/offset+octet-stream');

    xhr.upload.addEventListener('progress', (e) => {
      if (e.lengthComputable) {
        onProgress(offset + e.loaded);
      }
    });

    xhr.addEventListener('load', () => {
      if (xhr.status < 200 || xhr.status >= 300) {
        reject(uploadError(xhr.responseText, xhr.status, 'Upload failed', xhr.getResponseHeader('Content-Type')));
        return;
      }

      const header = xhr.getResponseHeader('Upload-Offset');
      const resolved = header === null ? NaN : Number(header);
      if (!Number.isSafeInteger(resolved) || resolved !== offset + blob.size) {
        reject(new Error('The server returned an invalid upload offset'));
        return;
      }
      reportUploadName(xhr.getResponseHeader('Upload-Filename'), onName);
      resolve({ offset: resolved, published: xhr.getResponseHeader('X-File-Id') !== null });
    });

    xhr.addEventListener('error', () => reject(uploadError('', 0, 'Network error during upload')));
    xhr.addEventListener('timeout', () => reject(uploadError('', 0, 'Upload request timed out')));
    xhr.addEventListener('abort', () => {
      const err = new Error(signal?.aborted ? 'Upload cancelled' : 'Upload interrupted');
      err.code = signal?.aborted ? 'upload_cancelled' : 'upload_interrupted';
      reject(err);
    });

    if (signal) {
      if (signal.aborted) {
        reject(new DOMException('Upload paused', 'AbortError'));
        return;
      }
      signal.addEventListener('abort', abort, { once: true });
      xhr.addEventListener('loadend', () => signal.removeEventListener('abort', abort), { once: true });
    }

    xhr.send(blob);
  });
}

function reportUploadName(encoded, onName) {
  if (encoded && onName) onName(new TextDecoder().decode(Uint8Array.from(atob(encoded), char => char.charCodeAt(0))));
}

async function getOffset(url, fileSize, signal, onName) {
  const resp = await fetch(url, {
    method: 'HEAD',
    headers: { 'Tus-Resumable': TUS_VERSION },
    signal: boundedSignal(REQUEST_TIMEOUT_MS, signal),
    redirect: 'error',
  });
  if (!resp.ok) {
    const conflict = resp.headers.get('Upload-Conflict');
    if (Object.hasOwn(CONFLICT_MESSAGES, conflict)) {
      const err = new Error(CONFLICT_MESSAGES[conflict]);
      err.code = conflict;
      throw err;
    }
    throw uploadError(await resp.text(), resp.status, 'Could not resume the upload', resp.headers.get('Content-Type'));
  }
  reportUploadName(resp.headers.get('Upload-Filename'), onName);
  const header = resp.headers.get('Upload-Offset');
  const offset = header === null ? NaN : Number(header);
  if (!Number.isSafeInteger(offset) || offset < 0 || offset > fileSize
    || resp.headers.get('Upload-Length') !== String(fileSize)) {
    throw new Error('The server returned an invalid upload offset');
  }
  return { offset, published: resp.headers.get('X-File-Id') !== null };
}

// Every byte is on the server; wait for it to publish the file.
async function awaitPublication(url, fileSize, signal, onName) {
  const deadline = Date.now() + PUBLISH_DEADLINE_MS;
  while (Date.now() < deadline) {
    signal?.throwIfAborted();
    // eslint-disable-next-line no-await-in-loop -- polling is serial by nature.
    await new Promise(resolve => setTimeout(resolve, PUBLISH_POLL_MS));
    // eslint-disable-next-line no-await-in-loop
    const { published } = await getOffset(url, fileSize, signal, onName);
    if (published) return;
  }
  throw uploadError('', 0, 'The upload finished but the file has not been published yet. Check the folder later.');
}

export async function terminateUpload(url) {
  const response = await fetch(url, {
    method: 'DELETE',
    headers: { 'Tus-Resumable': TUS_VERSION },
    keepalive: true,
    redirect: 'error',
    signal: boundedSignal(REQUEST_TIMEOUT_MS),
  });
  if (!response.ok && response.status !== 404 && response.status !== 410) {
    throw uploadError(await response.text(), response.status, 'Could not cancel the upload');
  }
}

// Upload one file. onProgress receives 0-100.
export async function uploadFile(options) {
  const { scope, file, signal } = options;
  if (!scope) return transferFile(options);
  if (!navigator.locks) throw new Error('This browser does not support safe upload recovery. Use a current browser over HTTPS.');
  const revisionKey = options.metadata?.expected_revision_id ? '.' + options.metadata.expected_revision_id : '';
  const key = options.resume?.key
    || `${recoveryKey(scope)}${file.size}.${file.lastModified}.${encodeURIComponent(file.name)}${revisionKey}`;
  return navigator.locks.request(key, { ifAvailable: true }, async lock => {
    if (!lock) throw new Error('This upload is active in another tab.');
    const record = options.resume || savedUploads(scope).find(item => item.key === key);
    if (record) {
      // A resumed transfer splices onto bytes the server already holds, so the
      // reselected file is hashed in full before any of it is sent.
      const fingerprint = await fingerprintFile(file, signal);
      if (record.fingerprint !== fingerprint || record.name !== file.name || record.size !== file.size) {
        throw new Error('This is not the original file. Reselect the file used to start this upload.');
      }
      return transferFile({ ...options, resume: record, key });
    }
    // A fresh upload starts sending at once. The fingerprint is computed
    // alongside and the recovery record is saved as soon as it is known.
    return transferFile({ ...options, key, fingerprint: fingerprintFile(file, signal) });
  });
}

async function createUpload(endpoint, file, metadata, signal, onName) {
  let createResp;
  try {
    createResp = await fetch(endpoint, {
      method: 'POST',
      headers: {
        'Tus-Resumable': TUS_VERSION,
        'Upload-Length': String(file.size),
        'Upload-Metadata': encodeMetadata({
          filename: file.name,
          // The server reads `content_type`; `filetype` is the conventional TUS
          // key that other clients send. Send both so either is honoured.
          content_type: file.type,
          filetype: file.type,
          ...metadata,
        }),
      },
      signal,
      redirect: 'error',
    });
  } catch {
    if (signal?.aborted) {
      const cancelled = new Error('Upload cancelled');
      cancelled.code = 'upload_cancelled';
      throw cancelled;
    }
    throw uploadError('', 0, 'Network error during upload');
  }

  if (!createResp.ok) {
    throw uploadError(
      await createResp.text(),
      createResp.status,
      'Could not start the upload',
      createResp.headers.get('Content-Type'),
    );
  }

  const returnedLocation = createResp.headers.get('Location');
  reportUploadName(createResp.headers.get('Upload-Filename'), onName);
  if (!returnedLocation) {
    throw uploadError('', createResp.status, 'The server did not return an upload location');
  }
  return uploadLocation(returnedLocation, endpoint);
}

async function transferFile({ endpoint, file, metadata = {}, onProgress = () => {}, onSession = () => {}, onName = () => {}, signal, resume, fingerprint, key }) {
  let finalName = file.name;
  const setName = name => { finalName = name; onName(name); };
  let record = resume;
  let location = record ? uploadLocation(record.location, endpoint) : null;
  let finished = false;
  if (!location) {
    try {
      location = await createUpload(endpoint, file, metadata, signal, setName);
    } catch (err) {
      if (err.code === 'upload_skipped') return { outcome: 'skipped', name: file.name };
      throw err;
    }
    if (key) {
      record = { key, location, name: file.name, destinationName: finalName, size: file.size, lastModified: file.lastModified, savedAt: Date.now(), conflictPolicy: metadata.conflict_policy };
      onSession(record, true);
      fingerprint.then(digest => {
        if (finished) return;
        record.fingerprint = digest;
        if (!saveUpload(record)) onSession(record, false);
      }, () => {});
    }
  } else {
    onSession(record, true);
  }

  const size = chunkSize();

  try {
    let { offset, published } = await getOffset(location, file.size, signal, setName);
    onProgress(file.size ? Math.floor(offset / file.size * 100) : 100);
    let recoveries = 0;
    while (offset < file.size) {
      const end = Math.min(offset + size, file.size);
      try {
        // eslint-disable-next-line no-await-in-loop -- chunks are strictly ordered.
        ({ offset, published } = await sendChunk(location, offset, file.slice(offset, end), (sent) => {
          onProgress(Math.round((sent / file.size) * 100));
        }, signal, setName));
        recoveries = 0;
      } catch (err) {
        if (signal?.aborted || ['upload_cancelled', 'upload_skipped', 'filename_conflict', 'revision_conflict'].includes(err?.code) || recoveries >= 2
          || (err.status && ![409, 423, 429, 500, 502, 503, 504].includes(err.status))) {
          throw err;
        }
        recoveries += 1;
        // A dropped response can mean the server committed the chunk. HEAD
        // makes retrying idempotent and repairs a stale client offset.
        // eslint-disable-next-line no-await-in-loop -- recovery is serialized.
        ({ offset, published } = await getOffset(location, file.size, signal, setName));
      }
    }
    if (!published) await awaitPublication(location, file.size, signal, setName);
    finished = true;
    forgetUpload(record);
    onProgress(100);
    return { outcome: 'uploaded', name: finalName };
  } catch (err) {
    if (err.code === 'upload_skipped') {
      finished = true;
      await terminateUpload(location);
      forgetUpload(record);
      return { outcome: 'skipped', name: file.name };
    }
    // A failed response may follow a committed write. Keep the session until
    // HEAD proves completion or the user explicitly cancels it.
    if ([404, 410].includes(err.status)) {
      forgetUpload(record);
      err.code = 'upload_session_gone';
      err.message = 'This upload expired or is unavailable. Start a new upload.';
    }
    throw err;
  }
}
