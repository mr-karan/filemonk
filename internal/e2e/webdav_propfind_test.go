package e2e

import (
	"bytes"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestWebDAVPropfindEscapesHrefs(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	owner := env.CreateUser("dav-propfind@test.com", "Owner", true)
	project := env.CreateProject(owner, "Propfind", "dav-propfind")
	root := env.GetRootFolder(project)
	parent := env.CreateFolder(project, owner, "parent #?% 文", &root.ID)
	env.CreateFolder(project, owner, "child #?% 文", &parent.ID)
	file := env.CreateFile(parent, owner, "file #?% 文.txt", []byte("content"))

	_, pat, err := env.PATRepo.Create(t.Context(), owner.ID, "webdav", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatalf("create token: %v", err)
	}

	base := "/dav/" + project.Slug + "/parent%20%23%3F%25%20%E6%96%87/"
	req := httptest.NewRequest("PROPFIND", base, nil)
	req.SetBasicAuth(owner.Email, pat)
	req.Header.Set("Depth", "1")
	response := httptest.NewRecorder()
	env.Router.ServeHTTP(response, req)
	if response.Code != http.StatusMultiStatus {
		t.Fatalf("PROPFIND returned %d: %s", response.Code, response.Body.String())
	}

	var result struct {
		XMLName   xml.Name `xml:"DAV: multistatus"`
		Responses []struct {
			Href  string `xml:"DAV: href"`
			Props []struct {
				ResourceID string `xml:"urn:filemonk resource-id"`
				SHA256     string `xml:"urn:filemonk sha256"`
			} `xml:"DAV: propstat>prop"`
		} `xml:"DAV: response"`
	}
	if err := xml.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode PROPFIND response: %v", err)
	}
	fileHref := base + "file%20%23%3F%25%20%E6%96%87.txt"
	hrefs := make(map[string]bool, len(result.Responses))
	for _, entry := range result.Responses {
		hrefs[entry.Href] = true
		if entry.Href == fileHref {
			found := false
			for _, props := range entry.Props {
				found = found || (props.ResourceID == file.ID.String() && props.SHA256 == file.ChecksumSHA256)
			}
			if !found {
				t.Errorf("missing FileMonk properties in namespace urn:filemonk for %s", entry.Href)
			}
		}
	}
	for _, want := range []string{
		base,
		base + "child%20%23%3F%25%20%E6%96%87/",
		fileHref,
	} {
		if !hrefs[want] {
			t.Errorf("missing encoded href %q in %v", want, result.Responses)
		}
	}
	if !bytes.HasPrefix(response.Body.Bytes(), []byte(xml.Header)) {
		t.Error("PROPFIND response is missing the XML declaration")
	}
}
