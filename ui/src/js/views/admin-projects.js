import { api } from '../main.js';
import { deleteProject } from '../lib.js';
import * as u from '../utils.js';

function component({ teams }) {
  return {
    teams,
    target: { slug: '', name: '', quota: null, used: '', files: 0, team: null },
    quotaValue: '',
    quotaUnit: 'GiB',
    lifetime: '',
    team: '',

    openEdit(project) {
      this.target = project;
      this.team = project.team || '';
      this.lifetime = project.lifetime == null ? '' : String(project.lifetime);

      const largest = ['TiB', 'GiB', 'MiB'].find(unit => project.quota >= u.BYTE_UNITS[unit]);
      const { value, unit } = u.storageQuotaInput(project.quota, largest);
      this.quotaValue = value;
      this.quotaUnit = unit;

      this.$refs.dialog.showModal();
    },

    async submit() {
      const body = {};

      if (this.quotaValue !== '') {
        body.storage_quota_bytes = u.bytesFromUnit(this.quotaValue, this.quotaUnit);
      } else if (this.target.quota !== null) {
        body.storage_quota_bytes = null;
      }

      const lifetime = this.lifetime === '' ? null : Number(this.lifetime);
      if (lifetime !== this.target.lifetime) {
        body.default_ttl_days = lifetime;
      }

      if (this.team !== (this.target.team || '')) {
        body.owner_group_id = this.team || null;
      }

      if (Object.keys(body).length === 0) {
        this.$refs.dialog.close();
        return;
      }

      await api('storage', `/projects/${this.target.slug}`, 'PATCH', body);
      this.$refs.dialog.close();
      u.reload(`Storage settings for “${this.target.name}” saved`);
    },

    deleteProject,
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('adminProjectsView', (opts) => component(opts));
}, { once: true });
