package agent

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/httpx"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// TransferPath serves the links that carry file contents outside the model's
// context.
const TransferPath = middleware.MCPPath + "/files/{ticket}"

const linkLifetime = 5 * time.Minute

// ticket says what one link may do. It names the access token that asked for
// it: when the token or the user's access ends, so does the link.
type ticket struct {
	Upload  bool      `json:"u,omitempty"`
	Expires int64     `json:"e"`
	Token   uuid.UUID `json:"t"`
	Client  string    `json:"c,omitempty"`
	File    uuid.UUID `json:"f,omitzero"`
	// Revision is an older version to download, or the version to replace.
	Revision uuid.UUID `json:"r,omitzero"`
	Folder   uuid.UUID `json:"d,omitzero"`
	Name     string    `json:"n,omitempty"`
}

func linkKey(secret string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("filemonk agent transfer link"))
	return mac.Sum(nil)
}

func (s *Server) sign(payload []byte) []byte {
	mac := hmac.New(sha256.New, s.linkKey)
	mac.Write(payload)
	return mac.Sum(nil)
}

// link builds a URL whose secret part has only base64url characters, because
// the request log hides those.
func (s *session) link(t ticket) (string, error) {
	t.Token, t.Client, t.Expires = s.token, s.facts.Client, time.Now().Add(linkLifetime).Unix()
	payload, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return s.baseURL + middleware.MCPPath + "/files/" + base64.RawURLEncoding.EncodeToString(append(s.sign(payload), payload...)), nil
}

func (s *Server) readTicket(raw string) (t ticket, ok bool) {
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(data) <= sha256.Size {
		return t, false
	}
	signature, payload := data[:sha256.Size], data[sha256.Size:]
	if !hmac.Equal(signature, s.sign(payload)) || json.Unmarshal(payload, &t) != nil {
		return t, false
	}
	return t, time.Now().Unix() < t.Expires
}

func (s *session) downloadLink(at *place, revision uuid.UUID) (string, error) {
	return s.link(ticket{File: at.File.ID, Revision: revision})
}

func (s *session) uploadLink(at *spot) (string, error) {
	t := ticket{Upload: true, Folder: at.parent.ID, Name: at.name}
	if at.existing.File != nil {
		t.File, t.Revision = at.existing.File.ID, at.existing.File.RevisionID
	}
	return s.link(t)
}

// admit checks a link and signs in the owner of its token.
func (s *Server) admit(w http.ResponseWriter, r *http.Request, upload bool) (*session, ticket, bool) {
	w.Header().Set("Cache-Control", "no-store")
	t, ok := s.readTicket(chi.URLParam(r, "ticket"))
	if !ok || t.Upload != upload {
		httpx.Error(w, http.StatusNotFound, "this link is not valid or has expired")
		return nil, t, false
	}
	ctx, err := s.Auth.ResumeAgent(r.Context(), t.Token)
	if errors.Is(err, middleware.ErrTokenUnusable) {
		httpx.Error(w, http.StatusNotFound, "this link is not valid or has expired")
		return nil, t, false
	}
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return nil, t, false
	}
	if !s.Calls.Allow(t.Token.String()) {
		httpx.Error(w, http.StatusTooManyRequests, "too many calls; wait a minute")
		return nil, t, false
	}
	sess := s.sessionFor(ctx, r)
	sess.facts.Client = t.Client
	return sess, t, true
}

func writeTransferError(w http.ResponseWriter, err error) {
	if message, ok := errors.AsType[refusal](err); ok {
		httpx.Error(w, http.StatusNotFound, message.Error())
		return
	}
	handler.WriteFileError(w, err, "failed to transfer the file")
}

func (s *Server) Download(w http.ResponseWriter, r *http.Request) {
	sess, t, ok := s.admit(w, r, false)
	if !ok {
		return
	}
	download, err := sess.ticketDownload(r.Context(), t)
	if err != nil {
		writeTransferError(w, err)
		return
	}
	handler.ServeDownload(w, r, download)
}

func (s *session) ticketDownload(ctx context.Context, t ticket) (*files.Download, error) {
	at, err := s.open(ctx, fileRef+t.File.String())
	if err != nil {
		return nil, err
	}
	version := ""
	if t.Revision != uuid.Nil {
		version = t.Revision.String()
	}
	download, _, err := s.download(ctx, at, version)
	return download, err
}

func (s *Server) Upload(w http.ResponseWriter, r *http.Request) {
	sess, t, ok := s.admit(w, r, true)
	if !ok {
		return
	}
	if sess.scope.ReadOnly {
		httpx.Error(w, http.StatusForbidden, "token is read-only")
		return
	}
	if r.ContentLength < 0 {
		httpx.Error(w, http.StatusLengthRequired, "send a Content-Length header")
		return
	}
	at, err := sess.ticketSpot(r.Context(), t)
	if err != nil {
		writeTransferError(w, err)
		return
	}
	file, err := sess.put(r.Context(), at, files.Upload{Size: r.ContentLength, Body: r.Body})
	handler.CountUpload(r, "mcp", file, err)
	if err != nil {
		writeTransferError(w, err)
		return
	}
	status := http.StatusCreated
	if at.existing.File != nil {
		status = http.StatusOK
	}
	httpx.JSON(w, status, writeOut{File: new(sess.fileEntry(at.actor, at.project, file, at.parent.Path, true)), Replaced: at.existing.File != nil})
}

// ticketSpot finds the destination again. A new file fails when the name has
// been taken since, and a replacement when the file has changed.
func (s *session) ticketSpot(ctx context.Context, t ticket) (*spot, error) {
	folder, err := s.open(ctx, folderRef+t.Folder.String())
	if err != nil {
		return nil, err
	}
	at := &spot{
		project: folder.project, actor: folder.actor, parent: folder.Folder, name: t.Name,
		existing: &service.ResolveResult{Kind: service.ResourceNotFound},
	}
	if t.File == uuid.Nil {
		return at, nil
	}
	file, err := s.Tree.GetProjectFile(ctx, t.File, folder.project.ID)
	if err != nil {
		return nil, err
	}
	if file == nil || file.RevisionID != t.Revision || file.FolderID != t.Folder || file.Name != t.Name {
		return nil, repository.ErrRevisionConflict
	}
	at.existing = &service.ResolveResult{Kind: service.ResourceFile, File: file, Parent: folder.Folder}
	return at, nil
}
