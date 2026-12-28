-- +goose Up
-- Like mesh_invite_workspace, resolve only the requested ID under the
-- caller's RLS policies. NULL means missing/deleted, false means a home
-- agent or a project reader, true means a guest needs a slot in target_ws.
-- +goose StatementBegin
CREATE FUNCTION mesh_agent_needs_slot(target_ws uuid, agent uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    previous text := COALESCE(current_setting('app.current_workspace_id', true), '');
    home uuid;
    needs_slot boolean;
BEGIN
    IF target_ws IS DISTINCT FROM NULLIF(previous, '')::uuid OR target_ws IS NULL THEN
        RAISE EXCEPTION 'agent lookup requires the target workspace scope' USING ERRCODE = '42501';
    END IF;
    FOR home IN SELECT id FROM workspaces LOOP
        PERFORM set_config('app.current_workspace_id', home::text, true);
        SELECT home <> target_ws AND a.reader_project_id IS NULL
          INTO needs_slot
          FROM agents a
         WHERE a.workspace_id = home AND a.id = agent AND a.deleted_at IS NULL;
        EXIT WHEN FOUND;
    END LOOP;
    PERFORM set_config('app.current_workspace_id', previous, true);
    RETURN needs_slot;
END;
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION mesh_agent_needs_slot(uuid, uuid);
