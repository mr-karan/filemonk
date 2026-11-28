package authorization

import "testing"

func TestCapabilitiesFollowGranularPermissions(t *testing.T) {
	capabilities := FromPermissionCodes([]string{
		string(ActionFileRename),
		string(ActionFolderDelete),
		string(ActionTrashRestore),
	})

	if !capabilities.CanRenameFiles || capabilities.CanRenameFolders {
		t.Errorf("rename capabilities = %+v, want file only", capabilities)
	}
	if !capabilities.CanDeleteFolders || capabilities.CanDeleteFiles {
		t.Errorf("delete capabilities = %+v, want folder only", capabilities)
	}
	if !capabilities.CanRestoreTrash || capabilities.CanPurgeTrash {
		t.Errorf("trash capabilities = %+v, want restore only", capabilities)
	}
}

func TestProjectAdminCapabilitiesCoverBuiltInAdmin(t *testing.T) {
	capabilities := ProjectAdminCapabilities()
	if !capabilities.CanManageMembers || !capabilities.CanPurgeTrash || !capabilities.CanDeleteProject {
		t.Errorf("admin capabilities = %+v, want full project administration", capabilities)
	}
}
