package web

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"strconv"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/search"
)

type searchFilterLink struct {
	Label string
	URL   string
}

func searchURL(path string, values url.Values, field, value string) string {
	copyValues := maps.Clone(values)
	copyValues.Del("offset")
	if value == "" {
		copyValues.Del(field)
	} else {
		copyValues.Set(field, value)
	}
	return path + "?" + copyValues.Encode()
}

var searchOptions = map[string][]selectOption{
	"type": {{"file", "Files only"}, {"folder", "Folders only"}},
	"mime": {
		{"image/*", "Images"}, {"video/*", "Videos"}, {"audio/*", "Audio"}, {"text/*", "Text"},
		{"application/pdf", "PDF"}, {"application/zip", "ZIP"},
	},
	"min_size": sizeOptions,
	"max_size": sizeOptions,
}

var sizeOptions = func() []selectOption {
	var options []selectOption
	for _, size := range []int64{100 << 10, 1 << 20, 10 << 20, 100 << 20, 1 << 30} {
		options = append(options, selectOption{Value: strconv.FormatInt(size, 10), Label: FormatBytes(size)})
	}
	return options
}()

func searchFilterLabel(key, value, uploader string) string {
	switch key {
	case "uploader":
		return "Uploaded by " + uploader
	case "folder_id":
		return "In one folder"
	case "modified_from":
		return "Modified from " + value
	case "modified_to":
		return "Modified until " + value
	case "min_size", "max_size":
		if size, err := strconv.ParseInt(value, 10, 64); err == nil {
			value = FormatBytes(size)
		}
		if key == "min_size" {
			return "Larger than " + value
		}
		return "Smaller than " + value
	}
	for _, option := range searchOptions[key] {
		if option.Value == value {
			return option.Label
		}
	}
	return value
}

func searchFilterLinks(path string, values url.Values, uploader string) []searchFilterLink {
	var links []searchFilterLink
	for _, key := range []string{"q", "type", "mime", "uploader", "folder_id", "modified_from", "modified_to", "min_size", "max_size"} {
		if value := values.Get(key); value != "" {
			links = append(links, searchFilterLink{Label: searchFilterLabel(key, value, uploader), URL: searchURL(path, values, key, "")})
		}
	}
	return links
}

// The name comes from the project's own uploaders. Looking up any ID from the
// URL would reveal the names of people outside the project.
func (s *Server) searchUploaderName(ctx context.Context, projectID uuid.UUID, id *uuid.UUID) (string, error) {
	if id == nil {
		return "", nil
	}
	uploaders, err := s.deps.Tree.SearchUploaders(ctx, projectID)
	if err != nil {
		return "", err
	}
	for _, uploader := range uploaders {
		if uploader.ID == *id {
			return uploader.Name, nil
		}
	}
	return "an unknown person", nil
}

func searchPageURL(path string, values url.Values, offset int) string {
	return searchURL(path, values, "offset", strconv.Itoa(offset))
}

func searchPageNav(r *http.Request, offset, limit, total int) pageNav {
	nav := pageNav{Page: offset/limit + 1, Pages: max(1, (min(total, search.MaxOffset+limit)+limit-1)/limit), TestPrefix: "search-"}
	if offset > 0 {
		nav.PrevURL = searchPageURL(r.URL.Path, r.URL.Query(), max(0, offset-limit))
	}
	if offset+limit < total && offset+limit <= search.MaxOffset {
		nav.NextURL = searchPageURL(r.URL.Path, r.URL.Query(), offset+limit)
	}
	if total > search.MaxOffset {
		nav.Note = "Narrow the filters to browse beyond the first 10,000 results."
	}
	return nav
}
