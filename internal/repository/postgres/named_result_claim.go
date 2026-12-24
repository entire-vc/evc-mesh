package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

var _ repository.NamedResultWaitRepository = (*TaskWaitRepo)(nil)

// Bound the authoritative read, never choose approval from a truncated set.
const maxNamedResultEvents = 1000

func lockNamedResultPublication(ctx context.Context, tx *sqlx.Tx, source uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('mesh-named-result:' || $1::text,0))`, source.String())
	return err
}

// ResultSnapshot uses one MVCC snapshot for source visibility and all events.
// Claim repeats the read under the publication lock before making it durable.
func (r *TaskWaitRepo) ResultSnapshot(ctx context.Context, w *domain.TaskWait) (*domain.NamedResultSnapshot, error) {
	if w.ResultObserverGrantID != nil {
		return r.observerResultSnapshot(ctx, w)
	}
	tx, err := r.db.BeginTxx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// Refresh the receipt in this same snapshot. A concurrent seal must not
	// leave inspect combining a stale active row with post-seal events.
	var current domain.TaskWait
	err = tx.GetContext(ctx, &current, `SELECT `+taskWaitCols+` FROM task_waits WHERE id=$1 AND task_id=$2`, w.ID, w.TaskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apierror.NotFound("Wait")
	}
	if err != nil {
		return nil, err
	}
	*w = current
	if w.ResolvedAt != nil {
		return nil, nil
	}
	binding, ok := w.NamedResultBinding()
	if !ok {
		return nil, apierror.Conflict("named result source is no longer available")
	}
	if err := resultSourceVisible(ctx, tx, w.TaskID, binding.TargetTaskID); err != nil {
		return nil, err
	}
	return namedResultSnapshot(ctx, tx, binding)
}

func resultSourceVisible(ctx context.Context, q sqlx.QueryerContext, receiver, source uuid.UUID) error {
	var visible bool
	err := sqlx.GetContext(ctx, q, &visible, `SELECT EXISTS (
		SELECT 1 FROM tasks a JOIN projects ap ON ap.id=a.project_id
		JOIN tasks b ON b.id=$1 JOIN projects bp ON bp.id=b.project_id
		WHERE a.id=$2 AND a.deleted_at IS NULL AND b.deleted_at IS NULL AND ap.workspace_id=bp.workspace_id)`, receiver, source)
	if err != nil {
		return err
	}
	if !visible {
		return apierror.Conflict("named result source is no longer available in this workspace")
	}
	return nil
}

func namedResultSnapshot(ctx context.Context, q sqlx.QueryerContext, binding domain.NamedResultBinding) (*domain.NamedResultSnapshot, error) {
	var rows []struct {
		ID             uuid.UUID       `db:"id"`
		ArtifactType   string          `db:"artifact_type"`
		UploadedByType string          `db:"uploaded_by_type"`
		CreatedAt      string          `db:"created_at"`
		Envelope       json.RawMessage `db:"envelope"`
	}
	err := sqlx.SelectContext(ctx, q, &rows, `SELECT id,artifact_type,uploaded_by_type,
		to_char(created_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS created_at,
		metadata->'mesh_named_result' AS envelope FROM artifacts
		WHERE task_id=$1 AND name=$2 AND uploaded_by=$3 AND metadata ? 'mesh_named_result'
		AND metadata->'mesh_named_result'->>'head_sha'=$4 AND metadata->'mesh_named_result'->>'preview_ref'=$5
		ORDER BY id LIMIT $6`, binding.TargetTaskID, binding.ResultName, binding.ResultPublisherID, binding.ResultHeadSHA, binding.ResultPreviewRef, maxNamedResultEvents+1)
	if err != nil {
		return nil, err
	}
	if len(rows) > maxNamedResultEvents {
		return nil, apierror.Conflict("named result event set exceeds the authoritative read limit")
	}
	snapshot := &domain.NamedResultSnapshot{Version: 1, Outcome: "pending", Artifacts: []domain.NamedResultEvent{}}
	approved, rejected := false, false
	for _, row := range rows {
		var envelope struct {
			Version    int    `json:"version"`
			Outcome    string `json:"outcome"`
			HeadSHA    string `json:"head_sha"`
			PreviewRef string `json:"preview_ref"`
			SourceURL  string `json:"source_url"`
		}
		if err := json.Unmarshal(row.Envelope, &envelope); err != nil {
			return nil, apierror.Conflict("named result contains a malformed reserved envelope")
		}
		if envelope.HeadSHA != binding.ResultHeadSHA || envelope.PreviewRef != binding.ResultPreviewRef {
			continue
		}
		sourceURL, err := url.Parse(envelope.SourceURL)
		if envelope.Version != 1 || row.ArtifactType != "data" || (envelope.Outcome != "approved" && envelope.Outcome != "rejected") ||
			(row.UploadedByType != "agent" && row.UploadedByType != "user") || err != nil || sourceURL.Scheme != "https" || sourceURL.Hostname() == "" || len(envelope.SourceURL) > 2048 {
			return nil, apierror.Conflict("named result contains an invalid exact-bound event")
		}
		// Canonical JSONB content plus immutable identity. TR enrichment and
		// mutable storage locations deliberately do not change event identity.
		var reserved any
		if err := json.Unmarshal(row.Envelope, &reserved); err != nil {
			return nil, err
		}
		digest := namedResultDigest(struct {
			ID                            uuid.UUID
			Binding                       domain.NamedResultBinding
			Type, UploaderType, CreatedAt string
			Envelope                      any
		}{row.ID, binding, row.ArtifactType, row.UploadedByType, row.CreatedAt, reserved})
		snapshot.Artifacts = append(snapshot.Artifacts, domain.NamedResultEvent{ArtifactID: row.ID, Digest: digest, Outcome: envelope.Outcome, SourceURL: envelope.SourceURL})
		approved = approved || envelope.Outcome == "approved"
		rejected = rejected || envelope.Outcome == "rejected"
	}
	switch {
	case approved && rejected:
		snapshot.Outcome = "conflict"
	case approved:
		snapshot.Outcome = "approved"
	case rejected:
		snapshot.Outcome = "rejected"
	}
	snapshot.Revision = namedResultDigest(struct {
		Version int
		Binding domain.NamedResultBinding
		Events  []domain.NamedResultEvent
	}{1, binding, snapshot.Artifacts})
	return snapshot, nil
}

func namedResultDigest(value any) string {
	// All inputs are internal structs or JSON-decoded values, hence marshal
	// cannot fail (no channels, functions, or non-finite floating values).
	raw, _ := json.Marshal(value)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func (r *TaskWaitRepo) ClaimResult(ctx context.Context, taskID, waitID, actorID, authWorkspaceID uuid.UUID, connector bool, claim domain.NamedResultClaim, resolution domain.WaitResolution, cause string) (*domain.TaskWait, bool, error) {
	if err := claim.Validate(); err != nil {
		return nil, false, apierror.BadRequest(err.Error())
	}
	if resolution != domain.WaitResolutionMet && resolution != domain.WaitResolutionInvalid {
		return nil, false, apierror.BadRequest("a result claim requires met or invalid")
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var ws uuid.UUID
	if err = tx.GetContext(ctx, &ws, `SELECT p.workspace_id FROM tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=$1`, taskID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, apierror.NotFound("Wait")
		}
		return nil, false, err
	}
	if connector || actorID == uuid.Nil || authWorkspaceID != ws {
		return nil, false, apierror.Forbidden("named result claim requires an authenticated workspace agent")
	}
	// Do not lock an arbitrary caller-supplied source before checking that
	// it is the registered one. Repeat the check under the row locks below.
	var initial domain.TaskWait
	err = tx.GetContext(ctx, &initial, `SELECT `+taskWaitCols+` FROM task_waits WHERE id=$1 AND task_id=$2`, waitID, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, apierror.NotFound("Wait")
	}
	if err != nil {
		return nil, false, err
	}
	if initial.Kind != domain.TaskWaitResult {
		return nil, false, apierror.BadRequest("result_claim is only valid for a named result wait")
	}
	registered, hasBinding := initial.NamedResultBinding()
	if initial.ResultManifest != nil {
		var prior domain.NamedResultManifest
		if proofErr := json.Unmarshal(*initial.ResultManifest, &prior); proofErr != nil {
			return nil, false, proofErr
		}
		registered, hasBinding = prior.Binding, true
	}
	if !hasBinding || registered != claim.Binding {
		return nil, false, apierror.Conflict("named result binding does not match")
	}
	members := []uuid.UUID{actorID}
	if initial.ResultObserverGrantID != nil {
		members = append(members, initial.AgentID, registered.ResultPublisherID)
	}
	if lockErr := lockObserverMemberships(ctx, tx, ws, members...); lockErr != nil {
		return nil, false, lockErr
	}
	var member bool
	if memberErr := tx.GetContext(ctx, &member, `SELECT EXISTS (SELECT 1 FROM agents a WHERE a.id=$1 AND a.deleted_at IS NULL AND `+workspaceAgentSQL+`)`, actorID, ws); memberErr != nil {
		return nil, false, memberErr
	}
	if !member {
		return nil, false, apierror.Forbidden("named result resolver is no longer a workspace member")
	}

	// The same order as registration, supersede and task updates. In
	// particular, never hold a wait row while waiting for its receiver row.
	var locked []uuid.UUID
	if lockErr := tx.SelectContext(ctx, &locked, `SELECT id FROM tasks WHERE id IN ($1,$2) ORDER BY id FOR NO KEY UPDATE`, taskID, registered.TargetTaskID); lockErr != nil {
		return nil, false, lockErr
	}
	var receiver struct {
		WorkspaceID  uuid.UUID  `db:"workspace_id"`
		AssigneeID   *uuid.UUID `db:"assignee_id"`
		AssigneeType string     `db:"assignee_type"`
	}
	err = tx.GetContext(ctx, &receiver, `SELECT p.workspace_id,t.assignee_id,t.assignee_type FROM tasks t JOIN projects p ON p.id=t.project_id
		WHERE t.id=$1 AND t.deleted_at IS NULL FOR SHARE OF p`, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, apierror.Conflict("named result receiver is no longer available")
	}
	if err != nil {
		return nil, false, err
	}
	if receiver.WorkspaceID != ws {
		return nil, false, apierror.Conflict("named result receiver workspace changed")
	}
	var w domain.TaskWait
	err = tx.GetContext(ctx, &w, `SELECT `+taskWaitCols+` FROM task_waits WHERE id=$1 AND task_id=$2 FOR UPDATE`, waitID, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, apierror.NotFound("Wait")
	}
	if err != nil {
		return nil, false, err
	}
	if w.ResultObserverGrantID != nil && actorID != w.AgentID {
		return nil, false, observerDenied()
	}
	if actorID != w.AgentID {
		allowed, controllerErr := isRuntimeController(ctx, tx, ws, RuntimeActor{AgentID: actorID, AuthWorkspaceID: authWorkspaceID, Connector: connector}, true)
		if controllerErr != nil {
			return nil, false, controllerErr
		}
		if !allowed {
			return nil, false, apierror.Forbidden("only the wait agent or its workspace controller may claim")
		}
	}
	// A committed proof survives source deletion and subsequent assignment
	// changes. Retries authenticate the caller but never rescan new events.
	if w.ResultManifest != nil {
		var manifest domain.NamedResultManifest
		if proofErr := json.Unmarshal(*w.ResultManifest, &manifest); proofErr != nil {
			return nil, false, proofErr
		}
		if manifest.IntentID != claim.IntentID || manifest.Revision != claim.ExpectedRevision || manifest.Binding != claim.Binding || !sameResultSession(manifest.ReceiverSessionID, claim.ReceiverSessionID) || w.Resolution == nil || *w.Resolution != resolution {
			return nil, false, apierror.Conflict("named result delivery is already sealed")
		}
		return &w, false, nil
	}
	binding, ok := w.NamedResultBinding()
	if !ok || binding != claim.Binding || !sameResultSession(w.SessionID, claim.ReceiverSessionID) {
		return nil, false, apierror.Conflict("named result binding or receiver session does not match")
	}
	if w.ResolvedAt != nil {
		return nil, false, apierror.Conflict("named result wait already ended")
	}
	if receiver.AssigneeID == nil || *receiver.AssigneeID != w.AgentID || receiver.AssigneeType != "agent" {
		return nil, false, apierror.Conflict("named result receiver assignment changed")
	}
	if w.ResultObserverGrantID != nil {
		if grantErr := checkObserverGrant(ctx, tx, &w, ws); grantErr != nil {
			return nil, false, grantErr
		}
	}
	// Lock source workspace scope as well as both task identities. A source
	// reassignment is allowed: publisher UUID was frozen at registration.
	var sourceWorkspace uuid.UUID
	err = tx.GetContext(ctx, &sourceWorkspace, `SELECT p.workspace_id FROM projects p JOIN tasks t ON t.project_id=p.id WHERE t.id=$1 AND t.deleted_at IS NULL FOR SHARE OF p`, binding.TargetTaskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, apierror.Conflict("named result source is no longer available")
	}
	if err != nil {
		return nil, false, err
	}
	if sourceWorkspace != ws {
		return nil, false, apierror.Conflict("named result source workspace changed")
	}
	if publicationErr := lockNamedResultPublication(ctx, tx, binding.TargetTaskID); publicationErr != nil {
		return nil, false, publicationErr
	}
	snapshot, err := namedResultSnapshot(ctx, tx, binding)
	if err != nil {
		return nil, false, err
	}
	if snapshot.Revision != claim.ExpectedRevision {
		return nil, false, apierror.Conflict("named result revision is stale; inspect and rescan")
	}
	if snapshot.Outcome == "pending" {
		return nil, false, apierror.Conflict("named result has no exact-bound event")
	}
	if (snapshot.Outcome == "conflict") != (resolution == domain.WaitResolutionInvalid) {
		return nil, false, apierror.BadRequest("conflicting results require invalid; a single outcome requires met")
	}
	manifest := domain.NamedResultManifest{Version: 1, WaitID: w.ID, ReceiverTaskID: w.TaskID, IntentID: claim.IntentID, ReceiverSessionID: w.SessionID,
		Binding: binding, Revision: snapshot.Revision, Outcome: snapshot.Outcome, Artifacts: snapshot.Artifacts}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return nil, false, err
	}
	err = tx.GetContext(ctx, &w, `UPDATE task_waits SET result_manifest=$2,resolved_at=now(),resolution=$3,resolved_by=$4,resolve_cause=$5
		WHERE id=$1 RETURNING `+taskWaitCols, waitID, raw, resolution, actorID, cause)
	if err != nil {
		return nil, false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET runtime_state=NULL,updated_at=now() WHERE id=$1 AND runtime_state->>'ref'=$2`, taskID, domain.WaitRuntimeRefPrefix+waitID.String()); err != nil {
		return nil, false, err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return nil, false, commitErr
	}
	return &w, true, nil
}

// Observer scans linearize with revoke, identity/assignment changes and seal.
// A closed wait is refreshed under the same locks and never scans new events.
func (r *TaskWaitRepo) observerResultSnapshot(ctx context.Context, w *domain.TaskWait) (*domain.NamedResultSnapshot, error) {
	actor, kind := actorctx.FromContext(ctx)
	if kind != domain.ActorTypeAgent || actor != w.AgentID {
		return nil, observerDenied()
	}
	binding, ok := w.NamedResultBinding()
	if !ok {
		return nil, observerDenied()
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	g, err := readObserverGrant(ctx, tx, *w.ResultObserverGrantID)
	if err != nil {
		return nil, err
	}
	if lockErr := lockObserverMemberships(ctx, tx, g.WorkspaceID, w.AgentID, binding.ResultPublisherID); lockErr != nil {
		return nil, lockErr
	}
	if _, err = lockObserverTasks(ctx, tx, binding.TargetTaskID, w.TaskID); err != nil {
		return nil, err
	}
	var current domain.TaskWait
	if loadErr := tx.GetContext(ctx, &current, `SELECT `+taskWaitCols+` FROM task_waits WHERE id=$1 AND task_id=$2`, w.ID, w.TaskID); loadErr != nil {
		return nil, loadErr
	}
	*w = current
	if w.ResolvedAt != nil {
		return nil, nil
	}
	if grantErr := checkObserverGrant(ctx, tx, w, g.WorkspaceID); grantErr != nil {
		return nil, grantErr
	}
	snapshot, err := namedResultSnapshot(ctx, tx, binding)
	if err != nil {
		return nil, err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return nil, commitErr
	}
	return snapshot, nil
}

func sameResultSession(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}
