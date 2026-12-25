import { api, API_PREFIX } from '../main.js';
import * as u from '../utils.js';
import { mixin } from '../lib.js';
import { multipartUpload, uploadQueue } from '../upload-queue.js';

function shareContents({ basePath, locked, isFolder, canUpload, name, page }) {
  return {
    locked,
    isFolder,
    allowUpload: canUpload,
    name,
    password: '',
    checking: false,
    error: '',
    crumbs: [{ id: null, name, page }],
    navigated: false,
    navigationID: 0,
    listingError: '',
    listingLoading: false,

    async fetchContents({ id, page = 1 }) {
      const query = new URLSearchParams({ page });
      if (id) query.set('folder_id', id);
      const response = await api('shareContents', `${basePath}/contents?${query}`, 'GET', null, {
        raw: true, silent: true, headers: { Accept: 'text/html' },
      });
      if (!response.headers.get('Content-Type')?.startsWith('text/html')) {
        throw new Error('Could not load this folder.');
      }
      return response.text();
    },

    async navigate(crumb) {
      const navigationID = ++this.navigationID;
      this.listingLoading = true;
      this.listingError = '';
      try {
        const html = await this.fetchContents(crumb);
        if (navigationID === this.navigationID) {
          this.$refs.contents.innerHTML = html;
        }
      } catch (err) {
        if (navigationID === this.navigationID) {
          this.listingError = u.describeError(err).message;
        }
      } finally {
        if (navigationID === this.navigationID) this.listingLoading = false;
      }
    },

    open(id, name) {
      this.navigated = true;
      this.crumbs.push({ id, name });
      this.navigate(this.crumbs.at(-1));
    },

    goTo(index) {
      this.crumbs = this.crumbs.slice(0, index + 1);
      this.navigate(this.crumbs.at(-1));
    },

    // A page that fails to load leaves the current one up, so the same button
    // is there to try again.
    async turnPage(page) {
      const crumb = this.crumbs.at(-1);
      const navigationID = ++this.navigationID;
      this.listingLoading = true;
      try {
        const html = await this.fetchContents({ id: crumb.id, page });
        if (navigationID !== this.navigationID) return;
        crumb.page = page;
        this.$refs.contents.innerHTML = html;
        this.$refs.contents.focus({ preventScroll: true });
        this.$refs.contents.scrollIntoView();
      } catch (err) {
        if (navigationID === this.navigationID) u.toastError(err);
      } finally {
        if (navigationID === this.navigationID) this.listingLoading = false;
      }
    },

    async unlock() {
      this.checking = true;
      this.error = '';
      try {
        const data = await api('unlock', `${basePath}/verify`, 'POST', { password: this.password }, { silent: true });
        if (!data.valid) {
          this.error = 'That password is not correct.';
          return;
        }
        if (!this.allowUpload) {
          this.$refs.contents.innerHTML = await this.fetchContents({ id: null });
          this.name = this.$refs.contents.firstElementChild.dataset.resourceName;
          this.crumbs = [{ id: null, name: this.name }];
          this.navigated = true;
        }
        this.password = '';
        this.locked = false;
      } catch (err) {
        this.error = u.describeError(err).message;
      } finally {
        this.checking = false;
      }
    },

    get downloadURL() {
      const id = this.crumbs.at(-1).id;
      const query = this.isFolder && id ? `?folder_id=${encodeURIComponent(id)}` : '';
      return `${API_PREFIX}${basePath}/download${query}`;
    },
  };
}

function publicShareView(options) {
  return mixin(
    shareContents(options),
    uploadQueue({
      canUpload: options.canUpload,
      waiting: 'Waiting',
      working: 'Sending…',
      onBatchSettled({ uploaded, failed, firstError }) {
        if (failed === 0) {
          u.toast('Files sent');
        } else if (uploaded > 0) {
          u.toast(`Sent ${uploaded}, ${failed} failed`, 'warning');
        } else {
          u.toastError(firstError);
        }
      },
    }),
    {
      sendUpload(up) {
        return multipartUpload(`${options.basePath}/upload`, up, {}, 'Sent', 'Could not send this file');
      },
    },
  );
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('publicShareView', publicShareView);
}, { once: true });
