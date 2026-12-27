package e2e

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestSelectionZIPIncludesOverlappingEntriesOnce(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("zip-overlap@test.com", "Owner", false)
	project := env.CreateProject(owner, "ZIP overlap", "zip-overlap")
	root := env.GetRootFolder(project)
	parent := env.CreateFolder(project, owner, "Parent", &root.ID)
	child := env.CreateFolder(project, owner, "Child", &parent.ID)
	file := env.CreateFile(child, owner, "report.txt", []byte("report"))

	url := "/api/v1/projects/" + project.Slug + "/download-zip?item=file:" + file.ID.String() +
		"&item=folder:" + child.ID.String() + "&item=folder:" + parent.ID.String()
	res := env.Request(http.MethodGet, url, nil, env.GetToken(owner))
	env.AssertStatus(res, http.StatusOK)
	archive, err := zip.NewReader(bytes.NewReader(res.Body.Bytes()), int64(res.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range archive.File {
		names = append(names, entry.Name)
	}
	want := []string{"Parent/", "Parent/Child/", "Parent/Child/report.txt"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("ZIP entries = %q, want %q", names, want)
	}
}

// Cleaning replaces a colon, so names that differ in FileMonk can become equal.
func TestLinkZIPKeepsNamesThatCleaningMakesEqual(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("zip-names@test.com", "Owner", false)
	project := env.CreateProject(owner, "ZIP names", "zip-names")
	root := env.GetRootFolder(project)
	shared := env.CreateFolder(project, owner, "Shared", &root.ID)
	for _, name := range []string{"a:b.txt", "a_b.txt", "c_d"} {
		env.CreateFile(shared, owner, name, []byte(name))
	}
	for _, name := range []string{"c:d", "e:f", "e_f"} {
		folder := env.CreateFolder(project, owner, name, &shared.ID)
		for _, file := range []string{"1.txt", "2.txt"} {
			env.CreateFile(folder, owner, file, []byte(name))
		}
	}

	link := createFolderLink(t, env, "/api/v1/projects/"+project.Slug+"/share-links", env.GetToken(owner), shared.ID, false)
	res := env.Request(http.MethodGet, "/api/v1/s/"+link+"/download", nil, "")
	env.AssertStatus(res, http.StatusOK)
	archive, err := zip.NewReader(bytes.NewReader(res.Body.Bytes()), int64(res.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	folders := make(map[string]string)
	for _, entry := range archive.File {
		names = append(names, entry.Name)
		dir, _, nested := strings.Cut(entry.Name, "/")
		if !nested {
			continue
		}
		body, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(body)
		if err != nil {
			t.Fatal(err)
		}
		if first, ok := folders[dir]; ok && first != string(content) {
			t.Errorf("%s holds files of both %s and %s", dir, first, content)
		}
		folders[dir] = string(content)
	}
	slices.Sort(names)
	want := []string{
		"a_b (2).txt", "a_b.txt", "c_d", "c_d (2)/1.txt", "c_d (2)/2.txt",
		"e_f (2)/1.txt", "e_f (2)/2.txt", "e_f/1.txt", "e_f/2.txt",
	}
	if !slices.Equal(names, want) {
		t.Errorf("ZIP entries = %q, want %q", names, want)
	}
}

func TestZIPLimitsReturnJSONBeforeStreaming(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("zip-limits@test.com", "Owner", false)
	project := env.CreateProject(owner, "ZIP limits", "zip-limits")
	root := env.GetRootFolder(project)
	many := env.CreateFolder(project, owner, "Many", &root.ID)
	large := env.CreateFolder(project, owner, "Large", &root.ID)
	env.CreateFile(large, owner, "first.bin", []byte("first"))
	env.CreateFile(large, owner, "second.bin", []byte("second"))

	// The server can reject the total using metadata, without reading 12 GiB.
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE files SET size_bytes = $1 WHERE folder_id = $2", int64(6<<30), large.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), `
		INSERT INTO folders (project_id, parent_id, name, path, created_by)
		SELECT $1, $2, 'folder-' || i, '/Many/folder-' || i, $3
		FROM generate_series(1, 10001) AS i`, project.ID, many.ID, owner.ID); err != nil {
		t.Fatal(err)
	}

	api := "/api/v1/projects/" + project.Slug
	token := env.GetToken(owner)
	link := createFolderLink(t, env, api+"/share-links", token, large.ID, false)
	for _, tc := range []struct {
		name, url, token string
	}{
		{"entries", api + "/download-zip?item=folder:" + many.ID.String(), token},
		{"bytes", api + "/download-zip?item=folder:" + large.ID.String(), token},
		{"link bytes", "/api/v1/s/" + link + "/download", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := env.Request(http.MethodGet, tc.url, nil, tc.token)
			if res.Code != http.StatusUnprocessableEntity || res.Header().Get("Content-Type") != "application/json" || res.Header().Get("Content-Disposition") != "" {
				t.Fatalf("ZIP response = %d, type %q, disposition %q, want JSON 422 without an attachment",
					res.Code, res.Header().Get("Content-Type"), res.Header().Get("Content-Disposition"))
			}
		})
	}

	for _, tc := range []struct {
		name, mode, accept string
		html               bool
	}{
		{"navigation", "navigate", "application/json", true},
		{"prefer HTML", "", "application/json;q=0.5, text/html", true},
		{"prefer JSON", "", "text/html;q=0.5, application/json", false},
		{"reject HTML", "", "text/html;q=0, */*", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/s/"+link+"/download", nil)
			req.Header.Set("Sec-Fetch-Mode", tc.mode)
			req.Header.Set("Accept", tc.accept)
			res := httptest.NewRecorder()
			env.Router.ServeHTTP(res, req)
			if res.Code != http.StatusUnprocessableEntity {
				t.Fatalf("ZIP status = %d, want 422", res.Code)
			}
			contentType := res.Header().Get("Content-Type")
			wantType := "application/json"
			if tc.html {
				wantType = "text/html"
			}
			if !strings.HasPrefix(contentType, wantType) {
				t.Fatalf("ZIP Content-Type = %q, want %q", contentType, wantType)
			}
		})
	}

}

func TestSelectionZIPPreparationBudget(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("zip-prep-owner@test.com", "Owner", false)
	member := env.CreateUser("zip-prep-member@test.com", "Member", false)
	grantee := env.CreateUser("zip-prep-grantee@test.com", "Grantee", false)
	project := env.CreateProject(owner, "ZIP preparation", "zip-preparation")
	root := env.GetRootFolder(project)
	dirs := env.CreateFolder(project, owner, "Directories", &root.ID)
	documents := env.CreateFolder(project, owner, "Documents", &root.ID)
	seed := env.CreateFile(documents, owner, "file-0", []byte("ZIP test"))
	env.AddMember(project.ID, member.ID, model.RoleViewer)
	for _, folder := range []*model.Folder{dirs, documents} {
		if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
			ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
			SubjectType: model.ShareSubjectUser, SubjectID: grantee.ID, Role: model.RoleViewer, CreatedBy: owner.ID,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.DB.Pool.Exec(t.Context(), `
		INSERT INTO folders (project_id, parent_id, name, path, created_by)
		SELECT $1, $2, 'folder-' || i, $3 || '/folder-' || i, $4
		FROM generate_series(1, 9999) AS i`, project.ID, dirs.ID, dirs.Path, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), `
		INSERT INTO files (folder_id, name, size_bytes, storage_key, uploaded_by)
		SELECT $1, 'file-' || i, $2, $3, $4 FROM generate_series(1, 9998) AS i`,
		documents.ID, seed.SizeBytes, seed.StorageKey, owner.ID); err != nil {
		t.Fatal(err)
	}

	// Trace the real read snapshot on a pool that never runs fixture queries.
	var tracer queryCounter
	poolConfig := env.DB.Pool.Config()
	poolConfig.ConnConfig.Tracer = &tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := &repository.DB{Pool: pool, Queries: sqlc.New(pool)}
	ops := files.New(files.Dependencies{Tree: repository.NewTreeStore(db, false), Storage: env.StorageManager})

	// Loading a subtree and its inherited permissions takes a fixed number
	// of queries, regardless of how many entries the archive contains.
	const queryBudget = 12
	for _, tc := range []struct {
		name    string
		actor   files.Actor
		project *model.Project
	}{
		{"project", files.Actor{Access: files.ProjectAccess, Principal: authorization.PrincipalFromUser(member)}, project},
		{"shared", files.Actor{Access: files.SharedAccess, Principal: authorization.PrincipalFromUser(grantee)}, nil},
	} {
		for _, folder := range []*model.Folder{documents, dirs} {
			t.Run(tc.name+"/"+folder.Name, func(t *testing.T) {
				selection := []files.ZIPSelection{{Kind: model.ResourceTypeFolder, ID: folder.ID}}
				before := tracer.queries.Load()
				archive, err := ops.SelectionZIP(t.Context(), tc.actor, tc.project, selection)
				if err != nil {
					t.Fatal(err)
				}
				if len(archive.Entries) != 9999 {
					t.Fatalf("prepared %d entries, want 9999", len(archive.Entries))
				}
				count := tracer.queries.Load() - before
				t.Logf("prepared %d ZIP entries using %d SQL queries", len(archive.Entries), count)
				if count == 0 || count > queryBudget {
					t.Errorf("ZIP preparation issued %d SQL queries, want between 1 and %d", count, queryBudget)
				}
			})
		}
	}
}

func TestSharedSelectionZIPHonorsNestedAndDirectGrants(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("zip-grant-owner@test.com", "Owner", true)
	grantee := env.CreateUser("zip-grantee@test.com", "Grantee", false)
	project := env.CreateProject(owner, "ZIP grants", "zip-grants")
	root := env.GetRootFolder(project)
	parent := env.CreateFolder(project, owner, "Shared", &root.ID)
	child := env.CreateFolder(project, owner, "Nested", &parent.ID)
	private := env.CreateFolder(project, owner, "Private", &root.ID)
	skipped := env.CreateFile(parent, owner, "skipped.txt", []byte("skip"))
	env.CreateFile(child, owner, "allowed.txt", []byte("nested grant"))
	directInside := env.CreateFile(parent, owner, "inside.txt", []byte("direct grant within shared folder"))
	directOutside := env.CreateFile(private, owner, "direct.txt", []byte("direct grant without parent grant"))
	outside := env.CreateFile(private, owner, "outside.txt", []byte("private"))
	readOnly, err := env.AuthorizationRepo.CreateRole(t.Context(), repository.RoleDefinition{
		Scope: "share", DisplayName: "Read without download", Slug: "read-without-download",
		Permissions: []string{string(authorization.ActionFolderRead), string(authorization.ActionFileRead)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	grant := func(kind model.ResourceType, id uuid.UUID, role model.Role) {
		t.Helper()
		if err := env.CreateShareGrant(t.Context(), &model.ShareGrant{
			ProjectID: project.ID, ResourceType: kind, ResourceID: id,
			SubjectType: model.ShareSubjectUser, SubjectID: grantee.ID, Role: role, CreatedBy: owner.ID,
		}); err != nil {
			t.Fatal(err)
		}
	}
	grant(model.ResourceTypeFolder, parent.ID, model.Role(readOnly.Slug))
	grant(model.ResourceTypeFolder, child.ID, model.RoleViewer)
	grant(model.ResourceTypeFile, directInside.ID, model.RoleViewer)
	grant(model.ResourceTypeFile, directOutside.ID, model.RoleViewer)

	base := "/api/v1/shared/download-zip?item="
	folder := "folder:" + parent.ID.String()
	token := env.GetToken(grantee)
	for _, tc := range []struct {
		name, query, token string
		status             int
		entries            []string
	}{
		{"admin without grant", folder, env.GetToken(owner), http.StatusNotFound, nil},
		{"outside file", folder + "&item=file:" + outside.ID.String(), token, http.StatusNotFound, nil},
		{"explicit undownloadable file", folder + "&item=file:" + skipped.ID.String(), token, http.StatusNotFound, nil},
		{"nested and direct grants", folder + "&item=folder:" + child.ID.String() + "&item=file:" + directOutside.ID.String(),
			token, http.StatusOK, []string{"Shared/", "Shared/Nested/", "Shared/Nested/allowed.txt", "Shared/inside.txt", "direct.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := env.Request(http.MethodGet, base+tc.query, nil, tc.token)
			env.AssertStatus(res, tc.status)
			if tc.status != http.StatusOK {
				return
			}
			archive, err := zip.NewReader(bytes.NewReader(res.Body.Bytes()), int64(res.Body.Len()))
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, entry := range archive.File {
				names = append(names, entry.Name)
			}
			if !reflect.DeepEqual(names, tc.entries) {
				t.Errorf("ZIP entries = %q, want %q", names, tc.entries)
			}
		})
	}
}
