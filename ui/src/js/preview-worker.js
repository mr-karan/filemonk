import { parseTable, renderJSON, renderMarkdown } from './preview-formats.js';

self.onmessage = ({ data }) => {
  try {
    switch (data.kind) {
      case 'csv':
      case 'tsv':
        self.postMessage({ table: parseTable(data.text, data.kind === 'tsv' ? '\t' : ',') });
        break;
      case 'markdown':
        self.postMessage({ html: renderMarkdown(data.text) });
        break;
      case 'json':
        self.postMessage({ html: renderJSON(data.text) });
        break;
    }
  } catch (err) {
    self.postMessage({ error: err.message });
  }
};
