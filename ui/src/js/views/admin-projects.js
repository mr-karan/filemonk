import { api } from '../main.js';
import { register as registerTable } from '../table.js';
import * as u from '../utils.js';

// The zero UUID is how the API is told "no team": an absent field and a null
// both decode to "leave it alone", so there has to be something to say with.
const NO_TEAM = '00000000-0000-0000-0000-000000000000';

function component({ teams }) {
  return {
    teams,
    target: { slug: '', name: '', quota: null, used: 0, files: 0, team: null },
    quotaValue: '',
    quotaUnit: 'GiB',
    team: '',

    get usedHuman() {
      return u.formatBytes(this.target.used);
    },

    openEdit(project) {
      this.target = project;
      this.team = project.team || '';

      if (project.quota !== null) {
        const { value, unit } = u.bytesToBestUnit(project.quota);
        this.quotaValue = String(value);
        this.quotaUnit = unit;
      } else {
        this.quotaValue = '';
        this.quotaUnit = 'GiB';
      }

      this.$refs.dialog.showModal();
    },

    async submit() {
      const body = {};

      if (this.quotaValue !== '' && Number(this.quotaValue) > 0) {
        body.storage_quota_bytes = u.bytesFromUnit(this.quotaValue, this.quotaUnit);
      } else if (this.target.quota !== null) {
        // The API has no way to clear a quota — absent and null both decode
        // to "leave it alone" — so an emptied field would silently keep the
        // old value. Refuse loudly instead of saving something else.
        u.toast('A quota can be changed but not removed. Enter a new size.', 'danger', 6000);
        return;
      }

      if (this.team !== (this.target.team || '')) {
        body.owner_group_id = this.team === '' ? NO_TEAM : this.team;
      }

      if (Object.keys(body).length === 0) {
        this.$refs.dialog.close();
        return;
      }

      await api('storage', `/projects/${this.target.slug}`, 'PATCH', body);
      this.$refs.dialog.close();
      u.reload(`Storage settings for “${this.target.name}” saved`);
    },

    async deleteProject(slug, name) {
      if (!(await u.confirm(
        `Delete “${name}”? Every file, folder, share link, and membership in this project will be permanently removed.`,
        'Delete project', 'danger',
      ))) {
        return;
      }

      await api('deleteProject', `/projects/${slug}`, 'DELETE');
      u.reload(`Project “${name}” deleted`);
    },
  };
}

document.addEventListener('alpine:init', () => {
  registerTable(window.Alpine);
  window.Alpine.data('adminProjectsView', (opts) => component(opts));
}, { once: true });
