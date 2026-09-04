// File preview and download-in-place.
//
// Clicking a file used to navigate to the download endpoint, which redirects
// to the storage backend's presigned URL — the user lands on a bare storage
// origin with no way back. Instead, files open in a modal <dialog> over the
// listing (the folder stays visible and scroll position survives), and
// downloads are fetched and re-anchored so the page never leaves.
//
// Mixed into any view that renders file rows; the rows opt in by carrying
// `data-preview` on their name link (see partials/preview-dialog.html).

import * as u from './utils.js';

const MB = 1024 * 1024;

// Per-type ceilings, checked against the size the server already knows
// before a single byte is fetched. Text lands in the DOM as one node and
// images are decoded whole, so both are capped hard; the PDF viewer and the
// media elements stream on demand, so they get looser or no ceilings.
const MAX_TEXT_BYTES = 2 * MB;
const MAX_IMAGE_BYTES = 25 * MB;
const MAX_PDF_BYTES = 50 * MB;

// Only ever rendered through textContent, so a hostile .html or .md file
// displays as source instead of executing.
const TEXT_EXTS = new Set([
  'txt', 'md', 'markdown', 'log', 'json', 'yaml', 'yml', 'csv', 'tsv',
  'toml', 'ini', 'conf', 'cfg', 'env', 'xml', 'html', 'htm', 'css',
  'js', 'mjs', 'cjs', 'ts', 'jsx', 'tsx', 'go', 'py', 'rb', 'rs', 'java',
  'c', 'h', 'cpp', 'hpp', 'cs', 'sh', 'bash', 'fish', 'zsh', 'sql', 'lua',
  'php', 'pl', 'vue', 'svelte', 'diff', 'patch', 'proto', 'graphql',
]);
const IMAGE_EXTS = new Set(['jpg', 'jpeg', 'png', 'gif', 'webp', 'avif', 'bmp']);
const VIDEO_EXTS = new Set(['mp4', 'webm', 'mov', 'm4v', 'ogv']);
const AUDIO_EXTS = new Set(['mp3', 'wav', 'ogg', 'oga', 'm4a', 'flac', 'aac']);

function extOf(name) {
  return (name.split('.').pop() || '').toLowerCase();
}

function sameOriginPreviewURL(url) {
  const preview = new URL(url, window.location.href);
  if (preview.origin !== window.location.origin) {
    throw new Error('preview URL is not same-origin');
  }
  preview.searchParams.set('preview', '1');
  return preview.toString();
}

async function readBoundedText(resp, maxBytes, signal) {
  const contentLength = Number(resp.headers.get('Content-Length'));
  if (Number.isFinite(contentLength) && contentLength > maxBytes) {
    throw new Error('preview exceeds the text size limit');
  }

  if (!resp.body) {
    const text = await resp.text();
    if (new TextEncoder().encode(text).byteLength > maxBytes) {
      throw new Error('preview exceeds the text size limit');
    }
    return text;
  }

  const reader = resp.body.getReader();
  const decoder = new TextDecoder();
  let bytes = 0;
  let text = '';
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      bytes += value.byteLength;
      if (bytes > maxBytes) {
        await reader.cancel();
        throw new Error('preview exceeds the text size limit');
      }
      text += decoder.decode(value, { stream: true });
      if (signal.aborted) return '';
    }
    return text + decoder.decode();
  } finally {
    reader.releaseLock();
  }
}

// Extension first, MIME as fallback: the MIME column comes from whatever the
// uploading client claimed, while the extension is what the user sees.
function previewKind(name, mime = '') {
  const ext = extOf(name);

  // SVG is a script container, so it is never rendered — not inline, not in
  // an <img>. The check runs before the image/* MIME fallback on purpose.
  if (ext === 'svg' || mime === 'image/svg+xml') {
    return 'svg';
  }

  if (ext === 'pdf' || mime === 'application/pdf') return 'pdf';
  if (IMAGE_EXTS.has(ext) || mime.startsWith('image/')) return 'image';
  if (VIDEO_EXTS.has(ext) || mime.startsWith('video/')) return 'video';
  if (AUDIO_EXTS.has(ext) || mime.startsWith('audio/')) return 'audio';
  if (TEXT_EXTS.has(ext) || mime.startsWith('text/') || mime === 'application/json') return 'text';

  return 'none';
}

function emptyPreview() {
  return {
    id: '', name: '', metaLabel: '', url: '', kind: 'none', state: 'empty', reason: '',
  };
}

// Alpine fragment. Combine with a view component via mixin() from share.js.
export function previewMixin() {
  // Held outside the component so Alpine never proxies the controller —
  // aborting a stale text fetch must work even mid-flight.
  let textFetch = null;

  return {
    preview: emptyPreview(),
    // The raw text lives outside `preview` so navigating between files
    // never drags a megabyte string through object spreads.
    previewText: '',
    previewFiles: [],
    previewIndex: -1,
    previewBusy: false,
    rowBusy: {},

    // `ref` is the clicked name link, or a file id when opened from a menu.
    // The file list is re-read from the DOM on every open: rows are
    // server-rendered and any mutation reloads the page, so the DOM is the
    // one list that is always current.
    openPreview(ref) {
      this.previewFiles = [...this.$root.querySelectorAll('a[data-preview]')].map((a) => ({
        id: a.dataset.id,
        name: a.dataset.name,
        size: Number(a.dataset.size) || 0,
        mime: a.dataset.mime || '',
        modified: a.dataset.modified || '',
        url: a.getAttribute('href'),
      }));

      const id = typeof ref === 'string' ? ref : ref.dataset.id;
      const idx = this.previewFiles.findIndex((f) => f.id === id);
      if (idx === -1) {
        return;
      }

      this.showPreview(idx);
      this.$refs.previewDialog.showModal();
    },

    showPreview(idx) {
      const f = this.previewFiles[idx];
      if (!f) {
        return;
      }

      this.previewIndex = idx;
      textFetch?.abort();
      textFetch = null;
      this.previewText = '';

      const kind = previewKind(f.name, f.mime);
      const ceiling = { text: MAX_TEXT_BYTES, image: MAX_IMAGE_BYTES, pdf: MAX_PDF_BYTES }[kind];
      const typeLabel = f.mime || (extOf(f.name) ? `.${extOf(f.name)}` : 'unknown type');

      const p = {
        id: f.id,
        name: f.name,
        url: f.url,
        kind,
        state: 'loading',
        reason: '',
        metaLabel: [u.formatBytes(f.size), typeLabel, f.modified].filter(Boolean).join(' · '),
      };

      if (kind === 'svg') {
        p.state = 'none';
        p.reason = 'SVG files are not previewed for security reasons. Download the file to view it.';
      } else if (kind === 'none') {
        p.state = 'none';
        p.reason = 'This type of file has no preview. Download it to open it locally.';
      } else if (ceiling && f.size > ceiling) {
        p.state = 'none';
        p.reason = `Too large to preview (the limit for this type is ${u.formatBytes(ceiling)}). Download it instead.`;
      } else if (kind !== 'text' && kind !== 'image') {
        // The PDF viewer and media elements draw their own chrome and load
        // progressively; only text and images have a real "loading" phase.
        p.state = 'ready';
      }

      this.preview = p;

      if (p.state === 'loading' && kind === 'text') {
        this.loadPreviewText(f);
      }
    },

    async loadPreviewText(f) {
      textFetch = new AbortController();
      const { signal } = textFetch;

      try {
        const resp = await fetch(sameOriginPreviewURL(f.url), { signal });
        if (!resp.ok) {
          throw new Error(`preview fetch failed with ${resp.status}`);
        }
        const responseURL = new URL(resp.url, window.location.href);
        if (responseURL.origin !== window.location.origin) {
          throw new Error('preview redirected off this site');
        }
        const text = await readBoundedText(resp, MAX_TEXT_BYTES, signal);
        if (signal.aborted) {
          return;
        }
        this.previewText = text;
        this.preview.state = 'ready';
      } catch {
        if (signal.aborted) {
          return;
        }
        this.preview.state = 'error';
        this.preview.reason = 'The preview could not be loaded. You can still download the file.';
      }
    },

    // <img>/<video>/<audio> report failure through their error event — a
    // format the browser cannot decode lands on the same fallback as a type
    // that was never previewable.
    previewMediaFailed(reason) {
      this.preview.state = 'error';
      this.preview.reason = reason;
    },

    get canPrevPreview() {
      return this.previewIndex > 0;
    },

    get canNextPreview() {
      return this.previewIndex >= 0 && this.previewIndex < this.previewFiles.length - 1;
    },

    get previewCountLabel() {
      return this.previewFiles.length > 1 ? `${this.previewIndex + 1} of ${this.previewFiles.length}` : '';
    },

    prevPreview() {
      if (this.canPrevPreview) {
        this.showPreview(this.previewIndex - 1);
      }
    },

    nextPreview() {
      if (this.canNextPreview) {
        this.showPreview(this.previewIndex + 1);
      }
    },

    onPreviewKey(e) {
      // Arrow keys seek inside media controls; don't also flip files.
      if (e.target.closest('video, audio, input, textarea')) {
        return;
      }
      if (e.key === 'ArrowLeft') {
        this.prevPreview();
      } else if (e.key === 'ArrowRight') {
        this.nextPreview();
      }
    },

    // Escape and backdrop clicks land here via the dialog's close event.
    // Resetting `preview` unmounts the media elements, which is what stops a
    // playing video.
    closePreview() {
      textFetch?.abort();
      textFetch = null;
      this.preview = emptyPreview();
      this.previewText = '';
      this.previewIndex = -1;
    },

    async downloadPreview() {
      const f = this.previewFiles[this.previewIndex];
      if (!f || this.previewBusy) {
        return;
      }
      this.previewBusy = true;
      try {
        await u.fetchAndSave(f.url, f.name);
      } catch (err) {
        u.toastError(err);
      } finally {
        this.previewBusy = false;
      }
    },

    // Download straight from a row, keyed so each row spins independently.
    async downloadRow(id, url, name) {
      if (this.rowBusy[id]) {
        return;
      }
      this.rowBusy[id] = true;
      try {
        await u.fetchAndSave(url, name);
      } catch (err) {
        u.toastError(err);
      } finally {
        delete this.rowBusy[id];
      }
    },
  };
}
