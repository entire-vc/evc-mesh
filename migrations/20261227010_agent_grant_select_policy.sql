-- +goose Up
DROP POLICY rls_agents ON agents;

-- The grant table's own policy is scoped by workspace_id and does not
-- reference agents. Guest visibility is read-only.
CREATE POLICY rls_agents_select ON agents FOR SELECT
    USING (
        workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        OR EXISTS (
            SELECT 1
            FROM agent_workspace_grants g
            WHERE g.agent_id = agents.id
              AND g.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
              AND g.revoked_at IS NULL
        )
    );

CREATE POLICY rls_agents_insert ON agents FOR INSERT
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

CREATE POLICY rls_agents_update ON agents FOR UPDATE
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

CREATE POLICY rls_agents_delete ON agents FOR DELETE
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

-- +goose Down
DROP POLICY rls_agents_delete ON agents;
DROP POLICY rls_agents_update ON agents;
DROP POLICY rls_agents_insert ON agents;
DROP POLICY rls_agents_select ON agents;

CREATE POLICY rls_agents ON agents
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);
