-- +goose Up
CREATE TABLE task_prechange_routes (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    task_id UUID NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL,
    project_id UUID NOT NULL,
    state TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'signed', 'superseded', 'closed')),
    version INTEGER NOT NULL DEFAULT 2 CHECK (version = 2),
    author_id UUID NOT NULL,
    author_lane TEXT NOT NULL,
    reviewer_id UUID NOT NULL,
    reviewer_lane TEXT NOT NULL,
    artifact_id UUID NOT NULL,
    artifact_sha256 TEXT NOT NULL CHECK (artifact_sha256 ~ '^[0-9a-f]{64}$'),
    repo TEXT NOT NULL,
    head_sha TEXT NOT NULL CHECK (head_sha ~ '^[0-9a-f]{40}$'),
    base_sha TEXT CHECK (base_sha ~ '^[0-9a-f]{40}$'),
    provenance_revision TEXT NOT NULL CHECK (provenance_revision ~ '^[0-9a-f]{64}$'),
    profile_id TEXT NOT NULL,
    account_ref TEXT NOT NULL,
    harness TEXT NOT NULL,
    exec_kind TEXT NOT NULL,
    provider TEXT NOT NULL,
    family TEXT NOT NULL,
    binding_fingerprint TEXT NOT NULL,
    prechange_digest TEXT NOT NULL,
    requires_mesh_artifact BOOLEAN NOT NULL DEFAULT false,
    metadata JSONB NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    closed_at TIMESTAMPTZ,
    closed_reason TEXT,
    CHECK ((state = 'active' AND closed_at IS NULL AND closed_reason IS NULL) OR
           (state <> 'active' AND closed_at IS NOT NULL AND closed_reason IS NOT NULL))
);

CREATE UNIQUE INDEX task_prechange_routes_one_active ON task_prechange_routes (task_id) WHERE state = 'active';
CREATE INDEX task_prechange_routes_history ON task_prechange_routes (task_id, created_at DESC, id);

-- +goose StatementBegin
CREATE FUNCTION close_task_prechange_route() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    category TEXT;
BEGIN
    SELECT s.category INTO category FROM task_statuses s WHERE s.id = NEW.status_id;
    IF category IN ('done', 'cancelled') THEN
        UPDATE task_prechange_routes
        SET state = 'closed', closed_reason = 'task_' || category,
            closed_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE task_id = NEW.id AND state = 'active';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER task_prechange_route_terminal
AFTER UPDATE OF status_id ON tasks
FOR EACH ROW WHEN (OLD.status_id IS DISTINCT FROM NEW.status_id)
EXECUTE FUNCTION close_task_prechange_route();

-- +goose Down
DROP TRIGGER task_prechange_route_terminal ON tasks;
DROP FUNCTION close_task_prechange_route();
DROP TABLE task_prechange_routes;
