-- +goose Up
CREATE TABLE runtime_ops_prechange_assignments (
    request_id UUID PRIMARY KEY,
    generation BIGINT GENERATED ALWAYS AS IDENTITY,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    integration_id UUID NOT NULL REFERENCES integration_configs(id) ON DELETE CASCADE,
    binding_ref TEXT NOT NULL,
    task_id UUID NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    owner_id UUID NOT NULL,
    reviewer_id UUID NOT NULL,
    profile_ref TEXT NOT NULL,
    catalog_revision BIGINT NOT NULL,
    catalog_digest TEXT NOT NULL,
    status_id UUID NOT NULL,
    human_gate BOOLEAN NOT NULL,
    input_revision BIGINT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    CHECK (owner_id <> reviewer_id)
);
CREATE INDEX runtime_ops_prechange_assignments_task ON runtime_ops_prechange_assignments(task_id);
ALTER TABLE runtime_ops_prechange_assignments ENABLE ROW LEVEL SECURITY;
ALTER TABLE runtime_ops_prechange_assignments FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_runtime_ops_prechange_assignments ON runtime_ops_prechange_assignments
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runtime_reservations ADD COLUMN ops_prechange_owner_id UUID;
ALTER TABLE runtime_reservations ADD CONSTRAINT runtime_reservations_ops_prechange_request_required
    CHECK (ops_prechange_owner_id IS NULL OR (checkout_request_id IS NOT NULL AND ops_prechange_owner_id <> agent_id));
DROP INDEX runtime_reservations_active_task;
CREATE UNIQUE INDEX runtime_reservations_active_task ON runtime_reservations(task_id)
    WHERE state IN ('reserved','consumed') AND ops_prechange_owner_id IS NULL;
CREATE UNIQUE INDEX runtime_reservations_active_ops_prechange ON runtime_reservations(task_id)
    WHERE state IN ('reserved','consumed') AND ops_prechange_owner_id IS NOT NULL;
CREATE UNIQUE INDEX runtime_reservations_ops_prechange_request ON runtime_reservations(checkout_request_id)
    WHERE ops_prechange_owner_id IS NOT NULL;

-- +goose Down
-- A rollback must wait for released/expired review slots, since only a proven
-- stop may free consumed capacity. Dropping the new tables also drops replay.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM runtime_reservations WHERE ops_prechange_owner_id IS NOT NULL AND state IN ('reserved','consumed')) THEN
        RAISE EXCEPTION 'drain active ops-prechange reservations before rollback';
    END IF;
END $$;
-- +goose StatementEnd
DELETE FROM runtime_reservations WHERE ops_prechange_owner_id IS NOT NULL;
DROP INDEX runtime_reservations_ops_prechange_request;
DROP INDEX runtime_reservations_active_ops_prechange;
DROP INDEX runtime_reservations_active_task;
ALTER TABLE runtime_reservations DROP COLUMN ops_prechange_owner_id;
CREATE UNIQUE INDEX runtime_reservations_active_task ON runtime_reservations(task_id)
    WHERE state IN ('reserved','consumed');
DROP TABLE runtime_ops_prechange_assignments;
