import { API_PREFIX } from './main.js';
import { preflightUpload, uploadError, uploadStatusText } from './upload.js';
import * as u from './utils.js';

const MAX_ACTIVE_UPLOADS = 3;

// prepare can add a conflict policy to entries before they are queued, or
// return none of them to call the upload off. Uploads run one at a time unless
// canOverlap allows a pair to run together.
export function uploadQueue({ canUpload, waiting = 'Queued', working, prepare, canOverlap = () => false, onBatchSettled }) {
  let nextID = 0;
  // Batches are prepared one after another, so a second drop waits for the
  // answer about the first.
  let preparation = Promise.resolve();
  return {
    canUpload,
    isDragging: false,
    dragDepth: 0,
    uploads: [],
    pendingUploads: [],
    isUploading: false,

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

    enqueue(files, ttlDays = '') {
      return this.enqueueUploads(files.map(file => ({ file, ttlDays })));
    },

    async enqueueUploads(selected, createFolders) {
      if (prepare) preparation = preparation.then(() => prepare.call(this, selected, createFolders));
      const entries = prepare ? await preparation : selected;
      for (const { file, folderID, relativeName, ttlDays, conflictPolicy, target } of entries) {
        const preflight = preflightUpload(file);
        const up = {
          id: ++nextID, name: relativeName || file.name, fileName: file.name, folderID, file: preflight.allowed ? file : null,
          progress: 0, state: preflight.allowed ? 'queued' : 'error',
          statusText: preflight.allowed ? waiting : preflight.statusText,
          controller: null, record: null, conflictPolicy, target, ttlDays,
        };
        this.uploads.push(up);
        this.pendingUploads.push(up);
      }
      // The server numbers a copy when it publishes it. The other files go first,
      // or the copy could take the name of one that still waits.
      this.pendingUploads.sort((a, b) => (a.conflictPolicy === 'keep_both') - (b.conflictPolicy === 'keep_both'));
      if (entries.length && !this.isUploading) this.drain();
    },

    async drain() {
      this.isUploading = true;
      const batch = { uploaded: 0, failed: 0, skipped: 0, renamed: false, firstError: null };

      const active = new Map();
      const send = async up => {
        up.state = 'uploading';
        up.statusText = working;
        up.controller = new AbortController();
        try {
          const result = await this.sendUpload(up);
          up.state = result.state;
          up.statusText = result.statusText;
          if (result.state === 'skipped') batch.skipped += 1;
          if (result.state === 'done') batch.uploaded += 1;
          if (result.renamed) batch.renamed = true;
        } catch (err) {
          if (err.code === 'upload_session_gone') up.record = null;
          const interrupted = up.controller.signal.aborted;
          up.state = up.record ? 'paused' : 'error';
          up.statusText = interrupted
            ? up.record ? 'Paused. Reselect the original file to resume.' : 'Upload interrupted. Select the file to try again.'
            : uploadStatusText(err);
          if (up.cancelRequested) {
            await this.cancelUpload(up);
          } else {
            batch.failed += 1;
            batch.firstError ||= err;
          }
        } finally {
          up.controller = null;
          up.file = null;
          active.delete(up);
        }
      };
      const mustWait = up => up.state === 'queued'
        && (active.size === MAX_ACTIVE_UPLOADS || [...active.keys()].some(other => !canOverlap(up, other)));

      // Files added during a transfer join the same batch. Finished rows stay
      // visible, but only new work participates in the next batch. A batch still
      // waiting for an answer belongs here too: settling reloads the page.
      while (true) {
        if (active.size && (!this.pendingUploads.length || mustWait(this.pendingUploads[0]))) {
          await Promise.race(active.values());
          continue;
        }
        if (!this.pendingUploads.length) {
          const waitingFor = preparation;
          await waitingFor;
          if (!this.pendingUploads.length && waitingFor === preparation) break;
          continue;
        }
        const up = this.pendingUploads.shift();
        if (up.state === 'error') {
          batch.failed += 1;
          batch.firstError ||= Object.assign(new Error(up.statusText.replace(/^Not uploaded · /, '')), { status: 415 });
          continue;
        }
        if (up.state === 'queued') active.set(up, send(up));
      }

      this.isUploading = false;
      onBatchSettled(batch);
    },

    clearFinished() {
      this.uploads = this.uploads.filter(up => ['uploading', 'queued', 'paused'].includes(up.state));
    },
  };
}

export async function multipartUpload(path, up, headers, completed, fallback) {
  const body = new FormData();
  body.set('file', up.file);
  await u.request(`${API_PREFIX}${path}`, {
    method: 'POST', body, headers, signal: up.controller.signal,
  }, { parseError: uploadError, fallback });
  return { state: 'done', statusText: completed };
}
