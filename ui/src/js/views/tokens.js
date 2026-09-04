import { api } from '../main.js';
import { register as registerTable } from '../table.js';
import * as u from '../utils.js';

function component() {
  return {
    form: { name: '', expiry: '90' },
    createdToken: '',
    revealCloseHandled: false,

    openNew() {
      this.form = { name: '', expiry: '90' };
      this.$refs.dialog.showModal();
    },

    async submitNew() {
      // The API takes an absolute expiry; the form offers durations.
      let expiresAt = null;
      if (this.form.expiry) {
        const d = new Date();
        d.setDate(d.getDate() + Number(this.form.expiry));
        expiresAt = d.toISOString();
      }

      const out = await api('tokens', '/tokens', 'POST', {
        name: this.form.name,
        expires_at: expiresAt,
      });

      this.$refs.dialog.close();

      // Show the plaintext token once; it is not retrievable afterwards.
      this.createdToken = out.token;
      this.revealCloseHandled = false;
      this.$refs.revealDialog.showModal();
    },

    closeReveal() {
      this.$refs.revealDialog.close();
    },

    finishReveal() {
      if (this.revealCloseHandled) {
        return;
      }
      this.revealCloseHandled = true;
      this.createdToken = '';
      u.reload('Token created');
    },

    async revoke(id, name) {
      if (!(await u.confirm(
        `Revoke “${name}”? Anything using this token will stop working immediately.`,
        'Revoke',
      ))) {
        return;
      }

      await api('tokens', `/tokens/${id}`, 'DELETE');
      u.reload(`Token “${name}” revoked`);
    },
  };
}

document.addEventListener('alpine:init', () => {
  registerTable(window.Alpine);
  window.Alpine.data('tokensView', component);
}, { once: true });
