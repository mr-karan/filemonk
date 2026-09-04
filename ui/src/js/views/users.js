import { api, config } from '../main.js';
import { register as registerTable } from '../table.js';
import * as u from '../utils.js';

function component() {
  return {
    form: { name: '', email: '', is_admin: false },

    // The invitation token lives only in this component between the server's
    // reply and the Done button — it is never persisted or logged, because
    // the server keeps only a hash and cannot show it again.
    issuedToken: '',
    // Whether the server handed the invitation to the mail queue. Reported by
    // the server rather than inferred here: the browser cannot know whether a
    // relay is configured, and guessing decides which instructions an
    // administrator is given.
    issuedEmailed: false,
    tokenFor: '',
    tokenExpiry: '',
    createdNew: false,

    // Whether a relay exists, so the invite form can say what will happen
    // before it happens rather than only afterwards. null while unknown, so
    // the hint stays neutral instead of promising the wrong thing for a moment.
    mailConfigured: null,

    async init() {
      // Best effort: if this fails the hint falls back to wording that is true
      // either way. Not being able to read the relay settings is not a reason
      // to stop somebody inviting a colleague.
      try {
        const cfg = await api('smtp', '/admin/settings/smtp', 'GET', null, { silent: true });
        this.mailConfigured = !!(cfg && cfg.configured);
      } catch {
        this.mailConfigured = null;
      }
    },

    get inviteURL() {
      const baseURL = (config.baseURL || window.location.origin).replace(/\/$/, '');
      return `${baseURL}/invite${this.issuedToken ? `#${encodeURIComponent(this.issuedToken)}` : ''}`;
    },

    openNew() {
      this.form = { name: '', email: '', is_admin: false };
      this.createdNew = false;
      this.$refs.dialog.showModal();
    },

    async submitNew() {
      const out = await api('users', '/users', 'POST', this.form);
      this.$refs.dialog.close();
      this.createdNew = true;
      this.showToken(out, this.form.name);
    },

    async reissue(id, name) {
      if (!(await u.confirm(
        `Issue a fresh invitation for ${name}? Any earlier invitation token stops working.`,
        'Reissue', 'primary',
      ))) {
        return;
      }

      const out = await api('users', `/users/${id}/invite`, 'POST');
      this.createdNew = false;
      this.showToken(out, name);
    },

    async setAdmin(id, name, isAdmin) {
      const prompt = isAdmin
        ? `Make ${name} an administrator? They will have full access to every project and this admin area.`
        : `Make ${name} a member? They will lose access to this admin area but keep their project memberships.`;
      const action = isAdmin ? 'Make administrator' : 'Make member';

      if (!(await u.confirm(prompt, action, 'primary'))) {
        return;
      }

      await api('userRole', `/users/${id}`, 'PATCH', { is_admin: isAdmin });
      u.reload(`Changed ${name} to ${isAdmin ? 'administrator' : 'member'}`);
    },

    async deleteUser(id, name) {
      if (!(await u.confirm(
        `Delete ${name}? Their account and access will be permanently removed.`,
        'Delete user', 'danger',
      ))) {
        return;
      }

      await api('deleteUser', `/users/${id}`, 'DELETE');
      u.reload(`${name} deleted`);
    },

    showToken(out, name) {
      this.tokenFor = name;
      this.issuedToken = out.invite_token;
      this.issuedEmailed = !!out.emailed;
      this.tokenExpiry = u.niceDate(out.invite_expires_at);
      this.tokenCloseHandled = false;
      this.$refs.tokenDialog.showModal();
    },

    tokenCloseHandled: false,

    closeToken() {
      this.$refs.tokenDialog.close();
    },

    finishToken() {
      if (this.tokenCloseHandled) {
        return;
      }
      this.tokenCloseHandled = true;
      const message = this.createdNew ? 'User created' : 'Invitation reissued';
      this.issuedToken = '';
      this.issuedEmailed = false;
      this.tokenFor = '';
      this.tokenExpiry = '';
      this.createdNew = false;

      // Closing by Done, Escape, or the backdrop all take the same cleanup
      // path. Reload once so the list behind the one-time credential is fresh.
      u.reload(message);
    },
  };
}

document.addEventListener('alpine:init', () => {
  registerTable(window.Alpine);
  window.Alpine.data('usersView', component);
}, { once: true });
