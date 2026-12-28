package handler

import (
	"errors"
	"net/http"
	"strings"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/model"
)

// The agent endpoint answers with the same errors, downloads and upload counts
// as the REST API.

// FileErrorReply returns the HTTP status and text for a file operation error,
// or a zero status for one whose cause must stay in the log.
func FileErrorReply(err error) (status int, message string) {
	reply := classifyFileError(err)
	if refused, ok := errors.AsType[*files.FileTypeError](err); ok && len(refused.Policy.AllowedExtensions) > 0 {
		reply.message += " Allowed: " + strings.Join(refused.Policy.AllowedExtensions, ", ")
	}
	return reply.status, reply.message
}

func WriteFileError(w http.ResponseWriter, err error, fallback string) {
	writeJSONFileError(w, err, fallback)
}

// ServeDownload records and sends an authorized download.
func ServeDownload(w http.ResponseWriter, r *http.Request, download *files.Download) {
	serveDownload(w, r, nil, download, apiDownload)
}

// ContentType picks a media type from a file name.
func ContentType(name string) string { return davContentType(name, "") }

func CountUpload(r *http.Request, protocol string, file *model.File, err error) {
	countUpload(r, protocol, file, err)
}
