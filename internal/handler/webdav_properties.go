package handler

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/mr-karan/filemonk/internal/model"
)

const propertyBodyLimit = 64 << 10

type propertyRequest struct {
	mode  string
	names []xml.Name
}

func readProperties(w http.ResponseWriter, r *http.Request) (propertyRequest, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, propertyBodyLimit))
	if _, large := errors.AsType[*http.MaxBytesError](err); large {
		http.Error(w, "property request too large", http.StatusRequestEntityTooLarge)
		return propertyRequest{}, false
	}
	req, ok := parseProperties(body, r.Method == "PROPPATCH")
	if err != nil || !ok {
		http.Error(w, "invalid property request", http.StatusBadRequest)
		return propertyRequest{}, false
	}
	return req, true
}

func davName(local string) xml.Name { return xml.Name{Space: "DAV:", Local: local} }

func parseProperties(body []byte, patch bool) (propertyRequest, bool) {
	var req propertyRequest
	if !patch && len(body) == 0 {
		return propertyRequest{mode: "allprop"}, true
	}
	root := davName("propfind")
	if patch {
		root = davName("propertyupdate")
		req.mode = "patch"
	}
	dec := xml.NewDecoder(bytes.NewReader(body))
	var stack []xml.Name
	seenRoot := false
	include := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return req, false
		}
		switch elem := tok.(type) {
		case xml.StartElement:
			// encoding/xml accepts empty bindings for namespace prefixes.
			for _, attr := range elem.Attr {
				if attr.Name.Space == "xmlns" && attr.Value == "" {
					return req, false
				}
			}
			switch len(stack) {
			case 0:
				if seenRoot || elem.Name != root {
					return req, false
				}
				seenRoot = true
			case 1:
				if !patch && elem.Name.Space == "DAV:" {
					switch elem.Name.Local {
					case "prop", "allprop", "propname":
						if req.mode != "" {
							return req, false
						}
						req.mode = elem.Name.Local
					case "include":
						include = true
					}
				}
			case 2:
				if !patch && (stack[1] == davName("prop") || stack[1] == davName("include")) {
					req.names = append(req.names, elem.Name)
				}
			case 3:
				if patch && (stack[1] == davName("set") || stack[1] == davName("remove")) && stack[2] == davName("prop") {
					req.names = append(req.names, elem.Name)
				}
			}
			stack = append(stack, elem.Name)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) == 0 && len(bytes.TrimSpace(elem)) != 0 {
				return req, false
			}
		}
	}
	return req, seenRoot && req.mode != "" && (!include || req.mode == "allprop") && (!patch || len(req.names) > 0)
}

type davProperty struct {
	XMLName    xml.Name
	Value      string    `xml:",chardata"`
	Collection *struct{} `xml:"D:collection,omitempty"`
}

type davPropStat struct {
	Props  []davProperty `xml:"D:prop>property"`
	Status string        `xml:"D:status"`
}

type davResponse struct {
	Href      string        `xml:"D:href"`
	PropStats []davPropStat `xml:"D:propstat"`
}

type davMultistatus struct {
	XMLName   xml.Name      `xml:"D:multistatus"`
	XMLNS     string        `xml:"xmlns:D,attr"`
	Responses []davResponse `xml:"D:response"`
}

func (q propertyRequest) response(href string, live []davProperty) davResponse {
	res := davResponse{Href: href}
	var found, missing []davProperty
	switch q.mode {
	case "allprop":
		found = live
	case "propname":
		for _, p := range live {
			found = append(found, davProperty{XMLName: p.XMLName})
		}
	}
	for _, name := range q.names {
		index := slices.IndexFunc(live, func(p davProperty) bool { return p.XMLName == name })
		switch {
		case q.mode == "patch" || index < 0:
			missing = append(missing, davProperty{XMLName: name})
		case q.mode == "prop":
			found = append(found, live[index])
		}
	}
	if len(found) > 0 || len(missing) == 0 {
		res.PropStats = append(res.PropStats, davPropStat{found, "HTTP/1.1 200 OK"})
	}
	if len(missing) > 0 {
		status := "HTTP/1.1 404 Not Found"
		if q.mode == "patch" {
			status = "HTTP/1.1 403 Forbidden"
		}
		res.PropStats = append(res.PropStats, davPropStat{missing, status})
	}
	return res
}

func (q propertyRequest) folderResponse(href string, folder *model.Folder) davResponse {
	name := folder.Name
	if name == "" {
		name = "/"
	}
	return q.response(strings.TrimRight(href, "/")+"/", []davProperty{
		{XMLName: davName("displayname"), Value: name},
		{XMLName: davName("resourcetype"), Collection: &struct{}{}},
		{XMLName: davName("getetag"), Value: folderETag(folder)},
		{XMLName: davName("getlastmodified"), Value: folder.UpdatedAt.UTC().Format(httpDateFormat)},
		{XMLName: davName("creationdate"), Value: folder.CreatedAt.UTC().Format(iso8601Format)},
		{XMLName: davName("getcontenttype"), Value: "httpd/unix-directory"},
	})
}

func (q propertyRequest) fileResponse(href string, file *model.File) davResponse {
	live := []davProperty{
		{XMLName: davName("displayname"), Value: file.Name},
		{XMLName: davName("resourcetype")},
		{XMLName: davName("getcontentlength"), Value: strconv.FormatInt(file.SizeBytes, 10)},
		{XMLName: davName("getcontenttype"), Value: davContentType(file.Name, file.MimeType)},
		{XMLName: davName("getetag"), Value: fileETag(file)},
		{XMLName: davName("getlastmodified"), Value: file.UpdatedAt.UTC().Format(httpDateFormat)},
		{XMLName: davName("creationdate"), Value: file.CreatedAt.UTC().Format(iso8601Format)},
		{XMLName: xml.Name{Space: "urn:filemonk", Local: "resource-id"}, Value: file.ID.String()},
	}
	if file.ChecksumSHA256 != "" {
		live = append(live, davProperty{XMLName: xml.Name{Space: "urn:filemonk", Local: "sha256"}, Value: file.ChecksumSHA256})
	}
	return q.response(href, live)
}
