package handler

import (
	"net/http"

	"github.com/mr-karan/filemonk/internal/service"
)

type StatusHandler struct{ status *service.StatusService }

func NewStatusHandler(status *service.StatusService) *StatusHandler {
	return &StatusHandler{status: status}
}

// Get answers 200 also when something is wrong: the problems are the answer.
func (h *StatusHandler) Get(w http.ResponseWriter, r *http.Request) {
	Success(w, h.status.Status(r.Context()))
}
