package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

var ErrUploadSkipped = errors.New("upload skipped because the name exists")
var ErrUploadNameConflict = errors.New("upload filename already exists")
var ErrUploadFolderGone = errors.New("upload folder no longer exists")

// PlanUploadName previews the name an upload will publish under. Publication
// chooses again under the project lock, so this is advisory.
func (r *ProjectRepository) PlanUploadName(ctx context.Context, folderID uuid.UUID, name string, policy model.UploadConflictPolicy) (string, error) {
	return chooseUploadName(ctx, r.db.Queries, folderID, name, policy)
}

func chooseUploadName(ctx context.Context, queries *sqlc.Queries, folderID uuid.UUID, name string, policy model.UploadConflictPolicy) (string, error) {
	taken, err := queries.IsEntryNameTaken(ctx, sqlc.IsEntryNameTakenParams{FolderID: folderID, EntryName: name})
	if err != nil {
		return "", fmt.Errorf("checking upload name: %w", err)
	}
	if !taken {
		return name, nil
	}
	switch policy {
	case model.UploadConflictSkip:
		return "", ErrUploadSkipped
	case model.UploadConflictKeepBoth:
		return numberedUploadName(ctx, queries, folderID, name)
	default:
		return "", ErrUploadNameConflict
	}
}

// splitExtension divides name at its last dot, keeping a leading dot as part
// of the stem (".bashrc") and a .tar.* compound extension whole.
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

// numberedUploadName picks the lowest free "stem (n)ext" in one query. Every
// path that must give an entry a fresh name uses it, so uploads and trash
// restores number the same way. The stem is trimmed so every candidate fits
// in 255 bytes.
func numberedUploadName(ctx context.Context, queries *sqlc.Queries, folderID uuid.UUID, name string) (string, error) {
	const maxIndex = 1000
	stem, ext := splitExtension(name)
	longestSuffix := len(fmt.Sprintf(" (%d)%s", maxIndex, ext))
	for len(stem)+longestSuffix > 255 && stem != "" {
		_, size := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-size]
	}
	if stem == "" {
		return "", ErrUploadNameConflict
	}
	names, err := queries.ListEntryNamesLike(ctx, sqlc.ListEntryNamesLikeParams{FolderID: folderID, Pattern: escapeLike(stem+" (") + "%" + escapeLike(ext)})
	if err != nil {
		return "", fmt.Errorf("listing numbered upload names: %w", err)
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
