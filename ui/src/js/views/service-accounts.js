import { api } from '../main.js';
import * as u from '../utils.js';

function component() {
  return {
    form: { name: '', email: '' },
    issuedToken: '',
    tokenFor: '',

    openNew() {
      this.form = { name: '', email: '' };
      this.$refs.dialog.showModal();
    },

    async submitNew() {
      await api('sa', '/service-accounts', 'POST', this.form);
      this.$refs.dialog.close();
      u.reload(`Service account “${this.form.name}” created`);
    },

    async issueToken(id, name) {
      const out = await api('sa', `/service-accounts/${id}/tokens`, 'POST', {
        name: `${name} token`,
        read_only: false,
      });

      this.tokenFor = name;
      this.issuedToken = out.token;
      this.$refs.tokenDialog.showModal();
    },

    closeToken() {
      this.$refs.tokenDialog.close();
    },

    finishToken() {
      this.issuedToken = '';
      this.tokenFor = '';
    },

    async remove(id, name) {
      if (!(await u.confirm(
        `Delete the service account “${name}”? Its tokens stop working immediately.`,
        'Delete',
      ))) {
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
