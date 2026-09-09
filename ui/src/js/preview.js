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

// HTML and source files are displayed as text. Structured formats have
// separate, bounded parsers and never interpret uploaded HTML.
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

  if (ext === 'md' || ext === 'markdown') return 'markdown';
  if (ext === 'csv' || ext === 'tsv') return ext;
  if (ext === 'json') return 'json';
  if (ext === 'zip') return 'zip';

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
  let parser = null;
  let parserTimer = null;

  function stopParser() {
    parser?.terminate();
    parser = null;
    clearTimeout(parserTimer);
    parserTimer = null;
  }

  return {
    preview: emptyPreview(),
    // The raw text lives outside `preview` so navigating between files
    // never drags a megabyte string through object spreads.
    previewText: '',
    previewHTML: '',
    previewNotice: '',
    previewSource: false,
    previewParsed: false,
    previewRows: [],
    previewEntries: [],
    previewHeader: true,
    previewSortColumn: -1,
    previewSortDirection: 1,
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
      stopParser();
      this.resetStructuredPreview();

      const kind = previewKind(f.name, f.mime);
      const isText = ['text', 'markdown', 'csv', 'tsv', 'json'].includes(kind);
      const ceiling = isText ? MAX_TEXT_BYTES : { image: MAX_IMAGE_BYTES, pdf: MAX_PDF_BYTES }[kind];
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
      } else if (!isText && kind !== 'image' && kind !== 'zip') {
        // The PDF viewer and media elements draw their own chrome and load
        // progressively; only text and images have a real "loading" phase.
        p.state = 'ready';
      }

      this.preview = p;

      if (p.state === 'loading' && isText) {
        this.loadPreviewText(f);
      } else if (p.state === 'loading' && kind === 'zip') {
        this.loadPreviewArchive(f);
      }
    },

    async loadPreviewArchive(file) {
      textFetch = new AbortController();
      const { signal } = textFetch;
      try {
        const url = new URL(sameOriginPreviewURL(file.url));
        url.searchParams.set('archive', 'list');
        const response = await fetch(url, { signal: u.boundedSignal(20000, signal), redirect: 'error' });
        const body = JSON.parse(await readBoundedText(response, MAX_TEXT_BYTES, signal));
        if (signal.aborted) return;
        if (!response.ok) throw new Error(body.error || 'The ZIP preview could not be loaded.');
        this.previewEntries = body.data.entries;
        this.preview.state = 'ready';
      } catch (err) {
        if (signal.aborted) return;
        this.preview.state = 'error';
        this.preview.reason = err.message;
      }
    },

    archiveSize(bytes) {
      return u.formatBytes(bytes);
    },

    async downloadArchiveEntry(entry) {
      if (this.previewBusy) return;
      this.previewBusy = true;
      try {
        const url = new URL(sameOriginPreviewURL(this.preview.url));
        url.searchParams.set('archive', 'entry');
        url.searchParams.set('entry', entry.index);
        await u.fetchAndSave(url.toString(), entry.name.split('/').pop());
      } catch (err) {
        u.toastError(err);
      } finally {
        this.previewBusy = false;
      }
    },

    async loadPreviewText(f) {
      textFetch = new AbortController();
      const { signal } = textFetch;

      try {
        const resp = await fetch(sameOriginPreviewURL(f.url), { signal: u.boundedSignal(20000, signal), redirect: 'error' });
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
        if (this.preview.kind === 'text') {
          this.preview.state = 'ready';
        } else {
          this.parsePreview();
        }
      } catch {
        if (signal.aborted) {
          return;
        }
        this.preview.state = 'error';
        this.preview.reason = 'The preview could not be loaded. You can still download the file.';
      }
    },

    // One list of the per-file preview fields, so opening and closing cannot
    // drift apart on which ones get cleared.
    resetStructuredPreview() {
      this.previewText = '';
      this.previewHTML = '';
      this.previewNotice = '';
      this.previewSource = false;
      this.previewParsed = false;
      this.previewRows = [];
      this.previewEntries = [];
      this.previewHeader = true;
      this.previewSortColumn = -1;
      this.previewSortDirection = 1;
    },

    parsePreview() {
      const fallback = (message) => {
        stopParser();
        this.previewNotice = message;
        this.previewSource = true;
        this.preview.state = 'ready';
      };
      try {
        parser = new Worker(this.$refs.previewDialog.dataset.worker, { type: 'module' });
        const worker = parser;
        parser.onmessage = ({ data }) => {
          if (parser !== worker) return;
          stopParser();
          if (data.error) {
            fallback(data.error);
            return;
          }
          this.previewHTML = data.html || '';
          this.previewParsed = true;
          this.previewRows = data.table?.rows || [];
          this.previewNotice = data.table?.notice || '';
          this.preview.state = 'ready';
        };
        parser.onerror = () => {
          if (parser === worker) fallback('The structured preview failed. The source is still available.');
        };
        parserTimer = setTimeout(() => fallback('Parsing exceeded the preview time limit. The source is still available.'), 3000);
        parser.postMessage({ kind: this.preview.kind, text: this.previewText });
      } catch {
        fallback('The structured preview could not start. The source is still available.');
      }
    },

    get structuredPreview() {
      return ['markdown', 'csv', 'tsv', 'json'].includes(this.preview.kind);
    },

    get tabularPreview() {
      return this.preview.kind === 'csv' || this.preview.kind === 'tsv';
    },

    get previewColumns() {
      const width = Math.max(0, ...this.previewRows.map((row) => row.length));
      return Array.from({ length: width }, (_, index) => (
        this.previewHeader ? this.previewRows[0]?.[index] || `Column ${index + 1}` : `Column ${index + 1}`
      ));
    },

    get previewTableRows() {
      const rows = this.previewRows.slice(this.previewHeader ? 1 : 0);
      if (this.previewSortColumn < 0) return rows;
      const column = this.previewSortColumn;
      const collator = new Intl.Collator(undefined, { numeric: true });
      return rows.sort((a, b) => collator.compare(a[column] || '', b[column] || '') * this.previewSortDirection);
    },

    sortPreviewTable(column) {
      this.previewSortDirection = this.previewSortColumn === column ? -this.previewSortDirection : 1;
      this.previewSortColumn = column;
    },

    mountPreviewDocument(element) {
      // The child has x-ignore: uploaded strings must never become Alpine
      // expressions, even if a future renderer adds new HTML attributes.
      window.Alpine.mutateDom(() => {
        element.innerHTML = this.previewHTML;
      });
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
      stopParser();
      this.preview = emptyPreview();
      this.resetStructuredPreview();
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
