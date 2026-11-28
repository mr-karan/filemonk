package handler

import (
	"net/http"
	"strconv"
)

func pageParams(r *http.Request, defaultLimit, maxLimit int) (limit, offset int) {
	query := r.URL.Query()
	limit, _ = strconv.Atoi(query.Get("limit"))
	offset, _ = strconv.Atoi(query.Get("offset"))
	if limit <= 0 || limit > maxLimit {
		limit = defaultLimit
	}
	return limit, offset
}
