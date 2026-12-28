---
title: Upgrading
description: >-
  Upgrade a FileMonk server to a new release, pin a version, check the result,
  and return to the earlier release from a backup.
---

# Upgrading

Read the [release notes](https://github.com/mr-karan/filemonk/releases) for every
version between yours and the new one. They name changes that need action.

## Upgrade a Compose install

1. Take a [backup](backups.md). After a migration it is the only way back, unless the
   release notes describe another one.

2. Note the running version, in case you need it again:

    ```bash
    curl -fsS http://localhost:8080/health/ready
    ```

3. Fetch the new images and restart. The `migrate` service updates the database
   before the server starts.

    ```bash
    docker compose pull
    docker compose up -d --wait
    ```

4. Check the version again, then open a project and download a file.

Do not download a new `docker-compose.yml` as a matter of routine. The release
notes say when it changed. Compare the two files first if you edited yours.

### Pin a version

The Compose file uses the `latest` image unless you name one. To choose when you
upgrade, set the image in `.env`:

```bash
FILEMONK_IMAGE=ghcr.io/mr-karan/filemonk:v0.8.0
```

Change the tag to upgrade, then run step 3.

## Upgrade a binary install

1. Take a backup.
2. Download the archive for your platform and `checksums.txt` from the
   [latest release](https://github.com/mr-karan/filemonk/releases/latest), and
   check the archive with `sha256sum -c checksums.txt --ignore-missing`. On
   macOS, use `shasum -a 256` in place of `sha256sum`.
3. Stop the server and replace `filemonk-server`.
4. Run `filemonk-server -migrate` with the same configuration as the server.
5. Start the server.

With several replicas, stop them all before the migration. Older replicas are not
tested against a newer database.

## Return to the earlier release

If the release notes say that the new version did not change the database, set the
earlier image tag and run `docker compose up -d --wait`.

If it did, look for another way back in the release notes. If they have none,
restore the backup you took in step 1 and start the release that made
it. Follow [restoring for real](backups.md#restore-a-backup). Files uploaded
after the backup are lost.

Do not run the down migrations on a server you care about. The first one deletes
every FileMonk table. The fourth, added in v0.1.3, refuses to run once someone has
a personal workspace or while an account is deactivated.
