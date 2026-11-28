package e2e

import (
	"archive/zip"
	"bytes"
	"net/http"
	"reflect"
	"testing"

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
}
