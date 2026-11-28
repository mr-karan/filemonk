import { api, API_PREFIX } from '../main.js';
import { membersMixin } from '../members.js';
import { previewMixin } from '../preview.js';
import { mixin } from '../lib.js';
import { shareMixin } from '../share.js';
import { preflightUpload, terminateUpload, uploadError, uploadFile, uploadStatusText } from '../upload.js';
import { forgetUpload, savedUploads, uploadEndpoint } from '../upload-recovery.js';
import * as u from '../utils.js';
import { publicShare } from './share.js';

// Uploads are sequential. A file manager's bottleneck is usually the link,
// not request concurrency, and one at a time keeps progress honest and the
// server's per-upload state simple.
function component(options) {
  const { surface, transport, basePath, folderIDs = [], slug, folderID, userID, canUpload, replaceTargets, canDelete = false, groups = [], memberRole, grantRole, shareExpiry, linksEnabled, ownerID = null } = options;
  const project = surface === 'project';
  const publicLink = surface === 'public';
  const resumable = transport === 'tus';
  const folderSet = new Set(folderIDs);
  const replaceByName = new Map(replaceTargets?.map(target => [target.name, target]));
  const features = publicLink ? publicShare(options) : previewMixin();
  const projectFeatures = project
    ? mixin(shareMixin({ slug, groups, defaultRole: grantRole, expiry: shareExpiry, linksEnabled }), membersMixin({ slug, ownerID, defaultRole: memberRole }))
    : {};
  const multipartPath = publicLink ? `${basePath}/upload` : `${basePath}/folders/${folderID}/files`;

  return mixin(features, projectFeatures, {
    canUpload,
    uploadScope: { slug, folderID, userID },

    isDragging: false,
    dragDepth: 0,

    uploads: [],
    isUploading: false,
    // Replacing keeps the previous version, so it is the safe default for
    // anyone allowed to delete; others get the non-destructive choice.
    uploadConflictPolicy: canDelete ? 'replace' : 'keep_both',

    folderName: '',
    renameTarget: { id: null, name: '', isFolder: false },

    expiryTarget: { id: null, name: '', isFolder: false },
    expiryForm: { days: '' },

    // Uploader suggestions for the search filter panel, fetched when the panel
    // first opens so plain folder views never run the query.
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
      if (!project) return;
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
      if (!project) return;
      window.removeEventListener('uploads:logout', this.onUploadLogout);
      window.removeEventListener('storage', this.onRecoveryRemoved);
      for (const upload of this.uploads) upload.controller?.abort();
    },

    // ===============
    // Drag and drop.
    // Counting enter/leave pairs avoids the flicker from dragleave firing as
    // the pointer crosses child elements. This must hang off dragenter:
    // dragover repeats many times a second and would never balance out.
    onDragEnter(e) {
      if (!e.dataTransfer?.types?.includes('Files')) {
        return;
      }
      e.preventDefault();
      if (!this.canUpload) {
        return;
      }
      this.dragDepth += 1;
      this.isDragging = true;
    },

    onDragOver(e) {
      if (!e.dataTransfer?.types?.includes('Files')) {
        return;
      }
      // A file drop must not navigate the browser, even when this role cannot
      // upload. Uploaders still get the same drop target and behavior.
      e.preventDefault();
      if (this.canUpload) {
        e.dataTransfer.dropEffect = 'copy';
      }
    },

    onDragLeave() {
      this.dragDepth = Math.max(0, this.dragDepth - 1);
      if (this.dragDepth === 0) {
        this.isDragging = false;
      }
    },

    onDrop(e) {
      this.dragDepth = 0;
      this.isDragging = false;
      if (!e.dataTransfer?.types?.includes('Files')) {
        return;
      }
      e.preventDefault();
      if (!this.canUpload) {
        return;
      }
      this.enqueue([...(e.dataTransfer.files || [])]);
    },

    // ===============
    // Uploads.
    enqueue(files) {
      if (files.length === 0) {
        return;
      }

      files.forEach((file) => {
        const preflight = preflightUpload(file);
        this.uploads.push({
          id: `${file.name}-${file.size}-${this.uploads.length}`,
          name: file.name,
          file,
          progress: 0,
          state: preflight.allowed ? 'queued' : 'error',
          statusText: preflight.allowed ? (publicLink ? 'Waiting' : 'Queued') : preflight.statusText,
          preflightError: !preflight.allowed,
          controller: null,
          record: null,
          conflictPolicy: '',
        });
      });

      if (!this.isUploading) {
        this.drain();
      }
    },

    async drain() {
      this.isUploading = true;

      let uploaded = 0;
      let failed = 0;
      let hasConflictOutcome = false;
      let skipped = 0;
      let firstError = null;

      for (const up of this.uploads) {
        if (up.state !== 'queued') {
          continue;
        }

        up.state = 'uploading';
        up.statusText = resumable ? 'Checking file…' : publicLink ? 'Sending…' : 'Uploading…';
        up.controller = new AbortController();

        try {
          const result = await this.sendUpload(up);
          if (!resumable) {
            up.state = 'done';
            up.statusText = publicLink ? 'Sent' : 'Uploaded';
            uploaded += 1;
            continue;
          }

          up.state = result.outcome === 'skipped' ? 'skipped' : 'done';
          up.statusText = result.outcome === 'skipped' ? 'Skipped, name already exists' : `Uploaded as ${result.name}`;
          hasConflictOutcome ||= result.outcome === 'skipped' || result.name !== up.name;
          if (result.outcome === 'skipped') skipped += 1;
          if (result.outcome !== 'skipped') uploaded += 1;
        } catch (err) {
          if (err.code === 'upload_session_gone') up.record = null;
          up.state = up.record ? 'paused' : 'error';
          up.statusText = up.controller.signal.aborted ? 'Paused. Reselect the original file to resume.' : uploadStatusText(err);
          if (up.cancelRequested) {
            await this.cancelUpload(up);
          } else {
            failed += 1;
            firstError = firstError || err;
          }
        } finally {
          up.controller = null;
          up.file = null;
        }
      }

      this.isUploading = false;

      if (publicLink) {
        const rejected = this.uploads.filter(up => up.preflightError).length;
        if (failed + rejected === 0) {
          u.toast('Files sent');
        } else if (uploaded > 0) {
          u.toast(`Sent ${uploaded}, ${failed + rejected} failed`, 'warning');
        } else {
          const preflight = this.uploads.find(up => up.preflightError);
          const error = firstError || Object.assign(new Error(preflight.statusText.replace(/^Not uploaded · /, '')), { status: 415 });
          u.toastError(error);
        }
        return;
      }

      // Only reload once the whole batch settles, so the list doesn't churn
      // mid-transfer. Failures stay on screen with their reason.
      if (uploaded > 0 && failed === 0 && !hasConflictOutcome) {
        u.reload(`Uploaded ${uploaded === 1 ? '1 file' : `${uploaded} files`}`);
      } else if (hasConflictOutcome && failed === 0) {
        u.toast(`Uploaded ${uploaded}, skipped ${skipped}. Refresh the listing to see new files.`);
      } else if (uploaded > 0) {
        u.toast(`Uploaded ${uploaded}, ${failed} failed`, 'warning');
      } else if (failed > 0) {
        // Nothing made it: say so out loud, with the server's reason. The
        // queue keeps the per-file detail.
        u.toastError(firstError);
      }
    },

    async sendUpload(up) {
      if (!resumable) {
        const body = new FormData();
        body.set('file', up.file);
        return u.request(`${API_PREFIX}${multipartPath}`, {
          method: 'POST', body, headers: this.shareHeaders, signal: up.controller.signal,
        }, {
          parseError: uploadError,
          fallback: publicLink ? 'Could not send this file' : 'Upload failed',
        });
      }
      // eslint-disable-next-line no-await-in-loop -- deliberately serial.
      const metadata = { folder_id: folderID, conflict_policy: up.record?.conflictPolicy || up.conflictPolicy || this.uploadConflictPolicy };
      if (metadata.conflict_policy === 'replace' && !up.record) {
        const target = replaceByName.get(up.name);
        if (target) {
          metadata.replace_file_id = target.fileID;
          metadata.expected_revision_id = target.revisionID;
        } else { metadata.conflict_policy = 'error'; }
      }
      return uploadFile({
        endpoint: uploadEndpoint(slug),
        scope: this.uploadScope,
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

    },

    clearFinished() {
      this.uploads = this.uploads.filter((up) => ['uploading', 'queued', 'paused'].includes(up.state));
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
      this.drain();
    },

    // ===============
    // Folders.
    openNewFolder() {
      this.folderName = '';
      this.$refs.folderDialog.showModal();
    },

    async submitNewFolder() {
      const path = project ? `${basePath}/folders` : `${basePath}/folders/${folderID}/folders`;
      const body = project ? { name: this.folderName, parent_id: folderID } : { name: this.folderName };
      await api('folders', path, 'POST', body);
      this.$refs.folderDialog.close();
      u.reload(`Folder “${this.folderName}” created`);
    },

    // ===============
    // Rename.
    openRename(id, name, isFolder) {
      this.renameTarget = { id, name, isFolder };
      this.$refs.renameDialog.showModal();
    },

    async submitRename() {
      const { id, name, isFolder } = this.renameTarget;
      const path = isFolder ? 'folders' : 'files';

      await api('rename', `${basePath}/${path}/${id}${project ? '/name' : ''}`, 'PATCH', { name });
      this.$refs.renameDialog.close();
      u.reload('Renamed');
    },

    // ===============
    // Expiry. A folder carries a default lifetime in days for future
    // uploads; a file carries an absolute moment it will be deleted.
    openExpiry(id, name, isFolder, ttlDays, expiresAt) {
      this.expiryTarget = { id, name, isFolder, expiresAt: expiresAt || '' };
      this.expiryForm = {
        // Folder lifetimes are day counts. A file keeps its exact absolute
        // expiry until the user explicitly chooses another option or clears it.
        days: isFolder ? (ttlDays ? String(ttlDays) : '') : (expiresAt ? 'current' : ''),
        originalExpiresAt: expiresAt || '',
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
        if (selected === 'current' && this.expiryForm.originalExpiresAt) {
          body = { expires_at: this.expiryForm.originalExpiresAt };
        } else if (days) {
          const at = new Date();
          at.setDate(at.getDate() + days);
          body = { expires_at: at.toISOString() };
        }
        await api('expiry', `${basePath}/files/${id}/metadata`, 'PATCH', body);
      }

      this.$refs.expiryDialog.close();
      u.reload(selected === 'current' || days ? 'Lifetime updated' : 'Lifetime removed');
    },

    // ===============
    // Delete.
    async remove(id, name, isFolder) {
      const nameToDelete = isFolder ? `the folder “${name}” and everything inside it` : `“${name}”`;
      const recovery = project
        ? 'You can restore it from the trash.'
        : 'It will move to trash, where a project admin can restore or permanently delete it.';
      const warning = `Delete ${nameToDelete}? ${recovery}`;
      if (!(await u.confirm(warning, 'Delete'))) {
        return;
      }

      await api('delete', `${basePath}/${isFolder ? 'folders' : 'files'}/${id}`, 'DELETE');
      u.reload(`${isFolder ? 'Folder' : 'File'} ${project ? 'moved to trash' : 'deleted'}`);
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
  });
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('folderView', (opts) => component(opts));
}, { once: true });
