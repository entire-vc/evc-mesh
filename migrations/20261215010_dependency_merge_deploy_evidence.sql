-- +goose Up

-- Mirror VerifyDependencyEvidence for deployed receipts. Either the current
-- HEAD or a recorded merge SHA can identify the deploy, depending on which
-- commit was installed.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION revoke_dependency_evidence_on_drift() RETURNS trigger AS $$
BEGIN
    UPDATE task_dependencies d
       SET evidence_status = 'revoked',
           evidence_reason = 'bound pr link moved to another HEAD/deploy or its SHIP/acceptance changed'
     WHERE d.evidence_link_id = NEW.id
       AND d.evidence_status = 'trusted'
       AND d.evidence_head_sha IS NOT NULL
       AND CASE WHEN d.condition = 'deployed' THEN
            NOT COALESCE(
                NEW.status IS DISTINCT FROM 'closed'
                AND (btrim(NEW.metadata->>'head_sha') = d.evidence_head_sha
                     OR (NEW.status = 'merged' AND btrim(NEW.metadata->>'merged_sha') = d.evidence_head_sha))
                AND NEW.metadata->'deployed'->>'sha' = d.evidence_head_sha
                AND NEW.metadata->'deployed'->>'environment' = d.evidence_environment,
                false)
           ELSE
            COALESCE(NEW.metadata->>'head_sha', '') <> d.evidence_head_sha
            OR (d.condition = 'shipped'
                AND COALESCE(NEW.metadata->>'ship_sha', '') <> d.evidence_head_sha)
            OR (d.condition = 'accepted'
                AND (COALESCE(NEW.metadata->'acceptance'->>'sha', '') <> d.evidence_head_sha
                     OR COALESCE(NEW.metadata->'acceptance'->>'result', '') <> 'passed'))
           END;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

DROP TRIGGER trg_vcs_links_revoke_dependency_evidence ON vcs_links;
CREATE TRIGGER trg_vcs_links_revoke_dependency_evidence
    AFTER UPDATE OF metadata, status ON vcs_links
    FOR EACH ROW EXECUTE FUNCTION revoke_dependency_evidence_on_drift();

-- +goose Down

DROP TRIGGER trg_vcs_links_revoke_dependency_evidence ON vcs_links;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION revoke_dependency_evidence_on_drift() RETURNS trigger AS $$
BEGIN
    UPDATE task_dependencies d
       SET evidence_status = 'revoked',
           evidence_reason = 'bound pr link moved to another HEAD/deploy or its SHIP/acceptance changed'
     WHERE d.evidence_link_id = NEW.id
       AND d.evidence_status = 'trusted'
       AND d.evidence_head_sha IS NOT NULL
       AND (
            COALESCE(NEW.metadata->>'head_sha', '') <> d.evidence_head_sha
         OR (d.condition = 'shipped'
             AND COALESCE(NEW.metadata->>'ship_sha', '') <> d.evidence_head_sha)
         OR (d.condition = 'deployed'
             AND (COALESCE(NEW.metadata->'deployed'->>'sha', '') <> d.evidence_head_sha
               OR COALESCE(NEW.metadata->'deployed'->>'environment', '') <> COALESCE(d.evidence_environment, '')))
         OR (d.condition = 'accepted'
             AND (COALESCE(NEW.metadata->'acceptance'->>'sha', '') <> d.evidence_head_sha
               OR COALESCE(NEW.metadata->'acceptance'->>'result', '') <> 'passed'))
           );
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER trg_vcs_links_revoke_dependency_evidence
    AFTER UPDATE OF metadata ON vcs_links
    FOR EACH ROW EXECUTE FUNCTION revoke_dependency_evidence_on_drift();
