import { api } from '../main.js';
import * as u from '../utils.js';

function emptyRole(scope) {
  return {
    id: '',
    slug: '',
    scope,
    display_name: '',
    description: '',
    permissions: scope === 'project' ? ['project.read'] : [],
  };
}

function component() {
  return {
    form: emptyRole('project'),

    openCreate(scope) {
      this.form = emptyRole(scope);
      this.$refs.roleDialog.showModal();
    },

    openEdit(role) {
      this.form = {
        id: role.id,
        slug: role.slug,
        scope: role.scope,
        display_name: role.display_name,
        description: role.description || '',
        permissions: [...(role.permissions || [])],
      };
      this.$refs.roleDialog.showModal();
    },

    async save() {
      const payload = {
        slug: this.form.slug,
        scope: this.form.scope,
        display_name: this.form.display_name,
        description: this.form.description,
        permissions: this.form.permissions,
      };
      if (this.form.id) {
        await api('roles', `/admin/roles/${this.form.id}`, 'PATCH', payload);
      } else {
        await api('roles', '/admin/roles', 'POST', payload);
      }
      u.reload(this.form.id ? 'Role updated' : 'Role created');
    },

    async remove(role) {
      if (!(await u.confirm(`Delete the ${role.display_name} role? It must not be assigned to anyone.`, 'Delete'))) {
        return;
      }
      await api('roles', `/admin/roles/${role.id}`, 'DELETE');
      u.reload('Role deleted');
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('rolesView', component);
}, { once: true });
