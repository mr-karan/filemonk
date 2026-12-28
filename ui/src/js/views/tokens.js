import { api } from '../main.js';
import * as u from '../utils.js';
import { agentSetup } from '../agent-setup.js';

function newForm() {
  return { name: '', expiry: '90', projectSlug: '', access: 'read', admin: false, allProjects: false };
}

function component(accountID) {
  const path = accountID ? `/service-accounts/${accountID}/tokens` : '/tokens';
  return {
    form: newForm(),
    projectMissing: false,
    createdToken: '',
    revealCloseHandled: false,

    get agentSetup() {
      return agentSetup(`${window.location.origin}/mcp`, this.createdToken);
    },

    openNew() {
      this.form = newForm();
      this.projectMissing = false;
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

      this.projectMissing = false;
      let out;
      try {
        out = await api('tokens', path, 'POST', {
          name: this.form.name,
          expires_at: expiresAt,
          project_slug: this.form.admin || this.form.allProjects ? '' : this.form.projectSlug,
          read_only: this.form.access === 'read',
          admin: this.form.admin,
        }, { silent: true });
      } catch (err) {
        if (accountID && err.status === 404 && err.message === 'project not found') {
          this.projectMissing = true;
        } else {
          u.toastError(err);
        }
        return;
      }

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
      if (!(await u.confirm({
        title: `Revoke “${name}”?`,
        detail: 'Anything that uses it stops working immediately.',
        action: 'Revoke',
      }))) {
        return;
      }

      await api('tokens', `${path}/${id}`, 'DELETE');
      u.reload(`Token “${name}” revoked`);
    },

    async disconnect(id, name) {
      if (!(await u.confirm({
        title: `Disconnect “${name}”?`,
        detail: 'It loses access to your files immediately.',
        action: 'Disconnect',
      }))) {
        return;
      }

      await api('tokens', `/connected-apps/${id}`, 'DELETE');
      u.reload(`“${name}” disconnected`);
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('tokensView', component);
}, { once: true });
