package e2e

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/model"
)

func TestWhoAmI(t *testing.T) {
	f := newPathFixture(t)
	whoami := func(token string) handler.WhoAmI {
		t.Helper()
		return decodeData[handler.WhoAmI](t, f.Request(http.MethodGet, "/api/v1/auth/whoami", nil, token), http.StatusOK)
	}
	if got := whoami(f.token); got.User.ID != f.owner.ID || got.Token != nil {
		t.Errorf("session = %+v", got)
	}
	created, token, err := f.PATRepo.Create(t.Context(), f.owner.ID, "Nightly", nil, model.PATScope{ProjectID: &f.project.ID, ReadOnly: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := whoami(token)
	if got.User.ID != f.owner.ID || got.Token == nil || got.Token.ID != created.ID || !got.Token.ReadOnly ||
		got.Token.ProjectSlug == nil || *got.Token.ProjectSlug != f.project.Slug {
		t.Errorf("project token = %+v", got)
	}
	assertFailure(t, f.Request(http.MethodGet, "/api/v1/auth/whoami", nil, ""), http.StatusUnauthorized, "unauthorized", "")
}

func TestUnknownRoutesAnswerInJSON(t *testing.T) {
	f := newPathFixture(t)
	assertFailure(t, f.Request(http.MethodGet, "/api/v1/nothing", nil, f.token), http.StatusNotFound, "route_not_found", "GET /api/v1/nothing")
	assertFailure(t, f.Request(http.MethodGet, f.api+"/nothing", nil, f.token), http.StatusNotFound, "route_not_found", "/nothing")
	res := f.Request(http.MethodPut, f.api+"/folders", nil, f.token)
	assertFailure(t, res, http.StatusMethodNotAllowed, "method_not_allowed", "PUT")
	if got := res.Header().Get("Allow"); got != "DELETE, GET, PATCH, POST" {
		t.Errorf("Allow = %q", got)
	}
	if res.Header().Get("X-Trace-ID") == "" {
		t.Error("no X-Trace-ID")
	}
	f.AssertStatus(f.Request(http.MethodGet, f.api+"/folders/", nil, f.token), http.StatusOK)
}

func TestJSONBodiesAreStrict(t *testing.T) {
	f := newPathFixture(t)
	for body, want := range map[string][2]string{
		`{"path": "A", "create_parent": true}`: {"unknown_field", "create_parent"},
		`{"path": 5}`:                          {"invalid_request", "path has the wrong type"},
		`{"path": "A"} {"path": "B"}`:          {"invalid_request", "one JSON object"},
		`{"path": `:                            {"invalid_request", "one JSON object"},
		``:                                     {"invalid_request", "one JSON object"},
	} {
		req := httptest.NewRequest(http.MethodPost, f.api+"/folders", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+f.token)
		assertFailure(t, f.do(req), http.StatusBadRequest, want[0], want[1])
	}
	file := f.put(t, "/", "x")
	restore := "/files/" + file.ID.String() + "/revisions/" + file.RevisionID.String() + "/restore"
	for _, tc := range []struct{ method, path, body, errorType, mentions string }{
		{http.MethodPost, f.api + restore, `{"expected_revision_id": "` + file.RevisionID.String() + `", "typo": 1}`, "unknown_field", "typo"},
		{http.MethodPatch, f.api, `{"storage_quota_bytes": "ten"}`, "invalid_request", "storage_quota_bytes has the wrong type"},
		{http.MethodPatch, f.api + "/files/" + file.ID.String(), `{"folder_id": "abc"}`, "invalid_request", "invalid UUID"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+f.token)
		assertFailure(t, f.do(req), http.StatusBadRequest, tc.errorType, tc.mentions)
	}
	if got := f.folderPaths(t); len(got) != 1 {
		t.Errorf("folders = %q", got)
	}
}
