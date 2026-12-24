import { api } from './main.js';
import * as u from './utils.js';

async function readEntry(entry, parents, batch) {
  if (entry.isFile) {
    const file = await new Promise((resolve, reject) => entry.file(resolve, reject));
    batch.files.push({ file, parents });
    return;
  }
  if (!entry.isDirectory) return;

  const folders = [...parents, entry.name];
  batch.folders.push(folders);
  const reader = entry.createReader();
  while (true) {
    const children = await new Promise((resolve, reject) => reader.readEntries(resolve, reject));
    if (!children.length) return;
    for (const child of children) await readEntry(child, folders, batch);
  }
}

export function folderUpload({ basePath, folderID, canCreateFolders, enabled }) {
  return {
    preparingFolders: false,

    onDrop(event) {
      this.dragDepth = 0;
      this.isDragging = false;
      if (!event.dataTransfer?.types?.includes('Files')) return;
      event.preventDefault();
      if (!enabled || this.preparingFolders) return;

      const entries = Array.from(event.dataTransfer.items, item => item.webkitGetAsEntry?.()).filter(Boolean);
      if (!entries.some(entry => entry.isDirectory)) {
        this.enqueue([...event.dataTransfer.files]);
        return;
      }
      this.prepareFolders(async batch => {
        for (const entry of entries) await readEntry(entry, [], batch);
      });
    },

    pickFolder(event) {
      const files = [...event.target.files];
      event.target.value = '';
      if (!files.length) return;
      this.prepareFolders(batch => {
        batch.files = files.map(file => ({ file, parents: file.webkitRelativePath.split('/').slice(0, -1) }));
      });
    },

    async prepareFolders(collect) {
      if (this.preparingFolders) return;
      if (this.isUploading) {
        u.toast('Wait for the current uploads to finish before uploading a folder.', 'warning');
        return;
      }
      if (!canCreateFolders) {
        u.toast('Your role cannot upload folders.', 'error');
        return;
      }
      this.preparingFolders = true;
      try {
        const batch = { folders: [], files: [] };
        await collect(batch);
        const children = new Map();
        const listChildren = async parent => {
          const folders = await api('folderUpload', `${basePath}/folders/tree?parent_id=${parent}`, 'GET', null, { silent: true });
          return new Map((folders || []).map(folder => [folder.name, folder.id]));
        };
        const ensurePath = async names => {
          let parent = folderID;
          for (const name of names) {
            if (!children.has(parent)) children.set(parent, await listChildren(parent));
            const siblings = children.get(parent);
            if (!siblings.has(name)) {
              try {
                const folder = await api('folderUpload', `${basePath}/folders`, 'POST', { name, parent_id: parent }, { silent: true });
                siblings.set(name, folder.id);
                children.set(folder.id, new Map());
              } catch (err) {
                if (err.status !== 409) throw err;
                const existing = (await listChildren(parent)).get(name);
                if (!existing) throw err;
                siblings.set(name, existing);
              }
            }
            parent = siblings.get(name);
          }
          return parent;
        };
        const findPath = async names => {
          let parent = folderID;
          for (const name of names) {
            if (!children.has(parent)) children.set(parent, await listChildren(parent));
            parent = children.get(parent).get(name);
            if (!parent) return null;
          }
          return parent;
        };
        const createFolders = async entries => {
          for (const folder of batch.folders) await ensurePath(folder);
          for (const entry of entries) entry.folderID ||= await ensurePath(entry.parents);
          return entries;
        };
        const uploads = [];
        for (const { file, parents } of batch.files) {
          const destination = await findPath(parents);
          uploads.push({ file, parents, folderID: destination, newFolder: !destination, relativeName: [...parents, file.name].join('/') });
        }
        if (uploads.length) await this.enqueueUploads(uploads, createFolders);
        else if (batch.folders.length) {
          await createFolders([]);
          u.reload('Folders uploaded');
        }
      } catch (err) {
        u.toastError(err);
      } finally {
        this.preparingFolders = false;
      }
    },
  };
}
