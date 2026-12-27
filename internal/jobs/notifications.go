package jobs

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

// Claims mark rows before delivery. A crash can lose a notice, but cannot repeat it.
// Send here, under the lease, so a large batch never fills the request queue.
func NewFileDropJob(repo *repository.SMTPRepository, mail *service.MailService) Job {
	return Job{
		ID:          "file_drop_mail",
		Description: "Emails people when files arrive in their file drop",
		Schedule:    "0 */1 * * * *",
		Run: func(ctx context.Context) (int, error) {
			if !mail.Configured(ctx) {
				return 0, nil
			}
			drops, err := repo.ClaimFileDrops(ctx)
			if err != nil {
				return 0, err
			}
			var result error
			for i, drop := range drops {
				if ctx.Err() != nil {
					return i, ctx.Err()
				}
				if err := mail.DeliverFileDrop(ctx, drop); err != nil {
					result = errors.Join(result, err)
				}
			}
			return len(drops), result
		},
	}
}

func NewFolderWatchJob(watches *service.FolderWatchService) Job {
	return Job{
		ID:          "folder_watch_mail",
		Description: "Emails people about new files in folders they watch",
		Schedule:    "0 */1 * * * *",
		Run:         watches.SendDue,
	}
}

func NewTokenExpiryJob(repo *repository.SMTPRepository, mail *service.MailService) Job {
	return Job{
		ID:          "token_expiry_mail",
		Description: "Warns people whose access token expires within 7 days",
		Schedule:    "0 */5 * * * *",
		Run:         notificationBatch(mail, repo.ClaimExpiringTokens, repo.TokenRecipients, mail.DeliverTokenExpiry),
	}
}

func NewStorageWarningJob(repo *repository.SMTPRepository, mail *service.MailService) Job {
	return Job{
		ID:          "storage_warning_mail",
		Description: "Warns project admins when storage is 90% full",
		Schedule:    "0 */10 * * * *",
		Run:         notificationBatch(mail, repo.ClaimStorageWarnings, repo.StorageRecipients, mail.DeliverStorageWarning),
	}
}

func notificationBatch(
	mail *service.MailService,
	claim func(context.Context) ([]uuid.UUID, error),
	recipients func(context.Context, uuid.UUID) ([]uuid.UUID, error),
	deliver func(context.Context, uuid.UUID, uuid.UUID) error,
) func(context.Context) (int, error) {
	return func(ctx context.Context) (int, error) {
		if !mail.Configured(ctx) {
			return 0, nil
		}
		ids, err := claim(ctx)
		if err != nil {
			return 0, err
		}
		var result error
		for i, id := range ids {
			if ctx.Err() != nil {
				return i, ctx.Err()
			}
			people, err := recipients(ctx, id)
			if err != nil {
				result = errors.Join(result, err)
				continue
			}
			for _, person := range people {
				if ctx.Err() != nil {
					return i, ctx.Err()
				}
				if err := deliver(ctx, id, person); err != nil {
					result = errors.Join(result, err)
				}
			}
		}
		return len(ids), result
	}
}
