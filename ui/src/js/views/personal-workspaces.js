import { api } from '../main.js';
import { confirm, reload } from '../utils.js';

document.addEventListener('alpine:init', () => {
  window.Alpine.data('personalWorkspacesView', () => ({
    async remove(id, owner) {
      if (!await confirm(`Delete the personal workspace for ${owner}? Its files will move to trash and be purged after the retention period.`, 'Delete workspace', 'danger')) return;
      await api('personalWorkspaces', `/admin/personal-workspaces/${id}`, 'DELETE');
      reload('Personal workspace moved to trash');
    },
  }));
}, { once: true });
