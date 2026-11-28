package handler

import (
	"archive/zip"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
)

func (h *FolderHandler) DownloadZIP(w http.ResponseWriter, r *http.Request) {
	serveSelectionZIP(w, r, h.operations, middleware.Project(r.Context()), files.ProjectAccess)
}

func (h *SharedHandler) DownloadZIP(w http.ResponseWriter, r *http.Request) {
	serveSelectionZIP(w, r, h.operations, nil, files.SharedAccess)
}

func serveSelectionZIP(w http.ResponseWriter, r *http.Request, operations *files.Operations, project *model.Project, access files.Access) {
	raw := r.URL.Query()["item"]
	if len(raw) == 0 || len(raw) > 200 {
		BadRequest(w, "select between 1 and 200 files or folders")
		return
	}
	seen := make(map[files.ZIPSelection]bool, len(raw))
	selection := make([]files.ZIPSelection, 0, len(raw))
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
	archive, err := operations.SelectionZIP(r.Context(), requestActor(r, access), project, selection)
	if err != nil {
		if access == files.SharedAccess {
			writeSharedReadError(w, err, "failed to prepare ZIP")
		} else {
			writeJSONFileError(w, err, "failed to prepare ZIP")
		}
		return
	}
	serveZIP(w, r, archive)
}

func serveZIP(w http.ResponseWriter, r *http.Request, archive files.ZIP) {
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
	for _, file := range archive.Entries {
		if strings.HasSuffix(file.Path, "/") {
			if writer == nil && !start() {
				return
			}
			if _, err := writer.Create(file.Path); err != nil {
				return
			}
			continue
		}
		reader, err := file.Open(ctx)
		if err != nil {
			if writer == nil {
				InternalError(w, "failed to get file")
			} else {
				slog.WarnContext(ctx, "ZIP download interrupted", "error", err)
			}
			return
		}
		if writer == nil && !start() {
			_ = reader.Close()
			return
		}
		entry, err := writer.Create(file.Path)
		if err == nil {
			_, err = io.Copy(entry, reader)
		}
		_ = reader.Close()
		if err == nil {
			err = file.Record(ctx)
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
