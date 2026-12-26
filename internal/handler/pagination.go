package handler

import (
	"cmp"
	"math"
	"net/http"
	"strconv"

	"github.com/mr-karan/filemonk/internal/listing"
)

const maxFolderPage = 1000

func pageParams(w http.ResponseWriter, r *http.Request, defaultLimit, maxLimit int) (limit, offset int, ok bool) {
	query := r.URL.Query()
	limit, _ = strconv.Atoi(query.Get("limit"))
	offset, _ = strconv.Atoi(query.Get("offset"))
	if limit <= 0 || limit > maxLimit {
		limit = defaultLimit
	}
	// The queries take a 32-bit offset, so a larger one would wrap to negative.
	if offset < 0 || offset > math.MaxInt32 {
		BadRequest(w, "offset is out of range")
		return 0, 0, false
	}
	return limit, offset, true
}

// listingPage returns nil if the request asks for the whole folder. It refuses a
// bad limit instead of using a default, because a client that steps by its own
// limit would skip the entries in between.
func listingPage(w http.ResponseWriter, r *http.Request) (page *listing.Page, ok bool) {
	query := r.URL.Query()
	if !query.Has("limit") && !query.Has("offset") {
		return nil, true
	}
	limit, err := strconv.Atoi(query.Get("limit"))
	if err != nil || limit < 1 || limit > maxFolderPage {
		BadRequest(w, "limit must be between 1 and 1000")
		return nil, false
	}
	offset, err := strconv.ParseInt(cmp.Or(query.Get("offset"), "0"), 10, 32)
	if err != nil || offset < 0 {
		BadRequest(w, "offset is out of range")
		return nil, false
	}
	return &listing.Page{Limit: limit, Offset: int(offset)}, true
}
