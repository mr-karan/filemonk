// Project membership management, mixed into the browser view for project
// admins. Kept apart from browser.js so file operations and people
// operations don't share one screenful of code.

import { api } from './main.js';
import * as u from './utils.js';

function roleValue(role) {
  return role.id || role.slug;
}

function rolePayload(roles, value) {
  const role = roles.find((candidate) => roleValue(candidate) === value);
  return role?.id ? { role_id: role.id } : { role: role?.slug || value };
}

export function membersMixin({ slug, ownerID, roles = [] }) {
  const defaultRole = roleValue(roles[0] || { slug: 'viewer' });

  return {
    ownerID,
    projectRoles: roles,
    members: [],
    membersLoading: false,
    memberForm: { email: '', roleValue: defaultRole },

    roleValue,

    memberRoleValue(member) {
      return member.role_id || member.role;
    },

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
      const payload = {
        email: this.memberForm.email,
        ...rolePayload(this.projectRoles, this.memberForm.roleValue),
      };
      const added = await api('members', `/projects/${slug}/members`, 'POST', payload);
      this.members.push(added);
      u.toast(`${added.user ? added.user.name : this.memberForm.email} added`);
      this.memberForm = { email: '', roleValue: defaultRole };
    },

    async changeRole(member, value) {
      try {
        const payload = rolePayload(this.projectRoles, value);
        const updated = await api('members', `/projects/${slug}/members/${member.user_id}`, 'PATCH', payload);
        member.role = updated.role;
        member.role_id = updated.role_id;
        member.role_name = updated.role_name;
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
