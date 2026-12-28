package model

import (
	"maps"
	"path"
	"slices"
	"strings"
)

// AuditAction is the persisted name of an audited event.
type AuditAction string

const (
	AuditAppConnect                 AuditAction = "app.connect"
	AuditAppDisconnect              AuditAction = "app.disconnect"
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
	AuditFileRevisionPurge          AuditAction = "file.revision.purge"
	AuditFileRevisionRestore        AuditAction = "file.revision.restore"
	AuditFileUpload                 AuditAction = "file.upload"
	AuditFolderCreate               AuditAction = "folder.create"
	AuditFolderDelete               AuditAction = "folder.delete"
	AuditFolderMetadata             AuditAction = "folder.metadata"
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
	AuditServiceAccountCreate       AuditAction = "service_account.create"
	AuditServiceAccountDelete       AuditAction = "service_account.delete"
	AuditServiceAccountRename       AuditAction = "service_account.rename"
	AuditSettingsFileTTLApply       AuditAction = "settings.file_ttl.apply"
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
	AuditTeamAccessGrant            AuditAction = "team.access.grant"
	AuditTeamAccessRevoke           AuditAction = "team.access.revoke"
	AuditTeamAccessUpdate           AuditAction = "team.access.update"
	AuditTeamCreate                 AuditAction = "team.create"
	AuditTeamDelete                 AuditAction = "team.delete"
	AuditTeamMemberAdd              AuditAction = "team.member.add"
	AuditTeamMemberRemove           AuditAction = "team.member.remove"
	AuditTeamUpdate                 AuditAction = "team.update"
	AuditTokenIssue                 AuditAction = "token.issue"
	AuditTokenRevoke                AuditAction = "token.revoke"
	AuditUserAdminGrant             AuditAction = "user.admin.grant"
	AuditUserAdminRevoke            AuditAction = "user.admin.revoke"
	AuditUserApprove                AuditAction = "user.approve"
	AuditUserCreate                 AuditAction = "user.create"
	AuditUserDeactivate             AuditAction = "user.deactivate"
	AuditUserDecline                AuditAction = "user.decline"
	AuditUserDelete                 AuditAction = "user.delete"
	AuditUserGroupsUpdate           AuditAction = "user.groups.update"
	AuditUserReactivate             AuditAction = "user.reactivate"
	AuditUserInvite                 AuditAction = "user.invite"
	AuditUserInviteRedeem           AuditAction = "user.invite.redeem"
	AuditUserLogout                 AuditAction = "user.logout"
	AuditUserOIDCDenied             AuditAction = "user.oidc.denied"
	AuditUserOIDCLink               AuditAction = "user.oidc.link"
	AuditUserOIDCLogin              AuditAction = "user.oidc.login"
	AuditUserOIDCUnlink             AuditAction = "user.oidc.unlink"
	AuditUserEmailNotifications     AuditAction = "user.email_notifications.update"
	AuditUserPasswordChange         AuditAction = "user.password.change"
	AuditUserPasswordLogin          AuditAction = "user.password.login"
	AuditUserPasswordResetCompleted AuditAction = "user.password.reset_completed"
	AuditUserPasswordResetRequested AuditAction = "user.password.reset_requested"
	AuditUserRegister               AuditAction = "user.register"
	AuditUserUpdate                 AuditAction = "user.update"
	AuditWebhookCreate              AuditAction = "webhook.create"
	AuditWebhookDelete              AuditAction = "webhook.delete"
	AuditWebhookResume              AuditAction = "webhook.resume"
	AuditWebhookRetry               AuditAction = "webhook.retry"
	AuditWebhookSecretReplace       AuditAction = "webhook.secret.replace"
	AuditWebhookUpdate              AuditAction = "webhook.update"
)

// AuditMetadata records public link properties without retaining its token or password hash.
func (link *ShareLink) AuditMetadata() JSONB {
	role := RoleViewer
	if link.AllowUpload {
		role = RoleUploader
	}
	metadata := JSONB{
		"link_id": link.ID, "role": role, "recipients": "Anyone with the link",
		"max_downloads": link.MaxDownloads, "has_password": link.HasPassword || link.PasswordHash != nil,
		"expires_at": nil,
	}
	if link.ExpiresAt != nil {
		metadata["expires_at"] = link.ExpiresAt.UTC()
	}
	return metadata
}

func (p PersonalAccessToken) AuditMetadata(accountName string) JSONB {
	metadata := JSONB{
		"account_id": p.UserID, "account_name": accountName, "token_id": p.ID, "name": p.Name,
		"project_id": p.ProjectID, "read_only": p.ReadOnly, "admin": p.Admin, "expires_at": nil,
	}
	if p.ExpiresAt != nil {
		metadata["expires_at"] = p.ExpiresAt.UTC()
	}
	return metadata
}

func (f *Folder) AuditMetadata() JSONB {
	return JSONB{"name": f.Name, "path": f.Path}
}

func (f *File) AuditMetadata(folderPath string) JSONB {
	metadata := JSONB{"name": f.Name, "size_bytes": f.SizeBytes}
	if folderPath != "" {
		metadata["path"] = path.Join(folderPath, f.Name)
	}
	return metadata
}

var auditLabels = map[AuditAction]string{
	AuditAppConnect:                 "Connected app",
	AuditAppDisconnect:              "Disconnected app",
	AuditFileCopy:                   "Copied file",
	AuditFileDelete:                 "Deleted file",
	AuditFileDownload:               "Downloaded",
	AuditFileMetadata:               "Changed file details",
	AuditFileMove:                   "Moved file",
	AuditFilePurge:                  "Deleted file for good",
	AuditFileRename:                 "Renamed file",
	AuditFileRestore:                "Restored file",
	AuditFileRevisionCreate:         "Uploaded new version",
	AuditFileRevisionDownload:       "Downloaded version",
	AuditFileRevisionPurge:          "Deleted old version",
	AuditFileRevisionRestore:        "Restored version",
	AuditFileUpload:                 "Uploaded",
	AuditFolderCreate:               "Created folder",
	AuditFolderDelete:               "Deleted folder",
	AuditFolderMetadata:             "Updated folder settings",
	AuditFolderMove:                 "Moved folder",
	AuditFolderPurge:                "Deleted folder for good",
	AuditFolderRename:               "Renamed folder",
	AuditFolderRestore:              "Restored folder",
	AuditMemberAdd:                  "Added member",
	AuditMemberRemove:               "Removed member",
	AuditMemberUpdate:               "Changed member role",
	AuditProjectCreate:              "Created project",
	AuditProjectDelete:              "Deleted project",
	AuditProjectUpdate:              "Updated project",
	AuditRoleCreate:                 "Created role",
	AuditRoleDelete:                 "Deleted role",
	AuditRoleUpdate:                 "Updated role",
	AuditServiceAccountCreate:       "Created service account",
	AuditServiceAccountDelete:       "Deleted service account",
	AuditServiceAccountRename:       "Renamed service account",
	AuditSettingsFileTTLApply:       "Applied maximum file lifetime",
	AuditSettingsSMTPDelete:         "Removed SMTP settings",
	AuditSettingsSMTPTest:           "Tested SMTP settings",
	AuditSettingsSMTPUpdate:         "Updated SMTP settings",
	AuditSettingsUpdate:             "Updated instance settings",
	AuditShareAccess:                "Downloaded via share link",
	AuditShareCreate:                "Created share link",
	AuditShareGrant:                 "Granted access",
	AuditShareRevoke:                "Revoked access",
	AuditShareUpload:                "Uploaded via share link",
	AuditStorageCredentialCreate:    "Added storage credentials",
	AuditStorageCredentialExternal:  "Switched to server storage credentials",
	AuditStorageCredentialUpdate:    "Updated storage credentials",
	AuditStorageLocationCreate:      "Added storage location",
	AuditStorageLocationUpdate:      "Updated storage location",
	AuditTeamAccessGrant:            "Gave team access",
	AuditTeamAccessRevoke:           "Removed team access",
	AuditTeamAccessUpdate:           "Changed team role",
	AuditTeamCreate:                 "Created team",
	AuditTeamDelete:                 "Deleted team",
	AuditTeamMemberAdd:              "Added team member",
	AuditTeamMemberRemove:           "Removed team member",
	AuditTeamUpdate:                 "Updated team",
	AuditTokenIssue:                 "Issued access token",
	AuditTokenRevoke:                "Revoked access token",
	AuditUserAdminGrant:             "Gave administrator rights",
	AuditUserAdminRevoke:            "Removed administrator rights",
	AuditUserApprove:                "Approved user",
	AuditUserCreate:                 "Created user",
	AuditUserDeactivate:             "Deactivated user",
	AuditUserDecline:                "Declined user",
	AuditUserDelete:                 "Deleted user",
	AuditUserGroupsUpdate:           "Changed user's teams",
	AuditUserReactivate:             "Reactivated user",
	AuditUserInvite:                 "Invited user",
	AuditUserInviteRedeem:           "Accepted invitation",
	AuditUserLogout:                 "Signed out",
	AuditUserOIDCDenied:             "SSO sign-in denied",
	AuditUserOIDCLink:               "Linked SSO identity",
	AuditUserOIDCLogin:              "Signed in with SSO",
	AuditUserOIDCUnlink:             "Unlinked SSO identity",
	AuditUserEmailNotifications:     "Changed email notifications",
	AuditUserPasswordChange:         "Changed password",
	AuditUserPasswordLogin:          "Signed in with a password",
	AuditUserPasswordResetCompleted: "Reset password",
	AuditUserPasswordResetRequested: "Requested password reset",
	AuditUserRegister:               "Signed up",
	AuditUserUpdate:                 "Updated user",
	AuditWebhookCreate:              "Added webhook",
	AuditWebhookDelete:              "Deleted webhook",
	AuditWebhookResume:              "Resumed webhook",
	AuditWebhookRetry:               "Retried webhook delivery",
	AuditWebhookSecretReplace:       "Replaced webhook secret",
	AuditWebhookUpdate:              "Updated webhook",
}

func (action AuditAction) Label() string {
	if label, ok := auditLabels[action]; ok {
		return label
	}
	return strings.ReplaceAll(string(action), ".", " ")
}

// AuditFamilies returns the subjects offered by the audit filter.
func AuditFamilies() []string {
	families := make(map[string]struct{})
	for action := range auditLabels {
		family, _, _ := strings.Cut(string(action), ".")
		families[family] = struct{}{}
	}
	return slices.Sorted(maps.Keys(families))
}
