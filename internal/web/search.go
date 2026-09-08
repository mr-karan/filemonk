package web

import (
	"net/url"
	"strconv"
)

type searchFilterLink struct {
	Label string
	URL   string
}

func searchURL(path string, values url.Values, field, value string) string {
	copyValues := make(url.Values, len(values))
	for key, values := range values {
		copyValues[key] = append([]string(nil), values...)
	}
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
