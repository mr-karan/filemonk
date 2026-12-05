# FileMonk

Go server (chi, pgx/PostgreSQL, sqlc) that renders every page with
`html/template`; `ui/` holds the templates and a small Oat + Alpine bundle
built with bun. There is no SPA and no frontend dev server. Config is HUML.

`just check` is the gate before a commit: golangci-lint (errors wrapped with
`%w` and matched with `errors.Is`, import groups, context first, random v4
IDs), generated sqlc code, and the tests, which also hold the conventions a
linter cannot (`internal/conventions`, `internal/web/ui_test.go`,
`internal/e2e/route_conventions_test.go`, pinned migrations). The Go tests
need the database from `just db-up`. `just --list` shows the rest.

What the checks cannot hold:

- The server renders the page; Alpine handles what happens after a click.
  Anything visible on first paint belongs in a template, not in JS state.
- Reach for an Oat primitive (`.card`, `.badge`, `<dialog>`, `ot-dropdown`,
  `data-field`) before writing CSS. App styles go in `@layer components`.
  Unlayered CSS beats layered CSS whatever the specificity, so override an
  unlayered base rule with an unlayered rule.
- A repository returns `(nil, nil)` for a row that does not exist, and the
  handler answers `NotFound`.
- Rely on middleware for the context values it guarantees. Check for a
  missing value only where the route can run without it.
- Resource checks go through the authorization evaluator in
  `files.Operations`.
- Never log or return passwords, tokens, credentials or file contents.
- Tests create their own data, drive the public surface (HTTP routes,
  `files.Operations`, a job's `Run`) and assert what a client can observe.
  Add `data-cy` to anything a browser test drives and `data-name` to list
  rows.
- A release build needs `-tags embed` (`just build-prod`); without it the
  binary reads `ui/` from disk.
