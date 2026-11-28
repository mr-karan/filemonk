package authorization

import "slices"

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
	var capabilities Capabilities
	for _, definition := range permissionCatalogue {
		if definition.capability != nil && slices.Contains(codes, string(definition.Code)) {
			*definition.capability(&capabilities) = true
		}
	}
	return capabilities
}

// ProjectAdminCapabilities projects the instance admin bypass for projects.
func ProjectAdminCapabilities() Capabilities {
	var capabilities Capabilities
	for _, definition := range permissionCatalogue {
		if definition.capability != nil && slices.Contains(definition.Scopes, ScopeProject) {
			*definition.capability(&capabilities) = true
		}
	}
	return capabilities
}
