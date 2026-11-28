package e2e

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
	"github.com/mr-karan/filemonk/internal/web"
)

func TestArchiveAuthorization(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()
	owner := env.CreateUser("archive-owner@test.com", "Owner", true)
	outsider := env.CreateUser("archive-reader@test.com", "Reader", false)
	project := env.CreateProject(owner, "Archive", "archive")
	root := env.GetRootFolder(project)
	sharedFolder := env.CreateFolder(project, owner, "shared", &root.ID)
	otherProject := env.CreateProject(owner, "Other archive", "other-archive")
	otherRoot := env.GetRootFolder(otherProject)
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	member, err := writer.Create("notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := member.Write([]byte("verified member bytes")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	file := env.CreateFile(sharedFolder, owner, "archive.zip", buffer.Bytes())
	outside := env.CreateFile(root, owner, "outside.zip", buffer.Bytes())
	otherFile := env.CreateFile(otherRoot, owner, "other.zip", buffer.Bytes())
	ownerToken := env.GetToken(owner)
	readerToken := env.GetToken(outsider)
	projectURL := "/api/v1/projects/" + project.Slug + "/files/" + file.ID.String() + "/download"
	sharedURL := "/api/v1/shared/files/" + file.ID.String() + "/download"

	server, err := web.NewServer(web.Deps{
		Logger:        slog.New(slog.DiscardHandler),
		BaseURL:       "http://localhost:8080",
		Settings:      env.Settings,
		ProjectRepo:   env.ProjectRepo,
		Tree:          env.Tree,
		Authorizer:    env.Authorizer,
		Authenticator: middleware.NewAuthenticator(env.JWTManager, env.UserRepo, env.PATRepo),
	})
	if err != nil {
		t.Fatal(err)
	}
	router := server.Routes()
	folderPage := func(token string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/shared/folders/"+sharedFolder.ID.String(), nil)
		request.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: token})
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}

	t.Run("project access and file identity remain scoped", func(t *testing.T) {
		env.AssertStatus(env.Request(http.MethodGet, projectURL+"?archive=list", nil, ""), http.StatusUnauthorized)
		env.AssertStatus(env.Request(http.MethodGet, projectURL+"?archive=list", nil, ownerToken), http.StatusOK)
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/projects/"+otherProject.Slug+"/files/"+file.ID.String()+"/download?archive=list", nil, ownerToken), http.StatusNotFound)
	})
	t.Run("grant access is required for both listing and member bytes", func(t *testing.T) {
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/shared/folders/"+sharedFolder.ID.String(), nil, readerToken), http.StatusNotFound)
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/shared/files/"+file.ID.String(), nil, readerToken), http.StatusNotFound)
		env.AssertStatus(env.Request(http.MethodGet, sharedURL+"?archive=list", nil, readerToken), http.StatusNotFound)
		env.AssertStatus(env.Request(http.MethodGet, sharedURL+"?archive=list", nil, ownerToken), http.StatusNotFound)
		env.AssertStatus(folderPage(readerToken), http.StatusNotFound)
		grant := &model.ShareGrant{
			ProjectID: project.ID, ResourceType: model.ResourceTypeFolder, ResourceID: sharedFolder.ID,
			SubjectType: model.ShareSubjectUser, SubjectID: outsider.ID, Role: model.RoleViewer, CreatedBy: owner.ID,
		}
		if err := env.CreateShareGrant(t.Context(), grant); err != nil {
			t.Fatal(err)
		}
		env.AssertStatus(env.Request(http.MethodGet, sharedURL+"?archive=list", nil, readerToken), http.StatusOK)
		env.AssertStatus(folderPage(readerToken), http.StatusOK)
		response := env.Request(http.MethodGet, sharedURL+"?archive=entry&entry=0", nil, readerToken)
		env.AssertStatus(response, http.StatusOK)
		if response.Body.String() != "verified member bytes" {
			t.Fatalf("wrong member: %q", response.Body.String())
		}
		env.AssertStatus(env.Request(http.MethodGet, "/api/v1/shared/files/"+outside.ID.String()+"/download?archive=entry&entry=0", nil, readerToken), http.StatusNotFound)
	})
	type linkRequest struct {
		ResourceType string    `json:"resource_type"`
		ResourceID   uuid.UUID `json:"resource_id"`
		MaxDownloads *int      `json:"max_downloads,omitempty"`
		Password     string    `json:"password,omitempty"`
		AllowUpload  bool      `json:"allow_upload,omitempty"`
	}
	createLink := func(t *testing.T, request linkRequest) string {
		t.Helper()
		response := env.Request(http.MethodPost, "/api/v1/projects/"+project.Slug+"/share-links", request, ownerToken)
		env.AssertStatus(response, http.StatusCreated)
		var result struct {
			Data struct {
				Token string `json:"token"`
			} `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Data.Token == "" {
			t.Fatal("failed to create archive share link")
		}
		return "/api/v1/s/" + result.Data.Token
	}
	t.Run("public folder archives stay inside the shared subtree", func(t *testing.T) {
		link := createLink(t, linkRequest{ResourceType: "folder", ResourceID: sharedFolder.ID})
		env.AssertStatus(env.Request(http.MethodGet, link+"/files/"+file.ID.String()+"/download?archive=list", nil, ""), http.StatusOK)
		for _, denied := range []*model.File{outside, otherFile} {
			env.AssertStatus(env.Request(http.MethodGet, link+"/files/"+denied.ID.String()+"/download?archive=entry&entry=0", nil, ""), http.StatusForbidden)
		}
	})
	t.Run("listing preserves the last download and concurrent member requests cannot exceed it", func(t *testing.T) {
		limit := 1
		link := createLink(t, linkRequest{ResourceType: "file", ResourceID: file.ID, MaxDownloads: &limit}) + "/download"
		env.AssertStatus(env.Request(http.MethodGet, link+"?archive=list", nil, ""), http.StatusOK)
		env.AssertStatus(env.Request(http.MethodGet, link+"?archive=list", nil, ""), http.StatusOK)
		var responses [2]*httptest.ResponseRecorder
		var workers sync.WaitGroup
		for index := range responses {
			workers.Go(func() { responses[index] = env.Request(http.MethodGet, link+"?archive=entry&entry=0", nil, "") })
		}
		workers.Wait()
		statuses := map[int]int{}
		for _, response := range responses {
			statuses[response.Code]++
		}
		if statuses[http.StatusOK] != 1 || statuses[http.StatusNotFound] != 1 {
			t.Fatalf("download limit not enforced: %v", statuses)
		}
		env.AssertStatus(env.Request(http.MethodGet, link+"?archive=list", nil, ""), http.StatusNotFound)
	})
	t.Run("password and write-only links cannot expose archive contents", func(t *testing.T) {
		locked := createLink(t, linkRequest{ResourceType: "file", ResourceID: file.ID, Password: "archive-test-fixture"})
		env.AssertStatus(env.Request(http.MethodGet, locked+"/download?archive=list", nil, ""), http.StatusUnauthorized)
		settings := env.Settings.Get()
		settings.ShareAllowUploadLinks = true
		if err := env.Settings.Save(t.Context(), settings, owner.ID); err != nil {
			t.Fatal(err)
		}
		drop := createLink(t, linkRequest{ResourceType: "folder", ResourceID: sharedFolder.ID, AllowUpload: true})
		env.AssertStatus(env.Request(http.MethodGet, drop+"/files/"+file.ID.String()+"/download?archive=list", nil, ""), http.StatusNotFound)
	})
}
