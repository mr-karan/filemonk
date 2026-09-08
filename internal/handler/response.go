package handler

import (
	"encoding/json"
	"net/http"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/service"
)

// Response represents a standard API response
type Response struct {
	Data    interface{} `json:"data,omitempty"`
	Error   string      `json:"error,omitempty"`
	Message string      `json:"message,omitempty"`
}

// PaginatedResponse represents a paginated API response
type PaginatedResponse struct {
	Data   interface{} `json:"data"`
	Total  int         `json:"total"`
	Limit  int         `json:"limit"`
	Offset int         `json:"offset"`
}

// JSON writes a JSON response. An Encode failure means the connection is
// broken mid-write; there is no second chance to report anything to it.
func JSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

// Success writes a success response
func Success(w http.ResponseWriter, data interface{}) {
	JSON(w, http.StatusOK, Response{Data: data})
}

// Created writes a created response
func Created(w http.ResponseWriter, data interface{}) {
	JSON(w, http.StatusCreated, Response{Data: data})
}

// NoContent writes a no content response
func NoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}

// Error writes an error response
func Error(w http.ResponseWriter, status int, message string) {
	JSON(w, status, Response{Error: message})
}

// BadRequest writes a bad request error
func BadRequest(w http.ResponseWriter, message string) {
	Error(w, http.StatusBadRequest, message)
}

// Unauthorized writes an unauthorized error
func Unauthorized(w http.ResponseWriter, message string) {
	Error(w, http.StatusUnauthorized, message)
}

// Forbidden writes a forbidden error
func Forbidden(w http.ResponseWriter, message string) {
	Error(w, http.StatusForbidden, message)
}

// NotFound writes a not found error
func NotFound(w http.ResponseWriter, message string) {
	Error(w, http.StatusNotFound, message)
}

// Conflict writes a conflict error
func Conflict(w http.ResponseWriter, message string) {
	Error(w, http.StatusConflict, message)
}

func UploadNameConflict(w http.ResponseWriter, policy model.UploadConflictPolicy) {
	code := "filename_conflict"
	if policy == model.UploadConflictSkip {
		code = "upload_skipped"
	}
	w.Header().Set("Upload-Conflict", code)
	JSON(w, http.StatusConflict, struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}{Code: code, Error: "A file or folder with that name already exists"})
}

// TooManyRequests writes a rate limit error
func TooManyRequests(w http.ResponseWriter, message string) {
	Error(w, http.StatusTooManyRequests, message)
}

// InternalError writes an internal server error
func InternalError(w http.ResponseWriter, message string) {
	Error(w, http.StatusInternalServerError, message)
}

// FileTypeNotAllowed writes the stable machine-readable response for a file
// rejected by the administrator's extension policy. It is deliberately a
// separate response shape: ordinary API errors retain their existing envelope.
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

// Paginated writes a paginated response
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
