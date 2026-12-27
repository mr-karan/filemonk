package handler_test

import (
	"encoding/xml"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
)

func TestWebDAVCollectionsAndFiles(t *testing.T) {
	env := handlerTestEnv(t)
	owner := env.CreateUser("dav-owner@example.com", "Owner", true)
	project := env.CreateProject(owner, "DAV", "dav-test")
	root := env.GetRootFolder(project)
	name := "<folder>"
	folder := env.CreateFolder(project, owner, name, &root.ID)
	env.CreateFile(folder, owner, "report.html", []byte("report"))

	_, pat, err := env.PATRepo.Create(t.Context(), owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.SetBasicAuth(owner.Email, pat)
		req.Header.Set("Depth", "0")
		res := httptest.NewRecorder()
		env.Router.ServeHTTP(res, req)
		return res
	}
	base := "/dav/" + project.Slug + "/"
	folderURL := base + url.PathEscape(name) + "/"
	fileURL := folderURL + "report.html"

	t.Run("PROPFIND describes a DAV collection", func(t *testing.T) {
		res := request("PROPFIND", folderURL)
		if res.Code != http.StatusMultiStatus {
			t.Fatalf("status = %d, want 207: %s", res.Code, res.Body.String())
		}
		var result struct {
			XMLName   xml.Name `xml:"DAV: multistatus"`
			Responses []struct {
				Href       string `xml:"DAV: href"`
				Status     string `xml:"DAV: propstat>status"`
				Collection *struct {
					XMLName xml.Name
				} `xml:"propstat>prop>resourcetype>collection"`
			} `xml:"DAV: response"`
		}
		if err := xml.Unmarshal(res.Body.Bytes(), &result); err != nil {
			t.Fatalf("decode DAV multistatus: %v", err)
		}
		if len(result.Responses) != 1 {
			t.Fatalf("responses = %d, want one collection at depth zero", len(result.Responses))
		}
		entry := result.Responses[0]
		if entry.Href != folderURL || entry.Status != "HTTP/1.1 200 OK" || entry.Collection == nil {
			t.Fatalf("DAV response = %+v, want successful collection at %q: %s", entry, folderURL, res.Body.String())
		}
		t.Run("collection namespace", func(t *testing.T) {
			if ns := entry.Collection.XMLName.Space; ns != "DAV:" {
				t.Fatalf("collection namespace = %q, want DAV:", ns)
			}
		})
	})
	t.Run("root cannot be deleted", func(t *testing.T) {
		env.AssertStatus(request(http.MethodDelete, base), http.StatusForbidden)
		env.AssertStatus(request(http.MethodHead, base), http.StatusOK)
	})
	t.Run("folder GET escapes its name and blocks active content", func(t *testing.T) {
		res := request(http.MethodGet, folderURL)
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "&lt;folder&gt;") || strings.Contains(res.Body.String(), name) {
			t.Fatalf("folder GET = %d %q, want escaped name", res.Code, res.Body.String())
		}
		if policy := res.Header().Get("Content-Security-Policy"); !strings.Contains(policy, "default-src 'none'") {
			t.Errorf("Content-Security-Policy = %q, want default-src 'none'", policy)
		}
		if etag := res.Header().Get("ETag"); !strings.HasPrefix(etag, `W/"`) || !strings.HasSuffix(etag, `"`) {
			t.Errorf("folder ETag = %q, want a weak ETag", etag)
		}
	})
	t.Run("file GET uses the normalized path and forces attachment", func(t *testing.T) {
		res := request(http.MethodGet, folderURL+"/report.html")
		if res.Code != http.StatusOK || res.Body.String() != "report" {
			t.Fatalf("file GET = %d %q, want stored content", res.Code, res.Body.String())
		}
		disposition, params, err := mime.ParseMediaType(res.Header().Get("Content-Disposition"))
		if err != nil || disposition != "attachment" || params["filename"] != "report.html" {
			t.Errorf("Content-Disposition = %q, want attachment named report.html", res.Header().Get("Content-Disposition"))
		}
		etag := res.Header().Get("ETag")
		head := request(http.MethodHead, fileURL)
		env.AssertStatus(head, http.StatusOK)
		if !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) || etag != head.Header().Get("ETag") {
			t.Errorf("file ETag = %q, HEAD ETag = %q, want the same strong ETag", etag, head.Header().Get("ETag"))
		}
	})
}

func TestWebDAVAuthorizationWithoutPolicyStore(t *testing.T) {
	env := handlerTestEnv(t)
	owner := env.CreateUser("dav-admin@example.com", "Admin", true)
	member := env.CreateUser("dav-member@example.com", "Member", false)
	project := env.CreateProject(owner, "DAV", "dav-test")
	operations := files.New(files.Dependencies{Tree: env.Tree, Authorizer: authorization.NewEvaluator(nil, env.AuthorizationRepo)})
	h := handler.NewWebDAVHandler(operations, env.Tree, httpx.BaseURLs{})

	for _, tc := range []struct {
		user *model.User
		want int
	}{
		{member, http.StatusInternalServerError},
		{owner, http.StatusOK},
	} {
		t.Run(tc.user.Name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodHead, "/dav/dav-test/", nil)
			ctx := middleware.WithUser(middleware.WithProject(req.Context(), project), tc.user)
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req.WithContext(ctx))
			env.AssertStatus(res, tc.want)
		})
	}
}

func TestWebDAVRoutingRequiresAuthenticationAndProject(t *testing.T) {
	env := handlerTestEnv(t)
	owner := env.CreateUser("dav-routing@example.com", "Owner", true)
	project := env.CreateProject(owner, "DAV", "dav-routing")
	_, pat, err := env.PATRepo.Create(t.Context(), owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	noAuth := httptest.NewRecorder()
	env.Router.ServeHTTP(noAuth, httptest.NewRequest(http.MethodGet, "/dav/"+project.Slug+"/", nil))
	env.AssertStatus(noAuth, http.StatusUnauthorized)
	if noAuth.Header().Get("WWW-Authenticate") == "" {
		t.Error("expected WWW-Authenticate header")
	}

	missing := httptest.NewRequest(http.MethodGet, "/dav/missing-project/", nil)
	missing.SetBasicAuth(owner.Email, pat)
	response := httptest.NewRecorder()
	env.Router.ServeHTTP(response, missing)
	env.AssertStatus(response, http.StatusNotFound)
}
