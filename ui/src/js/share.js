// Share manager: named grants and public links for one resource.
//
// Mixed into the browser view rather than standing alone, so the dialog can
// be opened straight from a row's menu.

import { api, config } from './main.js';
import { rolePayload, searchUsers } from './lib.js';
import * as u from './utils.js';

export function shareMixin({ slug, groups, defaultRole, expiry, linksEnabled }) {
  return {
    groups,
    // People are searched on demand rather than listed: the directory is
    // not something every sharer should receive.
    userResults: [],
    userQuery: '',

    shareTarget: { id: null, name: '', isFolder: false },
    grants: [],
    links: [],
    shareLoadID: 0,
    userSearchID: 0,

    grantForm: { subject: '', roleValue: defaultRole },
    linkForm: {
      password: '',
      expiry,
      maxDownloads: '',
      allowUpload: false,
    },

    // Search results minus anyone who already has access.
    get grantableUsers() {
      const taken = new Set(this.grants.filter((g) => g.subject.type === 'user').map((g) => g.subject.user?.id));
      return this.userResults.filter((usr) => !taken.has(usr.id));
    },

    // Reads the value from the event rather than from x-model: both listen
    // for `input`, and relying on x-model having already run makes this a
    // race that loses on the first keystroke.
    async onUserSearch(value) {
      const q = (value ?? '').trim();
      this.userQuery = q;
      const searchID = ++this.userSearchID;

      if (q.length < 2) {
        this.userResults = [];
        return;
      }

      try {
        const users = await searchUsers(q, 10, { silent: true });

        // Ignore a reply that a newer keystroke has already superseded.
        if (searchID !== this.userSearchID || this.userQuery !== q) {
          return;
        }

        this.userResults = users;
      } catch {
        if (searchID === this.userSearchID && this.userQuery === q) {
          this.userResults = [];
        }
      }
    },

    get grantableGroups() {
      const taken = new Set(this.grants.filter((g) => g.subject.type === 'group').map((g) => g.subject.group?.id));
      return this.groups.filter((g) => !taken.has(g.id));
    },

    subjectName(grant) {
      return grant.subject.type === 'group'
        ? grant.subject.group?.name || 'Unknown group'
        : grant.subject.user?.name || 'Unknown user';
    },

    subjectDetail(grant) {
      return grant.subject.type === 'group' ? 'Group' : grant.subject.user?.email || '';
    },

    linkURL(link) {
      const baseURL = String(config.baseURL || window.location.origin).replace(/\/+$/, '');
      return `${baseURL}/s/${link.token}`;
    },

    linkSummary(link) {
      const parts = [];
      if (link.allow_upload) parts.push('Accepts uploads');
      if (link.has_password) parts.push('Password protected');
      if (link.expires_at) parts.push(`Expires ${u.niceDate(link.expires_at)}`);
      if (link.max_downloads) {
        parts.push(`${link.max_downloads - link.download_count} of ${link.max_downloads} downloads left`);
      } else if (link.download_count) {
        parts.push(`${link.download_count} downloads`);
      }
      return parts.join(' · ') || 'No restrictions';
    },

    async openShare(id, name, isFolder) {
      this.shareTarget = { id, name, isFolder };
      this.grants = [];
      this.links = [];
      this.grantForm = { subject: '', roleValue: defaultRole };
      this.userQuery = '';
      this.userSearchID += 1;
      this.userResults = [];
      this.linkForm = {
        password: '',
        expiry,
        maxDownloads: '',
        allowUpload: false,
      };

      this.$refs.shareDialog.showModal();
      await this.loadShares();
    },

    async loadShares() {
      const type = this.shareTarget.isFolder ? 'folder' : 'file';
      const resourceID = this.shareTarget.id;
      const requestID = ++this.shareLoadID;
      const query = `resource_type=${type}&resource_id=${resourceID}`;

      // Both lists are independent; a failure in one shouldn't blank the other.
      const [grants, links] = await Promise.allSettled([
        api('grants', `/projects/${slug}/shares?${query}`),
        linksEnabled ? api('links', `/projects/${slug}/share-links?${query}`) : Promise.resolve([]),
      ]);

      if (requestID !== this.shareLoadID || this.shareTarget.id !== resourceID) {
        return;
      }

      this.grants = grants.status === 'fulfilled' ? (grants.value || []) : [];

      // The links endpoint returns every link in the project; narrow to this
      // resource, since the API has no per-resource filter.
      const all = links.status === 'fulfilled' ? (links.value || []) : [];
      this.links = all.filter((l) => l.resource_id === resourceID);
    },

    async addGrant() {
      const [type, id] = this.grantForm.subject.split(':');
      const target = { ...this.shareTarget };

      await api('grants', `/projects/${slug}/shares`, 'POST', {
        resource_type: target.isFolder ? 'folder' : 'file',
        resource_id: target.id,
        ...rolePayload(this.grantForm.roleValue),
        subjects: [{ type, id }],
      });

      if (this.shareTarget.id !== target.id) {
        return;
      }

      this.grantForm.subject = '';
      this.userQuery = '';
      this.userResults = [];
      await this.loadShares();
      u.toast('Shared');
    },

    async removeGrant(grant) {
      const targetID = this.shareTarget.id;
      await api('grants', `/projects/${slug}/shares/${grant.id}`, 'DELETE');
      if (this.shareTarget.id !== targetID) {
        return;
      }
      this.grants = this.grants.filter((g) => g.id !== grant.id);
      u.toast('Access removed');
    },

    async createLink() {
      const target = { ...this.shareTarget };
      let expiresAt = null;
      if (this.linkForm.expiry) {
        const d = new Date();
        d.setDate(d.getDate() + Number(this.linkForm.expiry));
        expiresAt = d.toISOString();
      }

      await api('links', `/projects/${slug}/share-links`, 'POST', {
        resource_type: target.isFolder ? 'folder' : 'file',
        resource_id: target.id,
        password: this.linkForm.password || undefined,
        expires_at: expiresAt,
        max_downloads: this.linkForm.maxDownloads ? Number(this.linkForm.maxDownloads) : undefined,
        allow_upload: this.linkForm.allowUpload || undefined,
      });

      if (this.shareTarget.id !== target.id) {
        return;
      }

      this.linkForm.password = '';
      this.linkForm.maxDownloads = '';
      this.linkForm.allowUpload = false;
      await this.loadShares();
      u.toast('Link created');
    },

    async revokeLink(link) {
      if (!(await u.confirm('Revoke this link? Anyone holding it loses access immediately.', 'Revoke'))) {
        return;
      }

      const targetID = this.shareTarget.id;
      await api('links', `/projects/${slug}/share-links/${link.token}`, 'DELETE');
      if (this.shareTarget.id !== targetID) {
        return;
      }
      this.links = this.links.filter((l) => l.id !== link.id);
      u.toast('Link revoked');
    },
  };
}
