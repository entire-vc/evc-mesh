-- +goose Up
ALTER TABLE installed_extensions
    ADD COLUMN metadata_revision BIGINT NOT NULL DEFAULT 1 CHECK (metadata_revision > 0),
    ADD COLUMN private_pending BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN private_provenance JSONB CHECK (private_provenance IS NULL OR jsonb_typeof(private_provenance) = 'object'),
    ADD COLUMN private_operation_id UUID;

CREATE TABLE runner_private_admissions (
    id UUID PRIMARY KEY,
    schema_version INT NOT NULL CHECK (schema_version = 1),
    instance_binding TEXT NOT NULL CHECK (length(instance_binding) > 0),
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE RESTRICT,
    extension_id VARCHAR(64) NOT NULL CHECK (extension_id = 'agent-runner'),
    controller_ref TEXT NOT NULL CHECK (length(controller_ref) > 0),
    contract_card_id UUID NOT NULL REFERENCES tasks(id) ON DELETE RESTRICT,
    owner_card_id UUID NOT NULL REFERENCES tasks(id) ON DELETE RESTRICT,
    issuer_id UUID NOT NULL,
    installer_id UUID NOT NULL,
    recovery_operator_id UUID NOT NULL,
    reviewer_id UUID NOT NULL,
    admission_sha256 TEXT NOT NULL CHECK (admission_sha256 ~ '^[0-9a-f]{64}$'),
    policy_sha256 TEXT NOT NULL CHECK (policy_sha256 ~ '^[0-9a-f]{64}$'),
    policy_mode TEXT NOT NULL CHECK (policy_mode IN ('prod', 'test')),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    status TEXT NOT NULL CHECK (status IN ('active', 'revoked')),
    subject JSONB NOT NULL CHECK (jsonb_typeof(subject) = 'object'),
    archive_artifact_id UUID NOT NULL REFERENCES artifacts(id) ON DELETE RESTRICT,
    archive_sha256 TEXT NOT NULL CHECK (archive_sha256 ~ '^[0-9a-f]{64}$'),
    target_manifest JSONB NOT NULL CHECK (jsonb_typeof(target_manifest) = 'object'),
    target_manifest_sha256 TEXT NOT NULL CHECK (target_manifest_sha256 ~ '^[0-9a-f]{64}$'),
    source_review_comment_id UUID NOT NULL,
    source_review_digest TEXT NOT NULL CHECK (source_review_digest ~ '^[0-9a-f]{64}$'),
    install_auth_comment_id UUID NOT NULL,
    install_auth_digest TEXT NOT NULL CHECK (install_auth_digest ~ '^[0-9a-f]{64}$'),
    baseline_snapshot JSONB NOT NULL CHECK (jsonb_typeof(baseline_snapshot) = 'object'),
    baseline_metadata_revision BIGINT NOT NULL CHECK (baseline_metadata_revision > 0),
    initial_receipt_id UUID NOT NULL,
    last_receipt_id UUID NOT NULL,
    revoked_at TIMESTAMPTZ,
    revoked_by UUID,
    revoke_reason TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (instance_binding, workspace_id, admission_sha256)
);

CREATE INDEX idx_runner_private_admissions_ws ON runner_private_admissions(workspace_id, created_at DESC);

CREATE TABLE runner_private_admission_preflights (
    receipt_id UUID PRIMARY KEY,
    admission_id UUID NOT NULL REFERENCES runner_private_admissions(id) ON DELETE RESTRICT,
    workspace_id UUID NOT NULL,
    actor_id UUID NOT NULL,
    expected_admission_sha256 TEXT NOT NULL CHECK (expected_admission_sha256 ~ '^[0-9a-f]{64}$'),
    expected_admission_revision BIGINT NOT NULL CHECK (expected_admission_revision > 0),
    expected_metadata_revision BIGINT NOT NULL CHECK (expected_metadata_revision > 0),
    observed_version TEXT NOT NULL CHECK (length(observed_version) > 0),
    observed_source_commit TEXT NOT NULL CHECK (observed_source_commit ~ '^[0-9a-f]{40}$'),
    rollback_anchor_sha256 TEXT NOT NULL CHECK (rollback_anchor_sha256 ~ '^[0-9a-f]{64}$'),
    checked_at TIMESTAMPTZ NOT NULL,
    valid_until TIMESTAMPTZ NOT NULL,
    consumed_by_operation_id UUID
);

CREATE INDEX idx_runner_private_preflights_admission ON runner_private_admission_preflights(admission_id, checked_at DESC);

CREATE TABLE runner_private_admission_operations (
    id UUID PRIMARY KEY,
    admission_id UUID NOT NULL UNIQUE REFERENCES runner_private_admissions(id) ON DELETE RESTRICT,
    workspace_id UUID NOT NULL,
    extension_id VARCHAR(64) NOT NULL CHECK (extension_id = 'agent-runner'),
    admission_sha256 TEXT NOT NULL CHECK (admission_sha256 ~ '^[0-9a-f]{64}$'),
    state TEXT NOT NULL CHECK (state IN ('installing', 'installed', 'recovery_required', 'rolled_back')),
    metadata_revision BIGINT NOT NULL CHECK (metadata_revision > 0),
    baseline_metadata_revision BIGINT NOT NULL CHECK (baseline_metadata_revision > 0),
    rollback_anchor_sha256 TEXT NOT NULL CHECK (rollback_anchor_sha256 ~ '^[0-9a-f]{64}$'),
    preflight_receipt_id UUID NOT NULL REFERENCES runner_private_admission_preflights(receipt_id) ON DELETE RESTRICT,
    switch_not_after TIMESTAMPTZ NOT NULL,
    reconcile_deadline TIMESTAMPTZ NOT NULL,
    before_row JSONB NOT NULL CHECK (jsonb_typeof(before_row) = 'object'),
    before_snapshot JSONB NOT NULL CHECK (jsonb_typeof(before_snapshot) = 'object'),
    after_snapshot JSONB CHECK (after_snapshot IS NULL OR jsonb_typeof(after_snapshot) = 'object'),
    installer_receipt_artifact_id UUID REFERENCES artifacts(id) ON DELETE RESTRICT,
    installer_receipt_sha256 TEXT CHECK (installer_receipt_sha256 IS NULL OR installer_receipt_sha256 ~ '^[0-9a-f]{64}$'),
    installer_receipt_snapshot JSONB CHECK (installer_receipt_snapshot IS NULL OR jsonb_typeof(installer_receipt_snapshot) = 'object'),
    rollback_receipt_artifact_id UUID REFERENCES artifacts(id) ON DELETE RESTRICT,
    rollback_receipt_sha256 TEXT CHECK (rollback_receipt_sha256 IS NULL OR rollback_receipt_sha256 ~ '^[0-9a-f]{64}$'),
    rollback_receipt_snapshot JSONB CHECK (rollback_receipt_snapshot IS NULL OR jsonb_typeof(rollback_receipt_snapshot) = 'object'),
    last_receipt_id UUID NOT NULL,
    created_by UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX idx_runner_private_ops_single_active
    ON runner_private_admission_operations(extension_id)
    WHERE state IN ('installing', 'recovery_required');

ALTER TABLE installed_extensions
    ADD CONSTRAINT installed_extensions_private_op_fk
    FOREIGN KEY (private_operation_id) REFERENCES runner_private_admission_operations(id) ON DELETE RESTRICT;

CREATE TABLE runner_private_admission_receipts (
    seq BIGSERIAL NOT NULL,
    id UUID PRIMARY KEY,
    admission_id UUID NOT NULL REFERENCES runner_private_admissions(id) ON DELETE RESTRICT,
    operation_id UUID REFERENCES runner_private_admission_operations(id) ON DELETE RESTRICT,
    workspace_id UUID NOT NULL,
    action TEXT NOT NULL CHECK (action IN ('submit', 'preflight', 'begin', 'reconcile', 'rollback', 'revoke', 'deadline_expired')),
    actor_id UUID,
    actor_type TEXT NOT NULL CHECK (actor_type IN ('agent', 'system')),
    state TEXT NOT NULL CHECK (length(state) > 0),
    admission_revision BIGINT NOT NULL CHECK (admission_revision > 0),
    metadata_revision BIGINT NOT NULL CHECK (metadata_revision > 0),
    artifact_id UUID REFERENCES artifacts(id) ON DELETE RESTRICT,
    artifact_sha256 TEXT CHECK (artifact_sha256 IS NULL OR artifact_sha256 ~ '^[0-9a-f]{64}$'),
    evidence_snapshot JSONB NOT NULL DEFAULT '{}'::jsonb,
    before_snapshot JSONB,
    after_snapshot JSONB,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((actor_type = 'system' AND actor_id IS NULL) OR (actor_type = 'agent' AND actor_id IS NOT NULL))
);

CREATE INDEX idx_runner_private_receipts_admission ON runner_private_admission_receipts(admission_id, seq ASC);
CREATE INDEX idx_runner_private_receipts_operation ON runner_private_admission_receipts(operation_id, seq ASC) WHERE operation_id IS NOT NULL;

CREATE TABLE runner_private_admission_idempotency (
    instance_binding TEXT NOT NULL,
    workspace_id UUID NOT NULL,
    actor_id UUID NOT NULL,
    method TEXT NOT NULL,
    resource_key TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    request_sha256 TEXT NOT NULL CHECK (request_sha256 ~ '^[0-9a-f]{64}$'),
    artifact_sha256 TEXT CHECK (artifact_sha256 IS NULL OR artifact_sha256 ~ '^[0-9a-f]{64}$'),
    status_code INT NOT NULL,
    response_body JSONB NOT NULL,
    admission_id UUID REFERENCES runner_private_admissions(id) ON DELETE RESTRICT,
    operation_id UUID REFERENCES runner_private_admission_operations(id) ON DELETE RESTRICT,
    receipt_id UUID REFERENCES runner_private_admission_receipts(id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (instance_binding, workspace_id, actor_id, method, resource_key, idempotency_key)
);

-- +goose StatementBegin
CREATE FUNCTION forbid_runner_private_admission_receipt_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'runner_private_admission_receipts is append-only and immutable' USING ERRCODE = '23514';
END $$;
-- +goose StatementEnd

CREATE TRIGGER runner_private_admission_receipts_immutable
    BEFORE UPDATE OR DELETE ON runner_private_admission_receipts
    FOR EACH ROW EXECUTE FUNCTION forbid_runner_private_admission_receipt_mutation();

-- +goose StatementBegin
CREATE FUNCTION forbid_runner_private_admission_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'runner private admission records cannot be deleted' USING ERRCODE = '23514';
END $$;
-- +goose StatementEnd

CREATE TRIGGER runner_private_admissions_no_delete
    BEFORE DELETE ON runner_private_admissions
    FOR EACH ROW EXECUTE FUNCTION forbid_runner_private_admission_delete();

CREATE TRIGGER runner_private_admission_operations_no_delete
    BEFORE DELETE ON runner_private_admission_operations
    FOR EACH ROW EXECUTE FUNCTION forbid_runner_private_admission_delete();

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM runner_private_admissions)
       OR EXISTS (SELECT 1 FROM runner_private_admission_receipts)
       OR EXISTS (SELECT 1 FROM installed_extensions WHERE private_provenance IS NOT NULL OR private_pending) THEN
        RAISE EXCEPTION 'runner private admission records exist: retain schema; rollback binaries only';
    END IF;
END $$;
-- +goose StatementEnd

DROP TRIGGER runner_private_admission_operations_no_delete ON runner_private_admission_operations;
DROP TRIGGER runner_private_admissions_no_delete ON runner_private_admissions;
DROP FUNCTION forbid_runner_private_admission_delete();
DROP TRIGGER runner_private_admission_receipts_immutable ON runner_private_admission_receipts;
DROP FUNCTION forbid_runner_private_admission_receipt_mutation();
DROP TABLE runner_private_admission_idempotency;
DROP TABLE runner_private_admission_receipts;
ALTER TABLE installed_extensions DROP CONSTRAINT installed_extensions_private_op_fk;
DROP TABLE runner_private_admission_operations;
DROP TABLE runner_private_admission_preflights;
DROP TABLE runner_private_admissions;
ALTER TABLE installed_extensions
    DROP COLUMN private_operation_id,
    DROP COLUMN private_provenance,
    DROP COLUMN private_pending,
    DROP COLUMN metadata_revision;
