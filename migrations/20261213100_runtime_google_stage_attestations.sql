-- +goose Up
CREATE TABLE runtime_google_stage_native (
    integration_id UUID PRIMARY KEY REFERENCES integration_configs(id) ON DELETE CASCADE,
    grant_id UUID NOT NULL REFERENCES agent_workspace_grants(id) ON DELETE CASCADE,
    grant_fingerprint TEXT NOT NULL,
    observed_at BIGINT NOT NULL,
    report JSONB NOT NULL
);
CREATE TABLE runtime_google_stage_spend (
    integration_id UUID NOT NULL REFERENCES integration_configs(id) ON DELETE CASCADE,
    binding_ref TEXT NOT NULL,
    task_id UUID NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    grant_id UUID NOT NULL REFERENCES agent_workspace_grants(id) ON DELETE CASCADE,
    grant_fingerprint TEXT NOT NULL,
    observed_at BIGINT NOT NULL,
    report JSONB NOT NULL,
    PRIMARY KEY (integration_id, binding_ref, task_id)
);

-- +goose Down
DROP TABLE runtime_google_stage_spend;
DROP TABLE runtime_google_stage_native;
