package handler_test

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
)

type unavailableUploadAuthorization struct{ authorization.AccessStore }

func (unavailableUploadAuthorization) ResolveEffectiveAccess(context.Context, uuid.UUID, uuid.UUID, authorization.ResourceKind, *uuid.UUID) (authorization.EffectiveAccess, error) {
	return authorization.EffectiveAccess{}, errors.New("database read failed")
}

func TestUploadReplacementAdmissionReportsAuthorizationFailure(t *testing.T) {
	env := handlerTestEnv(t)
	owner := env.CreateUser("replace-owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Replacement", "replace-test")
	file := env.CreateFile(env.GetRootFolder(project), owner, "report.txt", []byte("original"))

	logger := slog.New(slog.DiscardHandler)
	authorizer := authorization.NewEvaluator(unavailableUploadAuthorization{}, env.AuthorizationRepo)
	limits := service.NewLimitsService(env.ProjectRepo, env.Tree, env.Settings, logger)
	operations := files.New(files.Dependencies{Tree: env.Tree, Authorizer: authorizer, Settings: env.Settings, Limits: limits})
	upload := handler.NewUploadHandler(files.NewUploadSessions(operations, env.UploadRepo, 0, logger))

	encode := base64.StdEncoding.EncodeToString
	ctx := middleware.WithProject(middleware.WithUser(t.Context(), owner), project)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	req.Header.Set("Upload-Length", "1")
	req.Header.Set("Upload-Metadata", "filename "+encode([]byte(file.Name))+
		",conflict_policy "+encode([]byte("replace"))+
		",replace_file_id "+encode([]byte(file.ID.String()))+
		",expected_revision_id "+encode([]byte(file.RevisionID.String())))
	w := httptest.NewRecorder()
	upload.Create(w, req)
	env.AssertStatus(w, http.StatusInternalServerError)
}

func TestUploadCleanupRunsWithoutNewUploads(t *testing.T) {
	env := handlerTestEnv(t)
	owner := env.CreateUser("cleanup-owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Cleanup", "cleanup-test")
	request := tusRequests(env, project.Slug, env.GetToken(owner))
	completed := request(http.MethodPost, "", "filename ZG9uZS50eHQ=", "0", "")
	env.AssertStatus(completed, http.StatusCreated)
	incomplete := request(http.MethodPost, "", "filename c3RhZ2VkLnR4dA==", "3", "")
	env.AssertStatus(incomplete, http.StatusCreated)
	location := incomplete.Header().Get("Location")
	env.AssertStatus(request(http.MethodPatch, location, "", "", "ab"), http.StatusNoContent)
	uploadID, receiptID := path.Base(location), path.Base(completed.Header().Get("Location"))
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE incomplete_uploads SET updated_at = now() - interval '2 days' WHERE id = $1", uploadID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.Pool.Exec(t.Context(), "UPDATE upload_receipts SET completed_at = now() - interval '8 days' WHERE id = $1", receiptID); err != nil {
		t.Fatal(err)
	}

	const jobID = "upload_cleanup"
	if err := env.JobRunner.RunNow(t.Context(), jobID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		runs, _, err := repository.NewJobRepository(env.DB.Pool).GetJobRuns(t.Context(), jobID, 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) > 0 && runs[0].FinishedAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("upload cleanup did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}

	var sessions, receipts, blocks int
	if err := env.DB.Pool.QueryRow(t.Context(), `SELECT
		(SELECT count(*) FROM incomplete_uploads WHERE id = $1),
		(SELECT count(*) FROM upload_receipts WHERE id = $2),
		(SELECT count(*) FROM upload_blocks WHERE upload_id = $1)`, uploadID, receiptID).Scan(&sessions, &receipts, &blocks); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 || receipts != 0 || blocks != 0 {
		t.Errorf("expired sessions, receipts, and blocks remaining = %d, %d, %d", sessions, receipts, blocks)
	}
}

func TestUploadCancellationCountsOnlyDeletedSessions(t *testing.T) {
	testutil.Serial(t) // reads process-wide metrics
	env := handlerTestEnv(t)
	owner := env.CreateUser("discard-owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Discard", "discard-test")
	request := tusRequests(env, project.Slug, env.GetToken(owner))
	canceled := metrics.UploadOperations.WithLabelValues("tus", "canceled")
	before := canceled.Get()
	created := request(http.MethodPost, "", "filename cmV0cnkudHh0", "1", "")
	env.AssertStatus(created, http.StatusCreated)
	location := created.Header().Get("Location")
	if _, err := env.DB.Pool.Exec(t.Context(), `
		CREATE FUNCTION fail_upload_discard() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'discard failed'; END;
		$$;
		CREATE TRIGGER fail_upload_discard BEFORE DELETE ON incomplete_uploads
		FOR EACH ROW EXECUTE FUNCTION fail_upload_discard();
	`); err != nil {
		t.Fatal(err)
	}
	removeFailure := func() {
		t.Helper()
		if _, err := env.DB.Pool.Exec(t.Context(), "DROP FUNCTION IF EXISTS fail_upload_discard() CASCADE"); err != nil {
			t.Error(err)
		}
	}
	defer removeFailure()

	env.AssertStatus(request(http.MethodDelete, location, "", "", ""), http.StatusNoContent)
	env.AssertStatus(request(http.MethodHead, location, "", "", ""), http.StatusOK)
	if delta := canceled.Get() - before; delta != 0 {
		t.Errorf("cancellation counter after failed delete = +%d, want 0", delta)
	}
	removeFailure()
	env.AssertStatus(request(http.MethodDelete, location, "", "", ""), http.StatusNoContent)
	env.AssertStatus(request(http.MethodHead, location, "", "", ""), http.StatusNotFound)
	if delta := canceled.Get() - before; delta != 1 {
		t.Errorf("cancellation counter after deleting the session = +%d, want 1", delta)
	}
}
