import { afterAll, beforeAll, beforeEach, expect, test } from 'bun:test';

const saved = Object.getOwnPropertyDescriptors(globalThis);
const storage = new Map();
let createView;
let requests;
let server;

const browser = {
  window: {
    location: { reload() {} },
    confirm: () => true,
    alert() {},
    Alpine: {
      store: () => ({ loading: {} }),
      data(_, component) { createView = component; },
    },
  },
  document: {
    addEventListener(event, callback) {
      if (event === 'alpine:init') browser.initialise = callback;
    },
    getElementById: () => null,
  },
  sessionStorage: {
    getItem: key => storage.get(key) ?? null,
    setItem: (key, value) => storage.set(key, value),
    removeItem: key => storage.delete(key),
  },
  fetch: async (url, { method }) => {
    const [, id, action] = url.match(/^\/api\/v1\/projects\/project\/trash(?:\/([^/]+))?(?:\/(restore))?$/);
    requests.push(action ? `${action} ${id}` : `${method} ${id ?? 'list'}`);
    return server(method, id, action);
  },
};

const json = (status, body) => new Response(JSON.stringify(body), {
  status, headers: { 'Content-Type': 'application/json' },
});

// Like the API, purging a folder removes everything beneath it, and an id that
// is no longer in the trash is a 404.
function trash(entries, refused = {}) {
  const left = new Map(entries.map(entry => [entry.id, entry]));
  server = (method, id, action) => {
    if (method === 'GET') {
      const listed = [...left.values()].sort((a, b) => b.deleted_at.localeCompare(a.deleted_at)).slice(0, 500);
      return json(200, { data: listed.length ? listed : null });
    }
    if (refused[id]) return json(refused[id].status, { error: refused[id].error });
    const entry = left.get(id);
    if (!entry) return json(404, { error: 'trash entry not found' });
    left.delete(id);
    if (action) return json(200, { data: { name: entry.original_path.split('/').at(-1) } });
    for (const [other, { original_path: path }] of left) {
      if (path.startsWith(`${entry.original_path}/`)) left.delete(other);
    }
    return new Response(null, { status: 204 });
  };
  return left;
}

function view(entries) {
  return createView({ slug: 'project', paths: Object.fromEntries(entries.map(entry => [entry.id, entry.original_path])) });
}

const notice = () => JSON.parse(storage.get('fm-toast') ?? 'null');

beforeAll(async () => {
  for (const key of ['window', 'document', 'sessionStorage', 'fetch']) {
    Object.defineProperty(globalThis, key, { configurable: true, writable: true, value: browser[key] });
  }
  await import('./views/trash.js');
  browser.initialise();
});

afterAll(() => {
  for (const key of ['window', 'document', 'sessionStorage', 'fetch']) {
    if (saved[key]) Object.defineProperty(globalThis, key, saved[key]);
    else delete globalThis[key];
  }
});

beforeEach(() => {
  requests = [];
  storage.clear();
});

test('a partly refused restore says so after the reload', async () => {
  const entries = [{ id: 'a', original_path: '/a.txt' }, { id: 'b', original_path: '/b.txt' }];
  trash(entries, { b: { status: 507, error: 'project storage quota exceeded' } });
  await view(entries).restoreSelected(['a', 'b']);
  expect(notice()).toEqual({
    message: '1 of 2 items restored. Storage full: project storage quota exceeded', variant: 'warning',
  });
});

test('a partly refused purge says so after the reload', async () => {
  const entries = [{ id: 'a', original_path: '/a.txt' }, { id: 'gone', original_path: '/gone.txt' }];
  trash(entries.slice(0, 1));
  await view(entries).purgeSelected(['a', 'gone']);
  expect(notice()).toEqual({
    message: '1 of 2 items deleted for good. Not found: trash entry not found', variant: 'warning',
  });
});

test('purging a folder with an item trashed earlier from inside it deletes both', async () => {
  const entries = [
    { id: 'folder', original_path: '/reports' },
    { id: 'nested', original_path: '/reports/2024' },
    { id: 'file', original_path: '/reports/2024/q3.txt' },
  ];
  const left = trash(entries);
  await view(entries).purgeSelected(['folder', 'nested', 'file']);
  expect(left.size).toBe(0);
  expect(notice()).toEqual({ message: '3 items deleted for good', variant: 'success' });
});

// An item goes back to the top of the project while its folder is in the trash.
test('restores a folder before the items trashed earlier from inside it', async () => {
  const entries = [
    { id: 'folder', original_path: '/reports' },
    { id: 'nested', original_path: '/reports/2024' },
  ];
  trash(entries);
  await view(entries).restoreSelected(['nested', 'folder']);
  expect(requests).toEqual(['restore folder', 'restore nested']);
});
