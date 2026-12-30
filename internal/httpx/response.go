package httpx

import (
	"bytes"
	"encoding/json"
	"net/http"
)

const (
	StatusSuccess = "success"
	StatusError   = "error"
)

// Failure is the body of every error the JSON API returns.
type Failure struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	// ErrorType is stable, so that clients never have to match Message.
	ErrorType string `json:"error_type"`
	Data      any    `json:"data,omitempty"`
}

// JSON sends an empty body if data cannot be encoded.
func JSON(w http.ResponseWriter, status int, data any) {
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(data)
	_ = WriteBody(w, status, "application/json", buf.Bytes())
}

func Error(w http.ResponseWriter, status int, message string) {
	Fail(w, status, "", message, nil)
}

// Fail uses the general type for the status when errorType is empty.
func Fail(w http.ResponseWriter, status int, errorType, message string, data any) {
	if errorType == "" {
		errorType = generalErrorType(status)
	}
	JSON(w, status, Failure{Status: StatusError, Message: message, ErrorType: errorType, Data: data})
}

func generalErrorType(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case http.StatusConflict:
		return "conflict"
	case http.StatusPreconditionFailed:
		return "precondition_failed"
	case http.StatusRequestEntityTooLarge:
		return "too_large"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusInsufficientStorage:
		return "quota_exceeded"
	}
	if status >= http.StatusInternalServerError {
		return "server_error"
	}
	return "invalid_request"
}
