package handler

import (
	"net/http"
	"strings"

	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/service"
)

// Response is the body of every successful reply. Data is always the whole
// payload, and is an array for a list.
type Response struct {
	Status string `json:"status"`
	Data   any    `json:"data"`
	Page   *Page  `json:"page,omitempty"`
}

// Page says which part of a longer list Data holds.
type Page struct {
	Total  int `json:"total"`
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

func JSON(w http.ResponseWriter, status int, data any) {
	httpx.JSON(w, status, data)
}

func Success(w http.ResponseWriter, data any) {
	SuccessPage(w, data, nil)
}

// SuccessPage takes a nil page when data is complete.
func SuccessPage(w http.ResponseWriter, data any, page *Page) {
	JSON(w, http.StatusOK, Response{Status: httpx.StatusSuccess, Data: data, Page: page})
}

// List sends an empty array, never null, when there are no items.
func List[T any](w http.ResponseWriter, items []T, page *Page) {
	if items == nil {
		items = []T{}
	}
	SuccessPage(w, items, page)
}

func Created(w http.ResponseWriter, data any) {
	JSON(w, http.StatusCreated, Response{Status: httpx.StatusSuccess, Data: data})
}

func Accepted(w http.ResponseWriter, data any) {
	JSON(w, http.StatusAccepted, Response{Status: httpx.StatusSuccess, Data: data})
}

func NoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}

func Error(w http.ResponseWriter, status int, message string) {
	httpx.Error(w, status, message)
}

func BadRequest(w http.ResponseWriter, message string) {
	Error(w, http.StatusBadRequest, message)
}

func Unauthorized(w http.ResponseWriter, message string) {
	Error(w, http.StatusUnauthorized, message)
}

func Forbidden(w http.ResponseWriter, message string) {
	Error(w, http.StatusForbidden, message)
}

// NotFound names the missing thing in the message and in the error type, such
// as share_link_not_found.
func NotFound(w http.ResponseWriter, thing string) {
	httpx.Fail(w, http.StatusNotFound, strings.ReplaceAll(thing, " ", "_")+"_not_found", thing+" not found", nil)
}

func Conflict(w http.ResponseWriter, message string) {
	Error(w, http.StatusConflict, message)
}

func TooManyRequests(w http.ResponseWriter, message string) {
	Error(w, http.StatusTooManyRequests, message)
}

func InternalError(w http.ResponseWriter, message string) {
	Error(w, http.StatusInternalServerError, message)
}

func conflictingParameters(w http.ResponseWriter, message string) {
	httpx.Fail(w, http.StatusBadRequest, "conflicting_parameters", message, nil)
}

// FileTypeNotAllowed says which extensions the upload policy accepts.
func FileTypeNotAllowed(w http.ResponseWriter, filename string, policy service.UploadPolicy) {
	httpx.Fail(w, fileTypeFailure.status, fileTypeFailure.code, fileTypeFailure.message, struct {
		Filename                string   `json:"filename"`
		AllowedExtensions       []string `json:"allowed_extensions"`
		AllowExtensionlessFiles bool     `json:"allow_extensionless_files"`
	}{
		Filename:                filename,
		AllowedExtensions:       policy.AllowedExtensions,
		AllowExtensionlessFiles: policy.AllowExtensionlessFiles,
	})
}
