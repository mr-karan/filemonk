package e2e

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/files"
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
// replacementKey registers a new object in the deletion queue and returns its
// key, which is what the handlers do before writing the bytes: publication
// claims the object back out of that queue, and a key that was never queued
// fails the claim. Without this a test would fail at the claim rather than at
// whatever it meant to exercise.
func replacementKey(t *testing.T, env *testutil.TestEnv, project *model.Project) string {
	t.Helper()
	key := "k/" + repository.NewUUID().String()
	if err := env.ObjectDeletionRepo.Enqueue(context.Background(), project.StorageBackend, []string{key}); err != nil {
		t.Fatalf("failed to register the replacement object: %v", err)
	}
	return key
}

// overwriteCheck is the pair an overwrite needs, as the handlers build it.
func overwriteCheck(env *testutil.TestEnv, user *model.User) authorization.FileMutationCheck {
	principal := authorization.PrincipalFromUser(user)
	return authorization.AllFileMutationChecks(
		env.Authorizer.FileMutationCheck(principal, authorization.ActionFileUpload),
		env.Authorizer.FileMutationCheck(principal, authorization.ActionFileDelete),
	)
}

// backendPID reports which server process a transaction is running on, so a
// test can ask Postgres who is waiting on it rather than guess from a clock.
func backendPID(t *testing.T, tx pgx.Tx) int32 {
	t.Helper()
	var pid int32
	if err := tx.QueryRow(context.Background(), "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatalf("failed to read the backend pid: %v", err)
	}
	return pid
}

func TestSharedFolderMutationsWaitThenRecheck(t *testing.T) {
	env := testutil.NewTestEnv(t)
	defer env.Close()

	ctx := context.Background()

	owner := env.CreateUser("lockwait-owner@test.com", "Owner", true)
	project := env.CreateProject(owner, "Lock Wait", "lock-wait")
	root := env.GetRootFolder(project)

	grantEditor := func(t *testing.T, userID, folderID uuid.UUID) {
		t.Helper()
		if err := env.CreateShareGrant(ctx, &model.ShareGrant{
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
	holdLock := func(t *testing.T) (pgx.Tx, int32) {
		t.Helper()
		tx, err := env.DB.Pool.Begin(ctx)
		if err != nil {
			t.Fatalf("failed to begin the blocking transaction: %v", err)
		}
		if err := repository.LockProjectMutation(ctx, tx, project.ID); err != nil {
			t.Fatalf("failed to take the advisory lock: %v", err)
		}
		return tx, backendPID(t, tx)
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

	// assertBlocked waits until something is observably blocked *by the
	// blocker*, identified by its backend pid.
	//
	// Two weaker predicates do not work. A timer cannot tell a blocked mutation
	// from a goroutine that has not been scheduled yet, and in the second case
	// the relocation commits first, so even a check wrongly hoisted above the
	// lock would see the new tree and refuse: the test would pass while proving
	// nothing. Counting any ungranted lock is not much better, because the test
	// harness itself takes pg_advisory_lock to serialize test binaries against
	// this database, so a second binary waiting on that would satisfy it.
	//
	// pg_blocking_pids names the actual dependency, which is the thing being
	// asserted.
	assertBlocked := func(t *testing.T, done <-chan error, blockerPID int32) {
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
				"SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))",
				blockerPID).Scan(&waiting); err != nil {
				t.Fatalf("failed to read pg_blocking_pids: %v", err)
			}
			if waiting > 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("nothing ever blocked on the held lock, so the interleaving never happened")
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

	t.Run("restore clears the TTL that expired while waiting", func(t *testing.T) {
		for _, kind := range []string{"file", "folder"} {
			t.Run(kind, func(t *testing.T) {
				folder := env.CreateFolder(project, owner, "restore-"+kind, &root.ID)
				file := env.CreateFile(folder, owner, "restore.txt", []byte("content"))
				id := file.ID
				var trashErr error
				if kind == "folder" {
					id = folder.ID
					trashErr = env.Tree.TrashFolder(ctx, project.ID, id, owner.ID, testutil.AllowFolderMutation, nil)
				} else {
					trashErr = env.Tree.TrashFile(ctx, project.ID, id, owner.ID, testutil.AllowFileMutation, nil)
				}
				if trashErr != nil {
					t.Fatal(trashErr)
				}

				tx, blockerPID := holdLock(t)
				defer func() { _ = tx.Rollback(ctx) }()
				done := make(chan error, 1)
				go func() {
					_, err := env.Tree.RestoreTrashEntry(ctx, project.ID, id, model.ResourceType(kind), nil, testutil.AllowProjectMutation, nil)
					done <- err
				}()
				assertBlocked(t, done, blockerPID)

				// Give the file a deadline after the restore transaction began
				// and before it can issue the restore statement.
				if _, err := tx.Exec(ctx, "UPDATE files SET expires_at = clock_timestamp() WHERE id = $1", file.ID); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := awaitResult(t, done); err != nil {
					t.Fatal(err)
				}
				var expiresAt *time.Time
				var deleted bool
				if err := env.DB.Pool.QueryRow(ctx, "SELECT expires_at, deleted_at IS NOT NULL FROM files WHERE id = $1", file.ID).Scan(&expiresAt, &deleted); err != nil {
					t.Fatal(err)
				}
				if deleted {
					t.Fatal("restore left the file in the trash")
				}
				if expiresAt != nil {
					t.Fatalf("restored file retained expired TTL %v", *expiresAt)
				}
			})
		}
	})

	t.Run("a rename that waited sees the folder leave the grant", func(t *testing.T) {
		user := env.CreateUser("lockwait-rename@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "rshare", &root.ID)
		outside := env.CreateFolder(project, owner, "routside", &root.ID)
		target := env.CreateFolder(project, owner, "rtarget", &shared.ID)
		grantEditor(t, user.ID, shared.ID)

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		check := env.Authorizer.FolderMutationCheck(authorization.PrincipalFromUser(user), authorization.ActionFolderRename)
		done := make(chan error, 1)
		go func() {
			_, err := env.RenameFolder(ctx, project.ID, target.ID, "changed", check)
			done <- err
		}()

		assertBlocked(t, done, blockerPID)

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

		after, err := env.Tree.GetFolder(ctx, target.ID)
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

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		check := env.Authorizer.FileMutationCheck(authorization.PrincipalFromUser(user), authorization.ActionFileRename)
		done := make(chan error, 1)
		go func() {
			err := env.RenameFile(ctx, project.ID, file.ID, "renamed.txt", check)
			done <- err
		}()

		assertBlocked(t, done, blockerPID)

		relocate(t, tx, holder.ID, outside.ID, outside.Path+"/fholder")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err := awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("file rename after the wait: got %v, want DeniedError", err)
		}

		after, err := env.Tree.GetFile(ctx, file.ID)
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

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		check := env.Authorizer.FileMutationCheck(authorization.PrincipalFromUser(user), authorization.ActionFileDelete)
		done := make(chan error, 1)
		go func() {
			done <- env.Tree.TrashFile(ctx, project.ID, file.ID, user.ID, check, nil)
		}()

		assertBlocked(t, done, blockerPID)

		relocate(t, tx, holder.ID, outside.ID, outside.Path+"/fdholder")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err := awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("file delete after the wait: got %v, want DeniedError", err)
		}

		still, err := env.Tree.GetFile(ctx, file.ID)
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

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		record := &model.File{
			ID: repository.NewUUID(), FolderID: dest.ID, Name: "landed.txt",
			SizeBytes: 5, MimeType: "text/plain",
			StorageKey: "k/" + repository.NewUUID().String(), UploadedBy: user.ID,
		}
		check := env.Authorizer.FolderMutationCheck(authorization.PrincipalFromUser(user), authorization.ActionFileUpload)
		done := make(chan error, 1)
		go func() {
			done <- env.Tree.CreateFileWithinQuota(ctx, project.ID, record, check)
		}()

		assertBlocked(t, done, blockerPID)

		relocate(t, tx, dest.ID, outside.ID, outside.Path+"/udest")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err := awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("upload after the wait: got %v, want DeniedError", err)
		}

		files, err := env.Tree.ListByFolder(ctx, dest.ID)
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

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		child := &model.Folder{ProjectID: project.ID, ParentID: &parent.ID, Name: "child", CreatedBy: user.ID}
		check := env.Authorizer.FolderMutationCheck(authorization.PrincipalFromUser(user), authorization.ActionFolderCreate)
		done := make(chan error, 1)
		go func() {
			done <- env.Tree.CreateFolder(ctx, child, check, nil)
		}()

		assertBlocked(t, done, blockerPID)

		relocate(t, tx, parent.ID, outside.ID, outside.Path+"/cparent")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err := awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("create after the wait: got %v, want DeniedError", err)
		}

		kids, err := env.Tree.ListByParent(ctx, project.ID, &parent.ID)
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

		current, err := env.Tree.GetFile(ctx, file.ID)
		if err != nil || current == nil {
			t.Fatalf("failed to reload file: %v", err)
		}

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		next := &model.File{StorageKey: replacementKey(t, env, project), SizeBytes: 3, MimeType: "text/plain", UploadedBy: user.ID}
		check := overwriteCheck(env, user)
		done := make(chan error, 1)
		go func() {
			done <- env.Tree.ReplaceFileContentWithinQuota(ctx, project.ID, file.ID, next, current.RevisionID, 3, check, model.RequestFacts{}, nil)
		}()

		assertBlocked(t, done, blockerPID)

		relocate(t, tx, holder.ID, outside.ID, outside.Path+"/oholder")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err = awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("overwrite after the wait: got %v, want DeniedError", err)
		}

		after, err := env.Tree.GetFile(ctx, file.ID)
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
		blockerPID := backendPID(t, tx)
		var held uuid.UUID
		if err := tx.QueryRow(ctx, "SELECT id FROM files WHERE id = $1 FOR UPDATE", file.ID).Scan(&held); err != nil {
			t.Fatalf("failed to lock the file row: %v", err)
		}

		check := env.Authorizer.FileMutationCheck(authorization.PrincipalFromUser(user), authorization.ActionFileDelete)
		done := make(chan error, 1)
		go func() {
			done <- env.Tree.TrashFile(ctx, project.ID, file.ID, user.ID, check, nil)
		}()

		assertBlocked(t, done, blockerPID)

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

		still, err := env.Tree.GetFile(ctx, file.ID)
		if err != nil {
			t.Fatalf("failed to reload file: %v", err)
		}
		if still == nil {
			t.Error("refused delete still trashed the moved file")
		}
	})

	t.Run("an anonymous drop that waited sees its link revoked", func(t *testing.T) {
		// An anonymous upload has no principal to re-authorize, so the link is
		// the authority and it is what gets looked at again. The body is the
		// window, and the uploader controls how long it lasts.
		settings := env.Settings.Get()
		settings.ShareAllowUploadLinks = true
		if err := env.Settings.Save(ctx, settings, owner.ID, nil); err != nil {
			t.Fatal(err)
		}
		dest := env.CreateFolder(project, owner, "droplink", &root.ID)
		link := &model.ShareLink{
			Token:        "tok-" + repository.NewUUID().String(),
			ResourceType: model.ResourceTypeFolder,
			ResourceID:   dest.ID,
			AllowUpload:  true,
			IsActive:     true,
			CreatedBy:    owner.ID,
		}
		if err := env.ShareLinkRepo.Create(ctx, link, nil); err != nil {
			t.Fatalf("failed to create the upload link: %v", err)
		}

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		record := &model.File{
			ID: repository.NewUUID(), FolderID: dest.ID, Name: "dropped.txt",
			SizeBytes: 4, MimeType: "text/plain",
			StorageKey: "k/" + repository.NewUUID().String(), UploadedBy: owner.ID,
		}
		done := make(chan error, 1)
		go func() {
			done <- env.Tree.CreateFileWithinQuota(ctx, project.ID, record,
				files.UploadLinkStillUsable(link, env.Settings))
		}()

		assertBlocked(t, done, blockerPID)

		if _, err := tx.Exec(ctx, "UPDATE share_links SET is_active = FALSE WHERE id = $1", link.ID); err != nil {
			t.Fatalf("failed to revoke the link: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		if err := awaitResult(t, done); !errors.Is(err, files.ErrShareLinkNoLongerUsable) {
			t.Fatalf("drop after the wait: got %v, want ErrShareLinkNoLongerUsable", err)
		}

		files, err := env.Tree.ListByFolder(ctx, dest.ID)
		if err != nil {
			t.Fatalf("failed to list the drop folder: %v", err)
		}
		if len(files) != 0 {
			t.Errorf("revoked link still landed a file: %+v", files)
		}
	})

	t.Run("a move whose source left the grant does not delete the source", func(t *testing.T) {
		// A MOVE deletes its source. The revision fence pins id, revision,
		// folder and name, none of which change when the folder the file sits
		// in is moved somewhere the caller cannot reach.
		user := env.CreateUser("lockwait-movesrc@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "mvshare", &root.ID)
		outside := env.CreateFolder(project, owner, "mvoutside", &root.ID)
		srcHolder := env.CreateFolder(project, owner, "mvsrc", &shared.ID)
		source := env.CreateFile(srcHolder, owner, "source.txt", []byte("src"))
		destination := env.CreateFile(shared, owner, "dest.txt", []byte("dst"))
		grantEditor(t, user.ID, shared.ID)

		src, err := env.Tree.GetFile(ctx, source.ID)
		if err != nil || src == nil {
			t.Fatalf("failed to reload source: %v", err)
		}
		dst, err := env.Tree.GetFile(ctx, destination.ID)
		if err != nil || dst == nil {
			t.Fatalf("failed to reload destination: %v", err)
		}

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		principal := authorization.PrincipalFromUser(user)
		target := authorization.AllFileMutationChecks(
			env.Authorizer.FileMutationCheck(principal, authorization.ActionFileUpload),
			env.Authorizer.FileMutationCheck(principal, authorization.ActionFileDelete),
		)
		sourceCheck := env.Authorizer.FileMutationCheck(principal, authorization.ActionFileDelete)

		done := make(chan error, 1)
		go func() {
			next := &model.File{
				FolderID: dst.FolderID, Name: dst.Name,
				StorageKey: replacementKey(t, env, project), UploadedBy: user.ID,
				SizeBytes: src.SizeBytes, MimeType: src.MimeType, ChecksumSHA256: src.ChecksumSHA256,
			}
			done <- env.Tree.ReplaceFileByMove(ctx, project.ID, dst, src, next, 3, target, sourceCheck, model.RequestFacts{}, nil)
		}()

		assertBlocked(t, done, blockerPID)

		relocate(t, tx, srcHolder.ID, outside.ID, outside.Path+"/mvsrc")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err = awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("move after the wait: got %v, want DeniedError", err)
		}

		still, err := env.Tree.GetFile(ctx, source.ID)
		if err != nil {
			t.Fatalf("failed to reload source: %v", err)
		}
		if still == nil {
			t.Error("refused move still deleted the source outside the grant")
		}
	})

	t.Run("an overwrite that waited sees the grant downgraded to uploader", func(t *testing.T) {
		// Overwriting needs upload and delete together. The file never moves
		// here; the caller's role does, from editor to uploader, which keeps
		// upload and takes delete away. Re-checking only upload would let the
		// overwrite through.
		user := env.CreateUser("lockwait-downgrade@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "dgshare", &root.ID)
		file := env.CreateFile(shared, owner, "target.txt", []byte("original"))
		grantEditor(t, user.ID, shared.ID)

		current, err := env.Tree.GetFile(ctx, file.ID)
		if err != nil || current == nil {
			t.Fatalf("failed to reload file: %v", err)
		}

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		next := &model.File{StorageKey: replacementKey(t, env, project), SizeBytes: 3, MimeType: "text/plain", UploadedBy: user.ID}
		done := make(chan error, 1)
		go func() {
			done <- env.Tree.ReplaceFileContentWithinQuota(ctx, project.ID, file.ID, next, current.RevisionID, 3, overwriteCheck(env, user), model.RequestFacts{}, nil)
		}()

		assertBlocked(t, done, blockerPID)

		if _, err := tx.Exec(ctx,
			`UPDATE share_grants SET role_id = (SELECT id FROM rbac_roles WHERE scope = 'share' AND slug = 'uploader')
			 WHERE resource_id = $1 AND subject_id = $2`, shared.ID, user.ID); err != nil {
			t.Fatalf("failed to downgrade the grant: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		err = awaitResult(t, done)
		var denied *authorization.DeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("overwrite after the downgrade: got %v, want DeniedError", err)
		}

		after, err := env.Tree.GetFile(ctx, file.ID)
		if err != nil {
			t.Fatalf("failed to reload file: %v", err)
		}
		if after == nil || after.RevisionID != current.RevisionID {
			t.Errorf("refused overwrite still published a revision: %+v", after)
		}
	})

	t.Run("the HTTP rename route itself refuses after the wait", func(t *testing.T) {
		// Every other case here calls the repository and supplies the check, so
		// it proves the check works, not that the handler passes one. This
		// drives the real route through the same window: if UpdateFolder
		// stopped supplying its check, the rename would land and this would
		// fail.
		user := env.CreateUser("lockwait-http@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "httpshare", &root.ID)
		outside := env.CreateFolder(project, owner, "httpoutside", &root.ID)
		target := env.CreateFolder(project, owner, "httptarget", &shared.ID)
		grantEditor(t, user.ID, shared.ID)
		token := env.GetToken(user)

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		codes := make(chan int, 1)
		errs := make(chan error, 1)
		go func() {
			w := env.Request(http.MethodPatch, "/api/v1/shared/folders/"+target.ID.String(),
				map[string]any{"name": "changed"}, token)
			codes <- w.Code
			errs <- nil
		}()

		assertBlocked(t, errs, blockerPID)

		relocate(t, tx, target.ID, outside.ID, outside.Path+"/httptarget")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		select {
		case code := <-codes:
			if code != http.StatusForbidden {
				t.Fatalf("the shared rename route returned %d after the wait, want 403", code)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the request never returned after the lock was released")
		}

		after, err := env.Tree.GetFolder(ctx, target.ID)
		if err != nil {
			t.Fatalf("failed to reload target: %v", err)
		}
		if after == nil || after.Name != "httptarget" {
			t.Errorf("refused rename still wrote: %+v", after)
		}
	})

	t.Run("expiry stamps the trash after its lock wait, not before", func(t *testing.T) {
		// The expiry transaction opens before it waits for the project lock, so
		// stamping deleted_at with the transaction's own start time would
		// backdate the trash entry by the whole wait and take that long off the
		// retention window the file is owed.
		holder := env.CreateFolder(project, owner, "expshare", &root.ID)
		file := env.CreateFile(holder, owner, "expiring.txt", []byte("bye"))
		if _, err := env.DB.Pool.Exec(ctx,
			"UPDATE files SET expires_at = NOW() - INTERVAL '1 minute' WHERE id = $1", file.ID); err != nil {
			t.Fatalf("failed to expire the file: %v", err)
		}

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		done := make(chan error, 1)
		go func() {
			_, err := env.Tree.TrashExpired(ctx, 10)
			done <- err
		}()

		assertBlocked(t, done, blockerPID)

		// Everything from here happens after the expiry transaction began, so
		// a correct stamp cannot be earlier than this.
		var releasedAt time.Time
		if err := env.DB.Pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&releasedAt); err != nil {
			t.Fatalf("failed to read the clock: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		if err := awaitResult(t, done); err != nil {
			t.Fatalf("expiry failed: %v", err)
		}

		var deletedAt time.Time
		if err := env.DB.Pool.QueryRow(ctx,
			"SELECT deleted_at FROM files WHERE id = $1", file.ID).Scan(&deletedAt); err != nil {
			t.Fatalf("failed to read deleted_at: %v", err)
		}
		if deletedAt.Before(releasedAt) {
			t.Errorf("trash stamped at %v, before the lock was released at %v: the retention window is short by the wait",
				deletedAt, releasedAt)
		}
	})

	t.Run("a delete that waited sees a grant root move into the subtree", func(t *testing.T) {
		user := env.CreateUser("lockwait-delete@test.com", "Grantee", false)
		shared := env.CreateFolder(project, owner, "dshare2", &root.ID)
		container := env.CreateFolder(project, owner, "dcontainer", &shared.ID)
		protected := env.CreateFolder(project, owner, "dprotected", &shared.ID)
		grantEditor(t, user.ID, shared.ID)
		grantEditor(t, user.ID, protected.ID)

		tx, blockerPID := holdLock(t)
		defer func() { _ = tx.Rollback(ctx) }()

		done := make(chan error, 1)
		go func() {
			done <- env.Tree.TrashFolder(ctx, project.ID, container.ID, user.ID,
				env.Authorizer.FolderDeleteCheck(authorization.PrincipalFromUser(user), false), nil)
		}()

		assertBlocked(t, done, blockerPID)

		// The separately granted folder moves into the target while the delete
		// waits, so a guard that already looked found nothing there.
		relocate(t, tx, protected.ID, container.ID, container.Path+"/dprotected")
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("failed to commit the blocking transaction: %v", err)
		}

		if err := awaitResult(t, done); !errors.Is(err, authorization.ErrFolderIsGrantRoot) {
			t.Fatalf("delete after the wait: got %v, want ErrFolderIsGrantRoot", err)
		}

		for _, f := range []*model.Folder{container, protected} {
			still, err := env.Tree.GetFolder(ctx, f.ID)
			if err != nil {
				t.Fatalf("failed to reload %s: %v", f.Name, err)
			}
			if still == nil {
				t.Errorf("refused delete still trashed %s", f.Name)
			}
		}
	})
}
