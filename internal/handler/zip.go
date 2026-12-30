package handler

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	maxZIPDownloads      = 3
	zipRetryAfterSeconds = 10
)

var (
	errZIPPreparationTimeout = errors.New("preparing the ZIP took longer than 10 seconds")
	errZIPDownloads          = fmt.Errorf("%d ZIP downloads are already running; try again when one finishes", maxZIPDownloads)

	// One set for all routes, so a person cannot get more by mixing project and
	// shared files.
	zipDownloads = ratelimit.NewSlots(maxZIPDownloads)
)

type ZIPErrorRenderer func(w http.ResponseWriter, r *http.Request, status int, message, backURL string)

func SelectionZIP(operations *files.Operations, access files.Access, renderError ZIPErrorRenderer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		serveSelectionZIP(w, r, operations, access, renderError)
	}
}

func serveSelectionZIP(w http.ResponseWriter, r *http.Request, operations *files.Operations, access files.Access, renderError ZIPErrorRenderer) {
	var project *model.Project
	backURL := "/shared"
	if access == files.ProjectAccess {
		project = middleware.Project(r.Context())
		backURL = "/p/" + project.Slug
	}

	raw, paths := r.URL.Query()["item"], r.URL.Query()["path"]
	if access != files.ProjectAccess && len(paths) > 0 {
		BadRequest(w, "path needs a project; send item")
		return
	}
	if count := len(raw) + len(paths); count == 0 || count > 200 {
		BadRequest(w, "select between 1 and 200 files or folders")
		return
	}
	actor := requestActor(r, access)
	seen := make(map[files.ZIPSelection]bool, len(raw)+len(paths))
	selection := make([]files.ZIPSelection, 0, len(raw)+len(paths))
	for _, rawPath := range paths {
		kind, id, err := findResource(r, operations, project, rawPath)
		if err != nil {
			writeJSONFileError(w, err, "failed to prepare ZIP")
			return
		}
		item := files.ZIPSelection{Kind: kind, ID: id}
		if !seen[item] {
			selection = append(selection, item)
			seen[item] = true
		}
	}
	for _, value := range raw {
		kind, idText, _ := strings.Cut(value, ":")
		id, err := uuid.Parse(idText)
		item := files.ZIPSelection{Kind: model.ResourceType(kind), ID: id}
		if err != nil || (item.Kind != model.ResourceTypeFile && item.Kind != model.ResourceTypeFolder) {
			BadRequest(w, "invalid ZIP item")
			return
		}
		if !seen[item] {
			selection = append(selection, item)
			seen[item] = true
		}
	}
	if err := serveZIP(w, r, "user:"+actor.Principal.ID.String(), func(ctx context.Context) (files.ZIP, error) {
		return operations.SelectionZIP(ctx, actor, project, selection)
	}); err != nil {
		if writeZIPErrorPage(w, r, err, renderError, backURL) {
			return
		}
		if access == files.SharedAccess {
			writeSharedReadError(w, err, "failed to prepare ZIP")
		} else {
			writeJSONFileError(w, err, "failed to prepare ZIP")
		}
	}
}

func writeZIPErrorPage(w http.ResponseWriter, r *http.Request, err error, render ZIPErrorRenderer, backURL string) bool {
	reply := classifyFileError(err)
	switch reply.status {
	case http.StatusTooManyRequests:
		w.Header().Set("Retry-After", strconv.Itoa(zipRetryAfterSeconds))
	case http.StatusUnprocessableEntity:
	default:
		return false
	}
	w.Header().Add("Vary", "Accept, Sec-Fetch-Mode")
	if render == nil || (r.Header.Get("Sec-Fetch-Mode") != "navigate" && !prefersZIPErrorHTML(r.Header.Values("Accept"))) {
		return false
	}
	render(w, r, reply.status, reply.message, backURL)
	return true
}

func prefersZIPErrorHTML(headers []string) bool {
	var html, json, application, wildcard float64 = -1, -1, -1, -1
	for _, value := range strings.Split(strings.Join(headers, ","), ",") {
		mediaType, params, err := mime.ParseMediaType(value)
		if err != nil {
			continue
		}
		quality := 1.0
		if raw, ok := params["q"]; ok {
			q, err := strconv.ParseFloat(raw, 64)
			if err != nil || !(q >= 0 && q <= 1) {
				continue
			}
			quality = q
		}
		switch mediaType {
		case "text/html":
			html = max(html, quality)
		case "application/json":
			json = max(json, quality)
		case "application/*":
			application = max(application, quality)
		case "*/*":
			wildcard = max(wildcard, quality)
		}
	}
	if json >= 0 {
		return html > 0 && html > json
	}
	if application >= 0 {
		return html > 0 && html >= application
	}
	return html > 0 && html >= wildcard
}

func prepareZIP(ctx context.Context, build func(context.Context) (files.ZIP, error)) (files.ZIP, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, 10*time.Second, errZIPPreparationTimeout)
	defer cancel()
	archive, err := build(ctx)
	if cause := context.Cause(ctx); cause != nil {
		return files.ZIP{}, cause
	}
	return archive, err
}

// serveZIP returns an error only when it has not answered the request.
func serveZIP(w http.ResponseWriter, r *http.Request, caller string, build func(context.Context) (files.ZIP, error)) error {
	if !zipDownloads.Acquire(caller) {
		return errZIPDownloads
	}
	defer zipDownloads.Release(caller)
	archive, err := prepareZIP(r.Context(), build)
	if err != nil {
		return err
	}
	writeZIP(w, r, archive)
	return nil
}

func writeZIP(w http.ResponseWriter, r *http.Request, archive files.ZIP) {
	ctx := r.Context()
	var writer *zip.Writer
	start := func() bool {
		if archive.Record != nil && !writeDownloadRecordError(w, r, archive.Record(ctx)) {
			return false
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", storage.AttachmentDisposition(archive.Name))
		writer = zip.NewWriter(w)
		return true
	}
	reader := archive.Reader(ctx)
	defer reader.Close()
	for i, file := range archive.Entries {
		if strings.HasSuffix(file.Path, "/") {
			if writer == nil && !start() {
				return
			}
			if _, err := writer.Create(file.Path); err != nil {
				return
			}
			continue
		}
		content, err := reader.Open(i)
		if err != nil {
			if writer == nil {
				InternalError(w, "failed to get file")
			} else {
				slog.WarnContext(ctx, "ZIP download interrupted", "error", err)
			}
			return
		}
		if writer == nil && !start() {
			_ = content.Close()
			return
		}
		entry, err := writer.Create(file.Path)
		if err == nil {
			_, err = io.Copy(entry, content)
		}
		_ = content.Close()
		if err == nil {
			err = file.Record(ctx, len(archive.Entries))
		}
		if err != nil {
			slog.WarnContext(ctx, "ZIP download interrupted", "error", err)
			return
		}
	}
	if writer != nil || start() {
		if err := writer.Close(); err != nil {
			slog.WarnContext(ctx, "ZIP download interrupted", "error", err)
		}
	}
}
