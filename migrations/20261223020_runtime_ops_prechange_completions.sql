-- +goose Up
CREATE TABLE runtime_ops_prechange_completions (
    reservation_id UUID PRIMARY KEY REFERENCES runtime_reservations(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    claim JSONB NOT NULL,
    recorded_by UUID NOT NULL,
    recorded_by_grant_id UUID NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE UNIQUE INDEX runtime_ops_prechange_completions_request
    ON runtime_ops_prechange_completions (workspace_id, (claim->>'request_id'));
CREATE UNIQUE INDEX runtime_ops_prechange_completions_ship
    ON runtime_ops_prechange_completions (workspace_id, (claim->>'ship_comment_id'));
ALTER TABLE runtime_ops_prechange_completions ENABLE ROW LEVEL SECURITY;
ALTER TABLE runtime_ops_prechange_completions FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_runtime_ops_prechange_completions ON runtime_ops_prechange_completions
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

-- +goose Down
DROP TABLE runtime_ops_prechange_completions;
