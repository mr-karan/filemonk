import { api } from '../main.js';
import { register as registerTable } from '../table.js';
import * as u from '../utils.js';

function component() {
  return {
    users: [],
    userSearch: '',
    usersLoading: false,
    editing: null,
    form: { name: '', description: '' },

    memberTarget: { id: null, name: '', members: [] },
    addUserID: '',
    memberLoadID: 0,
    membersLoading: false,

    // Only offer people who aren't already in the group.
    get addableUsers() {
      const inGroup = new Set(this.memberTarget.members.map((m) => m.id));
      return this.users.filter((usr) => !inGroup.has(usr.id));
    },

    async searchUsers() {
      const query = this.userSearch.trim();
      if (!query) {
        this.users = [];
        return;
      }
      this.usersLoading = true;
      try {
        const result = await api('users', `/search?q=${encodeURIComponent(query)}&limit=20`, 'GET', null, { silent: true });
        this.users = Array.isArray(result?.data) ? result.data : [];
      } finally {
        this.usersLoading = false;
      }
    },

    openNew() {
      this.editing = null;
      this.form = { name: '', description: '' };
      this.$refs.dialog.showModal();
    },

    openEdit(id, name, description) {
      this.editing = id;
      this.form = { name, description: description || '' };
      this.$refs.dialog.showModal();
    },

    async submit() {
      if (this.editing) {
        await api('groups', `/groups/${this.editing}`, 'PATCH', this.form);
        u.reload('Group updated');
      } else {
        await api('groups', '/groups', 'POST', this.form);
        u.reload(`Group “${this.form.name}” created`);
      }
    },

    async remove(id, name) {
      if (!(await u.confirm(
        `Delete the group “${name}”? Any access granted through it is revoked.`,
        'Delete',
      ))) {
        return;
      }

      await api('groups', `/groups/${id}`, 'DELETE');
      u.reload(`Group “${name}” deleted`);
    },

    async openMembers(id, name, members) {
      const loadID = ++this.memberLoadID;
      this.memberTarget = { id, name, members: members || [] };
      this.addUserID = '';
      this.$refs.membersDialog.showModal();

      this.membersLoading = true;
      try {
        const fresh = await api('members', `/groups/${id}/members`);
        if (loadID !== this.memberLoadID || this.memberTarget.id !== id) {
          return;
        }
        this.memberTarget.members = Array.isArray(fresh) ? fresh : [];
      } finally {
        if (loadID === this.memberLoadID) {
          this.membersLoading = false;
        }
      }
    },

    async addMember() {
      const user = this.users.find((usr) => usr.id === this.addUserID);
      if (!user) {
        return;
      }

      await api('groups', `/groups/${this.memberTarget.id}/members`, 'POST', { user_id: user.id });

      await this.reloadMembers();
      this.addUserID = '';
      u.toast(`${user.name} added`);
    },

    async removeMember(member) {
      await api('groups', `/groups/${this.memberTarget.id}/members/${member.id}`, 'DELETE');
      await this.reloadMembers();
      u.toast(`${member.name} removed`);
    },

    async reloadMembers() {
      const id = this.memberTarget.id;
      const loadID = ++this.memberLoadID;
      const fresh = await api('members', `/groups/${id}/members`);
      if (loadID === this.memberLoadID && this.memberTarget.id === id) {
        this.memberTarget.members = Array.isArray(fresh) ? fresh : [];
      }
    },
  };
}

document.addEventListener('alpine:init', () => {
  registerTable(window.Alpine);
  window.Alpine.data('groupsView', component);
}, { once: true });
