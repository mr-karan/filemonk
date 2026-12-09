package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

var ErrQuotaExceeded = errors.New("storage quota exceeded")
var ErrRevisionConflict = errors.New("file version changed; reload the file before replacing it")

// CreateFileWithinQuota expects the object to be registered in the deletion queue.
func (r *TreeStore) CreateFileWithinQuota(ctx context.Context, projectID uuid.UUID, file *model.File, destination authorization.FolderMutationCheck) error {
	return r.CreateFileWithConflictPolicy(ctx, projectID, file, destination, model.UploadConflictError)
}

func (r *TreeStore) CreateFileWithConflictPolicy(ctx context.Context, projectID uuid.UUID, file *model.File, destination authorization.FolderMutationCheck, policy model.UploadConflictPolicy) error {
	return r.createFileWithinQuota(ctx, projectID, file, nil, destination, nil, policy)
}

// CreateFileReplacing publishes a copy and trashes its pinned destination in
// the same transaction, so any publication failure leaves the target live.
func (r *TreeStore) CreateFileReplacing(ctx context.Context, projectID uuid.UUID, file *model.File, destination authorization.FolderMutationCheck, replacement EntryMove) error {
	return r.createFileWithinQuota(ctx, projectID, file, nil, destination, &replacement, model.UploadConflictError)
}

// PublishUpload applies versionLimit only when replacing an existing file.
func (r *TreeStore) PublishUpload(ctx context.Context, projectID, uploadID, lease uuid.UUID, file *model.File, versionLimit int, target authorization.FileMutationCheck, destination authorization.FolderMutationCheck, facts model.RequestFacts) error {
	return r.createFileWithinQuota(ctx, projectID, file, &uploadPublication{id: uploadID, lease: lease, versionLimit: versionLimit, target: target, facts: facts}, destination, nil, model.UploadConflictError)
}

type uploadPublication struct {
	id           uuid.UUID
	lease        uuid.UUID
	versionLimit int
	target       authorization.FileMutationCheck
	facts        model.RequestFacts
}

// lockProjectQuota takes the project row lock that serializes every write
// charging quota and returns the effective limit, nil when unlimited.
func lockProjectQuota(ctx context.Context, q *sqlc.Queries, projectID uuid.UUID) (*int64, error) {
	quota, err := q.LockProjectQuota(ctx, projectID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, fmt.Errorf("locking project quota: %w", err)
	}
	if !quota.HasStorageQuotaBytes {
		return nil, nil
	}
	return &quota.StorageQuotaBytes, nil
}

func (m *projectMutation) checkQuota(ctx context.Context, incoming int64) error {
	if m.quota == nil {
		return nil
	}
	used, err := m.q.StorageUsedForProject(ctx, m.projectID)
	if err != nil {
		return fmt.Errorf("reading project storage usage: %w", err)
	}
	if incoming > *m.quota-used {
		return ErrQuotaExceeded
	}
	return nil
}

func (r *TreeStore) createFileWithinQuota(ctx context.Context, projectID uuid.UUID, file *model.File, upload *uploadPublication, destination authorization.FolderMutationCheck, replacement *EntryMove, policy model.UploadConflictPolicy) error {
	return r.db.mutateProject(ctx, projectID, true, func(m *projectMutation) error {
		queries := m.q
		var replaceID, expected *uuid.UUID
		if upload != nil {
			staged, err := queries.LockCompletedUploadForPublication(ctx, sqlc.LockCompletedUploadForPublicationParams{ID: upload.id, LeaseToken: UUIDToNullable(&upload.lease)})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrOffsetConflict
				}
				return fmt.Errorf("locking completed upload: %w", err)
			}
			file.ID = upload.id
			policy = model.UploadConflictPolicy(staged.ConflictPolicy)
			replaceID, expected = NullableToUUIDPtr(staged.ReplaceFileID), NullableToUUIDPtr(staged.ExpectedRevisionID)
		}
		if replaceID != nil {
			if err := m.replaceContent(ctx, *replaceID, *expected, file, upload.versionLimit, upload.target, upload.facts); err != nil {
				return err
			}
		} else {
			// The folder row serializes name checks against the entry-name triggers,
			// so a folder created between the check and the insert cannot slip in.
			locked, err := m.lockFolder(ctx, file.FolderID, ErrUploadFolderGone)
			if err != nil {
				return err
			}
			if err := m.checkFolder(ctx, locked, destination); err != nil {
				return err
			}
			if replacement != nil {
				if replacement.ParentPath != locked.Path {
					return ErrMovePathChanged
				}
				if err := replacement.replace(ctx, m); err != nil {
					return err
				}
			}
			name, err := chooseEntryName(ctx, queries, file.FolderID, file.Name, model.ResourceTypeFile, policy)
			if err != nil {
				return err
			}
			file.Name = name
			if err := m.checkQuota(ctx, file.SizeBytes); err != nil {
				return err
			}
			if err := r.createFile(ctx, queries, file); err != nil {
				return err
			}
		}
		if upload == nil {
			if err := claimObjectForPublication(ctx, queries, projectID, file.StorageKey); err != nil {
				return err
			}
		} else {
			if err := queries.RecordUploadReceipt(ctx, sqlc.RecordUploadReceiptParams{ID: upload.id, ProjectID: projectID, UploadedBy: file.UploadedBy, SizeBytes: file.SizeBytes, Filename: file.Name, FileID: file.ID}); err != nil {
				return fmt.Errorf("recording upload completion: %w", err)
			}
			if _, err := queries.DeleteIncompleteUpload(ctx, upload.id); err != nil {
				return fmt.Errorf("removing completed upload: %w", err)
			}
		}
		return nil
	})
}

// ReplaceFileContentWithinQuota publishes next as the file's current version
// and retains the previous one, keeping at most versionLimit versions. Only
// next's object fields and optional expiry deadline are read. Identity comes
// from the current row. The expected revision fences stale writers.
func (r *TreeStore) ReplaceFileContentWithinQuota(ctx context.Context, projectID, fileID uuid.UUID, next *model.File, expected uuid.UUID, versionLimit int, target authorization.FileMutationCheck, facts model.RequestFacts) error {
	return r.replaceFileContentWithinQuota(ctx, projectID, fileID, next, expected, versionLimit, nil, target, nil, facts)
}

// ReplaceFileByMove re-checks the caller's authority over the
// destination file inside the transaction that replaces it.
func (r *TreeStore) ReplaceFileByMove(ctx context.Context, projectID uuid.UUID, destination, source *model.File, key string, userID uuid.UUID, expiryLimit *time.Time, versionLimit int, target, sourceCheck authorization.FileMutationCheck, facts model.RequestFacts) error {
	next := &model.File{
		FolderID: destination.FolderID, Name: destination.Name,
		StorageKey: key, SizeBytes: source.SizeBytes, MimeType: source.MimeType,
		ChecksumSHA256: source.ChecksumSHA256, UploadedBy: userID, ExpiresAt: expiryLimit,
	}
	return r.replaceFileContentWithinQuota(ctx, projectID, destination.ID, next, destination.RevisionID, versionLimit, source, target, sourceCheck, facts)
}

func (r *TreeStore) replaceFileContentWithinQuota(ctx context.Context, projectID, fileID uuid.UUID, next *model.File, expected uuid.UUID, versionLimit int, source *model.File, target, sourceCheck authorization.FileMutationCheck, facts model.RequestFacts) error {
	return r.db.mutateProject(ctx, projectID, true, func(m *projectMutation) error {
		queries := m.q
		if source != nil {
			// A MOVE deletes the source. Its original folder can also move out of the
			// caller's reach while the bytes are being copied.
			if err := m.lockFileInProject(ctx, source.ID, sourceCheck, ErrRevisionConflict); err != nil {
				return err
			}

			rows, err := queries.TrashRevisionMoveSource(ctx, sqlc.TrashRevisionMoveSourceParams{ID: source.ID, RevisionID: source.RevisionID, FolderID: source.FolderID, Name: source.Name, ProjectID: projectID, DeletedBy: UUIDToNullable(&next.UploadedBy)})
			if err != nil {
				return fmt.Errorf("trashing moved version source: %w", err)
			}
			if rows != 1 {
				return ErrRevisionConflict
			}
		}
		if err := m.replaceContent(ctx, fileID, expected, next, versionLimit, target, facts); err != nil {
			return err
		}
		if err := claimObjectForPublication(ctx, queries, projectID, next.StorageKey); err != nil {
			return err
		}
		return nil
	})
}

func (m *projectMutation) replaceContent(ctx context.Context, fileID, expected uuid.UUID, next *model.File, versionLimit int, target authorization.FileMutationCheck, facts model.RequestFacts) error {
	queries := m.q
	current, err := queries.LockCurrentFileRevision(ctx, sqlc.LockCurrentFileRevisionParams{ID: fileID, ProjectID: m.projectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRevisionConflict
	}
	if err != nil {
		return fmt.Errorf("locking current version: %w", err)
	}
	// Overwrite requires delete authority on the destination. Check authority
	// before reporting a version conflict so a caller cannot learn that a file
	// outside their reach changed.
	if err := m.checkFile(ctx, fileID, current.FolderID, target); err != nil {
		return err
	}

	if current.RevisionID != expected {
		return ErrRevisionConflict
	}
	if next.FolderID != uuid.Nil && (next.FolderID != current.FolderID || next.Name != current.Name) {
		return ErrRevisionConflict
	}
	if err := queries.RetainCurrentFileRevision(ctx, fileID); err != nil {
		return fmt.Errorf("retaining previous version: %w", err)
	}
	next.ID, next.Name, next.FolderID, next.RevisionID = fileID, current.Name, current.FolderID, NewUUID()
	published, err := queries.PublishFileRevision(ctx, sqlc.PublishFileRevisionParams{ID: fileID, StorageKey: next.StorageKey, SizeBytes: next.SizeBytes, MimeType: next.MimeType, ChecksumSha256: next.ChecksumSHA256, UploadedBy: next.UploadedBy, RevisionID: next.RevisionID, ExpiryLimit: TimePtrToTimestamptz(next.ExpiresAt)})
	if err != nil {
		return fmt.Errorf("publishing new version: %w", err)
	}
	next.RevisionNumber, next.ContentCreatedAt = published.RevisionNumber, published.ContentCreatedAt
	next.ExpiresAt = TimestamptzToTimePtr(published.ExpiresAt)
	if err := queries.RecordFileRevisionCreation(ctx, sqlc.RecordFileRevisionCreationParams{
		ID: NewUUID(), FileID: fileID, Action: string(model.AuditFileRevisionCreate),
		IpAddress: nullableString(facts.IPAddress), UserAgent: nullableString(facts.UserAgent),
		Via: nullableString(facts.Via), PreviousRevisionID: expected,
	}); err != nil {
		return fmt.Errorf("recording version creation: %w", err)
	}
	if err := queries.PruneFileRevisions(ctx, sqlc.PruneFileRevisionsParams{FileID: fileID, Retained: int64(max(0, versionLimit-1))}); err != nil {
		return fmt.Errorf("pruning old versions: %w", err)
	}
	return m.checkQuota(ctx, 0)
}

func (r *TreeStore) createFile(ctx context.Context, q *sqlc.Queries, file *model.File) error {
	if file.ID == uuid.Nil {
		file.ID = NewUUID()
	}

	metadata, err := encodeMetadata(file.Metadata)
	if err != nil {
		return err
	}
	result, err := q.CreateFile(ctx, sqlc.CreateFileParams{
		ID:             file.ID,
		FolderID:       file.FolderID,
		Name:           file.Name,
		SizeBytes:      file.SizeBytes,
		MimeType:       file.MimeType,
		StorageKey:     file.StorageKey,
		ChecksumSha256: file.ChecksumSHA256,
		Metadata:       metadata,
		ExpiresAt:      TimePtrToTimestamptz(file.ExpiresAt),
		UploadedBy:     file.UploadedBy,
	})
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}

	file.CreatedAt = TimestamptzToTime(result.CreatedAt)
	file.RevisionID = result.RevisionID
	file.RevisionNumber = result.RevisionNumber
	file.ContentCreatedAt = result.ContentCreatedAt
	file.UpdatedAt = TimestamptzToTime(result.UpdatedAt)
	return nil
}

// Create takes the same project lock as Relocate. Shares use path prefixes
// for containment, so using a stale parent path would expose the new folder
// through a share it no longer belongs to.
func (r *TreeStore) CreateFolder(ctx context.Context, folder *model.Folder, check authorization.FolderMutationCheck) error {
	result, err := mutateProject(ctx, r.db, folder.ProjectID, false, func(m *projectMutation) (sqlc.Folder, error) {
		if folder.ParentID == nil {
			return sqlc.Folder{}, ErrInvalidEntryParent
		}
		parent, err := m.lockFolder(ctx, *folder.ParentID, ErrInvalidEntryParent)
		if err != nil {
			return sqlc.Folder{}, err
		}
		if err := m.checkFolder(ctx, parent, check); err != nil {
			return sqlc.Folder{}, err
		}
		folder.Path = entryPath(parent.Path, folder.Name)

		if folder.ID == uuid.Nil {
			folder.ID = NewUUID()
		}

		result, err := m.q.CreateFolder(ctx, sqlc.CreateFolderParams{
			ID:             folder.ID,
			ProjectID:      folder.ProjectID,
			ParentID:       UUIDToNullable(folder.ParentID),
			Name:           folder.Name,
			Path:           folder.Path,
			DefaultTtlDays: IntPtrToInt32(folder.DefaultTTLDays),
			CreatedBy:      folder.CreatedBy,
		})
		if err != nil {
			return sqlc.Folder{}, fmt.Errorf("failed to create folder: %w", err)
		}

		return result, nil
	})
	if err != nil {
		return err
	}
	folder.CreatedAt = TimestamptzToTime(result.CreatedAt)
	folder.UpdatedAt = TimestamptzToTime(result.UpdatedAt)
	return nil
}

var ErrUploadSkipped = errors.New("upload skipped because the name exists")
var ErrUploadNameConflict = errors.New("upload filename already exists")
var ErrUploadFolderGone = errors.New("upload folder no longer exists")

// PlanUploadName previews the name an upload will publish under. Publication
// chooses again under the project lock, so this is advisory.
func (r *TreeStore) PlanUploadName(ctx context.Context, folderID uuid.UUID, name string, policy model.UploadConflictPolicy) (string, error) {
	return chooseEntryName(ctx, r.db.Queries, folderID, name, model.ResourceTypeFile, policy)
}

func chooseEntryName(ctx context.Context, queries *sqlc.Queries, folderID uuid.UUID, name string, kind model.ResourceType, policy model.UploadConflictPolicy) (string, error) {
	taken, err := queries.IsEntryNameTaken(ctx, sqlc.IsEntryNameTakenParams{FolderID: folderID, EntryName: name})
	if err != nil {
		return "", fmt.Errorf("checking entry name: %w", err)
	}
	if !taken {
		return name, nil
	}
	switch policy {
	case model.UploadConflictSkip:
		return "", ErrUploadSkipped
	case model.UploadConflictKeepBoth:
		return numberedEntryName(ctx, queries, folderID, name, kind)
	default:
		return "", ErrUploadNameConflict
	}
}

func splitExtension(name string) (stem, ext string) {
	stem = name
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		stem, ext = name[:dot], name[dot:]
	}
	if tar := strings.LastIndexByte(stem, '.'); tar > 0 && strings.EqualFold(stem[tar:], ".tar") {
		stem, ext = stem[:tar], stem[tar:]+ext
	}
	return stem, ext
}

// numberedEntryName preserves extensions and the 255-byte limit for files.
func numberedEntryName(ctx context.Context, queries *sqlc.Queries, folderID uuid.UUID, name string, kind model.ResourceType) (string, error) {
	stem, ext := name, ""
	maxIndex := 100
	if kind == model.ResourceTypeFile {
		maxIndex = 1000
		stem, ext = splitExtension(name)
		longestSuffix := len(fmt.Sprintf(" (%d)%s", maxIndex, ext))
		for len(stem)+longestSuffix > 255 && stem != "" {
			_, size := utf8.DecodeLastRuneInString(stem)
			stem = stem[:len(stem)-size]
		}
		if stem == "" {
			return "", ErrUploadNameConflict
		}
	}
	names, err := queries.ListEntryNamesLike(ctx, sqlc.ListEntryNamesLikeParams{FolderID: folderID, Pattern: escapeLike(stem+" (") + "%" + escapeLike(ext)})
	if err != nil {
		return "", fmt.Errorf("listing numbered entry names: %w", err)
	}
	used := make(map[string]struct{}, len(names))
	for _, existing := range names {
		used[existing] = struct{}{}
	}
	for index := 1; index <= maxIndex; index++ {
		candidate := fmt.Sprintf("%s (%d)%s", stem, index, ext)
		if _, ok := used[candidate]; !ok {
			return candidate, nil
		}
	}
	return "", ErrUploadNameConflict
}
