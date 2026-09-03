import { api } from '../main.js';
import * as u from '../utils.js';

const GIB = 1024 ** 3;
const MIB = 1024 ** 2;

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
      f.maxFileSizeGiB = Math.round((maxBytes / GIB) * 100) / 100;
      f.maxFileSizeUnlimited = maxBytes === 0;
      f.chunkSizeMiB = Math.round(Number(s.chunk_size_bytes || 0) / MIB);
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
          payload.max_file_size_bytes = Math.round(maxFileSize * GIB);
        }
        payload.chunk_size_bytes = Math.round(this.form.chunkSizeMiB * MIB);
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
//
// Composed with property descriptors rather than `{ ...formBase(opts) }`.
// Spreading copies the *result* of a getter, not the getter, so `dirty` would
// become a boolean fixed at whatever it was when the object was built — false,
// always — and the Save button on this page would never enable. Everything
// would look right: the chip appears, the warning goes, and saving silently
// does nothing.
function accounts(opts) {
  const base = formBase(opts);
  // Captured, not bound: calling it with `this` keeps the reactive proxy, and
  // binding it to the raw object would make its writes invisible to the DOM.
  const baseSave = base.save;
  const baseReset = base.reset;

  return Object.defineProperties(base, Object.getOwnPropertyDescriptors({
    // null while unknown, so the page can say "checking" rather than claiming
    // self-registration is off before it has looked.
    registration: null,

    async init() {
      const info = await api('system', '/admin/settings/system');
      for (const section of (info && info.sections) || []) {
        for (const item of section.items || []) {
          if (item.key === 'features.enable_registration') {
            this.registration = item.value === 'yes';
          }
        }
      }
    },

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

  }));
}

function storage() {
  return {
    locations: [],
    // Credential inputs, keyed by location id and never seeded from the
    // server — there is nothing to seed them with. Cleared after a save so a
    // secret does not sit in the DOM for the rest of the session.
    creds: {},

    async init() {
      const list = (await api('storage', '/admin/settings/storage')) || [];
      this.locations = list;
      for (const loc of list) {
        this.creds[loc.id] = { access_key_id: '', secret_access_key: '' };
      }
    },

    async saveLocation(loc) {
      // The server probes the store before accepting this, so a failure here
      // means the configuration does not work — not that the save was lost.
      const out = await api('storage', `/admin/settings/storage/${loc.id}`, 'PUT', {
        name: loc.name,
        type: loc.type,
        endpoint: loc.endpoint,
        public_endpoint: loc.public_endpoint,
        bucket: loc.bucket,
        root: loc.root,
        region: loc.region,
        addressing: loc.addressing,
      });

      this.replace(out);
      u.toast('Storage location saved');
    },

    async storeCredentials(loc) {
      const entered = this.creds[loc.id] || {};
      const out = await api('creds', `/admin/settings/storage/${loc.id}/credentials`, 'PUT', {
        credential_mode: 'stored',
        access_key_id: entered.access_key_id,
        secret_access_key: entered.secret_access_key,
      });

      this.creds[loc.id] = { access_key_id: '', secret_access_key: '' };
      this.replace(out);
      u.toast('Credentials stored and encrypted');
    },

    async useExternalCredentials(loc) {
      const out = await api('creds', `/admin/settings/storage/${loc.id}/credentials`, 'PUT', {
        credential_mode: 'external',
      });

      this.creds[loc.id] = { access_key_id: '', secret_access_key: '' };
      this.replace(out);
      u.toast('Now using credentials from outside the database');
    },

    // replace swaps one location for the server's version of it, so what is on
    // screen is what was stored — including the fields the server normalised.
    replace(updated) {
      if (!updated) return;
      this.locations = this.locations.map((loc) => (loc.id === updated.id ? updated : loc));
    },
  };
}

const emptyRelay = () => ({
  configured: false, port: 587, tls_mode: 'starttls', from_name: 'FileMonk',
});

function mail() {
  return {
    smtp: emptyRelay(),
    // Write-only, and never seeded — there is nothing to seed it with.
    smtpPassword: '',
    recipients: [],
    testTo: '',
    // Kept on screen rather than toasted: a TLS or DNS failure is a sentence
    // an operator needs to read twice, and `at` doubles as the "has run yet"
    // flag.
    testResult: { ok: false, message: '', at: '' },

    async init() {
      const cfg = await api('smtp', '/admin/settings/smtp');
      if (cfg) this.smtp = cfg;
      if (cfg && cfg.configured) await this.loadRecipients();
    },

    // Fetched from the endpoint that also enforces the choice, so what the
    // dropdown offers and what the server accepts cannot drift apart.
    async loadRecipients() {
      const list = (await api('smtp', '/admin/settings/smtp/recipients')) || [];
      this.recipients = list;
      const self = list.find((r) => r.self);
      if (!this.testTo || !list.some((r) => r.email === this.testTo)) {
        this.testTo = (self || list[0] || {}).email || '';
      }
    },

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

      const out = await api('smtp', '/admin/settings/smtp', 'PUT', payload);

      this.smtpPassword = '';
      // A previous test's verdict describes a relay that may no longer exist.
      this.testResult = { ok: false, message: '', at: '' };
      if (out) this.smtp = out;
      await this.loadRecipients();
      u.toast('Mail relay saved');
    },

    async deleteSMTP() {
      if (!(await u.confirm(
        'Remove the mail relay? Invitations keep working as copyable links, but nothing will be '
        + 'delivered by mail and the sign-in page will stop offering a password reset.',
        'Remove',
      ))) return;

      await api('smtp', '/admin/settings/smtp', 'DELETE');
      this.smtp = emptyRelay();
      this.smtpPassword = '';
      this.recipients = [];
      this.testTo = '';
      this.testResult = { ok: false, message: '', at: '' };
      u.toast('Mail relay removed');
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

function system() {
  return {
    sections: [],

    async init() {
      const info = await api('system', '/admin/settings/system');
      this.sections = (info && info.sections) || [];
    },
  };
}

document.addEventListener('alpine:init', () => {
  const A = window.Alpine;
  A.data('settingsForm', (opts) => formBase(opts));
  A.data('settingsFilesForm', (opts) => formBase({ ...opts, filePolicy: true }));
  A.data('settingsAccounts', (opts) => accounts(opts));
  A.data('settingsStorage', () => storage());
  A.data('settingsMail', () => mail());
  A.data('settingsSystem', () => system());
}, { once: true });
