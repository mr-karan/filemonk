# FileMonk RBAC Matrix

This document defines the complete Role-Based Access Control matrix for FileMonk. Use this as the source of truth for permission checks.

## Roles

| Role | Level | Description |
|------|-------|-------------|
| **viewer** | 1 | Read-only access to project resources |
| **editor** | 2 | Can modify files and folders |
| **admin** | 3 | Full project management including members |

Role hierarchy: `admin` > `editor` > `viewer`

Higher roles inherit all permissions from lower roles.

## Permission Matrix

### Project Operations

| Operation | viewer | editor | admin | Notes |
|-----------|--------|--------|-------|-------|
| View project | ✅ | ✅ | ✅ | |
| Update project | ❌ | ❌ | ✅ | Name, description |
| Delete project | ❌ | ❌ | ✅ | Only owner/admin |
| View audit logs | ❌ | ❌ | ✅ | |

### Member Operations

| Operation | viewer | editor | admin | Notes |
|-----------|--------|--------|-------|-------|
| List members | ✅ | ✅ | ✅ | |
| Add member | ❌ | ❌ | ✅ | |
| Update member role | ❌ | ❌ | ✅ | Cannot demote self |
| Remove member | ❌ | ❌ | ✅ | Cannot remove self |

### Folder Operations

| Operation | viewer | editor | admin | Notes |
|-----------|--------|--------|-------|-------|
| List folders | ✅ | ✅ | ✅ | Folder tree |
| View folder | ✅ | ✅ | ✅ | |
| Create folder | ❌ | ✅ | ✅ | |
| Rename folder | ❌ | ✅ | ✅ | |
| Delete folder | ❌ | ✅ | ✅ | Cascades to contents |

### File Operations

| Operation | viewer | editor | admin | Notes |
|-----------|--------|--------|-------|-------|
| List files | ✅ | ✅ | ✅ | In folder |
| View file metadata | ✅ | ✅ | ✅ | |
| Download file | ✅ | ✅ | ✅ | |
| Upload file | ❌ | ✅ | ✅ | |
| Rename file | ❌ | ✅ | ✅ | |
| Delete file | ❌ | ✅ | ✅ | |
| Update metadata | ❌ | ✅ | ✅ | Custom key-value |

### Share Grant Operations

| Operation | viewer | editor | admin | Notes |
|-----------|--------|--------|-------|-------|
| List shares | ❌ | ✅ | ✅ | Listing is editor-level too |
| Create share | ❌ | ✅ | ✅ | |
| Delete share | ❌ | ✅ | ✅ | |

**Note**: `cmd/server/main.go` mounts both `/shares` (grants) and `/share-links` (public links) behind `RequirePermission(CanCreateShares)`, which only editor and admin hold. That covers GET as well as POST and DELETE, so seeing a project's shares is an editor-level act, not a read a viewer gets. Verified against a running server: a viewer gets 403 on all three.

## System Admin Operations

These require `user.is_admin = true` (system-level, not project-level).

| Operation | Regular User | System Admin |
|-----------|--------------|--------------|
| List all users | ❌ | ✅ |
| Create user | ❌ | ✅ |
| Update any user | ❌ | ✅ |
| Delete any user | ❌ | ✅ |
| List all groups | ❌ | ✅ |
| Manage groups | ❌ | ✅ |
| View any project audit | ❌ | ✅ |

## Access Determination Flow

```
1. Is user authenticated?
   └─ No → 401 Unauthorized

2. Is route admin-only? (e.g., /api/admin/*)
   └─ Yes → Is user.is_admin?
            └─ No → 403 Forbidden

3. Is this a project route? (e.g., /api/projects/:slug/*)
   └─ Yes → Does project exist?
            └─ No → 404 Not Found
            
4. Is user a project member?
   └─ No → 403 Forbidden

5. Does user's role permit this operation?
   └─ No → 403 Forbidden
   └─ Yes → Allow operation
```

## Middleware Chain

```go
// Protected project routes
r.Route("/api/projects/{slug}", func(r chi.Router) {
    r.Use(middleware.Auth)           // 1. Verify JWT
    r.Use(middleware.ProjectContext) // 2. Load project, verify membership
    
    // viewer+ routes
    r.Get("/", handler.GetProject)
    r.Get("/folders", handler.ListFolders)
    r.Get("/files/{fileId}", handler.GetFile)
    
    // editor+ routes  
    r.With(middleware.RequireRole("editor")).Post("/folders", handler.CreateFolder)
    r.With(middleware.RequireRole("editor")).Post("/upload", handler.Upload)
    r.With(middleware.RequireRole("editor")).Delete("/files/{fileId}", handler.DeleteFile)
    
    // admin only routes
    r.With(middleware.RequireRole("admin")).Patch("/", handler.UpdateProject)
    r.With(middleware.RequireRole("admin")).Delete("/", handler.DeleteProject)
    r.With(middleware.RequireRole("admin")).Post("/members", handler.AddMember)
    r.With(middleware.RequireRole("admin")).Get("/audit", handler.GetAuditLogs)
})
```

## Test Scenarios Matrix

For comprehensive E2E testing, test each operation with each role:

```go
// Scenario structure
type RBACScenario struct {
    Operation   string
    Role        string  // "viewer", "editor", "admin", "non-member"
    ExpectCode  int     // 200, 201, 204, 403, 404
    Description string
}

// Example scenarios for file deletion
var FileDeleteScenarios = []RBACScenario{
    {"DELETE /files/:id", "viewer", 403, "viewer cannot delete files"},
    {"DELETE /files/:id", "editor", 204, "editor can delete files"},
    {"DELETE /files/:id", "admin", 204, "admin can delete files"},
    {"DELETE /files/:id", "non-member", 403, "non-member cannot delete files"},
}
```

## Share Grant Access

Share grants provide access to specific resources (files/folders) without full project membership.

| Grant Role | Folder Access | File Access |
|------------|---------------|-------------|
| viewer | List contents, download files | View, download |
| uploader | + upload, create subfolders | View, download |
| editor | + rename, delete | + rename, delete |

The three roles a grant may delegate are fixed by `Role.IsValidShareRole()`: viewer, uploader, editor. `admin` is deliberately absent, because that tier is about the project (members, deletion, audit) and a grant only covers one file or folder. Note this differs from `Role.IsValidMemberRole()` (viewer, editor, admin), where `uploader` is absent: "add but do not remove" is coherent for one folder and not for a whole project.

`uploader` exists so one team can hand another a drop-box folder without also handing over the ability to delete what is already in it, so it has no `CanRename` and no `CanDelete`.

**Important**: Share grants are scoped to the specific resource. A share grant on a folder provides access to that folder and its contents, but not sibling folders.

## Edge Cases

1. **Owner cannot be removed** - Project owner always has admin access
2. **Cannot demote self** - Admins cannot change their own role
3. **Cannot remove self** - Members cannot remove themselves
4. **Inherited access** - Share grant on parent folder provides access to children
5. **Multiple grants** - If user has multiple grants, highest role wins
6. **Group membership** - User inherits grants from all groups they belong to

## Resolved

Two entries used to sit here as open questions. Both are closed, and the note
is kept so nobody rediscovers them as bugs.

**"Viewer CAN create shares."** Not true. The permission gate works. The
appearance came from shared mutable state in `TestRBACMatrix`: its
member-update scenario PATCHed `viewerUser`'s role to editor partway through
the run, so every later assertion using the "viewer" token was really
exercising an editor. The scenarios now target a dedicated throwaway member,
and the share assertions expect 403.

**"Audit logs: admin gets 500."** No longer reproducible. `admin can view
audit logs` returns 200 and the assertion passes.

The lesson worth keeping: a table-driven RBAC test that shares one project and
one set of users across subtests can quietly promote its own fixtures. If a
result here looks surprising, check whether an earlier subtest changed a role
before concluding the permission check is broken.
