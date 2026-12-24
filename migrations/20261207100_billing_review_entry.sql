-- +goose Up
-- No authority is provisioned by this migration. Granting or revoking one is
-- an operator action after the exact build and inputs have been approved.
CREATE TABLE billing_review_entry_authorities (
    id uuid PRIMARY KEY,
    task_id uuid NOT NULL CHECK (task_id = '33ca26ed-d1c1-4eea-bdc7-6d5f45a0ccae'),
    direction text NOT NULL CHECK (direction IN ('enter', 'rollback')),
    actor_id uuid NOT NULL CHECK (actor_id = '99a835df-fe8c-424b-84c5-949595fb9eb2'),
    operation_id uuid NOT NULL UNIQUE,
    owner_id uuid NOT NULL,
    build_sha text NOT NULL CHECK (build_sha ~ '^[0-9a-f]{40}$'),
    request_sha256 text NOT NULL CHECK (request_sha256 ~ '^[0-9a-f]{64}$'),
    assignment_sha256 text NOT NULL CHECK (assignment_sha256 ~ '^[0-9a-f]{64}$'),
    vcs_inventory_sha256 text NOT NULL CHECK (vcs_inventory_sha256 ~ '^[0-9a-f]{64}$'),
    gate_sha256 text NOT NULL CHECK (gate_sha256 ~ '^[0-9a-f]{64}$'),
    approval_ref text NOT NULL CHECK (btrim(approval_ref) <> ''),
    valid_from timestamptz NOT NULL,
    expires_at timestamptz NOT NULL CHECK (expires_at > valid_from),
    revoked_at timestamptz
);

CREATE TABLE billing_review_entry_receipts (
    id uuid PRIMARY KEY,
    task_id uuid NOT NULL CHECK (task_id = '33ca26ed-d1c1-4eea-bdc7-6d5f45a0ccae'),
    operation_id uuid NOT NULL UNIQUE,
    direction text NOT NULL CHECK (direction IN ('enter', 'rollback')),
    authority_id uuid NOT NULL UNIQUE REFERENCES billing_review_entry_authorities(id),
    payload jsonb NOT NULL,
    UNIQUE (task_id, direction)
);

CREATE TABLE billing_review_entry_observations (
    receipt_id uuid NOT NULL REFERENCES billing_review_entry_receipts(id),
    state text NOT NULL CHECK (state IN ('verified', 'invalidated', 'closed')),
    reason text NOT NULL,
    observed_at timestamptz NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (receipt_id, state)
);

-- +goose StatementBegin
CREATE FUNCTION billing_review_entry_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'billing review entry receipts are immutable';
END
$$;
-- +goose StatementEnd

CREATE TRIGGER billing_review_entry_immutable
BEFORE UPDATE OR DELETE ON billing_review_entry_receipts
FOR EACH ROW EXECUTE FUNCTION billing_review_entry_immutable();

CREATE TRIGGER billing_review_entry_observation_immutable
BEFORE UPDATE OR DELETE ON billing_review_entry_observations
FOR EACH ROW EXECUTE FUNCTION billing_review_entry_immutable();

-- Assignment writers normally update the task first. Independent history and
-- wait writes also take the task fence. A transaction that already touched
-- this task has already invalidated the previous version.
-- +goose StatementBegin
CREATE FUNCTION billing_review_entry_touch_task() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    scoped_id constant uuid := '33ca26ed-d1c1-4eea-bdc7-6d5f45a0ccae';
    affects_scope boolean := false;
BEGIN
    IF TG_TABLE_NAME = 'billing_review_entry_authorities' THEN
        IF TG_OP = 'DELETE' THEN
            RAISE EXCEPTION 'billing review entry GO is retained for audit';
        END IF;
        IF TG_OP = 'UPDATE' THEN
            IF OLD.revoked_at IS NOT NULL OR NEW.revoked_at IS NULL
               OR (to_jsonb(OLD) - 'revoked_at') IS DISTINCT FROM (to_jsonb(NEW) - 'revoked_at') THEN
                RAISE EXCEPTION 'billing review entry GO can only be revoked';
            END IF;
        END IF;
    END IF;
    IF TG_TABLE_NAME = 'activity_log' THEN
        IF TG_OP <> 'INSERT' THEN
            affects_scope := OLD.entity_type = 'task' AND OLD.entity_id = scoped_id AND OLD.action = 'task.assigned';
        END IF;
        IF TG_OP <> 'DELETE' THEN
            affects_scope := affects_scope OR (NEW.entity_type = 'task' AND NEW.entity_id = scoped_id AND NEW.action = 'task.assigned');
        END IF;
    ELSE
        IF TG_OP <> 'INSERT' THEN
            affects_scope := OLD.task_id = scoped_id;
        END IF;
        IF TG_OP <> 'DELETE' THEN
            affects_scope := affects_scope OR NEW.task_id = scoped_id;
        END IF;
    END IF;
    IF affects_scope THEN
        PERFORM 1 FROM tasks WHERE id = scoped_id FOR NO KEY UPDATE;
        IF TG_TABLE_NAME <> 'billing_review_entry_authorities' OR TG_OP <> 'INSERT' THEN
            UPDATE tasks SET version = version WHERE id = scoped_id
                AND xmin::text::bigint <> mod(pg_current_xact_id()::text::bigint, 4294967296);
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER billing_review_entry_assignment_fence
BEFORE INSERT OR UPDATE OR DELETE ON activity_log
FOR EACH ROW EXECUTE FUNCTION billing_review_entry_touch_task();

CREATE TRIGGER billing_review_entry_wait_fence
BEFORE INSERT OR UPDATE OR DELETE ON task_waits
FOR EACH ROW EXECUTE FUNCTION billing_review_entry_touch_task();

CREATE TRIGGER billing_review_entry_authority_fence
BEFORE INSERT OR UPDATE OR DELETE ON billing_review_entry_authorities
FOR EACH ROW EXECUTE FUNCTION billing_review_entry_touch_task();

-- The receipt stays auditable after leaving its review status. Re-entering
-- that same status on another MR head starts an ordinary review cycle.
-- +goose StatementBegin
CREATE FUNCTION billing_review_entry_active_receipt(scoped_task uuid, review_status uuid)
RETURNS uuid LANGUAGE sql VOLATILE AS $$
    SELECT r.id FROM billing_review_entry_receipts r
    WHERE r.task_id = scoped_task AND r.direction = 'enter'
      AND r.payload->>'to_status_id' = review_status::text
      AND NOT EXISTS (SELECT 1 FROM billing_review_entry_receipts b
                      WHERE b.task_id = r.task_id AND b.direction = 'rollback')
      AND NOT EXISTS (SELECT 1 FROM billing_review_entry_observations o
                      WHERE o.receipt_id = r.id AND o.state = 'closed')
$$;
-- +goose StatementEnd

-- Every task-row writer shares the fence. Only the transaction that locked
-- and revalidated the receipt, its dependencies and the reviewer can assign.
-- +goose StatementBegin
CREATE FUNCTION billing_review_entry_guard_assignment() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    receipt uuid := billing_review_entry_active_receipt(OLD.id, OLD.status_id);
BEGIN
    IF receipt IS NULL THEN
        RETURN NEW;
    END IF;
    -- This marker is available only to the ordinary checkout-backed handoff
    -- from the reviewer previously assigned by the receipt-bound CAS.
    IF OLD.assignee_id = '22824c42-f6b1-43da-84d0-30828e0dc400'
       AND OLD.assignee_type = 'agent' AND OLD.assigned_by = 'rule'
       AND OLD.checked_out_by = OLD.assignee_id AND NEW.checked_out_by IS NULL
       AND NEW.checkout_token IS NULL AND NEW.checkout_expires IS NULL AND NEW.checkout_acquired_at IS NULL
       AND NEW.status_id IS DISTINCT FROM OLD.status_id
       AND NEW.assignee_id IS NOT NULL AND NEW.assignee_id IS DISTINCT FROM OLD.assignee_id
       AND NEW.assignee_type = 'agent' AND NEW.assigned_by = 'system'
       AND current_setting('mesh.billing_review_entry_handoff', true)
           = concat(receipt, '/', OLD.version, '/', NEW.assignee_id, '/', NEW.status_id) THEN
        RETURN NEW;
    END IF;
    IF (NEW.assignee_id, NEW.assignee_type, NEW.assigned_by)
           IS DISTINCT FROM (OLD.assignee_id, OLD.assignee_type, OLD.assigned_by)
       AND (NEW.status_id IS DISTINCT FROM OLD.status_id
            OR NEW.assignee_id IS DISTINCT FROM '22824c42-f6b1-43da-84d0-30828e0dc400'::uuid
            OR NEW.assignee_type IS DISTINCT FROM 'agent' OR NEW.assigned_by IS DISTINCT FROM 'rule'
            OR current_setting('mesh.billing_review_entry_assignment', true)
               IS DISTINCT FROM concat(receipt, '/', OLD.version, '/', NEW.assignee_id)) THEN
        RAISE EXCEPTION 'review entry assignment requires current receipt authorization'
            USING ERRCODE = '23514', CONSTRAINT = 'billing_review_entry_assignment_guard';
    END IF;
    IF NEW.status_id IS DISTINCT FROM OLD.status_id
       AND OLD.assignee_id = '99a835df-fe8c-424b-84c5-949595fb9eb2'
       AND current_setting('mesh.billing_review_entry_rollback', true) IS DISTINCT FROM receipt::text THEN
        RAISE EXCEPTION 'review entry departure before assignment requires the protected rollback'
            USING ERRCODE = '23514', CONSTRAINT = 'billing_review_entry_assignment_guard';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER billing_review_entry_guard_assignment
BEFORE UPDATE ON tasks FOR EACH ROW
WHEN (OLD.id = '33ca26ed-d1c1-4eea-bdc7-6d5f45a0ccae'
      AND (OLD.status_id, OLD.assignee_id, OLD.assignee_type, OLD.assigned_by)
          IS DISTINCT FROM (NEW.status_id, NEW.assignee_id, NEW.assignee_type, NEW.assigned_by))
EXECUTE FUNCTION billing_review_entry_guard_assignment();

-- +goose StatementBegin
CREATE FUNCTION billing_review_entry_close_cycle() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    receipt uuid := billing_review_entry_active_receipt(OLD.id, OLD.status_id);
BEGIN
    IF receipt IS NOT NULL THEN
        INSERT INTO billing_review_entry_observations(receipt_id, state, reason, observed_at)
        VALUES (receipt, 'closed', 'review_status_left', clock_timestamp());
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER billing_review_entry_close_cycle
AFTER UPDATE ON tasks FOR EACH ROW
WHEN (OLD.id = '33ca26ed-d1c1-4eea-bdc7-6d5f45a0ccae' AND OLD.status_id IS DISTINCT FROM NEW.status_id)
EXECUTE FUNCTION billing_review_entry_close_cycle();

-- Ordinary runtime beacons are version-neutral. A semantic change to the
-- scoped guard must invalidate the fresh version returned to the Router.
-- +goose StatementBegin
CREATE FUNCTION billing_review_entry_runtime_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.version = OLD.version
       AND (NEW.runtime_state->>'kind', NEW.runtime_state->'constraints')
           IS DISTINCT FROM (OLD.runtime_state->>'kind', OLD.runtime_state->'constraints')
       AND billing_review_entry_active_receipt(NEW.id, NEW.status_id) IS NOT NULL THEN
        NEW.version := OLD.version + 1;
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER zz_billing_review_entry_runtime_version
BEFORE UPDATE OF runtime_state ON tasks FOR EACH ROW
WHEN (OLD.id = '33ca26ed-d1c1-4eea-bdc7-6d5f45a0ccae')
EXECUTE FUNCTION billing_review_entry_runtime_version();

-- +goose Down
-- Keep the audit trail on installation rollback. A down migration is valid
-- only on a database where the scoped operation never ran (or after a later
-- migration already dropped the tables cleanly).
-- +goose StatementBegin
DO $$
DECLARE
    has_receipts boolean := false;
BEGIN
    IF to_regclass('billing_review_entry_receipts') IS NOT NULL THEN
        EXECUTE 'SELECT EXISTS (SELECT 1 FROM billing_review_entry_receipts)' INTO has_receipts;
        IF has_receipts THEN
            RAISE EXCEPTION 'billing review entry receipts must be retained';
        END IF;
    END IF;
    IF to_regclass('billing_review_entry_authorities') IS NOT NULL THEN
        DROP TRIGGER IF EXISTS billing_review_entry_authority_fence ON billing_review_entry_authorities;
    END IF;
END
$$;
-- +goose StatementEnd
DROP TRIGGER IF EXISTS zz_billing_review_entry_runtime_version ON tasks;
DROP FUNCTION IF EXISTS billing_review_entry_runtime_version();
DROP TRIGGER IF EXISTS billing_review_entry_close_cycle ON tasks;
DROP FUNCTION IF EXISTS billing_review_entry_close_cycle();
DROP TRIGGER IF EXISTS billing_review_entry_guard_assignment ON tasks;
DROP FUNCTION IF EXISTS billing_review_entry_guard_assignment();
DROP FUNCTION IF EXISTS billing_review_entry_active_receipt(uuid, uuid);
DROP TRIGGER IF EXISTS billing_review_entry_wait_fence ON task_waits;
DROP TRIGGER IF EXISTS billing_review_entry_assignment_fence ON activity_log;
DROP FUNCTION IF EXISTS billing_review_entry_touch_task();
DROP TABLE IF EXISTS billing_review_entry_observations;
DROP TABLE IF EXISTS billing_review_entry_receipts;
DROP FUNCTION IF EXISTS billing_review_entry_immutable();
DROP TABLE IF EXISTS billing_review_entry_authorities;
