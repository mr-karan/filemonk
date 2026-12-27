package e2e

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/jobs"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
	"github.com/mr-karan/filemonk/internal/testutil"
)

type watchFixture struct {
	*testutil.TestEnv
	mail     *service.MailService
	watches  *service.FolderWatchService
	job      jobs.Job
	received <-chan string
	owner    *model.User
	project  *model.Project
	reports  *model.Folder
}

func newWatchFixture(t *testing.T) *watchFixture {
	t.Helper()
	env := testutil.NewTestEnv(t)
	_, sender, received := notificationRelay(t, env)
	f := &watchFixture{TestEnv: env, mail: sender, received: received}
	f.watches = service.NewFolderWatchService(repository.NewFolderWatchRepository(env.DB), env.Tree, env.Authorizer, sender)
	f.job = jobs.NewFolderWatchJob(f.watches)
	f.owner = env.CreateUser("owner@example.com", "Owner", false)
	f.project = env.CreateProject(f.owner, "Finance", "finance")
	f.reports = env.CreateFolder(f.project, f.owner, "Reports", nil)
	return f
}

func (f *watchFixture) member(name string) *model.User {
	user := f.CreateUser(name+"@example.com", name, false)
	f.AddMember(f.project.ID, user.ID, model.RoleViewer)
	return user
}

func (f *watchFixture) share(t *testing.T, folder *model.Folder, user *model.User) *model.ShareGrant {
	t.Helper()
	grant := &model.ShareGrant{
		ProjectID: folder.ProjectID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: user.ID, Role: model.RoleViewer, CreatedBy: f.owner.ID,
	}
	if err := f.CreateShareGrant(t.Context(), grant); err != nil {
		t.Fatal(err)
	}
	return grant
}

func (f *watchFixture) watch(t *testing.T, user *model.User, folder *model.Folder, includeSubfolders bool) {
	t.Helper()
	if err := f.watches.Watch(t.Context(), authorization.PrincipalFromUser(user), folder.ID, includeSubfolders); err != nil {
		t.Fatal(err)
	}
}

// later moves everything the job reads into the past.
func (f *watchFixture) later(t *testing.T, wait time.Duration) {
	t.Helper()
	mailSQL(t, f.TestEnv, "UPDATE files SET content_created_at = content_created_at - $1::interval", wait)
	mailSQL(t, f.TestEnv, `UPDATE folder_watches SET seen_until = seen_until - $1::interval,
		notified_at = notified_at - $1::interval, next_attempt_at = next_attempt_at - $1::interval`, wait)
}

func (f *watchFixture) runAfter(t *testing.T, wait time.Duration) {
	t.Helper()
	f.later(t, wait)
	runTwice(t, f.job)
}

func (f *watchFixture) failAfter(t *testing.T, wait time.Duration) {
	t.Helper()
	f.later(t, wait)
	if sent, err := f.job.Run(t.Context()); err == nil || sent != 0 {
		t.Fatalf("a failed email reported %d sent and error %v", sent, err)
	}
}

func (f *watchFixture) count(t *testing.T, where string) int {
	t.Helper()
	var n int
	if err := f.DB.Pool.QueryRow(t.Context(), "SELECT count(*) FROM folder_watches WHERE "+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestFolderWatchMail(t *testing.T) {
	f := newWatchFixture(t)
	alex := f.member("alex")
	year := f.CreateFolder(f.project, f.owner, "2027", &f.reports.ID)
	invoices := f.CreateFolder(f.project, f.owner, "Invoices", nil)
	f.CreateFile(f.reports, f.owner, "before.txt", []byte("old"))
	f.watch(t, alex, f.reports, true)

	// A batch waits for ten quiet minutes and gives one email.
	for i := 1; i <= 11; i++ {
		f.CreateFile(f.reports, f.owner, fmt.Sprintf("batch-%02d.txt", i), []byte("private contents"))
	}
	f.CreateFile(year, f.owner, "year.txt", []byte("private contents"))
	f.CreateFile(f.reports, alex, "mine.txt", []byte("own"))
	f.CreateFile(invoices, f.owner, "elsewhere.txt", []byte("not watched"))
	f.runAfter(t, 6*time.Minute)
	noMoreMail(t, f.received)
	f.later(t, 6*time.Minute)
	runTwice(t, f.job)
	text := nextMail(t, f.received, alex.Email, "12 new files in Reports", "Project: Finance", "batch-01.txt", "batch-10.txt", "Not listed: 2 more files",
		"https://files.example.com/p/finance/folders/"+f.reports.ID.String(), "You watch this folder.", "Turn off these emails: https://files.example.com/account")
	for _, unwanted := range []string{"before.txt", "mine.txt", "elsewhere.txt", "private contents", "/s/"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("unexpected %q in %s", unwanted, text)
		}
	}
	noMoreMail(t, f.received)

	// One email an hour covers every watched folder of the project, also a new one.
	f.watch(t, alex, year, false)
	f.watch(t, alex, invoices, false)
	f.CreateFile(f.reports, f.owner, "q1.txt", []byte("report"))
	f.CreateFile(year, f.owner, "q2.txt", []byte("report"))
	f.CreateFile(invoices, f.owner, "bill.txt", []byte("invoice"))
	f.runAfter(t, 30*time.Minute)
	noMoreMail(t, f.received)
	f.runAfter(t, 31*time.Minute)
	text = nextMail(t, f.received, alex.Email, "3 new files in Finance", "1 new file in Reports", "1 new file in 2027", "1 new file in Invoices",
		"/folders/"+f.reports.ID.String(), "/folders/"+year.ID.String(), "/folders/"+invoices.ID.String(), "You watch these folders.")
	if strings.Count(text, "q2.txt") != 1 || strings.Index(text, "q2.txt") < strings.Index(text, "in 2027") {
		t.Errorf("a file in two watched folders belongs once, under the closer one: %s", text)
	}
	noMoreMail(t, f.received)

	// Stopping and watching again neither resets the hour nor brings old news.
	f.CreateFile(invoices, f.owner, "missed.txt", []byte("invoice"))
	for _, folder := range []*model.Folder{f.reports, year, invoices} {
		if err := f.watches.Stop(t.Context(), alex.ID, folder.ID); err != nil {
			t.Fatal(err)
		}
	}
	f.watch(t, alex, f.reports, false)
	f.watch(t, alex, invoices, false)
	f.CreateFile(invoices, f.owner, "again.txt", []byte("invoice"))
	f.CreateFile(year, f.owner, "subfolder.txt", []byte("outside the watch"))
	f.runAfter(t, 20*time.Minute)
	noMoreMail(t, f.received)

	// Files that keep coming do not hold the email back for more than an hour.
	f.later(t, 41*time.Minute)
	f.CreateFile(invoices, f.owner, "still-coming.txt", []byte("invoice"))
	f.runAfter(t, 6*time.Minute)
	text = nextMail(t, f.received, alex.Email, "2 new files in Invoices", "again.txt", "still-coming.txt")
	if strings.Contains(text, "missed.txt") || strings.Contains(text, "subfolder.txt") {
		t.Errorf("unexpected file in %s", text)
	}

	// A new version is news, a rename is not, and nothing is older than six hours.
	files, err := f.Tree.ListByFolder(t.Context(), f.reports.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.runAfter(t, 2*time.Hour)
	noMoreMail(t, f.received)
	if err := f.RenameFile(t.Context(), f.project.ID, files[0].ID, "renamed.txt", testutil.AllowFileMutation); err != nil {
		t.Fatal(err)
	}
	f.CreateFile(f.reports, f.owner, "outage.txt", []byte("sent while the server was down"))
	f.runAfter(t, 7*time.Hour)
	noMoreMail(t, f.received)
	target := files[1]
	token := f.GetToken(f.owner)
	create := httptest.NewRequest(http.MethodPost, "/api/v1/projects/finance/upload/", nil)
	create.Header.Set("Authorization", "Bearer "+token)
	create.Header.Set("Tus-Resumable", "1.0.0")
	create.Header.Set("Upload-Length", "3")
	create.Header.Set("Upload-Metadata", tusMetadata(map[string]string{
		"filename": target.Name, "folder_id": f.reports.ID.String(), "conflict_policy": "replace", "replace_file_id": target.ID.String(), "expected_revision_id": target.RevisionID.String(),
	}))
	created := sendStorageRequest(f.TestEnv, create)
	f.AssertStatus(created, http.StatusCreated)
	f.AssertStatus(sendStorageRequest(f.TestEnv, limitTUSPatch(created.Header().Get("Location"), token, 0, "new")), http.StatusNoContent)
	f.runAfter(t, 11*time.Minute)
	nextMail(t, f.received, alex.Email, "1 new file in Reports", target.Name)
	noMoreMail(t, f.received)
}

func TestFolderWatchMailChecksAccess(t *testing.T) {
	f := newWatchFixture(t)
	member, guest := f.member("member"), f.CreateUser("guest@example.com", "Guest", false)
	grant := f.share(t, f.reports, guest)
	other := f.CreateFolder(f.project, f.owner, "Other", nil)
	f.watch(t, member, f.reports, true)
	f.watch(t, guest, f.reports, true)

	both := func(name string) {
		t.Helper()
		links := map[string]string{}
		for range 2 {
			select {
			case raw := <-f.received:
				text := mailText(t, raw)
				if !strings.Contains(text, name) {
					t.Fatalf("missing %s in %s", name, text)
				}
				for _, user := range []*model.User{member, guest} {
					if strings.Contains(raw, "To: <"+user.Email+">") {
						links[user.Email] = text
					}
				}
			case <-time.After(4 * time.Second):
				t.Fatalf("no email about %s", name)
			}
		}
		if !strings.Contains(links[member.Email], "/p/finance/folders/") || !strings.Contains(links[guest.Email], "/shared/folders/"+f.reports.ID.String()) {
			t.Fatalf("wrong links: %v", links)
		}
		noMoreMail(t, f.received)
	}
	f.CreateFile(f.reports, f.owner, "first.txt", []byte("one"))
	f.runAfter(t, 11*time.Minute)
	both("first.txt")

	// Each change happens after the upload and before the email. Undoing it
	// must not bring the old file back.
	remove := func() error { return f.MemberRepo.Remove(t.Context(), f.project.ID, member.ID, nil) }
	unshare := func() error { return f.ShareGrantRepo.Delete(t.Context(), grant.ID, nil) }
	access := func() {
		f.AddMember(f.project.ID, member.ID, model.RoleViewer)
		grant = f.share(t, f.reports, guest)
	}
	account := func(set string) func() error {
		return func() error {
			_, err := f.DB.Pool.Exec(t.Context(), "UPDATE users SET "+set+" WHERE id = ANY($1)", []uuid.UUID{member.ID, guest.ID})
			return err
		}
	}
	for _, change := range []struct {
		name string
		do   []func() error
		undo func()
	}{
		{"lost access", []func() error{remove, unshare}, access},
		{"disabled account", []func() error{account("deactivated_at = now()")}, func() { _ = account("deactivated_at = NULL")() }},
		{"optional emails off", []func() error{account("email_notifications = false")}, func() { _ = account("email_notifications = true")() }},
	} {
		f.later(t, 2*time.Hour)
		f.CreateFile(f.reports, f.owner, change.name+".txt", []byte("news"))
		for _, do := range change.do {
			if err := do(); err != nil {
				t.Fatal(err)
			}
		}
		f.runAfter(t, 11*time.Minute)
		noMoreMail(t, f.received)
		change.undo()
		f.runAfter(t, 11*time.Minute)
		noMoreMail(t, f.received)
	}

	f.later(t, 2*time.Hour)
	deleted := f.CreateFile(f.reports, f.owner, "deleted.txt", []byte("gone"))
	expired := f.CreateFile(f.reports, f.owner, "expired.txt", []byte("gone"))
	moved := f.CreateFile(f.reports, f.owner, "moved.txt", []byte("gone"))
	if err := f.Tree.TrashFile(t.Context(), f.project.ID, deleted.ID, f.owner.ID, testutil.AllowFileMutation, nil); err != nil {
		t.Fatal(err)
	}
	mailSQL(t, f.TestEnv, "UPDATE files SET expires_at = now() - interval '1 minute' WHERE id = $1", expired.ID)
	if _, err := f.Tree.UpdateFile(t.Context(), f.project.ID, moved.ID, repository.FileChanges{FolderID: &other.ID}, testutil.AllowFileMutation, nil); err != nil {
		t.Fatal(err)
	}
	f.runAfter(t, 11*time.Minute)
	noMoreMail(t, f.received)

	// Two people with different access: only one of them still gets the email.
	if err := unshare(); err != nil {
		t.Fatal(err)
	}
	f.CreateFile(f.reports, f.owner, "last.txt", []byte("news"))
	f.runAfter(t, 11*time.Minute)
	nextMail(t, f.received, member.Email, "1 new file in Reports", "last.txt")
	noMoreMail(t, f.received)
}

func TestFolderWatchFollowsTheFolder(t *testing.T) {
	f := newWatchFixture(t)
	alex := f.member("alex")
	archive := f.CreateFolder(f.project, f.owner, "Archive", nil)
	f.watch(t, alex, f.reports, true)

	f.CreateFile(f.reports, f.owner, "moved-with-folder.txt", []byte("one"))
	f.reports.ParentID = &archive.ID
	if err := f.RelocateFolder(t.Context(), f.project.ID, f.reports); err != nil {
		t.Fatal(err)
	}
	f.runAfter(t, 11*time.Minute)
	nextMail(t, f.received, alex.Email, "1 new file in Reports", "moved-with-folder.txt")

	f.later(t, 2*time.Hour)
	f.CreateFile(f.reports, f.owner, "trashed-with-folder.txt", []byte("two"))
	if err := f.Tree.TrashFolder(t.Context(), f.project.ID, f.reports.ID, f.owner.ID, testutil.AllowFolderMutation, nil); err != nil {
		t.Fatal(err)
	}
	f.runAfter(t, 20*time.Minute)
	folders, err := f.watches.List(t.Context(), authorization.PrincipalFromUser(alex))
	if err != nil || len(folders) != 1 || folders[0].Page != "" || folders[0].DisplayName() != "" || folders[0].ProjectName != "" {
		t.Fatalf("a folder in the trash is listed as %+v: %v", folders, err)
	}
	if _, err := f.Tree.RestoreTrashEntry(t.Context(), f.project.ID, f.reports.ID, model.ResourceTypeFolder, nil, testutil.AllowProjectMutation, nil); err != nil {
		t.Fatal(err)
	}
	f.runAfter(t, 11*time.Minute)
	noMoreMail(t, f.received)
	f.CreateFile(f.reports, f.owner, "after-restore.txt", []byte("three"))
	f.runAfter(t, 11*time.Minute)
	nextMail(t, f.received, alex.Email, "1 new file in Reports", "after-restore.txt")

	// The watch goes with the folder. Its last email still counts for an hour.
	f.watch(t, alex, archive, false)
	for _, purge := range []bool{false, true} {
		var err error
		if purge {
			err = f.Tree.Purge(t.Context(), f.project.ID, f.reports.ID, model.ResourceTypeFolder, testutil.AllowProjectMutation, nil)
		} else {
			err = f.Tree.TrashFolder(t.Context(), f.project.ID, f.reports.ID, f.owner.ID, testutil.AllowFolderMutation, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	f.runAfter(t, 30*time.Minute)
	if f.count(t, "true") != 2 || f.count(t, "folder_id IS NULL") != 1 {
		t.Fatal("the last email of a deleted folder was forgotten")
	}
	f.runAfter(t, 31*time.Minute)
	if f.count(t, "true") != 1 {
		t.Fatal("the watch of a deleted folder was kept")
	}
	if err := f.UserRepo.Delete(t.Context(), alex.ID, model.RequestFacts{}, nil); err != nil {
		t.Fatal(err)
	}
	if f.count(t, "true") != 0 {
		t.Fatal("the watches of a deleted account were kept")
	}
	noMoreMail(t, f.received)
}

func TestFolderWatchMailRetries(t *testing.T) {
	f := newWatchFixture(t)
	alex := f.member("alex")
	f.watch(t, alex, f.reports, true)
	relay, err := repository.NewSMTPRepository(f.DB).Get(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	closed, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	broken := *relay
	broken.Port = closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()
	use := func(config repository.SMTPConfig) {
		t.Helper()
		if err := f.mail.SaveRelay(t.Context(), &config, nil); err != nil {
			t.Fatal(err)
		}
	}

	// A restart loses nothing: another server sends the email that failed.
	use(broken)
	f.CreateFile(f.reports, f.owner, "retried.txt", []byte("one"))
	f.failAfter(t, 11*time.Minute)
	runTwice(t, f.job)
	use(*relay)
	restarted := jobs.NewFolderWatchJob(service.NewFolderWatchService(repository.NewFolderWatchRepository(f.DB), f.Tree, f.Authorizer, f.mail))
	f.later(t, 6*time.Minute)
	runTwice(t, restarted)
	nextMail(t, f.received, alex.Email, "1 new file in Reports", "retried.txt")
	noMoreMail(t, f.received)

	// After five attempts the files count as seen.
	use(broken)
	f.later(t, 2*time.Hour)
	f.CreateFile(f.reports, f.owner, "given-up.txt", []byte("two"))
	for _, wait := range []time.Duration{11, 6, 16, 46, 121} {
		if wait == 121 {
			f.CreateFile(f.reports, f.owner, "during-retries.txt", []byte("three"))
		}
		f.failAfter(t, wait*time.Minute)
		runTwice(t, f.job)
	}
	use(*relay)
	f.runAfter(t, 3*time.Hour)
	noMoreMail(t, f.received)
	if f.count(t, "attempts <> 0 OR next_attempt_at IS NOT NULL") != 0 {
		t.Fatal("attempts were kept after giving up")
	}

	// A crash after sending and before recording repeats the email once.
	f.CreateFile(f.reports, f.owner, "crash.txt", []byte("four"))
	mailSQL(t, f.TestEnv, `CREATE FUNCTION crash_before_record() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'crash'; END $$`)
	mailSQL(t, f.TestEnv, `CREATE TRIGGER crash_before_record BEFORE UPDATE OF notified_at ON folder_watches FOR EACH ROW WHEN (NEW.attempts = 0 AND OLD.attempts > 0) EXECUTE FUNCTION crash_before_record()`)
	repair := func() {
		if _, err := f.DB.Pool.Exec(context.Background(), "DROP FUNCTION IF EXISTS crash_before_record() CASCADE"); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(repair)
	f.later(t, 11*time.Minute)
	if _, err := f.job.Run(t.Context()); err == nil {
		t.Fatal("the email was recorded")
	}
	nextMail(t, f.received, alex.Email, "crash.txt")
	repair()
	runTwice(t, f.job)
	noMoreMail(t, f.received)
	f.runAfter(t, 6*time.Minute)
	nextMail(t, f.received, alex.Email, "crash.txt")
	f.runAfter(t, 2*time.Hour)
	noMoreMail(t, f.received)

	// A server that stops during the last attempt does not start a sixth.
	f.CreateFile(f.reports, f.owner, "stopped.txt", []byte("five"))
	f.later(t, 11*time.Minute)
	mailSQL(t, f.TestEnv, "UPDATE folder_watches SET attempts = 5, next_attempt_at = now()")
	f.failAfter(t, time.Second)
	f.runAfter(t, 2*time.Hour)
	noMoreMail(t, f.received)

	// Without a relay nothing is sent, and nothing fails.
	if err := f.mail.DeleteRelay(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	f.CreateFile(f.reports, f.owner, "no-relay.txt", []byte("six"))
	f.runAfter(t, 11*time.Minute)
	noMoreMail(t, f.received)
}

func TestFolderWatchAPI(t *testing.T) {
	const api = "/api/v1/users/me/folder-watches"
	f := newWatchFixture(t)
	alex, guest, stranger := f.member("alex"), f.CreateUser("guest@example.com", "Guest", false), f.CreateUser("stranger@example.com", "Stranger", false)
	grant := f.share(t, f.reports, guest)
	hidden := f.CreateFolder(f.project, f.owner, "Hidden", nil)
	reports := api + "/" + f.reports.ID.String()
	subfolders := map[string]bool{"include_subfolders": true}
	put := func(path string, user *model.User, body any, status int) {
		t.Helper()
		f.AssertStatus(f.Request(http.MethodPut, path, body, f.GetToken(user)), status)
	}
	type watched struct {
		FolderID          uuid.UUID `json:"folder_id"`
		IncludeSubfolders bool      `json:"include_subfolders"`
		CanOpen           bool      `json:"can_open"`
		FolderPath        string    `json:"folder_path"`
		Project           *struct{ Slug string }
	}
	list := func(user *model.User) []watched {
		t.Helper()
		return decodeData[[]watched](t, f.Request(http.MethodGet, api, nil, f.GetToken(user)), http.StatusOK)
	}
	page := func(path string, user *model.User) string {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		if user != nil {
			request.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: f.GetToken(user)})
		}
		res := httptest.NewRecorder()
		f.Router.ServeHTTP(res, request)
		f.AssertStatus(res, http.StatusOK)
		return res.Body.String()
	}

	put(reports, alex, subfolders, http.StatusNoContent)
	put(reports, alex, map[string]bool{"include_subfolders": false}, http.StatusNoContent)
	put(reports, guest, subfolders, http.StatusNoContent)
	put(reports, stranger, subfolders, http.StatusNotFound)
	put(api+"/"+hidden.ID.String(), guest, subfolders, http.StatusNotFound)
	put(reports, alex, map[string]string{}, http.StatusBadRequest)
	if got := list(alex); len(got) != 1 || got[0].IncludeSubfolders || !got[0].CanOpen || got[0].FolderPath != "/Reports" || got[0].Project.Slug != "finance" {
		t.Fatalf("listed %+v", got)
	}
	// A person sees and stops only their own watches.
	if got := list(stranger); len(got) != 0 {
		t.Fatalf("another person's watches: %+v", got)
	}
	f.AssertStatus(f.Request(http.MethodDelete, reports, nil, f.GetToken(stranger)), http.StatusNotFound)
	bot, err := f.UserRepo.CreateServiceAccount(t.Context(), "Bot", "bot@service.filemonk.local", nil)
	if err != nil {
		t.Fatal(err)
	}
	f.AddMember(f.project.ID, bot.ID, model.RoleEditor)
	_, token, err := f.PATRepo.Create(t.Context(), bot.ID, "Bot", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.AssertStatus(f.Request(http.MethodPut, reports, subfolders, token), http.StatusForbidden)

	link := createFolderLink(t, f.TestEnv, "/api/v1/projects/finance/share-links", f.GetToken(f.owner), f.reports.ID, false)
	for path, user := range map[string]*model.User{"/p/finance": alex, "/shared": guest, "/shared/folders/" + f.reports.ID.String(): guest} {
		if body := page(path, user); !strings.Contains(body, "btn-stop-watching") || !strings.Contains(body, "Watching</") {
			t.Errorf("%s does not show that the folder is watched", path)
		}
	}
	for _, user := range []*model.User{alex, nil} {
		if strings.Contains(strings.ToLower(page("/s/"+link, user)), "watch") {
			t.Error("the public link mentions watching")
		}
	}

	// A folder the person can no longer open has no name anywhere.
	if err := f.ShareGrantRepo.Delete(t.Context(), grant.ID, nil); err != nil {
		t.Fatal(err)
	}
	res := f.Request(http.MethodGet, api, nil, f.GetToken(guest))
	if got := decodeData[[]watched](t, res, http.StatusOK); len(got) != 1 || got[0].CanOpen || got[0].Project != nil || strings.Contains(res.Body.String(), "Reports") {
		t.Fatalf("listed %s", res.Body)
	}
	account := page("/account", guest)
	if strings.Contains(account, "Reports") || strings.Contains(account, "Finance") || !strings.Contains(account, "A folder you can no longer open") {
		t.Error("the account page names a folder the person cannot open")
	}
	f.AssertStatus(f.Request(http.MethodDelete, reports, nil, f.GetToken(guest)), http.StatusNoContent)
	f.AssertStatus(f.Request(http.MethodDelete, reports, nil, f.GetToken(guest)), http.StatusNotFound)

	// 100 folders each, and changing a watch at the limit still works.
	mailSQL(t, f.TestEnv, `WITH made AS (
			INSERT INTO folders (id, project_id, parent_id, name, path, created_by)
			SELECT gen_random_uuid(), project_id, parent_id, 'many-' || n, '/many-' || n, created_by FROM folders, generate_series(1, 99) n WHERE id = $1 RETURNING id
		) INSERT INTO folder_watches (id, user_id, project_id, folder_id, include_subfolders) SELECT gen_random_uuid(), $2, $3, id, true FROM made`,
		f.reports.ID, alex.ID, f.project.ID)
	put(api+"/"+hidden.ID.String(), alex, subfolders, http.StatusConflict)
	put(reports, alex, subfolders, http.StatusNoContent)
	if got := list(alex); len(got) != repository.MaxFolderWatches {
		t.Fatalf("%d watches", len(got))
	}

	// Without a relay nothing offers it, but people can still stop.
	f.AssertStatus(f.Request(http.MethodDelete, "/api/v1/admin/settings/smtp", nil, f.GetToken(f.CreateUser("admin@example.com", "Admin", true))), http.StatusNoContent)
	put(reports, alex, subfolders, http.StatusConflict)
	for _, path := range []string{"/p/finance", "/account"} {
		if strings.Contains(strings.ToLower(page(path, alex)), "watch") {
			t.Errorf("%s mentions watching without a mail relay", path)
		}
	}
	f.AssertStatus(f.Request(http.MethodDelete, reports, nil, f.GetToken(alex)), http.StatusNoContent)
}

// TestFolderWatchQueryPlan holds the promise that a run every minute is cheap in
// a large project. The times are in the log.
func TestFolderWatchQueryPlan(t *testing.T) {
	f := newWatchFixture(t)
	alex := f.member("alex")
	mailSQL(t, f.TestEnv, `INSERT INTO files (id, folder_id, name, size_bytes, storage_key, uploaded_by, content_created_at)
		SELECT gen_random_uuid(), $1, 'large-' || n, 1, 'plan/' || n, $2, now() - interval '1 day' - n * interval '1 minute'
		FROM generate_series(1, 20000) n`, f.reports.ID, f.owner.ID)
	mailSQL(t, f.TestEnv, `WITH people AS (
			INSERT INTO users (id, email, name) SELECT gen_random_uuid(), 'plan-' || n || '@example.com', 'Plan' FROM generate_series(1, 1000) n RETURNING id
		) INSERT INTO folder_watches (id, user_id, project_id, folder_id, include_subfolders)
		SELECT gen_random_uuid(), id, $1, $2, true FROM people`, f.project.ID, f.reports.ID)
	f.watch(t, alex, f.reports, true)
	mailSQL(t, f.TestEnv, "ANALYZE files, folders, folder_watches")

	queries, err := os.ReadFile("../database/queries/folder_watches.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, query, found := strings.Cut(string(queries), "-- name: DueFolderWatchEmails :many\n")
	if !found {
		t.Fatal("the query has another name")
	}
	query, _, _ = strings.Cut(query, "\n-- name:")
	explain := func(when string) {
		t.Helper()
		tx, err := f.DB.Pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		rows, err := tx.Query(t.Context(), "EXPLAIN (ANALYZE, BUFFERS) "+query)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(lines, "\n")
		t.Logf("%s:\n%s", when, plan)
		if !strings.Contains(plan, "idx_files_reconciliation_order") || strings.Contains(plan, "Seq Scan on files") {
			t.Errorf("%s, the job reads the whole files table", when)
		}
	}
	explain("nothing new, 20,000 files, 1,001 watches")
	mailSQL(t, f.TestEnv, `INSERT INTO files (id, folder_id, name, size_bytes, storage_key, uploaded_by, content_created_at)
		SELECT gen_random_uuid(), $1, 'new-' || n, 1, 'plan/new-' || n, $2, clock_timestamp() FROM generate_series(1, 100) n`, f.reports.ID, f.owner.ID)
	explain("100 new files for 1,001 people")
}

func TestFolderWatchMigration(t *testing.T) {
	connStr := freshDatabase(t)
	migrations, err := migrate.New("file://../database/migrations", connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = migrations.Close() }()
	conn, err := pgx.Connect(t.Context(), connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	check := func(when string, wantVersion, wantTables int) {
		t.Helper()
		var version, tables int
		if err := conn.QueryRow(t.Context(), `SELECT (SELECT version FROM schema_migrations),
			(SELECT count(*) FROM information_schema.tables WHERE table_name = 'folder_watches')`).Scan(&version, &tables); err != nil {
			t.Fatal(err)
		}
		if version != wantVersion || tables != wantTables {
			t.Errorf("%s: version %d, %d tables", when, version, tables)
		}
	}
	migrateTo := func(version uint) {
		t.Helper()
		if err := migrations.Migrate(version); err != nil {
			t.Fatal(err)
		}
	}
	migrateTo(11)
	check("after the upgrade", 11, 1)
	migrateTo(10)
	check("after migrating down", 10, 0)
	migrateTo(11)

	// The server cannot migrate down, so an operator does it by hand.
	down, err := os.ReadFile("../database/migrations/000011_folder_watches.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(t.Context(), conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), string(down)); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), "UPDATE schema_migrations SET version = 10")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	check("after the rollback by hand", 10, 0)
	migrateTo(11)
	check("after upgrading again", 11, 1)
}
