package handler

import (
	"net/http"

	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/service"
)

type Response struct {
	Data    interface{} `json:"data,omitempty"`
	Error   string      `json:"error,omitempty"`
	Message string      `json:"message,omitempty"`
}

type PaginatedResponse struct {
	Data   interface{} `json:"data"`
	Total  int         `json:"total"`
	Limit  int         `json:"limit"`
	Offset int         `json:"offset"`
}

func JSON(w http.ResponseWriter, status int, data any) {
	httpx.JSON(w, status, data)
}

func Success(w http.ResponseWriter, data interface{}) {
	JSON(w, http.StatusOK, Response{Data: data})
}

func Created(w http.ResponseWriter, data interface{}) {
	JSON(w, http.StatusCreated, Response{Data: data})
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

func NotFound(w http.ResponseWriter, message string) {
	Error(w, http.StatusNotFound, message)
}

func Conflict(w http.ResponseWriter, message string) {
	Error(w, http.StatusConflict, message)
}

func UploadNameConflict(w http.ResponseWriter, policy model.UploadConflictPolicy) {
	code := "filename_conflict"
	if policy == model.UploadConflictSkip {
		code = "upload_skipped"
	}
	w.Header().Set("Upload-Conflict", code)
	JSON(w, http.StatusConflict, httpx.Failure{Code: code, Error: "A file or folder with that name already exists"})
}

func TooManyRequests(w http.ResponseWriter, message string) {
	Error(w, http.StatusTooManyRequests, message)
}

func InternalError(w http.ResponseWriter, message string) {
	Error(w, http.StatusInternalServerError, message)
}

// FileTypeNotAllowed provides a stable, machine-readable response for
// extension-policy rejections.
func FileTypeNotAllowed(w http.ResponseWriter, filename string, policy service.UploadPolicy) {
	JSON(w, http.StatusUnsupportedMediaType, struct {
		Error                   string   `json:"error"`
		Code                    string   `json:"code"`
		Filename                string   `json:"filename"`
		AllowedExtensions       []string `json:"allowed_extensions"`
		AllowExtensionlessFiles bool     `json:"allow_extensionless_files"`
	}{
		Error:                   "This file type is not allowed.",
		Code:                    "file_type_not_allowed",
		Filename:                filename,
		AllowedExtensions:       policy.AllowedExtensions,
		AllowExtensionlessFiles: policy.AllowExtensionlessFiles,
	})
}

func Paginated(w http.ResponseWriter, data interface{}, total, limit, offset int) {
	JSON(w, http.StatusOK, Response{
		Data: PaginatedResponse{
			Data:   data,
			Total:  total,
			Limit:  limit,
			Offset: offset,
		},
	})
}
