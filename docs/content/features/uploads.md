---
title: Uploads
description: >-
  Upload files and folders to FileMonk, resume an interrupted upload, choose what
  happens to duplicate names, and set limits on size and file type.
---

# Uploads

Open a project folder and drop files or folders onto the listing. You can also
select **Upload**, or open the menu beside it for **Upload folder** and **Upload
with an expiry**. Your role needs permission to upload, and **Upload folder** also
needs permission to create folders. FileMonk recreates the folder tree and reuses
folders that exist.

There are other ways in:

| From | Use |
|---|---|
| A script, for one file at a time | [One multipart request](../api/overview.md#single-request-upload) |
| A script, for large files | [Resumable uploads](../api/resumable-uploads.md) |
| A file manager or rclone | [WebDAV](../api/webdav.md) |
| Someone without an account | [A file-drop link](sharing.md#collect-files-with-a-file-drop) |

## Pause and resume

An upload in a project continues from the last byte the server stored. When the
network drops, or when you select **Pause**, the upload stays in the panel. To
continue, choose the original file under **Reselect file**.

This also works after you reload the page or restart the browser. Open the same
folder, and the unfinished upload is listed. FileMonk compares the file you choose
with the part it already has before it continues. This needs HTTPS or `localhost`.

The server discards an upload that receives nothing for 24 hours. The **×** button
cancels it at once. Signing out clears the list of unfinished uploads in that
browser.

Uploads into a folder that someone shared with you, and through a file-drop link,
are a single request. They cannot resume.

## When the name is taken

FileMonk asks once, before anything uploads, and the answer covers every file
whose name is taken. The other files upload as usual.

- **Replace** adds a new version of the file and keeps the old one in its
  [version history](versions.md). You see this choice if you may delete files.
- **Keep both** stores the new file under a numbered name, such as
  `report (1).pdf`.
- **Skip** leaves the file in the folder alone.

**Cancel** uploads nothing. A file and a folder cannot share a name in the same
folder either.

## Watch a folder

To get an email when other people add files to a folder, open its menu and select
**Watch folder**. Choose whether to include its subfolders. A bell marks the folders
you watch. This works in projects and in folders shared with you, but only if the
server [can send email](../deployment.md#email-notifications).

New versions, restored versions and copies count as new files. Your own uploads do
not, and neither do files that are only moved, renamed, or restored from the trash.
You get at most one email an hour for each project.

Files that arrive through your own file-drop link count as your uploads. You get the
[file-drop email](../deployment.md#optional-emails) about them, not this one.

To stop, select **Stop watching** in the same menu or on the **Account** page, which
lists every folder you watch. You can watch up to 100 folders.

## Limits

An administrator sets these under **Administration > Settings > Files**.

| Limit | Default | Where else it can be set |
|---|---|---|
| Largest file | 10 GiB | Each team. The smallest value among the project's teams replaces the instance value, even if it is higher. |
| Allowed file extensions | All | None |
| Lifetime of new files | No expiry | Folder, project, and team. See [Storage and retention](storage.md#file-lifetimes). |

Shared folders and file-drop links never accept a file over 2 GiB, even if the
limit above is higher.

The extension list checks names only. It does not look inside files and does not
replace a virus scanner.

An upload must also fit the project's storage limit and the uploader's. FileMonk
checks both at the start and again when it publishes the file. See
[storage limits](storage.md#limit-precedence).

## Storage used during an upload

FileMonk stores the parts of an upload first and then assembles the final file, so
an upload needs about twice its size for a while. The parts are deleted two hours
after the upload finishes. This happens in the configured storage and not in the
server's temporary directory.

FileMonk computes a SHA-256 checksum while the bytes arrive and checks it again
when it assembles the file. A
[background job](storage.md#integrity-checks) compares stored files with their
checksums later.
