package e2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/handler"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/testutil"
)

// TestSharedFolderMutationsWaitThenRecheck forces the interleaving the other
// tests only approximate.
//
// Those tests arrange the end state and then call the mutation, which passes
// whether the check runs before or after the lock is taken. This one holds the
// project advisory lock, starts the mutation so it blocks on that lock, changes
// the tree while it waits, and only then lets it through. A check hoisted above
// the lock acquisition would read the old tree and allow the write, so this is
// the case that pins the ordering rather than assuming it.
//
// READ COMMITTED is what makes it work: each statement after the lock is
// granted sees the committed change, so the guard reads the tree the owner left.
func TestSharedFolderMutationsWaitThenRecheck(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("lockwait-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Lock Wait", "lock-wait")
	root := env.GetRootFolder(project)

	grantEditor := func(t *testing.T, userID, folderID uuid.UUID) {
		t.Helper()
		if err := env.ShareGrantRepo.Create(ctx, &model.ShareGrant{
			ProjectID:    project.ID,
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   folderID,
			SubjectType:  model.ShareSubjectUser,
			SubjectID:    userID,
			Role:         model.RoleEditor,
			CreatedBy:    owner.ID,
		}); err != nil {
			t.Fatalf("failed to create grant: %v", err)
		}
	}

	// holdLock opens a transaction and takes the same advisory lock every
	// folder mutation takes, so anything that tries to mutate blocks until the
	// returned commit runs.
	holdLock := func(t *testing.T) pgx.Tx {
		t.Helper()
		tx, err := env.DB.Pool.Begin(ctx)
		if err != nil {
			t.Fatalf("failed to begin the blocking transaction: %v", err)
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, hashtext($2::text))",
			repository.AdvisoryLockFolderMutation, project.ID.String()); err != nil {
			t.Fatalf("failed to take the advisory lock: %v", err)
		}
		return tx
	}

	// relocate moves a folder with plain SQL, because it runs inside the
	// transaction already holding the lock that the repository would try to
	// take for itself.
	relocate := func(t *testing.T, tx pgx.Tx, folderID, newParentID uuid.UUID, newPath string) {
		t.Helper()
		if _, err := tx.Exec(ctx,
			"UPDATE folders SET parent_id = $1, path = $2, updated_at = NOW() WHERE id = $3",
			newParentID, newPath, folderID); err != nil {
			t.Fatalf("failed to relocate inside the held transaction: %v", err)
		}
	}

	// assertBlocked fails if the mutation completed while the lock was held,
	// which would mean it never waited and the rest of the test proves nothing.
	assertBlocked := func(t *testing.T, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			t.Fatalf("the mutation did not wait for the lock, it returned %v", err)
		case <-time.After(500 * time.Millisecond):
		}
	}

	t.Run("a rename that waited sees the folder leave the grant", func(t *testing.T) {
		user := env.CreateUser("lockwait-rename@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "rshare", &root.ID)
		outside := env.CreateFolder(project, owner, "routside", &root.ID)
		target := env.CreateFolder(project, owner, "rtarget", &shared.ID)
		grantEditor(t, user.ID, shared.ID)

		tx := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		check := env.Authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFolderRename)
		done := make(chan error, 1)
		go func() {
			_, _, err := env.FolderRepo.RenameWithin(ctx, project.ID, target.ID, "changed", check)
			done <- err
		}()

		assertBlocked(t, done)

		// The owner moves it out of the share while the rename waits.
		relocate(t, tx, target.ID, outside.ID, outside.Path+"/rtarget")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err := <-done
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("rename after the wait: got %v, want DeniedError", err)
		}

		after, err := env.FolderRepo.GetByID(ctx, target.ID)
		if err != nil {
			t.Fatalf("failed to reload target: %v", err)
		}
		if after == nil || after.Name != "rtarget" {
			t.Errorf("refused rename still wrote: %+v", after)
		}
	})

	t.Run("a file rename that waited sees the file leave the grant", func(t *testing.T) {
		// A file leaves a grant's reach when its folder moves, without its own
		// row being touched, which is why the folder advisory lock matters here
		// and not only the file row lock.
		user := env.CreateUser("lockwait-file-rename@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "fshare", &root.ID)
		outside := env.CreateFolder(project, owner, "foutside", &root.ID)
		holder := env.CreateFolder(project, owner, "fholder", &shared.ID)
		file := env.CreateFile(holder, owner, "report.txt", []byte("hello"))
		grantEditor(t, user.ID, shared.ID)

		tx := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		check := env.Authorizer.FileMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileRename)
		done := make(chan error, 1)
		go func() {
			_, err := env.FileRepo.RenameWithin(ctx, project.ID, file.ID, "renamed.txt", check)
			done <- err
		}()

		assertBlocked(t, done)

		relocate(t, tx, holder.ID, outside.ID, outside.Path+"/fholder")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err := <-done
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("file rename after the wait: got %v, want DeniedError", err)
		}

		after, err := env.FileRepo.GetByID(ctx, file.ID)
		if err != nil {
			t.Fatalf("failed to reload file: %v", err)
		}
		if after == nil || after.Name != "report.txt" {
			t.Errorf("refused rename still wrote: %+v", after)
		}
	})

	t.Run("a file delete that waited sees the file leave the grant", func(t *testing.T) {
		user := env.CreateUser("lockwait-file-delete@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "fdshare", &root.ID)
		outside := env.CreateFolder(project, owner, "fdoutside", &root.ID)
		holder := env.CreateFolder(project, owner, "fdholder", &shared.ID)
		file := env.CreateFile(holder, owner, "secret.txt", []byte("hello"))
		grantEditor(t, user.ID, shared.ID)

		tx := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		check := env.Authorizer.FileMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileDelete)
		done := make(chan error, 1)
		go func() {
			done <- env.TrashRepo.TrashFileChecked(ctx, project.ID, file.ID, user.ID, check)
		}()

		assertBlocked(t, done)

		relocate(t, tx, holder.ID, outside.ID, outside.Path+"/fdholder")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err := <-done
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("file delete after the wait: got %v, want DeniedError", err)
		}

		still, err := env.FileRepo.GetByID(ctx, file.ID)
		if err != nil {
			t.Fatalf("failed to reload file: %v", err)
		}
		if still == nil {
			t.Error("refused delete still trashed the file that had left the share")
		}
	})

	t.Run("a delete that waited sees a grant root move into the subtree", func(t *testing.T) {
		user := env.CreateUser("lockwait-delete@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "dshare2", &root.ID)
		container := env.CreateFolder(project, owner, "dcontainer", &shared.ID)
		protected := env.CreateFolder(project, owner, "dprotected", &shared.ID)
		grantEditor(t, user.ID, shared.ID)
		grantEditor(t, user.ID, protected.ID)

		tx := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		done := make(chan error, 1)
		go func() {
			done <- env.TrashRepo.TrashFolderChecked(ctx, project.ID, container.ID, user.ID,
				handler.FolderDeleteCheck(env.Authorizer, user))
		}()

		assertBlocked(t, done)

		// The separately granted folder moves into the target while the delete
		// waits, so a guard that already looked found nothing there.
		relocate(t, tx, protected.ID, container.ID, container.Path+"/dprotected")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		if err := <-done; !errors.Is(err, handler.ErrFolderIsGrantRoot) {
			t.Fatalf("delete after the wait: got %v, want ErrFolderIsGrantRoot", err)
		}

		for _, f := range []*model.Folder{container, protected} {
			still, err := env.FolderRepo.GetByID(ctx, f.ID)
			if err != nil {
				t.Fatalf("failed to reload %s: %v", f.Name, err)
			}
			if still == nil {
				t.Errorf("refused delete still trashed %s", f.Name)
			}
		}
	})
}
