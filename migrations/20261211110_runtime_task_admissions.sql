-- +goose Up
CREATE TABLE runtime_task_admissions (
    integration_id UUID NOT NULL REFERENCES integration_configs(id) ON DELETE CASCADE,
    binding_ref TEXT NOT NULL,
    profile_ref TEXT NOT NULL,
    task_id UUID NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    agent_id UUID NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    grant_fingerprint TEXT NOT NULL,
    model TEXT NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    catalog_revision BIGINT NOT NULL,
    catalog_digest TEXT NOT NULL,
    enabled BOOLEAN NOT NULL,
    reservation_id UUID,
    updated_by UUID NOT NULL REFERENCES users(id),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (integration_id, binding_ref, profile_ref, task_id)
);
CREATE UNIQUE INDEX runtime_task_admissions_enabled_profile
    ON runtime_task_admissions(integration_id, binding_ref, profile_ref) WHERE enabled;
ALTER TABLE runtime_reservations ADD COLUMN task_scoped BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE runtime_reservations DROP COLUMN task_scoped;
DROP TABLE runtime_task_admissions;
