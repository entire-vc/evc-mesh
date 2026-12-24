-- +goose Up
-- A result is a passive observer, never an edge in the completion graph.
ALTER TABLE task_waits
    ADD COLUMN result_name text,
    ADD COLUMN result_head_sha text,
    ADD COLUMN result_preview_ref text,
    ADD COLUMN result_publisher_id uuid;

ALTER TABLE task_waits DROP CONSTRAINT task_waits_kind_check;
ALTER TABLE task_waits ADD CONSTRAINT task_waits_kind_check CHECK (
    kind IN ('card', 'mr', 'pipeline', 'time', 'decision', 'human', 'merge', 'registered', 'manual', 'result'));

-- The source FK can become NULL on physical deletion, as for card waits;
-- registration requires it transactionally. Publisher is a frozen UUID, not
-- a cascading FK or a read of the source's later assignment.
ALTER TABLE task_waits ADD CONSTRAINT task_waits_result_binding CHECK (
    (kind = 'result' AND result_name IS NOT NULL AND char_length(btrim(result_name)) BETWEEN 1 AND 500
        AND result_head_sha IS NOT NULL AND result_head_sha ~ '^([0-9a-f]{40}|[0-9a-f]{64})$'
        AND result_preview_ref IS NOT NULL AND char_length(result_preview_ref) BETWEEN 1 AND 2048
        AND result_publisher_id IS NOT NULL AND result_publisher_id <> '00000000-0000-0000-0000-000000000000'::uuid)
    OR (kind <> 'result' AND result_name IS NULL AND result_head_sha IS NULL
        AND result_preview_ref IS NULL AND result_publisher_id IS NULL));
ALTER TABLE task_waits ADD CONSTRAINT task_waits_result_only CHECK (kind <> 'result' OR (
    target_condition IS NULL AND criterion IS NULL AND vcs_link_id IS NULL AND provider IS NULL
    AND project_path IS NULL AND mr_iid IS NULL AND pipeline_id IS NULL AND cardinality(required_jobs) = 0
    AND until_state IS NULL AND until_at IS NULL AND event_ref IS NULL AND evidence_source IS NULL
    AND evidence_why IS NULL AND until_at_offset IS NULL AND evidence_status IS NULL
    AND after_sha IS NULL AND after_pipeline_id IS NULL AND after_status IS NULL
    AND registration IS NULL AND registration_ref IS NULL AND decision_request_id IS NULL
    AND human_gate_ref IS NULL AND addressee IS NULL AND question IS NULL AND NOT server_observed
    AND dependency_id IS NULL AND dependency_generation IS NULL AND dependency_owned IS NULL));

-- +goose StatementBegin
CREATE FUNCTION protect_named_result_artifact() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Presence is significant: adding even a null envelope to an old artifact
    -- cannot turn old content into a newly authenticated result.
    IF (OLD.metadata ? 'mesh_named_result') IS DISTINCT FROM (NEW.metadata ? 'mesh_named_result')
       OR (OLD.metadata -> 'mesh_named_result') IS DISTINCT FROM (NEW.metadata -> 'mesh_named_result')
       OR ROW(OLD.id, OLD.task_id, OLD.name, OLD.uploaded_by, OLD.uploaded_by_type, OLD.artifact_type, OLD.created_at)
          IS DISTINCT FROM
          ROW(NEW.id, NEW.task_id, NEW.name, NEW.uploaded_by, NEW.uploaded_by_type, NEW.artifact_type, NEW.created_at) THEN
        RAISE EXCEPTION 'artifact result envelope and identity are immutable after INSERT' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER artifacts_named_result_immutable BEFORE UPDATE ON artifacts
    FOR EACH ROW EXECUTE FUNCTION protect_named_result_artifact();

-- +goose Down
-- Never drop a binding or remove its envelope protection while receipts exist.
-- Operational rollback retains this additive schema and returns old binaries.
-- Serialize the guard with INSERT/UPDATE for the whole migration transaction.
LOCK TABLE task_waits, artifacts IN SHARE ROW EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM task_waits WHERE kind = 'result')
       OR EXISTS (SELECT 1 FROM artifacts WHERE metadata ? 'mesh_named_result') THEN
        RAISE EXCEPTION 'named result receipts exist: retain additive schema; rollback binaries only';
    END IF;
END $$;
-- +goose StatementEnd
DROP TRIGGER artifacts_named_result_immutable ON artifacts;
DROP FUNCTION protect_named_result_artifact();
ALTER TABLE task_waits DROP CONSTRAINT task_waits_result_only;
ALTER TABLE task_waits DROP CONSTRAINT task_waits_result_binding;
ALTER TABLE task_waits DROP CONSTRAINT task_waits_kind_check;
ALTER TABLE task_waits ADD CONSTRAINT task_waits_kind_check CHECK (
    kind IN ('card', 'mr', 'pipeline', 'time', 'decision', 'human', 'merge', 'registered', 'manual'));
ALTER TABLE task_waits DROP COLUMN result_name, DROP COLUMN result_head_sha,
    DROP COLUMN result_preview_ref, DROP COLUMN result_publisher_id;
