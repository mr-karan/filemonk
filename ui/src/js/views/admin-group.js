import { api } from '../main.js';
import * as u from '../utils.js';

function roleValue(role) {
  return role.id || role.slug;
}

function rolePayload(roles, value) {
  const role = roles.find((candidate) => roleValue(candidate) === value);
  return role?.id ? { role_id: role.id } : { role: role?.slug || value };
}

function component({ group, members, projects, projectRoles = [] }) {
  return {
    group,
    members,
    users: [],
    userSearch: '',
    usersLoading: false,
    projects,
    projectRoles,

    addUserID: '',
    grantProjectID: '',
    grantRoleValue: roleValue(projectRoles.find((role) => role.slug === 'editor') || projectRoles[0] || { slug: 'editor' }),

    roleValue,

    limits: { quotaGiB: '', maxFileGiB: '', ttlDays: '' },

    // Only offer people who aren't in the team already.
    get addableUsers() {
      const inTeam = new Set(this.members.map((m) => m.id));
      return this.users.filter((usr) => !inTeam.has(usr.id));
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

    openLimits() {
      this.limits = {
        quotaGiB: u.bytesToUnit(this.group.storage_quota_bytes),
        maxFileGiB: u.bytesToUnit(this.group.max_file_size_bytes),
        ttlDays: this.group.default_ttl_days ? String(this.group.default_ttl_days) : '',
      };
      this.$refs.limitsDialog.showModal();
    },

    async saveLimits() {
      const days = Number(this.limits.ttlDays);

      await api('team', `/groups/${this.group.id}/limits`, 'PUT', {
        storage_quota_bytes: u.bytesFromUnit(this.limits.quotaGiB),
        max_file_size_bytes: u.bytesFromUnit(this.limits.maxFileGiB),
        default_ttl_days: this.limits.ttlDays === '' || days <= 0 ? null : Math.round(days),
      });

      u.reload('Limits saved');
    },

    async addMember() {
      const user = this.users.find((usr) => usr.id === this.addUserID);
      if (!user) {
        return;
      }

      await api('team', `/groups/${this.group.id}/members`, 'POST', { user_id: user.id });
      u.reload(`${user.name} added`);
    },

    async removeMember(id, name) {
      if (!(await u.confirm(`Remove ${name} from this team? They lose access to its projects.`, 'Remove'))) {
        return;
      }

      await api('team', `/groups/${this.group.id}/members/${id}`, 'DELETE');
      u.reload(`${name} removed`);
    },

    async grant() {
      await api('team', `/groups/${this.group.id}/projects`, 'POST', {
        project_id: this.grantProjectID,
        ...rolePayload(this.projectRoles, this.grantRoleValue),
      });

      u.reload('Access granted');
    },

    async revoke(projectID, name) {
      if (!(await u.confirm(
        `Revoke this team's access to “${name}”? Members keep any access they hold directly.`,
        'Revoke',
      ))) {
        return;
      }

      await api('team', `/groups/${this.group.id}/projects/${projectID}`, 'DELETE');
      u.reload('Access revoked');
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('adminGroupView', (opts) => component(opts));
}, { once: true });
