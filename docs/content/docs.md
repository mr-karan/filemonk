---
title: Documentation
description: >-
  Find the FileMonk page you need: install the server, set up access and storage,
  use it day to day, automate it, and keep it running.
---

# FileMonk documentation

FileMonk is a file-sharing server that you run for one team or organisation.
Files live in **projects**. People reach a project through a role, and you can
share a single file or folder with someone who has no role in it.

New here? Follow the [quick start](getting-started.md). It takes one Compose
file and ends with your first shared folder.

## Install

- [Quick start](getting-started.md) runs FileMonk on your machine with Docker
  Compose.
- [Deployment](deployment.md) puts it on a server behind a reverse proxy. Read
  it before you store real files, because the first start fixes some choices.

## Set up

- [Configuration](configuration.md) lists every setting and the environment
  variable for it.
- [Authentication](features/authentication.md) covers invitations, sign-up,
  passwords, and single sign-on.
- [Roles and teams](features/rbac.md) decides who can do what.
- [Storage and retention](features/storage.md) covers buckets, storage limits,
  file lifetimes, and the trash.

## Use

- [Uploads](features/uploads.md) covers the browser, folders, duplicate names,
  and resuming.
- [Sharing](features/sharing.md) covers public links, file drops, and access for
  one person or team.
- [File previews](features/previews.md) lists what opens in the browser.
- [Version history](features/versions.md) brings back an earlier copy of a file.

## Automate

- [REST API](api/overview.md) covers tokens, endpoints, and errors.
- [Resumable uploads](api/resumable-uploads.md) describes the upload protocol for
  large files.
- [WebDAV](api/webdav.md) mounts a project in a file manager or rclone.
- [Service accounts](guides/service-accounts.md) give CI jobs their own tokens.
- [AI agents](guides/agents.md) find, read, write, and share files over MCP.
- [Webhooks](guides/webhooks.md) send file and folder changes to another system.

## Operate

- [Upgrading](operations/upgrading.md) moves to a new release.
- [Backups and restore drills](operations/backups.md) backs up both the database
  and the files, and proves that the backup restores.
- [Monitoring](operations/monitoring.md) lists the health checks, metrics, and
  alerts.

## Reference

- [Architecture](architecture.md) explains how the parts fit and why.
- [Development](development.md) sets up a source checkout and runs the tests.
- [Roadmap](roadmap.md) lists planned work.

Found a mistake or a gap? [Open an issue](https://github.com/mr-karan/filemonk/issues).
