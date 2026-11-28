import Papa from 'papaparse';
import MarkdownIt from 'markdown-it';

const MAX_ROWS = 200;
const MAX_COLUMNS = 50;
const MAX_CELL_CHARS = 2000;
const MAX_DOCUMENT_BYTES = 256 * 1024;
const MAX_NODES = 2000;
const MAX_DEPTH = 32;

function escapeHTML(value) {
  return value.replaceAll('&', '&amp;').replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;').replaceAll('"', '&quot;').replaceAll("'", '&#39;');
}

export function parseTable(text, delimiter) {
  const rows = [];
  let truncated = false;
  let malformed = false;
  Papa.parse(text, {
    delimiter,
    header: false,
    dynamicTyping: false,
    skipEmptyLines: false,
    step(result, parser) {
      if (rows.length === MAX_ROWS) {
        truncated = true;
        parser.abort();
        return;
      }
      malformed ||= result.errors.length > 0;
      truncated ||= result.data.length > MAX_COLUMNS;
      rows.push(result.data.slice(0, MAX_COLUMNS).map((cell) => {
        if (cell.length <= MAX_CELL_CHARS) return cell;
        truncated = true;
        return `${cell.slice(0, MAX_CELL_CHARS)}…`;
      }));
    },
  });
  const notices = [];
  if (truncated) notices.push('Preview limited to 200 rows, 50 columns, and 2,000 characters per cell. Sorting applies only to this sample.');
  if (malformed) notices.push('Some fields have invalid quoting. Check the source before using these values.');
  return { rows, notice: notices.join(' ') };
}

function checkDocumentSize(text) {
  if (new TextEncoder().encode(text).byteLength > MAX_DOCUMENT_BYTES) {
    throw new Error('Structured preview is limited to 256 KiB. Use the source view or download the file.');
  }
}

export function renderMarkdown(text) {
  checkDocumentSize(text);
  const md = new MarkdownIt({ html: false, linkify: false, typographer: false, maxNesting: MAX_DEPTH });
  // Relative URLs could target FileMonk actions. Only absolute web
  // links are interactive; images never make automatic network requests.
  md.validateLink = (url) => /^https?:\/\//i.test(url) && !/[\u0000-\u0020\u007f]/.test(url);
  md.renderer.rules.image = (tokens, index) => escapeHTML(`[Image: ${tokens[index].content}]`);
  md.renderer.rules.link_open = (tokens, index) => {
    const href = tokens[index].attrGet('href') || '';
    return `<a href="${escapeHTML(href)}" target="_blank" rel="noopener noreferrer">`;
  };
  const tokens = md.parse(text, {});
  let count = 0;
  const countTokens = (items, depth) => {
    if (depth > MAX_DEPTH) throw new Error('Markdown nesting exceeds the preview limit. Use the source view.');
    for (const token of items) {
      if (++count > MAX_NODES) throw new Error('Markdown contains too many elements to preview. Use the source view.');
      if (token.children) countTokens(token.children, depth + 1);
    }
  };
  countTokens(tokens, 0);
  return md.renderer.render(tokens, md.options, {});
}

export function renderJSON(text) {
  checkDocumentSize(text);
  try {
    JSON.parse(text);
  } catch {
    throw new Error('Invalid JSON. Use the source view to inspect the file.');
  }
  // Validate with the native parser, but display original lexemes. Converting
  // numbers through Number/stringify would silently round large identifiers.
  const tokens = text.match(/"(?:[^"\\]|\\.)*"|[{}\[\]:,]|[^\s{}\[\]:,]+/g) || [];
  let index = 0;
  let nodes = 0;
  function value(label, depth) {
    if (depth > MAX_DEPTH || ++nodes > MAX_NODES) {
      throw new Error('JSON exceeds the nesting or element limit. Use the source view.');
    }
    const token = tokens[index++];
    if (token !== '{' && token !== '[') {
      return `<div class="preview-json-value">${escapeHTML(label + token)}</div>`;
    }
    const end = token === '{' ? '}' : ']';
    let children = '';
    while (tokens[index] !== end) {
      let key = '';
      if (token === '{') {
        key = `${tokens[index]}: `;
        index += 2;
      }
      children += value(key, depth + 1);
      if (tokens[index] === ',') index++;
    }
    index++;
    return `<details${depth < 2 ? ' open' : ''}><summary>${escapeHTML(label + token + '…' + end)}</summary>${children}</details>`;
  }
  return value('', 0);
}
