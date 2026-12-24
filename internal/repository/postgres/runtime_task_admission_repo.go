package postgres

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type RuntimeTaskAdmissionInput = repository.RuntimeTaskAdmissionInput

type RuntimeTaskAdmission = repository.RuntimeTaskAdmission

type runtimeTaskAdmissionRow struct {
	AgentID          uuid.UUID     `db:"agent_id"`
	WorkspaceID      uuid.UUID     `db:"workspace_id"`
	GrantFingerprint string        `db:"grant_fingerprint"`
	Model            string        `db:"model"`
	Revision         int64         `db:"revision"`
	CatalogRevision  int64         `db:"catalog_revision"`
	CatalogDigest    string        `db:"catalog_digest"`
	Enabled          bool          `db:"enabled"`
	ReservationID    uuid.NullUUID `db:"reservation_id"`
}

func runtimeTaskAdmission(ctx context.Context, tx *sqlx.Tx, integration uuid.UUID, ref, profile string, task uuid.UUID) (runtimeTaskAdmissionRow, error) {
	var row runtimeTaskAdmissionRow
	err := tx.GetContext(ctx, &row, `SELECT agent_id,workspace_id,grant_fingerprint,model,revision,catalog_revision,catalog_digest,enabled,reservation_id
 FROM runtime_task_admissions WHERE integration_id=$1 AND binding_ref=$2 AND profile_ref=$3 AND task_id=$4`, integration, ref, profile, task)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil // revision 0 is the uninitialized CAS baseline
	}
	return row, err
}

func (t *runtimeAdmissionTarget) taskAdmissionProfile(profile string) (domain.RuntimeProfile, bool) {
	p, ok := t.catalog.Profiles[profile]
	if !ok || p.ExecutionMode != "api" {
		return domain.RuntimeProfile{}, false
	}
	// A receiving admin can scope the workspace's own profile to a task.
	// For another workspace's catalog, the owner must offer it to the binding.
	if t.connection.WorkspaceID != t.binding.Binding.WorkspaceID && !slices.Contains(t.binding.PermittedProfiles, profile) {
		return domain.RuntimeProfile{}, false
	}
	if model := t.binding.Policy.ProfileModels[profile]; model != "" {
		p.Model = model
	}
	return p, true
}

func (t *runtimeAdmissionTarget) taskAdmissionCurrent(row runtimeTaskAdmissionRow, profile string) bool {
	p, ok := t.taskAdmissionProfile(profile)
	return ok && row.Enabled && row.WorkspaceID == t.binding.Binding.WorkspaceID && row.AgentID == t.binding.Binding.AgentID && row.GrantFingerprint == t.fingerprint &&
		row.CatalogRevision == t.revision && row.CatalogDigest == t.digest && row.Model == p.Model
}

func (t *runtimeAdmissionTarget) taskAdmissionEnabled(profile string) bool {
	p := t.catalog.Profiles[profile]
	return t.connection.IsActive && t.binding.Enabled && t.admission.Enabled && p.Enabled && t.catalog.Controllers[p.ControllerRef].Enabled
}

func runtimeTaskAdmissionView(ctx context.Context, tx *sqlx.Tx, owner uuid.UUID, ref, profile string, task uuid.UUID, target *runtimeAdmissionTarget, row runtimeTaskAdmissionRow) (*RuntimeTaskAdmission, error) {
	p, eligible := target.taskAdmissionProfile(profile)
	if !eligible && row.Revision == 0 {
		return nil, apierror.NotFound("Runtime task admission profile")
	}
	agent := target.binding.Binding.AgentID
	model := p.Model
	if row.Revision != 0 {
		agent, model = row.AgentID, row.Model
	}
	var lane string
	if err := tx.GetContext(ctx, &lane, `SELECT name FROM agents WHERE id=$1`, agent); err != nil {
		return nil, err
	}
	view := &RuntimeTaskAdmission{
		BindingRef: ref, AgentID: agent, Lane: lane, TaskID: task, ProfileID: profile, Model: model,
		Host: target.catalog.Controllers[p.ControllerRef].Host, Revision: row.Revision,
		Enabled: row.Enabled, ReservationID: nullUUIDPtr(row.ReservationID),
		CatalogRevision: target.revision, CatalogDigest: target.digest,
		ProfileRevision: domain.RuntimeProfileRevision(target.revision),
	}
	if pools, ok := target.catalog.RuntimeReservationPools(owner, ref, profile); eligible && ok {
		view.PoolSetDigest = domain.RuntimePoolSetDigest(pools)
		view.Available = target.taskAdmissionCurrent(row, profile) && target.taskAdmissionEnabled(profile) && !row.ReservationID.Valid
	}
	return view, nil
}

// TaskAdmission returns the exact task/profile CAS baseline and the reservation
// expectations without adding the profile to the ordinary binding projection.
func (r *RuntimeRepo) TaskAdmission(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, profile string, task uuid.UUID) (*RuntimeTaskAdmission, error) {
	if !domain.ValidRuntimeRef(profile) || task == uuid.Nil {
		return nil, apierror.BadRequest("invalid runtime task admission scope")
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	target, err := runtimeLoadTarget(ctx, tx, owner, receiver, ref, actor)
	if err != nil {
		return nil, err
	}
	row, err := runtimeTaskAdmission(ctx, tx, target.connection.ID, ref, profile, task)
	if err != nil {
		return nil, err
	}
	if row.Revision != 0 && row.WorkspaceID != receiver {
		return nil, apierror.NotFound("Runtime task admission")
	}
	if actor.AgentID != uuid.Nil && (row.Revision == 0 || row.AgentID != actor.AgentID) {
		return nil, apierror.NotFound("Runtime task admission")
	}
	if row.Revision == 0 || actor.AgentID != uuid.Nil {
		if err := runtimeTaskAdmissionTask(ctx, tx, receiver, task); err != nil {
			return nil, err
		}
	}
	return runtimeTaskAdmissionView(ctx, tx, owner, ref, profile, task, target, row)
}

// SetTaskAdmission serializes mutations with catalog saves, binding admission
// updates and reservations using the same integration connection lock.
func (r *RuntimeRepo) SetTaskAdmission(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, in RuntimeTaskAdmissionInput) (*RuntimeTaskAdmission, error) {
	if in.IfRevision < 0 || in.IfCatalogRevision <= 0 || in.AgentID == uuid.Nil || in.TaskID == uuid.Nil ||
		!domain.ValidRuntimeRef(in.ProfileID) || !domain.ValidExecutionToken(in.Model) || in.Enabled == nil {
		return nil, apierror.BadRequest("invalid runtime task admission")
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if authErr := runtimeAdmin(ctx, tx, receiver, actor); authErr != nil {
		return nil, authErr
	}
	connection, err := runtimeConnection(ctx, tx, owner, true)
	if err != nil {
		return nil, err
	}
	if connection == nil {
		return nil, apierror.NotFound("Runtime binding")
	}
	target, err := runtimeTargetFromConnection(ctx, tx, connection, receiver, ref, actor)
	if err != nil {
		return nil, err
	}
	row, err := runtimeTaskAdmission(ctx, tx, connection.ID, ref, in.ProfileID, in.TaskID)
	if err != nil {
		return nil, err
	}
	if row.Revision != 0 && row.WorkspaceID != receiver {
		return nil, apierror.NotFound("Runtime task admission")
	}
	if target.revision != in.IfCatalogRevision || row.Revision != in.IfRevision {
		return nil, apierror.Conflict("runtime task admission revision changed")
	}
	if *in.Enabled {
		if validationErr := validateRuntimeTaskAdmission(ctx, tx, target, receiver, ref, in, row); validationErr != nil {
			return nil, validationErr
		}
		row.AgentID, row.Model = in.AgentID, in.Model
		row.WorkspaceID = receiver
		row.CatalogRevision, row.CatalogDigest, row.GrantFingerprint = target.revision, target.digest, target.fingerprint
	} else if row.Revision == 0 || row.AgentID != in.AgentID || row.Model != in.Model {
		return nil, apierror.Conflict("runtime task admission scope changed")
	}
	row.Enabled = *in.Enabled
	row.Revision++
	_, err = tx.ExecContext(ctx, `INSERT INTO runtime_task_admissions
 (integration_id,binding_ref,profile_ref,task_id,agent_id,grant_fingerprint,model,revision,catalog_revision,catalog_digest,enabled,updated_by,workspace_id)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
 ON CONFLICT(integration_id,binding_ref,profile_ref,task_id) DO UPDATE SET agent_id=EXCLUDED.agent_id,
 grant_fingerprint=EXCLUDED.grant_fingerprint,model=EXCLUDED.model,revision=EXCLUDED.revision,
 catalog_revision=EXCLUDED.catalog_revision,catalog_digest=EXCLUDED.catalog_digest,enabled=EXCLUDED.enabled,
 updated_by=EXCLUDED.updated_by,updated_at=now()`, connection.ID, ref, in.ProfileID, in.TaskID,
		row.AgentID, row.GrantFingerprint, row.Model, row.Revision, row.CatalogRevision, row.CatalogDigest, row.Enabled, actor.UserID, receiver)
	if err != nil {
		return nil, err
	}
	view, err := runtimeTaskAdmissionView(ctx, tx, owner, ref, in.ProfileID, in.TaskID, target, row)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return view, nil
}

func validateRuntimeTaskAdmission(ctx context.Context, tx *sqlx.Tx, target *runtimeAdmissionTarget, receiver uuid.UUID, ref string, in RuntimeTaskAdmissionInput, row runtimeTaskAdmissionRow) error {
	p, eligible := target.taskAdmissionProfile(in.ProfileID)
	if !eligible || in.AgentID != target.binding.Binding.AgentID || in.Model != p.Model {
		return apierror.Conflict("runtime task admission scope changed")
	}
	if !target.taskAdmissionEnabled(in.ProfileID) {
		return runtimeReservationErr(http.StatusLocked, "runtime_disabled")
	}
	if slices.Contains(target.admission.PermittedProfiles, in.ProfileID) {
		return apierror.Conflict("profile already has binding-wide admission")
	}
	if row.ReservationID.Valid {
		return apierror.Conflict("runtime task admission already reserved")
	}
	if err := runtimeTaskAdmissionTask(ctx, tx, receiver, in.TaskID); err != nil {
		return err
	}
	var other bool
	err := tx.GetContext(ctx, &other, `SELECT EXISTS (SELECT 1 FROM runtime_task_admissions
 WHERE integration_id=$1 AND binding_ref=$2 AND profile_ref=$3 AND enabled AND task_id<>$4)`,
		target.connection.ID, ref, in.ProfileID, in.TaskID)
	if err == nil && other {
		return apierror.Conflict("profile already has an enabled task admission")
	}
	return err
}

func runtimeTaskAdmissionTask(ctx context.Context, tx *sqlx.Tx, receiver, task uuid.UUID) error {
	var found uuid.UUID
	err := tx.GetContext(ctx, &found, `SELECT t.id FROM tasks t JOIN projects p ON p.id=t.project_id
 WHERE t.id=$1 AND p.workspace_id=$2 AND t.deleted_at IS NULL AND p.deleted_at IS NULL FOR SHARE OF t`, task, receiver)
	if errors.Is(err, sql.ErrNoRows) {
		return apierror.NotFound("Task")
	}
	return err
}

func (t *runtimeAdmissionTarget) reservationAdmission(ctx context.Context, tx *sqlx.Tx, ref, profile string, task, scopedReservation uuid.UUID) (revision int64, scoped bool, err error) {
	ordinaryErr := t.checkProfile(profile)
	if scopedReservation == uuid.Nil && (ordinaryErr == nil || slices.Contains(t.admission.PermittedProfiles, profile)) {
		return t.admission.Revision, false, ordinaryErr
	}
	row, err := runtimeTaskAdmission(ctx, tx, t.connection.ID, ref, profile, task)
	if err != nil {
		return 0, false, err
	}
	if !t.taskAdmissionCurrent(row, profile) {
		if scopedReservation != uuid.Nil {
			return 0, false, runtimeReservationErr(http.StatusForbidden, "task_admission_inactive")
		}
		return t.admission.Revision, false, ordinaryErr
	}
	if !t.taskAdmissionEnabled(profile) {
		return 0, false, runtimeReservationErr(http.StatusLocked, "runtime_disabled")
	}
	if row.ReservationID.Valid != (scopedReservation != uuid.Nil) || (row.ReservationID.Valid && row.ReservationID.UUID != scopedReservation) {
		return 0, false, runtimeReservationErr(http.StatusConflict, "task_admission_already_reserved")
	}
	return row.Revision, true, nil
}
