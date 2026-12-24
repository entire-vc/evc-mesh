-- +goose Up
ALTER TABLE ext_agent_chat_threads
    ADD COLUMN acp_read_only boolean NOT NULL DEFAULT false;

-- A rolling API deploy can leave an older claim handler running alongside the
-- new one. Its query doesn't filter ACP threads, so fence its write here.
-- +goose StatementBegin
CREATE FUNCTION ext_agent_chat_fence_acp_claim() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF current_setting('app.chat_acp_claim', true) IS DISTINCT FROM 'yes'
       AND EXISTS (
           SELECT 1 FROM ext_agent_chat_threads
           WHERE id = NEW.thread_id AND workspace_id = NEW.workspace_id AND acp_read_only
       ) THEN
        RETURN NULL;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ext_agent_chat_fence_acp_claim
    BEFORE UPDATE OF claim_token ON ext_agent_chat_turns
    FOR EACH ROW WHEN (NEW.state = 'claimed' AND NEW.claim_token IS DISTINCT FROM OLD.claim_token)
    EXECUTE FUNCTION ext_agent_chat_fence_acp_claim();

-- +goose Down
-- Never turn an existing ACP thread into a regular write-capable thread.
ALTER TABLE ext_agent_chat_threads
    ADD CONSTRAINT ext_agent_chat_threads_no_acp_before_rollback CHECK (NOT acp_read_only);
ALTER TABLE ext_agent_chat_threads DROP CONSTRAINT ext_agent_chat_threads_no_acp_before_rollback;
DROP TRIGGER ext_agent_chat_fence_acp_claim ON ext_agent_chat_turns;
DROP FUNCTION ext_agent_chat_fence_acp_claim();
ALTER TABLE ext_agent_chat_threads DROP COLUMN acp_read_only;
