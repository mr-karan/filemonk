import { api } from '../main.js';
import { searchUsers } from '../lib.js';
import * as u from '../utils.js';

function component() {
  return {
    users: [],
    userSearch: '',
    editing: null,
    form: { name: '', description: '' },

    memberTarget: { id: null, name: '', members: [], loaded: false },
    addUserID: '',
    memberLoadID: 0,
    membersLoading: false,

    get addableUsers() {
      const inGroup = new Set(this.memberTarget.members.map((m) => m.id));
      return this.users.filter((usr) => !inGroup.has(usr.id));
    },

    async searchUsers() {
      this.users = await searchUsers(this.userSearch, 20);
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
        u.reload('Team updated');
      } else {
        await api('groups', '/groups', 'POST', this.form);
        u.reload(`Team “${this.form.name}” created`);
      }
    },

    async remove(id, name) {
      if (!(await u.confirm({
        title: `Delete the team “${name}”?`,
        detail: 'Its members lose the access it gave them.',
        action: 'Delete',
      }))) {
        return;
      }

      await api('groups', `/groups/${id}`, 'DELETE');
      u.reload(`Team “${name}” deleted`);
    },

    async openMembers(id, name) {
      const loadID = ++this.memberLoadID;
      this.memberTarget = { id, name, members: [], loaded: false };
      this.addUserID = '';
      this.$refs.membersDialog.showModal();

      this.membersLoading = true;
      try {
        const fresh = await api('members', `/groups/${id}/members`);
        if (loadID !== this.memberLoadID || this.memberTarget.id !== id) {
          return;
        }
        this.memberTarget.members = Array.isArray(fresh) ? fresh : [];
        this.memberTarget.loaded = true;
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
        this.memberTarget.loaded = true;
      }
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('groupsView', component);
}, { once: true });
