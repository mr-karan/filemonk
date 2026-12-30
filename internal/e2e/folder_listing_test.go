package e2e

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

type folderListing struct {
	names []string
	total any
}

func readListing(t *testing.T, env *testutil.TestEnv, url, token string) folderListing {
	t.Helper()
	res := env.Request(http.MethodGet, url, nil, token)
	if res.Code != http.StatusOK {
		t.Fatalf("GET %s returned %d: %s", url, res.Code, res.Body.String())
	}
	body := env.ParseResponse(res)
	data := body["data"].(map[string]any)
	var listing folderListing
	if page, ok := body["page"].(map[string]any); ok {
		listing.total = page["total"]
	}
	for _, kind := range []string{"folders", "files"} {
		for _, entry := range data[kind].([]any) {
			listing.names = append(listing.names, entry.(map[string]any)["name"].(string))
		}
	}
	return listing
}

func assertRefused(t *testing.T, res *httptest.ResponseRecorder, hint string) {
	t.Helper()
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), hint) {
		t.Errorf("returned %d %.200s, want 400 that mentions %q", res.Code, res.Body.String(), hint)
	}
}

// folderEndpoints returns every JSON endpoint that lists the folder, with the
// token that reads it.
func folderEndpoints(t *testing.T, env *testutil.TestEnv, project *model.Project, owner *model.User, folder *model.Folder) map[string][2]string {
	t.Helper()
	grantee := env.CreateUser("listing-grantee@test.com", "Grantee", false)
	if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: grantee.ID, Role: model.RoleViewer, CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	api := "/api/v1/projects/" + project.Slug
	link := createFolderLink(t, env, api+"/share-links", env.GetToken(owner), folder.ID, false)
	return map[string][2]string{
		"project": {api + "/folders/" + folder.ID.String(), env.GetToken(owner)},
		"shared":  {"/api/v1/shared/folders/" + folder.ID.String(), env.GetToken(grantee)},
		"public":  {"/api/v1/s/" + link + "/contents", ""},
	}
}

func TestFolderListingPagesFoldersThenFiles(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("listing-pages@test.com", "Owner", false)
	project := env.CreateProject(owner, "Listing pages", "listing-pages")
	root := env.GetRootFolder(project)
	folder := env.CreateFolder(project, owner, "Folder", &root.ID)
	for _, parent := range []*model.Folder{root, folder} {
		for _, name := range []string{"d.txt", "c.txt"} {
			env.CreateFile(parent, owner, name, []byte(name))
		}
		env.CreateFolder(project, owner, "b", &parent.ID)
	}
	env.CreateFolder(project, owner, "a", &folder.ID)

	endpoints := folderEndpoints(t, env, project, owner, folder)
	want := map[string][]string{"root": {"Folder", "b", "c.txt", "d.txt"}}
	for name := range endpoints {
		want[name] = []string{"a", "b", "c.txt", "d.txt"}
	}
	endpoints["root"] = [2]string{"/api/v1/projects/listing-pages/folders", env.GetToken(owner)}

	for name, endpoint := range endpoints {
		t.Run(name, func(t *testing.T) {
			url, token := endpoint[0], endpoint[1]
			if whole := readListing(t, env, url, token); !reflect.DeepEqual(whole, folderListing{names: want[name]}) {
				t.Errorf("whole folder = %v, want %v and no total", whole, want[name])
			}
			for _, tc := range []struct{ limit, offset int }{{1, 0}, {1, 1}, {1, 2}, {3, 0}, {3, 1}, {2, 3}, {1000, 0}, {1, 4}, {1, 9}} {
				page := url + "?limit=" + strconv.Itoa(tc.limit) + "&offset=" + strconv.Itoa(tc.offset)
				from := min(tc.offset, 4)
				names := want[name][from:min(from+tc.limit, 4)]
				got := readListing(t, env, page, token)
				if strings.Join(got.names, " ") != strings.Join(names, " ") || got.total != float64(4) {
					t.Errorf("limit %d offset %d = %v, want %v of 4", tc.limit, tc.offset, got, names)
				}
			}
			for _, query := range []string{"limit=0", "limit=-1", "limit=1001", "limit=ten", "limit="} {
				assertRefused(t, env.Request(http.MethodGet, url+"?"+query, nil, token), "limit must be between 1 and 1000")
			}
			assertRefused(t, env.Request(http.MethodGet, url+"?offset=1", nil, token), "offset needs limit, between 1 and 1000")
			// 4294967295 does not fit the database's 32-bit offset and wraps to -1.
			for _, offset := range []string{"-1", "4294967295", "ten"} {
				assertRefused(t, env.Request(http.MethodGet, url+"?limit=1&offset="+offset, nil, token), "offset is out of range")
			}
		})
	}
}

func TestFolderAboveTheLimitIsOnlyReadInPages(t *testing.T) {
	c := newDAVClient(t)
	env, owner, project := c.env, c.owner, c.project
	root := env.GetRootFolder(project)
	many := env.CreateFolder(project, owner, "Many", &root.ID)
	if _, err := env.DB.Pool.Exec(t.Context(), `
		INSERT INTO files (folder_id, name, size_bytes, mime_type, storage_key, checksum_sha256, uploaded_by)
		SELECT $1, 'scan-' || i || '.pdf', i, 'application/pdf', 'many/' || i, repeat('0', 64), $2
		FROM generate_series(1, 10001) AS i`, many.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	endpoints := folderEndpoints(t, env, project, owner, many)

	paged := map[string][]string{}
	for name, endpoint := range endpoints {
		url, token := endpoint[0], endpoint[1]
		assertRefused(t, env.Request(http.MethodGet, url, nil, token), "limit and offset")
		for offset := 0; offset < 10001; offset += 1000 {
			page := readListing(t, env, url+"?limit=1000&offset="+strconv.Itoa(offset), token)
			if page.total != float64(10001) {
				t.Fatalf("%s: total = %v, want 10001", name, page.total)
			}
			paged[name] = append(paged[name], page.names...)
		}
	}

	// WebDAV has no paging, and a client could take a short list for deletions.
	listed := c.request("PROPFIND", "Many/", "", "Depth", "1")
	if entries := strings.Count(listed.Body.String(), "<D:response>"); listed.Code != http.StatusMultiStatus || entries != 10002 {
		t.Errorf("WebDAV returned %d with %d entries, want the folder and its 10001 files", listed.Code, entries)
	}

	if _, err := env.DB.Pool.Exec(t.Context(), "DELETE FROM files WHERE folder_id = $1 AND name = 'scan-1.pdf'", many.ID); err != nil {
		t.Fatal(err)
	}
	for name, endpoint := range endpoints {
		whole := readListing(t, env, endpoint[0], endpoint[1])
		if len(whole.names) != 10000 || whole.total != nil {
			t.Errorf("%s: a folder at the limit returned %d entries, want all 10000", name, len(whole.names))
		}
		rest := slices.DeleteFunc(paged[name], func(entry string) bool { return entry == "scan-1.pdf" })
		if !slices.Equal(rest, whole.names) {
			t.Errorf("%s: the pages hold %d other entries, want the same ones in the same order as the whole folder", name, len(rest))
		}
	}
}

func TestFolderTreeAboveTheLimitPointsToOneLevel(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("tree-limit@test.com", "Owner", false)
	project := env.CreateProject(owner, "Tree limit", "tree-limit")
	root := env.GetRootFolder(project)
	many := env.CreateFolder(project, owner, "Many", &root.ID)
	token := env.GetToken(owner)
	// With Many itself, the tree holds one folder more than it may.
	if _, err := env.DB.Pool.Exec(t.Context(), `
		INSERT INTO folders (project_id, parent_id, name, path, created_by)
		SELECT $1, $2, 'folder-' || i, '/Many/folder-' || i, $3
		FROM generate_series(1, 10000) AS i`, project.ID, many.ID, owner.ID); err != nil {
		t.Fatal(err)
	}

	tree := "/api/v1/projects/tree-limit/folders/tree"
	children := func(parent uuid.UUID) int {
		t.Helper()
		res := env.Request(http.MethodGet, tree+"?parent_id="+parent.String(), nil, token)
		env.AssertStatus(res, http.StatusOK)
		return len(env.ParseResponse(res)["data"].([]any))
	}
	assertRefused(t, env.Request(http.MethodGet, tree, nil, token), "parent_id")
	if got := children(root.ID); got != 1 {
		t.Errorf("one level of the root = %d folders, want 1", got)
	}
	if got := children(many.ID); got != 10000 {
		t.Errorf("one level at the limit = %d folders, want 10000", got)
	}

	env.CreateFolder(project, owner, "last", &many.ID)
	assertRefused(t, env.Request(http.MethodGet, tree+"?parent_id="+many.ID.String(), nil, token), "limit and offset")
}
