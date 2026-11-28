package files

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	maxZIPEntries = 10_000
	maxZIPBytes   = 10 << 30
)

var (
	ErrZIPEntries = errors.New("ZIP is limited to 10,000 entries")
	ErrZIPBytes   = errors.New("ZIP is limited to 10 GiB of uncompressed files")
)

type ZIPSelection struct {
	Kind model.ResourceType
	ID   uuid.UUID
}

type ZIP struct {
	Name    string
	Entries []ZIPEntry
	Record  func(context.Context) error
}

type ZIPEntry struct {
	Path     string
	backend  storage.Backend
	key      string
	download *Download
}

func (e ZIPEntry) Open(ctx context.Context) (io.ReadCloser, error) {
	return e.backend.Get(ctx, e.key)
}

func (e ZIPEntry) Record(ctx context.Context) error {
	if e.download == nil {
		return nil
	}
	return e.download.Record(ctx, e.Path)
}

type zipPlan struct {
	ZIP
	scanned int
	bytes   int64
	folders map[uuid.UUID]bool
	files   map[uuid.UUID]bool
}

// Charge candidates before authorization so even skipped entries cost work.
func (z *zipPlan) scan(count int) error {
	z.scanned += count
	if z.scanned > maxZIPEntries {
		return ErrZIPEntries
	}
	return nil
}

func (z *zipPlan) addFile(entry ZIPEntry, size int64) error {
	if size > maxZIPBytes-z.bytes {
		return ErrZIPBytes
	}
	z.bytes += size
	z.Entries = append(z.Entries, entry)
	return nil
}

func (o *Operations) LinkZIP(ctx context.Context, actor Actor, project *model.Project, folder *model.Folder) (ZIP, error) {
	if _, err := o.ReadFolder(ctx, actor, project, folder, false); err != nil {
		return ZIP{}, err
	}
	files, err := o.deps.Tree.ListByFolderPath(ctx, project.ID, folder.Path, maxZIPEntries+1)
	if err != nil {
		return ZIP{}, fmt.Errorf("list linked folder files: %w", err)
	}
	if len(files) > maxZIPEntries {
		return ZIP{}, ErrZIPEntries
	}
	archive := zipPlan{ZIP: ZIP{Name: folderZIPName(folder)}}
	backend := o.deps.Storage.GetBackendForProject(project)
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return ZIP{}, err
		}
		dir := strings.Trim(strings.TrimPrefix(file.FolderPath, folder.Path), "/")
		parts := append(strings.Split(dir, "/"), file.Name)
		for i, part := range parts {
			parts[i] = zipNameComponent(part)
		}
		entry := ZIPEntry{Path: path.Join(parts...), backend: backend, key: file.StorageKey}
		if err := archive.addFile(entry, file.SizeBytes); err != nil {
			return ZIP{}, err
		}
	}
	if len(archive.Entries) != 0 {
		archive.Record = func(ctx context.Context) error {
			resource := authorization.FolderResource(project.ID, folder.ID)
			if err := o.requireLink(ctx, actor, resource, authorization.ActionFolderRead); err != nil {
				return err
			}
			return o.recordLinkDownload(ctx, actor, project, resource,
				model.JSONB{"folder_id": folder.ID.String(), "folder_name": folder.Name})
		}
	}
	return archive.ZIP, nil
}

func (o *Operations) SelectionZIP(ctx context.Context, actor Actor, project *model.Project, selection []ZIPSelection) (ZIP, error) {
	archive := zipPlan{
		ZIP:     ZIP{Name: "selection.zip"},
		folders: make(map[uuid.UUID]bool),
		files:   make(map[uuid.UUID]bool),
	}
	var folders []*model.Folder
	for _, item := range selection {
		if item.Kind != model.ResourceTypeFolder {
			continue
		}
		folder, err := o.deps.Tree.GetFolder(ctx, item.ID)
		if err != nil {
			return ZIP{}, fmt.Errorf("get selected folder: %w", err)
		}
		if folder == nil || (project != nil && folder.ProjectID != project.ID) {
			return ZIP{}, repository.ErrEntryNotFound
		}
		folders = append(folders, folder)
	}

	// Ancestor paths sort before their descendants. Skip explicit items
	// only after they were authorized and included under an ancestor.
	slices.SortStableFunc(folders, func(a, b *model.Folder) int { return cmp.Compare(a.Path, b.Path) })
	used := make(map[string]bool)
	for _, folder := range folders {
		if archive.folders[folder.ID] {
			continue
		}
		folderProject := project
		if folderProject == nil {
			var err error
			folderProject, err = o.deps.Projects.GetByID(ctx, folder.ProjectID)
			if err != nil {
				return ZIP{}, fmt.Errorf("get selected folder project: %w", err)
			}
			if folderProject == nil {
				return ZIP{}, repository.ErrEntryNotFound
			}
		}
		prefix := ""
		if len(selection) == 1 {
			archive.Name = folderZIPName(folder)
		} else {
			prefix = uniqueZIPName(folder.Name, used)
			if err := archive.scan(1); err != nil {
				return ZIP{}, err
			}
		}
		if err := o.addZIPFolder(ctx, actor, folderProject, &archive, folder, prefix, true); err != nil {
			return ZIP{}, err
		}
	}
	for _, item := range selection {
		if item.Kind != model.ResourceTypeFile || archive.files[item.ID] {
			continue
		}
		result, err := o.deps.Tree.GetFileWithProject(ctx, item.ID)
		if err != nil {
			return ZIP{}, fmt.Errorf("get selected file: %w", err)
		}
		if result == nil || (project != nil && result.Project.ID != project.ID) {
			return ZIP{}, repository.ErrEntryNotFound
		}
		if err := archive.scan(1); err != nil {
			return ZIP{}, err
		}
		if err := o.addZIPFile(ctx, actor, result.Project, &archive, result.File, uniqueZIPName(result.File.Name, used)); err != nil {
			return ZIP{}, err
		}
	}
	return archive.ZIP, nil
}

func (o *Operations) addZIPFolder(ctx context.Context, actor Actor, project *model.Project, archive *zipPlan, folder *model.Folder, prefix string, selected bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if archive.folders[folder.ID] {
		return nil
	}
	_, err := o.ReadFolder(ctx, actor, project, folder, false)
	if !selected && authorization.IsDenied(err) {
		return nil
	}
	if err != nil {
		return err
	}
	// Request at most one extra row per kind to detect an oversized listing
	// without loading all children of a wide folder.
	folders, files, err := o.deps.Tree.ListFolderChildren(ctx, folder, int32(maxZIPEntries-archive.scanned+1))
	if err != nil {
		return err
	}
	if err := archive.scan(len(folders) + len(files)); err != nil {
		return err
	}
	archive.folders[folder.ID] = true
	if prefix != "" {
		archive.Entries = append(archive.Entries, ZIPEntry{Path: prefix + "/"})
	}
	used := make(map[string]bool, len(folders)+len(files))
	for _, child := range folders {
		if err := o.addZIPFolder(ctx, actor, project, archive, child, path.Join(prefix, uniqueZIPName(child.Name, used)), false); err != nil {
			return err
		}
	}
	for _, file := range files {
		err := o.addZIPFile(ctx, actor, project, archive, file, path.Join(prefix, uniqueZIPName(file.Name, used)))
		if err != nil && !authorization.IsDenied(err) {
			return err
		}
	}
	return nil
}

func (o *Operations) addZIPFile(ctx context.Context, actor Actor, project *model.Project, archive *zipPlan, file *model.File, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if archive.files[file.ID] {
		return nil
	}
	download, err := o.Download(ctx, actor, project, file.ID, file.Content(), uuid.Nil, authorization.ActionFileRead)
	if err != nil {
		return err
	}
	entry := ZIPEntry{Path: name, backend: download.Backend, key: file.StorageKey, download: download}
	if err := archive.addFile(entry, file.SizeBytes); err != nil {
		return err
	}
	archive.files[file.ID] = true
	return nil
}

func folderZIPName(folder *model.Folder) string {
	if folder.Name == "" {
		return "folder.zip"
	}
	return folder.Name + ".zip"
}

func uniqueZIPName(name string, used map[string]bool) string {
	name = zipNameComponent(name)
	if name == "" {
		name = "entry"
	}
	entry := name
	for n := 2; used[entry]; n++ {
		ext := path.Ext(name)
		entry = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, ext), n, ext)
	}
	used[entry] = true
	return entry
}

func zipNameComponent(name string) string {
	if name == "." || name == ".." {
		return "entry"
	}
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, name)
}
