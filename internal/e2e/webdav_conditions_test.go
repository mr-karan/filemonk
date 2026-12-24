package e2e

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

type davClient struct {
	env       *testutil.TestEnv
	owner     *model.User
	project   *model.Project
	base, pat string
}

func newDAVClient(t *testing.T) davClient {
	t.Helper()
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("dav@example.com", "Owner", true)
	project := env.CreateProject(owner, "DAV", "dav-test")
	return davClient{env, owner, project, "/dav/" + project.Slug + "/", davMovePAT(t, env, owner)}
}

func (c davClient) request(method, name, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, c.base+name, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	return c.send(req)
}

func (c davClient) send(req *http.Request) *httptest.ResponseRecorder {
	req.SetBasicAuth(c.owner.Email, c.pat)
	res := httptest.NewRecorder()
	c.env.Router.ServeHTTP(res, req)
	return res
}

func TestWebDAVRevisionValidators(t *testing.T) {
	c := newDAVClient(t)
	c.env.AssertStatus(c.request("PUT", "note", "one"), 201)
	first := c.request("GET", "note", "")
	body := "two"
	put := c.request("PUT", "note", body)
	c.env.AssertStatus(put, 204)
	get := c.request("GET", "note", "")
	current, err := c.env.Tree.GetByNameInFolder(t.Context(), c.env.GetRootFolder(c.project).ID, "note")
	if err != nil || current == nil {
		t.Fatalf("current file: %v", err)
	}
	old, tag := first.Header().Get("ETag"), get.Header().Get("ETag")
	if tag == old || tag != `"`+current.RevisionID.String()+`"` || tag != put.Header().Get("ETag") || tag != c.request("HEAD", "note", "").Header().Get("ETag") {
		t.Errorf("ETags before %s, after GET %s, PUT %s", old, tag, put.Header().Get("ETag"))
	}
	props := c.request("PROPFIND", "note", "", "Depth", "0")
	var result struct {
		Tag string `xml:"response>propstat>prop>getetag"`
	}
	if err := xml.Unmarshal(props.Body.Bytes(), &result); err != nil || result.Tag != tag {
		t.Errorf("PROPFIND ETag %q: %v", result.Tag, err)
	}
	if got := c.request("GET", "note", "", "If-None-Match", old); got.Code != 200 || got.Body.String() != body {
		t.Errorf("conditional GET = %d %q", got.Code, got.Body)
	}
	if got := c.request("PUT", "note", "bad", "If-Match", old); got.Code != 412 {
		t.Errorf("stale PUT = %d", got.Code)
	}
}

func TestWebDAVPreconditions(t *testing.T) {
	c := newDAVClient(t)
	for _, tc := range []struct {
		name, method, header, value string
		want                        int
	}{
		{"create only", "PUT", "If-None-Match", "*", 412},
		{"missing", "PUT", "If-Match", "*", 412},
		{"list", "PUT", "If-Match", `"a,b", TAG`, 204},
		{"head", "HEAD", "If-None-Match", "W/TAG", 304},
		{"delete", "DELETE", "If-Match", `"old"`, 412},
		{"copy", "COPY", "If-Match", `"old"`, 412},
		{"move", "MOVE", "If-Match", `"old"`, 412},
		{"weak", "DELETE", "If-Match", "W/TAG", 412},
		{"none", "PUT", "If-None-Match", `"other", W/TAG`, 412},
		{"date", "PUT", "If-Unmodified-Since", "Tue, 01 Jan 1980 00:00:00 GMT", 412},
		{"dav", "PUT", "If", `(["old"])`, 412},
		{"state", "PUT", "If", "(<DAV:no-lock>)", 412},
		{"and", "PUT", "If", "([TAG] <urn:uuid:unknown>)", 412},
		{"not", "PUT", "If", "(Not [TAG])", 412},
		{"or", "PUT", "If", `(["old"]) (Not <DAV:no-lock> [TAG])`, 204},
		{"tagged", "MOVE", "If", `<http://example.com/dav/dav-test/out-tagged> (["gone"])`, 412},
		{"tagged alternatives", "PUT", "If", `<http://example.com/dav/dav-test/missing> (["old"]) <http://example.com/dav/dav-test/tagged-alternatives> ([TAG])`, 204},
		{"propfind", "PROPFIND", "If", `(["old"])`, 412},
		{"malformed", "PUT", "If", "([TAG]", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := strings.ReplaceAll(tc.name, " ", "-")
			tag := ""
			if name != "missing" {
				put := c.request("PUT", name, "before")
				c.env.AssertStatus(put, 201)
				tag = put.Header().Get("ETag")
			}
			body := ""
			if tc.method == "PUT" {
				body = "after"
			}
			res := c.request(tc.method, name, body, tc.header, strings.ReplaceAll(tc.value, "TAG", tag), "Destination", c.base+"out-"+name, "Depth", "0")
			if res.Code != tc.want {
				t.Errorf("%s %s = %d, want %d", tc.method, tc.header, res.Code, tc.want)
			}
			if tc.want == 412 && tag == "" && c.request("HEAD", name, "").Code != 404 {
				t.Error("missing file created")
			}
			if tc.want == 412 && tag != "" && c.request("GET", name, "").Body.String() != "before" {
				t.Error("source changed")
			}
			if tc.want == 412 && c.request("GET", "out-"+name, "").Code != 404 {
				t.Error("destination created")
			}
		})
	}
}

func TestWebDAVConditionalDatesAndTags(t *testing.T) {
	c := newDAVClient(t)
	put := c.request("PUT", "file", "before")
	c.env.AssertStatus(put, 201)
	tag := put.Header().Get("ETag")
	old := "Tue, 01 Jan 1980 00:00:00 GMT"
	date := c.request("HEAD", "file", "").Header().Get("Last-Modified")
	c.env.AssertStatus(c.request("HEAD", "file", "", "If-Modified-Since", date), 304)
	c.env.AssertStatus(c.request("GET", "file", "", "If-Modified-Since", date, "If-None-Match", `"other"`), 200)
	c.env.AssertStatus(c.request("PUT", "file", "after", "If-Unmodified-Since", old, "If-Match", tag), 204)
	c.env.AssertStatus(c.request("PUT", "source", "copy"), 201)
	dest := "http://example.com" + c.base + "file"
	copyFile := func(etag string) *httptest.ResponseRecorder {
		return c.request("COPY", "source", "", "Destination", dest, "If", "<"+dest+"> (["+etag+"])")
	}
	c.env.AssertStatus(copyFile(tag), 412)
	current := c.request("GET", "file", "")
	if current.Body.String() != "after" {
		t.Fatalf("stale COPY changed destination to %q", current.Body)
	}
	c.env.AssertStatus(copyFile(current.Header().Get("ETag")), 204)
}

func TestWebDAVPutDuringMove(t *testing.T) {
	for _, tc := range []struct {
		name, src, dst, original, moved string
		existing                        bool
	}{
		{"file", "a1", "b1", "a1", "b1", true},
		{"parent", "a", "b", "a/note", "b/note", true},
		{"new file parent", "a", "b", "a/new", "b/new", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newDAVClient(t)
			if tc.src != tc.original {
				c.env.AssertStatus(c.request("MKCOL", tc.src, ""), 201)
			}
			if tc.existing {
				c.env.AssertStatus(c.request("PUT", tc.original, "before"), 201)
			}
			req := httptest.NewRequest("PUT", c.base+tc.original, nil)
			res := c.duringPut(t, req, func() {
				c.env.AssertStatus(c.request("MOVE", tc.src, "", "Destination", c.base+tc.dst), 201)
				if tc.src != tc.original {
					c.env.AssertStatus(c.request("MKCOL", tc.src, ""), 201)
				}
				c.env.AssertStatus(c.request("PUT", tc.original, "new"), 201)
			})
			if res.Code != 412 {
				t.Errorf("slow PUT = %d, want 412", res.Code)
			}
			if got := c.request("GET", tc.original, ""); got.Body.String() != "new" {
				t.Errorf("original path = %q", got.Body)
			}
			if got := c.request("GET", tc.moved, ""); (tc.existing && got.Body.String() != "before") || (!tc.existing && got.Code != 404) {
				t.Errorf("moved path = %d %q", got.Code, got.Body)
			}
		})
	}
}

func TestWebDAVCopyDuringRename(t *testing.T) {
	c := newDAVClient(t)
	c.env.AssertStatus(c.request("PUT", "source", "copy"), 201)
	c.env.AssertStatus(c.request("PUT", "target", "keep"), 201)
	response := requestDuringEntryMutation(t, c.env, c.project.ID, func() *httptest.ResponseRecorder {
		return c.request("COPY", "source", "", "Destination", c.base+"target")
	}, func(tx pgx.Tx) {
		if _, err := tx.Exec(t.Context(), "UPDATE files SET name='moved' WHERE name='target'"); err != nil {
			t.Fatal(err)
		}
	})
	if response.Code != 412 || c.request("GET", "moved", "").Body.String() != "keep" {
		t.Errorf("COPY followed renamed target, status %d", response.Code)
	}
}

func TestWebDAVConditionalMutationWaitsForRevision(t *testing.T) {
	for _, method := range []string{"DELETE", "MOVE"} {
		t.Run(method, func(t *testing.T) {
			c := newDAVClient(t)
			put := c.request("PUT", "file", "keep")
			c.env.AssertStatus(put, 201)
			res := requestDuringEntryMutation(t, c.env, c.project.ID, func() *httptest.ResponseRecorder {
				return c.request(method, "file", "", "If-Match", put.Header().Get("ETag"), "Destination", c.base+"other")
			}, func(tx pgx.Tx) {
				if _, err := tx.Exec(t.Context(), "UPDATE files SET revision_id=gen_random_uuid() WHERE name='file'"); err != nil {
					t.Fatal(err)
				}
			})
			if res.Code != 412 || c.request("GET", "file", "").Body.String() != "keep" {
				t.Errorf("%s changed another revision, status %d", method, res.Code)
			}
		})
	}
}

func TestWebDAVMKCOLDuringParentRename(t *testing.T) {
	c := newDAVClient(t)
	c.env.AssertStatus(c.request("MKCOL", "a", ""), 201)
	res := requestDuringEntryMutation(t, c.env, c.project.ID, func() *httptest.ResponseRecorder {
		return c.request("MKCOL", "a/child", "")
	}, func(tx pgx.Tx) {
		if _, err := tx.Exec(t.Context(), "UPDATE folders SET name='b',path='/b' WHERE path='/a'"); err != nil {
			t.Fatal(err)
		}
	})
	if res.Code != 412 || c.request("HEAD", "b/child", "").Code != 404 {
		t.Errorf("MKCOL followed moved parent, status %d", res.Code)
	}
}

func TestWebDAVCreateOnlyRace(t *testing.T) {
	c := newDAVClient(t)
	req := httptest.NewRequest("PUT", c.base+"file", nil)
	req.Header.Set("If-None-Match", "*")
	res := c.duringPut(t, req, func() {
		c.env.AssertStatus(c.request("PUT", "file", "winner"), 201)
	})
	if res.Code != 412 || c.request("GET", "file", "").Body.String() != "winner" {
		t.Errorf("create-only collision, status %d", res.Code)
	}
}

func (c davClient) duringPut(t *testing.T, req *http.Request, change func()) *httptest.ResponseRecorder {
	t.Helper()
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	req.Body = reader
	req.ContentLength = 2
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- c.send(req); _ = reader.Close() }()
	// The first byte is consumed after resolution and before publication.
	if _, err := io.WriteString(writer, "x"); err != nil {
		t.Fatal(err)
	}
	change()
	if _, err := io.WriteString(writer, "y"); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	return <-done
}
