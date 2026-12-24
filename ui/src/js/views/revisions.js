import { api } from '../main.js';
import { uploadFile, uploadStatusText } from '../upload.js';
import { uploadEndpoint } from '../upload-recovery.js';
import * as u from '../utils.js';

function component({ slug, userID, fileID, folderID, name, revisionID }) {
  return {
    busy: false,
    uploading: false,
    progress: 0,
    status: '',
    async restore(sourceID) {
      if (!await u.confirm({
        title: 'Restore this version?',
        detail: 'It becomes the current version. If the file is at its version limit, the oldest version is removed.',
        action: 'Restore',
        variant: 'primary',
      })) return;
      this.busy = true;
      try {
        await api('versions', `/projects/${slug}/files/${fileID}/revisions/${sourceID}/restore`, 'POST', { expected_revision_id: revisionID });
        u.reload('Version restored');
      } finally { this.busy = false; }
    },
    async replace(event) {
      const file = event.target.files?.[0];
      if (!file || this.busy) return;
      this.busy = true;
      this.uploading = true;
      this.progress = 0;
      this.status = 'Uploading…';
      try {
        await uploadFile({
          endpoint: uploadEndpoint(slug), file, scope: { slug, folderID, userID },
          metadata: { filename: name, folder_id: folderID, conflict_policy: 'replace', replace_file_id: fileID, expected_revision_id: revisionID },
          onProgress: percent => {
            this.progress = percent;
            this.status = `${percent}% uploaded`;
          },
        });
        u.reload('New version uploaded');
      } catch (err) { this.status = uploadStatusText(err); }
      finally {
        this.uploading = false;
        this.busy = false;
        event.target.value = '';
      }
    },
  };
}
document.addEventListener('alpine:init', () => { window.Alpine.data('revisionsView', component); }, { once: true });
