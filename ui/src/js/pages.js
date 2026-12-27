import { api } from './main.js';

const limit = 1000;

// Reads a list that the API returns in pages.
export async function* pages(name, path) {
  let offset = 0;
  let total;
  do {
    const page = await api(name, `${path}?limit=${limit}&offset=${offset}`, 'GET', null, { silent: true });
    yield page;
    total = page.total;
    offset += limit;
  } while (offset < total);
}

// The tree leaves out the files, but refuses a folder with more than 10,000
// subfolders. Only that one is read in pages.
export async function subfolders(name, basePath, id) {
  try {
    return await api(name, `${basePath}/folders/tree?parent_id=${id}`, 'GET', null, { silent: true }) || [];
  } catch (err) {
    if (err.status !== 400) throw err;
  }
  const folders = [];
  for await (const page of pages(name, `${basePath}/folders/${id}`)) {
    folders.push(...page.folders);
    // Files come after the last folder.
    if (page.files.length) break;
  }
  return folders;
}
