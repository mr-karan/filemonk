package model

// File event types name what happened in API answers and webhook bodies.
const (
	EventFileUploaded       = "file.uploaded"
	EventFileVersionCreated = "file.version_created"
	EventFileRenamed        = "file.renamed"
	EventFileMoved          = "file.moved"
	EventFileCopied         = "file.copied"
	EventFileTrashed        = "file.trashed"
	EventFileRestored       = "file.restored"
	EventFilePurged         = "file.purged"
	EventFolderCreated      = "folder.created"
	EventFolderRenamed      = "folder.renamed"
	EventFolderMoved        = "folder.moved"
	EventFolderTrashed      = "folder.trashed"
	EventFolderRestored     = "folder.restored"
	EventFolderPurged       = "folder.purged"
)

var FileEventTypes = []string{
	EventFileUploaded, EventFileVersionCreated, EventFileRenamed, EventFileMoved, EventFileCopied,
	EventFileTrashed, EventFileRestored, EventFilePurged,
	EventFolderCreated, EventFolderRenamed, EventFolderMoved,
	EventFolderTrashed, EventFolderRestored, EventFolderPurged,
}
