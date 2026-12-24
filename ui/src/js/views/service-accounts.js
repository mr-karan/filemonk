import { api } from '../main.js';
import * as u from '../utils.js';

function component() {
  return {
    form: { name: '' },

    openNew() {
      this.form = { name: '' };
      this.$refs.dialog.showModal();
    },

    async submitNew() {
      const account = await api('sa', '/service-accounts', 'POST', this.form);
      this.$refs.dialog.close();
      u.redirect(`/admin/service-accounts/${account.id}/tokens`, `Service account “${this.form.name}” created`);
    },

    async remove(id, name) {
      if (!(await u.confirm({
        title: `Delete “${name}”?`,
        detail: 'Its tokens stop working immediately.',
        action: 'Delete',
      }))) {
        return;
      }

      await api('sa', `/service-accounts/${id}`, 'DELETE');
      u.reload(`Service account “${name}” deleted`);
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('serviceAccountsView', component);
}, { once: true });
