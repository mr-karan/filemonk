-- Activities table for user-facing activity stream and task tracking
-- Inspired by Paperless-ngx task tracking and Nextcloud activity stream

CREATE TYPE activity_status AS ENUM ('pending', 'started', 'success', 'failed');

CREATE TABLE activities (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    
    -- Who performed the action
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    user_name VARCHAR(255),  -- Denormalized for display even if user deleted
    
    -- What was affected (optional, for user-specific feeds)
    affected_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    
    -- Context
    project_id UUID REFERENCES projects(id) ON DELETE CASCADE,
    project_name VARCHAR(255),  -- Denormalized
    
    -- Action details
    action VARCHAR(100) NOT NULL,  -- e.g., 'file.upload', 'folder.create', 'share.create'
    
    -- Task tracking (Paperless-ngx style)
    status activity_status NOT NULL DEFAULT 'success',
    
    -- Resource info
    resource_type VARCHAR(50),  -- 'file', 'folder', 'share', 'user', 'project'
    resource_id UUID,
    resource_name VARCHAR(500),  -- Denormalized for display
    
    -- Additional context (flexible JSON)
    metadata JSONB DEFAULT '{}',
    
    -- Result/error message
    result_message TEXT,
    
    -- User acknowledgment (for task notifications)
    acknowledged BOOLEAN DEFAULT FALSE,
    acknowledged_at TIMESTAMP WITH TIME ZONE,
    
    -- Timestamps
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    started_at TIMESTAMP WITH TIME ZONE,
    completed_at TIMESTAMP WITH TIME ZONE
);

-- Indexes for common queries
CREATE INDEX idx_activities_user ON activities(user_id, created_at DESC);
CREATE INDEX idx_activities_affected_user ON activities(affected_user_id, created_at DESC);
CREATE INDEX idx_activities_project ON activities(project_id, created_at DESC);
CREATE INDEX idx_activities_status ON activities(status) WHERE status != 'success';
CREATE INDEX idx_activities_unacknowledged ON activities(user_id, acknowledged) WHERE acknowledged = FALSE;
CREATE INDEX idx_activities_action ON activities(action);
CREATE INDEX idx_activities_created ON activities(created_at DESC);
CREATE INDEX idx_activities_resource ON activities(resource_type, resource_id);

-- Composite index for filtered queries
CREATE INDEX idx_activities_filter ON activities(project_id, action, status, created_at DESC);
