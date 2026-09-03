import { previewMixin } from '../preview.js';

// The "Shared with me" listing is read-only, so the component is nothing but
// the preview/download behaviour every file row carries.
document.addEventListener('alpine:init', () => {
  window.Alpine.data('sharedView', () => previewMixin());
}, { once: true });
