-- +goose Up
-- Remove one-shot billing_review_entry schema objects cleanly.
-- Drops all triggers, tables, and functions created by 20261207100_billing_review_entry.sql.

DROP TRIGGER IF EXISTS zz_billing_review_entry_runtime_version ON tasks;
DROP TRIGGER IF EXISTS billing_review_entry_close_cycle ON tasks;
DROP TRIGGER IF EXISTS billing_review_entry_guard_assignment ON tasks;
DROP TRIGGER IF EXISTS billing_review_entry_assignment_fence ON activity_log;
DROP TRIGGER IF EXISTS billing_review_entry_wait_fence ON task_waits;

DROP TABLE IF EXISTS billing_review_entry_observations;
DROP TABLE IF EXISTS billing_review_entry_receipts;
DROP TABLE IF EXISTS billing_review_entry_authorities;

DROP FUNCTION IF EXISTS billing_review_entry_runtime_version();
DROP FUNCTION IF EXISTS billing_review_entry_close_cycle();
DROP FUNCTION IF EXISTS billing_review_entry_guard_assignment();
DROP FUNCTION IF EXISTS billing_review_entry_active_receipt(uuid, uuid);
DROP FUNCTION IF EXISTS billing_review_entry_touch_task();
DROP FUNCTION IF EXISTS billing_review_entry_immutable();

-- +goose Down
-- Irreversible removal of one-shot billing_review_entry objects; nothing to restore.
SELECT 1;
