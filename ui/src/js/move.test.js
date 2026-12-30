import { afterAll, beforeAll, beforeEach, expect, test } from 'bun:test';

const savedGlobals = Object.getOwnPropertyDescriptors(globalThis);
let requests;
let server;
const browser = {
  window: {
    location: { origin: 'https://files.example.test' },
    Alpine: { store: () => ({ loading: {} }) },
    ot: { toast() {} },
  },
  document: { addEventListener() {}, getElementById() { return null; } },
  sessionStorage: { getItem() { return null; } },
  navigator: { locks: { request: (_, __, callback) => callback({}) } },
  async fetch(url) {
    requests.push(url);
    return server(new URL(url, 'https://files.example.test'));
  },
};

beforeAll(() => {
  for (const [key, value] of Object.entries(browser)) {
    Object.defineProperty(globalThis, key, { configurable: true, writable: true, value });
  }
});

beforeEach(() => { requests = []; });

afterAll(() => {
  for (const key of Object.keys(browser)) {
    if (savedGlobals[key]) Object.defineProperty(globalThis, key, savedGlobals[key]);
    else delete globalThis[key];
  }
});

async function openMove(ids) {
  const { moveEntries } = await import('./move.js');
  const view = moveEntries('/projects/p', new Set(ids), 'root');
  view.$refs = { moveDialog: { showModal() {}, close() {} } };
  await view.openMove(ids);
  return view;
}

test('opening the dialog lists the root folders with one request', async () => {
  server = () => Response.json({ data: [{ id: 'b', name: 'Beta' }, { id: 'a', name: 'Alpha' }, { id: 'moving', name: 'Moving' }] });
  const view = await openMove(['moving']);
  expect(requests).toEqual(['/api/v1/projects/p/folders/tree?parent_id=root']);
  expect(view.moveTrail).toEqual([{ id: 'root', name: 'Project root' }]);
  expect(view.moveFolders.map(folder => folder.name)).toEqual(['Alpha', 'Beta']);
});

test('a folder with too many subfolders for one answer still opens', async () => {
  const folders = Array.from({ length: 2500 }, (_, i) => ({ id: `folder-${i}`, name: `Folder ${i}` }));
  const files = Array.from({ length: 3000 }, (_, i) => ({ id: `file-${i}`, name: `${i}.txt` }));
  server = ({ pathname, searchParams }) => {
    if (pathname.endsWith('/tree')) return Response.json({ message: 'too many folders' }, { status: 400 });
    const limit = Number(searchParams.get('limit'));
    const offset = Number(searchParams.get('offset'));
    const page = [...folders, ...files].slice(offset, offset + limit);
    return Response.json({ data: {
      folders: page.filter(entry => folders.includes(entry)), files: page.filter(entry => files.includes(entry)),
    }, page: { total: 5500 } });
  };
  const view = await openMove(['folder-7']);
  expect(view.moveTrail).toEqual([{ id: 'root', name: 'Project root' }]);
  expect(view.moveFolders).toHaveLength(2499);
  // Folders come first, so the pages after the first file are not needed.
  expect(requests).toHaveLength(4);
});
