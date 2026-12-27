import { api } from '../main.js';
import { entrySelection } from '../entry-selection.js';
import { moveEntries } from '../move.js';
import { folderUpload } from '../folder-upload.js';
import { membersMixin } from '../members.js';
import { previewMixin } from '../preview.js';
import { mixin } from '../lib.js';
import { shareMixin } from '../share.js';
import { chunkSize, preflightUpload, terminateUpload, uploadFile, uploadStatusText } from '../upload.js';
import { forgetUpload, savedUploads, uploadEndpoint } from '../upload-recovery.js';
import { multipartUpload, uploadQueue } from '../upload-queue.js';
import * as u from '../utils.js';
import { watchMixin } from '../watch.js';

function folderActions({ basePath, createFolder, rename, recovery, removed }) {
  return mixin(previewMixin(), entrySelection(basePath), watchMixin(), {
    folderName: '',
    renameTarget: { id: null, name: '', isFolder: false },

    openNewFolder() {
      this.folderName = '';
      this.$refs.folderDialog.showModal();
    },

    async submitNewFolder() {
      await createFolder(this.folderName);
      this.$refs.folderDialog.close();
      u.reload(`Folder “${this.folderName}” created`);
    },

    openRename(id, name, isFolder) {
      this.renameTarget = { id, name, isFolder };
      this.$refs.renameDialog.showModal();
    },

    async submitRename() {
      const { id, name, isFolder } = this.renameTarget;
      await rename(isFolder ? 'folders' : 'files', id, name);
      this.$refs.renameDialog.close();
      u.reload('Renamed');
    },

    async remove(id, name, isFolder) {
      const nameToDelete = isFolder ? `the folder “${name}” and everything inside it` : `“${name}”`;
      if (!(await u.confirm({ title: `Delete ${nameToDelete}?`, detail: recovery, action: 'Delete' }))) {
        return;
      }

      await api('delete', `${basePath}/${isFolder ? 'folders' : 'files'}/${id}`, 'DELETE');
      u.reload(`${isFolder ? 'Folder' : 'File'} ${removed}`);
    },

  });
}

function projectFolderView({
  basePath, folderIDs, rootID, slug, folderID, userID, canUpload, canCreateFolders, canDelete,
  groups, memberRole, grantRole, shareExpiry, linksEnabled, ownerID, maxTTLDays = 0,
}) {
  const folderSet = new Set(folderIDs);

  // Ask once per batch, and only when a name is taken. The listing is read
  // again because someone else may have added a file since the page loaded. A
  // name that moves between two pages meanwhile is still refused by the server.
  // A folder upload creates its folders after the answer, so Cancel leaves
  // nothing behind.
  async function resolveConflicts(entries, createFolders) {
    const unfinished = () => this.uploads.filter(up => ['queued', 'uploading'].includes(up.state))
      .map(up => `${up.folderID || folderID}/${up.fileName}`);
    try {
      // An upload can finish after the server read the listing and before the
      // listing arrives, so the names are taken on both sides of the request.
      const queued = new Set(unfinished());
      const listings = new Map();
      for (const destination of new Set(entries.map(entry => entry.folderID || (entry.newFolder ? null : folderID)))) {
        if (!destination) continue;
        const listing = { files: new Map(), folders: new Set() };
        const limit = 1000;
        let offset = 0;
        let total;
        do {
          const page = await api('uploadTargets', `${basePath}/folders/${destination}?limit=${limit}&offset=${offset}`, 'GET', null, { silent: true });
          for (const file of page.files) listing.files.set(file.name, file);
          for (const folder of page.folders) listing.folders.add(folder.name);
          total = page.total;
          offset += limit;
        } while (offset < total);
        listings.set(destination, listing);
      }
      for (const key of unfinished()) queued.add(key);
      let checked = entries.map(entry => {
        const { name } = entry.file;
        const destination = entry.folderID || folderID;
        const listing = entry.newFolder ? null : listings.get(destination);
        if (!listing || !preflightUpload(entry.file).allowed) return entry;
        // A folder cannot be replaced by a file, and neither can a file that
        // is still on its way.
        const key = `${destination}/${name}`;
        if (listing.folders.has(name) || queued.has(key)) return { ...entry, conflictPolicy: 'keep_both' };
        queued.add(key);
        return { ...entry, target: listing.files.get(name) };
      });
      const names = checked.filter(entry => entry.target).map(entry => entry.file.name);
      if (names.length) {
        const conflictPolicy = await this.askConflict(names, checked.length);
        if (!conflictPolicy) return [];
        checked = checked.map(entry => (entry.target ? { ...entry, conflictPolicy } : entry));
      }
      return createFolders ? await createFolders(checked) : checked;
    } catch (err) {
      u.toastError(err);
      return [];
    }
  }

  // One file must finish before the next starts where they could compete for a
  // name: the same name twice, or a numbered copy beside a file that must keep
  // its own name. A file of several chunks uploads alone.
  function canOverlap(up, other) {
    if (Math.max(up.file.size, other.file.size) > chunkSize()) return false;
    if ((up.folderID || folderID) !== (other.folderID || folderID)) return true;
    const keepsBoth = ({ record, conflictPolicy }) => (record?.conflictPolicy || conflictPolicy) === 'keep_both';
    return up.fileName !== other.fileName && keepsBoth(up) === keepsBoth(other);
  }

  return mixin(
    folderActions({
      basePath,
      createFolder: name => api('folders', `${basePath}/folders`, 'POST', { name, parent_id: folderID }),
      rename: (kind, id, name) => api('rename', `${basePath}/${kind}/${id}/name`, 'PATCH', { name }),
      recovery: 'You can restore it from the trash.',
      removed: 'moved to trash',
    }),
    moveEntries(basePath, folderSet, rootID),
    shareMixin({ slug, groups, defaultRole: grantRole, expiry: shareExpiry, linksEnabled }),
    membersMixin({ slug, ownerID, defaultRole: memberRole }),
    uploadQueue({ canUpload, working: 'Checking file…', prepare: resolveConflicts, canOverlap, onBatchSettled: refreshAfterUpload }),
    folderUpload({ basePath, folderID, canCreateFolders, enabled: canUpload }),
    {
      uploadScope: { slug, folderID, userID },
      uploadTTL: '',
      conflict: { title: '', others: '', policy: canDelete ? 'replace' : 'keep_both', answer: null },
      expiryTarget: { id: null, name: '', isFolder: false },
      expiryForm: { days: '' },

      async saveProjectLifetime(event) {
        const days = new FormData(event.currentTarget).get('days');
        await api('projectLifetime', basePath, 'PATCH', { default_ttl_days: days === '' ? null : Number(days) });
        u.reload('Project settings saved');
      },

      pickFiles(ttlDays = '') {
        this.uploadTTL = ttlDays;
        this.$refs.fileInput.click();
      },

      askConflict(names, total) {
        const others = total - names.length;
        this.conflict.title = names.length === 1 ? `“${names[0]}” already exists` : `${names.length} files already exist`;
        this.conflict.others = others ? `The other ${others === 1 ? 'file uploads' : `${others} files upload`} as usual.` : '';
        this.$refs.conflictDialog.returnValue = '';
        this.$refs.conflictDialog.showModal();
        return new Promise(resolve => { this.conflict.answer = resolve; });
      },

      answerConflict(policy) {
        this.conflict.answer?.(policy);
        this.conflict.answer = null;
      },

      searchUploaders: [],
      searchUploadersLoaded: false,
      async openFilters() {
        this.$refs.filterDialog.showModal();
        if (this.searchUploadersLoaded) return;
        this.searchUploadersLoaded = true;
        try {
          const uploaders = await api('uploaders', `${basePath}/search/uploaders`, 'GET', null, { silent: true });
          const chosen = new URLSearchParams(window.location.search).get('uploader');
          this.searchUploaders = uploaders.filter(person => person.id !== chosen);
        } catch {
          this.searchUploadersLoaded = false;
        }
      },

      // Closing the dialog drops its edits. The fields belong to the search form,
      // which would otherwise send them with the next search.
      discardFilters() {
        const form = document.getElementById('project-search-form');
        const query = form.elements.q.value;
        form.reset();
        form.elements.q.value = query;
      },

      init() {
        this.onUploadLogout = () => {
          for (const upload of this.uploads) upload.controller?.abort();
        };
        window.addEventListener('uploads:logout', this.onUploadLogout);
        this.onRecoveryRemoved = event => {
          if (event.newValue !== null) return;
          for (const upload of this.uploads) {
            if (upload.record?.key === event.key || event.key === null) upload.controller?.abort();
          }
        };
        window.addEventListener('storage', this.onRecoveryRemoved);
        if (this.canUpload) {
          this.uploads = savedUploads(this.uploadScope).map(record => ({
            id: record.key, name: record.name, fileName: record.name, record, file: null, progress: 0,
            destinationName: typeof record.destinationName === 'string' ? record.destinationName : record.name,
            state: 'paused', statusText: 'Interrupted. Reselect the original file to resume.', controller: null,
          }));
        }
        // Bulk delete is dispatched from the selection toolbar, which lives in
        // a nested x-data scope.
        this.$el.addEventListener('bulk-delete', (e) => this.removeMany(e.detail.ids));
      },

      destroy() {
        window.removeEventListener('uploads:logout', this.onUploadLogout);
        window.removeEventListener('storage', this.onRecoveryRemoved);
        for (const upload of this.uploads) upload.controller?.abort();
      },

      async sendUpload(up) {
        const destination = up.folderID || folderID;
        const scope = { ...this.uploadScope, folderID: destination };
        const metadata = { folder_id: destination, conflict_policy: up.record?.conflictPolicy || up.conflictPolicy || 'error' };
        if (up.ttlDays) metadata.ttl_days = up.ttlDays;
        if (metadata.conflict_policy === 'replace' && !up.record) {
          metadata.replace_file_id = up.target.id;
          metadata.expected_revision_id = up.target.revision_id;
        }
        const result = await uploadFile({
          endpoint: uploadEndpoint(slug),
          scope,
          resume: up.record,
          file: up.file,
          metadata,
          onName: name => { up.destinationName = name; },
          signal: up.controller.signal,
          onSession: (record, persisted) => {
            up.record = record;
            if (!persisted) u.toast('Keep this page open. This upload cannot resume if you close it.', 'warning');
          },
          onProgress: (pct) => {
            up.progress = pct;
            up.statusText = `${pct}%`;
          },
        });
        if (result.outcome === 'skipped') {
          return { state: 'skipped', statusText: 'Skipped, name already exists' };
        }
        return { state: 'done', statusText: `Uploaded as ${result.name}`, renamed: result.name !== up.file.name };
      },

      async cancelUpload(up) {
        if (up.state === 'uploading') {
          up.cancelRequested = true;
          up.controller?.abort();
          return;
        }
        try {
          if (up.record) {
            await navigator.locks.request(up.record.key, { ifAvailable: true }, async lock => {
              if (!lock) throw new Error('This upload is active in another tab.');
              await terminateUpload(up.record.location);
              forgetUpload(up.record);
            });
          }
          up.state = 'cancelled';
          up.statusText = 'Cancelled';
          up.record = null;
        } catch (err) {
          up.state = 'paused';
          up.statusText = uploadStatusText(err);
        } finally {
          up.cancelRequested = false;
        }
      },

      resumeUpload(up, file) {
        if (!file || this.isUploading) return;
        up.file = file;
        up.state = 'queued';
        up.statusText = 'Queued';
        this.pendingUploads.push(up);
        this.drain();
      },

      // Expiry. A folder carries a default lifetime in days for future
      // uploads; a file carries an absolute moment it will be deleted.
      openExpiry(id, name, isFolder, ttlDays, expiresAt, canKeepExpiry) {
        const folderDays = maxTTLDays && ttlDays > maxTTLDays ? maxTTLDays : ttlDays;
        const customDays = maxTTLDays && folderDays && folderDays !== maxTTLDays &&
          ![1, 7, 30, 90, 365].includes(folderDays) ? String(folderDays) : '';
        this.expiryTarget = { id, name, isFolder, expiresAt, canKeepExpiry, customDays };
        this.expiryForm = {
          days: isFolder ? String(folderDays || '') :
            (canKeepExpiry ? 'current' : String(maxTTLDays || '')),
        };
        this.$refs.expiryDialog.showModal();
      },

      currentExpiryLabel() {
        if (!this.expiryTarget.expiresAt) {
          return '';
        }
        const date = new Date(this.expiryTarget.expiresAt);
        return Number.isNaN(date.getTime()) ? this.expiryTarget.expiresAt : date.toLocaleString('en-GB', { dateStyle: 'medium', timeStyle: 'short' });
      },

      async submitExpiry() {
        const { id, isFolder } = this.expiryTarget;
        const selected = this.expiryForm.days;
        const days = selected && selected !== 'current' ? Number(selected) : null;

        if (isFolder) {
          await api('expiry', `${basePath}/folders/${id}/retention`, 'PATCH',
            days ? { default_ttl_days: days } : { clear_ttl: true });
        } else {
          let body = { clear_ttl: true };
          if (selected === 'current') {
            body = { expires_at: this.expiryTarget.expiresAt };
          } else if (days) {
            body = { ttl_days: days };
          }
          await api('expiry', `${basePath}/files/${id}/metadata`, 'PATCH', body);
        }

        this.$refs.expiryDialog.close();
        u.reload(selected === 'current' || days || maxTTLDays ? 'Lifetime updated' : 'Lifetime removed');
      },

      async removeMany(ids) {
        if (ids.length === 0) {
          return;
        }

        const label = ids.length === 1 ? '1 item' : `${ids.length} items`;
        if (!(await u.confirm({ title: `Delete ${label}?`, detail: `You can restore ${ids.length === 1 ? 'it' : 'them'} from the trash.`, action: 'Delete' }))) {
          return;
        }

        // Every delete waits for the same project lock on the server, so
        // sending them together would only hold a connection for each.
        let failed = 0;
        for (const id of ids) {
          try {
            await api('delete', `${basePath}/${folderSet.has(id) ? 'folders' : 'files'}/${id}`, 'DELETE');
          } catch {
            failed += 1;
          }
        }
        if (failed === 0) {
          u.reload(`Deleted ${label}`);
        } else {
          u.reload(`Deleted ${ids.length - failed} of ${ids.length}; ${failed} failed`, 'warning');
        }
      },
    },
  );
}

function sharedFolderView({ basePath, folderID, canUpload }) {
  return mixin(
    folderActions({
      basePath,
      createFolder: name => api('folders', `${basePath}/folders/${folderID}/folders`, 'POST', { name }),
      rename: (kind, id, name) => api('rename', `${basePath}/${kind}/${id}`, 'PATCH', { name }),
      recovery: 'It will move to trash, where a project admin can restore or permanently delete it.',
      removed: 'deleted',
    }),
    uploadQueue({ canUpload, working: 'Uploading…', onBatchSettled: refreshAfterUpload }),
    {
      sendUpload: up => multipartUpload(`${basePath}/folders/${folderID}/files`, up, {}, 'Uploaded', 'Upload failed'),
    },
  );
}

function refreshAfterUpload({ uploaded, failed, skipped, renamed, firstError }) {
  if (uploaded > 0 && failed === 0 && !renamed && skipped === 0) {
    u.reload(`Uploaded ${uploaded === 1 ? '1 file' : `${uploaded} files`}`);
  } else if (failed === 0 && (renamed || skipped > 0)) {
    u.toast(`Uploaded ${uploaded}${skipped ? `, skipped ${skipped}` : ''}. Refresh to see the new files.`);
  } else if (uploaded > 0) {
    u.toast(`Uploaded ${uploaded}, ${failed} failed`, 'warning');
  } else if (failed > 0) {
    u.toastError(firstError);
  }
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('projectFolderView', projectFolderView);
  window.Alpine.data('sharedFolderView', sharedFolderView);
}, { once: true });
