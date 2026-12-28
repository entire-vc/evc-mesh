-- +goose Up

CREATE TABLE IF NOT EXISTS workspace_quotas (
    workspace_id       UUID PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
    max_users          INT NULL CHECK (max_users IS NULL OR max_users >= 0),
    max_agents         INT NULL CHECK (max_agents IS NULL OR max_agents >= 0),
    max_projects       INT NULL CHECK (max_projects IS NULL OR max_projects >= 0),
    max_total_projects INT NULL CHECK (max_total_projects IS NULL OR max_total_projects >= 0),
    max_storage_bytes  BIGINT NULL CHECK (max_storage_bytes IS NULL OR max_storage_bytes >= 0),
    max_tasks          INT NULL CHECK (max_tasks IS NULL OR max_tasks >= 0),
    max_docs           INT NULL CHECK (max_docs IS NULL OR max_docs >= 0),
    max_memories       INT NULL CHECK (max_memories IS NULL OR max_memories >= 0),
    read_only_mode     BOOLEAN NOT NULL DEFAULT FALSE,
    read_only_reason   VARCHAR(64) NULL,
    expires_at         TIMESTAMPTZ NULL,
    last_activity_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_by         VARCHAR(128) NOT NULL DEFAULT '',
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_workspace_quotas_read_only ON workspace_quotas (read_only_mode) WHERE read_only_mode = TRUE;
CREATE INDEX IF NOT EXISTS idx_workspace_quotas_expires_at ON workspace_quotas (expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_workspace_quotas_last_activity_at ON workspace_quotas (last_activity_at);

ALTER TABLE workspace_quotas ENABLE ROW LEVEL SECURITY;
ALTER TABLE workspace_quotas FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_workspace_quotas ON workspace_quotas;
CREATE POLICY rls_workspace_quotas ON workspace_quotas
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

CREATE TABLE IF NOT EXISTS user_quotas (
    user_id              UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    max_owned_workspaces INT NULL CHECK (max_owned_workspaces IS NULL OR max_owned_workspaces >= 0),
    updated_by           VARCHAR(128) NOT NULL DEFAULT '',
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- +goose Down

DROP POLICY IF EXISTS rls_workspace_quotas ON workspace_quotas;
DROP TABLE IF EXISTS user_quotas;
DROP TABLE IF EXISTS workspace_quotas;
