import { expect, test } from 'bun:test';

test('a batch uploads three files at a time unless two could compete', async () => {
  const views = {};
  const listeners = [];
  const savedGlobals = Object.getOwnPropertyDescriptors(globalThis);
  const browser = {
    window: {
      Alpine: { store: () => ({ loading: {} }), data: (name, view) => { views[name] = view; } },
    },
    document: { addEventListener: (type, listener) => type === 'alpine:init' && listeners.push(listener) },
    sessionStorage: { getItem() { return null; } },
    fetch: async () => Response.json({ data: { files: [], folders: [{ name: 'Docs' }] }, page: { total: 1 } }),
  };
  for (const [key, value] of Object.entries(browser)) {
    Object.defineProperty(globalThis, key, { configurable: true, writable: true, value });
  }
  try {
    await import('./views/folder.js');
    for (const listener of listeners) listener();
    const view = views.projectFolderView({ folderIDs: [], folderID: 'root', canUpload: true });

    const settled = new Promise(resolve => {
      browser.window.ot = { toast: resolve };
    });
    const active = new Set();
    const started = [];
    view.sendUpload = async up => {
      started.push({ up, others: [...active].map(other => other.name) });
      active.add(up);
      await Bun.sleep(5);
      active.delete(up);
      if (up.name === 'b.txt') throw Object.assign(new Error('storage quota exceeded'), { status: 507 });
      return { state: 'done', statusText: 'Uploaded' };
    };
    // The folder Docs is there already, so the file Docs gets a number and must
    // not take the name of the file Docs (1).
    const names = ['a.txt', 'b.txt', 'c.txt', 'same.txt', 'same.txt', 'Docs', 'Docs (1)', 'large.bin', 'd.txt'];
    view.enqueue(names.map(name => new File([name === 'large.bin' ? new Uint8Array(5 * 1024 * 1024 + 1) : name], name)));

    expect(await settled).toBe('Uploaded 8, 1 failed');
    expect(view.uploads.map(up => up.state)).toEqual(names.map(name => (name === 'b.txt' ? 'error' : 'done')));
    expect(started.slice(0, 3).map(({ others }) => others)).toEqual([[], ['a.txt'], ['a.txt', 'b.txt']]);
    expect(Math.max(...started.map(({ others }) => others.length))).toBe(2);
    // The numbered copies, the second same.txt and Docs, start last.
    expect(started.map(({ up }) => view.uploads.indexOf(up))).toEqual([0, 1, 2, 3, 6, 7, 8, 4, 5]);
    const beside = index => started.find(({ up }) => up === view.uploads[index]).others;
    expect(beside(4)).not.toContain('same.txt');
    expect(beside(5)).not.toContain('Docs (1)');
    expect(beside(7)).toEqual([]);
    expect(beside(8)).toEqual([]);
  } finally {
    for (const key of Object.keys(browser)) {
      if (savedGlobals[key]) Object.defineProperty(globalThis, key, savedGlobals[key]);
      else delete globalThis[key];
    }
  }
});
