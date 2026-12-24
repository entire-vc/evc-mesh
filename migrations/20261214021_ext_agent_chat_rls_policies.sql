-- +goose Up

-- Normalize agent-chat extension RLS policies with NULLIF(..., '')::uuid (MR-D1).
-- NOTE: FORCE ROW LEVEL SECURITY is deliberately NOT enabled here (MR-D1).

DROP POLICY IF EXISTS rls_ext_agent_chat_attachments ON ext_agent_chat_attachments;
CREATE POLICY rls_ext_agent_chat_attachments ON ext_agent_chat_attachments
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_commands ON ext_agent_chat_commands;
CREATE POLICY rls_ext_agent_chat_commands ON ext_agent_chat_commands
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_messages ON ext_agent_chat_messages;
CREATE POLICY rls_ext_agent_chat_messages ON ext_agent_chat_messages
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_runners ON ext_agent_chat_runners;
CREATE POLICY rls_ext_agent_chat_runners ON ext_agent_chat_runners
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_threads ON ext_agent_chat_threads;
CREATE POLICY rls_ext_agent_chat_threads ON ext_agent_chat_threads
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_tool_events ON ext_agent_chat_tool_events;
CREATE POLICY rls_ext_agent_chat_tool_events ON ext_agent_chat_tool_events
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_turns ON ext_agent_chat_turns;
CREATE POLICY rls_ext_agent_chat_turns ON ext_agent_chat_turns
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

-- +goose Down

DROP POLICY IF EXISTS rls_ext_agent_chat_turns ON ext_agent_chat_turns;
CREATE POLICY rls_ext_agent_chat_turns ON ext_agent_chat_turns
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_tool_events ON ext_agent_chat_tool_events;
CREATE POLICY rls_ext_agent_chat_tool_events ON ext_agent_chat_tool_events
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_threads ON ext_agent_chat_threads;
CREATE POLICY rls_ext_agent_chat_threads ON ext_agent_chat_threads
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_runners ON ext_agent_chat_runners;
CREATE POLICY rls_ext_agent_chat_runners ON ext_agent_chat_runners
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_messages ON ext_agent_chat_messages;
CREATE POLICY rls_ext_agent_chat_messages ON ext_agent_chat_messages
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_commands ON ext_agent_chat_commands;
CREATE POLICY rls_ext_agent_chat_commands ON ext_agent_chat_commands
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_ext_agent_chat_attachments ON ext_agent_chat_attachments;
CREATE POLICY rls_ext_agent_chat_attachments ON ext_agent_chat_attachments
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

