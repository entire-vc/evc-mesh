-- +goose Up
-- Additive launch evidence only; these aliases never grant account access.
-- Existing reports/rows retain NULL until a current publisher sends evidence.
ALTER TABLE runtime_execution_attempts
    ADD COLUMN route_provider TEXT,
    ADD COLUMN route_account_ref TEXT,
    ADD COLUMN route_generation TEXT;

-- +goose Down
ALTER TABLE runtime_execution_attempts
    DROP COLUMN route_generation,
    DROP COLUMN route_account_ref,
    DROP COLUMN route_provider;
