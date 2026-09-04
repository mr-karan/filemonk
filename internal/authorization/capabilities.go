package authorization

// Capabilities is the template-facing projection of a permission set. It is
// derived from persisted permission codes, never from a role name, so custom
// and combined roles render the same controls the API will authorize.
type Capabilities struct {
	CanReadProject         bool
	CanReadFolders         bool
	CanReadFiles           bool
	CanDownload            bool
	CanUpload              bool
	CanCreateFolders       bool
	CanRenameFiles         bool
	CanRenameFolders       bool
	CanDeleteFiles         bool
	CanDeleteFolders       bool
	CanEditFileMetadata    bool
	CanEditFolderRetention bool
	CanMoveFiles           bool
	CanMoveFolders         bool
	CanCreateShares        bool
	CanViewMembers         bool
	CanManageMembers       bool
	CanUpdateProject       bool
	CanDeleteProject       bool
	CanViewAuditLogs       bool
	CanViewTrash           bool
	CanRestoreTrash        bool
	CanPurgeTrash          bool
}

// FromPermissionCodes projects persisted permissions into UI capabilities.
func FromPermissionCodes(codes []string) Capabilities {
	set := make(map[Permission]struct{}, len(codes))
	for _, code := range codes {
		set[Permission(code)] = struct{}{}
	}
	has := func(action Action) bool {
		_, ok := set[PermissionFor(action)]
		return ok
	}

	return Capabilities{
		CanReadProject:         has(ActionProjectRead),
		CanReadFolders:         has(ActionFolderRead),
		CanReadFiles:           has(ActionFileRead),
		CanDownload:            has(ActionFileDownload),
		CanUpload:              has(ActionFileUpload),
		CanCreateFolders:       has(ActionFolderCreate),
		CanRenameFiles:         has(ActionFileRename),
		CanRenameFolders:       has(ActionFolderRename),
		CanDeleteFiles:         has(ActionFileDelete),
		CanDeleteFolders:       has(ActionFolderDelete),
		CanEditFileMetadata:    has(ActionFileMetadataEdit),
		CanEditFolderRetention: has(ActionFolderRetentionEdit),
		CanMoveFiles:           has(ActionFileMove),
		CanMoveFolders:         has(ActionFolderMove),
		CanCreateShares:        has(ActionShareManage),
		CanViewMembers:         has(ActionMemberRead),
		CanManageMembers:       has(ActionMemberManage),
		CanUpdateProject:       has(ActionProjectUpdate),
		CanDeleteProject:       has(ActionProjectDelete),
		CanViewAuditLogs:       has(ActionAuditRead),
		CanViewTrash:           has(ActionTrashRead),
		CanRestoreTrash:        has(ActionTrashRestore),
		CanPurgeTrash:          has(ActionTrashPurge),
	}
}

// ProjectAdminCapabilities returns the explicit bypass projection used by an
// instance administrator. Keeping this in the authorization package prevents
// templates from growing their own version of the bypass rule.
func ProjectAdminCapabilities() Capabilities {
	permissions := BuiltInRolePermissions(ScopeProject, "admin")
	codes := make([]string, len(permissions))
	for i, permission := range permissions {
		codes[i] = string(permission)
	}
	return FromPermissionCodes(codes)
}
