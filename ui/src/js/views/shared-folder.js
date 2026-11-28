import { api, API_PREFIX } from '../main.js';
import { previewMixin } from '../preview.js';
import { mixin } from '../lib.js';
import { preflightUpload, uploadAccept, uploadError, uploadPolicy, uploadPolicyLabel, uploadStatusText } from '../upload.js';
import * as u from '../utils.js';

// The shared folder page. Same shape as the browser view, against the shared
// endpoints: a grantee is not a project member, so /projects/{slug}/… is closed
// to them and every call here goes through /shared/…, which authorises from
// the grant.
//
// Uploads are one bounded multipart request each, not the resumable TUS
// session the browser view uses — the server offers no resumable path to a
// grantee, so there is no progress to report beyond "in flight".
function component({ folderID, canUpload }) {
  // mixin(), not spread: spreading would freeze the preview mixin's computed
  // properties at their construction-time values.
  return mixin(previewMixin(), {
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

    // ===============
    // Drag and drop. Counting enter/leave pairs avoids the flicker from
    // dragleave firing as the pointer crosses child elements.
    onDragEnter(e) {
      if (!this.canUpload || !e.dataTransfer?.types?.includes('Files')) {
        return;
      }
      this.dragDepth += 1;
      this.isDragging = true;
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
      if (!this.canUpload) {
        return;
      }
      this.enqueue([...(e.dataTransfer?.files || [])]);
    },

    // ===============
    // Uploads, sequential: the link is the bottleneck, and one at a time keeps
    // the queue readable.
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
          state: preflight.allowed ? 'queued' : 'error',
          statusText: preflight.allowed ? 'Queued' : preflight.statusText,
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

        const body = new FormData();
        body.append('file', up.file);

        try {
          // eslint-disable-next-line no-await-in-loop -- deliberately serial.
          const resp = await fetch(`${API_PREFIX}/shared/folders/${this.folderID}/files`, {
            method: 'POST',
            body,
          });

          if (!resp.ok) {
            // eslint-disable-next-line no-await-in-loop -- same request.
            throw uploadError(
              await resp.text(),
              resp.status,
              'Upload failed',
              resp.headers.get('Content-Type'),
            );
          }

          up.state = 'done';
          up.statusText = 'Uploaded';
          uploaded += 1;
        } catch (err) {
          up.state = 'error';
          up.statusText = uploadStatusText(err);
          failed += 1;
          firstError = firstError || err;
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

    // ===============
    // Folders. The parent is always the folder on screen, so anything created
    // stays inside the share.
    openNewFolder() {
      this.folderName = '';
      this.$refs.folderDialog.showModal();
    },

    async submitNewFolder() {
      await api('folders', `/shared/folders/${this.folderID}/folders`, 'POST', { name: this.folderName });
      this.$refs.folderDialog.close();
      u.reload(`Folder “${this.folderName}” created`);
    },

    // ===============
    // Rename. Name only, for a file or a folder: the shared endpoints take no
    // destination, so there is no way to move anything out of the share.
    openRename(id, name, isFolder = false) {
      this.renameTarget = { id, name, isFolder };
      this.$refs.renameDialog.showModal();
    },

    async submitRename() {
      const { id, name, isFolder } = this.renameTarget;
      await api('rename', `/shared/${isFolder ? 'folders' : 'files'}/${id}`, 'PATCH', { name });
      this.$refs.renameDialog.close();
      u.reload('Renamed');
    },

    // ===============
    // Delete. A folder takes its contents with it, and a grantee holds no
    // trash permission, so the prompt names who can actually undo it.
    async remove(id, name, isFolder = false) {
      const prompt = isFolder
        ? `Delete the folder "${name}" and everything inside it? It will move to trash, where a project admin can restore or permanently delete it.`
        : `Delete "${name}"? It will move to trash, where a project admin can restore or permanently delete it.`;

      if (!(await u.confirm(prompt, 'Delete'))) {
        return;
      }

      await api('delete', `/shared/${isFolder ? 'folders' : 'files'}/${id}`, 'DELETE');
      u.reload(isFolder ? 'Folder deleted' : 'File deleted');
    },
  });
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('sharedFolderView', (opts) => component(opts));
}, { once: true });
