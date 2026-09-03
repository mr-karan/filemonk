-- Background job tracking tables
-- Stores job metadata and individual run history for the built-in scheduler.

CREATE TYPE job_status AS ENUM ('idle', 'running', 'failed');

CREATE TABLE background_jobs (
    id              TEXT PRIMARY KEY,           -- stable job identifier e.g. "ttl_reaper"
    description     TEXT NOT NULL DEFAULT '',
    schedule        VARCHAR(100) NOT NULL,       -- cron expression
    enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    status          TEXT NOT NULL DEFAULT 'idle',
    last_run_at     TIMESTAMP WITH TIME ZONE,
    last_success_at TIMESTAMP WITH TIME ZONE,
    last_error      TEXT,
    next_run_at     TIMESTAMP WITH TIME ZONE,
    run_count       INTEGER NOT NULL DEFAULT 0,
    fail_count      INTEGER NOT NULL DEFAULT 0,
    created_at      TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

CREATE TABLE job_runs (
    id              UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    job_id          TEXT NOT NULL REFERENCES background_jobs(id) ON DELETE CASCADE,
    status          TEXT NOT NULL,              -- 'success' | 'failed'
    started_at      TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    finished_at     TIMESTAMP WITH TIME ZONE,
    duration_ms     BIGINT,
    items_processed INTEGER,
    error           TEXT,
    log             TEXT
);

CREATE INDEX idx_job_runs_job       ON job_runs(job_id, started_at DESC);
CREATE INDEX idx_job_runs_started   ON job_runs(started_at DESC);
