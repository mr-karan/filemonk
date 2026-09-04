import { api, urls } from '../main.js';
import { register as registerTable } from '../table.js';
import { membersMixin } from '../members.js';
import { previewMixin } from '../preview.js';
import { mixin, shareMixin } from '../share.js';
import { preflightUpload, uploadAccept, uploadFile, uploadPolicy, uploadPolicyLabel, uploadStatusText } from '../upload.js';
import * as u from '../utils.js';

// Uploads are sequential. A file manager's bottleneck is usually the link,
// not request concurrency, and one at a time keeps progress honest and the
// server's per-upload state simple.
function component({ slug, folderID, canUpload, groups = [], projectRoles = [], shareRoles = [], ownerID = null }) {
  // mixin(), not spread: spreading would freeze the share manager's computed
  // properties at their construction-time values.
  return mixin(shareMixin({ slug, groups, roles: shareRoles }), previewMixin(), membersMixin({ slug, ownerID, roles: projectRoles }), {
    slug,
    folderID,
    canUpload,
    uploadPolicy: uploadPolicy(),

    isDragging: false,
    dragDepth: 0,

    uploads: [],
    isUploading: false,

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


    init() {
      // Bulk delete is dispatched from the selection toolbar, which lives in
      // a nested x-data scope.
      this.$el.addEventListener('bulk-delete', (e) => this.removeMany(e.detail.ids));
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
      let firstError = null;

      for (const up of this.uploads) {
        if (up.state !== 'queued') {
          continue;
        }

        up.state = 'uploading';
        up.statusText = 'Uploading…';
        up.controller = new AbortController();

        try {
          // eslint-disable-next-line no-await-in-loop -- deliberately serial.
          await uploadFile({
            endpoint: `${urls.api}/projects/${this.slug}/upload`,
            file: up.file,
            metadata: { folder_id: this.folderID },
            signal: up.controller.signal,
            onProgress: (pct) => {
              up.progress = pct;
              up.statusText = `${pct}%`;
            },
          });

          up.state = 'done';
          up.statusText = 'Uploaded';
          uploaded += 1;
        } catch (err) {
          up.state = err?.code === 'upload_cancelled' ? 'cancelled' : 'error';
          up.statusText = uploadStatusText(err);
          if (up.state === 'error') {
            failed += 1;
            firstError = firstError || err;
          }
        } finally {
          up.controller = null;
        }
      }

      this.isUploading = false;

      // Only reload once the whole batch settles, so the list doesn't churn
      // mid-transfer. Failures stay on screen with their reason.
      if (uploaded > 0 && failed === 0) {
        u.reload(`Uploaded ${uploaded === 1 ? '1 file' : `${uploaded} files`}`);
      } else if (uploaded > 0) {
        u.toast(`Uploaded ${uploaded}, ${failed} failed`, 'warning');
      } else if (failed > 0) {
        // Nothing made it: say so out loud, with the server's reason. The
        // queue keeps the per-file detail.
        u.toastError(firstError);
      }
    },

    clearFinished() {
      this.uploads = this.uploads.filter((up) => up.state === 'uploading' || up.state === 'queued');
    },

    cancelUpload(up) {
      if (up.state === 'uploading') {
        up.controller?.abort();
      } else if (up.state === 'queued') {
        up.state = 'cancelled';
        up.statusText = 'Cancelled';
      }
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
