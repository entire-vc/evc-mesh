-- +goose Up
CREATE TABLE runtime_ops_prechange_ship_publications (
    reservation_id UUID PRIMARY KEY REFERENCES runtime_reservations(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    task_id UUID NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    reviewer_id UUID NOT NULL,
    pins JSONB NOT NULL,
    body TEXT NOT NULL,
    -- Keep the receipt and original UUID when the comment is edited or deleted.
    comment_id UUID NOT NULL UNIQUE
);
CREATE INDEX runtime_ops_prechange_ship_task_reviewer
    ON runtime_ops_prechange_ship_publications (task_id, reviewer_id);
CREATE UNIQUE INDEX runtime_ops_prechange_ship_request
    ON runtime_ops_prechange_ship_publications (workspace_id, (pins->>'request_id'));
ALTER TABLE runtime_ops_prechange_ship_publications ENABLE ROW LEVEL SECURITY;
ALTER TABLE runtime_ops_prechange_ship_publications FORCE ROW LEVEL SECURITY;
CREATE POLICY rls_runtime_ops_prechange_ship_publications ON runtime_ops_prechange_ship_publications
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runtime_ops_prechange_completions ADD COLUMN atomic_ship BOOLEAN NOT NULL DEFAULT FALSE;

CREATE FUNCTION lock_runtime_ops_prechange_ship(task UUID, reviewer UUID) RETURNS void
LANGUAGE sql VOLATILE
AS $$ SELECT pg_advisory_xact_lock(hashtextextended('ops-prechange-ship:' || task::text || ':' || reviewer::text, 0)) $$;

-- +goose StatementBegin
CREATE FUNCTION guard_runtime_ops_prechange_ship() RETURNS trigger
LANGUAGE plpgsql VOLATILE
AS $$
BEGIN
    -- Other comment formats keep the normal write path. Both public and
    -- internal comments (including replies) can collide with an exact SHIP.
    IF NEW.author_type <> 'agent'
        OR split_part(NEW.body, E'\n', 1) NOT LIKE 'Verify: SHIP @%'
        OR split_part(NEW.body, E'\n', 2) NOT LIKE 'PRE-CHANGE active ops; request %' THEN
        RETURN NEW;
    END IF;
    PERFORM lock_runtime_ops_prechange_ship(NEW.task_id, NEW.author_id);
    IF EXISTS (
        SELECT 1 FROM runtime_ops_prechange_ship_publications
        WHERE task_id = NEW.task_id AND reviewer_id = NEW.author_id
          AND body COLLATE "C" = NEW.body AND comment_id <> NEW.id
    ) THEN
        RAISE unique_violation USING CONSTRAINT = 'runtime_ops_prechange_ship_duplicate',
            MESSAGE = 'this native ops PRE-CHANGE SHIP already has a protected publication';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER guard_runtime_ops_prechange_ship
    BEFORE INSERT OR UPDATE OF task_id, author_id, author_type, body ON comments
    FOR EACH ROW EXECUTE FUNCTION guard_runtime_ops_prechange_ship();

-- +goose Down
DROP TRIGGER guard_runtime_ops_prechange_ship ON comments;
DROP FUNCTION guard_runtime_ops_prechange_ship();
DROP FUNCTION lock_runtime_ops_prechange_ship(UUID, UUID);
ALTER TABLE runtime_ops_prechange_completions DROP COLUMN atomic_ship;
DROP TABLE runtime_ops_prechange_ship_publications;
