import { api } from '../main.js';
import { mixin } from '../lib.js';
import { reload, toast } from '../utils.js';
import { watchMixin } from '../watch.js';

function component({ emails }) {
  return mixin(watchMixin(), {
    emails,
    current: '',
    next: '',
    confirmation: '',

    async saveNotifications(input) {
      const enabled = input.checked;
      try {
        await api('notifications', '/users/me/email-notifications', 'PUT', { enabled });
        this.emails = enabled;
        toast('Email preference saved.');
      } catch {
        input.checked = !enabled;
      }
    },

    async changePassword() {
      if (this.next !== this.confirmation) {
        toast('The new passwords do not match.', 'danger');
        return;
      }
      await api('password', '/users/me/password', 'PUT', {
        current_password: this.current,
        new_password: this.next,
      });
      reload('Password changed.');
    },
  });
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('accountView', component);
}, { once: true });
