import { api } from '../main.js';
import * as u from '../utils.js';

function component() {
  return {
    async runNow(id) {
      await api('jobs', `/admin/jobs/${id}/run`, 'POST');

      // The run is queued, not finished, so reload after a beat to pick up
      // the new status rather than claiming success outright.
      u.toast(`Triggered ${id}`);
      setTimeout(() => u.reload(), 1200);
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('jobsView', component);
}, { once: true });
