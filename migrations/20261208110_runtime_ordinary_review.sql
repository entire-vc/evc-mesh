-- +goose Up
ALTER TABLE runtime_artifact_provenance ADD COLUMN ordinary_review JSONB;
CREATE TABLE runtime_ordinary_review_fences (
    integration_id UUID NOT NULL,
    artifact_id UUID NOT NULL,
    artifact_revision TEXT NOT NULL,
    reviewer_agent_id UUID NOT NULL,
    merge_request_url TEXT NOT NULL,
    PRIMARY KEY (integration_id, artifact_id, reviewer_agent_id, artifact_revision, merge_request_url),
    FOREIGN KEY (integration_id, artifact_id, artifact_revision)
        REFERENCES runtime_artifact_provenance (integration_id, artifact_id, artifact_revision) ON DELETE CASCADE
);
ALTER TABLE runtime_reservations ADD COLUMN ordinary_review JSONB;

-- +goose Down
ALTER TABLE runtime_reservations DROP COLUMN ordinary_review;
DROP TABLE runtime_ordinary_review_fences;
ALTER TABLE runtime_artifact_provenance DROP COLUMN ordinary_review;
