package model

import (
	"time"

	"github.com/google/uuid"
)

type JobStatus struct {
	ID            string     `json:"id"`
	Description   string     `json:"description"`
	Schedule      string     `json:"schedule"`
	ScheduleHuman string     `json:"schedule_human"`
	Enabled       bool       `json:"enabled"`
	Status        string     `json:"status"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	LastError     *string    `json:"last_error,omitempty"`
	NextRunAt     *time.Time `json:"next_run_at,omitempty"`
	RunCount      int64      `json:"run_count"`
	FailCount     int64      `json:"fail_count"`
}

type JobRun struct {
	ID             uuid.UUID  `json:"id"`
	JobID          string     `json:"job_id"`
	Status         string     `json:"status"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	DurationMs     *int64     `json:"duration_ms,omitempty"`
	ItemsProcessed *int32     `json:"items_processed,omitempty"`
	Error          *string    `json:"error,omitempty"`
	Log            *string    `json:"log,omitempty"`
}
