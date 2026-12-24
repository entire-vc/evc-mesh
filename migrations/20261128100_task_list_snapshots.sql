-- +goose Up
-- Short-lived, durable pagination snapshots; project access is checked on every
-- read by the existing route, and the query key binds the caller and filters.
CREATE TABLE task_list_snapshots (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    query_key TEXT NOT NULL,
    items JSONB NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL DEFAULT now() + interval '15 minutes'
);
CREATE INDEX task_list_snapshots_expiry ON task_list_snapshots (expires_at);

-- +goose Down
DROP TABLE task_list_snapshots;
