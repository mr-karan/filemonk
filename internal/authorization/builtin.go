package authorization

// BuiltInRolePermissions is the compatibility and migration reference for the
// roles that existed before normalized role_permissions. The evaluator never
// consults this map at runtime. Persisted permission codes are authoritative.
// Scope is required because an editor over a shared folder deliberately has
// less authority than an editor over a whole project.
func BuiltInRolePermissions(scope Scope, role string) []Permission {
	permissions, ok := builtInRolePermissions[scope][role]
	if !ok {
		return nil
	}
	return append([]Permission(nil), permissions...)
}

var builtInRolePermissions = map[Scope]map[string][]Permission{
	ScopeProject: {
		"viewer": {
			PermissionFor(ActionProjectRead),
			PermissionFor(ActionMemberRead),
			PermissionFor(ActionFolderRead),
			PermissionFor(ActionFileRead),
			PermissionFor(ActionFileDownload),
			PermissionFor(ActionTrashRead),
		},
		"editor": {
			PermissionFor(ActionProjectRead),
			PermissionFor(ActionProjectUpdate),
			PermissionFor(ActionMemberRead),
			PermissionFor(ActionFolderRead),
			PermissionFor(ActionFolderCreate),
			PermissionFor(ActionFolderRename),
			PermissionFor(ActionFolderMove),
			PermissionFor(ActionFolderRetentionEdit),
			PermissionFor(ActionFolderDelete),
			PermissionFor(ActionFileRead),
			PermissionFor(ActionFileDownload),
			PermissionFor(ActionFileUpload),
			PermissionFor(ActionFileRename),
			PermissionFor(ActionFileMove),
			PermissionFor(ActionFileMetadataEdit),
			PermissionFor(ActionFileDelete),
			PermissionFor(ActionShareManage),
			PermissionFor(ActionTrashRead),
			PermissionFor(ActionTrashRestore),
		},
		"admin": {
			PermissionFor(ActionProjectRead),
			PermissionFor(ActionProjectUpdate),
			PermissionFor(ActionProjectDelete),
			PermissionFor(ActionMemberRead),
			PermissionFor(ActionMemberManage),
			PermissionFor(ActionFolderRead),
			PermissionFor(ActionFolderCreate),
			PermissionFor(ActionFolderRename),
			PermissionFor(ActionFolderMove),
			PermissionFor(ActionFolderRetentionEdit),
			PermissionFor(ActionFolderDelete),
			PermissionFor(ActionFileRead),
			PermissionFor(ActionFileDownload),
			PermissionFor(ActionFileUpload),
			PermissionFor(ActionFileRename),
			PermissionFor(ActionFileMove),
			PermissionFor(ActionFileMetadataEdit),
			PermissionFor(ActionFileDelete),
			PermissionFor(ActionShareManage),
			PermissionFor(ActionAuditRead),
			PermissionFor(ActionTrashRead),
			PermissionFor(ActionTrashRestore),
			PermissionFor(ActionTrashPurge),
		},
	},
	ScopeShare: {
		"viewer": {
			PermissionFor(ActionFolderRead),
			PermissionFor(ActionFileRead),
			PermissionFor(ActionFileDownload),
		},
		"uploader": {
			PermissionFor(ActionFolderRead),
			PermissionFor(ActionFileRead),
			PermissionFor(ActionFileDownload),
			PermissionFor(ActionFileUpload),
			PermissionFor(ActionFolderCreate),
		},
		"editor": {
			PermissionFor(ActionFolderRead),
			PermissionFor(ActionFolderCreate),
			PermissionFor(ActionFolderRename),
			PermissionFor(ActionFolderDelete),
			PermissionFor(ActionFileRead),
			PermissionFor(ActionFileDownload),
			PermissionFor(ActionFileUpload),
			PermissionFor(ActionFileRename),
			PermissionFor(ActionFileDelete),
		},
	},
}
