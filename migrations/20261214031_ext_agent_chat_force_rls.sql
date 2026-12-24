-- +goose Up

-- Enforce RLS for table owners as well on agent-chat extension tables (MR-D2).

ALTER TABLE ext_agent_chat_attachments FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_commands FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_messages FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_runners FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_threads FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_tool_events FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_turns FORCE ROW LEVEL SECURITY;

-- +goose Down

ALTER TABLE ext_agent_chat_turns NO FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_tool_events NO FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_threads NO FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_runners NO FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_messages NO FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_commands NO FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_agent_chat_attachments NO FORCE ROW LEVEL SECURITY;
