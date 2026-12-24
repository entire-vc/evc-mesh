package postgres

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

const (
	beforeSharedResultStorage = 20261204200
	sharedResultStorage       = 20261204300
)

func sharedResultStorageEnvelope(t *testing.T, f *typedOutcomeFixture) (envelope domain.SharedResultEnvelope, canonical []byte, digest, scope string, content []byte) {
	t.Helper()
	var coordinates struct {
		ProjectID   uuid.UUID `db:"project_id"`
		WorkspaceID uuid.UUID `db:"workspace_id"`
		Generation  int64     `db:"result_assignee_generation"`
	}
	require.NoError(t, f.db.Get(&coordinates, `SELECT t.project_id,p.workspace_id,t.result_assignee_generation
		FROM tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=$1`, f.other))
	content = []byte("synthetic canary: разрешено\n")
	e := domain.SharedResultEnvelope{Version: 1, ExportID: uuid.New(), SourceTaskID: f.other,
		SourceProjectID: coordinates.ProjectID, WorkspaceID: coordinates.WorkspaceID, PublisherID: f.agent2,
		SourceAssigneeGeneration: coordinates.Generation, ResultName: "synthetic storage", ResultRevision: 1,
		HeadSHA: strings.Repeat("a", 40), PreviewRef: "https://example.test/synthetic", Outcome: "approved",
		Scope:      domain.SharedResultScope{Version: 1, Purpose: "owner_result", AllowedFiles: []string{"canary.txt"}},
		Provenance: domain.SharedResultProvenance{Version: 1, Records: []domain.SharedResultProvenanceRecord{}},
		Manifest: []domain.SharedResultArtifact{{ExportArtifactID: uuid.New(), SafeName: "canary.txt", MediaType: "text/plain",
			Size: int64(len(content)), ContentSHA256: domain.SharedResultSHA256(content)}}}
	canonical, digest, scope, err := e.Freeze()
	require.NoError(t, err)
	return e, canonical, digest, scope, content
}

func insertSharedStorageExport(ctx context.Context, tx *sqlx.Tx, e domain.SharedResultEnvelope, canonical []byte, digest, scope string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO shared_result_exports(id,source_task_id,source_project_id,workspace_id,publisher_id,
		source_assignee_generation,result_name,result_revision,canonical_envelope,envelope_sha256,scope_sha256)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, e.ExportID, e.SourceTaskID, e.SourceProjectID, e.WorkspaceID,
		e.PublisherID, e.SourceAssigneeGeneration, e.ResultName, e.ResultRevision, canonical, digest, scope)
	return err
}

func TestSharedResultStorageImmutableBytesAndAuthorityWithdrawalDB(t *testing.T) {
	// This real disposable database owns all rows and migrations; production
	// authorities/storage and other tests' retained receipts are never changed.
	db := namedResultTestDB(t)
	f := newTypedOutcomeFixtureWithDB(t, db)
	ctx := t.Context()
	e, canonical, digest, scope, content := sharedResultStorageEnvelope(t, f)
	tx, err := db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, insertSharedStorageExport(ctx, tx, e, canonical, digest, scope))
	_, err = tx.ExecContext(ctx, `INSERT INTO shared_result_export_files(export_id,artifact_id,ordinal,content,content_sha256,size_bytes)
		VALUES($1,$2,0,$3,$4,$5)`, e.ExportID, e.Manifest[0].ExportArtifactID, content, domain.SharedResultSHA256(content), len(content))
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	var stored []byte
	require.NoError(t, db.Get(&stored, `SELECT canonical_envelope FROM shared_result_exports WHERE id=$1`, e.ExportID))
	require.Equal(t, canonical, stored)
	require.NoError(t, db.Get(&stored, `SELECT content FROM shared_result_export_files WHERE export_id=$1`, e.ExportID))
	require.Equal(t, content, stored)
	for _, query := range []string{
		`UPDATE shared_result_exports SET canonical_envelope='{}'::bytea WHERE id=$1`,
		`DELETE FROM shared_result_exports WHERE id=$1`,
		`UPDATE shared_result_export_files SET content='other'::bytea WHERE export_id=$1`,
		`DELETE FROM shared_result_export_files WHERE export_id=$1`,
	} {
		_, err = db.ExecContext(ctx, query, e.ExportID)
		require.ErrorContains(t, err, "immutable")
	}
	require.NoError(t, db.Get(&stored, `SELECT canonical_envelope FROM shared_result_exports WHERE id=$1`, e.ExportID))
	require.Equal(t, canonical, stored)

	// Positive control above committed both objects. Omitting the declared file
	// must roll back even when no file-row trigger was invoked at all.
	missing := e
	missing.ExportID, missing.ResultRevision = uuid.New(), 2
	missingBytes, missingDigest, missingScope, err := missing.Freeze()
	require.NoError(t, err)
	tx, err = db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, insertSharedStorageExport(ctx, tx, missing, missingBytes, missingDigest, missingScope))
	require.ErrorContains(t, tx.Commit(), "file set mismatch")
	var count int
	require.NoError(t, db.Get(&count, `SELECT count(*) FROM shared_result_exports WHERE id=$1`, missing.ExportID))
	require.Zero(t, count)

	decision, grant, consent := uuid.New(), uuid.New(), uuid.New()
	_, err = db.ExecContext(ctx, `INSERT INTO project_result_disclosure_authorities(project_id,actor_id,generation,owner_decision_id)
		VALUES($1,$2,1,$3)`, e.SourceProjectID, f.agent2, decision)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO shared_result_disclosures(id,export_id,source_project_id,workspace_id,envelope_sha256,scope_sha256,
		receiver_id,receiver_task_id,expected_receiver_generation,issuer_id,authority_generation,owner_decision_id,owner_consent_receipt_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,1,$9,1,$10,$11)`, grant, e.ExportID, e.SourceProjectID, e.WorkspaceID, digest, scope,
		f.agent, f.task, f.agent2, decision, consent)
	require.NoError(t, err)
	var state string
	require.NoError(t, db.Get(&state, `SELECT state FROM shared_result_disclosures WHERE id=$1`, grant))
	require.Equal(t, "authorized", state)
	for _, field := range []string{"owner_decision_id", "receiver_id", "receiver_task_id", "owner_consent_receipt_id", "export_id"} {
		_, err = db.ExecContext(ctx, `UPDATE shared_result_disclosures SET `+field+`=$2 WHERE id=$1`, grant, uuid.New())
		require.ErrorContains(t, err, "consent binding is immutable", field)
	}
	_, err = db.ExecContext(ctx, `UPDATE shared_result_disclosures SET state='active',revision=revision+1 WHERE id=$1`, grant)
	require.NoError(t, err)
	require.NoError(t, db.Get(&state, `SELECT state FROM shared_result_disclosures WHERE id=$1`, grant))
	require.Equal(t, "active", state)

	wait, event, intent := uuid.New(), uuid.New(), uuid.New()
	_, err = db.ExecContext(ctx, `INSERT INTO task_waits(id,task_id,agent_id,session_id,kind,server_observed)
		VALUES($1,$2,$3,'synthetic-session','shared_result',true)`, wait, f.task, f.agent)
	require.NoError(t, err)
	binding := domain.SharedResultBinding{Version: 1, SourceTaskID: e.SourceTaskID, ExportID: e.ExportID, ResultName: e.ResultName,
		ResultRevision: e.ResultRevision, HeadSHA: e.HeadSHA, PreviewRef: e.PreviewRef, ScopeSHA256: scope,
		PublisherID: e.PublisherID, ReceiverID: f.agent, EnvelopeSHA256: digest}
	bindingBytes, bindingDigest, err := domain.SharedResultJSONDigest(binding)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO shared_result_registrations(wait_id,disclosure_id,export_id,receiver_task_id,receiver_id,
		receiver_session_id,checkout_generation,canonical_binding,binding_sha256) VALUES($1,$2,$3,$4,$5,'foreign-session',1,$6,$7)`,
		wait, grant, e.ExportID, f.task, f.agent, bindingBytes, bindingDigest)
	require.ErrorContains(t, err, "foreign key")
	_, err = db.ExecContext(ctx, `INSERT INTO shared_result_registrations(wait_id,disclosure_id,export_id,receiver_task_id,receiver_id,
		receiver_session_id,checkout_generation,canonical_binding,binding_sha256) VALUES($1,$2,$3,$4,$5,'synthetic-session',1,$6,$7)`,
		wait, grant, e.ExportID, f.task, f.agent, bindingBytes, bindingDigest)
	require.NoError(t, err)
	manifest := domain.SharedResultManifest{Version: 1, WaitID: wait, ReceiverTaskID: f.task, ReceiverID: f.agent, DisclosureID: grant,
		ExportID: e.ExportID, IntentID: intent, ReceiverSessionID: "synthetic-session", CheckoutGeneration: 1, AuthorizationEpoch: 1,
		AuthorityGeneration: 1, OwnerConsentReceiptID: consent, Revision: 2, OutboxEventID: event, Binding: binding, Outcome: "approved",
		Artifacts: []domain.SharedResultArtifactDigest{{ArtifactID: e.Manifest[0].ExportArtifactID, SHA256: e.Manifest[0].ContentSHA256, SizeBytes: int64(len(content))}}}
	require.NoError(t, manifest.Validate())
	seal, sealDigest, err := domain.SharedResultJSONDigest(manifest)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO shared_result_outbox(event_id,wait_id,disclosure_id) VALUES($1,$2,$3)`, event, wait, grant)
	require.ErrorContains(t, err, "foreign key", "outbox cannot commit without its matching seal")
	require.NoError(t, db.Get(&count, `SELECT count(*) FROM shared_result_outbox WHERE event_id=$1`, event))
	require.Zero(t, count)
	// Crash between seal and outbox cannot persist a partial delivery. The
	// deferred FK rejects the commit and leaves the registration pending.
	tx, err = db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `UPDATE shared_result_registrations SET state='approved',intent_id=$2,seal_manifest=$3,
		seal_sha256=$4,outbox_event_id=$5 WHERE wait_id=$1`, wait, intent, seal, sealDigest, event)
	require.NoError(t, err)
	require.ErrorContains(t, tx.Commit(), "shared_result_seal_outbox")
	require.NoError(t, db.Get(&state, `SELECT state FROM shared_result_registrations WHERE wait_id=$1`, wait))
	require.Equal(t, "pending", state)
	tx, err = db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `UPDATE shared_result_registrations SET state='approved',intent_id=$2,seal_manifest=$3,
		seal_sha256=$4,outbox_event_id=$5 WHERE wait_id=$1`, wait, intent, seal, sealDigest, event)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO shared_result_outbox(event_id,wait_id,disclosure_id) VALUES($1,$2,$3)`, event, wait, grant)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	// The stable delivery record survives reconnects and revocation. A caller
	// retries the existing key; it cannot create a second release for this E/B.
	delivery := uuid.New()
	_, err = db.ExecContext(ctx, `INSERT INTO shared_result_release_ledger(receiver_task_id,receiver_id,export_id,wait_id,
		disclosure_id,outbox_event_id,delivery_event_id,authorization_epoch) VALUES($1,$2,$3,$4,$5,$6,$7,1)`,
		f.task, f.agent2, e.ExportID, wait, grant, event, uuid.New())
	require.ErrorContains(t, err, "foreign key")
	_, err = db.ExecContext(ctx, `INSERT INTO shared_result_release_ledger(receiver_task_id,receiver_id,export_id,wait_id,
		disclosure_id,outbox_event_id,delivery_event_id,authorization_epoch) VALUES($1,$2,$3,$4,$5,$6,$7,1)`,
		f.task, f.agent, e.ExportID, wait, grant, event, delivery)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO shared_result_release_ledger(receiver_task_id,receiver_id,export_id,wait_id,
		disclosure_id,outbox_event_id,delivery_event_id,authorization_epoch) VALUES($1,$2,$3,$4,$5,$6,$7,1)`,
		f.task, f.agent, e.ExportID, wait, grant, event, uuid.New())
	require.ErrorContains(t, err, "duplicate key")
	var persistedEvent uuid.UUID
	require.NoError(t, db.Get(&persistedEvent, `SELECT delivery_event_id FROM shared_result_release_ledger
		WHERE receiver_task_id=$1 AND receiver_id=$2 AND export_id=$3`, f.task, f.agent, e.ExportID))
	require.Equal(t, delivery, persistedEvent)
	_, err = db.ExecContext(ctx, `UPDATE shared_result_release_ledger SET delivery_event_id=$2 WHERE wait_id=$1`, wait, uuid.New())
	require.ErrorContains(t, err, "immutable")
	_, err = db.ExecContext(ctx, `UPDATE shared_result_outbox SET event_id=$2 WHERE event_id=$1`, event, uuid.New())
	require.ErrorContains(t, err, "outbox binding")
	_, err = db.ExecContext(ctx, `DELETE FROM shared_result_outbox WHERE event_id=$1`, event)
	require.ErrorContains(t, err, "outbox is immutable")
	_, err = db.ExecContext(ctx, `UPDATE project_result_disclosure_authorities SET revoked_at=now()
		WHERE project_id=$1 AND actor_id=$2 AND generation=1`, e.SourceProjectID, f.agent2)
	require.NoError(t, err)
	require.NoError(t, db.Get(&state, `SELECT state FROM shared_result_disclosures WHERE id=$1`, grant))
	require.Equal(t, "revoked", state)
	require.NoError(t, db.Get(&state, `SELECT state FROM shared_result_registrations WHERE wait_id=$1`, wait))
	require.Equal(t, "revoked", state)
	require.NoError(t, db.Get(&stored, `SELECT seal_manifest FROM shared_result_registrations WHERE wait_id=$1`, wait))
	require.Equal(t, seal, stored, "revocation retains exact audit seal")
	var sealed domain.SharedResultManifest
	require.NoError(t, json.Unmarshal(stored, &sealed))
	require.Equal(t, manifest, sealed)
	var suppressed bool
	require.NoError(t, db.Get(&suppressed, `SELECT suppressed_at IS NOT NULL FROM shared_result_outbox WHERE event_id=$1`, event))
	require.True(t, suppressed)
	_, err = db.ExecContext(ctx, `UPDATE shared_result_outbox SET suppressed_at=NULL WHERE event_id=$1`, event)
	require.ErrorContains(t, err, "suppression are immutable")
	require.NoError(t, db.Get(&persistedEvent, `SELECT delivery_event_id FROM shared_result_release_ledger WHERE wait_id=$1`, wait))
	require.Equal(t, delivery, persistedEvent, "authority withdrawal preserves release audit")
	_, err = db.ExecContext(ctx, `UPDATE shared_result_registrations SET intent_id=$2 WHERE wait_id=$1`, wait, uuid.New())
	require.ErrorContains(t, err, "seal are immutable")
	_, err = db.ExecContext(ctx, `UPDATE project_result_disclosure_authorities SET revoked_at=NULL WHERE project_id=$1 AND actor_id=$2`, e.SourceProjectID, f.agent2)
	require.ErrorContains(t, err, "authority binding is immutable")
	_, err = db.ExecContext(ctx, `INSERT INTO project_result_disclosure_authorities(project_id,actor_id,generation,owner_decision_id)
		VALUES($1,$2,1,$3)`, e.SourceProjectID, f.agent2, uuid.New())
	require.ErrorContains(t, err, "generation must increase")
	_, err = db.ExecContext(ctx, `INSERT INTO project_result_disclosure_authorities(project_id,actor_id,generation,owner_decision_id)
		VALUES($1,$2,2,$3)`, e.SourceProjectID, f.agent2, uuid.New())
	require.NoError(t, err)
	require.NoError(t, db.Get(&state, `SELECT state FROM shared_result_disclosures WHERE id=$1`, grant))
	require.Equal(t, "revoked", state, "replacement authority never reactivates old consent")
	provider, err := goose.NewProvider(goose.DialectPostgres, db.DB, os.DirFS("../../../migrations"))
	require.NoError(t, err)
	_, err = provider.DownTo(ctx, beforeSharedResultStorage)
	require.ErrorContains(t, err, "retain shared result audit storage")
	require.NoError(t, db.Get(&persistedEvent, `SELECT delivery_event_id FROM shared_result_release_ledger WHERE wait_id=$1`, wait))
	require.Equal(t, delivery, persistedEvent, "refused rollback preserves immutable receipts")
}

func TestSharedResultStorageEmptyMigrationRoundTripDB(t *testing.T) {
	db := namedResultTestDB(t)
	provider, err := goose.NewProvider(goose.DialectPostgres, db.DB, os.DirFS("../../../migrations"))
	require.NoError(t, err)
	_, err = provider.DownTo(t.Context(), beforeSharedResultStorage)
	require.NoError(t, err)
	var present bool
	require.NoError(t, db.Get(&present, `SELECT to_regclass('shared_result_exports') IS NOT NULL`))
	require.False(t, present)
	_, err = provider.UpTo(t.Context(), sharedResultStorage)
	require.NoError(t, err)
	require.NoError(t, db.Get(&present, `SELECT to_regclass('shared_result_exports') IS NOT NULL`))
	require.True(t, present)
	var count int
	require.NoError(t, db.Get(&count, `SELECT count(*) FROM project_result_disclosure_authorities`))
	require.Zero(t, count, "migration must not provision real or synthetic authorities")
}
