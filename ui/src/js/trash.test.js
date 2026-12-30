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
    const { pathname, searchParams } = new URL(url, 'http://localhost');
    const [, id, action] = pathname.match(/^\/api\/v1\/projects\/project\/trash(?:\/([^/]+))?(?:\/(restore))?$/);
    requests.push(action ? `${action} ${id}` : `${method} ${id ?? 'list'}`);
    return server(method, id, action, searchParams);
  },
};

const json = (status, body) => new Response(JSON.stringify(body), {
  status, headers: { 'Content-Type': 'application/json' },
});

// The API returns up to 10,000 entries in one answer. A smaller number keeps the
// tests quick.
const maxWhole = 2000;

// Like the API, purging a folder removes everything beneath it, and an id that
// is no longer in the trash is a 404.
function trash(entries, refused = {}) {
  const left = new Map(entries.map(entry => [entry.id, entry]));
  server = (method, id, action, query) => {
    if (method === 'GET') {
      const listed = [...left.values()].sort((a, b) => b.deleted_at.localeCompare(a.deleted_at));
      const limit = Number(query.get('limit'));
      const offset = Number(query.get('offset'));
      if (limit) return json(200, { data: listed.slice(offset, offset + limit), page: { total: listed.length, limit, offset } });
      return listed.length > maxWhole ? json(400, { message: 'read it in pages' }) : json(200, { data: listed });
    }
    if (refused[id]) return json(refused[id].status, { message: refused[id].error });
    const entry = left.get(id);
    if (!entry) return json(404, { message: 'trash entry not found' });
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

const second = n => new Date(Date.UTC(2026, 0, 1, 0, 0, n)).toISOString();
const loose = (n, from = 0) => Array.from({ length: n }, (_, i) => ({
  id: `file-${from + i}`, original_path: `/file-${from + i}.txt`, deleted_at: second(from + i),
}));

test('emptying the trash goes past the listed entries but not past the newest confirmed one', async () => {
  const left = trash(loose(1203));
  await view([]).emptyTrash(second(1200));
  expect([...left.keys()]).toEqual(['file-1201', 'file-1202']);
  expect(notice()).toEqual({ message: '1201 items deleted for good', variant: 'success' });
});

test('emptying a trash that is too large for one answer deletes everything', async () => {
  const left = trash(loose(2500));
  await view([]).emptyTrash(second(2499));
  expect(left.size).toBe(0);
  expect(notice()).toEqual({ message: '2500 items deleted for good', variant: 'success' });
});

test('emptying the trash tries an entry that cannot be deleted once', async () => {
  const left = trash(loose(501), { 'file-500': { status: 403, error: 'access denied' } });
  await view([]).emptyTrash(second(500));
  expect([...left.keys()]).toEqual(['file-500']);
  expect(requests.filter(request => request === 'DELETE file-500')).toHaveLength(1);
  expect(notice()).toEqual({ message: '500 of 501 items deleted for good. Not allowed: access denied', variant: 'warning' });
});

test('declining to empty the trash deletes nothing', async () => {
  const left = trash(loose(3));
  browser.window.confirm = () => false;
  try {
    await view([]).emptyTrash(second(2));
  } finally {
    browser.window.confirm = () => true;
  }
  expect(left.size).toBe(3);
  expect(requests).toEqual([]);
});
