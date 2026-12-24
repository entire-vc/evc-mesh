-- +goose Up
CREATE TABLE prechange_handback_receipts (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    task_id uuid NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    reviewer_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    head_sha text NOT NULL CHECK (head_sha ~ '^[0-9a-f]{40}$'),
    vcs_link_id uuid NOT NULL,
    verdict_comment_id uuid NOT NULL,
    outcome_id uuid NOT NULL UNIQUE,
    request_version bigint NOT NULL CHECK (request_version > 0),
    snapshot text NOT NULL CHECK (snapshot ~ '^[0-9a-f]{64}$'),
    task_version bigint NOT NULL CHECK (task_version > request_version),
    UNIQUE (task_id, head_sha, vcs_link_id, verdict_comment_id)
);

-- Historical IDs survive deletion of the linked evidence or reviewer.
-- Receipts follow the task on hard deletion.
CREATE TRIGGER prechange_handback_receipts_immutable BEFORE UPDATE ON prechange_handback_receipts
    FOR EACH ROW EXECUTE FUNCTION turn_outcomes_append_only();

-- +goose Down
DROP TABLE prechange_handback_receipts;
