package handler

import (
	"errors"
	"io"
	"math"
	"mime/multipart"
	"net/http"

	"github.com/mr-karan/filemonk/internal/files"
)

func multipartFile(w http.ResponseWriter, r *http.Request, limit int64) (multipart.File, *multipart.FileHeader, bool) {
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
