// Minimal TUS 1.0.0 client for FileMonk's resumable upload endpoint.

import { config } from './main.js';
import { retryAfterSessionExpiry } from './session.js';
import { fingerprintFile, forgetUpload, recoveryKey, savedUploads, saveUpload, uploadLocation } from './upload-recovery.js';
import { boundedSignal, request, requestError } from './utils.js';

const TUS_VERSION = '1.0.0';
const REQUEST_TIMEOUT_MS = 20000;
// The server assembles a finished upload in the background and reports the
// file through HEAD once it exists. Polling stays well under the request
// timeout; the deadline matches the server's own bound on one publication.
const PUBLISH_POLL_MS = 2000;
const PUBLISH_DEADLINE_MS = 60 * 60 * 1000;

const CONFLICT_MESSAGES = {
  revision_conflict: 'The file version changed. Refresh the files and select the replacement again.',
  upload_skipped: 'Skipped because the name exists',
  filename_conflict: 'A file or folder with that name already exists.',
};

// Chunk size is a browser transfer preference, independent of storage blocks.
const FALLBACK_CHUNK_SIZE = 5 * 1024 * 1024;
export function chunkSize() {
  const configured = config.limits?.chunkSize;
  return typeof configured === 'number' && configured > 0 ? configured : FALLBACK_CHUNK_SIZE;
}

function isTerminalTransferError(err) {
  return err.terminal || Object.hasOwn(CONFLICT_MESSAGES, err.code) || [403, 413, 415, 422, 507].includes(err.status);
}

export function preflightUpload(file) {
  const policy = config.uploadPolicy;
  if (!policy?.allowedExtensions.length) return { allowed: true };

  const filename = file.name.toLowerCase();
  const allowed = policy.allowedExtensions.some(extension => filename.endsWith(extension));
  if (allowed || (!filename.includes('.') && policy.allowExtensionlessFiles)) {
    return { allowed: true };
  }

  return { allowed: false, statusText: `Not uploaded · ${config.uploadHint}` };
}

export function uploadStatusText(err) {
  if (err?.code === 'file_type_not_allowed') {
    const allowed = err.details?.allowed_extensions;
    if (allowed?.length) {
      const names = allowed.slice(0, 8).map(ext => ext.slice(1).toUpperCase());
      const remaining = allowed.length - names.length;
      return `Not uploaded · Allowed file types: ${names.join(', ')}${remaining > 0 ? ` and ${remaining} more` : ''}`;
    }
    return `Not uploaded · ${err.message}`;
  }
  return err?.message || 'Upload failed';
}

// Upload requests can be rejected by FileMonk or by an edge security layer.
// Keep API/plain-text reasons when they are short and human-readable, but
// never put an HTML block page or an unbounded response body in the UI.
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
  if (status === 507) {
    return 'Storage quota exceeded.';
  }
  if (status >= 500) {
    return 'The upload service hit a problem. Try again in a moment.';
  }
  if (status >= 400) {
    return 'The server refused this upload.';
  }
  return fallback;
}

export function uploadError(body, status, fallback = 'Upload failed', contentType = '') {
  return requestError(body, status, fallbackMessage(status, fallback), contentType);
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
        const error = uploadError(xhr.responseText, xhr.status, 'Upload failed', xhr.getResponseHeader('Content-Type') || '');
        error.terminal = xhr.getResponseHeader('Upload-Failed') === 'true';
        error.sessionExpired = xhr.status === 401 && xhr.getResponseHeader('X-FileMonk-Session') === 'expired';
        reject(error);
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
  const resp = await request(url, {
    method: 'HEAD',
    headers: { 'Tus-Resumable': TUS_VERSION },
    signal: boundedSignal(REQUEST_TIMEOUT_MS, signal),
    redirect: 'error',
  }, {
    parseError: uploadError,
    fallback: 'Could not resume the upload',
    errorFromResponse(response) {
      const conflict = response.headers.get('Upload-Conflict');
      if (Object.hasOwn(CONFLICT_MESSAGES, conflict)) {
        return Object.assign(new Error(CONFLICT_MESSAGES[conflict]), { code: conflict });
      }
      if (response.headers.get('Upload-Failed') === 'true') {
        return Object.assign(uploadError('', response.status), { terminal: true });
      }
      return null;
    },
  });
  reportUploadName(resp.headers.get('Upload-Filename'), onName);
  const header = resp.headers.get('Upload-Offset');
  const offset = header === null ? NaN : Number(header);
  if (!Number.isSafeInteger(offset) || offset < 0 || offset > fileSize
    || resp.headers.get('Upload-Length') !== String(fileSize)) {
    throw new Error('The server returned an invalid upload offset');
  }
  return { offset, published: resp.headers.get('X-File-Id') !== null };
}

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
  await request(url, {
    method: 'DELETE',
    headers: { 'Tus-Resumable': TUS_VERSION },
    keepalive: true,
    redirect: 'error',
    signal: boundedSignal(REQUEST_TIMEOUT_MS),
  }, { parseError: uploadError, fallback: 'Could not cancel the upload', acceptStatus: [404, 410] });
}

// Upload one file. onProgress receives 0-100.
export async function uploadFile(options) {
  const { scope, file, signal } = options;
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
    return transferFile({ ...options, key, fingerprint: fingerprintFile(file, signal) });
  });
}

async function createUpload(endpoint, file, metadata, signal, onName) {
  let createResp;
  try {
    createResp = await request(endpoint, {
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
    }, { parseError: uploadError, fallback: 'Could not start the upload' });
  } catch (err) {
    if (signal?.aborted) {
      const cancelled = new Error('Upload cancelled');
      cancelled.code = 'upload_cancelled';
      throw cancelled;
    }
    throw err;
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
    // A new session starts at 0. An empty one has no bytes to send, so only
    // HEAD can tell whether the server has already published it.
    let { offset, published } = resume || !file.size
      ? await getOffset(location, file.size, signal, setName)
      : { offset: 0, published: false };
    onProgress(file.size ? Math.floor(offset / file.size * 100) : 100);
    let recoveries = 0;
    while (offset < file.size) {
      const end = Math.min(offset + size, file.size);
      try {
        // eslint-disable-next-line no-await-in-loop -- chunks are strictly ordered.
        ({ offset, published } = await retryAfterSessionExpiry(signal, () =>
          sendChunk(location, offset, file.slice(offset, end), (sent) => {
            onProgress(Math.round((sent / file.size) * 100));
          }, signal, setName),
        ));
        recoveries = 0;
      } catch (err) {
        if (signal?.aborted || err.code === 'upload_cancelled' || isTerminalTransferError(err) || recoveries >= 2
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
    const gone = [404, 410].includes(err.status);
    if (gone || isTerminalTransferError(err)) {
      finished = true;
      if (!gone) await terminateUpload(location).catch(() => {});
      forgetUpload(record);
      onSession(null, true);
      if (err.code === 'upload_skipped') return { outcome: 'skipped', name: file.name };
      if (gone) {
        err.code = 'upload_session_gone';
        err.message = 'This upload expired or is unavailable. Start a new upload.';
      }
    }
    throw err;
  }
}
