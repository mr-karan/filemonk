package e2e

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestEntryNamesAreOneNamespace pins that a file and a folder cannot share a
// name inside one folder on any write path, not only at upload. The rule was
// enforced for uploads and folder creation and nowhere else, so a rename, a
// move, or a trash restore could put a file and a folder called the same
// thing side by side, which WebDAV cannot even address.
func TestEntryNamesAreOneNamespace(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("names@test.com", "Owner", true)
	project := env.CreateProject(owner, "Names", "names")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	base := "/api/v1/projects/" + project.Slug

	reports := env.CreateFolder(project, owner, "reports", &root.ID)
	notes := env.CreateFile(root, owner, "notes.txt", []byte("notes"))
	shadow := env.CreateFolder(project, owner, "notes.txt", &reports.ID)

	env.AssertStatus(env.Request(http.MethodPatch, base+"/files/"+notes.ID.String(), map[string]string{"name": "reports"}, token), http.StatusConflict)
	env.AssertStatus(env.Request(http.MethodPatch, base+"/folders/"+reports.ID.String(), map[string]string{"name": "notes.txt"}, token), http.StatusConflict)
	env.AssertStatus(env.Request(http.MethodPatch, base+"/files/"+notes.ID.String(), map[string]string{"folder_id": reports.ID.String()}, token), http.StatusConflict)
	env.AssertStatus(env.Request(http.MethodPatch, base+"/folders/"+shadow.ID.String(), map[string]string{"parent_id": root.ID.String()}, token), http.StatusConflict)

	// A restore lands beside a folder that took its name under a numbered
	// name, the same way an upload with keep_both would.
	drafts := env.CreateFile(root, owner, "drafts", []byte("draft"))
	env.AssertStatus(env.Request(http.MethodDelete, base+"/files/"+drafts.ID.String(), nil, token), http.StatusNoContent)
	env.CreateFolder(project, owner, "drafts", &root.ID)
	restored := env.Request(http.MethodPost, base+"/trash/"+drafts.ID.String()+"/restore", nil, token)
	env.AssertStatus(restored, http.StatusOK)
	var out struct {
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(restored.Body.Bytes(), &out); err != nil || out.Data.Name != "drafts (1)" {
		t.Fatalf("restored as %q (%v), want drafts (1)", out.Data.Name, err)
	}

	// Ordinary renames are untouched.
	env.AssertStatus(env.Request(http.MethodPatch, base+"/files/"+notes.ID.String(), map[string]string{"name": "notes-2.txt"}, token), http.StatusOK)
}
