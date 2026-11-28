package repository

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

var ErrNotFound = errors.New("not found")

type notFoundError string

func (e notFoundError) Error() string { return string(e) }
func (e notFoundError) Unwrap() error { return ErrNotFound }

var (
	ErrGroupNotFound               = notFoundError("group not found")
	ErrPersonalAccessTokenNotFound = notFoundError("personal access token not found")
	ErrShareGrantNotFound          = notFoundError("share grant not found")
	ErrShareLinkNotFound           = notFoundError("share link not found")
	ErrUploadNotFound              = notFoundError("upload not found")

	errMissingCreateParent  = errors.New("a checked create needs a parent folder")
	errIdentityLinked       = errors.New("account already has a linked identity")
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
