package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

const prechangeRouteColumns = `id, task_id, workspace_id, project_id, state, version,
	author_id, author_lane, reviewer_id, reviewer_lane, artifact_id, artifact_sha256,
	repo, head_sha, base_sha, provenance_revision, profile_id, account_ref, harness,
	exec_kind, provider, family, binding_fingerprint, prechange_digest,
	requires_mesh_artifact, metadata, created_at, updated_at, closed_at, closed_reason`

func (r *TaskRepo) PrechangeRoutes(ctx context.Context, taskID, workspaceID uuid.UUID, history bool) ([]domain.PrechangeRoute, error) {
	order := ` ORDER BY (r.state = 'active') DESC, r.created_at DESC, r.id DESC`
	if !history {
		order += ` LIMIT 1`
	}
	var routes []domain.PrechangeRoute
	err := r.db.SelectContext(ctx, &routes, `SELECT `+prechangeRouteColumns+` FROM task_prechange_routes r
		WHERE r.task_id=$1 AND r.workspace_id=$2 AND EXISTS (
			SELECT 1 FROM tasks t JOIN projects p ON p.id=t.project_id
			WHERE t.id=r.task_id AND t.project_id=r.project_id AND p.workspace_id=r.workspace_id AND t.deleted_at IS NULL
		)`+order, taskID, workspaceID)
	if err != nil {
		return nil, err
	}
	if len(routes) == 0 {
		return nil, apierror.NotFound("Prechange route")
	}
	return routes, nil
}

type prechangeTaskScope struct {
	ProjectID uuid.UUID             `db:"project_id"`
	Category  domain.StatusCategory `db:"category"`
}

func lockPrechangeTask(ctx context.Context, tx *sqlx.Tx, taskID, workspaceID uuid.UUID) (prechangeTaskScope, error) {
	var scope prechangeTaskScope
	err := tx.GetContext(ctx, &scope, `SELECT t.project_id, s.category
		FROM tasks t JOIN projects p ON p.id=t.project_id JOIN task_statuses s ON s.id=t.status_id
		WHERE t.id=$1 AND p.workspace_id=$2 AND t.deleted_at IS NULL
		FOR NO KEY UPDATE OF t`, taskID, workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		err = apierror.NotFound("Task")
	}
	return scope, err
}

func (r *TaskRepo) ReplacePrechangeRoute(ctx context.Context, taskID, workspaceID uuid.UUID, in domain.PrechangeRouteInput) (*domain.PrechangeRoute, error) {
	if !in.Valid() {
		return nil, apierror.BadRequest("PRE-CHANGE route needs version 2, valid proof and author, reviewer and runtime identities")
	}
	if len(in.Metadata) == 0 {
		in.Metadata = json.RawMessage("{}")
	}
	var metadata map[string]json.RawMessage
	if json.Unmarshal(in.Metadata, &metadata) != nil || metadata == nil {
		return nil, apierror.BadRequest("metadata must be an object")
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	scope, err := lockPrechangeTask(ctx, tx, taskID, workspaceID)
	if err != nil {
		return nil, err
	}
	if scope.Category == domain.StatusCategoryDone || scope.Category == domain.StatusCategoryCancelled {
		return nil, apierror.Conflict("a completed or cancelled task cannot acquire an active PRE-CHANGE route")
	}
	if _, err = prechangeArtifact(ctx, tx, taskID, in.PrechangeProof); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, prechangeUpdateRoute, taskID, "superseded", "replaced"); err != nil {
		return nil, err
	}
	route := domain.PrechangeRoute{TaskID: taskID, WorkspaceID: workspaceID, ProjectID: scope.ProjectID, PrechangeRouteInput: in}
	rows, err := sqlx.NamedQueryContext(ctx, tx, `INSERT INTO task_prechange_routes (
		task_id, workspace_id, project_id, version, author_id, author_lane, reviewer_id,
		reviewer_lane, artifact_id, artifact_sha256, repo, head_sha, base_sha, provenance_revision,
		profile_id, account_ref, harness, exec_kind, provider, family, binding_fingerprint,
		prechange_digest, requires_mesh_artifact, metadata)
		VALUES (:task_id, :workspace_id, :project_id, :version, :author_id, :author_lane, :reviewer_id,
		:reviewer_lane, :artifact_id, :artifact_sha256, :repo, :head_sha, :base_sha, :provenance_revision,
		:profile_id, :account_ref, :harness, :exec_kind, :provider, :family, :binding_fingerprint,
		:prechange_digest, :requires_mesh_artifact, :metadata) RETURNING `+prechangeRouteColumns, route)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, sql.ErrNoRows
	}
	if err := rows.StructScan(&route); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return &route, tx.Commit()
}

const prechangeUpdateRoute = `UPDATE task_prechange_routes SET state=$2, closed_reason=$3,
	closed_at=clock_timestamp(), updated_at=clock_timestamp() WHERE task_id=$1 AND state='active'`

func (r *TaskRepo) TransitionPrechangeRoute(ctx context.Context, taskID, workspaceID uuid.UUID, routeID *uuid.UUID, state, reason string) (*domain.PrechangeRoute, error) {
	reason = strings.TrimSpace(reason)
	if (state != "signed" && state != "superseded" && state != "closed") || reason == "" || len(reason) > 4000 {
		return nil, apierror.BadRequest("transition requires state signed, superseded or closed and a reason of 1–4000 bytes")
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	scope, err := lockPrechangeTask(ctx, tx, taskID, workspaceID)
	if err != nil {
		return nil, err
	}
	var route domain.PrechangeRoute
	err = tx.GetContext(ctx, &route, prechangeUpdateRoute+`
		AND workspace_id=$4 AND project_id=$5 AND ($6::uuid IS NULL OR id=$6)
		RETURNING `+prechangeRouteColumns, taskID, state, reason, workspaceID, scope.ProjectID, routeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apierror.Conflict("no matching active PRE-CHANGE route")
	}
	if err != nil {
		return nil, err
	}
	return &route, tx.Commit()
}

func supersedePrechangeRoute(ctx context.Context, tx *sqlx.Tx, taskID uuid.UUID, proof domain.PrechangeProof) error {
	_, err := tx.ExecContext(ctx, prechangeUpdateRoute+` AND (head_sha <> $4 OR artifact_id <> $5)`,
		taskID, "superseded", "new_prechange_evidence", proof.HeadSHA, proof.ArtifactID)
	return err
}

func supersedePrechangeOnHandoff(ctx context.Context, tx *sqlx.Tx, cmd *domain.TurnCommand, task turnTaskRow) error {
	proof, err := domain.ParsePrechangeReview(cmd.CommentBody)
	if err != nil || proof == nil || proof.SourceTaskID != cmd.TaskID || proof.ProjectID != task.ProjectID ||
		(proof.WorkspaceID != uuid.Nil && proof.WorkspaceID != task.WorkspaceID) {
		return nil
	}
	if _, err := prechangeArtifact(ctx, tx, cmd.TaskID, proof.PrechangeProof); err != nil {
		var refusal *domain.OutcomeError
		if errors.As(err, &refusal) {
			return nil
		}
		return err
	}
	return supersedePrechangeRoute(ctx, tx, cmd.TaskID, proof.PrechangeProof)
}

func prechangeArtifact(ctx context.Context, q sqlx.QueryerContext, taskID uuid.UUID, proof domain.PrechangeProof) (*artifactRow, error) {
	var artifact artifactRow
	err := sqlx.GetContext(ctx, q, &artifact, `SELECT `+artifactSelectCols+` FROM artifacts WHERE id=$1 AND task_id=$2`,
		proof.ArtifactID, taskID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && artifact.ChecksumSHA256 != proof.ArtifactSHA256) {
		return nil, domain.InvalidPrechangeProof("PRE-CHANGE artifact must belong to this task and match artifact_sha256")
	}
	if err != nil {
		return nil, err
	}
	return &artifact, nil
}
