const PREFIX = 'fm.upload.';
const MAX_AGE = 7 * 24 * 60 * 60 * 1000;

export function uploadEndpoint(slug) {
  return `/api/v1/projects/${encodeURIComponent(slug)}/upload/`;
}

export function uploadLocation(location, endpoint) {
  const base = new URL(endpoint, window.location.origin);
  base.pathname = base.pathname.replace(/\/$/, '') + '/';
  const url = new URL(location, base);
  if (url.origin !== window.location.origin || url.username || url.password || url.search || url.hash
    || !url.pathname.startsWith(base.pathname)
    || !/^[0-9a-f-]{36}$/.test(url.pathname.slice(base.pathname.length))) {
    throw new Error('The server returned an invalid upload location');
  }
  return url.pathname;
}

export function recoveryKey(scope) {
  return `${PREFIX}${scope.userID}.${scope.slug}.${scope.folderID}.`;
}

export function savedUploads(scope) {
  const prefix = recoveryKey(scope);
  const uploads = [];
  try {
    for (const key of Object.keys(localStorage)) {
      if (!key.startsWith(prefix)) continue;
      try {
        const value = JSON.parse(localStorage.getItem(key));
        if (typeof value?.name !== 'string' || !Number.isSafeInteger(value.size) || value.size < 0
          || !Number.isSafeInteger(value.lastModified) || !/^[a-f0-9]{64}$/.test(value.fingerprint)
          || !Number.isFinite(value.savedAt) || Date.now() - value.savedAt > MAX_AGE
          || typeof value.location !== 'string' || value.key !== key) {
          localStorage.removeItem(key);
          continue;
        }
        value.location = uploadLocation(value.location, uploadEndpoint(scope.slug));
        uploads.push(value);
      } catch {
        localStorage.removeItem(key);
      }
    }
  } catch {
    // Browsers may disable persistent storage. Fresh uploads still work.
  }
  return uploads;
}

export function saveUpload(record) {
  try {
    localStorage.setItem(record.key, JSON.stringify(record));
    return true;
  } catch {
    return false;
  }
}

export function forgetUpload(record) {
  try {
    if (record) localStorage.removeItem(record.key);
  } catch {
    // Completion must not become an upload error if storage was disabled.
  }
}

export function clearUploadRecovery() {
  try {
    for (const key of Object.keys(localStorage)) {
      if (key.startsWith(PREFIX)) localStorage.removeItem(key);
    }
  } catch {
    // Logout must still work when browser storage is unavailable.
  }
}

// Hash every byte with bounded buffers. The fingerprint is SHA-256 over the
// ordered SHA-256 block digests, not the file's server-side checksum.
export async function fingerprintFile(file, signal) {
  if (!crypto.subtle) throw new Error('Upload recovery requires HTTPS or localhost.');
  const blockSize = 1024 * 1024;
  const digests = new Uint8Array(Math.ceil(file.size / blockSize) * 32);
  for (let offset = 0; offset < file.size; offset += blockSize) {
    signal?.throwIfAborted();
    const bytes = await file.slice(offset, offset + blockSize).arrayBuffer();
    const digest = await crypto.subtle.digest('SHA-256', bytes);
    digests.set(new Uint8Array(digest), offset / blockSize * 32);
  }
  signal?.throwIfAborted();
  const fingerprint = new Uint8Array(await crypto.subtle.digest('SHA-256', digests));
  return Array.from(fingerprint, byte => byte.toString(16).padStart(2, '0')).join('');
}
