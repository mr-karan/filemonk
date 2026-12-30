import { api } from '../main.js';
import { pages } from '../pages.js';
import * as u from '../utils.js';

const depth = path => path.split('/').length;

// One request at a time: each takes the project's lock, and a restore checks
// the quota and may rename on a collision.
async function inTurn(ids, send) {
  let done = 0;
  let error;
  for (const id of ids) {
    try {
      // eslint-disable-next-line no-await-in-loop
      await send(id);
      done += 1;
    } catch (err) {
      error ||= err;
    }
  }
  return { done, error };
}

// The reload drops the error toasts api() showed, so the notice repeats the
// first one. With nothing done there is no reload and they stay.
function report(verb, done, total, error) {
  if (done === 0 && error) {
    return;
  }
  const count = done < total ? `${done} of ${total}` : done;
  const notice = `${count} ${total === 1 ? 'item' : 'items'} ${verb}`;
  if (!error) {
    u.reload(notice);
    return;
  }
  const { title, message } = u.describeError(error);
  u.reload(`${notice}. ${title}: ${message}`, 'warning');
}

// `paths` maps the id of each listed entry to where it was.
function component({ slug, paths }) {
  return {
    slug,
    paths,
    rowBusy: {},
    bulkBusy: false,

    async restore(id, name) {
      this.rowBusy[id] = true;
      try {
        const out = await api('trash', `/projects/${this.slug}/trash/${id}/restore`, 'POST');

        // The API renames on a collision with something live, so tell the user
        // what came back rather than what they clicked.
        const restored = out?.name || name;
        u.reload(restored === name
          ? `“${name}” restored`
          : `“${name}” restored as “${restored}”`);
      } catch {
        this.rowBusy[id] = false;
      }
    },

    async purge(id, name, isFolder) {
      if (!(await u.confirm({
        title: isFolder ? `Delete the folder “${name}” and everything inside it for good?` : `Delete “${name}” for good?`,
        detail: 'This cannot be undone.',
        action: 'Delete for good',
      }))) {
        return;
      }

      this.rowBusy[id] = true;
      try {
        await api('trash', `/projects/${this.slug}/trash/${id}`, 'DELETE');
        u.reload(`“${name}” deleted for good`);
      } catch {
        this.rowBusy[id] = false;
      }
    },

    async restoreSelected(ids = []) {
      if (ids.length === 0 || this.bulkBusy) {
        return;
      }

      this.bulkBusy = true;
      // An item goes to the top of the project while its folder is in the
      // trash, so the folder goes back first.
      const order = [...ids].sort((a, b) => depth(this.paths[a]) - depth(this.paths[b]));
      const { done, error } = await inTurn(order, id => api('trash', `/projects/${this.slug}/trash/${id}/restore`, 'POST'));
      this.bulkBusy = false;
      report('restored', done, ids.length, error);
    },

    async purgeSelected(ids = []) {
      if (ids.length === 0 || this.bulkBusy) {
        return;
      }

      if (!(await u.confirm({
        title: `Delete ${ids.length} selected ${ids.length === 1 ? 'item' : 'items'} for good?`,
        detail: 'This cannot be undone.',
        action: 'Delete for good',
      }))) {
        return;
      }

      this.bulkBusy = true;
      const { done, error } = await this.purgeAll(ids, this.paths);
      this.bulkBusy = false;
      report('deleted for good', done, ids.length, error);
    },

    // For a trash with more entries than the page lists. `newest` is when the
    // first listed entry was deleted: nobody confirmed what came after it.
    async emptyTrash(newest) {
      if (this.bulkBusy) {
        return;
      }

      if (!(await u.confirm({
        title: 'Delete everything in the trash for good?',
        detail: 'This includes older items that are not listed here. It cannot be undone.',
        action: 'Empty trash',
      }))) {
        return;
      }

      this.bulkBusy = true;
      const tried = new Set();
      let purged = 0;
      let failure;
      try {
        for (;;) {
          // Read every page before deleting, because a deletion moves the rest up.
          const paths = {};
          // eslint-disable-next-line no-await-in-loop
          for await (const entries of pages('trash', `/projects/${this.slug}/trash`)) {
            for (const { id, original_path, deleted_at } of entries) {
              // Skipping what was tried ends the loop when an entry cannot be deleted.
              if (!tried.has(id) && Date.parse(deleted_at) <= Date.parse(newest)) paths[id] = original_path;
            }
          }
          const ids = Object.keys(paths);
          if (ids.length === 0) {
            break;
          }
          // eslint-disable-next-line no-await-in-loop
          const { done, error } = await this.purgeAll(ids, paths);
          ids.forEach(id => tried.add(id));
          purged += done;
          failure ||= error;
        }
      } catch (error) {
        u.toastError(error);
        failure ||= error;
      }
      this.bulkBusy = false;
      report('deleted for good', purged, tried.size, failure);
    },

    // Purging a folder removes everything beneath it, so what is inside goes
    // first. The other way round its own request would be a 404.
    purgeAll(ids, paths) {
      const order = [...ids].sort((a, b) => depth(paths[b]) - depth(paths[a]));
      return inTurn(order, id => api('trash', `/projects/${this.slug}/trash/${id}`, 'DELETE'));
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('trashView', component);
}, { once: true });
