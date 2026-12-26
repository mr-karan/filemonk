---
title: Storage and retention
description: >-
  Choose S3 or local storage for FileMonk, set storage limits and file lifetimes,
  and learn how the trash, deletion, and integrity checks work.
---

# Storage and retention

FileMonk keeps file contents in one storage backend and everything else in
PostgreSQL. This page covers where the contents go, how much people can store, and
when files disappear.

## Choose a backend

| | S3-compatible | Local directory |
|---|---|---|
| Works with | AWS S3, Cloudflare R2, Backblaze B2, MinIO, SeaweedFS | Any writable directory |
| Downloads | Mostly straight from the store to the browser, through an address that lasts two minutes | Through FileMonk |
| More than one server | Yes | Only on a shared filesystem |
| Backups | The bucket and the database | The directory and the database |

Set `storage.default_backend` to `s3` or `local`. Every project uses that backend.
Nobody can choose another one for a project, and FileMonk cannot move files
between backends.

These downloads pass through FileMonk even on S3: links with a password or a
download limit, personal workspaces, ZIP files, and PDF previews.

### Settings that become permanent

The first start copies the `storage` settings into the database. From then on you
manage them under **Administration > Settings > Storage**, and FileMonk ignores the
values in the file and the environment. If the two differ, the log says so.

Once a location holds files, its type, endpoint, bucket, directory, and addressing
style are fixed. You can still change its name, region, public endpoint, and
credentials.

FileMonk always records a local location, even if you use S3. Set
`storage.local.root_dir` to a writable path in both cases.

### The public endpoint

`endpoint` is the address FileMonk uses to reach the store. `public_endpoint` is
the address a browser uses, if it is different. A container name such as
`http://seaweedfs:9000` works for FileMonk and not for a browser. Leave
`public_endpoint` empty when both use the same address.
[Deployment](../deployment.md#the-object-store-needs-a-public-address-too) shows
how to publish it.

### Credentials

S3 credentials come from one of two places:

- **Outside the database.** The access key in your configuration, or the usual AWS
  sources such as the environment or an instance role.
- **Stored.** A key that an administrator enters in the web interface. FileMonk
  encrypts it with `settings.encryption_key`, so a lost key means lost credentials.
  See [the encryption key](../deployment.md#the-encryption-key).

FileMonk writes, reads, and deletes a test object before it saves new credentials.

[](){ #4-what-a-lifetime-is }

## File lifetimes

Two periods follow each other:

1. The **lifetime** decides when a file expires. An expired file moves to the
   trash.
2. The **trash retention** decides how long the file stays in the trash. People
   can restore it during this time. After that it is gone.

A file with a lifetime of 7 days and a trash retention of 30 days is kept for 37
days in total. By default files never expire, and the trash keeps them for 30 days.

Set a default lifetime on a folder, a project, a team, or the instance. To set one
for a single upload, open the menu next to **Upload** and select **Upload with an
expiry**, or send it through the API. A folder with a default shows it in the listing.

!!! warning "A trash retention of 0 keeps everything"
    `0` means that the trash is never emptied. Expired files then use storage
    forever.

### Set a maximum lifetime

**Maximum file lifetime** under **Administration > Settings > Files** caps the
lifetime of every new file. A file without a lifetime gets the maximum. A request
for a longer lifetime, or for none, is refused with HTTP 400.

Saving a maximum does not change the files you already have. FileMonk shows how
many files it would affect in each project. Select **Apply to existing files** to
shorten them. The clock starts when you select it, so no file expires at once
because of its age. The audit log records the change.

## Limit precedence

FileMonk uses the first value that is set, reading from the left.

| Limit | Order |
|---|---|
| Project storage | Project, then the smallest value among its teams, then the instance default |
| Personal workspace storage | The owner's own limit, then the instance default |
| One person's storage in all projects | The person's own limit, then the instance default |
| Largest file | Smallest value among the project's teams, then the instance setting |
| Lifetime in a project | The upload, the nearest folder, the project, the shortest among its teams, then the instance default |
| Lifetime in a personal workspace | The upload, the nearest folder, then the instance default for personal workspaces |
| Maximum lifetime | The instance maximum. A personal workspace uses the lower of that and its own maximum. |
| Trash retention | The instance setting |

An instance storage limit of `0` means no limit.

An upload must fit the limit of the project and the limit of the person. Both count
the current file and its [earlier versions](versions.md), and neither counts the
trash. Each version counts for the person who uploaded it. A file sent through a
file drop counts for the person who made the link.

People see their own usage on the **Account** page. Administrators see it under
**Administration > Users**, and can set limits for one person there.

An upload reserves its space from both limits before the server stores any of it, so
another upload cannot take that space. The reservation of a resumable upload ends
after an hour without progress. A person's usage includes reserved space. A project's
usage does not, so a project can refuse an upload before its usage reaches the limit.

Someone who is over a limit can still delete files, or replace a file with a smaller
one.

## Deletion

Deleting a file moves it to the trash with all its versions. A project
administrator can delete it from the trash before the retention period ends.

The contents stay in storage for two more hours. A backup copies the database
first and the files second, so a file deleted between those two steps must still be
there to copy.

!!! warning "Slow backups"
    If a backup takes more than two hours, raise this period. Otherwise the backup
    can list a file whose contents are gone. See
    [the two-hour rule](../operations/backups.md#the-two-hour-rule).

One background job, `object_reaper`, removes the contents from storage. It runs
every five minutes and retries a failed deletion after 15 minutes. Watch
`filemonk_pending_object_deletions`. If it only grows, FileMonk cannot delete from
your store, and you pay for files that nobody can see.

Deleting a personal workspace also goes through the trash.

## Integrity checks

FileMonk stores a SHA-256 checksum for every upload. Every 30 minutes the
`storage_reconciler` job checks part of the storage and continues from there the
next time:

- For up to 500 files and versions, it checks that the contents exist.
- For up to 10 files and versions of 64 MiB or less, it reads the contents again
  and compares the checksum. It does not verify larger files. After it has read
  every file, it waits 7 days before it starts again. If it could not read a file,
  it does not wait.
- It reports uploads that have made no progress for 24 hours.
- Every 7 days it lists the whole storage and reports objects that the database does
  not know, for example after you restored an older database. The server log names each
  one. It leaves out objects written in the last 15 minutes and anything that FileMonk
  did not store. If two FileMonk servers share a bucket, each reports the other's
  objects.

The job reports problems and never changes a file, because it cannot know which
copy is right. A file with missing or changed contents still looks normal in every
listing, so load the [alert rules](../operations/monitoring.md#alerts). To repair
one, restore it from a backup, then run `storage_reconciler` under
**Administration > Jobs**. A run that you start yourself does not wait 7 days.

On S3, reading files for this check counts as data transfer from the bucket, and
listing needs one request for every 1,000 objects. The credentials must be allowed
to list the bucket (`s3:ListBucket`), or the job fails.
