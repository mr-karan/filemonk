package handler

import (
	"io"
	"mime/multipart"
	"net/http"

	"github.com/mr-karan/filemonk/internal/files"
)

func multipartFile(w http.ResponseWriter, r *http.Request, limit int64) (multipart.File, *multipart.FileHeader, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, limit+files.MultipartSlack)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		BadRequest(w, "invalid upload")
		return nil, nil, false
	}
	part, header, err := r.FormFile("file")
	if err != nil {
		BadRequest(w, "file is required")
		return nil, nil, false
	}
	if header.Size > limit {
		_ = part.Close()
		Error(w, http.StatusRequestEntityTooLarge, "file too large")
		return nil, nil, false
	}
	return part, header, true
}

type countingReader struct {
	io.Reader
	read int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += int64(n)
	return n, err
}
