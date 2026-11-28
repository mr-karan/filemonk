import { API_PREFIX } from '../main.js';
import { preflightUpload, uploadAccept, uploadError, uploadPolicy, uploadPolicyLabel, uploadStatusText } from '../upload.js';
import * as u from '../utils.js';

const KIND_ICONS = {
  folder: 'folder',
  image: 'image',
  video: 'video',
  audio: 'music',
  document: 'file-text',
  archive: 'file-archive',
  code: 'file-code',
};

// Keep the browser-side fallback in step with web.FileKind. The public share
// page uses the same classifier for entries returned after a password unlock.
function kindFor(name, mime = '') {
  const ext = (name.split('.').pop() || '').toLowerCase();

  if (['zip', 'tar', 'gz', 'bz2', 'xz', '7z', 'rar', 'tgz'].includes(ext)) return 'archive';
  if (['go', 'js', 'ts', 'jsx', 'tsx', 'py', 'rb', 'rs', 'java', 'c', 'h', 'cpp', 'cs', 'php', 'sh', 'sql', 'json', 'yaml', 'yml', 'toml', 'xml', 'huml', 'css', 'html'].includes(ext)) return 'code';
  if (['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'avif', 'bmp', 'ico', 'heic', 'tif', 'tiff'].includes(ext)) return 'image';
  if (['mp4', 'mov', 'mkv', 'webm', 'avi', 'm4v'].includes(ext)) return 'video';
  if (['mp3', 'wav', 'flac', 'ogg', 'm4a', 'aac'].includes(ext)) return 'audio';
  if (['pdf', 'doc', 'docx', 'xls', 'xlsx', 'ppt', 'pptx', 'txt', 'md', 'rtf', 'odt', 'csv'].includes(ext)) return 'document';

  if (mime.startsWith('image/')) return 'image';
  if (mime.startsWith('video/')) return 'video';
  if (mime.startsWith('audio/')) return 'audio';
  if (mime.startsWith('text/') || mime.includes('pdf') || mime.includes('document')
    || mime.includes('spreadsheet') || mime.includes('presentation')) return 'document';
  if (mime.includes('zip') || mime.includes('compressed') || mime.includes('tar')) return 'archive';

  return 'generic';
}

function component({ token, locked, isFolder, allowUpload, name, size, initialFolders = [], initialFiles = [], initialListing = false }) {
  return {
    token,
    locked,
    isFolder,
    allowUpload,
    uploadPolicy: uploadPolicy(),
    name,
    size,

    isDragging: false,
    uploads: [],
    uploading: false,
    sendError: null,

    get uploadAccept() {
      return uploadAccept(this.uploadPolicy);
    },

    get hasUploadPolicy() {
      return this.uploadPolicy.allowedExtensions.length > 0;
    },

    get uploadPolicyHint() {
      return uploadPolicyLabel(this.uploadPolicy);
    },

    password: '',
    checking: false,
    error: '',
    downloading: false,

    // ===============
    // Folder browsing. crumbs[0] is always the share root; navigation can
    // only push descendants onto it (the contents endpoint enforces subtree
    // containment), so the visitor can never appear to be above the root.
    crumbs: [],
    folders: initialFolders || [],
    files: initialFiles || [],
    currentFolderID: null,
    navigationID: 0,
    listingLoading: false,
    listingError: '',

    init() {
      if (this.isFolder && !this.allowUpload && !this.locked) {
        this.crumbs = [{ id: null, name: this.name }];
        if (initialListing) {
          this.$root.querySelector('[data-ssr-listing]')?.remove();
        } else {
          this.loadFolder(null);
        }
      }
    },

    get kind() {
      return this.isFolder ? 'folder' : kindFor(this.name || '');
    },

    get iconName() {
      return KIND_ICONS[this.kind] || 'file';
    },

    get prettySize() {
      return u.formatBytes(this.size);
    },

    get entries() {
      return [
        ...this.folders.map((f) => ({ id: f.id, name: f.name, isFolder: true })),
        ...this.files.map((f) => ({
          id: f.id, name: f.name, isFolder: false, size: f.size_bytes, modified: f.updated_at, mimeType: f.mime_type,
        })),
      ].sort((a, b) => {
        if (a.isFolder !== b.isFolder) return a.isFolder ? -1 : 1;
        const lowerA = a.name.toLowerCase();
        const lowerB = b.name.toLowerCase();
        if (lowerA !== lowerB) return lowerA < lowerB ? -1 : 1;
        if (a.name === b.name) return 0;
        return a.name < b.name ? -1 : 1;
      });
    },

    entryIcon(entry) {
      const entryKind = entry.isFolder ? 'folder' : kindFor(entry.name, entry.mimeType || '');
      return KIND_ICONS[entryKind] || 'file';
    },

    sizeLabel(entry) {
      return entry.isFolder ? '—' : u.formatBytes(entry.size);
    },

    dateLabel(entry) {
      return u.niceDate(entry.modified);
    },

    async loadFolder(folderId) {
      const navigationID = ++this.navigationID;
      const requestedFolderID = folderId;
      this.listingLoading = true;
      this.listingError = '';

      try {
        const qs = folderId ? `?folder_id=${folderId}` : '';
        const resp = await fetch(`${API_PREFIX}/s/${this.token}/contents${qs}`, {
          headers: this.password ? { 'X-Share-Password': this.password } : {},
        });
        const out = await resp.json().catch(() => ({}));
        if (!resp.ok) {
          const err = new Error(out.error || 'Could not load this folder');
          err.status = resp.status;
          throw err;
        }

        if (navigationID !== this.navigationID) {
          return;
        }

        this.currentFolderID = requestedFolderID;
        this.folders = out.data?.folders || [];
        this.files = out.data?.files || [];
      } catch (err) {
        if (navigationID === this.navigationID) {
          this.listingError = u.describeError(err).message;
        }
      } finally {
        if (navigationID === this.navigationID) {
          this.listingLoading = false;
        }
      }
    },

    open(entry, name) {
      const id = typeof entry === 'object' ? entry.id : entry;
      const label = typeof entry === 'object' ? entry.name : name;
      this.crumbs.push({ id, name: label });
      this.currentFolderID = id;
      this.loadFolder(id);
    },

    goTo(index) {
      this.crumbs = this.crumbs.slice(0, index + 1);
      this.currentFolderID = this.crumbs[this.crumbs.length - 1].id;
      this.loadFolder(this.currentFolderID);
    },

    async unlock() {
      this.checking = true;
      this.error = '';

      try {
        const resp = await fetch(`${API_PREFIX}/s/${this.token}/verify`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
          body: JSON.stringify({ password: this.password }),
        });

        const out = await resp.json().catch(() => ({}));
        if (!resp.ok) {
          const err = new Error(out.error || 'Could not check the password');
          err.status = resp.status;
          throw err;
        }

        if (!out.data?.valid) {
          this.error = 'That password is not correct.';
          return;
        }

        // Correct: fetch the details the server withheld, then reveal.
        const meta = await fetch(`${API_PREFIX}/s/${this.token}`, {
          headers: { Accept: 'application/json', 'X-Share-Password': this.password },
        }).then((r) => r.json()).catch(() => null);

        if (meta?.data) {
          this.name = meta.data.name || this.name;
          this.size = meta.data.size || 0;
          this.isFolder = meta.data.resource_type === 'folder';
        }

        this.locked = false;

        if (this.isFolder && !this.allowUpload) {
          this.crumbs = [{ id: null, name: this.name }];
          this.currentFolderID = null;
          this.loadFolder(null);
        }
      } catch (err) {
        this.error = u.describeError(err).message;
      } finally {
        this.checking = false;
      }
    },

    // ===============
    // File drop. Each file is one bounded request — the resumable path is
    // deliberately not exposed to anonymous callers.
    onDrop(e) {
      this.isDragging = false;
      this.enqueue([...(e.dataTransfer?.files || [])]);
    },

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
          statusText: preflight.allowed ? 'Waiting' : preflight.statusText,
        });
        if (!preflight.allowed && !this.sendError) {
          const err = new Error(preflight.statusText.replace(/^Not uploaded · /, ''));
          err.status = 415;
          this.sendError = err;
        }
      });

      if (!this.uploading) {
        this.send();
      }
    },

    async send() {
      this.uploading = true;

      for (const up of this.uploads) {
        if (up.state !== 'queued') {
          continue;
        }

        up.state = 'uploading';
        up.statusText = 'Sending…';

        const body = new FormData();
        body.set('file', up.file);

        const headers = this.password ? { 'X-Share-Password': this.password } : {};

        try {
          // eslint-disable-next-line no-await-in-loop -- one at a time keeps
          // the status list honest and the server's work bounded.
          const resp = await fetch(`${API_PREFIX}/s/${this.token}/upload`, {
            method: 'POST', body, headers,
          });

          if (!resp.ok) {
            throw uploadError(
              await resp.text(),
              resp.status,
              'Could not send this file',
              resp.headers.get('Content-Type'),
            );
          }

          up.state = 'done';
          up.statusText = 'Sent';
        } catch (err) {
          up.state = 'error';
          up.statusText = uploadStatusText(err);
          this.sendError = this.sendError || err;
        }
      }

      this.uploading = false;

      const failed = this.uploads.filter((up) => up.state === 'error').length;
      const sent = this.uploads.filter((up) => up.state === 'done').length;

      if (failed === 0) {
        u.toast('Files sent');
      } else if (sent > 0) {
        u.toast(`Sent ${sent}, ${failed} failed`, 'warning');
      } else {
        u.toastError(this.sendError);
      }
      this.sendError = null;
    },

    // A protected download needs an X-Share-Password header, which a plain
    // link cannot send, so it is fetched and saved. The server streams these
    // rather than redirecting, so the response is same-origin and readable.
    async fetchAndSave(url, filename) {
      if (!this.password) {
        u.nativeDownload(url, filename);
        return;
      }

      await u.fetchAndSave(url, filename, { 'X-Share-Password': this.password });
    },

    async download() {
      this.downloading = true;
      try {
        const folderQuery = this.isFolder && this.currentFolderID
          ? `?folder_id=${encodeURIComponent(this.currentFolderID)}`
          : '';
        await this.fetchAndSave(
          `${API_PREFIX}/s/${this.token}/download${folderQuery}`,
          this.isFolder ? `${this.name}.zip` : this.name,
        );
      } catch (err) {
        u.toastError(err);
      } finally {
        this.downloading = false;
      }
    },

    // One file out of a browsable folder. Note for whoever owns max_downloads:
    // this counts against the same limit as a whole-folder download, so a
    // link capped at N downloads yields N individual files, not N sessions.
    async downloadEntry(entry) {
      if (entry.isFolder) {
        this.open(entry);
        return;
      }

      try {
        await this.fetchAndSave(`${API_PREFIX}/s/${this.token}/files/${entry.id}/download`, entry.name);
      } catch (err) {
        u.toastError(err);
      }
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('shareView', (opts) => component(opts));
}, { once: true });
