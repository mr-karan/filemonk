package agent

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

const (
	searchDeadline = 10 * time.Second
	maxResults     = 50
	// maxCandidates is how many matches of one word to read from one place.
	maxCandidates = 200
	maxPlaces     = 500
)

type searchIn struct {
	Query string `json:"query" jsonschema:"words from the file or folder name"`
}

// searchOut follows the result shape that ChatGPT expects from a search tool.
type searchOut struct {
	Results    []Result `json:"results"`
	Incomplete bool     `json:"incomplete,omitempty" jsonschema:"there may be more matches; use more specific words"`
}

type Result struct {
	ID       string `json:"id" jsonschema:"pass this to other tools"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	Path     string `json:"path"`
	Type     string `json:"type"`
	Modified string `json:"modified"`
}

// area is a project, or a shared folder in a project the user has no role in.
type area struct {
	project *model.Project
	folder  *uuid.UUID
	actor   files.Actor
}

func (s *session) search(ctx context.Context, in searchIn) (searchOut, error) {
	out := searchOut{Results: []Result{}}
	words := strings.Fields(strings.ToLower(in.Query))
	if len(words) == 0 {
		return out, refuse("Give at least one word to search for.")
	}
	// The longest words match the fewest names, so they go first in case time
	// runs out.
	slices.SortFunc(words, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b)) })
	words = slices.Compact(words)

	ctx, cancel := context.WithTimeout(ctx, searchDeadline)
	defer cancel()
	areas, lone, left, err := s.areas(ctx)
	if err != nil {
		return out, err
	}
	out.Incomplete = left

	found := make(map[string]Entry)
	keep := func(entry Entry) {
		at := strings.ToLower(entry.Path)
		for _, word := range words {
			if !strings.Contains(at, word) {
				return
			}
		}
		if _, known := found[entry.ID]; !known {
			found[entry.ID] = entry
		}
	}
	for _, entry := range lone {
		keep(entry)
	}
	// The database finds one word in names. A file can have one word in its name
	// and the others in the folders above it, so look for each word.
search:
	for _, word := range words {
		for _, area := range areas {
			entries, more, err := s.searchArea(ctx, area, word)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				out.Incomplete = true
				break search
			}
			// One large project can run out of its own time.
			if errors.Is(err, context.DeadlineExceeded) {
				out.Incomplete = true
				continue
			}
			if err != nil {
				return out, err
			}
			out.Incomplete = out.Incomplete || more
			for _, entry := range entries {
				keep(entry)
			}
		}
	}

	ranked := make([]Entry, 0, len(found))
	for _, entry := range found {
		ranked = append(ranked, entry)
	}
	slices.SortFunc(ranked, func(a, b Entry) int {
		return cmp.Or(
			cmp.Compare(nameHits(b, words), nameHits(a, words)),
			cmp.Compare(b.Modified, a.Modified),
			cmp.Compare(a.Path, b.Path),
		)
	})
	if len(ranked) > maxResults {
		ranked, out.Incomplete = ranked[:maxResults], true
	}
	for _, entry := range ranked {
		out.Results = append(out.Results, Result{
			ID: entry.ID, Title: entry.Name, URL: entry.URL, Path: entry.Path, Type: entry.Type, Modified: entry.Modified,
		})
	}
	return out, nil
}

func nameHits(entry Entry, words []string) int {
	name, hits := strings.ToLower(entry.Name), 0
	for _, word := range words {
		if strings.Contains(name, word) {
			hits++
		}
	}
	return hits
}

// areas lists where to search, and the files shared one by one. left says that
// there are more places than it returns.
func (s *session) areas(ctx context.Context) (areas []area, lone []Entry, left bool, err error) {
	if s.scope.ProjectID != nil {
		project, err := s.Projects.GetByID(ctx, *s.scope.ProjectID)
		if err != nil || project == nil {
			return nil, nil, false, err
		}
		areas, err := s.projectAreas(ctx, []*model.Project{project})
		return areas, nil, false, err
	}

	accessible, projectCount, err := s.Projects.ListAccessibleWithRoles(ctx, s.user.ID, maxPlaces, 0)
	if err != nil {
		return nil, nil, false, err
	}
	projects := make([]*model.Project, len(accessible))
	for i, p := range accessible {
		projects[i] = p.Project
	}
	areas, err = s.projectAreas(ctx, projects)
	if err != nil {
		return nil, nil, false, err
	}
	covered := make(map[uuid.UUID]bool, len(areas))
	for _, area := range areas {
		covered[area.project.ID] = true
	}

	folders, folderCount, err := s.Grants.Grants.ListSharedFolders(ctx, s.user.ID, maxPlaces, 0)
	if err != nil {
		return nil, nil, false, err
	}
	for _, f := range folders {
		if covered[f.ProjectID] {
			continue
		}
		// A custom role can give the folder without the files in it.
		_, err := s.Authorizer.ReadSharedFolder(ctx, s.principal(), authorization.FolderResource(f.ProjectID, f.Folder.ID))
		if authorization.IsDenied(err) {
			continue
		}
		if err != nil {
			return nil, nil, false, err
		}
		areas = append(areas, area{
			project: &model.Project{ID: f.ProjectID, Slug: f.ProjectSlug, Name: f.ProjectName},
			folder:  &f.Folder.ID, actor: viaShare,
		})
	}
	left = projectCount > maxPlaces || folderCount > maxPlaces
	for offset := 0; ; offset += maxCandidates {
		if offset >= maxPlaces {
			left = true
			break
		}
		entries, total, err := s.listSharedFiles(ctx, maxCandidates, offset)
		if err != nil {
			return nil, nil, false, err
		}
		lone = append(lone, entries...)
		if offset+maxCandidates >= total {
			break
		}
	}
	return areas, lone, left, nil
}

func (s *session) projectAreas(ctx context.Context, projects []*model.Project) ([]area, error) {
	ids := make([]uuid.UUID, len(projects))
	for i, project := range projects {
		ids[i] = project.ID
	}
	capabilities, err := s.Authorizer.ProjectListCapabilities(ctx, s.principal(), ids)
	if err != nil {
		return nil, err
	}
	var areas []area
	for _, project := range projects {
		if can := capabilities[project.ID]; can.CanReadProject && can.CanReadFolders && can.CanReadFiles {
			areas = append(areas, area{project: project, actor: files.Actor{Access: files.ResourceAccess}})
		}
	}
	return areas, nil
}

func (s *session) searchArea(ctx context.Context, in area, word string) (entries []Entry, more bool, err error) {
	result, err := s.Tree.SearchProject(ctx, in.project.ID, repository.SearchQuery{Query: word, FolderID: in.folder, Limit: maxCandidates})
	if err != nil {
		return nil, false, err
	}
	for _, folder := range result.Folders {
		entries = append(entries, s.folderEntry(in.actor, in.project, folder))
	}
	if len(result.Files) > 0 {
		ids := make([]uuid.UUID, len(result.Files))
		for i, file := range result.Files {
			ids[i] = file.FolderID
		}
		parents, err := s.Tree.GetFolders(ctx, ids)
		if err != nil {
			return nil, false, err
		}
		for _, file := range result.Files {
			if parent := parents[file.FolderID]; parent != nil {
				entries = append(entries, s.fileEntry(in.actor, in.project, file, parent.Path, true))
			}
		}
	}
	return entries, result.Total > len(result.Files)+len(result.Folders), nil
}
