---
title: Sharing
description: >-
  Share a FileMonk file or folder by public link, collect files with a file drop,
  or give one person or team access to a single folder.
---

# Sharing

Select **Share** in the menu of a file or folder. The dialog has two tabs, and
they do different things.

| | **Links** tab | **People** tab |
|---|---|---|
| Who gets in | Anyone who has the link | The person or team you name |
| Account needed | No | Yes |
| What they can do | View and download, or only upload | What the share role allows |
| Where they find it | Wherever you sent the link | **Shared with me** |

Use a link to send something. Use **People** when you work on the files together,
or when you need to know which person did what. Your project role must be `editor`
or `admin`, or a custom role that includes sharing.

## Send files with a public link

![The Links tab of the share dialog, with an optional password, an expiry, a download limit, and two existing links](../screenshots/07-share-link.png){ width="1760" height="1180" }

Open the **Links** tab, choose the options, and select **Create link**. Copy the
address before you close the dialog. FileMonk stores only a hash of it and cannot
show it again. If you lose the address, create a new link and revoke the old one.

- **Password.** Visitors see nothing about the file, not even its name, until they
  enter it.
- **Expires.** The dialog selects seven days unless an administrator changed the
  default. An administrator can also set a maximum.
- **Download limit.** The link stops working after this many downloads. A folder
  downloaded as a ZIP counts once.

!!! note
    A link without a password opens for anyone who has the address. Set an expiry
    or a password when you send it to more than one person.

A link to a folder also covers everything below it. Visitors can open subfolders,
download single files, or download all of it as a ZIP. A ZIP holds up to 10,000
entries and 10 GiB of files.

![The page at a public folder link: four files with sizes and dates, and a button to download everything as a ZIP](../screenshots/19-public-folder.png){ width="1290" height="720" }

If you replace a file, its links serve the new version. Visitors cannot see
earlier versions.

### Revoke a link

Open the share dialog and delete the link. It stops working at once. A download
that has already been redirected to S3 storage can still start for up to two
minutes.

Anyone who can share in the project can revoke any link in it, including links
that other people made.

A revoked, expired, used-up, or mistyped link always shows the same "Link
unavailable" page. Nobody can tell from it whether a link ever existed.

## Collect files with a file drop

![A file-drop page titled Send files, which says only people with access to the folder can see what is sent](../screenshots/18-file-drop.png){ width="960" height="840" }

A file drop is a link to a folder that only accepts uploads. Visitors cannot list
or download anything, including their own upload.

An administrator must first turn on **Administration > Settings > Sharing > Allow
file-drop links**. Then open **Share** on a folder, go to **Links**, and turn on
**Accept uploads (file drop)**.

These limits always apply to visitors:

- Each file can be at most 2 GiB, or the project's file-size limit if that is
  smaller.
- A link accepts 30 files in ten minutes from all visitors together, and one
  address can send 30 files in ten minutes across all links. An administrator can
  change this number in the [configuration](../configuration.md).
- A file whose name is already in the folder is refused.
- An interrupted upload starts again from the beginning.

The files count toward the storage limit of the person who created the link, and
the audit log records the visitor as anonymous.

!!! warning "Set a storage limit first"
    Anyone who has the link can upload until the project or its owner runs out of
    space. Set a [storage limit](storage.md#limit-precedence) on a project before
    you create a file drop in it.

## Give a person or team access

![The People tab of the share dialog, with a search field for a person or team and a role](../screenshots/06-share-dialog.png){ width="1760" height="1180" }

Open the **People** tab, find the person or team, and choose a role.

| Role | Can do |
|---|---|
| `viewer` | View and download |
| `uploader` | Also upload and create folders, but not rename or delete |
| `editor` | Also rename and delete what is inside |

Administrators can add [custom share roles](rbac.md#custom-roles). If someone gets
access in several ways, the permissions add up.

Access to a folder covers everything below it and nothing above it. The person does
not become a member of the project, and cannot see its other folders, its members,
or its audit log.

Some actions stay with project members:

- Someone with access to a folder can rename it but not delete it. They also
  cannot delete a folder that contains one shared with them.
- They cannot move files or folders.
- They cannot restore from the trash. What they delete goes to the project's
  trash, so a member can restore it.
- They cannot mount the folder over WebDAV unless they are also a member of the
  project.

To end the access, remove the entry in the **People** tab.

## Rules for the whole instance

Administrators set these under **Administration > Settings > Sharing**.

| Setting | Default | Effect |
|---|---|---|
| **Allow public share links** | On | When off, nobody can create a link, and existing links stop working. |
| **Require a password** | Off | When on, existing links without a password stop working too. |
| **Allow file-drop links** | Off | When turned off again, existing file drops stop accepting files. |
| **Default expiry** | 7 days | What the dialog selects. `0` means never. |
| **Maximum expiry** | No maximum | A longer request is shortened to this. |

These settings apply to links that already exist, not only to new ones. If your
team has sent links without passwords, they stop working when you require one.

## What the audit log records

The log records each link created or revoked, each download through a link with
the visitor's address, each file-drop upload, and each change to a person's
access. The actions are `share.create`, `share.revoke`, `share.access`,
`share.upload`, and `share.grant`.

Every download through a link adds to its count. If the server cannot save the
count, it refuses the download.

## From a script

Set `FILEMONK_TOKEN` to a [token](../api/overview.md) that can write.

```bash
API=https://files.example.com/api/v1

# Create a public link. Its address is in data.url, and only this response has it.
# Keep data.id to revoke the link.
curl --fail-with-body -X POST "$API/projects/marketing/share-links" \
  -H "Authorization: Bearer $FILEMONK_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"resource_path":"Clients/Acme","max_downloads":10}'

# Give a person and a team access to a folder.
curl --fail-with-body -X POST "$API/projects/marketing/shares" \
  -H "Authorization: Bearer $FILEMONK_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "resource_path": "Clients/Acme",
    "role": "viewer",
    "subjects": [
      {"type": "user", "email": "dev@example.com"},
      {"type": "group", "name": "Design"}
    ]
  }'

# Download from a link that has a password.
curl --fail-with-body -OJ "$API/s/$LINK_TOKEN/download" \
  -H "X-Share-Password: $LINK_PASSWORD"

# Send a file to a file drop.
curl --fail-with-body "$API/s/$LINK_TOKEN/upload" -F file=@report.pdf
```

To create a file drop, add `"allow_upload": true` to a folder link. Read
`expires_at` in the response, because the server shortens an expiry that passes
the maximum. A link created without an expiry has none, unless the instance sets a
maximum.

After five wrong passwords in a minute, a link answers `429` until the minute has
passed. The [endpoint reference](../api/overview.md#sharing) lists the rest.
