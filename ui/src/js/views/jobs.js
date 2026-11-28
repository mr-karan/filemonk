import { api } from '../main.js';
import * as u from '../utils.js';

function component() {
  return {
    async runNow(id) {
      await api('jobs', `/admin/jobs/${id}/run`, 'POST');

      u.reload(`Triggered ${id}`);
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('jobsView', component);
}, { once: true });
