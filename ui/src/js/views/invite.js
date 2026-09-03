import { api } from '../main.js';
import * as u from '../utils.js';

function component() {
  return {
    token: '',
    // True when the token arrived in the link, which decides whether the
    // paste-a-token field is shown at all.
    fromLink: false,

    init() {
      // The token travels in the fragment, never the query string: everything
      // after the # stays in the browser, so it does not reach the access log,
      // a proxy, or the Referer header of whatever the person clicks next.
      // A working credential in Cloudflare's logs is the thing this avoids.
      const fromHash = window.location.hash.slice(1);
      if (fromHash) {
        this.token = decodeURIComponent(fromHash);
        this.fromLink = true;
        // Drop it from the address bar so it does not end up in history or
        // get shared with a screenshot of the URL.
        history.replaceState(null, '', window.location.pathname);
      }
    },

    password: '',
    confirm: '',

    async submit() {
      if (this.password !== this.confirm) {
        u.toast('The passwords do not match.', 'danger');
        return;
      }

      await api('invite', '/auth/invite/redeem', 'POST', {
        token: this.token.trim(),
        password: this.password,
      });

      // Redemption also establishes the HttpOnly browser session. Asking for
      // the new password again here made “Set password & sign in” a lie and
      // turned onboarding into two authentication steps.
      u.redirect('/', 'Password set — you are signed in');
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('inviteView', component);
}, { once: true });
