import { api } from '../main.js';
import { confirm, reload } from '../utils.js';

document.addEventListener('alpine:init', () => {
  window.Alpine.data('personalWorkspacesView', () => ({
    async remove(id, owner) {
      if (!await confirm({ title: `Delete the personal workspace of ${owner}?`, detail: 'Its files go to the trash.', action: 'Delete workspace' })) return;
      await api('personalWorkspaces', `/admin/personal-workspaces/${id}`, 'DELETE');
      reload('Personal workspace moved to trash');
    },
  }));
}, { once: true });
