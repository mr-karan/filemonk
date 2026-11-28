import { API_PREFIX } from './main.js';

export function entrySelection(basePath) {
  return {
    canActOnSelection(table, ids, action) {
      const selected = new Set(ids);
      return [...table.querySelectorAll('input[name="id"]')].every(box => !selected.has(box.value) || box.dataset[action] === 'true');
    },

    selectionZIPURL(table, ids) {
      const selected = new Set(ids);
      const query = new URLSearchParams();
      for (const box of table.querySelectorAll('input[name="id"]')) {
        if (selected.has(box.value)) query.append('item', `${box.dataset.kind}:${box.value}`);
      }
      return `${API_PREFIX}${basePath}/download-zip?${query}`;
    },
  };
}
