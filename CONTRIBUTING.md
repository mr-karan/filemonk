# Contributing

FileMonk is a focused file-sharing server. Before you write a feature, open an
issue and describe the problem you hit. I would rather talk about scope first
than reject a finished pull request, and the fastest way to have a patch
declined is for it to add a subsystem the project has decided not to grow.

## What the project will not become

- Not a Nextcloud replacement. No calendar, mail, office suite, or plugin
  system.
- Not multi-tenant. There is no `organizations` table and there will not be
  one. One install serves one organisation.
- Not a sync client host. FileMonk speaks HTTP and WebDAV. Desktop sync is
  somebody else's project.

Bug fixes, tests, documentation, storage backends, and work on the existing
sharing and RBAC model are all welcome without asking first.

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
API, and seeds an administrator. See `docs/content/getting-started.md` for the
detail and for how to create an administrator against a non-Docker database.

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

Browser tests run against a server you start with `just dev`.
`just test-e2e-frontend` seeds the two accounts they sign in as
(`alex@example.com` and `sam@example.com`, password `devpass123`) and runs the
suite:

```sh
just dev                 # in one terminal
just test-e2e-frontend   # in another
```

Set `FILEMONK_URL` if the server is not on `http://localhost:8080`. A few specs
write fixture rows straight to the database; they default to the Compose
database, so set `FILEMONK_TEST_DATABASE_URL` when your server uses another one.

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
