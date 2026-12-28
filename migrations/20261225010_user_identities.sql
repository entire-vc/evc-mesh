-- +goose Up

-- Links external OpenID Connect identities (issuer, subject) to local Mesh users.
CREATE TABLE user_identities (
    id             UUID PRIMARY KEY,
    user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    issuer         VARCHAR(500) NOT NULL,
    subject        VARCHAR(255) NOT NULL,
    email_at_login VARCHAR(320),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_login_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_user_identities_issuer_subject UNIQUE (issuer, subject)
);

CREATE INDEX idx_user_identities_user_id ON user_identities(user_id);

-- +goose Down
DROP TABLE IF EXISTS user_identities;
