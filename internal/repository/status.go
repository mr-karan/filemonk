package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// StatusRepository reads the instance totals on the Status page.
type StatusRepository struct{ db *DB }

func NewStatusRepository(db *DB) *StatusRepository { return &StatusRepository{db: db} }

func (r *StatusRepository) Ping(ctx context.Context) error { return r.db.Pool.Ping(ctx) }

// Connections returns how many database connections are in use, and the most
// that this server opens.
func (r *StatusRepository) Connections() (inUse, limit int32) {
	stat := r.db.Pool.Stat()
	return stat.AcquiredConns(), stat.MaxConns()
}

// ProjectUsage is what one project or personal workspace stores.
type ProjectUsage struct {
	Name, Slug, OwnerName string
	Personal              bool
	Backend               model.StorageBackend
	// LimitBytes is zero without a limit.
	LimitBytes             int64
	LiveFiles, LiveBytes   int64
	Versions, VersionBytes int64
	TrashFiles, TrashBytes int64
	AddedFiles, AddedBytes int64
}

// LimitedBytes is what counts toward the limit: files and their old versions.
func (u ProjectUsage) LimitedBytes() int64 { return u.LiveBytes + u.VersionBytes }

// ProjectUsage lists every project, the largest first.
func (r *StatusRepository) ProjectUsage(ctx context.Context, addedSince time.Time) ([]ProjectUsage, error) {
	rows, err := r.db.Queries.StatusProjectUsage(ctx, addedSince)
	if err != nil {
		return nil, fmt.Errorf("reading storage totals: %w", err)
	}
	usage := make([]ProjectUsage, len(rows))
	for i, row := range rows {
		usage[i] = ProjectUsage{
			Name: row.Name, Slug: row.Slug, OwnerName: row.OwnerName, Personal: row.Personal,
			Backend: model.StorageBackend(row.StorageBackend), LimitBytes: row.LimitBytes,
			LiveFiles: row.LiveFiles, LiveBytes: row.LiveBytes, Versions: row.Versions, VersionBytes: row.VersionBytes,
			TrashFiles: row.TrashFiles, TrashBytes: row.TrashBytes, AddedFiles: row.AddedFiles, AddedBytes: row.AddedBytes,
		}
	}
	return usage, nil
}

// FileFindings is what the check for missing and damaged files found.
type FileFindings struct {
	Missing, Damaged int64
	Scan             FileScan
}

// FileScan is how far the check for missing files is.
type FileScan int

const (
	ScanNotStarted FileScan = iota
	ScanRunning
	// ScanUnread means that storage did not return some files.
	ScanUnread
	ScanFinished
)

func (r *StatusRepository) FileFindings(ctx context.Context) (found FileFindings, err error) {
	rows, err := r.db.Queries.StatusFileFindings(ctx)
	if err != nil {
		return found, fmt.Errorf("reading file check results: %w", err)
	}
	for _, row := range rows {
		if row.Name == "checksum" {
			found.Damaged = row.Findings
			continue
		}
		found.Missing = row.Findings
		switch {
		case row.Unread:
			found.Scan = ScanUnread
		case row.Running:
			found.Scan = ScanRunning
		default:
			found.Scan = ScanFinished
		}
	}
	return found, nil
}

func (r *StatusRepository) FailedDeletions(ctx context.Context) (int64, error) {
	count, err := r.db.Queries.CountFailedObjectDeletions(ctx)
	if err != nil {
		return 0, fmt.Errorf("counting failed deletions: %w", err)
	}
	return count, nil
}

// NamedBytes is the size of a table.
type NamedBytes struct {
	Name  string
	Bytes int64
}

// DatabaseSize returns the size of the database and its largest tables.
func (r *StatusRepository) DatabaseSize(ctx context.Context, tables int32) (int64, []NamedBytes, error) {
	total, err := r.db.Queries.StatusDatabaseBytes(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("reading the database size: %w", err)
	}
	rows, err := r.db.Queries.StatusLargestTables(ctx, tables)
	if err != nil {
		return 0, nil, fmt.Errorf("reading table sizes: %w", err)
	}
	largest := make([]NamedBytes, len(rows))
	for i, row := range rows {
		largest[i] = NamedBytes{Name: row.Name, Bytes: row.Bytes}
	}
	return total, largest, nil
}

func (r *StatusRepository) Activity(ctx context.Context, since time.Time) (sqlc.StatusActivityRow, error) {
	row, err := r.db.Queries.StatusActivity(ctx, since)
	if err != nil {
		return row, fmt.Errorf("counting activity: %w", err)
	}
	return row, nil
}

func (r *StatusRepository) People(ctx context.Context, weekAgo, monthAgo time.Time) (sqlc.StatusPeopleRow, error) {
	row, err := r.db.Queries.StatusPeople(ctx, sqlc.StatusPeopleParams{WeekAgo: weekAgo, MonthAgo: monthAgo})
	if err != nil {
		return row, fmt.Errorf("counting people: %w", err)
	}
	return row, nil
}

// Uploader is a person and the current files that they uploaded.
type Uploader struct {
	Name         string
	LastSignInAt *time.Time
	Files, Bytes int64
}

// LargestUploaders lists the people whose current files use the most space.
func (r *StatusRepository) LargestUploaders(ctx context.Context, limit int32) ([]Uploader, error) {
	rows, err := r.db.Queries.StatusLargestUploaders(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("reading storage per person: %w", err)
	}
	people := make([]Uploader, len(rows))
	for i, row := range rows {
		people[i] = Uploader{Name: row.Name, LastSignInAt: TimestamptzToTimePtr(row.LastSignInAt), Files: row.Files, Bytes: row.Bytes}
	}
	return people, nil
}
