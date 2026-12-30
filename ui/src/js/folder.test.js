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
      return Response.json({ data: { files, folders: [] }, page: { total: files.length } });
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
    if (!limit) return Response.json({ message: 'read it in pages' }, { status: 400 });
    const files = names.slice(offset, offset + limit).map(name => ({ id: name, name }));
    return Response.json({ data: { files, folders: [] }, page: { total: names.length } });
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

test('a folder uploads beside too many folders for one answer', async () => {
  const names = Array.from({ length: 2500 }, (_, i) => `set-${i}`);
  const requests = [];
  server = async (url, { method }) => {
    const { pathname, searchParams } = new URL(url, 'http://localhost');
    requests.push(`${method} ${pathname}`);
    if (pathname.endsWith('/tree')) {
      return searchParams.get('parent_id') === 'root'
        ? Response.json({ message: 'too many folders' }, { status: 400 })
        : Response.json({ data: [] });
    }
    const offset = Number(searchParams.get('offset'));
    const inRoot = pathname.endsWith('/root') ? names : [];
    const folders = inRoot.slice(offset, offset + Number(searchParams.get('limit'))).map(name => ({ id: name, name }));
    return Response.json({ data: { files: [], folders }, page: { total: inRoot.length } });
  };
  const view = views.projectFolderView({ basePath: '/projects/p', folderIDs: [], folderID: 'root', canUpload: true, canCreateFolders: true });
  const sent = [];
  view.sendUpload = async up => {
    sent.push(up.folderID);
    return { state: 'done', statusText: 'Uploaded' };
  };
  await view.prepareFolders(batch => { batch.files = [{ file: new File(['x'], 'new.pdf'), parents: ['set-2400'] }]; });

  expect(sent).toEqual(['set-2400']);
  expect(await reloaded.promise).toBe('Uploaded 1 file');
  expect(requests.filter(request => request.startsWith('POST'))).toEqual([]);
});

// Like the server, which picks the number when it publishes a copy.
function publishInto(names) {
  return async up => {
    let name = up.fileName;
    if (names.has(name)) {
      if (up.conflictPolicy !== 'keep_both') throw Object.assign(new Error('upload filename already exists'), { status: 409 });
      for (let i = 1; names.has(name); i++) name = up.fileName.replace('.txt', ` (${i}).txt`);
    }
    names.add(name);
    return { state: 'done', statusText: `Uploaded as ${name}`, renamed: name !== up.fileName };
  };
}

test('a numbered copy leaves the names of the other files alone', async () => {
  const names = new Set(['report.txt']);
  server = async () => Response.json({ data: { files: [{ id: 'file', name: 'report.txt' }], folders: [] }, page: { total: 1 } });
  const view = views.projectFolderView({ basePath: '/projects/p', folderIDs: [], folderID: 'root', canUpload: true });
  view.askConflict = async () => 'keep_both';
  view.sendUpload = publishInto(names);
  await view.enqueue(['report.txt', 'report (1).txt'].map(name => new File(['x'], name)));
  while (view.isUploading) await Bun.sleep(1);

  expect(view.uploads.map(up => up.statusText)).toEqual(['Uploaded as report (2).txt', 'Uploaded as report (1).txt']);
});

test('a file added later leaves the name of a numbered copy alone', async () => {
  const names = new Set(['report.txt']);
  server = async () => Response.json({ data: { files: [{ id: 'file', name: 'report.txt' }], folders: [] }, page: { total: 1 } });
  const view = views.projectFolderView({ basePath: '/projects/p', folderIDs: [], folderID: 'root', canUpload: true });
  view.askConflict = async () => 'keep_both';
  const first = Promise.withResolvers();
  const publish = publishInto(names);
  view.sendUpload = async up => {
    if (up.fileName === 'report.txt') {
      up.destinationName = 'report (1).txt';
      await first.promise;
    }
    return publish(up);
  };
  await view.enqueue([new File(['x'], 'report.txt')]);
  await view.enqueue([new File(['y'], 'report (1).txt')]);
  first.resolve();
  while (view.isUploading) await Bun.sleep(1);

  expect(view.uploads.map(up => up.statusText)).toEqual(['Uploaded as report (1).txt', 'Uploaded as report (1) (1).txt']);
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
