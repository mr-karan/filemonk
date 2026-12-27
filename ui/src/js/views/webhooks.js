import { api } from '../main.js';
import * as u from '../utils.js';

// The API writes "url must use https"; the form calls that field "Address".
function sentence(text) {
  const out = text.replace(/^url /, 'the address ');
  return out.charAt(0).toUpperCase() + out.slice(1);
}

function component(slug) {
  const path = `/projects/${slug}/webhooks`;
  return {
    form: { id: '', url: '', events: [] },
    error: '',
    secret: '',
    oldSecretWorks: false,

    openNew() {
      this.open({ id: '', url: '', events: [] });
    },

    openEdit(webhook) {
      this.open(webhook);
    },

    open(webhook) {
      this.form = webhook;
      this.error = '';
      this.$refs.formDialog.showModal();
    },

    addEvents(types) {
      this.form.events = [...new Set([...this.form.events, ...types])];
    },

    async save() {
      const { id, url, events } = this.form;
      this.error = '';
      let out;
      try {
        out = await api('webhooks', id ? `${path}/${id}` : path, id ? 'PATCH' : 'POST', { url, event_types: events }, { silent: true });
      } catch (err) {
        this.error = sentence(u.describeError(err).message);
        return;
      }
      if (id) {
        u.reload('Webhook saved');
        return;
      }
      this.$refs.formDialog.close();
      this.showSecret(out);
    },

    async replaceSecret(id) {
      if (!(await u.confirm({
        title: 'Replace the signing secret?',
        detail: 'Give the receiver the new secret within 24 hours. The old one stops working then.',
        action: 'Replace',
      }))) {
        return;
      }
      const out = await this.send(`${path}/${id}/secret`, 'POST');
      if (out) {
        this.showSecret(out);
      }
    },

    showSecret(webhook) {
      this.secret = webhook.secret;
      this.oldSecretWorks = Boolean(webhook.previous_secret_expires_at);
      this.$refs.secretDialog.showModal();
    },

    // The list is stale while the secret is shown.
    finishSecret() {
      this.secret = '';
      u.reload();
    },

    setEnabled(id, enabled) {
      return this.change(`${path}/${id}`, 'PATCH', enabled ? 'Webhook turned on' : 'Webhook turned off', { enabled });
    },

    resume(id) {
      return this.change(`${path}/${id}/resume`, 'POST', 'Webhook resumed');
    },

    retry(id, delivery) {
      return this.change(`${path}/${id}/deliveries/${delivery}/retry`, 'POST', 'The retry goes out within a minute');
    },

    async remove(id, url) {
      if (await u.confirm({
        title: `Delete the webhook for ${new URL(url).host}?`,
        detail: 'Its delivery history is deleted too.',
        action: 'Delete',
      })) {
        await this.change(`${path}/${id}`, 'DELETE', 'Webhook deleted');
      }
    },

    async change(uri, method, message, data = null) {
      if (await this.send(uri, method, data)) {
        u.reload(message);
      }
    },

    async send(uri, method, data = null) {
      try {
        return await api('webhooks', uri, method, data, { silent: true });
      } catch (err) {
        // describeError reads every 409 as a name that is taken.
        if (err.status === 409) {
          u.toast(sentence(err.message), 'danger', 6000);
        } else {
          u.toastError(err);
        }
        return null;
      }
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('webhooksView', component);
}, { once: true });
