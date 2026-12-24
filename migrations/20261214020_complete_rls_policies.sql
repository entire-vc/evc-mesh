-- +goose Up

-- Complete multi-tenant Row Level Security (RLS) schema coverage for core tables (MR-D1).
-- Builtin extension tables (ext_agent_chat_* and ext_dashboards_*) live in their own
-- isolated extension-namespaced migrations (20261214021 / 20261214022) per migrationlint.
--
-- Scope:
--   Part A: Add nullable workspace_id + safe backfill + RLS on 9 B3 tenant tables
--           that previously lacked a workspace_id column or workspace FK.
--   Part B: Enable RLS and create USING + WITH CHECK policies on all remaining
--           uncovered core tenant tables (35 Group A direct + 51 Group B2 FK-joinable).
--   Part C: Normalize all 49 existing core RLS policies to guard against empty-string
--           settings via NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
--           (and add WITH CHECK to rls_oauth_codes).
--
-- NOTE: FORCE ROW LEVEL SECURITY is deliberately NOT enabled here; table owner
--       bypass remains intact until WithWorkspaceTx + non-owner app role land.

-- ===========================================================================
-- PART A: 9 B3 tenant tables — add workspace_id, backfill safely, enable RLS
-- ===========================================================================

ALTER TABLE chat_session_stops ADD COLUMN IF NOT EXISTS workspace_id UUID;
CREATE INDEX IF NOT EXISTS idx_chat_session_stops_workspace_id ON chat_session_stops (workspace_id) WHERE workspace_id IS NOT NULL;
ALTER TABLE closed_followup_pending ADD COLUMN IF NOT EXISTS workspace_id UUID;
CREATE INDEX IF NOT EXISTS idx_closed_followup_pending_workspace_id ON closed_followup_pending (workspace_id) WHERE workspace_id IS NOT NULL;
ALTER TABLE closed_followup_reopen_claims ADD COLUMN IF NOT EXISTS workspace_id UUID;
CREATE INDEX IF NOT EXISTS idx_closed_followup_reopen_claims_workspace_id ON closed_followup_reopen_claims (workspace_id) WHERE workspace_id IS NOT NULL;
ALTER TABLE closed_followup_roots ADD COLUMN IF NOT EXISTS workspace_id UUID;
CREATE INDEX IF NOT EXISTS idx_closed_followup_roots_workspace_id ON closed_followup_roots (workspace_id) WHERE workspace_id IS NOT NULL;
ALTER TABLE idempotency_keys ADD COLUMN IF NOT EXISTS workspace_id UUID;
CREATE INDEX IF NOT EXISTS idx_idempotency_keys_workspace_id ON idempotency_keys (workspace_id) WHERE workspace_id IS NOT NULL;
ALTER TABLE idempotency_receipts ADD COLUMN IF NOT EXISTS workspace_id UUID;
CREATE INDEX IF NOT EXISTS idx_idempotency_receipts_workspace_id ON idempotency_receipts (workspace_id) WHERE workspace_id IS NOT NULL;
ALTER TABLE task_acceptance_intents ADD COLUMN IF NOT EXISTS workspace_id UUID;
CREATE INDEX IF NOT EXISTS idx_task_acceptance_intents_workspace_id ON task_acceptance_intents (workspace_id) WHERE workspace_id IS NOT NULL;
ALTER TABLE task_acceptance_intent_revocations ADD COLUMN IF NOT EXISTS workspace_id UUID;
CREATE INDEX IF NOT EXISTS idx_task_acceptance_intent_revocations_workspace_id ON task_acceptance_intent_revocations (workspace_id) WHERE workspace_id IS NOT NULL;
ALTER TABLE task_transition_receipts ADD COLUMN IF NOT EXISTS workspace_id UUID;
CREATE INDEX IF NOT EXISTS idx_task_transition_receipts_workspace_id ON task_transition_receipts (workspace_id) WHERE workspace_id IS NOT NULL;

-- Backfill chat_session_stops from chat_session_tokens or ext_agent_chat_turns.
UPDATE chat_session_stops cs
SET workspace_id = COALESCE(
    (SELECT t.workspace_id
     FROM chat_session_tokens t
     WHERE t.chat_session_id = cs.chat_session_id
     LIMIT 1),
    (SELECT tr.workspace_id
     FROM ext_agent_chat_turns tr
     WHERE tr.id = cs.chat_session_id
     LIMIT 1)
)
WHERE cs.workspace_id IS NULL;

-- Backfill closed_followup_pending from source task or comment.
UPDATE closed_followup_pending cfp
SET workspace_id = COALESCE(
    (SELECT p.workspace_id
     FROM tasks t
     JOIN projects p ON p.id = t.project_id
     WHERE t.id = cfp.source_task_id),
    (SELECT p.workspace_id
     FROM comments c
     JOIN tasks t ON t.id = c.task_id
     JOIN projects p ON p.id = t.project_id
     WHERE c.id = cfp.comment_id)
)
WHERE cfp.workspace_id IS NULL;

-- Backfill closed_followup_roots from source_task_id or root_task_id.
UPDATE closed_followup_roots cfr
SET workspace_id = COALESCE(
    (SELECT p.workspace_id
     FROM tasks t
     JOIN projects p ON p.id = t.project_id
     WHERE t.id = cfr.source_task_id),
    (SELECT p.workspace_id
     FROM tasks t
     JOIN projects p ON p.id = t.project_id
     WHERE t.id = cfr.root_task_id)
)
WHERE cfr.workspace_id IS NULL;

-- Backfill closed_followup_reopen_claims from source_task_id or closed_followup_roots.
UPDATE closed_followup_reopen_claims cfrc
SET workspace_id = COALESCE(
    (SELECT p.workspace_id
     FROM tasks t
     JOIN projects p ON p.id = t.project_id
     WHERE t.id = cfrc.source_task_id),
    (SELECT r.workspace_id
     FROM closed_followup_roots r
     WHERE r.source_task_id = cfrc.source_task_id
       AND r.finding_key = cfrc.finding_key)
)
WHERE cfrc.workspace_id IS NULL;

-- Backfill idempotency_keys from agent/extension actor or resource UUID in path.
UPDATE idempotency_keys ik
SET workspace_id = COALESCE(
    CASE WHEN ik.actor_type = 'agent'
         THEN (SELECT a.workspace_id FROM agents a WHERE a.id = ik.actor_id)
    END,
    CASE WHEN ik.actor_type = 'extension'
         THEN (SELECT ea.workspace_id FROM extension_actors ea WHERE ea.actor_id = ik.actor_id)
    END,
    CASE WHEN ik.path ~ '^/api/v1/workspaces/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}(/|$)'
         THEN (SELECT w.id FROM workspaces w WHERE w.id = (regexp_match(ik.path, '^/api/v1/workspaces/([0-9a-fA-F-]{36})'))[1]::uuid)
    END,
    CASE WHEN ik.path ~ '^/api/v1/projects/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}(/|$)'
         THEN (SELECT p.workspace_id FROM projects p WHERE p.id = (regexp_match(ik.path, '^/api/v1/projects/([0-9a-fA-F-]{36})'))[1]::uuid)
    END,
    CASE WHEN ik.path ~ '^/api/v1/tasks/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}(/|$)'
         THEN (SELECT p.workspace_id FROM tasks t JOIN projects p ON p.id = t.project_id WHERE t.id = (regexp_match(ik.path, '^/api/v1/tasks/([0-9a-fA-F-]{36})'))[1]::uuid)
    END,
    CASE WHEN ik.path ~ '^/api/v1/documents/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}(/|$)'
         THEN (SELECT p.workspace_id FROM documents d JOIN projects p ON p.id = d.project_id WHERE d.id = (regexp_match(ik.path, '^/api/v1/documents/([0-9a-fA-F-]{36})'))[1]::uuid)
    END
)
WHERE ik.workspace_id IS NULL;

-- Backfill idempotency_receipts from task_id or agent/extension actor.
UPDATE idempotency_receipts ir
SET workspace_id = COALESCE(
    (SELECT p.workspace_id
     FROM tasks t
     JOIN projects p ON p.id = t.project_id
     WHERE t.id = ir.task_id),
    CASE WHEN ir.actor_type = 'agent'
         THEN (SELECT a.workspace_id FROM agents a WHERE a.id = ir.actor_id)
    END,
    CASE WHEN ir.actor_type = 'extension'
         THEN (SELECT ea.workspace_id FROM extension_actors ea WHERE ea.actor_id = ir.actor_id)
    END
)
WHERE ir.workspace_id IS NULL;

-- Backfill task_acceptance_intents (temporarily suspend append-only trigger).
ALTER TABLE task_acceptance_intents DISABLE TRIGGER task_acceptance_intents_no_change;
UPDATE task_acceptance_intents tai
SET workspace_id = COALESCE(
    (SELECT p.workspace_id FROM projects p WHERE p.id = tai.project_id),
    (SELECT p.workspace_id FROM tasks t JOIN projects p ON p.id = t.project_id WHERE t.id = tai.task_id)
)
WHERE tai.workspace_id IS NULL;
ALTER TABLE task_acceptance_intents ENABLE TRIGGER task_acceptance_intents_no_change;

-- Backfill task_acceptance_intent_revocations from task_acceptance_intents.
ALTER TABLE task_acceptance_intent_revocations DISABLE TRIGGER task_acceptance_intent_revocations_no_change;
UPDATE task_acceptance_intent_revocations tair
SET workspace_id = (
    SELECT tai.workspace_id
    FROM task_acceptance_intents tai
    WHERE tai.id = tair.intent_id
)
WHERE tair.workspace_id IS NULL;
ALTER TABLE task_acceptance_intent_revocations ENABLE TRIGGER task_acceptance_intent_revocations_no_change;

-- Backfill task_transition_receipts from project_id, task_id, or acceptance_intent_id.
ALTER TABLE task_transition_receipts DISABLE TRIGGER task_transition_receipts_no_change;
UPDATE task_transition_receipts ttr
SET workspace_id = COALESCE(
    (SELECT p.workspace_id FROM projects p WHERE p.id = ttr.project_id),
    (SELECT p.workspace_id FROM tasks t JOIN projects p ON p.id = t.project_id WHERE t.id = ttr.task_id),
    (SELECT tai.workspace_id FROM task_acceptance_intents tai WHERE tai.id = ttr.acceptance_intent_id)
)
WHERE ttr.workspace_id IS NULL;
ALTER TABLE task_transition_receipts ENABLE TRIGGER task_transition_receipts_no_change;

ALTER TABLE chat_session_stops ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_chat_session_stops ON chat_session_stops;
CREATE POLICY rls_chat_session_stops ON chat_session_stops
    USING (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    )
    WITH CHECK (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    );

ALTER TABLE closed_followup_pending ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_closed_followup_pending ON closed_followup_pending;
CREATE POLICY rls_closed_followup_pending ON closed_followup_pending
    USING (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    )
    WITH CHECK (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    );

ALTER TABLE closed_followup_reopen_claims ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_closed_followup_reopen_claims ON closed_followup_reopen_claims;
CREATE POLICY rls_closed_followup_reopen_claims ON closed_followup_reopen_claims
    USING (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    )
    WITH CHECK (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    );

ALTER TABLE closed_followup_roots ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_closed_followup_roots ON closed_followup_roots;
CREATE POLICY rls_closed_followup_roots ON closed_followup_roots
    USING (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    )
    WITH CHECK (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    );

ALTER TABLE idempotency_keys ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_idempotency_keys ON idempotency_keys;
CREATE POLICY rls_idempotency_keys ON idempotency_keys
    USING (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    )
    WITH CHECK (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    );

ALTER TABLE idempotency_receipts ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_idempotency_receipts ON idempotency_receipts;
CREATE POLICY rls_idempotency_receipts ON idempotency_receipts
    USING (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    )
    WITH CHECK (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    );

ALTER TABLE task_acceptance_intents ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_acceptance_intents ON task_acceptance_intents;
CREATE POLICY rls_task_acceptance_intents ON task_acceptance_intents
    USING (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    )
    WITH CHECK (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    );

ALTER TABLE task_acceptance_intent_revocations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_acceptance_intent_revocations ON task_acceptance_intent_revocations;
CREATE POLICY rls_task_acceptance_intent_revocations ON task_acceptance_intent_revocations
    USING (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    )
    WITH CHECK (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    );

ALTER TABLE task_transition_receipts ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_transition_receipts ON task_transition_receipts;
CREATE POLICY rls_task_transition_receipts ON task_transition_receipts
    USING (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    )
    WITH CHECK (
        workspace_id IS NOT NULL
        AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
    );

-- ===========================================================================
-- PART B (Group A): 35 uncovered direct workspace_id core tenant tables
-- ===========================================================================

ALTER TABLE agent_events ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_events ON agent_events;
CREATE POLICY rls_agent_events ON agent_events
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE agent_sessions ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_sessions ON agent_sessions;
CREATE POLICY rls_agent_sessions ON agent_sessions
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE agent_tool_calls_daily ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_tool_calls_daily ON agent_tool_calls_daily;
CREATE POLICY rls_agent_tool_calls_daily ON agent_tool_calls_daily
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE agent_usage_hourly ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_usage_hourly ON agent_usage_hourly;
CREATE POLICY rls_agent_usage_hourly ON agent_usage_hourly
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE agent_usage_turns ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_usage_turns ON agent_usage_turns;
CREATE POLICY rls_agent_usage_turns ON agent_usage_turns
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE chat_session_tokens ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_chat_session_tokens ON chat_session_tokens;
CREATE POLICY rls_chat_session_tokens ON chat_session_tokens
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE device_auth_codes ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_device_auth_codes ON device_auth_codes;
CREATE POLICY rls_device_auth_codes ON device_auth_codes
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE gate_intake_principals ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_gate_intake_principals ON gate_intake_principals;
CREATE POLICY rls_gate_intake_principals ON gate_intake_principals
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE lead_accept_principals ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_lead_accept_principals ON lead_accept_principals;
CREATE POLICY rls_lead_accept_principals ON lead_accept_principals
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE memories ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memories ON memories;
CREATE POLICY rls_memories ON memories
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE memory_base_daily ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_base_daily ON memory_base_daily;
CREATE POLICY rls_memory_base_daily ON memory_base_daily
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE memory_edges ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_edges ON memory_edges;
CREATE POLICY rls_memory_edges ON memory_edges
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE memory_linker_simhash_repair_log ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_linker_simhash_repair_log ON memory_linker_simhash_repair_log;
CREATE POLICY rls_memory_linker_simhash_repair_log ON memory_linker_simhash_repair_log
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE memory_read_events ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_read_events ON memory_read_events;
CREATE POLICY rls_memory_read_events ON memory_read_events
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE memory_revisions ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_revisions ON memory_revisions;
CREATE POLICY rls_memory_revisions ON memory_revisions
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE memory_simhash_repair_log ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_simhash_repair_log ON memory_simhash_repair_log;
CREATE POLICY rls_memory_simhash_repair_log ON memory_simhash_repair_log
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE memory_stats_daily ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_stats_daily ON memory_stats_daily;
CREATE POLICY rls_memory_stats_daily ON memory_stats_daily
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE native_review_enrollments ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_enrollments ON native_review_enrollments;
CREATE POLICY rls_native_review_enrollments ON native_review_enrollments
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE result_observer_grants ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_result_observer_grants ON result_observer_grants;
CREATE POLICY rls_result_observer_grants ON result_observer_grants
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runner_private_admissions ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runner_private_admissions ON runner_private_admissions;
CREATE POLICY rls_runner_private_admissions ON runner_private_admissions
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runner_private_admission_idempotency ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runner_private_admission_idempotency ON runner_private_admission_idempotency;
CREATE POLICY rls_runner_private_admission_idempotency ON runner_private_admission_idempotency
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runner_private_admission_operations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runner_private_admission_operations ON runner_private_admission_operations;
CREATE POLICY rls_runner_private_admission_operations ON runner_private_admission_operations
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runner_private_admission_preflights ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runner_private_admission_preflights ON runner_private_admission_preflights;
CREATE POLICY rls_runner_private_admission_preflights ON runner_private_admission_preflights
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runner_private_admission_receipts ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runner_private_admission_receipts ON runner_private_admission_receipts;
CREATE POLICY rls_runner_private_admission_receipts ON runner_private_admission_receipts
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runtime_binding_admissions ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_binding_admissions ON runtime_binding_admissions;
CREATE POLICY rls_runtime_binding_admissions ON runtime_binding_admissions
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runtime_execution_attempts ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_execution_attempts ON runtime_execution_attempts;
CREATE POLICY rls_runtime_execution_attempts ON runtime_execution_attempts
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runtime_reservations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_reservations ON runtime_reservations;
CREATE POLICY rls_runtime_reservations ON runtime_reservations
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE runtime_task_admissions ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_task_admissions ON runtime_task_admissions;
CREATE POLICY rls_runtime_task_admissions ON runtime_task_admissions
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE secret_refs ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_secret_refs ON secret_refs;
CREATE POLICY rls_secret_refs ON secret_refs
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE shared_result_disclosures ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_disclosures ON shared_result_disclosures;
CREATE POLICY rls_shared_result_disclosures ON shared_result_disclosures
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE shared_result_exports ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_exports ON shared_result_exports;
CREATE POLICY rls_shared_result_exports ON shared_result_exports
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE shared_result_idempotency ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_idempotency ON shared_result_idempotency;
CREATE POLICY rls_shared_result_idempotency ON shared_result_idempotency
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE task_prechange_routes ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_prechange_routes ON task_prechange_routes;
CREATE POLICY rls_task_prechange_routes ON task_prechange_routes
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE user_invites ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_user_invites ON user_invites;
CREATE POLICY rls_user_invites ON user_invites
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

ALTER TABLE workspace_theme ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_workspace_theme ON workspace_theme;
CREATE POLICY rls_workspace_theme ON workspace_theme
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

-- ===========================================================================
-- PART B (Group B2): 51 uncovered FK-joinable core tenant child tables
-- ===========================================================================

ALTER TABLE agent_controllers ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_controllers ON agent_controllers;
CREATE POLICY rls_agent_controllers ON agent_controllers
    USING (
        EXISTS (
            SELECT 1 FROM agents a
            WHERE a.id = agent_controllers.agent_id
              AND a.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM agents a
            WHERE a.id = agent_controllers.agent_id
              AND a.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE agent_controller_chat_snapshots ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_controller_chat_snapshots ON agent_controller_chat_snapshots;
CREATE POLICY rls_agent_controller_chat_snapshots ON agent_controller_chat_snapshots
    USING (
        EXISTS (
            SELECT 1 FROM agents a
            WHERE a.id = agent_controller_chat_snapshots.agent_id
              AND a.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM agents a
            WHERE a.id = agent_controller_chat_snapshots.agent_id
              AND a.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE artifact_reservations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_artifact_reservations ON artifact_reservations;
CREATE POLICY rls_artifact_reservations ON artifact_reservations
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = artifact_reservations.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = artifact_reservations.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE comment_delivery_outcomes ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_comment_delivery_outcomes ON comment_delivery_outcomes;
CREATE POLICY rls_comment_delivery_outcomes ON comment_delivery_outcomes
    USING (
        EXISTS (
            SELECT 1 FROM comments c
            JOIN tasks t ON t.id = c.task_id
            JOIN projects p ON p.id = t.project_id
            WHERE c.id = comment_delivery_outcomes.comment_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM comments c
            JOIN tasks t ON t.id = c.task_id
            JOIN projects p ON p.id = t.project_id
            WHERE c.id = comment_delivery_outcomes.comment_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE comment_mentions ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_comment_mentions ON comment_mentions;
CREATE POLICY rls_comment_mentions ON comment_mentions
    USING (
        EXISTS (
            SELECT 1 FROM comments c
            JOIN tasks t ON t.id = c.task_id
            JOIN projects p ON p.id = t.project_id
            WHERE c.id = comment_mentions.comment_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM comments c
            JOIN tasks t ON t.id = c.task_id
            JOIN projects p ON p.id = t.project_id
            WHERE c.id = comment_mentions.comment_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE decision_requests ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_decision_requests ON decision_requests;
CREATE POLICY rls_decision_requests ON decision_requests
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = decision_requests.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = decision_requests.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE dependency_binding_proposals ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_dependency_binding_proposals ON dependency_binding_proposals;
CREATE POLICY rls_dependency_binding_proposals ON dependency_binding_proposals
    USING (
        EXISTS (
            SELECT 1 FROM task_dependencies td
            JOIN tasks t ON t.id = td.task_id
            JOIN projects p ON p.id = t.project_id
            WHERE td.id = dependency_binding_proposals.edge_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM task_dependencies td
            JOIN tasks t ON t.id = td.task_id
            JOIN projects p ON p.id = t.project_id
            WHERE td.id = dependency_binding_proposals.edge_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE document_chunks ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_document_chunks ON document_chunks;
CREATE POLICY rls_document_chunks ON document_chunks
    USING (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON p.id = d.project_id
            WHERE d.id = document_chunks.document_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON p.id = d.project_id
            WHERE d.id = document_chunks.document_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE extension_event_subscriptions ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_extension_event_subscriptions ON extension_event_subscriptions;
CREATE POLICY rls_extension_event_subscriptions ON extension_event_subscriptions
    USING (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = extension_event_subscriptions.connection_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = extension_event_subscriptions.connection_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE gate_intake_audit ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_gate_intake_audit ON gate_intake_audit;
CREATE POLICY rls_gate_intake_audit ON gate_intake_audit
    USING (
        EXISTS (
            SELECT 1 FROM gate_intake_principals gip
            WHERE gip.id = gate_intake_audit.principal_id
              AND gip.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM gate_intake_principals gip
            WHERE gip.id = gate_intake_audit.principal_id
              AND gip.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE gate_intake_receipts ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_gate_intake_receipts ON gate_intake_receipts;
CREATE POLICY rls_gate_intake_receipts ON gate_intake_receipts
    USING (
        EXISTS (
            SELECT 1 FROM gate_intake_principals gip
            WHERE gip.id = gate_intake_receipts.principal_id
              AND gip.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM gate_intake_principals gip
            WHERE gip.id = gate_intake_receipts.principal_id
              AND gip.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE gate_predicate_log ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_gate_predicate_log ON gate_predicate_log;
CREATE POLICY rls_gate_predicate_log ON gate_predicate_log
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = gate_predicate_log.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = gate_predicate_log.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE human_gate_decisions ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_human_gate_decisions ON human_gate_decisions;
CREATE POLICY rls_human_gate_decisions ON human_gate_decisions
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = human_gate_decisions.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = human_gate_decisions.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE lead_accept_audit ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_lead_accept_audit ON lead_accept_audit;
CREATE POLICY rls_lead_accept_audit ON lead_accept_audit
    USING (
        EXISTS (
            SELECT 1 FROM lead_accept_principals lap
            WHERE lap.id = lead_accept_audit.principal_id
              AND lap.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM lead_accept_principals lap
            WHERE lap.id = lead_accept_audit.principal_id
              AND lap.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE lead_accept_observations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_lead_accept_observations ON lead_accept_observations;
CREATE POLICY rls_lead_accept_observations ON lead_accept_observations
    USING (
        EXISTS (
            SELECT 1 FROM lead_accept_principals lap
            WHERE lap.id = lead_accept_observations.principal_id
              AND lap.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM lead_accept_principals lap
            WHERE lap.id = lead_accept_observations.principal_id
              AND lap.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE memory_chunks ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_chunks ON memory_chunks;
CREATE POLICY rls_memory_chunks ON memory_chunks
    USING (
        EXISTS (
            SELECT 1 FROM memories m
            WHERE m.id = memory_chunks.memory_id
              AND m.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM memories m
            WHERE m.id = memory_chunks.memory_id
              AND m.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE memory_read_usage ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_read_usage ON memory_read_usage;
CREATE POLICY rls_memory_read_usage ON memory_read_usage
    USING (
        EXISTS (
            SELECT 1 FROM memory_read_events mre
            WHERE mre.id = memory_read_usage.read_event_id
              AND mre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM memory_read_events mre
            WHERE mre.id = memory_read_usage.read_event_id
              AND mre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE native_review_authorities ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_authorities ON native_review_authorities;
CREATE POLICY rls_native_review_authorities ON native_review_authorities
    USING (
        EXISTS (
            SELECT 1 FROM native_review_enrollments nre
            WHERE nre.id = native_review_authorities.enrollment_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM native_review_enrollments nre
            WHERE nre.id = native_review_authorities.enrollment_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE native_review_authority_revocations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_authority_revocations ON native_review_authority_revocations;
CREATE POLICY rls_native_review_authority_revocations ON native_review_authority_revocations
    USING (
        EXISTS (
            SELECT 1 FROM native_review_authorities nra
            JOIN native_review_enrollments nre ON nre.id = nra.enrollment_id
            WHERE nra.id = native_review_authority_revocations.authority_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM native_review_authorities nra
            JOIN native_review_enrollments nre ON nre.id = nra.enrollment_id
            WHERE nra.id = native_review_authority_revocations.authority_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE native_review_delivery_links ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_delivery_links ON native_review_delivery_links;
CREATE POLICY rls_native_review_delivery_links ON native_review_delivery_links
    USING (
        EXISTS (
            SELECT 1 FROM native_review_receipts nrr
            JOIN native_review_enrollments nre ON nre.id = nrr.enrollment_id
            WHERE nrr.id = native_review_delivery_links.receipt_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM native_review_receipts nrr
            JOIN native_review_enrollments nre ON nre.id = nrr.enrollment_id
            WHERE nrr.id = native_review_delivery_links.receipt_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE native_review_enrollment_revocations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_enrollment_revocations ON native_review_enrollment_revocations;
CREATE POLICY rls_native_review_enrollment_revocations ON native_review_enrollment_revocations
    USING (
        EXISTS (
            SELECT 1 FROM native_review_enrollments nre
            WHERE nre.id = native_review_enrollment_revocations.enrollment_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM native_review_enrollments nre
            WHERE nre.id = native_review_enrollment_revocations.enrollment_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE native_review_markers ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_markers ON native_review_markers;
CREATE POLICY rls_native_review_markers ON native_review_markers
    USING (
        EXISTS (
            SELECT 1 FROM native_review_authorities nra
            JOIN native_review_enrollments nre ON nre.id = nra.enrollment_id
            WHERE nra.id = native_review_markers.authority_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM native_review_authorities nra
            JOIN native_review_enrollments nre ON nre.id = nra.enrollment_id
            WHERE nra.id = native_review_markers.authority_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE native_review_receipts ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_receipts ON native_review_receipts;
CREATE POLICY rls_native_review_receipts ON native_review_receipts
    USING (
        EXISTS (
            SELECT 1 FROM native_review_enrollments nre
            WHERE nre.id = native_review_receipts.enrollment_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM native_review_enrollments nre
            WHERE nre.id = native_review_receipts.enrollment_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE native_review_reservations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_reservations ON native_review_reservations;
CREATE POLICY rls_native_review_reservations ON native_review_reservations
    USING (
        EXISTS (
            SELECT 1 FROM native_review_authorities nra
            JOIN native_review_enrollments nre ON nre.id = nra.enrollment_id
            WHERE nra.id = native_review_reservations.authority_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM native_review_authorities nra
            JOIN native_review_enrollments nre ON nre.id = nra.enrollment_id
            WHERE nra.id = native_review_reservations.authority_id
              AND nre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE oauth_tokens ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_oauth_tokens ON oauth_tokens;
CREATE POLICY rls_oauth_tokens ON oauth_tokens
    USING (
        EXISTS (
            SELECT 1 FROM oauth_grants og
            WHERE og.id = oauth_tokens.grant_id
              AND og.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM oauth_grants og
            WHERE og.id = oauth_tokens.grant_id
              AND og.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE parked_waits ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_parked_waits ON parked_waits;
CREATE POLICY rls_parked_waits ON parked_waits
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = parked_waits.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = parked_waits.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE prechange_handback_receipts ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_prechange_handback_receipts ON prechange_handback_receipts;
CREATE POLICY rls_prechange_handback_receipts ON prechange_handback_receipts
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = prechange_handback_receipts.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = prechange_handback_receipts.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE project_integrations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_project_integrations ON project_integrations;
CREATE POLICY rls_project_integrations ON project_integrations
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_integrations.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_integrations.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE project_result_disclosure_authorities ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_project_result_disclosure_authorities ON project_result_disclosure_authorities;
CREATE POLICY rls_project_result_disclosure_authorities ON project_result_disclosure_authorities
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_result_disclosure_authorities.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_result_disclosure_authorities.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_artifact_provenance ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_artifact_provenance ON runtime_artifact_provenance;
CREATE POLICY rls_runtime_artifact_provenance ON runtime_artifact_provenance
    USING (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_artifact_provenance.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_artifact_provenance.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_catalog_revisions ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_catalog_revisions ON runtime_catalog_revisions;
CREATE POLICY rls_runtime_catalog_revisions ON runtime_catalog_revisions
    USING (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_catalog_revisions.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_catalog_revisions.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_controller_reports ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_controller_reports ON runtime_controller_reports;
CREATE POLICY rls_runtime_controller_reports ON runtime_controller_reports
    USING (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_controller_reports.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_controller_reports.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_execution_instances ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_execution_instances ON runtime_execution_instances;
CREATE POLICY rls_runtime_execution_instances ON runtime_execution_instances
    USING (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_execution_instances.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_execution_instances.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_execution_reports ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_execution_reports ON runtime_execution_reports;
CREATE POLICY rls_runtime_execution_reports ON runtime_execution_reports
    USING (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_execution_reports.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_execution_reports.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_google_stage_native ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_google_stage_native ON runtime_google_stage_native;
CREATE POLICY rls_runtime_google_stage_native ON runtime_google_stage_native
    USING (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_google_stage_native.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_google_stage_native.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_google_stage_spend ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_google_stage_spend ON runtime_google_stage_spend;
CREATE POLICY rls_runtime_google_stage_spend ON runtime_google_stage_spend
    USING (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_google_stage_spend.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_google_stage_spend.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_ordinary_review_fences ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_ordinary_review_fences ON runtime_ordinary_review_fences;
CREATE POLICY rls_runtime_ordinary_review_fences ON runtime_ordinary_review_fences
    USING (
        EXISTS (
            SELECT 1 FROM runtime_artifact_provenance rap
            JOIN integration_configs ic ON ic.id = rap.integration_id
            WHERE rap.integration_id = runtime_ordinary_review_fences.integration_id
              AND rap.artifact_id = runtime_ordinary_review_fences.artifact_id
              AND rap.artifact_revision = runtime_ordinary_review_fences.artifact_revision
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM runtime_artifact_provenance rap
            JOIN integration_configs ic ON ic.id = rap.integration_id
            WHERE rap.integration_id = runtime_ordinary_review_fences.integration_id
              AND rap.artifact_id = runtime_ordinary_review_fences.artifact_id
              AND rap.artifact_revision = runtime_ordinary_review_fences.artifact_revision
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_quota_hourly ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_quota_hourly ON runtime_quota_hourly;
CREATE POLICY rls_runtime_quota_hourly ON runtime_quota_hourly
    USING (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_quota_hourly.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_quota_hourly.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_quota_observations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_quota_observations ON runtime_quota_observations;
CREATE POLICY rls_runtime_quota_observations ON runtime_quota_observations
    USING (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_quota_observations.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM integration_configs ic
            WHERE ic.id = runtime_quota_observations.integration_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE runtime_reservation_pool_claims ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_reservation_pool_claims ON runtime_reservation_pool_claims;
CREATE POLICY rls_runtime_reservation_pool_claims ON runtime_reservation_pool_claims
    USING (
        EXISTS (
            SELECT 1 FROM runtime_reservations rr
            WHERE rr.id = runtime_reservation_pool_claims.reservation_id
              AND rr.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM runtime_reservations rr
            WHERE rr.id = runtime_reservation_pool_claims.reservation_id
              AND rr.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE shared_result_export_files ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_export_files ON shared_result_export_files;
CREATE POLICY rls_shared_result_export_files ON shared_result_export_files
    USING (
        EXISTS (
            SELECT 1 FROM shared_result_exports sre
            WHERE sre.id = shared_result_export_files.export_id
              AND sre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM shared_result_exports sre
            WHERE sre.id = shared_result_export_files.export_id
              AND sre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE shared_result_outbox ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_outbox ON shared_result_outbox;
CREATE POLICY rls_shared_result_outbox ON shared_result_outbox
    USING (
        EXISTS (
            SELECT 1 FROM shared_result_disclosures srd
            WHERE srd.id = shared_result_outbox.disclosure_id
              AND srd.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM shared_result_disclosures srd
            WHERE srd.id = shared_result_outbox.disclosure_id
              AND srd.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE shared_result_registrations ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_registrations ON shared_result_registrations;
CREATE POLICY rls_shared_result_registrations ON shared_result_registrations
    USING (
        EXISTS (
            SELECT 1 FROM shared_result_disclosures srd
            WHERE srd.id = shared_result_registrations.disclosure_id
              AND srd.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM shared_result_disclosures srd
            WHERE srd.id = shared_result_registrations.disclosure_id
              AND srd.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE shared_result_release_ledger ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_release_ledger ON shared_result_release_ledger;
CREATE POLICY rls_shared_result_release_ledger ON shared_result_release_ledger
    USING (
        EXISTS (
            SELECT 1 FROM shared_result_exports sre
            WHERE sre.id = shared_result_release_ledger.export_id
              AND sre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM shared_result_exports sre
            WHERE sre.id = shared_result_release_ledger.export_id
              AND sre.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE start_after_receipts ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_start_after_receipts ON start_after_receipts;
CREATE POLICY rls_start_after_receipts ON start_after_receipts
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = start_after_receipts.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = start_after_receipts.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE task_event_outbox ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_event_outbox ON task_event_outbox;
CREATE POLICY rls_task_event_outbox ON task_event_outbox
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = task_event_outbox.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = task_event_outbox.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE task_external_refs ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_external_refs ON task_external_refs;
CREATE POLICY rls_task_external_refs ON task_external_refs
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = task_external_refs.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = task_external_refs.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE task_list_snapshots ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_list_snapshots ON task_list_snapshots;
CREATE POLICY rls_task_list_snapshots ON task_list_snapshots
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_list_snapshots.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_list_snapshots.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE task_waits ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_waits ON task_waits;
CREATE POLICY rls_task_waits ON task_waits
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = task_waits.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = task_waits.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE transition_receipt_policies ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_transition_receipt_policies ON transition_receipt_policies;
CREATE POLICY rls_transition_receipt_policies ON transition_receipt_policies
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = transition_receipt_policies.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = transition_receipt_policies.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

ALTER TABLE turn_outcomes ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_turn_outcomes ON turn_outcomes;
CREATE POLICY rls_turn_outcomes ON turn_outcomes
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = turn_outcomes.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = turn_outcomes.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

-- ===========================================================================
-- PART C: Normalize 49 existing core RLS policies with NULLIF(..., '')::uuid
-- ===========================================================================

DROP POLICY IF EXISTS rls_activity_log ON activity_log;
CREATE POLICY rls_activity_log ON activity_log
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_agent_activity_log ON agent_activity_log;
CREATE POLICY rls_agent_activity_log ON agent_activity_log
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_agent_api_keys ON agent_api_keys;
CREATE POLICY rls_agent_api_keys ON agent_api_keys
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_agent_workspace_grants ON agent_workspace_grants;
CREATE POLICY rls_agent_workspace_grants ON agent_workspace_grants
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_agents ON agents;
CREATE POLICY rls_agents ON agents
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_event_bus_messages ON event_bus_messages;
CREATE POLICY rls_event_bus_messages ON event_bus_messages
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_existing_session_deliveries ON existing_session_deliveries;
CREATE POLICY rls_existing_session_deliveries ON existing_session_deliveries
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_existing_session_receivers ON existing_session_receivers;
CREATE POLICY rls_existing_session_receivers ON existing_session_receivers
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_extension_actors ON extension_actors;
CREATE POLICY rls_extension_actors ON extension_actors
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_host_local_qa_deliveries ON host_local_qa_deliveries;
CREATE POLICY rls_host_local_qa_deliveries ON host_local_qa_deliveries
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_host_local_qa_receivers ON host_local_qa_receivers;
CREATE POLICY rls_host_local_qa_receivers ON host_local_qa_receivers
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_initiatives ON initiatives;
CREATE POLICY rls_initiatives ON initiatives
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_integration_configs ON integration_configs;
CREATE POLICY rls_integration_configs ON integration_configs
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_notification_preferences ON notification_preferences;
CREATE POLICY rls_notification_preferences ON notification_preferences
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_notifications ON notifications;
CREATE POLICY rls_notifications ON notifications
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_oauth_grants ON oauth_grants;
CREATE POLICY rls_oauth_grants ON oauth_grants
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_projects ON projects;
CREATE POLICY rls_projects ON projects
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_recurring_schedules ON recurring_schedules;
CREATE POLICY rls_recurring_schedules ON recurring_schedules
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_rule_violation_logs ON rule_violation_logs;
CREATE POLICY rls_rule_violation_logs ON rule_violation_logs
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_rules ON rules;
CREATE POLICY rls_rules ON rules
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_upload_sessions ON upload_sessions;
CREATE POLICY rls_upload_sessions ON upload_sessions
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_user_api_tokens ON user_api_tokens;
CREATE POLICY rls_user_api_tokens ON user_api_tokens
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_webhook_configs ON webhook_configs;
CREATE POLICY rls_webhook_configs ON webhook_configs
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_workspace_members ON workspace_members;
CREATE POLICY rls_workspace_members ON workspace_members
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_workspace_rules ON workspace_rules;
CREATE POLICY rls_workspace_rules ON workspace_rules
    USING (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid)
    WITH CHECK (workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid);

DROP POLICY IF EXISTS rls_auto_transition_rules ON auto_transition_rules;
CREATE POLICY rls_auto_transition_rules ON auto_transition_rules
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = auto_transition_rules.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = auto_transition_rules.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_custom_field_definitions ON custom_field_definitions;
CREATE POLICY rls_custom_field_definitions ON custom_field_definitions
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = custom_field_definitions.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = custom_field_definitions.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_path_aliases ON document_path_aliases;
CREATE POLICY rls_document_path_aliases ON document_path_aliases
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = document_path_aliases.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = document_path_aliases.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_documents ON documents;
CREATE POLICY rls_documents ON documents
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = documents.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = documents.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_project_members ON project_members;
CREATE POLICY rls_project_members ON project_members
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_members.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_members.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_project_rules ON project_rules;
CREATE POLICY rls_project_rules ON project_rules
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_rules.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_rules.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_project_updates ON project_updates;
CREATE POLICY rls_project_updates ON project_updates
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_updates.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_updates.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_saved_views ON saved_views;
CREATE POLICY rls_saved_views ON saved_views
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = saved_views.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = saved_views.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_task_list_revisions ON task_list_revisions;
CREATE POLICY rls_task_list_revisions ON task_list_revisions
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_list_revisions.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_list_revisions.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_task_statuses ON task_statuses;
CREATE POLICY rls_task_statuses ON task_statuses
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_statuses.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_statuses.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_task_templates ON task_templates;
CREATE POLICY rls_task_templates ON task_templates
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_templates.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_templates.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_tasks ON tasks;
CREATE POLICY rls_tasks ON tasks
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = tasks.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = tasks.project_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_artifacts ON artifacts;
CREATE POLICY rls_artifacts ON artifacts
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = artifacts.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = artifacts.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_comments ON comments;
CREATE POLICY rls_comments ON comments
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = comments.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = comments.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_task_dependencies ON task_dependencies;
CREATE POLICY rls_task_dependencies ON task_dependencies
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = task_dependencies.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = task_dependencies.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_vcs_links ON vcs_links;
CREATE POLICY rls_vcs_links ON vcs_links
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = vcs_links.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = vcs_links.task_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_attachments ON document_attachments;
CREATE POLICY rls_document_attachments ON document_attachments
    USING (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_attachments.document_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_attachments.document_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_change_notices ON document_change_notices;
CREATE POLICY rls_document_change_notices ON document_change_notices
    USING (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_change_notices.document_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_change_notices.document_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_comments ON document_comments;
CREATE POLICY rls_document_comments ON document_comments
    USING (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_comments.document_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_comments.document_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_watchers ON document_watchers;
CREATE POLICY rls_document_watchers ON document_watchers
    USING (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_watchers.document_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_watchers.document_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_comment_mentions ON document_comment_mentions;
CREATE POLICY rls_document_comment_mentions ON document_comment_mentions
    USING (
        EXISTS (
            SELECT 1 FROM document_comments dc
            JOIN documents d ON dc.document_id = d.id
            JOIN projects p ON d.project_id = p.id
            WHERE dc.id = document_comment_mentions.comment_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM document_comments dc
            JOIN documents d ON dc.document_id = d.id
            JOIN projects p ON d.project_id = p.id
            WHERE dc.id = document_comment_mentions.comment_id
              AND p.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_initiative_projects ON initiative_projects;
CREATE POLICY rls_initiative_projects ON initiative_projects
    USING (
        EXISTS (
            SELECT 1 FROM initiatives i
            WHERE i.id = initiative_projects.initiative_id
              AND i.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM initiatives i
            WHERE i.id = initiative_projects.initiative_id
              AND i.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_oauth_codes ON oauth_authorization_codes;
CREATE POLICY rls_oauth_codes ON oauth_authorization_codes
    USING (
        EXISTS (
            SELECT 1 FROM oauth_grants og
            WHERE og.id = oauth_authorization_codes.grant_id
              AND og.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM oauth_grants og
            WHERE og.id = oauth_authorization_codes.grant_id
              AND og.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS rls_webhook_deliveries ON webhook_deliveries;
CREATE POLICY rls_webhook_deliveries ON webhook_deliveries
    USING (
        EXISTS (
            SELECT 1 FROM webhook_configs wc
            WHERE wc.id = webhook_deliveries.webhook_id
              AND wc.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
        OR EXISTS (
            SELECT 1 FROM extension_event_subscriptions s
            JOIN integration_configs ic ON ic.id = s.connection_id
            WHERE s.id = webhook_deliveries.subscription_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM webhook_configs wc
            WHERE wc.id = webhook_deliveries.webhook_id
              AND wc.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
        OR EXISTS (
            SELECT 1 FROM extension_event_subscriptions s
            JOIN integration_configs ic ON ic.id = s.connection_id
            WHERE s.id = webhook_deliveries.subscription_id
              AND ic.workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
        )
    );

-- +goose Down

-- ===========================================================================
-- PART C (Rollback): Restore prior 49 existing core RLS policy definitions
-- ===========================================================================

DROP POLICY IF EXISTS rls_webhook_deliveries ON webhook_deliveries;
CREATE POLICY rls_webhook_deliveries ON webhook_deliveries
    USING (
        EXISTS (
            SELECT 1 FROM webhook_configs wc
            WHERE wc.id = webhook_deliveries.webhook_id
              AND wc.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
        OR EXISTS (
            SELECT 1 FROM extension_event_subscriptions s
            JOIN integration_configs ic ON ic.id = s.connection_id
            WHERE s.id = webhook_deliveries.subscription_id
              AND ic.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM webhook_configs wc
            WHERE wc.id = webhook_deliveries.webhook_id
              AND wc.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
        OR EXISTS (
            SELECT 1 FROM extension_event_subscriptions s
            JOIN integration_configs ic ON ic.id = s.connection_id
            WHERE s.id = webhook_deliveries.subscription_id
              AND ic.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_oauth_codes ON oauth_authorization_codes;
CREATE POLICY rls_oauth_codes ON oauth_authorization_codes
    USING (
        grant_id IN (
            SELECT id FROM oauth_grants
            WHERE workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_initiative_projects ON initiative_projects;
CREATE POLICY rls_initiative_projects ON initiative_projects
    USING (
        EXISTS (
            SELECT 1 FROM initiatives i
            WHERE i.id = initiative_projects.initiative_id
              AND i.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM initiatives i
            WHERE i.id = initiative_projects.initiative_id
              AND i.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_comment_mentions ON document_comment_mentions;
CREATE POLICY rls_document_comment_mentions ON document_comment_mentions
    USING (
        EXISTS (
            SELECT 1 FROM document_comments dc
            JOIN documents d ON dc.document_id = d.id
            JOIN projects p ON d.project_id = p.id
            WHERE dc.id = document_comment_mentions.comment_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM document_comments dc
            JOIN documents d ON dc.document_id = d.id
            JOIN projects p ON d.project_id = p.id
            WHERE dc.id = document_comment_mentions.comment_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_watchers ON document_watchers;
CREATE POLICY rls_document_watchers ON document_watchers
    USING (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_watchers.document_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_watchers.document_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_comments ON document_comments;
CREATE POLICY rls_document_comments ON document_comments
    USING (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_comments.document_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_comments.document_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_change_notices ON document_change_notices;
CREATE POLICY rls_document_change_notices ON document_change_notices
    USING (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_change_notices.document_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_change_notices.document_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_attachments ON document_attachments;
CREATE POLICY rls_document_attachments ON document_attachments
    USING (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_attachments.document_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM documents d
            JOIN projects p ON d.project_id = p.id
            WHERE d.id = document_attachments.document_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_vcs_links ON vcs_links;
CREATE POLICY rls_vcs_links ON vcs_links
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = vcs_links.task_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = vcs_links.task_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_task_dependencies ON task_dependencies;
CREATE POLICY rls_task_dependencies ON task_dependencies
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = task_dependencies.task_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = task_dependencies.task_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_comments ON comments;
CREATE POLICY rls_comments ON comments
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = comments.task_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = comments.task_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_artifacts ON artifacts;
CREATE POLICY rls_artifacts ON artifacts
    USING (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = artifacts.task_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tasks t
            JOIN projects p ON p.id = t.project_id
            WHERE t.id = artifacts.task_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_tasks ON tasks;
CREATE POLICY rls_tasks ON tasks
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = tasks.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = tasks.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_task_templates ON task_templates;
CREATE POLICY rls_task_templates ON task_templates
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_templates.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_templates.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_task_statuses ON task_statuses;
CREATE POLICY rls_task_statuses ON task_statuses
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_statuses.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_statuses.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_task_list_revisions ON task_list_revisions;
CREATE POLICY rls_task_list_revisions ON task_list_revisions
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_list_revisions.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = task_list_revisions.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_saved_views ON saved_views;
CREATE POLICY rls_saved_views ON saved_views
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = saved_views.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = saved_views.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_project_updates ON project_updates;
CREATE POLICY rls_project_updates ON project_updates
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_updates.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_updates.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_project_rules ON project_rules;
CREATE POLICY rls_project_rules ON project_rules
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_rules.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_rules.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_project_members ON project_members;
CREATE POLICY rls_project_members ON project_members
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_members.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = project_members.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_documents ON documents;
CREATE POLICY rls_documents ON documents
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = documents.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = documents.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_document_path_aliases ON document_path_aliases;
CREATE POLICY rls_document_path_aliases ON document_path_aliases
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = document_path_aliases.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = document_path_aliases.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_custom_field_definitions ON custom_field_definitions;
CREATE POLICY rls_custom_field_definitions ON custom_field_definitions
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = custom_field_definitions.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = custom_field_definitions.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_auto_transition_rules ON auto_transition_rules;
CREATE POLICY rls_auto_transition_rules ON auto_transition_rules
    USING (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = auto_transition_rules.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM projects p
            WHERE p.id = auto_transition_rules.project_id
              AND p.workspace_id = current_setting('app.current_workspace_id', true)::uuid
        )
    );

DROP POLICY IF EXISTS rls_workspace_rules ON workspace_rules;
CREATE POLICY rls_workspace_rules ON workspace_rules
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_workspace_members ON workspace_members;
CREATE POLICY rls_workspace_members ON workspace_members
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_webhook_configs ON webhook_configs;
CREATE POLICY rls_webhook_configs ON webhook_configs
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_user_api_tokens ON user_api_tokens;
CREATE POLICY rls_user_api_tokens ON user_api_tokens
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_upload_sessions ON upload_sessions;
CREATE POLICY rls_upload_sessions ON upload_sessions
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_rules ON rules;
CREATE POLICY rls_rules ON rules
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_rule_violation_logs ON rule_violation_logs;
CREATE POLICY rls_rule_violation_logs ON rule_violation_logs
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_recurring_schedules ON recurring_schedules;
CREATE POLICY rls_recurring_schedules ON recurring_schedules
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_projects ON projects;
CREATE POLICY rls_projects ON projects
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_oauth_grants ON oauth_grants;
CREATE POLICY rls_oauth_grants ON oauth_grants
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_notifications ON notifications;
CREATE POLICY rls_notifications ON notifications
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_notification_preferences ON notification_preferences;
CREATE POLICY rls_notification_preferences ON notification_preferences
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_integration_configs ON integration_configs;
CREATE POLICY rls_integration_configs ON integration_configs
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_initiatives ON initiatives;
CREATE POLICY rls_initiatives ON initiatives
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_host_local_qa_receivers ON host_local_qa_receivers;
CREATE POLICY rls_host_local_qa_receivers ON host_local_qa_receivers
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_host_local_qa_deliveries ON host_local_qa_deliveries;
CREATE POLICY rls_host_local_qa_deliveries ON host_local_qa_deliveries
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_extension_actors ON extension_actors;
CREATE POLICY rls_extension_actors ON extension_actors
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_existing_session_receivers ON existing_session_receivers;
CREATE POLICY rls_existing_session_receivers ON existing_session_receivers
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_existing_session_deliveries ON existing_session_deliveries;
CREATE POLICY rls_existing_session_deliveries ON existing_session_deliveries
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_event_bus_messages ON event_bus_messages;
CREATE POLICY rls_event_bus_messages ON event_bus_messages
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_agents ON agents;
CREATE POLICY rls_agents ON agents
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_agent_workspace_grants ON agent_workspace_grants;
CREATE POLICY rls_agent_workspace_grants ON agent_workspace_grants
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_agent_api_keys ON agent_api_keys;
CREATE POLICY rls_agent_api_keys ON agent_api_keys
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_agent_activity_log ON agent_activity_log;
CREATE POLICY rls_agent_activity_log ON agent_activity_log
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

DROP POLICY IF EXISTS rls_activity_log ON activity_log;
CREATE POLICY rls_activity_log ON activity_log
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

-- ===========================================================================
-- PART B (Rollback): Drop policies and disable RLS on 51 Group B2 + 35 Group A
-- ===========================================================================

DROP POLICY IF EXISTS rls_turn_outcomes ON turn_outcomes;
ALTER TABLE turn_outcomes DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_transition_receipt_policies ON transition_receipt_policies;
ALTER TABLE transition_receipt_policies DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_waits ON task_waits;
ALTER TABLE task_waits DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_list_snapshots ON task_list_snapshots;
ALTER TABLE task_list_snapshots DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_external_refs ON task_external_refs;
ALTER TABLE task_external_refs DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_event_outbox ON task_event_outbox;
ALTER TABLE task_event_outbox DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_start_after_receipts ON start_after_receipts;
ALTER TABLE start_after_receipts DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_release_ledger ON shared_result_release_ledger;
ALTER TABLE shared_result_release_ledger DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_registrations ON shared_result_registrations;
ALTER TABLE shared_result_registrations DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_outbox ON shared_result_outbox;
ALTER TABLE shared_result_outbox DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_export_files ON shared_result_export_files;
ALTER TABLE shared_result_export_files DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_reservation_pool_claims ON runtime_reservation_pool_claims;
ALTER TABLE runtime_reservation_pool_claims DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_quota_observations ON runtime_quota_observations;
ALTER TABLE runtime_quota_observations DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_quota_hourly ON runtime_quota_hourly;
ALTER TABLE runtime_quota_hourly DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_ordinary_review_fences ON runtime_ordinary_review_fences;
ALTER TABLE runtime_ordinary_review_fences DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_google_stage_spend ON runtime_google_stage_spend;
ALTER TABLE runtime_google_stage_spend DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_google_stage_native ON runtime_google_stage_native;
ALTER TABLE runtime_google_stage_native DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_execution_reports ON runtime_execution_reports;
ALTER TABLE runtime_execution_reports DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_execution_instances ON runtime_execution_instances;
ALTER TABLE runtime_execution_instances DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_controller_reports ON runtime_controller_reports;
ALTER TABLE runtime_controller_reports DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_catalog_revisions ON runtime_catalog_revisions;
ALTER TABLE runtime_catalog_revisions DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_artifact_provenance ON runtime_artifact_provenance;
ALTER TABLE runtime_artifact_provenance DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_project_result_disclosure_authorities ON project_result_disclosure_authorities;
ALTER TABLE project_result_disclosure_authorities DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_project_integrations ON project_integrations;
ALTER TABLE project_integrations DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_prechange_handback_receipts ON prechange_handback_receipts;
ALTER TABLE prechange_handback_receipts DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_parked_waits ON parked_waits;
ALTER TABLE parked_waits DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_oauth_tokens ON oauth_tokens;
ALTER TABLE oauth_tokens DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_reservations ON native_review_reservations;
ALTER TABLE native_review_reservations DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_receipts ON native_review_receipts;
ALTER TABLE native_review_receipts DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_markers ON native_review_markers;
ALTER TABLE native_review_markers DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_enrollment_revocations ON native_review_enrollment_revocations;
ALTER TABLE native_review_enrollment_revocations DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_delivery_links ON native_review_delivery_links;
ALTER TABLE native_review_delivery_links DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_authority_revocations ON native_review_authority_revocations;
ALTER TABLE native_review_authority_revocations DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_authorities ON native_review_authorities;
ALTER TABLE native_review_authorities DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_read_usage ON memory_read_usage;
ALTER TABLE memory_read_usage DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_chunks ON memory_chunks;
ALTER TABLE memory_chunks DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_lead_accept_observations ON lead_accept_observations;
ALTER TABLE lead_accept_observations DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_lead_accept_audit ON lead_accept_audit;
ALTER TABLE lead_accept_audit DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_human_gate_decisions ON human_gate_decisions;
ALTER TABLE human_gate_decisions DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_gate_predicate_log ON gate_predicate_log;
ALTER TABLE gate_predicate_log DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_gate_intake_receipts ON gate_intake_receipts;
ALTER TABLE gate_intake_receipts DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_gate_intake_audit ON gate_intake_audit;
ALTER TABLE gate_intake_audit DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_extension_event_subscriptions ON extension_event_subscriptions;
ALTER TABLE extension_event_subscriptions DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_document_chunks ON document_chunks;
ALTER TABLE document_chunks DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_dependency_binding_proposals ON dependency_binding_proposals;
ALTER TABLE dependency_binding_proposals DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_decision_requests ON decision_requests;
ALTER TABLE decision_requests DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_comment_mentions ON comment_mentions;
ALTER TABLE comment_mentions DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_comment_delivery_outcomes ON comment_delivery_outcomes;
ALTER TABLE comment_delivery_outcomes DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_artifact_reservations ON artifact_reservations;
ALTER TABLE artifact_reservations DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_controller_chat_snapshots ON agent_controller_chat_snapshots;
ALTER TABLE agent_controller_chat_snapshots DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_controllers ON agent_controllers;
ALTER TABLE agent_controllers DISABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS rls_workspace_theme ON workspace_theme;
ALTER TABLE workspace_theme DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_user_invites ON user_invites;
ALTER TABLE user_invites DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_task_prechange_routes ON task_prechange_routes;
ALTER TABLE task_prechange_routes DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_idempotency ON shared_result_idempotency;
ALTER TABLE shared_result_idempotency DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_exports ON shared_result_exports;
ALTER TABLE shared_result_exports DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_shared_result_disclosures ON shared_result_disclosures;
ALTER TABLE shared_result_disclosures DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_secret_refs ON secret_refs;
ALTER TABLE secret_refs DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_task_admissions ON runtime_task_admissions;
ALTER TABLE runtime_task_admissions DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_reservations ON runtime_reservations;
ALTER TABLE runtime_reservations DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_execution_attempts ON runtime_execution_attempts;
ALTER TABLE runtime_execution_attempts DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runtime_binding_admissions ON runtime_binding_admissions;
ALTER TABLE runtime_binding_admissions DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runner_private_admission_receipts ON runner_private_admission_receipts;
ALTER TABLE runner_private_admission_receipts DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runner_private_admission_preflights ON runner_private_admission_preflights;
ALTER TABLE runner_private_admission_preflights DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runner_private_admission_operations ON runner_private_admission_operations;
ALTER TABLE runner_private_admission_operations DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runner_private_admission_idempotency ON runner_private_admission_idempotency;
ALTER TABLE runner_private_admission_idempotency DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_runner_private_admissions ON runner_private_admissions;
ALTER TABLE runner_private_admissions DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_result_observer_grants ON result_observer_grants;
ALTER TABLE result_observer_grants DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_native_review_enrollments ON native_review_enrollments;
ALTER TABLE native_review_enrollments DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_stats_daily ON memory_stats_daily;
ALTER TABLE memory_stats_daily DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_simhash_repair_log ON memory_simhash_repair_log;
ALTER TABLE memory_simhash_repair_log DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_revisions ON memory_revisions;
ALTER TABLE memory_revisions DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_read_events ON memory_read_events;
ALTER TABLE memory_read_events DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_linker_simhash_repair_log ON memory_linker_simhash_repair_log;
ALTER TABLE memory_linker_simhash_repair_log DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_edges ON memory_edges;
ALTER TABLE memory_edges DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memory_base_daily ON memory_base_daily;
ALTER TABLE memory_base_daily DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_memories ON memories;
ALTER TABLE memories DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_lead_accept_principals ON lead_accept_principals;
ALTER TABLE lead_accept_principals DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_gate_intake_principals ON gate_intake_principals;
ALTER TABLE gate_intake_principals DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_device_auth_codes ON device_auth_codes;
ALTER TABLE device_auth_codes DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_chat_session_tokens ON chat_session_tokens;
ALTER TABLE chat_session_tokens DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_usage_turns ON agent_usage_turns;
ALTER TABLE agent_usage_turns DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_usage_hourly ON agent_usage_hourly;
ALTER TABLE agent_usage_hourly DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_tool_calls_daily ON agent_tool_calls_daily;
ALTER TABLE agent_tool_calls_daily DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_sessions ON agent_sessions;
ALTER TABLE agent_sessions DISABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS rls_agent_events ON agent_events;
ALTER TABLE agent_events DISABLE ROW LEVEL SECURITY;

-- ===========================================================================
-- PART A (Rollback): Drop policies, disable RLS, drop index + workspace_id
-- ===========================================================================

DROP POLICY IF EXISTS rls_task_transition_receipts ON task_transition_receipts;
ALTER TABLE task_transition_receipts DISABLE ROW LEVEL SECURITY;
DROP INDEX IF EXISTS idx_task_transition_receipts_workspace_id;
ALTER TABLE task_transition_receipts DROP COLUMN IF EXISTS workspace_id;
DROP POLICY IF EXISTS rls_task_acceptance_intent_revocations ON task_acceptance_intent_revocations;
ALTER TABLE task_acceptance_intent_revocations DISABLE ROW LEVEL SECURITY;
DROP INDEX IF EXISTS idx_task_acceptance_intent_revocations_workspace_id;
ALTER TABLE task_acceptance_intent_revocations DROP COLUMN IF EXISTS workspace_id;
DROP POLICY IF EXISTS rls_task_acceptance_intents ON task_acceptance_intents;
ALTER TABLE task_acceptance_intents DISABLE ROW LEVEL SECURITY;
DROP INDEX IF EXISTS idx_task_acceptance_intents_workspace_id;
ALTER TABLE task_acceptance_intents DROP COLUMN IF EXISTS workspace_id;
DROP POLICY IF EXISTS rls_idempotency_receipts ON idempotency_receipts;
ALTER TABLE idempotency_receipts DISABLE ROW LEVEL SECURITY;
DROP INDEX IF EXISTS idx_idempotency_receipts_workspace_id;
ALTER TABLE idempotency_receipts DROP COLUMN IF EXISTS workspace_id;
DROP POLICY IF EXISTS rls_idempotency_keys ON idempotency_keys;
ALTER TABLE idempotency_keys DISABLE ROW LEVEL SECURITY;
DROP INDEX IF EXISTS idx_idempotency_keys_workspace_id;
ALTER TABLE idempotency_keys DROP COLUMN IF EXISTS workspace_id;
DROP POLICY IF EXISTS rls_closed_followup_roots ON closed_followup_roots;
ALTER TABLE closed_followup_roots DISABLE ROW LEVEL SECURITY;
DROP INDEX IF EXISTS idx_closed_followup_roots_workspace_id;
ALTER TABLE closed_followup_roots DROP COLUMN IF EXISTS workspace_id;
DROP POLICY IF EXISTS rls_closed_followup_reopen_claims ON closed_followup_reopen_claims;
ALTER TABLE closed_followup_reopen_claims DISABLE ROW LEVEL SECURITY;
DROP INDEX IF EXISTS idx_closed_followup_reopen_claims_workspace_id;
ALTER TABLE closed_followup_reopen_claims DROP COLUMN IF EXISTS workspace_id;
DROP POLICY IF EXISTS rls_closed_followup_pending ON closed_followup_pending;
ALTER TABLE closed_followup_pending DISABLE ROW LEVEL SECURITY;
DROP INDEX IF EXISTS idx_closed_followup_pending_workspace_id;
ALTER TABLE closed_followup_pending DROP COLUMN IF EXISTS workspace_id;
DROP POLICY IF EXISTS rls_chat_session_stops ON chat_session_stops;
ALTER TABLE chat_session_stops DISABLE ROW LEVEL SECURITY;
DROP INDEX IF EXISTS idx_chat_session_stops_workspace_id;
ALTER TABLE chat_session_stops DROP COLUMN IF EXISTS workspace_id;
