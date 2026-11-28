import { previewMixin } from '../preview.js';

document.addEventListener('alpine:init', () => {
  window.Alpine.data('sharedView', () => previewMixin());
}, { once: true });
