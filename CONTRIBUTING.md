# Contributing

Bug fixes, tests, documentation, storage backends, and work on sharing, roles,
and permissions are welcome without asking first.

For a new feature, open an issue first and describe the problem you hit, so we can
agree on the approach before you write it. FileMonk covers projects, folders,
files, sharing, and access control for one organisation per install. Features that
build on those are the easiest to accept.

## Setting up

You need Go 1.26+, Bun, Docker, and `just`. `just dev` runs PostgreSQL and
SeaweedFS in Docker.

```sh
git clone https://github.com/mr-karan/filemonk
cd filemonk
cp config.sample.huml config.huml
# Set auth.jwt_secret to the output of: openssl rand -base64 48
just dev
```

`docker compose up -d` is the shortcut. It starts PostgreSQL, SeaweedFS, and the
API, and seeds an administrator. See
[Development](https://filemonk.mrkaran.dev/development/) for the detail and for how
to create an administrator against a non-Docker database.

Run `just --list` to see the available targets.

## Before you open a pull request

```sh
just check
```

It runs the linters, the generated-code check and the tests, and CI runs the
same thing. The Go tests need the database from `just db-up`. The tests also
hold the conventions a linter cannot: a failure names the rule it protects.

If you touch the frontend, run `just build-frontend`. The production binary
embeds `ui/dist` under the `embed` build tag, so an unbuilt template or
stylesheet change does not appear in a `just build-prod` binary.

`just test-e2e-frontend` runs the browser tests. It builds the server and starts
copies of it with their own databases, so it only needs `just db-up`, and several
checkouts can run it at once. It takes Playwright arguments:

```sh
just test-e2e-frontend
just test-e2e-frontend e2e/files.spec.ts -g "expiry"
```

To test a server that is already running, use `cd ui && bun run test:e2e` with
`FILEMONK_URL`. A few specs write fixture rows straight to the database; they
default to the Compose database, so set `FILEMONK_TEST_DATABASE_URL` when your
server uses another one.

For a change to the documentation, run `just docs-check`. It builds the site and
checks its links, titles, and descriptions, and CI runs the same thing.

## Testing SSO locally

`just dex` starts [Dex](https://dexidp.io), a small OIDC provider, on
`127.0.0.1:5556` with the accounts in `dev/dex.yaml` (password `devpass123`).
Point `just dev` at it by adding this to `config.huml` and restarting:

```huml
auth::
  oidc::
    dex::
      issuer_url: "http://127.0.0.1:5556/dex"
      client_id: "filemonk"
      client_secret: "filemonk-dev-secret"
      display_name: "Dex"

features::
  enable_oidc: true
```

The login page then offers **Sign in with Dex**. `alex@example.com` and
`sam@example.com` link to the seeded accounts, `newcomer@example.com` has no
account, and `outsider@example.org` is outside `example.com` once you set the
allowlist under **Admin → Settings → Accounts**. This works with `just dev`
only: under `just dev-docker` the server runs in a container and cannot reach
Dex at `127.0.0.1`.

## What a reviewable change looks like

- One concern per pull request. A fix plus a refactor plus a rename is three
  pull requests.
- A test that fails without your change. For a bug fix this is the whole
  argument that the bug existed.
- A schema change ships as a new numbered pair in
  `internal/database/migrations/`, up and down. A released migration is
  pinned by hash, because somebody has already run it.
- An access-control change needs a test for the denial, not only the success.
  A grant that permits too much passes every happy-path test.
- Commit messages in the imperative: `fix: persist storage_key on overwrite`.

## Reporting bugs

Include the version or commit, your configuration with credentials removed,
what you did, what happened, and what you expected. A `curl` that reproduces
it is worth more than a description of it.

For anything with a security impact, read [SECURITY.md](SECURITY.md) instead
and do not open a public issue.

## Licence

FileMonk is AGPL-3.0. Contributions are accepted under the same licence. There
is no separate contributor licence agreement to sign.
