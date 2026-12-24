-- +goose Up
-- Scoped personal API tokens of a user (mpat_), for a client that acts as the
-- person (answering a human gate) without holding their 15-minute interactive
-- JWT. One token is pinned to one workspace and carries an explicit scope list.
--
-- Only the keyed digest is stored (HMAC-SHA256, hex): the secret part of the
-- token is 256 bits from crypto/rand and is shown to the user exactly once.
CREATE TABLE user_api_tokens (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    workspace_id  UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    token_prefix  VARCHAR(32) NOT NULL,
    token_sha256  TEXT NOT NULL,
    label         VARCHAR(128) NOT NULL DEFAULT '',
    scopes        TEXT[] NOT NULL DEFAULT '{}',
    expires_at    TIMESTAMPTZ NOT NULL,
    last_used_at  TIMESTAMPTZ,
    revoked_at    TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX uq_user_api_tokens_sha256 ON user_api_tokens (token_sha256);
CREATE INDEX idx_user_api_tokens_user_revoked ON user_api_tokens (user_id, revoked_at);

ALTER TABLE user_api_tokens ENABLE ROW LEVEL SECURITY;
CREATE POLICY rls_user_api_tokens ON user_api_tokens
    USING (workspace_id = current_setting('app.current_workspace_id', true)::uuid)
    WITH CHECK (workspace_id = current_setting('app.current_workspace_id', true)::uuid);

-- +goose Down
DROP TABLE IF EXISTS user_api_tokens;
