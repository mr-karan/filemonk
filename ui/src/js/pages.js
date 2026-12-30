import { api } from './main.js';

const limit = 1000;

// Yields the data of each page of a list.
export async function* pages(name, path) {
  let offset = 0;
  let total;
  do {
    const response = await api(name, `${path}?limit=${limit}&offset=${offset}`, 'GET', null, { silent: true, raw: true });
    const { data, page } = await response.json();
    yield data;
    total = page.total;
    offset += limit;
  } while (offset < total);
}

// The tree leaves out the files, but refuses a folder with more than 10,000
// subfolders. Only that one is read in pages.
export async function subfolders(name, basePath, id) {
  try {
    return await api(name, `${basePath}/folders/tree?parent_id=${id}`, 'GET', null, { silent: true });
  } catch (err) {
    if (err.status !== 400) throw err;
  }
  const folders = [];
  for await (const folder of pages(name, `${basePath}/folders/${id}`)) {
    folders.push(...folder.folders);
    // Files come after the last folder.
    if (folder.files.length) break;
  }
  return folders;
}
