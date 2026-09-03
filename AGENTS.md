# AGENTS.md - FileMonk Project Context

## Tech Stack

| Layer | Technology |
|-------|------------|
| Backend | Go 1.26+ (chi router, pgx/PostgreSQL) |
| Frontend | Server-rendered Go `html/template` + [Oat](https://oat.ink) CSS/JS + Alpine.js |
| Database | PostgreSQL 16+ |
| Storage | S3-compatible (AWS/MinIO/R2) + Local filesystem |
| Package Manager | **bun** (NOT npm/yarn) |
| Config Format | **HUML** (NOT YAML/JSON) |

There is no SPA and no frontend dev server. The Go process renders every
page; `ui/` holds the templates and the small asset bundle they load.

## Commands

```bash
# Development — one server on :8080 serves pages and API
just dev                    # db + server + asset watcher
just dev-backend            # server only (assumes assets are built)
just dev-assets             # rebuild ui/dist on change

# Build
just build-backend          # go build -o bin/server ./cmd/server
just build-frontend         # cd ui && bun run build
just build-prod             # Single binary, assets compiled in → bin/filemonk-server

# Test - Backend
just test-backend                                    # All tests
go test -v ./internal/handler -run TestDownload     # Single test
go test -v ./internal/e2e/... -count=1              # E2E tests (needs TEST_DATABASE_URL)

# Test - Frontend (Playwright; needs a running server)
just test-e2e-frontend      # cd ui && bun run test:e2e

# Lint/Format
just lint-backend           # golangci-lint run ./...
just fmt                    # go fmt ./...

# Database
just db-up                  # Start PostgreSQL
just db-reset               # Drop and recreate
just db-shell               # psql shell
```

## Directory Structure

```
cmd/server/main.go          # Entry point
internal/
  handler/                  # HTTP handlers (chi) - use response helpers
  middleware/               # Auth, project context, RBAC
  model/models.go           # All domain models
  repository/               # Database operations (pgx)
  storage/                  # S3, local backends
  web/                      # SSR page handlers, renderer, template funcs
  e2e/                      # Backend E2E tests
ui/
  views/                    # One .html per page, each a {{ define "page-*" }}
  partials/                 # Reusable fragments (sidebar, entry-row, admin-nav)
  src/css/style.css         # App styles layered on Oat's tokens
  src/js/main.js            # Alpine bootstrap, api() helper, theme
  src/js/views/*.js         # Per-page Alpine components
  src/static/icons.svg      # Lucide sprite (generated; see tools/gen-icons.mjs)
  e2e/                      # Playwright specs
  build.mjs                 # Bun build → ui/dist (gitignored)
```

## Go Code Style

### Imports (3 groups: stdlib, external, internal)
```go
import (
    "context"
    "fmt"

    "github.com/go-chi/chi/v5"

    "github.com/mr-karan/filemonk/internal/model"
)
```

### Error Handling
```go
if err != nil {
    return fmt.Errorf("failed to create file %s: %w", id, err)  // Always wrap with context
}

// Repository pattern: (nil, nil) for not found
if errors.Is(err, pgx.ErrNoRows) {
    return nil, nil
}
```

### Handler Pattern
```go
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
    project := middleware.GetProjectFromContext(r.Context())
    if project == nil {
        NotFound(w, "project not found")
        return  // ALWAYS return after response
    }
    id, err := uuid.Parse(chi.URLParam(r, "id"))
    if err != nil {
        BadRequest(w, "invalid ID")
        return
    }
    result, err := h.repo.GetByID(r.Context(), id)
    if err != nil {
        InternalError(w, "failed to get resource")  // User-friendly, don't expose err
        return
    }
    if result == nil {
        NotFound(w, "resource not found")
        return
    }
    Success(w, result)
}
```

### Response Helpers (handler package)
```go
Success(w, data)       // 200    BadRequest(w, msg)     // 400
Created(w, data)       // 201    Unauthorized(w, msg)   // 401
NoContent(w)           // 204    Forbidden(w, msg)      // 403
                                NotFound(w, msg)       // 404
                                InternalError(w, msg)  // 500
```

### Naming Conventions
- Exported: `PascalCase`, Unexported: `camelCase`
- Receivers: single letter (`r` for repo, `h` for handler, `s` for service)
- Context always first: `func (r *Repo) Get(ctx context.Context, id uuid.UUID)`

## Frontend Style (SSR + Oat + Alpine)

The rule of thumb: **the server renders the page, Alpine handles what happens
after a click.** Anything visible on first paint belongs in a template.

### Page template
One file per page in `ui/views/`, wrapping its body in a `define` block named
`page-<thing>`. It opens with the shell and closes with it:

```html
{{ define "page-projects" }}
{{ template "header" . }}

<section x-data="projectsView">
  ...
</section>

<script type="module" src="/static/js/views/projects.js?v={{ AssetVersion }}" defer></script>

{{ template "footer" . }}
{{ end }}
```

Use `bare-header`/`bare-footer` for pages with no sidebar (login, share, errors).

### Alpine component
One module per page in `ui/src/js/views/`, registered on `alpine:init`. Keep
state and intent here; keep markup in the template:

```javascript
import { api } from '../main.js';
import * as u from '../utils.js';

function component() {
  return {
    form: { name: '' },
    async submit() {
      await api('projects', '/projects', 'POST', this.form);
      u.reload('Project created');
    },
  };
}

document.addEventListener('alpine:init', () => {
  window.Alpine.data('projectsView', component);
}, { once: true });
```

`api(name, path, method, body)` toasts server errors and drives
`isLoading(name)` for `:disabled` / `:aria-busy`. `u.confirm()` returns a
promise; `u.reload(msg)` reloads and toasts afterwards.

### CSS
- Oat owns the primitives. Reach for a `.card`, `.badge`, `<dialog>`,
  `ot-dropdown` or `data-field` before writing anything.
- App styles go in `ui/src/css/style.css` inside `@layer components`.
- **Unlayered CSS beats layered CSS**, regardless of specificity. To override
  an unlayered base rule (like `.icon`), write your rule unlayered too.
- Theme through Oat's tokens (`--primary`, `--muted-foreground`, `--border`)
  so both colour schemes track automatically. Never hardcode a hex.

### Icons
`{{ Icon "folder-open" }}` references the sprite. To add one, extend `ICONS`
in `ui/tools/gen-icons.mjs` and regenerate — the sprite is committed, so
`lucide-static` is not a dependency.

### Testing hooks
Add `data-cy` to anything a test drives, and `data-name` to list rows.

## Critical Rules

### NEVER Do
- Use npm/yarn → use **bun**
- Use YAML/JSON config → use **HUML**
- Return 500 for not found → use `NotFound()` (404)
- Skip nil checks on context values
- Commit without running linters
- Render state in JS that the server already knows → put it in the template
- Hardcode colours → use Oat's tokens

### ALWAYS Do
- Wrap errors with context: `fmt.Errorf("action failed: %w", err)`
- Return after writing HTTP response
- Use middleware for RBAC, not handler logic
- Gate controls on `model.GetPermissions(role)`, exposed as `.Perms` in
  project-scoped templates
- Use `NewUUID()` for new row IDs (random v4 — never derive them)

## RBAC Roles

| Role | Permissions |
|------|-------------|
| viewer | view, download |
| editor | + upload, create folders, rename, delete, share |
| admin | + manage members, delete project, view audit |

## Production Deployment

```bash
just build-prod              # bin/filemonk-server, assets compiled in
./bin/filemonk-server -config config.huml
```

`build-prod` builds `ui/dist` first, then compiles with `-tags embed`, which
switches `ui/` from reading the working tree to the embedded copy. Without the
tag the binary reads `ui/` from disk — convenient in development, wrong for a
release.
