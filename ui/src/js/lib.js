import { api } from './main.js';
import { confirm, reload } from './utils.js';

export async function searchUsers(query, limit, options) {
  const q = query.trim();
  if (!q) return [];

  return api('usersearch', `/users/search?q=${encodeURIComponent(q)}&limit=${limit}`, 'GET', null, options);
}

// Object spread *invokes* a getter and copies the resulting value, which
// silently turns every computed property into a constant captured at
// construction time. Copying property descriptors keeps them reactive.
export function mixin(...parts) {
  const out = {};
  for (const part of parts) {
    Object.defineProperties(out, Object.getOwnPropertyDescriptors(part));
  }
  return out;
}

export async function deleteProject(slug, name) {
  if (!(await confirm({
    title: `Delete “${name}”?`,
    detail: 'Its files, folders and share links are deleted for good.',
    action: 'Delete project',
  }))) {
    return;
  }

  await api('deleteProject', `/projects/${slug}`, 'DELETE');
  reload(`Project “${name}” deleted`);
}
