// Minimal TUS 1.0.0 client for FileMonk's resumable upload endpoint.
//
// The server speaks creation + PATCH; that's all we need, so this replaces a
// full upload library with ~80 lines. Chunked PATCHes give us real progress
// and let an interrupted transfer resume from the server's offset.

import { config } from './main.js';

const TUS_VERSION = '1.0.0';

// The server rejects any PATCH body larger than its configured chunk size
// (413 "chunk exceeds max chunk size"), so this must not be guessed — it is
// read from the limits the server injects into the page. The fallback matches
// the S3 multipart minimum, which is the smallest the server can be set to.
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
function sendChunk(url, offset, blob, onProgress, signal) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    const abort = () => xhr.abort();
    xhr.open('PATCH', url, true);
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

      const next = Number(xhr.getResponseHeader('Upload-Offset'));
      const resolved = Number.isFinite(next) ? next : offset + blob.size;
      if (!Number.isSafeInteger(resolved) || resolved <= offset) {
        reject(new Error('The server returned an invalid upload offset'));
        return;
      }
      resolve(resolved);
    });

    xhr.addEventListener('error', () => reject(uploadError('', 0, 'Network error during upload')));
    xhr.addEventListener('abort', () => {
      const err = new Error(signal?.aborted ? 'Upload cancelled' : 'Upload interrupted');
      err.code = signal?.aborted ? 'upload_cancelled' : 'upload_interrupted';
      reject(err);
    });

    if (signal) {
      if (signal.aborted) {
        xhr.abort();
        return;
      }
      signal.addEventListener('abort', abort, { once: true });
      xhr.addEventListener('loadend', () => signal.removeEventListener('abort', abort), { once: true });
    }

    xhr.send(blob);
  });
}

async function getOffset(url, signal) {
  const resp = await fetch(url, {
    method: 'HEAD',
    headers: { 'Tus-Resumable': TUS_VERSION },
    signal,
  });
  if (!resp.ok) {
    throw uploadError(await resp.text(), resp.status, 'Could not resume the upload', resp.headers.get('Content-Type'));
  }
  const offset = Number(resp.headers.get('Upload-Offset'));
  if (!Number.isSafeInteger(offset) || offset < 0) {
    throw new Error('The server returned an invalid upload offset');
  }
  return offset;
}

async function terminateUpload(url) {
  try {
    await fetch(url, {
      method: 'DELETE',
      headers: { 'Tus-Resumable': TUS_VERSION },
      keepalive: true,
    });
  } catch {
    // Expiry cleanup remains the final safety net when the connection is gone.
  }
}

// Upload one file. onProgress receives 0-100.
export async function uploadFile({ endpoint, file, metadata = {}, onProgress = () => {}, signal }) {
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

  const location = createResp.headers.get('Location');
  if (!location) {
    throw uploadError('', createResp.status, 'The server did not return an upload location');
  }

  const size = chunkSize();

  let offset = 0;
  let completed = false;
  try {
    let recoveries = 0;
    while (offset < file.size) {
      const end = Math.min(offset + size, file.size);
      try {
        // eslint-disable-next-line no-await-in-loop -- chunks are strictly ordered.
        offset = await sendChunk(location, offset, file.slice(offset, end), (sent) => {
          onProgress(Math.round((sent / file.size) * 100));
        }, signal);
      } catch (err) {
        if (signal?.aborted || err?.code === 'upload_cancelled' || recoveries >= 2) {
          throw err;
        }
        recoveries += 1;
        // A dropped response can mean the server committed the chunk. HEAD
        // makes retrying idempotent and repairs a stale client offset.
        // eslint-disable-next-line no-await-in-loop -- recovery is serialized.
        const serverOffset = await getOffset(location, signal);
        if (serverOffset > file.size) {
          throw new Error('The server returned an offset beyond the file size');
        }
        offset = serverOffset;
      }
    }
    completed = true;
    onProgress(100);
  } finally {
    if (!completed) {
      await terminateUpload(location);
    }
  }
}
