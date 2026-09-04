import { api } from '../main.js';
import { register as registerTable } from '../table.js';
import * as u from '../utils.js';

// Derive a URL-safe slug from a project name.
function slugify(name) {
  return name
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 255);
}

function component() {
  return {
    form: { name: '', slug: '', description: '' },
    // Tracks whether the user has hand-edited the slug; once they have, the
    // name no longer overwrites it.
    slugTouched: false,

    openNew() {
      this.form = { name: '', slug: '', description: '' };
      this.slugTouched = false;
      this.$refs.dialog.showModal();
    },

    syncSlug() {
      if (!this.slugTouched) {
        this.form.slug = slugify(this.form.name);
      }
    },

    async submitNew() {
      const project = await api('projects', '/projects', 'POST', this.form);
      u.redirect(`/p/${project.slug}`, `Project “${project.name}” created`);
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

    init() {
      // Mark the slug as user-owned the moment they type in it directly.
      this.$watch('form.slug', (value) => {
        if (value !== slugify(this.form.name)) {
          this.slugTouched = true;
        }
      });
    },
  };
}

document.addEventListener('alpine:init', () => {
  registerTable(window.Alpine);
  window.Alpine.data('projectsView', component);
}, { once: true });
