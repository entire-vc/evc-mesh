-- +goose Up
ALTER TABLE runtime_reservations ADD COLUMN release_provider_terminal_proof JSONB;

-- +goose Down
ALTER TABLE runtime_reservations DROP COLUMN release_provider_terminal_proof;
