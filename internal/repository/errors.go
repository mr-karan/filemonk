package repository

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrGroupNotFound               = errors.New("group not found")
	ErrIdentityLinked              = errors.New("account already has a linked identity")
	ErrMemberNotFound              = errors.New("project member not found")
	ErrNotGroupMember              = errors.New("user is not in the group")
	ErrPersonalAccessTokenNotFound = errors.New("personal access token not found")
	ErrShareGrantNotFound          = errors.New("share grant not found")
	ErrShareLinkNotFound           = errors.New("share link not found")
	ErrTeamAccessUnchanged         = errors.New("team access is already as requested")
	ErrUploadNotFound              = errors.New("upload not found")

	errUnknownPermission    = errors.New("unknown permission")
	errObjectNotPublishable = errors.New("object is no longer eligible for publication")
)

const (
	pgUniqueViolation     = "23505"
	pgForeignKeyViolation = "23503"
)

// IsUniqueViolation reports whether err is a PostgreSQL unique-constraint violation.
func IsUniqueViolation(err error) bool {
	return matchesPostgresError(err, pgUniqueViolation, "")
}

func matchesPostgresError(err error, code, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code &&
		(constraint == "" || pgErr.ConstraintName == constraint)
}
