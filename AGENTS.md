# FileMonk

Go server (chi, pgx/PostgreSQL, sqlc) that renders every page with
`html/template`; `ui/` holds the templates and a small Oat + Alpine bundle
built with bun. There is no SPA and no frontend dev server. Config is HUML.

`just check` is the gate before a commit: the linters, the generated sqlc
code, and the tests, which also hold the project's conventions. The Go tests
need the database from `just db-up`. `just --list` shows the rest.

`just test-e2e-frontend [playwright args]` runs the browser tests against servers
and databases it starts and removes itself. Do not build a stack by hand for it.

Frontend rules no check holds:

- The server renders the page; Alpine handles what happens after a click.
  Anything visible on first paint belongs in a template, not in JS state.
- Reach for an Oat primitive (`.card`, `.badge`, `<dialog>`, `ot-dropdown`,
  `data-field`) before writing CSS. App styles go in `@layer components`.
  Unlayered CSS beats layered CSS whatever the specificity, so override an
  unlayered base rule with an unlayered rule.
- Add `data-cy` to anything a browser test drives and `data-name` to list
  rows.
- A release build needs `-tags embed` (`just build-prod`); without it the
  binary reads `ui/` from disk.
