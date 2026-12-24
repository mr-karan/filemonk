package e2e

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
)

// A member who can write to one shared folder must not learn, through a
// precondition, whether other paths exist or when they changed.
func TestWebDAVConditionsHideUnreadableResources(t *testing.T) {
	c := newDAVClient(t)
	root := c.env.GetRootFolder(c.project)
	shared := c.env.CreateFolder(c.project, c.owner, "shared", &root.ID)
	c.env.CreateFolder(c.project, c.owner, "hidden", &root.ID)
	c.env.AssertStatus(c.request("PUT", "hidden/file", "secret"), 201)
	c.env.AssertStatus(c.request("PUT", "shared/mine", "mine"), 201)
	tag := c.request("HEAD", "hidden/file", "").Header().Get("ETag")

	member := c.env.CreateUser("member@example.com", "Member", false)
	addDAVMoveRole(t, c.env, c.project, member, "browse-nothing")
	if err := c.env.CreateShareGrant(t.Context(), &model.ShareGrant{
		ProjectID: c.project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: shared.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: member.ID, Role: model.RoleEditor, CreatedBy: c.owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	m := c
	m.owner, m.pat = member, davMovePAT(t, c.env, member)
	c.env.AssertStatus(m.request("GET", "shared/mine", ""), 200)
	c.env.AssertStatus(m.request("GET", "hidden/file", ""), 403)

	t.Run("tagged If", func(t *testing.T) {
		for _, condition := range []string{`(["x"])`, `(Not ["x"])`, "([" + tag + "])", "(Not [" + tag + "])"} {
			var codes []int
			for _, name := range []string{"hidden/file", "hidden/missing"} {
				codes = append(codes, m.request("HEAD", "shared/mine", "", "If", "<"+c.base+name+"> "+condition).Code)
			}
			if codes[0] != codes[1] {
				t.Errorf("If %s = %d for an unreadable file, %d for a missing one", condition, codes[0], codes[1])
			}
		}
	})

	t.Run("tagged destination", func(t *testing.T) {
		destination := c.base + "hidden/file"
		right := m.request("COPY", "shared/mine", "", "Destination", destination, "If", "<"+destination+"> (["+tag+"])")
		wrong := m.request("COPY", "shared/mine", "", "Destination", destination, "If", "<"+destination+`> (["x"])`)
		if right.Code != wrong.Code {
			t.Errorf("COPY = %d with the current ETag, %d with another", right.Code, wrong.Code)
		}
	})

	t.Run("write preconditions", func(t *testing.T) {
		past, future := time.Now().Add(-24*time.Hour).UTC().Format(http.TimeFormat), time.Now().Add(24*time.Hour).UTC().Format(http.TimeFormat)
		for _, method := range []string{"DELETE", "MOVE", "COPY", "MKCOL"} {
			for _, header := range [][2]string{
				{"If-Match", tag}, {"If-Match", `"x"`}, {"If-None-Match", tag}, {"If-None-Match", `"x"`},
				{"If-Unmodified-Since", past}, {"If-Unmodified-Since", future}, {"If", "([" + tag + "])"}, {"If", `(["x"])`},
			} {
				got := m.request(method, "hidden/file", "", "Destination", c.base+"shared/copy", header[0], header[1])
				if got.Code != 403 {
					t.Errorf("%s with %s: %s = %d, want 403", method, header[0], header[1], got.Code)
				}
			}
		}
	})

	t.Run("missing paths", func(t *testing.T) {
		for _, header := range [][2]string{{"If-Match", "*"}, {"If-Match", `"x"`}, {"If", `(["x"])`}, {"If", "invalid"}, {"If-None-Match", "*"}} {
			for _, name := range []string{"hidden", "missing", "hidden/file", "hidden/missing"} {
				if got := m.request("MKCOL", name, "", header[0], header[1]); got.Code != 403 {
					t.Errorf("MKCOL %s with %s: %s = %d, want 403", name, header[0], header[1], got.Code)
				}
			}
		}
	})

	t.Run("MKCOL", func(t *testing.T) {
		for _, name := range []string{"hidden", "hidden/file", "missing"} {
			if got := m.request("MKCOL", name, ""); got.Code != 403 {
				t.Errorf("MKCOL %s without permission = %d, want 403", name, got.Code)
			}
		}
		for _, name := range []string{"hidden", "hidden/file"} {
			if got := c.request("MKCOL", name, ""); got.Code != 405 {
				t.Errorf("MKCOL %s as owner = %d, want 405", name, got.Code)
			}
		}
	})

	c.env.AssertStatus(c.request("GET", "hidden/file", ""), 200)
}

// Someone who can upload but not read must learn no more from a condition than
// from a plain upload, and can still ask not to replace a file.
func TestWebDAVConditionsForBlindUploader(t *testing.T) {
	c := newDAVClient(t)
	c.env.AssertStatus(c.request("PUT", "existing", "one"), 201)
	uploader := c.env.CreateUser("uploader@example.com", "Uploader", false)
	addDAVMoveRole(t, c.env, c.project, uploader, "blind-uploader", "file.upload", "folder.create")
	u := c
	u.owner, u.pat = uploader, davMovePAT(t, c.env, uploader)
	c.env.AssertStatus(u.request("GET", "existing", ""), 403)

	for _, method := range []string{"PUT", "MKCOL"} {
		for _, header := range [][2]string{{"If-Match", "*"}, {"If-Match", `"x"`}, {"If", `(["x"])`}, {"If", "invalid"}, {"If-None-Match", `"x"`}} {
			for _, name := range []string{"existing", "missing"} {
				if got := u.request(method, name, "", header[0], header[1]); got.Code != 403 {
					t.Errorf("%s %s with %s: %s = %d, want 403", method, name, header[0], header[1], got.Code)
				}
			}
		}
	}
	c.env.AssertStatus(u.request("PUT", "existing", "two", "If-None-Match", "*"), 403)
	c.env.AssertStatus(u.request("PUT", "created", "new", "If-None-Match", "*"), 201)
	c.env.AssertStatus(u.request("MKCOL", "folder", "", "If-None-Match", "*"), 201)
	c.env.AssertStatus(u.request("PUT", "plain", "new"), 201)
	c.env.AssertStatus(c.request("HEAD", "missing", ""), 404)
}

func TestWebDAVRepeatedWildcard(t *testing.T) {
	c := newDAVClient(t)
	c.env.AssertStatus(c.request("PUT", "note", "one"), 201)
	req := httptest.NewRequest("PUT", c.base+"note", strings.NewReader("two"))
	req.Header["If-None-Match"] = []string{"*", "*"}
	c.env.AssertStatus(c.send(req), 412)
}

func TestWebDAVIfUsesStrongComparison(t *testing.T) {
	c := newDAVClient(t)
	root := c.env.GetRootFolder(c.project)
	c.env.CreateFolder(c.project, c.owner, "docs", &root.ID)
	tag := c.request("HEAD", "docs", "").Header().Get("ETag")
	if got := c.request("DELETE", "docs", "", "If", "(["+tag+"])"); got.Code != 412 {
		t.Errorf("DELETE with a weak folder ETag %s = %d, want 412", tag, got.Code)
	}
}
