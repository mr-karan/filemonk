import { api } from '../main.js';

// The sign-in panel, which is a form POST and needs no JavaScript, plus the
// password-reset request, which does.
//
// The request goes to the same endpoint the JSON API exposes rather than to a
// web route of its own. That endpoint carries the enumeration defence, the
// per-address rate limit and the per-account cooldown; a second path to the
// same act would be a second place for those to be applied, or forgotten.
function component() {
  return {
    // Mirrors the sign-in field, seeded from it by x-init rather than seeded
    // into it — see the comment on the input. Binding the other way wipes
    // anything typed before Alpine finished loading.
    email: '',
    resetOpen: false,
    resetEmail: '',
    resetSent: false,
    resetMessage: '',

    openReset() {
      this.resetOpen = true;
      this.resetSent = false;
      // Carry across whatever they had typed, so they do not type it twice.
      if (this.email && !this.resetEmail) this.resetEmail = this.email;
    },

    closeReset() {
      this.resetOpen = false;
      this.resetSent = false;
    },

    async requestReset() {
      const email = this.resetEmail.trim();
      if (!email) return;

      // 202 whatever the address turns out to be, so there is one outcome to
      // render and nothing to branch on.
      const out = await api('reset', '/auth/password-reset/request', 'POST', { email });
      this.resetMessage = (out && out.message)
        || 'If that address has an account, a reset link is on its way.';
      this.resetSent = true;
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('loginView', () => component());
}, { once: true });
