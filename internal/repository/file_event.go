package repository

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// recordChange writes the change's audit event and its file events in the
// change's transaction.
func recordChange[T any](ctx context.Context, r *TreeStore, m *projectMutation, audit AuditEvent[T], change T) error {
	entry, err := audit.write(ctx, m.q, change)
	if err != nil || entry == nil || !r.recordEvents {
		return err
	}
	events := m.trashed
	if event, ok := fileEvent(entry, change); ok {
		events = append(events, event)
	}
	actorName, _ := entry.Metadata["actor_name"].(string)
	if entry.UserID == nil || strings.EqualFold(actorName, entry.ActorLabel) {
		// The label is the account's email address, which events never hold.
		actorName = ""
	}
	for _, event := range events {
		event.ID, event.ProjectID = NewUUID(), m.projectID
		event.ActorID, event.ActorName = UUIDToNullable(entry.UserID), nullableString(actorName)
		if err := m.q.CreateFileEvent(ctx, event); err != nil {
			return fmt.Errorf("recording file event: %w", err)
		}
	}
	return nil
}

// fileEvent reports false for a change that has no event, such as new metadata.
func fileEvent(entry *model.AuditLog, change any) (sqlc.CreateFileEventParams, bool) {
	to, _ := entry.Metadata["path"].(string)
	from, _ := entry.Metadata["from"].(string)
	replaced, _ := entry.Metadata["replaced"].(bool)
	action := model.AuditAction(entry.Action)
	eventType := map[model.AuditAction]string{
		model.AuditFileUpload:          model.EventFileUploaded,
		model.AuditShareUpload:         model.EventFileUploaded,
		model.AuditFileRevisionRestore: model.EventFileVersionCreated,
		model.AuditFileRename:          model.EventFileRenamed,
		model.AuditFileMove:            model.EventFileMoved,
		model.AuditFileCopy:            model.EventFileCopied,
		model.AuditFileDelete:          model.EventFileTrashed,
		model.AuditFileRestore:         model.EventFileRestored,
		model.AuditFilePurge:           model.EventFilePurged,
		model.AuditFolderCreate:        model.EventFolderCreated,
		model.AuditFolderRename:        model.EventFolderRenamed,
		model.AuditFolderMove:          model.EventFolderMoved,
		model.AuditFolderDelete:        model.EventFolderTrashed,
		model.AuditFolderRestore:       model.EventFolderRestored,
		model.AuditFolderPurge:         model.EventFolderPurged,
	}[action]
	switch {
	case eventType == "" || entry.ResourceID == nil:
		return sqlc.CreateFileEventParams{}, false
	case replaced:
		eventType = model.EventFileVersionCreated
	case action == model.AuditFileRename, action == model.AuditFileMove, action == model.AuditFolderRename, action == model.AuditFolderMove:
		if from == to {
			return sqlc.CreateFileEventParams{}, false
		}
		// Some clients rename with a move, and the API can do both at once.
		kind, verb := "file", ".moved"
		if entry.ResourceType == string(model.ResourceTypeFolder) {
			kind = "folder"
		}
		if path.Dir(from) == path.Dir(to) {
			verb = ".renamed"
		}
		eventType = kind + verb
	}

	event := sqlc.CreateFileEventParams{Type: eventType, ResourceID: *entry.ResourceID, Path: to}
	if from != to {
		event.FromPath = nullableString(from)
	}
	switch change := change.(type) {
	case *FileWithPath:
		describeFile(&event, change.File)
	case *FileChangeResult:
		describeFile(&event, change.File)
	}
	return event, true
}

func describeFile(event *sqlc.CreateFileEventParams, file *model.File) {
	event.SizeBytes, event.RevisionID, event.ExpiresAt = &file.SizeBytes, UUIDToNullable(&file.RevisionID), TimePtrToTimestamptz(file.ExpiresAt)
}

// trashedFile notes an entry that another change put in the trash.
func (m *projectMutation) trashedFile(file *model.File, folderPath string) {
	event := sqlc.CreateFileEventParams{Type: model.EventFileTrashed, ResourceID: file.ID, Path: entryPath(folderPath, file.Name)}
	describeFile(&event, file)
	m.trashed = append(m.trashed, event)
}

func (m *projectMutation) trashedFolder(id uuid.UUID, folderPath string) {
	m.trashed = append(m.trashed, sqlc.CreateFileEventParams{Type: model.EventFolderTrashed, ResourceID: id, Path: folderPath})
}
