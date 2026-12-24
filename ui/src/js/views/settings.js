import { api } from '../main.js';
import { mixin } from '../lib.js';
import * as u from '../utils.js';

// The form pages save only their own fields. PUT /admin/settings merges a
// partial body over the current values, so sending the whole struct from every
// page would mean whichever tab you saved last silently overwrote the others.
function formBase({ settings, fields, toForm = value => ({ ...value }), toPayload = (_, payload) => payload }) {
  return {
    saved: toForm(settings),
    form: toForm(settings),

    get dirty() {
      return JSON.stringify(this.form) !== JSON.stringify(this.saved);
    },

    reset() {
      this.form = { ...this.saved };
    },

    async save() {
      const selected = {};
      for (const key of fields) selected[key] = this.form[key];
      const payload = toPayload(this.form, selected);
      if (!payload) return;

      const out = await api('settings', '/admin/settings', 'PUT', payload);
      this.saved = toForm(out);
      this.form = { ...this.saved };
      u.toast('Settings saved');
    },
  };
}

const storageQuotaFields = ['default_project_quota_bytes', 'user_quota_bytes', 'personal_quota_bytes'];

function settingsFilesForm(options) {
  const base = formBase({
    ...options,
    toForm(settings) {
      const maxBytes = Number(settings.max_file_size_bytes || 0);
      const extensions = settings.allowed_file_extensions ?? [];
      return {
        ...settings,
        ...Object.fromEntries(storageQuotaFields.flatMap(key => {
          const { value, unit } = u.storageQuotaInput(settings[key] ?? 0);
          return [[`${key}_value`, value], [`${key}_unit`, unit]];
        })),
        maxFileSizeGiB: Math.round((maxBytes / u.BYTE_UNITS.GiB) * 100) / 100,
        maxFileSizeUnlimited: maxBytes === 0,
        chunkSizeMiB: Math.round(Number(settings.chunk_size_bytes || 0) / u.BYTE_UNITS.MiB),
        restrictFileTypes: extensions.length > 0,
        allowedFileExtensionsText: extensions.join(', '),
      };
    },
    toPayload(form, fields) {
      const maxFileSize = Number(form.maxFileSizeGiB);
      if (!form.maxFileSizeUnlimited && (!Number.isFinite(maxFileSize) || maxFileSize <= 0)) {
        u.toast('Enter a maximum file size, or select "No maximum".', 'danger');
        return null;
      }

      const extensions = form.allowedFileExtensionsText.split(/[\n,]/).map(ext => ext.trim()).filter(Boolean);
      if (form.restrictFileTypes && extensions.length === 0) {
        u.toast('Enter at least one file extension while restriction is enabled.', 'danger');
        return null;
      }

      const quotas = Object.fromEntries(storageQuotaFields.map(key => [
        key, u.bytesFromUnit(form[`${key}_value`], form[`${key}_unit`]) ?? 0,
      ]));
      return {
        ...fields,
        ...quotas,
        max_file_size_bytes: form.maxFileSizeUnlimited ? 0 : Math.round(maxFileSize * u.BYTE_UNITS.GiB),
        chunk_size_bytes: Math.round(form.chunkSizeMiB * u.BYTE_UNITS.MiB),
        allowed_file_extensions: form.restrictFileTypes ? extensions : [],
      };
    },
  });

  return mixin(base, {
    get defaultLifetimeDays() {
      const { default_ttl_days: days, max_ttl_days: cap } = this.form;
      return cap ? Math.min(days || cap, cap) : days;
    },

    get personalLifetimeCap() {
      const { max_ttl_days: global, personal_max_ttl_days: personal } = this.form;
      return global && personal ? Math.min(global, personal) : global || personal;
    },

    async save() {
      const previousCap = this.saved.max_ttl_days;
      const previousPersonalCap = this.saved.personal_max_ttl_days;
      const personalEnabled = this.saved.personal_workspaces_enabled;
      await base.save.call(this);
      if (previousCap !== this.saved.max_ttl_days || previousPersonalCap !== this.saved.personal_max_ttl_days
        || personalEnabled !== this.saved.personal_workspaces_enabled) {
        u.reload('Settings saved');
      }
    },

    async applyFileTTL(maxDays, personalMaxDays) {
      if (!await u.confirm('Apply the saved lifetime caps to existing files?', 'Apply')) return;
      await api('fileTTL', '/admin/settings/file-ttl-backfill', 'POST', { max_ttl_days: maxDays, personal_max_ttl_days: personalMaxDays });
      u.reload('File lifetime update queued');
    },
  });
}

function accounts(opts) {
  const base = formBase(opts);
  // Captured, not bound: calling it with `this` keeps the reactive proxy, and
  // binding it to the raw object would make its writes invisible to the DOM.
  const baseSave = base.save;
  const baseReset = base.reset;

  return mixin(base, {
    syncDomainInputs() {
      this.$refs.domains.value = this.form.allowed_email_domains || [];
      this.$refs.signupDomains.value = this.form.registration_email_domains || [];
    },

    async save() {
      await baseSave.call(this);
      // The server normalises the list — an address becomes its domain,
      // duplicates collapse, the order is sorted — so the tags on screen have
      // to be replaced with what was actually stored. Without this the input
      // keeps showing "someone@example.com" while the instance holds
      // "example.com", and only a reload would tell you.
      this.syncDomainInputs();
    },

    reset() {
      baseReset.call(this);
      this.syncDomainInputs();
    },

  });
}

function storage(loc) {
  return {
    loc,
    creds: { access_key_id: '', secret_access_key: '' },

    async saveLocation(loc) {
      // The server probes the store before accepting this, so a failure here
      // means the configuration does not work — not that the save was lost.
      await api('storage', `/admin/settings/storage/${loc.id}`, 'PUT', {
        name: loc.name,
        type: loc.type,
        endpoint: loc.endpoint,
        public_endpoint: loc.public_endpoint,
        bucket: loc.bucket,
        root: loc.root,
        region: loc.region,
        addressing: loc.addressing,
      });

      u.reload('Storage location saved');
    },

    async storeCredentials(loc) {
      const entered = this.creds;
      await api('creds', `/admin/settings/storage/${loc.id}/credentials`, 'PUT', {
        credential_mode: 'stored',
        access_key_id: entered.access_key_id,
        secret_access_key: entered.secret_access_key,
      });

      this.creds = {};
      u.reload('Credentials stored and encrypted');
    },

    async useExternalCredentials(loc) {
      await api('creds', `/admin/settings/storage/${loc.id}/credentials`, 'PUT', {
        credential_mode: 'external',
      });

      this.creds = {};
      u.reload('Now using credentials from outside the database');
    },

  };
}

function mail(smtp, testTo) {
  return {
    smtp,
    testTo,
    smtpPassword: '',
    // Kept on screen rather than toasted: a TLS or DNS failure is a sentence
    // an operator needs to read twice, and `at` doubles as the "has run yet"
    // flag.
    testResult: { ok: false, message: '', at: '' },

    async saveSMTP() {
      const payload = {
        host: this.smtp.host,
        port: this.smtp.port,
        username: this.smtp.username || '',
        from_address: this.smtp.from_address,
        from_name: this.smtp.from_name,
        tls_mode: this.smtp.tls_mode,
      };
      // Omitted entirely when blank: an empty string would mean "no password",
      // but blank here means "keep the one you have".
      if (this.smtpPassword) payload.password = this.smtpPassword;

      await api('smtp', '/admin/settings/smtp', 'PUT', payload);
      this.smtpPassword = '';
      u.reload('Mail relay saved');
    },

    async deleteSMTP() {
      if (!(await u.confirm(
        'Remove the mail relay? Invitations keep working as copyable links, but nothing will be '
        + 'delivered by mail and the sign-in page will stop offering a password reset.',
        'Remove',
      ))) return;

      await api('smtp', '/admin/settings/smtp', 'DELETE');
      this.smtpPassword = '';
      u.reload('Mail relay removed');
    },

    async sendTest() {
      const stamp = () => new Date().toLocaleTimeString();
      try {
        const out = await api('smtptest', '/admin/settings/smtp/test', 'POST', { to: this.testTo });
        this.testResult = {
          ok: true,
          message: (out && out.message) || `Sent to ${this.testTo}`,
          at: stamp(),
        };
      } catch (err) {
        this.testResult = {
          ok: false,
          message: err.message || 'The relay could not be reached.',
          at: stamp(),
        };
      }
    },
  };
}

document.addEventListener('alpine:init', () => {
  const A = window.Alpine;
  A.data('settingsForm', (opts) => formBase(opts));
  A.data('settingsFilesForm', settingsFilesForm);
  A.data('settingsAccounts', (opts) => accounts(opts));
  A.data('settingsStorage', storage);
  A.data('settingsMail', mail);
}, { once: true });
