-- +goose Up
-- Additive, disabled-by-default storage. No authority is provisioned here.
ALTER TABLE tasks ADD COLUMN result_assignee_generation bigint NOT NULL DEFAULT 1
    CHECK (result_assignee_generation > 0);

CREATE TABLE project_result_disclosure_authorities (
    project_id uuid NOT NULL REFERENCES projects(id),
    actor_id uuid NOT NULL REFERENCES agents(id),
    generation bigint NOT NULL CHECK (generation > 0),
    owner_decision_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz,
    PRIMARY KEY (project_id, actor_id, generation),
    UNIQUE (project_id,actor_id,generation,owner_decision_id)
);
CREATE UNIQUE INDEX project_result_disclosure_authorities_current
    ON project_result_disclosure_authorities(project_id, actor_id) WHERE revoked_at IS NULL;

-- PostgreSQL bytea is the private immutable export storage, capped at 1 MiB
-- across at most eight files. No ordinary artifact/download route reads it.
CREATE TABLE shared_result_exports (
    id uuid PRIMARY KEY,
    source_task_id uuid NOT NULL REFERENCES tasks(id),
    source_project_id uuid NOT NULL REFERENCES projects(id),
    workspace_id uuid NOT NULL REFERENCES workspaces(id),
    publisher_id uuid NOT NULL REFERENCES agents(id),
    source_assignee_generation bigint NOT NULL CHECK (source_assignee_generation > 0),
    result_name text NOT NULL CHECK (char_length(result_name) BETWEEN 1 AND 500),
    result_revision bigint NOT NULL CHECK (result_revision > 0),
    canonical_envelope bytea NOT NULL CHECK (octet_length(canonical_envelope) BETWEEN 2 AND 1048576),
    envelope_sha256 text NOT NULL CHECK (envelope_sha256 = encode(sha256(canonical_envelope),'hex')),
    scope_sha256 text NOT NULL CHECK (scope_sha256 ~ '^[0-9a-f]{64}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (id,source_project_id,workspace_id,envelope_sha256,scope_sha256)
);
-- Bound the index entry size while retaining exact name comparison in the API.
CREATE UNIQUE INDEX shared_result_exports_business_revision
    ON shared_result_exports(source_task_id,md5(result_name),result_revision);
CREATE TABLE shared_result_export_files (
    export_id uuid NOT NULL REFERENCES shared_result_exports(id),
    artifact_id uuid NOT NULL,
    ordinal smallint NOT NULL CHECK (ordinal BETWEEN 0 AND 7),
    content bytea NOT NULL CHECK (octet_length(content) <= 1048576),
    content_sha256 text NOT NULL CHECK (content_sha256 = encode(sha256(content),'hex')),
    size_bytes bigint NOT NULL CHECK (size_bytes = octet_length(content)),
    PRIMARY KEY (export_id,artifact_id),
    UNIQUE (export_id,ordinal)
);

CREATE TABLE shared_result_disclosures (
    id uuid PRIMARY KEY,
    export_id uuid NOT NULL,
    source_project_id uuid NOT NULL,
    workspace_id uuid NOT NULL,
    envelope_sha256 text NOT NULL,
    scope_sha256 text NOT NULL,
    receiver_id uuid NOT NULL REFERENCES agents(id),
    receiver_task_id uuid NOT NULL REFERENCES tasks(id),
    expected_receiver_generation bigint NOT NULL CHECK (expected_receiver_generation > 0),
    issuer_id uuid NOT NULL,
    authority_generation bigint NOT NULL CHECK (authority_generation > 0),
    owner_decision_id uuid NOT NULL,
    owner_consent_receipt_id uuid NOT NULL UNIQUE,
    supersedes_grant_id uuid UNIQUE REFERENCES shared_result_disclosures(id),
    state text NOT NULL DEFAULT 'authorized' CHECK (state IN ('authorized','active','revoked')),
    authorization_epoch bigint NOT NULL DEFAULT 1 CHECK (authorization_epoch > 0),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz,
    CHECK ((state='revoked') = (revoked_at IS NOT NULL)),
    FOREIGN KEY (export_id,source_project_id,workspace_id,envelope_sha256,scope_sha256)
        REFERENCES shared_result_exports(id,source_project_id,workspace_id,envelope_sha256,scope_sha256),
    FOREIGN KEY (source_project_id,issuer_id,authority_generation,owner_decision_id)
        REFERENCES project_result_disclosure_authorities(project_id,actor_id,generation,owner_decision_id),
    UNIQUE (id,export_id,receiver_task_id,receiver_id)
);
CREATE UNIQUE INDEX shared_result_disclosures_one_current ON shared_result_disclosures
    (export_id,receiver_task_id,receiver_id) WHERE state<>'revoked';

ALTER TABLE task_waits DROP CONSTRAINT task_waits_kind_check;
ALTER TABLE task_waits ADD CONSTRAINT task_waits_kind_check CHECK (
    kind IN ('card','mr','pipeline','time','decision','human','merge','registered','manual','result','shared_result'));
ALTER TABLE task_waits DROP CONSTRAINT task_waits_server_card;
ALTER TABLE task_waits ADD CONSTRAINT task_waits_server_card CHECK (NOT server_observed OR kind IN ('card','shared_result'));
ALTER TABLE task_waits ADD CONSTRAINT task_waits_shared_result_only CHECK (kind<>'shared_result' OR (
    target_task_id IS NULL AND target_condition IS NULL AND criterion IS NULL AND vcs_link_id IS NULL
    AND provider IS NULL AND project_path IS NULL AND mr_iid IS NULL AND pipeline_id IS NULL
    AND cardinality(required_jobs)=0 AND until_state IS NULL AND until_at IS NULL AND event_ref IS NULL
    AND evidence_source IS NULL AND evidence_why IS NULL AND until_at_offset IS NULL AND evidence_status IS NULL
    AND after_sha IS NULL AND after_pipeline_id IS NULL AND after_status IS NULL AND registration IS NULL
    AND registration_ref IS NULL AND decision_request_id IS NULL AND human_gate_ref IS NULL
    AND addressee IS NULL AND question IS NULL AND server_observed
    AND dependency_id IS NULL AND dependency_generation IS NULL AND dependency_owned IS NULL));
ALTER TABLE task_waits ADD CONSTRAINT task_waits_shared_result_coordinates UNIQUE (id,task_id,agent_id,session_id);

CREATE TABLE shared_result_registrations (
    wait_id uuid PRIMARY KEY REFERENCES task_waits(id),
    disclosure_id uuid NOT NULL UNIQUE,
    export_id uuid NOT NULL,
    receiver_task_id uuid NOT NULL,
    receiver_id uuid NOT NULL,
    receiver_session_id text NOT NULL CHECK (char_length(receiver_session_id) BETWEEN 1 AND 200),
    checkout_generation bigint NOT NULL CHECK (checkout_generation > 0),
    canonical_binding bytea NOT NULL CHECK (octet_length(canonical_binding) BETWEEN 2 AND 16384),
    binding_sha256 text NOT NULL CHECK (binding_sha256 = encode(sha256(canonical_binding),'hex')),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN
        ('pending','approved','rejected','conflict','error','revoked','cancelled','superseded')),
    intent_id uuid,
    seal_manifest bytea,
    seal_sha256 text,
    outbox_event_id uuid UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (disclosure_id,export_id,receiver_task_id,receiver_id)
        REFERENCES shared_result_disclosures(id,export_id,receiver_task_id,receiver_id),
    FOREIGN KEY (wait_id,receiver_task_id,receiver_id,receiver_session_id)
        REFERENCES task_waits(id,task_id,agent_id,session_id),
    UNIQUE (wait_id,disclosure_id),
    UNIQUE (outbox_event_id,wait_id,disclosure_id),
    UNIQUE (wait_id,disclosure_id,export_id,receiver_task_id,receiver_id),
    CHECK (seal_manifest IS NOT NULL OR state NOT IN ('approved','rejected')),
    CHECK ((seal_manifest IS NULL AND intent_id IS NULL AND seal_sha256 IS NULL AND outbox_event_id IS NULL)
        OR (seal_manifest IS NOT NULL AND octet_length(seal_manifest) BETWEEN 2 AND 32768
            AND intent_id IS NOT NULL AND seal_sha256 IS NOT NULL
            AND seal_sha256=encode(sha256(seal_manifest),'hex') AND outbox_event_id IS NOT NULL))
);
-- The durable outbox contains opaque coordinates only, never source metadata.
CREATE TABLE shared_result_outbox (
    event_id uuid PRIMARY KEY,
    wait_id uuid NOT NULL UNIQUE,
    disclosure_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    suppressed_at timestamptz,
    FOREIGN KEY (wait_id,disclosure_id) REFERENCES shared_result_registrations(wait_id,disclosure_id),
    FOREIGN KEY (event_id,wait_id,disclosure_id)
        REFERENCES shared_result_registrations(outbox_event_id,wait_id,disclosure_id) DEFERRABLE INITIALLY DEFERRED,
    UNIQUE (event_id,wait_id,disclosure_id)
);
-- Neither a seal without an outbox event nor a foreign event can commit.
-- Deferred because seal and event are written in the same transaction.
ALTER TABLE shared_result_registrations ADD CONSTRAINT shared_result_seal_outbox
    FOREIGN KEY (outbox_event_id,wait_id,disclosure_id)
    REFERENCES shared_result_outbox(event_id,wait_id,disclosure_id) DEFERRABLE INITIALLY DEFERRED;
CREATE TABLE shared_result_release_ledger (
    receiver_task_id uuid NOT NULL REFERENCES tasks(id),
    receiver_id uuid NOT NULL REFERENCES agents(id),
    export_id uuid NOT NULL REFERENCES shared_result_exports(id),
    wait_id uuid NOT NULL UNIQUE,
    disclosure_id uuid NOT NULL,
    outbox_event_id uuid NOT NULL,
    delivery_event_id uuid NOT NULL UNIQUE,
    authorization_epoch bigint NOT NULL CHECK (authorization_epoch > 0),
    released_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (receiver_task_id,receiver_id,export_id),
    FOREIGN KEY (wait_id,disclosure_id,export_id,receiver_task_id,receiver_id)
        REFERENCES shared_result_registrations(wait_id,disclosure_id,export_id,receiver_task_id,receiver_id),
    FOREIGN KEY (outbox_event_id,wait_id,disclosure_id)
        REFERENCES shared_result_outbox(event_id,wait_id,disclosure_id)
);
CREATE TABLE shared_result_idempotency (
    actor_id uuid NOT NULL REFERENCES agents(id),
    workspace_id uuid NOT NULL REFERENCES workspaces(id),
    idempotency_key uuid NOT NULL,
    operation text NOT NULL CHECK (char_length(operation) BETWEEN 1 AND 200),
    request_sha256 text NOT NULL CHECK (request_sha256 ~ '^[0-9a-f]{64}$'),
    response bytea NOT NULL CHECK (octet_length(response) <= 2097152),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (actor_id,workspace_id,idempotency_key)
);

-- +goose StatementBegin
CREATE FUNCTION shared_result_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'shared result immutable audit record' USING ERRCODE='23514';
END $$;
CREATE FUNCTION shared_result_check_file_set() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE e shared_result_exports; f record; item jsonb; total bigint; n bigint; target uuid;
BEGIN
    IF TG_TABLE_NAME='shared_result_exports' THEN target := NEW.id; ELSE target := NEW.export_id; END IF;
    SELECT * INTO STRICT e FROM shared_result_exports WHERE id=target FOR UPDATE;
    SELECT count(*),coalesce(sum(size_bytes),0) INTO n,total FROM shared_result_export_files WHERE export_id=target;
    IF n>8 OR total>1048576 THEN
        RAISE EXCEPTION 'shared result file limits exceeded' USING ERRCODE='23514';
    END IF;
    -- Deferred check observes the complete transaction, including empty sets.
    IF n<>jsonb_array_length(convert_from(e.canonical_envelope,'UTF8')::jsonb->'manifest') THEN
        RAISE EXCEPTION 'shared result file set mismatch' USING ERRCODE='23514';
    END IF;
    FOR f IN SELECT * FROM shared_result_export_files WHERE export_id=target LOOP
        SELECT v INTO item FROM jsonb_array_elements(convert_from(e.canonical_envelope,'UTF8')::jsonb->'manifest') v
            WHERE v->>'export_artifact_id'=f.artifact_id::text;
        IF item IS NULL OR item->>'content_sha256' IS DISTINCT FROM f.content_sha256
            OR (item->>'size')::bigint IS DISTINCT FROM f.size_bytes THEN
            RAISE EXCEPTION 'shared result file identity mismatch' USING ERRCODE='23514';
        END IF;
    END LOOP;
    RETURN NULL;
END $$;
CREATE FUNCTION shared_result_protect_disclosure() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' THEN
        RAISE EXCEPTION 'shared result consent is immutable' USING ERRCODE='23514';
    END IF;
    IF (to_jsonb(NEW)-ARRAY['state','authorization_epoch','revision','revoked_at'])
        IS DISTINCT FROM (to_jsonb(OLD)-ARRAY['state','authorization_epoch','revision','revoked_at']) THEN
        RAISE EXCEPTION 'shared result consent binding is immutable' USING ERRCODE='23514';
    END IF;
    IF NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
    IF OLD.state='revoked' OR NEW.revision<>OLD.revision+1 OR
        NOT ((OLD.state='authorized' AND NEW.state='active' AND NEW.authorization_epoch=OLD.authorization_epoch AND NEW.revoked_at IS NULL)
            OR (NEW.state='revoked' AND NEW.authorization_epoch=OLD.authorization_epoch+1 AND NEW.revoked_at IS NOT NULL)) THEN
        RAISE EXCEPTION 'invalid shared result authorization transition' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;
CREATE FUNCTION shared_result_protect_registration() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' THEN
        RAISE EXCEPTION 'shared result registration is immutable' USING ERRCODE='23514';
    END IF;
    IF (to_jsonb(NEW)-ARRAY['state','intent_id','seal_manifest','seal_sha256','outbox_event_id'])
        IS DISTINCT FROM (to_jsonb(OLD)-ARRAY['state','intent_id','seal_manifest','seal_sha256','outbox_event_id'])
        OR (OLD.seal_manifest IS NOT NULL AND ROW(NEW.intent_id,NEW.seal_manifest,NEW.seal_sha256,NEW.outbox_event_id)
            IS DISTINCT FROM ROW(OLD.intent_id,OLD.seal_manifest,OLD.seal_sha256,OLD.outbox_event_id)) THEN
        RAISE EXCEPTION 'shared result registration binding and seal are immutable' USING ERRCODE='23514';
    END IF;
    IF OLD.state IN ('revoked','cancelled','superseded','conflict','error') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'shared result terminal registration cannot reactivate' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;
CREATE FUNCTION shared_result_protect_outbox() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' THEN
        RAISE EXCEPTION 'shared result outbox is immutable' USING ERRCODE='23514';
    END IF;
    IF (to_jsonb(NEW)-'suppressed_at') IS DISTINCT FROM (to_jsonb(OLD)-'suppressed_at')
        OR (OLD.suppressed_at IS NOT NULL AND NEW.suppressed_at IS DISTINCT FROM OLD.suppressed_at) THEN
        RAISE EXCEPTION 'shared result outbox binding and suppression are immutable' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER shared_result_exports_immutable BEFORE UPDATE OR DELETE ON shared_result_exports
    FOR EACH ROW EXECUTE FUNCTION shared_result_append_only();
CREATE TRIGGER shared_result_export_files_immutable BEFORE UPDATE OR DELETE ON shared_result_export_files
    FOR EACH ROW EXECUTE FUNCTION shared_result_append_only();
CREATE CONSTRAINT TRIGGER shared_result_files_complete AFTER INSERT ON shared_result_export_files
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION shared_result_check_file_set();
CREATE CONSTRAINT TRIGGER shared_result_export_complete AFTER INSERT ON shared_result_exports
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION shared_result_check_file_set();
CREATE TRIGGER shared_result_disclosures_immutable BEFORE UPDATE OR DELETE ON shared_result_disclosures
    FOR EACH ROW EXECUTE FUNCTION shared_result_protect_disclosure();
CREATE TRIGGER shared_result_registrations_immutable BEFORE UPDATE OR DELETE ON shared_result_registrations
    FOR EACH ROW EXECUTE FUNCTION shared_result_protect_registration();
CREATE TRIGGER shared_result_outbox_immutable BEFORE UPDATE OR DELETE ON shared_result_outbox
    FOR EACH ROW EXECUTE FUNCTION shared_result_protect_outbox();
CREATE TRIGGER shared_result_release_ledger_immutable BEFORE UPDATE OR DELETE ON shared_result_release_ledger
    FOR EACH ROW EXECUTE FUNCTION shared_result_append_only();
CREATE TRIGGER shared_result_idempotency_immutable BEFORE UPDATE OR DELETE ON shared_result_idempotency
    FOR EACH ROW EXECUTE FUNCTION shared_result_append_only();

-- +goose StatementBegin
CREATE FUNCTION shared_result_revoke_waits() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.state<>'revoked' AND NEW.state='revoked' THEN
        UPDATE shared_result_registrations SET state='revoked' WHERE disclosure_id=NEW.id
            AND state NOT IN ('revoked','cancelled','superseded','conflict','error');
        UPDATE task_waits SET resolved_at=now(),resolution='invalid'
            WHERE id IN (SELECT wait_id FROM shared_result_registrations WHERE disclosure_id=NEW.id)
            AND resolved_at IS NULL;
        UPDATE shared_result_outbox SET suppressed_at=coalesce(suppressed_at,now()) WHERE disclosure_id=NEW.id;
    END IF;
    RETURN NEW;
END $$;
CREATE FUNCTION shared_result_authority_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE latest bigint;
BEGIN
    IF TG_OP='DELETE' THEN
        RAISE EXCEPTION 'shared result authority history is immutable' USING ERRCODE='23514';
    ELSIF TG_OP='INSERT' THEN
        PERFORM pg_advisory_xact_lock(hashtextextended(NEW.project_id::text||':'||NEW.actor_id::text,41671));
        SELECT max(generation) INTO latest FROM project_result_disclosure_authorities
            WHERE project_id=NEW.project_id AND actor_id=NEW.actor_id;
        IF latest IS NOT NULL AND NEW.generation<=latest THEN
            RAISE EXCEPTION 'shared result authority generation must increase' USING ERRCODE='23514';
        END IF;
    ELSE
        IF (to_jsonb(NEW)-'revoked_at') IS DISTINCT FROM (to_jsonb(OLD)-'revoked_at')
            OR (OLD.revoked_at IS NOT NULL AND NEW.revoked_at IS DISTINCT FROM OLD.revoked_at) THEN
            RAISE EXCEPTION 'shared result authority binding is immutable' USING ERRCODE='23514';
        END IF;
        IF OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL THEN
            UPDATE shared_result_disclosures SET state='revoked',authorization_epoch=authorization_epoch+1,
                revision=revision+1,revoked_at=NEW.revoked_at
                WHERE source_project_id=OLD.project_id AND issuer_id=OLD.actor_id
                    AND authority_generation=OLD.generation AND state<>'revoked';
        END IF;
    END IF;
    RETURN NEW;
END $$;
CREATE FUNCTION shared_result_task_generation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF ROW(NEW.assignee_id,NEW.assignee_type,NEW.project_id,NEW.deleted_at)
        IS DISTINCT FROM ROW(OLD.assignee_id,OLD.assignee_type,OLD.project_id,OLD.deleted_at) THEN
        NEW.result_assignee_generation := OLD.result_assignee_generation+1;
    ELSIF NEW.result_assignee_generation<>OLD.result_assignee_generation THEN
        RAISE EXCEPTION 'shared result source generation is server assigned' USING ERRCODE='23514';
    END IF;
    IF NEW.checkout_generation IS DISTINCT FROM OLD.checkout_generation OR
        ROW(NEW.assignee_id,NEW.assignee_type,NEW.project_id,NEW.deleted_at)
        IS DISTINCT FROM ROW(OLD.assignee_id,OLD.assignee_type,OLD.project_id,OLD.deleted_at) THEN
        UPDATE shared_result_registrations SET state='superseded' WHERE receiver_task_id=NEW.id
            AND state NOT IN ('revoked','cancelled','superseded','conflict','error');
        UPDATE task_waits SET resolved_at=now(),resolution='superseded' WHERE resolved_at IS NULL
            AND id IN (SELECT wait_id FROM shared_result_registrations WHERE receiver_task_id=NEW.id AND state='superseded');
        UPDATE shared_result_outbox SET suppressed_at=coalesce(suppressed_at,now()) WHERE wait_id IN
            (SELECT wait_id FROM shared_result_registrations WHERE receiver_task_id=NEW.id AND state='superseded');
    END IF;
    RETURN NEW;
END $$;
-- A generic wait resolver may cancel or supersede an unsealed registration,
-- but cannot manufacture met or cancel a durable seal. This also fences the
-- shared registration when an ordinary v12 wait replaces it.
CREATE FUNCTION shared_result_wait_resolution() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE registration_state text; sealed boolean;
BEGIN
    IF OLD.kind<>'shared_result' THEN RETURN NEW; END IF;
    IF ROW(NEW.task_id,NEW.agent_id,NEW.session_id,NEW.kind) IS DISTINCT FROM
        ROW(OLD.task_id,OLD.agent_id,OLD.session_id,OLD.kind) THEN
        RAISE EXCEPTION 'shared result common wait binding is immutable' USING ERRCODE='23514';
    END IF;
    IF NEW.resolved_at IS NOT NULL AND OLD.resolved_at IS NULL THEN
        SELECT state,seal_manifest IS NOT NULL INTO registration_state,sealed
            FROM shared_result_registrations WHERE wait_id=OLD.id FOR UPDATE;
        IF NEW.resolution='met' AND (registration_state NOT IN ('approved','rejected') OR NOT sealed
            OR registration_state IS NULL) THEN
            RAISE EXCEPTION 'shared result met requires a durable seal' USING ERRCODE='23514';
        END IF;
        IF NEW.resolution='cancelled' AND sealed THEN
            RAISE EXCEPTION 'shared result seal cannot be cancelled' USING ERRCODE='23514';
        END IF;
        IF NEW.resolution<>'met' AND registration_state NOT IN ('revoked','cancelled','superseded','conflict','error') THEN
            UPDATE shared_result_registrations SET state=CASE WHEN NEW.resolution='superseded' THEN 'superseded'
                WHEN NEW.resolution='cancelled' THEN 'cancelled' ELSE 'error' END WHERE wait_id=OLD.id;
            UPDATE shared_result_outbox SET suppressed_at=coalesce(suppressed_at,now()) WHERE wait_id=OLD.id;
        END IF;
    END IF;
    IF OLD.resolved_at IS NOT NULL AND ROW(NEW.resolved_at,NEW.resolution) IS DISTINCT FROM ROW(OLD.resolved_at,OLD.resolution) THEN
        RAISE EXCEPTION 'shared result common resolution is immutable' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER shared_result_disclosure_revoked AFTER UPDATE ON shared_result_disclosures
    FOR EACH ROW EXECUTE FUNCTION shared_result_revoke_waits();
CREATE TRIGGER shared_result_authority_immutable BEFORE INSERT OR UPDATE OR DELETE ON project_result_disclosure_authorities
    FOR EACH ROW EXECUTE FUNCTION shared_result_authority_guard();
CREATE TRIGGER shared_result_wait_resolution BEFORE UPDATE ON task_waits
    FOR EACH ROW EXECUTE FUNCTION shared_result_wait_resolution();
CREATE TRIGGER shared_result_task_generation BEFORE UPDATE ON tasks
    FOR EACH ROW EXECUTE FUNCTION shared_result_task_generation();

-- +goose Down
-- Production rollback retains additive storage and uses compatible binaries
-- with capability/exposure disabled. Never silently discard consent or seals.
-- +goose StatementBegin
DO $$ BEGIN
    LOCK TABLE project_result_disclosure_authorities,shared_result_exports,shared_result_disclosures,
        shared_result_registrations,shared_result_outbox,shared_result_release_ledger,shared_result_idempotency,task_waits
        IN SHARE ROW EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM project_result_disclosure_authorities)
        OR EXISTS (SELECT 1 FROM shared_result_exports) OR EXISTS (SELECT 1 FROM shared_result_idempotency)
        OR EXISTS (SELECT 1 FROM task_waits WHERE kind='shared_result') THEN
        RAISE EXCEPTION 'retain shared result audit storage; rollback compatible binaries with flags disabled';
    END IF;
END $$;
-- +goose StatementEnd
DROP TRIGGER shared_result_task_generation ON tasks;
DROP TRIGGER shared_result_wait_resolution ON task_waits;
ALTER TABLE shared_result_registrations DROP CONSTRAINT shared_result_seal_outbox;
DROP TABLE shared_result_idempotency,shared_result_release_ledger,shared_result_outbox,
    shared_result_registrations,shared_result_disclosures,shared_result_export_files,shared_result_exports,
    project_result_disclosure_authorities;
DROP FUNCTION shared_result_wait_resolution(),shared_result_task_generation(),shared_result_authority_guard(),shared_result_revoke_waits(),
    shared_result_protect_registration(),shared_result_protect_outbox(),shared_result_protect_disclosure(),shared_result_check_file_set(),shared_result_append_only();
ALTER TABLE task_waits DROP CONSTRAINT task_waits_shared_result_coordinates;
ALTER TABLE task_waits DROP CONSTRAINT task_waits_shared_result_only;
ALTER TABLE task_waits DROP CONSTRAINT task_waits_kind_check;
ALTER TABLE task_waits ADD CONSTRAINT task_waits_kind_check CHECK (
    kind IN ('card','mr','pipeline','time','decision','human','merge','registered','manual','result'));
ALTER TABLE task_waits DROP CONSTRAINT task_waits_server_card;
ALTER TABLE task_waits ADD CONSTRAINT task_waits_server_card CHECK (NOT server_observed OR kind='card');
ALTER TABLE tasks DROP COLUMN result_assignee_generation;
