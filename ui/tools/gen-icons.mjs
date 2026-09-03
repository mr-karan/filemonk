// One-shot generator: builds ui/src/static/icons.svg as a <symbol> sprite
// from lucide-static.
//
// The sprite is committed, so lucide-static is NOT a project dependency.
// To add an icon: append it to ICONS, then from ui/ run
//
//   bun add --dev lucide-static && bun tools/gen-icons.mjs src/static/icons.svg
//   bun remove lucide-static
//
// and commit the regenerated sprite.
import { readFile, writeFile } from 'node:fs/promises';
import path from 'node:path';

const ICONS = [
  // Navigation / shell
  'menu', 'x', 'search', 'plus', 'more-vertical',
  'chevron-right', 'chevron-left', 'arrow-left', 'refresh-cw',
  'sun', 'moon', 'monitor', 'log-out', 'settings',
  // Files & folders
  'folder', 'folder-open', 'folder-plus',
  'file', 'file-text', 'file-code', 'file-archive',
  'image', 'video', 'music', 'hard-drive', 'database',
  'upload', 'download', 'copy', 'trash-2', 'pencil', 'eye', 'link-2',
  // Sharing & auth
  'share-2', 'key-round', 'shield-check', 'lock', 'users', 'user', 'user-plus', 'mail',
  // Status & feedback
  'check', 'alert-triangle', 'alert-circle', 'info',
  'clock', 'activity', 'loader-circle', 'inbox',
];

const src = path.join(import.meta.dirname, '../node_modules/lucide-static/icons');
const out = [];

for (const name of ICONS) {
  const raw = await readFile(path.join(src, `${name}.svg`), 'utf8');
  // Strip the outer <svg> wrapper; keep only the drawing primitives.
  const body = raw
    .replace(/^[\s\S]*?<svg[^>]*>/, '')
    .replace(/<\/svg>\s*$/, '')
    .trim()
    .split('\n')
    .map((l) => `    ${l.trim()}`)
    .join('\n');

  out.push(
    `  <symbol id="icon-${name}" viewBox="0 0 24 24" fill="none" stroke="currentColor" `
    + `stroke-width="2" stroke-linecap="round" stroke-linejoin="round">\n${body}\n  </symbol>`,
  );
}

const sprite = `<!-- Generated from lucide-static (ISC). Do not edit by hand. -->
<svg xmlns="http://www.w3.org/2000/svg" style="display:none">
${out.join('\n')}
</svg>
`;

await writeFile(process.argv[2], sprite);
console.log(`wrote ${ICONS.length} icons -> ${process.argv[2]}`);
