import { api } from '../main.js';
import { register as registerTable } from '../table.js';
import * as u from '../utils.js';

function component({ slug }) {
  return {
    slug,
    // Keyed by entry id: two rows can be acted on at once, and only the one
    // being worked should show a spinner.
    rowBusy: {},
    bulkBusy: false,

    async restore(id, name) {
      this.rowBusy[id] = true;
      try {
        const out = await api('trash', `/projects/${this.slug}/trash/${id}/restore`, 'POST');

        // The API renames on a collision with something live, so tell the user
        // what came back rather than what they clicked.
        const restored = out?.name || name;
        u.reload(restored === name
          ? `“${name}” restored`
          : `“${name}” restored as “${restored}”`);
      } catch {
        // api() has already toasted; the row just stops spinning.
        this.rowBusy[id] = false;
      }
    },

    async purge(id, name, isFolder) {
      const warning = isFolder
        ? `Delete the folder “${name}” and everything inside it for good? This cannot be undone.`
        : `Delete “${name}” for good? This cannot be undone.`;

      if (!(await u.confirm(warning, 'Delete for good'))) {
        return;
      }

      this.rowBusy[id] = true;
      try {
        await api('trash', `/projects/${this.slug}/trash/${id}`, 'DELETE');
        u.reload(`“${name}” deleted for good`);
      } catch {
        this.rowBusy[id] = false;
      }
    },

    async restoreSelected(ids = []) {
      if (ids.length === 0 || this.bulkBusy) {
        return;
      }

      this.bulkBusy = true;
      let restored = 0;
      for (const id of ids) {
        try {
          // Restore serially because each request checks quota and may rename on collision.
          // eslint-disable-next-line no-await-in-loop
          await api('trash', `/projects/${this.slug}/trash/${id}/restore`, 'POST');
          restored += 1;
        } catch {
          // api() has already explained the individual failure.
        }
      }
      this.bulkBusy = false;

      if (restored > 0) {
        u.reload(`${restored} ${restored === 1 ? 'item' : 'items'} restored`);
      }
    },

    async purgeSelected(ids = []) {
      if (ids.length === 0 || this.bulkBusy) {
        return;
      }

      if (!(await u.confirm(
        `Delete ${ids.length} selected ${ids.length === 1 ? 'item' : 'items'} for good? This cannot be undone.`,
        'Empty selected',
      ))) {
        return;
      }

      this.bulkBusy = true;
      let purged = 0;
      for (const id of ids) {
        try {
          // eslint-disable-next-line no-await-in-loop
          await api('trash', `/projects/${this.slug}/trash/${id}`, 'DELETE');
          purged += 1;
        } catch {
          // api() has already explained the individual failure.
        }
      }
      this.bulkBusy = false;

      if (purged > 0) {
        u.reload(`${purged} ${purged === 1 ? 'item' : 'items'} deleted for good`);
      }
    },
  };
}

document.addEventListener('alpine:init', () => {
  registerTable(window.Alpine);
  window.Alpine.data('trashView', component);
}, { once: true });
