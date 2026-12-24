package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type runtimeStageReporters struct {
	native, spend uuid.UUID
}

// WithGoogleStageReporters enables a pair of dedicated owner-workspace grants.
// Missing or invalid configuration leaves the evidence source disabled.
func (r *RuntimeRepo) WithGoogleStageReporters(nativeGrant, spendGrant string) *RuntimeRepo {
	native, _ := uuid.Parse(nativeGrant)
	spend, _ := uuid.Parse(spendGrant)
	r.stageReporters = runtimeStageReporters{native: native, spend: spend}
	return r
}

type runtimeStageReporter struct {
	agent, grant uuid.UUID
	fingerprint  string
}

func (r *RuntimeRepo) googleStageReporters(ctx context.Context, tx *sqlx.Tx, owner uuid.UUID) (native, spend runtimeStageReporter, err error) {
	ids := r.stageReporters
	if ids.native == uuid.Nil || ids.spend == uuid.Nil || ids.native == ids.spend {
		return native, spend, apierror.Forbidden("Gemini StageReceipt reporters are not configured")
	}
	read := func(id uuid.UUID) (runtimeStageReporter, error) {
		reporter := runtimeStageReporter{grant: id}
		lookupErr := tx.GetContext(ctx, &reporter.agent, `SELECT agent_id FROM agent_workspace_grants WHERE id=$1 AND workspace_id=$2`, id, owner)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return reporter, apierror.Forbidden("Gemini StageReceipt reporter is unavailable")
		}
		if lookupErr != nil {
			return reporter, lookupErr
		}
		reporter.fingerprint, lookupErr = runtimeGrant(ctx, tx, domain.RuntimeIdentity{AgentID: reporter.agent, GrantID: id, WorkspaceID: owner})
		return reporter, lookupErr
	}
	native, err = read(ids.native)
	if err != nil {
		return native, spend, err
	}
	spend, err = read(ids.spend)
	if err == nil && native.agent == spend.agent {
		err = apierror.Forbidden("Gemini StageReceipt requires distinct reporter agents")
	}
	return native, spend, err
}

func googleStageConnection(ctx context.Context, tx *sqlx.Tx, owner uuid.UUID) (*domain.IntegrationConfig, error) {
	connection, err := runtimeConnection(ctx, tx, owner, false)
	if err == nil && connection == nil {
		err = apierror.NotFound("Runtime binding")
	}
	return connection, err
}

func googleStageProfile(catalog *domain.RuntimeCatalog) bool {
	profile, ok := catalog.Profiles[domain.RuntimeGeminiAPIProfile]
	account := catalog.Accounts[profile.AccountRef]
	return ok && profile.AccountRef == domain.RuntimeGeminiAPIAccount && profile.ExecutionMode == "api" &&
		account.Provider == "google" && profile.ModelDeveloper == "google"
}

// SaveGoogleStageNative records an observation from the configured native reporter.
func (r *RuntimeRepo) SaveGoogleStageNative(ctx context.Context, owner uuid.UUID, actor RuntimeActor, in domain.RuntimeStageNativeReport) error {
	if err := runtimeReservationWriter(actor, owner); err != nil {
		return err
	}
	tx, err := r.db.BeginTxx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	native, _, err := r.googleStageReporters(ctx, tx, owner)
	if err != nil {
		return err
	}
	if actor.AgentID != native.agent || actor.AuthGrantID != native.grant {
		return apierror.Forbidden("Gemini native reporter grant required")
	}
	if in.ProfileID != domain.RuntimeGeminiAPIProfile || in.ExternalAccountRef != domain.RuntimeGeminiNativeAccount ||
		!in.Valid() || !in.Fresh(time.Now(), domain.RuntimeStageTTLSeconds) ||
		(in.AuthStatus != "verified" && in.AuthStatus != "unverified") || in.Pools == nil {
		return apierror.BadRequest("invalid Gemini native attestation")
	}
	connection, err := googleStageConnection(ctx, tx, owner)
	if err != nil {
		return err
	}
	revision, digest, err := runtimeRevision(ctx, tx, connection.ID)
	if err != nil {
		return err
	}
	if in.CatalogRevision != revision || in.CatalogDigest != digest {
		return runtimeReservationErr(http.StatusConflict, "stage_catalog_changed")
	}
	catalog, err := domain.ParseRuntimeCatalog(connection.Config)
	if err != nil {
		return err
	}
	pools, ok := catalog.RuntimeProfilePools(owner, in.ProfileID)
	if !ok || !googleStageProfile(catalog) {
		return apierror.BadRequest("invalid Gemini API profile")
	}
	for id, status := range in.Pools {
		if !slices.Contains(pools, id) || (status != "available" && status != "quota_exhausted" && status != "unknown") {
			return apierror.BadRequest("invalid Gemini API pool observation")
		}
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return saveGoogleStageReport(ctx, tx, `INSERT INTO runtime_google_stage_native AS prior
 (integration_id,grant_id,grant_fingerprint,observed_at,report) VALUES ($1,$2,$3,$4,$5::jsonb)
 ON CONFLICT (integration_id) DO UPDATE SET grant_id=EXCLUDED.grant_id,grant_fingerprint=EXCLUDED.grant_fingerprint,
 observed_at=EXCLUDED.observed_at,report=EXCLUDED.report
 WHERE prior.observed_at < EXCLUDED.observed_at OR
 (prior.observed_at=EXCLUDED.observed_at AND prior.grant_id=EXCLUDED.grant_id AND
  prior.grant_fingerprint=EXCLUDED.grant_fingerprint AND prior.report=EXCLUDED.report)`,
		connection.ID, native.grant, native.fingerprint, in.ObservedAt, string(body))
}

// SaveGoogleStageSpend records the policy decision for one exact lane and task.
func (r *RuntimeRepo) SaveGoogleStageSpend(ctx context.Context, owner uuid.UUID, actor RuntimeActor, in domain.RuntimeStageSpendReport) error {
	if err := runtimeReservationWriter(actor, owner); err != nil {
		return err
	}
	tx, err := r.db.BeginTxx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	native, spend, err := r.googleStageReporters(ctx, tx, owner)
	if err != nil {
		return err
	}
	q := in.Query
	if actor.AgentID != spend.agent || actor.AuthGrantID != spend.grant || q.AgentID == spend.agent || q.AgentID == native.agent {
		return apierror.Forbidden("Gemini spend-policy reporter must be separate from the worker")
	}
	if !q.Valid() || !in.Fresh(time.Now(), domain.RuntimeStageTTLSeconds) ||
		(in.SpendStatus != "available" && in.SpendStatus != "exhausted" && in.SpendStatus != "unknown") {
		return apierror.BadRequest("invalid Gemini spend attestation")
	}
	connection, err := googleStageConnection(ctx, tx, owner)
	if err != nil {
		return err
	}
	catalog, err := domain.ParseRuntimeCatalog(connection.Config)
	if err != nil {
		return err
	}
	binding, ok := catalog.Bindings[q.Lane]
	if !ok || binding.Binding.AgentID != q.AgentID {
		return apierror.NotFound("Runtime binding")
	}
	receiver := binding.Binding.WorkspaceID
	worker := RuntimeActor{AgentID: binding.Binding.AgentID, AuthWorkspaceID: receiver, AuthGrantID: binding.Binding.GrantID}
	target, err := googleStageTarget(ctx, tx, connection, receiver, worker, q)
	if err != nil {
		return err
	}
	if taskErr := googleStageTask(ctx, tx, receiver, q); taskErr != nil {
		return taskErr
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return saveGoogleStageReport(ctx, tx, `INSERT INTO runtime_google_stage_spend AS prior
 (integration_id,binding_ref,task_id,grant_id,grant_fingerprint,observed_at,report) VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb)
 ON CONFLICT (integration_id,binding_ref,task_id) DO UPDATE SET grant_id=EXCLUDED.grant_id,
 grant_fingerprint=EXCLUDED.grant_fingerprint,observed_at=EXCLUDED.observed_at,report=EXCLUDED.report
 WHERE prior.observed_at < EXCLUDED.observed_at OR
 (prior.observed_at=EXCLUDED.observed_at AND prior.grant_id=EXCLUDED.grant_id AND
  prior.grant_fingerprint=EXCLUDED.grant_fingerprint AND prior.report=EXCLUDED.report)`,
		target.connection.ID, q.Lane, q.TaskID, spend.grant, spend.fingerprint, in.ObservedAt, string(body))
}

func saveGoogleStageReport(ctx context.Context, tx *sqlx.Tx, statement string, args ...any) error {
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return runtimeReservationErr(http.StatusConflict, "stage_attestation_superseded")
	}
	return tx.Commit()
}

func googleStageTarget(ctx context.Context, tx *sqlx.Tx, connection *domain.IntegrationConfig, receiver uuid.UUID, actor RuntimeActor, q domain.RuntimeStageQuery) (*runtimeAdmissionTarget, error) {
	target, err := runtimeTargetFromConnection(ctx, tx, connection, receiver, q.Lane, actor)
	if err != nil {
		return nil, err
	}
	if actor.AuthGrantID != target.binding.Binding.GrantID {
		return nil, apierror.Forbidden("Gemini StageReceipt requires the exact binding grant")
	}
	if !googleStageProfile(target.catalog) {
		return nil, apierror.NotFound("Gemini API profile")
	}
	admission, _, err := target.reservationAdmission(ctx, tx, q.Lane, q.ProfileID, q.TaskID, uuid.Nil)
	if err != nil {
		return nil, err
	}
	expected := domain.RuntimeStageFence{
		RuntimeStageCatalog: domain.RuntimeStageCatalog{CatalogRevision: target.revision, CatalogDigest: target.digest},
		AdmissionRevision:   admission,
	}
	pools, ok := target.catalog.RuntimeReservationPools(connection.WorkspaceID, q.Lane, q.ProfileID)
	if q.Fence != expected || !ok || q.PoolSetDigest != domain.RuntimePoolSetDigest(pools) {
		return nil, runtimeReservationErr(http.StatusConflict, "stage_fence_changed")
	}
	return target, nil
}

func googleStageTask(ctx context.Context, tx *sqlx.Tx, receiver uuid.UUID, q domain.RuntimeStageQuery) error {
	var category domain.StatusCategory
	err := tx.GetContext(ctx, &category, `SELECT s.category FROM tasks t JOIN projects p ON p.id=t.project_id
 JOIN task_statuses s ON s.id=t.status_id AND s.project_id=p.id
 WHERE t.id=$1 AND p.workspace_id=$2 AND p.deleted_at IS NULL AND NOT p.is_archived
 AND t.deleted_at IS NULL AND NOT t.human_gate AND NOT t.is_shipped
 AND t.assignee_type='agent' AND t.assignee_id=$3`, q.TaskID, receiver, q.AgentID)
	if errors.Is(err, sql.ErrNoRows) {
		return apierror.NotFound("Task")
	}
	if err != nil {
		return err
	}
	switch category {
	case domain.StatusCategoryTodo, domain.StatusCategoryInProgress:
		if q.ArtifactID == "" {
			return nil
		}
	case domain.StatusCategoryReview:
		if q.ArtifactID != "" {
			return nil
		}
	}
	return runtimeReservationErr(http.StatusConflict, "stage_task_or_artifact_changed")
}

type runtimeStageStoredReport struct {
	Grant       uuid.UUID `db:"grant_id"`
	Fingerprint string    `db:"grant_fingerprint"`
	Report      []byte    `db:"report"`
}

func readGoogleStageReport(ctx context.Context, tx *sqlx.Tx, reporter runtimeStageReporter, into any, query string, args ...any) error {
	var row runtimeStageStoredReport
	err := tx.GetContext(ctx, &row, query, args...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.Grant != reporter.grant || row.Fingerprint != reporter.fingerprint {
		return nil
	}
	return json.Unmarshal(row.Report, into)
}

// GoogleStageReceipt verifies current authority inside a read-only database
// snapshot. It never acquires a reservation, consumes admission or runs inference.
func (r *RuntimeRepo) GoogleStageReceipt(ctx context.Context, owner, receiver uuid.UUID, actor RuntimeActor, q domain.RuntimeStageQuery) (*domain.RuntimeStageReceipt, error) {
	if err := runtimeReservationWriter(actor, receiver); err != nil {
		return nil, err
	}
	if !q.Valid() {
		return nil, apierror.BadRequest("invalid Gemini StageQuery")
	}
	if actor.AgentID != q.AgentID {
		return nil, apierror.Forbidden("Gemini StageQuery agent must match the authenticated lane")
	}
	tx, err := r.db.BeginTxx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	connection, err := googleStageConnection(ctx, tx, owner)
	if err != nil {
		return nil, err
	}
	if taskErr := googleStageTask(ctx, tx, receiver, q); taskErr != nil {
		return nil, taskErr
	}
	target, err := googleStageTarget(ctx, tx, connection, receiver, actor, q)
	if err != nil {
		return nil, err
	}

	maxAge := min(target.binding.Policy.EvidenceMaxAgeSeconds, domain.RuntimeStageTTLSeconds)
	var qaValidUntil int64
	if q.ArtifactID != "" {
		provenance, proofErr := runtimeProvenance(ctx, tx, connection, target.catalog, q.TaskID, q.ArtifactRevision)
		if proofErr != nil {
			return nil, proofErr
		}
		if provenance == nil {
			return nil, runtimeReservationErr(http.StatusConflict, "stage_qa_unverified")
		}
		if _, proofErr = r.ordinaryReviewProof(ctx, tx, connection, target.catalog, target.binding, actor, provenance, time.Now(), false); proofErr != nil {
			return nil, runtimeReservationErr(http.StatusConflict, "stage_qa_unverified")
		}
		qaValidUntil = provenance.RecordedAt.Unix() + int64(maxAge)
	}
	pools, _ := target.catalog.RuntimeProfilePools(owner, q.ProfileID)
	receipt := &domain.RuntimeStageReceipt{
		Query: q, Decision: "hold", Reason: "stage_sources_unavailable",
		AdmissionStatus: "allowed", AuthStatus: "unknown", SpendStatus: "unknown",
		APIProfilePools: [][2]any{{q.ProfileID, pools}}, PoolEvidence: []domain.RuntimeStagePoolEvidence{},
	}
	receipt.SourceRef = "mesh-runtime:google-stage:" + connection.ID.String()
	native, spend, err := r.googleStageReporters(ctx, tx, owner)
	if err != nil {
		var apiErr *apierror.Error
		if errors.As(err, &apiErr) && apiErr.Code == http.StatusForbidden {
			return receipt, nil
		}
		return nil, err
	}
	if actor.AgentID == native.agent || actor.AgentID == spend.agent {
		return nil, apierror.Forbidden("Gemini StageReceipt requires a separate worker lane")
	}
	var observed domain.RuntimeStageNativeReport
	err = readGoogleStageReport(ctx, tx, native, &observed, `SELECT grant_id,grant_fingerprint,report
 FROM runtime_google_stage_native WHERE integration_id=$1`, connection.ID)
	if err != nil {
		return nil, err
	}
	var policy domain.RuntimeStageSpendReport
	err = readGoogleStageReport(ctx, tx, spend, &policy, `SELECT grant_id,grant_fingerprint,report
 FROM runtime_google_stage_spend WHERE integration_id=$1 AND binding_ref=$2 AND task_id=$3`, connection.ID, q.Lane, q.TaskID)
	if err != nil {
		return nil, err
	}
	applyGoogleStageEvidence(receipt, pools, observed, policy, time.Now(), maxAge, qaValidUntil)
	return receipt, nil
}

func applyGoogleStageEvidence(receipt *domain.RuntimeStageReceipt, pools []string, native domain.RuntimeStageNativeReport, spend domain.RuntimeStageSpendReport, now time.Time, maxAge int, qaValidUntil int64) {
	q := receipt.Query
	nativeCurrent := native.RuntimeStageCatalog == q.Fence.RuntimeStageCatalog && native.ProfileID == q.ProfileID &&
		native.ExternalAccountRef == domain.RuntimeGeminiNativeAccount && native.Fresh(now, maxAge)
	spendCurrent := spend.Query == q && spend.Fresh(now, maxAge)
	if spendCurrent {
		receipt.SpendStatus = spend.SpendStatus
		receipt.SpendSourceRef = spend.SourceRef
	}
	if !nativeCurrent {
		receipt.Reason = "stage_native_unavailable"
		return
	}
	receipt.NativeSourceRef = native.SourceRef
	receipt.ExternalAccountRef = native.ExternalAccountRef
	receipt.ExactAccountReady = native.ExactAccountReady
	receipt.AuthStatus = native.AuthStatus
	exhausted := false
	receipt.APIStageComplete = len(pools) > 0
	for _, id := range pools {
		status := native.Pools[id]
		switch status {
		case "quota_exhausted":
			exhausted = true
		case "available":
		default:
			status = "unknown"
			receipt.APIStageComplete = false
		}
		receipt.PoolEvidence = append(receipt.PoolEvidence, domain.RuntimeStagePoolEvidence{PoolID: id, Status: status, ObservedAt: native.ObservedAt})
	}
	if spendCurrent {
		receipt.ObservedAt = min(native.ObservedAt, spend.ObservedAt)
		receipt.ValidUntil = min(native.ValidUntil, spend.ValidUntil, receipt.ObservedAt+int64(maxAge)+1)
		if qaValidUntil != 0 {
			receipt.ValidUntil = min(receipt.ValidUntil, qaValidUntil)
		}
	}
	switch {
	case !receipt.ExactAccountReady || receipt.AuthStatus != "verified":
		receipt.Reason = "stage_native_unverified"
	case !receipt.APIStageComplete:
		receipt.Reason = "stage_pool_evidence_incomplete"
	case receipt.SpendStatus == "exhausted":
		receipt.Reason = "stage_spend_exhausted"
	case receipt.SpendStatus != "available":
		receipt.Reason = "stage_spend_unknown"
	case receipt.ValidUntil <= now.Unix():
		receipt.Reason = "stage_evidence_expired"
	case exhausted:
		receipt.Decision, receipt.Reason = "quota_exhausted", "stage_pool_exhausted"
	default:
		receipt.Decision, receipt.Reason = "available", ""
	}
}
