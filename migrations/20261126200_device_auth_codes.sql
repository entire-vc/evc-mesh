-- +goose Up
-- RFC 8628 Device Authorization Flow codes for connecting external clients
-- (such as BB Plugin / CLI) to a user's Mesh account without localhost redirects.
--
-- Security invariants:
--   - device_code is never stored raw; only its keyed HMAC-SHA256 hex digest
--     (device_code_sha256) lives here.
--   - When approved, the freshly minted User PAT is stored ONLY encrypted with
--     AES-256-GCM (enc:v1:...) and erased atomically on first poll (status ->
--     consumed, encrypted_token -> NULL) or once expires_at passes.
CREATE TABLE device_auth_codes (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    device_code_sha256 TEXT NOT NULL,
    user_code          VARCHAR(16) NOT NULL,
    client_name        VARCHAR(100) NOT NULL,
    device_label       VARCHAR(100) NOT NULL DEFAULT '',
    requested_scopes   TEXT[] NOT NULL DEFAULT '{}',
    status             VARCHAR(16) NOT NULL DEFAULT 'pending'
                       CHECK (status IN ('pending', 'approved', 'denied', 'consumed')),
    interval_seconds   INTEGER NOT NULL DEFAULT 5 CHECK (interval_seconds >= 1),
    last_polled_at     TIMESTAMPTZ,
    user_id            UUID REFERENCES users(id) ON DELETE CASCADE,
    workspace_id       UUID REFERENCES workspaces(id) ON DELETE CASCADE,
    workspace_name     VARCHAR(255) NOT NULL DEFAULT '',
    user_email         VARCHAR(255) NOT NULL DEFAULT '',
    approved_scopes    TEXT[] NOT NULL DEFAULT '{}',
    token_id           UUID REFERENCES user_api_tokens(id) ON DELETE SET NULL,
    encrypted_token    TEXT CHECK (encrypted_token IS NULL OR encrypted_token LIKE 'enc:v1:%'),
    expires_at         TIMESTAMPTZ NOT NULL,
    approved_at        TIMESTAMPTZ,
    consumed_at        TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX uq_device_auth_codes_device_sha256 ON device_auth_codes (device_code_sha256);
CREATE UNIQUE INDEX uq_device_auth_codes_user_code ON device_auth_codes (user_code);
CREATE INDEX idx_device_auth_codes_expires_at ON device_auth_codes (expires_at);

-- +goose Down
DROP TABLE IF EXISTS device_auth_codes;
