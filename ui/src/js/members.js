// Project membership management, mixed into the browser view for project
// admins. Kept apart from browser.js so file operations and people
// operations don't share one screenful of code.

import { api } from './main.js';
import * as u from './utils.js';

export function membersMixin({ slug, ownerID }) {
  return {
    ownerID,
    members: [],
    membersLoading: false,
    memberForm: { email: '', role: 'viewer' },

    async openMembers() {
      this.$refs.membersDialog.showModal();
      this.membersLoading = true;
      try {
        this.members = await api('members', `/projects/${slug}/members`) || [];
      } finally {
        this.membersLoading = false;
      }
    },

    async addMember() {
      const added = await api('members', `/projects/${slug}/members`, 'POST', this.memberForm);
      this.members.push(added);
      u.toast(`${added.user ? added.user.name : this.memberForm.email} added`);
      this.memberForm = { email: '', role: 'viewer' };
    },

    async changeRole(member, role) {
      try {
        await api('members', `/projects/${slug}/members/${member.user_id}`, 'PATCH', { role });
        member.role = role;
        u.toast('Role updated');
      } catch {
        // The <select> already shows the new value; put it back so the UI
        // doesn't claim a change the server refused.
        this.members = this.members.map((m) => ({ ...m }));
      }
    },

    async removeMember(member) {
      const name = member.user ? member.user.name : 'this member';
      if (!(await u.confirm(`Remove ${name} from this project? Their access ends immediately.`, 'Remove'))) {
        return;
      }

      await api('members', `/projects/${slug}/members/${member.user_id}`, 'DELETE');
      this.members = this.members.filter((m) => m.user_id !== member.user_id);
      u.toast(`${name} removed`);
    },
  };
}
