# FileMonk Anti-Patterns

This document lists forbidden shortcuts and common pitfalls discovered during development. LLM agents MUST avoid these patterns.

## Go Backend

### Error Handling
- **DON'T** return 500 for "not found" - use `handler.NotFound(w, msg)` (404)
- **DON'T** return nil error with nil result - this is ambiguous; return `(nil, nil)` only for "not found" in repositories
- **DON'T** swallow errors silently - always log or return them
- **DON'T** use generic error messages - include context: `fmt.Errorf("failed to get file %s: %w", id, err)`

### Type Safety
- **DON'T** use `interface{}` when concrete types exist
- **DON'T** skip nil checks on pointers from context (`middleware.GetProjectFromContext`)
- **DON'T** assume UUID parsing succeeds - always check error from `uuid.Parse()`

### RBAC
- **DON'T** skip RBAC middleware on protected routes
- **DON'T** check permissions in handlers - use middleware
- **DON'T** assume project context exists - always verify with nil check
- **DON'T** hardcode role strings - use constants from model package

### Database
- **DON'T** use `SELECT *` - explicitly list columns
- **DON'T** forget to handle `pgx.ErrNoRows` - return `(nil, nil)` not error
- **DON'T** skip transactions for multi-step operations
- **DON'T** log sensitive data (passwords, tokens, file contents)

### Response Format
- **DON'T** return raw errors to clients - use `handler.InternalError(w, "user-friendly message")`
- **DON'T** mix response formats - always use `handler.Success()`, `handler.Created()`, etc.
- **DON'T** forget `return` after writing response

## Vue/TypeScript Frontend

### Type Safety
- **DON'T** use `as any` - find or create proper types
- **DON'T** use `@ts-ignore` or `@ts-expect-error` - fix the type issue
- **DON'T** use `!` (non-null assertion) without certainty - use optional chaining `?.`

### Vue Patterns
- **DON'T** put event handlers (`@click`, `@submit`) before attributes (`class`, `:class`) - ESLint enforces order
- **DON'T** use Options API - use Composition API with `<script setup>`
- **DON'T** mutate props directly - emit events to parent
- **DON'T** use `var` - use `const` or `let`

### Package Management
- **DON'T** use npm or yarn - **ALWAYS use bun**
- **DON'T** add dependencies without checking if functionality exists in current deps

### Styling
- **DON'T** use inline styles - use Tailwind classes
- **DON'T** create new CSS classes without checking `style.css` for existing ones
- **DON'T** hardcode colors - use Tailwind's color palette (primary, gray, etc.)

## API Integration

### Request Formats
- **DON'T** send `user_id` to Members API - send `email` and `role`
- **DON'T** send flat subjects to Share Grants - use `subjects` array with `{type, id}` objects
- **DON'T** assume response shape - check API format documentation

### Authentication
- **DON'T** store tokens in localStorage for production (use httpOnly cookies)
- **DON'T** forget Authorization header for authenticated requests
- **DON'T** expose PAT tokens after creation - they're shown once

## Testing

### E2E Tests
- **DON'T** share state between tests - each test should set up its own data
- **DON'T** hardcode UUIDs - generate fresh ones per test
- **DON'T** skip cleanup - use `t.Cleanup()` or `defer`
- **DON'T** test implementation details - test behavior through API

### Assertions
- **DON'T** use `t.Error` then continue - use `t.Fatal` for blocking failures
- **DON'T** compare error strings directly - use `errors.Is()` or check status codes

## Git

- **DON'T** commit `.env` files or credentials
- **DON'T** use `git push --force` on main/master
- **DON'T** commit without running `just lint-backend` and `just lint-frontend`
- **DON'T** amend commits that have been pushed

## Configuration

- **DON'T** use YAML or JSON for config - FileMonk uses HUML format
- **DON'T** hardcode configuration values - use environment variables or config file
