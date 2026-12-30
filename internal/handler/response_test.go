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
			data:     httpx.Failure{Status: httpx.StatusError, Message: "bad request", ErrorType: "invalid_request"},
			wantBody: `{"status":"error","message":"bad request","error_type":"invalid_request"}`,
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

	want := `{"status":"error","message":"This file type is not allowed.","error_type":"file_type_not_allowed",` +
		`"data":{"filename":"script.sh","allowed_extensions":[".pdf"],"allow_extensionless_files":false}}`
	if got := string(bytes.TrimSpace(w.Body.Bytes())); got != want {
		t.Errorf("body = %s\nwant   %s", got, want)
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

	want := httpx.Failure{Status: httpx.StatusError, Message: "something went wrong", ErrorType: "server_error"}
	if resp != want {
		t.Errorf("Error() body = %+v, want %+v", resp, want)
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

func TestList(t *testing.T) {
	for _, test := range []struct {
		name  string
		items []string
		page  *Page
		want  string
	}{
		{"complete", []string{"a"}, nil, `{"status":"success","data":["a"]}`},
		{"empty", nil, nil, `{"status":"success","data":[]}`},
		{"page", []string{"a"}, &Page{Total: 100, Limit: 1, Offset: 0}, `{"status":"success","data":["a"],"page":{"total":100,"limit":1,"offset":0}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			List(w, test.items, test.page)
			if got := string(bytes.TrimSpace(w.Body.Bytes())); got != test.want {
				t.Errorf("body = %s, want %s", got, test.want)
			}
		})
	}
}
