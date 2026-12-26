package handler

import (
	"math"
	"net/http"
	"strconv"
)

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
