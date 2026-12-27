import { api } from './main.js';
import * as u from './utils.js';

export function watchMixin() {
  return {
    watchTarget: { id: null, name: '' },
    watchSubfolders: true,

    openWatch(id, name) {
      this.watchTarget = { id, name };
      this.watchSubfolders = true;
      this.$refs.watchDialog.showModal();
    },

    async submitWatch() {
      const { id, name } = this.watchTarget;
      await api('watch', `/users/me/folder-watches/${id}`, 'PUT', { include_subfolders: this.watchSubfolders });
      this.$refs.watchDialog.close();
      u.reload(`Watching “${name}”`);
    },

    async stopWatching(id, name) {
      await api('watch', `/users/me/folder-watches/${id}`, 'DELETE');
      u.reload(name ? `Stopped watching “${name}”` : 'Stopped watching the folder');
    },
  };
}
