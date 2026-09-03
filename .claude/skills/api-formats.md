# FileMonk API Formats

This document specifies the exact request/response formats for all FileMonk APIs. These were discovered through E2E testing and represent the actual behavior of the backend.

## Authentication

### POST /api/auth/login
```json
// Request
{
  "email": "user@example.com",
  "password": "password123"
}

// Response (200)
{
  "data": {
    "token": "eyJhbGciOiJIUzI1NiIs...",
    "user": {
      "id": "uuid",
      "email": "user@example.com",
      "name": "User Name",
      "is_admin": false,
      "created_at": "2024-01-01T00:00:00Z",
      "updated_at": "2024-01-01T00:00:00Z"
    }
  }
}
```

### POST /api/auth/pat
Create Personal Access Token.
```json
// Request
{
  "name": "My API Token",
  "expires_in_days": 30  // optional
}

// Response (201)
{
  "data": {
    "token": "pat_xxxxxxxxxxxx",  // ONLY shown once
    "pat": {
      "id": "uuid",
      "name": "My API Token",
      "expires_at": "2024-02-01T00:00:00Z",
      "created_at": "2024-01-01T00:00:00Z"
    }
  }
}
```

## Projects

### GET /api/projects
```json
// Response (200) - Paginated
{
  "data": {
    "data": [
      {
        "id": "uuid",
        "name": "Project Name",
        "slug": "project-name",
        "description": "Description",
        "owner_id": "uuid",
        "storage_backend": "local",
        "storage_used": 0,
        "storage_quota_bytes": null,
        "file_count": 0,
        "created_at": "2024-01-01T00:00:00Z",
        "updated_at": "2024-01-01T00:00:00Z"
      }
    ],
    "total": 1,
    "limit": 20,
    "offset": 0
  }
}
```

### POST /api/projects
```json
// Request
{
  "name": "My Project",
  "description": "Optional description",
  "storage_backend": "local"  // or "s3"
}

// Response (201)
{
  "data": {
    "id": "uuid",
    "name": "My Project",
    "slug": "my-project",
    // ... full project object
  }
}
```

### GET /api/projects/:slug
```json
// Response (200)
{
  "data": {
    "id": "uuid",
    "name": "Project Name",
    "slug": "project-slug",
    // ... full project object
  }
}
```

### PATCH /api/projects/:slug
```json
// Request (all fields optional)
{
  "name": "New Name",
  "description": "New description"
}

// Response (200)
{
  "data": { /* updated project */ }
}
```

### DELETE /api/projects/:slug
```json
// Response (204) - No Content
```

## Project Members

### GET /api/projects/:slug/members
```json
// Response (200)
{
  "data": [
    {
      "user_id": "uuid",
      "project_id": "uuid",
      "role": "editor",  // "viewer" | "editor" | "admin"
      "created_at": "2024-01-01T00:00:00Z",
      "user": {
        "id": "uuid",
        "email": "member@example.com",
        "name": "Member Name"
      }
    }
  ]
}
```

### POST /api/projects/:slug/members
**IMPORTANT**: Use `email`, not `user_id`.
```json
// Request
{
  "email": "newmember@example.com",
  "role": "editor"  // "viewer" | "editor" | "admin"
}

// Response (201)
{
  "data": {
    "user_id": "uuid",
    "project_id": "uuid",
    "role": "editor",
    // ...
  }
}
```

### PATCH /api/projects/:slug/members/:userId
```json
// Request
{
  "role": "admin"
}

// Response (200)
{
  "data": { /* updated member */ }
}
```

### DELETE /api/projects/:slug/members/:userId
```json
// Response (204) - No Content
```

## Folders

### GET /api/projects/:slug/folders
Returns folder tree.
```json
// Response (200)
{
  "data": [
    {
      "id": "uuid",
      "name": "",  // Root folder has empty name
      "path": "/",
      "parent_id": null,
      "project_id": "uuid",
      "created_at": "2024-01-01T00:00:00Z",
      "updated_at": "2024-01-01T00:00:00Z",
      "children": [
        {
          "id": "uuid",
          "name": "subfolder",
          "path": "/subfolder",
          "parent_id": "parent-uuid",
          "children": []
        }
      ]
    }
  ]
}
```

### POST /api/projects/:slug/folders
```json
// Request
{
  "name": "New Folder",
  "parent_id": "uuid"  // optional, null for root-level
}

// Response (201)
{
  "data": {
    "id": "uuid",
    "name": "New Folder",
    "path": "/New Folder",
    // ...
  }
}
```

### PATCH /api/projects/:slug/folders/:folderId
```json
// Request
{
  "name": "Renamed Folder"
}

// Response (200)
{
  "data": { /* updated folder */ }
}
```

### DELETE /api/projects/:slug/folders/:folderId
```json
// Response (204) - No Content
```

## Files

### GET /api/projects/:slug/files/:fileId
```json
// Response (200)
{
  "data": {
    "id": "uuid",
    "name": "document.pdf",
    "folder_id": "uuid",
    "project_id": "uuid",
    "mime_type": "application/pdf",
    "size_bytes": 12345,
    "storage_key": "projects/slug/uuid/document.pdf",
    "checksum": "sha256:abc123...",
    "metadata": {},
    "created_at": "2024-01-01T00:00:00Z",
    "updated_at": "2024-01-01T00:00:00Z",
    "created_by": "uuid"
  }
}
```

### GET /api/projects/:slug/files/:fileId/download
```
// Response (200)
// Content-Type: application/octet-stream (or actual mime type)
// Content-Disposition: attachment; filename="document.pdf"
// Body: raw file bytes
```

### DELETE /api/projects/:slug/files/:fileId
```json
// Response (204) - No Content
```

### POST /api/projects/:slug/upload
Multipart form upload.
```
// Request (multipart/form-data)
- file: (binary)
- folder_id: "uuid" (optional)

// Response (201)
{
  "data": {
    "id": "uuid",
    "name": "uploaded-file.txt",
    // ... full file object
  }
}
```

## Share Grants

### GET /api/projects/:slug/shares
**IMPORTANT**: Requires query parameters.
```
GET /api/projects/:slug/shares?resource_type=file&resource_id=<uuid>
GET /api/projects/:slug/shares?resource_type=folder&resource_id=<uuid>

// Response (200)
{
  "data": [
    {
      "id": "uuid",
      "project_id": "uuid",
      "resource_type": "file",
      "resource_id": "uuid",
      "subject_type": "user",  // "user" | "group"
      "subject_id": "uuid",
      "role": "viewer",
      "created_at": "2024-01-01T00:00:00Z",
      "granted_by": "uuid"
    }
  ]
}
```

### POST /api/projects/:slug/shares
**IMPORTANT**: Use `subjects` array format.
```json
// Request
{
  "resource_type": "file",  // "file" | "folder"
  "resource_id": "uuid",
  "role": "viewer",  // "viewer" | "editor"
  "subjects": [
    { "type": "user", "id": "user-uuid" },
    { "type": "group", "id": "group-uuid" }
  ]
}

// Response (201)
{
  "data": [
    {
      "id": "uuid",
      "resource_type": "file",
      "subject_type": "user",
      "subject_id": "user-uuid",
      "role": "viewer",
      // ...
    }
  ]
}
```

### DELETE /api/projects/:slug/shares/:shareId
```json
// Response (204) - No Content
```

## Groups (Admin Only)

### GET /api/admin/groups
```json
// Response (200)
{
  "data": [
    {
      "id": "uuid",
      "name": "Engineering",
      "description": "Engineering team",
      "created_at": "2024-01-01T00:00:00Z",
      "updated_at": "2024-01-01T00:00:00Z"
    }
  ]
}
```

### POST /api/admin/groups
```json
// Request
{
  "name": "Marketing",
  "description": "Marketing team"
}

// Response (201)
{
  "data": { /* group object */ }
}
```

### PATCH /api/admin/groups/:groupId
```json
// Request
{
  "name": "New Name",
  "description": "New description"
}

// Response (200)
{
  "data": { /* updated group */ }
}
```

### DELETE /api/admin/groups/:groupId
```json
// Response (204) - No Content
```

### GET /api/admin/groups/:groupId/members
```json
// Response (200)
{
  "data": [
    {
      "group_id": "uuid",
      "user_id": "uuid",
      "created_at": "2024-01-01T00:00:00Z",
      "user": {
        "id": "uuid",
        "name": "User Name",
        "email": "user@example.com"
      }
    }
  ]
}
```

### POST /api/admin/groups/:groupId/members
```json
// Request
{
  "user_id": "uuid"
}

// Response (201)
{
  "data": { /* group member object */ }
}
```

### DELETE /api/admin/groups/:groupId/members/:userId
```json
// Response (204) - No Content
```

## Audit Logs (Admin Only)

### GET /api/projects/:slug/audit
```json
// Response (200)
{
  "data": [
    {
      "id": "uuid",
      "project_id": "uuid",
      "user_id": "uuid",
      "action": "file.upload",
      "resource_type": "file",
      "resource_id": "uuid",
      "details": { "filename": "doc.pdf" },
      "ip_address": "127.0.0.1",
      "created_at": "2024-01-01T00:00:00Z"
    }
  ]
}
```

## Error Responses

All errors follow this format:
```json
{
  "error": "Human-readable error message"
}
```

### Status Codes
| Code | Meaning | When Used |
|------|---------|-----------|
| 200 | OK | Successful GET, PATCH |
| 201 | Created | Successful POST |
| 204 | No Content | Successful DELETE |
| 400 | Bad Request | Invalid input, validation error |
| 401 | Unauthorized | Missing or invalid auth token |
| 403 | Forbidden | Valid auth but insufficient permissions |
| 404 | Not Found | Resource doesn't exist |
| 500 | Internal Error | Server-side failure |

## Authentication Header

All authenticated requests require:
```
Authorization: Bearer <jwt_token>
```

Or for PAT tokens:
```
Authorization: Bearer <pat_token>
```
