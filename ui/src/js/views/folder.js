import { api } from '../main.js';
import { entrySelection } from '../entry-selection.js';
import { moveEntries } from '../move.js';
import { folderUpload } from '../folder-upload.js';
import { membersMixin } from '../members.js';
import { previewMixin } from '../preview.js';
import { mixin } from '../lib.js';
import { shareMixin } from '../share.js';
import { terminateUpload, uploadFile, uploadStatusText } from '../upload.js';
import { forgetUpload, savedUploads, uploadEndpoint } from '../upload-recovery.js';
import { multipartUpload, uploadQueue } from '../upload-queue.js';
import * as u from '../utils.js';

function folderActions({ basePath, createFolder, rename, recovery, removed }) {
  return mixin(previewMixin(), entrySelection(basePath), {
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
      const warning = `Delete ${nameToDelete}? ${recovery}`;
      if (!(await u.confirm(warning, 'Delete'))) {
        return;
      }

      await api('delete', `${basePath}/${isFolder ? 'folders' : 'files'}/${id}`, 'DELETE');
      u.reload(`${isFolder ? 'Folder' : 'File'} ${removed}`);
    },

  });
}

function projectFolderView({
  basePath, folderIDs, slug, folderID, userID, canUpload, canCreateFolders, replaceTargets, canDelete,
  groups, memberRole, grantRole, shareExpiry, linksEnabled, ownerID, maxTTLDays = 0,
}) {
  const folderSet = new Set(folderIDs);
  const targetsByFolder = new Map([[folderID, new Map(replaceTargets?.map(target => [target.name, target]))]]);
  return mixin(
    folderActions({
      basePath,
      createFolder: name => api('folders', `${basePath}/folders`, 'POST', { name, parent_id: folderID }),
      rename: (kind, id, name) => api('rename', `${basePath}/${kind}/${id}/name`, 'PATCH', { name }),
      recovery: 'You can restore it from the trash.',
      removed: 'moved to trash',
    }),
    moveEntries(basePath, folderSet),
    shareMixin({ slug, groups, defaultRole: grantRole, expiry: shareExpiry, linksEnabled }),
    membersMixin({ slug, ownerID, defaultRole: memberRole }),
    uploadQueue({ canUpload, working: 'Checking file…', onBatchSettled: refreshAfterUpload }),
    folderUpload({ basePath, folderID, canCreateFolders, enabled: canUpload }),
    {
      uploadScope: { slug, folderID, userID },
      // Replacing keeps the previous version when the caller can delete files.
      uploadConflictPolicy: canDelete ? 'replace' : 'keep_both',
      expiryTarget: { id: null, name: '', isFolder: false },
      expiryForm: { days: '' },

      async saveProjectLifetime(event) {
        const days = new FormData(event.currentTarget).get('days');
        await api('projectLifetime', basePath, 'PATCH', { default_ttl_days: days === '' ? null : Number(days) });
        u.reload('Project settings saved');
      },

      searchUploaders: [],
      searchUploadersLoaded: false,
      async loadSearchUploaders(open) {
        if (!open || this.searchUploadersLoaded) return;
        this.searchUploadersLoaded = true;
        try {
          this.searchUploaders = await api('uploaders', `${basePath}/search/uploaders`, 'GET', null, { silent: true });
        } catch {
          this.searchUploadersLoaded = false;
        }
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
            id: record.key, name: record.name, record, file: null, progress: 0,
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
        const metadata = { folder_id: destination, conflict_policy: up.record?.conflictPolicy || up.conflictPolicy || this.uploadConflictPolicy };
        if (up.ttlDays) metadata.ttl_days = up.ttlDays;
        if (metadata.conflict_policy === 'replace' && !up.record) {
          if (!targetsByFolder.has(destination)) {
            const listing = await api('uploadTargets', `${basePath}/folders/${destination}`, 'GET', null, { silent: true });
            const targets = (listing.files || []).map(file => [file.name, { fileID: file.id, revisionID: file.revision_id }]);
            targetsByFolder.set(destination, new Map(targets));
          }
          const target = targetsByFolder.get(destination).get(up.file.name);
          if (target) {
            metadata.replace_file_id = target.fileID;
            metadata.expected_revision_id = target.revisionID;
          } else { metadata.conflict_policy = 'error'; }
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
            if (!persisted) u.toast('Browser storage is unavailable. Keep this page open to resume this upload.', 'warning');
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
        return Number.isNaN(date.getTime()) ? this.expiryTarget.expiresAt : date.toLocaleString();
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
        if (!(await u.confirm(`Delete ${label}? You can restore them from the trash.`, 'Delete'))) {
          return;
        }

        const results = await Promise.allSettled(ids.map(id => api(
          'delete',
          `${basePath}/${folderSet.has(id) ? 'folders' : 'files'}/${id}`,
          'DELETE',
        )));

        const failed = results.filter((res) => res.status === 'rejected').length;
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
    u.toast(`Uploaded ${uploaded}, skipped ${skipped}. Refresh the listing to see new files.`);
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
