package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/service"
)

func TestJSON(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		data     interface{}
		wantBody string
	}{
		{
			name:     "success response",
			status:   http.StatusOK,
			data:     map[string]string{"key": "value"},
			wantBody: `{"key":"value"}`,
		},
		{
			name:     "created response",
			status:   http.StatusCreated,
			data:     map[string]int{"id": 123},
			wantBody: `{"id":123}`,
		},
		{
			name:     "error response",
			status:   http.StatusBadRequest,
			data:     httpx.Failure{Error: "bad request"},
			wantBody: `{"error":"bad request"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			JSON(w, tt.status, tt.data)

			if w.Code != tt.status {
				t.Errorf("JSON() status = %v, want %v", w.Code, tt.status)
			}

			contentType := w.Header().Get("Content-Type")
			if contentType != "application/json" {
				t.Errorf("JSON() Content-Type = %v, want application/json", contentType)
			}
			if got := string(bytes.TrimSpace(w.Body.Bytes())); got != tt.wantBody {
				t.Errorf("JSON() body = %q, want %q", got, tt.wantBody)
			}
		})
	}
}

func TestFileTypeNotAllowed(t *testing.T) {
	w := httptest.NewRecorder()
	FileTypeNotAllowed(w, "script.sh", service.UploadPolicy{
		AllowedExtensions:       []string{".pdf"},
		AllowExtensionlessFiles: false,
	})

	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", w.Code)
	}

	var response struct {
		Error                   string   `json:"error"`
		Code                    string   `json:"code"`
		Filename                string   `json:"filename"`
		AllowedExtensions       []string `json:"allowed_extensions"`
		AllowExtensionlessFiles bool     `json:"allow_extensionless_files"`
	}
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Error != "This file type is not allowed." || response.Code != "file_type_not_allowed" || response.Filename != "script.sh" {
		t.Errorf("response = %+v", response)
	}
	if len(response.AllowedExtensions) != 1 || response.AllowedExtensions[0] != ".pdf" || response.AllowExtensionlessFiles {
		t.Errorf("policy response = %+v", response)
	}
}

func TestSuccess(t *testing.T) {
	w := httptest.NewRecorder()
	data := map[string]string{"message": "hello"}
	Success(w, data)

	if w.Code != http.StatusOK {
		t.Errorf("Success() status = %v, want %v", w.Code, http.StatusOK)
	}

	var resp httpx.Failure
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp.Error != "" {
		t.Errorf("Success() should not have error, got %v", resp.Error)
	}
}

func TestCreated(t *testing.T) {
	w := httptest.NewRecorder()
	data := map[string]int{"id": 1}
	Created(w, data)

	if w.Code != http.StatusCreated {
		t.Errorf("Created() status = %v, want %v", w.Code, http.StatusCreated)
	}
}

func TestNoContent(t *testing.T) {
	w := httptest.NewRecorder()
	NoContent(w)

	if w.Code != http.StatusNoContent {
		t.Errorf("NoContent() status = %v, want %v", w.Code, http.StatusNoContent)
	}

	if w.Body.Len() != 0 {
		t.Errorf("NoContent() body should be empty, got %v bytes", w.Body.Len())
	}
}

func TestError(t *testing.T) {
	w := httptest.NewRecorder()
	Error(w, http.StatusInternalServerError, "something went wrong")

	if w.Code != http.StatusInternalServerError {
		t.Errorf("Error() status = %v, want %v", w.Code, http.StatusInternalServerError)
	}

	var resp httpx.Failure
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp.Error != "something went wrong" {
		t.Errorf("Error() error = %v, want %v", resp.Error, "something went wrong")
	}
}

func TestBadRequest(t *testing.T) {
	w := httptest.NewRecorder()
	BadRequest(w, "invalid input")

	if w.Code != http.StatusBadRequest {
		t.Errorf("BadRequest() status = %v, want %v", w.Code, http.StatusBadRequest)
	}
}

func TestUnauthorized(t *testing.T) {
	w := httptest.NewRecorder()
	Unauthorized(w, "not authenticated")

	if w.Code != http.StatusUnauthorized {
		t.Errorf("Unauthorized() status = %v, want %v", w.Code, http.StatusUnauthorized)
	}
}

func TestForbidden(t *testing.T) {
	w := httptest.NewRecorder()
	Forbidden(w, "access denied")

	if w.Code != http.StatusForbidden {
		t.Errorf("Forbidden() status = %v, want %v", w.Code, http.StatusForbidden)
	}
}

func TestNotFound(t *testing.T) {
	w := httptest.NewRecorder()
	NotFound(w, "resource not found")

	if w.Code != http.StatusNotFound {
		t.Errorf("NotFound() status = %v, want %v", w.Code, http.StatusNotFound)
	}
}

func TestConflict(t *testing.T) {
	w := httptest.NewRecorder()
	Conflict(w, "already exists")

	if w.Code != http.StatusConflict {
		t.Errorf("Conflict() status = %v, want %v", w.Code, http.StatusConflict)
	}
}

func TestInternalError(t *testing.T) {
	w := httptest.NewRecorder()
	InternalError(w, "database error")

	if w.Code != http.StatusInternalServerError {
		t.Errorf("InternalError() status = %v, want %v", w.Code, http.StatusInternalServerError)
	}
}

func TestPaginated(t *testing.T) {
	w := httptest.NewRecorder()
	data := []string{"item1", "item2"}
	Paginated(w, data, 100, 10, 0)

	if w.Code != http.StatusOK {
		t.Errorf("Paginated() status = %v, want %v", w.Code, http.StatusOK)
	}

	var resp Response
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	paginatedData, ok := resp.Data.(map[string]interface{})
	if !ok {
		t.Fatalf("Paginated() response data is not a map")
	}

	if int(paginatedData["total"].(float64)) != 100 {
		t.Errorf("Paginated() total = %v, want 100", paginatedData["total"])
	}
	if int(paginatedData["limit"].(float64)) != 10 {
		t.Errorf("Paginated() limit = %v, want 10", paginatedData["limit"])
	}
	if int(paginatedData["offset"].(float64)) != 0 {
		t.Errorf("Paginated() offset = %v, want 0", paginatedData["offset"])
	}
}
