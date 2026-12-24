import { api } from '../main.js';
import * as u from '../utils.js';

function component(inviteBase) {
  return {
    form: { name: '', email: '', is_admin: false },
    quotaUser: {},
    storageQuota: u.storageQuotaInput(null),
    personalQuota: u.storageQuotaInput(null),

    openQuotas(id, name, storage, personal, isServiceAccount) {
      this.quotaUser = { id, name, isServiceAccount };
      this.storageQuota = u.storageQuotaInput(storage);
      this.personalQuota = u.storageQuotaInput(personal);
      this.$refs.quotaDialog.showModal();
    },

    async saveQuotas() {
      const body = { storage_quota_bytes: u.bytesFromUnit(this.storageQuota.value, this.storageQuota.unit) };
      if (!this.quotaUser.isServiceAccount) {
        body.personal_quota_bytes = u.bytesFromUnit(this.personalQuota.value, this.personalQuota.unit);
      }
      await api('userQuotas', `/users/${this.quotaUser.id}`, 'PATCH', body);
      u.reload('Storage quotas saved');
    },

    // One dialog picks groups for both jobs. approving holds the accounts being
    // approved, and is empty while editing one existing account.
    approving: [],
    groupsUserID: '',
    groupsFor: '',
    groupIDs: [],

    openApprove(ids, label) {
      this.approving = [...ids];
      this.groupsFor = label;
      this.groupIDs = [];
      this.$refs.groupsDialog.showModal();
    },

    openGroups(id, name, groupIDs) {
      this.approving = [];
      this.groupsUserID = id;
      this.groupsFor = name;
      this.groupIDs = groupIDs;
      this.$refs.groupsDialog.showModal();
    },

    async saveGroups() {
      if (this.approving.length) {
        await api('userGroups', '/users/approve', 'POST', { user_ids: this.approving, group_ids: this.groupIDs });
        u.reload(`Approved ${this.groupsFor}`);
        return;
      }
      await api('userGroups', `/users/${this.groupsUserID}/groups`, 'PUT', { group_ids: this.groupIDs });
      u.reload(`Teams saved for ${this.groupsFor}`);
    },

    async decline(id, name) {
      if (!await u.confirm({ title: `Decline ${name}?`, detail: 'They cannot sign in, and move to Deactivated.', action: 'Decline' })) return;
      await api('userActivation', `/users/${id}/activation`, 'PUT', { active: false });
      u.reload(`${name} declined`);
    },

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

    get inviteURL() {
      return `${inviteBase}${this.issuedToken ? `#${encodeURIComponent(this.issuedToken)}` : ''}`;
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

    async reissue(id, name, joined) {
      const prompt = joined
        ? { title: `Email ${name} a link to choose a new password?`, action: 'Send link' }
        : { title: `Create a new invitation link for ${name}?`, detail: 'The earlier one stops working.', action: 'Create link' };
      if (!(await u.confirm({ ...prompt, variant: 'primary' }))) {
        return;
      }

      const out = await api('users', `/users/${id}/invite`, 'POST');
      if (out.emailed && !out.invite_token) {
        u.reload('Reset link emailed');
        return;
      }
      this.createdNew = false;
      this.showToken(out, name);
    },

    async unlinkIdentity(id) {
      if (!(await u.confirm({
        title: 'Unlink the SSO identity?',
        detail: 'The next person who signs in through SSO with this address gets this account.',
        action: 'Unlink',
      }))) {
        return;
      }

      await api('unlink', `/users/${id}/identity`, 'DELETE');
      u.reload('Identity unlinked');
    },

    async setAdmin(id, name, isAdmin) {
      const prompt = isAdmin
        ? { title: `Make ${name} an admin?`, detail: 'They can open every project and change every setting.', action: 'Make admin' }
        : { title: `Make ${name} a member?`, detail: 'They keep their projects and lose Administration.', action: 'Make member' };
      if (!(await u.confirm({ ...prompt, variant: 'primary' }))) {
        return;
      }

      await api('userRole', `/users/${id}`, 'PATCH', { is_admin: isAdmin });
      u.reload(`Changed ${name} to ${isAdmin ? 'admin' : 'member'}`);
    },

    async setActivation(id, name, active) {
      const prompt = active
        ? { title: `Reactivate ${name}?`, detail: 'Their shares work again.', action: 'Reactivate', variant: 'primary' }
        : { title: `Deactivate ${name}?`, detail: 'They cannot sign in, and their personal files and shares are frozen.', action: 'Deactivate' };
      if (!await u.confirm(prompt)) return;
      await api('userActivation', `/users/${id}/activation`, 'PUT', { active });
      u.reload(`${name} ${active ? 'reactivated' : 'deactivated'}`);
    },

    async deleteUser(id, name) {
      if (!(await u.confirm({
        title: `Delete ${name}?`,
        detail: 'They lose access now, and you cannot undo this. Their personal files go to the trash.',
        action: 'Delete user',
      }))) {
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
      const message = this.createdNew ? 'User invited' : 'New invitation link created';
      this.issuedToken = '';
      this.issuedEmailed = false;
      this.tokenFor = '';
      this.tokenExpiry = '';
      this.createdNew = false;

      u.reload(message);
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('usersView', component);
}, { once: true });
