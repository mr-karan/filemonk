package e2e

import (
	"encoding/xml"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebDAVProperties(t *testing.T) {
	c := newDAVClient(t)
	c.env.AssertStatus(c.request("MKCOL", "folder", ""), 201)
	c.env.AssertStatus(c.request("PUT", "folder/file", "hello"), 201)
	const start = `<propfind xmlns="DAV:">`
	const end = "</propfind>"
	for _, tc := range []struct {
		name, depth, body string
		want              int
	}{
		{"syntax", "0", start, 400},
		{"invalid namespace", "0", start + `<prop><x:foo xmlns:x=""/></prop>` + end, 400},
		{"trailing XML", "0", start + "<allprop/>" + end + "<other/>", 400},
		{"oversize", "1", start + "<allprop/>" + strings.Repeat(" ", 1<<20) + end, 413},
		{"depth", "2", "", 400},
		{"infinity", "infinity", "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := c.request("PROPFIND", "folder", tc.body, "Depth", tc.depth)
			if res.Code != tc.want {
				t.Errorf("status %d, want %d", res.Code, tc.want)
			}
			if tc.want == 403 {
				var body struct {
					XMLName xml.Name  `xml:"DAV: error"`
					Finite  *struct{} `xml:"DAV: propfind-finite-depth"`
				}
				if err := xml.Unmarshal(res.Body.Bytes(), &body); err != nil || body.Finite == nil {
					t.Error("missing finite depth error")
				}
			}
		})
	}
	for _, tc := range []struct {
		name, method, path, body string
		want                     map[xml.Name]string
		count                    int
	}{
		{
			"named", "PROPFIND", "folder/file",
			start + `<prop><getcontentlength/><getetag xmlns="urn:other"/></prop>` + end,
			map[xml.Name]string{
				{Space: "DAV:", Local: "getcontentlength"}: "200 5",
				{Space: "urn:other", Local: "getetag"}:     "404",
			}, 2,
		},
		{
			"names", "PROPFIND", "folder/file", start + "<propname/>" + end,
			map[xml.Name]string{
				{Space: "DAV:", Local: "displayname"}:    "200",
				{Space: "urn:filemonk", Local: "sha256"}: "200",
			}, 9,
		},
		{
			"all", "PROPFIND", "folder", start + "<allprop/>" + end,
			map[xml.Name]string{{Space: "DAV:", Local: "displayname"}: "200 folder"}, 6,
		},
		{
			"patch", "PROPPATCH", "folder/file",
			`<propertyupdate xmlns="DAV:">
 <set><prop><a xmlns="urn:one">value</a></prop></set>
 <remove><prop><b xmlns="urn:two"/></prop></remove>
 </propertyupdate>`,
			map[xml.Name]string{
				{Space: "urn:one", Local: "a"}: "403",
				{Space: "urn:two", Local: "b"}: "403",
			}, 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := c.request(tc.method, tc.path, tc.body, "Depth", "0")
			if res.Code != 207 {
				t.Fatalf("status %d, want 207", res.Code)
			}
			var doc struct {
				Response struct {
					Href  string `xml:"DAV: href"`
					Stats []struct {
						Status string `xml:"DAV: status"`
						Prop   struct {
							Values []struct {
								XMLName xml.Name
								Value   string `xml:",chardata"`
							} `xml:",any"`
						} `xml:"DAV: prop"`
					} `xml:"DAV: propstat"`
				} `xml:"DAV: response"`
			}
			if err := xml.Unmarshal(res.Body.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			if tc.path == "folder" && doc.Response.Href != c.base+"folder/" {
				t.Errorf("folder href %q", doc.Response.Href)
			}
			values := map[xml.Name]string{}
			for _, stat := range doc.Response.Stats {
				fields := strings.Fields(stat.Status)
				if len(fields) < 2 {
					t.Fatalf("invalid propstat status %q", stat.Status)
				}
				for _, p := range stat.Prop.Values {
					values[p.XMLName] = strings.TrimSpace(fields[1] + " " + p.Value)
				}
			}
			if len(values) != tc.count {
				t.Errorf("got %d properties, want %d", len(values), tc.count)
			}
			for key, want := range tc.want {
				if got := values[key]; got != want {
					t.Errorf("%v = %q, want %q", key, got, want)
				}
			}
		})
	}
}

func TestWebDAVRequestBodiesAndNames(t *testing.T) {
	c := newDAVClient(t)
	req := httptest.NewRequest("MKCOL", c.base+"chunked", io.NopCloser(strings.NewReader("data")))
	req.TransferEncoding = []string{"chunked"}
	if res := c.send(req); res.Code != 415 {
		t.Errorf("chunked MKCOL = %d", res.Code)
	}
	for _, name := range []string{"file/", "a%01b", "a%EF%BF%BEb"} {
		if res := c.request("PUT", name, "x"); res.Code != 400 {
			t.Errorf("PUT %s = %d", name, res.Code)
		}
	}
	c.env.CreateFile(c.env.GetRootFolder(c.project), c.owner, "old\x01name", []byte("keep"))
	if got := c.request("GET", "old%01name", ""); got.Code != 200 || got.Body.String() != "keep" {
		t.Errorf("legacy file = %d %q", got.Code, got.Body)
	}
}

func TestWebDAVHeadMatchesGet(t *testing.T) {
	c := newDAVClient(t)
	c.env.AssertStatus(c.request("PUT", "note", "hello"), 201)
	for _, name := range []string{"note", ""} {
		get := c.request("GET", name, "")
		head := c.request("HEAD", name, "")
		if get.Header().Get("Digest") != "" || head.Header().Get("Digest") != "" {
			t.Error("obsolete Digest header")
		}
		for _, key := range []string{"Content-Type", "Content-Length", "Content-Disposition", "ETag", "Last-Modified", "Accept-Ranges", "Content-Security-Policy"} {
			if head.Header().Get(key) != get.Header().Get(key) {
				t.Errorf("HEAD %q %s = %q, GET = %q", name, key, head.Header().Get(key), get.Header().Get(key))
			}
		}
		if head.Body.Len() != 0 {
			t.Error("HEAD returned a body")
		}
	}
}
