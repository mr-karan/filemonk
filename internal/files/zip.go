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
	size     int64
	download *Download
}

func (e ZIPEntry) open(ctx context.Context) (io.ReadCloser, error) {
	return e.backend.Get(ctx, e.key)
}

func (e ZIPEntry) Record(ctx context.Context, archiveEntries int) error {
	if e.download == nil {
		return nil
	}
	return e.download.Record(ctx, e.Path, archiveEntries)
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
	entry.size = size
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
	paths := map[string]string{"": ""}
	used := make(map[string]map[string]bool)
	entryPath := func(dir, name string) string {
		if used[dir] == nil {
			used[dir] = make(map[string]bool)
		}
		return path.Join(dir, uniqueZIPName(name, used[dir]))
	}
	var folderPath func(dir string) string
	folderPath = func(dir string) string {
		if _, ok := paths[dir]; !ok {
			parent, name := path.Split(dir)
			paths[dir] = entryPath(folderPath(strings.TrimSuffix(parent, "/")), name)
		}
		return paths[dir]
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return ZIP{}, err
		}
		dir := strings.Trim(strings.TrimPrefix(file.FolderPath, folder.Path), "/")
		entry := ZIPEntry{Path: entryPath(folderPath(dir), file.Name), backend: backend, key: file.StorageKey}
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
			metadata := folder.AuditMetadata()
			metadata["zip"] = true
			metadata["entry_count"] = len(archive.Entries)
			return o.recordLinkDownload(ctx, actor, project, resource, metadata)
		}
	}
	return archive.ZIP, nil
}

func (o *Operations) SelectionZIP(ctx context.Context, actor Actor, project *model.Project, selection []ZIPSelection) (ZIP, error) {
	var archive ZIP
	err := o.deps.Tree.ReadSnapshot(ctx, func(db *repository.DB) error {
		grants := repository.NewAuthorizationRepository(db)
		snapshot := *o
		snapshot.deps.Tree = repository.NewTreeStore(db, false)
		snapshot.deps.Projects = repository.NewProjectRepository(db)
		snapshot.deps.Authorizer = authorization.NewEvaluator(grants, grants)
		var err error
		archive, err = snapshot.selectionZIP(ctx, actor, project, selection, grants)
		return err
	})
	if err != nil {
		return ZIP{}, fmt.Errorf("prepare selection ZIP: %w", err)
	}
	return archive, nil
}

func (o *Operations) selectionZIP(ctx context.Context, actor Actor, project *model.Project, selection []ZIPSelection, grants *repository.AuthorizationRepository) (ZIP, error) {
	var projectPerms authorization.Capabilities
	if actor.Access == ProjectAccess {
		if !actor.Principal.Authenticated() {
			return ZIP{}, &authorization.DeniedError{
				Action: authorization.ActionFileDownload, Resource: authorization.ProjectResource(project.ID), Reason: authorization.DenialUnauthenticated,
			}
		}
		access, err := o.deps.Authorizer.ProjectListCapabilities(ctx, actor.Principal, []uuid.UUID{project.ID})
		if err != nil {
			return ZIP{}, err
		}
		projectPerms = access[project.ID]
	}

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
		access := authorization.SharedFolderAccess{Capabilities: projectPerms}
		if actor.Access == SharedAccess {
			var err error
			access, err = o.deps.Authorizer.ReadSharedFolder(ctx, actor.Principal, authorization.FolderResource(folder.ProjectID, folder.ID))
			if err != nil {
				return ZIP{}, err
			}
		} else if !projectPerms.CanReadFolders {
			return ZIP{}, zipDenied(authorization.ProjectResource(folder.ProjectID), authorization.ActionFolderRead)
		}
		if err := o.addZIPSubtree(ctx, actor, folderProject, &archive, folder, prefix, access, grants); err != nil {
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
		file := result.File
		resource := authorization.FileResource(result.Project.ID, file.ID)
		var download *Download
		if actor.Access == SharedAccess {
			download, err = o.Download(ctx, actor, result.Project, file, result.FolderPath, authorization.ActionFileRead)
			if err != nil {
				return ZIP{}, err
			}
		} else {
			if !projectPerms.CanDownload {
				return ZIP{}, zipDenied(authorization.ProjectResource(result.Project.ID), authorization.ActionFileDownload)
			}
			if !projectPerms.CanReadFiles {
				return ZIP{}, zipDenied(authorization.ProjectResource(result.Project.ID), authorization.ActionFileRead)
			}
			download = o.newDownload(actor, result.Project, resource, file.Content(), file.Name, result.FolderPath, uuid.Nil, "")
		}
		if err := archive.addDownload(download, uniqueZIPName(file.Name, used)); err != nil {
			return ZIP{}, err
		}
	}
	return archive.ZIP, nil
}

func zipDenied(resource authorization.Resource, action authorization.Action) error {
	return &authorization.DeniedError{Resource: resource, Action: action, Reason: authorization.DenialActionNotGranted}
}

type zipChildren struct {
	folders []*model.Folder
	files   []*model.File
}

func (o *Operations) addZIPSubtree(ctx context.Context, actor Actor, project *model.Project, archive *zipPlan, root *model.Folder, prefix string, access authorization.SharedFolderAccess, grants *repository.AuthorizationRepository) error {
	folders, err := o.deps.Tree.ListFoldersByPath(ctx, project.ID, root.Path, int32(maxZIPEntries-archive.scanned+1))
	if err != nil {
		return err
	}
	if err := archive.scan(len(folders)); err != nil {
		return err
	}
	files, err := o.deps.Tree.ListByFolderPath(ctx, project.ID, root.Path, int32(maxZIPEntries-archive.scanned+1))
	if err != nil {
		return err
	}
	if err := archive.scan(len(files)); err != nil {
		return err
	}

	children := map[uuid.UUID]*zipChildren{root.ID: {}}
	for _, folder := range folders {
		children[folder.ID] = &zipChildren{}
	}
	for _, folder := range folders {
		if folder.ParentID != nil {
			if parent := children[*folder.ParentID]; parent != nil {
				parent.folders = append(parent.folders, folder)
			}
		}
	}
	for _, file := range files {
		if parent := children[file.FolderID]; parent != nil {
			parent.files = append(parent.files, file.File)
		}
	}

	// Grants are additive. Only a direct binding can change the permissions
	// or audit role already inherited from a folder's parent.
	var direct map[authorization.Resource]bool
	if actor.Access == SharedAccess && len(folders)+len(files) > 0 {
		ids := make([]uuid.UUID, 0, len(folders)+len(files))
		for _, folder := range folders {
			ids = append(ids, folder.ID)
		}
		for _, file := range files {
			ids = append(ids, file.ID)
		}
		direct, err = grants.ListDirectGrantTargets(ctx, actor.Principal.ID, project.ID, ids)
		if err != nil {
			return err
		}
	}

	var walk func(folder *model.Folder, prefix string, access authorization.SharedFolderAccess) error
	walk = func(folder *model.Folder, prefix string, access authorization.SharedFolderAccess) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		archive.folders[folder.ID] = true
		if prefix != "" {
			archive.Entries = append(archive.Entries, ZIPEntry{Path: prefix + "/"})
		}
		entries := children[folder.ID]
		used := make(map[string]bool, len(entries.folders)+len(entries.files))
		for _, child := range entries.folders {
			name := path.Join(prefix, uniqueZIPName(child.Name, used))
			childAccess := access
			resource := authorization.FolderResource(project.ID, child.ID)
			if direct[resource] {
				var err error
				childAccess, err = o.deps.Authorizer.ReadSharedFolder(ctx, actor.Principal, resource)
				if authorization.IsDenied(err) {
					continue
				}
				if err != nil {
					return err
				}
			}
			if err := walk(child, name, childAccess); err != nil {
				return err
			}
		}
		for _, file := range entries.files {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := path.Join(prefix, uniqueZIPName(file.Name, used))
			resource := authorization.FileResource(project.ID, file.ID)
			var download *Download
			if direct[resource] {
				var err error
				download, err = o.Download(ctx, actor, project, file, folder.Path, authorization.ActionFileRead)
				if authorization.IsDenied(err) {
					continue
				}
				if err != nil {
					return err
				}
			} else if access.Capabilities.CanReadFiles && access.Capabilities.CanDownload {
				download = o.newDownload(actor, project, resource, file.Content(), file.Name, folder.Path, uuid.Nil, access.Role)
			} else {
				continue
			}
			if err := archive.addDownload(download, name); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root, prefix, access)
}

func (z *zipPlan) addDownload(download *Download, name string) error {
	entry := ZIPEntry{Path: name, backend: download.Backend, key: download.Content.StorageKey, download: download}
	if err := z.addFile(entry, download.Content.SizeBytes); err != nil {
		return err
	}
	z.files[download.resource.ID] = true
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
