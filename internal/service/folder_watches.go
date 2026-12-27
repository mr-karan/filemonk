package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/authorization"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/repository"
)

// folderWatchAttempts matches the waits in ClaimFolderWatchEmail.
const folderWatchAttempts = 5

// FolderWatchService emails people about new files in the folders they watch.
type FolderWatchService struct {
	repo       *repository.FolderWatchRepository
	tree       *repository.TreeStore
	authorizer *authorization.Evaluator
	mail       *MailService
}

func NewFolderWatchService(repo *repository.FolderWatchRepository, tree *repository.TreeStore, authorizer *authorization.Evaluator, mail *MailService) *FolderWatchService {
	return &FolderWatchService{repo: repo, tree: tree, authorizer: authorizer, mail: mail}
}

// Available reports whether people can watch folders: only with a mail relay.
func (s *FolderWatchService) Available(ctx context.Context) bool { return s.mail.Configured(ctx) }

// Watch returns repository.ErrSMTPNotConfigured without a mail relay, and
// repository.ErrEntryNotFound for a folder the person cannot open.
func (s *FolderWatchService) Watch(ctx context.Context, person authorization.Principal, folderID uuid.UUID, includeSubfolders bool) error {
	if _, err := s.mail.Relay(ctx); err != nil {
		return err
	}
	folder, err := s.tree.GetFolder(ctx, folderID)
	if err != nil {
		return err
	}
	if folder == nil {
		return repository.ErrEntryNotFound
	}
	page, err := s.folderPages(person).of(ctx, folder.ProjectID, "", folder.ID)
	if err != nil {
		return err
	}
	if page == "" {
		return repository.ErrEntryNotFound
	}
	return s.repo.Watch(ctx, person.ID, folder.ProjectID, folder.ID, includeSubfolders)
}

func (s *FolderWatchService) Stop(ctx context.Context, person, folderID uuid.UUID) error {
	return s.repo.Stop(ctx, person, folderID)
}

// Watched returns the folders that show a bell, or nil if watching is not available.
func (s *FolderWatchService) Watched(ctx context.Context, person uuid.UUID) (map[uuid.UUID]bool, error) {
	if !s.Available(ctx) {
		return nil, nil
	}
	ids, err := s.repo.FolderIDs(ctx, person)
	if err != nil {
		return nil, err
	}
	watched := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		watched[id] = true
	}
	return watched, nil
}

// WatchedFolder has an empty Page, and no names, for a folder the person can no
// longer open.
type WatchedFolder struct {
	ID                uuid.UUID
	IncludeSubfolders bool
	Since             time.Time
	Page              string
	Name, Path        string
	ProjectID         uuid.UUID
	ProjectName       string
	ProjectSlug       string
}

// DisplayName is the project's name for its top folder, which has no name.
func (f WatchedFolder) DisplayName() string { return cmp.Or(f.Name, f.ProjectName) }

func (f WatchedFolder) Location() string {
	return cmp.Or(strings.Trim(f.Path, "/"), f.ProjectName)
}

func (s *FolderWatchService) List(ctx context.Context, person authorization.Principal) ([]WatchedFolder, error) {
	rows, err := s.repo.List(ctx, person.ID)
	if err != nil {
		return nil, err
	}
	pages := s.folderPages(person)
	folders := make([]WatchedFolder, 0, len(rows))
	for _, row := range rows {
		folder := WatchedFolder{ID: row.FolderID, IncludeSubfolders: row.IncludeSubfolders, Since: row.CreatedAt}
		if !row.Trashed {
			if folder.Page, err = pages.of(ctx, row.ProjectID, row.ProjectSlug, row.FolderID); err != nil {
				return nil, err
			}
		}
		if folder.Page != "" {
			folder.Name, folder.Path = row.Name, row.Path
			folder.ProjectID, folder.ProjectName, folder.ProjectSlug = row.ProjectID, row.ProjectName, row.ProjectSlug
		}
		folders = append(folders, folder)
	}
	return folders, nil
}

// folderPages finds the page where a person can open a folder, with the same
// checks as those pages.
type folderPages struct {
	authorizer *authorization.Evaluator
	person     authorization.Principal
	projects   map[uuid.UUID]bool
}

func (s *FolderWatchService) folderPages(person authorization.Principal) folderPages {
	return folderPages{authorizer: s.authorizer, person: person, projects: map[uuid.UUID]bool{}}
}

func (p folderPages) opensProject(ctx context.Context, projectID uuid.UUID) (bool, error) {
	if opens, known := p.projects[projectID]; known {
		return opens, nil
	}
	capabilities, err := p.authorizer.ProjectCapabilities(ctx, p.person, projectID)
	if err != nil && !authorization.IsDenied(err) {
		return false, err
	}
	p.projects[projectID] = err == nil && capabilities.CanReadFolders && capabilities.CanReadFiles
	return p.projects[projectID], nil
}

// of returns the path of the page, or "" if the person cannot open the folder.
func (p folderPages) of(ctx context.Context, projectID uuid.UUID, slug string, folderID uuid.UUID) (string, error) {
	opens, err := p.opensProject(ctx, projectID)
	if err != nil {
		return "", err
	}
	if opens {
		return "/p/" + url.PathEscape(slug) + "/folders/" + folderID.String(), nil
	}
	_, err = p.authorizer.ReadSharedFolder(ctx, p.person, authorization.FolderResource(projectID, folderID))
	if authorization.IsDenied(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return "/shared/folders/" + folderID.String(), nil
}

// SendDue sends the emails whose time has come and returns how many it sent.
func (s *FolderWatchService) SendDue(ctx context.Context) (int, error) {
	if err := s.repo.RemoveStopped(ctx); err != nil {
		return 0, err
	}
	if !s.Available(ctx) {
		return 0, nil
	}
	emails, err := s.repo.Due(ctx)
	if err != nil {
		return 0, err
	}
	count := 0
	var result error
	for _, due := range emails {
		if ctx.Err() != nil {
			return count, errors.Join(result, ctx.Err())
		}
		sent, err := s.send(ctx, due)
		if sent {
			count++
		}
		if err != nil {
			result = errors.Join(result, err)
		}
		// A relay that hangs would take this long for every person. The others
		// have lost no attempt and go out in the next run.
		if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			break
		}
	}
	return count, result
}

// send records the email after it is sent, so a crash in between can repeat it
// but not lose it.
func (s *FolderWatchService) send(ctx context.Context, due repository.DueFolderWatchEmail) (bool, error) {
	claim, err := s.repo.Claim(ctx, due)
	if err != nil || len(claim.FolderIDs) == 0 {
		return false, err
	}
	// The server stopped during the last attempt.
	if due.Attempts >= folderWatchAttempts {
		return false, s.giveUp(ctx, due, claim, errors.New("the server stopped before it finished"))
	}

	sent := false
	err = s.mail.deliver(ctx, "folder_watch", func(ctx context.Context) (string, message, error) {
		to, m, err := s.prepare(ctx, due, claim)
		sent = err == nil
		return to, m, err
	})
	if err != nil && due.Attempts+1 < folderWatchAttempts {
		return false, fmt.Errorf("email about new files: %w", err)
	}
	if err != nil {
		return false, s.giveUp(ctx, due, claim, err)
	}
	return sent, s.settle(ctx, due, claim, sent)
}

func (s *FolderWatchService) giveUp(ctx context.Context, due repository.DueFolderWatchEmail, claim repository.FolderWatchClaim, cause error) error {
	metrics.MailDropped.WithLabelValues("folder_watch", "attempts_used").Inc()
	return errors.Join(
		fmt.Errorf("gave up an email about new files after %d attempts: %w", folderWatchAttempts, cause),
		s.settle(ctx, due, claim, false),
	)
}

// settle also runs while the server shuts down. Without it the email would go
// out twice.
func (s *FolderWatchService) settle(ctx context.Context, due repository.DueFolderWatchEmail, claim repository.FolderWatchClaim, sent bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), smtpTimeout)
	defer cancel()
	return s.repo.Settle(ctx, due, claim.Cutoff, sent)
}

// prepare runs just before the email is sent. It returns pgx.ErrNoRows when
// there is nothing the person may be told.
func (s *FolderWatchService) prepare(ctx context.Context, due repository.DueFolderWatchEmail, claim repository.FolderWatchClaim) (string, message, error) {
	recipient, err := s.repo.Recipient(ctx, due.UserID)
	if err != nil {
		return "", message{}, err
	}
	pages := s.folderPages(authorization.Principal{ID: due.UserID, IsInstanceAdmin: recipient.IsAdmin})
	pageOf := make(map[uuid.UUID]string, len(claim.FolderIDs))
	allowed := make([]uuid.UUID, 0, len(claim.FolderIDs))
	for _, id := range claim.FolderIDs {
		page, err := pages.of(ctx, due.ProjectID, claim.ProjectSlug, id)
		if err != nil {
			return "", message{}, err
		}
		if page != "" {
			pageOf[id] = page
			allowed = append(allowed, id)
		}
	}
	found, err := s.repo.NewFiles(ctx, due, allowed, claim.Cutoff)
	if err != nil {
		return "", message{}, err
	}
	if len(found) == 0 {
		return "", message{}, pgx.ErrNoRows
	}
	folders := make([]newFiles, len(found))
	for i, row := range found {
		folders[i] = newFiles{Folder: row.Folder, Page: pageOf[row.FolderID], Count: row.FileCount, Names: row.Names}
	}
	projectPage := ""
	if pages.projects[due.ProjectID] {
		projectPage = "/p/" + url.PathEscape(claim.ProjectSlug) + "/"
	}
	return recipient.Email, s.mail.watched(found[0].Project, projectPage, folders), nil
}
