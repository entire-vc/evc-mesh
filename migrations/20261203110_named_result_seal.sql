-- +goose Up
ALTER TABLE task_waits ADD COLUMN result_manifest jsonb;
ALTER TABLE task_waits ADD CONSTRAINT task_waits_result_proof CHECK (
    (result_manifest IS NULL OR (kind='result' AND resolved_at IS NOT NULL
        AND resolution IS NOT NULL AND resolution IN ('met','invalid') AND jsonb_typeof(result_manifest)='object'))
    AND (kind<>'result' OR resolution IS DISTINCT FROM 'met' OR result_manifest IS NOT NULL));

-- Every publication/deletion shares the source lock with claim. Unrelated TR
-- metadata updates need no lock: the reserved event is already immutable.
-- +goose StatementBegin
CREATE FUNCTION serialize_named_result_publication() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE source_id uuid;
BEGIN
    IF TG_OP='DELETE' THEN
        IF NOT (OLD.metadata ? 'mesh_named_result') THEN RETURN OLD; END IF;
        source_id := OLD.task_id;
    ELSE
        IF NOT (NEW.metadata ? 'mesh_named_result') THEN RETURN NEW; END IF;
        source_id := NEW.task_id;
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('mesh-named-result:' || source_id::text,0));
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER artifacts_named_result_publication BEFORE INSERT OR DELETE ON artifacts
    FOR EACH ROW EXECUTE FUNCTION serialize_named_result_publication();

-- +goose StatementBegin
CREATE FUNCTION protect_named_result_manifest() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' THEN
        IF OLD.result_manifest IS NOT NULL THEN
            RAISE EXCEPTION 'named result manifest and delivery receipt are immutable' USING ERRCODE='23514';
        END IF;
        RETURN OLD;
    END IF;
    IF OLD.result_manifest IS NOT NULL AND
       (NEW.result_manifest IS DISTINCT FROM OLD.result_manifest OR
        (NEW.target_task_id IS NOT NULL AND NEW.target_task_id IS DISTINCT FROM OLD.target_task_id) OR
        ROW(NEW.id,NEW.task_id,NEW.agent_id,NEW.session_id,NEW.resolved_at,NEW.resolution,NEW.resolved_by,NEW.resolve_cause,
            NEW.result_name,NEW.result_head_sha,NEW.result_preview_ref,NEW.result_publisher_id)
        IS DISTINCT FROM
        ROW(OLD.id,OLD.task_id,OLD.agent_id,OLD.session_id,OLD.resolved_at,OLD.resolution,OLD.resolved_by,OLD.resolve_cause,
            OLD.result_name,OLD.result_head_sha,OLD.result_preview_ref,OLD.result_publisher_id)) THEN
        RAISE EXCEPTION 'named result manifest and delivery receipt are immutable' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER task_waits_named_result_manifest BEFORE UPDATE OR DELETE ON task_waits
    FOR EACH ROW EXECUTE FUNCTION protect_named_result_manifest();

-- +goose Down
LOCK TABLE task_waits, artifacts IN SHARE ROW EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM task_waits WHERE kind='result' OR result_manifest IS NOT NULL)
       OR EXISTS (SELECT 1 FROM artifacts WHERE metadata ? 'mesh_named_result') THEN
        RAISE EXCEPTION 'named result receipts exist: retain seal schema; rollback binaries only';
    END IF;
END $$;
-- +goose StatementEnd
DROP TRIGGER task_waits_named_result_manifest ON task_waits;
DROP FUNCTION protect_named_result_manifest();
DROP TRIGGER artifacts_named_result_publication ON artifacts;
DROP FUNCTION serialize_named_result_publication();
ALTER TABLE task_waits DROP CONSTRAINT task_waits_result_proof;
ALTER TABLE task_waits DROP COLUMN result_manifest;
