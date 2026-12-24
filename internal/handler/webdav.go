// FileMonk supports DAV class 1. LOCK and UNLOCK return 501, and PROPFIND with
// Depth: infinity returns 403.
package handler

import (
	"encoding/xml"
	"errors"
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

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/httpx"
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

type davResourceType struct {
	Collection *struct{} `xml:"D:collection,omitempty"`
}

type davPropStat struct {
	XMLName xml.Name    `xml:"D:propstat"`
	Props   interface{} `xml:"D:prop"`
	Status  string      `xml:"D:status"`
}

type davResponse struct {
	XMLName   xml.Name      `xml:"D:response"`
	Href      string        `xml:"D:href"`
	PropStats []davPropStat `xml:"D:propstat"`
}

type davMultistatus struct {
	XMLName   xml.Name      `xml:"D:multistatus"`
	XMLNS     string        `xml:"xmlns:D,attr"`
	FileMonk  string        `xml:"xmlns:FM,attr"`
	Responses []davResponse `xml:"D:response"`
}

type liveFolderProps struct {
	XMLName      xml.Name        `xml:"D:prop"`
	DisplayName  string          `xml:"D:displayname"`
	ResourceType davResourceType `xml:"D:resourcetype"`
	ETag         string          `xml:"D:getetag"`
	LastModified string          `xml:"D:getlastmodified"`
	CreationDate string          `xml:"D:creationdate"`
	ContentType  string          `xml:"D:getcontenttype"`
}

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

type fmFileProps struct {
	XMLName        xml.Name `xml:"D:prop"`
	ResourceID     string   `xml:"FM:resource-id"`
	ChecksumSHA256 string   `xml:"FM:sha256,omitempty"`
}

func fileETag(f *model.File) string {
	return fmt.Sprintf(`"%s:%d:%d"`, f.ID, f.UpdatedAt.Unix(), f.SizeBytes)
}

func folderETag(folder *model.Folder) string {
	return fmt.Sprintf(`W/"%s:%d"`, folder.ID, folder.UpdatedAt.Unix())
}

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

type WebDAVHandler struct {
	operations   *files.Operations
	tree         *repository.TreeStore
	pathResolver *service.PathResolver
	baseURLs     httpx.BaseURLs
}

func NewWebDAVHandler(
	operations *files.Operations,
	tree *repository.TreeStore,
	baseURLs httpx.BaseURLs,
) *WebDAVHandler {
	return &WebDAVHandler{
		baseURLs:     baseURLs,
		operations:   operations,
		tree:         tree,
		pathResolver: service.NewPathResolver(tree),
	}
}

func (h *WebDAVHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	writer := &davResponseWriter{ResponseWriter: w, status: http.StatusOK}
	w = writer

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

func (h *WebDAVHandler) handleOptions(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Allow", "OPTIONS, HEAD, GET, PROPFIND, PUT, DELETE, MKCOL, MOVE, COPY")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusOK)
}

func (h *WebDAVHandler) handleHead(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	user := middleware.User(r.Context())

	result, err := h.pathResolver.Resolve(r.Context(), project, h.resourcePath(r), user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve path", err)
		return
	}
	switch result.Kind {
	case service.ResourceRoot, service.ResourceFolder:
		if _, err := h.operations.ReadFolder(r.Context(), davActor(r), project, result.Folder, false); err != nil {
			h.writeDAVFileError(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "httpd/unix-directory")
		w.Header().Set("ETag", folderETag(result.Folder))
		w.Header().Set("Last-Modified", result.Folder.UpdatedAt.UTC().Format(httpDateFormat))
		w.WriteHeader(http.StatusOK)

	case service.ResourceFile:
		if err := h.operations.ReadFile(r.Context(), davActor(r), project, result.File.ID); err != nil {
			h.writeDAVFileError(w, r, err)
			return
		}
		h.setFileHeaders(w, result.File)
		w.WriteHeader(http.StatusOK)

	case service.ResourceNotFound:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (h *WebDAVHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	user := middleware.User(r.Context())

	result, err := h.pathResolver.Resolve(r.Context(), project, h.resourcePath(r), user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve path", err)
		return
	}
	switch result.Kind {
	case service.ResourceRoot, service.ResourceFolder:
		if _, err := h.operations.ReadFolder(r.Context(), davActor(r), project, result.Folder, false); err != nil {
			h.writeDAVFileError(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("ETag", folderETag(result.Folder))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, folderPage(result.Folder.Path))

	case service.ResourceFile:
		file := result.File
		download, err := h.operations.Download(r.Context(), davActor(r), project, file, result.Parent.Path)
		if err != nil {
			h.writeDAVFileError(w, r, err)
			return
		}
		h.setFileHeaders(w, file)
		serveDownload(w, r, nil, download, davDownload)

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

func (h *WebDAVHandler) handlePropfind(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	user := middleware.User(r.Context())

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
	baseHref := r.URL.EscapedPath()
	var responses []davResponse

	switch result.Kind {
	case service.ResourceRoot, service.ResourceFolder:
		read, err := h.operations.ReadFolder(r.Context(), davActor(r), project, result.Folder, depth == "1")
		if err != nil {
			h.writeDAVFileError(w, r, err)
			return
		}
		responses = append(responses, folderResponse(baseHref, result.Folder))
		prefix := strings.TrimSuffix(baseHref, "/") + "/"
		for _, folder := range read.Folders {
			responses = append(responses, folderResponse(prefix+url.PathEscape(folder.Name)+"/", folder))
		}
		for _, file := range read.Files {
			responses = append(responses, fileResponse(prefix+url.PathEscape(file.Name), file))
		}
		if depth == "1" {
			metrics.WebDAVPropfindChildren.Add(len(read.Folders) + len(read.Files))
		}

	case service.ResourceFile:
		if err := h.operations.ReadFile(r.Context(), davActor(r), project, result.File.ID); err != nil {
			h.writeDAVFileError(w, r, err)
			return
		}
		responses = append(responses, fileResponse(baseHref, result.File))
	}

	ms := davMultistatus{
		XMLNS:     "DAV:",
		FileMonk:  "urn:filemonk",
		Responses: responses,
	}

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)

	if _, err := io.WriteString(w, xml.Header); err != nil {
		slog.WarnContext(r.Context(), "WebDAV multistatus response interrupted", "error", err)
		return
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(ms); err != nil {
		slog.WarnContext(r.Context(), "WebDAV multistatus response interrupted", "error", err)
	}
}

func (h *WebDAVHandler) handlePut(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	user := middleware.User(r.Context())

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
		h.writeDAVFileError(w, r, err)
		return
	}
	if err := h.operations.ValidateUploadName(filename); err != nil {
		h.writeDAVFileError(w, r, err)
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
	ttl, err := h.operations.ParseUploadTTL(project, r.Header.Get("X-File-TTL-Days"), r.Header.Get("X-File-Clear-TTL") == "true")
	if err != nil {
		h.writeDAVFileError(w, r, err)
		return
	}
	input := files.Upload{TTLDays: ttl, FolderID: parentFolder.ID, Name: filename, Size: r.ContentLength, MimeType: ct, Body: body}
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
		file, err = h.operations.Upload(r.Context(), actor, project, input)
	}
	if err != nil {
		h.writeDAVFileError(w, r, err)
		return
	}
	w.Header().Set("ETag", fileETag(file))
	w.WriteHeader(status)
}

func (h *WebDAVHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	user := middleware.User(r.Context())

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
	case service.ResourceRoot, service.ResourceFolder:
		err = h.operations.TrashFolder(r.Context(), actor, project, result.Folder)
	case service.ResourceFile:
		err = h.operations.TrashFile(r.Context(), actor, project, result.File)
	}
	if err != nil {
		h.writeDAVFileError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *WebDAVHandler) handleMkcol(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	user := middleware.User(r.Context())

	// RFC 4918 §9.3 assigns 415 to unsupported MKCOL request bodies.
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
	if name == "/" {
		http.Error(w, "destination already exists", http.StatusMethodNotAllowed)
		return
	}
	if parentFolder == nil {
		http.Error(w, "parent collection does not exist", http.StatusConflict)
		return
	}

	_, err = h.operations.CreateFolder(r.Context(), davActor(r), project, &parentFolder.ID, name, nil)
	if err != nil {
		h.writeDAVFileError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (h *WebDAVHandler) handleTransfer(w http.ResponseWriter, r *http.Request) {
	project := middleware.Project(r.Context())
	user := middleware.User(r.Context())
	destPath, err := h.destinationPath(r, project)
	if errors.Is(err, errCrossOriginDestination) {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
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
	parent, name, err := h.pathResolver.ResolveParent(ctx, project, destPath, user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve destination parent", err)
		return
	}
	destination := files.Destination{Parent: parent, Name: name, Overwrite: !strings.EqualFold(r.Header.Get("Overwrite"), "F")}
	if parent != nil {
		destination.Existing, err = h.pathResolver.Resolve(ctx, project, destPath, user.ID)
		if err != nil {
			h.internalError(w, "failed to resolve destination", err)
			return
		}
	}
	actor := davActor(r)
	var result files.TransferResult
	if r.Method == "COPY" {
		ttl, ttlErr := h.operations.ParseUploadTTL(project, r.Header.Get("X-File-TTL-Days"), r.Header.Get("X-File-Clear-TTL") == "true")
		if ttlErr != nil {
			h.writeDAVFileError(w, r, ttlErr)
			return
		}
		result, err = h.operations.Copy(ctx, actor, project, src.File, destination, srcPath, ttl)
	} else {
		result, err = h.operations.Move(ctx, actor, project, src, destination)
	}
	if err != nil {
		h.writeDAVFileError(w, r, err)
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

func (h *WebDAVHandler) resourcePath(r *http.Request) string {
	p := r.URL.Path

	// chi stores the full path in r.URL.Path; the route pattern is /dav/{slug}/*
	// so the wildcard part starts after the slug.
	idx := strings.Index(p, "/dav/")
	if idx == -1 {
		return p
	}
	after := p[idx+len("/dav/"):]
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

var errCrossOriginDestination = errors.New("destination is on another origin")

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
	if !strings.HasPrefix(u.Path, "/") || (!u.IsAbs() && u.Host != "") || u.User != nil {
		return "", fmt.Errorf("invalid Destination header")
	}
	if u.IsAbs() {
		if u.Hostname() == "" {
			return "", fmt.Errorf("invalid Destination header")
		}
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		requestOrigin := &url.URL{Scheme: scheme, Host: r.Host}
		baseOrigin, _ := url.Parse(h.baseURLs.For(r))
		if !sameDAVOrigin(u, requestOrigin) && !sameDAVOrigin(u, baseOrigin) {
			return "", errCrossOriginDestination
		}
	}

	p := u.Path
	davPrefix := "/dav/" + project.Slug
	if p != davPrefix && !strings.HasPrefix(p, davPrefix+"/") {
		return "", fmt.Errorf("cross-project operations are not permitted")
	}

	rest := p[len(davPrefix):]
	if rest == "" || rest == "/" {
		return "/", nil
	}
	return rest, nil
}

func sameDAVOrigin(a, b *url.URL) bool {
	return b != nil && a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && davOriginPort(a) == davOriginPort(b)
}

func davOriginPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch u.Scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func (h *WebDAVHandler) internalError(w http.ResponseWriter, msg string, err error) {
	if writer, ok := w.(*davResponseWriter); ok {
		writer.err = err
	}
	http.Error(w, msg, http.StatusInternalServerError)
}

// Forward io.ReaderFrom and Flush because wrapping net/http's response writer hides
// its optional interfaces. Local file downloads depend on io.ReaderFrom for
// sendfile.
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
