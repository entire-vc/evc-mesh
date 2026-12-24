package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// SharedResultRepo owns the private export store. Both independent switches
// must be enabled to create consent or disclose content. Inspection and revoke
// remain available during a drain. Ordinary result/source ACLs are unchanged.
type SharedResultRepo struct {
	db         *sqlx.DB
	capability bool
	exposure   bool
}

func NewSharedResultRepo(db *sqlx.DB, capability, exposure bool) *SharedResultRepo {
	return &SharedResultRepo{db: db, capability: capability, exposure: exposure}
}

func (r *SharedResultRepo) Enabled() bool { return r.capability && r.exposure }

func sharedResultDenied() error { return apierror.NotFound("Shared result") }

type sharedResultExportRow struct {
	ID               uuid.UUID `db:"id"`
	SourceTaskID     uuid.UUID `db:"source_task_id"`
	SourceProjectID  uuid.UUID `db:"source_project_id"`
	WorkspaceID      uuid.UUID `db:"workspace_id"`
	PublisherID      uuid.UUID `db:"publisher_id"`
	SourceGeneration int64     `db:"source_assignee_generation"`
	ResultName       string    `db:"result_name"`
	ResultRevision   int64     `db:"result_revision"`
	Canonical        []byte    `db:"canonical_envelope"`
	EnvelopeSHA256   string    `db:"envelope_sha256"`
	ScopeSHA256      string    `db:"scope_sha256"`
}

func readSharedResultExport(ctx context.Context, tx *sqlx.Tx, id, ws uuid.UUID) (*sharedResultExportRow, error) {
	var row sharedResultExportRow
	err := tx.GetContext(ctx, &row, `SELECT id,source_task_id,source_project_id,workspace_id,publisher_id,
		source_assignee_generation,result_name,result_revision,canonical_envelope,envelope_sha256,scope_sha256
		FROM shared_result_exports WHERE id=$1 AND workspace_id=$2`, id, ws)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sharedResultDenied()
	}
	return &row, err
}

// Decode only after authorization. Corrupt storage never produces a partial
// response, and its details never become an existence oracle for other actors.
func (row *sharedResultExportRow) envelope() (*domain.SharedResultEnvelope, error) {
	var e domain.SharedResultEnvelope
	if err := domain.DecodeSharedResultJSON(row.Canonical, &e); err != nil {
		return nil, apierror.InternalError("Shared result storage verification failed")
	}
	b, digest, scope, err := e.Freeze()
	if err != nil || !bytes.Equal(b, row.Canonical) || digest != row.EnvelopeSHA256 || scope != row.ScopeSHA256 ||
		e.ExportID != row.ID || e.SourceTaskID != row.SourceTaskID || e.SourceProjectID != row.SourceProjectID ||
		e.WorkspaceID != row.WorkspaceID || e.PublisherID != row.PublisherID || e.SourceAssigneeGeneration != row.SourceGeneration ||
		e.ResultName != row.ResultName || e.ResultRevision != row.ResultRevision {
		return nil, apierror.InternalError("Shared result storage verification failed")
	}
	return &e, nil
}

// Same native-identity rules as observerNativeMember, without source project
// membership. A provisioned disclosure owner does not receive source RBAC.
func sharedResultNativeIdentity(ctx context.Context, tx *sqlx.Tx, actor, ws uuid.UUID) (bool, error) {
	var ids []uuid.UUID
	if checkErr := tx.SelectContext(ctx, &ids, `SELECT id FROM agents WHERE id=$1 FOR SHARE`, actor); checkErr != nil {
		return false, checkErr
	}
	var ok bool
	err := tx.GetContext(ctx, &ok, `SELECT EXISTS (SELECT 1 FROM agents a WHERE a.id=$1 AND a.deleted_at IS NULL
		AND (a.expires_at IS NULL OR a.expires_at>now()) AND a.reader_project_id IS NULL
		AND NOT EXISTS (SELECT 1 FROM oauth_grants o WHERE o.agent_id=a.id)
		AND (EXISTS (SELECT 1 FROM agent_workspace_grants g WHERE g.agent_id=a.id AND g.workspace_id=$2 AND g.revoked_at IS NULL AND g.role<>'viewer')
		 OR (a.workspace_id=$2 AND NOT EXISTS (SELECT 1 FROM agent_workspace_grants g WHERE g.agent_id=a.id AND g.workspace_id=$2))))`, actor, ws)
	return ok, err
}

type sharedResultAuthorityRow struct {
	Generation int64     `db:"generation"`
	DecisionID uuid.UUID `db:"owner_decision_id"`
}

func currentSharedResultAuthority(ctx context.Context, tx *sqlx.Tx, project, actor uuid.UUID) (*sharedResultAuthorityRow, error) {
	var a sharedResultAuthorityRow
	err := tx.GetContext(ctx, &a, `SELECT generation,owner_decision_id FROM project_result_disclosure_authorities
		WHERE project_id=$1 AND actor_id=$2 AND revoked_at IS NULL FOR SHARE`, project, actor)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}

func sharedResultTask(rows []observerTask, id, ws uuid.UUID) (*observerTask, error) {
	for i := range rows {
		if rows[i].ID == id && rows[i].WorkspaceID == ws && rows[i].Live {
			return &rows[i], nil
		}
	}
	return nil, sharedResultDenied()
}

func sharedResultAssignee(row *observerTask, actor uuid.UUID) bool {
	return row.AssigneeType == "agent" && row.AssigneeID != nil && *row.AssigneeID == actor
}

func sharedResultPreviewAuthority(ctx context.Context, tx *sqlx.Tx, actor, ws uuid.UUID, e *sharedResultExportRow, rows []observerTask) error {
	task, err := sharedResultTask(rows, e.SourceTaskID, ws)
	if err != nil || task.ProjectID != e.SourceProjectID {
		return sharedResultDenied()
	}
	if actor == e.PublisherID {
		ok, memberErr := observerNativeMember(ctx, tx, actor, ws, task.ProjectID)
		if memberErr != nil {
			return memberErr
		}
		if ok {
			return nil
		}
	}
	ok, err := sharedResultNativeIdentity(ctx, tx, actor, ws)
	if err != nil {
		return err
	}
	if !ok {
		return sharedResultDenied()
	}
	a, err := currentSharedResultAuthority(ctx, tx, task.ProjectID, actor)
	if err != nil {
		return err
	}
	if a == nil {
		return sharedResultDenied()
	}
	return nil
}

type sharedResultIdempotency struct {
	Actor     uuid.UUID
	Workspace uuid.UUID
	Key       uuid.UUID
	Operation string
	Digest    string
	Response  []byte
}

// The advisory key precedes every row lock. Response lookup is deliberately
// separate: every retry must first pass the current authorization checks.
func beginSharedResultMutation(ctx context.Context, db *sqlx.DB, actor, ws, key uuid.UUID, op string, req any) (*sqlx.Tx, *sharedResultIdempotency, error) {
	if actor == uuid.Nil || ws == uuid.Nil {
		return nil, nil, sharedResultDenied()
	}
	if key == uuid.Nil {
		return nil, nil, apierror.BadRequest("Idempotency-Key UUID is required")
	}
	_, digest, err := domain.SharedResultJSONDigest(req)
	if err != nil {
		return nil, nil, apierror.BadRequest("Invalid shared result request")
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,417031))`, actor.String()+":"+ws.String()+":"+key.String()); err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	return tx, &sharedResultIdempotency{Actor: actor, Workspace: ws, Key: key, Operation: op, Digest: digest}, nil
}

func (i *sharedResultIdempotency) replay(ctx context.Context, tx *sqlx.Tx) (bool, error) {
	var row struct {
		Operation string `db:"operation"`
		Digest    string `db:"request_sha256"`
		Response  []byte `db:"response"`
	}
	err := tx.GetContext(ctx, &row, `SELECT operation,request_sha256,response FROM shared_result_idempotency
		WHERE actor_id=$1 AND workspace_id=$2 AND idempotency_key=$3`, i.Actor, i.Workspace, i.Key)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if row.Operation != i.Operation || row.Digest != i.Digest {
		return false, apierror.Conflict("Idempotency-Key was already used for a different request")
	}
	i.Response = row.Response
	return true, nil
}

func (i *sharedResultIdempotency) save(ctx context.Context, tx *sqlx.Tx, response any) error {
	b, _, err := domain.SharedResultJSONDigest(response)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO shared_result_idempotency(actor_id,workspace_id,idempotency_key,operation,request_sha256,response)
		VALUES($1,$2,$3,$4,$5,$6)`, i.Actor, i.Workspace, i.Key, i.Operation, i.Digest, b)
	return err
}

func (r *SharedResultRepo) Stage(ctx context.Context, actor, ws, source, key uuid.UUID, req domain.SharedResultStageRequest) (*domain.SharedResultStaged, error) {
	if !r.Enabled() {
		return nil, sharedResultDenied()
	}
	if err := req.Validate(); err != nil {
		return nil, apierror.BadRequest("Invalid shared result export")
	}
	tx, idem, err := beginSharedResultMutation(ctx, r.db, actor, ws, key, "stage:"+source.String(), req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if checkErr := lockObserverMemberships(ctx, tx, ws, actor); checkErr != nil {
		return nil, checkErr
	}
	rows, err := lockObserverTasks(ctx, tx, source, source)
	if err != nil {
		return nil, err
	}
	task, err := sharedResultTask(rows, source, ws)
	if err != nil || !sharedResultAssignee(task, actor) {
		return nil, sharedResultDenied()
	}
	ok, err := observerNativeMember(ctx, tx, actor, ws, task.ProjectID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, sharedResultDenied()
	}
	if replay, replayErr := idem.replay(ctx, tx); replayErr != nil {
		return nil, replayErr
	} else if replay {
		var result domain.SharedResultStaged
		if checkErr := domain.DecodeSharedResultJSON(idem.Response, &result); checkErr != nil {
			return nil, checkErr
		}
		return &result, tx.Commit()
	}
	var generation int64
	if checkErr := tx.GetContext(ctx, &generation, `SELECT result_assignee_generation FROM tasks WHERE id=$1`, source); checkErr != nil {
		return nil, checkErr
	}
	e, files, err := req.Materialize(uuid.New(), source, task.ProjectID, ws, actor, generation)
	if err != nil {
		return nil, apierror.BadRequest("Invalid shared result export")
	}
	b, digest, scope, err := e.Freeze()
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO shared_result_exports(id,source_task_id,source_project_id,workspace_id,publisher_id,
		source_assignee_generation,result_name,result_revision,canonical_envelope,envelope_sha256,scope_sha256)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, e.ExportID, source, task.ProjectID, ws, actor, generation, e.ResultName, e.ResultRevision, b, digest, scope)
	if err != nil {
		var pge *pq.Error
		if errors.As(err, &pge) && pge.Code == "23505" {
			return nil, apierror.Conflict("Shared result revision already exists")
		}
		return nil, err
	}
	verified, err := e.VerifyContent(files)
	if err != nil {
		return nil, err
	}
	for index, file := range verified {
		_, err := tx.ExecContext(ctx, `INSERT INTO shared_result_export_files(export_id,artifact_id,ordinal,content,content_sha256,size_bytes)
			VALUES($1,$2,$3,$4,$5,$6)`, e.ExportID, file.ExportArtifactID, index, file.Content, domain.SharedResultSHA256(file.Content), len(file.Content))
		if err != nil {
			return nil, err
		}
	}
	result := &domain.SharedResultStaged{Version: domain.SharedResultVersion, ExportID: e.ExportID, EnvelopeSHA256: digest, ScopeSHA256: scope}
	if checkErr := idem.save(ctx, tx, result); checkErr != nil {
		return nil, checkErr
	}
	return result, tx.Commit()
}

func sharedResultFiles(ctx context.Context, tx *sqlx.Tx, e *domain.SharedResultEnvelope) ([]domain.SharedResultContent, error) {
	var stored []struct {
		ID      uuid.UUID `db:"artifact_id"`
		Content []byte    `db:"content"`
	}
	if checkErr := tx.SelectContext(ctx, &stored, `SELECT artifact_id,content FROM shared_result_export_files WHERE export_id=$1 ORDER BY artifact_id`, e.ExportID); checkErr != nil {
		return nil, checkErr
	}
	files := make([]domain.SharedResultContent, 0, len(stored))
	for _, row := range stored {
		files = append(files, domain.SharedResultContent{ExportArtifactID: row.ID, Content: row.Content})
	}
	verified, err := e.VerifyContent(files)
	if err != nil {
		return nil, apierror.InternalError("Shared result storage verification failed")
	}
	return verified, nil
}

func sharedResultFile(ctx context.Context, tx *sqlx.Tx, e *domain.SharedResultEnvelope, artifact uuid.UUID) (*domain.SharedResultContentPreview, error) {
	// Verify every file before selecting a response; a foreign artifact gets the
	// same denial as a missing export or grant, with no sibling metadata.
	allowed := false
	for _, file := range e.Manifest {
		allowed = allowed || file.ExportArtifactID == artifact
	}
	if !allowed {
		return nil, sharedResultDenied()
	}
	files, err := sharedResultFiles(ctx, tx, e)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if file.ExportArtifactID == artifact {
			return &domain.SharedResultContentPreview{Version: domain.SharedResultVersion, ArtifactID: artifact,
				ContentBase64: file.Content, SHA256: domain.SharedResultSHA256(file.Content), SizeBytes: int64(len(file.Content))}, nil
		}
	}
	return nil, sharedResultDenied()
}

// Preview and PreviewContent run the same owner/publisher check. Content is
// disabled with exposure, while authorized metadata inspection survives drain.
func (r *SharedResultRepo) previewTx(ctx context.Context, actor, ws, export uuid.UUID) (*sqlx.Tx, *sharedResultExportRow, *domain.SharedResultEnvelope, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = tx.Rollback()
		}
	}()
	row, err := readSharedResultExport(ctx, tx, export, ws)
	if err != nil {
		return nil, nil, nil, err
	}
	if checkErr := lockObserverMemberships(ctx, tx, ws, actor); checkErr != nil {
		return nil, nil, nil, checkErr
	}
	rows, err := lockObserverTasks(ctx, tx, row.SourceTaskID, row.SourceTaskID)
	if err != nil {
		return nil, nil, nil, err
	}
	if checkErr := sharedResultPreviewAuthority(ctx, tx, actor, ws, row, rows); checkErr != nil {
		return nil, nil, nil, checkErr
	}
	e, err := row.envelope()
	if err != nil {
		return nil, nil, nil, err
	}
	ok = true
	return tx, row, e, nil
}

func (r *SharedResultRepo) Preview(ctx context.Context, actor, ws, export uuid.UUID) (*domain.SharedResultPreview, error) {
	tx, row, e, err := r.previewTx(ctx, actor, ws, export)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	result := &domain.SharedResultPreview{Version: domain.SharedResultVersion, Envelope: *e, EnvelopeSHA256: row.EnvelopeSHA256, ScopeSHA256: row.ScopeSHA256}
	return result, tx.Commit()
}

func (r *SharedResultRepo) PreviewContent(ctx context.Context, actor, ws, export, artifact uuid.UUID) (*domain.SharedResultContentPreview, error) {
	if !r.Enabled() {
		return nil, sharedResultDenied()
	}
	tx, _, e, err := r.previewTx(ctx, actor, ws, export)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := sharedResultFile(ctx, tx, e, artifact)
	if err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

type sharedResultGrantRow struct {
	ID                  uuid.UUID  `db:"id"`
	ExportID            uuid.UUID  `db:"export_id"`
	SourceProjectID     uuid.UUID  `db:"source_project_id"`
	WorkspaceID         uuid.UUID  `db:"workspace_id"`
	EnvelopeSHA256      string     `db:"envelope_sha256"`
	ScopeSHA256         string     `db:"scope_sha256"`
	ReceiverID          uuid.UUID  `db:"receiver_id"`
	ReceiverTaskID      uuid.UUID  `db:"receiver_task_id"`
	ReceiverGeneration  int64      `db:"expected_receiver_generation"`
	IssuerID            uuid.UUID  `db:"issuer_id"`
	AuthorityGeneration int64      `db:"authority_generation"`
	DecisionID          uuid.UUID  `db:"owner_decision_id"`
	ConsentID           uuid.UUID  `db:"owner_consent_receipt_id"`
	State               string     `db:"state"`
	Epoch               int64      `db:"authorization_epoch"`
	Revision            int64      `db:"revision"`
	Supersedes          *uuid.UUID `db:"supersedes_grant_id"`
}

const sharedResultGrantCols = `id,export_id,source_project_id,workspace_id,envelope_sha256,scope_sha256,
	receiver_id,receiver_task_id,expected_receiver_generation,issuer_id,authority_generation,owner_decision_id,
	owner_consent_receipt_id,state,authorization_epoch,revision,supersedes_grant_id`

func readSharedResultGrant(ctx context.Context, tx *sqlx.Tx, id, ws uuid.UUID, lock bool) (*sharedResultGrantRow, error) {
	query := `SELECT ` + sharedResultGrantCols + ` FROM shared_result_disclosures WHERE id=$1 AND workspace_id=$2`
	if lock {
		query += ` FOR UPDATE`
	}
	var g sharedResultGrantRow
	err := tx.GetContext(ctx, &g, query, id, ws)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sharedResultDenied()
	}
	return &g, err
}

func (g *sharedResultGrantRow) disclosure(e *domain.SharedResultEnvelope) *domain.SharedResultDisclosure {
	if g.State == "revoked" {
		e = nil
	}
	return &domain.SharedResultDisclosure{Version: domain.SharedResultVersion, DisclosureID: g.ID, ExportID: g.ExportID,
		ReceiverID: g.ReceiverID, ReceiverTaskID: g.ReceiverTaskID, State: g.State, AuthorizationEpoch: g.Epoch,
		AuthorityGeneration: g.AuthorityGeneration, OwnerConsentReceiptID: g.ConsentID, ExpectedReceiverGeneration: g.ReceiverGeneration,
		EnvelopeSHA256: g.EnvelopeSHA256, ScopeSHA256: g.ScopeSHA256, Envelope: e}
}

func sharedResultReceiver(ctx context.Context, tx *sqlx.Tx, rows []observerTask, actor, ws, task uuid.UUID) (int64, error) {
	b, err := sharedResultTask(rows, task, ws)
	if err != nil || !sharedResultAssignee(b, actor) {
		return 0, sharedResultDenied()
	}
	ok, err := observerNativeMember(ctx, tx, actor, ws, b.ProjectID)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, sharedResultDenied()
	}
	var generation int64
	err = tx.GetContext(ctx, &generation, `SELECT checkout_generation FROM tasks WHERE id=$1`, task)
	return generation, err
}

func (r *SharedResultRepo) Authorize(ctx context.Context, actor, ws, export, key uuid.UUID, req domain.SharedResultConsentRequest) (*domain.SharedResultDisclosure, error) {
	if !r.Enabled() {
		return nil, sharedResultDenied()
	}
	if err := req.Validate(); err != nil {
		return nil, apierror.BadRequest("Invalid shared result consent")
	}
	tx, idem, err := beginSharedResultMutation(ctx, r.db, actor, ws, key, "authorize:"+export.String(), req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	e, err := readSharedResultExport(ctx, tx, export, ws)
	if err != nil {
		return nil, err
	}
	if e.SourceTaskID == req.ReceiverTaskID {
		return nil, sharedResultDenied()
	}
	if checkErr := lockObserverMemberships(ctx, tx, ws, actor, req.ReceiverID); checkErr != nil {
		return nil, checkErr
	}
	rows, err := lockObserverTasks(ctx, tx, e.SourceTaskID, req.ReceiverTaskID)
	if err != nil {
		return nil, err
	}
	source, err := sharedResultTask(rows, e.SourceTaskID, ws)
	if err != nil || source.ProjectID != e.SourceProjectID {
		return nil, sharedResultDenied()
	}
	ok, err := sharedResultNativeIdentity(ctx, tx, actor, ws)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, sharedResultDenied()
	}
	generation, err := sharedResultReceiver(ctx, tx, rows, req.ReceiverID, ws, req.ReceiverTaskID)
	if err != nil {
		return nil, err
	}
	a, err := currentSharedResultAuthority(ctx, tx, source.ProjectID, actor)
	if err != nil {
		return nil, err
	}
	if a == nil || a.DecisionID != req.OwnerDecisionID || e.EnvelopeSHA256 != req.EnvelopeSHA256 || e.ScopeSHA256 != req.ScopeSHA256 {
		return nil, sharedResultDenied()
	}
	envelope, err := e.envelope()
	if err != nil {
		return nil, err
	}
	if replay, replayErr := idem.replay(ctx, tx); replayErr != nil {
		return nil, replayErr
	} else if replay {
		var prior domain.SharedResultDisclosure
		if checkErr := domain.DecodeSharedResultJSON(idem.Response, &prior); checkErr != nil {
			return nil, checkErr
		}
		g, readErr := readSharedResultGrant(ctx, tx, prior.DisclosureID, ws, true)
		if readErr != nil {
			return nil, readErr
		}
		return g.disclosure(envelope), tx.Commit()
	}
	if generation != req.ExpectedReceiverGeneration {
		return nil, apierror.Conflict("reconsent_required")
	}
	var released bool
	if checkErr := tx.GetContext(ctx, &released, `SELECT EXISTS(SELECT 1 FROM shared_result_release_ledger WHERE receiver_task_id=$1 AND receiver_id=$2 AND export_id=$3)`, req.ReceiverTaskID, req.ReceiverID, export); checkErr != nil {
		return nil, checkErr
	}
	if released {
		return nil, apierror.Conflict("already_delivered")
	}
	var old []sharedResultGrantRow
	if queryErr := tx.SelectContext(ctx, &old, `SELECT `+sharedResultGrantCols+` FROM shared_result_disclosures
		WHERE export_id=$1 AND receiver_task_id=$2 AND receiver_id=$3 ORDER BY created_at,id FOR UPDATE`, export, req.ReceiverTaskID, req.ReceiverID); queryErr != nil {
		return nil, queryErr
	}
	if checkErr := sharedResultReconsent(ctx, tx, old, req.SupersedesGrantID); checkErr != nil {
		return nil, checkErr
	}
	g := &sharedResultGrantRow{ID: uuid.New(), ExportID: export, SourceProjectID: source.ProjectID, WorkspaceID: ws,
		EnvelopeSHA256: e.EnvelopeSHA256, ScopeSHA256: e.ScopeSHA256, ReceiverID: req.ReceiverID, ReceiverTaskID: req.ReceiverTaskID,
		ReceiverGeneration: generation, IssuerID: actor, AuthorityGeneration: a.Generation, DecisionID: a.DecisionID,
		ConsentID: uuid.New(), State: "authorized", Epoch: 1, Revision: 1}
	_, err = tx.ExecContext(ctx, `INSERT INTO shared_result_disclosures(id,export_id,source_project_id,workspace_id,envelope_sha256,scope_sha256,
		receiver_id,receiver_task_id,expected_receiver_generation,issuer_id,authority_generation,owner_decision_id,owner_consent_receipt_id,supersedes_grant_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`, g.ID, export, g.SourceProjectID, ws, g.EnvelopeSHA256, g.ScopeSHA256,
		g.ReceiverID, g.ReceiverTaskID, generation, actor, a.Generation, a.DecisionID, g.ConsentID, req.SupersedesGrantID)
	if err != nil {
		return nil, err
	}
	result := g.disclosure(envelope)
	if checkErr := idem.save(ctx, tx, result); checkErr != nil {
		return nil, checkErr
	}
	return result, tx.Commit()
}

func sharedResultReconsent(ctx context.Context, tx *sqlx.Tx, old []sharedResultGrantRow, supersedes *uuid.UUID) error {
	if len(old) == 0 && supersedes == nil {
		return nil
	}
	if len(old) == 0 || supersedes == nil {
		return apierror.Conflict("reconsent_required")
	}
	var previous *sharedResultGrantRow
	for index := range old {
		if old[index].ID == *supersedes {
			previous = &old[index]
		}
		if old[index].Supersedes != nil && *old[index].Supersedes == *supersedes {
			return apierror.Conflict("reconsent_required")
		}
	}
	if previous == nil || previous.State != "revoked" {
		return apierror.Conflict("reconsent_required")
	}
	var unfenced bool
	if err := tx.GetContext(ctx, &unfenced, `SELECT EXISTS(SELECT 1 FROM shared_result_registrations WHERE disclosure_id=$1
		AND state NOT IN ('revoked','cancelled','superseded','conflict','error'))`, previous.ID); err != nil {
		return err
	}
	if unfenced {
		return apierror.Conflict("reconsent_required")
	}
	return nil
}

// Transition notifications go through the existing durable task outbox and
// contain only receiver-owned coordinates. They never carry the source title,
// envelope or bytes. The event is a hint to inspect, never a READY authorization.
func sharedResultChanged(ctx context.Context, tx *sqlx.Tx, g *sharedResultGrantRow) error {
	return sharedResultHint(ctx, tx, g, fmt.Sprintf("shared_result.%s.%s", g.ID, g.State))
}

// The receiver task lock serializes producers, including different API
// replicas. Action lookup also deduplicates after the task version advances.
func sharedResultHint(ctx context.Context, tx *sqlx.Tx, g *sharedResultGrantRow, action string) error {
	var project uuid.UUID
	if checkErr := tx.GetContext(ctx, &project, `SELECT project_id FROM tasks WHERE id=$1`, g.ReceiverTaskID); checkErr != nil {
		return checkErr
	}
	payload, err := json.Marshal(map[string]any{"disclosure_id": g.ID})
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	expires := now.Add(24 * time.Hour)
	msg := domain.EventBusMessage{ID: uuid.New(), WorkspaceID: g.WorkspaceID, ProjectID: project,
		TaskID: &g.ReceiverTaskID, EventType: domain.EventTypeCustom, Subject: "shared_result.changed",
		Payload: payload, Tags: pq.StringArray{"shared_result"}, TTL: "86400 seconds", CreatedAt: now, ExpiresAt: &expires}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO task_event_outbox(id,task_id,task_version,action,message)
		SELECT $1,id,version,$3,$4 FROM tasks WHERE id=$2 AND NOT EXISTS
		(SELECT 1 FROM task_event_outbox WHERE task_id=$2 AND action=$3)
		ON CONFLICT(task_id,task_version,action) DO NOTHING`, msg.ID, g.ReceiverTaskID, action, b)
	return err
}
