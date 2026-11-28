import { describe, expect, test } from 'bun:test';
import { parseTable, renderJSON, renderMarkdown } from './preview-formats.js';

describe('tabular previews', () => {
  test('preserves quoted delimiters, multiline fields, empty cells, and duplicate headers', () => {
    const result = parseTable('\uFEFFname,name,empty\r\n"one,two","a\r\nb",\r\n"say ""hi""",003,tail', ',');
    expect(result.rows).toEqual([
      ['name', 'name', 'empty'],
      ['one,two', 'a\r\nb', ''],
      ['say "hi"', '003', 'tail'],
    ]);
    expect(result.notice).toBe('');
  });

  test('keeps TSV and uneven rows as strings, including formula-like values', () => {
    expect(parseTable('=SUM(A1)\t9007199254740993\nlast', '\t').rows)
      .toEqual([['=SUM(A1)', '9007199254740993'], ['last']]);
  });

  test('bounds rows, columns, and cells with a sample notice', () => {
    const source = Array.from({ length: 210 }, () => Array(55).fill('a'.repeat(2100)).join(',')).join('\n');
    const result = parseTable(source, ',');
    expect(result.rows).toHaveLength(200);
    expect(result.rows[0]).toHaveLength(50);
    expect(result.rows[0][0]).toHaveLength(2001);
    expect(result.notice).toContain('Sorting applies only to this sample');
  });

  test('returns the sample rows with a notice about invalid quoting', () => {
    const result = parseTable('one,"unterminated', ',');
    expect(result.rows).toEqual([['one', 'unterminated']]);
    expect(result.notice).toContain('invalid quoting');
  });
});

describe('Markdown previews', () => {
  test('renders document structure and disables embedded HTML and images', () => {
    const html = renderMarkdown('# Heading\n\n| A | B |\n|---|---|\n|1|2|\n\n![secret](https://example.com/track)\n\n<img src=x onerror=alert(1)>');
    expect(html).toContain('<h1>Heading</h1>');
    expect(html).toContain('<table>');
    expect(html).toContain('[Image: secret]');
    expect(html).not.toContain('<img');
    expect(html).toContain('&lt;img');
  });

  test('rejects executable, relative, protocol-relative, and entity-obfuscated links', () => {
    for (const url of ['javascript:alert%281%29', 'data:text/html,hi', '/api/v1/logout', '//example.com', 'jav&#x61;script:alert%281%29']) {
      expect(renderMarkdown(`[click](${url})`)).not.toContain('<a ');
    }
    expect(renderMarkdown('[web](https://example.com)')).toContain('rel="noopener noreferrer"');
  });

  test('escapes attribute injection and Alpine directives', () => {
    const html = renderMarkdown('<div x-init="alert(1)">raw</div>\n\n```js\" x-init=\"alert(1)\n<img onerror=alert(1)>\n```');
    expect(html).not.toContain('<div x-init');
    expect(html).not.toContain('<img');
    expect(html).not.toContain('class="language-js" x-init=');
  });

  test('bounds input and output elements', () => {
    expect(() => renderMarkdown('x'.repeat(256 * 1024 + 1))).toThrow('256 KiB');
    expect(() => renderMarkdown('one\n\n'.repeat(1000))).toThrow('too many elements');
  });
});

describe('JSON previews', () => {
  test('preserves original numbers, duplicate keys, and scalar types', () => {
    const html = renderJSON('{"id":9007199254740993,"id":1e400,"string":"003","nil":null}');
    expect(html).toContain('9007199254740993');
    expect(html).toContain('1e400');
    expect(html).toContain('&quot;003&quot;');
    expect(html).toContain('null');
    expect(renderJSON('false')).toContain('false');
    expect(renderJSON('[]')).toContain('<details open>');
  });

  test('renders malicious strings and object keys as escaped text', () => {
    expect(renderJSON('{"__proto__":"<img src=x onerror=alert(1)>","x-init":"alert(1)"}')).not.toContain('<img');
    expect(renderJSON('"</div><script>alert(1)</script>"')).not.toContain('<script>');
  });

  test('rejects invalid JSON and bounds nesting and node counts', () => {
    expect(() => renderJSON('{"a":}')).toThrow('Invalid JSON');
    expect(() => renderJSON('['.repeat(34) + '0' + ']'.repeat(34))).toThrow('nesting');
    expect(() => renderJSON(JSON.stringify(Array(2001).fill(1)))).toThrow('element limit');
  });
});
