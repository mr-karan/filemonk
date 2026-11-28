import { entrySelection } from '../entry-selection.js';
import { mixin } from '../lib.js';
import { previewMixin } from '../preview.js';

document.addEventListener('alpine:init', () => {
  window.Alpine.data('sharedView', () => mixin(previewMixin(), entrySelection('/shared')));
}, { once: true });
