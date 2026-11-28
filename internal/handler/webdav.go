// Package handler contains the WebDAV handler for FileMonk.
//
// Supported methods (DAV class 1):
//
//	OPTIONS, HEAD, GET, PROPFIND, PUT, DELETE, MKCOL, MOVE, COPY
//
// LOCK/UNLOCK return 501 Not Implemented.
// PROPFIND with Depth: infinity returns 403 Forbidden.
package handler

import (
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/storage"
)

func init() {
	for _, method := range []string{"PROPFIND", "MKCOL", "MOVE", "COPY", "LOCK", "UNLOCK"} {
		chi.RegisterMethod(method)
	}
}

// ─── XML types ───────────────────────────────────────────────────────────────

// davResourceType encodes the <D:resourcetype> element.
// For collections it contains a <D:collection/> child; for files it is empty.
type davResourceType struct {
	Collection *struct{} `xml:"collection,omitempty"`
}

// davPropStat groups properties with a status line.
type davPropStat struct {
	XMLName xml.Name    `xml:"D:propstat"`
	Props   interface{} `xml:"D:prop"`
	Status  string      `xml:"D:status"`
}

// davResponse is one <D:response> element inside a multistatus body.
type davResponse struct {
	XMLName   xml.Name      `xml:"D:response"`
	Href      string        `xml:"D:href"`
	PropStats []davPropStat `xml:"D:propstat"`
}

// davMultistatus is the top-level 207 response body.
type davMultistatus struct {
	XMLName   xml.Name      `xml:"D:multistatus"`
	XMLNS     string        `xml:"xmlns:D,attr"`
	Responses []davResponse `xml:"D:response"`
}

// liveFolderProps holds the live properties for a folder resource.
type liveFolderProps struct {
	XMLName      xml.Name        `xml:"D:prop"`
	DisplayName  string          `xml:"D:displayname"`
	ResourceType davResourceType `xml:"D:resourcetype"`
	ETag         string          `xml:"D:getetag"`
	LastModified string          `xml:"D:getlastmodified"`
	CreationDate string          `xml:"D:creationdate"`
	ContentType  string          `xml:"D:getcontenttype"`
}

// liveFileProps holds the live properties for a file resource.
type liveFileProps struct {
	XMLName       xml.Name        `xml:"D:prop"`
	DisplayName   string          `xml:"D:displayname"`
	ResourceType  davResourceType `xml:"D:resourcetype"`
	ContentLength string          `xml:"D:getcontentlength"`
	ContentType   string          `xml:"D:getcontenttype"`
	ETag          string          `xml:"D:getetag"`
	LastModified  string          `xml:"D:getlastmodified"`
	CreationDate  string          `xml:"D:creationdate"`
}

// fmFileProps holds FileMonk-specific extra properties for a file.
type fmFileProps struct {
	XMLName        xml.Name `xml:"D:prop"`
	ResourceID     string   `xml:"FM:resource-id"`
	ChecksumSHA256 string   `xml:"FM:sha256,omitempty"`
}

// ─── ETag helpers ────────────────────────────────────────────────────────────

func fileETag(f *model.File) string {
	return fmt.Sprintf(`"%s:%d:%d"`, f.ID, f.UpdatedAt.Unix(), f.SizeBytes)
}

func folderETag(folder *model.Folder) string {
	return fmt.Sprintf(`W/"%s:%d"`, folder.ID, folder.UpdatedAt.Unix())
}

// ─── Property builders ───────────────────────────────────────────────────────

const (
	httpDateFormat = "Mon, 02 Jan 2006 15:04:05 GMT"
	iso8601Format  = "2006-01-02T15:04:05Z"
)

func folderResponse(href string, folder *model.Folder) davResponse {
	name := folder.Name
	if name == "" {
		name = "/"
	}
	props := liveFolderProps{
		DisplayName:  name,
		ResourceType: davResourceType{Collection: &struct{}{}},
		ETag:         folderETag(folder),
		LastModified: folder.UpdatedAt.UTC().Format(httpDateFormat),
		CreationDate: folder.CreatedAt.UTC().Format(iso8601Format),
		ContentType:  "httpd/unix-directory",
	}
	return davResponse{
		Href: href,
		PropStats: []davPropStat{
			{Props: props, Status: "HTTP/1.1 200 OK"},
		},
	}
}

func davContentType(name, mediaType string) string {
	if mediaType == "" {
		mediaType = mime.TypeByExtension(path.Ext(name))
	}
	if mediaType == "" {
		return "application/octet-stream"
	}
	return mediaType
}

func fileResponse(href string, file *model.File) davResponse {
	ct := davContentType(file.Name, file.MimeType)

	liveProps := liveFileProps{
		DisplayName:   file.Name,
		ResourceType:  davResourceType{},
		ContentLength: strconv.FormatInt(file.SizeBytes, 10),
		ContentType:   ct,
		ETag:          fileETag(file),
		LastModified:  file.UpdatedAt.UTC().Format(httpDateFormat),
		CreationDate:  file.CreatedAt.UTC().Format(iso8601Format),
	}

	fmProps := fmFileProps{
		ResourceID:     file.ID.String(),
		ChecksumSHA256: file.ChecksumSHA256,
	}

	return davResponse{
		Href: href,
		PropStats: []davPropStat{
			{Props: liveProps, Status: "HTTP/1.1 200 OK"},
			{Props: fmProps, Status: "HTTP/1.1 200 OK"},
		},
	}
}

// ─── WebDAVHandler ───────────────────────────────────────────────────────────

// WebDAVHandler handles all WebDAV requests for a project.
type WebDAVHandler struct {
	operations   *files.Operations
	tree         *repository.TreeStore
	pathResolver *service.PathResolver
	authorizer   *authorization.Evaluator
}

// NewWebDAVHandler creates a new WebDAVHandler.
func NewWebDAVHandler(
	operations *files.Operations,
	tree *repository.TreeStore,
	authorizer *authorization.Evaluator,
) *WebDAVHandler {
	return &WebDAVHandler{
		operations:   operations,
		tree:         tree,
		pathResolver: service.NewPathResolver(tree),
		authorizer:   authorizer,
	}
}

// ServeHTTP dispatches WebDAV methods.
func (h *WebDAVHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	writer := &davResponseWriter{ResponseWriter: w, status: http.StatusOK}
	w = writer

	// Set DAV compliance header on every response.
	w.Header().Set("DAV", "1")
	w.Header().Set("MS-Author-Via", "DAV")

	switch r.Method {
	case "OPTIONS":
		h.handleOptions(w, r)
	case http.MethodHead:
		h.handleHead(w, r)
	case http.MethodGet:
		h.handleGet(w, r)
	case "PROPFIND":
		h.handlePropfind(w, r)
	case http.MethodPut:
		h.handlePut(w, r)
	case http.MethodDelete:
		h.handleDelete(w, r)
	case "MKCOL":
		h.handleMkcol(w, r)
	case "MOVE", "COPY":
		h.handleTransfer(w, r)
	case "LOCK", "UNLOCK":
		http.Error(w, "LOCK/UNLOCK not implemented", http.StatusNotImplemented)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}

	elapsed := time.Since(start)
	method := webDAVMetricMethod(r.Method)
	metrics.WebDAVRequestsTotal.WithLabelValues(method, strconv.Itoa(writer.status)).Inc()
	metrics.WebDAVRequestDuration.WithLabelValues(method).Update(elapsed.Seconds())
	if r.Method == http.MethodGet && writer.status >= 200 && writer.status < 300 {
		metrics.WebDAVBytesOut.AddInt64(writer.written)
	}
	if writer.status >= 500 && writer.err != nil {
		slog.ErrorContext(r.Context(), "WebDAV request failed", "method", method, "status", writer.status, "error", writer.err)
	}
}

func webDAVMetricMethod(method string) string {
	switch method {
	case http.MethodOptions, http.MethodHead, http.MethodGet, "PROPFIND", http.MethodPut,
		http.MethodDelete, "MKCOL", "MOVE", "COPY", "LOCK", "UNLOCK":
		return method
	default:
		return "OTHER"
	}
}

// ─── OPTIONS ─────────────────────────────────────────────────────────────────

func (h *WebDAVHandler) handleOptions(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Allow", "OPTIONS, HEAD, GET, PROPFIND, PUT, DELETE, MKCOL, MOVE, COPY")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusOK)
}

// ─── HEAD / GET ───────────────────────────────────────────────────────────────

func (h *WebDAVHandler) handleHead(w http.ResponseWriter, r *http.Request) {
	project, user := h.projectAndUser(w, r)
	if project == nil {
		return
	}

	result, err := h.pathResolver.Resolve(r.Context(), project, h.resourcePath(r), user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve path", err)
		return
	}
	if !h.authorizeResult(w, r, user, project, result, authorization.ActionFileRead, authorization.ActionFolderRead) {
		return
	}

	switch result.Kind {
	case service.ResourceRoot, service.ResourceFolder:
		w.Header().Set("Content-Type", "httpd/unix-directory")
		w.Header().Set("ETag", folderETag(result.Folder))
		w.Header().Set("Last-Modified", result.Folder.UpdatedAt.UTC().Format(httpDateFormat))
		w.WriteHeader(http.StatusOK)

	case service.ResourceFile:
		h.setFileHeaders(w, result.File)
		w.WriteHeader(http.StatusOK)

	case service.ResourceNotFound:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (h *WebDAVHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	project, user := h.projectAndUser(w, r)
	if project == nil {
		return
	}

	result, err := h.pathResolver.Resolve(r.Context(), project, h.resourcePath(r), user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve path", err)
		return
	}
	if result.Kind != service.ResourceFile && !h.authorizeResult(w, r, user, project, result, authorization.ActionFileDownload, authorization.ActionFolderRead) {
		return
	}

	switch result.Kind {
	case service.ResourceRoot, service.ResourceFolder:
		// Respond with a minimal directory listing for folder GETs.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("ETag", folderETag(result.Folder))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, folderPage(result.Folder.Path))

	case service.ResourceFile:
		file := result.File
		download, err := h.operations.Download(r.Context(), davActor(r), project, file.ID, file.Content(), uuid.Nil)
		if err != nil {
			h.writeDAVFileError(w, r, err, true)
			return
		}
		_ = download.Record(r.Context(), "")
		reader, err := download.Open(r.Context(), true)
		if err != nil {
			h.internalError(w, "failed to retrieve file", err)
			return
		}
		defer func() { _ = reader.Close() }()

		h.setFileHeaders(w, file)
		if seeker, ok := reader.(io.ReadSeeker); ok {
			http.ServeContent(w, r, file.Name, file.UpdatedAt, seeker)
			return
		}
		if _, err := io.Copy(w, reader); err != nil {
			slog.WarnContext(r.Context(), "WebDAV download interrupted", "file", file.ID, "error", err)
		}

	case service.ResourceNotFound:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func folderPage(folderPath string) string {
	return "<html><body><pre>Directory: " + html.EscapeString(folderPath) + "</pre></body></html>"
}

func (h *WebDAVHandler) setFileHeaders(w http.ResponseWriter, file *model.File) {
	ct := davContentType(file.Name, file.MimeType)
	w.Header().Set("Content-Type", ct)
	// WebDAV serves user-controlled bytes from the application origin. Make a
	// browser download them rather than executing an uploaded HTML/SVG file.
	w.Header().Set("Content-Disposition", storage.AttachmentDisposition(file.Name))
	w.Header().Set("Content-Length", strconv.FormatInt(file.SizeBytes, 10))
	w.Header().Set("ETag", fileETag(file))
	w.Header().Set("Last-Modified", file.UpdatedAt.UTC().Format(httpDateFormat))
	if file.ChecksumSHA256 != "" {
		w.Header().Set("Digest", "sha-256="+file.ChecksumSHA256)
	}
}

// ─── PROPFIND ────────────────────────────────────────────────────────────────

func (h *WebDAVHandler) handlePropfind(w http.ResponseWriter, r *http.Request) {
	project, user := h.projectAndUser(w, r)
	if project == nil {
		return
	}

	depth := strings.ToLower(strings.TrimSpace(r.Header.Get("Depth")))
	if depth == "" {
		depth = "infinity"
	}

	if depth == "infinity" {
		http.Error(w, "PROPFIND Depth: infinity is not supported", http.StatusForbidden)
		return
	}

	result, err := h.pathResolver.Resolve(r.Context(), project, h.resourcePath(r), user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve path", err)
		return
	}

	if result.Kind == service.ResourceNotFound {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !h.authorizeResult(w, r, user, project, result, authorization.ActionFileRead, authorization.ActionFolderRead) {
		return
	}

	baseHref := r.URL.EscapedPath()
	var responses []davResponse

	switch result.Kind {
	case service.ResourceRoot, service.ResourceFolder:
		folder := result.Folder
		responses = append(responses, folderResponse(baseHref, folder))

		if depth == "1" {
			// Child folders
			children, err := h.tree.ListByParent(r.Context(), project.ID, &folder.ID)
			if err != nil {
				h.internalError(w, "failed to list sub-folders", err)
				return
			}
			for _, child := range children {
				childHref := strings.TrimSuffix(baseHref, "/") + "/" + url.PathEscape(child.Name) + "/"
				responses = append(responses, folderResponse(childHref, child))
			}

			// Child files
			files, err := h.tree.ListByFolder(r.Context(), folder.ID)
			if err != nil {
				h.internalError(w, "failed to list files", err)
				return
			}
			for _, file := range files {
				fileHref := strings.TrimSuffix(baseHref, "/") + "/" + url.PathEscape(file.Name)
				responses = append(responses, fileResponse(fileHref, file))
			}

			metrics.WebDAVPropfindChildren.Add(len(children) + len(files))
		}

	case service.ResourceFile:
		responses = append(responses, fileResponse(baseHref, result.File))
	}

	ms := davMultistatus{
		XMLNS:     "DAV:",
		Responses: responses,
	}

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)

	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(ms); err != nil {
		slog.WarnContext(r.Context(), "WebDAV multistatus response interrupted", "error", err)
	}
}

// ─── PUT ─────────────────────────────────────────────────────────────────────

func (h *WebDAVHandler) handlePut(w http.ResponseWriter, r *http.Request) {
	project, user := h.projectAndUser(w, r)
	if project == nil {
		return
	}

	resourcePath := h.resourcePath(r)
	parentFolder, filename, err := h.pathResolver.ResolveParent(r.Context(), project, resourcePath, user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve parent", err)
		return
	}
	if parentFolder == nil {
		http.Error(w, "parent collection does not exist", http.StatusConflict)
		return
	}

	actor := davActor(r)
	if _, err := h.operations.AuthorizeUpload(r.Context(), actor, project.ID, parentFolder.ID); err != nil {
		h.writeDAVFileError(w, r, err, true)
		return
	}
	if err := h.operations.ValidateUploadName(filename); err != nil {
		h.writeDAVFileError(w, r, err, true)
		return
	}
	existing, err := h.tree.GetByNameInFolder(r.Context(), parentFolder.ID, filename)
	if err != nil {
		h.internalError(w, "failed to look up file", err)
		return
	}
	if r.ContentLength < 0 {
		http.Error(w, "Content-Length required", http.StatusLengthRequired)
		return
	}
	ct := davContentType(filename, r.Header.Get("Content-Type"))
	body := &countingReader{Reader: r.Body}
	defer func() { metrics.WebDAVBytesIn.AddInt64(body.read) }()
	input := files.Upload{FolderID: parentFolder.ID, Name: filename, Size: r.ContentLength, MimeType: ct, Body: body}
	status := http.StatusCreated
	var file *model.File
	if existing != nil {
		if match := r.Header.Get("If-Match"); match != "" && match != "*" && match != fileETag(existing) {
			http.Error(w, "file version changed", http.StatusPreconditionFailed)
			return
		}
		file, err = h.operations.ReplaceUpload(r.Context(), actor, project, existing, input)
		status = http.StatusNoContent
	} else {
		file, err = h.operations.Upload(r.Context(), actor, project, input, nil)
	}
	if err != nil {
		h.writeDAVFileError(w, r, err, true)
		return
	}
	w.Header().Set("ETag", fileETag(file))
	w.WriteHeader(status)
}

// ─── DELETE ───────────────────────────────────────────────────────────────────

func (h *WebDAVHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	project, user := h.projectAndUser(w, r)
	if project == nil {
		return
	}

	result, err := h.pathResolver.Resolve(r.Context(), project, h.resourcePath(r), user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve path", err)
		return
	}

	actor := davActor(r)
	switch result.Kind {
	case service.ResourceNotFound:
		http.Error(w, "not found", http.StatusNotFound)
		return
	case service.ResourceRoot:
		http.Error(w, "cannot delete the project root", http.StatusForbidden)
		return
	case service.ResourceFolder:
		err = h.operations.TrashFolder(r.Context(), actor, result.Folder)
	case service.ResourceFile:
		err = h.operations.TrashFile(r.Context(), actor, project.ID, result.File)
	}
	if err != nil {
		h.writeDAVFileError(w, r, err, true)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ─── MKCOL ───────────────────────────────────────────────────────────────────

func (h *WebDAVHandler) handleMkcol(w http.ResponseWriter, r *http.Request) {
	project, user := h.projectAndUser(w, r)
	if project == nil {
		return
	}

	// MKCOL MUST NOT have a request body per RFC 4918 §9.3.
	if r.ContentLength > 0 {
		http.Error(w, "MKCOL request body not supported", http.StatusUnsupportedMediaType)
		return
	}

	resourcePath := h.resourcePath(r)
	parentFolder, name, err := h.pathResolver.ResolveParent(r.Context(), project, resourcePath, user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve parent", err)
		return
	}
	if parentFolder == nil {
		http.Error(w, "parent collection does not exist", http.StatusConflict)
		return
	}

	_, err = h.operations.CreateFolder(r.Context(), davActor(r), project.ID, &parentFolder.ID, name, nil)
	if err != nil {
		h.writeDAVFileError(w, r, err, true)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// ─── MOVE ────────────────────────────────────────────────────────────────────

func (h *WebDAVHandler) handleTransfer(w http.ResponseWriter, r *http.Request) {
	project, user := h.projectAndUser(w, r)
	if project == nil {
		return
	}
	destPath, err := h.destinationPath(r, project)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if destPath == "" {
		http.Error(w, "Destination header required", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	srcPath := h.resourcePath(r)
	src, err := h.pathResolver.Resolve(ctx, project, srcPath, user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve source", err)
		return
	}
	if src.Kind == service.ResourceNotFound {
		http.Error(w, "source not found", http.StatusNotFound)
		return
	}
	if r.Method == "COPY" && src.Kind != service.ResourceFile {
		http.Error(w, "COPY of collections not supported", http.StatusBadRequest)
		return
	}
	if src.Kind == service.ResourceRoot {
		http.Error(w, "cannot move the project root", http.StatusForbidden)
		return
	}
	parent, name, err := h.pathResolver.ResolveParent(ctx, project, destPath, user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve destination parent", err)
		return
	}
	if parent == nil {
		http.Error(w, "destination parent does not exist", http.StatusConflict)
		return
	}
	existing, err := h.pathResolver.Resolve(ctx, project, destPath, user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve destination", err)
		return
	}
	destination := files.Destination{Parent: parent, Name: name, Existing: existing, Overwrite: strings.ToUpper(r.Header.Get("Overwrite")) != "F"}
	actor := davActor(r)
	var result files.TransferResult
	if r.Method == "COPY" {
		result, err = h.operations.Copy(ctx, actor, project, src.File, destination, srcPath)
	} else {
		result, err = h.operations.Move(ctx, actor, project, src, destination)
	}
	if err != nil {
		h.writeDAVFileError(w, r, err, destination.Overwrite)
		return
	}
	if result.Revision != nil {
		w.Header().Set("ETag", fileETag(result.Revision))
	}
	status := http.StatusNoContent
	if result.Created {
		status = http.StatusCreated
	}
	w.WriteHeader(status)
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

// projectAndUser extracts the project and user from the request context.
// Both must be non-nil; if either is missing it writes an appropriate error and
// returns (nil, nil).
func (h *WebDAVHandler) projectAndUser(w http.ResponseWriter, r *http.Request) (*model.Project, *model.User) {
	project := middleware.GetProjectFromContext(r.Context())
	if project == nil {
		http.Error(w, "project not found", http.StatusNotFound)
		return nil, nil
	}
	user := middleware.GetUserFromContext(r.Context())
	if user == nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="FileMonk WebDAV", charset="UTF-8"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, nil
	}
	return project, user
}

func writeDAVAuthorizationError(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case authorization.IsDenied(err):
		http.Error(w, "insufficient permissions", http.StatusForbidden)
	default:
		http.Error(w, "authorization unavailable", http.StatusInternalServerError)
	}
	return true
}

// authorizeResult maps a path resolver result to its concrete authorization
// resource. Callers must still handle ResourceNotFound with the DAV-specific
// status they want to return.
func (h *WebDAVHandler) authorizeResult(
	w http.ResponseWriter,
	r *http.Request,
	user *model.User,
	project *model.Project,
	result *service.ResolveResult,
	fileAction, folderAction authorization.Action,
) bool {
	switch result.Kind {
	case service.ResourceRoot, service.ResourceFolder:
		return !writeDAVAuthorizationError(w, h.authorizer.Require(r.Context(), authorization.PrincipalFromUser(user), folderAction, authorization.FolderResource(project.ID, result.Folder.ID)))
	case service.ResourceFile:
		return !writeDAVAuthorizationError(w, h.authorizer.Require(r.Context(), authorization.PrincipalFromUser(user), fileAction, authorization.FileResource(project.ID, result.File.ID)))
	default:
		return true
	}
}

// resourcePath extracts the path segment after the project slug from the
// request URL (the part after /dav/{slug}).
func (h *WebDAVHandler) resourcePath(r *http.Request) string {
	p := r.URL.Path

	// Strip leading /dav/{slug}/ prefix if present.
	// chi stores the full path in r.URL.Path; the route pattern is /dav/{slug}/*
	// so the wildcard part starts after the slug.
	idx := strings.Index(p, "/dav/")
	if idx == -1 {
		return p
	}
	after := p[idx+len("/dav/"):]
	// after is now "{slug}/rest/of/path"
	slashIdx := strings.Index(after, "/")
	if slashIdx == -1 {
		return "/"
	}
	rest := after[slashIdx:]
	if rest == "" {
		return "/"
	}
	return rest
}

// destinationPath parses the Destination header and returns the path component
// that is relative to the project's WebDAV root (i.e. strips the /dav/{slug}
// prefix).  Returns an error if the destination is for a different project
// (cross-project operations are forbidden).
func (h *WebDAVHandler) destinationPath(r *http.Request, project *model.Project) (string, error) {
	dest := r.Header.Get("Destination")
	if dest == "" {
		return "", nil
	}

	// Destination is a URI. url.Parse also decodes the path escapes required by
	// names that contain spaces or non-ASCII characters.
	u, err := url.Parse(dest)
	if err != nil || u.Opaque != "" || u.Path == "" {
		return "", fmt.Errorf("invalid Destination header")
	}
	if strings.ContainsRune(dest, '#') || u.RawQuery != "" || u.ForceQuery {
		return "", fmt.Errorf("destination header must not contain a query or fragment")
	}
	if !strings.HasPrefix(u.Path, "/") || (!u.IsAbs() && u.Host != "") {
		return "", fmt.Errorf("invalid Destination header")
	}

	p := u.Path
	// p is now a decoded absolute path like /dav/{slug}/some/path.
	davPrefix := "/dav/" + project.Slug
	if p != davPrefix && !strings.HasPrefix(p, davPrefix+"/") {
		// Cross-project MOVE/COPY is forbidden.
		return "", fmt.Errorf("cross-project operations are not permitted")
	}

	rest := p[len(davPrefix):]
	if rest == "" || rest == "/" {
		return "/", nil
	}
	return rest, nil
}

// internalError logs and writes a 500 response.
func (h *WebDAVHandler) internalError(w http.ResponseWriter, msg string, err error) {
	if writer, ok := w.(*davResponseWriter); ok {
		writer.err = err
	}
	http.Error(w, msg, http.StatusInternalServerError)
}

// davResponseWriter captures the final status and the bytes written by ServeContent.
//
// Wrapping a ResponseWriter hides whatever else it implements, and net/http's
// own writer implements io.ReaderFrom so io.Copy can hand a file straight to
// sendfile. Losing that would push every local-disk read back through userspace
// buffers for the sake of a counter, so ReadFrom and Flush are forwarded
// explicitly. Anything else a caller might type-assert for is not reached on
// this path.
type davResponseWriter struct {
	http.ResponseWriter
	written int64
	status  int
	final   bool
	err     error
}

func (w *davResponseWriter) WriteHeader(status int) {
	if w.final {
		return
	}
	if status >= 200 {
		w.status = status
		w.final = true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *davResponseWriter) Write(p []byte) (int, error) {
	w.WriteHeader(w.status)
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	return n, err
}

func (w *davResponseWriter) ReadFrom(r io.Reader) (int64, error) {
	w.WriteHeader(w.status)
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(r)
		w.written += n
		return n, err
	}

	n, err := io.Copy(w.ResponseWriter, r)
	w.written += n
	return n, err
}

func (w *davResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
