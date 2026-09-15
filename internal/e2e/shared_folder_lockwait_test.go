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

	// assertBlocked waits until the mutation is observably stuck on the
	// advisory lock.
	//
	// A timer cannot do this. "Nothing came back in 500ms" is also what a
	// goroutine that has not been scheduled yet looks like, and in that case the
	// relocation commits before the mutation reads anything, so even a check
	// hoisted above the lock would see the new tree and refuse. The test would
	// pass while proving nothing. Asking Postgres which backends are waiting
	// removes the guess: the row only appears once a backend has genuinely
	// requested the lock and been refused.
	//
	// Any ungranted lock, not only advisory: a mutation can also be held on a
	// row lock, and that wait is just as real. Tests in this package run one at
	// a time, so an ungranted lock in the database is this one.
	assertBlocked := func(t *testing.T, done <-chan error) {
		t.Helper()

		deadline := time.Now().Add(10 * time.Second)
		for {
			select {
			case err := <-done:
				t.Fatalf("the mutation did not wait for the lock, it returned %v", err)
			default:
			}

			var waiting int
			if err := env.DB.Pool.QueryRow(ctx,
				"SELECT count(*) FROM pg_locks WHERE NOT granted").Scan(&waiting); err != nil {
				t.Fatalf("failed to read pg_locks: %v", err)
			}
			if waiting > 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("no backend ever blocked, so the interleaving never happened")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// awaitResult bounds the wait, so a mutation that never returns fails the
	// test instead of hanging it.
	awaitResult := func(t *testing.T, done <-chan error) error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-time.After(30 * time.Second):
			t.Fatal("the mutation never returned after the lock was released")
			return nil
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

		err := awaitResult(t, done)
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

		err := awaitResult(t, done)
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

		err := awaitResult(t, done)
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

	t.Run("an upload that waited sees its destination leave the grant", func(t *testing.T) {
		// The upload body arrives between the permission check and the write,
		// and the caller decides how long that takes.
		user := env.CreateUser("lockwait-upload@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "ushare", &root.ID)
		outside := env.CreateFolder(project, owner, "uoutside", &root.ID)
		dest := env.CreateFolder(project, owner, "udest", &shared.ID)
		grantEditor(t, user.ID, shared.ID)

		tx := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		record := &model.File{
			ID: repository.NewUUID(), FolderID: dest.ID, Name: "landed.txt",
			SizeBytes: 5, MimeType: "text/plain",
			StorageKey: "k/" + repository.NewUUID().String(), UploadedBy: user.ID,
		}
		check := env.Authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileUpload)
		done := make(chan error, 1)
		go func() {
			done <- env.ProjectRepo.CreateFileWithinQuotaChecked(ctx, project.ID, record, env.FileRepo, check)
		}()

		assertBlocked(t, done)

		relocate(t, tx, dest.ID, outside.ID, outside.Path+"/udest")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err := awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("upload after the wait: got %v, want DeniedError", err)
		}

		files, err := env.FileRepo.ListByFolder(ctx, dest.ID)
		if err != nil {
			t.Fatalf("failed to list destination: %v", err)
		}
		if len(files) != 0 {
			t.Errorf("refused upload still landed: %+v", files)
		}
	})

	t.Run("a folder create that waited sees its parent leave the grant", func(t *testing.T) {
		user := env.CreateUser("lockwait-create@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "cshare", &root.ID)
		outside := env.CreateFolder(project, owner, "coutside", &root.ID)
		parent := env.CreateFolder(project, owner, "cparent", &shared.ID)
		grantEditor(t, user.ID, shared.ID)

		tx := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		child := &model.Folder{ProjectID: project.ID, ParentID: &parent.ID, Name: "child", CreatedBy: user.ID}
		check := env.Authorizer.FolderMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFolderCreate)
		done := make(chan error, 1)
		go func() {
			done <- env.FolderRepo.CreateWithin(ctx, child, check)
		}()

		assertBlocked(t, done)

		relocate(t, tx, parent.ID, outside.ID, outside.Path+"/cparent")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err := awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("create after the wait: got %v, want DeniedError", err)
		}

		kids, err := env.FolderRepo.ListByParent(ctx, project.ID, &parent.ID)
		if err != nil {
			t.Fatalf("failed to list parent: %v", err)
		}
		if len(kids) != 0 {
			t.Errorf("refused create still landed: %+v", kids)
		}
	})

	t.Run("an overwrite that waited sees the file leave the grant", func(t *testing.T) {
		// The object copy or the upload body runs before this transaction, so
		// the window here is as long as the bytes take.
		user := env.CreateUser("lockwait-overwrite@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "oshare", &root.ID)
		outside := env.CreateFolder(project, owner, "ooutside", &root.ID)
		holder := env.CreateFolder(project, owner, "oholder", &shared.ID)
		file := env.CreateFile(holder, owner, "target.txt", []byte("original"))
		grantEditor(t, user.ID, shared.ID)

		current, err := env.FileRepo.GetByID(ctx, file.ID)
		if err != nil || current == nil {
			t.Fatalf("failed to reload file: %v", err)
		}

		tx := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		next := &model.File{StorageKey: "k/" + repository.NewUUID().String(), SizeBytes: 3, MimeType: "text/plain", UploadedBy: user.ID}
		check := env.Authorizer.FileMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileUpload)
		done := make(chan error, 1)
		go func() {
			done <- env.ProjectRepo.ReplaceFileContentWithinQuotaChecked(ctx, project.ID, file.ID, next, current.RevisionID, 3, check)
		}()

		assertBlocked(t, done)

		relocate(t, tx, holder.ID, outside.ID, outside.Path+"/oholder")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err = awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("overwrite after the wait: got %v, want DeniedError", err)
		}

		after, err := env.FileRepo.GetByID(ctx, file.ID)
		if err != nil {
			t.Fatalf("failed to reload file: %v", err)
		}
		if after == nil || after.RevisionID != current.RevisionID {
			t.Errorf("refused overwrite still published a revision: %+v", after)
		}
	})

	t.Run("a file delete blocked on the file row sees a direct move", func(t *testing.T) {
		// The other file cases move the containing folder, which the advisory
		// lock covers. This one moves the file itself, which it does not: the
		// file row lock is what makes that wait, so this is the case that shows
		// the second lock earns its place.
		user := env.CreateUser("lockwait-file-row@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "rowshare", &root.ID)
		outside := env.CreateFolder(project, owner, "rowoutside", &root.ID)
		holder := env.CreateFolder(project, owner, "rowholder", &shared.ID)
		file := env.CreateFile(holder, owner, "moved.txt", []byte("hello"))
		grantEditor(t, user.ID, shared.ID)

		// Hold the file row only, leaving the advisory lock free.
		tx, err := env.DB.Pool.Begin(ctx)
		if err != nil {
			t.Fatalf("failed to begin the blocking transaction: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var held uuid.UUID
		if err := tx.QueryRow(ctx, "SELECT id FROM files WHERE id = $1 FOR UPDATE", file.ID).Scan(&held); err != nil {
			t.Fatalf("failed to lock the file row: %v", err)
		}

		check := env.Authorizer.FileMutationCheck(middleware.PrincipalFromUser(user), authorization.ActionFileDelete)
		done := make(chan error, 1)
		go func() {
			done <- env.TrashRepo.TrashFileChecked(ctx, project.ID, file.ID, user.ID, check)
		}()

		assertBlocked(t, done)

		if _, err := tx.Exec(ctx, "UPDATE files SET folder_id = $1, updated_at = NOW() WHERE id = $2",
			outside.ID, file.ID); err != nil {
			t.Fatalf("failed to move the file: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err = awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("file delete after the row wait: got %v, want DeniedError", err)
		}

		still, err := env.FileRepo.GetByID(ctx, file.ID)
		if err != nil {
			t.Fatalf("failed to reload file: %v", err)
		}
		if still == nil {
			t.Error("refused delete still trashed the moved file")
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

		if err := awaitResult(t, done); !errors.Is(err, handler.ErrFolderIsGrantRoot) {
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
