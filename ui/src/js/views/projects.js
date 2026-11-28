import { api } from '../main.js';
import { deleteProject } from '../lib.js';
import * as u from '../utils.js';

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

    deleteProject,

    init() {
      this.$watch('form.slug', (value) => {
        if (value !== slugify(this.form.name)) {
          this.slugTouched = true;
        }
      });
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('projectsView', component);
}, { once: true });
