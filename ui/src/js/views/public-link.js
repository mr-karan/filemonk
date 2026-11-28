import { api, API_PREFIX } from '../main.js';
import * as u from '../utils.js';
import { mixin } from '../lib.js';
import { multipartUpload, uploadQueue } from '../upload-queue.js';

function shareContents({ basePath, locked, isFolder, canUpload, name }) {
  return {
    locked,
    isFolder,
    allowUpload: canUpload,
    name,
    password: '',
    checking: false,
    error: '',
    downloading: false,
    crumbs: [{ id: null, name }],
    navigated: false,
    navigationID: 0,
    listingError: '',
    listingLoading: false,

    get shareHeaders() {
      return this.password ? { 'X-Share-Password': this.password } : {};
    },

    async fetchContents(id) {
      const query = id ? `?folder_id=${encodeURIComponent(id)}` : '';
      const response = await api('shareContents', `${basePath}/contents${query}`, 'GET', null, {
        raw: true, silent: true, headers: { Accept: 'text/html', ...this.shareHeaders },
      });
      if (!response.headers.get('Content-Type')?.startsWith('text/html')) {
        throw new Error('Could not load this resource.');
      }
      return response.text();
    },

    async navigate(id) {
      const navigationID = ++this.navigationID;
      this.listingLoading = true;
      this.listingError = '';
      try {
        const html = await this.fetchContents(id);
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
      this.navigate(id);
    },

    goTo(index) {
      this.crumbs = this.crumbs.slice(0, index + 1);
      this.navigate(this.crumbs.at(-1).id);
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
          this.$refs.contents.innerHTML = await this.fetchContents(null);
          this.name = this.$refs.contents.firstElementChild.dataset.resourceName;
          this.crumbs = [{ id: null, name: this.name }];
          this.navigated = true;
        }
        this.locked = false;
      } catch (err) {
        this.error = u.describeError(err).message;
      } finally {
        this.checking = false;
      }
    },

    async download() {
      this.downloading = true;
      try {
        const { id, name } = this.crumbs.at(-1);
        const query = this.isFolder && id ? `?folder_id=${encodeURIComponent(id)}` : '';
        const filename = this.isFolder ? `${name}.zip` : this.name;
        await u.fetchAndSave(`${API_PREFIX}${basePath}/download${query}`, filename, this.shareHeaders);
      } catch (err) {
        u.toastError(err);
      } finally {
        this.downloading = false;
      }
    },

    async downloadEntry(url, name) {
      try {
        await u.fetchAndSave(url, name, this.shareHeaders);
      } catch (err) {
        u.toastError(err);
      }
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
        return multipartUpload(`${options.basePath}/upload`, up, this.shareHeaders, 'Sent', 'Could not send this file');
      },
    },
  );
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('publicShareView', publicShareView);
}, { once: true });
