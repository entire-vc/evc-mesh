-- +goose Up

-- Normalize dashboards extension RLS policies with NULLIF(..., '')::uuid (MR-D1).
-- NOTE: FORCE ROW LEVEL SECURITY is deliberately NOT enabled here (MR-D1).

DROP POLICY IF EXISTS rls_ext_dashboards_dashboards ON ext_dashboards_dashboards;
CREATE POLICY rls_ext_dashboards_dashboards ON ext_dashboards_dashboards
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_ext_dashboards_placements ON ext_dashboards_placements;
CREATE POLICY rls_ext_dashboards_placements ON ext_dashboards_placements
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_ext_dashboards_widgets ON ext_dashboards_widgets;
CREATE POLICY rls_ext_dashboards_widgets ON ext_dashboards_widgets
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

-- +goose Down

DROP POLICY IF EXISTS rls_ext_dashboards_widgets ON ext_dashboards_widgets;
CREATE POLICY rls_ext_dashboards_widgets ON ext_dashboards_widgets
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_ext_dashboards_placements ON ext_dashboards_placements;
CREATE POLICY rls_ext_dashboards_placements ON ext_dashboards_placements
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_ext_dashboards_dashboards ON ext_dashboards_dashboards;
CREATE POLICY rls_ext_dashboards_dashboards ON ext_dashboards_dashboards
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

