import { api } from '../main.js';
import { searchUsers } from '../lib.js';
import * as u from '../utils.js';

function component({ group, members, projects, grantRole }) {
  return {
    group,
    members,
    users: [],
    userSearch: '',
    projects,

    addUserID: '',
    grantProjectID: '',
    grantRoleValue: grantRole,

    limits: { quota: u.storageQuotaInput(null), maxFile: u.storageQuotaInput(null), ttlDays: '' },

    get addableUsers() {
      const inTeam = new Set(this.members.map((m) => m.id));
      return this.users.filter((usr) => !inTeam.has(usr.id));
    },

    async searchUsers() {
      this.users = await searchUsers(this.userSearch, 20);
    },

    openLimits() {
      this.limits = {
        quota: u.storageQuotaInput(this.group.storage_quota_bytes, 'GiB'),
        maxFile: u.storageQuotaInput(this.group.max_file_size_bytes, 'GiB'),
        ttlDays: this.group.default_ttl_days ? String(this.group.default_ttl_days) : '',
      };
      this.$refs.limitsDialog.showModal();
    },

    async saveLimits() {
      const days = Number(this.limits.ttlDays);

      await api('team', `/groups/${this.group.id}/limits`, 'PUT', {
        storage_quota_bytes: u.bytesFromUnit(this.limits.quota.value, this.limits.quota.unit),
        max_file_size_bytes: u.bytesFromUnit(this.limits.maxFile.value, this.limits.maxFile.unit),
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
      if (!(await u.confirm({ title: `Remove ${name} from this team?`, detail: 'They lose the access it gave them.', action: 'Remove' }))) {
        return;
      }

      await api('team', `/groups/${this.group.id}/members/${id}`, 'DELETE');
      u.reload(`${name} removed`);
    },

    async grant() {
      await api('team', `/groups/${this.group.id}/projects`, 'POST', {
        project_id: this.grantProjectID,
        role_id: this.grantRoleValue,
      });

      u.reload('Access granted');
    },

    async revoke(projectID, name) {
      if (!(await u.confirm({
        title: `Remove this team's access to “${name}”?`,
        detail: 'Members keep access they have another way.',
        action: 'Remove access',
      }))) {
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
