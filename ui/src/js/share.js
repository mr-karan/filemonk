// Share manager: named grants and public links for one resource.
//
// Mixed into the browser view rather than standing alone, so the dialog can
// be opened straight from a row's menu.

import { api, config } from './main.js';
import * as u from './utils.js';

// Combine component objects while preserving getters.
//
// Object spread *invokes* a getter and copies the resulting value, which
// silently turns every computed property into a constant captured at
// construction time. Copying property descriptors keeps them reactive.
export function mixin(...parts) {
  const out = {};
  for (const part of parts) {
    Object.defineProperties(out, Object.getOwnPropertyDescriptors(part));
  }
  return out;
}

export const KIND_ICONS = {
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
export function kindFor(name, mime = '') {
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

function defaultExpiry(limits) {
  const value = Number(limits.defaultExpiryDays);
  const max = Number(limits.maxExpiryDays) || 0;
  if (Number.isFinite(value) && value === 0) {
    return max > 0 ? String(max) : '';
  }
  if (Number.isFinite(value) && value > 0 && (!max || value <= max)) {
    return String(value);
  }
  return max > 0 ? String(max) : '7';
}

function roleValue(role) {
  return role.id || role.slug;
}

function rolePayload(roles, value) {
  const role = roles.find((candidate) => roleValue(candidate) === value);
  return role?.id ? { role_id: role.id } : { role: role?.slug || value };
}

export function shareMixin({ slug, groups, roles = [] }) {
  const limits = config.share || {};
  const defaultRole = roleValue(roles[0] || { slug: 'viewer' });

  return {
    groups,
    shareRoles: roles,
    roleValue,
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
      expiry: defaultExpiry(limits),
      maxDownloads: '',
      allowUpload: false,
    },

    get linksEnabled() {
      return limits.linksEnabled !== false;
    },

    get requirePassword() {
      return limits.requirePassword === true;
    },

    get uploadLinksAllowed() {
      return limits.allowUploadLinks === true;
    },

    // Limit expiry choices to the administrator's cap. Include configured
    // values even when they are not presets.
    get expiryOptions() {
      const max = Number(limits.maxExpiryDays) || 0;
      const configuredDefault = Number(limits.defaultExpiryDays);
      const hasConfiguredDefault = Number.isFinite(configuredDefault) && configuredDefault >= 0;
      const options = [
        { value: '1', label: 'In 1 day', days: 1 },
        { value: '7', label: 'In 7 days', days: 7 },
        { value: '30', label: 'In 30 days', days: 30 },
        { value: '90', label: 'In 90 days', days: 90 },
      ].filter((o) => !max || o.days <= max);

      const add = (days, label) => {
        if (days > 0 && (!max || days <= max) && !options.some((o) => o.days === days)) {
          options.push({ value: String(days), label, days });
        }
      };

      add(hasConfiguredDefault ? configuredDefault : 0, `In ${configuredDefault} days`);
      add(max, `In ${max} days`);

      options.forEach((option) => {
        const tags = [];
        if (hasConfiguredDefault && option.days === configuredDefault) tags.push('default');
        if (option.days === max && max > 0) tags.push('maximum');
        if (tags.length > 0) option.label = `${option.label} (${tags.join(', ')})`;
      });

      if (!max) {
        options.push({ value: '', label: 'Never', days: 0 });
      }

      return options.sort((a, b) => a.days - b.days);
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
        // Paginated endpoints wrap their rows: api() unwraps the outer
        // envelope, leaving { data, total, limit, offset }.
        const out = await api('usersearch', `/users/search?q=${encodeURIComponent(q)}&limit=10`, 'GET', null, { silent: true });

        // Ignore a reply that a newer keystroke has already superseded.
        if (searchID !== this.userSearchID || this.userQuery !== q) {
          return;
        }

        this.userResults = Array.isArray(out) ? out : (out?.data || []);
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
        expiry: defaultExpiry(limits),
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
        this.linksEnabled ? api('links', `/projects/${slug}/share-links?${query}`) : Promise.resolve([]),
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
        ...rolePayload(this.shareRoles, this.grantForm.roleValue),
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
