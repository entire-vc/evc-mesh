-- +goose Up
-- These invoker functions run under the caller's FORCE RLS policies. Each lookup
-- restores the previous scope before returning. On error PostgreSQL rolls
-- back the transaction-local setting with the failing statement.
-- +goose StatementBegin
CREATE FUNCTION mesh_workspace_member_role(ws uuid, actor uuid) RETURNS workspace_role
LANGUAGE plpgsql SECURITY INVOKER
AS $$
DECLARE
    previous text := COALESCE(current_setting('app.current_workspace_id', true), '');
    result workspace_role;
BEGIN
    PERFORM set_config('app.current_workspace_id', ws::text, true);
    result := (SELECT m.role FROM workspace_members m WHERE m.workspace_id = ws AND m.user_id = actor);
    PERFORM set_config('app.current_workspace_id', previous, true);
    RETURN result;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION mesh_workspace_has_active_admin(ws uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY INVOKER
AS $$
DECLARE
    previous text := COALESCE(current_setting('app.current_workspace_id', true), '');
    result boolean;
BEGIN
    PERFORM set_config('app.current_workspace_id', ws::text, true);
    result := EXISTS (SELECT 1 FROM workspace_members m JOIN users u ON u.id = m.user_id
                   WHERE m.workspace_id = ws AND m.role IN ('owner', 'admin') AND u.is_active);
    PERFORM set_config('app.current_workspace_id', previous, true);
    RETURN result;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION mesh_invite_workspace(invite_id uuid, invite_token text) RETURNS uuid
LANGUAGE plpgsql SECURITY INVOKER
AS $$
DECLARE
    previous text := COALESCE(current_setting('app.current_workspace_id', true), '');
    ws uuid;
    result uuid;
BEGIN
    FOR ws IN SELECT id FROM workspaces LOOP
        PERFORM set_config('app.current_workspace_id', ws::text, true);
        IF EXISTS (SELECT 1 FROM user_invites i WHERE i.workspace_id = ws
                   AND (i.id = invite_id OR i.token = invite_token)) THEN
            result := ws;
            EXIT;
        END IF;
    END LOOP;
    PERFORM set_config('app.current_workspace_id', previous, true);
    RETURN result;
END;
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION mesh_invite_workspace(uuid, text);
DROP FUNCTION mesh_workspace_has_active_admin(uuid);
DROP FUNCTION mesh_workspace_member_role(uuid, uuid);
