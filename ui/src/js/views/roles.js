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

function component({ projectRoles, shareRoles, projectPermissions, sharePermissions }) {
  return {
    projectRoles,
    shareRoles,
    projectPermissions,
    sharePermissions,
    form: emptyRole('project'),

    get permissionsForScope() {
      return this.form.scope === 'share' ? this.sharePermissions : this.projectPermissions;
    },

    scopeLabel(scope) {
      return scope === 'share' ? 'share' : 'project';
    },

    permissionSummary(role) {
      const count = role.permissions?.length || 0;
      return `${count} permission${count === 1 ? '' : 's'}`;
    },

    permissionDetails(role) {
      const catalogue = role.scope === 'share' ? this.sharePermissions : this.projectPermissions;
      const definitions = new Map(catalogue.map((permission) => [permission.slug, permission]));
      return (role.permissions || []).map((slug) => definitions.get(slug) || {
        slug,
        display_name: slug,
        description: 'Permission definition unavailable.',
      });
    },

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
      const saved = this.form.id
        ? await api('roles', `/admin/roles/${this.form.id}`, 'PATCH', payload)
        : await api('roles', '/admin/roles', 'POST', payload);

      const roles = this.form.scope === 'share' ? this.shareRoles : this.projectRoles;
      const index = roles.findIndex((role) => role.id === saved.id);
      if (index === -1) {
        roles.push(saved);
      } else {
        roles.splice(index, 1, saved);
      }
      this.$refs.roleDialog.close();
      u.toast(this.form.id ? 'Role updated' : 'Role created');
    },

    async remove(role) {
      if (!(await u.confirm(`Delete the ${role.display_name} role? It must not be assigned to anyone.`, 'Delete'))) {
        return;
      }
      await api('roles', `/admin/roles/${role.id}`, 'DELETE');
      const roles = role.scope === 'share' ? this.shareRoles : this.projectRoles;
      const index = roles.findIndex((candidate) => candidate.id === role.id);
      if (index !== -1) {
        roles.splice(index, 1);
      }
      u.toast('Role deleted');
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('rolesView', (opts) => component(opts));
}, { once: true });
