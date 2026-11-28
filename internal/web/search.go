package web

import (
	"maps"
	"net/http"
	"net/url"
	"strconv"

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

func searchFilterLinks(path string, values url.Values) []searchFilterLink {
	var links []searchFilterLink
	for _, field := range []struct{ key, label string }{
		{"q", "Name"}, {"type", "Entry type"}, {"mime", "File type"}, {"uploader", "Uploader"}, {"folder_id", "Folder"},
		{"modified_from", "Modified from"}, {"modified_to", "Modified to"}, {"min_size", "Minimum size"}, {"max_size", "Maximum size"},
	} {
		if value := values.Get(field.key); value != "" {
			links = append(links, searchFilterLink{Label: field.label + ": " + value, URL: searchURL(path, values, field.key, "")})
		}
	}
	return links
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
