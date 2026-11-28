package model

import (
	"maps"
	"slices"
	"strings"
)

// AuditAction is the persisted name of an audited event.
type AuditAction string

const (
	AuditFileCopy                   AuditAction = "file.copy"
	AuditFileDelete                 AuditAction = "file.delete"
	AuditFileDownload               AuditAction = "file.download"
	AuditFileMetadata               AuditAction = "file.metadata"
	AuditFileMove                   AuditAction = "file.move"
	AuditFilePurge                  AuditAction = "file.purge"
	AuditFileRename                 AuditAction = "file.rename"
	AuditFileRestore                AuditAction = "file.restore"
	AuditFileRevisionCreate         AuditAction = "file.revision.create"
	AuditFileRevisionDownload       AuditAction = "file.revision.download"
	AuditFileRevisionRestore        AuditAction = "file.revision.restore"
	AuditFileUpload                 AuditAction = "file.upload"
	AuditFolderCreate               AuditAction = "folder.create"
	AuditFolderDelete               AuditAction = "folder.delete"
	AuditFolderMove                 AuditAction = "folder.move"
	AuditFolderPurge                AuditAction = "folder.purge"
	AuditFolderRename               AuditAction = "folder.rename"
	AuditFolderRestore              AuditAction = "folder.restore"
	AuditMemberAdd                  AuditAction = "member.add"
	AuditMemberRemove               AuditAction = "member.remove"
	AuditMemberUpdate               AuditAction = "member.update"
	AuditProjectCreate              AuditAction = "project.create"
	AuditProjectDelete              AuditAction = "project.delete"
	AuditProjectUpdate              AuditAction = "project.update"
	AuditRoleCreate                 AuditAction = "role.create"
	AuditRoleDelete                 AuditAction = "role.delete"
	AuditRoleUpdate                 AuditAction = "role.update"
	AuditSettingsSMTPDelete         AuditAction = "settings.smtp.delete"
	AuditSettingsSMTPTest           AuditAction = "settings.smtp.test"
	AuditSettingsSMTPUpdate         AuditAction = "settings.smtp.update"
	AuditSettingsUpdate             AuditAction = "settings.update"
	AuditShareAccess                AuditAction = "share.access"
	AuditShareCreate                AuditAction = "share.create"
	AuditShareGrant                 AuditAction = "share.grant"
	AuditShareRevoke                AuditAction = "share.revoke"
	AuditShareUpload                AuditAction = "share.upload"
	AuditStorageCredentialCreate    AuditAction = "storage.credential.create"
	AuditStorageCredentialExternal  AuditAction = "storage.credential.external"
	AuditStorageCredentialUpdate    AuditAction = "storage.credential.update"
	AuditStorageLocationCreate      AuditAction = "storage.location.create"
	AuditStorageLocationUpdate      AuditAction = "storage.location.update"
	AuditUserCreate                 AuditAction = "user.create"
	AuditUserInvite                 AuditAction = "user.invite"
	AuditUserInviteRedeem           AuditAction = "user.invite.redeem"
	AuditUserPasswordChange         AuditAction = "user.password.change"
	AuditUserPasswordResetCompleted AuditAction = "user.password.reset_completed"
	AuditUserPasswordResetRequested AuditAction = "user.password.reset_requested"
	AuditUserRegister               AuditAction = "user.register"
)

// AuditFamilies returns the subjects offered by the audit filter.
func AuditFamilies() []string {
	families := make(map[string]struct{})
	for _, action := range [...]AuditAction{
		AuditFileCopy,
		AuditFileDelete,
		AuditFileDownload,
		AuditFileMetadata,
		AuditFileMove,
		AuditFilePurge,
		AuditFileRename,
		AuditFileRestore,
		AuditFileRevisionCreate,
		AuditFileRevisionDownload,
		AuditFileRevisionRestore,
		AuditFileUpload,
		AuditFolderCreate,
		AuditFolderDelete,
		AuditFolderMove,
		AuditFolderPurge,
		AuditFolderRename,
		AuditFolderRestore,
		AuditMemberAdd,
		AuditMemberRemove,
		AuditMemberUpdate,
		AuditProjectCreate,
		AuditProjectDelete,
		AuditProjectUpdate,
		AuditRoleCreate,
		AuditRoleDelete,
		AuditRoleUpdate,
		AuditSettingsSMTPDelete,
		AuditSettingsSMTPTest,
		AuditSettingsSMTPUpdate,
		AuditSettingsUpdate,
		AuditShareAccess,
		AuditShareCreate,
		AuditShareGrant,
		AuditShareRevoke,
		AuditShareUpload,
		AuditStorageCredentialCreate,
		AuditStorageCredentialExternal,
		AuditStorageCredentialUpdate,
		AuditStorageLocationCreate,
		AuditStorageLocationUpdate,
		AuditUserCreate,
		AuditUserInvite,
		AuditUserInviteRedeem,
		AuditUserPasswordChange,
		AuditUserPasswordResetCompleted,
		AuditUserPasswordResetRequested,
		AuditUserRegister,
	} {
		family, _, _ := strings.Cut(string(action), ".")
		families[family] = struct{}{}
	}
	return slices.Sorted(maps.Keys(families))
}
