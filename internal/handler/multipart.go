package handler

import (
	"errors"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"slices"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/httpx"
)

// multipartFile reads the form's one file. It refuses a field that is not in
// fields, because a misspelled one would otherwise change nothing silently.
func multipartFile(w http.ResponseWriter, r *http.Request, limit int64, fields ...string) (multipart.File, *multipart.FileHeader, bool) {
	bodyLimit := int64(math.MaxInt64)
	if limit > 0 && limit < bodyLimit-files.MultipartSlack {
		bodyLimit = limit + files.MultipartSlack
	}
	r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			Error(w, http.StatusRequestEntityTooLarge, "upload too large")
		} else {
			BadRequest(w, "invalid upload")
		}
		return nil, nil, false
	}
	for name, values := range r.MultipartForm.Value {
		switch {
		case name == "file":
			BadRequest(w, "the file field must hold a file; with curl, write file=@report.pdf")
			return nil, nil, false
		case !slices.Contains(fields, name):
			unknownField(w, name, append(fields, "file"))
			return nil, nil, false
		case len(values) > 1:
			BadRequest(w, "send this field only once: "+name)
			return nil, nil, false
		}
	}
	for name, parts := range r.MultipartForm.File {
		if slices.Contains(fields, name) {
			BadRequest(w, "send "+name+" as text, not as a file; with curl, write "+name+"=value")
			return nil, nil, false
		}
		if name != "file" {
			unknownField(w, name, append(fields, "file"))
			return nil, nil, false
		}
		if len(parts) > 1 {
			BadRequest(w, "send one file per request")
			return nil, nil, false
		}
	}
	part, header, err := r.FormFile("file")
	if err != nil {
		BadRequest(w, "file is required")
		return nil, nil, false
	}
	if limit > 0 && header.Size > limit {
		_ = part.Close()
		Error(w, http.StatusRequestEntityTooLarge, "file too large")
		return nil, nil, false
	}
	return part, header, true
}

func unknownField(w http.ResponseWriter, name string, allowed []string) {
	slices.Sort(allowed)
	httpx.Fail(w, http.StatusBadRequest, "unknown_field", "unknown field: "+name, map[string]any{
		"field": name, "allowed_fields": allowed,
	})
}

type countingReader struct {
	io.Reader
	read int64
	// err is set when the client stopped sending or broke off.
	err error
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += int64(n)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}
