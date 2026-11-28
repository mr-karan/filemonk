import { api } from './main.js';
import { confirm, reload } from './utils.js';

export async function searchUsers(query, limit, options) {
  const q = query.trim();
  if (!q) return [];

  const result = await api('usersearch', `/users/search?q=${encodeURIComponent(q)}&limit=${limit}`, 'GET', null, options);
  return result?.data ?? [];
}

// Combine component objects while preserving getters.
//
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

export function rolePayload(value) {
  return value.startsWith('role:') ? { role: value.slice(5) } : { role_id: value };
}

export async function deleteProject(slug, name) {
  if (!(await confirm(
    `Delete “${name}”? Every file, folder, share link, and membership in this project will be permanently removed.`,
    'Delete project', 'danger',
  ))) {
    return;
  }

  await api('deleteProject', `/projects/${slug}`, 'DELETE');
  reload(`Project “${name}” deleted`);
}
