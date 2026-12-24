-- +goose Up
ALTER TABLE runtime_reservations ADD COLUMN w3_writer_reservation_id UUID;
ALTER TABLE runtime_reservations ADD CONSTRAINT runtime_reservations_w3_requires_checkout
    CHECK (w3_writer_reservation_id IS NULL OR (
        checkout_request_id IS NOT NULL AND ops_prechange_owner_id IS NULL
        AND ordinary_review IS NULL AND NOT task_scoped AND w3_writer_reservation_id <> id
    ));
DROP INDEX runtime_reservations_active_task;
CREATE UNIQUE INDEX runtime_reservations_active_task ON runtime_reservations(task_id)
    WHERE state IN ('reserved','consumed') AND ops_prechange_owner_id IS NULL AND w3_writer_reservation_id IS NULL;

-- +goose Down
-- A consumed inference worker occupies capacity until a proven stop.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM runtime_reservations WHERE w3_writer_reservation_id IS NOT NULL AND state IN ('reserved','consumed')) THEN
        RAISE EXCEPTION 'drain active W3 inference reservations before rollback';
    END IF;
END $$;
-- +goose StatementEnd
DELETE FROM runtime_reservations WHERE w3_writer_reservation_id IS NOT NULL;
DROP INDEX runtime_reservations_active_task;
ALTER TABLE runtime_reservations DROP COLUMN w3_writer_reservation_id;
CREATE UNIQUE INDEX runtime_reservations_active_task ON runtime_reservations(task_id)
    WHERE state IN ('reserved','consumed') AND ops_prechange_owner_id IS NULL;
