package files

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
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

func (o *Operations) LinkZIP(ctx context.Context, actor Actor, project *model.Project, folder *model.Folder) (ZIP, error) {
	if _, err := o.ReadFolder(ctx, actor, project, folder, false); err != nil {
		return ZIP{}, err
	}
	files, err := o.deps.Tree.ListByFolderPath(ctx, project.ID, folder.Path)
	if err != nil {
		return ZIP{}, fmt.Errorf("list linked folder files: %w", err)
	}
	archive := ZIP{Name: folderZIPName(folder)}
	backend := o.deps.Storage.GetBackendForProject(project)
	for _, file := range files {
		dir := strings.Trim(strings.TrimPrefix(file.FolderPath, folder.Path), "/")
		parts := append(strings.Split(dir, "/"), file.Name)
		for i, part := range parts {
			parts[i] = zipNameComponent(part)
		}
		archive.Entries = append(archive.Entries, ZIPEntry{Path: path.Join(parts...), backend: backend, key: file.StorageKey})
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
	return archive, nil
}

func (o *Operations) SelectionZIP(ctx context.Context, actor Actor, project *model.Project, selection []ZIPSelection) (ZIP, error) {
	archive := ZIP{Name: "selection.zip"}
	used := make(map[string]bool)
	for _, item := range selection {
		switch item.Kind {
		case model.ResourceTypeFolder:
			folder, err := o.deps.Tree.GetFolder(ctx, item.ID)
			if err != nil {
				return ZIP{}, fmt.Errorf("get selected folder: %w", err)
			}
			if folder == nil || (project != nil && folder.ProjectID != project.ID) {
				return ZIP{}, repository.ErrEntryNotFound
			}
			folderProject := project
			if folderProject == nil {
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
			}
			if err := o.addZIPFolder(ctx, actor, folderProject, &archive, folder, prefix, true); err != nil {
				return ZIP{}, err
			}
		case model.ResourceTypeFile:
			result, err := o.deps.Tree.GetFileWithProject(ctx, item.ID)
			if err != nil {
				return ZIP{}, fmt.Errorf("get selected file: %w", err)
			}
			if result == nil || (project != nil && result.Project.ID != project.ID) {
				return ZIP{}, repository.ErrEntryNotFound
			}
			if err := o.addZIPFile(ctx, actor, result.Project, &archive, result.File, uniqueZIPName(result.File.Name, used)); err != nil {
				return ZIP{}, err
			}
		}
	}
	return archive, nil
}

func (o *Operations) addZIPFolder(ctx context.Context, actor Actor, project *model.Project, archive *ZIP, folder *model.Folder, prefix string, selected bool) error {
	contents, err := o.ReadFolder(ctx, actor, project, folder, true)
	if !selected && authorization.IsDenied(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if prefix != "" {
		archive.Entries = append(archive.Entries, ZIPEntry{Path: prefix + "/"})
	}
	used := make(map[string]bool, len(contents.Folders)+len(contents.Files))
	for _, child := range contents.Folders {
		if err := o.addZIPFolder(ctx, actor, project, archive, child, path.Join(prefix, uniqueZIPName(child.Name, used)), false); err != nil {
			return err
		}
	}
	for _, file := range contents.Files {
		err := o.addZIPFile(ctx, actor, project, archive, file, path.Join(prefix, uniqueZIPName(file.Name, used)))
		if err != nil && !authorization.IsDenied(err) {
			return err
		}
	}
	return nil
}

func (o *Operations) addZIPFile(ctx context.Context, actor Actor, project *model.Project, archive *ZIP, file *model.File, name string) error {
	if err := o.ReadFile(ctx, actor, project, file.ID); err != nil {
		return err
	}
	download, err := o.Download(ctx, actor, project, file.ID, file.Content(), uuid.Nil)
	if err != nil {
		return err
	}
	archive.Entries = append(archive.Entries, ZIPEntry{Path: name, backend: download.Backend, key: file.StorageKey, download: download})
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
