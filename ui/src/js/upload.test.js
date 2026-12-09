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
