package authorization

// BuiltInRolePermissions records the roles from the normalized RBAC migration.
// less authority than an editor over a whole project.
func BuiltInRolePermissions(scope Scope, role string) []Action {
	permissions, ok := builtInRolePermissions[scope][role]
	if !ok {
		return nil
	}
	return append([]Action(nil), permissions...)
}

var builtInRolePermissions = map[Scope]map[string][]Action{
	ScopeProject: {
		"viewer": {
			ActionProjectRead,
			ActionMemberRead,
			ActionFolderRead,
			ActionFileRead,
			ActionFileDownload,
			ActionTrashRead,
		},
		"editor": {
			ActionProjectRead,
			ActionProjectUpdate,
			ActionMemberRead,
			ActionFolderRead,
			ActionFolderCreate,
			ActionFolderRename,
			ActionFolderMove,
			ActionFolderRetentionEdit,
			ActionFolderDelete,
			ActionFileRead,
			ActionFileDownload,
			ActionFileUpload,
			ActionFileRename,
			ActionFileMove,
			ActionFileMetadataEdit,
			ActionFileDelete,
			ActionShareManage,
			ActionTrashRead,
			ActionTrashRestore,
		},
		"admin": {
			ActionProjectRead,
			ActionProjectUpdate,
			ActionProjectDelete,
			ActionMemberRead,
			ActionMemberManage,
			ActionFolderRead,
			ActionFolderCreate,
			ActionFolderRename,
			ActionFolderMove,
			ActionFolderRetentionEdit,
			ActionFolderDelete,
			ActionFileRead,
			ActionFileDownload,
			ActionFileUpload,
			ActionFileRename,
			ActionFileMove,
			ActionFileMetadataEdit,
			ActionFileDelete,
			ActionShareManage,
			ActionAuditRead,
			ActionTrashRead,
			ActionTrashRestore,
			ActionTrashPurge,
		},
	},
	ScopeShare: {
		"viewer": {
			ActionFolderRead,
			ActionFileRead,
			ActionFileDownload,
		},
		"uploader": {
			ActionFolderRead,
			ActionFileRead,
			ActionFileDownload,
			ActionFileUpload,
			ActionFolderCreate,
		},
		"editor": {
			ActionFolderRead,
			ActionFolderCreate,
			ActionFolderRename,
			ActionFolderDelete,
			ActionFileRead,
			ActionFileDownload,
			ActionFileUpload,
			ActionFileRename,
			ActionFileDelete,
		},
	},
}
