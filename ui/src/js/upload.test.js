import { expect, test } from 'bun:test';

test('terminates a failed publication and clears its recovery record', async () => {
  const origin = 'https://files.example.test';
  const endpoint = '/api/v1/projects/project/upload/';
  const location = endpoint + '01911111-1111-4111-8111-111111111111';
  const requests = [];
  const sessions = [];
  const savedGlobals = Object.getOwnPropertyDescriptors(globalThis);
  const browser = {
    window: { location: { origin } },
    document: { addEventListener() {} },
    sessionStorage: { getItem() { return null; } },
    navigator: { locks: { request: (_, __, callback) => callback({}) } },
    async fetch(url, options) {
      requests.push([url, options.method]);
      switch (options.method) {
        case 'POST':
          return new Response(null, { status: 201, headers: { Location: location } });
        case 'HEAD':
          return new Response(null, { status: 409, headers: { 'Upload-Failed': 'true' } });
        case 'DELETE':
          return new Response(null, { status: 204 });
        default:
          throw new Error(`Unexpected request: ${options.method}`);
      }
    },
  };
  for (const [key, value] of Object.entries(browser)) {
    Object.defineProperty(globalThis, key, { configurable: true, writable: true, value });
  }
  try {
    const { uploadFile } = await import('./upload.js');
    await expect(uploadFile({
      endpoint,
      scope: { userID: 'uploader', slug: 'project', folderID: 'root' },
      file: new File([], 'failed.txt'),
      onSession: record => sessions.push(record),
    })).rejects.toMatchObject({ status: 409 });
    expect(requests).toEqual([[endpoint, 'POST'], [location, 'HEAD'], [location, 'DELETE']]);
    expect(sessions[0]).toMatchObject({ location });
    expect(sessions.at(-1)).toBeNull();
  } finally {
    for (const key of Object.keys(browser)) {
      if (savedGlobals[key]) Object.defineProperty(globalThis, key, savedGlobals[key]);
      else delete globalThis[key];
    }
  }
});

test('asks for the offset only when resuming an upload', async () => {
  const endpoint = '/api/v1/projects/project/upload/';
  const location = endpoint + '01911111-1111-4111-8111-111111111111';
  const file = new File(['0123456789'], 'notes.txt');
  let requests = [];
  let stored = 0;
  const savedGlobals = Object.getOwnPropertyDescriptors(globalThis);
  const browser = {
    window: { location: { origin: 'https://files.example.test' } },
    document: { addEventListener() {} },
    sessionStorage: { getItem() { return null; } },
    navigator: { locks: { request: (_, __, callback) => callback({}) } },
    async fetch(_, { method }) {
      requests.push(method);
      return method === 'POST'
        ? new Response(null, { status: 201, headers: { Location: location } })
        : new Response(null, { headers: { 'Upload-Offset': String(stored), 'Upload-Length': String(file.size) } });
    },
    XMLHttpRequest: class {
      status = 204;
      upload = { addEventListener() {} };
      headers = {};
      listeners = {};
      open(method) { this.method = method; }
      setRequestHeader(name, value) { this.headers[name] = value; }
      getResponseHeader(name) { return { 'Upload-Offset': String(file.size), 'X-File-Id': 'file' }[name] ?? null; }
      addEventListener(name, listener) { this.listeners[name] = listener; }
      send() {
        requests.push(`${this.method} at ${this.headers['Upload-Offset']}`);
        this.listeners.load();
      }
    },
  };
  for (const [key, value] of Object.entries(browser)) {
    Object.defineProperty(globalThis, key, { configurable: true, writable: true, value });
  }
  try {
    const { uploadFile } = await import('./upload.js');
    const { fingerprintFile } = await import('./upload-recovery.js');
    const options = { endpoint, scope: { userID: 'uploader', slug: 'project', folderID: 'root' }, file };
    await uploadFile(options);
    expect(requests).toEqual(['POST', 'PATCH at 0']);

    requests = [];
    stored = 4;
    const resume = { key: 'saved', location, name: file.name, size: file.size, fingerprint: await fingerprintFile(file) };
    await uploadFile({ ...options, resume });
    expect(requests).toEqual(['HEAD', 'PATCH at 4']);
  } finally {
    for (const key of Object.keys(browser)) {
      if (savedGlobals[key]) Object.defineProperty(globalThis, key, savedGlobals[key]);
      else delete globalThis[key];
    }
  }
});

test('recovers when a chunk fails without a Content-Type', async () => {
  const endpoint = '/api/v1/projects/project/upload/';
  const location = endpoint + '01911111-1111-4111-8111-111111111111';
  const file = new File(['0123456789'], 'notes.txt');
  const requests = [];
  const savedGlobals = Object.getOwnPropertyDescriptors(globalThis);
  const browser = {
    window: { location: { origin: 'https://files.example.test' } },
    document: { addEventListener() {} },
    sessionStorage: { getItem() { return null; } },
    navigator: { locks: { request: (_, __, callback) => callback({}) } },
    async fetch(_, { method }) {
      requests.push(method);
      return method === 'POST'
        ? new Response(null, { status: 201, headers: { Location: location } })
        : new Response(null, { headers: { 'Upload-Offset': '0', 'Upload-Length': String(file.size) } });
    },
    XMLHttpRequest: class {
      upload = { addEventListener() {} };
      responseText = '';
      listeners = {};
      open(method) { this.method = method; }
      setRequestHeader() {}
      getResponseHeader(name) {
        return this.status === 204 ? { 'Upload-Offset': String(file.size), 'X-File-Id': 'file' }[name] ?? null : null;
      }
      addEventListener(name, listener) { this.listeners[name] = listener; }
      send() {
        this.status = requests.includes(this.method) ? 204 : 502;
        requests.push(this.method);
        // A browser reports an exception from a listener and carries on.
        try { this.listeners.load(); } catch {}
      }
    },
  };
  for (const [key, value] of Object.entries(browser)) {
    Object.defineProperty(globalThis, key, { configurable: true, writable: true, value });
  }
  try {
    const { uploadFile } = await import('./upload.js');
    const upload = uploadFile({ endpoint, scope: { userID: 'uploader', slug: 'project', folderID: 'root' }, file });
    const result = await Promise.race([upload, Bun.sleep(1000).then(() => 'still waiting')]);
    expect(result).toEqual({ outcome: 'uploaded', name: file.name });
    expect(requests).toEqual(['POST', 'PATCH', 'HEAD', 'PATCH']);
  } finally {
    for (const key of Object.keys(browser)) {
      if (savedGlobals[key]) Object.defineProperty(globalThis, key, savedGlobals[key]);
      else delete globalThis[key];
    }
  }
});
