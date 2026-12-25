import { expect, test } from 'bun:test';

test('opening the dialog lists the root folders with one request', async () => {
  const requests = [];
  const savedGlobals = Object.getOwnPropertyDescriptors(globalThis);
  const browser = {
    window: { location: { origin: 'https://files.example.test' }, Alpine: { store: () => ({ loading: {} }) } },
    document: { addEventListener() {} },
    sessionStorage: { getItem() { return null; } },
    navigator: { locks: { request: (_, __, callback) => callback({}) } },
    async fetch(url) {
      requests.push(url);
      return Response.json({ data: [{ id: 'b', name: 'Beta' }, { id: 'a', name: 'Alpha' }, { id: 'moving', name: 'Moving' }] });
    },
  };
  for (const [key, value] of Object.entries(browser)) {
    Object.defineProperty(globalThis, key, { configurable: true, writable: true, value });
  }
  try {
    const { moveEntries } = await import('./move.js');
    const view = moveEntries('/projects/p', new Set(['moving']), 'root');
    view.$refs = { moveDialog: { showModal() {}, close() { throw new Error('closed'); } } };
    await view.openMove(['moving']);
    expect(requests).toEqual(['/api/v1/projects/p/folders/tree?parent_id=root']);
    expect(view.moveTrail).toEqual([{ id: 'root', name: 'Project root' }]);
    expect(view.moveFolders.map(folder => folder.name)).toEqual(['Alpha', 'Beta']);
  } finally {
    for (const key of Object.keys(browser)) {
      if (savedGlobals[key]) Object.defineProperty(globalThis, key, savedGlobals[key]);
      else delete globalThis[key];
    }
  }
});
