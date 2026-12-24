package service

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// Resolve the address and access in the worker, after any wait in the queue.
type mailJob struct {
	kind string
	run  func(context.Context, *repository.SMTPConfig) error
}

type prepareMessage func(context.Context) (string, message, error)

func (s *MailService) queueMessage(kind string, prepare prepareMessage) bool {
	return s.enqueue(mailJob{kind, func(ctx context.Context, cfg *repository.SMTPConfig) error {
		return s.sendPrepared(ctx, cfg, kind, prepare)
	}})
}

func (s *MailService) credential(to, token string, m message) prepareMessage {
	return func(ctx context.Context) (string, message, error) {
		recipient, err := s.repo.CredentialEmail(ctx, token)
		if err == nil && to != recipient {
			return "", message{}, pgx.ErrNoRows
		}
		return recipient, m, err
	}
}

func (s *MailService) SendInvite(ctx context.Context, to, token string, ttl time.Duration) bool {
	if !s.Configured(ctx) {
		return false
	}
	return s.queueMessage("invitation", s.credential(to, token, s.invitation(token, ttl)))
}

func (s *MailService) SendPasswordReset(to, token string, ttl time.Duration) {
	s.queueMessage("password_reset", s.credential(to, token, s.passwordReset(token, ttl)))
}

func (s *MailService) DeliverPasswordReset(ctx context.Context, relay *repository.SMTPConfig, to, token string, ttl time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, smtpTimeout)
	defer cancel()
	recipient, m, err := s.credential(to, token, s.passwordReset(token, ttl))(ctx)
	if err != nil {
		return err
	}
	return s.sendWithRelay(ctx, relay, recipient, m)
}

func (s *MailService) SendApprovalRequest(id uuid.UUID) {
	s.enqueue(mailJob{"approval_request", func(ctx context.Context, cfg *repository.SMTPConfig) error {
		admins, err := s.repo.AdminEmails(ctx)
		if err != nil {
			return err
		}
		var result error
		for _, admin := range admins {
			// A slow delivery must not use up the time of the others, but a relay
			// that hangs would hold the queue once for every administrator.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), smtpTimeout)
			err := s.sendPrepared(ctx, cfg, "approval_request", func(ctx context.Context) (string, message, error) {
				row, err := s.repo.ApprovalEmail(ctx, id, admin)
				return row.Recipient, s.approvalRequest(row.Name, row.Email), err
			})
			cancel()
			if err != nil {
				result = errors.Join(result, err)
			}
			if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
				break
			}
		}
		return result
	}})
}

func (s *MailService) SendApproved(id uuid.UUID) {
	s.accountNotice(id, "approved", s.approved())
}

func (s *MailService) SendPasswordChanged(id uuid.UUID) {
	s.accountNotice(id, "password_changed", s.passwordChanged(time.Now()))
}

func (s *MailService) accountNotice(id uuid.UUID, kind string, m message) {
	s.queueMessage(kind, func(ctx context.Context) (string, message, error) {
		to, err := s.repo.AccountEmail(ctx, id)
		return to, m, err
	})
}

func (s *MailService) SendProjectAdded(actor *model.User, member model.ProjectMember) {
	if actor.ID == member.UserID {
		return
	}
	actorName := actor.Name
	s.queueMessage("project_added", func(ctx context.Context) (string, message, error) {
		row, err := s.repo.MembershipEmail(ctx, member)
		return row.Email, s.projectAdded(actorName, row.Project, row.Role, row.Slug), err
	})
}

func (s *MailService) SendShared(actor string, grant uuid.UUID) {
	s.queueMessage("shared", func(ctx context.Context) (string, message, error) {
		row, err := s.repo.ShareEmail(ctx, grant)
		return row.Email, s.shared(actor, row.Project, row.Kind, row.Item, row.ResourceID.String()), err
	})
}

// RecordFileDrop skips the mail queue, so anonymous uploads cannot push a
// password reset out of it.
func (s *MailService) RecordFileDrop(ctx context.Context, link, file uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), smtpTimeout)
	defer cancel()
	if !s.Configured(ctx) {
		return
	}
	if err := s.repo.RecordFileDrop(ctx, link, file); err != nil {
		s.logger.Error("could not record a file drop", "error", err)
	}
}

func (s *MailService) DeliverFileDrop(ctx context.Context, drop repository.FileDrop) error {
	return s.deliver(ctx, "file_drop", func(ctx context.Context) (string, message, error) {
		row, err := s.repo.FileDropEmail(ctx, drop)
		if err == nil && len(row.Names) == 0 {
			err = pgx.ErrNoRows
		}
		return row.Email, s.dropped(row.Project, row.Slug, row.Folder, row.FolderID.String(), drop.FileCount, row.Names), err
	})
}

func (s *MailService) DeliverTokenExpiry(ctx context.Context, id, recipient uuid.UUID) error {
	return s.deliver(ctx, "token_expiry", func(ctx context.Context) (string, message, error) {
		row, err := s.repo.TokenEmail(ctx, id, recipient)
		var serviceID string
		if row.IsServiceAccount {
			serviceID = row.UserID.String()
		}
		return row.Email, s.tokenExpiry(row.Name, row.Account, serviceID, row.ExpiresAt.Time), err
	})
}

func (s *MailService) DeliverStorageWarning(ctx context.Context, id, recipient uuid.UUID) error {
	return s.deliver(ctx, "storage_warning", func(ctx context.Context) (string, message, error) {
		row, err := s.repo.StorageEmail(ctx, id, recipient)
		return row.Email, s.storageWarning(row.Name, row.Slug), err
	})
}

func (s *MailService) deliver(ctx context.Context, kind string, prepare prepareMessage) error {
	ctx, cancel := context.WithTimeout(ctx, smtpTimeout)
	defer cancel()
	cfg, err := s.Relay(ctx)
	if err != nil {
		return err
	}
	return s.sendPrepared(ctx, cfg, kind, prepare)
}

func (s *MailService) sendPrepared(ctx context.Context, cfg *repository.SMTPConfig, kind string, prepare prepareMessage) error {
	to, m, err := prepare(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	started := time.Now()
	err = s.sendWithRelay(ctx, cfg, to, m)
	metrics.MailDeliveryDuration.WithLabelValues(kind).UpdateDuration(started)
	result := "success"
	if err != nil {
		result = "failure"
	}
	metrics.MailDeliveries.WithLabelValues(kind, result).Inc()
	return err
}
