import { afterAll, beforeAll, beforeEach, expect, test } from 'bun:test';

const savedGlobals = Object.getOwnPropertyDescriptors(globalThis);
const views = {};
let server;
let reloaded;
const browser = {
  window: {
    Alpine: { store: () => ({ loading: {} }), data: (name, view) => { views[name] = view; } },
    confirm: () => true,
    ot: { toast() {} },
  },
  document: {
    addEventListener: (type, listener) => type === 'alpine:init' && listener(),
    getElementById() { return null; },
  },
  sessionStorage: { getItem() { return null; }, setItem(_, toast) { reloaded.toast = JSON.parse(toast).message; } },
  fetch: (url, options) => server(url, options),
};

beforeAll(async () => {
  for (const [key, value] of Object.entries(browser)) {
    Object.defineProperty(globalThis, key, { configurable: true, writable: true, value });
  }
  // The view registers itself when it is first imported, and test files can
  // share modules. The query gives this file its own copy.
  await import('./views/folder.js?folder-test');
});

beforeEach(() => {
  reloaded = Promise.withResolvers();
  browser.window.location = { reload: () => reloaded.resolve(reloaded.toast) };
});

afterAll(() => {
  for (const key of Object.keys(browser)) {
    if (savedGlobals[key]) Object.defineProperty(globalThis, key, savedGlobals[key]);
    else delete globalThis[key];
  }
});

for (const [name, files, prompts] of [
  ['new', [], []],
  ['replaced', [{ id: 'file', name: 'report.txt', revision_id: 'before' }], [['report.txt']]],
]) {
  test(`a file keeps both when its ${name} namesake finishes during the check`, async () => {
    const first = Promise.withResolvers();
    const view = views.projectFolderView({ folderIDs: [], folderID: 'root', canUpload: true });
    const asked = [];
    const sent = [];
    view.askConflict = async names => {
      asked.push(names);
      return 'replace';
    };
    view.sendUpload = async up => {
      sent.push(up);
      if (sent.length === 1) await first.promise;
      return { state: 'done', statusText: 'Uploaded' };
    };
    // The server reads the folder just before it publishes the first upload,
    // whose own reply overtakes the listing.
    server = async () => {
      if (sent.length) {
        first.resolve();
        while (sent[0].state === 'uploading') await Bun.sleep(1);
      }
      return Response.json({ data: { files, folders: [] } });
    };

    await view.enqueue([new File(['one'], 'report.txt')]);
    expect(sent.map(up => up.state)).toEqual(['uploading']);
    view.enqueue([new File(['two'], 'report.txt')]);

    expect(await reloaded.promise).toBe('Uploaded 2 files');
    expect(sent[1].conflictPolicy).toBe('keep_both');
    expect(asked).toEqual(prompts);
  });
}

test('a name on a later page of the folder is still taken', async () => {
  const names = Array.from({ length: 2500 }, (_, i) => `scan-${i}.pdf`);
  server = async url => {
    const query = new URL(url, 'http://localhost').searchParams;
    const limit = Number(query.get('limit'));
    const offset = Number(query.get('offset'));
    if (!limit) return Response.json({ error: 'read it in pages' }, { status: 400 });
    const files = names.slice(offset, offset + limit).map(name => ({ id: name, name }));
    return Response.json({ data: { files, folders: [], total: names.length } });
  };
  const view = views.projectFolderView({ basePath: '/projects/p', folderIDs: [], folderID: 'root', canUpload: true });
  let asked;
  view.askConflict = async taken => {
    asked = taken;
    return '';
  };
  await view.enqueue(['scan-0.pdf', 'scan-2499.pdf', 'new.pdf'].map(name => new File(['x'], name)));

  expect(asked).toEqual(['scan-0.pdf', 'scan-2499.pdf']);
});

test('deleting a selection sends one request at a time', async () => {
  const requests = [];
  let active = 0;
  let busiest = 0;
  server = async (url, { method }) => {
    requests.push(`${method} ${url}`);
    active += 1;
    busiest = Math.max(busiest, active);
    await Bun.sleep(1);
    active -= 1;
    return new Response(null, { status: url.endsWith('/b') ? 500 : 204 });
  };
  const view = views.projectFolderView({ basePath: '/projects/p', folderIDs: ['c'], folderID: 'root' });
  await view.removeMany(['a', 'b', 'c']);

  expect(await reloaded.promise).toBe('Deleted 2 of 3; 1 failed');
  expect(requests).toEqual([
    'DELETE /api/v1/projects/p/files/a', 'DELETE /api/v1/projects/p/files/b', 'DELETE /api/v1/projects/p/folders/c',
  ]);
  expect(busiest).toBe(1);
});
