import { afterAll, beforeAll, beforeEach, describe, expect, test } from 'bun:test';

const MiB = 1024 ** 2;
const GiB = 1024 ** 3;

const views = {};
const savedGlobals = Object.getOwnPropertyDescriptors(globalThis);
let sent;

const browser = {
  window: {
    Alpine: { store: () => ({ loading: {} }), data: (name, factory) => { views[name] = factory; } },
    location: { reload() {} },
    ot: { toast() {} },
  },
  document: { addEventListener: (event, listener) => { if (event === 'alpine:init') listener(); } },
  sessionStorage: { getItem: () => null, setItem() {} },
  async fetch(_, { body }) {
    sent = JSON.parse(body);
    return Response.json({ data: sent });
  },
};

const open = (view) => Object.assign(view, {
  $refs: { limitsDialog: { showModal() {} }, dialog: { showModal() {}, close() {} } },
});

beforeAll(async () => {
  for (const [key, value] of Object.entries(browser)) {
    Object.defineProperty(globalThis, key, { configurable: true, writable: true, value });
  }
  await import('./views/admin-group.js');
  await import('./views/admin-projects.js');
  await import('./views/settings.js');
});

afterAll(() => {
  for (const key of Object.keys(browser)) {
    if (savedGlobals[key]) Object.defineProperty(globalThis, key, savedGlobals[key]);
    else delete globalThis[key];
  }
});

beforeEach(() => { sent = undefined; });

test('a stored size converts back to the same bytes', async () => {
  const { bytesFromUnit, storageQuotaInput } = await import('./utils.js');
  for (const bytes of [1, 1023, 1500 * MiB, 0.5 * GiB, 10 * GiB + 1, 5 * MiB + 1]) {
    for (const preferred of [undefined, 'MiB', 'GiB', 'TiB']) {
      const { value, unit } = storageQuotaInput(bytes, preferred);
      expect(bytesFromUnit(value, unit)).toBe(bytes);
    }
  }
});

describe('team limits', () => {
  const dialog = (group) => {
    const view = open(views.adminGroupView({ group: { id: 'team', ...group }, members: [], projects: [] }));
    view.openLimits();
    return view;
  };

  test('saves limits nobody edited as they were stored', async () => {
    const limits = { storage_quota_bytes: 1500 * MiB, max_file_size_bytes: 5 * MiB };
    await dialog(limits).saveLimits();
    expect(sent).toEqual({ ...limits, default_ttl_days: null });
  });

  test('keeps unset limits unset', async () => {
    await dialog({}).saveLimits();
    expect(sent).toEqual({ storage_quota_bytes: null, max_file_size_bytes: null, default_ttl_days: null });
  });

  test('shows GiB, and a smaller unit for a size GiB would round', () => {
    const { limits } = dialog({ storage_quota_bytes: 2048 * GiB, max_file_size_bytes: 5 * MiB });
    expect(limits.quota).toEqual({ value: 2048, unit: 'GiB' });
    expect(limits.maxFile).toEqual({ value: 5, unit: 'MiB' });
  });
});

describe('project storage settings', () => {
  const dialog = (quota) => {
    const view = open(views.adminProjectsView({ teams: [] }));
    view.openEdit({ slug: 'project', quota, lifetime: null, team: null });
    return view;
  };

  test('saves a quota nobody edited as it was stored', async () => {
    for (const quota of [1500 * MiB, 1.5 * GiB, 20]) {
      const view = dialog(quota);
      view.lifetime = '7';
      await view.submit();
      expect(sent).toEqual({ storage_quota_bytes: quota, default_ttl_days: 7 });
    }
  });

  test('keeps the largest unit that shows the quota exactly', () => {
    const shown = (quota) => {
      const { quotaValue, quotaUnit } = dialog(quota);
      return `${quotaValue} ${quotaUnit}`;
    };
    expect(shown(1.5 * GiB)).toBe('1.5 GiB');
    expect(shown(1500 * MiB)).toBe('1500 MiB');
  });
});

describe('files settings', () => {
  const form = (settings) => open(views.settingsFilesForm({ settings, fields: ['trash_retention_days'] }));

  test('saves sizes nobody edited as they were stored', async () => {
    const sizes = {
      max_file_size_bytes: 100 * MiB,
      chunk_size_bytes: 5 * MiB + 1,
      default_project_quota_bytes: 1500 * MiB,
      user_quota_bytes: 0,
      personal_quota_bytes: 20,
    };
    const view = form({ ...sizes, trash_retention_days: 30 });
    view.form.trash_retention_days = 60;
    await view.save();
    expect(sent).toEqual({ ...sizes, trash_retention_days: 60, allowed_file_extensions: [] });
  });
});
