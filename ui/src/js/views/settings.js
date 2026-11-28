import { api } from '../main.js';
import { mixin } from '../lib.js';
import * as u from '../utils.js';

// Settings is six pages sharing one script. Each page instantiates the one
// component it needs, so opening Mail does not fetch storage locations.
//
// The form pages save only their own fields. PUT /admin/settings merges a
// partial body over the current values, so sending the whole struct from every
// page would mean whichever tab you saved last silently overwrote the others —
// the failure the single scrolling page had, arriving through the URL bar.
function formBase({ settings, fields, sizes = false, filePolicy = false }) {
  const toForm = (s) => {
    const f = { ...s };
    if (sizes) {
      const maxBytes = Number(s.max_file_size_bytes || 0);
      f.maxFileSizeGiB = Math.round((maxBytes / u.BYTE_UNITS.GiB) * 100) / 100;
      f.maxFileSizeUnlimited = maxBytes === 0;
      f.chunkSizeMiB = Math.round(Number(s.chunk_size_bytes || 0) / u.BYTE_UNITS.MiB);
    }
    if (filePolicy) {
      const extensions = Array.isArray(s.allowed_file_extensions) ? s.allowed_file_extensions : [];
      f.restrictFileTypes = extensions.length > 0;
      f.allowedFileExtensionsText = extensions.join(', ');
    }
    return f;
  };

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
      const payload = {};
      for (const key of fields) payload[key] = this.form[key];

      // Edited in GiB/MiB, stored in bytes.
      if (sizes) {
        if (this.form.maxFileSizeUnlimited) {
          payload.max_file_size_bytes = 0;
        } else {
          const maxFileSize = Number(this.form.maxFileSizeGiB);
          if (!Number.isFinite(maxFileSize) || maxFileSize <= 0) {
            u.toast('Enter a maximum file size, or select "No maximum".', 'danger');
            return;
          }
          payload.max_file_size_bytes = Math.round(maxFileSize * u.BYTE_UNITS.GiB);
        }
        payload.chunk_size_bytes = Math.round(this.form.chunkSizeMiB * u.BYTE_UNITS.MiB);
      }

      // The server clamps and validates, so re-seed from its reply rather than
      // assuming what was sent is what was stored.
      if (filePolicy) {
        const extensions = this.form.allowedFileExtensionsText
          .split(/[\n,]/)
          .map((extension) => extension.trim())
          .filter(Boolean);
        if (this.form.restrictFileTypes && extensions.length === 0) {
          u.toast('Enter at least one file extension while restriction is enabled.', 'danger');
          return;
        }
        payload.allowed_file_extensions = this.form.restrictFileTypes ? extensions : [];
      }

      const out = await api('settings', '/admin/settings', 'PUT', payload);

      this.saved = toForm(out);
      this.form = { ...this.saved };
      u.toast('Settings saved');
    },
  };
}

// Accounts adds the domain list editor and the read-only registration state.
function accounts(opts) {
  const base = formBase(opts);
  // Captured, not bound: calling it with `this` keeps the reactive proxy, and
  // binding it to the raw object would make its writes invisible to the DOM.
  const baseSave = base.save;
  const baseReset = base.reset;

  return mixin(base, {
    async save() {
      await baseSave.call(this);
      // The server normalises the list — an address becomes its domain,
      // duplicates collapse, the order is sorted — so the tags on screen have
      // to be replaced with what was actually stored. Without this the input
      // keeps showing "someone@example.com" while the instance holds
      // "example.com", and only a reload would tell you.
      if (this.$refs.domains) {
        this.$refs.domains.value = this.form.allowed_email_domains || [];
      }
    },

    reset() {
      baseReset.call(this);
      if (this.$refs.domains) {
        this.$refs.domains.value = this.form.allowed_email_domains || [];
      }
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
        // api() has already toasted this; the panel is what stays. Caught so a
        // failed test reads as an answer rather than as the page breaking.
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
  A.data('settingsFilesForm', (opts) => formBase({ ...opts, filePolicy: true }));
  A.data('settingsAccounts', (opts) => accounts(opts));
  A.data('settingsStorage', storage);
  A.data('settingsMail', mail);
}, { once: true });
