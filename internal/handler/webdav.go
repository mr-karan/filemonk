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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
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

func fileResponse(href string, file *model.File) davResponse {
	ct := file.MimeType
	if ct == "" {
		ct = mime.TypeByExtension(path.Ext(file.Name))
	}
	if ct == "" {
		ct = "application/octet-stream"
	}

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
	folderRepo  *repository.FolderRepository
	fileRepo    *repository.FileRepository
	projectRepo *repository.ProjectRepository
	// limits supplies the upload ceiling and the retention default. WebDAV
	// enforced neither, so it was the way around both.
	limits         *service.LimitsService
	trashRepo      *repository.TrashRepository
	storageManager *storage.Manager
	auditService   *service.AuditService
	pathResolver   *service.PathResolver
	settings       *service.SettingsService
	authorizer     *authorization.Evaluator
	deletions      *repository.ObjectDeletionRepository
}

// NewWebDAVHandler creates a new WebDAVHandler.
func NewWebDAVHandler(
	folderRepo *repository.FolderRepository,
	fileRepo *repository.FileRepository,
	projectRepo *repository.ProjectRepository,
	limits *service.LimitsService,
	trashRepo *repository.TrashRepository,
	storageManager *storage.Manager,
	auditService *service.AuditService,
	settings *service.SettingsService,
	authorizer *authorization.Evaluator,
	deletions *repository.ObjectDeletionRepository,
) *WebDAVHandler {
	return &WebDAVHandler{
		folderRepo:     folderRepo,
		fileRepo:       fileRepo,
		projectRepo:    projectRepo,
		limits:         limits,
		trashRepo:      trashRepo,
		storageManager: storageManager,
		auditService:   auditService,
		pathResolver:   service.NewPathResolver(folderRepo, fileRepo),
		settings:       settings,
		authorizer:     authorizer,
		deletions:      deletions,
	}
}

func (h *WebDAVHandler) uploadPolicy() service.UploadPolicy {
	if h.settings == nil {
		return service.UploadPolicy{}
	}
	return h.settings.UploadPolicy()
}

// ServeHTTP dispatches WebDAV methods.
func (h *WebDAVHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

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
	case "MOVE":
		h.handleMove(w, r)
	case "COPY":
		h.handleCopy(w, r)
	case "LOCK", "UNLOCK":
		http.Error(w, "LOCK/UNLOCK not implemented", http.StatusNotImplemented)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}

	elapsed := time.Since(start)
	metrics.WebDAVRequestDuration.WithLabelValues(webDAVMetricMethod(r.Method)).Update(elapsed.Seconds())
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
	metrics.WebDAVRequestsTotal.WithLabelValues("OPTIONS", "200").Inc()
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
		metrics.WebDAVRequestsTotal.WithLabelValues("HEAD", "200").Inc()

	case service.ResourceFile:
		h.setFileHeaders(w, result.File)
		w.WriteHeader(http.StatusOK)
		metrics.WebDAVRequestsTotal.WithLabelValues("HEAD", "200").Inc()

	case service.ResourceNotFound:
		http.Error(w, "not found", http.StatusNotFound)
		metrics.WebDAVRequestsTotal.WithLabelValues("HEAD", "404").Inc()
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
	if !h.authorizeResult(w, r, user, project, result, authorization.ActionFileDownload, authorization.ActionFolderRead) {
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
		metrics.WebDAVRequestsTotal.WithLabelValues("GET", "200").Inc()

	case service.ResourceFile:
		file := result.File
		backend := h.storageManager.GetBackendForProject(project)

		// Every other way of reading a file's bytes records that it happened —
		// the API download, a share grant, a public link. A mounted drive was
		// the exception, so "who read this file" had an answer that depended on
		// which client someone used. Logged before the bytes move, because a
		// transfer that fails halfway is still an access.
		//
		// One entry per GET, and a Finder mount issues several ranged GETs for
		// one open. That is noisier than the API path but it is the honest
		// record: each one is a request that returned file content.
		h.auditService.LogWithRequest(r, &service.AuditEntry{
			UserID:       &user.ID,
			Action:       "webdav.file.download",
			ResourceType: "file",
			ResourceID:   file.ID,
			ProjectID:    project.ID,
			Metadata:     model.JSONB{"name": file.Name},
		})

		// Range matters here more than anywhere else in the app. A macOS Finder
		// mount reads a file's header to decide what it is, and a media player
		// seeks; without ranged reads each of those pulls the whole object from
		// byte zero. Handing a seeker to ServeContent gets Range, If-Range and
		// 206 handling right rather than reimplementing the protocol.
		if rangeable, ok := backend.(storage.RangeReader); ok {
			seeker := storage.NewRangeSeeker(r.Context(), rangeable, file.StorageKey, file.SizeBytes)
			defer func() { _ = seeker.Close() }()

			h.setFileHeaders(w, file)

			counter := &countingWriter{ResponseWriter: w}
			http.ServeContent(counter, r, file.Name, file.UpdatedAt, seeker)

			metrics.WebDAVBytesOut.AddInt64(counter.written)
			metrics.WebDAVRequestsTotal.WithLabelValues("GET", "200").Inc()
			return
		}

		reader, err := backend.Get(r.Context(), file.StorageKey)
		if err != nil {
			h.internalError(w, "failed to retrieve file", err)
			metrics.WebDAVRequestsTotal.WithLabelValues("GET", "500").Inc()
			return
		}
		defer func() { _ = reader.Close() }()

		h.setFileHeaders(w, file)
		w.WriteHeader(http.StatusOK)

		n, _ := io.Copy(w, reader)
		metrics.WebDAVBytesOut.AddInt64(n)
		metrics.WebDAVRequestsTotal.WithLabelValues("GET", "200").Inc()

	case service.ResourceNotFound:
		http.Error(w, "not found", http.StatusNotFound)
		metrics.WebDAVRequestsTotal.WithLabelValues("GET", "404").Inc()
	}
}

func folderPage(folderPath string) string {
	return "<html><body><pre>Directory: " + html.EscapeString(folderPath) + "</pre></body></html>"
}

func (h *WebDAVHandler) setFileHeaders(w http.ResponseWriter, file *model.File) {
	ct := file.MimeType
	if ct == "" {
		ct = mime.TypeByExtension(path.Ext(file.Name))
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	// WebDAV serves user-controlled bytes from the application origin. Make a
	// browser download them rather than executing an uploaded HTML/SVG file.
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.Name}))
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
		metrics.WebDAVRequestsTotal.WithLabelValues("PROPFIND", "403").Inc()
		return
	}

	result, err := h.pathResolver.Resolve(r.Context(), project, h.resourcePath(r), user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve path", err)
		return
	}

	if result.Kind == service.ResourceNotFound {
		http.Error(w, "not found", http.StatusNotFound)
		metrics.WebDAVRequestsTotal.WithLabelValues("PROPFIND", "404").Inc()
		return
	}
	if !h.authorizeResult(w, r, user, project, result, authorization.ActionFileRead, authorization.ActionFolderRead) {
		return
	}

	baseHref := h.requestHref(r)
	var responses []davResponse

	switch result.Kind {
	case service.ResourceRoot, service.ResourceFolder:
		folder := result.Folder
		responses = append(responses, folderResponse(baseHref, folder))

		if depth == "1" {
			// Child folders
			children, err := h.folderRepo.ListByParent(r.Context(), project.ID, &folder.ID)
			if err != nil {
				h.internalError(w, "failed to list sub-folders", err)
				return
			}
			for _, child := range children {
				childHref := strings.TrimSuffix(baseHref, "/") + "/" + child.Name + "/"
				responses = append(responses, folderResponse(childHref, child))
			}

			// Child files
			files, err := h.fileRepo.ListByFolder(r.Context(), folder.ID)
			if err != nil {
				h.internalError(w, "failed to list files", err)
				return
			}
			for _, file := range files {
				fileHref := strings.TrimSuffix(baseHref, "/") + "/" + file.Name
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
		// Too late to change the status code; log and bail.
		return
	}
	_ = enc.Flush()

	metrics.WebDAVRequestsTotal.WithLabelValues("PROPFIND", "207").Inc()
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
		metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "409").Inc()
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFileUpload, authorization.FolderResource(project.ID, parentFolder.ID)) {
		return
	}

	if !isValidFileName(filename) {
		http.Error(w, "invalid filename", http.StatusBadRequest)
		metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "400").Inc()
		return
	}
	if !h.uploadPolicy().Allows(filename) {
		http.Error(w, "file type not allowed", http.StatusUnsupportedMediaType)
		metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "415").Inc()
		return
	}

	// Check if a file with this name already exists → overwrite path.
	existing, err := h.fileRepo.GetByNameInFolder(r.Context(), parentFolder.ID, filename)
	if err != nil {
		h.internalError(w, "failed to look up file", err)
		return
	}

	contentLength := r.ContentLength
	if contentLength < 0 {
		http.Error(w, "Content-Length required", http.StatusLengthRequired)
		metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "411").Inc()
		return
	}

	// WebDAV had no size limit at all, so a 1 MiB instance maximum was
	// enforced on every upload path except a mounted drive — which is the one
	// that moves the largest files.
	if maxSize := h.limits.ForProject(r.Context(), project.ID).MaxFileSizeBytes; maxSize > 0 && contentLength > maxSize {
		http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
		metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "413").Inc()
		return
	}

	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = mime.TypeByExtension(path.Ext(filename))
	}
	if ct == "" {
		ct = "application/octet-stream"
	}

	backend := h.storageManager.GetBackendForProject(project)

	if existing != nil {
		if match := r.Header.Get("If-Match"); match != "" && match != "*" && match != fileETag(existing) {
			http.Error(w, "file version changed", http.StatusPreconditionFailed)
			return
		}
		// Overwriting destroys the previous content, so it needs the permission
		// that destroying things needs. PUT as a whole is gated on CanUpload,
		// and the uploader tier deliberately lacks CanDelete — "add but do not
		// remove", so a team can be given a drop-box folder. Without this check
		// an uploader could make any file's contents disappear by dragging a
		// same-named file into a mounted drive, which is the thing the tier
		// exists to prevent. Every other entrance answers 409 on a name
		// collision; WebDAV overwrites because that is what a drive must do.
		if !h.authorize(w, r, user, authorization.ActionFileDelete, authorization.FileResource(project.ID, existing.ID)) {
			return
		}

		newKey := buildStorageKey(project.ID, parentFolder.Path, uuid.New().String(), filename)
		if err := h.deletions.Enqueue(r.Context(), project.StorageBackend, []string{newKey}); err != nil {
			h.internalError(w, "failed to register replacement", err)
			return
		}

		hasher := sha256.New()
		body := &cleanupRefresher{Reader: r.Body, ctx: r.Context(), deletions: h.deletions, key: newKey, refreshed: time.Now()}
		if err := backend.Put(r.Context(), newKey, io.TeeReader(body, hasher), contentLength, ct); err != nil {
			h.internalError(w, "failed to store file", err)
			metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "500").Inc()
			return
		}

		metrics.WebDAVBytesIn.AddInt64(contentLength)

		// Re-checked inside the replacement transaction. The body above is as
		// long as the client cares to make it, and overwriting a file needs the
		// same authority as deleting it, so a file that left the caller's reach
		// while the bytes were arriving must not be replaced.
		next := &model.File{StorageKey: newKey, SizeBytes: contentLength, MimeType: ct, ChecksumSHA256: hex.EncodeToString(hasher.Sum(nil)), UploadedBy: user.ID}
		principal := middleware.PrincipalFromUser(user)
		err := h.projectRepo.ReplaceFileContentWithinQuotaChecked(r.Context(), project.ID, existing.ID, next, existing.RevisionID, h.settings.Get().FileVersionLimit,
			authorization.AllFileMutationChecks(
				h.authorizer.FileMutationCheck(principal, authorization.ActionFileUpload),
				h.authorizer.FileMutationCheck(principal, authorization.ActionFileDelete),
			))
		h.finishDAVReplacement(w, r, project, user, existing.ID, err, model.JSONB{"name": existing.Name, "size_bytes": contentLength})
		return
	}

	// ── New file ──
	fileID := uuid.New()
	storageKey := buildStorageKey(project.ID, parentFolder.Path, fileID.String(), filename)

	hasher := sha256.New()
	if err := backend.Put(r.Context(), storageKey, io.TeeReader(r.Body, hasher), contentLength, ct); err != nil {
		h.internalError(w, "failed to store file", err)
		metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "500").Inc()
		return
	}

	metrics.WebDAVBytesIn.AddInt64(contentLength)

	file := &model.File{
		ID:             fileID,
		FolderID:       parentFolder.ID,
		Name:           filename,
		SizeBytes:      contentLength,
		MimeType:       ct,
		StorageKey:     storageKey,
		ChecksumSHA256: hex.EncodeToString(hasher.Sum(nil)),
		Metadata:       model.JSONB{},
		UploadedBy:     user.ID,
		ExpiresAt:      h.limits.ExpiresAt(r.Context(), project.ID, parentFolder.ID, nil),
	}

	// The destination is re-checked inside the publication transaction: the body
	// above arrives at whatever pace the client chooses, and the folder can be
	// moved out of the caller's reach while it does.
	if err := h.projectRepo.CreateFileWithinQuotaChecked(r.Context(), project.ID, file, h.fileRepo,
		h.authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileUpload)); err != nil {
		_ = backend.Delete(context.Background(), storageKey)
		if h.writeDeniedError(w, "PUT", err) {
			return
		}
		if errors.Is(err, repository.ErrQuotaExceeded) {
			http.Error(w, "storage quota exceeded", http.StatusInsufficientStorage)
			metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "507").Inc()
			return
		}
		if isDuplicateError(err) {
			http.Error(w, "file already exists", http.StatusConflict)
			metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "409").Inc()
			return
		}
		h.internalError(w, "failed to create file record", err)
		metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "500").Inc()
		return
	}

	h.auditService.LogWithRequest(r, &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "webdav.file.upload",
		ResourceType: "file",
		ResourceID:   file.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"name": file.Name, "size_bytes": file.SizeBytes},
	})

	w.Header().Set("ETag", fileETag(file))
	w.WriteHeader(http.StatusCreated)
	metrics.WebDAVRequestsTotal.WithLabelValues("PUT", "201").Inc()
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

	switch result.Kind {
	case service.ResourceNotFound:
		http.Error(w, "not found", http.StatusNotFound)
		metrics.WebDAVRequestsTotal.WithLabelValues("DELETE", "404").Inc()

	case service.ResourceRoot:
		http.Error(w, "cannot delete the project root", http.StatusForbidden)
		metrics.WebDAVRequestsTotal.WithLabelValues("DELETE", "403").Inc()

	case service.ResourceFolder:
		folder := result.Folder
		if !h.authorize(w, r, user, authorization.ActionFolderDelete, authorization.FolderResource(project.ID, folder.ID)) {
			return
		}

		// To the trash, as the same act through the web interface has always
		// been. This used to collect objects from the *live* file listing and
		// then cascade the subtree away, so a file already in that folder's
		// trash lost its row while its object was never in the list — bytes
		// left in the bucket with nothing pointing at them, and invisible to
		// the reconciler, which walks rows.
		// Authorization above resolved the folder resource, which unions
		// project and share permissions, so folder.delete here may have come
		// from a grant. FolderDeleteCheck re-settles that inside the
		// transaction and refuses a grantee the grant root, which is the rule
		// the /shared endpoints enforce and which this surface reaches the same
		// folders through.
		if err := h.trashRepo.TrashFolderChecked(r.Context(), project.ID, folder.ID, user.ID, FolderDeleteCheck(h.authorizer, user)); err != nil {
			h.writeDeleteError(w, "DELETE", "failed to delete folder", err)
			return
		}

		h.auditService.LogWithRequest(r, &service.AuditEntry{
			UserID:       &user.ID,
			Action:       "webdav.folder.delete",
			ResourceType: "folder",
			ResourceID:   folder.ID,
			ProjectID:    project.ID,
			Metadata:     model.JSONB{"path": folder.Path},
		})

		w.WriteHeader(http.StatusNoContent)
		metrics.WebDAVRequestsTotal.WithLabelValues("DELETE", "204").Inc()

	case service.ResourceFile:
		file := result.File
		if !h.authorize(w, r, user, authorization.ActionFileDelete, authorization.FileResource(project.ID, file.ID)) {
			return
		}

		// To the trash, not destroyed. A mounted drive was the one place where
		// deleting was permanent, and nothing at the keyboard distinguished it
		// from the same act in the browser.
		// Checked for the same reason the folder delete is: authorization above
		// resolved the file resource, which unions project and share
		// permissions, so this may be share-derived authority over a file that
		// can move out from under it.
		if err := h.trashRepo.TrashFileChecked(r.Context(), project.ID, file.ID, user.ID,
			h.authorizer.FileMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileDelete)); err != nil {
			h.writeDeleteError(w, "DELETE", "failed to delete file record", err)
			return
		}

		h.auditService.LogWithRequest(r, &service.AuditEntry{
			UserID:       &user.ID,
			Action:       "webdav.file.delete",
			ResourceType: "file",
			ResourceID:   file.ID,
			ProjectID:    project.ID,
			Metadata:     model.JSONB{"name": file.Name},
		})

		w.WriteHeader(http.StatusNoContent)
		metrics.WebDAVRequestsTotal.WithLabelValues("DELETE", "204").Inc()
	}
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
		metrics.WebDAVRequestsTotal.WithLabelValues("MKCOL", "415").Inc()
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
		metrics.WebDAVRequestsTotal.WithLabelValues("MKCOL", "409").Inc()
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFolderCreate, authorization.FolderResource(project.ID, parentFolder.ID)) {
		return
	}

	if !isValidFolderName(name) {
		http.Error(w, "invalid folder name", http.StatusBadRequest)
		metrics.WebDAVRequestsTotal.WithLabelValues("MKCOL", "400").Inc()
		return
	}

	// Check whether something already exists at that path.
	existing, err := h.pathResolver.Resolve(r.Context(), project, resourcePath, user.ID)
	if err != nil {
		h.internalError(w, "failed to check existing resource", err)
		return
	}
	if existing.Kind != service.ResourceNotFound {
		http.Error(w, "resource already exists", http.StatusMethodNotAllowed)
		metrics.WebDAVRequestsTotal.WithLabelValues("MKCOL", "405").Inc()
		return
	}

	folder := &model.Folder{
		ProjectID: project.ID,
		ParentID:  &parentFolder.ID,
		Name:      name,
		CreatedBy: user.ID,
	}

	// Re-checked against the parent inside the create transaction, so a parent
	// moved out of reach while this request waited cannot still receive it.
	if err := h.folderRepo.CreateWithin(r.Context(), folder,
		h.authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFolderCreate)); err != nil {
		if h.writeDeniedError(w, "MKCOL", err) {
			return
		}
		if isDuplicateError(err) {
			http.Error(w, "folder already exists", http.StatusMethodNotAllowed)
			metrics.WebDAVRequestsTotal.WithLabelValues("MKCOL", "405").Inc()
			return
		}
		h.internalError(w, "failed to create folder", err)
		metrics.WebDAVRequestsTotal.WithLabelValues("MKCOL", "500").Inc()
		return
	}

	h.auditService.LogWithRequest(r, &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "webdav.folder.create",
		ResourceType: "folder",
		ResourceID:   folder.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"path": folder.Path},
	})

	w.WriteHeader(http.StatusCreated)
	metrics.WebDAVRequestsTotal.WithLabelValues("MKCOL", "201").Inc()
}

// ─── MOVE ────────────────────────────────────────────────────────────────────

func (h *WebDAVHandler) handleMove(w http.ResponseWriter, r *http.Request) {
	project, user := h.projectAndUser(w, r)
	if project == nil {
		return
	}

	destPath, err := h.destinationPath(r, project)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "400").Inc()
		return
	}
	if destPath == "" {
		http.Error(w, "Destination header required", http.StatusBadRequest)
		metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "400").Inc()
		return
	}

	overwrite := strings.ToUpper(r.Header.Get("Overwrite")) != "F"

	src, err := h.pathResolver.Resolve(r.Context(), project, h.resourcePath(r), user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve source", err)
		return
	}
	if src.Kind == service.ResourceNotFound {
		http.Error(w, "source not found", http.StatusNotFound)
		metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "404").Inc()
		return
	}
	if src.Kind == service.ResourceRoot {
		http.Error(w, "cannot move the project root", http.StatusForbidden)
		metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "403").Inc()
		return
	}
	switch src.Kind {
	case service.ResourceFile:
		if !h.authorize(w, r, user, authorization.ActionFileMove, authorization.FileResource(project.ID, src.File.ID)) {
			return
		}
	case service.ResourceFolder:
		if !h.authorize(w, r, user, authorization.ActionFolderMove, authorization.FolderResource(project.ID, src.Folder.ID)) {
			return
		}
	}

	destParent, destName, err := h.pathResolver.ResolveParent(r.Context(), project, destPath, user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve destination parent", err)
		return
	}
	if destParent == nil {
		http.Error(w, "destination parent does not exist", http.StatusConflict)
		metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "409").Inc()
		return
	}
	if src.Kind == service.ResourceFile {
		if !isValidFileName(destName) {
			http.Error(w, "invalid destination filename", http.StatusBadRequest)
			metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "400").Inc()
			return
		}
		if destName != src.File.Name && !h.uploadPolicy().Allows(destName) {
			http.Error(w, "file type not allowed", http.StatusUnsupportedMediaType)
			metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "415").Inc()
			return
		}
	}

	dst, err := h.pathResolver.Resolve(r.Context(), project, destPath, user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve destination", err)
		return
	}

	// Validate a file destination before this overwrite path can delete it.
	if dst.Kind != service.ResourceNotFound {
		if !overwrite {
			http.Error(w, "destination already exists", http.StatusPreconditionFailed)
			metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "412").Inc()
			return
		}
		switch dst.Kind {
		case service.ResourceFile:
			if !h.authorize(w, r, user, authorization.ActionFileDelete, authorization.FileResource(project.ID, dst.File.ID)) {
				return
			}
		case service.ResourceFolder:
			if !h.authorize(w, r, user, authorization.ActionFolderDelete, authorization.FolderResource(project.ID, dst.Folder.ID)) {
				return
			}
		}
		if src.Kind == service.ResourceFile && dst.Kind == service.ResourceFile {
			h.replaceDAVFile(w, r, project, user, src.File, dst.File)
			return
		}
		if err := h.deleteResource(r.Context(), project, user, dst); err != nil {
			h.writeDeleteError(w, "MOVE", "failed to remove destination", err)
			return
		}
	}

	created := dst.Kind == service.ResourceNotFound

	switch src.Kind {
	case service.ResourceFile:
		file := src.File
		file.FolderID = destParent.ID
		file.Name = destName
		if err := h.fileRepo.Update(r.Context(), project.ID, file); err != nil {
			h.internalError(w, "failed to move file", err)
			metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "500").Inc()
			return
		}
		h.auditService.LogWithRequest(r, &service.AuditEntry{
			UserID:       &user.ID,
			Action:       "webdav.file.move",
			ResourceType: "file",
			ResourceID:   file.ID,
			ProjectID:    project.ID,
			Metadata:     model.JSONB{"from": h.resourcePath(r), "to": destPath},
		})

	case service.ResourceFolder:
		if !isValidFolderName(destName) {
			http.Error(w, "invalid destination folder name", http.StatusBadRequest)
			metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "400").Inc()
			return
		}
		folder := src.Folder
		oldPath := folder.Path
		newPath := path.Join(destParent.Path, destName)
		if destParent.Path == "/" {
			newPath = "/" + destName
		}
		folder.ParentID = &destParent.ID
		folder.Name = destName
		folder.Path = newPath

		// One transaction, and it writes parent_id: the previous pair of calls
		// could half-apply, and the folder update alone left the folder linked
		// to its old parent while its path said otherwise.
		if err := h.folderRepo.Relocate(r.Context(), folder.ProjectID, folder); err != nil {
			h.internalError(w, "failed to move folder", err)
			metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "500").Inc()
			return
		}
		h.auditService.LogWithRequest(r, &service.AuditEntry{
			UserID:       &user.ID,
			Action:       "webdav.folder.move",
			ResourceType: "folder",
			ResourceID:   folder.ID,
			ProjectID:    project.ID,
			Metadata:     model.JSONB{"from": oldPath, "to": newPath},
		})
	}

	if created {
		w.WriteHeader(http.StatusCreated)
		metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "201").Inc()
	} else {
		w.WriteHeader(http.StatusNoContent)
		metrics.WebDAVRequestsTotal.WithLabelValues("MOVE", "204").Inc()
	}
}

// ─── COPY ────────────────────────────────────────────────────────────────────

func (h *WebDAVHandler) handleCopy(w http.ResponseWriter, r *http.Request) {
	project, user := h.projectAndUser(w, r)
	if project == nil {
		return
	}

	destPath, err := h.destinationPath(r, project)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "400").Inc()
		return
	}
	if destPath == "" {
		http.Error(w, "Destination header required", http.StatusBadRequest)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "400").Inc()
		return
	}

	overwrite := strings.ToUpper(r.Header.Get("Overwrite")) != "F"

	src, err := h.pathResolver.Resolve(r.Context(), project, h.resourcePath(r), user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve source", err)
		return
	}
	if src.Kind == service.ResourceNotFound {
		http.Error(w, "source not found", http.StatusNotFound)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "404").Inc()
		return
	}
	if src.Kind != service.ResourceFile {
		// We only support copying files in Phase 1.
		http.Error(w, "COPY of collections not supported", http.StatusBadRequest)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "400").Inc()
		return
	}
	// Read authority on the source is settled here and not re-checked while the
	// bytes are copied, deliberately. Every write in this handler is re-checked
	// inside its transaction because a write lands after the window and must
	// obey the tree as it is then. A read is different: it is authorized when it
	// happens, and the copy is the read. Someone allowed to read this file at
	// the moment the request arrived is allowed to have read it, and revoking
	// access afterwards cannot unread bytes already served. The destination,
	// which is a write, is re-checked.
	if !h.authorize(w, r, user, authorization.ActionFileRead, authorization.FileResource(project.ID, src.File.ID)) {
		return
	}

	destParent, destName, err := h.pathResolver.ResolveParent(r.Context(), project, destPath, user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve destination parent", err)
		return
	}
	if destParent == nil {
		http.Error(w, "destination parent does not exist", http.StatusConflict)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "409").Inc()
		return
	}
	if !h.authorize(w, r, user, authorization.ActionFileUpload, authorization.FolderResource(project.ID, destParent.ID)) {
		return
	}

	if !isValidFileName(destName) {
		http.Error(w, "invalid destination filename", http.StatusBadRequest)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "400").Inc()
		return
	}
	if !h.uploadPolicy().Allows(destName) {
		http.Error(w, "file type not allowed", http.StatusUnsupportedMediaType)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "415").Inc()
		return
	}

	dst, err := h.pathResolver.Resolve(r.Context(), project, destPath, user.ID)
	if err != nil {
		h.internalError(w, "failed to resolve destination", err)
		return
	}

	// Validate the new file's destination before overwriting anything there.
	if dst.Kind != service.ResourceNotFound {
		if !overwrite {
			http.Error(w, "destination already exists", http.StatusPreconditionFailed)
			metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "412").Inc()
			return
		}
		switch dst.Kind {
		case service.ResourceFile:
			if !h.authorize(w, r, user, authorization.ActionFileDelete, authorization.FileResource(project.ID, dst.File.ID)) {
				return
			}
		case service.ResourceFolder:
			if !h.authorize(w, r, user, authorization.ActionFolderDelete, authorization.FolderResource(project.ID, dst.Folder.ID)) {
				return
			}
		}
		if dst.Kind == service.ResourceFile {
			h.replaceDAVFile(w, r, project, user, src.File, dst.File)
			return
		}
		if err := h.deleteResource(r.Context(), project, user, dst); err != nil {
			h.writeDeleteError(w, "COPY", "failed to remove destination", err)
			return
		}
	}

	srcFile := src.File
	newFileID := uuid.New()
	newStorageKey := buildStorageKey(project.ID, destParent.Path, newFileID.String(), destName)

	backend := h.storageManager.GetBackendForProject(project)
	if err := backend.Copy(r.Context(), srcFile.StorageKey, newStorageKey); err != nil {
		h.internalError(w, "failed to copy storage object", err)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "500").Inc()
		return
	}

	newFile := &model.File{
		ID:             newFileID,
		FolderID:       destParent.ID,
		Name:           destName,
		SizeBytes:      srcFile.SizeBytes,
		MimeType:       srcFile.MimeType,
		StorageKey:     newStorageKey,
		ChecksumSHA256: srcFile.ChecksumSHA256,
		Metadata:       model.JSONB{},
		UploadedBy:     user.ID,
		// A copy is a new file and gets the retention a new file gets. It was
		// created with no expiry at all, so copying a file inside a mounted
		// drive minted one that outlived the policy — and stripped an explicit
		// TTL off the content in the process.
		ExpiresAt: h.limits.ExpiresAt(r.Context(), project.ID, destParent.ID, nil),
	}

	// Re-checked for the same reason as PUT, with the object copy above as the
	// window rather than the request body.
	if err := h.projectRepo.CreateFileWithinQuotaChecked(r.Context(), project.ID, newFile, h.fileRepo,
		h.authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileUpload)); err != nil {
		_ = backend.Delete(context.Background(), newStorageKey)
		if h.writeDeniedError(w, "COPY", err) {
			return
		}
		if errors.Is(err, repository.ErrQuotaExceeded) {
			http.Error(w, "storage quota exceeded", http.StatusInsufficientStorage)
			metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "507").Inc()
			return
		}
		if isDuplicateError(err) {
			http.Error(w, "destination already exists", http.StatusConflict)
			metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "409").Inc()
			return
		}
		h.internalError(w, "failed to create destination file record", err)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "500").Inc()
		return
	}

	h.auditService.LogWithRequest(r, &service.AuditEntry{
		UserID:       &user.ID,
		Action:       "webdav.file.copy",
		ResourceType: "file",
		ResourceID:   newFile.ID,
		ProjectID:    project.ID,
		Metadata:     model.JSONB{"from": h.resourcePath(r), "to": destPath, "name": destName},
	})

	created := dst.Kind == service.ResourceNotFound
	if created {
		w.WriteHeader(http.StatusCreated)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "201").Inc()
	} else {
		w.WriteHeader(http.StatusNoContent)
		metrics.WebDAVRequestsTotal.WithLabelValues("COPY", "204").Inc()
	}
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

// authorize evaluates a typed operation on an already-resolved resource.
// Policy-store errors fail closed rather than falling back to legacy roles.
func (h *WebDAVHandler) authorize(w http.ResponseWriter, r *http.Request, user *model.User, action authorization.Action, resource authorization.Resource) bool {
	decision, err := h.authorizer.Authorize(r.Context(), middleware.PrincipalFromUser(user), action, resource)
	if err != nil {
		http.Error(w, "authorization unavailable", http.StatusInternalServerError)
		return false
	}
	if !decision.Allow {
		http.Error(w, "insufficient permissions", http.StatusForbidden)
		return false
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
		return h.authorize(w, r, user, folderAction, authorization.FolderResource(project.ID, result.Folder.ID))
	case service.ResourceFile:
		return h.authorize(w, r, user, fileAction, authorization.FileResource(project.ID, result.File.ID))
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

// requestHref builds the absolute href for the current request, including a
// trailing slash for collections.
func (h *WebDAVHandler) requestHref(r *http.Request) string {
	return r.URL.Path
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

// deleteResource sends a resolved resource to the trash. Used by DELETE and by
// the MOVE/COPY overwrite paths.
//
// It used to destroy the row and the object outright, which made a mounted
// drive the one place where deleting was permanent — the same act through the
// web interface has always been recoverable, and nothing told the person at the
// keyboard which one they were doing.
//
// The folder case was worse than inconsistent. It collected objects to delete
// from the live file listing, then cascaded the whole subtree away, so any file
// already sitting in that folder's trash lost its row while its object was
// never in the list: bytes left in the bucket with nothing pointing at them,
// invisible even to the reconciler, which walks rows. Trashing the subtree
// leaves every object exactly where it is and lets purge collect them by
// parentage later.
//
// user, not just their id: clearing a destination folder out of the way is a
// delete like any other, so it carries the same rule, and that rule needs the
// principal to re-settle authorization inside the transaction.
func (h *WebDAVHandler) deleteResource(ctx context.Context, project *model.Project, user *model.User, r *service.ResolveResult) error {
	switch r.Kind {
	case service.ResourceFile:
		return h.trashRepo.TrashFileChecked(ctx, project.ID, r.File.ID, user.ID,
			h.authorizer.FileMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileDelete))

	case service.ResourceFolder:
		return h.trashRepo.TrashFolderChecked(ctx, project.ID, r.Folder.ID, user.ID, FolderDeleteCheck(h.authorizer, user))
	}

	return nil
}

// writeDeniedError reports a refusal from inside a mutation transaction as 403
// and says whether it handled the error, so callers keep their own mapping for
// everything else.
func (h *WebDAVHandler) writeDeniedError(w http.ResponseWriter, method string, err error) bool {
	var denied *authorization.DeniedError
	if !errors.As(err, &denied) {
		return false
	}
	http.Error(w, "forbidden", http.StatusForbidden)
	metrics.WebDAVRequestsTotal.WithLabelValues(method, "403").Inc()
	return true
}

// writeDeleteError maps a refused folder delete to 403 and anything else to
// 500. A grantee denied the folder that was shared with them, or denied by the
// re-check inside the transaction, has been refused on purpose; reporting that
// as a server error would tell them something went wrong when nothing did.
func (h *WebDAVHandler) writeDeleteError(w http.ResponseWriter, method, msg string, err error) {
	var denied *authorization.DeniedError
	switch {
	case errors.Is(err, ErrFolderIsGrantRoot):
		http.Error(w, "a folder shared with you cannot be deleted", http.StatusForbidden)
		metrics.WebDAVRequestsTotal.WithLabelValues(method, "403").Inc()
	case errors.As(err, &denied):
		http.Error(w, "forbidden", http.StatusForbidden)
		metrics.WebDAVRequestsTotal.WithLabelValues(method, "403").Inc()
	default:
		h.internalError(w, msg, err)
		metrics.WebDAVRequestsTotal.WithLabelValues(method, "500").Inc()
	}
}

// internalError logs and writes a 500 response.
func (h *WebDAVHandler) internalError(w http.ResponseWriter, msg string, _ error) {
	http.Error(w, msg, http.StatusInternalServerError)
}

// countingWriter records how much a handler wrote, since ServeContent does not
// report it and the WebDAV byte counter would otherwise miss every ranged read.
//
// Wrapping a ResponseWriter hides whatever else it implements, and net/http's
// own writer implements io.ReaderFrom so io.Copy can hand a file straight to
// sendfile. Losing that would push every local-disk read back through userspace
// buffers for the sake of a counter, so ReadFrom and Flush are forwarded
// explicitly. Anything else a caller might type-assert for is not reached on
// this path.
type countingWriter struct {
	http.ResponseWriter
	written int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	return n, err
}

func (w *countingWriter) ReadFrom(r io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(r)
		w.written += n
		return n, err
	}

	n, err := io.Copy(w.ResponseWriter, r)
	w.written += n
	return n, err
}

func (w *countingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
