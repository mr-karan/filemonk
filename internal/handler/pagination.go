package handler

import (
	"cmp"
	"fmt"
	"net/http"
	"strconv"

	"github.com/mr-karan/filemonk/internal/listing"
)

const maxFolderPage = 1000

// pageParams refuses a bad limit instead of using a default, because a client
// that steps by its own limit would skip the entries in between.
func pageParams(w http.ResponseWriter, r *http.Request, defaultLimit, maxLimit int) (limit, offset int, ok bool) {
	query := r.URL.Query()
	limit = defaultLimit
	if query.Has("limit") {
		var err error
		if limit, err = strconv.Atoi(query.Get("limit")); err != nil || limit < 1 || limit > maxLimit {
			BadRequest(w, fmt.Sprintf("limit must be between 1 and %d", maxLimit))
			return 0, 0, false
		}
	}
	// The queries take a 32-bit offset, so a larger one would wrap to negative.
	start, err := strconv.ParseInt(cmp.Or(query.Get("offset"), "0"), 10, 32)
	if err != nil || start < 0 {
		BadRequest(w, "offset is out of range")
		return 0, 0, false
	}
	return limit, int(start), true
}

// listingPage returns nil if the request asks for the whole folder.
func listingPage(w http.ResponseWriter, r *http.Request) (page *listing.Page, ok bool) {
	query := r.URL.Query()
	if !query.Has("limit") && !query.Has("offset") {
		return nil, true
	}
	if !query.Has("limit") {
		BadRequest(w, fmt.Sprintf("offset needs limit, between 1 and %d", maxFolderPage))
		return nil, false
	}
	limit, offset, ok := pageParams(w, r, maxFolderPage, maxFolderPage)
	if !ok {
		return nil, false
	}
	return &listing.Page{Limit: limit, Offset: offset}, true
}
