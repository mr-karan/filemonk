import { api } from './main.js';
import * as u from './utils.js';

export function moveEntries(basePath, folderSet) {
  return {
    moving: false,
    moveIDs: [],
    moveTrail: [],
    moveFolders: [],

    async openMove(ids) {
      this.moveIDs = [...ids];
      this.moveTrail = [];
      this.moveFolders = [];
      this.$refs.moveDialog.showModal();
      try {
        const root = await api('moveFolders', `${basePath}/folders`);
        await this.browseMove([{ id: root.id, name: 'Project root' }]);
      } catch {
        this.$refs.moveDialog.close();
      }
    },

    async browseMove(trail) {
      const id = trail.at(-1).id;
      try {
        const folders = await api('moveFolders', `${basePath}/folders/tree?parent_id=${id}`);
        this.moveFolders = (folders || []).filter(folder => !this.moveIDs.includes(folder.id))
          .sort((a, b) => a.name.localeCompare(b.name));
        this.moveTrail = trail;
      } catch {
        // Keep the current destination available if another folder cannot be opened.
      }
    },

    async submitMove() {
      const target = this.moveTrail.at(-1);
      if (!target || this.moving) return;
      this.moving = true;
      let moved = 0;
      let firstError;
      for (const id of this.moveIDs) {
        const folder = folderSet.has(id);
        try {
          await api('move', `${basePath}/${folder ? 'folders' : 'files'}/${id}/move`, 'PATCH',
            folder ? { parent_id: target.id } : { folder_id: target.id }, { silent: true });
          moved++;
        } catch (err) {
          firstError ??= err;
        }
      }
      this.moving = false;
      if (moved === this.moveIDs.length) {
        u.reload(`Moved ${moved === 1 ? '1 item' : `${moved} items`}`);
      } else if (moved) {
        u.reload(`Moved ${moved} of ${this.moveIDs.length}. ${u.describeError(firstError).message}`, 'warning');
      } else {
        u.toastError(firstError);
      }
    },
  };
}
