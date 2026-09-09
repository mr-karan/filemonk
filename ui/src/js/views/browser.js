import { api } from '../main.js';
import { register as registerTable } from '../table.js';
import { membersMixin } from '../members.js';
import { previewMixin } from '../preview.js';
import { mixin, shareMixin } from '../share.js';
import { preflightUpload, terminateUpload, uploadAccept, uploadFile, uploadPolicy, uploadPolicyLabel, uploadStatusText } from '../upload.js';
import { forgetUpload, savedUploads, uploadEndpoint } from '../upload-recovery.js';
import * as u from '../utils.js';

// Uploads are sequential. A file manager's bottleneck is usually the link,
// not request concurrency, and one at a time keeps progress honest and the
// server's per-upload state simple.
function component({ slug, folderID, userID, canUpload, canDelete = false, groups = [], projectRoles = [], shareRoles = [], ownerID = null }) {
  // mixin(), not spread: spreading would freeze the share manager's computed
  // properties at their construction-time values.
  return mixin(shareMixin({ slug, groups, roles: shareRoles }), previewMixin(), membersMixin({ slug, ownerID, roles: projectRoles }), {
    slug,
    folderID,
    canUpload,
    uploadScope: { slug, folderID, userID },
    uploadPolicy: uploadPolicy(),

    isDragging: false,
    dragDepth: 0,

    uploads: [],
    isUploading: false,
    // Replacing keeps the previous version, so it is the safe default for
    // anyone allowed to delete; others get the non-destructive choice.
    uploadConflictPolicy: canDelete ? 'replace' : 'keep_both',

    get uploadAccept() {
      return uploadAccept(this.uploadPolicy);
    },

    get hasUploadPolicy() {
      return this.uploadPolicy.allowedExtensions.length > 0;
    },

    get uploadPolicyHint() {
      return uploadPolicyLabel(this.uploadPolicy);
    },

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
        this.searchUploaders = await api('uploaders', `/projects/${this.slug}/search/uploaders`, 'GET', null, { silent: true });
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
        const preflight = preflightUpload(file, this.uploadPolicy);
        this.uploads.push({
          id: `${file.name}-${file.size}-${this.uploads.length}`,
          name: file.name,
          file,
          progress: 0,
          state: preflight.allowed ? 'queued' : 'error',
          statusText: preflight.allowed ? 'Queued' : preflight.statusText,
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
        up.statusText = 'Checking file…';
        up.controller = new AbortController();

        try {
          // eslint-disable-next-line no-await-in-loop -- deliberately serial.
          const metadata = { folder_id: this.folderID, conflict_policy: up.record?.conflictPolicy || up.conflictPolicy || this.uploadConflictPolicy };
          if (metadata.conflict_policy === 'replace' && !up.record) {
            const target = Array.from(document.querySelectorAll('tr[data-kind="file"]')).find(row => row.dataset.name === up.name && row.dataset.folderId === this.folderID);
            if (target) {
              metadata.replace_file_id = target.dataset.fileId;
              metadata.expected_revision_id = target.dataset.revisionId;
            } else { metadata.conflict_policy = 'error'; }
          }
          const result = await uploadFile({
            endpoint: uploadEndpoint(this.slug),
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
      await api('folders', `/projects/${this.slug}/folders`, 'POST', {
        name: this.folderName,
        parent_id: this.folderID,
      });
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

      await api('rename', `/projects/${this.slug}/${path}/${id}/name`, 'PATCH', { name });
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
        await api('expiry', `/projects/${this.slug}/folders/${id}/retention`, 'PATCH',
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
        await api('expiry', `/projects/${this.slug}/files/${id}/metadata`, 'PATCH', body);
      }

      this.$refs.expiryDialog.close();
      u.reload(selected === 'current' || days ? 'Lifetime updated' : 'Lifetime removed');
    },

    // ===============
    // Delete.
    async remove(id, name, isFolder) {
      const what = isFolder ? 'folder' : 'file';
      // Deleting moves to the trash now, so the warning no longer says this
      // cannot be undone — it says where the thing went, which is what the
      // person needs to know to get it back.
      const warning = isFolder
        ? `Delete the folder “${name}” and everything inside it? You can restore it from the trash.`
        : `Delete “${name}”? You can restore it from the trash.`;

      if (!(await u.confirm(warning, 'Delete'))) {
        return;
      }

      await api('delete', `/projects/${this.slug}/${isFolder ? 'folders' : 'files'}/${id}`, 'DELETE');
      u.reload(`${what[0].toUpperCase()}${what.slice(1)} moved to trash`);
    },

    async removeMany(ids) {
      if (ids.length === 0) {
        return;
      }

      const label = ids.length === 1 ? '1 item' : `${ids.length} items`;
      if (!(await u.confirm(`Delete ${label}? You can restore them from the trash.`, 'Delete'))) {
        return;
      }

      // The checkbox carries the kind so a mixed selection routes correctly.
      const targets = ids.map((id) => {
        const box = this.$el.querySelector(`input[name="id"][value="${id}"]`);
        return { id, isFolder: box?.dataset.kind === 'folder' };
      });

      const results = await Promise.allSettled(targets.map(({ id, isFolder }) => api(
        'delete',
        `/projects/${this.slug}/${isFolder ? 'folders' : 'files'}/${id}`,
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
  registerTable(window.Alpine);
  window.Alpine.data('browserView', (opts) => component(opts));
}, { once: true });
