-- +goose Up
CREATE TABLE result_observer_grants (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL REFERENCES workspaces(id),
    target_task_id uuid NOT NULL REFERENCES tasks(id),
    receiver_task_id uuid NOT NULL REFERENCES tasks(id),
    consumer_agent_id uuid NOT NULL REFERENCES agents(id),
    result_publisher_id uuid NOT NULL REFERENCES agents(id),
    source_project_id uuid NOT NULL REFERENCES projects(id),
    receiver_project_id uuid NOT NULL REFERENCES projects(id),
    result_name text NOT NULL CHECK (length(result_name) BETWEEN 1 AND 500),
    result_head_sha text NOT NULL CHECK (result_head_sha ~ '^([0-9a-f]{40}|[0-9a-f]{64})$'),
    result_preview_ref text NOT NULL CHECK (length(result_preview_ref) BETWEEN 1 AND 2048),
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz,
    CHECK (target_task_id<>receiver_task_id)
);
-- Bound index entries even for maximum-length Unicode bindings. The repository
-- verifies the full binding on conflict; a digest collision refuses, never aliases.
CREATE UNIQUE INDEX result_observer_grants_binding ON result_observer_grants
    (target_task_id,receiver_task_id,consumer_agent_id,md5(result_name),result_head_sha,md5(result_preview_ref),result_publisher_id);
-- Workspace-role changes, including replacing legacy home access with a viewer
-- connection, use the same membership gate as revoke/delete. Readers
-- never lock a connection row while holding this gate (the writer owns it first).
-- +goose StatementBegin
CREATE FUNCTION lock_result_observer_role() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' THEN
        PERFORM card_wait_membership_lock(NEW.agent_id,NEW.workspace_id,true);
        RETURN NEW;
    END IF;
    PERFORM card_wait_membership_lock(OLD.agent_id,OLD.workspace_id,true);
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER aa_result_observer_role BEFORE INSERT OR UPDATE OF role ON agent_workspace_grants
    FOR EACH ROW EXECUTE FUNCTION lock_result_observer_role();
ALTER TABLE task_waits ADD COLUMN result_observer_grant_id uuid REFERENCES result_observer_grants(id);
ALTER TABLE task_waits ADD CONSTRAINT task_waits_observer_result_only CHECK (result_observer_grant_id IS NULL OR kind='result');

-- Bindings and revocations are permanent audit records. A repeated create cannot
-- reactivate a revoked exact binding. Retain the seal's original grant pointer.
-- +goose StatementBegin
CREATE FUNCTION protect_result_observer_grant() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' THEN
        RAISE EXCEPTION 'result observer grants are immutable audit records' USING ERRCODE='23514';
    END IF;
    IF (to_jsonb(NEW)-'revoked_at') IS DISTINCT FROM (to_jsonb(OLD)-'revoked_at')
       OR (OLD.revoked_at IS NOT NULL AND NEW.revoked_at IS DISTINCT FROM OLD.revoked_at) THEN
        RAISE EXCEPTION 'result observer binding and revocation are immutable' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER result_observer_grants_immutable BEFORE UPDATE OR DELETE ON result_observer_grants
    FOR EACH ROW EXECUTE FUNCTION protect_result_observer_grant();
-- +goose StatementBegin
CREATE FUNCTION protect_result_observer_wait() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.result_observer_grant_id IS DISTINCT FROM NEW.result_observer_grant_id THEN
        RAISE EXCEPTION 'result observer authorization is immutable' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER task_waits_observer_immutable BEFORE UPDATE OF result_observer_grant_id ON task_waits
    FOR EACH ROW EXECUTE FUNCTION protect_result_observer_wait();

-- +goose Down
LOCK TABLE result_observer_grants, task_waits IN SHARE ROW EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM result_observer_grants) THEN
        RAISE EXCEPTION 'observer receipts exist: retain additive schema and observer-aware API; operational rollback uses revoke';
    END IF;
END $$;
-- +goose StatementEnd
DROP TRIGGER task_waits_observer_immutable ON task_waits;
DROP FUNCTION protect_result_observer_wait();
ALTER TABLE task_waits DROP CONSTRAINT task_waits_observer_result_only;
ALTER TABLE task_waits DROP COLUMN result_observer_grant_id;
DROP TABLE result_observer_grants;
DROP FUNCTION protect_result_observer_grant();
DROP TRIGGER aa_result_observer_role ON agent_workspace_grants;
DROP FUNCTION lock_result_observer_role();
